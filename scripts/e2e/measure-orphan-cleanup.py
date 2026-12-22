#!/usr/bin/env python3
"""D5: orphan cleanup on a real quota filesystem, then enforcement after agent replacement."""

import datetime
import importlib.util
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import time
import uuid

from burst_resources import burst_objects

SPEC = importlib.util.spec_from_file_location(
  "export_loss", Path(__file__).with_name("measure-export-loss.py"))
export_loss = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(export_loss)
recovery = export_loss.recovery
run = export_loss.run
KUBECTL = export_loss.KUBECTL
NAMESPACE = recovery.NAMESPACE
BASE_PV = export_loss.BASE_PV
BASE_DIR = export_loss.BASE_DIR
RELEASE = "nfs-quota-agent"
DRY_INTERVAL, DRY_GRACE = 5, 5
REAL_INTERVAL, REAL_GRACE = 10, 60
FOUND = "Found orphaned directories"
WOULD = "[DRY-RUN] Would delete orphan"
REMOVED = "Removed orphan directory"
EVENT = re.compile(
  r"^(\S+) .*? (?:INFO|ERROR) (" + "|".join(map(re.escape, (FOUND, WOULD, REMOVED))) +
  r"|Failed to remove orphan|Failed to remove project metadata for orphan[^=]*?) (\w+=.*)$")
ATTR = re.compile(r'(\w+)=("(?:[^"\\]|\\.)*"|\S*)')


def parse_time(text):
  # kubectl --timestamps prints nanoseconds; datetime takes at most microseconds.
  head, fraction = re.fullmatch(r"([^.Z]+)(?:\.(\d+))?Z", text).groups()
  stamp = datetime.datetime.fromisoformat(f"{head}.{(fraction or '')[:6]:0<6}+00:00")
  return stamp.timestamp()


def cleanup_events(log):
  events = []
  for line in log.splitlines():
    match = EVENT.match(line)
    if match:
      attrs = {key: json.loads(value) if value.startswith('"') else value
               for key, value in ATTR.findall(match[3])}
      events.append((parse_time(match[1]), match[2], attrs))
  return events


def of_kind(events, message):
  return [(stamp, attrs) for stamp, text, attrs in events if text == message]


def assert_only_orphan(events, orphan):
  failed = [attrs for _, message, attrs in events if message.startswith("Failed")]
  if failed:
    raise RuntimeError(f"Orphan cleanup reported a failure: {failed}")
  paths = {attrs["path"] for _, attrs in of_kind(events, WOULD) + of_kind(events, REMOVED)}
  if paths - {orphan}:
    raise RuntimeError(f"Cleanup selected paths other than the orphan {orphan}: {sorted(paths - {orphan})}")


def assert_single_candidate(events, orphan):
  # Candidates still in grace are only counted, so the count catches a live path too.
  counts = [int(attrs["count"]) for _, attrs in of_kind(events, FOUND)]
  if any(count != 1 for count in counts):
    raise RuntimeError(f"Expected {orphan} to be the only orphan candidate, counts={counts}")


def agent_log(pod):
  return run(KUBECTL + ["logs", *NAMESPACE, pod, "-c", "nfs-quota-agent", "--timestamps"])


def wait_events(pod, orphan, done, timeout, what):
  deadline = time.monotonic() + timeout
  while time.monotonic() < deadline:
    log = agent_log(pod)
    events = cleanup_events(log)
    assert_only_orphan(events, orphan)
    if done(events):
      return events
    time.sleep(recovery.POLL_SECONDS)
  tail = "\n".join(log.splitlines()[-30:])
  raise RuntimeError(f"Timed out waiting for {what}; agent log tail:\n{tail}")


def wait_agent(ds_uid):
  deadline = time.monotonic() + 120
  while True:
    try:
      return export_loss.agent_identity(ds_uid)
    except RuntimeError:
      if time.monotonic() >= deadline:
        raise
      time.sleep(recovery.POLL_SECONDS)


def rollout():
  run(["kubectl", "rollout", "status", "daemonset/nfs-quota-agent", *NAMESPACE, "--timeout=120s"],
      timeout=130)


def enable_cleanup(chart, dry_run, interval, grace):
  # D1: force conflicts because Stage D2's kubectl patch owns the container args
  # under Helm 4 server-side apply. Cost: overrides other field managers;
  # escape: the rollback to revision 1 restores the chart's own values.
  run(["helm", "upgrade", RELEASE, chart, *NAMESPACE, "--reuse-values", "--force-conflicts",
       "--set", "cleanup.enabled=true", "--set", f"cleanup.dryRun={str(dry_run).lower()}",
       "--set", f"cleanup.interval={interval}s", "--set", f"cleanup.gracePeriod={grace}s"],
      timeout=120)
  rollout()


def exists(path, sudo):
  try:
    run(sudo + ["test", "-d", path])
  except subprocess.CalledProcessError:
    return False
  return True


def mapping_files(pod):
  prefix = KUBECTL + ["exec", *NAMESPACE, pod, "-c", "nfs-quota-agent", "--", "cat"]
  return run(prefix + ["/etc/projects"]), run(prefix + ["/etc/projid"])


def snapshot(fs, export, volumes, expected, sudo, pod):
  """volumes maps PV name to export-relative path; returns native IDs by path."""
  names = list(volumes.values())
  samples = recovery.latency.verify_samples(fs, export, names, expected, sudo, indices=range(len(names)))
  ids = {name: value[0] for name, value in samples.items()}
  if len(set(ids.values())) != len(names):
    raise RuntimeError(f"Shared project or qgroup ID: {ids}")
  if fs != "btrfs":
    projects, projid = mapping_files(pod)
    paths = [f"{export}/{name}" for name in names]
    recovery.check_mappings(projects, projid, paths, list(volumes))
    mapped = {fields[1]: fields[0] for line in projects.splitlines()
              if len(fields := line.strip().split(":", 1)) == 2}
    if any(ids[name] != f"#{mapped[path]}" for name, path in zip(names, paths)):
      raise RuntimeError("Project mappings disagree with on-disk directory IDs")
  return ids


def mapping_leftovers(projects, projid, path, pv_name, project):
  name = "pv_" + pv_name.replace("-", "_")[:32]
  left = []
  for line in projects.splitlines():
    fields = line.strip().split(":", 1)
    if len(fields) == 2 and (fields[0] == project or fields[1] == path):
      left.append(f"projects {line}")
  for line in projid.splitlines():
    fields = line.strip().split(":", 1)
    if len(fields) == 2 and (fields[0] == name or fields[1] == project):
      left.append(f"projid {line}")
  return left


def native_row(fs, export, selector, sudo):
  command = {"xfs": ["xfs_quota", "-x", "-c", "report -p -n", export],
             "ext4": ["repquota", "-P", "-n", export],
             "btrfs": ["btrfs", "qgroup", "show", "-re", "--raw", export]}[fs]
  return next((line for line in run(sudo + command).splitlines()
               if line.split()[:1] == [selector]), None)


def assert_markers(markers, sudo):
  for path, content in markers.items():
    if run(sudo + ["cat", path]) != content:
      raise RuntimeError(f"Marker content changed: {path}")


def restore(fs, selector, export, label, volume_paths, sudo):
  errors = []

  def attempt(command, **kwargs):
    try:
      run(command, **kwargs)
    except (subprocess.SubprocessError, OSError) as error:
      errors.append(str(error))

  # D2: roll back first so that no cleanup loop runs while the directories go.
  attempt(["helm", "rollback", RELEASE, "1", *NAMESPACE, "--force-conflicts"], timeout=120)
  try:
    rollout()
  except (subprocess.SubprocessError, OSError) as error:
    errors.append(str(error))
  for kind in (["pvc", "-n", "default"], ["pv"]):
    attempt(KUBECTL + ["delete", *kind, "-l", selector, "--ignore-not-found",
                       "--wait=true", "--timeout=60s"], timeout=70)
  if fs == "btrfs":
    for path in volume_paths:
      if exists(path, sudo):
        attempt(sudo + ["btrfs", "subvolume", "delete", path])
  attempt(sudo + ["rm", "-rf", *(f"{export}/{label}{suffix}" for suffix in ("", "-ns", "-canary")),
                  f"{export}/{BASE_DIR}/userdata", f"{export}/{BASE_DIR}/{label}.marker"])
  if errors:
    raise RuntimeError(f"Stage D5 cleanup failed: {errors}")


def measure(fs, export, gateway, manifests, chart, cluster, server):
  sudo = [] if os.geteuid() == 0 else ["sudo"]
  label = f"orphan-{uuid.uuid4().hex[:10]}"
  key = "e2e.nfs.io/orphan-run"
  selector = f"{key}={label}"
  expected = 100000000 if fs == "btrfs" else 99999744
  live_pv, sibling_pv, doomed_pv = (f"{label}-{suffix}" for suffix in ("live", "keep", "dead"))
  # The scan looks two levels deep: the live volume sits below that, and the
  # sibling keeps the orphan's parent from becoming a candidate once emptied.
  relative = {live_pv: f"{label}/a/b", sibling_pv: f"{label}-ns/keep", doomed_pv: f"{label}-ns/dead"}
  orphan = f"{export}/{relative[doomed_pv]}"
  live = {BASE_PV: BASE_DIR, live_pv: relative[live_pv], sibling_pv: relative[sibling_pv]}
  canary = f"{export}/{label}-canary"
  markers = {path: f"{label} {path}" for path in [
    f"{export}/{BASE_DIR}/{label}.marker", f"{export}/{BASE_DIR}/userdata/keep",
    *(f"{export}/{name}/marker" for name in relative.values())]}

  ds = json.loads(run(KUBECTL + ["get", *NAMESPACE, "daemonset/nfs-quota-agent", "-o", "json"]))
  ds_uid = ds["metadata"]["uid"]
  template = Path(manifests, "pvc-e2e.yaml").read_text().replace("__GATEWAY_IP__", gateway)
  templates = recovery.latency.parse_objects(run(
    KUBECTL + ["create", "--dry-run=client", "-f", "-", "-o", "json"], input=template))
  objects = burst_objects(templates, list(relative), export, key, label)
  for obj in objects:
    if obj["kind"] == "PersistentVolume":
      obj["spec"]["nfs"]["path"] = f"{export}/{relative[obj['metadata']['name']]}"

  try:
    for name in relative.values():
      path = f"{export}/{name}"
      run(sudo + ["mkdir", "-p", str(Path(path).parent)])
      run(sudo + (["btrfs", "subvolume", "create", path] if fs == "btrfs" else ["mkdir", path]))
      run(sudo + ["chmod", "777", path])
    run(sudo + ["mkdir", "-p", f"{export}/{BASE_DIR}/userdata"])
    for path, content in markers.items():
      run(sudo + ["tee", path], input=content)
    run(KUBECTL + ["create", "-f", "-"],
        input=json.dumps({"apiVersion": "v1", "kind": "List", "items": objects}))
    export_loss.wait_applied(selector, relative, expected)
    if export_loss.applied_pvs(None, expected) != {BASE_PV}:
      raise RuntimeError("Baseline PV is not applied")
    before_identity = wait_agent(ds_uid)
    volumes = {BASE_PV: BASE_DIR, **relative}
    before = snapshot(fs, export, volumes, expected, sudo, before_identity[0])
    orphan_id = before[relative[doomed_pv]]

    for kind in (["pvc", "-n", "default"], ["pv"]):
      run(KUBECTL + ["delete", *kind, doomed_pv, "--wait=true", "--timeout=60s"], timeout=70)
    if not exists(orphan, sudo) or snapshot(
        fs, export, volumes, expected, sudo, before_identity[0]) != before:
      raise RuntimeError("Deleting the PV changed the orphan directory or its quota")

    enable_cleanup(chart, True, DRY_INTERVAL, DRY_GRACE)
    dry_identity = wait_agent(ds_uid)
    # Two reports, so that a whole cycle's candidates are in the log.
    events = wait_events(dry_identity[0], orphan, lambda e: len(of_kind(e, WOULD)) >= 2,
                         120, "two dry-run cycles naming the orphan")
    assert_single_candidate(events, orphan)
    if of_kind(events, REMOVED) or not exists(orphan, sudo):
      raise RuntimeError("Dry run removed the orphan")
    assert_markers(markers, sudo)
    if snapshot(fs, export, volumes, expected, sudo, dry_identity[0]) != before:
      raise RuntimeError("Dry run changed native quota IDs")

    enable_cleanup(chart, False, REAL_INTERVAL, REAL_GRACE)
    identity = wait_agent(ds_uid)
    pod = identity[0]
    events = wait_events(pod, orphan, lambda e: of_kind(e, FOUND), 120, "the first cleanup scan")
    first_seen = of_kind(events, FOUND)[0][0]
    assert_markers({f"{orphan}/marker": markers[f"{orphan}/marker"]}, sudo)
    checked = time.time() - first_seen
    # The agent's first sighting is no later than its log line, and the node
    # shares this clock, so a check this early was made inside the grace period.
    if checked >= REAL_GRACE:
      raise RuntimeError(f"Could not observe the orphan inside its grace period ({checked:.1f}s)")
    events = wait_events(pod, orphan, lambda e: of_kind(e, REMOVED), REAL_GRACE + 90,
                         "orphan removal")
    held = of_kind(events, REMOVED)[0][0] - first_seen
    # One second covers the scan between the first sighting and its log line.
    if held < REAL_GRACE - 1:
      raise RuntimeError(f"Orphan removed {held:.1f}s after first sighting, grace is {REAL_GRACE}s")
    if exists(orphan, sudo):
      raise RuntimeError("Agent logged the removal but the orphan directory remains")

    # A cycle that finds nothing logs nothing at info level, so plant a fresh
    # empty candidate: its report proves a later full scan ran.
    run(sudo + ["mkdir", canary])
    # A scan that ran before the canary existed must not count; same clock as above.
    planted = time.time()
    events = wait_events(pod, orphan, lambda e: any(stamp > planted + 1 for stamp, _ in of_kind(e, FOUND)),
                         REAL_INTERVAL * 3 + 30, "a cleanup cycle after the removal")
    run(sudo + ["rmdir", canary])
    assert_single_candidate(events, orphan)

    live_markers = {path: content for path, content in markers.items()
                    if not path.startswith(f"{orphan}/")}
    assert_markers(live_markers, sudo)
    after = snapshot(fs, export, live, expected, sudo, pod)
    if after != {name: before[name] for name in live.values()}:
      raise RuntimeError(f"Live native quota IDs changed: {before} -> {after}")
    mapping_removed = None
    if fs != "btrfs":
      left = mapping_leftovers(*mapping_files(pod), orphan, doomed_pv, orphan_id.lstrip("#"))
      if left:
        raise RuntimeError(f"Orphan mapping lines remain: {left}")
      mapping_removed = True
    orphan_row = native_row(fs, export, orphan_id, sudo)

    if identity[1] == before_identity[1]:
      raise RuntimeError("Agent pod was not replaced")
    write_result = export_loss.prove_nfs_write(fs, export, expected, sudo, manifests)
    print(f"OK: over-quota write rejected after agent replacement "
          f"({before_identity[1]} -> {identity[1]}): {write_result}", flush=True)
    final = cleanup_events(agent_log(pod))
    assert_only_orphan(final, orphan)
    assert_single_candidate(final, orphan)
    if export_loss.agent_identity(ds_uid) != identity:
      raise RuntimeError("Agent restarted during real cleanup; its log is incomplete")
  finally:
    restore(fs, selector, export, label,
            [f"{export}/{name}" for name in relative.values()], sudo)

  result = {
    "fs": fs, "cluster": cluster, "nfs_server": server,
    "agent_uid_before": before_identity[1], "agent_uid_after": identity[1],
    "orphan": orphan, "dry_run_orphan_kept": True,
    "grace_period_seconds": REAL_GRACE,
    "orphan_present_checked_after_first_seen_seconds": round(checked, 3),
    "first_seen_to_removal_seconds": round(held, 3),
    "live_volumes_verified": len(live), "live_markers_verified": len(live_markers),
    "orphan_mapping_lines_removed": mapping_removed,
    # Cleanup drops the mapping lines but issues no command against the native
    # limit or qgroup; whatever the kernel retains is recorded, not asserted.
    "orphan_native_row_after_removal": orphan_row,
    "post_restart_over_quota_write": {"pv": BASE_PV, "result": write_result},
  }
  print("BEGIN E2E ORPHAN CLEANUP JSON", flush=True)
  print(json.dumps(result, indent=2), flush=True)
  print("END E2E ORPHAN CLEANUP JSON", flush=True)


if __name__ == "__main__":
  signal.signal(signal.SIGTERM, export_loss.terminate)
  measure(*sys.argv[1:])

#!/usr/bin/env python3
"""D7: a volume that takes over the path of an earlier one really gets its quota."""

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
WRITER = export_loss.WRITER
BLOCK_BYTES = export_loss.BLOCK_BYTES
LABEL_KEY = "e2e.nfs.io/path-reuse-run"
MIB = 1024 * 1024
SIZE, SMALL_SIZE = 100000000, 20000000
# Two 30s sync intervals (chart default) and margin.
TWO_PASSES_SECONDS = 65
RETAINED_SCRIPT = (
  "cd /mnt/nfs && mkdir -p nested/deeper .hidden-dir && "
  "dd if=/dev/urandom of=nested/deeper/data bs=1M count=3 conv=fsync && "
  "dd if=/dev/urandom of=.hidden bs=1M count=1 conv=fsync && echo kept > .hidden-dir/file && sync")
RETAINED_BYTES = 4 * MIB
LARGE_SCRIPT = "dd if=/dev/urandom of=/mnt/nfs/large bs=1M count=30 conv=fsync"
OVER_QUOTA_SCRIPT = 'dd if=/dev/zero of=/mnt/nfs/over bs=1M count=120 conv=fsync 2>&1; echo rc=$?'


class Stage:
  def __init__(self, fs, export, gateway, manifests, label):
    self.fs, self.export, self.manifests, self.label = fs, export, manifests, label
    self.sudo = [] if os.geteuid() == 0 else ["sudo"]
    self.pod = None
    template = Path(manifests, "pvc-e2e.yaml").read_text().replace("__GATEWAY_IP__", gateway)
    self.templates = recovery.latency.parse_objects(run(
      KUBECTL + ["create", "--dry-run=client", "-f", "-", "-o", "json"], input=template))

  def enforced(self, size):
    # Right on XFS only for a size whose KiB are whole blocks, as SIZE is.
    return size if self.fs == "btrfs" else size // 1024 * 1024

  def path(self, relative):
    return f"{self.export}/{relative}"

  def make_dir(self, relative):
    path = self.path(relative)
    run(self.sudo + ["mkdir", "-p", str(Path(path).parent)])
    run(self.sudo + (["btrfs", "subvolume", "create", path] if self.fs == "btrfs" else ["mkdir", path]))
    run(self.sudo + ["chmod", "777", path])

  def remove_dir(self, relative):
    run(self.sudo + (["btrfs", "subvolume", "delete"] if self.fs == "btrfs" else ["rm", "-rf"])
        + [self.path(relative)])

  def create_volume(self, name, relative, size=SIZE):
    objects = json.loads(json.dumps(self.templates))
    for obj in objects:
      obj["metadata"]["name"] = name
      obj["metadata"].setdefault("labels", {})[LABEL_KEY] = self.label
      if obj["kind"] == "PersistentVolume":
        obj["spec"]["nfs"]["path"] = self.path(relative)
        obj["spec"]["capacity"]["storage"] = str(size)
      else:
        obj["spec"]["volumeName"] = name
        obj["spec"]["resources"]["requests"]["storage"] = str(size)
    run(KUBECTL + ["create", "-f", "-"],
        input=json.dumps({"apiVersion": "v1", "kind": "List", "items": objects}))

  def delete_claim(self, name):
    run(KUBECTL + ["delete", "pvc", "-n", "default", name, "--wait=true", "--timeout=60s"], timeout=70)

  def delete_volume(self, name):
    run(KUBECTL + ["delete", "pv", name, "--wait=true", "--timeout=60s"], timeout=70)

  def volume(self, name):
    return json.loads(run(KUBECTL + ["get", "pv", name, "-o", "json"]))

  def status(self, name):
    annotations = self.volume(name)["metadata"].get("annotations", {})
    return (annotations.get("nfs.io/quota-status"), annotations.get("nfs.io/quota-status-reason"),
            annotations.get("nfs.io/enforced-limit-bytes"))

  def wait_released(self, name):
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
      if self.volume(name).get("status", {}).get("phase") == "Released":
        return
      time.sleep(recovery.POLL_SECONDS)
    raise RuntimeError(f"PV {name} did not become Released")

  def wait_applied(self, name, size=SIZE):
    deadline = time.monotonic() + 90
    wanted = ("applied", None, str(self.enforced(size)))
    while time.monotonic() < deadline:
      status = self.status(name)
      if status == wanted:
        return
      time.sleep(recovery.POLL_SECONDS)
    raise RuntimeError(f"PV {name} was not applied: {status}")

  def wait_failed(self, name, reason):
    deadline = time.monotonic() + 90
    while time.monotonic() < deadline:
      status = self.status(name)
      if status[0] == "applied":
        raise RuntimeError(f"PV {name} was applied but must fail with {reason}")
      if status[:2] == ("failed", reason):
        return
      time.sleep(recovery.POLL_SECONDS)
    raise RuntimeError(f"PV {name} did not fail with {reason}: {status}")

  def native(self, relative, size=SIZE):
    """Read back the hard limit of the directory's own project; returns (ID, used)."""
    run(self.sudo + ["sync", "-f", self.export])
    return recovery.latency.verify_samples(
      self.fs, self.export, [relative], self.enforced(size), self.sudo)[relative]

  def mapping(self):
    prefix = KUBECTL + ["exec", *NAMESPACE, self.pod, "-c", "nfs-quota-agent", "--", "cat"]
    return run(prefix + ["/etc/projects"]), run(prefix + ["/etc/projid"])

  def lines_for(self, relative, names, ids):
    """Mapping lines naming the path (unless None), these volumes or these numeric IDs."""
    projects, projid = self.mapping()
    path = None if relative is None else self.path(relative)
    wanted = {"pv_" + name.replace("-", "_")[:32] for name in names}
    lines = []
    for line in projects.splitlines():
      key, _, value = line.strip().partition(":")
      if key in ids or value == path:
        lines.append(f"projects {line}")
    for line in projid.splitlines():
      key, _, value = line.strip().partition(":")
      if key in wanted or value in ids:
        lines.append(f"projid {line}")
    return lines

  def project_ids(self, relative):
    """On-disk project ID of the directory and of everything below it."""
    entries = run(self.sudo + ["find", self.path(relative)]).splitlines()
    return {entry: run(self.sudo + ["lsattr", "-p", "-d", entry]).split()[0] for entry in entries}

  def checksums(self, relative):
    return sorted(run(self.sudo + ["find", self.path(relative), "-type", "f", "-exec",
                                   "sha256sum", "{}", "+"]).splitlines())

  def write(self, claim, script):
    """Run script as the non-root writer with the claim mounted over NFS."""
    manifest = Path(self.manifests, "test-writer.yaml").read_text()
    if "claimName: pvc-e2e" not in manifest:
      raise RuntimeError("test-writer.yaml no longer names pvc-e2e")
    prefix = ["kubectl", "exec", WRITER, "--"]
    try:
      run(KUBECTL + ["create", "-f", "-"],
          input=manifest.replace("claimName: pvc-e2e", f"claimName: {claim}"))
      run(["kubectl", "wait", "--for=condition=Ready", f"pod/{WRITER}", "--timeout=60s"], timeout=70)
      if not re.search(r" /mnt/nfs .* - nfs4? ", run(prefix + ["cat", "/proc/self/mountinfo"])):
        raise RuntimeError("Writer has no NFS mount")
      return run(prefix + ["sh", "-c", script], timeout=120)
    finally:
      self.remove_writer()

  def remove_writer(self):
    # The writer's sleep ignores SIGTERM, so a short grace period saves 30s.
    run(["kubectl", "delete", "pod", WRITER, "--ignore-not-found", "--grace-period=1",
         "--timeout=60s"], timeout=70)

  def over_quota(self, claim, relative, size=SIZE):
    output = self.write(claim, OVER_QUOTA_SCRIPT)
    print(output, flush=True)
    if not re.search(r"^rc=[1-9][0-9]*$", output, re.MULTILINE):
      raise RuntimeError(f"Over-quota write through {claim} did not fail")
    used = self.native(relative, size)[1]
    hard = self.enforced(size)
    if re.search(r"disk quota exceeded", output, re.IGNORECASE):
      return "EDQUOT", used
    if "No space left on device" in output and used <= hard < used + BLOCK_BYTES:
      return "ENOSPC at quota hard limit", used
    raise RuntimeError(f"Unexpected over-quota write failure: used={used}, hard={hard}")

  def assert_taken_over(self, name, relative, old_name, old_id):
    new_id = self.native(relative)[0]
    if self.fs == "btrfs":
      return new_id
    path = self.path(relative)
    projects, projid = self.mapping()
    recovery.check_mappings(projects, projid, [path], [name])
    number = new_id.lstrip("#")
    if f"{number}:{path}" not in projects.splitlines():
      raise RuntimeError(f"Directory project {new_id} is not the one mapped for {path}")
    old = old_id.lstrip("#")
    left = self.lines_for(None, [old_name], [old])
    if left:
      raise RuntimeError(f"Stale mapping of {old_name} remains: {left}")
    return new_id


def recreated_directory(stage):
  relative, first, second = f"{stage.label}-1/data", f"{stage.label}-1a", f"{stage.label}-1b"
  stage.make_dir(relative)
  stage.create_volume(first, relative)
  stage.wait_applied(first)
  old_id = stage.native(relative)[0]
  stage.delete_claim(first)
  stage.delete_volume(first)
  stage.remove_dir(relative)
  stage.make_dir(relative)
  stage.create_volume(second, relative)
  stage.wait_applied(second)
  new_id = stage.assert_taken_over(second, relative, first, old_id)
  return {"old_id": old_id, "new_id": new_id, "over_quota_write": stage.over_quota(second, relative)[0]}


def retained_data(stage):
  relative, first, second = f"{stage.label}-2/data", f"{stage.label}-2a", f"{stage.label}-2b"
  stage.make_dir(relative)
  stage.create_volume(first, relative)
  stage.wait_applied(first)
  stage.write(first, RETAINED_SCRIPT)
  old_id = stage.native(relative)[0]
  before = stage.checksums(relative)
  stage.delete_claim(first)
  stage.wait_released(first)
  stage.create_volume(second, relative)
  stage.wait_applied(second)
  new_id = stage.assert_taken_over(second, relative, first, old_id)
  entries = None
  if stage.fs != "btrfs":
    projects = stage.project_ids(relative)
    wrong = {path: value for path, value in projects.items() if value != new_id.lstrip("#")}
    if wrong:
      raise RuntimeError(f"Existing entries did not get project {new_id}: {wrong}")
    entries = len(projects)
  used = stage.native(relative)[1]
  if used < RETAINED_BYTES:
    raise RuntimeError(f"New project usage {used} does not include the retained {RETAINED_BYTES} bytes")
  if stage.checksums(relative) != before:
    raise RuntimeError("Retained file content changed")
  return {"old_id": old_id, "new_id": new_id, "entries_with_new_id": entries,
          "used_bytes": used, "over_quota_write": stage.over_quota(second, relative)[0]}


def smaller_volume(stage):
  relative, first, second = f"{stage.label}-3/data", f"{stage.label}-3a", f"{stage.label}-3b"
  stage.make_dir(relative)
  stage.create_volume(first, relative)
  stage.wait_applied(first)
  stage.write(first, LARGE_SCRIPT)
  old_id = stage.native(relative)[0]
  old_lines = stage.lines_for(relative, [first, second], [old_id.lstrip("#")])
  stage.delete_claim(first)
  stage.wait_released(first)
  stage.create_volume(second, relative, SMALL_SIZE)
  stage.wait_failed(second, "UnsafeShrinkRejected")
  # The write goes through the small volume and must be stopped by the old limit.
  result, used = stage.over_quota(second, relative)
  if used <= stage.enforced(SMALL_SIZE):
    raise RuntimeError(f"Write stopped at {used} bytes, not by the previous limit")
  if stage.native(relative)[0] != old_id or stage.lines_for(
      relative, [first, second], [old_id.lstrip("#")]) != old_lines:
    raise RuntimeError("A refused takeover changed the project or its mapping")
  stage.wait_failed(second, "UnsafeShrinkRejected")
  return {"previous_id": old_id, "used_bytes": used, "over_quota_write": result}


def shared_path(stage):
  relative, first, second = f"{stage.label}-4/data", f"{stage.label}-4a", f"{stage.label}-4b"
  stage.make_dir(relative)
  stage.create_volume(first, relative)
  stage.wait_applied(first)
  old_id = stage.native(relative)[0]
  lines = stage.lines_for(relative, [first, second], [old_id.lstrip("#")])
  if len(lines) != 2:
    raise RuntimeError(f"Expected one projects and one projid line: {lines}")
  stage.create_volume(second, relative)
  stage.wait_failed(second, "EnforcementFailed")
  start = time.monotonic()
  while True:
    if stage.status(first)[0] != "applied" or stage.status(second)[0] != "failed":
      raise RuntimeError(f"Shared path statuses changed: {stage.status(first)}, {stage.status(second)}")
    current = stage.lines_for(relative, [first, second], [old_id.lstrip("#")])
    if current != lines:
      raise RuntimeError(f"Shared path mapping changed: {lines} -> {current}")
    if time.monotonic() - start >= TWO_PASSES_SECONDS:
      break
    time.sleep(2)
  if stage.native(relative)[0] != old_id:
    raise RuntimeError("Shared path project changed")
  return {"id": old_id, "observed_seconds": round(time.monotonic() - start, 3)}


def agent_identity():
  ds = json.loads(run(KUBECTL + ["get", *NAMESPACE, "daemonset/nfs-quota-agent", "-o", "json"]))
  return export_loss.agent_identity(ds["metadata"]["uid"])


def restore(stage):
  errors = []

  def attempt(step):
    try:
      step()
    except (RuntimeError, subprocess.SubprocessError, OSError, KeyError) as error:
      errors.append(str(error))

  selector = f"{LABEL_KEY}={stage.label}"
  attempt(stage.remove_writer)
  for kind in (["pvc", "-n", "default"], ["pv"]):
    attempt(lambda: run(KUBECTL + ["delete", *kind, "-l", selector, "--ignore-not-found",
                                   "--wait=true", "--timeout=60s"], timeout=70))
  for number in range(1, 5):
    parent = stage.path(f"{stage.label}-{number}")
    if stage.fs == "btrfs":
      try:
        run(stage.sudo + ["test", "-d", f"{parent}/data"])
      except subprocess.CalledProcessError:
        pass
      else:
        attempt(lambda: stage.remove_dir(f"{stage.label}-{number}/data"))
    attempt(lambda: run(stage.sudo + ["rm", "-rf", parent]))
  # Stage E starts from an applied pv-e2e.
  attempt(lambda: stage.wait_applied(BASE_PV))
  attempt(lambda: stage.native(BASE_DIR))
  if errors:
    raise RuntimeError(f"Stage D7 restore failed: {errors}")


def measure(fs, export, gateway, manifests, cluster, server):
  stage = Stage(fs, export, gateway, manifests, f"path-{uuid.uuid4().hex[:8]}")
  scenarios = [recreated_directory, retained_data]
  # btrfs limits belong to the subvolume: there is no mapping to refuse or keep.
  skipped = []
  if fs == "btrfs":
    skipped = ["smaller_volume", "shared_path", "mapping_files", "per_entry_project_ids"]
  else:
    scenarios += [smaller_volume, shared_path]
  identity = agent_identity()
  stage.pod = identity[0]
  stage.wait_applied(BASE_PV)
  results, seconds = {}, {}
  try:
    for scenario in scenarios:
      start = time.monotonic()
      print(f"D7 scenario: {scenario.__name__}", flush=True)
      results[scenario.__name__] = scenario(stage)
      seconds[scenario.__name__] = round(time.monotonic() - start, 3)
    if agent_identity() != identity:
      raise RuntimeError("Agent was replaced or restarted during D7")
  finally:
    restore(stage)

  result = {"fs": fs, "cluster": cluster, "nfs_server": server, "scenarios": results,
            "scenario_seconds": seconds, "skipped": skipped}
  print("BEGIN E2E PATH REUSE JSON", flush=True)
  print(json.dumps(result, indent=2), flush=True)
  print("END E2E PATH REUSE JSON", flush=True)


if __name__ == "__main__":
  signal.signal(signal.SIGTERM, export_loss.terminate)
  measure(*sys.argv[1:])

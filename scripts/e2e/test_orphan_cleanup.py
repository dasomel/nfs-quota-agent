"""Offline checks for D5 log parsing, live/orphan assertions and restoration."""

import contextlib
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import unittest
from unittest.mock import patch

SPEC = importlib.util.spec_from_file_location(
  "orphan_cleanup", Path(__file__).with_name("measure-orphan-cleanup.py"))
orphan_cleanup = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(orphan_cleanup)

START = 1_000_000.0


def log_line(offset, text, level="INFO"):
  stamp = orphan_cleanup.datetime.datetime.fromtimestamp(
    START + offset, orphan_cleanup.datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%f")
  return f"{stamp}789Z 2026/12/23 10:00:00 {level} {text}"


class FakeCluster:
  """A clock-driven stand-in for the cluster, export and agent."""

  canary_at = None
  written = False

  def __init__(self, fs, failure):
    self.fs, self.failure = fs, failure
    self.now = 0.0
    self.calls, self.files, self.dirs, self.pvs, self.mappings = [], {}, set(), {}, {}
    self.ids = {"/export/pvc-e2e": 1}
    self.mappings["/export/pvc-e2e"] = ("pv-e2e", 1)
    self.generation, self.mode, self.upgraded = 0, None, 0.0
    self.removed_at = None
    self.rolled_back = False

  def orphan(self):
    return next(p for p in self.ids if p.endswith("/dead"))

  def log(self):
    if self.mode is None:
      return ""
    age = self.now - self.upgraded
    size = 'size="4.0 KB" age=1m'
    lines = [log_line(self.upgraded, "Starting auto-cleanup loop interval=10s")]
    path = self.orphan()
    if self.mode == "dry":
      for tick in (10, 15):
        if age >= tick:
          count = 2 if self.failure == "live-candidate" else 1
          lines.append(log_line(self.upgraded + tick, f"Found orphaned directories count={count}"))
          lines.append(log_line(self.upgraded + tick, f"[DRY-RUN] Would delete orphan path={path} {size}"))
          if self.failure == "dry-removed-log":
            lines.append(log_line(self.upgraded + tick, f"Removed orphan directory path={path} {size}"))
          if self.failure == "dry-removed-dir":
            self.dirs.discard(path)
          if self.failure == "dry-marker":
            self.files["/export/pvc-e2e/userdata/keep"] = "changed"
          if self.failure == "live-would-delete":
            lines.append(log_line(self.upgraded + tick,
                                  f"[DRY-RUN] Would delete orphan path=/export/lost+found {size}"))
      return "\n".join(lines)
    if age >= 10:
      seen = -100 if self.failure == "late-check" else 10
      lines.append(log_line(self.upgraded + seen, "Found orphaned directories count=1"))
      if self.failure == "grace-marker" and self.removed_at is None:
        self.files.pop(f"{path}/marker", None)
    removal = 20 if self.failure == "early-removal" else 70
    if age >= removal and self.failure != "never-removed":
      if self.removed_at is None:
        self.removed_at = self.upgraded + removal
        if self.failure != "still-present":
          self.dirs.discard(path)
        self.files.pop(f"{path}/marker", None)
        if self.failure != "stale-mapping":
          self.mappings.pop(path, None)
        if self.failure == "live-data-lost":
          self.files.pop("/export/pvc-e2e/userdata/keep")
      lines.append(log_line(self.removed_at, f'Removed orphan directory path="{path}" size="4.0 KB"'))
      if self.failure == "remove-error":
        lines.append(log_line(self.removed_at, f"Failed to remove orphan path={path} error=boom", "ERROR"))
      # A scan between the removal and the canary; it proves nothing about it.
      lines.append(log_line(self.removed_at + 0.1, "Found orphaned directories count=1"))
      if self.canary_at is not None and age + self.upgraded >= self.canary_at + 10:
        if self.failure != "no-later-cycle":
          count = 2 if self.failure == "canary-count" else 1
          lines.append(log_line(self.canary_at + 10, f"Found orphaned directories count={count}"))
      if self.written and self.failure == "final-path":
        lines.append(log_line(self.now, "Removed orphan directory path=/export/other"))
      if self.written and self.failure == "final-count":
        lines.append(log_line(self.now, "Found orphaned directories count=2"))
    return "\n".join(lines)

  def run(self, command, **kwargs):
    self.calls.append(command)
    args = [a for a in command if a != "sudo"]
    last = args[-1]
    if args[0] == "helm":
      if args[1] == "rollback":
        self.rolled_back = True
        if self.failure in ("rollback", "body-and-rollback"):
          raise subprocess.CalledProcessError(1, command)
        self.mode = None
      else:
        self.mode = "dry" if "cleanup.dryRun=true" in args else "real"
        if self.failure == "upgrade":
          raise subprocess.CalledProcessError(1, command)
      self.generation += 1
      self.upgraded = self.now
      return ""
    if args[0] == "test":
      if last not in self.dirs:
        raise subprocess.CalledProcessError(1, command)
    elif args[0] == "mkdir":
      self.dirs.add(last)
      if last.endswith("-canary"):
        self.canary_at = self.now
    elif args[0] == "btrfs" and args[1:3] == ["subvolume", "create"]:
      self.dirs.add(last)
    elif args[0] == "btrfs" and args[1:3] == ["qgroup", "show"]:
      return "0/999 0 0 100000000 none"
    elif args[0] in ("xfs_quota", "repquota"):
      return ""
    elif args[0] == "rmdir":
      self.dirs.discard(last)
    elif args[0] == "tee":
      self.files[last] = kwargs["input"]
    elif args[0] == "cat":
      if last not in self.files:
        raise subprocess.CalledProcessError(1, command)
      return self.files[last]
    elif "daemonset/nfs-quota-agent" in args and "get" in args:
      return '{"metadata":{"uid":"ds"}}'
    elif "--dry-run=client" in args:
      return json.dumps({"items": [
        {"kind": "PersistentVolume", "metadata": {}, "spec": {"nfs": {}}},
        {"kind": "PersistentVolumeClaim", "metadata": {}, "spec": {}}]})
    elif "create" in args and last == "-":
      for item in json.loads(kwargs["input"])["items"]:
        if item["kind"] == "PersistentVolume":
          name, path = item["metadata"]["name"], item["spec"]["nfs"]["path"]
          assert path in self.dirs
          self.pvs[name] = path
          self.ids[path] = len(self.ids) + 1
          self.mappings[path] = (name, self.ids[path])
    elif "delete" in args and "pv" in args and "-l" not in args:
      if self.failure == "delete-changes-orphan":
        self.dirs.discard(self.orphan())
    elif "logs" in args:
      return self.log()
    elif last == "/etc/projects":
      return "\n".join(f"{i}:{path}" for path, (_, i) in self.mappings.items())
    elif last == "/etc/projid":
      return "\n".join(f"pv_{name.replace('-', '_')[:32]}:{i}" for name, i in self.mappings.values())
    return ""

  def sleep(self, seconds):
    self.now += seconds


class OrphanCleanupTests(unittest.TestCase):
  def exercise(self, fs="xfs", failure=None):
    cluster = FakeCluster(fs, failure)

    def verify(_fs, export, names, _expected, _sudo, indices=None):
      marker = "0/" if fs == "btrfs" else "#"
      samples = {name: (f"{marker}{cluster.ids[f'{export}/{name}']}", 0) for name in names}
      if (failure == "dry-ids" and cluster.mode == "dry") or (
          failure == "live-ids" and cluster.removed_at is not None):
        samples["pvc-e2e"] = (f"{marker}999", 0)
      if failure == "shared-id":
        samples = {name: (f"{marker}1", 0) for name in names}
      if failure == "mapping-disagrees":
        samples["pvc-e2e"] = (f"{marker}999", 0)
      return samples

    def identity(_ds_uid):
      uid = "uid-0" if failure == "not-replaced" else f"uid-{cluster.generation}"
      restarts = 1 if failure == "restarted" and cluster.written else 0
      return (f"agent-{cluster.generation}", uid, restarts)

    def write(*_args):
      if failure == "write":
        raise RuntimeError("Post-recovery over-quota write did not fail")
      if failure == "sigterm":
        orphan_cleanup.export_loss.terminate(15, None)
      cluster.written = True
      return "EDQUOT"

    write_effect = RuntimeError("original body error") if failure == "body-and-rollback" else write
    output = io.StringIO()
    module = orphan_cleanup.export_loss
    with patch.object(orphan_cleanup, "run", side_effect=cluster.run), \
         patch.object(module, "wait_applied"), \
         patch.object(module, "applied_pvs",
                      return_value=set() if failure == "baseline-pending" else {"pv-e2e"}), \
         patch.object(module, "agent_identity", side_effect=identity), \
         patch.object(module, "prove_nfs_write", side_effect=write_effect), \
         patch.object(orphan_cleanup.recovery.latency, "verify_samples", side_effect=verify), \
         patch.object(orphan_cleanup.time, "monotonic", side_effect=lambda: cluster.now), \
         patch.object(orphan_cleanup.time, "time", side_effect=lambda: START + cluster.now), \
         patch.object(orphan_cleanup.time, "sleep", side_effect=cluster.sleep), \
         contextlib.redirect_stdout(output):
      args = (fs, "/export", "gateway", "scripts/e2e/manifests", "chart.tgz", "kind", "kernel")
      error = None
      try:
        orphan_cleanup.measure(*args)
      except (RuntimeError, subprocess.CalledProcessError, SystemExit) as caught:
        error = caught
    # Every path, successful or not, rolls back and removes the stage's objects.
    self.assertTrue(cluster.rolled_back)
    for command in cluster.calls:
      if command[0] == "helm":
        self.assertIn("--force-conflicts", command)
    rollback = next(i for i, c in enumerate(cluster.calls) if c[:2] == ["helm", "rollback"])
    self.assertEqual(cluster.calls[rollback][2:4], ["nfs-quota-agent", "1"])
    later = cluster.calls[rollback:]
    self.assertEqual(sum("delete" in c and "-l" in c for c in later), 2)
    self.assertTrue(any("-rf" in c for c in later))
    return cluster, error, output.getvalue()

  def test_all_filesystems(self):
    for fs in ("xfs", "ext4", "btrfs"):
      with self.subTest(fs=fs):
        cluster, error, output = self.exercise(fs)
        self.assertIsNone(error)
        result = json.loads(output.split("BEGIN E2E ORPHAN CLEANUP JSON\n")[1].split(
          "END E2E ORPHAN CLEANUP JSON")[0])
        self.assertEqual(result["first_seen_to_removal_seconds"], 60)
        self.assertEqual(result["live_volumes_verified"], 3)
        self.assertEqual(result["live_markers_verified"], 4)
        self.assertEqual(result["orphan_mapping_lines_removed"], None if fs == "btrfs" else True)
        self.assertNotEqual(result["agent_uid_before"], result["agent_uid_after"])
        self.assertIn("rejected after agent replacement", output)
        self.assertEqual(sum(c[-4:-1] == ["btrfs", "subvolume", "delete"] for c in cluster.calls),
                         2 if fs == "btrfs" else 0)

  def test_failed_assertions(self):
    # Native-ID cases use btrfs: elsewhere the mapping comparison fails first.
    for failure, message, fs in (
        ("live-would-delete", "other than the orphan", "xfs"),
        ("live-candidate", "only orphan candidate", "xfs"),
        ("dry-removed-log", "Dry run removed", "xfs"),
        ("dry-removed-dir", "Dry run removed", "xfs"),
        ("dry-marker", "userdata/keep", "xfs"),
        ("dry-ids", "Dry run changed", "btrfs"),
        ("shared-id", "Shared project or qgroup ID", "btrfs"),
        ("mapping-disagrees", "mappings disagree", "xfs"),
        ("baseline-pending", "Baseline PV is not applied", "xfs"),
        ("delete-changes-orphan", "Deleting the PV changed", "xfs"),
        ("grace-marker", "dead/marker", "xfs"),
        ("late-check", "inside its grace period", "xfs"),
        ("early-removal", "grace is", "xfs"),
        ("never-removed", "orphan removal", "xfs"),
        ("still-present", "directory remains", "xfs"),
        ("no-later-cycle", "cycle after the removal", "xfs"),
        ("canary-count", "only orphan candidate", "xfs"),
        ("stale-mapping", "mapping lines remain", "xfs"),
        ("live-data-lost", "userdata/keep", "xfs"),
        ("live-ids", "Live native quota IDs changed", "btrfs"),
        ("remove-error", "reported a failure", "xfs"),
        ("not-replaced", "not replaced", "xfs"),
        ("final-path", "other than the orphan", "xfs"),
        ("final-count", "only orphan candidate", "xfs"),
        ("restarted", "restarted during", "xfs"),
        ("write", "did not fail", "xfs"),
        ("upgrade", "helm", "xfs"),
        ("rollback", "cleanup failed", "xfs"),
        ("sigterm", "143", "xfs")):
      with self.subTest(failure=failure):
        _, error, output = self.exercise(fs, failure)
        self.assertIsNotNone(error)
        self.assertIn(message, str(error))
        self.assertNotIn("BEGIN E2E ORPHAN CLEANUP JSON", output)

  def test_damaged_dry_run_never_enables_deletion(self):
    cluster, error, _ = self.exercise(failure="dry-marker")
    self.assertIn("userdata/keep", str(error))
    self.assertFalse(any("cleanup.dryRun=false" in command for command in cluster.calls))

  def test_cleanup_failure_keeps_original_error(self):
    _, error, _ = self.exercise(failure="body-and-rollback")
    self.assertIn("cleanup failed", str(error))
    self.assertEqual(str(error.__context__), "original body error")

  def test_log_parsing(self):
    log = "\n".join([
      log_line(1.5, "Found orphaned directories count=1"),
      log_line(2, '[DRY-RUN] Would delete orphan path="/export/a b" size="4.0 KB" age=5s'),
      log_line(3, "Failed to remove project metadata for orphan; directory removal will still "
                  "proceed path=/export/x error=boom", "ERROR"),
      log_line(4, "Orphan still in grace period path=/export/y", "DEBUG"),
      "2026-12-23T10:00:00Z 2026/12/23 10:00:00 INFO Removed orphan directory path=/export/z size=0"])
    events = orphan_cleanup.cleanup_events(log)
    self.assertEqual([attrs.get("path") for _, _, attrs in events],
                     [None, "/export/a b", "/export/x", "/export/z"])
    self.assertEqual(events[0][0], START + 1.5)
    with self.assertRaisesRegex(RuntimeError, "reported a failure"):
      orphan_cleanup.assert_only_orphan(events, "/export/a b")
    with self.assertRaisesRegex(RuntimeError, "other than the orphan"):
      orphan_cleanup.assert_only_orphan(events[:2] + events[3:], "/export/a b")

  def test_mapping_leftovers(self):
    for projects, projid in (("7:/other", ""), ("8:/export/x", ""), ("", "pv_dead:8"),
                             ("", "other:7")):
      with self.subTest(projects=projects, projid=projid):
        self.assertTrue(orphan_cleanup.mapping_leftovers(projects, projid, "/export/x", "dead", "7"))
    self.assertEqual(orphan_cleanup.mapping_leftovers("1:/export/y", "pv_y:1", "/export/x",
                                                      "dead", "7"), [])


if __name__ == "__main__":
  unittest.main()

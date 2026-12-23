"""Offline checks for D7 takeover assertions, refusals and restoration."""

import contextlib
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import unittest
from unittest.mock import patch

SPEC = importlib.util.spec_from_file_location(
  "path_reuse", Path(__file__).with_name("measure-path-reuse.py"))
path_reuse = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(path_reuse)

MIB = 1024 * 1024


class FakeCluster:
  """An export, its mapping files and an agent that applies on PV creation."""

  def __init__(self, fs, failure):
    self.fs, self.failure = fs, failure
    self.seen, self.shared_at = set(), None
    self.writer_exists = False
    self.now = 0.0
    self.calls, self.pvs, self.claims, self.writer = [], {}, {}, None
    # path -> {"id", "files": {relative: content}, "limit", "used"}
    self.dirs = {"/export/pvc-e2e": {"id": 1, "files": {}, "limit": 100000000, "used": 0}}
    self.projects, self.projid = {"1": "/export/pvc-e2e"}, {"pv_pv_e2e": "1"}
    self.next_id = 1
    self.pvs["pv-e2e"] = self.make_pv("/export/pvc-e2e", 100000000, "applied", None)

  def make_pv(self, path, size, status, reason):
    return {"path": path, "size": size, "status": status, "reason": reason, "phase": "Bound"}

  def enforced(self, size):
    return size if self.fs == "btrfs" else size // 1024 * 1024

  def apply(self, name, path, size):
    """What the agent does for a new PV."""
    if name.endswith("-4b"):
      self.shared_at = self.now
    directory = self.dirs[path]
    live = [n for n, pv in self.pvs.items() if pv["path"] == path and pv["phase"] == "Bound" and n != name]
    retained = self.failure != "no-takeover"
    if live and self.failure != "double-apply":
      self.pvs[name] = self.make_pv(path, size, "failed",
                                    "ApplyFailed" if self.failure == "shared-reason" else "EnforcementFailed")
      return
    reused = any(pv["path"] == path and n != name for n, pv in self.pvs.items()) or path in self.seen
    if size < directory["used"] and self.failure != "shrinks":
      self.pvs[name] = self.make_pv(path, size, "failed", "UnsafeShrinkRejected")
      if self.failure == "refusal-rewrites":
        self.projid[self.project_name(name)] = "99"
      return
    if reused and not retained:
      self.pvs[name] = self.make_pv(path, size, "failed", "EnforcementFailed")
      return
    old = [i for i, p in self.projects.items() if p == path]
    self.next_id += 1
    new = str(self.next_id)
    if self.failure == "same-id" and old:
      new = old[0]
    for project in old:
      if self.failure != "stale-projects":
        self.projects.pop(project, None)
      if self.failure != "stale-projid" and not (
          self.failure in ("stale-first", "stale-second") and name.endswith(
            "-1b" if self.failure == "stale-first" else "-2b")):
        self.projid = {k: v for k, v in self.projid.items() if v != project}
    self.projects[new] = path
    self.projid[self.project_name(name)] = new
    directory["id"] = int(new)
    if self.failure == "wrong-directory-id" and old:
      directory["id"] = 500
    directory["limit"] = self.enforced(size)
    if self.failure == "content-changed" and reused and directory["files"]:
      directory["files"][".hidden"] = "changed"
    if self.failure == "usage-lost" and reused:
      directory["used"] = 0
    directory["new_id_skips"] = self.failure == "file-keeps-old-id" and reused
    if self.failure == "extra-line" and name.endswith("-4a"):
      self.projid[self.project_name(name[:-1] + "b")] = "97"
    status = "failed" if self.failure == "never-applied" else "applied"
    self.pvs[name] = self.make_pv(path, size, status, None)
    self.seen.add(path)

  @staticmethod
  def project_name(name):
    return "pv_" + name.replace("-", "_")[:32]

  def run(self, command, **kwargs):
    self.calls.append(command)
    args = [a for a in command if a != "sudo"]
    if args[0] == "mkdir" and "-p" not in args or args[:3] == ["btrfs", "subvolume", "create"]:
      self.next_id += 1
      old = self.dirs.get(args[-1])
      self.dirs[args[-1]] = {"id": old["id"] if old else 0, "files": {}, "limit": 0, "used": 0}
      if self.fs == "btrfs":
        self.dirs[args[-1]]["id"] = self.next_id
    elif args[:3] == ["btrfs", "subvolume", "delete"] or args[0] == "rm":
      if self.failure == "rm-fails" and args[-1].endswith("-4"):
        raise subprocess.CalledProcessError(1, command)
      for path in [p for p in self.dirs if p == args[-1] or p.startswith(args[-1] + "/")]:
        self.dirs.pop(path)
    elif args[0] == "test":
      if args[-1] not in self.dirs:
        raise subprocess.CalledProcessError(1, command)
    elif args[0] == "find":
      root = args[1]
      files = self.dirs[root]["files"]
      if "-type" in args:
        return "\n".join(f"{content}  {root}/{name}" for name, content in files.items())
      return "\n".join([root] + [f"{root}/{name}" for name in files])
    elif args[0] == "lsattr":
      path = args[-1]
      root = next(p for p in self.dirs if path == p or path.startswith(p + "/"))
      number = self.dirs[root]["id"]
      if path != root and self.dirs[root].get("new_id_skips"):
        number = 77
      return f"{number} ---P--- {path}"
    elif "daemonset/nfs-quota-agent" in args:
      return '{"metadata":{"uid":"ds"}}'
    elif "--dry-run=client" in args:
      return json.dumps({"items": [
        {"kind": "PersistentVolume", "metadata": {}, "spec": {"nfs": {}, "capacity": {}}},
        {"kind": "PersistentVolumeClaim", "metadata": {}, "spec": {"resources": {"requests": {}}}}]})
    elif "create" in args and args[-1] == "-":
      text = kwargs["input"]
      if "claimName:" in text:
        if self.writer_exists:
          raise subprocess.CalledProcessError(1, command)  # AlreadyExists
        self.writer_exists = True
        self.writer = text.split("claimName:")[1].split()[0]
      else:
        pv, claim = json.loads(text)["items"]
        name = pv["metadata"]["name"]
        size = int(pv["spec"]["capacity"]["storage"])
        assert claim["spec"]["volumeName"] == name
        assert claim["spec"]["resources"]["requests"]["storage"] == str(size)
        self.claims[name] = True
        self.apply(name, pv["spec"]["nfs"]["path"], size)
    elif "delete" in args and "test-writer" in args:
      self.writer_exists = False
    elif "delete" in args and "-l" in args:
      if "pv" in args:
        self.pvs = {"pv-e2e": self.pvs["pv-e2e"]}
      if self.failure == "restore-limit":
        self.dirs["/export/pvc-e2e"]["limit"] = 1
      if self.failure == "restore-base":
        self.pvs["pv-e2e"]["status"] = "failed"
    elif "delete" in args and "pvc" in args:
      name = args[args.index("pvc") + 3]
      if self.failure != "never-released":
        self.pvs[name]["phase"] = "Released"
    elif "delete" in args and "pv" in args:
      self.pvs.pop(args[args.index("pv") + 1])
    elif "get" in args and "pv" in args:
      name = args[args.index("pv") + 1]
      pv = self.pvs[name]
      late = self.shared_at is not None and self.now > self.shared_at + 40
      if self.failure == "first-loses" and name.endswith("-4a") and late:
        pv["status"] = "failed"
      if self.failure == "late-mapping-change" and name.endswith("-4b") and late:
        self.projid[self.project_name(name)] = "98"
      if self.failure == "late-project-change" and name.endswith("-4b") and late:
        self.dirs[pv["path"]]["id"] = 600
      annotations = {"nfs.io/quota-status": pv["status"],
                     "nfs.io/enforced-limit-bytes": "1" if self.failure == "wrong-bytes"
                     and name != "pv-e2e" else str(self.enforced(pv["size"]))}
      if pv["reason"]:
        annotations["nfs.io/quota-status-reason"] = pv["reason"]
      return json.dumps({"metadata": {"annotations": annotations}, "status": {"phase": pv["phase"]}})
    elif args[-1] == "/etc/projects":
      return "\n".join(f"{i}:{path}" for i, path in self.projects.items())
    elif args[-1] == "/etc/projid":
      return "\n".join(f"{name}:{i}" for name, i in self.projid.items())
    elif args[-1] == "/proc/self/mountinfo":
      kind = "ext4" if self.failure == "no-nfs" else "nfs4"
      return f"1 0 0:1 / /mnt/nfs rw - {kind} gateway:/export rw"
    elif "sh" in args:
      return self.write(args[-1])
    return ""

  def write(self, script):
    path = self.pvs[self.writer]["path"]
    directory = self.dirs[path]
    if script == path_reuse.RETAINED_SCRIPT:
      directory["files"] = {"nested": "d", "nested/deeper/data": "a", ".hidden": "b"}
      directory["used"] = 4 * MIB
    elif script == path_reuse.LARGE_SCRIPT:
      directory["files"] = {"large": "l"}
      directory["used"] = 30 * MIB
    else:
      if self.failure == "write-succeeds":
        return "rc=0"
      if self.failure == "other-error":
        return "Input/output error\nrc=1"
      if self.failure == "early-enospc":
        return "No space left on device\nrc=1"
      directory["used"] = directory["limit"]
      if self.failure == "small-limit-used" and self.writer.endswith("-3b"):
        directory["used"] = 10 * MIB
      if self.failure == "refused-changes-id" and self.writer.endswith("-3b"):
        directory["id"] = 600
      if self.failure == "refused-changes-mapping" and self.writer.endswith("-3b"):
        self.projects["600"] = path
      if self.failure == "refused-then-applied" and self.writer.endswith("-3b"):
        self.pvs[self.writer].update(status="applied", reason=None)
      return "Disk quota exceeded\nrc=1"
    return ""

  def verify(self, fs, export, names, expected, _sudo, indices=None):
    directory = self.dirs[f"{export}/{names[0]}"]
    if directory["limit"] != expected and not (
        names[0] == "pvc-e2e" and directory["limit"] == 100000000):
      raise RuntimeError(f"Wrong native hard limit: {directory['limit']} != {expected}")
    marker = "0/" if fs == "btrfs" else "#"
    return {names[0]: (f"{marker}{directory['id']}", directory["used"])}

  def sleep(self, seconds):
    self.now += seconds

class PathReuseTests(unittest.TestCase):
  def exercise(self, fs="xfs", failure=None):
    cluster = FakeCluster(fs, failure)
    identities = iter([("agent", "uid", 0), ("agent", "uid", int(failure == "restarted"))])
    output, error = io.StringIO(), None
    original_sleep = cluster.sleep

    def sleep(seconds):
      original_sleep(seconds)
      if failure == "sigterm" and cluster.now > 10:
        path_reuse.export_loss.terminate(15, None)

    with patch.object(path_reuse, "run", side_effect=cluster.run), \
         patch.object(path_reuse.export_loss, "agent_identity", side_effect=lambda _uid: next(identities)), \
         patch.object(path_reuse.recovery.latency, "verify_samples", side_effect=cluster.verify), \
         patch.object(path_reuse.time, "monotonic", side_effect=lambda: cluster.now), \
         patch.object(path_reuse.time, "sleep", side_effect=sleep), \
         contextlib.redirect_stdout(output):
      try:
        path_reuse.measure(fs, "/export", "gateway", "scripts/e2e/manifests", "kind", "kernel")
      except (RuntimeError, subprocess.CalledProcessError, SystemExit) as caught:
        error = caught
    return cluster, error, output.getvalue()

  def assert_restored(self, cluster):
    self.assertEqual(list(cluster.pvs), ["pv-e2e"])
    self.assertEqual(list(cluster.dirs), ["/export/pvc-e2e"])
    self.assertTrue(any("delete" in c and "test-writer" in c for c in cluster.calls))

  def result(self, output):
    return json.loads(output.split("BEGIN E2E PATH REUSE JSON\n")[1].split("END E2E PATH REUSE JSON")[0])

  def test_mapping_filesystems(self):
    for fs in ("xfs", "ext4"):
      with self.subTest(fs=fs):
        cluster, error, output = self.exercise(fs)
        self.assertIsNone(error)
        result = self.result(output)
        self.assertEqual(sorted(result["scenarios"]), [
          "recreated_directory", "retained_data", "shared_path", "smaller_volume"])
        self.assertEqual(result["skipped"], [])
        self.assertEqual(result["scenarios"]["retained_data"]["entries_with_new_id"], 4)
        self.assertGreaterEqual(result["scenarios"]["shared_path"]["observed_seconds"], 65)
        self.assert_restored(cluster)

  def test_btrfs_runs_the_subvolume_scenarios(self):
    cluster, error, output = self.exercise("btrfs")
    self.assertIsNone(error)
    result = self.result(output)
    self.assertEqual(sorted(result["scenarios"]), ["recreated_directory", "retained_data"])
    self.assertIn("shared_path", result["skipped"])
    # One inside the recreate scenario, one per scenario directory in restore.
    self.assertEqual(sum(c[-4:-1] == ["btrfs", "subvolume", "delete"] for c in cluster.calls), 3)
    self.assertFalse(any("lsattr" in c or "/etc/projects" in c for c in cluster.calls))
    self.assert_restored(cluster)

  def test_failures(self):
    for failure, message in (
        ("no-takeover", "was not applied"),
        ("never-applied", "was not applied"),
        ("same-id", "Stale mapping"),
        ("stale-projects", "exactly once"),
        ("stale-projid", "Stale mapping"),
        ("wrong-directory-id", "is not the one mapped"),
        ("write-succeeds", "did not fail"),
        ("other-error", "Unexpected over-quota write failure"),
        ("early-enospc", "Unexpected over-quota write failure"),
        ("no-nfs", "no NFS mount"),
        ("never-released", "did not become Released"),
        ("file-keeps-old-id", "did not get project"),
        ("usage-lost", "does not include the retained"),
        ("content-changed", "content changed"),
        ("shrinks", "must fail with UnsafeShrinkRejected"),
        ("small-limit-used", "not by the previous limit"),
        ("refused-changes-id", "refused takeover changed"),
        ("refused-then-applied", "was applied but must fail"),
        ("double-apply", "was applied but must fail"),
        ("shared-reason", "did not fail with EnforcementFailed"),
        ("first-loses", "statuses changed"),
        ("late-mapping-change", "mapping changed"),
        ("restarted", "during D7"),
        ("wrong-bytes", "was not applied"),
        ("stale-first", "-1a remains"),
        ("stale-second", "-2a remains"),
        ("extra-line", "one projects and one projid line"),
        ("late-project-change", "Shared path project changed"),
        ("refused-changes-mapping", "refused takeover changed"),
        ("restore-limit", "restore failed"),
        ("rm-fails", "restore failed"),
        ("restore-base", "restore failed"),
        ("sigterm", "143")):
      with self.subTest(failure=failure):
        cluster, error, output = self.exercise(failure=failure)
        self.assertIsNotNone(error)
        self.assertIn(message, str(error))
        self.assertNotIn("BEGIN E2E PATH REUSE JSON", output)
        if failure != "rm-fails":
          self.assert_restored(cluster)

  def test_base_volume_must_be_applied_before_anything_is_created(self):
    with patch.object(FakeCluster, "make_pv", lambda _self, path, size, _status, reason: {
        "path": path, "size": size, "status": "failed", "reason": reason, "phase": "Bound"}):
      cluster, error, _ = self.exercise()
    self.assertIn("pv-e2e was not applied", str(error))
    self.assertEqual(cluster.claims, {})

  def test_writer_requires_the_claim_it_rewrites(self):
    with patch.object(path_reuse, "run", return_value="{}"), \
         patch.object(path_reuse.Path, "read_text", return_value="claimName: other"):
      stage = path_reuse.Stage("xfs", "/export", "gateway", "manifests", "label")
      with self.assertRaisesRegex(RuntimeError, "no longer names pvc-e2e"):
        stage.write("claim", "true")

  def test_restore_failure_keeps_original_error(self):
    cluster = None
    with patch.object(path_reuse, "restore", side_effect=RuntimeError("Stage D7 restore failed")):
      cluster, error, _ = self.exercise(failure="write-succeeds")
    self.assertIn("restore failed", str(error))
    self.assertIn("did not fail", str(error.__context__))


if __name__ == "__main__":
  unittest.main()

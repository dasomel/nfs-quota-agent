"""Offline checks for D6 detection, recovery assertions and restoration."""

import contextlib
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import unittest
from unittest.mock import MagicMock, patch
import urllib.error

SPEC = importlib.util.spec_from_file_location(
  "enforcement_loss", Path(__file__).with_name("measure-enforcement-loss.py"))
enforcement_loss = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(enforcement_loss)


class FakeCluster:
  """A clock-driven stand-in: the agent notices a state change after 30s."""

  def __init__(self, fs, failure):
    self.fs, self.failure = fs, failure
    self.now, self.changed = 0.0, -100.0
    self.enforced, self.limit = True, True
    self.calls = []
    self.writer_done = self.final_done = False

  def noticed(self):
    return self.now - self.changed >= 30

  def agent_enforced(self):
    if self.failure == "undetected":
      return True
    if self.failure == "no-recovery" and self.disables:
      return False
    return self.enforced if self.noticed() else not self.enforced

  disables = 0
  deleted_at = None

  def reason(self, status):
    reason = "LimitsNotEnforced" if status == "failed" else None
    if status == "failed" and (
        self.failure == "no-reason"
        or self.failure == "replacement-reason" and self.deleted_at is not None
        or self.failure == "reason-changes" and self.writer_done and self.deleted_at is None):
      reason = "ApplyFailed"
    if status == "applied" and (
        self.failure == "stale-reason-before" and not self.disables
        or self.failure == "stale-reason-after" and self.disables):
      reason = "LimitsNotEnforced"
    return {} if reason is None else {"nfs.io/quota-status-reason": reason}

  def status(self):
    if self.failure == "replacement-applies" and self.deleted_at is not None and not self.enforced:
      return "applied"
    if self.failure == "status-stays-applied" and not self.enforced:
      return "applied"
    if self.failure == "status-flaps" and self.writer_done and not self.enforced:
      return "applied"
    enforced = self.agent_enforced()
    if enforced:
      self.limit = True  # the agent reapplies
    return "applied" if enforced else "failed"

  def pods(self, _ds_uid):
    uid, restarts = "uid", 0
    if self.disables:
      if (self.failure == "restarted-off" and not self.enforced
          or self.failure == "restarted-on" and self.enforced and self.deleted_at is not None
          or self.failure == "restarted-final" and self.final_done):
        restarts = 1
    ready = self.agent_enforced() or (self.failure == "stays-ready")
    if self.failure == "not-ready-again" and self.disables and self.enforced:
      ready = False
    if self.failure == "no-restart-count":
      restarts = None
    if self.deleted_at is not None:
      if self.failure != "not-replaced":
        uid = "replacement"
      if self.failure == "replacement-loops" and not self.enforced:
        restarts = 1
      # Also still missing just after enforcement returns, while restore waits.
      if self.failure == "replacement-gone" and (not self.enforced or self.now - self.changed < 5):
        return []
      if self.failure == "replaced-again" and self.enforced:
        uid = "third"
    # The old chart probes /ready at startup, so it never passes while unenforced.
    started = not (self.failure == "old-chart" and self.deleted_at is not None and not self.enforced)
    if self.failure == "replacement-ready" and self.deleted_at is not None and not self.enforced:
      ready = True
    return [{"metadata": {"name": "agent", "uid": uid}, "status": {
      "conditions": [{"type": "Ready", "status": "True" if ready else "False"}],
      "containerStatuses": [{"name": "nfs-quota-agent", "restartCount": restarts, "started": started}]}}] * (2 if self.failure == "two-pods" else 1)

  def run(self, command, **kwargs):
    self.calls.append(command)
    args = [a for a in command if a != "sudo"]
    if args[0] == "kubectl" and "delete" in args and "agent" in args:
      self.deleted_at = self.now
      if self.failure == "delete-error":
        raise subprocess.CalledProcessError(1, command)
    off = (args[0] == "quotaoff" or "disable -p" in args or args[:3] == ["btrfs", "quota", "disable"])
    on = (args[0] == "quotaon" or "enable -p" in args or args[:3] == ["btrfs", "quota", "enable"])
    if off:
      self.enforced, self.changed = False, self.now
      self.disables += 1
      if self.fs == "btrfs":
        self.limit = False
      if self.failure == "disable-error":
        raise subprocess.CalledProcessError(1, command)
    elif on:
      if self.failure == "enable-fails":
        raise subprocess.CalledProcessError(1, command)
      if self.enforced and args[0] == "quotaon":
        raise subprocess.CalledProcessError(1, command)
      if self.failure != "enable-silent":
        self.enforced, self.changed = True, self.now
    elif "state -p" in args:
      on_off = "ON" if self.enforced and self.failure != "off-before" else "OFF"
      return f"Project quota state on /export (/dev/loop0)\n  Enforcement: {on_off}"
    elif args[:3] == ["btrfs", "qgroup", "show"]:
      if not self.enforced or self.failure == "off-before":
        raise subprocess.CalledProcessError(1, command)
    elif "daemonset/nfs-quota-agent" in args:
      return '{"metadata":{"uid":"ds"}}'
    elif args[-4:-2] == ["pv", "pv-e2e"]:
      status = self.status()
      return json.dumps({"metadata": {"annotations": {
        **self.reason(status),
        "nfs.io/quota-status": status,
        "nfs.io/enforced-limit-bytes": "1" if self.failure == "wrong-bytes" else
          "100000000" if self.fs == "btrfs" else "99999744"}}})
    elif "events.events.k8s.io" in args:
      new = self.disables and not self.enforced and self.noticed() and self.failure != "no-event"
      return json.dumps({"items": [{"metadata": {"name": n}} for n in ["old"] + ["new"] * bool(new)]})
    elif args[-1] == "/proc/self/mountinfo":
      kind = "ext4" if self.failure == "no-nfs" else "nfs4"
      return f"1 0 0:1 / /mnt/nfs rw - {kind} gateway:/export/pvc-e2e rw"
    elif "sh" in args:
      self.writer_done = True
      return "rc=1" if self.failure == "write-rejected-while-off" else "rc=0"
    elif args[0] == "stat":
      return "1" if self.failure == "short-write" else str(120 * 1024 * 1024)
    return ""

  def verify(self, fs, _export, names, expected, _sudo, indices=None):
    if (not self.limit or self.failure == "no-limit-before"
        or self.failure == "native-missing" and self.writer_done):
      raise RuntimeError("Wrong native hard limit")
    used = expected if self.failure == "usage-stuck" and self.writer_done else 0
    return {names[0]: ("#1", used)}

  def sleep(self, seconds):
    self.now += seconds


class EnforcementLossTests(unittest.TestCase):
  def exercise(self, fs="xfs", failure=None):
    cluster = FakeCluster(fs, failure)

    def ready(_pod):
      if cluster.agent_enforced() or (
          failure == "replacement-probe-ok" and cluster.deleted_at is not None):
        return 200, "ok"
      if failure == "replacement-no-cause" and cluster.deleted_at is not None:
        return 503, "initial sync not complete"
      if failure == "wrong-cause":
        return 503, "quota subsystem not available"
      return (200 if failure == "ready-200" else 503), f"/export: {enforcement_loss.CAUSE}: OFF"

    def final_write(*_args):
      self.assertTrue(cluster.enforced)
      if failure == "final-write":
        raise RuntimeError("Post-recovery over-quota write did not fail")
      if failure == "sigterm":
        enforcement_loss.export_loss.terminate(15, None)
      cluster.final_done = True
      return "EDQUOT"

    output, error = io.StringIO(), None
    with patch.object(enforcement_loss, "run", side_effect=cluster.run), \
         patch.object(enforcement_loss, "ready_response", side_effect=ready), \
         patch.object(enforcement_loss.recovery, "agent_pods", side_effect=cluster.pods), \
         patch.object(enforcement_loss.recovery.latency, "verify_samples", side_effect=cluster.verify), \
         patch.object(enforcement_loss.export_loss, "prove_nfs_write", side_effect=final_write), \
         patch.object(enforcement_loss.time, "monotonic", side_effect=lambda: cluster.now), \
         patch.object(enforcement_loss.time, "sleep", side_effect=cluster.sleep), \
         contextlib.redirect_stdout(output):
      try:
        enforcement_loss.measure(fs, "/export", "scripts/e2e/manifests", "kind", "kernel")
      except (RuntimeError, subprocess.CalledProcessError, SystemExit) as caught:
        error = caught
    return cluster, error, output.getvalue()

  def assert_restored(self, cluster):
    self.assertTrue(cluster.enforced)
    self.assertTrue(cluster.limit)
    last_off = max(i for i, c in enumerate(cluster.calls) if "disable -p" in c or "quotaoff" in c
                   or "disable" in c)
    later = cluster.calls[last_off:]
    self.assertTrue(any("delete" in c and "test-writer" in c for c in later))
    self.assertTrue(any("rm" in c and c[-1].endswith("enforcement-loss-write.bin") for c in later))

  def test_all_filesystems(self):
    for fs, off, on in (
        ("xfs", ["xfs_quota", "-x", "-c", "disable -p", "/export"],
         ["xfs_quota", "-x", "-c", "enable -p", "/export"]),
        ("ext4", ["quotaoff", "-P", "/export"], ["quotaon", "-P", "/export"]),
        ("btrfs", ["btrfs", "quota", "disable", "/export"], ["btrfs", "quota", "enable", "/export"])):
      with self.subTest(fs=fs):
        cluster, error, output = self.exercise(fs)
        self.assertIsNone(error)
        commands = [[a for a in c if a != "sudo"] for c in cluster.calls]
        remove = next(i for i, c in enumerate(commands) if c[:1] == ["rm"])
        self.assertLess(commands.index(off), remove)
        self.assertLess(remove, commands.index(on))
        self.assertFalse(any("limit" in c for c in commands))
        result = json.loads(output.split("BEGIN E2E ENFORCEMENT LOSS JSON\n")[1].split(
          "END E2E ENFORCEMENT LOSS JSON")[0])
        self.assertEqual(sorted(result["disable_to_seconds"]), [
          "agent_not_ready", "failure_event", "ready_names_cause", "status_failed"])
        self.assertEqual(result["enable_to_seconds"], {"status_applied": 30, "agent_ready": 30})
        self.assertEqual(result["unenforced_over_quota_bytes_written"], 125829120)
        self.assertEqual(result["over_quota_write_after_recovery"], "EDQUOT")
        self.assertEqual(result["quota_status_reason_while_off"], "LimitsNotEnforced")
        self.assertEqual(result["replacement_uid_started_unenforced"], "replacement")
        delete = next(i for i, c in enumerate(commands) if "delete" in c and "agent" in c)
        self.assertLess(remove, delete)
        self.assertLess(delete, commands.index(on))
        self.assert_restored(cluster)

  def test_failures(self):
    for failure, message, fs in (
        ("undetected", "not reported within", "xfs"),
        ("status-stays-applied", "not reported within", "xfs"),
        ("stays-ready", "not reported within", "xfs"),
        ("wrong-cause", "not reported within", "xfs"),
        ("ready-200", "not reported within", "xfs"),
        ("no-event", "not reported within", "xfs"),
        ("restarted-off", "replaced or restarted while enforcement", "xfs"),
        ("write-rejected-while-off", "although enforcement was turned off", "xfs"),
        ("no-nfs", "no NFS mount", "xfs"),
        ("short-write", "incomplete on the server", "xfs"),
        ("status-flaps", "claimed applied again", "xfs"),
        ("no-recovery", 'restore failed: ["Agent did not recover', "xfs"),
        ("not-ready-again", 'restore failed: ["Agent did not recover', "xfs"),
        ("restarted-on", "replaced or restarted:", "xfs"),
        ("old-chart", "No started replacement", "xfs"),
        ("not-replaced", "No started replacement", "xfs"),
        ("replacement-gone", "No started replacement", "xfs"),
        ("replacement-no-cause", "No started replacement", "xfs"),
        ("replacement-loops", "Replacement agent restarted", "xfs"),
        ("replacement-ready", "is Ready although", "xfs"),
        ("replacement-probe-ok", "/ready succeeds", "xfs"),
        ("replacement-applies", "during the replacement", "btrfs"),
        ("replaced-again", "replaced or restarted:", "xfs"),
        ("delete-error", "delete", "xfs"),
        ("no-reason", "not reported within", "xfs"),
        ("replacement-reason", "during the replacement", "xfs"),
        ("reason-changes", "lost its reason", "xfs"),
        ("stale-reason-after", "did not recover", "xfs"),
        ("usage-stuck", "usage did not drop", "xfs"),
        ("native-missing", "restore failed: ['Wrong native hard limit", "btrfs"),
        ("final-write", "did not fail", "xfs"),
        ("restarted-final", "during the final write", "xfs"),
        ("enable-fails", "restore failed", "xfs"),
        ("enable-silent", "Enforcement is still off", "xfs"),
        ("disable-error", "disable", "xfs"),
        ("sigterm", "143", "ext4")):
      with self.subTest(failure=failure):
        cluster, error, output = self.exercise(fs, failure)
        self.assertIsNotNone(error)
        self.assertIn(message, str(error))
        self.assertNotIn("BEGIN E2E ENFORCEMENT LOSS JSON", output)
        if failure not in ("enable-fails", "enable-silent", "native-missing"):
          self.assert_restored(cluster)

  def test_preconditions_change_nothing(self):
    for failure, message in (("off-before", "already off"), ("wrong-bytes", "did not recover"),
                             ("two-pods", "exactly one agent pod"),
                             ("stale-reason-before", "did not recover"),
                             ("no-restart-count", "restart count unavailable"),
                             ("no-limit-before", "native hard limit")):
      for fs in ("xfs", "btrfs"):
        with self.subTest(failure=failure, fs=fs):
          cluster, error, _ = self.exercise(fs, failure)
          self.assertIn(message, str(error))
          self.assertEqual(cluster.disables, 0)

  def test_restore_failure_keeps_original_error(self):
    _, error, _ = self.exercise(failure="enable-fails")
    self.assertIn("restore failed", str(error))
    self.assertIn("enable -p", str(error.__context__))

  def test_ready_response_reads_a_503_body(self):
    forward = MagicMock()
    forward.stdout.readline.return_value = "Forwarding from 127.0.0.1:4567 -> 9090\n"
    failure = urllib.error.HTTPError("u", 503, "unavailable", {}, io.BytesIO(b"cause"))
    with patch.object(enforcement_loss.subprocess, "Popen", return_value=forward), \
         patch.object(enforcement_loss.select, "select", return_value=([forward.stdout], [], [])), \
         patch.object(enforcement_loss.urllib.request, "urlopen", side_effect=failure) as urlopen:
      self.assertEqual(enforcement_loss.ready_response("agent"), (503, "cause"))
    self.assertEqual(urlopen.call_args.args[0], "http://127.0.0.1:4567/ready")
    forward.kill.assert_called_once()

  def test_ready_response_rejects_a_dead_port_forward(self):
    for readable, line, message in ((False, "", "did not start"), (True, "error: x\n", "Unexpected")):
      with self.subTest(message=message):
        forward = MagicMock()
        forward.stdout.readline.return_value = line
        with patch.object(enforcement_loss.subprocess, "Popen", return_value=forward), \
             patch.object(enforcement_loss.select, "select",
                          return_value=([forward.stdout] if readable else [], [], [])), \
             self.assertRaisesRegex(RuntimeError, message):
          enforcement_loss.ready_response("agent")
        forward.kill.assert_called_once()


if __name__ == "__main__":
  unittest.main()

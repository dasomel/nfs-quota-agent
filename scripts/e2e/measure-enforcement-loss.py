#!/usr/bin/env python3
"""D6: kernel enforcement is turned off under the running agent, then on again."""

import importlib.util
import json
import os
from pathlib import Path
import re
import select
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.request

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
CAUSE = "project quota limits are not enforced"
REASON = "LimitsNotEnforced"
WRITE_BYTES = 120 * 1024 * 1024
# D1: one 30s sync interval (chart default), three 10s readiness failures and
# margin. Cost: a slow failure; escape: raise it if the chart's values grow.
WAIT_SECONDS = 150


def enforcement_command(fs, export, enabled):
  if fs == "xfs":
    return ["xfs_quota", "-x", "-c", f"{'enable' if enabled else 'disable'} -p", export]
  if fs == "ext4":
    return ["quotaon" if enabled else "quotaoff", "-P", export]
  return ["btrfs", "quota", "enable" if enabled else "disable", export]


def host_enforced(fs, export, sudo):
  # xfs_quota exits 0 on errors too, so only the reported state counts.
  if fs == "btrfs":
    try:
      run(sudo + ["btrfs", "qgroup", "show", export])
    except subprocess.CalledProcessError:
      return False
    return True
  state = run(sudo + ["xfs_quota", "-x", "-f", "-c", "state -p", export])
  return "Enforcement: ON" in state


def enable_enforcement(fs, export, sudo):
  try:
    run(sudo + enforcement_command(fs, export, True))
  except subprocess.CalledProcessError:
    # quotaon refuses when already on; the state check below decides.
    if not host_enforced(fs, export, sudo):
      raise
  if fs == "btrfs":
    run(sudo + ["btrfs", "quota", "rescan", "-W", export], timeout=120)
  if not host_enforced(fs, export, sudo):
    raise RuntimeError(f"Enforcement is still off on {export}")


def pv_status():
  annotations = json.loads(run(KUBECTL + ["get", "pv", BASE_PV, "-o", "json"]))["metadata"].get(
    "annotations", {})
  return (annotations.get("nfs.io/quota-status"), annotations.get("nfs.io/quota-status-reason"),
          annotations.get("nfs.io/enforced-limit-bytes"))


def agent_state(ds_uid):
  pods = recovery.agent_pods(ds_uid)
  if len(pods) != 1:
    raise RuntimeError(f"D6 requires exactly one agent pod, found {len(pods)}")
  pod = pods[0]
  return ((pod["metadata"]["name"], pod["metadata"]["uid"],
           recovery.container_status(pod)["restart_count"]), bool(recovery.ready(pod)))


def apply_failed_events():
  selector = f"regarding.kind=PersistentVolume,regarding.name={BASE_PV},reason=QuotaApplyFailed"
  data = json.loads(run(KUBECTL + ["get", "events.events.k8s.io", "-n", "default",
                                   "--field-selector", selector, "-o", "json"]))
  return {item["metadata"]["name"] for item in data["items"]}


def ready_response(pod):
  # D2: port-forward, because kubectl get --raw and the image's wget both drop
  # the body of a 503. Cost: one process per read; escape: none.
  forward = subprocess.Popen(["kubectl", "port-forward", *NAMESPACE, f"pod/{pod}", ":9090"],
                             stdout=subprocess.PIPE, text=True)
  try:
    if not select.select([forward.stdout], [], [], 20)[0]:
      raise RuntimeError("kubectl port-forward did not start")
    line = forward.stdout.readline()
    port = re.search(r"127\.0\.0\.1:(\d+)", line)
    if not port:
      raise RuntimeError(f"Unexpected kubectl port-forward output: {line!r}")
    try:
      with urllib.request.urlopen(f"http://127.0.0.1:{port[1]}/ready", timeout=10) as response:
        return response.status, response.read().decode()
    except urllib.error.HTTPError as error:
      return error.code, error.read().decode()
  finally:
    forward.kill()
    forward.wait()


def agent_log_tail(pod):
  try:
    return run(KUBECTL + ["logs", *NAMESPACE, pod, "-c", "nfs-quota-agent", "--tail=30"])
  except subprocess.SubprocessError as error:
    return f"unavailable: {error}"


def wait_detected(ds_uid, identity, known_events, start):
  deadline = start + WAIT_SECONDS
  seen, status, body = {}, None, None
  while time.monotonic() < deadline:
    current, is_ready = agent_state(ds_uid)
    if current != identity:
      raise RuntimeError(f"Agent was replaced or restarted while enforcement was off: {current}")
    status = pv_status()[:2]
    # /ready is read every time: the pod's Ready condition lags it by the probe threshold.
    code, body = ready_response(identity[0])
    conditions = {"status_failed": status == ("failed", REASON), "agent_not_ready": not is_ready,
                  "failure_event": bool(apply_failed_events() - known_events),
                  "ready_names_cause": code == 503 and CAUSE in body}
    for name, met in conditions.items():
      if met:
        seen.setdefault(name, round(time.monotonic() - start, 3))
    if all(conditions.values()):
      return seen, body.strip()
    time.sleep(recovery.POLL_SECONDS)
  raise RuntimeError(f"Enforcement loss not reported within {WAIT_SECONDS}s: seen={seen}, "
                     f"status={status}, /ready={body!r}; agent log tail:\n{agent_log_tail(identity[0])}")


def wait_replacement_unenforced(ds_uid, old_uid, start):
  # A replacement started while enforcement is off must pass its startup probe and
  # stay un-Ready. A startup probe on /ready never passes: the kubelet restart
  # loops it after 5 minutes, beyond this wait.
  deadline = start + WAIT_SECONDS
  seen = None
  while time.monotonic() < deadline:
    status = pv_status()[:2]
    if status != ("failed", REASON):
      raise RuntimeError(f"PV left failed during the replacement while enforcement was off: {status}")
    pods = recovery.agent_pods(ds_uid)
    if len(pods) == 1 and pods[0]["metadata"]["uid"] != old_uid:
      pod = pods[0]
      container = next((c for c in pod.get("status", {}).get("containerStatuses", [])
                        if c["name"] == "nfs-quota-agent"), {})
      seen = {key: container.get(key) for key in ("started", "restartCount")}
      if container.get("restartCount"):
        raise RuntimeError(f"Replacement agent restarted while enforcement was off: {seen}")
      if recovery.ready(pod):
        raise RuntimeError("Replacement agent is Ready although enforcement is off")
      if container.get("started") is True and container.get("restartCount") == 0:
        code, body = ready_response(pod["metadata"]["name"])
        if code == 200:
          raise RuntimeError(f"Replacement agent /ready succeeds although enforcement is off: {body!r}")
        if CAUSE in body:
          identity = (pod["metadata"]["name"], pod["metadata"]["uid"], 0)
          return identity, round(time.monotonic() - start, 3)
    time.sleep(recovery.POLL_SECONDS)
  raise RuntimeError(f"No started replacement agent naming the cause within {WAIT_SECONDS}s: {seen}")


def wait_recovered(ds_uid, expected, start):
  deadline = start + WAIT_SECONDS
  seen, state, problem = {}, None, None
  while time.monotonic() < deadline:
    try:
      identity, is_ready = agent_state(ds_uid)
    except RuntimeError as error:
      # A restore may find the pod still being replaced.
      problem = error
      time.sleep(recovery.POLL_SECONDS)
      continue
    state = pv_status()
    conditions = {"status_applied": state == ("applied", None, str(expected)), "agent_ready": is_ready}
    for name, met in conditions.items():
      if met:
        seen.setdefault(name, round(time.monotonic() - start, 3))
    if all(conditions.values()):
      return seen, identity
    time.sleep(recovery.POLL_SECONDS)
  raise RuntimeError(f"Agent did not recover within {WAIT_SECONDS}s: seen={seen}, PV={state}, "
                     f"pod problem={problem}")


def wait_usage_released(fs, export, expected, sudo):
  # XFS releases a deleted file's blocks from the quota asynchronously.
  deadline = time.monotonic() + 60
  while True:
    run(sudo + ["sync", "-f", export])
    used = recovery.latency.verify_samples(fs, export, [BASE_DIR], expected, sudo)[BASE_DIR][1]
    if used + 2 * export_loss.BLOCK_BYTES < expected:
      return used
    if time.monotonic() >= deadline:
      raise RuntimeError(f"Quota usage did not drop after deleting the test file: {used}")
    time.sleep(recovery.POLL_SECONDS)


def remove_writer(export, sudo):
  try:
    run(["kubectl", "delete", "pod", WRITER, "--ignore-not-found", "--timeout=120s"], timeout=130)
  finally:
    run(sudo + ["rm", "-f", f"{export}/{BASE_DIR}/enforcement-loss-write.bin"])


def prove_unenforced_write(export, sudo, manifests):
  prefix = ["kubectl", "exec", WRITER, "--"]
  filename = "enforcement-loss-write.bin"
  try:
    run(KUBECTL + ["create", "-f", str(Path(manifests, "test-writer.yaml"))])
    run(["kubectl", "wait", "--for=condition=Ready", f"pod/{WRITER}", "--timeout=120s"],
        timeout=130)
    if not re.search(r" /mnt/nfs .* - nfs4? ", run(prefix + ["cat", "/proc/self/mountinfo"])):
      raise RuntimeError("Writer has no NFS mount")
    output = run(prefix + ["sh", "-c",
                 'dd if=/dev/zero "of=$1" bs=1M count=120 conv=fsync 2>&1; echo rc=$?',
                 "sh", f"/mnt/nfs/{filename}"], timeout=120)
    print(output, flush=True)
    if not re.search(r"^rc=0$", output, re.MULTILINE):
      raise RuntimeError("Over-quota write failed although enforcement was turned off")
    size = int(run(sudo + ["stat", "-c", "%s", f"{export}/{BASE_DIR}/{filename}"]))
    if size != WRITE_BYTES:
      raise RuntimeError(f"Over-quota write is incomplete on the server: {size}")
    return size
  finally:
    remove_writer(export, sudo)


def restore(fs, export, ds_uid, expected, sudo):
  errors = []
  # Every step runs even after a failure; enforcement comes before the wait.
  for step in (lambda: remove_writer(export, sudo),
               lambda: enable_enforcement(fs, export, sudo),
               lambda: wait_recovered(ds_uid, expected, time.monotonic()),
               # Read-only: on btrfs the limit must come back from the agent.
               lambda: recovery.latency.verify_samples(fs, export, [BASE_DIR], expected, sudo)):
    try:
      step()
    except (RuntimeError, subprocess.SubprocessError, OSError, KeyError, StopIteration) as error:
      errors.append(str(error))
  if errors:
    raise RuntimeError(f"Stage D6 restore failed: {errors}")


def measure(fs, export, manifests, cluster, server):
  sudo = [] if os.geteuid() == 0 else ["sudo"]
  expected = 100000000 if fs == "btrfs" else 99999744
  ds = json.loads(run(KUBECTL + ["get", *NAMESPACE, "daemonset/nfs-quota-agent", "-o", "json"]))
  ds_uid = ds["metadata"]["uid"]
  _, identity = wait_recovered(ds_uid, expected, time.monotonic())
  if identity[2] is None:
    raise RuntimeError("Agent restart count unavailable")
  recovery.latency.verify_samples(fs, export, [BASE_DIR], expected, sudo)
  if not host_enforced(fs, export, sudo):
    raise RuntimeError("Enforcement is already off before D6")
  known_events = apply_failed_events()

  try:
    disabled = time.monotonic()
    run(sudo + enforcement_command(fs, export, False))
    detected, body = wait_detected(ds_uid, identity, known_events, disabled)
    written = prove_unenforced_write(export, sudo, manifests)
    # Still unenforced: the agent must not have gone back to claiming applied.
    if pv_status()[:2] != ("failed", REASON):
      raise RuntimeError("PV claimed applied again or lost its reason while enforcement was off")
    deleted = time.monotonic()
    run(KUBECTL + ["delete", "pod", identity[0], *NAMESPACE, "--wait=false"])
    replacement, started_seconds = wait_replacement_unenforced(ds_uid, identity[1], deleted)
    enabled = time.monotonic()
    enable_enforcement(fs, export, sudo)
    recovered, after = wait_recovered(ds_uid, expected, enabled)
    if after != replacement:
      raise RuntimeError(f"Agent was replaced or restarted: {replacement} -> {after}")
    wait_usage_released(fs, export, expected, sudo)
    write_result = export_loss.prove_nfs_write(fs, export, expected, sudo, manifests)
    if agent_state(ds_uid)[0] != replacement:
      raise RuntimeError("Agent was replaced or restarted during the final write")
  finally:
    restore(fs, export, ds_uid, expected, sudo)

  result = {
    "fs": fs, "cluster": cluster, "nfs_server": server,
    "agent_uid": identity[1], "agent_restart_count": identity[2],
    "replacement_uid_started_unenforced": replacement[1],
    "delete_to_replacement_started_seconds": started_seconds,
    "disable_to_seconds": detected, "ready_body": body, "quota_status_reason_while_off": REASON,
    "unenforced_over_quota_bytes_written": written,
    "enable_to_seconds": recovered,
    "over_quota_write_after_recovery": write_result,
  }
  print("BEGIN E2E ENFORCEMENT LOSS JSON", flush=True)
  print(json.dumps(result, indent=2), flush=True)
  print("END E2E ENFORCEMENT LOSS JSON", flush=True)


if __name__ == "__main__":
  signal.signal(signal.SIGTERM, export_loss.terminate)
  measure(*sys.argv[1:])

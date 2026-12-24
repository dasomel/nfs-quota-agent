# Troubleshooting

English | [한국어](troubleshooting_ko.md)

From the reason on a PV to its cause, the command that confirms it, and the fix. The normative table of statuses and reasons is in the [integration contract](integration-contract.md#reasons-for-failed). Every "Confirm" command only reads; "Fix" steps may change the cluster or the host.

## Start here

Set these once. The namespace and pod names are those of a Helm release called `nfs-quota-agent`; with several NFS server nodes pick the pod on the node that holds the volume (`kubectl -n $NS get pod -o wide`).

```bash
NS=nfs-quota-agent
POD=$(kubectl -n $NS get pod -l app.kubernetes.io/name=nfs-quota-agent -o jsonpath='{.items[0].metadata.name}')
PV=<pv-name>   # the PV of a claim: kubectl get pvc <claim> -n <namespace> -o jsonpath='{.spec.volumeName}'
```

For commands run on the NFS server node (host commands):

```bash
EXPORT=/srv/nfs/k8s                        # the export directory on the node (chart value nfsExport.hostPath)
MNT=$(findmnt -no TARGET -T "$EXPORT")     # its mount point
DIR=$EXPORT/<directory-of-the-volume>
```

Read the status and the reason:

```bash
kubectl get pv $PV -o jsonpath='{.metadata.annotations.nfs\.io/quota-status}{"\t"}{.metadata.annotations.nfs\.io/quota-status-reason}{"\t"}{.metadata.annotations.nfs\.io/enforced-limit-bytes}{"\n"}'
# all PVs
kubectl get pv -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.nfs\.io/quota-status}{"\t"}{.metadata.annotations.nfs\.io/quota-status-reason}{"\n"}{end}'
# the path and type of the volume
kubectl get pv $PV -o jsonpath='{.status.phase}{"\t"}{.spec.nfs.path}{.spec.csi.volumeAttributes}{"\t"}{.spec.capacity.storage}{"\n"}'
# the agent's log lines about it, and its Events (only with events.enabled)
kubectl -n $NS logs $POD | grep -F "$PV"
kubectl get events -n default --field-selector involvedObject.name=$PV
```

`nfs.io/quota-status` is `applied`, `failed` or absent. `nfs.io/quota-status-reason` is set only while it is `failed`; an unknown or missing reason is read as [`EnforcementFailed`](#enforcementfailed). The same reason shows in:

| Where | How |
|---|---|
| Dashboard (`webUI.enabled`) | `kubectl -n $NS port-forward svc/nfs-quota-agent 8080:8080`, then `http://localhost:8080`. See the [web UI guide](web-ui.md) |
| CLI, in the agent pod | `kubectl exec -n $NS $POD -- /nfs-quota-agent status --path=/export --nfs-server-path=<config.nfsServerPath> --all` shows `FAILED <reason>`; add `--format=json` for `quotas[].quotaStatusReason` |
| Metric | `nfs_quota_agent_pv_status{status="failed",reason="..."}`: `kubectl -n $NS port-forward pod/$POD 9090:9090`, then `curl -s http://localhost:9090/metrics \| grep nfs_quota_agent_pv_status` |
| Alerts (`metrics.prometheusRule.enabled`) | [`NFSQuotaPVFailed`](#nfsquotapvfailed) carries the reason as its `reason` label |
| `QuotaPolicy` status (`quotaPolicy.singleWriter`) | `kubectl get quotapolicy -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\t"}{.status.failingClaims}{"\n"}{end}'` |

The agent retries by itself in two ways: a failed apply from a PV change is retried with a growing delay up to 30 seconds (not for every reason, see each section), and every `config.syncInterval` (30s by default) a full sync looks at all PVs again. A successful apply sets the status to `applied` and removes the reason. The annotations stay while the agent is down or after it is uninstalled.

## Status reasons

Each section says what `limitInForce` the dashboard uses (`none`, `previous` or `unknown`). `previous` means the limit set before stays, if there was one.

- [`LimitsNotEnforced`](#limitsnotenforced)
- [`UnsafeShrinkRejected`](#unsafeshrinkrejected)
- [`EnforcementFailed`](#enforcementfailed)
- [`FilesystemUnavailable`](#filesystemunavailable)
- [`UnsafePath`](#unsafepath)
- [`PathOverlap`](#pathoverlap)
- [`PolicyUnavailable`](#policyunavailable)
- [`ProjectIDExhausted`](#projectidexhausted)
- [`StorageClassBindingPathFallbackRejected`](#storageclassbindingpathfallbackrejected)
- [`HAStandby`](#hastandby)

### LimitsNotEnforced

#### Meaning

The filesystem has no quota, or accepts limits without enforcing them. The agent applies nothing while this holds, and is not Ready.

`limitInForce`: `none`

#### Likely causes

From the agent's check (`xfs_quota state -p` on XFS and ext4, `btrfs qgroup show` on btrfs):

1. XFS or ext4 is mounted without project quota (`prjquota`), so the check prints no project quota state. `mount -o remount,prjquota` does not turn it on ([README](../README.md#enabling-project-quota)).
2. The state reports `Enforcement: OFF`.
3. btrfs: quotas are not enabled.
4. The mount was fixed on the node while the agent was running: the pod keeps its own mount of the export ([stop the agent first](../README.md#stop-the-agent-first)).
5. ext4 on a minimal or cloud kernel: the `quota_tree` / `quota_v2` modules are missing, so the `prjquota` mount fails and the kernel log reads `ext4_enable_quotas: Failed to enable quota tracking (type=0, err=-3, ino=...)`. The filesystem is not corrupt (source: [AGENTS.md](../AGENTS.md), [README](../README.md#ext4-filesystem)).

#### Confirm

```bash
kubectl -n $NS logs $POD | grep -F "limits are not enforced"
# on the NFS server node
findmnt -T "$EXPORT" -o TARGET,FSTYPE,OPTIONS
sudo xfs_quota -x -f -c 'state -p' "$MNT"   # XFS / ext4: expect "Enforcement: ON"
sudo btrfs qgroup show "$MNT"               # btrfs: fails with "quotas not enabled" if off
modinfo quota_tree && modinfo quota_v2      # ext4: both must be found
sudo dmesg | grep -i quota
```

#### Fix

Follow [Enabling Project Quota](../README.md#enabling-project-quota), after [stopping the agent](../README.md#stop-the-agent-first) if the filesystem has to be unmounted. ext4: `sudo modprobe -a quota_tree quota_v2` (`-a` loads both; without it `quota_v2` is passed as a module parameter); where `modinfo` finds neither on Ubuntu, install `linux-modules-extra-$(uname -r)` (kernels such as `linux-azure-7.0` ship them in the base package). If the ext4 filesystem has the feature and is only mounted without the option, `sudo quotaon -P "$MNT"` works with the agent running. btrfs: `sudo btrfs quota enable "$MNT"`.

#### Retry and clearing

Not retried by the change queue. Every full sync asks again and applies the limits once enforcement is on; the status then becomes `applied`. If enforcement is switched off later, `applied` can remain until the next sync. If the check itself cannot run, the agent keeps the last known state (see [`NFSQuotaEnforcementUnknown`](#nfsquotaenforcementunknown)).

### UnsafeShrinkRejected

#### Meaning

The limit that would be applied is below what the directory holds, or the usage could not be read, so the agent refused to set it.

`limitInForce`: `previous`

#### Likely causes

From the agent's shrink guard:

1. The PV capacity or a `QuotaPolicy` `maxQuota` was lowered below current usage.
2. A directory that already held more than the limit when the agent started, and had no limit yet. Such data is measured by walking the directory.
3. The quota report failed, or has no row for the path, so current usage is unknown.
4. The directory could not be measured: the walk failed, or a large tree did not finish within its time limit (at most one minute, shorter with a short `syncInterval`).
5. A PVC was recreated on the same path with a smaller size than the retained data (XFS / ext4).

XFS and ext4 enforce whole KiB: a request is rounded down before it is compared.

#### Confirm

```bash
kubectl -n $NS logs $POD | grep -F "current usage is unsafe or unknown"
kubectl get pv $PV -o jsonpath='{.spec.capacity.storage}{"\t"}{.metadata.annotations.nfs\.io/enforced-limit-bytes}{"\n"}'
kubectl exec -n $NS $POD -- /nfs-quota-agent audit --pv=$PV --fails-only   # only with audit.enabled
# on the NFS server node
sudo du -sh "$DIR"
sudo xfs_quota -x -c 'report -p -b -h' "$MNT"   # XFS
sudo repquota -P -s "$MNT"                      # ext4
sudo btrfs qgroup show -re "$MNT"               # btrfs
```

#### Fix

Free space in the volume, or ask for more: raise the PV capacity (expand the PVC where the StorageClass allows it, otherwise an administrator changes the PV) or the `QuotaPolicy` bound. If usage cannot be read, fix the report command first (the log names the error). See [data already in the directory](integration-contract.md#data-already-in-the-directory).

#### Retry and clearing

Retried. A refused directory is measured again no sooner than 30 seconds to 5 minutes later, depending on how long the walk took; removed files are noticed that late. A new PV object, another directory at the path or a larger limit that covers the last figure is measured sooner. The status clears when an apply succeeds.

### EnforcementFailed

#### Meaning

Setting the limit or reading it back failed, or something not covered by another reason went wrong. Whether a limit is in force is unknown.

`limitInForce`: `unknown`

#### Likely causes

The log line of the PV names which one:

1. `project identity conflict`: `/etc/projects` or `/etc/projid` already give the path, the project name or the ID to something else, and the agent will not take it over (a custom `nfs.io/project-name`, another bound PV using it, an administrator's project).
2. `failed to add project` without `project identity conflict`: the mapping files could not be updated.
3. `failed to set quota limit` / `failed to initialize project` (XFS), `failed to set quota limit` (ext4), `failed to set btrfs quota limit`: the quota command failed.
4. btrfs: `is not a btrfs subvolume`. The volume directory must be a subvolume and quotas must be enabled.
5. `invalid path` / `invalid projectName`: whitespace, quotes or control characters in the path or name, or a `:` in the project name.
6. `read-back verification failed`: the command succeeded but the report could not be read, has no row, or shows another value. XFS and ext4 round the request down to whole KiB; that alone is not a mismatch.
7. `check path`: the directory could not be inspected (for example an I/O or permission error).

A PV with no NFS path or no storage capacity is only logged and counted in the metric; it gets no annotation.

#### Confirm

```bash
kubectl -n $NS logs $POD | grep -F "$PV"
kubectl exec -n $NS $POD -- /nfs-quota-agent audit --pv=$PV --fails-only   # only with audit.enabled
# on the NFS server node
ls -ld "$DIR"
sudo grep -F "$(basename "$DIR")" /etc/projects
sudo grep pv_ /etc/projid
sudo xfs_quota -x -c 'report -p -h' "$MNT"   # XFS
sudo repquota -P -s "$MNT"                   # ext4
sudo btrfs subvolume show "$DIR"             # btrfs
sudo btrfs qgroup show -re "$MNT"            # btrfs
```

#### Fix

Fix what the log names. For a conflict, either set the same `nfs.io/project-name` on the new PV, or remove the old lines from `/etc/projects` and `/etc/projid`. Read the cautions in [remove the agent's limits](../README.md#remove-all-the-agents-limits-xfs-and-ext4) first: the files are shared with the administrator, the agent does not lock them, and they are mounted into the pod as single files, so edit them in place (`cp` over them, not `sed -i` or `mv`). Unused mappings of deleted PVs can be listed with the [`cleanup` command](../README.md#cleanup-command), which is a dry run by default. btrfs: create the volume as a subvolume.

#### Retry and clearing

Retried with a growing delay up to 30 seconds, and by every full sync. The status clears when an apply and its read-back succeed.

### FilesystemUnavailable

#### Meaning

The directory of a volume this agent had limited is gone, so nothing holds the limit.

`limitInForce`: `none`

#### Likely causes

1. The volume directory was deleted, renamed or moved on the NFS server.
2. With `quotaPolicy.singleWriter`, in the `QuotaPolicy` status only: a policy matches a claim whose directory is not on this node.

A PV whose directory was never seen by the running agent is skipped instead and gets no status ([no status at all](#a-pv-with-no-status-at-all)).

#### Confirm

```bash
kubectl -n $NS logs $POD | grep -F "Directory does not exist"
kubectl exec -n $NS $POD -- ls -ld /export/<directory-of-the-volume>
# on the NFS server node
ls -ld "$DIR"
findmnt -T "$EXPORT"
```

#### Fix

Restore the directory (on btrfs as a subvolume) or delete the PV and PVC if the volume is no longer wanted.

#### Retry and clearing

Looked at again by every full sync; the limit is applied once the directory exists. After an agent restart the annotation keeps saying `failed` while the directory is missing, although the metric no longer counts it.

### UnsafePath

#### Meaning

The PV's path is one the agent never applies a quota to. This refusal sets no limit; one set earlier stays. Why this is refused: [security model](security.md#3-threat-model).

`limitInForce`: `previous`

#### Likely causes

1. A component below the export (`config.nfsBasePath`) is a symbolic link. The base path itself may be one.
2. The path is the export itself.
3. The path contains `..`.
4. The path is a file, not a directory.

#### Confirm

```bash
kubectl -n $NS logs $POD | grep -F "PV path refused"
kubectl get pv $PV -o jsonpath='{.spec.nfs.path}{.spec.csi.volumeAttributes}{"\n"}'
# on the NFS server node: shows each component, links as "l"
namei -l "$DIR"
```

#### Fix

Point the PV at a real directory inside the export: replace the link with a real directory, or create a PV with the right path. A limit set earlier stays until removed ([how](../README.md#remove-all-the-agents-limits-xfs-and-ext4), [btrfs](../README.md#remove-limits-on-btrfs)).

#### Retry and clearing

Not retried by the change queue; every full sync checks again and applies the limit once the path is accepted.

### PathOverlap

#### Meaning

The volume's directory overlaps another volume's. This refusal sets no limit; one set earlier stays and cannot be resized while refused. Why: [security model](security.md#3-threat-model).

`limitInForce`: `previous`

#### Likely causes

1. The directory contains the directory of another Bound PV (including one being deleted), whether or not the agent manages it. A `hostPath` or `local` PV under the server path that exists on this node counts too.
2. The PV's path is not under `config.nfsServerPath`, so it is matched by its last element only, and that lands on a directory another PV names directly.

#### Confirm

```bash
kubectl -n $NS logs $POD | grep -F "PV path refused"      # names the other PV and both paths
kubectl -n $NS logs $POD | grep -F "does not match server path prefix"
kubectl get pv -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.phase}{"\t"}{.spec.nfs.path}{.spec.csi.volumeAttributes}{.spec.local.path}{.spec.hostPath.path}{"\n"}{end}'
```

#### Fix

Give each volume a directory that is not above another's, or correct `config.nfsServerPath`. A PV that names a directory another PV already reached by the basename mapping does not take it over on XFS / ext4: it stays `EnforcementFailed` until you delete or re-point the basename PV. Details: [README](../README.md#pv-is-failed-with-reason-pathoverlap).

#### Retry and clearing

Not retried by the change queue; applied by the next full sync after the overlap is gone.

### PolicyUnavailable

#### Meaning

The agent could not read the `QuotaPolicy` objects or PVC labels that decide this volume, and what it would apply without them differs from the limit in force, or that limit could not be read. It leaves the limit unchanged. Requires `quotaPolicy.enabled`.

`limitInForce`: `previous` (unknown if it could not be read)

#### Likely causes

1. A temporary API server error while listing.
2. The agent's ServiceAccount may not list `quotapolicies` or `persistentvolumeclaims` (the chart grants both only with `quotaPolicy.enabled`).
3. The CRD is not installed or is outdated (`helm upgrade` never updates CRDs).

#### Confirm

```bash
kubectl -n $NS logs $POD | grep -E "Cannot read QuotaPolicy|Failed to list PersistentVolumeClaims|governing policy is unknown"
kubectl get crd quotapolicies.quota.nfs.io
kubectl auth can-i list quotapolicies.quota.nfs.io --as=system:serviceaccount:$NS:nfs-quota-agent
kubectl auth can-i list persistentvolumeclaims --all-namespaces --as=system:serviceaccount:$NS:nfs-quota-agent
```

#### Fix

Restore API access or RBAC (upgrade the release with `quotaPolicy.enabled=true`), or apply the CRD: `kubectl apply -f charts/nfs-quota-agent/crds/`.

#### Retry and clearing

Not retried by the change queue. The next full sync that can list applies the policy and clears the status.

### ProjectIDExhausted

#### Meaning

No free project ID was found for the volume's project name (XFS / ext4).

`limitInForce`: `previous`

#### Likely causes

IDs are derived from a hash of the name, with 4096 probes after a collision. From the agent's code, running out points at damaged or crafted mapping files rather than a full ID space. No Event is emitted for this reason.

#### Confirm

```bash
kubectl -n $NS logs $POD | grep -E "Project ID collision|no available project ID"
kubectl exec -n $NS $POD -- /nfs-quota-agent audit --action=ALLOCATE --fails-only   # only with audit.enabled
# on the NFS server node
sudo wc -l /etc/projects /etc/projid
sudo sort -t: -k2 /etc/projid | less
```

#### Fix

Repair the mapping files, with the cautions in [remove the agent's limits](../README.md#remove-all-the-agents-limits-xfs-and-ext4). Keep a copy of both files and do not change lines you did not identify.

#### Retry and clearing

Retried with a growing delay and by every full sync; it clears when a free ID is found and the apply succeeds.

### StorageClassBindingPathFallbackRejected

#### Meaning

A `QuotaPolicy` restricted by `storageClassNames` governs the volume, but the PV path is not under `config.nfsServerPath`, so the mapping to a local directory would be a guess.

`limitInForce`: `previous`

#### Likely causes

1. `config.nfsServerPath` is not the server path of the exported directory.
2. The PV points outside that directory.

#### Confirm

```bash
kubectl -n $NS logs $POD | grep -F "path mapping used basename fallback"
kubectl get pv $PV -o jsonpath='{.spec.storageClassName}{"\t"}{.spec.nfs.path}{.spec.csi.volumeAttributes}{"\n"}'
kubectl -n $NS get daemonset nfs-quota-agent -o jsonpath='{.spec.template.spec.containers[0].args}{"\n"}'
kubectl get quotapolicy -A -o yaml | grep -B8 -A4 storageClassNames
```

#### Fix

Set `config.nfsServerPath` to the server path of the export and upgrade the release.

#### Retry and clearing

Retried with a growing delay and by every full sync; it clears once the path maps directly.

### HAStandby

#### Meaning

This agent instance is on HA standby and changed nothing. A standby normally writes no PV status; you see the reason in `QuotaPolicy` status, or rarely on a PV when the node turned standby during an apply (from the agent's code).

`limitInForce`: `previous`

#### Likely causes

1. `ha.activeFile` is set and the file is absent on this node, because the external HA tool made the node standby.
2. `ha.activeFile` is a host path that does not exist inside the container, so the instance is always standby.

#### Confirm

```bash
kubectl -n $NS logs $POD | grep -E "HA standby|HA active marker"
kubectl -n $NS get daemonset nfs-quota-agent -o jsonpath='{.spec.template.spec.containers[0].args}{"\n"}'   # --ha-active-file
kubectl exec -n $NS $POD -- ls -l <path-given-to---ha-active-file>
curl -s http://localhost:9090/metrics | grep nfs_quota_agent_ha_active   # after port-forward
```

#### Fix

Check the active instance. Create or remove the marker only through your HA tool; set `ha.activeFile` to a path inside the container ([HA and DR](ha-dr.md)).

#### Retry and clearing

Not retried while standby. When the marker appears the agent runs a full sync.

## Without a reason

### A PV with no status at all

Absent means not processed; treat it as unknown, never as enforced.

| Cause | Confirm |
|---|---|
| The agent is not running on the NFS server node | `kubectl -n $NS get pod -o wide`; `kubectl get nodes -l nfs-server=true` |
| The PV is not `Bound`, is not NFS or CSI with driver `config.provisionerName`, or is a native NFS PV without `pv.kubernetes.io/provisioned-by` set to that name (without `config.processAllNFS`) | `kubectl get pv $PV -o yaml` |
| The directory is not on this node (never seen by the running agent) | `ls -ld "$DIR"`; log `Directory does not exist, skipping quota` |
| This instance is HA standby | [`HAStandby`](#hastandby) |
| Not measured yet (a large directory waits for a later sync), or other PVs could not be listed for the overlap check | log `not measured yet` / `cannot check for overlapping PV paths` |
| No NFS path, or no storage capacity | log of the PV |

### A write goes past the limit

On ext4 the kernel does not enforce project hard limits for a writer with `CAP_SYS_RESOURCE` (root), so over an export with `no_root_squash` a root pod writes past its quota; XFS and btrfs enforce it (source: [AGENTS.md](../AGENTS.md), [README](../README.md#check-that-limits-are-enforced)). Confirm with `sudo exportfs -v` on the server. Keep `root_squash` and run tenants as non-root. Otherwise check [`LimitsNotEnforced`](#limitsnotenforced).

### The chart refuses your values

`helm install`, `upgrade` and `template` fail before anything changes. The line naming the key is the one to fix ([values are validated](../README.md#values-are-validated)). Common messages:

| Message | Fix |
|---|---|
| `nodeSelector must not be empty. ...` | Keep a `nodeSelector` that matches only NFS server nodes, and label them |
| `at '/config/processAllNFS': got string, want boolean` | A switch given as the string `"false"` would turn the feature on. Use `--set` (not `--set-string`), or an unquoted `false` in the values file |
| `at '/nfsExport/hostPath': 'data' does not match pattern ...` | Host paths must be absolute |
| `at '/config/syncInterval': got number, want string` | Write a Go duration such as `30s` |

## Alerts

Installed only with `metrics.prometheusRule.enabled`.

### NFSQuotaUsageHigh

A volume has been above 90% of its limit for 5 minutes. See [`QuotaNearLimit`](#quotanearlimit).

### NFSQuotaUsageExceeded

A volume has been at or above its limit for 5 minutes; writes into it are rejected (except root on ext4). See [`QuotaExceeded`](#quotaexceeded).

### NFSQuotaAgentDown

No `nfs_quota_agent_info` series for one minute. Check the pod and its `/ready` body: [If it is not Ready](../README.md#if-it-is-not-ready).

### NFSQuotaPVFailed

PVs are `failed` for longer than two sync intervals (at least 300s). The `reason` label names the section above: [`LimitsNotEnforced`](#limitsnotenforced), [`UnsafeShrinkRejected`](#unsafeshrinkrejected), [`EnforcementFailed`](#enforcementfailed), [`FilesystemUnavailable`](#filesystemunavailable), [`UnsafePath`](#unsafepath), [`PathOverlap`](#pathoverlap), [`PolicyUnavailable`](#policyunavailable), [`ProjectIDExhausted`](#projectidexhausted), [`StorageClassBindingPathFallbackRejected`](#storageclassbindingpathfallbackrejected). It counts what the running agent reached itself.

### NFSQuotaLimitsNotEnforced

The export has had project quota enforcement off for 5 minutes. See [`LimitsNotEnforced`](#limitsnotenforced).

### NFSQuotaEnforcementUnknown

The active agent has had no decided enforcement check. The log says why (`Could not determine whether quota limits are enforced`). On the server run `sudo xfs_quota -x -f -c 'state -p' "$MNT"` (XFS / ext4) or `sudo btrfs qgroup show "$MNT"`. PVs may still read `applied`; if the check reports enforcement off, see [`LimitsNotEnforced`](#limitsnotenforced).

### NFSQuotaSyncStale

No full sync has succeeded for 10 sync intervals by default, or none since the agent started. Statuses are then not refreshed. Check the log for `quota sync failed` and the `/ready` body.

### NFSQuotaUsageSampleStale

No usage sample has completed for the same time, so usage metrics, their alerts and the usage events are out of date: a quota report or a directory walk is hung or slow. A hung command stops sampling until the agent restarts.

### NFSQuotaVerificationFailing

A quota command succeeded but the filesystem did not report the requested limit. The PV is `failed` with [`EnforcementFailed`](#enforcementfailed). Look for `read-back verification failed` in the log, or `audit --action=VERIFY_FAILED` with `audit.enabled`.

## Events

Events are emitted only with `events.enabled`, in namespace `default`; they expire.

### QuotaApplied

Normal: the limit was applied or updated and read back. Nothing to do.

### QuotaApplyFailed

Warning: the apply failed, the path was refused, or limits are not enforced. Read the PV's reason: [`EnforcementFailed`](#enforcementfailed), [`UnsafePath`](#unsafepath), [`PathOverlap`](#pathoverlap), [`LimitsNotEnforced`](#limitsnotenforced).

### QuotaVerificationFailed

Warning: the command succeeded but the read-back disagreed. See [`EnforcementFailed`](#enforcementfailed).

### QuotaShrinkRejected

Warning: see [`UnsafeShrinkRejected`](#unsafeshrinkrejected).

### PolicyClamped

Normal: a `QuotaPolicy` `maxQuota` lowered the limit below the PV capacity. Change the policy if that is not wanted ([precedence](quotapolicy-design.md#3-precedence)).

### PolicyRejected

Warning: see [`StorageClassBindingPathFallbackRejected`](#storageclassbindingpathfallbackrejected).

### QuotaDrifted

Warning: a periodic check for a `QuotaPolicy`-governed volume found the on-disk limit differs from what the agent applied, or has no row. Compare with the report command of your filesystem (see [`EnforcementFailed`](#enforcementfailed)) and find who changed it. The agent does not re-read an unchanged limit otherwise; restart it to apply again.

### UsageAboveLimit

Warning: the limit is in force, but the directory already held more when it was applied, so new writes are expected to fail (on ext4, not for root). Free space or raise the capacity. Written only when a limit is applied or re-applied ([data already in the directory](integration-contract.md#data-already-in-the-directory)).

### QuotaNearLimit

Normal: sampled usage is above 90% of the limit. Free space or raise the capacity. Repeated at most daily.

### QuotaExceeded

Warning: sampled usage is at or above the limit; writes fail. Free space or raise the capacity. Repeated at most daily.

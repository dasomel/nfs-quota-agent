# Troubleshooting

English | [한국어](troubleshooting_ko.md)

From the reason on a PV to its cause, the command that confirms it, and the fix. The normative table of statuses and reasons is in the [integration contract](integration-contract.md#reasons-for-failed). Every "Confirm" command only reads; "Fix" steps may change the cluster or the host.

## Start here

Start with `nfs-quota-agent doctor`: a read-only check of the host and configuration that names the fix ([how to run it](../README.md#check-a-host)).

Set these once. The namespace and pod names are those of a Helm release called `nfs-quota-agent`; with several NFS server nodes pick the pod on the node that holds the volume (`kubectl -n $NS get pod -o wide`).

```bash
NS=nfs-quota-agent
POD=$(kubectl -n $NS get pod -l app.kubernetes.io/name=nfs-quota-agent -o jsonpath='{.items[0].metadata.name}')
PV=<pv-name>   # the PV of a claim: kubectl get pvc <claim> -n <namespace> -o jsonpath='{.spec.volumeName}'
```

For commands run on the NFS server node (host commands), you need the export directory on that node. It is the chart value `nfsExport.hostPath` (default `/data`); read it from the release:

```bash
kubectl -n $NS get daemonset nfs-quota-agent -o jsonpath='{.spec.template.spec.volumes[?(@.name=="nfs-export")].hostPath.path}{"\n"}'
```

```bash
EXPORT=<export-directory-on-the-node>      # the chart value nfsExport.hostPath, read above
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

## Limits could not be read

The dashboard shows **Limit unknown**, `status` / `top` / `report` print `unknown` with a warning, and `nfs_quota_report_available` is `0`. This is not "no quota": the limits on disk may well be in force, but the agent cannot see them. While it lasts, `nfs_quota_warning_count` and `nfs_quota_exceeded_count` have no samples, and a volume whose limit was not read has no `nfs_quota_limit_bytes` or `nfs_quota_used_percent`. So `NFSQuotaUsageHigh` and `NFSQuotaUsageExceeded` cannot fire for it, **ones that were firing resolve**, and the recording rule `namespace:nfs_quota_limit_bytes:sum` disappears or counts only the limits still read. Used sizes of those volumes are apparent file sizes, and no history sample is stored (the trend chart draws a line across the gap).

Causes and what to check:

- **The report command failed**: quota accounting is off (mount options `prjquota`; `btrfs quota enable`), the tool is missing or lacks privilege, or the export is unavailable.
- **The quota tool reported an error** (`report_denied`): it exited successfully without the limits, as `xfs_quota` (`XFS_GETQUOTA: Operation not permitted`) and `repquota` do without the privilege to query quotas, for example `status` run on the host as a normal user. Run it as root. The agent and CLI run the quota tools in the C locale (`LC_ALL=C`), so the host's language settings do not change what is recognised, and tool messages are in English. An XFS export mounted without `prjquota` may print no error; that is the next cause.
- **Project quotas are not enforced** (`not_enforced`, XFS and ext4): the report lists no project and `xfs_quota -x -f -c 'state -p'` says enforcement is off or reports no project quota state, as on an export mounted without `prjquota`. An enforced export with no project yet reads **No quota**, and so does one where the check itself fails. See [LimitsNotEnforced](#limitsnotenforced) for the fix.
- **The limits are recorded for another path** (`path_mismatch`, XFS and ext4): no limit the report lists is under `--path`, and one is for a directory that is there under the same name. The agent writes the paths it sees (`/export/...`) to `/etc/projects`, so this is what `status`, `top` or `report` run on the NFS server node against the host path get. Run them inside the agent pod, or against the path named in the warning if it exists where you are. There is no path translation. One limit under `--path` is enough not to report this, and limits of directories that are not under `--path` by name do not count.
- **The projects or projid file cannot be read**: wrong permissions, a directory or broken mount in place of the file. A missing file is not this: it means no project yet. If only projid is unreadable, limits the report lists by project ID are still shown.
- **The filesystem is not detected or not supported**: the path is not an XFS, ext4 or btrfs mount, or `df -T` failed.

```bash
NS=nfs-quota-agent
POD=$(kubectl get pod -n $NS -l app.kubernetes.io/name=nfs-quota-agent -o name | head -1)
kubectl exec -n $NS $POD -- /nfs-quota-agent status --path=/export --all   # the warning line names the cause
kubectl logs -n $NS $POD | grep 'Quota limits'   # logged when the state changes, with the cause
# on the NFS server node
xfs_quota -x -c 'report -p -b' <export>      # XFS
repquota -P <export>                         # ext4
btrfs qgroup show -re <export>               # btrfs
ls -l /etc/projects /etc/projid
```

The notice clears by itself at the next refresh after the report can be read. The log lines come from the usage sampler, which runs while the metrics endpoint is on.

With `metrics.prometheusRule.enabled` the chart alerts on this state: [`NFSQuotaLimitsUnknown`](#nfsquotalimitsunknown).

## PV information could not be read

The dashboard says that PV information could not be read. Directories, usage and limits stay current; PV, claim, namespace and apply status are the earlier ones, marked **as of** their time, or **PV unknown** where there are none; `/api/quotas` rows and `status --format=json` rows carry `pvKnown: false`, and `status` prints `cannot list PersistentVolumes`. This is not "no PV" and not "nothing failed": apply status is unknown, failed volumes without a directory are not in the answer (a dashboard that was already open keeps the ones it had, **as of** their time), and the Orphans tab reports the failed scan: a list it already shows stays, marked not current, with selection, **Delete Selected** and **Clean Up** off until it can be refreshed. A deletion refused with `scan_failed` removed nothing.

Causes:

- **RBAC**: the ServiceAccount (or the user of `--kubeconfig`) may not `list persistentvolumes`.
- **The API server is down or unreachable** from the pod or host.
- **Timeout**: no answer within 5 seconds (large cluster, slow API server), or the browser request ended first.

```bash
NS=nfs-quota-agent
kubectl auth can-i list persistentvolumes --as=system:serviceaccount:$NS:nfs-quota-agent
kubectl get --raw=/readyz
time kubectl get pv -o name | wc -l
kubectl -n $NS logs -l app.kubernetes.io/name=nfs-quota-agent --tail=200 | grep -F 'Failed to list PVs'
```

It clears by itself at the next refresh after the list succeeds (a failed list is remembered for 2 seconds).

## Policy could not be read

The Policies tab shows that policies or violations could not be loaded (`/api/policies`, `/api/violations` answer `500`) and keeps the previous rows marked not current. This is not "no policy" and not "no violations". The agent logs `Failed to get namespace policy for LimitRangeConflict check`; when the LimitRanges are what could not be read, a `QuotaPolicy` keeps its previous `LimitRangeConflict` condition, and one that had none gets none yet.

Causes:

- **RBAC**: `list limitranges`, `list resourcequotas`, `list`/`get namespaces` or, for violations, `list persistentvolumes` is missing. The chart's ClusterRole grants all of these.
- **The API server is down or unreachable.**
- **Timeout** or a request that ended early.

```bash
NS=nfs-quota-agent
SA=system:serviceaccount:$NS:nfs-quota-agent
kubectl auth can-i list limitranges --all-namespaces --as=$SA
kubectl auth can-i list resourcequotas --all-namespaces --as=$SA
kubectl auth can-i get namespaces --as=$SA
kubectl auth can-i list namespaces --as=$SA
kubectl get --raw=/readyz
```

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
sudo xfs_quota -x -f -c 'state -p' "$MNT"   # XFS / ext4: expect "Enforcement: ON" under "Project quota state"
sudo btrfs qgroup show "$MNT"               # btrfs: fails with "quotas not enabled" if off
sudo dmesg | grep -i quota
```

In the `state -p` output the line that matters is `Enforcement: ON` under `Project quota state on ...`; `Accounting: ON` above it is not enough. The agent runs this command for ext4 too ([`enforcement.go`](../internal/quota/enforcement.go)).

For **ext4 exports only**, check the kernel modules. On an XFS or btrfs host `Module quota_tree not found` says nothing about the problem.

```bash
modinfo quota_tree && modinfo quota_v2      # ext4 only: both must be found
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
3. The quota report failed, or has no row for the path, so current usage is unknown. A limit the agent applied loses its row when its mapping line is removed (XFS / ext4): the full sync [writes the line back](#enforcementfailed) and then judges the request by the usage the kernel reports.
4. The directory could not be measured: the walk failed, or a large tree did not finish within its time limit (at most one minute, shorter with a short `syncInterval`).
5. A PVC was recreated on the same path with a smaller size than the retained data (XFS / ext4). When the agent was about to take over the old mapping, the log says `already holds ... more than the ... requested`.
6. Nothing was found to be too large: the directory is **not measured yet**. A PV that said `applied` turns `UnsafeShrinkRejected` when its directory must be measured before the limit is applied and this full sync's time for measuring is spent. The log line is `Failed to ensure quota for PV`, its error containing `not measured yet: this sync pass's walk time is spent, a later pass measures it`; the `current usage is unsafe or unknown` line does not appear for it. It resolves by itself once the directory is measured and fits the limit. The measurements of one full sync share one time budget (at most one minute, shorter with a short `syncInterval`) and waiting directories are served in the order they arrived, so with many of them it takes several syncs.
7. The report row for the path is not known to be the directory's (XFS / ext4), for a smaller size. Before a row approves it, the agent asks the kernel which project the directory carries; it must be the only ID the projects file gives that path. It is not after an older projects file was restored (the path is listed under a deleted PV's ID), when the directory was removed and created again (it carries none), with a second line for the path, or when the ID cannot be read. The error says `the quota report row of <directory> is for project ID ... and the directory carries ...`. The row is then treated as absent: a limit the agent applied for this PV is refused; otherwise the directory is measured, as in 2.
8. A smaller size than a limit that is not this PV's own (seen at start-up, or left by a deleted or `Released` PV), and the report has no row for the path. The directory is measured, as in 2. It is not where another `Bound` PV uses the directory, since the limit is then that volume's: the request is refused until one of the two PVs is deleted or re-pointed (an agent restart forgets a limit only if the filesystem no longer holds it). Two PVs with different project names are not affected: the second fails over the mapping.
9. The directory carries another project's ID (XFS / ext4), asked of the kernel before every apply whatever the size. Applying would move the whole tree to this volume, so the directory is measured first. The error says `the directory ... carries project ID ...` and either that it holds more than requested, that measuring failed, or that a `Bound` PV on the directory is applied with that project. Such an ID is left by a deleted PV, or inherited from a tagged parent directory on XFS.
10. Two `Bound` PVs on one directory have the same `nfs.io/project-name`, and this one asks for less than the limit in force while the other claims a larger one (XFS / ext4). They set one limit, so the larger request wins. The error says `PV ... on the same directory has the same project name`. When all are lowered, they converge to the largest of the new sizes, unless the data is above one of them: then all stay refused. When the larger one is lowered below the other, or its first apply after an agent restart fails, the limit can be below its final size for up to one sync; a size is only set if the data fits it.
11. A new PV (not `Bound` when the agent started), or after a restart a PV that already said `UnsafeShrinkRejected` and has no limit, on a directory that holds more than requested. The error says `PV ... has no limit and its directory ... holds ...`, with `at least` when the walk did not finish, or `new quota ... is below current usage` when the report already shows it. A walk that does not finish with less than requested does not refuse: the limit is applied and the log says `Applying a quota without knowing what the directory holds`. Restarting the agent does not clear this refusal.

XFS and ext4 are given whole KiB: a request is rounded down before it is compared, and on XFS then up to whole filesystem blocks.

#### Confirm

```bash
kubectl -n $NS logs $POD | grep -F "current usage is unsafe or unknown"
kubectl -n $NS logs $POD | grep -F "not measured yet"
kubectl -n $NS logs $POD | grep -E "already holds .* requested for PV"
kubectl -n $NS logs $POD | grep -F "rowSetAside=\"the "
kubectl get pv $PV -o jsonpath='{.spec.capacity.storage}{"\t"}{.metadata.annotations.nfs\.io/enforced-limit-bytes}{"\n"}'
kubectl exec -n $NS $POD -- /nfs-quota-agent audit --pv=$PV --fails-only   # only with audit.enabled
# on the NFS server node
sudo du -sh "$DIR"
sudo lsattr -pd "$DIR"; grep -F ":$DIR" /etc/projects   # XFS / ext4: the directory's project ID and the IDs listed for it
sudo xfs_quota -x -c 'report -p -b -h' "$MNT"   # XFS
sudo repquota -P -s "$MNT"                      # ext4
sudo btrfs qgroup show -re "$MNT"               # btrfs
```

#### Fix

If the log says `not measured yet`, wait. Otherwise free space in the volume, or ask for more: raise the PV capacity (expand the PVC where the StorageClass allows it, otherwise an administrator changes the PV) or the `QuotaPolicy` bound. If usage cannot be read, fix the report command first (the log names the error). See [data already in the directory](integration-contract.md#data-already-in-the-directory).

For cause 9, free space or raise the capacity above what the directory holds. Where another `Bound` PV is applied with the ID, delete or re-point one of the two PVs. Where measuring fails because the tree cannot be walked in time, check with `du -s` that the data fits and give the directory the ID the error names (`not the <ID> of PV <name>`); the next sync applies it:

```bash
# on the NFS server node
sudo chattr +P -p $ID "$DIR"                             # ext4; the agent tags what is below
sudo xfs_quota -x -c "project -s -p $DIR $ID" "$MNT"     # XFS
```

For cause 10, raise this PV to the other's size or lower the other one. If both stay refused, or one of them must get less than the other asks for, delete or re-point one of the two PVs: the other then gets its size. Or give one of them another `nfs.io/project-name`: the other gets its size, and the renamed one stays `failed` over the mapping (`EnforcementFailed`).

For cause 7, where the request is refused, either:

- **Repair the projects file**: remove the lines for the directory whose ID is not the one `lsattr` shows ([before you edit a mapping file](#enforcementfailed)). If the volume's own line is then missing, the full sync writes it back after two syncs and judges the request by the kernel's figure. This is the only way out when the path has a second line the agent did not derive. A directory that carries no ID cannot be fixed this way.
- **Raise the capacity above both the limit in force and what the directory holds** (`du -s`): the agent applies it, taking over the mapping of a deleted PV and tagging the directory again. A grow is not checked against the data of a directory that carries this volume's ID or none, so a size below it is set all the same, and writes then fail. A smaller size requested afterwards is judged by the directory's own row.
- **Restart the agent**, after checking with `du -s` that the directory holds less than the size to be applied: it applies every `Bound` PV again. A PV that says `UnsafeShrinkRejected` and has no limit is applied only if its data is not seen to be over the size. A smaller size is applied only if the directory, measured by walking it, fits (a walk can count less than the kernel does: directory blocks, deleted files still open). An unchanged size is applied without looking at the data of a directory that carries this volume's ID or none, and tags it.

Setting the previous size again applies nothing while the agent runs, so it tags nothing either.

Known limit: the check reads the directory's own project ID only. It does not show that everything below is tagged; after an interrupted `chattr -R` or `project -s`, files can be left out of the row's usage.

#### Retry and clearing

Retried. A refused directory is measured again no sooner than 30 seconds to 5 minutes later, depending on how long the walk took; removed files are noticed that late. A new PV object, another directory at the path or a larger limit that covers the last figure is measured sooner. The status clears when an apply succeeds.

### EnforcementFailed

#### Meaning

Setting the limit or reading it back failed, or something not covered by another reason went wrong. Whether a limit is in force is unknown.

`limitInForce`: `unknown`

#### Likely causes

The log line of the PV names which one:

1. `project identity conflict` (XFS / ext4): `/etc/projects` or `/etc/projid` already give the path, the project name or the ID to something else, and the agent did not take it over. The text after `(not taking over:` says why; see Fix.
2. `failed to add project` without `project identity conflict`: the mapping files could not be updated.
3. `failed to set quota limit` / `failed to initialize project` (XFS), `failed to set quota limit` (ext4), `failed to set btrfs quota limit`: the quota command failed.
4. btrfs: `is not a btrfs subvolume`. The volume directory must be a subvolume and quotas must be enabled.
5. `invalid path` / `invalid projectName`: the path or name has whitespace, a single or double quote, or a control character. On XFS and ext4 a project name (`nfs.io/project-name`) is also refused if it contains `:`, is exactly `Project`, or starts with `#` or `-` ([`validate.go`](../internal/quota/validate.go)).
6. `read-back verification failed`: the command succeeded but the report could not be read, has no row, or shows another value. XFS and ext4 round the request down to whole KiB, and XFS then up to whole filesystem blocks; that alone is not a mismatch.
7. `check path`: the directory could not be inspected (for example an I/O or permission error).

A PV with no NFS path or no storage capacity is only logged and counted in the metric; it gets no annotation.

#### Confirm

```bash
kubectl -n $NS logs $POD | grep -F "$PV"
kubectl exec -n $NS $POD -- /nfs-quota-agent audit --pv=$PV --fails-only   # only with audit.enabled
# on the NFS server node
ls -ld "$DIR"
sudo cat /etc/projects                       # id:path (paths as the agent sees them, /export/...)
sudo cat /etc/projid                         # name:id, including custom names and an administrator's
sudo xfs_quota -x -c 'report -p -h' "$MNT"   # XFS
sudo repquota -P -s "$MNT"                   # ext4
sudo btrfs subvolume show "$DIR"             # btrfs
sudo btrfs qgroup show -re "$MNT"            # btrfs
```

For a conflict, also see which PVs are `Bound` on the path or with the project name (without the annotation the name is `pv_` plus the PV name, `-` as `_`, cut to 32 characters after `pv_`):

```bash
kubectl get pv -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.phase}{"\t"}{.spec.nfs.path}{.spec.csi.volumeAttributes}{.spec.local.path}{.spec.hostPath.path}{"\t"}{.metadata.annotations.nfs\.io/project-name}{"\n"}{end}'
```

#### Fix

Fix what the log names. btrfs: create the volume as a subvolume.

For a `project identity conflict`, act on the text after `(not taking over:`. **Do not remove mapping lines before you know whose they are**: the agent refuses exactly to protect a live volume's or an administrator's mapping.

| The log says | Meaning | What to do |
|---|---|---|
| `PV <name> still uses the mapping` | A `Bound` PV uses the path or the project | Do not touch the mapping files. Delete one of the two PVs, or recreate it with another path or project name. If one of them reaches the directory only by its last element (path outside `config.nfsServerPath`), delete or re-point that one |
| `project "<name>" was not derived by this agent` | The name does not start with `pv_`: a custom `nfs.io/project-name`, or an administrator's project. This is checked first, so it does **not** say that no PV uses it | Check the `Bound` PVs (command above). One uses the path or the name: as in the row above. It was the custom name of a PV of yours that is gone: use one of the two remedies in [a path used again by another PV](integration-contract.md#a-path-used-again-by-another-pv). Otherwise it is an administrator's project: ask its owner; there is nothing to fix in the agent |
| `is not one this agent derives`, `is not inside`, `has more than one path`, `has more than one name`, `has a path and no name`, `is also mapped to id`, `unusable`, `unfinished entry`, `no mapping entry explains` | The lines are not in the form the agent writes | Ask whoever owns those lines. Do not remove them on the agent's behalf |
| `list PVs:`, `is no longer listed as it was on this path` | The agent could not confirm that the old volume is gone | It retries; if it persists, check API access |
| `read usage:`, `measure <path>:` | The space in use could not be determined | Fix the report command or directory error named |
| `remove project id`, `remove project name` | Writing a mapping file failed | Fix the error named |

A takeover refused because the directory already holds more than requested shows as [`UnsafeShrinkRejected`](#unsafeshrinkrejected). The directory is measured by walking it, within the same time limits and waits as other measurements, when the report has no row of its own project for it. A takeover is also refused, with `which the old mapping also names`, when another path listed for the old mapping still exists and has no row of its own: remove that path's lines by hand.

**A lost mapping line is written back** (XFS and ext4). Removing a line from `/etc/projects` or `/etc/projid` (by hand, or by restoring an older copy) changes neither the kernel's limit nor the directory's project, but reports, metrics and the dashboard stop showing the volume, and a smaller size is refused. When the periodic full sync finds, twice in a row, that a volume the agent limited has lost its `ID:directory` line (also when the directory is listed only under another project ID) or that ID's name line, it writes the lines back, about one to two `syncInterval`s after the loss. It runs no quota command, so no limit changes, including one raised by hand on the node. The log line is `Project mapping lost, wrote its lines back`; there is no audit entry or Event. A size requested meanwhile is then handled as usual.

Where it does not write:

- Other lines give the path or the ID to something else (also a second line added by hand with the same ID). Nothing is overwritten and the PV stays as it is: the limit is still in the kernel. There is one `Project mapping lost, not writing it back over other lines` log line and one `QuotaDrifted` Warning Event, again only if it comes back after the lines were right. When a limit is next applied, stale mappings of deleted PVs are taken over as usual and other conflicts fail it. To fix it now, repair the file.
- The directory does not carry the project ID (asked of the kernel): it was removed and created again, even on the same inode, or tagged with another project, or the ID cannot be read. The log says `the directory is not known to carry the project`, once. The status stays as it is although no limit may cover the directory; a smaller size is refused ([`UnsafeShrinkRejected`](#unsafeshrinkrejected), cause 7). Restart the agent, which applies the limit again, or delete and create the PV; do not count on either to look at the data, so check first with `du -s` that it is below the PV's size. If the files still hold lines that conflict, repair them first.
- The agent was restarted after the loss: it applies every bound PV again, which restores a lost `/etc/projects` line. If only the `/etc/projid` line is lost, it no longer knows the ID, and the PV fails with `project identity conflict` (`has a path and no name`) until the line is added by hand.
- A standby does not check, a file that cannot be read is not counted, a volume whose `QuotaPolicy` cannot be read is left alone, and a lock held by another process is tried again at the next sync.

Lines removed on purpose come back while the PV is `Bound`, so stop the agent before editing them.

Before you edit a mapping file: the lock the agent holds while writing them does not exclude an editor, so do it while no volumes are being provisioned, and they are mounted into the pod as single files, so edit them in place (`cp` over them, not `sed -i` or `mv`). See [remove the quick-start test volume's limit](../README.md#remove-the-quick-start-test-volumes-limit) for the commands (they name the quick-start project and `/srv/nfs/k8s`; substitute your own project and export) and [remove all the agent's limits](../README.md#remove-all-the-agents-limits-xfs-and-ext4) for the cautions. Unused mappings of deleted PVs can be listed with the [`cleanup` command](../README.md#cleanup-command), which is a dry run by default.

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
3. XFS / ext4, while the policy cannot be read: the limit the report shows for the path, or that it shows none, may not be the directory's, so nothing is applied. The warning and the error name the IDs and say which of the two is at fault:
   - The directory carries another project's ID and the projects file gives the path only this volume's line, or none. Do not edit the file; adding a line for the directory's ID does harm. Once the policy can be read the size is handled as usual, and can be refused as `UnsafeShrinkRejected`.
   - Otherwise the projects file needs repair: the directory carries a project ID and the file does not give the path that ID alone, or the directory's ID cannot be read and the file gives the path an ID other than the volume's own (lines left by a deleted PV, an older file restored). The path's only line must be this volume's. A directory whose ID cannot be read may be without any limit until then, or until the policy can be read.

   On a directory that carries another project's ID, a limit this agent applied for the PV before is not restored either.

   A directory that carries no project ID is not held back: the PV capacity, or the limit this agent applied before, is applied as usual and can be refused as [`UnsafeShrinkRejected`](#unsafeshrinkrejected).

A missing CRD does not cause this reason: the agent logs `QuotaPolicy CRD not installed` once and behaves as if no policy exists, so the PV capacity is applied. An object it cannot decode is skipped (`Failed to convert QuotaPolicy`). The agent never sets this reason with `quotaPolicy.enabled=false`.

#### Confirm

The `can-i` checks apply only when `quotaPolicy.enabled` is true, which the DaemonSet shows as `--enable-quota-policy`. With no output from that line the feature is off, the chart grants neither permission, and `no` is expected.

```bash
kubectl -n $NS logs $POD | grep -E "Cannot read QuotaPolicy|Failed to list PersistentVolumeClaims|governing policy is unknown|QuotaPolicy CRD not installed|Failed to convert QuotaPolicy"
kubectl -n $NS get daemonset nfs-quota-agent -o jsonpath='{.spec.template.spec.containers[0].args}{"\n"}' | grep -F -- --enable-quota-policy
kubectl get crd quotapolicies.quota.nfs.io
kubectl auth can-i list quotapolicies.quota.nfs.io --as=system:serviceaccount:$NS:nfs-quota-agent
kubectl auth can-i list persistentvolumeclaims --all-namespaces --as=system:serviceaccount:$NS:nfs-quota-agent
```

#### Fix

Restore API access, or the RBAC grants by upgrading the release with `quotaPolicy.enabled=true`.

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

This agent instance is on HA standby and changed nothing. A standby normally writes no PV status: you see the reason in `QuotaPolicy` status. It reaches a PV in one case (XFS / ext4): the node turned standby while the agent was taking over the mappings a deleted volume left. The PV then keeps the reason until an active agent applies the limit.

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

Check the active instance. Create or remove the marker only through your HA tool; set `ha.activeFile` to a path under `state.path` (`/var/lib/nfs-quota-agent` by default), which the agent reads in the container and the host's HA tool reaches under `state.hostPath` ([HA and DR](ha-dr.md#2-the-signal-a-file-not-a-protocol)).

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

The export has had project quota enforcement off for 5 minutes. See [`LimitsNotEnforced`](#limitsnotenforced). On an XFS or ext4 export whose report also lists no project, [`NFSQuotaLimitsUnknown`](#nfsquotalimitsunknown) fires as well after 15 minutes.

### NFSQuotaEnforcementUnknown

The active agent has had no decided enforcement check. The log says why (`Could not determine whether quota limits are enforced`). On the server run `sudo xfs_quota -x -f -c 'state -p' "$MNT"` (XFS / ext4) or `sudo btrfs qgroup show "$MNT"`. PVs may still read `applied`; if the check reports enforcement off, see [`LimitsNotEnforced`](#limitsnotenforced).

### NFSQuotaSyncStale

No full sync has succeeded for 10 sync intervals by default, or none since the agent started; the alert fires once that has lasted 5 minutes. Statuses are then not refreshed. Check the log for `quota sync failed` and the `/ready` body.

### NFSQuotaUsageSampleStale

No usage sample has completed for the same time (the alert also waits 5 minutes), so usage metrics, their alerts and the usage events are out of date: a quota report or a directory walk is hung or slow. A hung command stops sampling until the agent restarts.

Two limits of the alert with slow collections, `syncStaleSeconds` being the threshold:

- A value's time is when its collection started. The alert can therefore fire although collections complete: on a Prometheus with no earlier value of the series, until the next one arrives; and between samples that arrive further apart than the threshold plus the 5 minutes.
- While samples keep arriving closer together than that, it stays silent even when the values are older than the threshold. The age is `time() - nfs_quota_usage_sample_timestamp_seconds` (the metric is `0` before the first sample).

### NFSQuotaVerificationFailing

A quota command succeeded but the filesystem did not report the requested limit. The PV is `failed` with [`EnforcementFailed`](#enforcementfailed). Look for `read-back verification failed` in the log, or `audit --action=VERIFY_FAILED` with `audit.enabled`.

### NFSQuotaLimitsUnknown

The active agent has been unable to read the limits for 15 minutes. See [Limits could not be read](#limits-could-not-be-read).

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

Warning: a periodic check for a `QuotaPolicy`-governed volume found the on-disk limit differs from what the agent applied, or has no row. Compare with the report command of your filesystem (see [`EnforcementFailed`](#enforcementfailed)) and find who changed it. The agent does not re-read an unchanged limit otherwise; restart it to apply again. A lost mapping line is the exception on XFS and ext4: the full sync [writes it back](#enforcementfailed), and the condition clears. The Event is also sent once, with `Quota mapping for PV ... is not restored`, when a lost line cannot be written back because other lines conflict, whether or not a policy governs the volume.

### UsageAboveLimit

Warning: the limit is in force, but the directory already held more when it was applied, so new writes are expected to fail (on ext4, not for root). Free space or raise the capacity. Written only when a limit is applied or re-applied ([data already in the directory](integration-contract.md#data-already-in-the-directory)).

### QuotaNearLimit

Normal: sampled usage is above 90% and below 100% of the limit. Free space or raise the capacity. While it stays there it is repeated after 24 hours; once usage has dropped below 85%, the next crossing is announced at once. One usage sample emits at most 50 usage events, the rest follow with later samples; a restart or failover announces again.

### QuotaExceeded

Warning: sampled usage is at or above the limit; writes fail (on ext4, not for root). Free space or raise the capacity. Announced when the limit is reached, even shortly after a `QuotaNearLimit`, then repeated after 24 hours; dropping below 85% and the cap of 50 events per sample work as for [`QuotaNearLimit`](#quotanearlimit).

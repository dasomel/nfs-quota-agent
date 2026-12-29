# Integration contract for platforms

This document is for a platform or portal that shows storage quota state or installs the agent for its users. It says what such a consumer may rely on, who owns what, and what is not covered. The agent works without any platform; [Narwhal](#profile-narwhal) is described at the end as one consumer.

**Status of this contract: experimental.** Names and meanings below are intended to be stable, but may change in a minor release while the project is at v0.x. Changes are listed in the changelog. The Narwhal integration is **proposed**: Narwhal installs the agent today, but no Narwhal component reads its state yet.

## Ownership

| Concern | Owner | Others |
|---|---|---|
| Hard limit on the filesystem, `/etc/projects`, `/etc/projid` | Agent | Must not edit them while the agent runs |
| `nfs.io/quota-status`, `nfs.io/quota-status-reason`, `nfs.io/enforced-limit-bytes`, `nfs.io/policy-decision` on PVs | Agent | Read only |
| `nfs.io/project-name` on PVs | Whoever creates the PV | The agent only reads it |
| PV and PVC, including capacity | Provisioner and tenant | The agent annotates the PV and never changes its spec |
| `QuotaPolicy` spec | Namespace owner or platform | The agent writes only its status |
| Mount options, export options, `quotaon` | Node administrator | The agent reports limits that are not enforced. It does not check export options such as `root_squash`, and repairs nothing |

A platform must not reimplement enforcement. To change a limit, change what the agent reads (PV capacity or a `QuotaPolicy`) and wait for the status.

## Prerequisites

- **Filesystem on the NFS server node:** XFS or ext4 with project quota enforced, or btrfs with quotas enabled and one subvolume per volume. Setup and the check are in the [README](../README.md#enabling-project-quota).
- **Placement:** the agent runs privileged on every NFS server node, with the export mounted at `config.nfsBasePath`. `config.nfsServerPath` must be the server path of that same directory.
- **Volumes:** bound PVs that are either native NFS PVs or CSI PVs whose driver equals `config.provisionerName`. A native NFS PV also needs `pv.kubernetes.io/provisioned-by` with that provisioner name, unless `config.processAllNFS` is set.
- **CSI attributes:** `share` plus `subDir`. Without `subDir` the agent looks for a directory named after the PV.
- **ext4 only:** limits do not apply to a root writer, so keep `root_squash` and run tenants as non-root.

## Reading quota state

The PV annotations are the per-volume interface. Find the PV through `spec.volumeName` of the PVC.

| `nfs.io/quota-status` | Meaning | What to show |
|---|---|---|
| `applied` | The limit was set and read back when it was applied, and the filesystem enforced limits at the last check. `nfs.io/enforced-limit-bytes` is the value in force; on XFS and ext4 the request is rounded down to whole KiB, and XFS then rounds it up to whole filesystem blocks | Limit in force |
| `failed` | See `nfs.io/quota-status-reason` | Not enforced as requested |
| absent | Not processed: not selected, directory not on any agent's node, or no agent running | Unknown |

Rules for a consumer:

- Treat an absent or unknown value as **unknown**, never as unlimited or as enforced.
- While the status is `failed`, `nfs.io/enforced-limit-bytes` is the last value that was enforced. Whether it still is depends on the reason below.
- The status says whether a limit is in force. It does not say how full the volume is.
- The annotations stay when the agent is uninstalled or its node is down. If that matters, also check that the agent pod on the server node is Ready.
- The agent does not read an unchanged limit again on each sync. A limit removed by hand on the node stays `applied` until the agent applies it again. A mapping line removed from `/etc/projects` or `/etc/projid` (XFS and ext4) is written back by the full sync after two syncs in a row without it; no limit is set for that. A line is written only while the directory still carries that project ID. If other lines now give the path or the ID to something else, nothing is written and the PV keeps its status (the limit is still in the kernel); a `QuotaDrifted` Warning Event tells.
- After enforcement is switched off on the node, `applied` can remain until the next sync (`config.syncInterval`, 30 s by default).

### Reasons for `failed`

`nfs.io/quota-status-reason` is set only while the status is `failed`. It holds one of these fixed values, never error text. The detail is in the agent's log and, except for `ProjectIDExhausted`, `FilesystemUnavailable` and `PolicyUnavailable`, in Events if they are enabled. Releases up to v0.6.0 do not set it. Treat an unknown or missing reason like `EnforcementFailed`, because more values may be added.

| Reason | Cause | Is a limit in force? | Who can fix it |
|---|---|---|---|
| `LimitsNotEnforced` | The filesystem has no quota or accepts limits without enforcing them | No | Node administrator: see the [README](../README.md#enabling-project-quota) |
| `UnsafeShrinkRejected` | The directory is under a limit (or one of the exceptions in [a directory under no limit](#a-directory-under-no-limit) applies), and: the new limit is below current usage, or usage could not be read; the directory carries another project's ID and its data does not fit or cannot be measured, or another bound PV is applied with that ID; or the size is below the limit in force while another bound PV with the same project name on the directory claims a larger one. See [data already in the directory](#data-already-in-the-directory). A directory with no project is measured only when the start-up snapshot saw more in it than the new limit, or the new limit is below one that is not this PV's own and no other bound PV is on the directory, or the last measurement of the directory was refused. While refused it is measured again before the interval only for a new PV object, another directory at the path or a larger limit that covers the last figure; changes inside it, including removing files, are seen after 30 seconds to 5 minutes. It can also be left for a later sync pass, behind directories already waiting; then no status, Event or warning is written until it is measured, except that a PV saying applied is set to this reason | The previous one. None only in the exceptions listed there | Tenant: free space or request more. Administrator: if usage cannot be read |
| `EnforcementFailed` | Setting the limit or reading it back failed | Unknown | Administrator: agent log |
| `FilesystemUnavailable` | The volume's directory is gone | No | Administrator |
| `UnsafePath` | The PV's path has a `..`, is the export itself or outside it, goes through a symbolic link, or is not a directory | This refusal sets none; one set earlier stays | Administrator: point the PV at a real directory inside the export |
| `PathOverlap` | The PV's directory contains another bound PV's (including one being deleted), or its path is outside `config.nfsServerPath` and its basename mapping lands on one | This refusal sets none; one set earlier stays, and cannot be resized while refused | Administrator: give the volumes directories that do not overlap, or fix `config.nfsServerPath`. A PV naming a directory already applied to a basename-mapped PV does not take it over: on XFS / ext4 it stays `EnforcementFailed` until the basename PV is deleted or re-pointed |
| `PolicyUnavailable` | The agent could not read the `QuotaPolicy` objects or PVC labels that decide this volume, and the size it would request differs from the limit in force, or that limit could not be read or may be another project's | Yes, the one already on the path, unchanged; none if the directory has none. Unknown if it could not be read | Usually clears by itself. Administrator: API access and RBAC of the agent |
| `ProjectIDExhausted` | No free project ID was found | The previous one, if there was one | Administrator |
| `StorageClassBindingPathFallbackRejected` | A `QuotaPolicy` restricted by StorageClass applies, but the PV path is not under `config.nfsServerPath` | The previous one, if there was one | Administrator: `config.nfsServerPath` |

`QuotaPolicy` status uses the same words for its failing claims. A claim the agent could not judge in a pass (overlapping paths not checked, or an unreadable XFS block size) is listed there as `EnforcementFailed`, while the PV keeps the status it had and `nfs_quota_agent_pv_status` counts it as `pending`.

### Data already in the directory

A directory can hold data before its first limit. What happens depends on whether the agent saw that data when it started:

- **Present when the agent started, more than the limit, and no limit yet:** refused, `failed` with `UnsafeShrinkRejected`. This holds for the directory that was there then, also for a later PV on it, until a limit is set on it; a directory that already had a limit at the start, and one made at the path later, are judged by [a directory under no limit](#a-directory-under-no-limit). The start-up snapshot covers directories one or two levels below the export and counts a directory that has subdirectories only through them, so such a volume's total is not guarded, unless the directory carries another project's ID: it is then measured before the limit is set. If the start-up snapshot could not be read at all, such data is not refused either: the limit is applied and the volume reported. A directory without a limit that carries another project's ID is measured in that case too.
- **Arrived later, including a directory created or filled after the start:** the limit is applied. The PV is `applied` and the volume is reported as over its limit. It is not refused, because a refused volume has no limit at all and can keep growing.

#### A directory under no limit

A size is refused over the data in the directory, over a walk that failed, or because the walk is still to be made, only while the kernel holds a hard limit for the project ID the directory carries (on btrfs, for its subvolume): the refusal then leaves that limit in force. Where the directory carries no project ID, or the report shows no limit for the one it carries, the requested limit is set instead, without a walk. If the limit is below the data, writes fail and the volume is reported as `UsageAboveLimit`.

The refusal stays where:

- the ID, or the limit or usage in the report, cannot be read; a project missing from the XFS or ext4 report counts as having no limit only while the project quota state reads as enforced;
- the directory was there when the agent started and has had no limit since, as above;
- another bound PV is on the directory;
- the project ID the PV would get is limited above the new size and already holds more than it. The ID follows the PV name, so this is data in another directory, whose limit would be lowered below it.

Each of these can leave the volume without a limit until the cause is repaired, the data is removed, the capacity is raised, or the other PV is deleted or re-pointed.

The report is a Warning Event `UsageAboveLimit` on the PV (if Events are enabled), a `WARN` log line with the path, usage and enforced limit, and the counter `nfs_quota_agent_usage_above_limit_total`. It comes from the read-back of the apply, on XFS and ext4 as the kernel's project usage and on Btrfs as the qgroup's referenced bytes, when usage is strictly above the enforced limit. It is **evaluated only when a limit is applied or re-applied** (a new or resized volume, or the first sync after an agent restart), not continuously, and no annotation records it. For the current state use the usage metrics or the `QuotaNearLimit` / `QuotaExceeded` Events, or the dashboard and `nfs-quota-agent status`, which show a volume at or above its limit as exceeded.

### Other surfaces

| Surface | Default | Use it for | Do not use it for |
|---|---|---|---|
| Metrics on `:9090` (`/metrics`, `/health`, `/ready`) | on, no authentication | Usage per directory (`nfs_quota_used_bytes`, `nfs_quota_limit_bytes`; labels `directory`, `pv`, `pvc`, `namespace`, the last three as of the last completed full sync; scrape with `honor_labels: true` or `namespace` arrives as `exported_namespace`; sampled in the background, not by the scrape: a collection starts every sync interval unless the previous one is still running; values are as of `nfs_quota_usage_sample_timestamp_seconds`, at most one interval plus one collection old with collections shorter than the interval, otherwise as old as the collection is slow; absent until the first sample; a hung command stops sampling until the agent restarts, which `NFSQuotaUsageSampleStale` reports), agent health, PV counts by status and reason (`nfs_quota_agent_pv_status`) and alerts | Per-PV success or failure. The `directory` label is only the last path element; tell volumes apart by `pv`, `pvc` and `namespace`, which directories without a PV lack |
| Events on PVs, in namespace `default` | off (`events.enabled`) | History of failures and rejections, and entry of a volume into near limit (`QuotaNearLimit`, above 90%) or at its limit (`QuotaExceeded`), repeated at most daily | Current state; they expire |
| `QuotaPolicy` status | off (`quotaPolicy.enabled`) | Policy-level roll-up. Written only with `quotaPolicy.singleWriter`, which needs exactly one agent node | Per-PV state |
| Web UI and its API on `:8080` | off (`webUI.enabled`) | Operators | **Not an integration interface.** Its API can require a bearer token (environment variable `NFS_QUOTA_UI_AUTH_TOKEN`, chart `webUI.auth.existingSecret`); this is off unless set. It serves plain HTTP and includes endpoints that delete directories. If enabled, set the token, restrict access with a NetworkPolicy, and terminate TLS in front of it on untrusted networks |

### Access for a reader

The chart does not create a role for consumers. PV objects are cluster-scoped and name every tenant's claims, so give this to a backend that checks the caller's namespace before it returns anything, not to tenants.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: nfs-quota-reader
rules:
  - apiGroups: [""]
    resources: ["persistentvolumes", "persistentvolumeclaims"]
    verbs: ["get", "list", "watch"]
  # Only if quotaPolicy.enabled is used:
  - apiGroups: ["quota.nfs.io"]
    resources: ["quotapolicies"]
    verbs: ["get", "list", "watch"]
```

## Behaviour in failure cases

| Case | Behaviour | Evidence |
|---|---|---|
| Limits not enforced on the filesystem | Agent runs but is not Ready and names the cause; PVs `failed`; recovers by itself | Air-Gap E2E Stage D6 |
| Unsupported filesystem | The agent exits at startup with an error | Unit tests |
| NFS service down | Quotas are still applied, because the agent works on local paths; clients cannot write | Stage D4 |
| Agent restarted or replaced | Limits stay in the kernel; an over-quota write is still rejected | Stages D3, D5 |
| Agent uninstalled | Limits stay in the kernel; annotations stay on the PVs | Stage E (limits), code (annotations) |
| PV deleted | Directory, limit and mapping stay | Stage D5 |
| Orphan cleanup (`cleanup.enabled`) | Off by default, and dry-run when enabled. With dry-run off, a directory that no PV can refer to is removed after the grace period. See the [feature guide](feature-guide.md#2-orphans-tab) for what it cannot see | Stage D5 |
| Directory of a PV disappears | `failed` if the running agent had applied its quota; otherwise the old status stays | Unit tests |

`Retain` keeps the PV after its PVC is deleted, so its directory is not an orphan until the PV itself is deleted.

### A path used again by another PV

With a stable path such as `<namespace>/<pvc>`, recreating a PVC under the same name gives a new PV on the old path. On XFS and ext4 the agent then moves the path, with any files still in it, to the new PV's project and applies the new limit. A released PV that `Retain` left behind does not stand in the way.

A directory that carries another project's ID is measured before it is moved, also when `/etc/projects` has no line left for it, and a new directory that inherited the ID of a tagged parent is measured once.

It refuses, and the new PV is `failed`, when:

- another bound PV uses the path or its project, whether or not the agent manages it (`EnforcementFailed`);
- the directory is under a limit (see [a directory under no limit](#a-directory-under-no-limit)), and the old project's reported usage is larger than the new limit; or the report has no row of the directory's own project (none at all, or the directory carries another project ID or none) and the directory, walked within the usual time limits, measures larger or cannot be measured (`UnsafeShrinkRejected`); the limit on the directory stays in force;
- another path listed for the mapping still exists and has no row of its own, and the directory is under a limit or that path is inside it (`UnsafeShrinkRejected`): remove its lines by hand. Where the directory is under no limit, a path outside it loses only its lines: its files keep their project ID and its limit;
- `/etc/projects` has no other line for the path, but the directory carries another project's ID with a limit and holds more than the new limit or cannot be measured, or another bound PV on it is applied with that ID (`UnsafeShrinkRejected`);
- the project in `/etc/projects` does not look like one the agent made: it covers several paths or one outside the export, has no name or several, its name does not start with `pv_`, or its ID is not one the agent derives from the name. That includes volumes whose old PV set `nfs.io/project-name`. An administrator then has to remove the old lines from `/etc/projects` and `/etc/projid`, or set the same `nfs.io/project-name` on the new PV (`EnforcementFailed`);
- the PVs cannot be listed, or the space in use cannot be determined, at that moment.

Retained data written after the agent started can go unnoticed until the limit is applied. Once the old PV is deleted (and no other PV uses the path), a PV of the same name (on any filesystem), or any PV on btrfs, is not refused over it: the limit is applied and the volume reported as `UsageAboveLimit`. While the old PV is still `Released` and the agent still knows its limit (it has restarted since that limit was set, or has not yet run a sync with the PV `Released`), a smaller new limit is checked against the current usage and, while the directory is under the old limit, the new PV is refused (`UnsafeShrinkRejected`); otherwise it is applied and reported in the same way.

Two bound PVs on one directory with the same `nfs.io/project-name` share one limit, and the larger request wins: the smaller PV is refused (`UnsafeShrinkRejected`, naming the other one). Lowering the larger one, or both, takes effect; when the larger is lowered below the other, the limit can be at the lowered size for up to one sync before the other's is set. On btrfs two PVs on one subvolume set the same limit whatever their names.

Releases up to v0.6.0 always refuse, so such a volume has no working quota there.

## Compatibility

| Component | Tested in the Air-Gap E2E | Not tested there |
|---|---|---|
| Kubernetes | kind 1.32 (XFS, ext4, btrfs), kind 1.37 and k3s 1.34 (XFS only) | 1.38 and later. Versions tried in other ways are in [`hack/compatibility-matrix.json`](../hack/compatibility-matrix.json) |
| Volumes | Static native NFS PVs, NFSv4 | CSI-provisioned PVs and NFSv3; both were [checked once by hand](#csi-provisioned-volumes) on XFS |
| NFS server | Linux kernel server on XFS, ext4, btrfs; NFS-Ganesha on XFS | Others |
| Topology | One server node | Several server nodes, HA failover |

Upgrade the chart and the image together; a chart may pass flags that an older image does not know.

### CSI-provisioned volumes

Checked by hand on 2026-12-23 with the agent built from commit `a3bd77d`, not in CI: one k3s 1.37.4 node (arm64, kernel 6.8), csi-driver-nfs 4.13.6, an XFS export with `prjquota` and `root_squash`, `subDir` `<namespace>/<pvc>`, and a pod writing as a non-root user. ext4, btrfs and several nodes were not part of it.

| Case | Result |
|---|---|
| New PVC, NFSv3 with `Retain` and NFSv4.1 with `Delete` | `applied`; a write past the limit fails with "No space left on device" |
| Agent pod replaced (NFSv3) | The limit still holds |
| PVC expanded from 100Mi to 200Mi (NFSv4.1) | The limit follows; the running pod can use the new space, and a write past the new limit fails |
| PVC deleted and created again under the same name, both policies | The new PV is `applied` with its own limit. With `Retain`, the data left by the old PV counts towards it |
| The same, but smaller than the retained data | `failed` with `UnsafeShrinkRejected` |
| Orphan clean-up, dry run and real | Only directories without a PV were listed and removed; those of bound and `Released` PVs stayed |

## Profile: Narwhal

Read from the Narwhal repository at commit `da2a4837` (2026-12-23), not from a running cluster.

| Item | Narwhal today | Contract |
|---|---|---|
| Agent | Image `v0.6.0`, chart from its offline bundle, on the node labelled `nfs-server=true` | Fits |
| Paths | `nfsBasePath=/export`, `nfsServerPath` and `nfsExport.hostPath` both `/srv/nfs/k8s` | Fits |
| StorageClass | `nfs-csi`, csi-driver-nfs 4.13.6, `subDir` `<namespace>/<pvc>`, `Retain`, NFSv3, no volume expansion | Fits for an agent built from `a3bd77d` or later: checked by hand with the same driver version, `subDir`, reclaim policy and NFS version, not in CI; see [CSI-provisioned volumes](#csi-provisioned-volumes). Narwhal's `v0.6.0` was not run in that check; by [the rule above](#a-path-used-again-by-another-pv) it gives no working quota to a PVC that is created again under the same name |
| Filesystem | XFS with `prjquota` when a data device is configured | Fits. Without one, limits are not enforced |
| Export | `root_squash` | Fits |
| Kubernetes | 1.38 | Not tested |
| Cleanup | `cleanup.enabled=true`, dry-run by default | The background job only reports. **On v0.6.0 the dashboard's clean-up can still delete:** its API ignores the dry-run setting and the grace period, and the orphan list can include data of live volumes in some layouts (#284). Volumes at exactly `<namespace>/<pvc>` are recognized. Do not use it before upgrading |
| Portal role | No read access to PVs or `QuotaPolicy` | Needs the reader role above |

What Narwhal has to change:

1. **Before upgrading past v0.6.0.** Its installer deliberately continues without `prjquota` and only warns, then fails if the agent is not Ready within 180 s. Newer agents are not Ready when limits are not enforced, so on such a node the installation would fail. Either provide the XFS data device, or set `probes.readiness.enabled=false` there and accept that every PV is `failed` with reason `LimitsNotEnforced`.
2. **To show quota state.** Grant the portal backend the reader role and read the PV annotations by the rules above. A volume without them is unknown.
3. **The installer's version guard.** `scripts/common/lib-nqa.sh` accepts only image tags listed there, so an upgrade needs a new row with that release's flags and a new chart pin.
4. **Volume expansion** is off in `nfs-csi`, so tenants cannot raise a quota by resizing a PVC. A `QuotaPolicy` minimum can raise it, which needs `quotaPolicy.enabled`; otherwise an administrator has to change the PV's capacity.

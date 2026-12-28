# Security Threat Model and Privilege Analysis

This document provides a security threat model and minimum-privilege assessment for `nfs-quota-agent`. All statements and privilege requirements are grounded in empirical codebase analysis of the Helm chart and Go package sources.

## 1. Why Privileges Are Required

`nfs-quota-agent` operates on the NFS server node to manage XFS, ext4, and Btrfs filesystem project quotas for Kubernetes `PersistentVolume` resources. The table below lists every security privilege and host mount configured in [daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml), the internal operations requiring it, and the operational impact if omitted.

| Privilege / Mount | Location in Code / Helm Chart | Specific Code Operation Requiring It | Consequence If Omitted / Disabled | Status / Verdict |
| :--- | :--- | :--- | :--- | :--- |
| `privileged: true` | [values.yaml](../charts/nfs-quota-agent/values.yaml)<br>[daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml) | Issuing `quotactl`, `xfsctl`, `FS_IOC_SETFLAGS` (`chattr +P`), and Btrfs qgroup ioctls via external binaries (`xfs_quota`, `setquota`, `chattr`, `btrfs`). | Quota binaries fail with `EPERM` (Operation not permitted) or `EACCES` when attempting filesystem ioctls. | Required unless replaced by explicit capabilities. |
| `hostPID: true` | [daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml) | **None.** Code inspection reveals zero references to `/proc`, host PIDs, process inspection, or `nsenter`. | None. No code path relies on the host PID namespace. | **UNNECESSARY. Candidate for removal.** |
| `/data` (`nfsExport.hostPath`) | [daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml)<br>[daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml) | `os.Stat` checks in [agent.go](../internal/agent/agent.go), `filepath.WalkDir` in [ext4.go](../internal/quota/ext4.go), and `GetDirSize` in [dir.go](../internal/status/dir.go). | Agent cannot stat PVC export paths or apply project directory attributes. | Required. |
| `/dev` hostPath mount | [daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml)<br>[daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml) | `xfs_quota`, `setquota`, `findmnt`, and `df` inspect block device nodes in `/dev` to identify backing filesystem devices. | `xfs_quota` and `setquota` fail to map mount paths to underlying block devices. | Required, but scope can be narrowed. |
| `/etc/projects` hostPath mount | [daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml)<br>[daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml) | `AddProject`, `RemoveProjectByPath`, and `ReadProjectsFile` in [project.go](../internal/quota/project.go), and `RetireProjects` in [retire.go](../internal/quota/retire.go), write/read `projectID:path` entries. | XFS/ext4 project quota mapping fails; host filesystem utilities lose project path metadata. | Required for XFS & ext4. |
| `/etc/projid` hostPath mount | [daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml)<br>[daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml) | `AddProject`, `RemoveProjectByPath`, `RetireProjects` ([retire.go](../internal/quota/retire.go)), `ReadProjidFile`, and `loadExistingProjectIDs` in [agent.go](../internal/agent/agent.go) write/read `projectName:projectID` entries. | Project ID generation and collision resolution against existing host IDs fail. | Required for XFS & ext4. |
| `/var/log/nfs-quota-agent` | [daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml)<br>[daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml) | Persists structured JSON audit logs emitted by `audit.Logger` in [logger.go](../internal/audit/logger.go). | Audit logs are lost when the container restarts. | Optional (enabled via `audit.enabled`). |
| `/var/lib/nfs-quota-agent` (`state.hostPath`) | [daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml)<br>[daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml) | Four uses: (1) `RemoveProjectByPath` / `RecoverProjectFile` in [project.go](../internal/quota/project.go) and `RetireProjects` in [retire.go](../internal/quota/retire.go) keep a `<name>.pending` crash-recovery sidecar here for `/etc/projects` and `/etc/projid` while rewriting them in place, and rename it to `<name>.prev` once the rewrite is synced (while `.pending` exists, the next write or start restores it; `.prev` is never restored and is removed if the disk is too full, and a removal is refused if the backup then still does not fit; an earlier release's `<name>.bak` is taken over at start, or renamed to the first free of `<name>.bak.old`, `<name>.bak.old.1` … beside a `.pending`) — see `--state-dir` in [main.go](../cmd/nfs-quota-agent/main.go). (2) Writers of those two files take an advisory `flock` on `mapping-files.lock` (mode 0600) here — see [lock.go](../internal/quota/lock.go). (3) When enabled, `history.Store` in [store.go](../internal/history/store.go) persists historical usage snapshots here. (4) The agent records its base path, server path and provisioner name here as `agent-settings.json` at start — see [settings.go](../internal/quota/settings.go) — and `cleanup` reads it instead of those flags; whoever can write this directory can supply those values. | Without this mount, a crash mid-rewrite of `/etc/projects`/`/etc/projid` has no backup to recover from (the sidecar would otherwise land in the container's own ephemeral `/etc`, since only the individual files are bind-mounted, and be lost on restart), and the agent and a `cleanup` run outside its pod do not share the lock. If `history.enabled`, usage history trend data is also lost on container restart. | **Required**, mounted unconditionally (not gated on `history.enabled`) precisely so the recovery sidecar has somewhere durable to land regardless of whether history collection is on. |

---

## 2. Minimum-Privilege Alternatives

### Evaluation of Linux Capabilities vs. `privileged: true`
Full `privileged: true` grants all Linux capabilities and disables seccomp/AppArmor isolation. A least-privilege configuration should replace `privileged: true` with targeted Linux capabilities:

1. **`CAP_SYS_ADMIN`**: Required for executing `quotactl()` syscalls, XFS ioctls (`XFS_IOC_FSSETDM`), `chattr +P` (`FS_IOC_SETFLAGS`), and Btrfs qgroup ioctls.
2. **`CAP_DAC_OVERRIDE` & `CAP_FOWNER`**: Required to traverse, inspect, and set project attributes across directories owned by arbitrary UID/GID combinations on the exported NFS share.
3. **`CAP_SYS_RESOURCE`**: Required on certain kernel configurations to override system-wide quota resource limits.

#### Proposed Non-Privileged `securityContext`
```yaml
securityContext:
  privileged: false
  allowPrivilegeEscalation: false
  capabilities:
    drop:
      - ALL
    add:
      - SYS_ADMIN
      - DAC_OVERRIDE
      - FOWNER
      - SYS_RESOURCE
  readOnlyRootFilesystem: false  # Needs write access to /etc/projects, /etc/projid, and log paths
  runAsNonRoot: false            # Host quota ioctls and /etc file writes require UID 0
```

*Verdict*: Granular capability dropping is theoretically viable. However, external binaries such as `xfs_quota` and `btrfs` may perform device identification against host mount namespaces. If running in an unprivileged container namespace, `xfs_quota` may fail unless the container shares mount contexts or raw device access. Empirical host kernel testing is required before enforcing `privileged: false` in production releases.

### Analysis of `hostPID: true`
*Verdict*: **Not Load-Bearing.** `hostPID: true` is set on line 53 of [daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml). A thorough search of all Go source files confirms zero interactions with host process tables, `/proc`, or process namespace operations. Removing `hostPID: true` reduces container blast radius with zero functional regression.

### Narrowing the `/dev` Mount
*Verdict*: **Viable.** Mounting the entire host `/dev` directory (`hostPath: /dev`) exposes all host block devices, serial ports, pseudo-terminals, and device nodes (e.g., `/dev/mem`, `/dev/kmem`). Where the NFS export resides on a known host disk (e.g., `/dev/sda1` or `/dev/nvme0n1p1`), the volume mount should be constrained to that explicit device node using `hostPath.type: BlockDevice`.

---

## 3. Threat Model

### Attack Surfaces and Blast Radius

```
+-----------------------------------------------------------------------------------+
| Kubernetes Control Plane / User Space                                            |
|                                                                                   |
|  [ Hostile User ] ---> Creates PV/PVC ---> [ PV Annotation: nfs.io/project-name ] |
|                                                              |                    |
+--------------------------------------------------------------|--------------------+
                                                               v
+-----------------------------------------------------------------------------------+
| Agent Container Boundary                                                          |
|                                                                                   |
|  [ validateQuotaArg ] ---> Cleans Input ---> [ CommandRunner: exec.Command ]      |
|                                                              |                    |
|  [ Host Path Mapping ] ---> pvpath.ToLocal                   v                    |
|                                                     [ Host Binaries ]             |
|                                                (xfs_quota / setquota / btrfs)     |
+--------------------------------------------------------------|--------------------+
                                                               v
+-----------------------------------------------------------------------------------+
| Host NFS Server Node Boundary                                                     |
|                                                                                   |
|  [ /data Mount ] ------------> /export Directory Tree                             |
|  [ /etc/projects, projid ] ---> Host Quota Filesystem Metadata                    |
|  [ Kernel Filesystem ] -------> Block Device & Quota Subsystems (ioctl)           |
+-----------------------------------------------------------------------------------+
```

#### Vector 1: Compromised Agent Container
* **Attacker Capability**: Execution of arbitrary shell commands or code inside the `nfs-quota-agent` container.
* **Blast Radius under Current Config (`privileged: true`, `hostPID: true`, `hostPath: /dev`)**: High. The attacker can access all host block devices in `/dev`, inspect host processes via `hostPID`, and execute raw kernel exploits to achieve full host node compromise.
* **Blast Radius under Hardened Config**: Medium-Low. With `hostPID: false`, narrowed `/dev`, and capability dropping, attacker reach is confined to modifying files on the mounted `/data` NFS export and altering host `/etc/projects` and `/etc/projid` files.

#### Vector 2: Malicious PV Annotations (`nfs.io/project-name`) Reaching Binary `argv`
* **Attacker Input Source**: Untrusted metadata in `pv.Annotations["nfs.io/project-name"]` parsed in [agent.go](../internal/agent/agent.go).
* **Validation Defense**: Inputs are checked by `validateQuotaArg()` in [validate.go](../internal/quota/validate.go):
  ```go
  func validateQuotaArg(kind, value string) error {
      if value == "" { return fmt.Errorf(...) }
      for _, r := range value {
          if unicode.IsSpace(r) || r == '\'' || r == '"' || unicode.IsControl(r) {
              return fmt.Errorf(...)
          }
      }
      return nil
  }
  ```
* **Execution Safety**: All binary invocations pass through `CommandRunner` in [runner.go](../internal/quota/runner.go) using `exec.Command(name, args...)`. Arguments are passed as discrete strings to the `execve()` system call without subshell invocation (`sh -c`).
* **Security Assessment**: Robust against command injection, shell metacharacter manipulation, and argument splitting.

#### Vector 3: Malicious PersistentVolume Path Traversal
* **Attacker Input Source**: Malicious `spec.nfs.path` or CSI `subDir` attribute containing relative path components (e.g., `/data/../../etc`).
* **Path Conversion Logic**: [pvpath.go](../internal/pvpath/pvpath.go) converts NFS paths via `filepath.Join`. The configured server path now matches whole path components only: `/data-other/x` is not under `/data` and takes the basename mapping.
* **Status: remediated** in the apply path ([pathguard.go](../internal/agent/pathguard.go)). Once the mapped directory exists on the node, and before any quota command or mapping-file write, the agent refuses a PV whose
  * NFS path, or CSI `share` / `subDir`, has a `..` component;
  * mapped path is the export root itself or lies outside it;
  * mapped path has a symbolic link anywhere below the export root, the last component included, wherever the link leads;
  * mapped path, or a component above it, is not a directory.

  A refused PV is `failed` with reason `UnsafePath`. A PV whose directory does not exist on the node, a dangling link included, is skipped as before.
* **Overlapping volumes**: the agent also refuses a PV (reason `PathOverlap`, [pathoverlap.go](../internal/agent/pathoverlap.go)) whose mapped directory strictly contains another PV's, or whose path is outside the configured server path and whose basename mapping is at or above a directory another PV maps to directly. The other PV counts while it is Bound (a PV being deleted stays Bound while pods can still use it) and its directory passes the checks above on this node, whether or not the agent manages it. Its directories are read from its NFS path, its `local` or `hostPath` path, or its CSI attributes in any letter case; a CSI volume with a share and no `subDir`, or a templated `subDir`, occupies the share. A volume inside another is applied; two PVs naming exactly the same directory are both applied, as before. A PV that names a directory another PV reaches only by basename does not take that volume's mapping: on XFS and ext4, if the other was applied first, the basename PV is `PathOverlap` with the limit it has and the direct PV stays `failed` (`EnforcementFailed`) until an administrator deletes or re-points the basename PV. Btrfs has no mappings, so there the direct PV is applied and its limit replaces the other's on the subvolume.
* **Remaining**:
  * A link swapped in while the commands of one apply run is not seen.
  * A PV created inside another volume's directory makes the outer volume `PathOverlap`: it keeps the limit it already had but cannot be resized, and a volume that never had a limit gets none. Doing this takes the right to create PVs, a Bound claim for the new one and a directory that exists on the node.
  * A volume created after the PV list an apply uses (a full sync uses the list its pass started with) is not seen by that apply. The next full sync refuses the upper PV and applies the volumes under it that the agent had applied once more; until then XFS and ext4 count their files in the upper project.
  * Limits, project IDs and mapping lines that earlier applies set on a PV that is now refused are not removed; list and remove them as described under [Uninstall](../README.md#remove-all-the-agents-limits-xfs-and-ext4).
  * Two PVs outside the configured server path whose basename mappings are the same directory are not detected (the agent logs a warning for that mapping).
  * Paths that differ only in letter case are different paths.
  * PVs of another NFS server count if this node has the very same directories. The same holds for a `hostPath` or `local` PV whose path lies under the server path and exists on this node, even if it is meant for a different node.
  * After an agent restart, a volume inside another may be applied twice if it was applied before the outer one was refused (harmless: same values).

---

## 4. RBAC Surface Analysis

The agent uses a cluster-scoped `ClusterRole` defined in [clusterrole.yaml](../charts/nfs-quota-agent/templates/clusterrole.yaml).

| API Group | Resource | Verbs | Justification in Code | RBAC Scope Assessment |
| :--- | :--- | :--- | :--- | :--- |
| `""` | `persistentvolumes` | `get`, `list`, `watch`, `update`, `patch` | `syncAllQuotas` lists PVs ([agent.go](../internal/agent/agent.go)); `updateQuotaStatus` updates `nfs.io/quota-status` annotation ([agent.go](../internal/agent/agent.go)). | Tightly scoped. `update`/`patch` is strictly required for writing quota status annotations. |
| `""` | `namespaces` | `get`, `list`, `watch` | `Namespaces().Get` / `.List` for policy annotations ([policy.go](../internal/policy/policy.go)). | Read-only. Used. |
| `""` | `limitranges` | `get`, `list`, `watch` | `LimitRanges().List` for default PVC storage limits ([policy.go](../internal/policy/policy.go)). | Read-only. Used. |
| `""` | `resourcequotas` | `get`, `list`, `watch` | `ResourceQuotas().List` for namespace storage caps ([policy.go](../internal/policy/policy.go)). | Read-only. Used. |

*Verdict*: The four remaining rules correspond exactly to the four resources the code actually calls — `PersistentVolumes`, `Namespaces`, `LimitRanges`, `ResourceQuotas`. No wildcard (`*`) verbs, no `delete`, and the only write access is `update`/`patch` on PVs for the status annotation.

Two rules were removed as verifiably unused: `storageclasses` (provisioner matching compares `pv.Spec.CSI.Driver` against the configured name directly, never consulting the StorageClass) and `persistentvolumeclaims` (claim identity comes from `pv.Spec.ClaimRef` on the PV object already retrieved). The latter mattered more than "unused" suggests — PVCs are namespaced, user-facing objects, and the grant was cluster-wide read, so a compromised agent could enumerate every claim in the cluster.

If you maintain a fork that added a consumer for either, re-add the corresponding rule; removing a grant the code never exercises cannot break upstream behavior.

---

## 5. Pod Security Admission (PSA) Compliance

Because the agent requires `hostPath` volumes (`/data`, `/dev`, `/etc/projects`, `/etc/projid`, `/var/lib/nfs-quota-agent`) and root/capability execution, the deployment **cannot** satisfy Kubernetes `restricted` or `baseline` Pod Security Standards (PSS).

It requires the **`privileged`** PSS level:

```
kubectl label namespace <namespace> pod-security.kubernetes.io/enforce=privileged
```

### 5.1 Measured Rejections

Rendering this chart's DaemonSet pod template on a live Kubernetes 1.35 cluster against each PSS enforce level produces:

* **`enforce=restricted`** → rejected, six violations: `privileged` (container must not set `securityContext.privileged=true`); `allowPrivilegeEscalation != false`; unrestricted capabilities (must drop `ALL`); restricted volume types — the `nfs-export`, `dev`, `etc-projects`, `etc-projid`, and `state` volumes all use `hostPath`; `runAsNonRoot != true`; `seccompProfile` unset.
* **`enforce=baseline`** → rejected: the same five `hostPath` volumes, plus `privileged`.
* **`enforce=privileged`** → accepted.

The failure mode is easy to miss: `helm install`/`upgrade` still succeeds (the `DaemonSet` object itself is admitted), but admission silently rejects every pod it tries to create, so the symptom is a `DaemonSet` stuck at 0 ready with the actual reason recorded only in its events (see the chart's `NOTES.txt`).

### 5.2 Why These Are Inherent, Not Configurable

Per §1, dropping privileges or moving off the NFS server node means redesigning the quota path, not tightening the manifest — the same holds pod-by-pod:

* **`privileged` / capabilities / `allowPrivilegeEscalation`**: required to issue `quotactl`, XFS ioctls, and Btrfs qgroup ioctls against the host filesystem via `xfs_quota`, `setquota`, `chattr`, and `btrfs`, and to identify backing block devices in `/dev` (§1, §2). There is no capability set that both satisfies `restricted`/`baseline` and lets these binaries operate on host quota state — §2 shows even the narrower `SYS_ADMIN`/`DAC_OVERRIDE`/`FOWNER`/`SYS_RESOURCE` set still requires `privileged: false` to be paired with unverified host mount-namespace access.
* **`hostPath` volumes**: `nfs-export` is the NFS export itself; `etc-projects`/`etc-projid` are `/etc/projects` and `/etc/projid`, which are host quota metadata by definition (§1); `dev` is the host's block devices. Note that no Go code in this repo opens a path under `/dev`, and no quota call passes a device node — `setquota -P <id> ... <filesystem>` takes the mount path and `findmnt` is only queried for FSTYPE and OPTIONS. The mount is there because `setquota`/`xfs_quota` resolve that mount path to its backing device and operate on it themselves; that indirection has not been verified against a host in this repo's tests, so treat the `dev` mount as required-by-the-tools rather than required-by-the-agent; `state` holds the lock file and the crash-recovery sidecars of the two `/etc` files. None of these have a non-`hostPath` equivalent — they *are* host state, not data that could be supplied through a `ConfigMap`, `emptyDir`, or CSI volume.
* **`runAsNonRoot` / `seccompProfile`**: the quota ioctls and `/etc/projects`/`/etc/projid` writes require UID 0 and the syscalls a default seccomp profile blocks (§2).

### 5.3 Recommended Namespace Security Policy Manifest

Deploy the agent into its **own namespace** carrying the `privileged` label, rather than relaxing an existing shared namespace — this scopes the exemption to this one workload instead of every pod that lands in that namespace:

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: nfs-quota-agent
  labels:
    pod-security.kubernetes.io/enforce: privileged
    pod-security.kubernetes.io/enforce-version: latest
    pod-security.kubernetes.io/audit: privileged
    pod-security.kubernetes.io/warn: privileged
```

or imperatively against an already-created namespace:

```
kubectl label namespace nfs-quota-agent pod-security.kubernetes.io/enforce=privileged
```

### 5.4 Third-Party Policy Engines

The `pod-security.kubernetes.io/enforce` label only satisfies the built-in PSA controller. Kyverno and OPA Gatekeeper (or any other admission policy engine) evaluate their own policy sets independently of PSA and will reject the same pod on the same grounds unless separately configured with an exclusion for this namespace or workload. Confirm whether either is installed in the target cluster, and add the matching exemption there too — the PSS label alone is not sufficient once a policy engine is also enforcing pod security.

### 5.5 Risk Isolation for Cluster Operators

Granting a `privileged` namespace exception bounds *which pods* may run privileged, but not by itself *where* they run. Containment to the intended NFS server node comes from `nodeSelector` pinning, which the chart already requires:
* The agent is constrained to NFS nodes via `nodeSelector: nfs-server: "true"` ([values.yaml](../charts/nfs-quota-agent/values.yaml)), and the chart refuses to render with an empty `nodeSelector` for this reason.
* General application workloads running on worker nodes cannot leverage the agent's privilege context, since nothing else is scheduled into that namespace.
* This does **not** bound what a compromised agent pod itself can reach once running — that blast radius is covered in §3.

---

## 6. Operational Hardening Guidance

0. **Single Instance Per NFS Server Node** (structural, not advisory):
   The agent owns host state — `/etc/projects` and `/etc/projid` — and has **no leader election**. Writers of the two files take turns through an advisory `flock` on `mapping-files.lock` (mode 0600) in the state directory ([lock.go](../internal/quota/lock.go)), which keeps the agent and the `cleanup` command from losing each other's lines. The mapping files themselves are not locked: they are world-readable and `flock` works on a read-only descriptor, so any local user could have held that lock and failed every quota apply. It does not make two agents safe: each decides what to apply and remove from its own in-memory view. The lock does not exclude an editor, a script, or a process given a different `--state-dir`; with an empty state directory, one that cannot be created or is not a directory, a lock file that cannot be opened, or a filesystem that cannot lock, the files are written without it after a warning. A state directory that cannot be searched may hold an unfinished rewrite, so there nothing is written and the agent does not start.

   The chart runs `nfs-quota-agent` as a `DaemonSet` ([daemonset.yaml](../charts/nfs-quota-agent/templates/daemonset.yaml)) rather than a `Deployment`, so Kubernetes itself guarantees at most one pod per matching node — there is no `replicaCount` knob to misconfigure into a race. `nodeSelector` is what decides *which* nodes get a pod, and now doubles as the isolation boundary between NFS server nodes and everything else: the chart rejects an empty `nodeSelector` at render time, since on a DaemonSet that would otherwise schedule the privileged agent onto every node in the cluster instead of just the intended NFS server node(s). To manage several NFS servers, label each of them with the matching selector (or run a separate release per node if their configs differ) — each pod only ever contends for the files on its own node.

1. **Dedicated Node Isolation**:
   Always run `nfs-quota-agent` on dedicated NFS server nodes. Apply node taints (e.g., `nfs-server=true:NoSchedule`) and matching tolerations to prevent tenant workloads from co-locating on the NFS node.
2. **Restrict PV Creation Access**:
   Ensure Kubernetes RBAC prevents regular users from creating or patching `PersistentVolume` objects directly. PV creation must be restricted to automated CSI provisioners.
3. **Path Traversal Sanity Gate**:
   Implement an admission webhook or Kyverno rule validating that `spec.nfs.path` and CSI `subDir` attributes do not contain `..` directory traversal sequences.
4. **Audit Logging & Monitoring**:
   * Enable agent audit logging via `--enable-audit` ([values.yaml](../charts/nfs-quota-agent/values.yaml)).
   * Monitor Prometheus metrics for `QuotaStatusFailed` conditions.
   * Configure host-level `auditd` monitoring on `/etc/projects` and `/etc/projid` to detect unauthorized out-of-band modifications.

---

## 7. Unverified / Needs Confirmation

1. **Empirical Capability Testing**: Verification whether `privileged: false` with `SYS_ADMIN`, `DAC_OVERRIDE`, `FOWNER`, `SYS_RESOURCE` fully succeeds for `xfs_quota` and `btrfs` without host mount namespace access requires testing on live RHEL/XFS and Ubuntu/ext4 kernel nodes.
2. **`/dev` Granular Device Mount**: Confirming whether `xfs_quota` operates correctly when mounted with only specific block device nodes (e.g., `/dev/sda1`) rather than host `/dev` depends on system `libxcmd` storage device enumeration behaviors.

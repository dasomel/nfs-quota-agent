<!-- markdownlint-disable MD013 -->
# CNCF Sandbox Readiness & Strategy Roadmap

This document outlines the strategic positioning, architectural capabilities, evidence-backed readiness status, and CNCF Sandbox roadmap for **nfs-quota-agent**.

---

## Phase 1: Project Identity & Core Positioning

### 1. Core Positioning Answer

**Question**: Does `nfs-quota-agent` solve a shared filesystem quota problem that Kubernetes `ResourceQuota` and CSI drivers do not solve, in an independent, reusable way?

**Answer: YES.**

#### Technical Reasoning

1. **Gap in Kubernetes `ResourceQuota` & `LimitRange`**:
   - `ResourceQuota` operates exclusively at the Kubernetes API admission layer. It caps the cumulative capacity requested by `PersistentVolumeClaim` (PVC) objects within a namespace.
   - `ResourceQuota` has **no mechanism or visibility** to enforce disk limits on the underlying filesystem. If a pod writes data beyond the PVC's requested capacity on an NFS share, `ResourceQuota` cannot detect, prevent, or stop the write operation.

2. **Gap in CSI Drivers & NFS Provisioners**:
   - NFS provisioners (e.g., `csi-driver-nfs` or `nfs-subdir-external-provisioner`) create subdirectories on an NFS export and bind Kubernetes `PersistentVolume` (PV) objects to them.
   - Standard NFS protocol mounts (NFSv3 / NFSv4) do **not** enforce capacity limits on subdirectories on the client side. NFS client mount options cannot set or manage server-side kernel quotas.
   - Consequently, a single application writing to an NFS PV can consume 100% of the NFS server's physical storage array, causing a noisy-neighbor Denial of Service (DoS) for all other workloads sharing that NFS export.

3. **Gap in Ad-hoc Quota Scripts**:
   - Unmanaged shell scripts, cron jobs, or manual `xfs_quota`/`setquota` invocations lack integration with the Kubernetes API Server.
   - They fail to provide real-time PV watch event reconciliation, declarative policy custom resources, status write-back to PV annotations (`nfs.io/quota-status`), Prometheus metrics, audit logging, or safety-guarded orphan directory cleanup.

4. **The `nfs-quota-agent` Solution**:
   - Deployed on the NFS server node (via hostPath access to the export and `/etc/projects`), `nfs-quota-agent` bridges Kubernetes PV lifecycle events with Linux kernel filesystem quota subsystems (XFS project quotas, ext4 project quotas, and Btrfs qgroups).
   - It automatically maps PVC requested storage to filesystem project IDs and enforces strict, kernel-level hard byte limits directly on the server host.

---

### 2. Multi-Tenancy & Problem Definition

In shared storage architectures, multiple Kubernetes namespaces and tenants store data on a single NFS filesystem export. Without server-side project quota enforcement, storage isolation relies on trust. `nfs-quota-agent` delivers true storage multi-tenancy at the kernel level for NFS-backed Kubernetes volumes.

---

### 3. Supported Filesystems & Scope Boundaries

- **XFS**: Enforces project quotas using `xfs_quota` (requires `prjquota` mount option). Verified on real kernel host.
- **ext4**: Enforces project quotas using `setquota` / `chattr` (requires `prjquota` mount option, Linux kernel 4.5+, and `quota_tree` kernel module).
- **Btrfs**: Enforces qgroup limits using `btrfs qgroup limit` (target directories must be subvolumes with `btrfs quota enable`).
- **Out of Scope**: Data replication, leader election for storage, volume fencing, cluster membership, and HA failover orchestration.
- **HA/DR Strategy**: High availability and failover management are explicitly delegated to external infrastructure tools (such as DRBD, Pacemaker, or storage array replication; see [`docs/ha-dr.md`](ha-dr.md)). The agent provides an active/standby mutation gate (`--ha-active-file`) to prevent concurrent quota mutations during split-brain scenarios without duplicating external HA capabilities.

---

### 4. Reusable Component Architecture

`nfs-quota-agent` is designed as a modular, reusable daemon running on the NFS server host (as a privileged Kubernetes DaemonSet or standalone systemd service):

```text
┌─────────────────┐     ┌─────────────────────────────────────────────────┐
│   Kubernetes    │     │              NFS Server Node                    │
│    API Server   │     │  ┌─────────────────────────────────────────────┐│
│                 │     │  │           nfs-quota-agent                   ││
│  ┌───────────┐  │     │  │  ┌───────────┐    ┌─────────────────────┐   ││
│  │    PV     │◄─┼─────┼──┼──│  Watcher  │    │ Filesystem Quota    │   ││
│  │ (NFS type)│  │     │  │  └───────────┘    │ Engine (xfs/ext4/   │   ││
│  └───────────┘  │     │  │         │          │ btrfs)              │   ││
│                 │     │  │         ▼          └─────────────────────┘   ││
└─────────────────┘     │  │  ┌─────────────────────────────────────┐    ││
                        │  │  │ CommandRunner (xfs_quota/setquota) │    ││
                        │  │  └─────────────────────────────────────┘    ││
                        │  └─────────────────────────────────────────────┘│
                        │                      │                          │
                        │                      ▼                          │
                        │  ┌──────────────────────────────────────────┐   │
                        │  │      NFS Export Filesystem (/data)       │   │
                        │  └──────────────────────────────────────────┘   │
                        └─────────────────────────────────────────────────┘
```

---

### 5. Comparison With Existing Approaches

Each approach below covers part of the problem. The column that matters is where it stops: a shared NFS export where many PVs are subdirectories of one server filesystem falls into the space none of the others reach.

| Approach | What it covers | Where it stops | Shared-export case it leaves open |
| :--- | :--- | :--- | :--- |
| `ResourceQuota` / `LimitRange` | API admission: caps the sum of PVC `requests.storage` per namespace and the size of a single PVC | Admission only. Nothing on the write path checks that a volume stays within its request | A PVC admitted at 10Gi on a shared export can still write until the whole export is full |
| CSI storage capacity tracking (`CSIStorageCapacity`) | Scheduling: the scheduler compares a new volume's size with the capacity a driver reports for a topology segment | Placement before provisioning. The Kubernetes docs call the check "very simplistic", and it does not limit writes after the volume exists | Capacity is reported for the export as a whole, so per-volume growth after binding is not bounded |
| NFS CSI drivers and provisioners | Create a per-volume subdirectory on the export and the matching PV | Provisioning. PV `capacity` is recorded, but no server-side limit is set on the subdirectory | Every subdirectory shares the export's free space with its neighbours |
| Filesystem project quotas set by hand | Real kernel enforcement on XFS, ext4 or Btrfs | No mapping from PVs to directories, no reconcile on PV create, resize or delete, no drift detection, no metrics | Correct on day one, then diverges from the PV set as volumes come and go |
| Cron scripts around `xfs_quota` / `setquota` | Periodic re-application of quotas | Runs on a timer, not on PV events; no status on the PV, no audit trail, no orphan handling | A PV created between runs is unbounded until the next run, and a failed run is silent |
| `nfs-quota-agent` | Watches PVs, applies a project quota (or Btrfs qgroup) per PV on the NFS server, verifies it on disk, and reports status, events, metrics and audit records | Does not replace the provisioner, the scheduler or admission; it runs alongside them (see section 3 for scope) | This is the case it exists for |

Sources for the Kubernetes rows: [storage capacity tracking](https://kubernetes.io/docs/concepts/storage/storage-capacity/), [resource quotas](https://kubernetes.io/docs/concepts/policy/resource-quotas/). How `ResourceQuota` and the agent's optional `QuotaPolicy` interact is described in [`docs/quotapolicy-design.md`](quotapolicy-design.md).

---

### 6. Quota Exceeded Semantics

What happens when a PV reaches its enforced limit:

- **The write fails in the kernel.** The NFS server's filesystem rejects the write that would cross the hard limit. The application sees a failed `write()`, `fsync()` or `close()`; over NFS the error can surface on a later call than the one that queued the data, because the client caches writes. The message is `Disk quota exceeded` (`EDQUOT`) or `No space left on device` (`ENOSPC`). In the Air-Gap E2E's post-recovery over-quota write (Stage D4, run 45483093957: one run per leg, a non-root writer on a fresh NFS mount, kernel NFS server except the Ganesha leg), XFS returned `ENOSPC` on all three of its legs (kind, k3s, Ganesha) with usage within one 1 MiB write block of the hard limit, and Btrfs and ext4 returned `EDQUOT`; the results are recorded in `research/evidence/2026-11.jsonl` (`phase` `export_loss`). These are observations from single runs, not a guarantee: which error appears can also depend on the NFS path, so the E2E check accepts either ([`scripts/e2e/measure-export-loss.py:145-148`](../scripts/e2e/measure-export-loss.py)); local examples are in the README ([`README.md:1581-1605`](../README.md)).
- **The pod is not restarted or evicted by the agent.** Kubernetes does not change the pod's status because a write failed. Whether the workload keeps running, retries or exits is up to the application.
- **Other PVs on the same export are not affected.** Each PV has its own project quota (or qgroup), so one volume reaching its limit does not consume the free space of its neighbours. This isolation is the purpose of the agent.
- **Kubernetes eviction does not see it on client nodes.** Node-pressure eviction watches node-local filesystems (`nodefs`, `imagefs`, `containerfs`) and ephemeral-storage limits cover emptyDir, logs and writable container layers ([node-pressure eviction](https://kubernetes.io/docs/concepts/scheduling-eviction/node-pressure-eviction/), [local ephemeral storage](https://kubernetes.io/docs/concepts/storage/ephemeral-storage/)). NFS PV data lives on the server, so a full PV does not create `DiskPressure` on the nodes that mount it. On the NFS server node itself, if the export shares a filesystem with `/var/lib/kubelet`, unbounded export growth could create `DiskPressure` there; per-PV quotas bound that growth.
- **How it becomes visible today.**
  - Metrics: `nfs_quota_used_bytes`, `nfs_quota_limit_bytes` and `nfs_quota_used_percent`, labelled with the volume and its claim (`pv`, `pvc`, `namespace`).
  - Alerts: the chart's `PrometheusRule` defines `NFSQuotaUsageHigh` (above 90% for 5 minutes) and `NFSQuotaUsageExceeded` (at or above 100% for 5 minutes) ([`charts/nfs-quota-agent/templates/prometheusrule.yaml:51-66`](../charts/nfs-quota-agent/templates/prometheusrule.yaml)). The rule is off by default (`metrics.prometheusRule.enabled: false`, [`charts/nfs-quota-agent/values.yaml:331-332`](../charts/nfs-quota-agent/values.yaml)).
  - The `status` command marks a directory `EXCEEDED` at 100% ([`internal/status/display.go:138`](../internal/status/display.go)), and the web UI shows usage per directory.
- **What does not change.** The `nfs.io/quota-status` annotation reports whether the quota was applied (`applied`, `failed`), not how full the volume is ([`README.md:680`](../README.md)). With Events enabled, the active agent emits `QuotaNearLimit` (above 90%) and `QuotaExceeded` (at 100%) on the PV from its sampled usage ([`internal/agent/usage_events.go:60-147`](../internal/agent/usage_events.go)); this is unit-tested only, not observed in a cluster.
- **Recovery.** Delete data, or expand the PVC where the StorageClass and driver allow it. The agent reads the bound PV's capacity after Kubernetes finishes the resize and raises the quota on its next reconcile ([`docs/quotapolicy-design.md:194-210`](quotapolicy-design.md)). Lowering a quota below current usage is refused by the shrink guard and reported as `QuotaShrinkRejected`.

---

### 7. Unsupported and Unverified Combinations

Stated plainly so the support matrix can be trusted. "Verified" claims and their evidence live in [`hack/compatibility-matrix.json`](../hack/compatibility-matrix.json).

**Not supported (the quota is not enforced, or the agent refuses):**

- **ext4 with a root writer over `no_root_squash`.** The kernel waives ext4 project quota hard limits for a writer holding `CAP_SYS_RESOURCE`, so a root-owned pod writing through an export with `no_root_squash` bypasses the limit ([`README.md:291`](../README.md)). Use `root_squash` (the default) and non-root workloads, or use XFS or Btrfs, which enforce for root writers too.
- **Btrfs targets that are plain directories.** The agent refuses a path that is not a subvolume ([`internal/quota/btrfs.go:62`](../internal/quota/btrfs.go)), and `btrfs quota enable` must already be on. A provisioner that creates each volume as an ordinary directory therefore gets no Btrfs quota unless an operator pre-creates subvolumes.
- **Filesystems other than XFS, ext4 and Btrfs** (for example ZFS, NTFS, or an export backed by another NFS mount). The agent stops with `unsupported filesystem type` ([`internal/agent/agent.go:958`](../internal/agent/agent.go)).
- **ext4 without project quota support on the host.** The filesystem needs the `project,quota` features, a `prjquota` mount and the `quota_tree` / `quota_v2` kernel modules; minimal cloud kernels can lack the modules, and the mount then fails with an error that looks like corruption.
- **Running the agent off the NFS server node, or unprivileged.** Quotas are applied to the server's local filesystem, so the agent must run privileged on that host.

**Implemented but not verified:**

- **NFS-Ganesha on ext4 or Btrfs.** Ganesha (FSAL_VFS, NFSv4) is verified on XFS only, in kind, in a single CI run.
- **Kubernetes distributions other than kind and k3s** (kubeadm, OpenShift, managed services) have not been exercised. k3s 1.35 and 1.36 were verified in a manual session; the automated k3s leg covers XFS only.
- **linux/arm/v7** is build-verified only; no functional run has happened on it.
- **Multi-device Btrfs** (RAID profiles across disks) has not been tested; the E2E uses a single loopback device.
- **A `PodDisruptionBudget` on the agent DaemonSet** fails closed on k3s v1.36.3, because DaemonSets do not implement the scale subresource; Helm rolling upgrades are unaffected.

---

## Readiness Status Table by Phase

All 10 phases from strategic issue [#81](https://github.com/dasomel/nfs-quota-agent/issues/81) are tracked below with verified evidence citations pointing to source paths, commit shas, or merged PRs in the repository (99 items: 80 DONE, 14 PARTIAL, 5 OPEN, counts changed on 2026-11-16 when the NFS-Ganesha E2E leg landed).

| Phase | Item | Status | Evidence | Next Step |
| :--- | :--- | :---: | :--- | :--- |
| **Phase 1** | Define shared storage quota problem | **DONE** | [`docs/cncf-readiness-draft.md:16-33`](cncf-readiness-draft.md), [`docs/IMPLEMENTATION-STATUS.md:7-9`](IMPLEMENTATION-STATUS.md) | Maintain alignment with Kubernetes SIG Storage updates |
| **Phase 1** | Document operational pain points | **DONE** | [`docs/cncf-readiness-draft.md:21-25`](cncf-readiness-draft.md), [`docs/ADOPTION-GUIDE.md:3-32`](ADOPTION-GUIDE.md) | Gather additional enterprise workload case studies |
| **Phase 1** | Contrast with ResourceQuota | **DONE** | [`docs/cncf-readiness-draft.md:17-20`](cncf-readiness-draft.md), comparison table [`docs/cncf-readiness-draft.md:81-96`](cncf-readiness-draft.md), [`docs/quotapolicy-design.md:131-158`](quotapolicy-design.md) | Track Kubernetes API ResourceQuota capacity proposals |
| **Phase 1** | Contrast with CSI driver quotas | **DONE** | [`docs/cncf-readiness-draft.md:21-25`](cncf-readiness-draft.md), comparison table [`docs/cncf-readiness-draft.md:81-96`](cncf-readiness-draft.md), [`README.md:9-14`](../README.md) | Monitor CSI VolumeLimits / VolumeStats API enhancements |
| **Phase 1** | Contrast with ad-hoc quota scripts | **DONE** | [`docs/cncf-readiness-draft.md:26-34`](cncf-readiness-draft.md), comparison table [`docs/cncf-readiness-draft.md:81-96`](cncf-readiness-draft.md), [`README.md:9-14`](../README.md) | Emphasize real-time reconciliation in user guides |
| **Phase 1** | Connect XFS project quota to K8s | **DONE** | [`internal/quota/xfs.go:20-59`](../internal/quota/xfs.go), [`docs/architecture.md:85-102`](architecture.md) | Track newer `xfsprogs` release command compatibility |
| **Phase 1** | Document ext4/Btrfs scope & differences | **DONE** | [`docs/cncf-readiness-draft.md:43-48`](cncf-readiness-draft.md), unsupported and unverified combinations [`docs/cncf-readiness-draft.md:115-135`](cncf-readiness-draft.md), quota-exceeded semantics [`docs/cncf-readiness-draft.md:98-113`](cncf-readiness-draft.md), [`hack/compatibility-matrix.json:11-22`](../hack/compatibility-matrix.json) | Maintain automated real-kernel ext4 E2E validation |
| **Phase 1** | Define project scope & non-goals | **DONE** | [`docs/cncf-readiness-draft.md:48-55`](cncf-readiness-draft.md), [`docs/ha-dr.md:5-30`](ha-dr.md) | Re-evaluate non-goals if storage clustering is considered |
| **Phase 1** | Reusable component architecture doc | **DONE** | [`docs/architecture.md:1-102`](architecture.md), [`docs/cncf-readiness-draft.md:53-77`](cncf-readiness-draft.md) | Present architecture overview to CNCF Storage TAG |
| **Phase 2** | PV/PVC to quota mapping structure | **DONE** | [`internal/pvpath/pvpath.go:34-60`](../internal/pvpath/pvpath.go), [`internal/agent/agent.go:2229-2273`](../internal/agent/agent.go), PR #107 | Hard-reject fallback path on StorageClass boundary mismatch |
| **Phase 2** | Namespace/workload policy model | **DONE** | [`docs/quotapolicy-design.md:1-120`](quotapolicy-design.md), [`internal/apis/quota/v1alpha1/types.go:212-259`](../internal/apis/quota/v1alpha1/types.go) | Evaluate pod/workload selector policies beyond namespace scope |
| **Phase 2** | Declarative API/CRD quota management | **DONE** | [`internal/apis/quota/v1alpha1/types.go:20-80`](../internal/apis/quota/v1alpha1/types.go), [`charts/nfs-quota-agent/crds/`](../charts/nfs-quota-agent/crds/) | Graduate `v1alpha1` to `v1beta1` following multi-cluster tests |
| **Phase 2** | Controller/operator architecture | **DONE** | [`internal/agent/policy.go:1-61`](../internal/agent/policy.go), [`docs/IMPLEMENTATION-STATUS.md:38-46`](IMPLEMENTATION-STATUS.md) | Maintain controller decoupled inside DaemonSet architecture |
| **Phase 2** | Dynamic provisioning / CSI integration | **DONE** | [`internal/agent/agent.go:1261-1276`](../internal/agent/agent.go), [`docs/architecture.md:97-100`](architecture.md) | Test interoperability with external out-of-tree CSI provisioners |
| **Phase 2** | Multi-NFS server / backend support | **PARTIAL** | [`docs/architecture.md:65-80`](architecture.md), [`internal/agent/agent.go:1448-1462,2493-2506`](../internal/agent/agent.go) (single export base path and single `--fs-type`) | Support per-export server identities and heterogeneous storage backends |
| **Phase 2** | HA & failover strategy | **PARTIAL** | [`docs/ha-dr.md:1-65`](ha-dr.md), [`docs/quotapolicy-design.md:180-210`](quotapolicy-design.md), [`cmd/nfs-quota-agent/main.go:257`](../cmd/nfs-quota-agent/main.go) (file-gated `--ha-active-file`) | Implement `coordination.k8s.io` Lease leader election for active writers |
| **Phase 2** | Idempotent reconciliation guarantee | **DONE** | [`internal/agent/agent.go:1359-1369`](../internal/agent/agent.go), [`internal/agent/agent.go:1566-1569`](../internal/agent/agent.go), [`internal/quota/project.go:40-50`](../internal/quota/project.go) | Maintain zero-mutation verification across periodic sync loops |
| **Phase 2** | Quota drift detection & reconcile | **DONE** | [`internal/quotapolicy/status.go:261`](../internal/quotapolicy/status.go), [`docs/quotapolicy-design.md:834-877`](quotapolicy-design.md), PR #70 | Add automated alerting trigger when `Drifted` is observed |
| **Phase 2** | Large-scale PV/PVC scalability test | **DONE** | [`internal/agent/watch_storm_test.go`](../internal/agent/watch_storm_test.go) `BenchmarkWatchPVsEventStorm` (100-2,000 PVs through watch -> reconcile queue -> ensureQuota, correctness asserted every run; stubbed quota runner), CI run 42463014561 | Keep stubbed controller timings separate from real-filesystem Stage D2 measurements below |
| **Phase 3** | XFS project quota production test | **PARTIAL** | [`hack/compatibility-matrix.json:5-10`](../hack/compatibility-matrix.json), [`.github/workflows/e2e-airgap.yaml:43`](../.github/workflows/e2e-airgap.yaml), [`scripts/e2e/manifests/test-writer.yaml:13-25`](../scripts/e2e/manifests/test-writer.yaml), PR #142 (NFS wire path), PR #155 (Stage D non-root/root EDQUOT) | Run validation across diverse enterprise Linux distributions (RHEL/Rocky/SLES) |
| **Phase 3** | ext4 quota support verification | **DONE** | [`.github/workflows/e2e-airgap.yaml:43,123-138`](../.github/workflows/e2e-airgap.yaml) (`quota_tree`/`quota_v2`), [`scripts/e2e/setup-fs-nfs.sh:26-119`](../scripts/e2e/setup-fs-nfs.sh), [`internal/quota/report.go:293-432`](../internal/quota/report.go), [`AGENTS.md:27-29`](../AGENTS.md), PR #155 (closes #149) | Done: [`hack/compatibility-matrix.json:11-16`](../hack/compatibility-matrix.json) now records ext4 as verified (main run 41930165167); keep `root_squash` guidance visible for operators |
| **Phase 3** | Btrfs support verification & status | **DONE** | [`.github/workflows/e2e-airgap.yaml:43,122`](../.github/workflows/e2e-airgap.yaml), [`scripts/e2e/setup-fs-nfs.sh:120-196`](../scripts/e2e/setup-fs-nfs.sh), [`scripts/e2e/run-airgap-e2e.sh:194-207`](../scripts/e2e/run-airgap-e2e.sh), [`AGENTS.md:25`](../AGENTS.md), PR #155 (closes #149) | Done: [`hack/compatibility-matrix.json:17-22`](../hack/compatibility-matrix.json) now records btrfs as verified (main run 41930165167); extend to multi-device btrfs if requested |
| **Phase 3** | Per-filesystem capability detection | **DONE** | [`internal/quota/detect.go:62-80`](../internal/quota/detect.go), [`internal/agent/agent.go:798-836`](../internal/agent/agent.go) | Add pre-apply kernel probe checking filesystem mount flags |
| **Phase 3** | Safe failure for unsupported fs | **DONE** | [`internal/agent/agent.go:818-844`](../internal/agent/agent.go), [`docs/IMPLEMENTATION-STATUS.md:11-16`](IMPLEMENTATION-STATUS.md) | Surface unsupported filesystem errors in Kubernetes Events |
| **Phase 3** | NFS server compatibility testing | **DONE** | [`.github/workflows/e2e-airgap.yaml:139`](../.github/workflows/e2e-airgap.yaml), [`scripts/e2e/manifests/test-writer.yaml:13-25`](../scripts/e2e/manifests/test-writer.yaml), [`scripts/e2e/manifests/pvc-e2e.yaml:1-20`](../scripts/e2e/manifests/pvc-e2e.yaml), PR #142 (NFS wire path merged; `nfs-kernel-server` on Ubuntu only), [`.github/workflows/e2e-airgap.yaml:250-338`](../.github/workflows/e2e-airgap.yaml) and [`scripts/e2e/ganesha-provider.sh:1-94`](../scripts/e2e/ganesha-provider.sh) (automated userspace nfs-ganesha 6.5-8 FSAL_VFS in CI, run 43877137487; limits: xfs only, kind only, nfs-ganesha 6.5-8 from the Ubuntu archive, NFSv4 only, CI runner only, single run) | Done: kernel nfsd and userspace nfs-ganesha (FSAL_VFS) verified in CI; extend ganesha coverage to ext4/btrfs if broader server coverage is wanted |
| **Phase 3** | Diverse K8s distribution verification | **PARTIAL** | [`hack/compatibility-matrix.json:41-72`](../hack/compatibility-matrix.json) (manual k3s v1.35/1.36 in #4), [`.github/workflows/e2e-airgap.yaml:157-161`](../.github/workflows/e2e-airgap.yaml) (automated Kind v0.27.0 in CI), [`.github/workflows/e2e-airgap.yaml:170-243`](../.github/workflows/e2e-airgap.yaml) and [`scripts/e2e/k3s-provider.sh:1-40`](../scripts/e2e/k3s-provider.sh) (automated k3s v1.34.1+k3s1 in CI, run 43851640987 on xfs; limits: single filesystem xfs, single-node k3s v1.34.1+k3s1, CI runner only) | Verify on vanilla upstream kubeadm, OpenShift, and managed K8s |
| **Phase 3** | Bare-metal / VM / cloud portability | **PARTIAL** | Colima VM arm64 verified in Issue #4 manual session; PR #126 (merged) runs the workflow on GitHub Actions runners | Document reference validation on dedicated bare-metal storage host |
| **Phase 4** | Review and strengthen SECURITY.md | **DONE** | [`SECURITY.md:1-26`](../SECURITY.md), [`SECURITY-ko.md:1-25`](../SECURITY-ko.md), OpenForge standard | Establish dedicated security vulnerability reporting alias |
| **Phase 4** | Least-privilege RBAC review | **DONE** | [`charts/nfs-quota-agent/templates/clusterrole.yaml:1-57`](../charts/nfs-quota-agent/templates/clusterrole.yaml) | Maintain read-only scope for tenant PVCs |
| **Phase 4** | Minimize and document privileged needs | **DONE** | [`docs/security.md:5-45`](security.md), [`SECURITY.md:13-20`](../SECURITY.md) | Investigate rootless/userns execution boundaries on Linux 6.x |
| **Phase 4** | HostPath access threat model | **DONE** | [`docs/security.md:58-129`](security.md), [`docs/ADOPTION-GUIDE.md:43-45`](ADOPTION-GUIDE.md) | Publish formal threat modeling diagram following STRIDE |
| **Phase 4** | Container image vulnerability scan | **DONE** | [`.github/workflows/ci.yaml:496-561`](../.github/workflows/ci.yaml) (job `image-scan` Trivy on built `/tmp/oci-layout`, `severity: 'HIGH,CRITICAL'`, `exit-code: '1'`), PR #156 (closes #150), PR #157 (runtime base `apk upgrade`), PR #164 | Monitor automated PR/main image scan alerts and upstream Alpine package fixes |
| **Phase 4** | Dependency vulnerability scan | **DONE** | [`.github/workflows/ci.yaml:604-608`](../.github/workflows/ci.yaml) (`govulncheck`), PR #108, PR #114 | Maintain automated weekly Dependabot scans |
| **Phase 4** | SBOM generation & release attachment | **DONE** | [`.github/workflows/release.yaml:461-467`](../.github/workflows/release.yaml) (`anchore/sbom-action`), PR #62 | Verify SBOM package URLs against compiled binary hashes |
| **Phase 4** | Container image signing (Cosign) | **DONE** | [`.github/workflows/release.yaml:246`](../.github/workflows/release.yaml) (`cosign sign --yes` on the image digest), PR #102; PR #143 added live-registry digest verification via [`scripts/ci/verify-published-digests.sh:1-113`](../scripts/ci/verify-published-digests.sh) and PR #146 fixed its Docker buildx SIGPIPE handling in [`.github/workflows/release.yaml:955-989`](../.github/workflows/release.yaml) | Exercised on v0.5.0 (run 35736917205); keep monitoring keyless-signing and live-registry verification on tagged releases |
| **Phase 4** | SLSA provenance & build manifest v4 | **DONE** | Commit `037b3f5` (`git log`), `release-manifest.json` v4 (PR #120), `buildx mode=max`; PR #143 live-registry verification in [`scripts/ci/verify-published-digests.sh:1-113`](../scripts/ci/verify-published-digests.sh), with PR #146 Docker buildx SIGPIPE fix in [`.github/workflows/release.yaml:955-989`](../.github/workflows/release.yaml) | Transition to formal SLSA Level 3 builder action |
| **Phase 4** | OpenSSF Scorecard activation | **DONE** | [`.github/workflows/scorecard.yml:1-73`](../.github/workflows/scorecard.yml) (weekly cron + push, SARIF upload), PR #156 (closes #150), PR #159 (Sigstore allowlist), PR #164 (`permissions: read-all`) | Monitor weekly Scorecard scores and address remediations |
| **Phase 4** | OpenSSF Best Practices Badge | **OPEN** | Criteria reviewed in issue #81; badge not yet formally requested | Submit application to OpenSSF Best Practices Badge program |
| **Phase 5** | Unit test coverage expansion | **DONE** | [`internal/quota/report_test.go`](../internal/quota/report_test.go), [`hack/test_verify_release.py`](../hack/test_verify_release.py) (enumerate current `Test*` functions with: `go test -list . ./... \| awk '/^Test/ { count++ } END { print count+0 }'`) | Track and enforce CI line coverage threshold |
| **Phase 5** | Integration test automation | **DONE** | [`.github/workflows/e2e-airgap.yaml:3-15`](../.github/workflows/e2e-airgap.yaml), [`scripts/e2e/run-airgap-e2e.sh:7-13`](../scripts/e2e/run-airgap-e2e.sh) (stages A-E plus D2 and D3 on real-kernel NFS export and xfs/ext4/btrfs filesystems; run 43774470530) | Trigger the Air-Gap E2E for `internal/**` changes too; today its pull-request path filter covers charts, Dockerfile, Makefile, hack, the workflow and scripts/e2e only |
| **Phase 5** | Kubernetes E2E test infrastructure | **DONE** | PR #126 (merged) added [`.github/workflows/e2e-airgap.yaml:3-15`](../.github/workflows/e2e-airgap.yaml), running Kind-based install/quota/upgrade/rollback E2E on `workflow_dispatch`, on `pull_request` scoped to charts/**, Dockerfile, Makefile, hack/**, .github/workflows/e2e-airgap.yaml and scripts/e2e/**, and on a weekly `schedule` (Mondays 03:00 UTC); no `push` trigger (e.g. run 33816790797 and schedule run 36401209824, both success) | Both earlier next steps are done — the real-NFS variant landed in PR #142 and the weekly schedule now covers main; keep the matrix green |
| **Phase 5** | Real NFS server quota E2E test | **DONE** | PR #142 (merged 2026-09-04, `6df69a3`) routes the writer pod through a real NFSv4 PVC mount instead of the Kind-node hostPath ([`scripts/e2e/manifests/test-writer.yaml:13-19`](../scripts/e2e/manifests/test-writer.yaml), [`scripts/e2e/manifests/pvc-e2e.yaml`](../scripts/e2e/manifests/pvc-e2e.yaml)): the writer's `/mnt/nfs` mounts `172.18.0.1:/srv/nfs-export/pvc-e2e ... type nfs4 (vers=4.2)`, a 120MiB write fails `ENOSPC` at the 100Mi project quota hard limit, Stage D and Stage E both PASSED, 0 registry pulls (pre-merge run 33824912941; now exercised on main weekly, e.g. run 36401209824) | Add an NFS-server variant outside the Kind harness if broader server coverage is wanted |
| **Phase 5** | Per-filesystem regression tests | **DONE** | [`.github/workflows/e2e-airgap.yaml:43`](../.github/workflows/e2e-airgap.yaml) (matrix `fs: [xfs, ext4, btrfs]`), [`scripts/e2e/setup-fs-nfs.sh:80-196`](../scripts/e2e/setup-fs-nfs.sh), [`scripts/e2e/run-airgap-e2e.sh:163-207,413-443`](../scripts/e2e/run-airgap-e2e.sh), PR #155 (closes #149) | Maintain matrix tests across upstream kernel bumps |
| **Phase 5** | K8s version compatibility matrix | **DONE** | [`hack/compatibility-matrix.json:1-80`](../hack/compatibility-matrix.json), [`hack/validate-compatibility-matrix.py`](../hack/validate-compatibility-matrix.py), PR #101 | Re-run quarterly compatibility validation |
| **Phase 5** | Upgrade / downgrade test automation | **DONE** | PR #126 (merged) Stage E automates Helm upgrade/rollback with quota preservation checks in [`.github/workflows/e2e-airgap.yaml`](../.github/workflows/e2e-airgap.yaml) (e.g. run 33816790797, success) | Extend coverage to multi-version upgrade chains |
| **Phase 5** | Failure and recovery testing | **PARTIAL** | [`docs/ha-dr.md:1-65`](ha-dr.md), [`cmd/nfs-quota-agent/main.go:257`](../cmd/nfs-quota-agent/main.go) (`--ha-active-file` tested; crash restart manual in #4); Air-Gap E2E Stage D3 ([`scripts/e2e/measure-restart-recovery.py`](../scripts/e2e/measure-restart-recovery.py)), run 43774470530: the agent pod was force-deleted mid-burst (60 PVs, 10-11 applied before the kill) on xfs, ext4 and btrfs; the replacement pod was Ready in 10.8-11.6 s and all 60 PVs were applied 32.6-34.0 s after the kill, with project mapping files (qgroups on btrfs) consistent for all 60 paths. Stage D4 ([`scripts/e2e/measure-export-loss.py:159-234`](../scripts/e2e/measure-export-loss.py)), run 45483093957: across xfs, btrfs, k3s xfs, Ganesha xfs and ext4, the NFS export was stopped while 3 new PV quotas were applied locally; native IDs and mappings remained consistent, the agent pod was unchanged, and a non-root over-quota write failed over a fresh NFS mount. Outages lasted only until all 3 new PVs were applied, so this does not establish tolerance of long outages; `recovery_to_all_applied_seconds` is negative (-0.219 to -0.825) because every PV was applied before NFS returned. D4b backing-filesystem unmount is skipped by design because the agent hostPath bind keeps it mounted (code inference). | Cover node reboot and backing-storage loss under a live agent |
| **Phase 5** | Concurrent quota operation test | **DONE** | [`internal/agent/reconcile_queue_test.go`](../internal/agent/reconcile_queue_test.go), PR #106 (in-memory reconcile queue race test; concurrent filesystem operations unexercised) | Maintain Stage D2 binding-inclusive and pre-bound bursts on all three real filesystems |
| **Phase 5** | Quota exhaustion scenario test | **DONE** | PR #126 (merged) Stage D automates a 120MiB write on a 100MiB quota failing with EDQUOT in [`.github/workflows/e2e-airgap.yaml`](../.github/workflows/e2e-airgap.yaml) (e.g. run 33816790797, success) | Ensure metrics and alerts emit on quota exhaustion |
| **Phase 5** | Scalability & performance benchmark | **DONE** | Controller pipeline (stubbed quota runner), CI run 42712214584 (linux/amd64, 4 vCPU, -benchtime=1x): 0.572 / 0.782 / 1.045 / 1.787 ms per PV at 100 / 500 / 1,000 / 2,000 PVs. Real filesystem, Air-Gap E2E Stage D2 ([`scripts/e2e/measure-enforcement-latency.py`](../scripts/e2e/measure-enforcement-latency.py)), run 43152515457 (kernel 7.0.0-1019-azure, 4 vCPU, 100 PVs, agent QPS 50 / burst 100): burst with PVC binding in the clock 23.896 s (xfs), 24.368 s (ext4), 25.713 s (btrfs), limited by PVC binding (binder-side); pre-bound PVs through the watch path 12.992 s (xfs), 8.080 s (ext4), 13.528 s (btrfs); before the QPS change the same burst took 39.5 s / 65.1 s / 39.3 s (run 42744896380); per-phase histogram, run 43249656424: exact ratios derived from recorded seconds are 11.120/11.526 (xfs), 8.847/9.477 (ext4), 9.601/10.209 (btrfs) for work under the global lock (apply + verify + status update) / pre-bound wall time, and 32.705/43.842 (xfs), 26.385/35.415 (ext4), 28.403/38.017 (btrfs) for lock wait / summed phase time; lock wait sums across four workers. Recorded inputs: [`research/evidence/2026-11.jsonl:58-66`](../research/evidence/2026-11.jsonl). Each filesystem has one run on a different runner VM with a kind control plane; these are not production-cluster measurements | Global `a.mu` hold-time reduction is designed but deferred in issue #81; if resumed, repeat at 1,000 PVs after moving work outside the lock |
| **Phase 6** | Standardized Prometheus metrics | **DONE** | [`internal/metrics/metrics.go:140-172`](../internal/metrics/metrics.go), [`docs/IMPLEMENTATION-STATUS.md:28-36`](IMPLEMENTATION-STATUS.md) | Ensure OpenMetrics specification compliance |
| **Phase 6** | Usage / limit / violation metrics | **DONE** | [`internal/metrics/metrics.go:176-242,379-429`](../internal/metrics/metrics.go) (`nfs_quota_used_bytes`, `nfs_quota_limit_bytes`, `nfs_quota_warning_count`) | Introduce cardinality limits for project ID labels |
| **Phase 6** | Controller reconciliation metrics | **DONE** | [`internal/metrics/metrics.go:261-277`](../internal/metrics/metrics.go) (`reconcile_queue_depth`, `reconcile_total`, `reconcile_duration_seconds_sum`), [`internal/metrics/phase_metrics.go:26-47`](../internal/metrics/phase_metrics.go) (`nfs_quota_agent_reconcile_phase_duration_seconds{phase}`), [`internal/agent/agent.go:582-601`](../internal/agent/agent.go) | Add QuotaPolicy CRD reconciliation duration histograms |
| **Phase 6** | Error and retry metrics | **DONE** | [`internal/metrics/metrics.go:109-124,266-312`](../internal/metrics/metrics.go) (`reconcile_retries_total{reason}`, `reconcile_backoff_seconds` histogram), [`internal/agent/retry_metrics.go:1-81`](../internal/agent/retry_metrics.go), [`charts/nfs-quota-agent/dashboards/nfs-quota-agent.json:116-160`](../charts/nfs-quota-agent/dashboards/nfs-quota-agent.json), PR #160 (closes #152) | Maintain bounded reason cardinality against future reconcile additions |
| **Phase 6** | Structured logging standardization | **DONE** | [`cmd/nfs-quota-agent/main.go:258-366`](../cmd/nfs-quota-agent/main.go), [`internal/audit/logger.go:1-90`](../internal/audit/logger.go), PR #111 | Verify structured JSON formatting with log collectors |
| **Phase 6** | Kubernetes Events integration | **DONE** | [`internal/events/events.go:17-104`](../internal/events/events.go) (`events.k8s.io/v1`), [`charts/nfs-quota-agent/templates/clusterrole.yaml:58-79`](../charts/nfs-quota-agent/templates/clusterrole.yaml) (gated on `events.enabled`), [`docs/adr/0002-kubernetes-events-and-retry-metrics.md:1-50`](adr/0002-kubernetes-events-and-retry-metrics.md) (ADR-0002 option D accepted), PR #154, PR #158, PR #160 (closes #152) | Monitor event volume and client-side aggregation under cluster scale |
| **Phase 6** | Grafana dashboard provision | **DONE** | [`charts/nfs-quota-agent/dashboards/nfs-quota-agent.json:1-1450`](../charts/nfs-quota-agent/dashboards/nfs-quota-agent.json), [`charts/nfs-quota-agent/templates/dashboard-configmap.yaml:1-20`](../charts/nfs-quota-agent/templates/dashboard-configmap.yaml), [`scripts/ci/check-dashboard-metrics.py:1-206`](../scripts/ci/check-dashboard-metrics.py), [`.github/workflows/ci.yaml:157-158`](../.github/workflows/ci.yaml) (`check-dashboard-metrics.py` CI step), PR #153 (closes #151) | Solicit user feedback on dashboard alert thresholds and panel layouts |
| **Phase 6** | Troubleshooting guide | **DONE** | [`docs/troubleshooting.md:1-518`](troubleshooting.md), [`README.md:1671-1732`](../README.md#troubleshooting), [`AGENTS.md:21,27`](../AGENTS.md) (ext4 `quota_tree`, limit rounding) | Keep the guide's commands in step with the CLI |
| **Phase 6** | Production operations guide | **DONE** | [`docs/ADOPTION-GUIDE.md:1-45`](ADOPTION-GUIDE.md), [`docs/ha-dr.md:1-80`](ha-dr.md), [`docs/IMPLEMENTATION-STATUS.md:47-55`](IMPLEMENTATION-STATUS.md) | Document disaster recovery runbook for NFS export failure |
| **Phase 7** | Apache-2.0 CNCF-compatible license | **DONE** | [`LICENSE:1-190`](../LICENSE), PR #99, PR #108 (license check automation) | Continuously verify new dependencies via `dependency-review` |
| **Phase 7** | Strengthened CONTRIBUTING.md | **DONE** | [`CONTRIBUTING.md:1-148`](../CONTRIBUTING.md), commit `887fac0` (DCO sign-off convention) | Solicit feedback from new external contributors |
| **Phase 7** | Confirmed CODE_OF_CONDUCT.md | **DONE** | [`CODE_OF_CONDUCT.md:1-21`](../CODE_OF_CONDUCT.md) (Contributor Covenant v2.1), [`CODE_OF_CONDUCT-ko.md`](../CODE_OF_CONDUCT-ko.md) | Ensure moderation contact address is tested |
| **Phase 7** | Documented MAINTAINERS.md | **DONE** | [`MAINTAINERS.md:1-19`](../MAINTAINERS.md), [`MAINTAINERS-ko.md:1-19`](../MAINTAINERS-ko.md), commit `887fac0` | Add co-maintainers as contributor base grows |
| **Phase 7** | Adopted GOVERNANCE.md | **DONE** | [`GOVERNANCE.md:1-73`](../GOVERNANCE.md), [`GOVERNANCE-ko.md:1-72`](../GOVERNANCE-ko.md), commit `887fac0` | Transition to 3+ maintainer voting model when eligible |
| **Phase 7** | Configured CODEOWNERS | **DONE** | [`.github/CODEOWNERS:1-6`](../.github/CODEOWNERS) (reviews routed to `@dasomel`) | Update CODEOWNERS upon onboarding additional maintainers |
| **Phase 7** | DCO convention documented | **DONE** | [`CONTRIBUTING.md:120-138`](../CONTRIBUTING.md), commit `887fac0` | Consider adding automated DCO check bot |
| **Phase 7** | Issue & PR templates | **DONE** | [`.github/ISSUE_TEMPLATE/`](../.github/ISSUE_TEMPLATE/), [`.github/pull_request_template.md`](../.github/pull_request_template.md) | Add specialized bug template for filesystem quota errors |
| **Phase 7** | Documented release policy | **DONE** | [`GOVERNANCE.md:57-63`](../GOVERNANCE.md), [`docs/release-egress-block.md:1-70`](release-egress-block.md) | Document end-of-life and backport policies |
| **Phase 7** | Semantic versioning policy | **DONE** | [`GOVERNANCE.md:61-62`](../GOVERNANCE.md) (SemVer 2.0.0 compliance specified) | Enforce API compatibility checking in CI |
| **Phase 7** | Maintained public roadmap | **DONE** | [`docs/cncf-readiness-draft.md`](cncf-readiness-draft.md), Issue #81 | Review and update roadmap quarterly |
| **Phase 7** | External contributor onboarding | **PARTIAL** | [`CONTRIBUTING.md`](../CONTRIBUTING.md), [`Makefile`](../Makefile), [`docs/ADOPTION-GUIDE.md`](ADOPTION-GUIDE.md) | Curate and label issues with `good first issue` |
| **Phase 8** | Minimal external install path | **DONE** | [`charts/nfs-quota-agent/`](../charts/nfs-quota-agent/), [`docs/ADOPTION-GUIDE.md:11-22`](ADOPTION-GUIDE.md) | Test quick-install script on lightweight distributions |
| **Phase 8** | Stable Helm chart & packaging | **DONE** | [`charts/nfs-quota-agent/Chart.yaml`](../charts/nfs-quota-agent/Chart.yaml), PR #110 (digest pinning), PR #117 | Publish Helm chart to Artifact Hub |
| **Phase 8** | 10-15 minute Quick Start guide | **DONE** | [`docs/ADOPTION-GUIDE.md:11-22`](ADOPTION-GUIDE.md), [`README.md:19-197`](../README.md) | Validate guide with operators unfamiliar with the project |
| **Phase 8** | Collection of real-world use cases | **PARTIAL** | Multi-tenant isolation use case documented in [`docs/ADOPTION-GUIDE.md`](ADOPTION-GUIDE.md) | Publish formal `ADOPTERS.md` directory |
| **Phase 8** | External user feedback collection | **PARTIAL** | Feedback tracked in GitHub Issues (#13, #14, #26, #5, #81) | Open GitHub Discussions for broader user Q&A |
| **Phase 8** | Expansion of external contributors | **PARTIAL** | Automated bot contributions, multi-model review passes active | Present project at Kubernetes SIG Storage / CNCF meetups |
| **Phase 8** | Tracking adoption & release metrics | **PARTIAL** | GitHub release asset and GHCR pull telemetry available | Publish quarterly pull counts in periodic review report |
| **Phase 8** | Public organization adoption evidence | **OPEN** | No formal organization adoption case study published yet | Solicit public testimonials from enterprise cluster operators |
| **Phase 8** | Presentations, blog posts & demos | **OPEN** | Technical design documented; external blog posts pending | Draft technical blog post on Linux project quotas in K8s |
| **Phase 9** | Review CNCF Sandbox criteria | **DONE** | Documented in [`docs/cncf-readiness-draft.md`](cncf-readiness-draft.md) and Issue #81 | Review CNCF Sandbox guidelines quarterly |
| **Phase 9** | CNCF Storage TAG engagement | **PARTIAL** | Documented shared storage gap in [`docs/cncf-readiness-draft.md:7-40`](cncf-readiness-draft.md) | Prepare project overview deck for CNCF Storage TAG |
| **Phase 9** | Relationship with K8s SIG Storage | **PARTIAL** | Internal gap analysis in [`docs/cncf-readiness-draft.md:17-25`](cncf-readiness-draft.md); formal K8s SIG Storage community engagement pending | Engage SIG Storage during quota semantic reviews |
| **Phase 9** | Overlap check with CNCF projects | **DONE** | [`docs/cncf-readiness-draft.md:21-25`](cncf-readiness-draft.md) (differentiated from CSI provisioners and NFS drivers) | Track emerging shared filesystem projects in CNCF Landscape |
| **Phase 9** | Comparison with Sandbox projects | **DONE** | [`docs/cncf-readiness-draft.md:11-34`](cncf-readiness-draft.md) (unique node-level filesystem quota daemon) | Monitor lifecycle of specialized storage node agents |
| **Phase 9** | CNCF Landscape registration | **OPEN** | Requires broader adoption or initial Sandbox review | Submit pull request to `cncf/landscape` under Storage |
| **Phase 9** | Vendor-neutral positioning | **DONE** | [`GOVERNANCE.md:17-25`](../GOVERNANCE.md) (independent majority-vote pathway), [`LICENSE`](../LICENSE) (Apache-2.0) | Ensure all branding and governance remain neutral |
| **Phase 9** | Neutral org transition scenario | **DONE** | [`GOVERNANCE.md:71-73`](../GOVERNANCE.md) (preparatory governance steps documented) | Plan GitHub organization transition (`nfs-quota-agent`) |
| **Phase 9** | CNCF presentation materials | **OPEN** | Technical justification ready in docs; slide deck not yet created | Produce formal slide deck following CNCF Sandbox template |
| **Phase 10** | Clear problem definition & differentiation | **DONE** | [`docs/cncf-readiness-draft.md:7-40`](cncf-readiness-draft.md), [`docs/IMPLEMENTATION-STATUS.md:7-10`](IMPLEMENTATION-STATUS.md) | Keep differentiation current as CSI drivers evolve |
| **Phase 10** | Independent reusable cloud component | **DONE** | [`docs/cncf-readiness-draft.md:53-78`](cncf-readiness-draft.md), [`docs/architecture.md:1-50`](architecture.md) | Maintain zero hard dependencies on platform distributions |
| **Phase 10** | Mature K8s-native API & architecture | **DONE** | [`internal/apis/quota/v1alpha1/types.go`](../internal/apis/quota/v1alpha1/types.go), PR #30, PR #111, PR #125 | Resolve pending maintainer decisions (StorageClass, persistence) |
| **Phase 10** | Verified across 2+ K8s environments | **DONE** | [`.github/workflows/e2e-airgap.yaml:157-161`](../.github/workflows/e2e-airgap.yaml) (automated Kind in CI), [`.github/workflows/e2e-airgap.yaml:170-243`](../.github/workflows/e2e-airgap.yaml) and [`scripts/e2e/k3s-provider.sh:1-40`](../scripts/e2e/k3s-provider.sh) (automated k3s v1.34.1+k3s1 in CI, run 43851640987, stages A-E passed on xfs; limits: single filesystem xfs, single-node k3s v1.34.1+k3s1, CI runner only), [`hack/compatibility-matrix.json:41-72`](../hack/compatibility-matrix.json) (manual k3s v1.35/1.36 in #4) | Extend k3s coverage to ext4/btrfs and add automated verification record on cloud-managed K8s or bare metal |
| **Phase 10** | Stable release & versioning system | **DONE** | `release-manifest.json` v4 (PR #120), offline bundle (PR #117), strict verifier (PR #102), SemVer in [`GOVERNANCE.md:61-63`](../GOVERNANCE.md) | Done — v0.5.1 (2026-11-09) and v0.6.0 (2026-11-13) supersede v0.5.0; verify downloaded bundles with `hack/verify-release.py` |
| **Phase 10** | Security & supply-chain requirements | **DONE** | [`SECURITY.md`](../SECURITY.md), CI egress block ([`.github/workflows/ci.yaml:1-20`](../.github/workflows/ci.yaml)), release egress allowlists (PR #123), Cosign | Done — every job in release.yaml runs `egress-policy: block` (no `egress-policy: audit` remains anywhere in .github/workflows/), verified on the v0.5.0 run 35736917205 |
| **Phase 10** | Public governance & contribution process | **DONE** | [`GOVERNANCE.md`](../GOVERNANCE.md), [`CONTRIBUTING.md`](../CONTRIBUTING.md), [`.github/CODEOWNERS`](../.github/CODEOWNERS), commit `887fac0` | Encourage external contributor participation |
| **Phase 10** | Direction to improve bus factor | **DONE** | [`GOVERNANCE.md:17-25`](../GOVERNANCE.md), [`MAINTAINERS.md:13-16`](../MAINTAINERS.md) (formal transition to 3+ maintainers) | Onboard additional project co-maintainers |
| **Phase 10** | External user / contributor evidence | **PARTIAL** | Multi-party issues, automated tooling, independent reviews active; enterprise directory pending | Create `ADOPTERS.md` to record production users |
| **Phase 10** | Meaningful differentiation in CNCF | **DONE** | [`docs/cncf-readiness-draft.md:11-34`](cncf-readiness-draft.md) (fills the unaddressed server-side shared NFS quota gap) | Highlight complementary operation alongside CSI provisioners |
| **Phase 10** | Mutual benefit for CNCF ecosystem | **DONE** | [`docs/cncf-readiness-draft.md:1-40`](cncf-readiness-draft.md), Issue #81 strategy | Present at CNCF Storage TAG to validate community interest |

---

## Periodic Evidence Review

The following 10-line checklist must be executed once each quarter by maintainers to maintain evidence integrity and detect regressions across dependencies, compatibility, security, and supply-chain controls:

1. **Compatibility Matrix Validation**: Verify that the support matrix matches JSON schema constraints.

   ```bash
   make compat-matrix
   ```

2. **Offline Release Bundle Verification**: Confirm deterministic packaging and offline integrity tests.

   ```bash
   python3 -m pytest hack/test_release_bundle_makefile.py hack/test_make_deterministic_tarball.py -q
   ```

3. **Release Verifier Test Suite**: Ensure offline signature verification and schema parsing pass.

   ```bash
   python3 -m pytest hack/test_verify_release.py -q
   ```

4. **Release Egress Block Phasing**: Inspect StepSecurity egress policies across all release jobs per [`docs/release-egress-block.md`](release-egress-block.md).

   ```bash
   grep -E "(name:|egress-policy:)" .github/workflows/release.yaml
   ```

5. **CI Egress Block Integrity**: Confirm all CI jobs strictly enforce `egress-policy: block`.

   ```bash
   grep "egress-policy:" .github/workflows/ci.yaml | sort | uniq -c
   ```

6. **Dependabot & Dependency Health**: Check open automated dependency updates and security alerts.

   ```bash
   gh pr list --search "author:app/dependabot" --state open
   ```

   Keep the CodeQL sub-actions grouped in Dependabot; check container-builder security patch provenance separately from the release-binary toolchain.

7. **Go Vulnerability Check**: Scan codebase for known Go dependency vulnerabilities.

   ```bash
   go install golang.org/x/vuln/cmd/govulncheck@latest
   govulncheck ./...
   ```

8. **Static Container & Filesystem Vulnerability Scan**: Run Trivy security scanner against the repository.

   ```bash
   trivy fs --severity HIGH,CRITICAL .
   ```

9. **Real-Filesystem E2E Status**: Check all XFS/ext4/btrfs jobs on `ubuntu-latest`, Stages A–E including D2 binding-inclusive/pre-bound bursts and phase timings. Keep stubbed `make bench` controller results separate from real enforcement evidence.

   ```bash
   gh run list --workflow e2e-airgap.yaml -L 5
   ```

10. **Full Unit & Race Detection Test Suite**: Execute all Go tests with data race detector enabled.

    ```bash
    go test -v -race ./...
    ```

For citation integrity, run `python3 scripts/ci/check-doc-citations.py docs/cncf-readiness-draft.md --since <previous-review-commit>`: entirely blank ranges and unmerged PR references fail; drift warnings require a content review even when the checker passes.

### Quarterly Run Record — 2026-09-04

All 10 checks below were re-run against `main` (commit `2e0dbe7`) on macOS (arm64, Go 1.27.0) as part of the #81 evidence refresh. Each entry is the actual command and its real (trimmed) output.

**1. Compatibility matrix schema**
```
$ make compat-matrix
hack/compatibility-matrix.json OK (9 entries across 4 sections, schema hack/compatibility-matrix.schema.json)
compatibility-matrix.json OK (8 entries)
$ echo $?
0
```

**2. Offline release bundle & tarball tests**
```
$ python3 -m pytest hack/test_release_bundle_makefile.py hack/test_make_deterministic_tarball.py -q
..................                                                       [100%]
18 passed in 0.40s
$ echo $?
0
```

**3. Release verifier test suite**
```
$ python3 -m pytest hack/test_verify_release.py -q
.....................................                                  [100%]
37 passed, 2 subtests passed in 3.44s
$ echo $?
0
```

**4. Release egress block phasing**
```
$ grep -E "(name:|egress-policy:)" .github/workflows/release.yaml | grep -c "egress-policy: block"
10
$ awk '/^jobs:/{f=1} f && /^  [a-zA-Z_-]+:$/{print}' .github/workflows/release.yaml | wc -l
      10
$ echo $?
0
```
10/10 jobs set `egress-policy: block`; confirmed live on run 33817436994 (v0.4.2, 10/10 jobs `success`, every job's harden-runner config reports `egress_policy":"block"` and `denied_endpoints":""`, no denial events found in the job logs).

**5. CI egress block integrity**
```
$ grep "egress-policy:" .github/workflows/ci.yaml | sort | uniq -c
  11           egress-policy: block
   1 # release.yaml intentionally stays on egress-policy: audit -- its last
$ echo $?
0
```
Note: that second line was a stale comment at `.github/workflows/ci.yaml:16` — it described the release Image Build job as pending an audit-mode baseline, even though live run 33817436994 shows `release.yaml`'s 10/10 jobs already on `block`. Reported here as out of scope for the docs-only lane; PR #175 has since rewritten the comment to state that `release.yaml` runs every job on `egress-policy: block`.

**6. Dependabot open PRs**
```
$ gh pr list --search "author:app/dependabot" --state open
$ echo $?
0
```
Empty result: no open Dependabot PRs.

**7. Go vulnerability check**
```
$ govulncheck ./...
No vulnerabilities found.
$ echo $?
0
```

**8. Static container & filesystem vulnerability scan (Trivy)**
```
$ trivy fs --severity HIGH,CRITICAL .
[stalls indefinitely pulling mirror.gcr.io/aquasec/trivy-db:2 -- no progress after several minutes on this network]
$ trivy fs --severity HIGH,CRITICAL --skip-db-update .
go.mod (gomod)
==============
Total: 2 (HIGH: 2, CRITICAL: 0)
golang.org/x/mod  CVE-2026-56864  HIGH  fixed  v0.37.0  0.40.0
golang.org/x/mod  CVE-2026-56865  HIGH  fixed  v0.37.0  0.40.0
$ echo $?
0
```
`--skip-db-update` was used because the live vulnerability-DB pull from `mirror.gcr.io/aquasec/trivy-db:2` stalled with no progress; the scan ran against a previously cached local DB instead. Cross-checked why this dependency is present and whether it is exploitable in the actual agent:
```
$ go mod why -m golang.org/x/mod
# golang.org/x/mod
github.com/google/go-licenses/v2
github.com/google/go-licenses/v2/internal/third_party/pkgsite/source
github.com/google/go-licenses/v2/internal/third_party/pkgsite/stdlib
golang.org/x/mod/semver
$ echo $?
0
```
`golang.org/x/mod` is pulled in only by the `go-licenses` tooling dependency, not by the `nfs-quota-agent` binary itself, and `govulncheck ./...` (check 7, run against the actual binary's call graph) reports `No vulnerabilities found`. Reported as a real, unaddressed `go.mod` finding — not exploitable via the shipped binary — and not fixed here as out of scope for this docs-only lane.

**9. Real-filesystem E2E status**
```
$ gh run list --workflow e2e-airgap.yaml -L 5
completed  success  ci(e2e): route the Stage D writer through the NFS wire path (#5)                          ci/5-nfs-wire-path-e2e         pull_request  33824912941  5m11s  2026-09-04T01:13:15Z
completed  failure  ci(e2e): route the Stage D writer through the NFS wire path (#5)                          ci/5-nfs-wire-path-e2e         pull_request  33824157794  5m39s  2026-09-04T01:01:57Z
completed  success  ci(release): verify published image digests against release-manifest.json on the live registry (#5)  ci/5-registry-digest-verify  pull_request  33824094271  4m33s  2026-09-04T01:00:58Z
completed  failure  ci(e2e): route the Stage D writer through the NFS wire path (#5)                          ci/5-nfs-wire-path-e2e         pull_request  33824062106  5m29s  2026-09-04T01:00:31Z
completed  success  release(chart): align Chart.yaml version and appVersion to 0.4.2 for the stable release   release/0.4.2-chart-version    pull_request  33816790797  4m35s  2026-09-03T23:15:21Z
$ echo $?
0
```
Note: run 33824912941 (`ci/5-nfs-wire-path-e2e`, latest in this list) is the successful run behind PR #142, which replaces the Kind `hostPath` writer with a real NFS-wire path; the two earlier `failure` runs on the same branch were iteration before it passed. This moved the "Real NFS server quota E2E test" and "NFS server compatibility testing" rows above (see Phase 3/5).

**10. Full unit & race test suite**
```
$ go test -v -race ./...
ok  	github.com/dasomel/nfs-quota-agent/internal/ui	5.948s
ok  	github.com/dasomel/nfs-quota-agent/internal/util	5.289s
[... all other packages ok, 0 "--- FAIL" lines across the full run ...]
$ echo $?
0
```

### Quarterly Run Record — 2026-09-07

All 10 checks below were re-run on `docs/81-readiness-refresh-v0.4.3` (commit `2b45a13`) on macOS (arm64, Go 1.27.0). Each entry retains real, trimmed output.

**1. Compatibility matrix schema**
```
$ make compat-matrix
hack/compatibility-matrix.json OK (9 entries across 4 sections, schema hack/compatibility-matrix.schema.json)
compatibility-matrix.json OK (8 entries)
```
Exit code: `0`

**2. Offline release bundle & tarball tests**
```
$ python3 -m pytest hack/test_release_bundle_makefile.py hack/test_make_deterministic_tarball.py -q
..................
18 passed in 0.45s
```
Exit code: `0`

**3. Release verifier test suite**
```
$ python3 -m pytest hack/test_verify_release.py -q
.....................................
37 passed, 2 subtests passed in 3.70s
```
Exit code: `0`

**4. Release egress block phasing**
```
$ grep -c "egress-policy: block" .github/workflows/release.yaml
11
```
Exit code: `0`
`release.yaml` now has 11 jobs with `egress-policy: block` (one more than the 2026-09-04 record's observed 10).

**5. CI egress block integrity**
```
$ grep "egress-policy:" .github/workflows/ci.yaml | sort | uniq -c
  12           egress-policy: block
   1 # release.yaml intentionally stays on egress-policy: audit -- its last
```
Exit code: `0`
The stale comment at `.github/workflows/ci.yaml:16` was still unchanged at this check; PR #175 rewrote it afterwards.

**6. Dependabot open PRs**
```
$ gh pr list --search "author:app/dependabot" --state open
(empty)
```
Exit code: `0`

**7. Go vulnerability check**
```
$ govulncheck ./...
No vulnerabilities found.
```
Exit code: `0`
`govulncheck` reported 0 findings.

**8. Static container & filesystem vulnerability scan (Trivy)**
```
$ trivy fs --severity HIGH,CRITICAL .
go.mod (gomod)
Total: 0 (HIGH: 0, CRITICAL: 0)
```
Exit code: `0`
Trivy reported 0 HIGH/CRITICAL findings; the two `golang.org/x/mod` HIGH CVEs in the 2026-09-04 record were fixed by PR #164.

**9. Real-filesystem E2E status**
```
$ gh run list --workflow e2e-airgap.yaml -L 5
completed  success  ci(security): read-only default token permissions + x/mod bump for CVE-2026-56864/56865  Air-Gap E2E Quota Test  ci/scorecard-token-permissions-xmod  pull_request  34072600989  5m40s  2026-09-07T01:18:31Z
completed  success  ci(e2e): add ext4 and btrfs real-kernel quota enforcement to the Air-Gap E2E matrix (#149)  Air-Gap E2E Quota Test  ci/149-e2e-fs-matrix  pull_request  33928273444  5m40s  2026-09-04T23:07:19Z
completed  failure  ci(e2e): add ext4 and btrfs real-kernel quota enforcement to the Air-Gap E2E matrix (#149)  Air-Gap E2E Quota Test  ci/149-e2e-fs-matrix  pull_request  33927824322  5m26s  2026-09-04T23:00:34Z
```
Exit code: `0`
The most recent `e2e-airgap` run succeeded (run 34072600989); the one failure shown is a superseded earlier run on the #149 branch.

**10. Full unit & race test suite**
```
$ go test -race ./...
?    github.com/dasomel/nfs-quota-agent/cmd/nfs-quota-agent  [no test files]
ok   github.com/dasomel/nfs-quota-agent/internal/agent  10.893s
[... 13 further packages ok ...]
```
Exit code: `0`
Total FAIL count: **0** (14 packages `ok`, 1 package `[no test files]`).

### Quarterly Run Record — 2026-09-10

All 10 checks below were re-run against `docs/81-readiness-refresh-2026-09` (commit `60aa69a`, based on `main`) on macOS (arm64, Go 1.27.0) as part of the #81 evidence refresh. Each entry is the actual command and its real output from this run.

**1. Compatibility matrix schema**
```
$ make compat-matrix
hack/compatibility-matrix.json OK (9 entries across 4 sections, schema hack/compatibility-matrix.schema.json)
compatibility-matrix.json OK (8 entries)
```
Exit code: `0`

**2. Offline release bundle & tarball tests**
```
$ python3 -m pytest hack/test_release_bundle_makefile.py hack/test_make_deterministic_tarball.py -q
..................
18 passed in 0.44s
```
Exit code: `0`

**3. Release verifier test suite**
```
$ python3 -m pytest hack/test_verify_release.py -q
.....................................
37 passed, 2 subtests passed in 4.15s
```
Exit code: `0`

**4. Release egress block phasing**
```
$ grep -c "egress-policy: block" .github/workflows/release.yaml
11
```
Exit code: `0`
Unchanged from the 2026-09-07 record (11 jobs on `block`).

**5. CI egress block integrity**
```
$ grep "egress-policy:" .github/workflows/ci.yaml | sort | uniq -c
  12           egress-policy: block
   1 # release.yaml intentionally stays on egress-policy: audit -- its last
```
Exit code: `0`
The stale comment at `.github/workflows/ci.yaml:16` was still unchanged at this check, contradicting check 4's live evidence that `release.yaml` is already fully on `egress-policy: block`; PR #175 rewrote it afterwards.

**6. Dependabot open PRs**
```
$ gh pr list --search "author:app/dependabot" --state open
(empty)
```
Exit code: `0`

**7. Go vulnerability check**
```
$ govulncheck ./...
No vulnerabilities found.
```
Exit code: `0`

**8. Static container & filesystem vulnerability scan (Trivy)**
```
$ trivy fs --severity HIGH,CRITICAL .
go.mod (gomod)
Total: 0 (HIGH: 0, CRITICAL: 0)
```
Exit code: `0`
Unlike the 2026-09-04 record, the live vulnerability-DB pull from `mirror.gcr.io/aquasec/trivy-db:2` succeeded on this run (112.24 MiB downloaded in ~5s) rather than stalling, so no `--skip-db-update` fallback was needed.

**9. Real-filesystem E2E status**
```
$ gh run list --workflow e2e-airgap.yaml -L 5
completed  success  ci(security): read-only default token permissions + x/mod bump for CVE-2026-56864/56865  Air-Gap E2E Quota Test  ci/scorecard-token-permissions-xmod  pull_request  34072600989  5m40s  2026-09-07T01:18:31Z
completed  success  feat(agent): emit events.k8s.io/v1 Events and retry metrics behind events.enabled (#152)  Air-Gap E2E Quota Test  feat/152-events-retry-metrics  pull_request  33928514576  4m46s  2026-09-04T23:11:02Z
completed  success  ci(e2e): add ext4 and btrfs real-kernel quota enforcement to the Air-Gap E2E matrix (#149)  Air-Gap E2E Quota Test  ci/149-e2e-fs-matrix  pull_request  33928273444  5m40s  2026-09-04T23:07:19Z
completed  failure  ci(e2e): add ext4 and btrfs real-kernel quota enforcement to the Air-Gap E2E matrix (#149)  Air-Gap E2E Quota Test  ci/149-e2e-fs-matrix  pull_request  33927824322  5m26s  2026-09-04T23:00:34Z
completed  success  ci(e2e): add ext4 and btrfs real-kernel quota enforcement to the Air-Gap E2E matrix (#149)  Air-Gap E2E Quota Test  ci/149-e2e-fs-matrix  pull_request  33927515895  5m43s  2026-09-04T22:55:45Z
```
Exit code: `0`
No new `e2e-airgap` run since the 2026-09-07 record (still headed by run 34072600989): the commits landed between `2b45a13` and `60aa69a` (agent verification-skill and OpenForge status/behavior-gate tooling) touched none of the workflow's trigger paths (`charts/**`, `Dockerfile`, `Makefile`, `hack/**`, `.github/workflows/e2e-airgap.yaml`, `scripts/e2e/**`), so it correctly did not re-run.

**10. Full unit & race test suite**
```
$ go test -race ./...
?    github.com/dasomel/nfs-quota-agent/cmd/nfs-quota-agent  [no test files]
ok   github.com/dasomel/nfs-quota-agent/internal/agent  10.707s
ok   github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1  6.421s
ok   github.com/dasomel/nfs-quota-agent/internal/audit  1.466s
ok   github.com/dasomel/nfs-quota-agent/internal/cleanup  7.449s
ok   github.com/dasomel/nfs-quota-agent/internal/completion  6.089s
ok   github.com/dasomel/nfs-quota-agent/internal/events  3.371s
ok   github.com/dasomel/nfs-quota-agent/internal/history  2.441s
ok   github.com/dasomel/nfs-quota-agent/internal/metrics  4.340s
ok   github.com/dasomel/nfs-quota-agent/internal/policy  4.842s
ok   github.com/dasomel/nfs-quota-agent/internal/pvpath  7.423s
ok   github.com/dasomel/nfs-quota-agent/internal/quota  3.340s
ok   github.com/dasomel/nfs-quota-agent/internal/quotapolicy  5.280s
ok   github.com/dasomel/nfs-quota-agent/internal/status  7.732s
ok   github.com/dasomel/nfs-quota-agent/internal/ui  4.068s
ok   github.com/dasomel/nfs-quota-agent/internal/util  6.297s
```
Exit code: `0`
Total FAIL count: **0** (14 packages `ok`, 1 package `[no test files]`).

---

### Periodic Evidence Review — 2026-09-29

Reviewed against `657d95f` after v0.5.0 and 29 commits landed since the 2026-09-17 no-drift check (`bb66077`). **No item's status changed** — the table stays 75 DONE / 17 PARTIAL / 7 OPEN — but evidence drift was found and corrected in 14 rows.

**Why a green citation check missed it.** `scripts/ci/check-doc-citations.py` reports all citations valid, but it only verifies that a file exists and that the cited range fits inside it — it never reads the cited lines. Line-shifting changes (the #186 refactor moving `internal/quota/report.go`, the #194 concurrency blocks and action-pin bumps shifting every workflow, the #202 `AGENTS.md` rewrite) therefore leave citations that pass the checker while pointing at unrelated content. Corrections this round: `release.yaml` 415-435 → 456-462, 225-234 → 246, 946-981 → 950-984; `e2e-airgap.yaml` 23-24 → 36, 92-99 → 104-111, 85-91 → 103, 91 → 103, 101-105 → 113-117, 3-12 → 3-15; `setup-fs-nfs.sh` 80-118 → 26-119; `report.go` 189-225,295-350 → 219-350; `ci.yaml` 48-94 → 56-96; `scorecard.yml` 1-69 → 1-73; `AGENTS.md` line 3 → lines 28 and 34 (at `657d95f`).

**Stale claims corrected.** "Real NFS server quota E2E test" still called PR #142 an open pull request and listed merging it as the next step, though it merged 2026-09-04 (`6df69a3`) — and two other rows already described it as merged. "Kubernetes E2E test infrastructure" omitted the weekly `schedule` trigger. "Integration test automation" claimed tests run across 3 Go versions; every `go-version` in `ci.yaml` is `1.27`.

**Next steps now satisfied.** The next live `v*` release executed (v0.5.0, run 35736917205, 11/11 jobs success), and the release egress flip from `audit` to `block` is complete — `grep -rn "egress-policy: audit" .github/workflows/` returns nothing.

**Out of scope, reported not fixed.** (1) `docs/release-egress-block.md` still describes `release.yaml` as running in `audit` mode across "9 jobs"; the workflow now has 11 jobs, all on `block`. (2) `hack/compatibility-matrix.json` still records ext4 as `known-gap` (lines 11-16) and btrfs as `build-verified` (17-22) although all three filesystem jobs passed in run 36401209824; promoting them changes repo state validated by `make compat-matrix`, so it belongs in its own change with its own evidence.

### Periodic Evidence Review — 2026-11-04

Reviewed against `bfc4ab0` (13 commits since `657d95f`, none of them a release: v0.5.0 is still the latest tag). **No item's status changed** — the table stays 75 DONE / 17 PARTIAL / 7 OPEN — but the scheduled E2E that several DONE rows rest on went red for two weeks, and four citations drifted again.

**Scheduled E2E regression, two runner-side causes, fixed in open pull request #218.** `e2e-airgap.yaml` used `runs-on: ubuntu-latest`. The scheduled run of 2026-10-19 (39221341848, image `ubuntu24/20261012.334`, kernel `6.17.0-1022-azure`) passed. The runs of 2026-10-26 (40290897461) and 2026-11-02 (41427109519) failed all three filesystems, with no E2E-related repo change in between. There were two separate causes:
- **Kind image load on 26.04.** `ubuntu-latest` became `ubuntu-26.04`, where `kind load docker-image` fails with `ctr: ... NotFound desc = content digest ... not found`. Open pull request #218 pins the job to `ubuntu-24.04`.
- **ext4 kernel modules on 7.0.** Runner kernels moved to `7.0.0-1017-azure` on 24.04 as well. `linux-azure-7.0` dropped `linux-modules-extra` and now ships `quota_tree`/`quota_v2` in base `linux-modules`, per noble `Contents-amd64`. As a result, the unconditional `apt-get install linux-modules-extra-$(uname -r)` failed with `E: Unable to locate package`. Open pull request #218 runs that install only when `modinfo` can't find the modules.

On open pull request #218's run 41920665132 (image `ubuntu24/20261101.360`), all three filesystems pass Stages A–E. On ext4, Stage D's non-root 120 MiB write fails with `Disk quota exceeded` at the 100 MB limit. That is real enforcement on a 7.0-azure kernel. The E2E-backed rows therefore stay DONE. Until open pull request #218 merges, `main`'s scheduled E2E stays red. Running on `ubuntu-26.04` is still tracked in issue [#217](https://github.com/dasomel/nfs-quota-agent/issues/217).

**Main CI also red, independent of the runner image, fixed in open pull request #220.** Both failures already appear in run 38196906684 (Dependabot open pull request #215, 2026-10-12, image `ubuntu-24.04`):
- **Lint.** golangci-lint v2.13.2 can't read go1.27.2+ export data (`export data version 5 is greater than maximum supported version 4`). Fix: v2.15.0.
- **Security Scan / Image Scan.** Trivy exits 7. On a miss of the `trivy-binary-v0.70.0` actions cache, `setup-trivy`'s pinned install script (trivy `75c4dc0`) downloads via `get.trivy.dev`, which harden-runner `block` rejects. Earlier runs had restored the cached binary, so the breakage surfaced only after that cache was evicted. Fix: allowlist the host.

Once restored, the gates surfaced real findings that the broken scans had been hiding:
- govulncheck reported five reachable `golang.org/x/net` v0.58.0 vulnerabilities (fixed in v0.60.0).
- The image scan reported Go stdlib HIGH CVEs in the binary, built by the 1.27.1 builder pin (fixed in 1.27.2/1.27.3).
- Two more `x/net` CVEs (CVE-2026-97045, -78661) are fixed in v0.62.0.

Open pull request #220 bumps both, to Go 1.27.3 and `x/net` v0.62.0. The Phase 4 scanning rows stay DONE. Between about 2026-10-12 and that merge, though, their gates were not running, which is how those findings went unnoticed.

**Citation drift, again from an `AGENTS.md` rewrite.** `c6f89a8` cut seven lines above the gotchas, so every `AGENTS.md` citation pointed at blank lines or the wrong gotcha while `check-doc-citations.py` stayed green: `AGENTS.md` lines 28,34 → 21,27, line 32 → 25, lines 34-36 → 27-29. Each move was checked by comparing line content at `657d95f` and at `bfc4ab0`. All other files cited by the table that changed since `657d95f` (`docs/ha-dr.md`, `release.yaml`, `policy.go`, `report.go`, `test-writer.yaml`) changed in place without shifting lines. Open pull request #218 also shifts the `e2e-airgap.yaml` citations. This change is stacked on it and remaps them by content alignment against `origin/main`, checking each cited line: `36` → `43`, `103` → `112`, `113-117` → `130-134`, and `104-111` → `113-128`. The last range now includes the new `modinfo` guard.

**First `ubuntu-26.04` run of `ci.yaml`.** `main` has had no push since 2026-10-04, so open pull request #218's CI run 41848516907 was the first `ci.yaml` run on 26.04. Apart from the Lint and Trivy failures above, which predate 26.04, its jobs passed there (Test, CodeQL, Generate Check, License Check, Compatibility Matrix, Egress Block Positive Control, Image Build). `release.yaml` and the remaining workflows have not run on 26.04 yet, so the next release will be their first run there. Recorded in #217.

**Still out of scope, reported not fixed (carried from 2026-09-29).** (1) `docs/release-egress-block.md:183` says "All ten release jobs" are on `block`. `release.yaml` has 11 jobs, all on `block`. Line 9's "all 9 jobs" is a correct historical statement about issue #26's change. Recommendation: correct line 183's count in a docs-only PR. (2) `hack/compatibility-matrix.json:13,19` still record ext4 as `known-gap` and btrfs as `build-verified`. Recommendation: promote both, citing open pull request #218's run 41920665132, once it merges, cite that run ID, and run `make compat-matrix`, as its own change.

**Dependabot.** Six PRs are open. #209 and #212 are green. #213–#216 carry failing checks from runs on 2026-10-12 (`ubuntu-24.04`: Trivy DB fetch, `go-licenses` URL lookup, a lint toolchain-cache error). These look like transient failures rather than dependency breakage. #216's E2E failures are the runner regression above. Recommendation: rebase the four after open pull requests #218 and #220 merge.

**How this round ran.** Two agy lanes: Gemini 4 Argon High on citation relevance and Gemini 3.8 Flash High on external state. The agy Claude pool was out of quota. The citation lane timed out with no rows, so the orchestrator did that pass directly. The status lane's claims (the scheduled E2E failures, the out-of-scope items and the Dependabot check states) were re-verified from GitHub run and job records before being written here. Its Dependabot version numbers were wrong and were discarded. Codex (`gpt-6-luna`, low effort) reviewed both PRs as critic. On #218 it caught that the trace claimed the E2E passed before the run had finished, and the run then showed ext4 still failing.

### Periodic Evidence Review — 2026-11-14

Reviewed the merged work from `d6dee36` through `3c27bb6`, including v0.5.1 (2026-11-09) and v0.6.0 (2026-11-13). Recounted the table: **77 DONE / 17 PARTIAL / 5 OPEN**. The two former OPEN items, scalability testing and performance benchmarking, now have measured evidence; this review changes no further status.

**Security and CI recovery.** v0.5.1 was security-only: `golang.org/x/net` v0.62.0, container builder Go 1.27.3 and refreshed Alpine base. v0.6.0 selects builder 1.27.4 for stdlib CVE-2026-97054 (`14a6200`, `e27bc7b`). Air-Gap E2E is back on `ubuntu-latest`; the Docker image-store workaround and ext4 module detection are in the workflow. The compatibility matrix now records ext4, btrfs and linux/amd64 as verified. CodeQL sub-actions advance as a Dependabot group. Citation checks now reject entirely blank ranges and support advisory `--since` drift detection (`fd1b2b4`). Earlier dated review records above describe the state at their own review dates.

**Scalability and operations.** Progress-based event-storm waiting and `BenchmarkWatchPVsEventStorm`/`make bench` separate stubbed controller costs from real enforcement. Stage D2 now diagnoses binding versus apply latency, measures a pre-bound watch-path burst and reports phase timings. The existing measured results in the Phase 5 row and `research/evidence/2026-11.jsonl` are retained without re-rounding; these are single-run Kind measurements, not production throughput guarantees. API client defaults are now QPS 50 / burst 100, with CLI/Helm overrides (`60d2778`). XFS post-apply read-back queries only the applied project (`9882ef3`); parsed mapping files use a metadata-keyed cache with `NFS_QUOTA_DISABLE_MAPPING_CACHE=1` as the startup escape hatch (`b5fcd0a`). The phase histogram (`7d9e8cd`, `260a82c`) exposes global-lock contention; shortening `a.mu` hold time is designed but deferred in issue #81.

**Release and documentation.** RC digest verification accepts explicitly absent floating tags only for `-rc` tags; existing RC floating tags must differ from the RC digest and stable tags must match (`b6f1b38`). README translations, contributor E2E/benchmark guidance, implementation status, cache/read-back gotchas, security release notes and the release-egress job count are refreshed. File citations shifted by this refresh are re-anchored. This is a documentation/code review using existing measurements, not a new quarterly security scan or enforcement run.

## Decisions Pending Maintainers

Issue [#14](https://github.com/dasomel/nfs-quota-agent/issues/14) closed 2026-09-03 and issue [#26](https://github.com/dasomel/nfs-quota-agent/issues/26) closed 2026-09-04; two of the four decisions below resolved as part of that work. One open item split out into a new issue.

1. **StorageClass CRD Field + RBAC** — RESOLVED via PR #129 (Issue [#14](https://github.com/dasomel/nfs-quota-agent/issues/14)):
   - *Resolution*: Added `spec.selector.storageClassNames` (AND match, empty = any) to `QuotaPolicy`, reading only `pv.Spec.StorageClassName` — no new RBAC. Class-scoped policies hard-reject `nfsPathToLocal`'s `filepath.Base` fallback (`StorageClassBindingPathFallbackRejected` condition, `binding_rejected` audit reason) rather than trusting an ambiguous path match, closing the cross-namespace directory-takeover hazard the original design left open. Existing clusters must re-apply the CRD (`kubectl apply -f charts/nfs-quota-agent/crds/`) since the schema changed.

2. **QuotaPolicy Admission Webhook** — RESOLVED via PR #141 (Issue [#132](https://github.com/dasomel/nfs-quota-agent/issues/132); reconcile-time correlation landed earlier in PR #131 for Issue [#14](https://github.com/dasomel/nfs-quota-agent/issues/14)):
   - *Resolution*: Maintainers accepted ADR-0001 Option A (no webhook) on 2026-09-04 ([`docs/adr/0001-quotapolicy-admission-webhook.md:1-50`](adr/0001-quotapolicy-admission-webhook.md), PR #141). Reconcile-time clamping with deterministic decision IDs in `nfs.io/policy-decision` PV annotations and audit logs remains the enforcement contract, avoiding a webhook's privileged attack surface.

3. **Air-gap Registry Credential Model** (Issue [#5](https://github.com/dasomel/nfs-quota-agent/issues/5), PR #117, PR #126 merged):
   - *Context*: Standardizing the credential and image distribution pattern for private container registries in air-gapped enterprise environments.
   - *Hazard / Constraint*: The offline bundle provides an OCI archive with `pullPolicy: Never` (PR #117, PR #126 D2). In enterprise environments with private mirror registries, operators require either `imagePullSecrets` or pre-loaded node images; maintainers must specify the standardized pattern and Helm chart configuration for private registry credentials without weakening zero-egress guarantees.

4. **Next `v*` Tagged Release Execution** — RESOLVED (Issue [#26](https://github.com/dasomel/nfs-quota-agent/issues/26), Issue [#5](https://github.com/dasomel/nfs-quota-agent/issues/5), [`docs/release-egress-block.md`](release-egress-block.md)):
   - *Resolution*: v0.4.1 (run 33772050837), v0.4.2 (run 33817436994) and v0.4.3 (run 33889557844, 11/11 jobs success, all on `egress-policy: block`) tagged and released; keyless Cosign signing and offline verification (`hack/verify-release.py --require-signatures`) confirmed on v0.4.1/v0.4.2, and PR #143 adds live-registry digest verification from v0.4.3 onward. Chart `version` and `appVersion` are now aligned to `0.6.0` in [`charts/nfs-quota-agent/Chart.yaml:1-18`](../charts/nfs-quota-agent/Chart.yaml) (commit `0871326`). The v0.4.3-rc1 release run (33867414069) failed and was superseded by rc2 (33888100109, success).

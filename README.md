# NFS Quota Agent

English | [한국어](README-ko.md)

[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/dasomel/nfs-quota-agent/badge)](https://scorecard.dev/viewer/?uri=github.com/dasomel/nfs-quota-agent)

A Kubernetes agent that automatically enforces filesystem project quotas for NFS-based PersistentVolumes. This agent runs on NFS server nodes and ensures storage limits are enforced at the filesystem level. Supports **XFS**, **ext4**, and **Btrfs** filesystems.

> **Project status: Beta.** Core quota enforcement for XFS, ext4, and Btrfs is complete and exercised against real kernels in CI (see [docs/IMPLEMENTATION-STATUS.md](docs/IMPLEMENTATION-STATUS.md)), and releases are signed and reproducible. The `QuotaPolicy` CRD is still `v1alpha1` and may change incompatibly before v1.0; production use should pin a chart version and review the [CNCF readiness tracker](docs/cncf-readiness-draft.md).

## Overview

When using NFS-based storage in Kubernetes (such as with [csi-driver-nfs](https://github.com/kubernetes-csi/csi-driver-nfs) or [nfs-subdir-external-provisioner](https://github.com/kubernetes-sigs/nfs-subdir-external-provisioner)), storage quotas defined in PersistentVolumeClaims are not enforced at the filesystem level. This agent solves that problem by:

1. Watching for NFS PersistentVolumes in your cluster
2. Automatically applying project quotas based on PV capacity (supports XFS, ext4, and Btrfs)
3. Tracking quota status via PV annotations

## Quick Start

From an existing NFS export to a rejected over-limit write. The examples use the export directory `/srv/nfs/k8s`; replace it with yours.

### Before you start (on the NFS server node)

- [ ] The NFS server is a node of a Kubernetes cluster (v1.29+), and you have `kubectl` and a Helm version with OCI support. Client nodes can mount NFS.
- [ ] The export is on XFS, ext4 or Btrfs, and the filesystem enforces project quotas (Btrfs: quotas enabled):

  ```bash
  findmnt -T /srv/nfs/k8s -o TARGET,FSTYPE,OPTIONS
  # XFS / ext4: expect "Enforcement: ON". ext4 needs xfs_quota too, as the agent uses it
  # for this check (Debian/Ubuntu package: xfsprogs)
  sudo xfs_quota -x -f -c 'state -p' "$(findmnt -no TARGET -T /srv/nfs/k8s)"
  # Btrfs: the command succeeds
  sudo btrfs qgroup show /srv/nfs/k8s
  ```

  If not, see [Enabling Project Quota](#enabling-project-quota).
- [ ] The directory is exported, with `root_squash` (the default; see the [ext4 security note](#ext4-filesystem)):

  ```bash
  sudo exportfs -v
  ```

  With `fsid=0` on an export, that directory is the NFSv4 pseudo-root: NFSv4 clients see paths relative to it, not the server path, so PV paths must match what clients can mount.

- [ ] The node is labelled:

  ```bash
  kubectl label node <nfs-server-node> nfs-server=true
  kubectl get nodes -l nfs-server=true
  ```

### 1. Install from the published chart

```bash
kubectl create namespace nfs-quota-agent
kubectl label namespace nfs-quota-agent pod-security.kubernetes.io/enforce=privileged

helm install nfs-quota-agent oci://ghcr.io/dasomel/charts/nfs-quota-agent \
  --version 0.7.2 \
  --namespace nfs-quota-agent \
  --set config.nfsServerPath=/srv/nfs/k8s \
  --set nfsExport.hostPath=/srv/nfs/k8s \
  --set config.processAllNFS=true

kubectl -n nfs-quota-agent rollout status daemonset/nfs-quota-agent --timeout=180s
```

`config.nfsServerPath` is the path your PVs point at on the server. `nfsExport.hostPath` is the same directory on the node. `config.processAllNFS=true` also handles hand-written NFS PVs like the test below. It makes the agent process every NFS PV in the cluster; with csi-driver-nfs volumes only, you can leave it out.

### 2. Verify enforcement

On the NFS server, create a disposable directory:

```bash
sudo mkdir /srv/nfs/k8s/quota-test     # Btrfs: sudo btrfs subvolume create /srv/nfs/k8s/quota-test
sudo chmod 0777 /srv/nfs/k8s/quota-test
```

Create a 100 MiB PV, a PVC and a non-root pod. Replace `<nfs-server-ip>`:

```bash
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: PersistentVolume
metadata:
  name: quota-test
spec:
  capacity:
    storage: 100Mi
  accessModes: [ReadWriteMany]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  mountOptions: [nfsvers=4.1]
  nfs:
    server: <nfs-server-ip>
    path: /srv/nfs/k8s/quota-test
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: quota-test
  namespace: default
spec:
  accessModes: [ReadWriteMany]
  storageClassName: ""
  volumeName: quota-test
  resources:
    requests:
      storage: 100Mi
---
apiVersion: v1
kind: Pod
metadata:
  name: quota-test
  namespace: default
spec:
  restartPolicy: Never
  securityContext:
    runAsUser: 65534
    runAsGroup: 65534
    runAsNonRoot: true
  containers:
    - name: writer
      image: busybox:1.36
      command: ["sleep", "3600"]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: quota-test
EOF
kubectl wait --for=condition=Ready pod/quota-test --timeout=120s
```

Within one sync interval (30s by default) the PV shows:

```bash
kubectl get pv quota-test -o jsonpath='{.metadata.annotations.nfs\.io/quota-status}{"\n"}'
# applied
kubectl get pv quota-test -o jsonpath='{.metadata.annotations.nfs\.io/enforced-limit-bytes}{"\n"}'
# 104857600
```

Write more than the limit. The write must fail:

```bash
kubectl exec quota-test -- dd if=/dev/zero of=/data/over-limit bs=1M count=200
# XFS:          No space left on device
# ext4 / Btrfs: Disk quota exceeded
```

Remove the test objects. On XFS and ext4 the test limit and its `/etc/projects` and `/etc/projid` entries stay on the host; [remove them](#remove-the-quick-start-test-volumes-limit) after the `kubectl delete` below. Btrfs writes no such entries, and deleting the subvolume removes the test volume.

```bash
kubectl delete pod/quota-test pvc/quota-test pv/quota-test
sudo rm -rf /srv/nfs/k8s/quota-test     # Btrfs: sudo btrfs subvolume delete /srv/nfs/k8s/quota-test
```

### If it is not Ready

The body of `/ready` (metrics port 9090; `200` when ready, `503` otherwise) says why. A not-ready pod does not receive Service traffic, so forward to the pod:

```bash
POD=$(kubectl -n nfs-quota-agent get pod -l app.kubernetes.io/name=nfs-quota-agent -o jsonpath='{.items[0].metadata.name}')
kubectl -n nfs-quota-agent port-forward "pod/$POD" 9090:9090 &
curl -i http://localhost:9090/ready

kubectl -n nfs-quota-agent logs "$POD"                 # add --previous if it restarts
kubectl -n nfs-quota-agent describe daemonset nfs-quota-agent   # when there is no pod at all
kubectl get pv -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.nfs\.io/quota-status}{"\t"}{.metadata.annotations.nfs\.io/quota-status-reason}{"\n"}{end}'
```

A `failed` PV has a fixed cause in `nfs.io/quota-status-reason`, for example `LimitsNotEnforced`. See [the reasons](docs/integration-contract.md#reasons-for-failed). More in [Troubleshooting](#troubleshooting).

If the cause is that limits are not enforced, fixing the mount while the agent runs does not help: the pod keeps its own mount of the export. Follow [Stop the agent first](#stop-the-agent-first), remount, then let the agent start again.

### Check a host

`doctor` reports whether this host and configuration can enforce quotas, with the fix for what cannot: the filesystem type, whether limits are enforced, quota tools, the ext4 kernel modules, btrfs subvolumes, export options, the base and server paths, the mapping files, the node label, and the API limit and interval values as `run` validates them. It works before and after installing and changes nothing. In the agent pod, pass the arguments of the DaemonSet (the chart's defaults shown; flags of `run` that it does not use are listed on stderr). The base path must be absolute:

```bash
kubectl -n nfs-quota-agent exec daemonset/nfs-quota-agent -- /nfs-quota-agent doctor \
  --nfs-base-path=/export --nfs-server-path=/data --provisioner-name=nfs.csi.k8s.io
```

On the NFS server node, with a binary built by `make build-linux` (the base path is then the export directory itself):

```bash
sudo ./nfs-quota-agent-linux-amd64 doctor --nfs-base-path=/data --nfs-server-path=/data \
  --provisioner-name=nfs.csi.k8s.io --kubeconfig="$HOME/.kube/config"
```

Each check is `ok`, `warn`, `fail` or `skipped`; `--format=json` prints the same as one document. The exit code is `0` when no check failed, `1` when at least one did and `2` for a usage error. Read `skipped` as not checked. The pod cannot see the server's export table or its own node name, so those checks print the command to run instead. On the node, the mapping files hold the pod's paths (`/export/...`), which `doctor` reports as outside the base path.

With several NFS servers, the PVs of the other servers have no directory here, so when the PVs name more than one server `server-path` warns, never fails, and lists the servers with their PV counts. With one server it fails only when more than half of the volumes, and at least two, are mapped by last path element or have no directory.

In an active/standby setup, pass `--ha-active-file` as the agent gets it. Without it, `doctor` asks the standby's filesystem about enforcement, and a read-only mount there is reported as `fail`. With it, and the file absent, `enforcement` is skipped; the other checks still run.

## Prerequisites

- Kubernetes cluster (v1.29+; the chart always installs the QuotaPolicy CRD, whose validation rules use the CEL `quantity()` library. Verified on kind 1.32, kind 1.37 (XFS only) and k3s 1.34 (CI Air-Gap E2E) and k3s 1.35/1.36 (manual) — see [`hack/compatibility-matrix.json`](hack/compatibility-matrix.json))
- NFS server with **XFS**, **ext4**, or **Btrfs** filesystem
- Project quota enabled on the NFS export filesystem (or qgroup quota for Btrfs)
- The agent must run on the NFS server node

### Supported Filesystems

| Filesystem | Quota Tool | Mount Option | Min Kernel | Notes |
|------------|------------|--------------|------------|-------|
| XFS | `xfs_quota` | `prjquota` | 2.6+ | |
| ext4 | `setquota` | `prjquota` | 4.5+ | |
| Btrfs | `btrfs` | N/A | 3.4+ | qgroup-based; requires 'btrfs quota enable'; target must be a subvolume |

**Not supported** (the quota is not enforced, or the agent refuses):

- Filesystems other than XFS, ext4 and Btrfs, for example ZFS or an export backed by another NFS mount; the agent stops with `unsupported filesystem type`.
- A Btrfs target that is a plain directory instead of a subvolume.
- ext4 written by root over `no_root_squash` (see the security note below).
- ext4 hosts without the `quota_tree` / `quota_v2` kernel modules.
- An agent that is not privileged on the NFS server node.

**Implemented but not verified** (evidence and the full list: [docs/cncf-readiness-draft.md, section 7](docs/cncf-readiness-draft.md#7-unsupported-and-unverified-combinations)):

- NFS-Ganesha on ext4 or Btrfs. It is verified on XFS only; the kernel NFS server is verified on all three filesystems.
- Kubernetes distributions other than kind and k3s (kubeadm, OpenShift, managed services).

### Enabling Project Quota

#### XFS Filesystem

```bash
# XFS reads quota options only on a fresh mount: "remount,prjquota" reports
# success and changes nothing. First stop everything that uses the filesystem,
# including the agent (see "Stop the agent first" below).
umount /data
mount -o prjquota /dev/sdb1 /data
```

Add to `/etc/fstab` for persistent configuration:
```
/dev/sdb1  /data  xfs  defaults,prjquota  0 0
```

#### ext4 Filesystem

```bash
# Enable project quota feature (one-time, requires unmount; stop the agent first)
umount /data
tune2fs -O project,quota /dev/sdb1
mount -o prjquota /dev/sdb1 /data
```

Do not use `mount -o remount,prjquota` on ext4 either: the option then shows up in the mount table, but limits are still not enforced. If the filesystem already has the feature and is mounted without the option, `quotaon -P /data` turns enforcement on until the next mount.

Add to `/etc/fstab` for persistent configuration:
```
/dev/sdb1  /data  ext4  defaults,prjquota  0 0
```

**Note:** ext4 project quota requires Linux kernel 4.5+ and e2fsprogs 1.43+.

It also needs the `quota_tree` and `quota_v2` kernel modules, which minimal and cloud kernels can lack. Without them the `prjquota` mount fails and the kernel log reads `ext4_enable_quotas: Failed to enable quota tracking (type=0, err=-3, ino=...)`; the filesystem is not corrupt. Check before mounting:

```bash
modinfo quota_tree && modinfo quota_v2    # both must be found
sudo modprobe -a quota_tree quota_v2      # -a: load both, not quota_v2 as a parameter
```

If `modinfo` does not find them on Ubuntu, install `linux-modules-extra-$(uname -r)`. Kernels that ship them in the base `linux-modules` package (`linux-azure-7.0`) have no `-extra` package.

#### Stop the agent first

A running agent pod keeps its own mount of the export. `umount` and `mount -o prjquota` on the host then return success, but the filesystem never really went away and stays without enforcement. Remove the pod from the node before unmounting, for example by uninstalling the release or by taking the node out of its `nodeSelector`, and install it again afterwards. Quotas already set on the filesystem are kept. `quotaon -P` on ext4 needs no unmount and works while the agent runs.

#### Check that limits are enforced

Mount options do not show whether the kernel enforces project limits. Ask it directly; this works for XFS and ext4:

```bash
xfs_quota -x -f -c 'state -p' /data
# Project quota state on /data (/dev/sdb1)
#   Accounting: ON
#   Enforcement: ON
```

The agent makes the same check at startup and on every sync (for btrfs it checks that quotas are enabled). While limits are not enforced, it keeps running but is not Ready, sets the affected PVs to `failed` and applies nothing. It recovers by itself once enforcement is on. If enforcement is switched off at runtime, a PV can still read `applied` until the next sync. If the check itself cannot run, for example because `xfs_quota` is missing on a host that runs the binary directly, the agent logs a warning and keeps the last known state; before any check has succeeded it assumes that limits are enforced.

**Security note:** ext4 project quota hard limits are not enforced for a writer holding the `CAP_SYS_RESOURCE` capability (root) — the kernel's `ignore_hardlimit()` (`fs/quota/dquot.c`) waives the limit outright. Over NFS with `no_root_squash`, `knfsd` performs a write with credentials mapped from the client, so a root-owned tenant workload silently bypasses its ext4 quota. XFS and Btrfs enforce their limits regardless of the writer's privilege. For ext4 exports, use `root_squash` (the default) and run tenant workloads as non-root, or prefer XFS/Btrfs where root-owned or untrusted workloads are expected.

#### Btrfs Filesystem

Btrfs uses qgroup quotas and does not require special mount options. To enable quotas on a Btrfs filesystem:

```bash
# Enable quota on the filesystem
btrfs quota enable /data
```

**Note:** Btrfs quota is qgroup-based and the target directories (where quotas are applied) must be subvolumes. The agent will check if the target directory is a subvolume and will return an error if it is not.

## Installation

The [Quick Start](#quick-start) is the shortest path. This section covers the other options. The chart is published at `oci://ghcr.io/dasomel/charts/nfs-quota-agent`; the image is `ghcr.io/dasomel/nfs-quota-agent`. To run an image you built yourself, see [Development](#build-and-push-your-own-image).

### Install with your own values

```bash
kubectl label node <nfs-server-node> nfs-server=true

helm show values oci://ghcr.io/dasomel/charts/nfs-quota-agent --version 0.7.2 > my-values.yaml
helm install nfs-quota-agent oci://ghcr.io/dasomel/charts/nfs-quota-agent \
  --version 0.7.2 \
  --namespace nfs-quota-agent \
  --create-namespace \
  -f my-values.yaml
```

The namespace must allow the `privileged` Pod Security Standard ([why](docs/security.md)).

#### Values are validated

The chart's `values.schema.json` is checked by `helm install`, `upgrade`, `lint` and `template`, and a rejection names the key. It checks:

- value types (a section or an annotation / label map must be a map, a list a list);
- durations: `config.syncInterval`, `cleanup.interval` and `history.interval` are positive Go durations (`30s`, `1.5m`, `1h30m`; no `d`); `cleanup.gracePeriod` and `history.retention` may also be `0` or negative;
- paths: `nfsExport.hostPath`, `state.hostPath` and `audit.hostPath` are absolute; `config.nfsBasePath`, `state.path`, `audit.logPath` and `history.path` are not empty;
- `config.metricsAddr` and `webUI.addr` are `host:port` or `:port`; `config.metricsAddr` may be empty (also `false`, `0` or `null`), which turns off the metrics endpoint, `/ready`, **all three probes** (a stuck agent is then not restarted), usage sampling and usage Events. `metrics.serviceMonitor.enabled` and `metrics.prometheusRule.enabled` cannot be combined with it: the render stops;
- `image.repository` and `image.tag` (strings), `image.pullPolicy`, `service.type`, `updateStrategy.type`, service ports, probe timings and `kubeAPI.qps` / `burst`.

Types are always checked: a map or list where a single value belongs, or the reverse, is refused even for a feature that is off. The formats and allowed values of these are checked only while their feature is on: `webUI.addr`, `audit.hostPath`, `audit.logPath`, `cleanup.interval` / `gracePeriod` / `dryRun`, `history.path` / `interval` / `retention`, `quotaPolicy.singleWriter`, `service.type` / `port`, `service.uiPort` (needs `webUI.enabled` too), `metrics.serviceMonitor.honorLabels`, `networkPolicy.egress.enabled`, and the `probes.*` settings (while `config.metricsAddr` is set; timings while that probe is on).

A value is meant to be refused only if it already failed. The exception is type errors that happened to render: `[]` or `{}` for a single value or an on/off key, and odd spellings such as `+9090`, `0x2382` or `" 9090"` for a service port, `+5` or `0x0A` for a probe timing, `:09090` for an address, or a path with literal quotes (`--set-string 'nfsExport.hostPath="/data"'`). Write the plain value. **Unknown keys are not rejected**, so a misspelled key is still ignored silently. It does not check that `config.nfsBasePath`, `config.nfsServerPath` and `nfsExport.hostPath` agree with each other or with the server.

### Verify the image signature

```bash
docker buildx imagetools inspect ghcr.io/dasomel/nfs-quota-agent:0.7.2     # note the Digest
cosign verify \
  --certificate-identity-regexp '^https://github.com/dasomel/nfs-quota-agent/\.github/workflows/release\.yaml@refs/tags/v0\.7\.2$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/dasomel/nfs-quota-agent@<digest>
```

### Upgrade

Helm installs the files in a chart's `crds/` directory only on first install. `helm upgrade` does not update them, so apply the CRD yourself first. The CRD changed between v0.6.0 and v0.7.0; in v0.7.1 only its field descriptions changed, and v0.7.2 does not change it. Keep your values in a file and pass it again.

```bash
# 1. CRD
helm show crds oci://ghcr.io/dasomel/charts/nfs-quota-agent --version <new-version> | kubectl apply -f -
# 2. the release
helm upgrade nfs-quota-agent oci://ghcr.io/dasomel/charts/nfs-quota-agent \
  --version <new-version> \
  --namespace nfs-quota-agent \
  -f my-values.yaml
kubectl -n nfs-quota-agent rollout status daemonset/nfs-quota-agent
```

- Since v0.7.0, an agent on a filesystem that does not enforce limits is not Ready, and the affected PVs are `failed` with reason `LimitsNotEnforced`. Check enforcement before upgrading ([how](#check-that-limits-are-enforced)). `probes.readiness.enabled=false` removes the readiness probe; the PVs stay `failed`.
- Since v0.7.1, the agent checks where a PV path leads. A PV for the whole export no longer gets a quota, and neither does one whose path has `..` or a symbolic link below the export (including a volume directory that is a link): it is `failed` with reason `UnsafePath`. A path that only shares a string prefix with `config.nfsServerPath` (`/data-other/...` for `/data`) is now mapped by its last element, like any other path outside it. Limits and mappings set earlier stay ([how to list them](#remove-all-the-agents-limits-xfs-and-ext4)); `cleanup` can report a mapping made by the old prefix match as orphaned, so read its dry-run first.
- Since v0.7.1, the agent refuses a quota for a PV whose directory is above other PVs' directories (a PV for `<export>/team` while volumes live in `<export>/team/...`), and for a PV outside `config.nfsServerPath` whose basename mapping lands on, or above, a directory another PV names exactly: it is `failed` with reason `PathOverlap`. A limit an earlier version set on such a PV stays, and on XFS / ext4 so do its directory's project IDs and mapping lines; remove them yourself ([XFS / ext4](#remove-all-the-agents-limits-xfs-and-ext4), [Btrfs](#remove-limits-on-btrfs)).
- Since v0.7.1, the chart derives alert timing from `config.syncInterval`. With `metrics.prometheusRule.enabled=true`, a value not written in whole h/m/s (`1.5m`, `500ms`) now fails the render: write it as `90s`, or set `metrics.prometheusRule.syncStaleSeconds`.
- Since v0.7.1, the agent adds `pv`, `pvc` and `namespace` labels to `nfs_quota_used_bytes`, `nfs_quota_limit_bytes` and `nfs_quota_used_percent`. No label or metric is removed, but the series are new ones to Prometheus: history splits at the upgrade and pending `for:` timers restart. With the chart's ServiceMonitor the `namespace` of a claimed volume's series changes from the agent's to the claim's, so check queries, dashboards and Alertmanager routes that select on it. Directories that no PV names and that share a basename are represented by one series: the one with a limit, then the highest percentage, bytes used and first path ([details](#prometheus-metrics)).
- Since v0.7.1, the agent collects usage in the background, once per `config.syncInterval`, instead of on each scrape. Collection now runs every interval whether or not anything scrapes, where before it ran only when scraped: two commands per collection (`df` and the quota report, 240 an hour at 30s) plus the directory reads. The disk and directory usage series are absent until the first sample completes after a start, and a scrape no longer triggers a collection ([details](#prometheus-metrics)). With `events.enabled=true`, volumes near or at their limit now get `QuotaNearLimit` and `QuotaExceeded` Events, up to 50 per sync interval after a start.
- Since v0.7.1, an empty `config.metricsAddr` (or `false`, `0`, `null`) turns the metrics endpoint off. Until then such an installation still served `/metrics`, `/health` and `/ready` on `:9090`, without probes; it stops serving them, and with them usage sampling and usage Events. Set `config.metricsAddr=:9090` to keep the endpoint (this also adds the probes). `metrics.serviceMonitor.enabled` or `metrics.prometheusRule.enabled` with an empty address now fails the render.
- Since v0.7.1, the chart [validates values](#values-are-validated), so `helm upgrade` now stops on a value that was silently broken before: a duration, path, address, port, number or enumeration as listed there that the agent or Kubernetes would not accept; `--set image.tag=306` (a number; use `--set-string`); an on/off key given a string such as `"false"`, which turned the feature **on**; and `--set key={}` for a map, which renders a list (use `key=null`). The few values that rendered before and are refused now are listed under [Values are validated](#values-are-validated).
- Since v0.7.1, the agent rejects unknown or out-of-range command-line values, and drops the `Found N audit entries:` line from `audit --format=json`. A boolean flag followed by a separate value (`--process-all-nfs true`, `--dry-run false`) is now refused; before, the value was taken as an argument and every flag after it was silently dropped. Write `--flag=true` / `--flag=false`. Check scripts and unit files ([details](#scripting-json-output-and-exit-codes)).
- Since v0.7.1, usage history is stored in a new layout, thinned with age. With `history.enabled=true`, v0.6.0 and v0.7.0 can be OOM-killed at the default `128Mi`; this fixes it, and the old file is read and converted at the first snapshot. v0.7.0 cannot read the new file and starts with an empty history, so copy `history.json` first if you may roll back ([details](docs/feature-guide.md)).
- Since v0.7.1, the subdirectories of a volume are no longer rows of their own in `status`, `top`, `report`, the dashboard, metrics and history, so directory counts and total used can drop. A limit that cannot be read is `unknown` (`null` in JSON) instead of "no quota".
- Since v0.7.1, the `cleanup` command reads `/etc/projects` and `/etc/projid`. Before, it found nothing on a chart install; now `--dry-run=false` removes the limits and mapping lines of projects it considers orphaned. Read the dry run (the default) first and check `--path`.
- Since v0.7.1, `metrics.prometheusRule.enabled=true` ships seven more alerts ([list](#prometheus-metrics)); check their routing.
- Since v0.7.2, a size below the data in a directory is refused (`UnsafeShrinkRejected`) only while a limit is in force for the directory ([exceptions](docs/integration-contract.md#a-directory-under-no-limit), among them data in a directory that had no limit when the agent started, at any start including this upgrade, and has had none since). Otherwise the requested limit is set and existing data stays; if the data is above the limit, writes fail (on ext4, not for root); a warning in the log and `nfs_quota_agent_usage_above_limit_total` report it, and the `UsageAboveLimit` Event if Events are enabled. After the upgrade, look for PVs that are still `failed` with `UnsafeShrinkRejected`: they can be without a limit until the data is removed or the capacity is raised.
- Since v0.7.2, on XFS and ext4 the agent looks at a directory that carries another project's ID before it moves it to the volume's project. The PV is refused if another `Bound` PV on the directory is applied with that ID. It is also refused if the data does not fit or cannot be measured while the directory is under a limit, or in the other cases that keep the refusal.
- Since v0.7.2, on XFS and ext4 a smaller size is approved on a quota report row only if the directory carries that row's project ID. A volume whose mapping points elsewhere can therefore be refused ([details](docs/troubleshooting.md#unsafeshrinkrejected)).
- Since v0.7.2, of two `Bound` PVs on one directory with the same `nfs.io/project-name`, the larger size stays and the smaller PV is `failed` (XFS and ext4). Before, each sync set one size and then the other.
- Since v0.7.2, while a `QuotaPolicy` cannot be read, the agent no longer applies to a volume a limit that the report shows for another project. Where it cannot tell whose limit it is, it applies nothing (`PolicyUnavailable`).
- Since v0.7.2, on XFS a capacity that is not a whole number of filesystem blocks, such as `1G` or `10G`, no longer stays `failed`. `nfs.io/enforced-limit-bytes` and the audit log can show up to one block more than the request.
- Since v0.7.2, a failed measurement during a takeover of old mapping lines is reported as `UnsafeShrinkRejected` instead of `EnforcementFailed`.
- Since v0.7.2, the agent writes back the mapping lines of a `Bound` volume it limited when they are removed. Stop the agent before you edit `/etc/projects` or `/etc/projid` on purpose.
- Since v0.7.2, the summary lines of `status` and `report` say "90% or more" and "100% or more" instead of `>90%` and `>100%`; update scripts that match the old text.
- Since v0.7.2, do not run a `cleanup` of v0.7.1 or earlier next to a newer agent: it takes no [lock](#cleanup-command), and what it leaves when killed mid-rewrite is only handled at the agent's next start.
- Since v0.7.2, a state directory the agent cannot search (for example one with mode 0700 on NFS with `root_squash`) stops it from starting, because it may hold an [unfinished rewrite](#undoing-a-mapping-file-rewrite).
- Since v0.7.2, a removal of mapping lines is refused when the state directory has no space for the backup.
- Since v0.7.2, roll back only when no `.pending` file is left in the state directory: earlier releases ignore it ([details](#undoing-a-mapping-file-rewrite)).
- Since v0.7.2, the agent records its `--nfs-base-path`, `--nfs-server-path` and `--provisioner-name` in the state directory, and [`cleanup`](#cleanup-command) uses them. A live `cleanup` without `--path` is refused when the agent has not recorded its settings (an older agent, an empty or different `--state-dir`, Btrfs aside), and a flag that differs from the record is refused too. Scripts that pass the agent's own values need no change. After a rollback, delete `agent-settings.json` from the state directory: an older agent does not update it.
- Upgrading from a release older than v0.4.0 (which ran a `Deployment`): Helm deletes the `Deployment` and creates a `DaemonSet`, one pod per node matching `nodeSelector`. It is not a rolling update.

### Uninstall

```bash
helm uninstall nfs-quota-agent -n nfs-quota-agent
```

Uninstalling stops the agent and nothing else: it removes nothing from the host or from PVs when it stops, so **every limit stays in force**. That is usually what you want. Deleting a PV does not lift its limit either. The automatic orphan clean-up (`cleanup.enabled`) deletes orphaned directories and lifts no limit.

| Left behind | Where |
|---|---|
| Quota limits, still enforced (Btrfs: on the subvolume's qgroup) | The filesystem |
| XFS / ext4 only: directory project IDs, and entries with container paths such as `/export/...` | The filesystem; `/etc/projects`, `/etc/projid` on the NFS server |
| `nfs.io/*` annotations | PersistentVolumes |
| State directory (`state.hostPath`), audit logs (`audit.hostPath`) | The NFS server |
| The CRD and your `QuotaPolicy` objects | The cluster |
| The namespace and the node label | The cluster |

Keep all of it if you plan to install again.

#### Remove the quick-start test volume's limit

XFS and ext4, on the NFS server, after the `kubectl delete` of the [Quick Start](#2-verify-enforcement). The PV `quota-test` always gets the project name `pv_quota_test`. These commands do not take the lock the agent holds while it writes the two files, so do this while no volumes are being provisioned.

```bash
id=$(awk -F: '$1=="pv_quota_test"{print $2}' /etc/projid); echo "id=$id"   # stop unless this prints exactly one numeric id
case "$id" in ''|*[!0-9]*) echo 'unexpected id, stop' >&2; id= ;; esac
grep "^$id:" /etc/projects     # expect this one line: $id:/export/quota-test

# XFS
sudo xfs_quota -x -c "limit -p bhard=0 $id" "$(findmnt -no TARGET -T /srv/nfs/k8s)"
# ext4
sudo setquota -P "$id" 0 0 0 0 "$(findmnt -no TARGET -T /srv/nfs/k8s)"

# rewrite in place with cp: a running agent has these exact files mounted, so do not replace them (sed -i, mv)
tmp=$(mktemp)
grep -v "^$id:" /etc/projects > "$tmp"; sudo cp "$tmp" /etc/projects
grep -v '^pv_quota_test:' /etc/projid > "$tmp"; sudo cp "$tmp" /etc/projid
rm "$tmp"
```

Btrfs has no entry in these files: the limit belongs to the subvolume, and the `btrfs subvolume delete` in the Quick Start removes the test volume.

#### Remove all the agent's limits (XFS and ext4)

> **Warning:** this is a separate, deliberate step. It **removes the limits of live volumes**: their pods can then fill the whole filesystem. Do not do it just because you uninstalled the agent. Uninstall first, or the agent applies the limits again.

`/etc/projects` and `/etc/projid` are shared with the administrator, and an administrator's project can have a path under the same directory. Never act on every line that matches a path prefix. The agent treats a mapping as its own only when the name starts with `pv_`, the ID is derived from that name (a hash of the name, or one of the 4095 IDs after it), the ID has exactly one name and one path, and the path is inside the export. This read-only script applies that check:

```bash
python3 -I - <<'EOF'
base = "/export/"   # config.nfsBasePath (--nfs-base-path) plus "/"
def rows(f):
    lines = (l.strip() for l in open(f))
    return [l.split(":", 1) for l in lines if l and not l.startswith("#") and ":" in l]
projects, projid = rows("/etc/projects"), rows("/etc/projid")   # id:path, name:id
for name, i in projid:
    h = 2166136261
    for c in name:
        h = ((h ^ ord(c)) * 16777619) & 0xFFFFFFFF
    h = h % 4294967293 + 1
    paths = [p for k, p in projects if k == i]
    names = [n for n, k in projid if k == i]
    if (name.startswith("pv_") and i.isdigit() and (int(i) - h) % 2**32 < 4096
            and len(names) == 1 and len(paths) == 1 and len(paths[0]) > len(base)
            and paths[0].startswith(base) and ".." not in paths[0].split("/")
            and sum(1 for n, _ in projid if n == name) == 1):
        print(i, name, paths[0])
EOF
```

Compare the output with `kubectl get pv`: the name is `pv_` plus the PV name with `-` replaced by `_`, cut to 32 characters after `pv_`. A project named with `nfs.io/project-name` is not listed; the agent does not treat it as its own either. Lift the limit only for the IDs you have decided on:

```bash
# XFS
sudo xfs_quota -x -c 'limit -p bhard=0 <id>' "$(findmnt -no TARGET -T /srv/nfs/k8s)"
# ext4
sudo setquota -P <id> 0 0 0 0 "$(findmnt -no TARGET -T /srv/nfs/k8s)"
```

Then delete the lines of those IDs from `/etc/projects` first, then the matching names from `/etc/projid`. Keep a copy of both files and leave every other line alone.

#### Remove limits on Btrfs

Btrfs has no `/etc/projects` or `/etc/projid` entry: the limit is on the qgroup of each volume's subvolume. The same warning applies. PVs with an `nfs.io/enforced-limit-bytes` annotation are the ones the agent set a limit for (list them before you remove the annotations):

```bash
# PVs the agent applied a limit to
kubectl get pv -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.nfs\.io/enforced-limit-bytes}{"\n"}{end}'
# on the NFS server: see the limits, then remove them one volume at a time
sudo btrfs qgroup show -re "$(findmnt -no TARGET -T /srv/nfs/k8s)"
sudo btrfs qgroup limit none /srv/nfs/k8s/<dir>
```

#### Remove annotations, state and the CRD

Independent of the limits above:

```bash
# PV annotations (keep nfs.io/project-name if you set it yourself)
kubectl annotate pv <pv-name> nfs.io/quota-status- nfs.io/quota-status-reason- \
  nfs.io/enforced-limit-bytes- nfs.io/policy-decision-

# only if you want the state, the logs and every QuotaPolicy gone
sudo rm -rf /var/lib/nfs-quota-agent /var/log/nfs-quota-agent
kubectl delete crd quotapolicies.quota.nfs.io
```

### Helm Chart Values

| Key | Default | Description |
|-----|---------|-------------|
| `image.repository` | `ghcr.io/dasomel/nfs-quota-agent` | Image repository |
| `imagePullSecrets` | `[]` | Image pull secrets |
| `nameOverride` | `""` | Override the chart name in resource names |
| `fullnameOverride` | `""` | Override the full resource name |
| `image.tag` | `""` (appVersion) | Image tag |
| `image.digest` | `""` | Pin the image by digest (`sha256:<64 hex>`) for an immutable, air-gap-safe install; when set, renders `repository@digest` and ignores `tag` entirely. `hack/update-chart-digest.py` can resolve and write it for you |
| `config.nfsBasePath` | `/export` | Mount path in container |
| `config.nfsServerPath` | `/data` | NFS server export path |
| `config.provisionerName` | `nfs.csi.k8s.io` | Provisioner to filter |
| `config.processAllNFS` | `false` | Process all NFS PVs |
| `config.syncInterval` | `30s` | Sync interval |
| `kubeAPI.qps` / `kubeAPI.burst` | unset | Kubernetes API client limits; unset uses binary defaults (50/100) |
| `config.metricsAddr` | `:9090` | Metrics server address; empty turns the endpoint off |
| `webUI.enabled` | `false` | Enable web UI dashboard |
| `webUI.addr` | `:8080` | Web UI listen address |
| `webUI.auth.existingSecret` | `""` | Existing Secret holding the dashboard API bearer token; empty leaves the API unauthenticated |
| `webUI.auth.secretKey` | `token` | Key in that Secret |
| `audit.enabled` | `false` | Enable audit logging |
| `audit.logPath` | `/var/log/nfs-quota-agent/audit.log` | Audit log file path |
| `audit.hostPath` | `/var/log/nfs-quota-agent` | Host path for audit logs, mounted at `/var/log/nfs-quota-agent` in the container; keep `audit.logPath` under that directory |
| `cleanup.enabled` | `false` | Enable auto orphan cleanup |
| `cleanup.interval` | `1h` | Cleanup run interval |
| `cleanup.gracePeriod` | `24h` | Grace period before deletion |
| `cleanup.dryRun` | `true` | Dry-run mode (no deletion) |
| `state.hostPath` | `/var/lib/nfs-quota-agent` | Host path of the state volume (always mounted) |
| `state.path` | `/var/lib/nfs-quota-agent` | Mount path of the state volume, passed as `--state-dir` |
| `ha.activeFile` | `""` | HA active marker; a path in the container (e.g. under `state.path`). Empty disables HA gating. See [ha-dr](docs/ha-dr.md) |
| `history.enabled` | `false` | Enable usage history tracking |
| `history.path` | `/var/lib/nfs-quota-agent/history.json` | History file path |
| `history.interval` | `5m` | History snapshot interval |
| `history.retention` | `720h` | History retention (30 days) |
| `policy.enabled` | `false` | Enable the web UI's advisory namespace quota policy/violations views (informational only, does not affect quota sizing) |
| `quotaPolicy.enabled` | `false` | Enforce `QuotaPolicy` custom resources |
| `quotaPolicy.singleWriter` | `false` | Write `QuotaPolicy` status; only when exactly one node runs with `quotaPolicy.enabled` |
| `events.enabled` | `false` | Emit `events.k8s.io/v1` Kubernetes Events about per-PV quota outcomes (see [ADR-0002](docs/adr/0002-kubernetes-events-and-retry-metrics.md)); also renders the `events.k8s.io` create/patch ClusterRole rule only when true — a privilege-widening change, review before enabling on a multi-tenant cluster |
| `nfsExport.hostPath` | `/data` | Host path to NFS export |
| `nodeSelector` | `nfs-server: "true"` | Node selector; DaemonSet pods land on every matching node, so this must not be empty (rejected at render time) |
| `tolerations` | control-plane `NoSchedule` | Default: tolerate `node-role.kubernetes.io/control-plane` (`Exists`, `NoSchedule`) |
| `affinity` | `{}` | Pod affinity |
| `serviceAccount.create` | `true` | Create the ServiceAccount |
| `serviceAccount.annotations` | `{}` | ServiceAccount annotations |
| `serviceAccount.name` | `""` | ServiceAccount name (empty: the release's full name, or `default` if not created) |
| `securityContext.privileged` | `true` | Container security context; quota commands need privileged |
| `podSecurityContext` | `{}` | Pod security context |
| `podAnnotations` | `{}` | Pod annotations |
| `podLabels` | `{}` | Pod labels |
| `hostPID` | `false` | Share the host PID namespace; the agent does not need it |
| `probes.startup.enabled` | `true` | Enable the startup probe (`/health` on the metrics port) |
| `probes.startup.initialDelaySeconds` | `0` | Startup probe `initialDelaySeconds` |
| `probes.startup.periodSeconds` | `10` | Startup probe `periodSeconds` |
| `probes.startup.timeoutSeconds` | `5` | Startup probe `timeoutSeconds` |
| `probes.startup.failureThreshold` | `30` | Startup probe `failureThreshold` |
| `probes.liveness.enabled` | `true` | Enable the liveness probe (`/health` on the metrics port) |
| `probes.liveness.initialDelaySeconds` | `0` | Liveness probe `initialDelaySeconds` |
| `probes.liveness.periodSeconds` | `20` | Liveness probe `periodSeconds` |
| `probes.liveness.timeoutSeconds` | `5` | Liveness probe `timeoutSeconds` |
| `probes.liveness.failureThreshold` | `3` | Liveness probe `failureThreshold` |
| `probes.readiness.enabled` | `true` | Enable the readiness probe (`/ready` on the metrics port) |
| `probes.readiness.initialDelaySeconds` | `0` | Readiness probe `initialDelaySeconds` |
| `probes.readiness.periodSeconds` | `10` | Readiness probe `periodSeconds` |
| `probes.readiness.timeoutSeconds` | `5` | Readiness probe `timeoutSeconds` |
| `probes.readiness.failureThreshold` | `3` | Readiness probe `failureThreshold` |
| `updateStrategy.type` | `RollingUpdate` | DaemonSet rollout strategy |
| `updateStrategy.rollingUpdate.maxUnavailable` | `1` | Max nodes updated concurrently during a rolling update |
| `service.enabled` | `true` | Enable metrics service |
| `service.type` | `ClusterIP` | Service type |
| `service.port` | `9090` | Service port |
| `service.uiPort` | `8080` | Service port of the web UI (only with `webUI.enabled`) |
| `service.annotations` | `{}` | Service annotations |
| `resources.limits.memory` | `128Mi` | Memory limit |
| `resources.limits.cpu` | `100m` | CPU limit |
| `resources.requests.memory` | `64Mi` | Memory request |
| `resources.requests.cpu` | `50m` | CPU request |
| `image.pullPolicy` | `IfNotPresent` | Image pull policy |
| `metrics.serviceMonitor.enabled` | `false` | Enable Prometheus ServiceMonitor |
| `metrics.serviceMonitor.interval` | `""` | Scrape interval |
| `metrics.serviceMonitor.scrapeTimeout` | `""` | Scrape timeout |
| `metrics.serviceMonitor.labels` | `{}` | ServiceMonitor labels |
| `metrics.serviceMonitor.honorLabels` | `true` | Keep the scraped `namespace` (the claim's) over the target's |
| `metrics.prometheusRule.enabled` | `false` | Enable PrometheusRule alerting |
| `metrics.prometheusRule.labels` | `{}` | PrometheusRule labels |
| `metrics.prometheusRule.syncStaleSeconds` | unset | Age of the last full sync at which `NFSQuotaSyncStale` fires, and time without a completed usage sample at which `NFSQuotaUsageSampleStale` does. Unset: 10 × `config.syncInterval`; required if that is not written in whole h/m/s |
| `dashboard.enabled` | `false` | Deploy Grafana dashboard ConfigMap |
| `dashboard.labels` | `{}` | Additional labels for dashboard ConfigMap |
| `dashboard.annotations` | `{}` | Annotations for dashboard ConfigMap |
| `podDisruptionBudget.enabled` | `true` | Create a PodDisruptionBudget. It does not block `kubectl drain`; direct evictions of the agent pod are refused |
| `podDisruptionBudget.maxUnavailable` | `1` | Maximum unavailable pods |
| `podDisruptionBudget.minAvailable` | unset | Minimum available pods. The template renders every non-zero field, and Kubernetes treats the two as mutually exclusive, so also set `maxUnavailable=null` |
| `networkPolicy.enabled` | `false` | Enable NetworkPolicy |
| `networkPolicy.annotations` | `{}` | Annotations for NetworkPolicy |
| `networkPolicy.ingress.from` | `[]` | Optional list of ingress 'from' selectors (empty allows all sources) |
| `networkPolicy.egress.enabled` | `false` | Enable NetworkPolicy egress rules (DNS UDP/TCP 53 and API server) |
| `networkPolicy.egress.apiServer` | `[]` | List of allowed API server CIDRs/ports (empty allows all destinations) |


### Air-gapped installation

Every tagged release publishes `nfs-quota-agent-<version>-offline.tar.gz` —
a self-contained bundle for installing on a cluster with **zero outbound
network access**: the multi-arch agent image as an OCI archive, the
packaged Helm chart, `hack/verify-release.py`, and
`hack/compatibility-matrix.json`. See the bundle's own `BUNDLE-README.md`
for the full air-gapped install walkthrough (load the image into your
private registry with `skopeo copy`, pin the chart to that image's digest
with `hack/update-chart-digest.py` or `--set image.digest=...`, then
`helm install`).

Verify a downloaded bundle before trusting it:

```bash
# Use a trusted, separate checkout — never the verifier or trusted root
# packaged inside the bundle being verified.
git clone --depth 1 --branch v<version> https://github.com/dasomel/nfs-quota-agent.git /tmp/nfs-quota-agent-verify

python3 /tmp/nfs-quota-agent-verify/hack/verify-release.py \
  --bundle nfs-quota-agent-<version>-offline.tar.gz \
  --manifest release-manifest.json \
  --trusted-root /tmp/nfs-quota-agent-verify/hack/sigstore-trusted-root.json \
  --require-signatures
```

This checks the bundle archive's own checksum, that the OCI archive's
image digest matches the release manifest's, and that the chart `.tgz`
inside the bundle matches the release manifest's chart checksum, and requires
valid cosign signatures for both the manifest and the bundle. To build a
bundle locally instead of downloading one, see `make help`'s
`release-bundle` target (needs an already-built image reference and an
already-packaged chart — `IMAGE_REF=... CHART_TGZ=...`).

## Configuration

### Command Line Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--kubeconfig` | (in-cluster) | Path to kubeconfig file |
| `--kube-api-qps` | `50` | Kubernetes API client QPS (> 0) |
| `--kube-api-burst` | `100` | Kubernetes API client burst (>= 1; may be less than QPS) |
| `--nfs-base-path` | `/export` | Local path where NFS export is mounted in container |
| `--nfs-server-path` | `/data` | NFS server's export path |
| `--provisioner-name` | `cluster.local/nfs-subdir-external-provisioner` | Provisioner name to filter PVs (`nfs.csi.k8s.io` for csi-driver-nfs) |
| `--process-all-nfs` | `false` | Process all NFS PVs regardless of provisioner |
| `--sync-interval` | `30s` | Interval between quota synchronization |
| `--metrics-addr` | `:9090` | Address for Prometheus metrics endpoint |
| `--enable-ui` | `false` | Enable integrated web UI dashboard |
| `--ui-addr` | `:8080` | Web UI listen address |
| `--enable-audit` | `false` | Enable audit logging |
| `--audit-log-path` | `/var/log/nfs-quota-agent/audit.log` | Audit log file path |
| `--state-dir` | `/var/lib/nfs-quota-agent` | Host-backed directory for the lock and crash-recovery backups of `/etc/projects` and `/etc/projid`, including the [copy from before the last rewrite](#undoing-a-mapping-file-rewrite), and for the settings [`cleanup`](#cleanup-command) reads (empty disables all of them) |
| `--enable-auto-cleanup` | `false` | Enable automatic orphan directory cleanup |
| `--cleanup-interval` | `1h` | Interval between cleanup runs |
| `--orphan-grace-period` | `24h` | Grace period before deleting orphans |
| `--cleanup-dry-run` | `true` | Dry-run mode (no actual deletion) |
| `--enable-history` | `false` | Enable usage history collection |
| `--history-path` | `/var/lib/nfs-quota-agent/history.json` | Path to store usage history |
| `--history-interval` | `5m` | Interval between history snapshots |
| `--history-retention` | `720h` | How long to keep history data (30 days) |
| `--enable-policy` | `false` | Enable the web UI's advisory namespace quota policy/violations views (informational only, does not affect quota sizing) |
| `--enable-quota-policy` | `false` | Enable QuotaPolicy (`quota.nfs.io/v1alpha1`) custom resource-based quota enforcement |
| `--quota-policy-single-writer` | `false` | Declare this the only QuotaPolicy-enabled agent in the cluster, enabling status write-back (see [docs/quotapolicy-design.md](docs/quotapolicy-design.md)) |
| `--enable-events` | `false` | Emit `events.k8s.io/v1` Kubernetes Events about per-PV quota outcomes (needs the chart's `events.enabled` RBAC grant — see [ADR-0002](docs/adr/0002-kubernetes-events-and-retry-metrics.md)) |
| `--ha-active-file` | (empty) | Path whose existence marks this instance as the active HA owner of quota enforcement; a standby instance (path absent) refuses all quota mutation. Empty disables HA gating (default) |

Helm: optional `kubeAPI.qps` / `kubeAPI.burst` values emit these flags only when set; unset values use binary defaults. Higher limits increase API load during bursts. Set `5` / `10` to restore client-go defaults.

### Mapping cache and XFS read-back

Parsed `/etc/projects` and `/etc/projid` mappings are cached by absolute path and device/inode/size/mtime-ns/ctime-ns. Agent writes invalidate the affected entry. External in-place edits that preserve all of that metadata can leave stale reads; set `NFS_QUOTA_DISABLE_MAPPING_CACHE=1` before starting the agent to bypass the cache.

XFS post-apply verification with a known project ID uses `xfs_quota -x -c "report -p -b -n -L <id> -U <id>" <mount>`. It checks that ID’s hard limit, without resolving its path from the mapping files; it does not independently prove the directory’s project assignment. Full reports remain in use for status and drift checks.

### PV Annotations

The agent uses the following annotations on PersistentVolumes:

| Annotation | Description |
|------------|-------------|
| `nfs.io/project-name` | Custom project name for XFS quota (auto-generated if not set). Must not be `Project`, start with `#`, or start with `-`: those collide with `repquota -P` header/ID rows and are rejected at validation time |
| `nfs.io/quota-status` | `applied`: the limit was set, read back and enforced at the last check. `failed`: the last attempt failed, limits are not enforced, or a directory is gone that this agent had set a quota on since it started. Absent: not processed |
| `nfs.io/quota-status-reason` | Set only with `failed`: a fixed cause such as `LimitsNotEnforced` or `UnsafeShrinkRejected`. See the [integration contract](docs/integration-contract.md#reasons-for-failed) |

### Namespace Quota Policy

With `--enable-policy` (`policy.enabled`), the web UI shows each namespace's storage policy and the claims that violate it. It reads LimitRange, ResourceQuota and namespace annotations. This view is informational: the agent never sizes a quota from it. A quota follows the PV's capacity, or a [`QuotaPolicy`](#quotapolicy-declarative-filesystem-quota-policy).

**Priority of the min/default/max shown: LimitRange > Namespace Annotation.** There is no global default.

#### 1. LimitRange (Recommended)

```yaml
apiVersion: v1
kind: LimitRange
metadata:
  name: storage-limits
  namespace: team-a
spec:
  limits:
  - type: PersistentVolumeClaim
    max:
      storage: 50Gi      # Maximum PVC size
    min:
      storage: 1Gi       # Minimum PVC size
    default:
      storage: 5Gi       # Default PVC size
    defaultRequest:
      storage: 1Gi       # Default request size
```

#### 2. ResourceQuota (Namespace Total)

```yaml
apiVersion: v1
kind: ResourceQuota
metadata:
  name: storage-quota
  namespace: team-a
spec:
  hard:
    requests.storage: 100Gi       # Total storage limit for namespace
    persistentvolumeclaims: 10    # Max number of PVCs
```

#### 3. Namespace Annotations (Fallback)

If no LimitRange is defined for PVCs, the view uses namespace annotations:

| Annotation | Description |
|------------|-------------|
| `nfs.io/default-quota` | Default size shown for the namespace (e.g., `10Gi`); it is not applied to any volume |
| `nfs.io/max-quota` | Maximum shown; larger claims are listed as violations, not limited (e.g., `100Gi`) |

## How It Works

1. **Filesystem Detection**: The agent automatically detects the filesystem type (XFS, ext4 or Btrfs) at startup

2. **PV Detection**: The agent watches for NFS PersistentVolumes that are:
   - In `Bound` state
   - Provisioned by the configured provisioner (or all NFS PVs if `--process-all-nfs` is set)
   - Supports both **native NFS PVs** (`pv.Spec.NFS`) and **CSI-based NFS PVs** (`nfs.csi.k8s.io` driver)

3. **Path Mapping**: Converts NFS server paths to local paths:
   - **Native NFS**: Uses `pv.Spec.NFS.Path`
   - **CSI NFS**: Uses `pv.Spec.CSI.VolumeAttributes["share"]` + `["subdir"]`
   - Example: `/data/namespace-pvc-xxx` → `/export/namespace-pvc-xxx`

4. **Project ID Generation**: Creates unique project IDs from PV names using FNV hash

5. **Quota Application**:
   - **XFS**: Uses `xfs_quota` to initialize projects and set block limits
   - **ext4**: Uses `chattr` to set project attributes and `setquota` for limits
   - **Btrfs**: Uses `btrfs qgroup limit` on the subvolume
   - For XFS and ext4, creates project entries in `projects` and `projid` files

6. **Status Tracking**: Updates PV annotations to reflect quota status

## Why Run on NFS Server Node?

The agent **must** run on the NFS server node. This is not optional.

### Reason

```
┌─────────────────────────────────────────────────────────────┐
│                     NFS Server Node                         │
│  ┌────────────────────────────────────────────────────────┐ │
│  │              nfs-quota-agent (Pod)                     │ │
│  │                                                        │ │
│  │   xfs_quota / setquota / btrfs commands                │ │
│  │              ↓                                         │ │
│  │   hostPath: /data  →  container: /export               │ │
│  └────────────────────────────────────────────────────────┘ │
│                          ↓                                  │
│  ┌────────────────────────────────────────────────────────┐ │
│  │          XFS/ext4/Btrfs Filesystem (/data)             │ │
│  │   Project quota can ONLY be set on local filesystem    │ │
│  └────────────────────────────────────────────────────────┘ │
└─────────────────────────────────────────────────────────────┘
```

| Constraint | Description |
|------------|-------------|
| **Quota commands are local-only** | `xfs_quota`, `setquota` and `btrfs` only work on local filesystems |
| **NFS client cannot set quotas** | Quota commands do not work over NFS mounts |
| **Direct filesystem access required** | The agent needs hostPath access to the actual disk |

### Configuration (NFS server in cluster)

If your NFS server is a Kubernetes node:

```yaml
# Label your NFS server node
kubectl label node <nfs-server-node> nfs-server=true

# DaemonSet uses nodeSelector
nodeSelector:
  nfs-server: "true"

# Volume mounts the actual filesystem
volumes:
  - name: nfs-export
    hostPath:
      path: /data  # The actual NFS export directory on the server
```

### Required Volume Mounts

The agent requires specific volume mounts and host access to execute quota commands properly:

| Volume/Setting | Path | Type | Description |
|----------------|------|------|-------------|
| `hostPID` | - | `false` (chart default) | Not required: the agent never inspects host processes. The chart's `hostPID` value exists only as an opt-in for a deployment that needs it |
| `nfs-export` | Host NFS path | Directory | The actual NFS export directory |
| `dev` | `/dev` | Directory | Access to block devices for quota commands |
| `etc-projects` | `/etc/projects` | FileOrCreate | Project ID to path mapping file |
| `etc-projid` | `/etc/projid` | FileOrCreate | Project name to ID mapping file |
| `state` | `/var/lib/nfs-quota-agent` | DirectoryOrCreate | Lock and [backups](#undoing-a-mapping-file-rewrite) of the two files above, and usage history |

The Helm chart automatically configures these mounts. For manual deployment:

```yaml
spec:
  containers:
    - name: nfs-quota-agent
      volumeMounts:
        - name: nfs-export
          mountPath: /export
        - name: dev
          mountPath: /dev
        - name: etc-projects
          mountPath: /etc/projects
        - name: etc-projid
          mountPath: /etc/projid
        - name: state
          mountPath: /var/lib/nfs-quota-agent
  volumes:
    - name: nfs-export
      hostPath:
        path: /data  # Your NFS export path
        type: Directory
    - name: dev
      hostPath:
        path: /dev
        type: Directory
    - name: etc-projects
      hostPath:
        path: /etc/projects
        type: FileOrCreate
    - name: etc-projid
      hostPath:
        path: /etc/projid
        type: FileOrCreate
    - name: state
      hostPath:
        path: /var/lib/nfs-quota-agent
        type: DirectoryOrCreate
```

**Note:** The `/etc/projects` and `/etc/projid` files are used by XFS and ext4 project quota systems to track project IDs and their associated paths.

### External NFS Server (outside cluster)

If your NFS server is **not** part of the Kubernetes cluster (e.g., NAS appliance, external VM):

The binary's default `--provisioner-name` is the legacy `cluster.local/nfs-subdir-external-provisioner` (the chart passes `nfs.csi.k8s.io`), so without the flag below csi-driver-nfs volumes are skipped. Use the legacy value if your PVs come from nfs-subdir-external-provisioner.

#### Option 1: Run agent directly on NFS server (Recommended)

```bash
# On the NFS server (not in Kubernetes)

# Download and run the binary
./nfs-quota-agent \
  --kubeconfig=/path/to/kubeconfig \
  --nfs-base-path=/data \
  --nfs-server-path=/data \
  --provisioner-name=nfs.csi.k8s.io \
  --sync-interval=30s

# Or run as systemd service
cat <<EOF | sudo tee /etc/systemd/system/nfs-quota-agent.service
[Unit]
Description=NFS Quota Agent
After=network.target

[Service]
Type=simple
ExecStart=/usr/local/bin/nfs-quota-agent \
  --kubeconfig=/etc/kubernetes/admin.conf \
  --nfs-base-path=/data \
  --nfs-server-path=/data \
  --provisioner-name=nfs.csi.k8s.io
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
EOF

sudo systemctl enable --now nfs-quota-agent
```

#### Option 2: Run as Docker container on NFS server

```bash
# On the NFS server
sudo touch /etc/projects /etc/projid   # without the files, Docker creates directories
docker run -d \
  --name nfs-quota-agent \
  --privileged \
  -v /data:/export \
  -v /dev:/dev \
  -v /etc/projects:/etc/projects \
  -v /etc/projid:/etc/projid \
  -v /var/lib/nfs-quota-agent:/var/lib/nfs-quota-agent \
  -v /path/to/kubeconfig:/kubeconfig:ro \
  ghcr.io/dasomel/nfs-quota-agent:0.7.2 \
  --kubeconfig=/kubeconfig \
  --nfs-base-path=/export \
  --nfs-server-path=/data \
  --provisioner-name=nfs.csi.k8s.io
```

#### Option 3: Add NFS server to cluster

Add the NFS server as a Kubernetes node (worker), then use `nodeSelector`.

```bash
# On NFS server - join the cluster
kubeadm join <control-plane>:6443 --token <token> ...

# Label the node
kubectl label node <nfs-server> nfs-server=true
```

## Architecture

```mermaid
flowchart LR
    K["Kubernetes PV state"] --> A["Quota Agent"]
    A --> R["Path and policy resolver"]
    R --> Q["Quota engine"]
    Q --> F["NFS backing filesystem"]
    A --> K
```

The filesystem—not the NFS client mount—is the enforcement plane. See the
[architecture guide](docs/architecture.md) for subsystem responsibilities, policy
boundaries, reconciliation, and the full PV-to-quota sequence. Platforms that read
quota state should follow the [integration contract](docs/integration-contract.md).

## CLI Commands

The agent provides several management commands:

```bash
# Run quota enforcement agent (default)
nfs-quota-agent run --nfs-base-path=/export --provisioner-name=nfs.csi.k8s.io

# Show quota status and disk usage
nfs-quota-agent status --path=/data

# Show top directories by usage
nfs-quota-agent top --path=/data -n 10

# Watch mode (refresh every 5s)
nfs-quota-agent top --path=/data --watch

# Generate report in different formats
nfs-quota-agent report --path=/data --format=json
nfs-quota-agent report --path=/data --format=yaml --output=report.yaml
nfs-quota-agent report --path=/data --format=csv --output=quotas.csv

# Start web UI dashboard
nfs-quota-agent ui --path=/data --addr=:8080
```

### Scripting: JSON output and exit codes

`status`, `top` and `audit` take `--format=json` (default `table`). Stdout then holds only JSON; warnings and errors go to stderr. Sizes are integer bytes and times are RFC 3339. In the `status` and `top` documents names are lowerCamelCase and every field is always present: `null` means there is no such value. `audit` prints the audit log's own entries, so it uses the log's `snake_case` names and omits fields an entry does not record. A file name that is not valid UTF-8 has its invalid bytes replaced by U+FFFD.

| Command | Document |
|---|---|
| `status` | `timestamp`, `path`, `filesystem`, `disk{total,used,available,usedPct}`, `pvStatusAvailable`, `summary{totalDirectories,totalUsed,totalQuota,warningCount,exceededCount,failedCount}`, `quotas[]`, `warnings[]`. A row has `directory`, `path`, `used`, `quota`, `usedPct` (share of the quota), `status` (`ok`, `warning`, `exceeded`, `no_quota`, `unknown`), `pvName`, `quotaStatus` (`failed` or `null`), `quotaStatusReason`, `enforcedLimitBytes`. All rows are listed; `--all` affects the table only |
| `top` | One line per snapshot (JSON Lines): `timestamp`, `path`, `filesystem`, `disk`, `quotas[]` (the first six row fields, up to `-n`), `warnings[]`. With `--watch`, one line every 5s |
| `audit` | One line per entry (JSON Lines), oldest first, as stored in the log file: `timestamp`, `action`, `path`, `success`, and when recorded `correlation_id`, `pv_name`, `namespace`, `pvc_name`, `reason`, `replaced_by_pv`, `project_id`, `project_name`, `old_quota_bytes`, `new_quota_bytes`, `enforced_quota_bytes`, `fs_type`, `error`, `node_name`, `agent_id`, `policy{name,uid,generation,outcome,decision_id}`. No match prints nothing. A log line that is not an entry is skipped, with a count on stderr (`skipped` in `/api/audit`) |

**When the limits cannot be read** (the report command failed or reported an error, the projects or projid file is unreadable, the filesystem is not detected, the report is empty because project quotas are not enforced, or the limits are recorded for another path), the `status` and `top` documents carry `"quotaReportAvailable": false`, and each row `"status": "unknown"`, `"limitKnown": false` and `null` for `quota` and `usedPct`; `used` is then the apparent file size. `summary.totalQuota`, `warningCount` and `exceededCount` are `null`, not `0`, and `warnings[]` says why. These two fields are the exception to "always present": they are written only as `false`. `report` does the same with `quota_report_available`, `limit_known`, `quota_bytes`, `used_pct`, `total_quota_bytes`, `warning_count` and `exceeded_count` (empty cells in CSV), and adds `warnings[]`. The exit code stays `0`.

**When the PVs cannot be listed** (there is a cluster, but the list failed or timed out), the `status` document carries `"pvStatusAvailable": false`, each row `"pvKnown": false` with `null` for the PV fields, `summary.failedCount` is `null`, not `0`, and `warnings[]` says why. `pvKnown` is written only as `false`. Without a cluster nothing changes. The exit code stays `0`.

```bash
# directories at 90% or more of their quota
nfs-quota-agent status --path=/data --format=json | jq -r '.quotas[] | select(.status == "warning" or .status == "exceeded") | .path'

# fail a job if anything was left out of the answer
nfs-quota-agent status --path=/data --format=json | jq -e '.warnings == []' >/dev/null

# largest directory, every 5s
nfs-quota-agent top --path=/data --watch --format=json | jq --unbuffered -r '.quotas[0].path'

# failed operations
nfs-quota-agent audit --format=json --fails-only | jq -r '[.timestamp, .pv_name, .error] | @tsv'
```

| Exit code | Meaning |
|---|---|
| `0` | Done, also when a filter matches nothing. `status` and `top` also exit 0 when the PVs cannot be listed or the quota report fails; see `warnings` (the table of `top`, and of `status` for a failed report, says nothing) |
| `1` | The command failed (filesystem not detected, audit log unreadable, invalid `--start`, `--end` or interval, unknown command). No JSON document is written |
| `2` | A flag is unknown or its value is not accepted (the message names the flag and the accepted values), or an argument is not expected (only `completion` takes one, the shell, and `help` one, a command). Nothing is done. `version` and `help` ignore unknown flags and still exit 0, as does `completion` after the shell name |

**Upgrading scripts.** Since v0.7.1, the agent rejects values that used to exit 0 or were silently replaced: an unknown `audit --action` (also a wrong case, such as `create`) listed nothing, an unknown `audit --format` printed the `text` form, an unknown `report --format` printed the table, and a negative `top -n` printed an empty table. An argument that is not a flag was ignored together with every flag after it (`cleanup --dry-run false --force` ran a dry run); it is now refused. Write boolean flags as `--flag=true` / `--flag=false`, such as `--process-all-nfs=true` or `--dry-run=false`: with `--process-all-nfs true`, the value and every flag after it were silently dropped. A negative `audit --limit`, and `run` with a zero or negative `--sync-interval` (or `--cleanup-interval` / `--history-interval` with that feature on), crashed; they now stop at startup with a message. `audit --format=json` no longer prints the `Found N audit entries:` line before the entries, or `No audit entries found matching the filter.` when there are none; the entry lines are unchanged.

Shell completion (`nfs-quota-agent completion bash|zsh|fish`) is generated from the flags the binary accepts; regenerate installed scripts after upgrading.

### `cleanup` command

`cleanup` lifts the limit of a project whose directory no PV uses (a deleted PV leaves its limit in force) and removes its `/etc/projects` and `/etc/projid` lines. It deletes no directory. XFS and ext4 only: on Btrfs it says so and does nothing.

It is a dry run unless you pass `--dry-run=false`, and then asks before removing (`--force` skips the question). The dry run lists ID, name, current limit and path of what would be removed, and every other unused mapping with the reason it is skipped.

On a chart install, run it inside the agent pod of the NFS server node (recommended). There the agent's settings are at hand: at every start it records its `--nfs-base-path`, `--nfs-server-path` and `--provisioner-name` in `agent-settings.json` in the state directory, and `cleanup` takes each of `--path`, `--nfs-server-path` and `--provisioner-name` that you leave out from there, saying so in its header.

```bash
# dry run
kubectl exec -n nfs-quota-agent ds/nfs-quota-agent -- /nfs-quota-agent cleanup

# remove, after a confirmation prompt
kubectl exec -it -n nfs-quota-agent ds/nfs-quota-agent -- /nfs-quota-agent cleanup --dry-run=false
```

A flag that you give with another value than the recorded one refuses the run (a dry run lists and says it would be refused), and `--allow-empty-pv-list` does not override it. The message names the flag, both values and the file. If the file is stale, for example after a rollback to an older agent, delete it. A record that cannot be read, is malformed or has an unknown format version refuses a live run as well.

Without a record (an older agent, an empty `--state-dir` or one that is not the agent's) a live run needs `--path`; a dry run goes on with the default `/data` and says so. The files record paths as the agent sees them (`/export/...`), so `--path` must be exactly the agent's `--nfs-base-path`: with a parent of it, the PV paths no longer protect their directories; only the project name and the path-ending check below do. `--nfs-server-path` must match the agent's, and `--provisioner-name` must equal the agent's value (the chart's default is `nfs.csi.k8s.io`; the binary's default is the legacy `cluster.local/nfs-subdir-external-provisioner`):

```bash
kubectl exec -n nfs-quota-agent ds/nfs-quota-agent -- /nfs-quota-agent cleanup \
  --path=/export --nfs-server-path=/data --provisioner-name=nfs.csi.k8s.io
```

The record is only as right as the agent's own flags.

| Flag | Default | |
|---|---|---|
| `--path` | the recorded value, else `/data` | The agent's `--nfs-base-path`. A live run needs it, typed or recorded |
| `--nfs-server-path` | the recorded value, else `/data` | The agent's `--nfs-server-path` |
| `--provisioner-name` | the recorded value, else `cluster.local/nfs-subdir-external-provisioner` | The agent's `--provisioner-name` |
| `--projects-file`, `--projid-file` | `/etc/projects`, `/etc/projid` | The files the agent writes. `<path>/projects` and `<path>/projid`, read by earlier releases, are no longer read; a warning names them if they exist and differ. Both files must exist, or the command stops with an error (dry run too) |
| `--audit-log` | empty (not recorded) | Each removal, or failure, as a `DELETE` entry with reason `cleanup_command`, or `cleanup_leftover` for a leftover name line (no limit was lifted). With `audit.enabled`, use `/var/log/nfs-quota-agent/audit.log` |
| `--state-dir` | `/var/lib/nfs-quota-agent` | Lock and pre-rewrite [backup](#undoing-a-mapping-file-rewrite) of the mapping files, and the agent's recorded settings; must be the agent's (on the host: the chart's `state.hostPath`); empty disables all of them |
| `--allow-empty-pv-list` | off | The cluster really has no PVs on this export: remove although the PV list is empty or shows none of this export (see below) |

A project is removed only if all of this holds, otherwise it is skipped:

- its name starts with `pv_` and its ID is one the agent derives from that name; a custom `nfs.io/project-name` is never removed
- it has exactly one name and one path, inside `--path`
- no PV may have its data at, under or above that path, or maps to that name (checked again right before each removal)
- its path does not end, on whole directory names, with any PV's path below the export (`<anything>/pvc-a` for the PV at `pvc-a`; for a PV path outside `--nfs-server-path`, its last directory name). Such a path looks like the PV's data under another base: check `--path`. This also keeps a real orphan whose path happens to end that way; remove it by hand
- no CSI PV without `share` belongs to the `--provisioner-name` driver or to `nfs.csi.k8s.io`: where its data is cannot be told, so nothing is removed. Such PVs of other drivers (block storage) do not block

A project whose `/etc/projects` line is already gone (removing its `/etc/projid` line failed earlier) is listed as a leftover name line, if no PV derives the name and the ID has no other name. No limit is set for a leftover: its line is removed only when the limit of its ID reads back as none (on ext4 by ID only, from `repquota -P -n -v`, as `repquota -P` omits a project that uses nothing although its limit is set; with no report row only while project quota is enforced; a failure the tool states in its output, an ext4 report that stops before its end, or an ext4 row whose hard limit cannot be read, is not a read-back). Otherwise it is kept and listed as skipped. The same blocks as above apply to it.

A line counts only as the agent writes it: no leading blank, and an ID in plain decimal (no sign, leading zero or surrounding blank). A project with any other line for its ID is left alone.

The whole run is refused, with a non-zero exit code, when the PV list does not look like this export's cluster: it is empty, or no listed PV has a project name found in `/etc/projid`, or a path under `--nfs-server-path` that maps below `--path` to an existing directory or a `/etc/projects` line. A dry run still lists what it would remove and says it would be refused. Pass `--allow-empty-pv-list` only after checking `--kubeconfig`, `--path` and `--nfs-server-path`, for example when the last PV of this export has been deleted. A foreign cluster that happens to share a directory or volume name passes this check.

The run is also refused when a PV annotated `nfs.io/quota-status: applied` has its project recorded in `/etc/projects` at a different path from the one `--path` and `--nfs-server-path` give it: one of the flags is wrong. The message names both paths. `--allow-empty-pv-list` does not override this. With no applied, mapped volume, wrong flags are not detected this way. The record does not change this check. The agent applies only `Bound` PVs, so a volume restored with that annotation at a new path and left `Released` or `Available` keeps refusing the command. If you know that such a PV is a restored or stale copy, first make sure `--kubeconfig` is this export's cluster, then remove its annotation: `kubectl annotate pv <name> nfs.io/quota-status-`.

The limit is lifted first and then read back. If lifting fails, or the read-back fails (also when `repquota` or `xfs_quota` exits 0 but states an error in its output) or still shows a limit (on XFS also when the project quota state is not enforced), the lines stay, the failure is reported and the exit code is non-zero. A directory that is kept is unlimited afterwards.

The command and the agent take turns writing the two files through an advisory `flock` on `mapping-files.lock` in the state directory, so neither loses the other's lines (both must use the same `--state-dir` and be a release with this lock; an editor or script that does not take it is not excluded). A writer that waits 10 seconds gives up and writes nothing: the command keeps the lines and exits non-zero. In the agent, a quota apply is tried again at the next sync; after an orphan removal that timed out, the directory is gone and its lines stay until a takeover or `cleanup`; and at start, when it checks the two files for crash recovery, it exits and is restarted. With an empty `--state-dir`, a state directory that cannot be created or is not a directory, a lock file that cannot be opened or created there (for example on a read-only file system), or a filesystem that cannot lock, the files are written without it after a warning. A state directory that exists but cannot be searched, or whose parent cannot, is different: it may hold a `.pending`, so nothing is written and the agent does not start. The lock does not cover the command's decision that a project is unused, or lifting its limit: still run it when no PV is being created, resized or deleted, and not on an HA standby.

Example dry run:

```
NFS Quota Cleanup
=================

Path: /export (from the agent's settings)
NFS server path: /data (from the agent's settings)
Provisioner name: nfs.csi.k8s.io (from the agent's settings)
Mode: DRY-RUN (no changes)

Mapping files: /etc/projects, /etc/projid
Found 2 confidently active NFS PersistentVolume path(s), 0 ambiguous

Skipped 1 project(s) instead of guessing:

  [SKIP] 7 (webroot) /export/webroot — project name "webroot" was not derived by the agent (no "pv_" prefix)

Found 1 orphaned quotas:

PROJECT_ID   PROJECT_NAME                        LIMIT        PATH
------------------------------------------------------------------------------------------
<id>         pv_deleted_app_data                 10.0 GiB     /export/deleted-app-data  [dir exists (2.5 GiB)]

Dry-run mode: No changes made.
Run with --dry-run=false to remove orphaned quotas. Directories are not deleted.
```

#### Undoing a mapping file rewrite

Before a line is removed from `/etc/projects` or `/etc/projid`, the file is saved in the state directory as `projects.pending` or `projid.pending`, and renamed to `projects.prev` or `projid.prev` once the rewrite is on disk. A `.pending` therefore means a rewrite that did not finish: the next write or start restores the file from it, whatever the file looks like. `cleanup` restores only right before it writes, so a dry run on a damaged file can list live projects. Until the restore has succeeded and the `.pending` is gone, nothing more is written, and after a failed restore the agent does not start. A mapping file that has been deleted is not recreated. A `.prev` is never restored automatically. On a full disk it is removed to make room for the backup or its restore. If there is still no space for the backup, the removal is refused: no line is removed, the error names the state directory, and the `.prev` is already gone. Free space there; the lines stay until a later removal, such as `cleanup`.

This has costs. A crash just before the rename brings the removed lines back, and they show up as orphans again. The state directory is also synced before a line is added, so that a `.pending` renamed by a process killed before its own sync cannot come back over that line. If syncing the state directory after the rename fails, which is only warned about, a power loss may bring the `.pending` back, and restoring it also drops the lines added since. On a file system that cannot fsync a directory the same can happen, and a power loss during a rewrite can also take the `.pending` with it and leave a truncated file without a backup; that is warned about once and does not stop writes or the start. Hand edits made while a `.pending` exists are overwritten by the restore. An earlier release ignores `.pending`, so after a failed or interrupted rewrite, start this release once more before rolling back, or copy the file over by hand.

A `.bak` is what an earlier release left, and only the agent's start handles it. Next to an empty or malformed file it is restored once, which also drops the lines added since that release wrote it; next to a well-formed file it becomes `.prev`. Beside a `.pending`, which is newer, it is not restored but renamed to `projects.bak.old` or `projid.bak.old`, or to the first free of `.bak.old.1` to `.bak.old.99`, with a warning; nothing reads or overwrites these files, so delete them once you have checked them (if every name is taken, the `.bak` is left in place). A malformed file without a backup is left as it is and logged as an error at start; a torn line in it blocks that project's quota until you remove the line by hand, editing the file in place.

To undo the last rewrite by hand, on the NFS server and while neither the agent nor `cleanup` is writing: compare the two files, then copy over in place (`cp /var/lib/nfs-quota-agent/projects.prev /etc/projects`, never `mv`: the file is bind-mounted into the pod). This restores mapping lines only, not quota limits or directories. Lines added since that rewrite are not in `.prev`, so add them back. Each removal overwrites `.prev`, so it covers only the last rewrite of that file.

### Web UI Dashboard

Start the web UI for visual monitoring:

```bash
nfs-quota-agent ui --path=/data --addr=:8080
```

Then open http://localhost:8080 in your browser.

![Dashboard Screenshot](docs/screenshots/01-dashboard-quotas.png)

Features:
- Real-time disk usage overview with visual progress bars
- PV/PVC binding status display
- Expandable file browser (click rows to view directory contents)
- Orphan directory management with immediate deletion
- Usage trends and history tracking
- Namespace quota policy display
- Audit log viewer
- Search, filter, and sortable tables
- Auto-refresh every 10 seconds

### Example Output

**status command:**
```
NFS Quota Status
================

Path:       /data
Filesystem: xfs
Total:      1.0 TiB
Used:       650.5 GiB (63.5%)
Available:  373.5 GiB

Directory Quotas (45 total)
--------------------------------------------------------------------------------
DIRECTORY                  USED      QUOTA     USED%   STATUS
default-pvc-abc123         8.5 GiB   10 GiB    85.0%   OK
prod-data-xyz789           9.8 GiB   10 GiB    98.0%   WARNING
dev-logs-def456            5.2 GiB   5 GiB     104.0%  EXCEEDED
...
```

**top command:**
```
NFS Quota Top - 15:04:05
Path: /data | Total: 1.0 TiB | Used: 650.5 GiB (63.5%) | Free: 373.5 GiB

#   DIRECTORY              USED      QUOTA     USED%   BAR
1   prod-data-xyz789       9.8 GiB   10 GiB    98.0%   [██████████████████░░]!
2   default-pvc-abc123     8.5 GiB   10 GiB    85.0%   [█████████████████░░░]
3   dev-logs-def456        5.2 GiB   5 GiB     104.0%  [████████████████████]!
```

### Prometheus Metrics

The agent exposes metrics on `:9090/metrics`:

```
# Disk metrics
nfs_disk_total_bytes{path="/data"} 1099511627776
nfs_disk_used_bytes{path="/data"} 698488954880
nfs_disk_available_bytes{path="/data"} 401022672896

# Per-directory quota metrics
nfs_quota_used_bytes{directory="prod-data-xyz789",pv="pvc-0b6f2c1e",pvc="data",namespace="prod"} 10523566080
nfs_quota_limit_bytes{directory="prod-data-xyz789",pv="pvc-0b6f2c1e",pvc="data",namespace="prod"} 10737418240
nfs_quota_used_percent{directory="prod-data-xyz789",pv="pvc-0b6f2c1e",pvc="data",namespace="prod"} 98.01

# Summary metrics
nfs_quota_directories_total 45
nfs_quota_warning_count 3
nfs_quota_exceeded_count 1
# 0: limits could not be read. No warning or exceeded counts then, and no limit or
# percent for unread volumes, so their usage alerts resolve: see docs/troubleshooting.md
nfs_quota_report_available 1

# Age of the usage values above
nfs_quota_usage_sample_timestamp_seconds 1798128010

# Enforcement and sync health
nfs_quota_agent_pv_status{status="applied",reason=""} 44
nfs_quota_agent_pv_status{status="failed",reason="UnsafePath"} 1
nfs_quota_agent_limits_enforcement_checked 1
nfs_quota_agent_limits_enforced 1
nfs_quota_agent_last_full_sync_timestamp_seconds 1798128000
```

The disk, per-directory and summary values are not read by a scrape. A
background sampler collects them, and a scrape formats its last sample. A
collection starts at start-up and then every sync interval
(`config.syncInterval` / `--sync-interval`) unless the previous one is still
running. The values are as of `nfs_quota_usage_sample_timestamp_seconds`, when
that sample's collection started (0 before the first, while the usage series are
absent). With collections shorter than the interval they are at most one interval
plus one collection old, otherwise as old as the collection is slow. A slow
collection is still published, with a `WARN` log line at most hourly if it took
more than five intervals. A hung quota report or directory walk cannot be
cancelled: it stops the sampling until the agent restarts, and
`NFSQuotaUsageSampleStale` reports it. A collection that panics is logged (the
same panic again at most hourly, with the number left out) and counts as failed;
the previous sample stays. An HA standby samples and exports
usage like the active node.

The three per-directory series name the volume and tenant: `pv` is the PV the
directory belongs to, `pvc` and `namespace` are its claim. Only a PV this agent
would limit counts: one it manages (`provisionerName` / `processAllNFS`) whose
path it does not refuse (including a released PV's basename mapping that a
StorageClass-selecting `QuotaPolicy` would refuse). A Bound PV comes first, so a
re-used directory carries the new claim's name; then a Released one, then any
other phase. A released PV keeps naming its directory until a Bound PV, managed
or not, uses it. Within one of these ranks a direct mapping beats a basename one,
then PV name; two or more basename mappings, all Bound or all not, name none. `pv` and `pvc` are empty, and `namespace` is not written, where there
is no such value.

As for quotas, the NFS server a PV names is not compared. With more than one NFS
server, a PV of another server that this agent manages, with the same export path
or a basename that maps onto a local directory, is not told apart from a local
one. Keep export paths distinct and set `config.nfsServerPath`, or leave
`processAllNFS` off and give each server's provisioner its own name.

The names come from the PVs listed by the last successful full sync. A new,
changed or deleted PV or claim shows only after the next one, and while syncs keep failing (for example, PVs cannot be listed) the
old names stay with no time limit; watch
`nfs_quota_agent_last_full_sync_timestamp_seconds` (the `NFSQuotaSyncStale`
alert). After an agent restart the series are unnamed until the first sync
completes.

Directories that no PV names and that share a basename (`a/data`, `b/data`, or
application directories such as `data` and `logs` inside volumes) are one
series. Only one of them is reported: one with a limit first, then the highest
usage percentage, then the most bytes used, then the first path in order.
`nfs_quota_directories_total` and the warning and exceeded counts still count all
of them.

`namespace` is also a label Prometheus attaches to a target. The chart's
ServiceMonitor sets `honorLabels: true`
(`metrics.serviceMonitor.honorLabels`), so a series of a claimed volume carries
the claim's namespace and every other series keeps the agent's. A scrape job of
your own needs `honor_labels: true` for the same result; without it the claim's
namespace arrives as `exported_namespace`, `namespace` stays the agent's, and the
recording rules below total everything under it.

With `metrics.prometheusRule.enabled=true` the chart also records totals per claim
namespace, leaving out directories without a claim:
`namespace:nfs_quota_used_bytes:sum` and `namespace:nfs_quota_limit_bytes:sum`
(`sum by (namespace) (...{pvc!=""})`).

`nfs_quota_agent_pv_status{status,reason}` counts PVs by the outcome this agent
itself reached in its last completed full sync, so a change seen by the watch
shows at the next sync. `applied`: the limit is in force. `failed`: the attempt
ended in an error, with the reason of `nfs.io/quota-status-reason`, or a volume
this agent had limited lost its directory. `pending`: no verdict in that pass
(overlapping paths could not be checked, the XFS block size could not be read, or
a directory is not measured yet).
PVs that are not managed, have no directory on this node, or are seen by an HA
standby are not counted. A PV without an NFS path (a CSI PV with no share) is
the exception: every node counts it as `failed` (`EnforcementFailed`), so it is
counted once per node, and it has no status annotation; see the agent log. The
three statuses are always present; a reason only while it has PVs.

A restart can clear a real failure. A volume whose directory disappeared is
counted only while the agent process that had limited it is running. After a
restart no node counts it and `NFSQuotaPVFailed` resolves, although the PV
annotation still says `failed`.

`nfs_quota_agent_limits_enforcement_checked` and
`nfs_quota_agent_limits_enforced` describe the latest check (one per full sync).
When it could not decide, the first is 0 and the second has no sample.

With `metrics.prometheusRule.enabled=true` the chart defines these alerts:

| Alert | Fires when | For | Severity |
|---|---|---|---|
| `NFSQuotaUsageHigh` | a directory is above 90% of its limit | 5m | warning |
| `NFSQuotaUsageExceeded` | a directory is at or above 100% | 5m | critical |
| `NFSQuotaAgentDown` | no agent reports | 1m | critical |
| `NFSQuotaPVFailed` | PVs are `failed`, per reason | the hold time below | warning |
| `NFSQuotaLimitsNotEnforced` | the export does not enforce limits | 5m | critical |
| `NFSQuotaEnforcementUnknown` | the latest check could not decide whether limits are enforced (not on an HA standby) | the hold time below | warning |
| `NFSQuotaSyncStale` | no full sync succeeded for `syncStaleSeconds` (default 10 sync intervals), or none yet (not on an HA standby) | 5m | warning |
| `NFSQuotaVerificationFailing` | a read-back did not match in the last 15m | 1m | warning |
| `NFSQuotaUsageSampleStale` | no usage sample completed for `syncStaleSeconds`, or none yet (not on an HA standby) | 5m | warning |
| `NFSQuotaLimitsUnknown` | the limits could not be read (not on an HA standby) | 15m | warning |

The hold time is the larger of 300s and 2 sync intervals, whether or not
`syncStaleSeconds` is set. If `config.syncInterval` is not written in whole
h/m/s, it is the larger of 300s and a fifth of `syncStaleSeconds`.

With `events.enabled=true`, the active agent also reports usage as Events, from
each usage sample, on the PV the directory is named after (above). A directory
without such a PV, or without a limit in the quota report, gets none. The
thresholds are those of the two usage alerts and are not configurable. The
sampler, and so these Events, needs the metrics endpoint (on unless
`--metrics-addr` is empty):

| Event | Type | When | Message |
|---|---|---|---|
| `QuotaNearLimit` | Normal | usage goes above 90% of the limit | `Usage is above 90% of the quota limit of <limit>` |
| `QuotaExceeded` | Warning | usage reaches 100% | `Usage has reached the quota limit of <limit>` |

A volume gets one Event when it enters a level and none while it stays there. It
is re-armed only after usage falls below 85%, so one hovering at a threshold does
not repeat. Removing its limit also re-arms it, once two samples in a row whose
report was read show no limit: a limit removed and set again before the second one
is not announced again. A volume that returns from near
the limit to 100% gets `QuotaExceeded` unless one was sent for it in the last
24h. While it is still over a threshold, the Event for where it is then is
repeated once per 24h. The state is in memory: after a restart or an HA failover,
every volume still over a threshold is reported once more, at most 50 Events per
sample, exceeded ones first. A volume that crosses again within two sync
intervals of the same message is suppressed by the recorder's de-duplication.

`nfs_quota_agent_reconcile_phase_duration_seconds{phase}` is a histogram with
1ms–5s buckets (plus +Inf), `_sum` and `_count`. Fixed phases are `lock_wait`
(waiting for the global mutex), `apply` (quota commands including project-file
writes/fsync), `verify` (read-back command), `status_update` (PV annotation
GET/UPDATE, including client limiter waits and existing error handling), and
`other` (remaining work under the mutex, including audit and event enqueue).
Each successful or failed watch reconcile records every phase once; skipped
phases are zero, including cache hits. HA standby and full sync are excluded.
Queue wait is unavailable because the coalescing queue does not store enqueue
timestamps. Async Event delivery and work before taking the mutex are excluded.
This histogram is fresh on every scrape, as is the formatting of the last usage sample; the other metrics retain their 30s cache.

Prebound E2E phase 2 reports histogram deltas as `phase_seconds_total`,
`phase_seconds_mean`, `phase_time_share`, and `reconciles_counted`. Shares divide
by summed phase time (not elapsed burst wall time); all watch attempts in the
scrape interval contribute, including unrelated PVs, retries and cache hits.
Missing scrapes/series or counter resets produce nulls, without failing the stage.

## Usage Examples

### With csi-driver-nfs (Recommended)

[csi-driver-nfs](https://github.com/kubernetes-csi/csi-driver-nfs) is the recommended NFS provisioner for Kubernetes. It follows the CSI standard and supports VolumeSnapshots.

```bash
# Configure agent for csi-driver-nfs
helm install nfs-quota-agent oci://ghcr.io/dasomel/charts/nfs-quota-agent \
  --version 0.7.2 \
  --namespace nfs-quota-agent \
  --create-namespace \
  --set config.provisionerName=nfs.csi.k8s.io
```

```yaml
# StorageClass for csi-driver-nfs
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: nfs-csi
provisioner: nfs.csi.k8s.io
parameters:
  server: nfs-server.example.com
  share: /data
reclaimPolicy: Delete
volumeBindingMode: Immediate
mountOptions:
  - nfsvers=4.1
  - hard                    # Retry indefinitely on failure (data safety)
  - noatime                 # Disable access time updates (performance)
  - rsize=1048576           # Read block size 1MB (performance)
  - wsize=1048576           # Write block size 1MB (performance)
---
# PVC using csi-driver-nfs StorageClass
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-data
spec:
  accessModes:
    - ReadWriteMany
  storageClassName: nfs-csi
  resources:
    requests:
      storage: 10Gi  # Quota will be enforced at 10Gi
```

#### Namespace/PVC Name Directory Pattern

The agent supports nested directory structures using namespace and PVC name. This is useful for organizing PV directories by namespace:

```yaml
# StorageClass with namespace/pvc-name subdirectory pattern
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: nfs-csi-organized
provisioner: nfs.csi.k8s.io
parameters:
  server: nfs-server.example.com
  share: /data
  # Creates directories like: /data/default/my-pvc, /data/production/app-data
  subDir: ${pvc.metadata.namespace}/${pvc.metadata.name}
reclaimPolicy: Delete
volumeBindingMode: Immediate
mountOptions:
  - nfsvers=4.1
  - hard
  - noatime
  - rsize=1048576
  - wsize=1048576
```

With this pattern:
- PVC `my-pvc` in namespace `default` → `/data/default/my-pvc`
- PVC `app-data` in namespace `production` → `/data/production/app-data`

The agent automatically handles path conversion:
- NFS server path: `/data/default/my-pvc`
- Local mount path: `/export/default/my-pvc` (with `nfsBasePath=/export`)

#### Recommended Mount Options

| Option | Description |
|--------|-------------|
| `nfsvers=4.1` | Use NFS v4.1 protocol (recommended for stability and features) |
| `hard` | Retry NFS requests indefinitely on failure (ensures data safety) |
| `noatime` | Disable access time updates (improves performance) |
| `rsize=1048576` | Read block size 1MB (improves throughput for large files) |
| `wsize=1048576` | Write block size 1MB (improves throughput for large files) |

**Optional options:**

| Option | Description |
|--------|-------------|
| `soft` | Return error after retries (use instead of `hard` for faster failure) |
| `timeo=600` | Timeout in deciseconds (60 seconds) |
| `retrans=2` | Number of retries before returning error (with `soft`) |
| `nolock` | Disable NFS locking (for legacy applications) |

### With nfs-subdir-external-provisioner (Legacy)

```yaml
# PVC using nfs-subdir-external-provisioner StorageClass
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-data
spec:
  accessModes:
    - ReadWriteMany
  storageClassName: nfs-client
  resources:
    requests:
      storage: 10Gi  # Quota will be enforced at 10Gi
```

### With static NFS PVs

Enable `--process-all-nfs` flag to process manually created NFS PVs:

```yaml
# Static NFS PV
apiVersion: v1
kind: PersistentVolume
metadata:
  name: my-nfs-pv
spec:
  capacity:
    storage: 50Gi  # Quota will be enforced at 50Gi
  accessModes:
    - ReadWriteMany
  nfs:
    server: nfs-server.example.com
    path: /data/my-volume
```

### QuotaPolicy (declarative filesystem quota policy)

`QuotaPolicy` (`quota.nfs.io/v1alpha1`) lets you declare filesystem quota bounds as a Kubernetes object instead of relying only on each PVC's own requested capacity. It's an enforcement policy layered on top of the PV/PVC flow above, not a replacement for `ResourceQuota` or `LimitRange` — see [`docs/quotapolicy-design.md`](docs/quotapolicy-design.md) for the full design and precedence rules.

Enable it explicitly (off by default) and pick exactly one node to own status write-back if you run more than one:

```bash
helm install nfs-quota-agent oci://ghcr.io/dasomel/charts/nfs-quota-agent \
  --version 0.7.2 \
  --namespace nfs-quota-agent \
  --create-namespace \
  --set quotaPolicy.enabled=true \
  --set quotaPolicy.singleWriter=true   # only if exactly one NFS server node runs this release
```

```yaml
# Namespace-wide default + hard maximum: every PVC in "team-a" keeps its
# requested capacity but can never exceed 20Gi (enforceMax: true makes
# maxQuota a hard cap, not advisory). defaultQuota (5Gi) is used only when
# the requested capacity is 0 or less, which a bound PV rarely has.
apiVersion: quota.nfs.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: team-a-default
  namespace: team-a
spec:
  selector: {}              # empty selector = every PVC in this namespace
  priority: 100
  defaultQuota: 5Gi
  maxQuota: 20Gi
  enforceMax: true
---
# A single named PVC overriding the namespace-wide policy above (pvcName
# is the most specific selector kind, so this wins over team-a-default for
# this one claim regardless of priority).
apiVersion: quota.nfs.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: team-a-database-override
  namespace: team-a
spec:
  selector:
    pvcName: database-data
  priority: 10
  minQuota: 50Gi
  maxQuota: 200Gi
  enforceMax: true
---
# Label-selector policy: every PVC labeled tier=cache in this namespace.
apiVersion: quota.nfs.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: team-a-cache-tier
  namespace: team-a
spec:
  selector:
    labelSelector:
      matchLabels:
        tier: cache
  priority: 50
  maxQuota: 10Gi
  enforceMax: true
---
# StorageClass is an additional AND selector. It is read only from the bound
# PV's spec; no StorageClass object or extra RBAC is used.
apiVersion: quota.nfs.io/v1alpha1
kind: QuotaPolicy
metadata:
  name: team-a-nfs-csi
  namespace: team-a
spec:
  selector:
    storageClassNames: [nfs-csi]
  maxQuota: 50Gi
  enforceMax: true
```

Check what the controller resolved:

```bash
kubectl get quotapolicy -n team-a
kubectl get quotapolicy team-a-default -n team-a -o yaml   # status.conditions, .status.failingClaims, .status.driftedClaims
```

`status.conditions` reports `Ready`, `Applied`, `Degraded`, `Drifted`, `LimitRangeConflict`, and (for class-restricted policies) `StorageClassBinding` — see `docs/quotapolicy-design.md` §5 for their fixed reason vocabulary.

### Verify quota status

```bash
# Check PV annotation
kubectl get pv <pv-name> -o jsonpath='{.metadata.annotations.nfs\.io/quota-status}'

# Check quota on NFS server (XFS)
xfs_quota -x -c "report -p -h" /data

# Check quota on NFS server (ext4)
repquota -P -s /data
```

### Quota exceeded errors

When a Pod exceeds its storage quota, the following errors occur at the filesystem level:

**XFS:**
```bash
$ dd if=/dev/zero of=/data/testfile bs=1M count=2000
dd: error writing '/data/testfile': No space left on device
```

**ext4:**
```bash
$ dd if=/dev/zero of=/data/testfile bs=1M count=2000
dd: error writing '/data/testfile': Disk quota exceeded
```

**In application logs:**
```
Error: write /data/output.log: disk quota exceeded
```

| Situation | errno | Message |
|-----------|-------|---------|
| Block quota exceeded | `EDQUOT` (122) | Disk quota exceeded |
| No space (XFS) | `ENOSPC` (28) | No space left on device |

**Testing quota enforcement:**
```bash
# From inside the Pod (assuming 10Gi PVC)
kubectl exec -it my-pod -- dd if=/dev/zero of=/data/test bs=1M count=15000
# Error occurs after ~10GB written
```

## Development

### Build and push your own image

```bash
make docker-build docker-push REGISTRY=your-registry.io VERSION=dev
# or multi-arch
make docker-buildx REGISTRY=your-registry.io VERSION=dev

helm install nfs-quota-agent ./charts/nfs-quota-agent \
  --namespace nfs-quota-agent --create-namespace \
  --set image.repository=<your-image-repository> \
  --set image.tag=dev
```

### Build

```bash
# Build binary
make build

# Build for Linux (multiple architectures)
make build-linux

# Run the verification baseline
make verify

# Benchmark the controller pipeline (stubbed quota commands)
make bench

# Run tests
make test

# Run tests with coverage
make test-coverage

# Format code
make fmt

# Run go vet
make vet

# Run linter (requires golangci-lint)
make lint
```

### Local Testing

```bash
# Run locally with kubeconfig
./bin/nfs-quota-agent \
  --kubeconfig=$HOME/.kube/config \
  --nfs-base-path=/mnt/nfs \
  --nfs-server-path=/data \
  --sync-interval=10s
```

## Troubleshooting

For a PV status reason, an alert or an Event, see the [troubleshooting guide](docs/troubleshooting.md).

### Quota not being applied

1. Check filesystem type and quota state:
   ```bash
   # For XFS
   xfs_quota -x -c "state" /data

   # For ext4
   quotaon -p /data
   tune2fs -l /dev/sdb1 | grep -i project
   ```

2. Verify agent logs:
   ```bash
   kubectl logs -n nfs-quota-agent -l app.kubernetes.io/name=nfs-quota-agent
   ```

3. Check PV annotations for errors:
   ```bash
   kubectl get pv -o jsonpath='{range .items[*]}{.metadata.name}: {.metadata.annotations.nfs\.io/quota-status}{"\n"}{end}'
   ```

### PV is `failed` with reason `UnsafePath`

Point the PV at a real directory inside the export: not the export itself, no `..`, and no symbolic link below the export. The base path itself (`config.nfsBasePath` / `--nfs-base-path`) may be a symbolic link: only the components below it are checked. The agent log names the path and what is wrong with it.

### PV is `failed` with reason `PathOverlap`

The PV's directory contains the directory of another bound PV, or its path is not under `config.nfsServerPath` and its last element maps onto another PV's directory. The agent log names the other PV and both paths. Give each volume a directory that is not above another's, or fix `config.nfsServerPath`. When one PV names a directory that another had already reached by that basename mapping, the direct PV does not take it over: on XFS / ext4 the basename PV is `PathOverlap` and keeps its limit, and the direct PV stays `failed` (`EnforcementFailed`) until you delete or re-point the basename PV (on Btrfs the direct PV's limit replaces it). A `hostPath` or `local` PV whose path lies under the server path and exists on this node counts as another volume, even if it is meant for a different node. The PV is applied at the next sync once the overlap is gone; volumes inside a refused one stay applied (the agent applies them once more after the refusal). Another PV counts only while it is Bound and its directory exists on the node; a PV being deleted still counts while it is Bound. A PV created inside a volume's directory therefore makes that volume `PathOverlap`: its limit stays but cannot be resized, and a volume that never had one gets none. What is not detected is listed in [docs/security.md](docs/security.md). A limit set on the refused PV earlier stays until you remove it ([XFS / ext4](#remove-all-the-agents-limits-xfs-and-ext4), [Btrfs](#remove-limits-on-btrfs)).

### Event `UsageAboveLimit` on an `applied` PV

The limit is in force, but the directory already held more than it when the limit was applied, so new writes are expected to fail (on ext4, not for a root writer). Free space in the volume or raise the PVC's capacity. The event and the log line `Quota limit applied below current usage` are written only when a limit is applied or re-applied; the dashboard shows the current usage. See [data already in the directory](docs/integration-contract.md#data-already-in-the-directory).

### Permission denied errors

The agent requires privileged access to run quota commands. Ensure:
- The container has `privileged: true` security context
- The NFS export directory is correctly mounted

### ext4-specific issues

1. Ensure project quota feature is enabled:
   ```bash
   tune2fs -l /dev/sdb1 | grep "Filesystem features"
   # Should include: project
   ```

2. Check that limits are enforced (the mount options can be misleading):
   ```bash
   xfs_quota -x -f -c 'state -p' /data
   ```

3. Verify e2fsprogs version (requires 1.43+):
   ```bash
   tune2fs -V
   ```

## Documentation

See the [documentation index](docs/README.md).

## License

Licensed under the Apache License, Version 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE) for details, and [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md) for third-party Go module licenses (regenerate with `make license`). SBOM generation: `make sbom`.

## Contributing

Contributions are welcome! Please feel free to submit issues and pull requests.

# NFS Quota Agent - Feature Guide

NFS Quota Agent provides a comprehensive web dashboard for monitoring and managing NFS storage quotas in Kubernetes environments. This guide walks through each feature with real-world examples.

## Prerequisites

- Kubernetes cluster with NFS CSI driver
- NFS Quota Agent deployed via Helm chart
- NFS server with XFS, ext4, or Btrfs filesystem (Btrfs uses qgroup quotas, requires target directory to be a subvolume, and quotas enabled via `btrfs quota enable`)
- All features enabled (`--enable-ui`, `--enable-audit`, `--enable-auto-cleanup`, `--enable-history`, `--enable-policy`)

---

## 1. Dashboard & Quotas Tab

![Dashboard Quotas](screenshots/01-dashboard-quotas.png)

The **Quotas** tab is the default view showing a real-time overview of NFS storage.

### Summary Cards

| Card | Description | Example |
|------|-------------|---------|
| **DISK TOTAL** | Total NFS export disk capacity | 974.6 GiB (/export) |
| **DISK USED** | Current disk usage with percentage bar | 31.8 GiB (3.3%) |
| **DISK AVAILABLE** | Remaining free space and filesystem type | 942.8 GiB, XFS/ext4/Btrfs |
| **TOTAL DIRECTORIES** | Number of quota-managed directories | 4 with quotas configured |

### Status Indicators

| Status | Condition | Color |
|--------|-----------|-------|
| **OK** | Usage < 90% of quota | Green |
| **Warning** | Usage >= 90% of quota | Yellow |
| **Exceeded** | Usage >= 100% of quota | Red |

### Directory Quotas Table

Each row shows:
- **Directory**: Name with expandable file browser
- **PV**: PersistentVolume name and binding status (Bound badge)
- **PVC**: PersistentVolumeClaim name and namespace
- **Used / Quota**: Current usage vs configured limit
- **Usage**: Visual progress bar with percentage
- **Status**: Color-coded badge (OK / Warning / Exceeded / No Quota / Orphaned)

Directories are sorted by usage percentage (highest first) by default. Click any column header to change sort order.

### Key Observations

- **db-backup**: 50.0 MiB / 50.0 MiB (100%) — **Exceeded** status, full red bar
- **logs-storage**: 180.0 MiB / 200.0 MiB (90%) — **Warning** status, yellow bar
- **app-data**: 45.0 MiB / 100.0 MiB (45%) — **OK** status, green bar
- **staging**: Orphaned directory with no PV binding — **No Quota** status

---

## 2. Orphans Tab

![Orphans Tab](screenshots/02-orphans.png)

The **Orphans** tab manages directories that exist on the NFS server but have no matching PersistentVolume in the cluster.

A directory is never listed or deleted if it is a PersistentVolume's directory, lies inside one, or contains one, whatever the PV's phase. Directories named `lost+found`, which belong to the filesystem, are skipped too. The agent checks again right before deleting and refuses if it cannot list PVs. Consequences:

- If a PV covers the exported base path or a directory above it, no orphans are reported and the agent logs a warning. A CSI PV that sets `share` but no `subDir` mounts the whole share, so everything under that share is protected. PVs on other NFS servers and `local` or `hostPath` PVs on other nodes count too, because the agent does not compare servers or nodes.
- The agent does not rely on `--nfs-server-path` alone. For a PV path such as `/srv/nfs/team/data`, it also protects `nfs/team/data`, `team/data` and `data` under the base path. An orphan that happens to share such a name is kept.
- A directory being deleted is first renamed to `.nqa-delete-<id>` next to its old place. If the agent is interrupted, it logs what is left at startup, and the next automatic cleanup with dry-run off deletes it.
- If a PV cannot be located with certainty, nothing is reported or deleted. This applies when its path goes through a symlink below the base path or contains `..`, or when a CSI volume of the configured provisioner has no `share`. The agent logs a warning.

The agent only knows the PVs of its own cluster. Before turning dry-run off, make sure that:

- `--nfs-server-path` is the server path that is mounted at the base path. If it is wrong, some layouts cannot be recognized, such as a PV for the whole export or a base path above the exported directory.
- no `local` or `hostPath` PV covers the whole export under a host path that differs from both `--nfs-server-path` and the base path. This can happen in a container, where the base path is a mount of another host directory.
- no PV of another CSI driver uses the export, unless that driver also names its path `share` and `subDir`. The agent cannot read other attributes, except that a volume of the configured provisioner without a `share` stops cleanup.
- no directory is used by another cluster, by a Pod that mounts it without a PV, or through a bind mount or a second export of the same data.

### Configuration Cards

| Card | Description |
|------|-------------|
| **AUTO-CLEANUP** | Whether automatic cleanup is enabled |
| **MODE** | Dry-Run (safe preview) or Live (actual deletion) |
| **GRACE PERIOD** | Time to wait before allowing deletion |
| **ORPHANED** | Count of detected orphan directories |

### Orphaned Directories Table

| Column | Description |
|--------|-------------|
| Checkbox | Select for bulk deletion (Live mode only) |
| Directory | Expandable directory name |
| Path | Full filesystem path |
| Size | Directory size |
| First Seen | When the orphan was first detected |
| Age | Time since detection |
| Status | "Can Delete" (past grace period) or "In Grace Period" |

### Cleanup Workflow

1. Agent detects directories without matching PVs
2. Directories enter grace period (configurable, default: 24h)
3. After grace period, status changes to "Can Delete"
4. In **Live mode**: select and delete via UI, or use **Clean Up**; both list the paths first and delete only those, in one request (see [the API](web-ui.md#post-apiorphansdelete-listed), which older agents do not have)
5. In **Dry-Run mode**: preview only, no deletion

---

## 3. Trends Tab

![Trends Tab](screenshots/03-trends.png)

The **Trends** tab tracks storage usage over time for capacity planning. A change measured over less than its column's window is labelled with the span it covers (or shown as a dash without a baseline), with a notice above the table; a measured zero change reads "0 B". A custom chart range that starts before the oldest sample says from when data is available.

### Summary Cards

| Card | Description | Example |
|------|-------------|---------|
| **HISTORY ENTRIES** | Total snapshots recorded | 100 |
| **TRACKED PATHS** | Number of monitored directories | 6 |
| **RETENTION** | How long history is kept | 720h (30 days) |

### Retention and Resolution

A snapshot is taken every `--history-interval` (default 5m). Older samples are thinned to the last one of each period:

| Sample age | Kept |
|------------|------|
| up to 25 hours | every snapshot |
| up to 8 days | one an hour |
| up to 30 days | one every 6 hours |
| older | with the default `--history-retention` (720h) or shorter, only the one sample each directory's longest comparison is measured from. A longer retention keeps one every 6 hours up to 31 days and one a day beyond |

So at these periods the 7-day change is measured from a sample up to 1 hour older than 7 days, and the 30-day change from one up to 6 hours older than 30 days. A removed directory's samples are dropped within 4 days after the retention.

The store holds at most 400,000 samples. At the defaults about 700 directories fit at the periods above. With more, the periods double, up to 8 times, so the 30-day baseline can be up to 4 days older than 30 days. **A 30-day baseline is guaranteed for 5,000 directories** that have existed that long (5m interval, 720h retention). Above that the store cannot hold them all: the samples in between are dropped first, oldest first, then the 30-day baselines, and the newest samples last. The 30-day change is then, sooner or later, measured over less than 30 days and reported as incomplete. One `/api/trends` response carries at most about 50,000 samples across all directories.

When there is less history than a window asks for, the change is measured from the oldest sample: `changeWindows` in `/api/trends` gives the time really covered (`spanSeconds`) and `complete: false`, and `/api/history` gives the same in `coverage`.

The history file of v0.6.0 and v0.7.0 is read one sample at a time and rewritten in the new layout on the first snapshot, so the first start after an upgrade fits in the chart's default `128Mi` limit (measured with 100,000 entries). Those two releases keep up to 100,000 samples and can be OOM-killed at that limit: while running one with history enabled, set `resources.limits.memory` to at least `512Mi`. v0.7.0 cannot read the new layout, so a downgrade starts with an empty history. A file whose content cannot be understood is renamed to `<history path>.unreadable.<UTC time>`; the newest 3 such copies are kept. If the file cannot be opened or read (a permission or disk error), it is left as it is, nothing is recorded, and the agent tries again every interval.

### Usage Trends Table

| Column | Description |
|--------|-------------|
| Directory | Directory name |
| Current | Current usage |
| Quota | Configured limit |
| 24H Change | Usage change in last 24 hours |
| 7D Change | Usage change in last 7 days |
| 30D Change | Usage change in last 30 days |
| Trend | Direction arrow: ↑ (increasing), → (stable), ↓ (decreasing) |

### Trend Analysis

- **logs-storage**: +180 MiB across all periods with ↑ trend — growing rapidly
- **db-backup**: +50 MiB with ↑ trend — consistent growth
- **app-data**: +45 MiB with ↑ trend — moderate growth
- **old-app-data / temp-upload**: No quota, → stable trend
- **staging**: Empty orphan directory, → stable

---

## 4. Policies Tab

![Policies Tab](screenshots/04-policies.png)

The **Policies** tab displays namespace-level storage policies and violations. This is an
**advisory, informational-only view** — it does not affect actual quota enforcement, which is
sized from the PV's own requested capacity (or, if enabled, the `QuotaPolicy` custom resource;
see [`quotapolicy-design.md`](quotapolicy-design.md)). A namespace shown here as "violating" its
policy still gets the quota its PV requested.

### Namespace Policies

Policies are derived from two sources (priority order):
1. **LimitRange** — Kubernetes LimitRange for PersistentVolumeClaim
2. **Annotation** — Namespace annotations (`nfs.io/default-quota`, `nfs.io/max-quota`)

| Column | Description |
|--------|-------------|
| Namespace | Kubernetes namespace |
| Source | Policy source (LimitRange badge) |
| Min | Minimum allowed PVC size |
| Default | Default size from the LimitRange (`default`, else `defaultRequest`) or the `nfs.io/default-quota` annotation. Display only: the agent never applies it to a volume |
| Max | Maximum allowed PVC size |
| ResourceQuota | Namespace storage quota usage (e.g., 300Mi / 1Gi = 29%) |

### Example Policies

- **default** namespace: LimitRange 50Mi-500Mi, default 100Mi, ResourceQuota 300Mi/1Gi (29% used)
- **test-ns** namespace: LimitRange 10Mi-200Mi, default 50Mi, no ResourceQuota

### Policy Violations

When a PVC request exceeds the namespace's max quota or falls below the minimum, violations are displayed in the lower table with:
- Namespace, PVC name, PV name
- Requested size vs Max allowed
- Violation type (exceeds_max / below_min)

### Setting Up Policies

```yaml
# LimitRange for PVC storage limits
apiVersion: v1
kind: LimitRange
metadata:
  name: storage-limits
  namespace: default
spec:
  limits:
  - type: PersistentVolumeClaim
    max:
      storage: 500Mi
    min:
      storage: 50Mi
    default:
      storage: 100Mi
---
# ResourceQuota for total namespace storage
apiVersion: v1
kind: ResourceQuota
metadata:
  name: storage-quota
  namespace: default
spec:
  hard:
    requests.storage: 1Gi
    persistentvolumeclaims: "10"
```

---

## 5. Audit Logs Tab

![Audit Logs Tab](screenshots/05-audit-logs.png)

The **Audit Logs** tab shows the audit log of quota operations (`--enable-audit`).

### Filters

| Filter | Options |
|--------|---------|
| **Action** | All Actions, CREATE, UPDATE, DELETE, CLEANUP |
| **Limit** | 50, 100, 500, 1000 entries |
| **Fails only** | Show only failed operations |

### Log Entry Columns

| Column | Description |
|--------|-------------|
| Timestamp | Operation time |
| Action | CREATE / UPDATE / DELETE / CLEANUP |
| PV Name | Associated PersistentVolume |
| Namespace | Kubernetes namespace |
| Path | Directory path on NFS |
| Quota | Applied quota size |
| Status | Success (green checkmark) or Fail (red X with error) |

### Audit Trail Benefits

- Track quota CREATE/UPDATE/DELETE and orphan CLEANUP events
- Identify failed operations and troubleshoot issues
- Compliance and change management documentation
- Filter by action type to focus on specific operations

### What Is Recorded

| Action | When | Notes |
|--------|------|-------|
| CREATE / UPDATE | The agent applies a limit, successfully or not | |
| UPDATE `mapping_restored` | The limit in force is applied again to write back a lost mapping line (XFS / ext4) | Old and new quota are the same |
| DELETE `pv_deleted` | A PV the agent had applied a limit for is deleted | PV name, path, project. It records that the PV went away, not that a limit was removed: the limit and project mapping stay on the host |
| DELETE `path_taken_over` | A deleted volume's mapping is removed because another PV uses its path or project | `replaced_by_pv` names that PV; the old PV's name is not known here |
| DELETE `orphan_removed` | The project mapping of an orphan directory is removed | No PV name |
| DELETE `cleanup_command` | The `cleanup` command, run with `--audit-log`, lifts a project's limit and removes its mapping. The command reads the limit back before removing the lines and refuses a PV list that shows nothing of this export (`--allow-empty-pv-list` overrides) or contradicts `--path`/`--nfs-server-path`. | No PV name; a failure is recorded as failed with its error |
| DELETE `cleanup_leftover` | The same command removes a leftover name line (no `/etc/projects` line) after reading back no limit for its ID. No limit is set | No PV name and no path; a failure is recorded as failed with its error |
| CLEANUP | An orphan directory, or what an interrupted clean-up left behind, is deleted | A failed or refused orphan removal is recorded as failed with its error. For leftovers only real deletion attempts are recorded, the same failure of the same directory once until it changes (or the agent restarts). Only directories named `.nqa-delete-<32 hex digits>`, as the agent names them, are leftovers |

The reason is in the `reason` field of the log file and the API, and the `audit` command prints it after the entry; the table in the tab does not show it. Other entries are `ALLOCATE`, `VERIFY_FAILED`, `binding_rejected` and `decision_updated`, all about applying a limit.

Not recorded: a PV deleted while the agent was not running, or before the agent had applied its limit; a standby instance's refusals; and removals by the `cleanup` command run without `--audit-log`. A failing audit write is logged and does not stop the operation.

---

## Keyboard Shortcuts

| Key | Action |
|-----|--------|
| `R` | Refresh data |
| `1`-`5` | Switch tabs |
| `/` | Focus search |

---

## Dark Mode

Click the moon icon (top right) to toggle dark mode. Theme preference is saved to localStorage.

---

## API Reference

All dashboard data is available via REST API. If a token is configured ([Web UI authentication](web-ui.md#authentication)), add `-H "Authorization: Bearer $TOKEN"` to each command:

```bash
# Status summary
curl http://localhost:8080/api/status

# Quota list with PV/PVC info
curl http://localhost:8080/api/quotas

# Audit logs (with filters)
curl "http://localhost:8080/api/audit?limit=100&action=CREATE"

# Orphan directories
curl http://localhost:8080/api/orphans

# Usage trends
curl http://localhost:8080/api/trends

# Namespace policies
curl http://localhost:8080/api/policies

# Policy violations
curl http://localhost:8080/api/violations

# Directory file browser
curl "http://localhost:8080/api/files?path=/export/default/app-data"
```

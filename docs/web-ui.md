# Web UI Guide

NFS Quota Agent provides a web-based dashboard for monitoring and managing NFS quotas.

## Enabling Web UI

```bash
# CLI
nfs-quota-agent run --enable-ui --ui-addr=:8080

# Helm
helm install nfs-quota-agent ./charts/nfs-quota-agent \
  --set webUI.enabled=true \
  --set webUI.addr=":8080"
```

For the CLI, open `http://<host>:8080`. The chart does not use `hostNetwork` or a `hostPort`; it exposes the UI through a `ClusterIP` Service (port `service.uiPort`, default 8080), so forward it and open `http://localhost:8080`:

```bash
kubectl -n <namespace> port-forward svc/nfs-quota-agent 8080:8080
```

## Authentication

By default the dashboard API (`/api/*`) is unauthenticated, and the agent logs a warning at startup. Set a bearer token to require `Authorization: Bearer <token>` on every `/api/` request. The page itself (`/`) stays public.

The token is read from the `NFS_QUOTA_UI_AUTH_TOKEN` environment variable (surrounding whitespace is trimmed); there is no flag. It applies to `run --enable-ui` and `ui`. Use printable ASCII.

With Helm, create the Secret in the release namespace and reference it:

```bash
openssl rand -hex 32 | tr -d '\n' > token
kubectl -n <namespace> create secret generic nfs-quota-agent-ui --from-file=token=token
rm token

helm upgrade --install nfs-quota-agent ./charts/nfs-quota-agent -n <namespace> \
  --set webUI.enabled=true \
  --set webUI.auth.existingSecret=nfs-quota-agent-ui
```

`webUI.auth.secretKey` (default `token`) names the key in the Secret. If the Secret or key is missing, the agent container does not start. If the variable is set but empty or only whitespace, the process exits with an error instead of running without authentication; with `run --enable-ui` that stops the whole agent, quota enforcement included. Leave the variable unset to run without authentication. The token is read at startup, so restart the DaemonSet after changing it.

When the API answers `401`, the page hides its content and shows a token form. After you sign in it repeats the pending reads; an action such as a delete or cleanup is not repeated, so run it again yourself. It keeps the token in `sessionStorage` for that tab only. The dashboard serves plain HTTP, so put TLS in front of it if the network is not trusted.

With or without a token, the server answers `403` to a browser request other than `GET`, `HEAD` or `OPTIONS` that comes from another origin. Requests without `Origin` and `Sec-Fetch-Site` headers, such as `curl`, are not affected. A reverse proxy in front of the UI should preserve the `Host` header. The page also forbids being framed.

---

## Dashboard Overview

![Dashboard Overview](screenshots/01-dashboard-quotas.png)

The first screen of the Quotas tab answers which volumes are in trouble, why, and what to do:

1. A one-line disk summary: total, used, remaining, and the number of directories with a quota.
2. State chips with counts: **Failed**, **Exceeded** (100% or more), **Warning** (90% or more), **OK** and **No quota**. Click a chip to filter the table; click it again to clear. When apply status is unavailable, **Failed** shows a dash instead of `0`. If nothing matches the filter or search, the table says so and offers to clear it. On narrow screens the chips and the list come before the disk summary.
3. **Needs attention**: failed, then exceeded, then warning volumes, with PVC (or directory), used and limit, the reason in one sentence, the next step, and a button that copies the PV name. The header gives the total per state; the list shows as many whole rows as fit on the first screen (one row on a screen too small for any), recalculated when the window is resized, and **Show all N** / **Show fewer** shows the rest. Among failed volumes, those whose reason means no limit is in force (`LimitsNotEnforced`, `FilesystemUnavailable`; `limitInForce` in `/api/quota-reasons`) come first, then by usage.

A failed volume is one whose PV has `nfs.io/quota-status: failed`; every failed volume is listed and counted, also when its directory is gone or was matched by name only. When several PVs map to one directory, the directory row belongs to the direct path match that sorts first by name, and every other failed PV gets its own row marked as sharing the directory, without usage figures. A PV whose path leads outside the export is listed without a path. Apply status is at most 3 seconds older than the cluster's. The reasons are those of the [integration contract](integration-contract.md#reasons-for-failed), and an unknown reason reads as `EnforcementFailed`. The standalone `ui` command has no Kubernetes client, so it says that apply status is unavailable instead of reporting that nothing is wrong.

The disk donut, **Usage by Namespace** (PVCs only) and the top-directory chart are under **Charts** below the table, collapsed until you open it.

### Common UI Features
- **Language Toggle**: Switch between English (`🇺🇸 EN`) and Korean (`🇰🇷 KO`) using the button in the header. The setting is saved in `localStorage`.
- **Auto-Refresh**: Configure automatic dashboard updates using the play/pause button and the interval select box (5s, 10s, 30s, or 60s). Each round loads the status, the volume list and the open tab (every tab, Quota Policies included). It pauses while the page is hidden and, unless auto-refresh is off, loads at once when the page is shown again. **Last updated** in the header is the time of the open tab's oldest data.
- **What a refresh keeps**: expanded rows, scroll positions inside file lists, keyboard focus, typed text, selections, search, filter and sort. A table whose content did not change is not rebuilt. An open file list is loaded again with each refresh; a row hidden by the search or filter stays expanded and is loaded again when it is shown. Rows with equal usage keep the same order.
- **Long lists**: the Quotas, Orphans, Trends, Policies, Violations and Quota Policies tables, the expanded **Needs attention** list, the **Usage by Namespace** bars (still largest first, equal ones by name) and each open file list are shown a page at a time once they hold more than 25 rows. Pages are cut after search, state filter and sort, so search finds rows on every page. Above and below each list are the range shown and how many the filter hides, first / previous / next / last buttons, and **Rows per page** (25, 50, 100 or 200; 50 by default; one setting for all lists, saved in `localStorage`); a file list has one pager, which stays at the top of the list while it scrolls. A list with a single page shows no buttons, and one with no row no pager. Changing the page or the size scrolls to the start of the list; a new size shows the page that holds the first row that was in view (in a file list, that file stays in view). Nothing scrolls smoothly. The keyboard stays on the control used in the upper pager; after using the lower pager it moves to the same control of the upper one, so the next `Tab` goes into the list. If that control is now disabled, its neighbour takes the focus. A new search, filter or sort returns to page 1. A refresh keeps the page, expanded rows and focus; when the data no longer reaches that page, the last page is shown and the page says so. A row that moves to another page stays expanded, with its file list where you had scrolled it, and is open when you get there; if it held the keyboard, focus goes to the list's upper pager and the page says that the row moved. The page number is not part of the URL, so a reload starts at page 1. Page changes are announced; a routine refresh is not.
- **Not paged**: the claim lists of an expanded Quota Policy, which the QuotaPolicy CRD limits to 20 failing and 20 drifted claims.
- **What still reads the whole list**: the state counts, disk and namespace summaries, **Needs attention** counts, charts and CSV export. The list is still fetched, sorted and filtered in full on every refresh, so paging shortens the page, not the server's work; [compression](#api-endpoints) shortens the download.
- **Load errors**: each source (disk status, volume list, each tab's data, configuration, failure explanations, file list) reports its own failure where it is shown: what failed, the HTTP status or `no answer`, and the time of the data still on screen, with **Retry**. Only that source's next success clears it. Data that was never loaded reads as a dash or **Not loaded**, never as `0` or as an empty list. An answer older than one already shown is ignored. Each source and each open file list has at most one load out at a time (the orphan delete preview asks for the orphan list separately): a refresh or a tab switch does not start another, while **Retry** or a changed audit filter or custom range abandons it and asks again. After 5 seconds a load says it is still loading, in a line of fixed height under **Last updated** so that the page does not move; after 35 seconds (the server cannot answer later than 30) it is abandoned and reported as `no answer in 35 s`. While a changed audit filter or custom range is loading, the rows or chart on screen are outlined with a dashed line and named as the previous ones; if it fails, the notice says so. A list the server cannot produce within its 30-second write timeout cannot be shown here, and **Retry** will not help. The volume list and disk usage of such an export can be read on a host or pod that mounts it with `nfs-quota-agent status --all` or `top`, which have no such timeout; neither lists orphans or the files inside a directory.
- **Links**: the open tab is kept in the URL fragment (`#orphans`, `#trends`, `#policies`, `#quotapolicies`, `#audit`), so a reload or a shared link opens it. An unknown or disabled tab opens Quotas. Sort and filter are not kept across a reload.

### The `status` command

When the limits cannot be read, `status`, `top` and `report` print a warning with the reason, show `unknown` for the limit and percentage and for the summary counts, and exit `0`; used sizes are then apparent file sizes.

`nfs-quota-agent status --path=/export` shows apply status when it can list PersistentVolumes: with in-cluster credentials, or with `--kubeconfig`. Failed volumes read `FAILED <reason>` in the `STATUS` column and are listed first; an `ENFORCED` column appears only when an enforced limit differs from the quota shown. To stay within 100 columns, long directory names are cut shorter than usual. Set `--nfs-server-path` (default `/data`) as for the agent; if a PV path is not under it, the volume is matched by the last path element only and one warning is printed on stderr. If there is a cluster but the PVs cannot be listed (no permission, unreachable, or no answer within 5 seconds), a warning on stderr says that apply status is not shown and the exit code is unchanged. Without a cluster the output is the same as before, with no warning. With `--format=json` the same facts are one JSON document, and the warnings are also in its `warnings` array ([fields](../README.md#scripting-json-output-and-exit-codes)).

---

## Tabs

### Quotas Tab

Main quota monitoring view showing all directories with quotas.

**Features:**
- **Which directories are rows** (also in `status`, `top`, `report`, metrics and history): a directory up to two levels below the export with a project in the quota report, with or without a limit (on Btrfs, a subvolume with a limit), is one row and what is inside it is not looked at, unless a project or subvolume, with or without a limit, is named anywhere below it. While limits cannot be read, XFS and ext4 also take these paths from the projects file. Any other directory directly under the export, including one that holds a named path at any depth, is one row or, if it has subdirectories, one row per subdirectory (hidden names skipped); in the second case it has a row of its own only if it has a limit. A path with a limit is always a row. So what is inside a directory that has a project of its own (with or without a limit) and nothing named below it gets no row, including a PV directory still waiting for its quota or an orphan. A row the report gives no size for, and every row while the report cannot be read, is still sized by walking its files. Orphan scans work separately and are not affected.
- **Limits that could not be read**: if the quota report fails, the projects or projid file cannot be read, the filesystem is not detected, the report is empty because project quotas are not enforced, or the limits are recorded for another path, volumes read **Limit unknown** (not **No quota**), the quota column says the limit could not be read, and used sizes are labelled as apparent size. The **Exceeded**, **Warning**, **OK** and **No quota** chips show a dash, a **Limit unknown** chip filters those rows, **Needs attention** says volumes near or over a limit could not be checked, and a notice with the reason stays until limits are read again. The CSV says `unknown`. A failed volume stays **Failed**, in the CSV too. If only the projid file is unreadable, limits the report lists by project ID are still shown. `/api/status` carries `quotaReportAvailable` (and, when false, `quotaReportCause`: `report_failed`, `report_denied`, `mapping_unreadable`, `filesystem_unknown`, `not_enforced` or `path_mismatch`, and `quotaReportError`), with `null` for `totalQuota`, `okCount`, `warningCount`, `exceededCount` and `quotaDirectories`; `/api/quotas` rows carry `status: "unknown"`, `limitKnown: false` and `null` for `quota` and `usedPct`. See [troubleshooting](troubleshooting.md#limits-could-not-be-read).
- **PV information that could not be read**: if the PVs cannot be listed (RBAC, API server, 5-second timeout), `/api/quotas` still answers with every directory; each row carries `"pvKnown": false`, `"pvStatus": "unknown"` and `null` PV, claim, namespace and apply-status fields, and `/api/status` carries `"pvKnown": false` with `failedCount` and `quotaStatusCounts` `null`. Failed volumes without a directory are not in that answer. An answer with no row says it in the header `X-NFS-Quota-PV-Known: false`, which is sent only then and on the failed answers with rows. The dashboard keeps applying each answer, so directories, usage, limits, the usage states and their counts stay current, and a removed directory leaves the table. PV, claim, namespace and apply status (with its reason and last applied limit) are filled in by directory path from the last answer that had them and marked **as of** that time, in the rows, the **Failed** count, **Needs attention**, the namespace summary and a `PV Data` column the CSV gains for the duration. A directory the page has no earlier PV data for reads **PV unknown**, never **No PV**. Failed volumes without a directory have no row in such an answer, so the dashboard keeps the ones it last had, and likewise a failed volume whose directory is removed during the outage, marked the same way, until the PVs can be listed again; a page first loaded during the outage cannot show them. A kept row says what was known then, so a limit that could not be read at that time still reads unknown. If a directory appears at the path of a kept volume, the two are shown as one row. A time on another day than today is shown with its date. For an empty answer without the header, when this page has never received the header, the dashboard asks `/api/status` for `pvKnown`. ([checks](troubleshooting.md#pv-information-could-not-be-read))
- **Sortable columns**: Click any header to sort. The default is by severity (failed, exceeded, warning, OK, no quota), then failed volumes with no limit in force, then usage. Sort, search and the state filter are kept during refresh. Every column of the other tables (Orphans apart from its selection box, Trends, Policies, Violations, Quota Policies and Audit) sorts the same way: sizes, quantities, times and ages by value, rows without a value together, and Quota Policies' **Conditions** by its worst badge (ascending: Degraded or Not Ready, then Not Applied, Drifted or a LimitRange conflict, then Drifted Unknown, healthy, Not Reconciled).
- **Search**: Filter by directory name, path, PV name, PVC, namespace or failure reason.
- **Expandable rows**: Click a row to view directory contents via the integrated File Browser.
- **Usage bar**: Visual representation of quota usage.
- **CSV Export**: Click the **📥 Export CSV** button to download a client-side generated CSV report of current quotas. It holds every volume, whatever the page, search or state filter shows.
- **Status badges**: one per volume: Failed, Exceeded, Warning, OK or No quota. A failed volume shows its reason; hover for the explanation and next step.
- **Copy**: long names are truncated; hover for the full name or use the copy button.
- **Disk Usage Donut**: Displays used vs remaining storage ring with state-colored progress arc. Center shows used percentage, and hover tooltip shows bytes and human units.
- **Directory Usage Horizontal Bar**: Shows top 8 directories by used capacity (folding rest into "Other"). Clicking a bar filters the directory search.

**Columns:**
| Column | Description |
|--------|-------------|
| Status | Failed / Exceeded / Warning / OK / No quota (first column) |
| Directory | Directory name (click to expand file list) |
| PV | PersistentVolume name and binding status |
| PVC | PersistentVolumeClaim name and namespace |
| Used | Current storage usage |
| Quota | Configured quota limit |
| Remaining | Remaining storage space (Quota - Used) |
| Usage | Percentage bar with numeric value |

#### File Browser

Click any row to expand and view directory contents:
- 📁 Directories shown first
- 📄 Files with size information
- Sorted alphabetically

---

### Audit Tab

![Audit Tab](screenshots/05-audit-logs.png)

View quota operation history (requires `--enable-audit`).

**Features:**
- **CSV Export**: Click the **📥 Export CSV** button to export a CSV of the entries shown, newest first whatever the column sort.
- **Sorting**: click any header. The default is newest first. The sort orders the loaded entries only (see **Bound**), and entries that compare equal stay newest first. **Quota** puts entries without a size together; **Status** puts failures first when ascending, ordered by error text. The sort is kept across refresh, filter changes, language and tab switches, not across a reload.
- **Bound**: the list is not paged. It holds the latest entries up to the chosen limit (50, 100, 200, 500 or 1000); the count beside the title says whether the limit was reached, in which case older entries may exist. Only the current log file is read: entries from before a rotation (at 100 MB) are in the rotated files. When lines of the file cannot be parsed, the count says how many could not be read; that number covers the whole current file, whatever the filter, and can include a last line that was still being written. The API serves at most 1000.
- **Filters**: Filter entries by action (CREATE, UPDATE, DELETE, CLEANUP) and toggle to show failures only.

**Columns:**
| Column | Description |
|--------|-------------|
| Timestamp | Operation time |
| Action | CREATE / UPDATE / DELETE / CLEANUP |
| PV Name | Associated PersistentVolume |
| Namespace | Kubernetes namespace |
| Path | Directory path |
| Quota | Applied quota size |
| Status | Success (✓) or Fail (✗) with error |

---

### Orphans Tab

![Orphans Tab](screenshots/02-orphans.png)

Manage orphaned directories (requires `--enable-auto-cleanup`).

**Info Cards:**
- Cleanup status (Enabled/Disabled)
- Mode (Dry-Run/Live)
- Grace Period
- Orphan Count

**Features:**
- **Scan Now**: Trigger an immediate orphan directory scan.
- **Clean Up**: Opens an inline confirmation panel that lists every orphan past its grace period (path, size, age) and, once confirmed, deletes exactly those paths in one request. A directory that becomes eligible while the panel is open is not deleted.
- **Checkbox selection**: Select individual orphans for target removal. Orphans still in their grace period show a disabled checkbox and cannot be selected. The selection survives refreshes and page changes; a selected directory that is no longer listed or deletable is removed from it, with a notice. The header checkbox selects or clears the deletable directories on the current page only. On a list of more than 25, the page says how many are selected and how many of them are on other pages. While a confirmation panel is open the checkboxes are disabled on every page, a notice says why, and the count on **Delete Selected** does not change; **Cancel**, or the end of the deletion, enables them again.
- **Delete Selected**: Delete the selected orphans (Live mode only), from every page, after a confirmation panel that lists each of them. The buttons are available again as soon as the answer is shown: deleted directories leave the table at once, and rows whose outcome is unknown cannot be selected until the list has been loaded again. While the list cannot be refreshed (for example the PVs cannot be listed), it stays on screen marked not current, and selection, **Delete Selected**, **Clean Up** and an open confirmation are disabled, with the reason shown. A request the server refuses because its scan failed (`scan_failed`) is reported as nothing deleted.
- **Btrfs notice**: When running on a Btrfs filesystem, project/projid-based orphan cleanup is disabled since Btrfs enforces quotas via qgroups.

**Columns:**
| Column | Description |
|--------|-------------|
| ☐ | Selection checkbox (Live mode only; disabled while In Grace Period) |
| Name | Directory name |
| Path | Full path |
| Size | Directory size |
| First Seen | When orphan was detected |
| Age | Time since first detection |
| Status | Can Delete / In Grace Period |

#### Orphan Deletion

In **Live mode** (cleanup.dryRun=false):
1. Select orphans using checkboxes.
2. Click the **Delete Selected** button.
3. Check the listed paths in the confirmation panel and confirm. **Cancel** (focused when the panel opens) or `Escape` closes it without deleting.
4. The listed orphans are removed in one request. While it runs, the delete buttons are disabled. An orphan still in its grace period is never deleted. Anything other than "all deleted" is shown as a warning (or as an error when the server refused or failed every path) and names each such path with the reason. When the whole request is refused, the page says only that this agent deleted nothing for it and that an earlier attempt may already have deleted directories, so it reloads the list and names the selected directories that are gone; after a failed removal the page says that the directory may be partly removed; a path no longer listed as an orphan is reported as possibly already deleted. A directory whose name is not valid UTF-8, or contains the replacement character U+FFFD, cannot be selected or cleaned up from the dashboard (remove it on the host). Dismissing the loading message, or `Escape`, cancels the preview; the progress of a deletion cannot be dismissed. If the answer is lost (network error, timeout, proxy error page), the outcome is reported as unknown and the list is reloaded: the server may have deleted some or all of the paths. A `429` with `too_many_requests` or `run_in_progress` is reported the same way, because a deletion may be in progress. If the list cannot be loaded, the error is shown and the old rows and the selection are kept.

---

### Trends Tab

![Trends Tab](screenshots/03-trends.png)

View usage history and trends (requires `--enable-history`).

**SVG Line Chart:**
A dynamic SVG chart renders the usage history trends of the top 4 directory paths and "Other" merged series over time. It features a categorical palette, direct end-labels, and a crosshair hover tooltip showing details for all series at the hovered timestamp.

**Info Cards:**
- History entries count
- Tracked paths count
- Retention period

**Columns:**
| Column | Description |
|--------|-------------|
| Directory | Directory name |
| Current | Current usage |
| Quota | Quota limit |
| 24h Change | Usage change in last 24 hours |
| 7d Change | Usage change in last 7 days |
| 30d Change | Usage change in last 30 days |
| Trend | ↑ (increasing) / ↓ (decreasing) / → (stable) |

When history is shorter than a change column's window, the cell shows the span actually compared (for example "over 2d 3h"), or a dash when there is nothing to compare with, and a notice above the table says that some directories have less history than a change window. A change measured as zero reads "0 B"; a dash in a change column means no data. A custom chart range that starts before the oldest sample says from when data is available.

---

### Policies Tab

![Policies Tab](screenshots/04-policies.png)

View namespace quota policies (requires `--enable-policy`). **Advisory only** — this view is
informational and does not affect actual quota sizing; see
[`feature-guide.md`](feature-guide.md#4-policies-tab).

**Displays:**
- Namespace-level quota policies
- LimitRange configurations (displays object names underneath the LimitRange label)
- ResourceQuota usage (displays ResourceQuota object name and detailed limits)
- Policy violations (Exceeds Max / Below Min badges)

---

## API Endpoints

The Web UI uses the following REST APIs:

A `GET` with `Accept-Encoding: gzip` gets the dashboard page and any API answer of 1 KiB or more gzipped (`Content-Encoding: gzip`); without the header the body is sent as is, and `Vary: Accept-Encoding` is set either way. `*` alone gets the plain answer. `HEAD` and `POST` are never compressed. If a proxy in front of the dashboard signs requests in with a cookie, have it remove `Accept-Encoding`, because compressed answers then become measurable from other sites' requests.

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/api/status` | GET | Disk and quota summary |
| `/api/quotas` | GET | List all quotas, with each PV's apply status, failure reason and enforced limit |
| `/api/quota-reasons` | GET | Explanation and next step per failure reason (English and Korean) |
| `/api/config` | GET | Feature flags |
| `/api/audit` | GET | Audit log entries |
| `/api/orphans` | GET | Orphan directories |
| `/api/orphans/scan` | POST | Scan for orphaned directories |
| `/api/orphans/cleanup`| POST | Perform orphaned cleanup |
| `/api/orphans/delete` | POST | Delete orphan |
| `/api/orphans/delete-listed` | POST | Delete only the listed orphans |
| `/api/files` | GET | Directory contents |
| `/api/history` | GET | Usage history for a path (`path` required) |
| `/api/history/stats` | GET | History store statistics |
| `/api/trends` | GET | Usage trends |
| `/api/policies` | GET | Namespace policies |
| `/api/violations` | GET | Policy violations |

### `POST /api/orphans/cleanup`

Removes **every** orphan past its grace period. The body is JSON with `dryRun` (or `dry_run`), which defaults to `true`; the reply holds the counts `scanned`, `orphaned`, `eligible`, `skipped` and `cleaned`. A request without a body gets `400`, and a body larger than 64 KiB gets `413`. Unknown fields are ignored: a `paths` field here does not limit what is removed. To delete only named directories, use the route below.

### `POST /api/orphans/delete-listed`

Removes only the listed paths. The dashboard uses it for both **Delete Selected** and **Clean Up**.

```json
{"dryRun": false, "requestId": "9f2c1b7a4d8e4f0a9c3b5d6e7f801234", "paths": ["/export/team-a/old-claim"]}
```

- `requestId` (required): 16 to 64 characters of `A-Z`, `a-z`, `0-9`, `_` or `-`, new for each deletion.
- `paths` (required): an array of at most 10000 strings of at most 4096 bytes each. An empty array removes nothing.
- `dryRun`: defaults to `true`.

The server scans once and removes a listed path only if that scan reports it as an orphan past its grace period. `results` has one entry per distinct requested path, in the order first listed; a repeated path is handled and reported once:

```json
{"scanned": 12, "orphaned": 2, "eligible": 1, "skipped": 1, "cleaned": 1,
 "results": [{"path": "/export/team-a/old-claim", "code": "deleted"}]}
```

| `code` | Meaning |
|--------|---------|
| `deleted` | Removed |
| `would_delete` | Would be removed (`dryRun` true) |
| `not_found` | Not in the server's orphan scan; it may already have been deleted |
| `grace_period` | Still within the grace period |
| `failed` | Removal failed; `error` holds the reason. The directory may be partly removed |

**Repeats.** A request with a `requestId` seen before gets the first request's answer and deletes nothing more; if the first is still running, the repeat waits for it. Browsers may re-send a POST by themselves when a connection drops, which this covers. A repeat whose `paths`, their order or `dryRun` differ from the first gets `422` with `"code": "request_id_reused"` and deletes nothing. At most 4 repeats wait on a running request; a further one gets `429` with `"code": "run_in_progress"` (the run may still be deleting). At most 2 request bodies are read at once; a further one waits up to 5 seconds, then gets `429` with `"code": "too_many_requests"`. The record is in memory: it holds the last 32 runs, those in progress included, and at most 16 MiB of answers for up to 5 minutes, and is not shared between replicas or kept across restarts. While 32 runs are in progress a new `requestId` gets `429` with `"code": "too_many_runs"` and nothing is removed. An answer above 16 MiB is sent in full once; a repeat gets `200` with `"code": "result_too_large"`, `cleaned` and `notDeleted` instead of `results`, and deletes nothing.

**Errors.** A missing or malformed `requestId` or `paths`, malformed JSON, and a body that is not valid UTF-8, get `400`, as does a path containing the replacement character U+FFFD (also on `/api/orphans/delete`), which cannot identify a directory unambiguously; a path longer than 4096 bytes gets `400`; more than 10000 paths (the message says how many were sent and the limit), or a body larger than 4 MiB, gets `413`. If the scan fails (for example the PVs cannot be listed), the reply is `500` with `"code": "scan_failed"` and nothing is removed. The checks for cleanup being enabled, dry-run mode, HA standby, authentication and cross-origin requests are those of `/api/orphans/cleanup`.

**Limits.** Grace periods are judged by the one scan at the start of the run. A directory that is removed and created again while a long run is in progress can be deleted without a new grace period.

**Older agents.** An agent without this route answers it with the dashboard page (`200`, `text/html`) and deletes nothing. The dashboard reports that listed deletion is not supported and that an earlier attempt may already have deleted directories; reload the page or upgrade the agent.

`GET /api/orphans`, `POST /api/orphans/scan` and `POST /api/orphans/delete` answer `500` with `{"error": ...}` when the scan fails, instead of an empty list or `orphan not found`.

`GET /api/status` answers `500` with `{"error": ...}` when the export cannot be listed, and `GET /api/policies` and `GET /api/violations` when the PVs, LimitRanges, ResourceQuotas or a namespace cannot be read ([checks](troubleshooting.md#policy-could-not-be-read)); none reports an empty success. `POST /api/orphans/cleanup` also answers `500` when the scan fails.

---

## Keyboard Shortcuts

| Key | Action |
|-----|--------|
| `R` | Refresh data |
| `1` … `6` | Switch to the tabs that are shown, in tab bar order. With every feature on: `1` Quotas, `2` Orphans, `3` Trends, `4` Policies, `5` Quota Policies, `6` Audit Logs. A tab that is not served takes no number, so the later ones move up |
| `/` | Focus the search on Quotas and the action filter on Audit Logs; on other tabs the key is left to the browser |
| `?` | Show or hide the shortcut list |
| `Esc` | Close the shortcut list; cancel a delete confirmation or preview |
| `←` `→`, `Home`, `End` | On the tab bar: previous, next, first, last tab |
| `Tab`, `Enter`, `Space` | Move between controls; sort a column, or open a row with its ▶ button |

`R`, `/`, `?` and the number keys are single-key shortcuts. Clear **Single-key shortcuts** in the header to turn all of them off; the choice is saved in `localStorage` and the `?` button still shows the list. They also do nothing while you type in a field, while an input method is composing, while the sign-in dialog or a delete confirmation is open, and while a deletion runs. Key presses with Cmd, Ctrl or Alt are left to the browser.

Opening another tab in any way (click, keys, link, back or forward) cancels an open delete confirmation or preview: nothing is sent. A deletion that is already running goes on, and its result is there when you come back.

Earlier versions had number keys for five tabs, with `5` for Audit Logs and none for Quota Policies.

---

## Accessibility

Supported in the page:

- **Keyboard**: a **Skip to main content** link, tabs with arrow-key movement, sortable headers, a button in each expandable row, and focusable file lists (they scroll with the arrow keys). In the sign-in dialog `Tab` stays inside; it cannot be closed without signing in.
- **Focus**: a refresh keeps it on the same control. After sign-in it returns to where it was, or to the button that started a delete whose confirmation has closed. The page never moves focus onto the button that confirms a delete: it goes to **Cancel** instead. **Dismiss** returns it to the button that produced the notice. When a **Retry** notice goes away after a success, it moves to the heading of what was loaded, and the recovery is announced. Where no such control is shown, it goes to the open tab's panel. A failed file list that loads again is announced too. Back, forward or a link that changes the tab while a tab button has focus moves it to the selected tab. Focus moved by the page does not scroll it, so the focused control can be off screen.
- **Screen readers**: controls are named in the UI language and the page language follows the switch; tab, sort, expand and filter states are exposed; the page title names the open tab. The disk chart has a text description, the trend chart a table of first and latest values per series, and the top-directory bars are buttons. Load errors, recoveries, stale-data notices and deletion results are announced; a routine refresh is not.
- **Color**: status is also written as text. Text colors meet 4.5:1, and control boundaries, focus rings, chart lines and usage-bar fills 3:1 in both themes, computed from the CSS by `TestContrast`.
- **Motion and size**: transitions are off with `prefers-reduced-motion`; controls are at least 24×24 CSS px, except the skip link.

Known limits (no conformance claim is made):

- Not tried with a screen reader.
- On narrow screens wide tables scroll sideways inside their box; the name column is not pinned.
- Single-key shortcuts can be turned off but not remapped.
- Some information is only in tooltips, which the keyboard cannot open: chart values under the pointer, the reason behind a Quota Policy condition badge, a failed volume's explanation in the table (the **Needs attention** list shows it), and the full text of names shortened in the Orphans, Policies and Audit tables.
- The confirmation of a copy (✓) is not reliably announced.

---

## Troubleshooting

### Tab not visible

Tabs appear based on enabled features:

| Tab | Required Flag |
|-----|---------------|
| Audit | `--enable-audit` |
| Orphans | `--enable-auto-cleanup` |
| Trends | `--enable-history` |
| Policies | `--enable-policy` |

### Empty quota list

1. Check if NFS path is correctly mounted
2. Verify project quota is enabled on filesystem
3. Check agent logs: `kubectl logs -n nfs-quota-agent daemonset/nfs-quota-agent`

### Delete button not showing

Orphan deletion requires:
- `--enable-auto-cleanup`
- `--cleanup-dry-run=false` (Live mode)

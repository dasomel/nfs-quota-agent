package ui

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// Two volumes with their file lists open.
const twoOpenRows = tableNodes + `
const find = nodes('quotaTable');
const search = document.getElementById('searchInput');
api['/api/quotas'] = [row({ directory: 'aaa', path: '/x/aaa', pvName: 'pv-a' }), row({ directory: 'bbb', path: '/x/bbb', pvName: 'pv-b' })];
api[filesURL('/x/aaa')] = files('aaa-file');
api[filesURL('/x/bbb')] = files('bbb-file');
await fetchQuotas();
await toggleFileList(openRow('/x/aaa', 'pv-a', 0));
await toggleFileList(openRow('/x/bbb', 'pv-b', 1));
const open = () => html('quotaTable').split('aria-expanded="true"').length - 1;
`

func TestFilteredRowsFilesAreNotWrittenElsewhere(t *testing.T) {
	runRefreshPage(t, twoOpenRows+`
search.value = 'bbb';
applyQuotaView();
api[filesURL('/x/aaa')] = files('aaa-new');
const before = count(filesURL('/x/aaa'));
await fetchQuotas();
await settle();
assert.ok(find.list('/x/bbb').includes('bbb-file') && !find.list('/x/bbb').includes('aaa-'), find.list('/x/bbb'));
assert.strictEqual(count(filesURL('/x/aaa')), before, 'a row that is not shown is not loaded');
// The row comes back expanded, with its files loaded again.
search.value = '';
applyQuotaView();
await settle();
assert.strictEqual(open(), 2);
assert.ok(find.list('/x/aaa').includes('aaa-new'), find.list('/x/aaa'));
assert.ok(find.list('/x/bbb').includes('bbb-file'));
`)
}

func TestFilesAnsweringForARowThatIsNotShown(t *testing.T) {
	runRefreshPage(t, twoOpenRows+`
const slow = later();
api[filesURL('/x/aaa')] = () => slow.wait.then(() => [200, files('late-file')]);
const load = fetchQuotas();
await load;
// No rows at all, so no file list exists.
search.value = 'nothing matches';
applyQuotaView();
const errors = [];
process.on('unhandledRejection', e => errors.push(e));
slow.release();
await settle();
assert.deepStrictEqual(errors, []);
// A volume that is gone is forgotten.
search.value = '';
api['/api/quotas'] = [row({ directory: 'bbb', path: '/x/bbb', pvName: 'pv-b' })];
await fetchQuotas();
await settle();
assert.strictEqual(open(), 1);
assert.strictEqual(openRows.quota.size, 1);
assert.ok(find.list('/x/bbb').includes('bbb-file'), find.list('/x/bbb'));
`)
}

// Names and paths are cluster data, with characters that would break a selector
// or an attribute. Two PVs on one path are a directory row and a row without one.
func TestRowsSharingAPathKeepTheirOwnState(t *testing.T) {
	runRefreshPage(t, tableNodes+`
const find = nodes('quotaTable');
const one = 'pv-"one"]\\', two = "pv-'two'[<&";
const path = '/x/sh"ar]\\ed', other = "/x/sh'ar[<&";
const rows = usedStr => [row({ directory: 'shared', path, pvName: one, usedStr }), row({ directory: 'other', path: other, pvName: two, usedStr }),
  row({ directory: 'shared', path, pvName: two, usageKnown: false, sharedPath: true })];
api['/api/quotas'] = rows('1 B');
api[filesURL(path)] = files('old-file');
api[filesURL(other)] = files('other-file');
await fetchQuotas();
assert.strictEqual(new Set(rows('1 B').map(rowKey)).size, 3);
await toggleFileList(openRow(other, two, 1));
const lists = () => [path, other].map(p => find.list(JSON.stringify([p])));
const expanded = () => [...html('quotaTable').matchAll(/aria-expanded="(\w+)"/g)].map(m => m[1]).sort();
const focused = find('focus', 'row:' + rowKey(rows('1 B')[1]));
assert.ok(focused, 'no row identity for the second directory');
focused.focus();
api['/api/quotas'] = rows('2 B');
await fetchQuotas();
await settle();
assert.deepStrictEqual(expanded(), ['false', 'true']);
assert.strictEqual(document.activeElement.dataset.focus, 'row:' + rowKey(rows('2 B')[1]));
await toggleFileList(openRow(path, one, 0));
api[filesURL(path)] = files('new-file');
await fetchQuotas();
await settle();
assert.ok(lists()[0].includes('new-file') && lists()[1].includes('other-file'), lists().join('|'));
`)
}

// Server order is newest first. As text, the offset entry would sort last.
const auditPage = `
const entry = (pv_name, o) => Object.assign({ pv_name, action: 'CREATE', success: true }, o);
api['/api/audit?limit=100'] = { total: 3, entries: [
  entry('pv-b', { timestamp: '2026-01-01T12:00:00+09:00', action: 'UPDATE', namespace: 'n2', path: '/z', new_quota_bytes: 100 }),
  entry('pv-c', { timestamp: '2026-01-01T02:00:00.5Z', namespace: 'n1', path: '/y', new_quota_bytes: 20, success: false, error: 'zeta' }),
  entry('pv-a', { timestamp: '2026-01-01T02:00:00Z', namespace: 'n1', path: '/x', success: false, error: 'alpha' }) ] };
document.getElementById('auditLimitFilter').value = '100';
const order = () => [...html('auditTable').matchAll(/<td title="pv-(\w)">/g)].map(m => m[1]).join('');
`

func TestAuditSortsByEveryColumn(t *testing.T) {
	runRefreshPage(t, auditPage+`
await fetchAuditLogs();
assert.strictEqual(order(), 'bca', 'default is the order the server sent');
for (const [field, asc, desc] of [['timestamp', 'acb', 'bca'], ['action', 'cab', 'bca'], ['pv_name', 'abc', 'cba'],
  ['namespace', 'cab', 'bca'], ['path', 'acb', 'bca'], ['new_quota_bytes', 'acb', 'bca'], ['success', 'acb', 'bca']]) {
  auditSort = { field: 'none', order: 'asc' };
  sortAudit(field);
  assert.strictEqual(order(), asc, field + ' asc');
  sortAudit(field);
  assert.strictEqual(order(), desc, field + ' desc');
}
`)
}

func TestAuditSortSurvivesRefreshFilterAndLanguageAndLeavesTheCSVAlone(t *testing.T) {
	runRefreshPage(t, auditPage+`
await fetchAuditLogs();
sortAudit('pv_name');
await fetchAuditLogs(true);
assert.strictEqual(order(), 'abc', 'refresh');
api['/api/audit?limit=100&fails_only=true'] = { total: 2, entries: api['/api/audit?limit=100'].entries.slice(1) };
document.getElementById('auditFailsOnly').checked = true;
await fetchAuditLogs();
assert.strictEqual(order(), 'ac', 'filter');
toggleLanguage();
switchTab('audit');
await settle();
assert.strictEqual(order(), 'ac', 'language and tab');
let csv;
downloadCSV = content => { csv = content; };
exportAuditCSV();
assert.deepStrictEqual(csv.split('\n').slice(1).map(l => l.match(/pv-\w/)[0]), ['pv-c', 'pv-a']);
`)
}

func TestSortingAnAuditLogThatNeverLoadedDoesNothing(t *testing.T) {
	runRefreshPage(t, `
sourceState('audit').okAt = null;
fail('/api/audit?limit=100');
document.getElementById('auditLimitFilter').value = '100';
await fetchAuditLogs();
sortAudit('action');
assert.deepStrictEqual(auditSort, { field: 'timestamp', order: 'desc' });
assert.ok(html('auditTable').includes('Not loaded'), html('auditTable'));
`)
}

func TestQuantitiesSortBySize(t *testing.T) {
	runRefreshPage(t, `
assert.deepStrictEqual(['', '0', '5', '1500m', '1500000u', '2e3', '1E', '1E3', '.5Ki', '1k', '1Ki', '1M', '1Mi', '1G', '1Gi', '1T', '1Ti', '1P', '1Pi', '1Ei', '7n'].map(quantityValue),
  [-1, 0, 5, 1.5, 1.5, 2000, 1e18, 1000, 512, 1000, 1024, 1e6, 2 ** 20, 1e9, 2 ** 30, 1e12, 2 ** 40, 1e15, 2 ** 50, 2 ** 60, 7 * 1e-9]);
const spec = (name, q) => ({ metadata: { name, namespace: 'ns' }, spec: q ? { defaultQuota: q, minQuota: q, maxQuota: q } : {} });
api['/api/quota-policies'] = { count: 4, items: [spec('a', '100Gi'), spec('b', '1Ti'), spec('c', '20Gi'), spec('d')] };
await fetchQuotaPolicies();
const names = () => [...html('quotaPolicyTable').matchAll(/<strong>(\w)<\/strong>/g)].map(m => m[1]).join('');
for (const field of ['defaultQuota', 'minQuota', 'maxQuota']) {
  sortQuotaPolicies(field);
  assert.strictEqual(names(), 'dcab', field);
}
`)
}

func TestPolicyViolationOrphanAndTrendColumnsSortByValue(t *testing.T) {
	runRefreshPage(t, `
const seen = (table, re) => [...html(table).matchAll(re)].map(m => m[1]).join('');
const G = 2 ** 30;
const policy = (namespace, n) => Object.assign({ namespace, source: 'None' }, n ? { minQuota: n * G, minStr: n + 'Gi', defaultQuota: n * G,
  defaultStr: n + 'Gi', maxQuota: n * G, maxStr: n + 'Gi', resourceQuotaHard: n * G } : { minQuota: 0, minStr: '', defaultQuota: 0, defaultStr: '', maxQuota: 0, maxStr: '' });
api['/api/policies'] = { policies: [policy('a', 100), policy('b', 1024), policy('c', 20), policy('d')] };
await loadPolicies();
for (const field of ['min', 'default', 'max', 'resourceQuotaHard']) {
  sortPolicies(field);
  assert.strictEqual(seen('policyTable', /<strong>(\w)<\/strong>/g), 'dcab', 'policy ' + field);
}
const violation = (name, requested, o) => Object.assign({ namespace: name, pvcName: name, pvName: name, requestedBytes: requested * G, requestedStr: requested + 'Gi' }, o);
api['/api/violations'] = { violations: [violation('a', 100, { violationType: 'exceeds_max', maxQuotaBytes: 50 * G }),
  violation('b', 1024, { violationType: 'exceeds_max', maxQuotaBytes: 200 * G }),
  violation('c', 1, { violationType: 'below_min', maxQuotaBytes: 900 * G, minQuotaBytes: 5 * G })] };
await loadViolations();
for (const [field, want] of [['requested', 'cab'], ['maxQuota', 'cab']]) {
  sortViolations(field);
  assert.strictEqual(seen('violationTable', /<td title="(\w)">\w<\/td>\s*<td title="\w">\w<\/td>\s*<td/g), want, 'violation ' + field);
}
// 9d is older than 10h; the offsets make the text order of firstSeen wrong too.
const orphan = (dirName, age, firstSeen) => ({ dirName, path: '/x/' + dirName, age, firstSeen, sizeStr: '1 B' });
api['/api/orphans'] = { orphans: [orphan('a', '10h', '2026-01-09T23:00:00+09:00'), orphan('b', '9d', '2026-01-01T00:00:00Z'),
  orphan('c', '10d', '2025-12-31T00:00:00Z'), orphan('d', '5m', '2026-01-09T15:00:00Z')], config: {} };
await fetchOrphans();
const dirs = () => seen('orphanTable', /data-key="\/x\/(\w)"/g);
assert.strictEqual(dirs(), 'cbad', 'default: oldest first');
sortOrphans('age');
assert.strictEqual(dirs(), 'dabc', 'age asc');
sortOrphans('firstSeen');
assert.strictEqual(dirs(), 'cbad', 'firstSeen asc');
// A change shown as "-" is not a change of zero.
const trend = (dirName, change, spanSeconds, complete = spanSeconds > 0) => ({ dirName, path: '/x/' + dirName, currentStr: '1 B', trend: 'stable', change24h: change, change7d: change, change30d: change,
  changeWindows: Object.fromEntries(['24h', '7d', '30d'].map(w => [w, { complete, spanSeconds }])) });
api['/api/trends'] = { enabled: true, trends: [trend('a', 0, 60), trend('b', 0, 0), trend('c', -5, 60), trend('d', 0, 0, true)] };
await fetchTrends();
for (const field of ['change24h', 'change7d', 'change30d']) {
  sortTrends(field);
  assert.strictEqual(seen('trendTable', /title="\/x\/(\w)"/g), 'bdca', field);
}
`)
}

// "-" and the unread limits each stay together, apart from the figures.
func TestRemainingAndUsageKeepRowsWithoutALimitTogether(t *testing.T) {
	runRefreshPage(t, `
const volume = (name, used, quota, o) => Object.assign({ path: '/x/' + name, used, quota, usedPct: quota ? used / quota * 100 : 0 }, o);
const volumes = [volume('over', 30, 10), volume('none', 5, 0), volume('free', 0, 50), volume('edge', 10, 10), volume('none2', 0, 0), volume('over2', 12, 10),
  volume('unread', 5, null, { limitKnown: false, usedPct: null })];
const by = (field, order) => [...volumes].sort((a, b) => sortCompare(a, b, field, order)).map(q => q.path.slice(3)).join(' ');
assert.strictEqual(by('remaining', 'asc'), 'unread none none2 over over2 edge free');
assert.strictEqual(by('remaining', 'desc'), 'free edge over2 over none none2 unread');
assert.strictEqual(by('usedPct', 'asc'), 'unread none none2 free edge over2 over');
assert.strictEqual(by('usedPct', 'desc'), 'over over2 edge free none none2 unread');
// Go cuts trailing zeros, and Date.parse stops at milliseconds.
assert.ok(instant('2026-01-01T00:00:00.0001Z') > instant('2026-01-01T00:00:00Z'));
assert.ok(instant('2026-01-01T09:00:00.000102+09:00') > instant('2026-01-01T00:00:00.0001Z'));
`)
}

// The server encodes false by leaving the field out; the CRD's default makes an
// unset one true before it gets there.
func TestAnAdvisoryPolicyIsNotShownAsEnforced(t *testing.T) {
	runRefreshPage(t, `
api['/api/quota-policies'] = { items: [{ metadata: { name: 'a', namespace: 'ns' }, spec: { enforceMax: true } }, { metadata: { name: 'b', namespace: 'ns' }, spec: {} }] };
await fetchQuotaPolicies();
assert.deepStrictEqual(allQuotaPolicies.map(p => p.enforceMax), [true, false]);
`)
}

func TestConditionsSortBySeverityOfWhatTheCellShows(t *testing.T) {
	runRefreshPage(t, `
const policy = (name, conditions) => ({ metadata: { name, namespace: 'ns' }, status: { conditions } });
const c = (type, status) => ({ type, status });
api['/api/quota-policies'] = { items: [policy('a', [c('Ready', 'True'), c('Applied', 'True')]), policy('b'),
  policy('c', [c('Ready', 'True'), c('Drifted', 'Unknown')]), policy('d', [c('Ready', 'True'), c('Degraded', 'Unknown')]),
  policy('e', [c('Ready', 'True'), c('LimitRangeConflict', 'True')]), policy('f', [c('Degraded', 'False')]), policy('g', [c('Ready', 'True'), c('Applied', 'False')]),
  policy('h', [c('Ready', 'False')]), policy('i', [c('Drifted', 'True')])] };
await fetchQuotaPolicies();
const names = () => [...html('quotaPolicyTable').matchAll(/<strong>(\w)<\/strong>/g)].map(m => m[1]).join('');
sortQuotaPolicies('conditions');
assert.strictEqual(names(), 'dhegicafb');
sortQuotaPolicies('conditions');
assert.strictEqual(names(), 'bafcegidh');
`)
}

// Every column of every table sorts, except the orphan selection box, and each
// click lights exactly the header clicked.
func TestEveryColumnOfEveryTableSorts(t *testing.T) {
	markup, _, _ := strings.Cut(dashboardHTML, "<script>")
	tables := map[string][]string{}
	for _, table := range regexp.MustCompile(`(?s)<table.*?</table>`).FindAllString(markup, -1) {
		body := regexp.MustCompile(`<tbody id="(\w+)"`).FindStringSubmatch(table)
		if body == nil {
			t.Fatalf("table without a body id: %s", table)
		}
		for _, th := range regexp.MustCompile(`(?s)<th[\s>].*?</th>`).FindAllString(table, -1) {
			if strings.Contains(th, `type="checkbox"`) {
				continue
			}
			m := regexp.MustCompile(`^<th class="sortable"[^>]* tabindex="0" scope="col" aria-sort="none" onclick="(sort\w+\('\w+'\))" data-i18n="\w+">[^<]+<span class="sort-icon" aria-hidden="true">↕</span></th>$`).FindStringSubmatch(th)
			if m == nil {
				t.Errorf("%s: not a sortable header: %s", body[1], th)
				continue
			}
			tables[body[1]] = append(tables[body[1]], m[1])
		}
	}
	if len(tables) != 7 {
		t.Fatalf("found %d tables: %v", len(tables), tables)
	}
	in, err := json.Marshal(tables)
	if err != nil {
		t.Fatal(err)
	}
	runRefreshPage(t, `
for (const [body, clicks] of Object.entries(`+string(in)+`)) {
  const headers = clicks.map(onclick => ({ onclick, attributes: {}, icon: {}, classList: { add() {}, remove() {} },
    setAttribute(k, v) { this.attributes[k] = v; }, querySelector() { return this.icon; } }));
  document.getElementById(body).closest = () => ({ querySelectorAll: () => headers,
    querySelector: s => headers.find(h => h.onclick.includes(s.match(/\[onclick\*="(.*)"\]/)[1])) || null });
  for (const header of headers) {
    const sorts = [];
    for (const time of [1, 2]) {
      eval(header.onclick);
      const active = headers.filter(h => h.attributes['aria-sort'] !== 'none');
      assert.deepStrictEqual(active.map(h => h.onclick), [header.onclick], body + ' ' + header.onclick);
      sorts.push(header.attributes['aria-sort']);
    }
    assert.notStrictEqual(sorts[0], sorts[1], body + ' ' + header.onclick);
  }
}
`)
}

// The CSV's status is the table's badge, also for a failed volume that has no
// directory and no limit.
func TestCSVExportsTheStateTheTableShows(t *testing.T) {
	runRefreshPage(t, `
api['/api/quotas'] = [row({ directory: 'gone', path: '/x/gone', quota: 0, quotaStr: '-', usedPct: 0, usedStr: '-',
  status: 'no_quota', usageKnown: false, quotaStatus: 'failed' })];
await fetchQuotas();
assert.ok(html('quotaTable').includes('Failed') && !html('quotaTable').includes('No quota'), html('quotaTable'));
let csv = '';
downloadCSV = c => { csv = c; };
exportQuotasCSV();
assert.ok(csv.includes('-,-,-,Failed,failed') && !csv.includes('No quota'), csv);
`)
}

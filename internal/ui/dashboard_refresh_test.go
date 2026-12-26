package ui

import (
	"regexp"
	"testing"
)

// refreshPage fakes every data endpoint; fail and hold replace one of them.
const refreshPage = `
const ok = body => () => [200, body];
api['/api/config'] = { auditEnabled: true, cleanupEnabled: true, historyEnabled: true, policyEnabled: true, quotaPolicyEnabled: true };
api['/api/quotas'] = [row({ directory: 'one', path: '/x/one' })];
api['/api/orphans'] = { orphans: [], count: 0, config: { enabled: true, dryRun: false, gracePeriod: '1h' } };
api['/api/trends'] = { enabled: true, count: 0, trends: [] };
api['/api/history/stats'] = { enabled: true, stats: { entries: 3, paths: 1, retention: '30d' } };
api['/api/policies'] = { policies: [], count: 0 };
api['/api/violations'] = { violations: [], count: 0 };
api['/api/quota-policies'] = { items: [], count: 0 };
api['/api/audit?limit=100'] = { entries: [], total: 0 };
document.getElementById('auditLimitFilter').value = '100';
const good = Object.assign({}, api);
const fail = (url, error = 'boom') => { api[url] = () => [500, { error }]; };
const heal = url => { api[url] = good[url]; };
const shown = id => document.getElementById(id + 'Box').style.display !== 'none' && text(id) !== '';
const later = () => { let release; const wait = new Promise(r => { release = r; }); return { wait, release }; };
const count = url => requests.filter(u => u === url).length;
`

func runRefreshPage(t *testing.T, body string) {
	t.Helper()
	runPage(t, refreshPage+body)
}

func TestSourceErrorSurvivesOtherSuccessAndClearsOnItsOwn(t *testing.T) {
	runRefreshPage(t, `
fail('/api/quotas', 'disk gone');
await fetchQuotas();
await fetchStatus();
await fetchPolicies();
assert.ok(shown('quotasError') && text('quotasError').includes('HTTP 500') && text('quotasError').includes('disk gone'), text('quotasError'));
api['/api/quotas'] = () => { throw new TypeError('Failed to fetch'); };
await fetchQuotas();
assert.ok(text('quotasError').includes('no answer'), text('quotasError'));
heal('/api/quotas');
await retrySource('quotas');
assert.ok(!shown('quotasError'), text('quotasError'));
`)
}

func TestEverySourceHasItsOwnNotice(t *testing.T) {
	runRefreshPage(t, `
for (const [id, url, load] of [['statusError', '/api/status', fetchStatus], ['quotasError', '/api/quotas', fetchQuotas],
  ['orphanLoadError', '/api/orphans', fetchOrphans], ['trendsError', '/api/trends', fetchTrends],
  ['historyStatsError', '/api/history/stats', fetchTrends], ['policiesError', '/api/policies', fetchPolicies],
  ['violationsError', '/api/violations', fetchPolicies], ['quotaPoliciesError', '/api/quota-policies', fetchQuotaPolicies],
  ['auditError', '/api/audit?limit=100', fetchAuditLogs], ['configError', '/api/config', fetchConfig],
  ['reasonsError', '/api/quota-reasons', fetchReasons]]) {
  const before = api[url];
  fail(url, 'bad-' + id);
  await load();
  await settle();
  assert.ok(shown(id) && text(id).includes('bad-' + id), id + ': ' + text(id));
  api[url] = before;
  await load();
  await settle();
  assert.ok(!shown(id), id + ' not cleared: ' + text(id));
}
`)
	for _, id := range []string{"statusError", "quotasError", "orphanLoadError", "trendsError", "historyStatsError", "rangeError",
		"policiesError", "violationsError", "quotaPoliciesError", "auditError", "configError", "reasonsError"} {
		if !regexp.MustCompile(`id="` + id + `Box"[^>]*>\s*<span id="` + id + `"></span>\s*<button[^>]*onclick="retrySource\(`).MatchString(dashboardHTML) {
			t.Errorf("no notice with a Retry control for %s", id)
		}
	}
}

func TestStaleMarkerAppearsAndDisappears(t *testing.T) {
	runRefreshPage(t, `
await fetchAuditLogs();
api['/api/audit?limit=100'] = { entries: [{ timestamp: '2026-01-01T00:00:00Z', action: 'CREATE', pv_name: 'kept-pv', success: true }], total: 1 };
await fetchAuditLogs();
await fetchQuotas();
assert.ok(!shown('quotasError'));
for (const [url, load, id, table] of [['/api/quotas', fetchQuotas, 'quotasError', 'quotaTable'],
  ['/api/audit?limit=100', fetchAuditLogs, 'auditError', 'auditTable']]) {
  const rows = html(table), before = api[url];
  fail(url);
  await load();
  assert.strictEqual(html(table), rows);
  assert.ok(/as of .*\d.* refresh failed/.test(text(id)), text(id));
  api[url] = before;
  await load();
  assert.strictEqual(text(id), '');
}
`)
}

func TestFirstLoadFailureIsUnknownNotZero(t *testing.T) {
	// The script writes nothing to a card whose source never loaded, so the
	// markup itself has to say "unknown".
	for _, id := range []string{"diskTotal", "diskUsed", "diskAvailable", "totalDirs", "failedCount", "exceededCount", "warningCount",
		"okCount", "noQuotaCount", "cleanupEnabled", "cleanupMode", "cleanupGrace", "orphanCount", "historyEntries", "historyPaths",
		"historyRetention", "auditCount"} {
		if !regexp.MustCompile(`id="` + id + `"[^>]*>-<`).MatchString(dashboardHTML) {
			t.Errorf("%s does not start as a dash", id)
		}
	}
	runRefreshPage(t, `
for (const url of ['/api/orphans', '/api/policies', '/api/violations', '/api/quota-policies', '/api/trends', '/api/audit?limit=100']) fail(url);
for (const load of [fetchOrphans, fetchPolicies, fetchQuotaPolicies, fetchTrends, fetchAuditLogs]) await load();
for (const id of ['orphanTable', 'policyTable', 'violationTable', 'quotaPolicyTable', 'trendTable', 'auditTable']) {
  assert.ok(html(id).includes('Not loaded'), id + ': ' + html(id));
}
for (const id of ['orphanCount', 'policyCount', 'violationCount', 'quotaPolicyCount']) assert.ok(!/0/.test(text(id)), id + ': ' + text(id));
`)
}

func TestNothingFailedIsNotClaimedWithoutStatus(t *testing.T) {
	runRefreshPage(t, `
document.getElementById('failedCount').textContent = '-';
const fresh = sourceState('status');
fresh.okAt = null;
fail('/api/status');
await fetchStatus();
await fetchQuotas();
assert.strictEqual(text('failedCount'), '-');
assert.ok(!html('attentionBody').includes('All volumes'), html('attentionBody'));
fail('/api/quotas');
sourceState('quotas').okAt = null;
await fetchQuotas();
assert.ok(html('quotaTable').includes('Not loaded') || html('quotaTable').includes('one'));
`)
}

func TestConfigAndReasonFailuresAreShown(t *testing.T) {
	runRefreshPage(t, `
fail('/api/config', 'cfg-broken');
fail('/api/quota-reasons', 'why-broken');
await fetchConfig();
await fetchReasons();
assert.ok(shown('configError') && text('configError').includes('tabs may be missing') && text('configError').includes('cfg-broken'), text('configError'));
assert.ok(shown('reasonsError') && text('reasonsError').includes('explanations') && text('reasonsError').includes('why-broken'), text('reasonsError'));
`)
}

// tableNodes models the focusable nodes and file lists of a table: a rebuild
// makes new ones, scrolled to the top. An id that is in no table is null.
const tableNodes = `
const unesc = s => s.replace(/&(amp|lt|gt|quot|#39);/g, (_, e) => ({ amp: '&', lt: '<', gt: '>', quot: '"', '#39': "'" })[e]);
const byId = document.getElementById;
const listIds = new Set();
document.getElementById = id => (id.startsWith('files-') && !listIds.has(id) ? null : byId(id));
const nodes = (tableId) => {
  const table = byId(tableId);
  let inner = '', made = [];
  Object.defineProperty(table, 'innerHTML', { get: () => inner, set: v => {
    inner = v;
    listIds.forEach(id => elements.delete(id));
    listIds.clear();
    made = [...v.matchAll(/data-focus="([^"]*)"/g)].map(m => ({ dataset: { focus: unesc(m[1]) },
      focus() { document.activeElement = this; } }));
    for (const m of v.matchAll(/(?:id="([^"]*)" )?data-scroll="([^"]*)">([\s\S]*?)<\/div>\s*<\/td>\s*<\/tr>/g)) {
      const node = { scrollTop: 0, innerHTML: m[3], dataset: { scroll: unesc(m[2]) } };
      made.push(node);
      if (m[1]) { listIds.add(m[1]); elements.set(m[1], node); }
    }
  } });
  table.contains = n => made.includes(n);
  table.querySelectorAll = sel => made.filter(n => (sel.includes('data-focus') ? n.dataset.focus : n.dataset.scroll) !== undefined);
  // part is a path, or a PV name, that only one row's identity holds.
  const find = (kind, part) => made.find(n => (n.dataset[kind] || '').includes(part));
  find.list = part => { const n = find('scroll', part); return n ? n.innerHTML : ''; };
  return find;
};
// openRow is the row element a click hands over.
const openRow = (path, pv = 'pv', index = 0) => {
  document.getElementById('quota-row-' + index).style.display = 'none';
  const button = { setAttribute(k, v) { if (k === 'aria-expanded') this.expanded = v; } };
  return { dataset: { rowId: 'quota-row-' + index, path, kind: 'quota', key: rowKey({ pvName: pv, path }) }, button, querySelector: () => button };
};
const filesURL = path => '/api/files?path=' + encodeURIComponent(path);
const files = (...names) => ({ files: names.map(name => ({ name, sizeStr: '1 B' })) });
`

func TestExpandedRowScrollFocusAndInputSurviveARefresh(t *testing.T) {
	runRefreshPage(t, tableNodes+`
const find = nodes('quotaTable');
api['/api/files?path=%2Fx%2Fone'] = { files: [{ name: 'kept-file', sizeStr: '1 B' }] };
await fetchQuotas();
await toggleFileList(openRow('/x/one'));
const search = document.getElementById('searchInput');
search.value = 'o';
find('scroll', '/x/one').scrollTop = 40;
find('focus', '/x/one"').focus();
// Another row sorts in front and the data changes, so the table is rebuilt.
api['/api/quotas'] = [row({ directory: 'two', path: '/x/two', usedPct: 99 }), row({ directory: 'one', path: '/x/one', usedStr: '9 B' })];
await fetchQuotas();
await settle();
const rows = html('quotaTable');
assert.ok(rows.includes('9 B') && rows.includes('kept-file'), rows);
assert.strictEqual(rows.split('aria-expanded="true"').length, 2);
assert.strictEqual(find('scroll', '/x/one').scrollTop, 40);
assert.strictEqual(document.activeElement, find('focus', '/x/one"'));
assert.strictEqual(search.value, 'o');
// The open list is refetched, and a failure keeps it, marked.
fail('/api/files?path=%2Fx%2Fone', 'ls-broke');
await fetchQuotas();
await settle();
const after = find.list('/x/one');
assert.ok(after.includes('the file list') && /as of .* refresh failed/.test(after) && after.includes('Retry') && after.includes('kept-file'), after);
`)
}

func TestExpandedQuotaPolicySurvivesARefresh(t *testing.T) {
	runRefreshPage(t, `
const policy = n => ({ items: [{ metadata: { name: 'p', namespace: 'ns', generation: n }, status: { matchedClaims: n } }], count: 1 });
api['/api/quota-policies'] = policy(1);
await fetchQuotaPolicies();
document.getElementById('qp-row-0').style.display = 'none';
toggleQuotaPolicyDetail({ dataset: { rowId: 'qp-row-0', key: 'ns/p' }, querySelector: () => element() });
api['/api/quota-policies'] = policy(2);
await fetchQuotaPolicies();
assert.ok(html('quotaPolicyTable').includes('aria-expanded="true"'), html('quotaPolicyTable'));
`)
}

func TestUnchangedDataDoesNotRebuildTheTable(t *testing.T) {
	runRefreshPage(t, `
await fetchQuotas();
let writes = 0;
const table = document.getElementById('quotaTable');
let inner = table.innerHTML;
Object.defineProperty(table, 'innerHTML', { get: () => inner, set: v => { writes++; inner = v; } });
await fetchQuotas();
assert.strictEqual(writes, 0);
`)
}

func TestOlderAnswerNeverReplacesANewerOne(t *testing.T) {
	runRefreshPage(t, `
for (const [url, load, make, table, id] of [
  ['/api/quotas', fetchQuotas, n => [row({ directory: n, path: '/x/' + n })], 'quotaTable', 'quotasError'],
  ['/api/orphans', fetchOrphans, n => ({ orphans: [{ path: '/x/' + n, dirName: n }], count: 1, config: {} }), 'orphanTable', 'orphanLoadError'],
  ['/api/quota-policies', fetchQuotaPolicies, n => ({ items: [{ metadata: { name: n } }], count: 1 }), 'quotaPolicyTable', 'quotaPoliciesError'],
  ['/api/audit?limit=100', fetchAuditLogs, n => ({ entries: [{ timestamp: '2026-01-01T00:00:00Z', action: n }], total: 1 }), 'auditTable', 'auditError'],
]) {
  for (const late of [[200, make('old-data')], [500, { error: 'old-error' }]]) {
    const slow = later();
    api[url] = () => slow.wait.then(() => late);
    const first = load();
    api[url] = ok(make('new-data'));
    await load(true);
    slow.release();
    await first;
    assert.ok(html(table).includes('new-data') && !html(table).includes('old-data'), url + html(table));
    assert.strictEqual(text(id), '', url);
  }
}
// A tick during a slow load starts no second one, and the slow answer is shown.
const a = later();
api['/api/quotas'] = () => a.wait.then(() => [200, [row({ directory: 'first' })]]);
const before = count('/api/quotas');
const first = fetchQuotas();
const second = fetchQuotas();
a.release();
await Promise.all([first, second]);
assert.strictEqual(count('/api/quotas'), before + 1);
assert.ok(html('quotaTable').includes('first'));
`)
}

func TestTimerCoversEveryTabAndPausesWhileHidden(t *testing.T) {
	runRefreshPage(t, `
let tick = null;
globalThis.setInterval = f => { tick = f; return 1; };
globalThis.clearInterval = () => { tick = null; };
startAutoRefreshTimer();
for (const [tab, url] of [['quotapolicies', '/api/quota-policies'], ['policies', '/api/violations'], ['orphans', '/api/orphans'],
  ['trends', '/api/trends'], ['audit', '/api/audit?limit=100']]) {
  switchTab(tab);
  await settle();
  const before = count(url);
  tick();
  await settle();
  assert.strictEqual(count(url), before + 1, tab);
}
switchTab('quotapolicies');
await settle();
document.hidden = true;
docEvents.visibilitychange();
assert.strictEqual(tick, null, 'timer runs while hidden');
let before = count('/api/quota-policies');
document.hidden = false;
docEvents.visibilitychange();
await settle();
assert.strictEqual(count('/api/quota-policies'), before + 1, 'no refresh on return');
assert.ok(tick);
toggleAutoRefresh(); // off: coming back must not load anything
before = count('/api/quota-policies');
docEvents.visibilitychange();
await settle();
assert.strictEqual(count('/api/quota-policies'), before);
`)
}

func TestLastUpdatedFollowsTheTab(t *testing.T) {
	runRefreshPage(t, `
fail('/api/quota-policies');
switchTab('quotapolicies');
await settle();
assert.strictEqual(text('lastUpdate'), '-');
heal('/api/quota-policies');
await fetchQuotaPolicies();
assert.ok(/\d/.test(text('lastUpdate')), text('lastUpdate'));
`)
}

func TestTabSurvivesAReloadAndABadHashFallsBack(t *testing.T) {
	runRefreshPage(t, `
await fetchConfig();
switchTab('policies');
assert.strictEqual(location.hash, '#policies');
for (const [hash, want, from = 'quotas'] of [['#quotapolicies', 'quotapolicies'], ['#audit', 'audit'],
  ['#nonsense', 'quotas', 'audit'], ['#__proto__', 'quotas', 'policies'], ['', 'quotas']]) {
  location.hash = hash;
  currentTab = from;
  winEvents.DOMContentLoaded();
  await settle();
  assert.strictEqual(currentTab, want, hash);
}
// A tab the configuration turns off falls back too.
api['/api/config'] = { auditEnabled: true };
location.hash = '#orphans';
winEvents.DOMContentLoaded();
await fetchConfig();
assert.strictEqual(currentTab, 'quotas');
`)
}

func TestErrorTextIsNotInterpretedAsHTML(t *testing.T) {
	runRefreshPage(t, tableNodes+`
const find = nodes('quotaTable');
const evil = '<img src=x onerror=alert(1)>';
fail('/api/quotas', evil);
fail('/api/files?path=%2Fx%2Fone', evil);
await fetchQuotas();
assert.ok(text('quotasError').includes(evil));
assert.strictEqual(html('quotasError'), '');
heal('/api/quotas');
await fetchQuotas();
await toggleFileList(openRow('/x/one'));
const all = find.list('/x/one') + html('quotaTable');
assert.ok(all.includes('&lt;img') && !all.includes('<img'), all);
`)
}

func TestFailedCustomRangeIsNotAnEmptyChart(t *testing.T) {
	runRefreshPage(t, `
api['/api/trends'] = { enabled: true, count: 1, trends: [{ path: '/x/t', dirName: 't', history: [] }] };
await fetchTrends();
document.getElementById('trendsCustomStart').value = '2026-01-01T00:00';
document.getElementById('trendsCustomEnd').value = '2026-01-02T00:00';
globalThis.fetch = (f => (url, o) => url.startsWith('/api/history?') ? f('/api/status', o).then(() => ({ status: 500, ok: false,
  headers: { get: () => '' }, json: async () => ({ error: 'range-broke' }) })) : f(url, o))(globalThis.fetch);
trendsRangeMode = 'custom';
await applyTrendsCustomRange();
assert.ok(shown('rangeError') && text('rangeError').includes('range-broke'), text('rangeError'));
`)
}

func TestScanDoneDoesNotOutliveAFailedListLoad(t *testing.T) {
	runRefreshPage(t, `
api['/api/orphans/scan'] = () => [200, { count: 3 }];
fail('/api/orphans', 'list-broke');
await scanOrphans();
await settle();
assert.strictEqual(document.getElementById('cleanupResultPanel').style.display, 'none', text('cleanupResultMessage'));
`)
}

func TestEveryEnglishStringHasAKoreanOne(t *testing.T) {
	runPage(t, `
assert.deepStrictEqual(Object.keys(translations.en).filter(k => !translations.ko[k]), []);
`)
}

// Filtering or sorting what never loaded must not turn it into "none" or 0.
func TestSortingOrFilteringNothingLoadedSaysNotLoaded(t *testing.T) {
	runRefreshPage(t, `
for (const name of ['quotas', 'orphans', 'trends', 'policies', 'violations', 'quotaPolicies']) sourceState(name).okAt = null;
quotasLoaded = false;
for (const url of ['/api/quotas', '/api/orphans', '/api/trends', '/api/policies', '/api/violations', '/api/quota-policies']) fail(url);
for (const load of [fetchQuotas, fetchOrphans, fetchTrends, fetchPolicies, fetchQuotaPolicies]) await load();
document.getElementById('okCount').textContent = '-';
toggleStateFilter('ok');
clearFilters();
applyQuotaView();
sortOrphans('age');
sortTrends('current');
sortPolicies('namespace');
sortViolations('namespace');
sortQuotaPolicies('name');
assert.strictEqual(text('okCount'), '-');
for (const id of ['quotaTable', 'orphanTable', 'trendTable', 'policyTable', 'violationTable', 'quotaPolicyTable']) {
  assert.ok(html(id).includes('Not loaded'), id + ': ' + html(id));
}
`)
}

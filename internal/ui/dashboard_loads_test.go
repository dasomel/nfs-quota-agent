package ui

import (
	"regexp"
	"testing"
)

// hung answers never; only an abort ends the request.
const hung = `
const never = () => new Promise(() => {});
const sleep = ms => new Promise(r => setTimeout(r, ms));
`

func TestHungSourceHasOneRequestAndStarvesNothing(t *testing.T) {
	runRefreshPage(t, tableNodes+hung+`
const find = nodes('quotaTable');
await fetchQuotas();
api[filesURL('/x/one')] = never;
toggleFileList(openRow('/x/one'));
await settle();
api['/api/quotas'] = never;
const before = { quotas: count('/api/quotas'), status: count('/api/status'), files: count(filesURL('/x/one')) };
for (let i = 0; i < 4; i++) { refreshData(); await settle(); }
switchTab('audit'); await settle();
switchTab('audit'); await settle();
assert.strictEqual(count('/api/quotas'), before.quotas + 1);
assert.strictEqual(count(filesURL('/x/one')), before.files);
assert.strictEqual(count('/api/status'), before.status + 4);
assert.ok(text('auditCount').startsWith('0'));
// A deletion is sent and answered while the source hangs.
api['/api/orphans/delete-listed'] = () => [200, { scanned: 1, results: [{ path: '/x/o', code: 'deleted' }] }];
assert.strictEqual((await requestDelete(['/x/o'])).results.length, 1);
`)
}

func TestLoadWithoutAnswerIsShownAndAbandoned(t *testing.T) {
	runRefreshPage(t, tableNodes+hung+`
const find = nodes('quotaTable');
await fetchQuotas();
api[filesURL('/x/one')] = files('kept-file');
await toggleFileList(openRow('/x/one'));
loadTimeoutMs = 120;
slowAfterMs = 20;
api['/api/quotas'] = never;
api[filesURL('/x/one')] = never;
api['/api/audit?limit=100'] = never;
sourceState('audit').okAt = null;
setInterval(() => {}, 1000); // AbortSignal.timeout alone does not keep node running
const quotas = fetchQuotas(), audit = fetchAuditLogs(), list = loadFiles('quota', JSON.stringify(['pv', '/x/one']));
await sleep(50);
assert.ok(shown('quotasError') && text('quotasError').includes('Still loading the volume list'), text('quotasError'));
assert.ok(shown('auditError') && text('auditError').includes('Still loading'), text('auditError'));
assert.ok(find.list('/x/one').includes('Still loading') && find.list('/x/one').includes('kept-file'), find.list('/x/one'));
await Promise.all([quotas, audit, list]);
assert.ok(/no answer in 0\.12 s.*as of .*\d.* refresh failed/.test(text('quotasError')), text('quotasError'));
assert.ok(!text('quotasError').includes('Still loading'), text('quotasError'));
assert.ok(text('auditError').includes('no answer in') && html('auditTable').includes('Not loaded'), text('auditError'));
assert.ok(find.list('/x/one').includes('no answer in') && find.list('/x/one').includes('Retry') && find.list('/x/one').includes('kept-file'), find.list('/x/one'));
// The next tick asks again.
const before = count('/api/quotas');
refreshData();
assert.strictEqual(count('/api/quotas'), before + 1);
`)
}

func TestRetryAbandonsTheHungRequest(t *testing.T) {
	runRefreshPage(t, hung+`
const signals = [];
api['/api/quotas'] = options => { signals.push(options.signal); return never(); };
fetchQuotas();
retrySource('quotas');
await settle();
assert.deepStrictEqual(signals.map(s => s.aborted), [true, false]);
assert.strictEqual(text('quotasError'), '', 'the abandoned request is not an error');
// So does a different audit filter.
api['/api/audit?limit=100'] = options => { signals.push(options.signal); return never(); };
fetchAuditLogs();
document.getElementById('auditFailsOnly').checked = true;
api['/api/audit?limit=100&fails_only=true'] = { entries: [], total: 7 };
await fetchAuditLogs();
assert.ok(signals[2].aborted);
assert.ok(text('auditCount').startsWith('7'));
`)
}

// The list after a deletion must be asked for after it, not joined to a load
// that was sent before.
func TestOrphanListAfterADeletionIsAskedForAgain(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b')];
await fetchOrphans();
tick('a');
await deleteSelectedOrphans();
const old = structuredClone(orphans), slow = later(), real = api['/api/orphans'];
api['/api/orphans'] = () => slow.wait.then(() => [200, { orphans: old, count: 2, config: { enabled: true, dryRun: false } }]);
fetchOrphans();
api['/api/orphans'] = real;
await confirmDelete();
slow.release();
await settle();
assert.ok(html('orphanTable').includes('/x/b') && !html('orphanTable').includes('/x/a'), html('orphanTable'));
`)
}

func TestFailedFilterDoesNotPresentTheOldRowsAsItsAnswer(t *testing.T) {
	runRefreshPage(t, `
await fetchAuditLogs();
const action = document.getElementById('auditActionFilter');
action.value = 'DELETE';
fail('/api/audit?limit=100&action=DELETE');
await fetchAuditLogs();
assert.ok(text('auditError').includes('previous filter') && /as of .*\d/.test(text('auditError')), text('auditError'));
action.value = '';
fail('/api/audit?limit=100');
await fetchAuditLogs();
assert.ok(!text('auditError').includes('previous filter') && text('auditError').includes('refresh failed'), text('auditError'));
`)
}

const rangePage = `
api['/api/trends'] = { enabled: true, count: 1, trends: [{ path: '/x/t', dirName: 't', history: [] }] };
const history = (day, answer) => { api['/api/history?path=%2Fx%2Ft&start=' + encodeURIComponent(new Date(day + 'T00:00').toISOString()) +
  '&end=' + encodeURIComponent(new Date(day + 'T12:00').toISOString())] = answer; };
const apply = day => {
  document.getElementById('trendsCustomStart').value = day + 'T00:00';
  document.getElementById('trendsCustomEnd').value = day + 'T12:00';
  trendsRangeMode = 'custom';
  return applyTrendsCustomRange();
};
const chart = () => html('trends-chart-wrapper');
`

func TestFailedCustomRangeSaysTheChartIsThePreviousOne(t *testing.T) {
	runRefreshPage(t, rangePage+`
await fetchTrends();
history('2026-01-01', () => [500, { error: 'range-broke' }]);
chart();
document.getElementById('trends-chart-wrapper').innerHTML = 'preset-chart';
await apply('2026-01-01');
assert.ok(text('rangeError').includes('previous range'), text('rangeError'));
// A timed trends refresh must not turn that into an empty answer.
await fetchTrends();
assert.strictEqual(chart(), 'preset-chart');
`)
}

func TestCustomRangeBeforeTrendsIsNotAnEmptyAnswer(t *testing.T) {
	runRefreshPage(t, rangePage+`
history('2026-01-01', { history: [{ timestamp: '2026-01-01T01:00:00Z', used: 1 }, { timestamp: '2026-01-01T02:00:00Z', used: 2 }] });
const good2 = api['/api/trends'];
fail('/api/trends');
await apply('2026-01-01');
assert.ok(shown('rangeError') && text('rangeError').includes('usage trends'), text('rangeError'));
assert.ok(!chart().includes('No trend data'), chart());
// Once the trends can be loaded, the range loads them first.
api['/api/trends'] = good2;
await applyTrendsCustomRange(true);
assert.ok(!shown('rangeError') && chart().includes('<svg'), text('rangeError') + chart());
`)
}

func TestNoKoreanParticlePlaceholders(t *testing.T) {
	runPage(t, `
const bad = Object.entries(translations.ko).filter(([, v]) => /\((을|를|이|가|은|는|와|과|으)\)/.test(v));
assert.deepStrictEqual(bad, []);
`)
}

func TestNoNextStepLabelWithoutTheCatalogue(t *testing.T) {
	runRefreshPage(t, `
reasonCatalogue = null;
fail('/api/quota-reasons');
api['/api/quotas'] = [row({ quotaStatus: 'failed', quotaStatusReason: 'EnforcementFailed' })];
await fetchReasons();
await fetchQuotas();
await settle();
assert.ok(!html('attentionBody').includes('Next step') && !html('quotaTable').includes('Next step'), html('attentionBody'));
assert.ok(text('reasonsError').includes('next step'), text('reasonsError'));
`)
}

// At 375 px the notice text wraps, not the button.
func TestRetryButtonNeverWraps(t *testing.T) {
	rule := regexp.MustCompile(`\.source-error button\s*\{[^}]*\}`).FindString(dashboardHTML)
	for _, want := range []string{"flex-shrink: 0", "white-space: nowrap"} {
		if !regexp.MustCompile(want).MatchString(rule) {
			t.Errorf(".source-error button lacks %q: %q", want, rule)
		}
	}
}

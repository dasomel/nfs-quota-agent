package ui

import (
	"regexp"
	"testing"
)

// olderBrowser removes what Safari before 17.4 and Firefox ESR lack, and counts
// the timers still pending for a delay.
const olderBrowser = `
delete AbortSignal.any;
delete AbortSignal.timeout;
const timers = new Set(), realSet = setTimeout, realClear = clearTimeout;
globalThis.setTimeout = (f, ms) => { const t = realSet(() => { timers.delete(t); f(); }, ms); t.ms = ms; timers.add(t); return t; };
globalThis.clearTimeout = t => { timers.delete(t); realClear(t); };
const pending = ms => [...timers].filter(t => t.ms === ms).length;
`

func TestLoadsNeedNoNewAbortSignalAPIs(t *testing.T) {
	runRefreshPage(t, olderBrowser+`
loadTimeoutMs = 4321;
await fetchQuotas();
assert.ok(!shown('quotasError'), text('quotasError'));
assert.strictEqual(pending(4321), 0);
fail('/api/quotas');
await fetchQuotas();
assert.strictEqual(pending(4321), 0);
const signals = [];
api['/api/quotas'] = options => { signals.push(options.signal); return new Promise(() => {}); };
fetchQuotas();
retrySource('quotas');
await settle();
assert.deepStrictEqual(signals.map(s => s.aborted), [true, false]);
assert.strictEqual(pending(4321), 1);
heal('/api/quotas');
await retrySource('quotas');
assert.ok(!shown('quotasError'), text('quotasError'));
assert.strictEqual(pending(4321), 0);
const gone = new AbortController();
gone.abort();
api['/api/quotas'] = () => new Promise(() => {});
await assert.rejects(getJSON('/api/quotas', gone.signal));
assert.strictEqual(pending(4321), 0);
// Also where abort() takes no reason.
const abort = AbortController.prototype.abort;
AbortController.prototype.abort = function () { abort.call(this); };
loadTimeoutMs = 40;
api['/api/quotas'] = () => new Promise(() => {});
await fetchQuotas();
assert.ok(text('quotasError').includes('no answer in 0.04 s'), text('quotasError'));
assert.strictEqual(pending(40), 0);
`)
}

func TestDeletionLimitNeedsNoNewAbortSignalAPIs(t *testing.T) {
	runOrphanPage(t, olderBrowser+`
orphans = [orphan('a'), orphan('b'), orphan('c')];
await fetchOrphans();
const real = api['/api/orphans/delete-listed'];
const run = async (name, answer) => {
  api['/api/orphans/delete-listed'] = answer;
  await fetchOrphans();
  tick(name);
  deleteSelectedOrphans();
  await confirmDelete();
  return result().text;
};
deleteTimeoutMs = 654321;
assert.ok((await run('a', real)).startsWith('Successfully'), result().text);
assert.ok((await run('b', () => [404, new SyntaxError('x'), 'text/plain'])).includes('does not support'), result().text);
assert.strictEqual(pending(654321), 0);
deleteTimeoutMs = 20;
assert.ok((await run('c', () => new Promise(() => {}))).includes('Outcome unknown'), result().text);
assert.strictEqual(pending(20), 0);
`)
}

func TestRunEndsWithTheAnswerNotWithTheList(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b'), orphan('c')];
await fetchOrphans();
tick('a', 'b');
failures['/x/b'] = 'busy';
api['/api/orphans'] = () => new Promise(() => {});
deleteSelectedOrphans();
button('cleanupConfirmBtn').onclick();
await settle();
assert.strictEqual(panel(), 'none');
assert.ok(result().text.startsWith('Deleted 1 of 2'), result().text);
assert.ok(!button('cleanUpBtn').disabled && !button('deleteSelectedBtn').disabled);
assert.ok(!rows.includes('/x/a') && rows.includes('/x/b') && rows.includes('/x/c'), rows);
assert.strictEqual(text('orphanCount'), '2');
// The failed one is unselected too, so nothing is left to send again.
assert.deepStrictEqual(checked(), []);
deleteSelectedOrphans();
assert.strictEqual(panel(), 'none');
assert.strictEqual(sent().length, 1);
`)
}

// Without a result per path the listed rows may be gone: they wait for a list.
func TestRowsOfAnUnknownOutcomeWaitForTheList(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b')];
await fetchOrphans();
tick('a');
const list = api['/api/orphans'];
api['/api/orphans'] = () => new Promise(() => {});
api['/api/orphans/delete-listed'] = () => { throw new TypeError('Failed to fetch'); };
deleteSelectedOrphans();
button('cleanupConfirmBtn').onclick();
await settle();
assert.strictEqual(panel(), 'none');
assert.ok(!button('cleanUpBtn').disabled);
assert.strictEqual(boxes.filter(b => b.disabled).length, 1);
assert.deepStrictEqual(checked(), []);
assert.strictEqual(text('selectedCount'), '0');
deleteSelectedOrphans();
assert.strictEqual(panel(), 'none');
api['/api/orphans'] = list;
await retrySource('orphans');
assert.strictEqual(boxes.filter(b => b.disabled).length, 0);
assert.deepStrictEqual(checked(), paths('a'));
`)
}

func TestFileListNoticeStaysInTheVisibleWidth(t *testing.T) {
	for _, want := range []string{
		`\.file-list\s*\{[^}]*position: sticky;\s*left: 0;[^}]*max-width: 100cqw;`,
		`\.files-scroll\s*\{[^}]*container-type: inline-size;`,
		`(?s)<div class="table-container files-scroll">.*?id="quotaTable"`,
		`<div class="orphan-scroll files-scroll">`,
	} {
		if !regexp.MustCompile(want).MatchString(dashboardHTML) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestRowsOfThePreviousFilterAreMarkedAtOnce(t *testing.T) {
	runRefreshPage(t, `
const dim = () => document.getElementById('auditTable').dataset.superseded || '';
await fetchAuditLogs();
const action = document.getElementById('auditActionFilter'), d = later();
action.value = 'DELETE';
api['/api/audit?limit=100&action=DELETE'] = () => d.wait.then(() => [200, { entries: [], total: 0 }]);
const answered = fetchAuditLogs();
assert.ok(text('loadingLine').includes('previous filter'), text('loadingLine'));
assert.strictEqual(dim(), 'true');
d.release();
await answered;
assert.strictEqual(dim(), '');
assert.strictEqual(text('loadingLine'), '');
action.value = 'CREATE';
fail('/api/audit?limit=100&action=CREATE');
const failed = fetchAuditLogs();
assert.strictEqual(dim(), 'true');
await failed;
assert.strictEqual(dim(), '');
assert.ok(text('auditError').includes('previous filter'), text('auditError'));
// A refresh of the shown filter is not marked.
action.value = 'DELETE';
const refresh = fetchAuditLogs();
assert.strictEqual(dim(), '');
assert.strictEqual(text('loadingLine'), '');
await refresh;
`)
}

func TestChartOfThePreviousRangeIsMarkedAtOnce(t *testing.T) {
	runRefreshPage(t, rangePage+`
const dim = () => document.getElementById('trends-chart-wrapper').dataset.superseded || '';
await fetchTrends();
const d = later();
history('2026-01-01', () => d.wait.then(() => [200, { history: [] }]));
const answered = apply('2026-01-01');
assert.ok(text('loadingLine').includes('previous range'), text('loadingLine'));
assert.strictEqual(dim(), 'true');
d.release();
await answered;
assert.strictEqual(dim(), '');
assert.strictEqual(text('loadingLine'), '');
`)
}

func TestStillLoadingDoesNotMoveThePage(t *testing.T) {
	runRefreshPage(t, tableNodes+`
const find = nodes('quotaTable');
const sleep = ms => new Promise(r => setTimeout(r, ms));
await fetchQuotas();
api[filesURL('/x/one')] = files('kept-file');
await toggleFileList(openRow('/x/one'));
slowAfterMs = 20;
for (const [url, before] of [['/api/quotas', ''], ['/api/quotas', 'refresh failed']]) {
  if (before) { fail(url); await fetchQuotas(); }
  const notice = text('quotasError'), display = document.getElementById('quotasErrorBox').style.display;
  const d = later(), f = later();
  api[url] = () => d.wait.then(() => [200, []]);
  api[filesURL('/x/one')] = () => f.wait.then(() => [200, files('kept-file')]);
  const list = before ? null : loadFiles('quota', rowKey({ pvName: 'pv', path: '/x/one' }));
  const load = fetchQuotas();
  await sleep(50);
  assert.strictEqual(text('quotasError'), notice);
  assert.strictEqual(document.getElementById('quotasErrorBox').style.display, display);
  assert.ok(text('loadingLine').includes('Still loading the volume list'), text('loadingLine'));
  if (list) {
    assert.ok(text('loadingLine').includes('the file list'), text('loadingLine'));
    assert.ok(!find.list('/x/one').includes('Still loading'), find.list('/x/one'));
  }
  d.release(); f.release();
  await Promise.all([load, list]);
  await settle();
  assert.strictEqual(text('loadingLine'), '');
}
`)
	for _, want := range []string{
		`\.loading-line\s*\{[^}]*height: 2\.8em;[^}]*overflow: hidden;`,
		`<div id="loadingLine" class="loading-line" role="status"></div>`,
	} {
		if !regexp.MustCompile(want).MatchString(dashboardHTML) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestReturningToQuotasReloadsOpenFileLists(t *testing.T) {
	runRefreshPage(t, tableNodes+`
nodes('quotaTable');
await fetchQuotas();
api[filesURL('/x/one')] = files('kept-file');
await toggleFileList(openRow('/x/one'));
switchTab('audit');
await fetchQuotas();
await settle();
const before = count(filesURL('/x/one'));
switchTab('quotas');
await settle();
assert.strictEqual(count(filesURL('/x/one')), before + 1);
`)
}

func TestEqualRowsAreOrderedByIdentityNotArrival(t *testing.T) {
	runRefreshPage(t, `
const volume = p => row({ directory: p, path: '/x/' + p, pvName: 'pv-' + p, pvcName: 'claim-' + p, used: 95, quota: 100, usedPct: 95, status: 'warning' });
const order = (id, mark) => ['a', 'b', 'c'].sort((x, y) => html(id).indexOf(mark + x) - html(id).indexOf(mark + y)).join('');
for (const arrival of [['b', 'a', 'c'], ['c', 'b', 'a']]) {
  api['/api/quotas'] = arrival.map(volume);
  await fetchQuotas();
  assert.strictEqual(order('quotaTable', 'data-path="/x/'), 'abc', 'table ' + arrival);
  assert.strictEqual(order('attentionBody', 'claim-'), 'abc', 'attention ' + arrival);
}
`)
}

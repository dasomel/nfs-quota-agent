package ui

import (
	"strings"
	"testing"
)

// pagingPage adds big lists and a model of the pager buttons to the fake
// endpoints. A button is pressed by calling what its onclick calls.
const pagingPage = `
const pad = i => String(i).padStart(5, '0');
const volumes = (n, f = () => ({})) => Array.from({ length: n }, (_, i) =>
  row(Object.assign({ directory: 'v' + pad(i), path: '/x/v' + pad(i), pvName: 'pv' + pad(i) }, f(i))));
const names = (id = 'quotaTable') => [...html(id).matchAll(/class="dir-name[^"]*"[^>]*>([^<]*)</g)].map(m => m[1]);
const span = (from, to) => Array.from({ length: to - from + 1 }, (_, i) => 'v' + pad(from + i));
const go = (list, to) => goToPage({ dataset: { list, to } });
const resize = (list, size) => setPageSize({ value: String(size), dataset: { list } });
const pager = list => html('pager-' + list);
const pagerShown = list => document.getElementById('pager-' + list).style.display !== 'none';
// buttonIn parses one pager button out of markup.
const buttonIn = (markup, to) => {
  const m = markup.match(new RegExp('<button[^>]*data-to="' + to + '"[^>]*>'));
  return m && m[0];
};
const off = (list, to) => / disabled/.test(buttonIn(pager(list), to));
// nodes models the focusable controls of a pager, rebuilt when its markup is.
const controls = list => {
  const nav = document.getElementById('pager-' + list);
  let inner = '', made = [];
  Object.defineProperty(nav, 'innerHTML', { get: () => inner, set: v => {
    inner = v;
    made = [...v.matchAll(/<(button|select)[^>]*data-focus="([^"]*)"[^>]*>/g)].map(m => {
      const node = { tagName: m[1].toUpperCase(), disabled: / disabled/.test(m[0]),
        dataset: { focus: m[2], list, to: (m[0].match(/data-to="([^"]*)"/) || [])[1] },
        focus() { if (!this.disabled) document.activeElement = this; } };
      return node;
    });
  } });
  nav.contains = n => made.includes(n);
  nav.querySelectorAll = sel => sel.includes('data-focus') ? made : [];
  return to => made.find(n => n.dataset.to === to);
};
`

func runPagingPage(t *testing.T, body string) {
	t.Helper()
	runRefreshPage(t, pagingPage+body)
}

func TestQuotaRowsAreSlicedAfterFilterAndSort(t *testing.T) {
	runPagingPage(t, `
api['/api/quotas'] = volumes(130, i => ({ used: i, quotaStatus: i % 2 ? 'failed' : 'applied' }));
await fetchQuotas();
assert.deepStrictEqual(names(), span(0, 129).filter((_, i) => i % 2).concat(span(0, 129).filter((_, i) => !(i % 2))).slice(0, 50));
sortTable('used');
assert.deepStrictEqual(names(), span(0, 49));
go('quota', 'next');
assert.deepStrictEqual(names(), span(50, 99));
assert.ok(pager('quota').includes('51–100 of 130') && pager('quota').includes('Page 2 of 3'), pager('quota'));
assert.ok(!pager('quota').includes('hidden by the filter'));
toggleStateFilter('failed');
assert.strictEqual(names().length, 50);
assert.strictEqual(names()[0], 'v00001');
assert.ok(pager('quota').includes('1–50 of 65; 65 hidden by the filter') && pager('quota').includes('Page 1 of 2'), pager('quota'));
`)
}

func TestPagerStatesAtBothEndsAndPageSizeIsRemembered(t *testing.T) {
	runPagingPage(t, `
const saved = {};
localStorage.setItem = (k, v) => { saved[k] = v; };
api['/api/quotas'] = volumes(130);
await fetchQuotas();
assert.ok(off('quota', 'first') && off('quota', 'prev') && !off('quota', 'next') && !off('quota', 'last'), pager('quota'));
assert.ok(/aria-current="page"[^>]*>Page 1 of 3</.test(pager('quota')), pager('quota'));
go('quota', 'last');
assert.ok(!off('quota', 'first') && !off('quota', 'prev') && off('quota', 'next') && off('quota', 'last'), pager('quota'));
assert.deepStrictEqual(names(), span(100, 129));
go('quota', 'prev');
assert.deepStrictEqual(names(), span(50, 99));
// The first row on screen stays on screen under another size.
resize('quota', 25);
assert.strictEqual(saved.pageSize, 25);
assert.deepStrictEqual(names(), span(50, 74));
assert.ok(pager('quota').includes('Page 3 of 6') && /<option value="25" selected>/.test(pager('quota')), pager('quota'));
for (const size of [25, 50, 100, 200]) assert.ok(pager('quota').includes('<option value="' + size + '"'), String(size));
go('quota', 'first');
assert.deepStrictEqual(names(), span(0, 24));
`)
	if !strings.Contains(dashboardHTML, "localStorage.getItem('pageSize')") {
		t.Error("the page size is not read back")
	}
}

func TestShortListsHaveNoPager(t *testing.T) {
	runPagingPage(t, `
api['/api/quotas'] = volumes(25);
await fetchQuotas();
assert.ok(!pagerShown('quota'));
assert.strictEqual(names().length, 25);
`)
}

func TestAVanishedPageBecomesTheLastOneAndSaysSo(t *testing.T) {
	runPagingPage(t, `
api['/api/quotas'] = volumes(160);
await fetchQuotas();
go('quota', 'last');
api['/api/quotas'] = volumes(70);
await fetchQuotas();
assert.deepStrictEqual(names(), span(50, 69));
assert.ok(pager('quota').includes('Page 2 of 2') && pager('quota').includes('no longer exists'), pager('quota'));
assert.ok(text('pageAnnounce').includes('no longer exists') && text('pageAnnounce').includes('2 of 2'), text('pageAnnounce'));
go('quota', 'prev');
assert.ok(!pager('quota').includes('no longer exists'));
`)
}

func TestSearchFindsRowsOnOtherPagesAndReturnsToPageOne(t *testing.T) {
	runPagingPage(t, `
api['/api/quotas'] = volumes(400);
await fetchQuotas();
go('quota', 'next'); go('quota', 'next');
const search = document.getElementById('searchInput');
search.value = 'v00320'; // on page 7
search.listeners.input();
assert.deepStrictEqual(names(), ['v00320']);
assert.ok(pager('quota').includes('1–1 of 1; 399 hidden by the filter') && pager('quota').includes('Page 1 of 1'), pager('quota'));
assert.ok(text('pageAnnounce').includes('Back to page 1'), text('pageAnnounce'));
search.value = 'nowhere';
search.listeners.input();
assert.ok(html('quotaTable').includes('No volume matches') && pager('quota').includes('0–0 of 0; 400 hidden'), pager('quota'));
api['/api/quotas'] = [];
clearFilters();
await fetchQuotas();
assert.ok(html('quotaTable').includes('No quotas found') && !pagerShown('quota'));
`)
}

func TestSummariesAndExportUseEveryVolume(t *testing.T) {
	runPagingPage(t, `
let csv = '';
downloadCSV = content => { csv = content; };
api['/api/quotas'] = volumes(130, i => ({ namespace: i < 100 ? 'early' : 'late', used: 1, quota: 2,
  quotaStatus: i >= 120 ? 'failed' : 'applied' }));
await fetchQuotas();
sortTable('directory');
assert.ok(!html('quotaTable').includes('late'));
assert.strictEqual(text('okCount'), '120');
assert.strictEqual(text('failedCount'), '10');
assert.ok(html('namespace-summary-bars').includes('<strong>late</strong>'));
assert.strictEqual(text('attentionCounts'), ' (10): 10 failed, 0 exceeded, 0 warning');
document.getElementById('searchInput').value = 'early';
applyQuotaView();
exportQuotasCSV();
assert.strictEqual(csv.split('\n').length, 131);
`)
	if !strings.Contains(dashboardHTML, `id="exportNote" data-i18n="exportNote"`) {
		t.Error("nothing says what the export covers")
	}
}

func TestExpandedRowAndFocusSurviveARefreshOnPageTwo(t *testing.T) {
	runRefreshPage(t, pagingPage+tableNodes+`
const find = nodes('quotaTable');
api['/api/files?path=%2Fx%2Fv00060'] = files('kept-file');
api['/api/quotas'] = volumes(130);
await fetchQuotas();
go('quota', 'next');
await toggleFileList(openRow('/x/v00060', 'pv00060', 10));
find('focus', '/x/v00060"').focus();
api['/api/quotas'] = volumes(130, i => ({ usedStr: '9 B' }));
await fetchQuotas();
await settle();
assert.deepStrictEqual(names(), span(50, 99));
assert.ok(html('quotaTable').includes('kept-file'), 'expansion lost');
assert.strictEqual(document.activeElement, find('focus', '/x/v00060"'));
// The row moves to another page: the page stays, the row stays expanded.
api['/api/quotas'] = volumes(130, i => ({ usedPct: i === 60 ? 99 : 1, status: i === 60 ? 'warning' : 'ok' }));
await fetchQuotas();
assert.deepStrictEqual(names().length, 50);
assert.ok(!names().includes('v00060'));
assert.ok(document.activeElement !== document.body && document.activeElement.tagName !== 'BODY');
go('quota', 'first');
await settle();
assert.ok(html('quotaTable').includes('v00060') && html('quotaTable').includes('kept-file'), 'not open when reached');
`)
}

func TestFocusStaysOnThePagerAndNeverFallsToBody(t *testing.T) {
	runPagingPage(t, `
const button = controls('quota');
api['/api/quotas'] = volumes(130);
await fetchQuotas();
const press = to => { button(to).focus(); goToPage(button(to)); return document.activeElement; };
assert.strictEqual(press('next'), button('next'));
assert.strictEqual(press('next'), button('prev'), 'next is disabled on the last page');
assert.strictEqual(press('first'), button('next'), 'first is disabled on the first page');
assert.strictEqual(press('last'), button('prev'));
assert.strictEqual(press('prev'), button('prev'));
assert.strictEqual(press('prev'), button('next'));
// A refresh that changes the counts keeps the keyboard on the same button.
button('next').focus();
api['/api/quotas'] = volumes(131);
await fetchQuotas();
assert.strictEqual(document.activeElement, button('next'));
// The pager goes away with the long list.
api['/api/quotas'] = volumes(3);
await fetchQuotas();
assert.strictEqual(document.activeElement, document.getElementById('quotasTitle'));
`)
}

func TestOnlyPageChangesAreAnnounced(t *testing.T) {
	runPagingPage(t, `
const region = document.getElementById('pageAnnounce');
let writes = 0, said = '';
Object.defineProperty(region, 'textContent', { get: () => said, set: v => { writes++; said = v; } });
api['/api/quotas'] = volumes(130);
await fetchQuotas();
api['/api/quotas'] = volumes(131);
await fetchQuotas();
assert.strictEqual(writes, 0, said);
go('quota', 'next');
assert.strictEqual(writes, 1);
assert.ok(said.includes('Directory Quotas') && said.includes('Page 2 of 3'), said);
await fetchQuotas();
assert.strictEqual(writes, 1, said);
assert.ok(!/role="status"|aria-live/.test(pager('quota')));
`)
}

const manyOrphans = `
const span2 = (from, to) => Array.from({ length: to - from + 1 }, (_, i) => 'o' + String(from + i).padStart(3, '0'));
const load = async n => { orphans = span2(0, n - 1).map(name => orphan(name)); await fetchOrphans(); };
const go = (list, to) => goToPage({ dataset: { list, to } });
const sortByPath = () => sortOrphans('dirName');
`

func TestOrphanSelectionSpansPagesAndDeletesOnlyWhatIsListed(t *testing.T) {
	runOrphanPage(t, manyOrphans+`
await load(120);
sortByPath();
assert.strictEqual(boxes.length, 50);
tick('o001', 'o002');
go('orphan', 'next');
assert.strictEqual(text('selectedCount'), '2');
assert.strictEqual(text('orphanSelectionInfo'), '2 selected, 2 not on this page');
assert.strictEqual(document.getElementById('deleteSelectedBtn').style.display, '');
tick('o060');
assert.strictEqual(text('orphanSelectionInfo'), '3 selected, 2 not on this page');
// Select all acts on the page it is on.
const all = document.getElementById('selectAllOrphans');
all.checked = true;
toggleSelectAll(all);
assert.strictEqual(text('selectedCount'), '52');
all.checked = false;
toggleSelectAll(all);
assert.strictEqual(text('selectedCount'), '2');
tick('o060');
go('orphan', 'last');
await fetchOrphans();
await deleteSelectedOrphans();
assert.deepStrictEqual(listed().map(i => i.split(' ')[0]), paths('o001', 'o002', 'o060'));
assert.ok(text('cleanupConfirmMessage').includes('3'));
await confirmDelete();
assert.strictEqual(sent().length, 1);
assert.deepStrictEqual(sent()[0].body.paths, paths('o001', 'o002', 'o060'));
`)
	if !strings.Contains(dashboardHTML, `selectAllLabel: "Select all deletable directories on this page"`) {
		t.Error("select all does not say that it acts on the page")
	}
}

func TestOrphanRowsWithAnUnknownOutcomeStayDisabledOnAnyPage(t *testing.T) {
	runOrphanPage(t, manyOrphans+`
await load(120);
sortByPath();
go('orphan', 'next');
tick('o070');
api['/api/orphans/delete-listed'] = () => { throw new TypeError('Failed to fetch'); };
const list = api['/api/orphans'];
await deleteSelectedOrphans();
api['/api/orphans'] = () => [500, { error: 'down' }];
await confirmDelete();
go('orphan', 'first');
assert.strictEqual(boxes.filter(b => b.disabled).length, 0);
go('orphan', 'next');
assert.strictEqual(boxes.filter(b => b.disabled).length, 1);
assert.strictEqual(text('selectedCount'), '0');
assert.strictEqual(document.getElementById('deleteSelectedBtn').style.display, 'none');
assert.ok(document.activeElement.dataset === undefined || document.activeElement.dataset.destructive === undefined);
`)
}

func TestCleanUpStillPreviewsEveryEligibleOrphan(t *testing.T) {
	runOrphanPage(t, manyOrphans+`
await load(120);
await showCleanupConfirmPanel();
assert.strictEqual(listed().length, 120);
`)
}

func TestOtherLongTablesArePaged(t *testing.T) {
	runPagingPage(t, `
const many = f => Array.from({ length: 60 }, (_, i) => f('n' + pad(i), i));
api['/api/trends'] = { enabled: true, count: 60, trends: many(n => ({ dirName: n, path: '/x/' + n, currentStr: '1 B', trend: 'flat' })) };
api['/api/policies'] = { count: 60, policies: many(n => ({ namespace: n })) };
api['/api/violations'] = { count: 60, violations: many(n => ({ namespace: n, pvcName: n, pvName: n })) };
api['/api/quota-policies'] = { count: 60, items: many(n => ({ metadata: { name: n, namespace: 'ns' } })) };
await fetchTrends(); await fetchPolicies(); await fetchQuotaPolicies();
for (const [list, table] of [['trend', 'trendTable'], ['policy', 'policyTable'], ['violation', 'violationTable'], ['quotaPolicy', 'quotaPolicyTable']]) {
  const seen = () => new Set(html(table).match(/n000\d\d/g)).size;
  assert.strictEqual(seen(), 50, list);
  assert.ok(pagerShown(list) && pager(list).includes('1–50 of 60'), list + pager(list));
  go(list, 'next');
  assert.strictEqual(seen(), 10, list);
  assert.ok(html(table).includes('n00059'), list);
}
`)
}

func TestAttentionListRendersOnePageAndCountsEverything(t *testing.T) {
	runPagingPage(t, `
api['/api/quotas'] = volumes(130, () => ({ quotaStatus: 'failed' }));
await fetchQuotas();
const items = () => (html('attentionBody').match(/<li /g) || []).length;
assert.strictEqual(items(), 50);
assert.ok(!pagerShown('attention'));
assert.strictEqual(text('attentionCounts'), ' (130): 130 failed, 0 exceeded, 0 warning');
toggleAttention();
assert.strictEqual(items(), 50);
assert.ok(pagerShown('attention') && pager('attention').includes('1–50 of 130'), pager('attention'));
go('attention', 'last');
assert.strictEqual(items(), 30);
toggleAttention();
assert.strictEqual(items(), 50);
assert.ok(!pagerShown('attention') && html('attentionBody').includes('pv00000'));
`)
}

func TestFileListsArePaged(t *testing.T) {
	runRefreshPage(t, pagingPage+tableNodes+`
const find = nodes('quotaTable');
api['/api/files?path=%2Fx%2Fone'] = files(...Array.from({ length: 120 }, (_, i) => 'f' + pad(i)));
await fetchQuotas();
await toggleFileList(openRow('/x/one'));
const list = () => find.list('/x/one');
const seen = () => (list().match(/class="file-item"/g) || []).length;
assert.strictEqual(seen(), 50);
assert.ok(list().includes('1–50 of 120') && list().includes('Page 1 of 3'), list().slice(0, 600));
const key = JSON.stringify(['pv', '/x/one']);
find('scroll', '/x/one').scrollTop = 40;
goToPage({ dataset: { list: 'files', kind: 'quota', key, to: 'last' } });
assert.strictEqual(seen(), 20);
assert.ok(list().includes('f00119'));
assert.strictEqual(find('scroll', '/x/one').scrollTop, 0);
find('scroll', '/x/one').scrollTop = 30;
api['/api/quotas'] = [row({ directory: 'one', path: '/x/one', usedStr: '9 B' })];
await fetchQuotas();
await settle();
assert.strictEqual(seen(), 20);
assert.strictEqual(find('scroll', '/x/one').scrollTop, 30);
`)
}

func TestAuditSaysWhatItsBoundIs(t *testing.T) {
	runRefreshPage(t, `
const entries = n => Array.from({ length: n }, () => ({ timestamp: '2026-01-01T00:00:00Z', action: 'CREATE', success: true }));
api['/api/audit?limit=100'] = { entries: entries(100), total: 100 };
await fetchAuditLogs();
assert.strictEqual(text('auditCount'), '100 latest entries (the limit); older entries may exist');
api['/api/audit?limit=100'] = { entries: entries(7), total: 7 };
await fetchAuditLogs();
assert.strictEqual(text('auditCount'), '7 entries (all that match)');
`)
}

func TestPagingTextIsInBothLanguagesAndNamed(t *testing.T) {
	runPagingPage(t, `
api['/api/quotas'] = volumes(130);
await fetchQuotas();
const keys = ['pagerLabel', 'pageFirst', 'pagePrev', 'pageNext', 'pageLast', 'pageSizeLabel', 'pageOf', 'pageRange', 'pageHidden',
  'pageReset', 'pageMoved', 'selectionCount', 'exportNote', 'auditLatest', 'auditAll', 'selectAllLabel'];
for (const k of keys) {
  assert.ok(translations.en[k] && translations.ko[k], k);
  assert.notStrictEqual(translations.en[k], translations.ko[k], k);
}
const nav = document.getElementById('pager-quota');
for (const lang of ['en', 'ko']) {
  currentLang = lang;
  applyQuotaView();
  assert.ok(nav.getAttribute('aria-label').includes(translations[lang].tableTitleQuotas), lang);
  for (const [to, k] of [['first', 'pageFirst'], ['prev', 'pagePrev'], ['next', 'pageNext'], ['last', 'pageLast']]) {
    assert.ok(buttonIn(pager('quota'), to).includes('aria-label="' + translations[lang][k] + '"'), lang + to);
  }
  assert.ok(new RegExp('<label[^>]*>' + translations[lang].pageSizeLabel + ' <select').test(pager('quota')), lang);
}
`)
}

// The markup of a refresh follows the page size, not the number of volumes.
func TestMarkupIsBoundedByThePageNotTheList(t *testing.T) {
	runPagingPage(t, `
const measure = async n => {
  api['/api/quotas'] = volumes(n, i => ({ quotaStatus: i % 3 ? 'applied' : 'failed' }));
  await fetchQuotas();
  return [...elements.values()].reduce((sum, el) => sum + el.innerHTML.length, 0);
};
const small = await measure(200), large = await measure(20000);
assert.ok(large < small * 1.05, small + ' -> ' + large);
assert.strictEqual(names().length, 50);
assert.strictEqual((html('attentionBody').match(/<li /g) || []).length, 50);
`)
}

func TestFocusStaysOnAFileListPager(t *testing.T) {
	runRefreshPage(t, pagingPage+tableNodes+`
const find = nodes('quotaTable');
api['/api/files?path=%2Fx%2Fone'] = files(...Array.from({ length: 60 }, (_, i) => 'f' + pad(i)));
await fetchQuotas();
await toggleFileList(openRow('/x/one'));
const key = JSON.stringify(['pv', '/x/one']);
const list = find('scroll', '/x/one');
let inner = list.innerHTML, made = [];
const build = v => [...v.matchAll(/<button[^>]*data-focus="([^"]*)"[^>]*>/g)].map(m => ({ tagName: 'BUTTON',
  disabled: / disabled/.test(m[0]), dataset: { focus: unesc(m[1]) }, focus() { if (!this.disabled) document.activeElement = this; } }));
made = build(inner);
Object.defineProperty(list, 'innerHTML', { get: () => inner, set: v => { inner = v; made = build(v); } });
list.contains = n => made.includes(n);
list.querySelectorAll = () => made;
list.focus = () => { document.activeElement = list; };
const button = to => made.find(n => n.dataset.focus.endsWith(':' + to));
button('next').focus();
goToPage({ dataset: { list: 'files', kind: 'quota', key, to: 'next' } });
assert.strictEqual(document.activeElement, button('prev'), 'next is disabled on the last page');
goToPage({ dataset: { list: 'files', kind: 'quota', key, to: 'prev' } });
assert.strictEqual(document.activeElement, button('next'));
`)
}

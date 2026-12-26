package ui

import (
	"os"
	"regexp"
	"strconv"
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
const controls = (id, list = id) => {
  const nav = document.getElementById('pager-' + id);
  let inner = '', made = [];
  Object.defineProperty(nav, 'innerHTML', { get: () => inner, set: v => {
    inner = v;
    made = [...v.matchAll(/<(button|select)[^>]*data-focus="([^"]*)"[^>]*>/g)].map(m => {
      const node = { tagName: m[1].toUpperCase(), disabled: / disabled/.test(m[0]),
        dataset: { focus: m[2], list, to: (m[0].match(/data-to="([^"]*)"/) || [])[1] },
        focus() { if (!this.disabled) document.activeElement = this; },
        scrollIntoView(o) { this.scrolled = o; } };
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
assert.ok(/aria-current="page"[^>]*><span class="pager-page-full">Page 1 of 3</.test(pager('quota')), pager('quota'));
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
assert.ok(pager('quota').includes('1–1 of 1; 399 hidden by the filter') && !pager('quota').includes('<button'), pager('quota'));
assert.ok(text('pageAnnounce').includes('Back to page 1'), text('pageAnnounce'));
search.value = 'nowhere';
search.listeners.input();
assert.ok(html('quotaTable').includes('No volume matches'));
assert.ok(!pagerShown('quota') && !pagerShown('quota-top'), pager('quota'));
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
const button = controls('quota-top', 'quota');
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
const slow = later();
api['/api/orphans'] = () => slow.wait.then(() => [500, { error: 'down' }]);
await confirmDelete();
go('orphan', 'first');
assert.strictEqual(boxes.filter(b => b.disabled).length, 0);
go('orphan', 'next');
assert.strictEqual(boxes.filter(b => b.disabled).length, 1);
assert.strictEqual(text('selectedCount'), '0');
assert.strictEqual(document.getElementById('deleteSelectedBtn').style.display, 'none');
assert.ok(document.activeElement.dataset === undefined || document.activeElement.dataset.destructive === undefined);
// Once that refresh fails, nothing on any page can be picked.
slow.release();
await settle();
assert.ok(boxes.length === 50 && boxes.every(b => b.disabled));
go('orphan', 'first');
assert.ok(boxes.every(b => b.disabled));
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
assert.ok(!pagerShown('attention') && !pagerShown('attention-top') && html('attentionBody').includes('pv00000'));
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
const key = rowKey({ pvName: 'pv', path: '/x/one' });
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
assert.strictEqual(text('auditCount'), '7 entries (all that match in the current log file; earlier entries may be in rotated files)');
// The server counts the lines of the file it could not parse; they are not shown.
api['/api/audit?limit=100'] = { entries: entries(7), total: 7, skipped: 3 };
await fetchAuditLogs();
assert.ok(text('auditCount').endsWith('rotated files). 3 lines in the current log file could not be read (not limited to this filter).'), text('auditCount'));
api['/api/audit?limit=100'] = { entries: entries(100), total: 100, skipped: 1 };
await fetchAuditLogs();
assert.ok(text('auditCount').startsWith('100 latest') && text('auditCount').endsWith('. 1 line in the current log file could not be read (not limited to this filter).'), text('auditCount'));
currentLang = 'ko';
await fetchAuditLogs();
assert.ok(text('auditCount').endsWith('현재 로그 파일의 1줄은 읽지 못했습니다(이 필터에 한정되지 않음).'), text('auditCount'));
`)
}

func TestPagingTextIsInBothLanguagesAndNamed(t *testing.T) {
	runPagingPage(t, `
api['/api/quotas'] = volumes(130);
await fetchQuotas();
const keys = ['pagerLabel', 'pageFirst', 'pagePrev', 'pageNext', 'pageLast', 'pageSizeLabel', 'pageOf', 'pageRange', 'pageHidden',
  'pageReset', 'pageMoved', 'selectionCount', 'exportNote', 'auditLatest', 'auditAll', 'selectAllLabel',
  'pagerTopLabel', 'auditSkipped', 'selectionLocked', 'rowMoved'];
// The interface says 디렉토리.
for (const k of keys) assert.ok(!(translations.ko[k] || '').includes('디렉터리'), k);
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
  assert.ok(new RegExp('<label><span class="pager-size-text">' + translations[lang].pageSizeLabel + '</span> <select').test(pager('quota')), lang);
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
const key = rowKey({ pvName: 'pv', path: '/x/one' });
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

func TestThereIsAPagerAboveAndBelowEveryList(t *testing.T) {
	runPagingPage(t, `
api['/api/quotas'] = volumes(130);
await fetchQuotas();
assert.ok(pagerShown('quota-top'));
go('quota', 'next');
for (const id of ['quota', 'quota-top']) assert.ok(pager(id).includes('51–100 of 130') && pager(id).includes('Page 2 of 3'), id + pager(id));
const name = id => document.getElementById('pager-' + id).getAttribute('aria-label');
assert.ok(name('quota-top').includes('top') && name('quota').includes('bottom'), name('quota-top') + name('quota'));
assert.ok(name('quota-top').includes('Directory Quotas') && name('quota').includes('Directory Quotas'));
`)
	for list, body := range map[string]string{"attention": "attentionBody", "quota": "quotaTable", "orphan": "orphanTable",
		"trend": "trendTable", "policy": "policyTable", "violation": "violationTable", "quotaPolicy": "quotaPolicyTable"} {
		top := strings.Index(dashboardHTML, `id="pager-`+list+`-top"`)
		at, bottom := strings.Index(dashboardHTML, `id="`+body+`"`), strings.Index(dashboardHTML, `id="pager-`+list+`"`)
		if top < 0 || top > at || bottom < at {
			t.Errorf("%s: pagers are not above and below the list (%d %d %d)", list, top, at, bottom)
		}
	}
}

func TestAPageChangeShowsTheStartOfTheListAndKeepsFocus(t *testing.T) {
	runPagingPage(t, `
const above = controls('quota-top', 'quota'), below = controls('quota');
const heading = document.getElementById('quotasTitle');
api['/api/quotas'] = volumes(130);
await fetchQuotas();
assert.strictEqual(heading.scrolled, undefined);
heading.scrolled = undefined;
above('next').focus();
goToPage(above('next'));
assert.deepStrictEqual(heading.scrolled, { block: 'start', behavior: 'instant' });
assert.strictEqual(document.activeElement, above('next'), 'the same control of the same pager');
assert.deepStrictEqual(above('next').scrolled, { block: 'nearest', behavior: 'instant' });
goToPage(above('first'));
assert.strictEqual(document.activeElement, above('next'), 'first is disabled on page 1');
above('last').focus();
goToPage(above('last'));
assert.strictEqual(document.activeElement, above('prev'), 'last is disabled on the last page');
heading.scrolled = undefined;
api['/api/quotas'] = volumes(140);
await fetchQuotas();
assert.strictEqual(heading.scrolled, undefined, 'a refresh does not scroll');
// Fewer rows leave one page and no buttons: the size control takes over.
above('first').focus();
api['/api/quotas'] = volumes(40);
await fetchQuotas();
assert.ok(document.activeElement.tagName === 'SELECT', document.activeElement.tagName);
`)
}

func TestAPageSizeChangeKeepsTheFirstVisibleRowInView(t *testing.T) {
	runPagingPage(t, `
// Rows 40px high; the viewport starts at row "seen" of the page.
let seen = 0, scrolledRow;
const table = document.getElementById('quotaTable');
Object.defineProperty(table, 'children', { get: () => names().map((name, i) => ({ name,
  getBoundingClientRect: () => ({ top: (i - seen) * 40, bottom: (i - seen + 1) * 40 }),
  scrollIntoView: o => { scrolledRow = name; assert.strictEqual(o.block, 'start'); } })) });
api['/api/quotas'] = volumes(400);
await fetchQuotas();
const heading = document.getElementById('quotasTitle');
seen = 38;
resize('quota', 25);
// The page holds the first row in view; it shows from its start, with its pager.
assert.deepStrictEqual(names(), span(25, 49));
assert.ok(heading.scrolled && scrolledRow === undefined, 'a row further down would scroll the pager out');
seen = 0;
resize('quota', 100);
assert.deepStrictEqual(names(), span(0, 99));
// Every row is above the viewport: the last one seen counts, not the first.
seen = 500;
resize('quota', 25);
assert.deepStrictEqual(names(), span(75, 99));
assert.strictEqual(scrolledRow, undefined);
`)
}

func TestASinglePageHasNoDeadButtons(t *testing.T) {
	runPagingPage(t, `
api['/api/quotas'] = volumes(40);
await fetchQuotas();
for (const id of ['quota', 'quota-top']) {
  assert.ok(pager(id).includes('1–40 of 40') && pager(id).includes('<select'), pager(id));
  assert.ok(!pager(id).includes('<button') && !pager(id).includes('Page 1 of 1'), pager(id));
}
document.getElementById('searchInput').value = 'v0000';
applyQuotaView();
assert.ok(pagerShown('quota') && pager('quota').includes('1–10 of 10; 30 hidden') && !pager('quota').includes('<button'), pager('quota'));
document.getElementById('searchInput').value = 'nowhere';
applyQuotaView();
assert.ok(!pagerShown('quota') && !pagerShown('quota-top'));
`)
}

func TestExpandingTheAttentionListShowsItsPagerAtOnce(t *testing.T) {
	runPagingPage(t, `
api['/api/quotas'] = volumes(30, () => ({ quotaStatus: 'failed' }));
await fetchQuotas();
assert.ok(!pagerShown('attention'));
toggleAttention();
assert.ok(pagerShown('attention') && pager('attention').includes('1–30 of 30'), pager('attention'));
toggleAttention();
assert.ok(!pagerShown('attention') && !pagerShown('attention-top'), pager('attention'));
`)
}

func TestThePagerFitsNarrowScreensAndStaysWithAFileList(t *testing.T) {
	runPagingPage(t, `
api['/api/quotas'] = volumes(130);
await fetchQuotas();
assert.ok(/<span class="pager-buttons"><button[^>]*data-to="first"[\s\S]*data-to="last"[^>]*>[\s\S]*?<\/button><\/span>/.test(pager('quota')), pager('quota'));
assert.ok(pager('quota').startsWith('<span class="pager-range">'), pager('quota'));
`)
	_, narrow, ok := strings.Cut(dashboardHTML, "@media (max-width: 480px) {")
	narrow, _, _ = strings.Cut(narrow, "</style>")
	for _, rule := range []string{`\.pager-range \{[^}]*flex-basis: 100%`, `\.pager-size-text \{[^}]*position: absolute`} {
		if !ok || !regexp.MustCompile(rule).MatchString(narrow) {
			t.Errorf("no narrow layout rule %s", rule)
		}
	}
	for _, rule := range []string{`\.pager-buttons \{[^}]*flex-wrap: nowrap`, `\.file-list \.pager \{[^}]*position: sticky; top: 0;[^}]*background:`} {
		if !regexp.MustCompile(rule).MatchString(dashboardHTML) {
			t.Errorf("no rule %s", rule)
		}
	}
}

func TestAnExpandedRowKeepsItsFileListScrollAcrossPages(t *testing.T) {
	runRefreshPage(t, pagingPage+tableNodes+`
const find = nodes('quotaTable');
api['/api/files?path=%2Fx%2Fv00010'] = files('kept-file');
api['/api/quotas'] = volumes(130);
await fetchQuotas();
await toggleFileList(openRow('/x/v00010', 'pv00010', 10));
find('scroll', '/x/v00010').scrollTop = 40;
go('quota', 'next');
go('quota', 'next');
go('quota', 'first');
assert.strictEqual(find('scroll', '/x/v00010').scrollTop, 40);
`)
}

func TestAFocusedRowMovingToAnotherPageIsAnnouncedOnce(t *testing.T) {
	runRefreshPage(t, pagingPage+tableNodes+`
const find = nodes('quotaTable');
const region = document.getElementById('pageAnnounce');
let said = [], now = '';
Object.defineProperty(region, 'textContent', { get: () => now, set: v => { now = v; said.push(v); } });
api['/api/quotas'] = volumes(130);
await fetchQuotas();
find('focus', '/x/v00010"]').focus();
const moved = i => volumes(130, j => ({ usedPct: j === i ? 99 : 1, status: j === i ? 'warning' : 'ok' }));
api['/api/quotas'] = volumes(130, () => ({ usedStr: '9 B', usedPct: 1 }));
await fetchQuotas();
assert.deepStrictEqual(said, []);
// Another row moves: nothing the operator focused did.
api['/api/quotas'] = moved(100);
await fetchQuotas();
assert.deepStrictEqual(said, []);
find('focus', '/x/v00001"]').focus();
// 51 rows turn to warning and push the focused one to page 2.
api['/api/quotas'] = volumes(130, j => ({ usedPct: 1, status: j >= 50 && j < 101 ? 'warning' : 'ok' }));
await fetchQuotas();
assert.ok(!names().includes('v00001'), 'the page does not follow the row');
assert.strictEqual(said.length, 1, said.join('|'));
assert.ok(said[0].includes('v00001') && said[0].includes('another page'), said[0]);
await fetchQuotas();
assert.strictEqual(said.length, 1);
`)
}

func TestSelectionIsLockedWhileAConfirmationIsOpen(t *testing.T) {
	runOrphanPage(t, manyOrphans+`
await load(120);
sortByPath();
tick('o001');
await deleteSelectedOrphans();
const all = document.getElementById('selectAllOrphans');
const notice = () => document.getElementById('orphanLockNotice').style.display;
const locked = () => boxes.every(b => b.disabled) && all.disabled;
assert.ok(locked() && notice() === '');
assert.strictEqual(boxes.find(b => b.dataset.path === '/x/o001').checked, true);
assert.ok(html('orphanTable').includes('aria-describedby="orphanLockNotice"'));
assert.strictEqual(all.getAttribute('aria-describedby'), 'orphanLockNotice');
go('orphan', 'next');
assert.ok(locked(), 'locked on every page');
assert.strictEqual(listed().length, 1);
assert.strictEqual(text('selectedCount'), '1');
// A directory that vanishes meanwhile does not change what the trigger says.
orphans = orphans.filter(o => o.dirName !== 'o001');
await fetchOrphans();
assert.strictEqual(text('selectedCount'), '1');
assert.strictEqual(document.getElementById('deleteSelectedBtn').style.display, '');
hideCleanupConfirmPanel();
assert.ok(boxes.every(b => !b.disabled) && !all.disabled && notice() === 'none');
assert.strictEqual(all.getAttribute('aria-describedby'), null);
assert.strictEqual(text('selectedCount'), '0');
tick('o060');
await deleteSelectedOrphans();
assert.ok(locked());
await confirmDelete();
assert.ok(boxes.every(b => !b.disabled) && !all.disabled && notice() === 'none');
`)
}

func TestBothSelectionNumbersAreTheSnapshotsWhileConfirming(t *testing.T) {
	runOrphanPage(t, manyOrphans+`
await load(120);
sortByPath();
tick('o001', 'o002');
await deleteSelectedOrphans();
assert.strictEqual(text('orphanSelectionInfo'), '2 selected, 0 not on this page');
orphans = orphans.filter(o => o.dirName !== 'o001');
await fetchOrphans();
assert.strictEqual(text('selectedCount'), '2');
assert.strictEqual(text('orphanSelectionInfo'), '2 selected, 1 not on this page');
go('orphan', 'next');
assert.strictEqual(text('orphanSelectionInfo'), '2 selected, 2 not on this page');
hideCleanupConfirmPanel();
assert.strictEqual(text('selectedCount'), '1');
assert.strictEqual(text('orphanSelectionInfo'), '1 selected, 1 not on this page');
assert.ok(text('orphanSelectionNotice').includes('/x/o001'), text('orphanSelectionNotice'));
// The Clean Up panel freezes the selection as it was, not its own list.
await showCleanupConfirmPanel();
assert.strictEqual(text('selectedCount'), '1');
assert.strictEqual(text('orphanSelectionInfo'), '1 selected, 1 not on this page');
`)
}

func TestAVanishedSelectionOnAnotherPageIsDroppedAndReported(t *testing.T) {
	runOrphanPage(t, manyOrphans+`
await load(120);
sortByPath();
tick('o001', 'o002');
go('orphan', 'next');
orphans = orphans.filter(o => o.dirName !== 'o001');
await fetchOrphans();
assert.strictEqual(text('selectedCount'), '1');
assert.ok(text('orphanSelectionNotice').includes('/x/o001'), text('orphanSelectionNotice'));
`)
}

func TestTheHeaderBoxIsCheckedOnlyWhenThePageIs(t *testing.T) {
	runOrphanPage(t, manyOrphans+`
await load(120);
sortByPath();
const all = document.getElementById('selectAllOrphans');
assert.ok(!all.checked && !all.indeterminate);
tick('o001');
assert.ok(!all.checked && all.indeterminate);
all.checked = true;
toggleSelectAll(all);
assert.ok(all.checked && !all.indeterminate);
go('orphan', 'next');
assert.ok(!all.checked && !all.indeterminate, 'another page has nothing selected');
`)
}

func TestAFileListPageSizeChangeKeepsTheFirstVisibleFileInView(t *testing.T) {
	runRefreshPage(t, pagingPage+tableNodes+`
const find = nodes('quotaTable');
api['/api/files?path=%2Fx%2Fone'] = files(...Array.from({ length: 120 }, (_, i) => 'f' + pad(i)));
await fetchQuotas();
await toggleFileList(openRow('/x/one'));
let brought;
const table = document.getElementById('quotaTable'), query = table.querySelectorAll;
// The sticky pager ends at 50px; the first 38 files are scrolled under it.
table.querySelectorAll = sel => query(sel).map(node => Object.assign(node, {
  querySelector: () => ({ getBoundingClientRect: () => ({ bottom: 50 }) }),
  querySelectorAll: s => s !== '.file-item' ? [] : [...node.innerHTML.matchAll(/<span>(f\d+)<\/span>/g)].map((m, i) => ({
    getBoundingClientRect: () => ({ bottom: 50 + (i - 37) * 20 }), scrollIntoView: o => { brought = [m[1], o.block]; } })) }));
setPageSize({ value: '25', dataset: { list: 'files', kind: 'quota', key: rowKey({ pvName: 'pv', path: '/x/one' }) } });
assert.deepStrictEqual(brought, ['f00038', 'nearest']);
`)
}

func TestTheLowerPagerHandsTheKeyboardToTheUpperOne(t *testing.T) {
	runPagingPage(t, `
const above = controls('quota-top', 'quota'), below = controls('quota');
const heading = document.getElementById('quotasTitle');
api['/api/quotas'] = volumes(400);
await fetchQuotas();
const check = (control, label) => {
  assert.strictEqual(document.activeElement, control(), label);
  assert.ok(document.activeElement.dataset.destructive === undefined && document.activeElement.tagName !== 'BODY', label);
  assert.deepStrictEqual(heading.scrolled, { block: 'start', behavior: 'instant' }, label);
  assert.deepStrictEqual(document.activeElement.scrolled, { block: 'nearest', behavior: 'instant' }, label);
};
const press = (to, expected) => {
  heading.scrolled = undefined;
  below(to).focus();
  goToPage(below(to));
  check(() => above(expected), to + ' -> ' + expected);
};
for (let i = 0; i < 5; i++) press('next', 'next');
press('prev', 'prev');
press('last', 'prev'); // last is disabled on the last page
press('first', 'next');
heading.scrolled = undefined;
const select = below(undefined);
select.focus();
select.value = '100';
setPageSize(select);
check(() => above(undefined), 'size');
assert.strictEqual(document.activeElement.tagName, 'SELECT');
`)
}

func TestAnIdenticalMessageIsSaidAgain(t *testing.T) {
	runRefreshPage(t, pagingPage+tableNodes+`
const find = nodes('quotaTable');
const region = document.getElementById('pageAnnounce');
let said = [], now = '';
Object.defineProperty(region, 'textContent', { get: () => now, set: v => { now = v; said.push(v); } });
const calm = () => volumes(130, () => ({ usedPct: 1 }));
const away = () => volumes(130, j => ({ usedPct: 1, status: j >= 50 && j < 101 ? 'warning' : 'ok' }));
const move = async () => {
  api['/api/quotas'] = calm();
  await fetchQuotas();
  find('focus', '/x/v00001"]').focus();
  api['/api/quotas'] = away();
  await fetchQuotas();
  await settle();
};
await move();
assert.strictEqual(said.length, 1, said.join('|'));
const first = said[0];
await move();
assert.deepStrictEqual(said, [first, '', first]);
await fetchQuotas();
await settle();
assert.strictEqual(said.length, 3, 'a routine refresh says nothing');
// A newer message is not overwritten by one still waiting.
go('quota', 'next');
go('quota', 'next');
const last = now;
go('quota', 'next');
go('quota', 'first');
await settle();
assert.ok(now.includes('Page 1 of 3') && now !== last, now);
`)
}

func TestAMovedRowLeavesTheKeyboardOnTheUpperPager(t *testing.T) {
	runRefreshPage(t, pagingPage+tableNodes+`
const find = nodes('quotaTable');
const above = controls('quota-top', 'quota');
api['/api/quotas'] = volumes(130, () => ({ usedPct: 1 }));
await fetchQuotas();
find('focus', '/x/v00001"]').focus();
api['/api/quotas'] = volumes(130, j => ({ usedPct: 1, status: j >= 50 && j < 101 ? 'warning' : 'ok' }));
await fetchQuotas();
assert.ok(!names().includes('v00001'));
assert.strictEqual(document.activeElement, above('next'));
`)
}

func TestTheNarrowPagerShortensThePageText(t *testing.T) {
	runPagingPage(t, `
api['/api/quotas'] = volumes(130);
await fetchQuotas();
for (const lang of ['en', 'ko']) {
  currentLang = lang;
  applyQuotaView();
  const full = fillMessage('pageOf', { page: 1, pages: 3 });
  assert.ok(pager('quota').includes('<span aria-current="page"><span class="pager-page-full">' + full +
    '</span><span class="pager-page-short" aria-hidden="true">1 / 3</span></span>'), pager('quota'));
}
`)
	wide, narrow, ok := strings.Cut(dashboardHTML, "@media (max-width: 480px) {")
	narrow, _, _ = strings.Cut(narrow, "</style>")
	if !ok || !strings.Contains(wide, ".pager-page-short { display: none; }") {
		t.Error("the short page text shows on wide screens")
	}
	for _, rule := range []string{`\.pager-page-short \{[^}]*display: inline`, `\.pager-page-full, \.pager-size-text \{[^}]*position: absolute`} {
		if !regexp.MustCompile(rule).MatchString(narrow) {
			t.Errorf("no narrow layout rule %s", rule)
		}
	}
}

const namespacePage = `
const namespaces = n => volumes(n, i => ({ namespace: 'ns' + pad(i), used: n - i, quota: 2 * n }));
const bars = () => [...html('namespace-summary-bars').matchAll(/<strong>(ns\d+)<\/strong>/g)].map(m => m[1]);
const ns = (from, to) => Array.from({ length: to - from + 1 }, (_, i) => 'ns' + pad(from + i));
`

// #338: the namespace bars are a page of the list, still largest first.
func TestNamespaceBarsArePaged(t *testing.T) {
	runPagingPage(t, namespacePage+`
api['/api/quotas'] = namespaces(60);
await fetchQuotas();
assert.deepStrictEqual(bars(), ns(0, 49));
for (const end of ['namespace-top', 'namespace']) assert.ok(pagerShown(end) && pager(end).includes('1–50 of 60'), end + pager(end));
go('namespace', 'next');
assert.deepStrictEqual(bars(), ns(50, 59));
assert.strictEqual(text('okCount'), '60');
assert.ok(text('pageAnnounce').includes('Usage by Namespace') && text('pageAnnounce').includes('2 of 2'), text('pageAnnounce'));
// A refresh keeps the page.
await fetchQuotas();
assert.deepStrictEqual(bars(), ns(50, 59));
resize('namespace', 25);
assert.deepStrictEqual(bars(), ns(50, 59));
assert.ok(pager('namespace').includes('Page 3 of 3'), pager('namespace'));
api['/api/quotas'] = namespaces(3);
await fetchQuotas();
assert.ok(!pagerShown('namespace') && !pagerShown('namespace-top'));
assert.deepStrictEqual(bars(), ns(0, 2));
`)
}

func TestNamespacePagerNeverDropsTheKeyboard(t *testing.T) {
	runPagingPage(t, namespacePage+`
const button = controls('namespace-top', 'namespace');
const box = document.getElementById('namespace-summary-container');
box.contains = n => document.getElementById('pager-namespace-top').contains(n);
api['/api/quotas'] = namespaces(60);
await fetchQuotas();
const press = to => { button(to).focus(); goToPage(button(to)); return document.activeElement; };
assert.strictEqual(press('next'), button('prev'), 'next is disabled on the last page');
assert.strictEqual(press('first'), button('next'));
api['/api/quotas'] = namespaces(3);
await fetchQuotas();
assert.strictEqual(document.activeElement, document.getElementById('namespaceTitle'));
api['/api/quotas'] = namespaces(60);
await fetchQuotas();
button('next').focus();
// The whole card goes with the last volume.
api['/api/quotas'] = [];
await fetchQuotas();
assert.strictEqual(box.style.display, 'none');
assert.strictEqual(document.activeElement, document.getElementById('quotasTitle'));
`)
	if !strings.Contains(dashboardHTML, `id="namespaceTitle" tabindex="-1"`) {
		t.Error("the namespace heading cannot take the keyboard")
	}
}

// Why the claim lists of a Quota Policy have no pager: the CRD bounds each
// below the smallest page. Raising that bound has to bring paging with it.
func TestClaimListsAreBoundedBelowThePageSize(t *testing.T) {
	crd, err := os.ReadFile("../../charts/nfs-quota-agent/crds/quota.nfs.io_quotapolicies.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"failingClaims", "driftedClaims"} {
		block := regexp.MustCompile(`(?s)\n              ` + field + `:\n(.*?)\n                type: array`).FindSubmatch(crd)
		if block == nil {
			t.Fatalf("%s not found in the CRD", field)
		}
		limit := regexp.MustCompile(`maxItems: (\d+)`).FindSubmatch(block[1])
		if limit == nil {
			t.Fatalf("%s is unbounded", field)
		}
		if n, _ := strconv.Atoi(string(limit[1])); n > 25 {
			t.Errorf("%s holds up to %d, more than the smallest page", field, n)
		}
	}
}

// Namespaces that use the same amount keep one order, so that nothing but usage
// moves them between pages.
func TestNamespaceBarsBreakTiesByName(t *testing.T) {
	runPagingPage(t, namespacePage+`
const tied = order => order.map(i => row({ directory: 'v' + pad(i), path: '/x/v' + pad(i), pvName: 'pv' + pad(i),
  namespace: 'ns' + pad(i), used: i === 59 ? 9 : 5, quota: 100 + i }));
const all = Array.from({ length: 60 }, (_, i) => i);
for (const order of [all, [...all].reverse(), all.map(i => (i * 7) % 60)]) {
  api['/api/quotas'] = tied(order);
  await fetchQuotas();
  assert.deepStrictEqual(bars(), ['ns' + pad(59), ...ns(0, 48)]);
  go('namespace', 'next');
  assert.deepStrictEqual(bars(), ns(49, 58));
  go('namespace', 'prev');
}
`)
}

// The note over the bars is not one of them: a new size keeps the bar that was
// first in view, not the one after it.
func TestNamespacePageSizeKeepsTheBarInViewUnderTheNote(t *testing.T) {
	runPagingPage(t, namespacePage+`
const list = document.getElementById('namespace-summary-bars');
// Scrolled so that the 25th bar is the first one in view.
const at = bottom => ({ getBoundingClientRect: () => ({ bottom }) });
Object.defineProperty(list, 'children', { get: () => {
  const note = list.innerHTML.includes('list-note') ? [Object.assign(at(-500), { classList: { contains: c => c === 'list-note' } })] : [];
  return note.concat(bars().map((_, i) => at((i - 23) * 20)));
} });
api['/api/quotas'] = namespaces(60);
await fetchQuotas();
api['/api/quotas'] = namespaces(60).map(q => Object.assign(q, { pvKnown: false, namespace: null }));
await fetchQuotas();
assert.ok(list.innerHTML.includes('list-note'), list.innerHTML);
resize('namespace', 25);
assert.deepStrictEqual(bars(), ns(0, 24));
`)
}

// #338: the audit limit options follow the language; what is asked for does not.
func TestAuditLimitOptionsAreTranslated(t *testing.T) {
	sel := regexp.MustCompile(`(?s)<select[^>]*id="auditLimitFilter"[^>]*>(.*?)</select>`).FindStringSubmatch(dashboardHTML)
	if sel == nil {
		t.Fatal("no audit limit select")
	}
	var stubs, values []string
	for _, m := range regexp.MustCompile(`<option value="(\d+)"([^>]*)>([^<]*)</option>`).FindAllStringSubmatch(sel[1], -1) {
		key := ""
		if k := regexp.MustCompile(`data-i18n="(\w+)"`).FindStringSubmatch(m[2]); k != nil {
			key = k[1]
		}
		values = append(values, m[1])
		stubs = append(stubs, "{ value: '"+m[1]+"', dataset: { i18n: '"+key+"' }, textContent: '"+m[3]+"' }")
	}
	if got := strings.Join(values, ","); got != "50,100,200,500,1000" {
		t.Fatalf("limits = %s", got)
	}
	runRefreshPage(t, `
const options = [`+strings.Join(stubs, ",")+`];
const query = document.querySelectorAll;
document.querySelectorAll = sel => sel === '[data-i18n]' ? options : query(sel);
const labels = () => options.map(o => o.textContent);
const english = ['Last 50', 'Last 100', 'Last 200', 'Last 500', 'Last 1000'];
assert.deepStrictEqual(labels(), english);
toggleLanguage(); await settle();
assert.deepStrictEqual(labels(), ['최근 50건', '최근 100건', '최근 200건', '최근 500건', '최근 1000건']);
assert.deepStrictEqual(options.map(o => o.value), ['50', '100', '200', '500', '1000']);
document.getElementById('auditLimitFilter').value = options[3].value;
await fetchAuditLogs();
assert.ok(requests.includes('/api/audit?limit=500'), requests.join());
toggleLanguage(); await settle();
assert.deepStrictEqual(labels(), english);
`)
}

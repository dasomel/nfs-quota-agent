/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ui

import (
	"regexp"
	"strings"
	"testing"
)

// keys presses a key on the element with this id (or on a bare element).
const keys = `
const el = id => document.getElementById(id);
const press = (key, o = {}) => {
  let prevented = false;
  const target = o.target || document.activeElement;
  const event = Object.assign({ key, target, preventDefault() { prevented = true; } }, o);
  keydown.forEach(f => f(event));
  return prevented;
};
const TABS = ['quotas', 'orphans', 'trends', 'policies', 'quotapolicies', 'audit'];
const focusTab = name => { const b = el('tab-btn-' + name); b.id = 'tab-btn-' + name; b.tagName = 'BUTTON'; b.focus(); };
const selected = () => TABS.filter(n => el('tab-btn-' + n).getAttribute('aria-selected') === 'true');
for (const n of TABS) Object.assign(el('tab-btn-' + n), { id: 'tab-btn-' + n, tagName: 'BUTTON' });
await fetchConfig();
`

func runKeyboardPage(t *testing.T, body string) {
	t.Helper()
	runRefreshPage(t, keys+body)
}

func TestArrowHomeAndEndMoveBetweenTabs(t *testing.T) {
	runKeyboardPage(t, `
switchTab('quotas');
focusTab('quotas');
for (const [key, want] of [['ArrowRight', 'orphans'], ['End', 'audit'], ['ArrowRight', 'quotas'], ['ArrowLeft', 'audit'], ['Home', 'quotas']]) {
  assert.ok(press(key), key + ' scrolls the page too');
  await settle();
  assert.deepStrictEqual(selected(), [want], key);
  assert.strictEqual(location.hash, '#' + want);
  assert.strictEqual(document.activeElement, el('tab-btn-' + want), key);
  assert.deepStrictEqual(TABS.map(n => el('tab-btn-' + n).getAttribute('tabindex')), TABS.map(n => (n === want ? '0' : '-1')));
}
// A tab that is not served is skipped.
el('tab-btn-orphans').style.display = 'none';
press('ArrowRight');
assert.deepStrictEqual(selected(), ['trends']);
`)
}

func TestNumberKeysReachEveryTabButNotFromAField(t *testing.T) {
	runKeyboardPage(t, `
for (const [i, name] of TABS.entries()) {
  press(String(i + 1));
  assert.strictEqual(currentTab, name, String(i + 1));
}
switchTab('quotas');
for (const tagName of ['INPUT', 'SELECT', 'TEXTAREA']) {
  document.activeElement = { tagName };
  press('2');
  assert.strictEqual(currentTab, 'quotas', tagName);
}
document.activeElement = { tagName: 'DIV', isContentEditable: true };
press('2');
assert.strictEqual(currentTab, 'quotas', 'contenteditable');
document.activeElement = document.body;
for (const mod of ['metaKey', 'ctrlKey', 'altKey']) {
  press('2', { [mod]: true });
  assert.strictEqual(currentTab, 'quotas', mod);
}
el('tab-btn-orphans').style.display = 'none';
press('2');
assert.strictEqual(currentTab, 'trends', 'a hidden tab takes no number');
`)
	for _, want := range []string{`<kbd id="tabKeys">1-6</kbd>`, `<kbd>← →</kbd>`} {
		if !strings.Contains(dashboardHTML, want) {
			t.Errorf("shortcut help lacks %s", want)
		}
	}
}

func TestLanguageAndTitleFollowTheSwitchAndTheTab(t *testing.T) {
	runKeyboardPage(t, `
updateLanguage(); // as on load
switchTab('quotas');
assert.strictEqual(document.title, 'Quotas - NFS Quota Agent');
switchTab('quotapolicies');
assert.strictEqual(document.title, 'Quota Policies - NFS Quota Agent');
assert.strictEqual(el('themeToggleBtn').getAttribute('aria-label'), 'Switch to dark theme');
assert.strictEqual(el('autoRefreshToggleBtn').getAttribute('aria-label'), 'Pause auto-refresh');
toggleAutoRefresh();
assert.strictEqual(el('autoRefreshToggleBtn').getAttribute('aria-label'), 'Resume auto-refresh');
toggleLanguage();
assert.strictEqual(document.documentElement.lang, 'ko');
assert.strictEqual(document.title, '쿼터 정책 - NFS Quota Agent');
assert.strictEqual(el('autoRefreshToggleBtn').getAttribute('aria-label'), '자동 새로고침 다시 시작');
// The stub DOM does not apply data-i18n-aria; the label is checked as a string.
assert.ok(translations.ko.langSwitch.startsWith('EN') && translations.en.langSwitch.startsWith('KO'));
toggleLanguage();
assert.strictEqual(document.documentElement.lang, 'en');
`)
}

func TestStringsMatchInBothLanguagesAndCarryNoPictographs(t *testing.T) {
	runPage(t, `
assert.deepStrictEqual(Object.keys(translations.en).sort(), Object.keys(translations.ko).sort());
for (const lang of ['en', 'ko']) {
  assert.deepStrictEqual(Object.entries(translations[lang]).filter(([, v]) => /\p{Extended_Pictographic}/u.test(v)).map(([k]) => k), [], lang);
}
`)
	for _, m := range regexp.MustCompile(`data-i18n(?:-aria|-title|-placeholder)?="(\w+)"`).FindAllStringSubmatch(dashboardHTML, -1) {
		if n := len(regexp.MustCompile(`(?m)(^|[\s,{])`+m[1]+`: ["']`).FindAllString(dashboardHTML, -1)); n != 2 {
			t.Errorf("%s is defined %d times, want en and ko", m[1], n)
		}
	}
}

func TestSortAndExpandStateIsExposed(t *testing.T) {
	runRefreshPage(t, `
// Each table says from the start which column orders it.
const calls = [];
const real = updateSortIcons;
updateSortIcons = (...args) => calls.push(args.join(' '));
winEvents.DOMContentLoaded();
updateSortIcons = real;
assert.deepStrictEqual(calls.sort(), ['auditTable timestamp desc', 'orphanTable age desc', 'policyTable namespace asc', 'quotaPolicyTable name asc',
  'quotaTable status asc', 'trendTable current desc', 'violationTable namespace asc']);
const header = () => ({ attributes: {}, classList: { add() {}, remove() {} }, setAttribute(k, v) { this.attributes[k] = v; }, querySelector: () => ({}) });
const headers = [header(), header()];
document.getElementById('trendTable').closest = () => ({ querySelectorAll: () => headers, querySelector: () => headers[1] });
sortTrends('quota');
await fetchTrends();
assert.deepStrictEqual(headers.map(h => h.attributes['aria-sort']), ['none', 'ascending']);

// Every expandable row names the region it opens, which can take the keyboard.
api['/api/quotas'] = [row({ path: '/x/a"<', directory: 'a' })];
api['/api/orphans'] = { orphans: [{ path: '/x/o', dirName: 'o' }], count: 1, config: {} };
api['/api/quota-policies'] = { items: [{ metadata: { name: 'p', namespace: 'ns' } }], count: 1 };
await fetchQuotas(true);
await fetchOrphans();
await fetchQuotaPolicies();
for (const [table, rowId] of [['quotaTable', 'quota-row-0'], ['orphanTable', 'orphan-row-0'], ['quotaPolicyTable', 'qp-row-0']]) {
  const out = html(table);
  assert.ok(out.includes('class="row-toggle" aria-expanded="false" aria-controls="' + rowId + '"'), table + out);
  assert.ok(out.includes('id="' + rowId + '"'), table);
  assert.ok(/<div class="file-list" role="group" tabindex="0" aria-label="[^"<>]+"/.test(out), table + out);
}
`)
}

func TestStatusIsNotColorAlone(t *testing.T) {
	runRefreshPage(t, `
renderNamespaceSummary([row({ namespace: 'full', used: 10, quota: 10 }), row({ namespace: 'fine', used: 1, quota: 10 })]);
assert.strictEqual(html('namespace-summary-bars').split('badge exceeded">Exceeded<').length, 2);
renderAuditLogs([{ timestamp: '2026-01-01T00:00:00Z', action: 'CREATE', success: true },
  { timestamp: '2026-01-01T00:00:00Z', action: 'DELETE', success: false }]);
assert.ok(html('auditTable').includes('<span class="sr-only">Success</span>'), html('auditTable'));
assert.ok(html('auditTable').includes('<span class="sr-only">Failed</span>'));
renderTrends(['up', 'down', 'flat'].map(trend => ({ dirName: trend, trend })));
for (const word of ['Increasing', 'Decreasing', 'Unchanged']) assert.ok(html('trendTable').includes('<span class="sr-only">' + word + '</span>'), word);
`)
}

func TestChartsHaveATextAlternative(t *testing.T) {
	runRefreshPage(t, `
drawDonutChart({ usedPct: 25, total: 4, used: 1, available: 3, totalStr: '4 B', usedStr: '1 B', availableStr: '3 B' }, 'c');
const donut = document.getElementById('donut-chart-wrapper');
assert.strictEqual(donut.getAttribute('role'), 'img');
assert.strictEqual(donut.getAttribute('aria-label'), 'Disk Usage Overview: 25% used. Total 4 B, used 1 B, free 3 B.');
drawTrendsChart([{ dirName: 'a<b', history: [{ timestamp: '2026-01-01T00:00:00Z', used: 1024 }, { timestamp: '2026-01-02T00:00:00Z', used: 2048 }] }]);
const chart = html('trends-chart-wrapper');
assert.ok(/<svg[^>]*role="img"[^>]*aria-label="[^"]+"/.test(chart), chart);
const table = chart.slice(chart.indexOf('<div class="sr-only"><table>'));
assert.ok(table.includes('a&lt;b') && table.includes('1 KiB') && table.includes('2 KiB') && !table.includes('a<b'), table);
drawDirBarChart([row({ directory: 'd"1', usedStr: '1 B' })]);
assert.ok(html('dir-bar-chart-wrapper').includes('<button type="button" class="dir-bar"'));
assert.ok(html('dir-bar-chart-wrapper').includes('aria-label="d&quot;1 1 B, filter the table by this directory"'), html('dir-bar-chart-wrapper'));
`)
}

func TestARoutineRefreshAnnouncesNothing(t *testing.T) {
	runRefreshPage(t, `
const live = ['statusError', 'configError', 'reasonsError', 'quotasError', 'orphanLoadError', 'trendsError', 'historyStatsError',
  'rangeError', 'policiesError', 'violationsError', 'quotaPoliciesError', 'auditError', 'loadingLine', 'orphanSelectionNotice',
  'cleanupResultMessage', 'fileAnnounce', 'error'];
const writes = [];
for (const id of live) {
  const node = document.getElementById(id);
  let value = node.textContent;
  Object.defineProperty(node, 'textContent', { get: () => value, set: v => { value = v; writes.push(id); } });
}
await fetchConfig();
switchTab('orphans');
await settle();
for (let i = 0; i < 2; i++) { refreshData(); await settle(); }
assert.deepStrictEqual(writes, []);
// A failure is said once, however often the refresh repeats it.
fail('/api/orphans', 'gone');
refreshData();
await settle();
assert.deepStrictEqual(writes, ['orphanLoadError']);
refreshData();
await settle();
assert.deepStrictEqual(writes, ['orphanLoadError']);
`)
}

func TestAFailedFileListIsAnnouncedOnce(t *testing.T) {
	runRefreshPage(t, tableNodes+`
nodes('quotaTable');
await fetchQuotas();
api[filesURL('/x/one')] = files('f');
await toggleFileList(openRow('/x/one'));
assert.strictEqual(text('fileAnnounce'), '');
fail(filesURL('/x/one'), 'ls-broke');
let writes = 0, value = '';
Object.defineProperty(document.getElementById('fileAnnounce'), 'textContent', { get: () => value, set: v => { value = v; writes++; } });
for (let i = 0; i < 2; i++) { await fetchQuotas(); await settle(); }
assert.strictEqual(writes, 1);
assert.ok(value.includes('ls-broke') && value.includes('/x/one'), value);
`)
}

func TestAuthDialogTrapsAndReturnsFocus(t *testing.T) {
	runKeyboardPage(t, `
const opener = el('refreshBtn');
opener.focus();
requestAuthToken(false);
const input = el('authTokenInput'), submit = el('authSubmitBtn');
assert.strictEqual(document.activeElement, input);
for (const [shiftKey, want] of [[false, submit], [false, input], [true, submit], [true, input]]) {
  assert.ok(press('Tab', { shiftKey }));
  assert.strictEqual(document.activeElement, want);
}
document.activeElement = document.body;
press('Tab');
assert.strictEqual(document.activeElement, input, 'focus outside the dialog comes back');
press('Escape');
assert.ok(authPending, 'the sign-in cannot be dismissed');
input.value = 'token';
await submitAuthToken({ preventDefault() {} });
assert.strictEqual(document.activeElement, opener);
`)
}

func TestSkipLinkFocusesMainAndKeepsTheHash(t *testing.T) {
	runKeyboardPage(t, `
switchTab('audit');
let prevented = false;
skipToMain({ preventDefault() { prevented = true; } });
assert.ok(prevented);
assert.strictEqual(document.activeElement, el('main'));
assert.strictEqual(location.hash, '#audit');
`)
}

func TestOrphanCheckboxesAreNamedAndSayWhyTheyAreOff(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('ok'), orphan('young', { canDelete: false }), orphan('bad', { invalidName: true }), orphan('sent')];
unconfirmed.add('/x/sent');
await fetchOrphans();
unconfirmed.add('/x/sent');
showOrphans();
const boxTags = [...rows.matchAll(/<input type="checkbox" class="orphan-checkbox"[^>]*>/g)].map(m => m[0]);
assert.strictEqual(boxTags.length, 4);
for (const tag of boxTags) assert.ok(/aria-label="Select [^"]+"/.test(tag), tag);
const why = name => {
  const tag = boxTags.find(t => t.includes('aria-label="Select ' + name + '"'));
  const id = tag.match(/aria-describedby="([^"]+)"/)[1];
  return rows.match(new RegExp('id="' + id + '"[^>]*>([^<]*)<'))[1];
};
assert.strictEqual(why('young'), translations.en.statusGracePeriod);
assert.strictEqual(why('bad'), translations.en.invalidName);
assert.strictEqual(why('sent'), translations.en.awaitingList);
`)
}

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

// within makes the stub element with the first id contain the others, which is
// how the page learns that the element holding the keyboard is about to go.
const within = `
const at = id => document.getElementById(id);
const within = (parent, ...ids) => { at(parent).contains = n => ids.some(id => n === at(id)); };
const focused = () => [...elements].filter(([, v]) => v === document.activeElement).map(([k]) => k)[0] || document.activeElement.tagName || 'other';
`

func TestDirectoryBarsKeepTheKeyboardAcrossARefresh(t *testing.T) {
	runRefreshPage(t, within+tableNodes+`
const find = nodes('dir-bar-chart-wrapper');
api['/api/quotas'] = [row({ directory: 'aaa', path: '/x/aaa', used: 9 }), row({ directory: 'bbb', path: '/x/bbb' })];
await fetchQuotas();
const bar = find('focus', '/x/bbb');
assert.ok(bar, 'bars have no identity: ' + html('dir-bar-chart-wrapper'));
bar.focus();
api['/api/quotas'] = [row({ directory: 'aaa', path: '/x/aaa', used: 9 }), row({ directory: 'bbb', path: '/x/bbb', usedStr: '7 B' })];
await fetchQuotas();
assert.notStrictEqual(document.activeElement, bar, 'the bar was not rebuilt');
assert.strictEqual(document.activeElement.dataset.focus, bar.dataset.focus);
// A bar that is gone leaves the keyboard on the open tab, not on body.
api['/api/quotas'] = [row({ directory: 'aaa', path: '/x/aaa', used: 9 })];
await fetchQuotas();
assert.strictEqual(focused(), 'tab-quotas');
`)
}

func TestSignInReturnsTheKeyboardWhenTheOpenerCannotTakeIt(t *testing.T) {
	runKeyboardPage(t, within+`
const signIn = async () => { el('authTokenInput').value = 'token'; await submitAuthToken({ preventDefault() {} }); };
// Opened from the confirm panel, which the run has closed by now.
el('cleanupConfirmPanel').focus();
requestAuthToken(false);
confirmTriggerId = 'deleteSelectedBtn';
el('cleanupConfirmPanel').style.display = 'none';
el('deleteSelectedBtn').style.display = 'none';
await signIn();
assert.strictEqual(focused(), 'cleanUpBtn');
// An opener that refuses the focus, as a still hidden button does.
el('themeToggleBtn').focus();
requestAuthToken(true);
el('themeToggleBtn').focus = () => {};
await signIn();
assert.strictEqual(focused(), 'tab-quotas');
`)
	if m := regexp.MustCompile(`[^{}]*\{[^}]*transition:\s*all\b[^}]*\}`).FindString(dashboardHTML); m != "" {
		t.Errorf("visibility is animated by: %s", strings.TrimSpace(m))
	}
}

func TestDismissReturnsTheKeyboardToWhatMadeTheNotice(t *testing.T) {
	runOrphanPage(t, within+`
within('cleanupResultPanel', 'cleanupDismissBtn', 'cleanupResultMessage');
orphans = [orphan('a'), orphan('b', { canDelete: false })];
await fetchOrphans();
const dismiss = () => { at('cleanupDismissBtn').focus(); dismissResult(); return focused(); };
api['/api/orphans/scan'] = { count: 2 };
await scanOrphans();
await settle();
assert.strictEqual(dismiss(), 'scanBtn');
tick('a');
deleteSelectedOrphans();
await confirmDelete();
assert.strictEqual(at('deleteSelectedBtn').style.display, 'none');
assert.strictEqual(dismiss(), 'tab-' + currentTab);
await showCleanupConfirmPanel(); // nothing left to clean up
assert.strictEqual(dismiss(), 'cleanUpBtn');
`)
	if !regexp.MustCompile(`<button id="scanBtn"`).MatchString(dashboardHTML) {
		t.Error("the scan button has no id")
	}
}

func TestRetryMovesTheKeyboardToTheContentAndSaysSoOnce(t *testing.T) {
	runRefreshPage(t, within+`
let said = [], value = '';
Object.defineProperty(at('recoveryAnnounce'), 'textContent', { get: () => value, set: v => { value = v; if (v) said.push(v); } });
for (const [source, notice, url, content] of [['quotas', 'quotasError', '/api/quotas', 'quotasTitle'],
  ['orphans', 'orphanLoadError', '/api/orphans', 'orphansTitle'], ['trends', 'trendsError', '/api/trends', 'trendsTitle'],
  ['policies', 'policiesError', '/api/policies', 'policiesTitle'], ['violations', 'violationsError', '/api/violations', 'violationsTitle'],
  ['quotaPolicies', 'quotaPoliciesError', '/api/quota-policies', 'quotaPoliciesTitle'],
  ['audit', 'auditError', '/api/audit?limit=100', 'auditTitle']]) {
  within(notice + 'Box', notice + 'Retry');
  fail(url);
  await retrySource(source);
  at(notice + 'Retry').focus();
  await retrySource(source); // fails again: the keyboard stays on Retry
  assert.strictEqual(focused(), notice + 'Retry', source);
  said = [];
  heal(url);
  await retrySource(source);
  await retrySource(source);
  assert.strictEqual(focused(), content, source);
  assert.strictEqual(said.length, 1, source + ': ' + said.join('|'));
}
`)
	for _, id := range []string{"quotasTitle", "orphansTitle", "trendsTitle", "policiesTitle", "violationsTitle", "quotaPoliciesTitle", "auditTitle"} {
		if !regexp.MustCompile(`<\w+\b[^>]*\bid="` + id + `"[^>]*tabindex=|<\w+\b[^>]*tabindex="[^"]*"[^>]*\bid="` + id + `"`).MatchString(dashboardHTML) {
			t.Errorf("%s cannot take the keyboard", id)
		}
	}
	if !strings.Contains(dashboardHTML, `<div id="recoveryAnnounce" class="sr-only" role="status"></div>`) {
		t.Error("no region announces a recovery")
	}
}

func TestNoShortcutFiresDuringAConfirmationOrARun(t *testing.T) {
	runOrphanPage(t, within+`
const key = k => { let prevented = false; keydown.forEach(f => f({ key: k, target: element(), preventDefault() { prevented = true; } })); return prevented; };
orphans = [orphan('a')];
switchTab('orphans');
await settle();
tick('a');
const quiet = why => {
  const before = requests.length;
  for (const k of ['1', '3', 'r', '/', '?']) assert.ok(!key(k), why + ' ' + k);
  assert.strictEqual(currentTab, 'orphans', why);
  assert.strictEqual(requests.length, before, why);
};
deleteSelectedOrphans();
quiet('confirm panel');
const slow = later(), real = api['/api/orphans/delete-listed'];
api['/api/orphans/delete-listed'] = o => slow.wait.then(() => real(o));
const run = confirmDelete();
quiet('run in flight');
// Another tab may be opened during a run, and the result is there on return.
switchTab('quotas');
at('tab-btn-quotas').focus();
assert.strictEqual(panel(), 'flex');
slow.release();
await run;
await settle();
assert.strictEqual(focused(), 'tab-btn-quotas', 'the end of the run moved the keyboard');
switchTab('orphans');
assert.strictEqual(at('cleanupResultPanel').style.display, 'flex');
assert.ok(result().text.startsWith('Successfully'), result().text);
`)
}

func TestLeavingTheTabCancelsTheConfirmation(t *testing.T) {
	runOrphanPage(t, within+`
orphans = [orphan('a')];
api['/api/config'] = { auditEnabled: true, cleanupEnabled: true };
await fetchConfig();
within('tab-orphans', 'cleanupCancelBtn');
const ways = {
  click: () => switchTab('audit'),
  arrows: () => moveTab('orphans', 'ArrowLeft'),
  'hash change, back and forward': () => { location.hash = '#audit'; winEvents.hashchange(); },
};
for (const [way, leave] of Object.entries(ways)) {
  switchTab('orphans');
  await settle();
  await showCleanupConfirmPanel();
  assert.strictEqual(panel(), 'flex', way);
  const before = posts.length;
  leave();
  await settle();
  assert.strictEqual(panel(), 'none', way);
  assert.strictEqual(confirmState, null, way);
  assert.strictEqual(posts.length, before, way);
  assert.ok(focused().startsWith('tab-btn-'), way + ': ' + focused());
}
// A preview still loading is given up as well.
switchTab('orphans');
await settle();
const slow = later(), real = api['/api/orphans'];
api['/api/orphans'] = () => slow.wait.then(real);
const preview = showCleanupConfirmPanel();
switchTab('audit');
slow.release();
await preview;
assert.strictEqual(confirmState, null);
assert.strictEqual(panel(), 'none');
`)
}

func TestSingleKeyShortcutsCanBeTurnedOff(t *testing.T) {
	runKeyboardPage(t, `
const saved = {};
localStorage.setItem = (k, v) => { saved[k] = v; };
localStorage.getItem = k => saved[k] ?? null;
switchTab('quotas');
const before = requests.length;
setShortcutKeys(false);
assert.strictEqual(saved.singleKeys, 'off');
for (const k of ['1', '2', '6', 'r', 'R', '/', '?']) assert.ok(!press(k), k);
assert.strictEqual(currentTab, 'quotas');
assert.strictEqual(requests.length, before);
assert.strictEqual(el('singleKeyHelp').style.display, 'none');
assert.strictEqual(el('singleKeysOffNote').style.display, '');
// The setting survives a reload.
singleKeys = true;
winEvents.DOMContentLoaded();
assert.strictEqual(el('singleKeysToggle').checked, false);
assert.ok(!press('2'));
setShortcutKeys(true);
assert.ok(press('2'));
assert.strictEqual(currentTab, 'orphans');
`)
	if !regexp.MustCompile(`<label[^>]*><input type="checkbox" id="singleKeysToggle" checked onchange="setShortcutKeys\(this.checked\)"><span data-i18n="singleKeys">`).MatchString(dashboardHTML) {
		t.Error("no visible labelled setting")
	}
}

func TestSlashOnlyTakesTheKeyWhereThereIsAFilter(t *testing.T) {
	runKeyboardPage(t, `
el('searchInput').select = () => {};
for (const [tab, control] of [['quotas', 'searchInput'], ['audit', 'auditActionFilter'], ['orphans'], ['trends'], ['policies'], ['quotapolicies']]) {
  switchTab(tab);
  document.activeElement = document.body;
  assert.strictEqual(press('/'), Boolean(control), tab);
  assert.strictEqual(document.activeElement, control ? el(control) : document.body, tab);
}
`)
}

func TestNoShortcutDuringImeComposition(t *testing.T) {
	runKeyboardPage(t, `
switchTab('quotas');
for (const o of [{ isComposing: true }, { keyCode: 229 }]) {
  for (const k of ['2', 'r', '?']) assert.ok(!press(k, o), k);
}
assert.strictEqual(currentTab, 'quotas');
`)
}

func TestNumberKeysFollowTheTabsThatAreShown(t *testing.T) {
	runKeyboardPage(t, `
api['/api/config'].quotaPolicyEnabled = false;
await fetchConfig();
switchTab('quotas');
press('5');
assert.strictEqual(currentTab, 'audit');
assert.ok(!press('6'));
assert.strictEqual(text('tabKeys'), '1-5');
assert.strictEqual(text('tabKeyNames'), 'Quotas, Orphans, Trends, Policies, Audit Logs');
toggleLanguage();
assert.strictEqual(text('tabKeyNames'), ['tabQuotas', 'tabOrphans', 'tabTrends', 'tabPolicies', 'tabAudit'].map(k => translations.ko[k]).join(', '));
`)
}

func TestARowIsOpenedByAButtonThatSaysSo(t *testing.T) {
	runRefreshPage(t, tableNodes+`
api['/api/quotas'] = [row({ path: '/x/a', directory: 'a' })];
api['/api/orphans'] = { orphans: [{ path: '/x/o', dirName: 'o' }], count: 1, config: {} };
api['/api/quota-policies'] = { items: [{ metadata: { name: 'p', namespace: 'ns' } }], count: 1 };
await fetchQuotas(true);
await fetchOrphans();
await fetchQuotaPolicies();
for (const table of ['quotaTable', 'orphanTable', 'quotaPolicyTable']) {
  const out = html(table);
  const tr = out.match(/<tr class="expandable-row"[^>]*>/)[0];
  assert.ok(!/aria-|tabindex/.test(tr) && /onclick="toggle/.test(tr), tr);
  const cell = out.slice(out.indexOf(tr) + tr.length).match(/<td>([\s\S]*?)<\/td>/)[1];
  assert.ok(/<button type="button" class="row-toggle" aria-expanded="false" aria-controls="[\w-]+-row-0" aria-label="[^"]+" data-focus="row:[^"]*">/.test(cell), table + cell);
}
// Opening and closing both reach the button.
api[filesURL('/x/a')] = files('f');
for (const [kind, toggle] of [['quota', toggleFileList], ['quotapolicy', toggleQuotaPolicyDetail]]) {
  const rowEl = openRow('/x/a');
  toggle(rowEl);
  assert.strictEqual(rowEl.button.expanded, 'true', kind);
  toggle(rowEl);
  assert.strictEqual(rowEl.button.expanded, 'false', kind);
}
`)
}

func TestChartNamesAndImages(t *testing.T) {
	runRefreshPage(t, `
const many = Array.from({ length: 10 }, (_, i) => row({ directory: 'd' + i, path: '/x/' + i, used: 20 - i, usedStr: (20 - i) + ' B' }));
for (const [lang, other] of [['en', 'Other'], ['ko', '기타']]) {
  currentLang = lang;
  drawDirBarChart(many.map(q => Object.assign({}, q)));
  const bars = [...html('dir-bar-chart-wrapper').matchAll(/aria-label="([^"]*)"[^>]*>\s*<span class="dir-bar-name"[^>]*>([^<]*)<[\s\S]*?min-width: 60px;">([^<]*)</g)];
  assert.strictEqual(bars.length, 9, lang);
  for (const [, label, name, size] of bars) assert.ok(label.startsWith(name + ' ' + size), label);
  const last = bars[8][1];
  assert.ok(last.startsWith(other) && last.includes(translations[lang].clearBar.split('{size}, ')[1]), last);
}
drawDonutChart({ usedPct: 25, total: 4, used: 1, available: 3 }, 'c');
assert.ok(/<svg[^>]*aria-hidden="true"/.test(html('donut-chart-wrapper')), html('donut-chart-wrapper'));
`)
}

func TestHeaderButtonsHaveAHoverHint(t *testing.T) {
	runKeyboardPage(t, `
const same = () => {
  for (const id of ['themeToggleBtn', 'autoRefreshToggleBtn']) assert.strictEqual(el(id).title, el(id).getAttribute('aria-label'), id);
};
updateLanguage();
same();
toggleAutoRefresh();
toggleLanguage();
same();
`)
	for _, id := range []string{"langToggleBtn", "refreshBtn", "themeToggleBtn", "autoRefreshToggleBtn", "shortcutBtn"} {
		tag := regexp.MustCompile(`<button id="` + id + `"[^>]*>`).FindString(dashboardHTML)
		if attr(tag, "title") == "" || attr(tag, "title") != attr(tag, "aria-label") ||
			(id != "themeToggleBtn" && id != "autoRefreshToggleBtn" && attr(tag, "data-i18n-title") != attr(tag, "data-i18n-aria")) {
			t.Errorf("no hover hint equal to the name: %s", tag)
		}
	}
}

func TestStylesOfTheActionButtonsListAndSupersededRows(t *testing.T) {
	css := styleBlock.FindString(dashboardHTML)
	for name, want := range map[string]string{
		"capitals":        `\.btn-caps\s*\{[^}]*font-size: 0\.875rem;[^}]*font-weight: 600;[^}]*text-transform: uppercase`,
		"compact copy":    `\.attention-list \.copy-btn\s*\{[^}]*margin-block: -3px`,
		"superseded mark": `\[data-superseded="true"\]\s*\{[^}]*outline: [1-9]px (dashed|dotted|double|solid)`,
		"usage bar":       `\.usage-bar\s*\{[^}]*background: var\(--color-bar-track\);[^}]*border: 1px solid var\(--color-border-strong\)`,
		"namespace bar":   `\.ns-bar-bg\s*\{[^}]*background: var\(--color-bar-track\);[^}]*border: 1px solid var\(--color-border-strong\)`,
		"directory bar":   `\.dir-bar-track\s*\{[^}]*background: var\(--color-bar-track\);[^}]*border: 1px solid var\(--color-border-strong\)`,
	} {
		if !regexp.MustCompile(want).MatchString(css) {
			t.Errorf("%s: missing %s", name, want)
		}
	}
	for _, call := range []string{`scanOrphans\(\)`, `showCleanupConfirmPanel\(event\)`} {
		if !regexp.MustCompile(`onclick="` + call + `" class="btn-solid btn-\w+ btn-caps"`).MatchString(dashboardHTML) {
			t.Errorf("%s button lost its capitals", call)
		}
	}
}

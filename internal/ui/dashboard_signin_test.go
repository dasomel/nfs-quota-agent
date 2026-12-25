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
	"slices"
	"strings"
	"testing"
)

// destructiveIDs are the controls the markup says delete directly.
func destructiveIDs() []string {
	var ids []string
	for _, tag := range regexp.MustCompile(`<\w+\b[^>]*\bdata-destructive\b[^>]*>`).FindAllString(dashboardHTML, -1) {
		ids = append(ids, attr(tag, "id"))
	}
	return ids
}

// markDestructive gives the stub elements the markers of the real ones.
func markDestructive() string {
	js := within
	for _, id := range destructiveIDs() {
		js += "at('" + id + "').dataset.destructive = '';\n"
	}
	return js
}

func TestSignInNeverReturnsTheKeyboardToTheDeleteButton(t *testing.T) {
	runOrphanPage(t, markDestructive()+`
orphans = [orphan('a')];
await fetchOrphans();
for (const open of [() => { tick('a'); deleteSelectedOrphans(); }, () => showCleanupConfirmPanel()]) {
  await open();
  assert.strictEqual(panel(), 'flex');
  at('cleanupConfirmBtn').focus();
  requestAuthToken(false); // an auto-refresh answered 401
  at('authTokenInput').value = 'token';
  await submitAuthToken({ preventDefault() {} });
  await settle();
  // One more Enter presses whatever holds the keyboard.
  if (document.activeElement.onclick) await document.activeElement.onclick();
  await settle();
  assert.strictEqual(sent().length, 0, 'Enter after signing in deleted');
  assert.strictEqual(focused(), 'cleanupCancelBtn');
  cancelConfirmFlow();
}
`)
}

func TestNoAutomaticFocusMoveLandsOnADestructiveControl(t *testing.T) {
	runOrphanPage(t, markDestructive()+`
orphans = [orphan('a')];
await fetchOrphans();
await showCleanupConfirmPanel();
const confirm = at('cleanupConfirmBtn');
const rebuilt = () => {
  const node = element(), box = element();
  node.dataset = { focus: 'x', destructive: '' };
  node.closest = () => node;
  box.contains = n => n === node;
  box.querySelectorAll = sel => (sel.includes('data-focus') ? [node] : []);
  node.focus();
  setHTML(box, 'new');
};
for (const [way, move] of Object.entries({
  'first candidate': () => moveFocus(confirm),
  'later candidate': () => moveFocus(null, confirm, at('cleanUpBtn')),
  rescue: () => { at('themeToggleBtn').focus(); rescueFocus(at('themeToggleBtn'), confirm); },
  'rebuilt content': rebuilt,
})) {
  at('refreshBtn').focus();
  move();
  assert.strictEqual(focused(), 'cleanupCancelBtn', way);
}
// Without an open panel the next candidate takes it, never the button.
cancelConfirmFlow();
moveFocus(confirm, at('themeToggleBtn'));
assert.strictEqual(focused(), 'themeToggleBtn');
moveFocus(confirm);
assert.strictEqual(focused(), 'tab-' + currentTab);
`)
}

// Every way to the delete request goes through a control that carries the
// marker.
func TestEveryControlThatDeletesIsMarked(t *testing.T) {
	if n := len(regexp.MustCompile(`/api/orphans/(delete|cleanup)`).FindAllString(dashboardHTML, -1)); n != 1 {
		t.Fatalf("%d uses of a delete route, want the one in requestDelete", n)
	}
	for _, fn := range []string{"requestDelete(", "runDelete("} {
		if n := strings.Count(dashboardHTML, fn); n != 2 {
			t.Fatalf("%s appears %d times, want its definition and one call", fn, n)
		}
	}
	bound := regexp.MustCompile(`getElementById\('(\w+)'\)\.onclick = \(\) => runDelete\(`).FindStringSubmatch(dashboardHTML)
	if bound == nil {
		t.Fatal("no control is bound to the run")
	}
	if got := destructiveIDs(); !slices.Equal(got, []string{bound[1]}) {
		t.Errorf("marked controls %v, want %s", got, bound[1])
	}
}

func TestAutomaticFocusMovesDoNotScroll(t *testing.T) {
	runOrphanPage(t, within+`
const still = id => assert.deepStrictEqual(at(id).focusOptions, { preventScroll: true }, id);
moveFocus(at('refreshBtn'));
still('refreshBtn');
at('themeToggleBtn').focus();
rescueFocus(at('themeToggleBtn'), at('shortcutBtn'));
still('shortcutBtn');
orphans = [orphan('a')];
await fetchOrphans();
await showCleanupConfirmPanel();
still('cleanupResultMessage');
still('cleanupCancelBtn');
await confirmDelete();
still('cleanupConfirmPanel');
// Where the user's own key goes, the page scrolls to it.
moveTab('quotas', 'ArrowRight');
assert.strictEqual(at('tab-btn-orphans').focusOptions, undefined);
skipToMain({ preventDefault() {} });
assert.strictEqual(at('main').focusOptions, undefined);
switchTab('quotas');
at('searchInput').select = () => {};
document.activeElement = document.body;
keydown.forEach(f => f({ key: '/', target: document.body, preventDefault() {} }));
assert.strictEqual(document.activeElement, at('searchInput'));
assert.strictEqual(at('searchInput').focusOptions, undefined);
`)
}

func TestKoreanShortcutHelpUsesKoreanTabNames(t *testing.T) {
	_, help, ok := strings.Cut(dashboardHTML, `<div id="shortcutHelp"`)
	help, _, ok2 := strings.Cut(help, "<nav ")
	if !ok || !ok2 {
		t.Fatal("shortcut help not found")
	}
	keys := []string{"singleKeys"}
	for _, m := range regexp.MustCompile(`data-i18n="(\w+)"`).FindAllStringSubmatch(help, -1) {
		keys = append(keys, m[1])
	}
	runPage(t, `
const names = Object.keys(translations.en).filter(k => /^tab[A-Z]/.test(k) && translations.en[k] !== translations.ko[k]).map(k => translations.en[k]);
assert.ok(names.includes('Quotas'), names.join());
for (const key of '`+strings.Join(keys, " ")+`'.split(' ')) {
  for (const name of names) assert.ok(!translations.ko[key].includes(name), key + ': ' + translations.ko[key]);
}
`)
}

func TestTheShortcutsOffNoteIsInsideALandmark(t *testing.T) {
	note := strings.Index(dashboardHTML, `id="singleKeysOffNote"`)
	for _, tag := range []string{"header", "nav", "main"} {
		open := regexp.MustCompile(`<` + tag + `[ >]`).FindStringIndex(dashboardHTML)
		if open != nil && open[0] < note && note < strings.Index(dashboardHTML, "</"+tag+">") {
			return
		}
	}
	t.Error("the note is outside every landmark")
}

func TestAHashChangeTakesTheKeyboardFromTabToTab(t *testing.T) {
	runKeyboardPage(t, within+`
const go = hash => { location.hash = hash; winEvents.hashchange(); };
const roving = want => assert.deepStrictEqual(TABS.filter(n => at('tab-btn-' + n).getAttribute('tabindex') === '0'), [want]);
switchTab('quotas');
at('tab-btn-quotas').focus();
for (const [hash, want] of [['#orphans', 'orphans'], ['#quotas', 'quotas'], ['#audit', 'audit'], ['#nothing', 'quotas']]) {
  go(hash);
  assert.strictEqual(focused(), 'tab-btn-' + want, hash);
  assert.deepStrictEqual(at('tab-btn-' + want).focusOptions, { preventScroll: true }, hash);
  assert.deepStrictEqual(selected(), [want], hash);
  roving(want);
}
// The keyboard elsewhere stays where it is.
at('searchInput').focus();
go('#audit');
assert.strictEqual(focused(), 'searchInput');
roving('audit');
`)
}

func TestTheHelpListsATabShownWithoutAConfig(t *testing.T) {
	runRefreshPage(t, `
for (const tab of ['orphans', 'trends', 'policies', 'quotapolicies']) document.getElementById('tab-btn-' + tab).style.display = 'none';
document.getElementById('tab-btn-audit').style.display = '';
fail('/api/config');
switchTab('orphans');
renderShortcutHelp();
await fetchConfig();
assert.strictEqual(document.getElementById('tab-btn-orphans').style.display, '');
assert.strictEqual(text('tabKeyNames'), 'Quotas, Orphans, Audit Logs');
`)
}

func TestARecoveredFileListIsAnnounced(t *testing.T) {
	runRefreshPage(t, tableNodes+`
nodes('quotaTable');
await fetchQuotas();
fail(filesURL('/x/one'), 'ls-broke');
await toggleFileList(openRow('/x/one'));
assert.ok(text('fileAnnounce').includes('ls-broke'), text('fileAnnounce'));
api[filesURL('/x/one')] = files('f');
await fetchQuotas();
await settle();
assert.strictEqual(text('fileAnnounce'), 'Loaded again: the file list. /x/one');
`)
}

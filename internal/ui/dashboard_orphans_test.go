package ui

import (
	"strings"
	"testing"
)

// orphanServer fakes the orphan endpoints with the server's rules, and stubs the row checkboxes from the rendered table. removed is what was deleted.
const orphanServer = `
let orphans = [], removed = [];
const failures = {};
const orphan = (name, o) => Object.assign({ path: '/x/' + name, dirName: name, sizeStr: name + '-size',
  firstSeen: '2026-01-01T00:00:00Z', age: name + '-age', canDelete: true }, o);
const drop = p => { orphans = orphans.filter(o => o.path !== p); removed.push(p); };
api['/api/orphans'] = () => [200, { orphans, count: orphans.length, config: { enabled: true, dryRun: false, gracePeriod: '1h' } }];
api['/api/orphans/cleanup'] = options => {
  const { paths: wanted } = JSON.parse(options.body);
  const results = wanted.map(path => {
    const o = orphans.find(o => o.path === path);
    if (!o) return { path, code: 'not_found' };
    if (!o.canDelete) return { path, code: 'grace_period' };
    if (failures[path]) return { path, code: 'failed', error: failures[path] };
    drop(path);
    return { path, code: 'deleted' };
  });
  return [200, { scanned: 7, results }];
};
const sent = () => posts.filter(p => p.url === '/api/orphans/cleanup');
const later = () => { let release; const wait = new Promise(r => { release = r; }); return { wait, release }; };
const press = o => keydown.forEach(f => f(Object.assign({ key: 'Escape', target: element(), preventDefault() {} }, o)));
const button = id => document.getElementById(id);

const table = document.getElementById('orphanTable');
let rows = '', boxes = [];
Object.defineProperty(table, 'innerHTML', { get: () => rows, set: v => {
  rows = v;
  boxes = [...v.matchAll(/<input type="checkbox" class="orphan-checkbox"([^>]*)>/g)].map(m => ({
    dataset: { path: (m[1].match(/data-path="([^"]*)"/) || [])[1] },
    onchange: (m[1].match(/onchange="([^"]*)"/) || [])[1],
    disabled: / disabled/.test(m[1]), checked: / checked/.test(m[1]) }));
} });
document.querySelectorAll = sel => !sel.startsWith('.orphan-checkbox') ? [] : boxes.filter(b =>
  sel.endsWith(':checked') ? b.checked : sel.endsWith(':not(:disabled)') ? !b.disabled : true);
const tick = (...names) => names.forEach(n => {
  const box = boxes.find(b => b.dataset.path === '/x/' + n);
  box.checked = true;
  eval(box.onchange.replace('this', 'box'));
});
const checked = () => boxes.filter(b => b.checked).map(b => b.dataset.path).sort();
const confirmDelete = async () => { await document.getElementById('cleanupConfirmBtn').onclick(); await settle(); };
const listed = () => [...html('cleanupConfirmList').matchAll(/<li[^>]*>([\s\S]*?)<\/li>/g)].map(m => m[1]);
const panel = () => document.getElementById('cleanupConfirmPanel').style.display;
const result = () => ({ text: text('cleanupResultMessage'), color: document.getElementById('cleanupResultMessage').style.color });
const paths = (...names) => names.map(n => '/x/' + n);
`

func runOrphanPage(t *testing.T, body string) {
	t.Helper()
	runPage(t, orphanServer+body)
}

func TestOrphanSelectionSurvivesRefresh(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b'), orphan('c')];
await fetchOrphans();
tick('a', 'c');
orphans.push(orphan('d'));
await fetchOrphans();
assert.deepStrictEqual(checked(), paths('a', 'c'));
assert.strictEqual(text('selectedCount'), '2');
assert.strictEqual(document.getElementById('deleteSelectedBtn').style.display, '');
assert.strictEqual(text('orphanSelectionNotice'), '');
`)
}

func TestVanishedOrIneligibleSelectionIsDroppedAndReported(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b'), orphan('c')];
await fetchOrphans();
tick('a', 'b', 'c');
orphans = [orphan('a'), orphan('c', { canDelete: false })];
await fetchOrphans();
assert.deepStrictEqual(checked(), paths('a'));
assert.strictEqual(text('selectedCount'), '1');
assert.ok(text('orphanSelectionNotice').includes('/x/b') && text('orphanSelectionNotice').includes('/x/c'));
assert.ok(!text('orphanSelectionNotice').includes('/x/a'));
// A directory that comes back is not selected again.
orphans = [orphan('a'), orphan('b'), orphan('c')];
await fetchOrphans();
assert.deepStrictEqual(checked(), paths('a'));
`)
}

func TestDeleteSelectedDeletesExactlyTheListedPaths(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b'), orphan('c')];
await fetchOrphans();
tick('a', 'b');
await deleteSelectedOrphans();
const before = listed();
assert.strictEqual(before.length, 2);
for (const n of ['a', 'b']) {
  const item = before.find(i => i.includes('/x/' + n));
  assert.ok(item.includes(n + '-size') && item.includes(n + '-age'), n);
}
assert.strictEqual(document.activeElement, document.getElementById('cleanupCancelBtn'));
orphans.push(orphan('d'));
await fetchOrphans();
tick('c', 'd');
assert.deepStrictEqual(listed(), before);
await confirmDelete();
assert.deepStrictEqual(removed.sort(), paths('a', 'b'));
assert.strictEqual(result().color, '#22c55e');
`)
}

func TestCleanupDeletesOnlyThePreviewedPaths(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('young', { canDelete: false })];
for (let i = 0; i < 60; i++) orphans.push(orphan('n' + i));
await fetchOrphans();
await showCleanupConfirmPanel();
assert.strictEqual(listed().length, 61); // every entry, not a cut list
assert.ok(!html('cleanupConfirmList').includes('/x/young'));
const previewed = orphans.filter(o => o.canDelete).map(o => o.path).sort();
// The eligible set changes before the user confirms.
orphans.find(o => o.dirName === 'young').canDelete = true;
orphans.push(orphan('late'));
await fetchOrphans();
await confirmDelete();
assert.deepStrictEqual(removed.sort(), previewed);
`)
}

func TestPartialDeleteFailureIsAWarningNamingEachPath(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b'), orphan('c'), orphan('d')];
await fetchOrphans();
await showCleanupConfirmPanel();
failures['/x/b'] = 'device busy';
orphans = orphans.filter(o => o.dirName !== 'c'); // gone since the preview
orphans.find(o => o.dirName === 'd').canDelete = false;
await confirmDelete();
const r = result();
assert.strictEqual(r.color, 'var(--color-status-warning)', r.text);
assert.ok(r.text.includes('3') && r.text.includes('failed'), r.text);
for (const want of ['/x/b: device busy', '/x/c: no longer listed as orphaned', '/x/d: back within its grace period']) {
  assert.ok(r.text.includes(want), want + ': ' + r.text);
}
assert.ok(!r.text.includes('/x/a') && !/complete|success/i.test(r.text), r.text);
`)
}

func TestAllDeletesFailingIsAnError(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b')];
failures['/x/a'] = 'busy-a';
failures['/x/b'] = 'busy-b';
await fetchOrphans();
await showCleanupConfirmPanel();
await confirmDelete();
const r = result();
assert.strictEqual(r.color, 'var(--color-status-critical)', r.text);
for (const want of ['/x/a', 'busy-a', '/x/b', 'busy-b']) assert.ok(r.text.includes(want), want);
`)
}

func TestEscapeCancelsConfirmAndDeletesNothing(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a')];
await fetchOrphans();
tick('a');
for (const [open, trigger] of [[showCleanupConfirmPanel, 'cleanUpBtn'], [deleteSelectedOrphans, 'deleteSelectedBtn']]) {
  await open();
  assert.strictEqual(panel(), 'flex');
  assert.strictEqual(document.activeElement, document.getElementById('cleanupCancelBtn'), trigger);
  const count = posts.length;
  press({});
  await settle();
  assert.strictEqual(panel(), 'none');
  assert.strictEqual(document.activeElement, document.getElementById(trigger));
  assert.strictEqual(posts.length, count);
}
assert.deepStrictEqual(removed, []);
`)
}

func TestOrphanStringsExistInBothLanguages(t *testing.T) {
	runOrphanPage(t, `
const keys = ['selectionDropped', 'confirmListLabel', 'confirmDeleteSelected', 'cleanupSummary', 'confirmCleanup',
  'cleanupNotAllowed', 'cleanupNothingEligible', 'deleteDone', 'deletePartial', 'deleteAllFailed', 'deleteSignedOut',
  'deleteRefused', 'deleteUnknown', 'listRefreshed', 'listNotRefreshed', 'deleting', 'confirmDeleteSelectedBtn',
  'reasonNotFound', 'reasonGracePeriod', 'scannedCount', 'yesCleanUp'];
for (const lang of ['en', 'ko']) for (const k of keys) assert.ok(translations[lang][k], lang + ' ' + k);
`)
}

func TestCleanupSendsOnePostWithExactlyThePreviewedPaths(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b'), orphan('c')];
await fetchOrphans();
await showCleanupConfirmPanel();
orphans.push(orphan('late'));
await confirmDelete();
assert.strictEqual(sent().length, 1);
assert.deepStrictEqual(sent()[0].body, { dryRun: false, paths: paths('a', 'b', 'c') });
assert.strictEqual(posts.length, 1);
assert.ok(result().text.includes('Scanned: 7'), result().text);
`)
}

// A lost answer says nothing about what the server did.
func TestLostAnswerIsAnUnknownOutcome(t *testing.T) {
	runOrphanPage(t, `
const real = api['/api/orphans/cleanup'];
const lost = [
  o => { real(o); throw new TypeError('Failed to fetch'); },
  o => { real(o); return [502, new SyntaxError('Unexpected token <')]; },
  o => { real(o); return [504, { error: 'upstream timed out' }]; },
  o => { real(o); return [200, new SyntaxError('Unexpected end of JSON input')]; },
  o => { real(o); return [500, { error: 'internal' }]; },
];
for (const answer of lost) {
  orphans = [orphan('a'), orphan('b')];
  await fetchOrphans();
  api['/api/orphans/cleanup'] = answer;
  await showCleanupConfirmPanel();
  await confirmDelete();
  const r = result();
  assert.strictEqual(r.color, 'var(--color-status-warning)', r.text);
  assert.ok(r.text.includes('Outcome unknown') && r.text.includes('list has been refreshed'), r.text);
  assert.ok(!r.text.includes('Nothing was deleted'), r.text);
  assert.ok(!rows.includes('/x/a'), 'table not refreshed');
  assert.strictEqual(panel(), 'none');
  assert.strictEqual(button('cleanUpBtn').disabled, false);
}
`)
}

func TestRefusalByTheServerSaysNothingWasDeleted(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a')];
for (const [status, body] of [[403, { error: 'deletion not allowed in dry-run mode' }], [409, { error: 'standby' }],
    [500, { error: 'list PVs: boom', code: 'scan_failed' }]]) {
  await fetchOrphans();
  api['/api/orphans/cleanup'] = () => [status, body];
  await showCleanupConfirmPanel();
  await confirmDelete();
  const r = result();
  assert.strictEqual(r.color, 'var(--color-status-critical)', r.text);
  assert.ok(r.text.includes('Nothing was deleted') && r.text.includes(body.error), r.text);
}
`)
}

func TestLatePreviewCannotReplaceAnotherPanel(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b'), orphan('c')];
await fetchOrphans();
tick('a');
const list = api['/api/orphans'], slow = later();
api['/api/orphans'] = () => slow.wait.then(list);
const pending = showCleanupConfirmPanel();
assert.ok(button('cleanUpBtn').disabled && button('deleteSelectedBtn').disabled);
deleteSelectedOrphans(); // refused while the preview loads
assert.notStrictEqual(panel(), 'flex');
press({}); // gives up on the preview
assert.ok(!button('cleanUpBtn').disabled);
deleteSelectedOrphans();
const before = listed();
assert.strictEqual(before.length, 1);
slow.release();
await pending;
assert.deepStrictEqual(listed(), before);
await confirmDelete();
assert.deepStrictEqual(removed, paths('a'));
`)
}

func TestBusyRunSendsOnceAndDisablesTriggers(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b'), orphan('c')];
await fetchOrphans();
tick('a');
const real = api['/api/orphans/cleanup'], slow = later();
api['/api/orphans/cleanup'] = o => slow.wait.then(() => real(o));
await showCleanupConfirmPanel();
const confirm = button('cleanupConfirmBtn').onclick;
const run = confirm();
confirm();
for (const id of ['cleanUpBtn', 'deleteSelectedBtn', 'cleanupConfirmBtn', 'cleanupCancelBtn']) assert.ok(button(id).disabled, id);
assert.strictEqual(text('cleanupConfirmBtn'), 'Deleting 3…');
assert.strictEqual(result().text, 'Deleting 3…');
await showCleanupConfirmPanel();
deleteSelectedOrphans();
press({});
assert.strictEqual(panel(), 'flex');
slow.release();
await run;
await settle();
assert.strictEqual(sent().length, 1);
assert.strictEqual(panel(), 'none');
for (const id of ['cleanUpBtn', 'deleteSelectedBtn', 'cleanupConfirmBtn', 'cleanupCancelBtn']) assert.ok(!button(id).disabled, id);
// The second click of a double-click does not open a panel.
await showCleanupConfirmPanel({ detail: 2 });
assert.strictEqual(panel(), 'none');
`)
}

func TestSignedOutRunKeepsTheSelection(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b')];
await fetchOrphans();
tick('a', 'b');
api['/api/orphans/cleanup'] = () => [401, { error: 'unauthorized' }];
deleteSelectedOrphans();
const gets = requests.filter(u => u === '/api/orphans').length;
await confirmDelete();
assert.strictEqual(sent().length, 1);
assert.strictEqual(requests.filter(u => u === '/api/orphans').length, gets);
assert.deepStrictEqual(checked(), paths('a', 'b'));
assert.strictEqual(text('selectedCount'), '2');
const r = result();
assert.ok(r.text.includes('Nothing was confirmed deleted') && /sign in again/i.test(r.text), r.text);
assert.strictEqual(panel(), 'none');
`)
}

func TestDeletedPathsLeaveTheSelection(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b'), orphan('c')];
await fetchOrphans();
tick('a', 'b');
orphans = orphans.filter(o => o.dirName !== 'b');
await fetchOrphans();
assert.ok(text('orphanSelectionNotice').includes('/x/b'));
deleteSelectedOrphans();
assert.strictEqual(text('cleanupConfirmBtn'), 'Delete 1 selected');
const list = api['/api/orphans'];
api['/api/orphans'] = () => [500, { error: 'listing failed' }]; // the refresh after the run fails
await confirmDelete();
assert.strictEqual(text('orphanSelectionNotice'), '');
// The directory is created again: it must not come back selected.
api['/api/orphans'] = list;
orphans.push(orphan('a'));
await fetchOrphans();
assert.deepStrictEqual(checked(), []);
`)
}

func TestPanelEscapesNamesAndDescribesThem(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('<img src=x>', { sizeStr: '<s>', age: '<a>' })];
await fetchOrphans();
await showCleanupConfirmPanel();
const out = html('cleanupConfirmList');
assert.ok(out.includes('&lt;img src=x&gt;') && !/<img|<s>|<a>/.test(out), out);
assert.ok(text('cleanupConfirmSummary').includes('/x/<img src=x>'));
`)
	if !strings.Contains(dashboardHTML, `aria-describedby="cleanupConfirmSummary"`) {
		t.Error("the confirm dialog is not described by the unlabelled summary")
	}
}

func TestNoConfirmPanelInDryRunOrWhenDisabled(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a')];
const list = api['/api/orphans'];
for (const config of [{ enabled: true, dryRun: true }, { enabled: false, dryRun: false }]) {
  api['/api/orphans'] = () => { const [s, b] = list(); return [s, Object.assign(b, { config })]; };
  await fetchOrphans();
  await showCleanupConfirmPanel();
  assert.notStrictEqual(panel(), 'flex');
  assert.ok(result().text.includes('Nothing was deleted'), result().text);
  assert.ok(!button('cleanUpBtn').disabled);
}
assert.strictEqual(posts.length, 0);
`)
}

func TestEscapeInAFieldLeavesThePanelOpen(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a')];
await fetchOrphans();
await showCleanupConfirmPanel();
for (const tagName of ['INPUT', 'SELECT', 'TEXTAREA']) {
  press({ target: { tagName } });
  assert.strictEqual(panel(), 'flex', tagName);
}
`)
}

func TestLanguageSwitchRerendersPanelAndResult(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b')];
await fetchOrphans();
await showCleanupConfirmPanel();
toggleLanguage();
await settle();
assert.ok(text('cleanupConfirmMessage').includes('삭제하시겠습니까'), text('cleanupConfirmMessage'));
assert.strictEqual(text('cleanupConfirmBtn'), '예, 정리합니다');
failures['/x/b'] = 'busy';
await confirmDelete();
assert.ok(result().text.includes('삭제했고'), result().text);
toggleLanguage();
await settle();
assert.ok(result().text.startsWith('Deleted 1 of 2') && result().text.includes('/x/b: busy'), result().text);
`)
}

package ui

import "testing"

// orphanServer fakes the orphan endpoints with the server's per-path rules, and
// stubs the row checkboxes from the rendered table. removed is what was deleted.
const orphanServer = `
let orphans = [], removed = [];
const failures = {};
const orphan = (name, o) => Object.assign({ path: '/x/' + name, dirName: name, sizeStr: name + '-size',
  firstSeen: '2026-01-01T00:00:00Z', age: name + '-age', canDelete: true }, o);
const drop = p => { orphans = orphans.filter(o => o.path !== p); removed.push(p); };
api['/api/orphans'] = () => [200, { orphans, count: orphans.length, config: { enabled: true, dryRun: false, gracePeriod: '1h' } }];
api['/api/orphans/delete'] = options => {
  const { path } = JSON.parse(options.body);
  const o = orphans.find(o => o.path === path);
  if (!o) return [404, { error: 'orphan not found' }];
  if (!o.canDelete) return [403, { error: 'orphan is still within its grace period' }];
  if (failures[path]) return [500, { error: failures[path] }];
  drop(path);
  return [200, { success: true }];
};
api['/api/orphans/cleanup'] = options => {
  const eligible = orphans.filter(o => o.canDelete);
  const counts = { orphaned: orphans.length, eligible: eligible.length, skipped: orphans.length - eligible.length };
  if (JSON.parse(options.body).dryRun) return [200, counts];
  eligible.forEach(o => drop(o.path));
  return [200, Object.assign(counts, { cleaned: eligible.length })];
};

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
for (const want of ['/x/b', 'device busy', '/x/c', 'orphan not found', '/x/d', 'still within its grace period', 'no longer eligible']) {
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
  const sent = posts.length;
  keydown.forEach(f => f({ key: 'Escape', target: element(), preventDefault() {} }));
  await settle();
  assert.strictEqual(panel(), 'none');
  assert.strictEqual(document.activeElement, document.getElementById(trigger));
  assert.strictEqual(posts.length, sent);
}
assert.deepStrictEqual(removed, []);
`)
}

func TestOrphanStringsExistInBothLanguages(t *testing.T) {
	runOrphanPage(t, `
const keys = ['selectionDropped', 'confirmListLabel', 'confirmDeleteSelected', 'cleanupSummary', 'confirmCleanup',
  'cleanupNotAllowed', 'cleanupNothingEligible', 'deleteDone', 'deletePartial', 'deleteAllFailed', 'deleteSignedOut',
  'noLongerEligible', 'unknownError'];
for (const lang of ['en', 'ko']) for (const k of keys) assert.ok(translations[lang][k], lang + ' ' + k);
`)
}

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
api['/api/orphans/delete-listed'] = options => {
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
const sent = () => posts.filter(p => p.url === '/api/orphans/delete-listed');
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
  sel.endsWith(':checked') ? b.checked : sel.endsWith(':not(:disabled)') ? !b.disabled : sel.endsWith('[data-path]') ? b.dataset.path !== undefined : true);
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
// Selection is locked while the panel lists what will be deleted.
assert.ok(boxes.every(b => b.disabled));
assert.deepStrictEqual(listed(), before);
await confirmDelete();
assert.deepStrictEqual(removed.sort(), paths('a', 'b'));
assert.strictEqual(result().color, 'var(--color-status-good)');
`)
}

// The request names what the panel lists, not what is still selected.
func TestDeleteSelectedPostsTheListedPathsAfterOneVanished(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b'), orphan('c')];
await fetchOrphans();
tick('a', 'b');
await deleteSelectedOrphans();
orphans = orphans.filter(o => o.dirName !== 'b');
await fetchOrphans();
assert.strictEqual(listed().length, 2);
await confirmDelete();
assert.deepStrictEqual([...sent()[0].body.paths].sort(), paths('a', 'b'));
assert.deepStrictEqual(removed, paths('a'));
assert.ok(result().text.includes('/x/b: no longer listed'), result().text);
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
assert.ok(r.text.startsWith('Deleted 1 of 4 directories.') && r.text.includes('Deletion failed for 1 of 4') && r.text.includes('Refused: 1.') &&
  r.text.includes('No longer listed: 1.'), r.text);
for (const want of ['/x/b: device busy', '/x/c: no longer listed as an orphan here — it may already have been deleted',
  '/x/d: back within its grace period']) {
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
  'deleteRefused', 'deleteFailed', 'deleteSummary', 'deleteUnknown', 'listRefreshed', 'listNotRefreshed', 'deleting', 'confirmDeleteSelectedBtn',
  'reasonNotFound', 'reasonGracePeriod', 'deleteRefusedStale', 'noResults', 'notFromAgent', 'invalidName',
  'cleanupUnnamed', 'scanFailed', 'scannedCount', 'yesCleanUp', 'deleteAllGone', 'deleteCountRefused',
  'deleteCountGone', 'deleteCountUnknown', 'deleteUnexpected', 'noResult', 'deleteUnsupported', 'loadingPreview',
  'loadFailed', 'loadStale', 'srcOrphans', 'scanDone', 'infoOrphansFound'];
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
const { requestId, ...body } = sent()[0].body;
assert.deepStrictEqual(body, { dryRun: false, paths: paths('a', 'b', 'c') });
assert.ok(/^[A-Za-z0-9_-]{16,64}$/.test(requestId), requestId);
orphans = [orphan('d')];
await showCleanupConfirmPanel();
await confirmDelete();
assert.notStrictEqual(sent()[1].body.requestId, requestId);
assert.ok(result().text.includes('Scanned: 7'), result().text);
`)
}

// A lost answer says nothing about what the server did.
func TestLostAnswerIsAnUnknownOutcome(t *testing.T) {
	runOrphanPage(t, `
const real = api['/api/orphans/delete-listed'];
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
  api['/api/orphans/delete-listed'] = answer;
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

func TestRefusalByTheServerSaysItDeletedNothing(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a')];
for (const [status, body] of [[403, { error: 'deletion not allowed in dry-run mode' }], [409, { error: 'standby' }]]) {
  await fetchOrphans();
  api['/api/orphans/delete-listed'] = () => [status, body];
  await showCleanupConfirmPanel();
  await confirmDelete();
  const r = result();
  assert.strictEqual(r.color, 'var(--color-status-critical)', r.text);
  assert.ok(r.text.includes('deleted nothing for it') && r.text.includes(body.error), r.text);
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
const real = api['/api/orphans/delete-listed'], slow = later();
api['/api/orphans/delete-listed'] = o => slow.wait.then(() => real(o));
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
api['/api/orphans/delete-listed'] = () => [401, { error: 'unauthorized' }];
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
assert.ok(result().text.includes('삭제했습니다'), result().text);
toggleLanguage();
await settle();
assert.ok(result().text.startsWith('Deleted 1 of 2 directories.') && result().text.includes('/x/b: busy'), result().text);
`)
}

// An agent without the route answers with its page, or 404 or 405.
func TestOlderAgentIsReportedAsUnsupported(t *testing.T) {
	runOrphanPage(t, `
for (const answer of [[200, new SyntaxError('Unexpected token <'), 'text/html; charset=utf-8'],
    [404, new SyntaxError('Unexpected token p'), 'text/plain'], [405, { error: 'method not allowed' }]]) {
  orphans = [orphan('a')];
  await fetchOrphans();
  api['/api/orphans/delete-listed'] = () => answer;
  await showCleanupConfirmPanel();
  await confirmDelete();
  const r = result();
  assert.strictEqual(r.color, 'var(--color-status-critical)', r.text);
  assert.ok(r.text.includes('does not support') && r.text.includes('nothing was sent to be deleted'), r.text);
  assert.ok(r.text.includes('An earlier attempt may already have deleted directories'), r.text);
  toggleLanguage();
  await settle();
  assert.ok(result().text.includes('앞선 시도에서 디렉토리가 이미 삭제되었을 수 있습니다'), result().text);
  toggleLanguage();
  await settle();
  assert.ok(!/unknown|successfully/i.test(r.text), r.text);
}
assert.ok(posts.every(p => p.url === '/api/orphans/delete-listed'));
`)
}

// What a repeat of a finished deletion looked like without the request ID: the
// paths may well be deleted, so the page must not say that nothing was.
func TestAllNotFoundDoesNotClaimNothingWasDeleted(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b')];
await fetchOrphans();
await showCleanupConfirmPanel();
orphans = [];
await confirmDelete();
const r = result();
assert.strictEqual(r.color, 'var(--color-status-warning)', r.text);
assert.ok(!r.text.includes('Nothing was deleted'), r.text);
assert.ok(r.text.includes('may already have been deleted') && r.text.includes('/x/a: ') && r.text.includes('/x/b: '), r.text);
`)
}

func TestResultsAreMatchedToTheSentPaths(t *testing.T) {
	runOrphanPage(t, `
const done = n => ({ path: '/x/' + n, code: 'deleted' });
const warning = 'var(--color-status-warning)';
const run = async results => {
  orphans = [orphan('a'), orphan('b'), orphan('c')];
  await fetchOrphans();
  api['/api/orphans/delete-listed'] = () => [200, { scanned: 1, results }];
  await showCleanupConfirmPanel();
  await confirmDelete();
  return result();
};
let r = await run([done('a')]);
assert.strictEqual(r.color, warning, r.text);
assert.ok(r.text.includes('Deleted 1 of 3') && r.text.includes('Outcome unknown: 2.') && r.text.includes('/x/b: no result') &&
  !/successfully/i.test(r.text), r.text);
r = await run([done('a'), done('b'), done('c'), done('zz')]);
assert.strictEqual(r.color, warning, r.text);
assert.ok(r.text.includes('3 of 3') && r.text.includes('1 unexpected result') && !r.text.includes('4'), r.text);
r = await run([]);
assert.strictEqual(r.color, warning, r.text);
assert.ok(r.text.includes('Outcome unknown') && !r.text.includes('Deleted 0'), r.text);
r = await run([done('a'), done('a'), null]);
assert.strictEqual(r.color, warning, r.text);
assert.ok(r.text.includes('Deleted 1 of 3') && r.text.includes('2 unexpected results'), r.text);
r = await run([done('a'), done('b'), { path: '/x/c', code: 'would_delete' }]);
assert.strictEqual(r.color, warning, r.text);
assert.ok(r.text.includes('Outcome unknown: 1.'), r.text);
r = await run([done('a'), done('b'), done('c')]);
assert.strictEqual(r.color, 'var(--color-status-good)', r.text);
`)
}

const idle = `
const assertIdle = () => {
  assert.strictEqual(panel(), 'none');
  for (const id of ['cleanUpBtn', 'deleteSelectedBtn', 'cleanupConfirmBtn', 'cleanupCancelBtn']) assert.ok(!button(id).disabled, id);
};
`

func TestExceptionWhileReportingClearsTheBusyState(t *testing.T) {
	runOrphanPage(t, idle+`
orphans = [orphan('a')];
await fetchOrphans();
console.error = () => {};
// An error that cannot be turned into text.
api['/api/orphans/delete-listed'] = () => [200, { results: [{ path: '/x/a', code: 'failed', error: { toString: 1 } }] }];
await showCleanupConfirmPanel();
await confirmDelete();
assertIdle();
const r = result();
assert.strictEqual(r.color, 'var(--color-status-warning)', r.text);
assert.ok(r.text.includes('Outcome unknown'), r.text);
`)
}

func TestHungDeletionTimesOutAsUnknown(t *testing.T) {
	runOrphanPage(t, idle+`
orphans = [orphan('a')];
await fetchOrphans();
assert.ok(deleteTimeoutMs > 10 * 60000, 'shorter than the server write deadline');
deleteTimeoutMs = 20;
setTimeout(() => {}, 5000); // the abort timer alone does not keep node running
api['/api/orphans/delete-listed'] = () => new Promise(() => {});
await showCleanupConfirmPanel();
const gets = requests.filter(u => u === '/api/orphans').length;
await confirmDelete();
assertIdle();
assert.ok(result().text.includes('Outcome unknown'), result().text);
assert.strictEqual(requests.filter(u => u === '/api/orphans').length, gets + 1);
`)
}

func TestListFailureKeepsRowsAndSelection(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b')];
const list = api['/api/orphans'];
api['/api/orphans'] = () => [500, { error: 'list PVs: boom' }];
assert.strictEqual(await fetchOrphans(), false);
assert.ok(text('orphanLoadError').includes('list PVs: boom') && !text('orphanLoadError').includes('out of date'));
assert.ok(rows.includes('Not loaded') && !rows.includes('/x/'), rows);
api['/api/orphans'] = list;
await fetchOrphans();
assert.strictEqual(text('orphanLoadError'), '');
tick('a');
api['/api/orphans'] = () => [500, { error: 'list PVs: boom' }];
await fetchOrphans();
assert.ok(text('orphanLoadError').includes('list PVs: boom') && text('orphanLoadError').includes('out of date'));
assert.ok(rows.includes('/x/a') && rows.includes('/x/b'));
assert.deepStrictEqual(checked(), paths('a'));
assert.strictEqual(text('selectedCount'), '1');
// A lost deletion answer followed by a failed load does not claim a refresh.
api['/api/orphans/delete-listed'] = () => { throw new TypeError('Failed to fetch'); };
const down = api['/api/orphans'];
api['/api/orphans'] = list;
await fetchOrphans();
deleteSelectedOrphans();
api['/api/orphans'] = down;
await confirmDelete();
assert.ok(result().text.includes('could not be refreshed'), result().text);
assert.ok(rows.includes('/x/a'));
// The preview reports the failure and opens nothing.
api['/api/orphans'] = list;
await fetchOrphans();
api['/api/orphans'] = down;
await showCleanupConfirmPanel();
assert.notStrictEqual(panel(), 'flex');
assert.ok(text('error').includes('list PVs: boom'));
assert.strictEqual(document.getElementById('cleanupResultPanel').style.display, 'none');
assert.strictEqual(document.activeElement, button('orphansTitle'));
`)
}

func TestSingularAndPluralEnglish(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a')];
await fetchOrphans();
assert.strictEqual(text('orphanInfo'), '1 orphaned directory found');
tick('a');
deleteSelectedOrphans();
assert.strictEqual(text('cleanupConfirmMessage'), 'Delete this 1 orphaned directory? This action cannot be undone!');
await confirmDelete();
assert.strictEqual(result().text, 'Successfully deleted 1 of 1 directory.');
orphans = [orphan('a'), orphan('b')];
await showCleanupConfirmPanel();
assert.ok(text('cleanupConfirmMessage').includes('Delete these 2 directories past the grace period?'));
failures['/x/a'] = failures['/x/b'] = 'busy';
await confirmDelete();
assert.strictEqual(result().text.split('\n')[0],
  'Deletion failed for 2 of 2 directories. A failed directory may be partly removed. Scanned: 7 directories.');
toggleLanguage();
await settle();
const head = result().text.split('\n')[0];
assert.ok(head.startsWith('디렉토리 2개 중 2개의 삭제에 실패했습니다.') && head.endsWith('.') && !head.includes('{') && !head.includes(':.'), head);
`)
}

func TestFocusAndLoadingTextThroughTheFlow(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a')];
await fetchOrphans();
const list = api['/api/orphans'], slow = later();
api['/api/orphans'] = () => slow.wait.then(list);
let pending = showCleanupConfirmPanel();
assert.ok(result().text.includes('Loading'), result().text);
assert.strictEqual(document.activeElement, button('cleanupResultMessage'));
press({ target: button('cleanupResultMessage') });
assert.strictEqual(document.getElementById('cleanupResultPanel').style.display, 'none');
assert.strictEqual(document.activeElement, button('cleanUpBtn'));
slow.release();
await pending;
api['/api/orphans'] = list;
await showCleanupConfirmPanel();
const box = button('cleanupConfirmPanel');
assert.deepStrictEqual(box.scrolled, { block: 'start' });
assert.strictEqual(document.activeElement, button('cleanupCancelBtn'));
assert.deepStrictEqual(button('cleanupCancelBtn').focusOptions, { preventScroll: true });
const run = later(), real = api['/api/orphans/delete-listed'];
api['/api/orphans/delete-listed'] = o => run.wait.then(() => real(o));
pending = button('cleanupConfirmBtn').onclick();
assert.strictEqual(document.activeElement, box);
press({ target: box });
assert.strictEqual(document.activeElement, box);
run.release();
await pending;
assert.strictEqual(document.activeElement, button('cleanUpBtn'));
`)
	for _, want := range []string{`id="cleanupConfirmPanel" tabindex="-1"`, `id="cleanupResultMessage" tabindex="-1"`} {
		if !strings.Contains(dashboardHTML, want) {
			t.Errorf("not focusable: %s", want)
		}
	}
}

// "Nothing was deleted" only for refusals made before any removal: a failed one
// may have removed part of the directory.
func TestFailedRemovalDoesNotClaimNothingWasDeleted(t *testing.T) {
	runOrphanPage(t, `
const run = async results => {
  orphans = [orphan('a'), orphan('b')];
  await fetchOrphans();
  api['/api/orphans/delete-listed'] = () => [200, { scanned: 1, results }];
  await showCleanupConfirmPanel();
  await confirmDelete();
  return result();
};
const failed = n => ({ path: '/x/' + n, code: 'failed', error: 'msg-' + n });
const grace = n => ({ path: '/x/' + n, code: 'grace_period' });
for (const results of [[failed('a'), failed('b')], [failed('a'), grace('b')]]) {
  const r = await run(results);
  assert.strictEqual(r.color, 'var(--color-status-critical)', r.text);
  const head = r.text.split('\\n')[0];
  assert.ok(head.startsWith('Deletion failed') && head.includes('partly removed') && !r.text.includes('Nothing was deleted'), r.text);
  assert.ok(r.text.includes('/x/a: msg-a'), r.text);
  toggleLanguage();
  await settle();
  assert.ok(result().text.includes('일부만 삭제') && !result().text.includes('아무것도 삭제'), result().text);
  toggleLanguage();
  await settle();
}
const r = await run([grace('a'), grace('b')]);
assert.ok(r.text.startsWith('Nothing was deleted.') && !r.text.includes('partly'), r.text);
`)
}

func TestCompactReplayIsAWarning(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b'), orphan('c')];
await fetchOrphans();
await showCleanupConfirmPanel();
api['/api/orphans/delete-listed'] = () => [200, { code: 'result_too_large', error: 'server text', cleaned: 2, notDeleted: 1 }];
await confirmDelete();
const r = result();
assert.strictEqual(r.color, 'var(--color-status-warning)', r.text);
assert.ok(r.text.includes('already finished: 2 deleted, 1 not deleted'), r.text);
assert.ok(!/Nothing was deleted|Successfully|Outcome unknown/.test(r.text), r.text);
toggleLanguage();
await settle();
assert.ok(result().text.includes('이미 끝났습니다'), result().text);
`)
}

func TestTooManyPathsAndTooManyRunsAreRefusals(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a')];
for (const [status, body] of [[413, { error: 'too many paths' }], [429, { error: 'too many runs', code: 'too_many_runs' }]]) {
  await fetchOrphans();
  api['/api/orphans/delete-listed'] = () => [status, body];
  await showCleanupConfirmPanel();
  await confirmDelete();
  const r = result();
  assert.strictEqual(r.color, 'var(--color-status-critical)', r.text);
  assert.ok(r.text.includes('deleted nothing for it') && r.text.includes('Reason: ' + body.error), r.text);
}
`)
}

func TestFailedScanIsShown(t *testing.T) {
	runOrphanPage(t, `
api['/api/orphans/scan'] = () => [500, { error: 'list PVs: boom' }];
await scanOrphans();
assert.ok(text('error').includes('list PVs: boom'), text('error'));
assert.ok(!text('cleanupResultMessage').includes('Scan completed'));
`)
}

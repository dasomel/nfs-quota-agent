package ui

import (
	"encoding/json"
	"regexp"
	"testing"
)

// A refusal answers one request. A re-send can reach another agent after the
// first one deleted, also a restarted agent, so the page must not say that
// nothing was deleted.
func TestWholeRequestRefusalSaysOnlyWhatIsKnown(t *testing.T) {
	runOrphanPage(t, `
const known = 'This agent refused the request and deleted nothing for it. An earlier attempt may already have deleted directories; the list has been refreshed — check it.';
for (const [status, body] of [[400, { error: 'agent not available' }], [403, { error: 'dry-run mode' }], [409, { error: 'standby' }],
    [413, { error: 'too many paths' }], [422, { error: 'reused', code: 'request_id_reused' }],
    [429, { error: 'too many runs', code: 'too_many_runs' }],
    [500, { error: 'list PVs: boom', code: 'scan_failed' }]]) {
  orphans = [orphan('a'), orphan('b')];
  await fetchOrphans();
  tick('a', 'b');
  // Another agent already removed a.
  api['/api/orphans/delete-listed'] = () => { orphans = orphans.filter(o => o.dirName !== 'a'); return [status, body]; };
  deleteSelectedOrphans();
  const gets = requests.filter(u => u === '/api/orphans').length;
  await confirmDelete();
  const r = result();
  assert.strictEqual(r.color, 'var(--color-status-critical)', r.text);
  assert.ok(r.text.startsWith(known) && r.text.includes(body.error) && !r.text.includes('Nothing was deleted'), r.text);
  assert.strictEqual(requests.filter(u => u === '/api/orphans').length, gets + 1);
  assert.ok(text('orphanSelectionNotice').includes('/x/a') && !text('orphanSelectionNotice').includes('/x/b'), status + ' ' + text('orphanSelectionNotice'));
  toggleLanguage();
  await settle();
  assert.ok(result().text.includes('앞선 시도에서 디렉토리가 이미 삭제되었을 수 있습니다') && !result().text.includes('아무것도 삭제하지 않았습니다'), result().text);
  toggleLanguage();
  await settle();
  tick('b');
  orphans = [];
  await fetchOrphans();
  orphans = [orphan('b')];
  await fetchOrphans();
}
// A refresh that fails is not claimed.
orphans = [orphan('a')];
await fetchOrphans();
api['/api/orphans/delete-listed'] = () => [409, { error: 'standby' }];
await showCleanupConfirmPanel();
api['/api/orphans'] = () => [500, { error: 'boom' }];
await confirmDelete();
assert.ok(result().text.includes('could not be refreshed') && !result().text.includes('has been refreshed'), result().text);
`)
}

func TestUnsupportedAndUnknownReportDroppedSelection(t *testing.T) {
	runOrphanPage(t, `
for (const [status, body] of [[404, { error: 'no such route' }], [502, { error: 'bad gateway' }],
    [429, { error: 'still running', code: 'run_in_progress' }],
    [429, { error: 'busy decoding', code: 'too_many_requests' }]]) {
  orphans = [orphan('a'), orphan('b')];
  await fetchOrphans();
  tick('a', 'b');
  api['/api/orphans/delete-listed'] = () => { orphans = [orphan('b')]; return [status, body]; };
  deleteSelectedOrphans();
  // A timed refresh during the run must not swallow the notice.
  const answer = api['/api/orphans/delete-listed'], slow = later();
  api['/api/orphans/delete-listed'] = o => slow.wait.then(() => answer(o));
  const run = button('cleanupConfirmBtn').onclick();
  orphans = [orphan('b')];
  await fetchOrphans();
  slow.release();
  await run;
  await settle();
  assert.ok(text('orphanSelectionNotice').includes('/x/a') && !text('orphanSelectionNotice').includes('/x/b'), status + ' ' + text('orphanSelectionNotice'));
  if (status !== 404) {
    const r = result().text;
    assert.ok(r.startsWith('Outcome unknown') && r.includes('The list has been refreshed') && !r.includes('deleted nothing'), r);
  }
}
`)
}

func TestNoResultForAnyPathIsOneUnknownOutcome(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b')];
await fetchOrphans();
api['/api/orphans/delete-listed'] = () => [200, { scanned: 1, results: [] }];
await showCleanupConfirmPanel();
await confirmDelete();
const head = result().text.split('\n')[0];
assert.strictEqual(result().color, 'var(--color-status-warning)');
assert.ok(head.startsWith('Outcome unknown') && !head.includes('Deleted 0') && head.split('nknown').length === 2, head);
`)
}

func TestAnswerThatIsNotJSONHidesTheParserError(t *testing.T) {
	runOrphanPage(t, `
for (const status of [200, 502]) {
  orphans = [orphan('a')];
  await fetchOrphans();
  api['/api/orphans/delete-listed'] = () => [status, new SyntaxError("Unexpected token '<' is not valid JSON")];
  await showCleanupConfirmPanel();
  await confirmDelete();
  const r = result().text;
  assert.ok(r.includes('Outcome unknown') && r.includes('the answer was not from the agent (not JSON)') && r.includes('HTTP ' + status), r);
  assert.ok(!r.includes('Unexpected token'), r);
  toggleLanguage();
  await settle();
  assert.ok(result().text.includes('JSON이 아닙니다'), result().text);
  toggleLanguage();
  await settle();
}
`)
}

// dismiss is what the Dismiss button of the result panel runs.
func dismiss(t *testing.T) string {
	t.Helper()
	m := regexp.MustCompile(`<button[^>]*onclick="([^"]*)"[^>]*data-i18n="dismiss"`).FindStringSubmatch(dashboardHTML)
	if m == nil {
		t.Fatal("Dismiss button not found")
	}
	quoted, _ := json.Marshal(m[1])
	return "const dismiss = () => eval(" + string(quoted) + ");\n"
}

func TestDismissDuringThePreviewCancelsIt(t *testing.T) {
	runOrphanPage(t, dismiss(t)+`
orphans = [orphan('a')];
await fetchOrphans();
const list = api['/api/orphans'];
for (const cancel of [dismiss, () => press({})]) {
  const slow = later();
  api['/api/orphans'] = () => slow.wait.then(list);
  const pending = showCleanupConfirmPanel();
  cancel();
  assert.ok(!button('cleanUpBtn').disabled && !button('deleteSelectedBtn').disabled);
  assert.strictEqual(document.activeElement, button('cleanUpBtn'));
  slow.release();
  await pending;
  await settle();
  assert.notStrictEqual(panel(), 'flex');
  assert.strictEqual(document.getElementById('cleanupResultPanel').style.display, 'none');
}
`)
}

func TestProgressCannotBeDismissedWhileDeleting(t *testing.T) {
	runOrphanPage(t, dismiss(t)+`
orphans = [orphan('a')];
await fetchOrphans();
const real = api['/api/orphans/delete-listed'], slow = later();
api['/api/orphans/delete-listed'] = o => slow.wait.then(() => real(o));
await showCleanupConfirmPanel();
const run = button('cleanupConfirmBtn').onclick();
assert.strictEqual(button('cleanupDismissBtn').style.display, 'none');
dismiss();
assert.strictEqual(document.getElementById('cleanupResultPanel').style.display, 'flex');
assert.strictEqual(document.activeElement, button('cleanupConfirmPanel'));
slow.release();
await run;
assert.strictEqual(button('cleanupDismissBtn').style.display, '');
dismiss();
assert.strictEqual(document.getElementById('cleanupResultPanel').style.display, 'none');
`)
}

func TestFailedScanReplacesTheEarlierSuccess(t *testing.T) {
	runOrphanPage(t, `
for (const failure of [() => [500, { error: 'list PVs: boom' }], () => { throw new TypeError('Failed to fetch'); }]) {
  api['/api/orphans/scan'] = () => [200, { count: 1 }];
  await scanOrphans();
  await settle();
  assert.ok(result().text.includes('Scan completed'), result().text);
  api['/api/orphans/scan'] = failure;
  await scanOrphans();
  assert.ok(!result().text.includes('Scan completed') && result().text.includes('Scan failed'), result().text);
  assert.strictEqual(result().color, 'var(--color-status-critical)');
}
`)
}

func TestNamesThatAreNotUTF8CannotBeSelectedOrPreviewed(t *testing.T) {
	runOrphanPage(t, `
// The broken name arrives with a replacement character, and so may equal a real one.
orphans = [orphan('a'), orphan('b\ufffd', { invalidName: true }), orphan('b\ufffd')];
await fetchOrphans();
assert.strictEqual(boxes.filter(b => !b.disabled).length, 2);
assert.ok(rows.includes('cannot be deleted from the dashboard — remove it on the host'), rows);
orphans = [orphan('a'), orphan('c\ufffd', { invalidName: true })];
await fetchOrphans();
await showCleanupConfirmPanel();
assert.strictEqual(listed().length, 1);
assert.ok(text('cleanupConfirmMessage').includes('In grace period (kept): 0.') &&
  text('cleanupConfirmMessage').includes('1 cannot be deleted from the dashboard'), text('cleanupConfirmMessage'));
await confirmDelete();
assert.deepStrictEqual(sent()[0].body.paths, paths('a'));
// Nothing else to delete: say why, not that nothing is past its grace period.
await showCleanupConfirmPanel();
assert.notStrictEqual(panel(), 'flex');
assert.ok(result().text.includes('1 cannot be deleted from the dashboard') && !result().text.includes('past its grace period yet'), result().text);
`)
}

// A broken name may arrive equal to a real one; only the real one is sent.
func TestDeleteSelectedLeavesOutTheAlteredTwinOfAName(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('b\ufffd', { invalidName: true }), orphan('b\ufffd')];
await fetchOrphans();
tick('b\ufffd');
await deleteSelectedOrphans();
assert.strictEqual(listed().length, 1);
await confirmDelete();
assert.deepStrictEqual(sent()[0].body.paths, paths('b\ufffd'));
`)
}

func TestSelectionWhoseNameBecomesInvalidIsDroppedAndReported(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('b\ufffd')];
await fetchOrphans();
tick('b\ufffd');
// The real directory is gone and one with a broken name arrives as the same path.
orphans = [orphan('b\ufffd', { invalidName: true })];
await fetchOrphans();
assert.ok(text('orphanSelectionNotice').includes('/x/b\ufffd'), text('orphanSelectionNotice'));
orphans = [orphan('b\ufffd')];
await fetchOrphans();
assert.deepStrictEqual(checked(), []);
`)
}

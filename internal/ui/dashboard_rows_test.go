package ui

import "testing"

// Two volumes with their file lists open.
const twoOpenRows = tableNodes + `
const find = nodes('quotaTable');
const search = document.getElementById('searchInput');
api['/api/quotas'] = [row({ directory: 'aaa', path: '/x/aaa', pvName: 'pv-a' }), row({ directory: 'bbb', path: '/x/bbb', pvName: 'pv-b' })];
api[filesURL('/x/aaa')] = files('aaa-file');
api[filesURL('/x/bbb')] = files('bbb-file');
await fetchQuotas();
await toggleFileList(openRow('/x/aaa', 'pv-a', 0));
await toggleFileList(openRow('/x/bbb', 'pv-b', 1));
const open = () => html('quotaTable').split('aria-expanded="true"').length - 1;
`

func TestFilteredRowsFilesAreNotWrittenElsewhere(t *testing.T) {
	runRefreshPage(t, twoOpenRows+`
search.value = 'bbb';
applyQuotaView();
api[filesURL('/x/aaa')] = files('aaa-new');
const before = count(filesURL('/x/aaa'));
await fetchQuotas();
await settle();
assert.ok(find.list('/x/bbb').includes('bbb-file') && !find.list('/x/bbb').includes('aaa-'), find.list('/x/bbb'));
assert.strictEqual(count(filesURL('/x/aaa')), before, 'a row that is not shown is not loaded');
// The row comes back expanded, with its files loaded again.
search.value = '';
applyQuotaView();
await settle();
assert.strictEqual(open(), 2);
assert.ok(find.list('/x/aaa').includes('aaa-new'), find.list('/x/aaa'));
assert.ok(find.list('/x/bbb').includes('bbb-file'));
`)
}

func TestFilesAnsweringForARowThatIsNotShown(t *testing.T) {
	runRefreshPage(t, twoOpenRows+`
const slow = later();
api[filesURL('/x/aaa')] = () => slow.wait.then(() => [200, files('late-file')]);
const load = fetchQuotas();
await load;
// No rows at all, so no file list exists.
search.value = 'nothing matches';
applyQuotaView();
const errors = [];
process.on('unhandledRejection', e => errors.push(e));
slow.release();
await settle();
assert.deepStrictEqual(errors, []);
// A volume that is gone is forgotten.
search.value = '';
api['/api/quotas'] = [row({ directory: 'bbb', path: '/x/bbb', pvName: 'pv-b' })];
await fetchQuotas();
await settle();
assert.strictEqual(open(), 1);
assert.strictEqual(openRows.quota.size, 1);
assert.ok(find.list('/x/bbb').includes('bbb-file'), find.list('/x/bbb'));
`)
}

// Names and paths are cluster data: two PVs on one path, with characters that
// would break a selector or an attribute.
func TestRowsSharingAPathKeepTheirOwnState(t *testing.T) {
	runRefreshPage(t, tableNodes+`
const find = nodes('quotaTable');
const one = 'pv-"one"]\\', two = "pv-'two'[<&";
const path = '/x/sh"ar]\\ed';
const rows = usedStr => [one, two].map(pvName => row({ directory: 'shared', path, pvName, usedStr }));
api['/api/quotas'] = rows('1 B');
api[filesURL(path)] = files('old-file');
await fetchQuotas();
await toggleFileList(openRow(path, two, 1));
const lists = () => [one, two].map(pv => find.list(JSON.stringify([pv, path])));
const expanded = () => [...html('quotaTable').matchAll(/aria-expanded="(\w+)"/g)].map(m => m[1]);
const focused = find('focus', 'row:' + JSON.stringify([two, path]));
assert.ok(focused, 'no row identity for the second PV');
focused.focus();
api['/api/quotas'] = rows('2 B');
await fetchQuotas();
await settle();
assert.deepStrictEqual(expanded(), ['false', 'true']);
assert.strictEqual(document.activeElement.dataset.focus, 'row:' + JSON.stringify([two, path]));
await toggleFileList(openRow(path, one, 0));
api[filesURL(path)] = files('new-file');
await fetchQuotas();
await settle();
assert.ok(lists().every(l => l.includes('new-file')), lists().join('|'));
`)
}

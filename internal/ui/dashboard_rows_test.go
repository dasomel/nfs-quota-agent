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

// Names and paths are cluster data, with characters that would break a selector
// or an attribute. Two PVs on one path are a directory row and a row without one.
func TestRowsSharingAPathKeepTheirOwnState(t *testing.T) {
	runRefreshPage(t, tableNodes+`
const find = nodes('quotaTable');
const one = 'pv-"one"]\\', two = "pv-'two'[<&";
const path = '/x/sh"ar]\\ed', other = "/x/sh'ar[<&";
const rows = usedStr => [row({ directory: 'shared', path, pvName: one, usedStr }), row({ directory: 'other', path: other, pvName: two, usedStr }),
  row({ directory: 'shared', path, pvName: two, usageKnown: false, sharedPath: true })];
api['/api/quotas'] = rows('1 B');
api[filesURL(path)] = files('old-file');
api[filesURL(other)] = files('other-file');
await fetchQuotas();
assert.strictEqual(new Set(rows('1 B').map(rowKey)).size, 3);
await toggleFileList(openRow(other, two, 1));
const lists = () => [path, other].map(p => find.list(JSON.stringify([p])));
const expanded = () => [...html('quotaTable').matchAll(/aria-expanded="(\w+)"/g)].map(m => m[1]).sort();
const focused = find('focus', 'row:' + rowKey(rows('1 B')[1]));
assert.ok(focused, 'no row identity for the second directory');
focused.focus();
api['/api/quotas'] = rows('2 B');
await fetchQuotas();
await settle();
assert.deepStrictEqual(expanded(), ['false', 'true']);
assert.strictEqual(document.activeElement.dataset.focus, 'row:' + rowKey(rows('2 B')[1]));
await toggleFileList(openRow(path, one, 0));
api[filesURL(path)] = files('new-file');
await fetchQuotas();
await settle();
assert.ok(lists()[0].includes('new-file') && lists()[1].includes('other-file'), lists().join('|'));
`)
}

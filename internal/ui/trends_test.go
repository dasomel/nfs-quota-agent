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

import "testing"

const trendFixture = `
const day = 86400;
const win = (spanSeconds, complete) => ({ spanSeconds, complete });
const trend = o => Object.assign({ path: '/x/t', dirName: 't', currentStr: '1 B', quota: 0, quotaStr: '0 B',
  change24h: 1024, change7d: 2048, change30d: 3072, trend: 'up',
  changeWindows: { '24h': win(day, true), '7d': win(7 * day, true), '30d': win(30 * day, true) } }, o);
const note = () => document.getElementById('trendCoverageNote');
`

// #303: a change measured over less than its column says must not look like a
// full-window figure.
func TestTrendsMarkIncompleteWindows(t *testing.T) {
	runPage(t, trendFixture+`
const short = win(2 * day + 3 * 3600, false);
renderTrends([trend({ changeWindows: { '24h': win(day, true), '7d': short, '30d': short } })]);
assert.ok(html('trendTable').includes('<td>+1 KiB</td>'), 'complete window renders as before');
assert.ok(!html('trendTable').includes('<td>+2 KiB</td>') && !html('trendTable').includes('<td>+3 KiB</td>'), 'bare incomplete figure');
assert.strictEqual(html('trendTable').split('<div class="secondary">over 2d 3h</div>').length - 1, 2);
assert.ok(html('trendTable').includes('title="History does not go back the full window yet."'));
assert.strictEqual(note().style.display, '');
assert.strictEqual(note().textContent, 'History covers 2d 3h; changes over longer windows are computed from the oldest sample available.');

// No baseline at all: a dash, whatever the number says.
renderTrends([trend({ change24h: 0, change7d: 2048, change30d: 0, changeWindows: { '24h': win(0, false), '7d': { complete: false }, '30d': win(0, false) } })]);
assert.strictEqual(html('trendTable').split('<td title="History does not go back the full window yet.">-</td>').length - 1, 3);
assert.ok(!/0 B|\+0|\+2 KiB/.test(html('trendTable')), html('trendTable'));
assert.strictEqual(note().style.display, 'none');

// Everything complete, and a response without the field: as before.
for (const t of [trend({}), trend({ changeWindows: undefined }), trend({ changeWindows: {} })]) {
  renderTrends([t]);
  for (const c of ['+1 KiB', '+2 KiB', '+3 KiB']) assert.ok(html('trendTable').includes('<td>' + c + '</td>'), c);
  assert.strictEqual(note().style.display, 'none');
}
renderTrends([trend({ changeWindows: { '24h': short, '7d': short, '30d': short } })]);
renderTrends([]);
assert.strictEqual(note().style.display, 'none');

// Incomplete values still sort by their number.
allTrends = [trend({ dirName: 'big', change30d: 4096, changeWindows: { '30d': short } }), trend({ dirName: 'small', change30d: 1 })];
sortTrends('change30d');
assert.ok(html('trendTable').indexOf('>small<') < html('trendTable').indexOf('>big<'));
`)
}

func TestTrendsSpanFormatAndKorean(t *testing.T) {
	runPage(t, trendFixture+`
assert.deepStrictEqual([90, 3 * 3600, 2 * day + 3 * 3600, 31 * day, day + 300, 0].map(formatSpan),
  ['1m 30s', '3h', '2d 3h', '31d', '1d', '0s']);
currentLang = 'ko';
assert.strictEqual(formatSpan(2 * day + 3 * 3600), '2일 3시간');
renderTrends([trend({ changeWindows: { '30d': win(2 * day, false) } })]);
assert.ok(html('trendTable').includes('2일 동안') && note().textContent.includes('2일'));
assert.deepStrictEqual(Object.keys(translations.ko).sort(), Object.keys(translations.en).sort());
for (const k of ['unitDay', 'unitHour', 'unitMinute', 'unitSecond', 'overSpan', 'incompleteWindowHint', 'historyCoverageNote', 'historyAvailableFrom']) {
  assert.ok(translations.en[k] && translations.ko[k], k);
}
`)
}

// The custom range is the only view that asks /api/history.
func TestTrendsCustomRangeSaysWhereDataStarts(t *testing.T) {
	runPage(t, trendFixture+`
const chartNote = document.getElementById('trendsCoverageFrom');
allTrends = [trend({ path: '/x/a' }), trend({ path: '/x/b' })];
document.getElementById('trendsCustomStart').value = '2026-01-01T00:00';
document.getElementById('trendsCustomEnd').value = '2026-02-01T00:00';
trendsRangeMode = 'custom';
const answer = (a, b) => {
  globalThis.fetch = async url => ({ status: 200, ok: true, json: async () => ({ history: [], coverage: url.includes('%2Fa') ? a : b }) });
};
const fmt = s => new Date(s).toLocaleString(undefined, { year: 'numeric', month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', timeZoneName: 'short' });
answer({ availableFrom: '2026-01-20T10:00:00Z', complete: false }, { availableFrom: '2026-01-10T10:00:00Z', complete: false });
await applyTrendsCustomRange();
assert.strictEqual(chartNote.style.display, '');
assert.strictEqual(chartNote.textContent, 'Data is available from ' + fmt('2026-01-10T10:00:00Z') + '.');
// A preset range does not keep the note.
document.getElementById('trendsRangeSelect').value = '24h';
onTrendsRangeChange();
assert.strictEqual(chartNote.style.display, 'none');
trendsRangeMode = 'custom';
for (const [a, b] of [[{ complete: true }, { availableFrom: '2026-01-10T10:00:00Z', complete: false }], [undefined, undefined], [{ complete: false }, { complete: false }]]) {
  answer(a, b);
  await applyTrendsCustomRange();
  assert.strictEqual(chartNote.style.display, 'none', JSON.stringify([a, b]));
}
assert.strictEqual(document.getElementById('error').textContent, '');
`)
}

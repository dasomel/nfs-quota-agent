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
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// pageHarness runs the page's whole script against a minimal DOM: elements keep
// what the script writes to them, and fetch answers from `api`. It checks what
// the script renders, not layout.
const pageHarness = `
const assert = require('assert');
function element() {
  const el = { innerHTML: '', textContent: '', value: '', title: '', style: {}, dataset: {}, listeners: {},
    classList: { add() {}, remove() {}, toggle() {}, contains() { return false; } },
    addEventListener(t, f) { el.listeners[t] = f; }, querySelector: () => element(),
    attributes: {}, setAttribute(k, v) { el.attributes[k] = String(v); }, removeAttribute(k) { delete el.attributes[k]; }, getAttribute: k => el.attributes[k] ?? null,
    querySelectorAll: () => [],
    closest: sel => (sel.includes('dialog') ? null : element()), dispatchEvent() {},
    focus(o) { document.activeElement = el; el.focusOptions = o; }, appendChild() {},
    scrollIntoView(o) { el.scrolled = o; } };
  const child = { scrollTop: 0, children: [] };
  Object.defineProperty(el, 'firstElementChild', { get: () => (el.innerHTML ? child : null) });
  return el;
}
const elements = new Map();
const keydown = [];
const docEvents = {}, winEvents = {};
globalThis.location = { hash: '' };
globalThis.history = { replaceState(_, __, url) { location.hash = url; } };
globalThis.document = {
  getElementById(id) { if (!elements.has(id)) elements.set(id, element()); return elements.get(id); },
  querySelector: () => element(), querySelectorAll: () => [],
  addEventListener(t, f) { if (t === 'keydown') keydown.push(f); else docEvents[t] = f; },
  activeElement: { tagName: 'BODY' }, body: element(), createElement: element, documentElement: element(), title: '',
};
globalThis.window = { addEventListener(t, f) { winEvents[t] = f; }, innerHeight: 900, scrollY: 0 };
const store = () => ({ getItem: () => null, setItem() {}, removeItem() {} });
globalThis.localStorage = store();
globalThis.sessionStorage = store();
const api = { '/api/quotas': [], '/api/config': {}, '/api/quota-reasons': {
    EnforcementFailed: { limitInForce: 'unknown', en: { explanation: 'generic-why', nextStep: 'generic-next' } },
    LimitsNotEnforced: { limitInForce: 'none', en: { explanation: 'w', nextStep: 'n' } },
    FilesystemUnavailable: { limitInForce: 'none', en: { explanation: 'w', nextStep: 'n' } },
    StorageClassBindingPathFallbackRejected: { limitInForce: 'previous', en: { explanation: 'w', nextStep: 'n' } } },
  '/api/status': { disk: { usedPct: 1 }, summary: {}, pvStatusAvailable: true } };
const requests = [];
const posts = [];
// An api entry may be a function, answering [status, body, content type] for the
// request, or a promise of it. Throwing makes fetch reject; an Error body is not
// JSON. An aborted signal rejects, as fetch does.
globalThis.fetch = async (url, options = {}) => {
  requests.push(url);
  if (options.method === 'POST') posts.push({ url, body: JSON.parse(options.body || '{}') });
  const aborted = new Promise((_, reject) => {
    if (!options.signal) return;
    if (options.signal.aborted) return reject(options.signal.reason);
    options.signal.addEventListener('abort', () => reject(options.signal.reason));
  });
  const answer = typeof api[url] === 'function' ? api[url](options) : [200, api[url]];
  const [status, body, type = 'application/json', extra = {}] = await Promise.race([answer, aborted]);
  return { status, ok: status < 300, headers: { get: n => (n.toLowerCase() === 'content-type' ? type : extra[n] ?? null) }, json: async () => { if (body instanceof Error) throw body; return structuredClone(body); } };
};
const settle = () => new Promise(r => setTimeout(r, 10));
const html = id => document.getElementById(id).innerHTML;
const text = id => String(document.getElementById(id).textContent);
const row = o => Object.assign({ directory: 'd', path: '/x/d', used: 1, usedStr: '1 B', quota: 2, quotaStr: '2 B', usedPct: 50,
  status: 'ok', usageKnown: true, pvName: 'pv', namespace: 'ns', pvcName: 'c', quotaStatus: 'applied', quotaStatusReason: '' }, o);
`

// runPage evaluates the page script and then body inside one async function.
func runPage(t *testing.T, body string) {
	t.Helper()
	runScript(t, dashboardHTML, body)
}

// runScript is runPage for any version of the page; it returns what body printed.
func runScript(t *testing.T, page, body string) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	_, rest, ok := strings.Cut(page, "<script>")
	script, _, ok2 := strings.Cut(rest, "</script>")
	if !ok || !ok2 {
		t.Fatal("script not found in dashboard.html")
	}
	// The script's top-level let/function names must be visible to body. The exit
	// code is preset because node exits quietly when body waits on a promise
	// that nothing will settle.
	src := pageHarness + script + "\n;process.exitCode = 1;\n(async () => {\nawait settle();\n" + body +
		"\nprocess.exit(0);\n})().catch(e => { console.error(e); process.exit(1); });\n"
	file := filepath.Join(t.TempDir(), "page.js")
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- node from PATH running a script this test just wrote
	out, err := exec.Command(node, file).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return string(out)
}

// Anyone who can annotate a PV chooses the reason string.
func TestPageSurvivesPrototypeNamesInClusterData(t *testing.T) {
	runPage(t, `
const names = ['constructor', '__proto__', 'toString', 'hasOwnProperty'];
api['/api/quotas'] = names.map(n => row({ pvName: n, namespace: n, pvcName: n, directory: n, quotaStatus: 'failed', quotaStatusReason: n }));
await fetchQuotas();
assert.strictEqual(document.getElementById('error').textContent, '');
for (const n of names) {
  assert.ok(html('attentionBody').includes(n), 'list: ' + n);
  assert.ok(html('quotaTable').includes('data-copy="' + n + '"'), 'table: ' + n);
  assert.ok(html('namespace-summary-bars').includes('<strong>' + n + '</strong>'), 'namespace bar: ' + n);
}
assert.strictEqual(html('attentionBody').split('generic-why').length - 1, names.length);
`)
}

func TestFailedChipIsADashWhenApplyStatusIsUnavailable(t *testing.T) {
	runPage(t, `
api['/api/status'].pvStatusAvailable = false;
api['/api/quotas'] = [row({ pvName: '', quotaStatus: '' })];
await fetchStatus();
await fetchQuotas();
assert.strictEqual(text('failedCount'), '-');
assert.ok(document.getElementById('failedCount').title.length > 0);
api['/api/status'].pvStatusAvailable = true;
await fetchStatus();
assert.strictEqual(text('failedCount'), '0');
`)
}

func TestAttentionHeaderGivesTotalsAndNoLimitComesFirst(t *testing.T) {
	runPage(t, `
api['/api/quotas'] = [
  row({ pvName: 'ex', status: 'exceeded', usedPct: 100 }),
  row({ pvName: 'warn', status: 'warning', usedPct: 95 }),
  row({ pvName: 'f-high', quotaStatus: 'failed', quotaStatusReason: 'EnforcementFailed', usedPct: 80 }),
  row({ pvName: 'f-nolimit', quotaStatus: 'failed', quotaStatusReason: 'LimitsNotEnforced', usedPct: 1 }),
  row({ pvName: 'f-nodir', quotaStatus: 'failed', quotaStatusReason: 'FilesystemUnavailable', usageKnown: false, usedPct: 0 }),
  // No directory row, but the previous limit may still be in force.
  row({ pvName: 'f-sc', quotaStatus: 'failed', quotaStatusReason: 'StorageClassBindingPathFallbackRejected',
    usageKnown: false, usedPct: 0 }),
];
await fetchQuotas();
assert.strictEqual(text('attentionCounts'), ' (6): 4 failed, 1 exceeded, 1 warning');
const order = [...html('attentionBody').matchAll(/class="truncate" title="(f-[a-z]+|ex|warn)"/g)].map(m => m[1]);
assert.deepStrictEqual(order, ['f-nolimit', 'f-nodir', 'f-high', 'f-sc', 'ex', 'warn']);
`)
}

func TestFilterSurvivesRefreshAndSaysWhenNothingMatches(t *testing.T) {
	runPage(t, `
api['/api/quotas'] = [row({ directory: 'healthy' }), row({ directory: 'broken', quotaStatus: 'failed' })];
await fetchQuotas();
toggleStateFilter('failed');
await fetchQuotas();
assert.ok(html('quotaTable').includes('broken') && !html('quotaTable').includes('healthy'), 'filter lost on refresh');
toggleStateFilter('warning');
assert.ok(html('quotaTable').includes('No volume matches') && html('quotaTable').includes('clearFilters()'));
clearFilters();
assert.ok(html('quotaTable').includes('healthy'));
api['/api/quotas'] = [];
await fetchQuotas();
assert.ok(html('quotaTable').includes('No quotas found'));
`)
}

// The stub has no layout, so row positions are given: rows end at 200px steps.
func TestAttentionShowsRowsThatFitAndKeepsFocus(t *testing.T) {
	runPage(t, `
const body = document.getElementById('attentionBody');
api['/api/quotas'] = [row({ pvName: 'p1', quotaStatus: 'failed' })];
await fetchQuotas();
const items = [...Array(7)].map((_, i) => ({ hidden: false, getBoundingClientRect: () => ({ bottom: (i + 1) * 200 }) }));
body.firstElementChild.children.push(...items);
const button = document.getElementById('attentionMore');
fitAttention();
assert.deepStrictEqual(items.map(li => li.hidden), [false, false, false, false, true, true, true]);
assert.strictEqual(button.textContent, 'Show all 7');
toggleAttention();
assert.ok(items.every(li => !li.hidden));
assert.strictEqual(button.textContent, 'Show fewer');

// A refresh returns keyboard focus to the same copy button.
let focused = 0;
const copy = { tagName: 'BUTTON', dataset: { copy: 'p1' }, focus() { focused++; } };
document.activeElement = copy;
body.contains = el => el === copy;
body.querySelectorAll = () => [copy];
await fetchQuotas();
assert.strictEqual(focused, 1);
`)
}

// Each block fails if one earlier #301 correction is undone.
func TestPageKeepsEarlierCorrections(t *testing.T) {
	runPage(t, `
// Browser shortcuts (Cmd+R and friends) are left alone; plain r refreshes.
const press = o => keydown.forEach(f => f(Object.assign({ key: 'r', target: element(), preventDefault() {} }, o)));
for (const mod of ['metaKey', 'ctrlKey', 'altKey']) {
  const before = requests.length;
  press({ [mod]: true });
  await settle();
  assert.strictEqual(requests.length, before, mod);
}
const before = requests.length;
press({});
await settle();
assert.ok(requests.length > before);
// The subtitle counts directories with a quota, not all directories.
api['/api/status'].summary = { totalDirectories: 9, quotaDirectories: 4 };
await fetchStatus();
assert.strictEqual(text('quotaDirs'), '(4 with a quota)');
// No change and no quota are dashes in the trend table.
renderTrends([{ dirName: 't', currentStr: '1 B', quota: 0, quotaStr: '0 B', change24h: 0, change7d: -2048, change30d: 0, trend: 'flat' }]);
assert.ok(!html('trendTable').includes('0 B'), html('trendTable'));
assert.ok(html('trendTable').includes('<td>-</td>') && html('trendTable').includes('<td>-2 KiB</td>'));
// Namespace bars use the class that gives them a height.
renderNamespaceSummary([row({})]);
assert.ok(html('namespace-summary-bars').includes('class="ns-bar-bg"'));
`)
	if !regexp.MustCompile(`\.ns-bar-bg\s*\{[^}]*height:\s*[1-9]`).MatchString(dashboardHTML) {
		t.Error(".ns-bar-bg has no height, so namespace bars are invisible")
	}
}

// A PV without a directory row must still be found, and a reason code may only
// wrap between its words.
func TestSearchFindsRowsWithoutADirectory(t *testing.T) {
	runPage(t, `
api['/api/quotas'] = [row({ directory: 'healthy', path: '/x/healthy' }),
  row({ directory: '', path: '', pvName: 'pv-Outside', pvcName: 'claim-x', namespace: 'team-z', quotaStatus: 'failed',
    quotaStatusReason: 'LimitsNotEnforced', usageKnown: false })];
await fetchQuotas();
const search = document.getElementById('searchInput');
for (const query of ['pv-outside', 'claim-x', 'team-z', 'limitsnotenforced']) {
  search.value = query;
  applyQuotaView();
  assert.ok(html('quotaTable').includes('pv-Outside') && !html('quotaTable').includes('healthy'), query);
}
search.value = '';
applyQuotaView();
for (const id of ['quotaTable', 'attentionBody']) {
  assert.ok(html(id).includes('<span class="reason-code">Limits<wbr>Not<wbr>Enforced</span>'), id);
}
`)
}

// The list is cut where the screen ends, also when that leaves fewer than three
// rows, and never through a row.
func TestAttentionNeverCutsARow(t *testing.T) {
	runPage(t, `
const body = document.getElementById('attentionBody');
api['/api/quotas'] = [row({ pvName: 'p1', quotaStatus: 'failed' })];
await fetchQuotas();
const items = [...Array(4)].map((_, i) => ({ hidden: false, getBoundingClientRect: () => ({ bottom: 600 + i * 200 }) }));
body.firstElementChild.children.push(...items);
fitAttention();
assert.deepStrictEqual(items.map(li => li.hidden), [false, false, true, true]);
`)
}

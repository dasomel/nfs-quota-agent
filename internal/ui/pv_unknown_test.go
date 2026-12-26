package ui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestAPIsSayWhenPVsCouldNotBeListed(t *testing.T) {
	healthyReport(t)
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "pvc-a"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, cause := range []error{errors.New("forbidden"), context.DeadlineExceeded, nil} {
		client := fake.NewSimpleClientset(failedPV("a", "/export/pvc-a", "EnforcementFailed", ""),
			failedPV("gone", "/export/gone", "FilesystemUnavailable", ""))
		if cause != nil {
			client.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
				return true, nil, cause
			})
		}
		srv := &Server{basePath: base, nfsServerPath: "/export", client: client}
		var rows []map[string]any
		apiGet(t, srv.handleAPIQuotas, &rows)
		st := apiStatus(t, srv)
		summary := st["summary"].(map[string]any)
		known, present := st["pvKnown"]

		if cause == nil {
			if _, ok := rows[0]["pvKnown"]; ok || present || len(rows) != 2 || rows[0]["pvName"] != "a" || summary["failedCount"] != float64(2) {
				t.Errorf("healthy: rows %v, status %v", rows, st)
			}
			continue
		}
		if len(rows) != 1 || rows[0]["pvKnown"] != false || rows[0]["pvStatus"] != "unknown" || rows[0]["used"] == nil {
			t.Fatalf("%v: rows = %v", cause, rows)
		}
		for _, k := range []string{"pvName", "pvPhase", "pvcName", "namespace", "isBound", "quotaStatus", "quotaStatusReason", "enforcedLimitBytes"} {
			if v, ok := rows[0][k]; !ok || v != nil {
				t.Errorf("%v: %s = %v, want null", cause, k, v)
			}
		}
		if st["pvStatusAvailable"] != false || !present || known != false {
			t.Errorf("%v: status = %v", cause, st)
		}
		for _, k := range []string{"failedCount", "quotaStatusCounts"} {
			if v, ok := summary[k]; !ok || v != nil {
				t.Errorf("%v: summary.%s = %v, want null", cause, k, v)
			}
		}
	}
}

// A bulk cleanup that could not scan is not a cleanup that found nothing.
func TestCleanupDoesNotReportAFailedScanAsNothingToDo(t *testing.T) {
	agent := &fakeAgent{listErr: errors.New("list PVs: boom"), enableAutoCleanup: true,
		orphans: []OrphanInfo{{Path: "/x/a", CanDelete: true}}}
	srv := &Server{basePath: t.TempDir(), agent: agent}
	for _, body := range []string{`{"dryRun":true}`, `{"dryRun":false}`} {
		w := httptest.NewRecorder()
		srv.handleAPIOrphansCleanup(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		var reply map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &reply)
		if w.Code != http.StatusInternalServerError || reply["error"] != "list PVs: boom" || len(agent.removedPaths) != 0 {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
}

func TestPolicyEndpointsSayWhenAReadFailed(t *testing.T) {
	for _, read := range []struct{ verb, resource string }{
		{"list", "limitranges"}, {"list", "resourcequotas"}, {"get", "namespaces"},
	} {
		for _, cause := range []error{errors.New("read-broke"), context.DeadlineExceeded} {
			pv := failedPV("a", "/export/pvc-a", "", "")
			client := fake.NewSimpleClientset(pv, namespaceWithMax("ns"))
			client.PrependReactor(read.verb, read.resource, func(a ktesting.Action) (bool, runtime.Object, error) {
				if read.verb == "list" && a.GetNamespace() == "" {
					return false, nil, nil
				}
				return true, nil, cause
			})
			srv := &Server{basePath: t.TempDir(), client: client}
			for name, handler := range map[string]http.HandlerFunc{"policies": srv.handleAPIPolicies, "violations": srv.handleAPIViolations} {
				w := httptest.NewRecorder()
				handler(w, httptest.NewRequest(http.MethodGet, "/", nil))
				var reply map[string]any
				_ = json.Unmarshal(w.Body.Bytes(), &reply)
				if msg, _ := reply["error"].(string); w.Code != http.StatusInternalServerError || !strings.Contains(msg, cause.Error()) {
					t.Errorf("%s %s %s: %d %s", read.verb, read.resource, name, w.Code, w.Body)
				}
			}
		}
	}
}

func namespaceWithMax(name string) *v1.Namespace {
	return &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{"nfs.io/max-quota": "1Gi"}}}
}

// The policy lists already keep what they had and say so; this pins it.
func TestPagePolicyReadFailureKeepsThePreviousRows(t *testing.T) {
	runRefreshPage(t, `
api['/api/policies'] = { policies: [{ namespace: 'kept-ns', source: 'LimitRange' }], count: 1 };
api['/api/violations'] = { violations: [{ namespace: 'kept-v', pvcName: 'c', pvName: 'p', violationType: 'exceeds_max' }], count: 1 };
await fetchPolicies();
fail('/api/policies', 'failed to list LimitRanges'); fail('/api/violations', 'failed to list ResourceQuotas');
await fetchPolicies();
for (const [id, table, kept, why] of [['policiesError', 'policyTable', 'kept-ns', 'LimitRanges'], ['violationsError', 'violationTable', 'kept-v', 'ResourceQuotas']]) {
  assert.ok(shown(id) && text(id).includes(why) && /as of .*\d/.test(text(id)), text(id));
  assert.ok(html(table).includes(kept), html(table));
}
`)
}

// pvRows are what the server answers when it could, and could not, list PVs.
const pvRows = `
const listed = [row({ directory: 'one', path: '/x/one', pvName: 'pv-one', pvcName: 'claim-one', namespace: 'team-a', quotaStatus: 'failed',
    quotaStatusReason: 'EnforcementFailed' }),
  row({ directory: 'two', path: '/x/two', pvName: 'pv-two', pvcName: 'claim-two', namespace: 'team-a' })];
const noPV = { pvKnown: false, pvStatus: 'unknown', pvName: null, pvPhase: null, pvcName: null, namespace: null, isBound: null,
  quotaStatus: null, quotaStatusReason: null };
const unread = listed.map(r => Object.assign({}, r, noPV));
const status = pv => Object.assign({ disk: { usedPct: 1 }, summary: {}, pvStatusAvailable: pv }, pv ? {} : { pvKnown: false });
const down = () => { api['/api/quotas'] = unread; api['/api/status'] = status(false); };
const up = () => { api['/api/quotas'] = listed; api['/api/status'] = status(true); };
// An empty answer has no row to say it: the response header does.
const emptyUnread = () => [200, [], 'application/json', { 'X-NFS-Quota-PV-Known': 'false' }];
const load = async () => { await Promise.all([fetchStatus(), fetchQuotas()]); };
const visible = id => document.getElementById(id).style.display !== 'none';
`

func TestPageFirstLoadSaysPVUnknown(t *testing.T) {
	runRefreshPage(t, pvRows+`
down(); await load();
const table = html('quotaTable');
assert.ok(table.includes('PV unknown') && !table.includes('No PV') && !table.includes('null'), table);
assert.ok(visible('pvNoticeBox') && text('pvNotice').includes('PV information could not be read')
  && text('pvNotice').includes('without a directory'), text('pvNotice'));
assert.strictEqual(text('failedCount'), '-');
assert.ok(!html('attentionBody').includes('Nothing needs attention'), html('attentionBody'));
assert.ok(document.getElementById('namespace-summary-container').style.display !== 'none'
  && html('namespace-summary-bars').includes('PV information could not be read'), html('namespace-summary-bars'));
let csv = '';
downloadCSV = c => { csv = c; };
exportQuotasCSV();
assert.ok(csv.includes('unknown,unknown,unknown,1 B') && csv.trim().endsWith(',unknown'), csv);
toggleStateFilter('failed');
assert.ok(html('quotaTable').includes('cannot be answered') && !html('quotaTable').includes('No volume'), html('quotaTable'));
clearFilters();

// Said once: a refresh that changes nothing writes nothing to a live region.
let writes = 0;
for (const id of ['pvNotice', 'recoveryAnnounce', 'quotasError']) {
  let value = text(id);
  Object.defineProperty(document.getElementById(id), 'textContent', { get: () => value, set: v => { writes++; value = v; } });
}
await load();
assert.strictEqual(writes, 0);
toggleLanguage(); await settle();
assert.ok(html('quotaTable').includes('PV 알 수 없음') && text('pvNotice').includes('PV 정보를 읽지 못했습니다'), text('pvNotice'));
toggleLanguage(); await settle();

up(); await load();
assert.ok(!visible('pvNoticeBox') && text('pvNotice') === '', text('pvNotice'));
assert.ok(text('recoveryAnnounce').includes('PV information can be read again'), text('recoveryAnnounce'));
assert.strictEqual(text('failedCount'), '1');
assert.ok(html('namespace-summary-bars').includes('team-a'));

// An empty list is not "no volumes".
document.getElementById('quotaTable').innerHTML = '';
sourceState('quotas').okAt = null; allQuotas = [];
lastPV = { at: null, byPath: new Map(), noDirectory: [] };
api['/api/quotas'] = emptyUnread; api['/api/status'] = status(false);
await load();
assert.ok(!html('quotaTable').includes('No quotas found') && html('quotaTable').includes('PV information could not be read'), html('quotaTable'));
assert.ok(visible('pvNoticeBox'));
`)
}

// pvOutage is a healthy load, then an outage in which usage moved, "three" was
// removed and "four" was created.
const pvOutage = pvRows + `
listed[1] = Object.assign(listed[1], { usedPct: 88.2, usedStr: '88 B', used: 88 });
listed.push(row({ directory: 'three', path: '/x/three', pvName: 'pv-three', namespace: 'team-a' }));
const during = [Object.assign({}, unread[0]), Object.assign({}, unread[1], { usedPct: 143, usedStr: '143 B', used: 143, status: 'exceeded' }),
  Object.assign(row({ directory: 'four', path: '/x/four', used: 4 }), noPV)];
const outage = () => { api['/api/quotas'] = during; api['/api/status'] = status(false); };
const rowOf = (name, table = 'quotaTable') => html(table).split('<tr ').find(r => r.includes('>' + name + '</span>')) || '';
let csv = '';
downloadCSV = c => { csv = c; };
`

func TestPageShowsFreshUsageWhilePVsCannotBeListed(t *testing.T) {
	runRefreshPage(t, tableNodes+pvOutage+`
const find = nodes('quotaTable');
up(); await load();
assert.ok(!/as of/.test(html('quotaTable') + text('failedCount') + html('attentionBody') + html('namespace-summary-bars')));
exportQuotasCSV();
assert.ok(!csv.includes('PV Data'), csv);
api[filesURL('/x/two')] = files('kept-file');
await toggleFileList(openRow('/x/two', 'pv-two', 1));
const key = rowKey(listed[1]);
find('focus', 'row:' + key).focus();

outage(); await load(); await settle();
assert.strictEqual(text('exceededCount'), '1');
assert.strictEqual(text('okCount'), '1');
const two = rowOf('two');
assert.ok(two.includes('143 B') && two.includes('pv-two') && two.includes('claim-two') && /as of .*\d/.test(two), two);
assert.ok(rowOf('four').includes('PV unknown') && !rowOf('four').includes('as of') && !html('quotaTable').includes('No PV'), rowOf('four'));
assert.ok(!html('quotaTable').includes('pv-three') && !rowOf('three'), 'a removed directory stays');
assert.ok(rowOf('one').replace('<wbr>', '').includes('EnforcementFailed') && /as of .*\d/.test(rowOf('one')), rowOf('one'));
assert.ok(/^1 \(as of .*\d.*\)$/.test(text('failedCount')), text('failedCount'));
assert.ok(/1 \(as of .*\) failed/i.test(text('attentionCounts')) || /failed[^,]*1 \(as of/i.test(text('attentionCounts')), text('attentionCounts'));
const attention = html('attentionBody');
assert.ok(attention.includes('claim-two') && attention.includes('claim-one') && attention.includes('as of'), attention);
assert.ok(html('namespace-summary-bars').includes('team-a') && html('namespace-summary-bars').includes('as of'), html('namespace-summary-bars'));
assert.ok(!shown('quotasError'), text('quotasError'));
assert.ok(visible('pvNoticeBox') && /usage .*current/i.test(text('pvNotice')) && /as of .*\d/.test(text('pvNotice'))
  && text('pvNotice').includes('without a directory'), text('pvNotice'));
assert.strictEqual(openRows.quota.size, 1);
assert.strictEqual(document.activeElement.dataset.focus, 'row:' + key);
toggleStateFilter('exceeded');
assert.ok(rowOf('two') && !rowOf('one'), html('quotaTable'));
clearFilters();
document.getElementById('searchInput').value = 'claim-two';
applyQuotaView();
assert.ok(rowOf('two') && !rowOf('one'), html('quotaTable'));
clearFilters();
exportQuotasCSV();
const lines = csv.split('\n');
assert.ok(lines[0].endsWith('Quota Status,PV Data'), lines[0]);
const line = name => lines.find(l => l.startsWith(name + ','));
assert.ok(line('two').includes('pv-two,claim-two,team-a,143 B') && /,as of [^,]*\d[^,]*$/.test(line('two')), line('two'));
assert.ok(line('four').includes('unknown,unknown,unknown') && line('four').endsWith(',unknown'), line('four'));

// Said once: a refresh that changes nothing writes nothing to the notice.
let writes = 0, value = text('pvNotice');
Object.defineProperty(document.getElementById('pvNotice'), 'textContent', { get: () => value, set: v => { writes++; value = v; } });
await load();
assert.strictEqual(writes, 0);

// Retry asks both sources again.
const before = [count('/api/quotas'), count('/api/status')];
await retryLimits(); await settle();
assert.deepStrictEqual([count('/api/quotas'), count('/api/status')], before.map(n => n + 1));

up(); await load(); await settle();
assert.ok(!visible('pvNoticeBox') && !/as of/.test(html('quotaTable') + text('failedCount') + html('attentionBody')), text('pvNotice'));
assert.strictEqual(text('failedCount'), '1');
assert.strictEqual(openRows.quota.size, 1);
assert.strictEqual(document.activeElement.dataset.focus, 'row:' + key);
`)
	if !regexp.MustCompile(`id="pvNotice"></span>\s*<button[^>]*onclick="retryLimits\(\)"`).MatchString(dashboardHTML) {
		t.Error("the PV notice has no Retry that reloads both sources")
	}
}

// With the report failing too, no limit on screen is a previous one.
func TestPageShowsUnknownLimitsWhilePVsCannotBeListed(t *testing.T) {
	runRefreshPage(t, pvOutage+`
listed[1] = Object.assign(listed[1], { usedPct: 143, status: 'exceeded' });
up(); await load();
assert.strictEqual(text('exceededCount'), '1');
const noLimit = { status: 'unknown', limitKnown: false, quota: null, quotaStr: '-', usedPct: null };
api['/api/quotas'] = unread.slice(0, 2).map(r => Object.assign({}, r, noLimit));
api['/api/status'] = Object.assign(status(false), { quotaReportAvailable: false });
await load();
const table = html('quotaTable');
assert.ok(rowOf('two').includes('claim-two') && rowOf('two').includes('as of') && !table.includes('>Exceeded<') && !table.includes('143.0%'), table);
assert.ok(table.includes(translations.en.limitUnreadable) && !table.includes('>2 B<'), table);
assert.ok(!html('attentionBody').includes('claim-two'), html('attentionBody'));
assert.strictEqual(text('exceededCount'), '-');
assert.ok(visible('limitsNoticeBox') && visible('pvNoticeBox'));
`)
}

func TestPageFollowsRemovalOfEveryDirectoryWhilePVsCannotBeListed(t *testing.T) {
	runRefreshPage(t, pvRows+`
up(); api['/api/quotas'] = [listed[1]]; await load();
api['/api/quotas'] = emptyUnread; api['/api/status'] = status(false);
await load();
assert.ok(!html('quotaTable').includes('pv-two') && html('quotaTable').includes('PV information could not be read'), html('quotaTable'));
assert.strictEqual(text('okCount'), '0');
assert.strictEqual(text('failedCount'), '-');
assert.ok(visible('pvNoticeBox') && !/as of/.test(text('pvNotice')), text('pvNotice'));
`)
}

// What the page says about PVs comes from the quotas answer it shows, not from
// a status answer that is older or not there yet.
func TestPagePVStateComesFromTheQuotasAnswer(t *testing.T) {
	runRefreshPage(t, pvRows+`
up(); await load();
api['/api/quotas'] = emptyUnread;
await fetchQuotas();
assert.ok(!html('quotaTable').includes('No quotas found') && visible('pvNoticeBox'), html('quotaTable'));

// Recovered with nothing left, while the status on screen is from the outage.
api['/api/status'] = status(false);
await fetchStatus();
api['/api/quotas'] = [];
await fetchQuotas();
assert.ok(html('quotaTable').includes('No quotas found') && !visible('pvNoticeBox'), html('quotaTable') + text('pvNotice'));
assert.strictEqual(text('failedCount'), '0');
api['/api/status'] = status(true);
await fetchStatus();
assert.ok(!visible('pvNoticeBox') && text('failedCount') === '0', text('failedCount'));
`)
}

func TestPageFirstLoadKeepsExpansionAndFocusOnRecovery(t *testing.T) {
	runRefreshPage(t, tableNodes+pvRows+`
const find = nodes('quotaTable');
down(); await load();
api[filesURL('/x/one')] = files('kept-file');
await toggleFileList(openRow('/x/one', ''));
const key = rowKey(unread[0]);
find('focus', 'row:' + key).focus();
up(); await load(); await settle();
assert.strictEqual(openRows.quota.size, 1);
assert.ok(find.list('/x/one').includes('kept-file'), html('quotaTable'));
assert.strictEqual(document.activeElement.dataset.focus, 'row:' + rowKey(listed[0]));
`)
}

// The server keeps no listing to answer with once a later one fails, and says
// so for an empty answer too, where no row can.
func TestQuotasAnswerNeverServesAPreviousListing(t *testing.T) {
	healthyReport(t)
	base := t.TempDir()
	dir := filepath.Join(base, "pvc-a")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	var fail bool
	client := fake.NewSimpleClientset(failedPV("a", "/export/pvc-a", "EnforcementFailed", ""))
	client.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, errors.New("boom")
		}
		return false, nil, nil
	})
	now := time.Now()
	srv := &Server{basePath: base, nfsServerPath: "/export", client: client, now: func() time.Time { return now }}
	get := func() (string, []map[string]any) {
		now = now.Add(time.Hour)
		w := httptest.NewRecorder()
		srv.handleAPIQuotas(w, httptest.NewRequest(http.MethodGet, "/api/quotas", nil))
		var rows []map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
			t.Fatal(err, w.Body)
		}
		return w.Header().Get("X-NFS-Quota-PV-Known"), rows
	}

	if header, rows := get(); header != "" || rows[0]["pvName"] != "a" {
		t.Fatalf("healthy: %q %v", header, rows)
	}
	fail = true
	header, rows := get()
	if header != "false" || len(rows) != 1 || rows[0]["pvKnown"] != false || rows[0]["pvName"] != nil || rows[0]["quotaStatus"] != nil || rows[0]["pvcName"] != nil {
		t.Errorf("failed list: %q %v", header, rows)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if header, rows := get(); header != "false" || len(rows) != 0 {
		t.Errorf("failed list, no directory: %q %v", header, rows)
	}
	fail = false
	if err := client.CoreV1().PersistentVolumes().Delete(context.Background(), "a", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if header, rows := get(); header != "" || len(rows) != 0 {
		t.Errorf("recovered to nothing: %q %v", header, rows)
	}
}

// An orphan list that could not be refreshed offers nothing to delete.
func TestOrphanDeletionIsOffWhileTheListCannotBeRefreshed(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a'), orphan('b')];
await fetchOrphans();
tick('a');
const note = () => document.getElementById('orphanStaleNote').style.display;
const off = () => ['cleanUpBtn', 'deleteSelectedBtn'].map(id => Boolean(button(id).disabled));
assert.notStrictEqual(note(), '');
const good = api['/api/orphans'];
api['/api/orphans'] = () => [500, { error: 'list PVs: boom' }];
await fetchOrphans();
assert.strictEqual(note(), '');
assert.deepStrictEqual(off(), [true, true]);
assert.ok(boxes.length === 2 && boxes.every(b => b.disabled) && document.getElementById('selectAllOrphans').disabled, html('orphanTable'));
assert.ok(html('orphanTable').includes('aria-describedby="orphanStaleNote"'), html('orphanTable'));
deleteSelectedOrphans();
await showCleanupConfirmPanel();
assert.notStrictEqual(panel(), 'flex');
assert.strictEqual(posts.length, 0);
api['/api/orphans'] = good;
await retrySource('orphans');
assert.strictEqual(note(), 'none');
assert.deepStrictEqual(off(), [false, false]);
assert.deepStrictEqual(checked(), paths('a'));
assert.ok(boxes.every(b => !b.disabled) && !document.getElementById('selectAllOrphans').disabled);

// A confirmation that was already open cannot be confirmed meanwhile.
deleteSelectedOrphans();
api['/api/orphans'] = () => [500, { error: 'boom' }];
await fetchOrphans();
assert.strictEqual(button('cleanupConfirmBtn').disabled, true);
assert.strictEqual(button('cleanupCancelBtn').disabled, false);
`)
	if !regexp.MustCompile(`id="orphanStaleNote"[^>]*data-i18n="orphansStale"[^>]*>[^<]*could not be refreshed`).MatchString(dashboardHTML) {
		t.Error("no visible reason for the disabled controls")
	}
}

// A scan that failed removed nothing; that is not one of the unknown outcomes.
func TestScanFailedRefusalSaysNothingWasDeleted(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a')];
await fetchOrphans();
tick('a');
api['/api/orphans/delete-listed'] = () => [500, { error: 'list PVs: boom', code: 'scan_failed' }];
deleteSelectedOrphans();
await confirmDelete();
const r = result();
assert.strictEqual(r.color, 'var(--color-status-critical)', r.text);
assert.ok(r.text.startsWith('The server could not check which directories are orphans; this request deleted nothing.') && r.text.includes('list PVs: boom')
  && !r.text.includes('earlier attempt'), r.text);
toggleLanguage(); await settle();
assert.ok(result().text.includes('아무것도 삭제하지 않았습니다') && !result().text.includes('앞선 시도'), result().text);
`)
}

// A failed volume without a directory has no row in an outage answer. Dropping
// it would read as a failure that was resolved.
func TestPageKeepsFailedVolumesWithoutADirectoryWhilePVsCannotBeListed(t *testing.T) {
	runRefreshPage(t, pvRows+`
const noDir = (pv, path, sharedPath) => row({ pvName: pv, pvcName: 'claim-' + pv, namespace: 'team-a', directory: path.split('/').pop(), path,
  usageKnown: false, sharedPath, used: 0, usedStr: '-', quota: null, quotaStr: '-', usedPct: null, status: 'unknown', limitKnown: false,
  quotaStatus: 'failed', quotaStatusReason: 'EnforcementFailed' });
const lost = noDir('pv-lost', '/x/lost', false), shared = noDir('pv-shared', '/x/two', true);
const healthy = [...listed, lost, shared];
let csv = '';
downloadCSV = c => { csv = c; };
api['/api/quotas'] = healthy; api['/api/status'] = status(true);
await load();
assert.strictEqual(text('failedCount'), '3');

down(); await load();
for (let i = 0; i < 2; i++) { // a later refresh neither loses nor doubles them
  assert.ok(/^3 \(as of .*\d.*\)$/.test(text('failedCount')), text('failedCount'));
  assert.ok(/3 \(as of .*\) failed/i.test(text('attentionCounts')), text('attentionCounts'));
  toggleStateFilter('failed');
  const table = html('quotaTable');
  assert.ok(['pv-one', 'pv-lost', 'pv-shared'].every(n => table.split('>' + n + '</span>').length === 2) && !table.includes('pv-two') && table.includes('as of'), table);
  clearFilters();
  await load();
}
// Their limits are not the ones this answer could not read.
assert.ok(!visible('limitsNoticeBox') && text('okCount') === '1', text('okCount'));
exportQuotasCSV();
assert.ok(/pv-lost,.*,as of /.test(csv), csv);

// The fresh answer wins on recovery.
api['/api/quotas'] = listed; api['/api/status'] = status(true);
await load();
assert.ok(!html('quotaTable').includes('pv-lost') && !html('quotaTable').includes('pv-shared'), html('quotaTable'));
assert.strictEqual(text('failedCount'), '1');
down(); await load();
assert.ok(!html('quotaTable').includes('pv-lost') && /^1 \(as of/.test(text('failedCount')), text('failedCount'));
`)
}

// A proxy may drop the header, and an empty answer has no row to say it instead.
func TestPageAsksStatusAboutAnEmptyAnswerWithoutTheHeader(t *testing.T) {
	runRefreshPage(t, pvRows+`
up(); await load();
// The quotas answer is in before the status one says anything.
const slow = later();
api['/api/quotas'] = [];
api['/api/status'] = () => slow.wait.then(() => [200, status(false)]);
const loading = load();
await settle();
slow.release();
await loading;
assert.ok(!html('quotaTable').includes('No quotas found') && html('quotaTable').includes('pv-one') && !html('quotaTable').includes('pv-two'), html('quotaTable'));
assert.ok(visible('pvNoticeBox') && !html('attentionBody').includes('Nothing needs attention'), html('attentionBody'));
assert.ok(/^1 \(as of/.test(text('failedCount')), text('failedCount'));
// What was last known is still there for rows that come back.
down(); await load();
assert.ok(html('quotaTable').includes('pv-one') && /^1 \(as of/.test(text('failedCount')), html('quotaTable'));

api['/api/quotas'] = []; api['/api/status'] = status(true);
await load();
assert.ok(html('quotaTable').includes('No quotas found') && !visible('pvNoticeBox'), html('quotaTable'));
`)
}

func TestOrphanSelectAllKeepsTheKeyboardWhenARefreshFails(t *testing.T) {
	runOrphanPage(t, `
orphans = [orphan('a')];
await fetchOrphans();
document.getElementById('selectAllOrphans').focus();
api['/api/orphans'] = () => [500, { error: 'boom' }];
await fetchOrphans();
assert.strictEqual(document.activeElement, document.getElementById('orphansTitle'));
`)
}

// A failed volume that had a directory row loses the directory during an
// outage. The server then has no row for it, which must not read as resolved.
func TestPageKeepsAFailedVolumeWhoseDirectoryGoesWhilePVsCannotBeListed(t *testing.T) {
	runRefreshPage(t, tableNodes+pvRows+`
const find = nodes('quotaTable');
let csv = '';
downloadCSV = c => { csv = c; };
up(); await load();
find('focus', 'row:' + rowKey(listed[0])).focus();

api['/api/quotas'] = [unread[1]]; api['/api/status'] = status(false);
for (let i = 0; i < 2; i++) { // a later refresh neither loses nor doubles it
  await load();
  assert.ok(/^1 \(as of .*\d.*\)$/.test(text('failedCount')), text('failedCount'));
  assert.ok(/1 \(as of .*\) failed/i.test(text('attentionCounts')), text('attentionCounts'));
  toggleStateFilter('failed');
  const table = html('quotaTable');
  assert.ok(table.split('>pv-one</span>').length === 2 && table.includes('as of') && !table.includes('pv-two') && !table.includes('expandable-row'), table);
  clearFilters();
}
assert.ok(document.activeElement && document.activeElement !== document.body);
exportQuotasCSV();
assert.ok(/\none,\/x\/one,pv-one,claim-one,team-a,-,-,-,No quota,failed,as of /.test(csv), csv);

// A directory that goes with a volume that had not failed stays gone.
api['/api/quotas'] = emptyUnread;
await load();
assert.ok(html('quotaTable').includes('pv-one') && !html('quotaTable').includes('pv-two'), html('quotaTable'));

api['/api/quotas'] = [listed[1]]; api['/api/status'] = status(true);
await load();
assert.ok(!html('quotaTable').includes('pv-one') && text('failedCount') === '0', html('quotaTable'));
`)
}

// What a carried row says is what the healthy answer said about that volume.
func TestPageCSVOfCarriedRowsMatchesTheHealthyOne(t *testing.T) {
	runRefreshPage(t, pvRows+`
const noLimit = { limitKnown: false, status: 'unknown', quota: null, quotaStr: '-', usedPct: null };
const lost = row(Object.assign({ pvName: 'pv-lost', pvcName: 'claim-lost', namespace: 'team-a', directory: 'lost', path: '/x/lost',
  usageKnown: false, sharedPath: false, used: 0, usedStr: '-', quotaStatus: 'failed', quotaStatusReason: 'EnforcementFailed' }, noLimit));
const one = Object.assign({}, listed[0], noLimit);
let csv = '';
downloadCSV = c => { csv = c; };
const line = name => csv.split('\n').find(l => l.startsWith(name + ','));
api['/api/quotas'] = [one, lost]; api['/api/status'] = status(true);
await load();
exportQuotasCSV();
const healthy = line('lost');
assert.ok(healthy.endsWith(',-,unknown,unknown,Failed,failed'), healthy);

// The limits of the outage answer are readable; the carried ones were not.
api['/api/quotas'] = [unread[1]]; api['/api/status'] = status(false);
await load();
exportQuotasCSV();
assert.strictEqual(line('lost').replace(/,as of [^,]*$/, ''), healthy);
assert.ok(line('one').includes(',-,unknown,unknown,Failed,failed,as of '), line('one'));
assert.ok(!visible('limitsNoticeBox') && text('okCount') === '1', text('okCount'));
`)
}

// A directory that turns up where a carried volume has none is that volume's.
func TestPageShowsOneRowWhenACarriedVolumesDirectoryAppears(t *testing.T) {
	runRefreshPage(t, tableNodes+pvRows+`
const find = nodes('quotaTable');
const noDir = pv => row({ pvName: pv, pvcName: 'claim-' + pv, namespace: 'team-a', directory: 'lost', path: '/x/lost',
  usageKnown: false, sharedPath: true, used: 0, usedStr: '-', quota: 0, quotaStr: '-', usedPct: 0, status: 'no_quota',
  quotaStatus: 'failed', quotaStatusReason: 'EnforcementFailed' });
api['/api/quotas'] = [listed[1], noDir('pv-first'), noDir('pv-second')]; api['/api/status'] = status(true);
await load();
const fresh = Object.assign(row({ directory: 'lost', path: '/x/lost', used: 7, usedStr: '7 B' }), noPV);
// The keyboard is on the carried row, which is about to become the other one.
find('focus', 'copy:' + rowKey(noDir('pv-first'))).focus();
api['/api/quotas'] = [unread[1], fresh]; api['/api/status'] = status(false);
await load();
assert.strictEqual(document.activeElement, document.getElementById('tab-quotas'));
const rows = () => html('quotaTable').split('<tr ').filter(r => r.includes('>lost</span>'));
const merged = () => rows().filter(r => r.includes('7 B'));
assert.strictEqual(rows().length, 2, html('quotaTable')); // the directory, and the other PV on it
assert.ok(merged().length === 1 && merged()[0].includes('pv-first') && merged()[0].includes('as of') && merged()[0].replace(/<wbr>/g, '').includes('EnforcementFailed')
  && !html('quotaTable').includes('PV unknown'), html('quotaTable'));
assert.ok(/^2 \(as of/.test(text('failedCount')), text('failedCount'));

// The row is keyed by its path, so it stays the same across refreshes.
const key = rowKey({ path: '/x/lost' });
api[filesURL('/x/lost')] = files('kept-file');
await toggleFileList(openRow('/x/lost', '', 0));
find('focus', 'row:' + key).focus();
await load(); await settle();
assert.ok(openRows.quota.has(key) && document.activeElement.dataset.focus === 'row:' + key);
api['/api/quotas'] = [listed[1], Object.assign({}, noDir('pv-first'), { usageKnown: true, used: 7, usedStr: '7 B' }), noDir('pv-second')];
api['/api/status'] = status(true);
await load(); await settle();
assert.ok(openRows.quota.has(key) && document.activeElement.dataset.focus === 'row:' + key);
assert.strictEqual(rows().length, 2, html('quotaTable'));
`)
}

// Once the header has arrived, its absence is the answer.
func TestPageTakesAMissingHeaderAsKnownOnceItHasArrived(t *testing.T) {
	runRefreshPage(t, pvRows+`
api['/api/quotas'] = emptyUnread;
await fetchQuotas();
assert.ok(visible('pvNoticeBox'));
const before = count('/api/status');
api['/api/quotas'] = [];
await fetchQuotas();
assert.strictEqual(count('/api/status'), before);
assert.ok(html('quotaTable').includes('No quotas found') && !visible('pvNoticeBox'), html('quotaTable'));
`)
}

func TestPageKeepsRowsWhenTheStatusCheckOfAnEmptyAnswerFails(t *testing.T) {
	runRefreshPage(t, pvRows+`
up(); await load();
const table = html('quotaTable');
api['/api/quotas'] = [];
fail('/api/status', 'status-broke');
await fetchQuotas();
assert.strictEqual(html('quotaTable'), table);
assert.ok(shown('quotasError') && text('quotasError').includes('status-broke'), text('quotasError'));
`)
}

// A time of day alone would pass yesterday's data off as today's.
func TestPageDatesPVDataFromAnotherDay(t *testing.T) {
	runRefreshPage(t, pvRows+`
const RealDate = Date;
let now = new RealDate(2026, 0, 2, 23, 50).getTime();
globalThis.Date = class extends RealDate { constructor(...a) { super(...(a.length ? a : [now])); } };
const at = new RealDate(now);
let csv = '';
downloadCSV = c => { csv = c; };
up(); await load();
down(); await load();
const day = at.toLocaleDateString();
assert.ok(text('failedCount') === '1 (as of ' + at.toLocaleTimeString() + ')', text('failedCount'));
now += 20 * 60 * 1000;
await load();
for (const got of [text('failedCount'), text('pvNotice'), html('quotaTable'), html('attentionBody'), html('namespace-summary-bars')]) {
  assert.ok(got.includes(day) && got.includes(at.toLocaleTimeString()), got);
}
exportQuotasCSV();
assert.ok(csv.includes(day), csv);
toggleLanguage(); await settle();
assert.ok(text('failedCount').includes(day) && text('failedCount').includes('기준'), text('failedCount'));
`)
}

// A carried row whose directory has gone shows none of the usage it had, however
// far over its limit it was.
func TestPageCarriedLostRowShowsNoOldUsage(t *testing.T) {
	runRefreshPage(t, pvRows+`
const over = Object.assign({}, listed[0], { used: 7340032, usedStr: '7 MiB', quota: 5242880, quotaStr: '5 MiB', usedPct: 140, status: 'exceeded' });
let csv = '';
downloadCSV = c => { csv = c; };
api['/api/quotas'] = [over, listed[1]]; api['/api/status'] = status(true);
await load();
assert.ok(html('quotaTable').includes('7 MiB'), html('quotaTable'));

api['/api/quotas'] = [unread[1]]; api['/api/status'] = status(false);
await load();
const lost = html('quotaTable').split('<tr ').find(r => r.includes('>pv-one</span>'));
const cells = [...lost.matchAll(/<td[^>]*>([\s\S]*?)<\/td>/g)].map(m => m[1].replace(/<[^>]*>/g, '').trim());
assert.deepStrictEqual(cells.slice(4), ['-', '-', '-', '-'], lost); // used, quota, remaining, percent
assert.ok(lost.includes('as of'), lost);
assert.ok(/^1 \(as of/.test(text('failedCount')), text('failedCount'));
assert.deepStrictEqual([text('exceededCount'), text('warningCount')], ['0', '0']);
exportQuotasCSV();
assert.ok(/\none,\/x\/one,pv-one,claim-one,team-a,-,-,-,No quota,failed,as of /.test(csv), csv);
`)
}

// Only a carried row without a directory keeps an old unread limit to itself:
// one with a directory has its limit from this answer.
func TestPageSaysAnUnreadLimitOfARowWithCarriedPVData(t *testing.T) {
	runRefreshPage(t, pvRows+`
up(); await load();
assert.ok(!visible('limitsNoticeBox'));
api['/api/quotas'] = [Object.assign({}, unread[0], { limitKnown: false, status: 'unknown', quota: null, quotaStr: '-', usedPct: null }), unread[1]];
api['/api/status'] = status(false);
await load();
assert.ok(html('quotaTable').includes('as of'), html('quotaTable'));
assert.ok(visible('limitsNoticeBox'));
`)
}

// A limit that could not be read is not "no quota" once the directory is gone.
func TestPageCarriedLostRowKeepsAnUnreadLimit(t *testing.T) {
	runRefreshPage(t, pvRows+`
const one = Object.assign({}, listed[0], { limitKnown: false, status: 'unknown', quota: null, quotaStr: '-', usedPct: null });
let csv = '';
downloadCSV = c => { csv = c; };
api['/api/quotas'] = [one, listed[1]]; api['/api/status'] = status(true);
await load();
api['/api/quotas'] = [unread[1]]; api['/api/status'] = status(false);
await load();
const lost = html('quotaTable').split('<tr ').find(r => r.includes('>pv-one</span>'));
assert.ok(lost.includes(translations.en.limitUnreadable) && lost.includes(translations.en.unknownValue) && !lost.includes('No quota'), lost);
exportQuotasCSV();
assert.ok(/\none,\/x\/one,pv-one,claim-one,team-a,-,unknown,unknown,Failed,failed,as of /.test(csv), csv);
`)
}

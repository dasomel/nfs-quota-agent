package ui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
api['/api/quotas'] = []; api['/api/status'] = status(false);
await load();
assert.ok(!html('quotaTable').includes('No quotas found') && html('quotaTable').includes('PV information could not be read'), html('quotaTable'));
assert.ok(visible('pvNoticeBox'));
`)
}

func TestPageKeepsGoodRowsWhenPVsCannotBeListed(t *testing.T) {
	runRefreshPage(t, tableNodes+pvRows+`
const find = nodes('quotaTable');
up(); await load();
api[filesURL('/x/one')] = files('kept-file');
await toggleFileList(openRow('/x/one'));
find('focus', 'row:' + rowKey(listed[0])).focus();
const table = html('quotaTable'), focused = document.activeElement;

for (const answer of [unread, []]) {
  down(); api['/api/quotas'] = answer;
  await fetchStatus(); await fetchQuotas();
  assert.strictEqual(html('quotaTable'), table);
  assert.strictEqual(document.activeElement, focused);
  assert.strictEqual(openRows.quota.size, 1);
  assert.ok(shown('quotasError') && text('quotasError').includes('PV information could not be read')
    && text('quotasError').includes('without a directory') && /as of .*\d/.test(text('quotasError')), text('quotasError'));
  assert.ok(!visible('pvNoticeBox') && text('pvNotice') === '', 'said once: ' + text('pvNotice'));
  assert.ok(html('namespace-summary-bars').includes('team-a'));
  assert.strictEqual(text('failedCount'), '-');
}
let writes = 0;
let value = text('quotasError');
Object.defineProperty(document.getElementById('quotasError'), 'textContent', { get: () => value, set: v => { writes++; value = v; } });
await load();
assert.strictEqual(writes, 0);

up(); await load();
assert.ok(!shown('quotasError'), text('quotasError'));
assert.strictEqual(text('failedCount'), '1');
`)
}

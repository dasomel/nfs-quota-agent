package ui

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

type uiReport struct{ fail bool }

func (r uiReport) Run(name string, args ...string) ([]byte, error) {
	switch {
	case !r.fail && strings.Contains(strings.Join(args, " "), "state -p"):
		return []byte("Project quota state on /x (/dev/x)\n  Enforcement: ON\n"), nil
	case name == "df":
		return []byte("Filesystem Type\n/dev/x xfs\n"), nil
	case r.fail:
		return nil, errors.New("report-broke")
	}
	return nil, nil
}

// healthyReport is a detected filesystem whose report lists no limit. Without
// it the host decides whether limits can be read.
func healthyReport(t *testing.T) {
	t.Helper()
	t.Cleanup(quota.SetCommandRunnerForTesting(uiReport{}))
}

func apiGet(t *testing.T, handler http.HandlerFunc, into any) {
	t.Helper()
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
		t.Fatal(err)
	}
}

func TestAPIsSayWhenLimitsCouldNotBeRead(t *testing.T) {
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "pvc-a"), 0o750); err != nil {
		t.Fatal(err)
	}
	ui := &Server{basePath: base}
	for _, fail := range []bool{true, false} {
		restore := quota.SetCommandRunnerForTesting(uiReport{fail})
		var rows []map[string]any
		apiGet(t, ui.handleAPIQuotas, &rows)
		var st struct {
			Available *bool  `json:"quotaReportAvailable"`
			Cause     string `json:"quotaReportCause"`
			Error     string `json:"quotaReportError"`
			Summary   map[string]any
		}
		apiGet(t, ui.handleAPIStatus, &st)
		restore()

		if st.Available == nil || *st.Available == fail {
			t.Errorf("fail=%v: quotaReportAvailable = %v", fail, st.Available)
		}
		known, present := rows[0]["limitKnown"]
		if fail {
			if rows[0]["status"] != "unknown" || !present || known != false || rows[0]["quota"] != nil || rows[0]["usedPct"] != nil {
				t.Errorf("row = %v", rows[0])
			}
			if st.Cause != "report_failed" || st.Error == "" {
				t.Errorf("cause %q, error %q", st.Cause, st.Error)
			}
		} else if rows[0]["status"] != "no_quota" || present || rows[0]["quota"] != float64(0) || st.Cause != "" {
			t.Errorf("healthy row = %v, cause %q", rows[0], st.Cause)
		}
		for _, k := range []string{"totalQuota", "okCount", "warningCount", "exceededCount", "quotaDirectories"} {
			if v, ok := st.Summary[k]; !ok || (v == nil) != fail {
				t.Errorf("fail=%v: summary.%s = %v", fail, k, v)
			}
		}
		if st.Summary["totalDirectories"] != float64(1) {
			t.Errorf("fail=%v: totalDirectories = %v", fail, st.Summary["totalDirectories"])
		}
	}
}

const unknownRows = `
const lost = row({ directory: 'lost', path: '/x/lost', quota: null, quotaStr: '-', usedPct: null, usedStr: '7 B', status: 'unknown',
  limitKnown: false });
const broken = row({ directory: 'broken', path: '/x/broken', pvName: 'bad', quota: null, quotaStr: '-', usedPct: null, status: 'unknown',
  limitKnown: false, quotaStatus: 'failed', quotaStatusReason: 'LimitsNotEnforced' });
const down = () => {
  api['/api/quotas'] = [lost];
  api['/api/status'] = { disk: { usedPct: 1 }, summary: { totalDirectories: 1, quotaDirectories: null }, pvStatusAvailable: true,
    quotaReportAvailable: false, quotaReportCause: 'report_failed', quotaReportError: 'report-broke' };
};
const up = () => {
  api['/api/quotas'] = [row({ directory: 'lost', path: '/x/lost' })];
  api['/api/status'] = { disk: { usedPct: 1 }, summary: { totalDirectories: 1, quotaDirectories: 1 }, pvStatusAvailable: true,
    quotaReportAvailable: true };
};
const load = async () => { await fetchStatus(); await fetchQuotas(); };
const chips = () => ['exceededCount', 'warningCount', 'okCount', 'noQuotaCount'].map(text);
const noticeShown = () => document.getElementById('limitsNoticeBox').style.display !== 'none';
`

func TestPageShowsUnknownLimitsAsUnknown(t *testing.T) {
	runRefreshPage(t, unknownRows+`
down(); await load();
assert.deepStrictEqual(chips(), ['-', '-', '-', '-']);
assert.strictEqual(text('unknownCount'), '1');
const table = html('quotaTable');
assert.ok(table.includes('Limit unknown') && table.includes('limit could not be read') && table.includes('apparent size'), table);
assert.ok(!table.includes('No quota') && !table.includes('null'), table);
assert.ok(!html('attentionBody').includes('Nothing needs attention'), html('attentionBody'));
assert.strictEqual(document.getElementById('attentionLimitsNote').style.display, '');
assert.ok(noticeShown() && text('limitsNotice').includes('Limits could not be read') && text('limitsNotice').includes('report-broke')
  && text('limitsNotice').includes('quota report command failed'), text('limitsNotice'));
assert.ok(text('quotaDirs').includes('unknown'), text('quotaDirs'));

// The state filter, and a filter that cannot be answered.
toggleStateFilter('unknown');
assert.ok(html('quotaTable').includes('lost'));
toggleStateFilter('exceeded');
assert.ok(html('quotaTable').includes('cannot be answered'), html('quotaTable'));
clearFilters();

let csv = '';
downloadCSV = c => { csv = c; };
exportQuotasCSV();
assert.ok(csv.includes('7 B (apparent size),unknown,unknown,Limit unknown,applied'), csv);

// Said once: a refresh that changes nothing writes nothing to a live region.
let writes = 0;
for (const id of ['limitsNotice', 'recoveryAnnounce']) {
  let value = text(id);
  Object.defineProperty(document.getElementById(id), 'textContent', { get: () => value, set: v => { writes++; value = v; } });
}
await load();
assert.strictEqual(writes, 0);

up(); await load();
assert.ok(!noticeShown() && text('limitsNotice') === '', text('limitsNotice'));
assert.ok(text('recoveryAnnounce').includes('Limits can be read again'), text('recoveryAnnounce'));
assert.deepStrictEqual(chips(), ['0', '0', '1', '0']);
assert.strictEqual(document.getElementById('attentionLimitsNote').style.display, 'none');
assert.ok(html('attentionBody').includes('Nothing needs attention'));
assert.strictEqual(document.getElementById('unknownChip').style.display, 'none');
`)
}

// A failed volume without a directory, and an empty list.
func TestPageUnknownLimitsWithoutDirectories(t *testing.T) {
	runRefreshPage(t, unknownRows+`
down();
const gone = row({ directory: 'gone', path: '/x/gone', pvName: 'gone-pv', quota: null, quotaStr: '-', usedPct: null, usedStr: '-',
  status: 'unknown', limitKnown: false, usageKnown: false, quotaStatus: 'failed', quotaStatusReason: 'FilesystemUnavailable' });
api['/api/quotas'] = [gone];
await load();
assert.ok(!html('quotaTable').includes('apparent size') && !html('quotaTable').includes('No quota'), html('quotaTable'));
let csv = '';
downloadCSV = c => { csv = c; };
exportQuotasCSV();
assert.ok(csv.includes('-,unknown,unknown,Failed,failed') && !csv.includes('No quota'), csv);

// The status answer arrives after an empty list.
up(); await load();
api['/api/quotas'] = [];
await fetchQuotas();
assert.ok(html('quotaTable').includes('No quotas found'), html('quotaTable'));
down(); api['/api/quotas'] = [];
await fetchQuotas(); await fetchStatus();
assert.ok(!html('quotaTable').includes('No quotas found') && html('quotaTable').includes('Quota limits could not be read'), html('quotaTable'));
`)
}

// A failed apply is known and stays failed; the Korean page says unknown too.
func TestPageUnknownLimitsInKoreanAndBesideFailures(t *testing.T) {
	runRefreshPage(t, unknownRows+`
down(); api['/api/quotas'] = [lost, broken];
toggleLanguage(); await settle(); await load();
assert.ok(html('quotaTable').includes('한도 확인 불가') && html('quotaTable').includes('한도를 읽을 수 없음'), html('quotaTable'));
assert.ok(text('limitsNotice').includes('한도를 읽지 못했습니다'), text('limitsNotice'));
assert.strictEqual(text('failedCount'), '1');
const list = html('attentionBody');
assert.ok(list.includes('broken') || list.includes('bad'), list);
assert.ok(text('attentionCounts').includes('-') && !/0/.test(text('attentionCounts')), text('attentionCounts'));
assert.ok(rowState(broken) === 'failed' && compareSeverity(broken, lost) < 0);
`)
}

func TestPageSaysWhenLimitsAreNotEnforced(t *testing.T) {
	runRefreshPage(t, unknownRows+`
down();
api['/api/status'] = { disk: { usedPct: 1 }, summary: { totalDirectories: 1, quotaDirectories: null }, pvStatusAvailable: true,
  quotaReportAvailable: false, quotaReportCause: 'not_enforced' };
await load();
assert.ok(text('limitsNotice').includes('does not enforce project quotas'), text('limitsNotice'));
toggleLanguage(); await settle(); await load();
assert.ok(text('limitsNotice').includes('프로젝트 쿼터를 강제하지 않습니다'), text('limitsNotice'));
`)
}

func TestPageSaysWhenLimitsAreRecordedUnderAnotherPath(t *testing.T) {
	runRefreshPage(t, unknownRows+`
down();
api['/api/status'] = { disk: { usedPct: 1 }, summary: { totalDirectories: 1, quotaDirectories: null }, pvStatusAvailable: true,
  quotaReportAvailable: false, quotaReportCause: 'path_mismatch' };
await load();
assert.ok(text('limitsNotice').includes('recorded under another path'), text('limitsNotice'));
toggleLanguage(); await settle(); await load();
assert.ok(text('limitsNotice').includes('다른 경로로 기록'), text('limitsNotice'));
`)
}

// Rows alone are enough: the status answer may be missing or older.
func TestUnknownRowsAreEnoughForTheNotice(t *testing.T) {
	runRefreshPage(t, unknownRows+`
down(); api['/api/status'] = () => [500, { error: 'status-broke' }];
await load();
assert.ok(noticeShown() && text('limitsNotice').includes('Limits could not be read'), text('limitsNotice'));
assert.deepStrictEqual(chips(), ['-', '-', '-', '-']);
`)
}

type deniedUIReport struct{}

func (deniedUIReport) Run(name string, _ ...string) ([]byte, error) {
	if name == "df" {
		return []byte("Filesystem Type\n/dev/x xfs\n"), nil
	}
	return []byte("XFS_GETQUOTA: Operation not permitted\n"), nil
}

// A denied report that exits 0 is unknown, and a failed volume without a
// directory does not read "no quota" beside it.
func TestAPIsOnADeniedReport(t *testing.T) {
	base := t.TempDir()
	ui := &Server{basePath: base, nfsServerPath: "/export",
		client: fake.NewSimpleClientset(failedPV("gone", "/export/gone", "FilesystemUnavailable", ""))}
	defer quota.SetCommandRunnerForTesting(deniedUIReport{})()
	var rows []map[string]any
	apiGet(t, ui.handleAPIQuotas, &rows)
	if len(rows) != 1 || rows[0]["status"] != "unknown" || rows[0]["limitKnown"] != false || rows[0]["quota"] != nil ||
		rows[0]["quotaStatus"] != "failed" {
		t.Errorf("rows = %v", rows)
	}
	var st map[string]any
	apiGet(t, ui.handleAPIStatus, &st)
	if st["quotaReportAvailable"] != false || st["quotaReportCause"] != "report_denied" ||
		st["quotaReportError"] != "XFS_GETQUOTA: Operation not permitted" {
		t.Errorf("status = %v", st)
	}
}

type unenforcedUIReport struct{}

func (unenforcedUIReport) Run(name string, _ ...string) ([]byte, error) {
	if name == "df" {
		return []byte("Filesystem Type\n/dev/x xfs\n"), nil
	}
	return nil, nil // no report rows and no project quota state
}

func TestAPIStatusOnAnExportWithoutEnforcement(t *testing.T) {
	defer quota.SetCommandRunnerForTesting(unenforcedUIReport{})()
	var st map[string]any
	apiGet(t, (&Server{basePath: t.TempDir()}).handleAPIStatus, &st)
	if st["quotaReportAvailable"] != false || st["quotaReportCause"] != "not_enforced" {
		t.Errorf("status = %v", st)
	}
}

type mappedAgent struct {
	*fakeAgent
	projects string
}

func (a mappedAgent) ProjectsFile() string { return a.projects }

type mappedUIReport struct{}

func (mappedUIReport) Run(name string, _ ...string) ([]byte, error) {
	if name == "df" {
		return []byte("Filesystem Type\n/dev/x xfs\n"), nil
	}
	return []byte("#7 4 0 1024 00\n"), nil
}

func TestAPIStatusWhenLimitsAreRecordedUnderAnotherPath(t *testing.T) {
	defer quota.SetCommandRunnerForTesting(mappedUIReport{})()
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "pvc-a"), 0o750); err != nil {
		t.Fatal(err)
	}
	projects := filepath.Join(t.TempDir(), "projects")
	if err := os.WriteFile(projects, []byte("7:/export/pvc-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	apiGet(t, (&Server{basePath: base, agent: mappedAgent{&fakeAgent{}, projects}}).handleAPIStatus, &st)
	if st["quotaReportAvailable"] != false || st["quotaReportCause"] != "path_mismatch" {
		t.Errorf("status = %v", st)
	}
}

type brokenDF struct{}

func (brokenDF) Run(string, ...string) ([]byte, error) { return nil, errors.New("df-broke") }

func TestAPIStatusSaysWhyDetectionFailed(t *testing.T) {
	defer quota.SetCommandRunnerForTesting(brokenDF{})()
	var st map[string]any
	apiGet(t, (&Server{basePath: t.TempDir()}).handleAPIStatus, &st)
	if st["quotaReportCause"] != "filesystem_unknown" || st["quotaReportError"] != "df-broke" {
		t.Errorf("status = %v", st)
	}
}

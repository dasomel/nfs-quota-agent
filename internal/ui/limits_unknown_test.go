package ui

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

type uiReport struct{ fail bool }

func (r uiReport) Run(name string, _ ...string) ([]byte, error) {
	switch {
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

// Rows alone are enough: the status answer may be missing or older.
func TestUnknownRowsAreEnoughForTheNotice(t *testing.T) {
	runRefreshPage(t, unknownRows+`
down(); api['/api/status'] = () => [500, { error: 'status-broke' }];
await load();
assert.ok(noticeShown() && text('limitsNotice').includes('Limits could not be read'), text('limitsNotice'));
assert.deepStrictEqual(chips(), ['-', '-', '-', '-']);
`)
}

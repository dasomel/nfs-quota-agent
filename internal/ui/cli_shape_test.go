package ui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// `status --format=json` uses the names of /api/quotas and /api/status. A field
// renamed or retyped on one side only fails here.
func TestCLIStatusSharesTheAPINames(t *testing.T) {
	keys := func(v any) map[string]any {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	rows := quotaRows([]status.DirUsage{{Path: "/e/d", Used: 1, Quota: 2, QuotaPct: 50}}, map[string][]*PVInfo{
		"/e/d": {{PVName: "p", QuotaStatus: "failed", QuotaStatusReason: "r", EnforcedLimitBytes: 2}},
	}, false, false)
	name, num, pct := "s", uint64(1), float64(1)
	cli := keys(status.StatusDirJSON{
		DirJSON: status.DirJSON{Directory: &name, Path: &name, Used: &num, Quota: &num, UsedPct: &pct, Status: &name},
		PVName:  &name, QuotaStatus: &name, QuotaStatusReason: &name, EnforcedLimitBytes: &num,
	})
	api := keys(rows[0])
	for k, v := range cli {
		if av, ok := api[k]; !ok || reflect.TypeOf(av) != reflect.TypeOf(v) {
			t.Errorf("row field %s: CLI %T, API %T", k, v, av)
		}
	}
	healthyReport(t)
	w := httptest.NewRecorder()
	(&Server{basePath: t.TempDir()}).handleAPIStatus(w, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var st map[string]map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &st) // only the nested objects are wanted
	for block, cliKeys := range map[string]map[string]any{
		"disk": keys(status.DiskJSON{}), "summary": keys(status.SummaryJSON{TotalQuota: &num, WarningCount: new(1), ExceededCount: new(1), FailedCount: new(0)}),
	} {
		for k, v := range cliKeys {
			if av, ok := st[block][k]; !ok || reflect.TypeOf(av) != reflect.TypeOf(v) {
				t.Errorf("%s.%s: CLI %T, API %T", block, k, v, av)
			}
		}
	}
}

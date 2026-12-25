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
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// stringConsts returns the string constants declared in a Go source file.
func stringConsts(t *testing.T, file string) map[string]string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	out := map[string]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if i >= len(spec.Values) {
				break
			}
			if lit, ok := spec.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				out[name.Name], _ = strconv.Unquote(lit.Value)
			}
		}
		return true
	})
	return out
}

// Every value classifyEnforcementError can return is written to
// nfs.io/quota-status-reason, so each needs a catalogue entry.
func TestReasonCatalogueCoversAgentClassifier(t *testing.T) {
	values := stringConsts(t, "../apis/quota/v1alpha1/types.go")
	f, err := parser.ParseFile(token.NewFileSet(), "../agent/policy.go", nil, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	found := 0
	ast.Inspect(f, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "classifyEnforcementError" {
			return true
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			ret, ok := n.(*ast.ReturnStmt)
			if !ok {
				return true
			}
			sel, ok := ret.Results[0].(*ast.SelectorExpr)
			if !ok {
				t.Errorf("classifyEnforcementError returns something other than a v1alpha1 constant")
				return true
			}
			found++
			if _, ok := reasonCatalogue[values[sel.Sel.Name]]; !ok {
				t.Errorf("no catalogue entry for %s (%q)", sel.Sel.Name, values[sel.Sel.Name])
			}
			return true
		})
		return false
	})
	if found == 0 {
		t.Fatal("classifyEnforcementError not found; this test no longer checks anything")
	}
}

func TestReasonCatalogueMatchesContractAndIsBilingual(t *testing.T) {
	doc, err := os.ReadFile("../../docs/integration-contract.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(doc), "### Reasons for `failed`")
	if !ok {
		t.Fatal("reason section not found")
	}
	section, _, _ = strings.Cut(section, "### Other surfaces")
	rows := regexp.MustCompile("(?m)^\\| `([A-Za-z]+)` \\|").FindAllStringSubmatch(section, -1)
	if len(rows) == 0 {
		t.Fatal("no reason rows found")
	}
	for _, row := range rows {
		if _, ok := reasonCatalogue[row[1]]; !ok {
			t.Errorf("documented reason %s has no catalogue entry", row[1])
		}
	}
	for reason, text := range reasonCatalogue {
		for lang, l := range map[string]reasonText{"en": text.EN, "ko": text.KO} {
			if l.Explanation == "" || l.NextStep == "" {
				t.Errorf("%s/%s: empty text", reason, lang)
			}
		}
	}
}

func TestAnnotationKeysMatchAgent(t *testing.T) {
	agent := stringConsts(t, "../agent/agent.go")
	for name, got := range map[string]string{
		"AnnotationQuotaStatus":        annotationQuotaStatus,
		"AnnotationQuotaStatusReason":  annotationQuotaStatusReason,
		"AnnotationEnforcedLimitBytes": annotationEnforcedLimitBytes,
		"QuotaStatusFailed":            quotaStatusFailed,
	} {
		if agent[name] != got {
			t.Errorf("%s = %q, ui uses %q", name, agent[name], got)
		}
	}
}

func failedPV(name, path, reason, limit string) *v1.PersistentVolume {
	return &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
			"nfs.io/quota-status":         "failed",
			"nfs.io/quota-status-reason":  reason,
			"nfs.io/enforced-limit-bytes": limit,
		}},
		Spec: v1.PersistentVolumeSpec{
			PersistentVolumeSource: v1.PersistentVolumeSource{NFS: &v1.NFSVolumeSource{Path: path}},
			Capacity:               v1.ResourceList{v1.ResourceStorage: resource.MustParse("1Gi")},
			ClaimRef:               &v1.ObjectReference{Name: name + "-claim", Namespace: "team-a"},
		},
		Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
	}
}

func TestAPIQuotasAndStatusReportFailures(t *testing.T) {
	healthyReport(t)
	base := t.TempDir()
	mustMkdir(t, filepath.Join(base, "pvc-a"))
	mustMkdir(t, filepath.Join(base, "pvc-b"))
	srv := &Server{basePath: base, nfsServerPath: "/export", client: fake.NewSimpleClientset(
		failedPV("a", "/export/pvc-a", "LimitsNotEnforced", "2048"),
		failedPV("b", "/export/pvc-b", "EnforcementFailed", "-5"), // tampered value
		// The directory is gone: GetDirUsages cannot list it.
		failedPV("gone", "/export/pvc-gone", "FilesystemUnavailable", ""),
		// Another export (basename fallback), no directory: still a failed PV.
		failedPV("other", "/elsewhere/pvc-other", "EnforcementFailed", ""),
	)}

	w := httptest.NewRecorder()
	srv.handleAPIQuotas(w, httptest.NewRequest(http.MethodGet, "/api/quotas", nil))
	var rows []map[string]interface{}
	decodeJSON(t, w.Body, &rows)
	byPV := map[string]map[string]interface{}{}
	for _, r := range rows {
		byPV[r["pvName"].(string)] = r
	}
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4: %v", len(rows), rows)
	}
	if byPV["a"]["quotaStatusReason"] != "LimitsNotEnforced" || byPV["a"]["enforcedLimitBytes"] != float64(2048) {
		t.Errorf("a = %v", byPV["a"])
	}
	if byPV["b"]["enforcedLimitBytes"] != float64(0) || byPV["b"]["enforcedLimitStr"] != "" {
		t.Errorf("unparsable limit must be absent: %v", byPV["b"])
	}
	if byPV["gone"] == nil || byPV["gone"]["usageKnown"] != false || byPV["a"]["usageKnown"] != true {
		t.Errorf("missing-directory row = %v", byPV["gone"])
	}

	w = httptest.NewRecorder()
	srv.handleAPIStatus(w, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var resp map[string]interface{}
	decodeJSON(t, w.Body, &resp)
	summary := resp["summary"].(map[string]interface{})
	counts, _ := summary["quotaStatusCounts"].(map[string]interface{})
	if counts["failed"] != float64(4) || summary["failedCount"] != float64(4) {
		t.Errorf("summary = %v", summary)
	}
	if summary["totalDirectories"] != float64(2) || summary["quotaDirectories"] != float64(0) {
		t.Errorf("directory counts = %v", summary)
	}
	if resp["pvStatusAvailable"] != true {
		t.Errorf("pvStatusAvailable = %v", resp["pvStatusAvailable"])
	}
}

// Without a Kubernetes client the page must not claim that nothing failed.
func TestAPIStatusWithoutClientSaysPVStatusUnavailable(t *testing.T) {
	srv := &Server{basePath: t.TempDir()}
	w := httptest.NewRecorder()
	srv.handleAPIStatus(w, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var resp map[string]interface{}
	decodeJSON(t, w.Body, &resp)
	if resp["pvStatusAvailable"] != false {
		t.Errorf("pvStatusAvailable = %v", resp["pvStatusAvailable"])
	}
}

func TestAPIServesReasonCatalogue(t *testing.T) {
	w := httptest.NewRecorder()
	(&Server{}).routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/quota-reasons", nil))
	var resp map[string]reasonEntry
	decodeJSON(t, w.Body, &resp)
	if resp["LimitsNotEnforced"].KO.NextStep == "" || resp["EnforcementFailed"].EN.Explanation == "" {
		t.Errorf("catalogue = %v", resp)
	}
}

// Runs the page's DOM-free helpers in node.
func TestDashboardHelpers(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	_, rest, ok := strings.Cut(dashboardHTML, "// helpers:start")
	helpers, _, ok2 := strings.Cut(rest, "// helpers:end")
	if !ok || !ok2 {
		t.Fatal("helper markers not found in dashboard.html")
	}
	script := "//" + helpers + `
const assert = require('assert');
assert.strictEqual(formatChange(-2048), '-2 KiB');
assert.strictEqual(formatChange(2048), '+2 KiB');
assert.strictEqual(formatChange(0), '-');
assert.strictEqual(quotaText(0, '0 B'), '-');
assert.strictEqual(quotaText(1024, '1 KiB'), '1 KiB');
assert.strictEqual(rowState({quotaStatus: 'failed', status: 'ok'}), 'failed');
assert.strictEqual(rowState({quotaStatus: 'applied', status: 'warning'}), 'warning');
const rows = [
  {pvName: 'ok', status: 'ok', usedPct: 10},
  {pvName: 'none', status: 'no_quota', usedPct: 0},
  {pvName: 'warn', status: 'warning', usedPct: 95},
  {pvName: 'ex', status: 'exceeded', usedPct: 101},
  {pvName: 'fail', status: 'ok', quotaStatus: 'failed', usedPct: 1},
  {pvName: 'ok2', status: 'ok', usedPct: 50},
];
assert.deepStrictEqual([...rows].sort(compareSeverity).map(r => r.pvName),
  ['fail', 'ex', 'warn', 'ok2', 'ok', 'none']);
assert.deepStrictEqual({...namespaceTotals([
  {namespace: 'a', used: 1, quota: 2},
  {namespace: '', used: 100, quota: 100},
  {namespace: 'a', used: 3, quota: 4},
])}, {a: {used: 4, quota: 6}});
for (const k of ['metaKey', 'ctrlKey', 'altKey']) assert.ok(hasModifier({[k]: true}), k);
assert.ok(!hasModifier({shiftKey: true}));
`
	file := filepath.Join(t.TempDir(), "helpers.js")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- node from PATH running a script this test just wrote
	if out, err := exec.Command(node, file).CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

// The page groups failed volumes by this field, so every reason needs it.
func TestEveryReasonSaysWhetherALimitIsInForce(t *testing.T) {
	w := httptest.NewRecorder()
	(&Server{}).routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/quota-reasons", nil))
	var resp map[string]struct {
		LimitInForce string `json:"limitInForce"`
	}
	decodeJSON(t, w.Body, &resp)
	if len(resp) != len(reasonCatalogue) {
		t.Fatalf("served %d of %d reasons", len(resp), len(reasonCatalogue))
	}
	// docs/integration-contract.md, column "Is a limit in force?".
	want := map[string]string{"LimitsNotEnforced": "none", "FilesystemUnavailable": "none", "EnforcementFailed": "unknown",
		"UnsafeShrinkRejected": "previous", "PolicyUnavailable": "previous", "ProjectIDExhausted": "previous",
		"StorageClassBindingPathFallbackRejected": "previous", "HAStandby": "previous", "UnsafePath": "previous",
		"PathOverlap": "previous"}
	for reason := range reasonCatalogue {
		if got := resp[reason].LimitInForce; got != want[reason] || got == "" {
			t.Errorf("%s: limitInForce = %q, want %q", reason, got, want[reason])
		}
	}
}

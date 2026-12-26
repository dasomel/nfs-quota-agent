package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// decodeStrict requires out to be exactly one document of T's fields.
func decodeStrict[T any](t *testing.T, out string) T {
	t.Helper()
	var doc T
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("decode: %v\n%q", err, out)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		t.Fatalf("more than one document: %q", out)
	}
	// Round trip: nothing in the output is lost or added by the struct.
	again, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if json.Unmarshal([]byte(out), &a) != nil || json.Unmarshal(again, &b) != nil || !reflect.DeepEqual(a, b) {
		t.Errorf("round trip differs:\n%s\n%s", out, again)
	}
	return doc
}

func str(p *string) string {
	if p == nil {
		return "<null>"
	}
	return *p
}

func TestStatusJSON(t *testing.T) {
	base := statusFixture(t, fakeBtrfs{})
	useStatusClient(t, fake.NewSimpleClientset(
		nfsPV("pv-full", "/data/pvc-full", "applied"), nfsPV("pv-broken", "/data/gone", "failed")))
	out := capture(t, &os.Stdout, func() { runStatus([]string{"--path", base, "--format=json"}) })
	doc := decodeStrict[status.StatusDocument](t, out)

	if doc.Path != base || doc.Filesystem != "btrfs" || doc.Timestamp.IsZero() || doc.Disk.Total == 0 ||
		!doc.PVStatusAvailable || len(doc.Warnings) != 0 {
		t.Errorf("header: %+v", doc)
	}
	want := status.SummaryJSON{TotalDirectories: 3, TotalUsed: 966656 + 4096 + 100,
		TotalQuota: new(uint64(1048576 + 1073741824)), WarningCount: new(1), ExceededCount: new(0), FailedCount: new(1)}
	if !reflect.DeepEqual(doc.Summary, want) {
		t.Errorf("summary = %+v, want %+v", doc.Summary, want)
	}
	var names []string
	for _, q := range doc.Quotas {
		names = append(names, str(q.Directory)+" "+str(q.Status)+" "+str(q.PVName)+" "+str(q.QuotaStatus)+" "+str(q.QuotaStatusReason))
	}
	if !slices.Equal(names, []string{
		"gone <null> pv-broken failed EnforcementFailed",
		"pvc-full warning pv-full <null> <null>",
		"pvc-low ok <null> <null> <null>",
		"pvc-none no_quota <null> <null> <null>",
	}) {
		t.Errorf("rows = %q", names)
	}
	full, none := doc.Quotas[1], doc.Quotas[3]
	if *full.Used != 966656 || *full.Quota != 1048576 || *full.UsedPct < 92 || *full.UsedPct > 93 {
		t.Errorf("full = %+v", full)
	}
	if none.Quota != nil || none.UsedPct != nil || *none.Used != 100 || doc.Quotas[0].Used != nil {
		t.Errorf("absent values: %+v %+v", none, doc.Quotas[0])
	}
}

// The table stops at 20 rows; a script gets them all.
func TestStatusJSONWithoutCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	base := statusFixture(t, fakeBtrfs{})
	for i := range 30 {
		if err := os.Mkdir(base+"/d"+strings.Repeat("x", i+1), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	var out string
	errOut := capture(t, &os.Stderr, func() {
		out = capture(t, &os.Stdout, func() { runStatus([]string{"--path", base, "--format", "json"}) })
	})
	doc := decodeStrict[status.StatusDocument](t, out)
	if len(doc.Quotas) != 33 || doc.PVStatusAvailable || len(doc.Warnings) != 0 || errOut != "" {
		t.Errorf("rows %d, available %v, warnings %q, stderr %q", len(doc.Quotas), doc.PVStatusAvailable, doc.Warnings, errOut)
	}
}

func TestStatusJSONShowsPartialFailure(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	useStatusClient(t, client)
	base := statusFixture(t, fakeBtrfs{reportFails: true})
	var out string
	errOut := capture(t, &os.Stderr, func() {
		out = capture(t, &os.Stdout, func() { runStatus([]string{"--path", base, "--format=json"}) })
	})
	doc := decodeStrict[status.StatusDocument](t, out)
	all := strings.Join(doc.Warnings, "\n")
	for _, want := range []string{"cannot list PersistentVolumes", "connection refused", "quota report failed"} {
		if !strings.Contains(all, want) || !strings.Contains(errOut, want) {
			t.Errorf("no %q in warnings %q / stderr %q", want, doc.Warnings, errOut)
		}
	}
	if doc.PVStatusAvailable || len(doc.Quotas) != 3 {
		t.Errorf("doc = %+v", doc)
	}
}

func TestStatusJSONSaysPVsAreUnknown(t *testing.T) {
	for _, cause := range []error{errors.New("forbidden"), context.DeadlineExceeded} {
		client := fake.NewSimpleClientset()
		client.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, cause
		})
		useStatusClient(t, client)
		base := statusFixture(t, fakeBtrfs{})
		var out string
		capture(t, &os.Stderr, func() {
			out = capture(t, &os.Stdout, func() { runStatus([]string{"--path", base, "--format=json"}) })
		})
		var doc map[string]any
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		row := doc["quotas"].([]any)[0].(map[string]any)
		if row["pvKnown"] != false || row["pvName"] != nil {
			t.Errorf("%v: row = %v", cause, row)
		}
		if v, ok := doc["summary"].(map[string]any)["failedCount"]; !ok || v != nil {
			t.Errorf("%v: failedCount = %v, want null", cause, v)
		}
	}
}

func TestStatusJSONHasTheBasenameWarning(t *testing.T) {
	useStatusClient(t, fake.NewSimpleClientset(nfsPV("a", "/other/pvc-low", "applied")))
	base := statusFixture(t, fakeBtrfs{})
	var out string
	capture(t, &os.Stderr, func() {
		out = capture(t, &os.Stdout, func() { runStatus([]string{"--path", base, "--format=json"}) })
	})
	doc := decodeStrict[status.StatusDocument](t, out)
	if len(doc.Warnings) != 1 || !strings.Contains(doc.Warnings[0], "--nfs-server-path") {
		t.Errorf("warnings = %q", doc.Warnings)
	}
}

func TestTopJSON(t *testing.T) {
	base := statusFixture(t, fakeBtrfs{})
	out := capture(t, &os.Stdout, func() { runTop([]string{"--path", base, "--format=json", "-n", "2"}) })
	doc := decodeStrict[status.TopDocument](t, out)
	if strings.Count(out, "\n") != 1 || len(doc.Quotas) != 2 || str(doc.Quotas[0].Directory) != "pvc-full" ||
		len(doc.Warnings) != 0 {
		t.Errorf("out = %q", out)
	}
}

func TestTopJSONShowsReportFailure(t *testing.T) {
	base := statusFixture(t, fakeBtrfs{reportFails: true})
	var out string
	capture(t, &os.Stderr, func() {
		out = capture(t, &os.Stdout, func() { runTop([]string{"--path", base, "--format=json"}) })
	})
	doc := decodeStrict[status.TopDocument](t, out)
	if len(doc.Warnings) != 1 || !strings.Contains(doc.Warnings[0], "quota report failed") {
		t.Errorf("warnings = %q", doc.Warnings)
	}
}

// `audit --format=json` prints the log's own lines, so scripts can rely on the
// log's field names.
func TestAuditJSONPrintsTheStoredLines(t *testing.T) {
	file := filepath.Join(t.TempDir(), "audit.log")
	logger, err := audit.NewLogger(audit.Config{Enabled: true, FilePath: file, NodeName: "n", AgentID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	attempt := audit.AttemptContext{CorrelationID: "c", EnforcedQuota: 1024, Policy: &audit.PolicyProvenance{
		Name: "p", UID: "u", Generation: 2, Outcome: "ClampedToMax", DecisionID: "d"}}
	logger.LogQuotaCreate("pv-a", "team", "data", "/export/<a&b> \u2028\x1b é", "pv_a", 7, 1025, "xfs", nil, attempt)
	logger.LogQuotaUpdate("pv-a", "/export/a", "pv_a", 7, 1025, 2048, "xfs", errors.New("boom\n\"x\""), attempt)
	logger.LogQuotaDelete("pv-b", "/export/b", "pv_b", 8, nil,
		audit.Removal{Reason: audit.ReasonPathTakenOver, ReplacedByPV: "pv-c", OldQuota: 5, FSType: "ext4"})
	logger.LogCleanup("/export/c", "pv_c", 9, nil)
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(file) // #nosec G304 -- test temp dir
	if err != nil {
		t.Fatal(err)
	}

	out := capture(t, &os.Stdout, func() { runAudit([]string{"--file", file, "--format=json"}) })
	if out != string(stored) {
		t.Errorf("got\n%s\nwant\n%s", out, stored)
	}
	lines := strings.SplitAfter(out, "\n")
	for _, line := range lines[:len(lines)-1] {
		var e audit.Entry
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e); err != nil {
			t.Fatalf("%v: %q", err, line)
		}
		again, err := json.Marshal(e)
		if err != nil || string(again)+"\n" != line {
			t.Errorf("re-marshal %v:\n%s\n%s", err, again, line)
		}
	}

	limited := capture(t, &os.Stdout, func() { runAudit([]string{"--file", file, "--format=json", "--limit=1"}) })
	if limited != lines[3] {
		t.Errorf("--limit=1: %q", limited)
	}
	if empty := capture(t, &os.Stdout, func() {
		runAudit([]string{"--file", file, "--format=json", "--pv=absent"})
	}); empty != "" {
		t.Errorf("no match: %q", empty)
	}
}

func TestAuditCleanLogWarnsNothing(t *testing.T) {
	if _, stderr, code := runCLI(t, "audit", "--file", auditFile(t), "--format=json"); code != 0 || stderr != "" {
		t.Errorf("exit %d, stderr %q", code, stderr)
	}
}

// One bad line costs that line: the rest is printed, exit 0, one warning.
func TestAuditWarnsAboutSkippedLines(t *testing.T) {
	file := filepath.Join(t.TempDir(), "audit.log")
	content := strings.Replace(auditFixture, "\n", "\n{cut\n", 1)
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"json", "table", "text"} {
		stdout, stderr, code := runCLI(t, "audit", "--file", file, "--format", format)
		want := "Warning: skipped 1 unreadable line(s) in " + file + "\n"
		if code != 0 || stderr != want || !strings.Contains(stdout, "pv-b") || strings.Contains(stdout, "cut") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", format, code, stdout, stderr)
		}
	}
}

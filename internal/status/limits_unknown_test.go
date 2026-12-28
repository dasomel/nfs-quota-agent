package status

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// brokenReport detects fsType and fails the report command unless ok.
type brokenReport struct {
	fsType string
	ok     bool
}

func (b brokenReport) Run(name string, args ...string) ([]byte, error) {
	if b.ok && isEnforcementProbe(name, args) {
		return []byte(enforcedState), nil
	}
	if name == "df" {
		return []byte("Filesystem Type\n/dev/x " + b.fsType + "\n"), nil
	}
	if b.ok {
		return nil, nil
	}
	return nil, errors.New("report-broke")
}

// Every way a limit cannot be read, and the one that only looks like it.
func TestSampleSaysWhenLimitsCouldNotBeRead(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	for _, c := range []struct {
		name     string
		runner   brokenReport
		projects string
		projid   string
		unknown  bool
	}{
		{"xfs report", brokenReport{fsType: "xfs"}, missing, missing, true},
		{"ext4 report", brokenReport{fsType: "ext4"}, missing, missing, true},
		{"btrfs report", brokenReport{fsType: "btrfs"}, missing, missing, true},
		{"undetected", brokenReport{fsType: "nfs4", ok: true}, missing, missing, true},
		{"xfs unreadable projects", brokenReport{fsType: "xfs", ok: true}, dir, missing, true},
		{"xfs unreadable projid", brokenReport{fsType: "xfs", ok: true}, missing, dir, true},
		{"ext4 unreadable projects", brokenReport{fsType: "ext4", ok: true}, dir, missing, true},
		{"ext4 unreadable projid", brokenReport{fsType: "ext4", ok: true}, missing, dir, true},
		{"xfs missing files", brokenReport{fsType: "xfs", ok: true}, missing, missing, false},
		{"ext4 missing files", brokenReport{fsType: "ext4", ok: true}, missing, missing, false},
		{"btrfs ignores mapping", brokenReport{fsType: "btrfs", ok: true}, dir, dir, false},
	} {
		restore := quota.SetCommandRunnerForTesting(c.runner)
		got := CollectUsage(t.TempDir(), c.projects, c.projid).ReportFailed
		restore()
		if got != c.unknown {
			t.Errorf("%s: limits unknown = %v, want %v", c.name, got, c.unknown)
		}
	}
}

func brokenExport(t *testing.T) string {
	t.Helper()
	t.Cleanup(quota.SetCommandRunnerForTesting(brokenReport{fsType: "xfs"}))
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "pvc-a"), 0o750); err != nil {
		t.Fatal(err)
	}
	return base
}

func quiet(t *testing.T, f func() error) string {
	t.Helper()
	old := os.Stderr
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = null
	defer func() { os.Stderr = old; _ = null.Close() }()
	return stdout(t, f)
}

func TestTablesSayUnknownNotNoQuota(t *testing.T) {
	base := brokenExport(t)
	for name, out := range map[string]string{
		"status": quiet(t, func() error { return ShowStatus(base, false, nil) }),
		"top":    quiet(t, func() error { return ShowTop(base, 10, false) }),
		"report": quiet(t, func() error { return GenerateReport(base, "table", "") }),
	} {
		row := ""
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "pvc-a") {
				row = line
			}
		}
		if !strings.Contains(out, "Warning: quota report failed") || !strings.Contains(out, "report-broke") {
			t.Errorf("%s: no warning:\n%s", name, out)
		}
		if !strings.Contains(row, "unknown") || strings.Contains(out, "no quota") || strings.Contains(out, "no_quota") {
			t.Errorf("%s: row %q", name, row)
		}
		if name != "top" && (strings.Contains(out, "Total quota:       0 B") || !strings.Contains(out, "Exceeded:          unknown")) {
			t.Errorf("%s: summary:\n%s", name, out)
		}
	}
}

// A JSON consumer must not read "no quota" or "0 exceeded" from a report that was not read.
func TestJSONSaysUnknown(t *testing.T) {
	base := brokenExport(t)
	decode := func(out string) map[string]any {
		var m map[string]any
		if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return m
	}
	for name, out := range map[string]string{
		"status": quiet(t, func() error { return ShowStatusJSON(base, PVData{}) }),
		"top":    quiet(t, func() error { return ShowTopJSON(base, 10, false) }),
		"report": quiet(t, func() error { return GenerateReport(base, "json", "") }),
	} {
		doc := decode(out)
		available, limitKnown, limit, pct := "quotaReportAvailable", "limitKnown", "quota", "usedPct"
		if name == "report" {
			available, limitKnown, limit, pct = "quota_report_available", "limit_known", "quota_bytes", "used_pct"
		}
		known, present := doc[available]
		if !present || known != false {
			t.Errorf("%s: quotaReportAvailable = %v", name, known)
		}
		if w, _ := doc["warnings"].([]any); len(w) != 1 || !strings.Contains(w[0].(string), "report-broke") {
			t.Errorf("%s: warnings = %v", name, doc["warnings"])
		}
		row := doc["quotas"].([]any)[0].(map[string]any)
		if row["status"] != "unknown" || row[limitKnown] != false || row[limit] != nil || row[pct] != nil {
			t.Errorf("%s: row = %v", name, row)
		}
		keys := map[string][]string{"status": {"totalQuota", "warningCount", "exceededCount"},
			"report": {"total_quota_bytes", "warning_count", "exceeded_count"}}[name]
		for _, k := range keys {
			if v, ok := doc["summary"].(map[string]any)[k]; !ok || v != nil {
				t.Errorf("%s: summary.%s = %v, want null", name, k, v)
			}
		}
	}
	for format, want := range map[string][]string{
		"csv":  {",unknown,,unknown"},
		"yaml": {"warning_count: null", "exceeded_count: null", "status: unknown", "quota_report_available: false"},
	} {
		out := quiet(t, func() error { return GenerateReport(base, format, "") })
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("%s: no %q in\n%s", format, w, out)
			}
		}
	}
}

// A tool's colour codes and carriage returns do not reach the cause text.
func TestLimitsErrorDetailHasNoControlCharacters(t *testing.T) {
	e := &LimitsError{Cause: CauseReport, Err: errors.New("\x1b[31mred\x1b[0m\rover\tthere\x00\x7f\r\nsecond line")}
	if got, want := e.Detail(), "[31mred[0mover there"; got != want {
		t.Errorf("Detail() = %q, want %q", got, want)
	}
	e.Err = errors.New(strings.Repeat("\x1b", maxDetail) + strings.Repeat("a", maxDetail))
	if got := e.Detail(); got != strings.Repeat("a", maxDetail) {
		t.Errorf("the limit counts dropped characters: %q", got)
	}
}

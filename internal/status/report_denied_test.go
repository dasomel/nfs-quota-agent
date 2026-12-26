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

// enforcedState is what `xfs_quota -c "state -p"` prints where limits hold.
const enforcedState = "Project quota state on /data (/dev/loop0)\n  Accounting: ON\n  Enforcement: ON\n"

// toolOutput detects fsType, answers the report with output and exit 0, and
// says limits are enforced.
type toolOutput struct{ fsType, output string }

func (o toolOutput) Run(name string, args ...string) ([]byte, error) {
	if isEnforcementProbe(name, args) {
		return []byte(enforcedState), nil
	}
	if name == "df" {
		if o.fsType == "" {
			return nil, errors.New("df-broke\nsecond line " + strings.Repeat("x", 500))
		}
		return []byte("Filesystem Type\n/dev/x " + o.fsType + "\n"), nil
	}
	return []byte(o.output), nil
}

func isEnforcementProbe(name string, args []string) bool {
	return name == "xfs_quota" && strings.Contains(strings.Join(args, " "), "state -p")
}

// probedOutput is toolOutput with its own answer to the enforcement probe,
// which it counts.
type probedOutput struct {
	toolOutput
	state    string
	stateErr error
	probes   *int
}

func (o probedOutput) Run(name string, args ...string) ([]byte, error) {
	if isEnforcementProbe(name, args) {
		*o.probes++
		return []byte(o.state), o.stateErr
	}
	return o.toolOutput.Run(name, args...)
}

const denied = "XFS_GETQUOTA: Operation not permitted\n"

func exportWith(t *testing.T, runner quota.CommandRunner) string {
	t.Helper()
	t.Cleanup(quota.SetCommandRunnerForTesting(runner))
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "pvc-a"), 0o750); err != nil {
		t.Fatal(err)
	}
	return base
}

// xfs_quota without privilege exits 0: that is not a report without limits.
func TestDeniedReportIsUnknownForEveryConsumer(t *testing.T) {
	header := "Project quota on /data (/dev/loop0)\nProject ID Used Soft Hard Warn/Grace\n---------- ----------\n"
	for name, output := range map[string]string{
		"alone":   denied,
		"headers": header + denied,
		"rows":    header + "#7 4 0 1024 00\n" + denied,
		"mid-row": header + "#7 4 0 10" + denied + "24 00\n",
	} {
		t.Run(name, func(t *testing.T) {
			base := exportWith(t, toolOutput{"xfs", output})
			sample := CollectUsage(base, "/none/projects", "/none/projid")
			var unknown *LimitsError
			if !sample.ReportFailed || !errors.As(sample.ReportError, &unknown) || unknown.Cause != CauseDenied ||
				len(sample.Dirs) != 1 || !sample.Dirs[0].LimitUnknown || sample.Dirs[0].Quota != 0 {
				t.Fatalf("sample = %+v %+v", sample, sample.Dirs)
			}
			for cmd, out := range map[string]string{
				"status": quiet(t, func() error { return ShowStatus(base, false, nil) }),
				"report": quiet(t, func() error { return GenerateReport(base, "table", "") }),
			} {
				if !strings.Contains(out, "Warning: the quota tool reported an error") || !strings.Contains(out, "Operation not permitted") ||
					!strings.Contains(out, "Exceeded:          unknown") || strings.Contains(out, "no quota") || strings.Contains(out, "no_quota") {
					t.Errorf("%s:\n%s", cmd, out)
				}
			}
			var doc struct {
				Available *bool `json:"quotaReportAvailable"`
				Summary   map[string]any
			}
			if err := json.Unmarshal([]byte(quiet(t, func() error { return ShowStatusJSON(base, PVData{}) })), &doc); err != nil {
				t.Fatal(err)
			}
			if doc.Available == nil || *doc.Available {
				t.Errorf("quotaReportAvailable = %v", doc.Available)
			}
			for _, k := range []string{"totalQuota", "warningCount", "exceededCount"} {
				if v, ok := doc.Summary[k]; !ok || v != nil {
					t.Errorf("summary.%s = %v, want null", k, v)
				}
			}
		})
	}
}

// No project yet, or a finished report without rows, is "no limits".
func TestReportWithoutRowsIsNotUnknown(t *testing.T) {
	for name, runner := range map[string]toolOutput{
		"xfs empty":   {"xfs", ""},
		"xfs headers": {"xfs", "Project quota on /data (/dev/loop0)\n---------- ----------\n"},
		"ext4":        {"ext4", "*** Report for project quotas on device /dev/loop0\n----------------------------------------\n\n\n"},
	} {
		base := exportWith(t, runner)
		empty := filepath.Join(t.TempDir(), "empty")
		if err := os.WriteFile(empty, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, mapping := range []string{"/none/mapping", empty} {
			if s := CollectUsage(base, mapping, mapping); s.ReportFailed || s.Dirs[0].LimitUnknown {
				t.Errorf("%s %s: unknown: %v", name, mapping, s.ReportError)
			}
		}
	}
}

// Only projid unreadable: rows printed as "#<id>" are still placed through the
// projects file; only the rest is unknown.
func TestUnreadableProjidKeepsPlacedLimits(t *testing.T) {
	for _, c := range []struct{ fsType, output string }{
		{"xfs", "#7 990 0 1000 00\n"},
		{"ext4", "#7 -- 990 0 1000 1 0 0\n\n\n"},
	} {
		base := exportWith(t, toolOutput{c.fsType, c.output})
		if err := os.Mkdir(filepath.Join(base, "pvc-b"), 0o750); err != nil {
			t.Fatal(err)
		}
		projects := filepath.Join(t.TempDir(), "projects")
		if err := os.WriteFile(projects, []byte("7:"+filepath.Join(base, "pvc-a")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		usages, unknown, err := ReadDirUsages(base, c.fsType, projects, t.TempDir())
		if err != nil || unknown == nil || unknown.Cause != CauseMapping || !unknown.Partial {
			t.Fatalf("%s: unknown = %+v, err = %v", c.fsType, unknown, err)
		}
		got := map[string]DirUsage{}
		for _, du := range usages {
			got[filepath.Base(du.Path)] = du
		}
		if a := got["pvc-a"]; a.LimitUnknown || a.Quota != 1000*1024 || a.Used != 990*1024 {
			t.Errorf("%s: placed row = %+v", c.fsType, a)
		}
		if b := got["pvc-b"]; !b.LimitUnknown || b.Quota != 0 {
			t.Errorf("%s: other row = %+v", c.fsType, b)
		}
		// Unreadable projects places nothing.
		if _, unknown, _ = ReadDirUsages(base, c.fsType, t.TempDir(), t.TempDir()); unknown == nil || unknown.Partial {
			t.Errorf("%s: projects unreadable: %+v", c.fsType, unknown)
		}
	}
}

func TestCauseDetailIsOneBoundedLine(t *testing.T) {
	base := exportWith(t, toolOutput{})
	var unknown *LimitsError
	if !errors.As(CollectUsage(base, "/none", "/none").ReportError, &unknown) || unknown.Detail() != "df-broke" ||
		strings.Contains(unknown.Error(), "second line") {
		t.Errorf("unknown = %v", unknown)
	}
	long := &LimitsError{Cause: CauseReport, Err: errors.New("exit 1, output: ERROR: " + strings.Repeat("é", 500) + "\nmore")}
	if d := long.Detail(); len([]rune(d)) != maxDetail+3 || strings.Contains(d, "more") {
		t.Errorf("detail = %d characters", len([]rune(d)))
	}
}

// An export mounted without project quota reports no rows and exits 0: its
// limits are unknown, not absent. Only an empty report is probed.
func TestEmptyReportIsUnknownOnlyWhereNotEnforced(t *testing.T) {
	const (
		noRows = "*** Report for project quotas on device /dev/loop0\n----------------------------------------\n\n\n"
		off    = "Project quota state on /data (/dev/loop0)\n  Accounting: ON\n  Enforcement: OFF\n"
	)
	for _, c := range []struct {
		name, fsType, report, state string
		stateErr                    error
		unknown                     bool
		probes                      int
	}{
		{name: "xfs not enforced", fsType: "xfs", unknown: true, probes: 1},
		{name: "xfs root row only, off", fsType: "xfs", report: "#0 4 0 0 00\n", state: off, unknown: true, probes: 1},
		{name: "xfs enforced", fsType: "xfs", state: enforcedState, probes: 1},
		{name: "xfs probe fails", fsType: "xfs", stateErr: errors.New("exit status 1"), probes: 1},
		{name: "xfs probe unrecognized", fsType: "xfs", state: "foreign filesystem\n", probes: 1},
		{name: "xfs rows", fsType: "xfs", report: "#7 4 0 1024 00\n"},
		{name: "ext4 not enforced", fsType: "ext4", report: noRows, state: off, unknown: true, probes: 1},
		{name: "ext4 enforced", fsType: "ext4", report: noRows, state: enforcedState, probes: 1},
		{name: "ext4 probe fails", fsType: "ext4", report: noRows, stateErr: errors.New("exit status 1"), probes: 1},
		{name: "ext4 rows", fsType: "ext4", report: "#7 -- 4 0 1024 1 0 0\n\n\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			probes := 0
			base := exportWith(t, probedOutput{toolOutput{c.fsType, c.report}, c.state, c.stateErr, &probes})
			projects := filepath.Join(t.TempDir(), "projects")
			if err := os.WriteFile(projects, []byte("7:"+filepath.Join(base, "pvc-a")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			sample := CollectUsage(base, projects, "/none/projid")
			if probes != c.probes {
				t.Errorf("probes = %d, want %d", probes, c.probes)
			}
			if sample.ReportFailed != c.unknown || len(sample.Dirs) != 1 || sample.Dirs[0].LimitUnknown != c.unknown {
				t.Fatalf("sample = %+v %+v", sample.ReportError, sample.Dirs)
			}
			if !c.unknown {
				return
			}
			var unknown *LimitsError
			if !errors.As(sample.ReportError, &unknown) || unknown.Cause != "not_enforced" || !errors.Is(unknown.Err, quota.ErrNotEnforced) {
				t.Errorf("unknown = %v", sample.ReportError)
			}
		})
	}
}

func TestStatusWarnsWhenLimitsAreNotEnforced(t *testing.T) {
	probes := 0
	base := exportWith(t, probedOutput{toolOutput: toolOutput{"xfs", ""}, probes: &probes})
	out := quiet(t, func() error { return ShowStatus(base, false, nil) })
	if !strings.Contains(out, "Warning: the filesystem does not enforce project quotas, limits are missing:") ||
		!strings.Contains(out, "Exceeded:          unknown") || strings.Contains(out, "no quota") {
		t.Errorf("status:\n%s", out)
	}
}

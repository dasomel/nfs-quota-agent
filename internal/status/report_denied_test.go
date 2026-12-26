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

// toolOutput detects fsType and answers the report with output and exit 0.
type toolOutput struct{ fsType, output string }

func (o toolOutput) Run(name string, _ ...string) ([]byte, error) {
	if name == "df" {
		if o.fsType == "" {
			return nil, errors.New("df-broke\nsecond line " + strings.Repeat("x", 500))
		}
		return []byte("Filesystem Type\n/dev/x " + o.fsType + "\n"), nil
	}
	return []byte(o.output), nil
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

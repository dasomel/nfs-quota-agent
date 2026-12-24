package metrics

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// sampleLine is one exposition sample: name, optional {labels}, value. Label
// values may hold only the escapes the text format knows.
var (
	sampleLine = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{(.*)\})? (\S+)$`)
	labelPair  = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\\n]|\\[\\"n])*)"(?:,|$)`)
)

// parseExposition returns every sample keyed by name plus sorted labels. It
// fails the test on a line it cannot read and on two samples with one key.
func parseExposition(t *testing.T, body string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, line := range strings.Split(body, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := sampleLine.FindStringSubmatch(line)
		if m == nil || !utf8.ValidString(line) {
			t.Fatalf("unreadable sample line %q", line)
		}
		var labels []string
		for rest := m[3]; rest != ""; {
			p := labelPair.FindStringSubmatch(rest)
			if p == nil {
				t.Fatalf("unreadable labels in %q", line)
			}
			labels = append(labels, p[1]+"="+p[2])
			rest = rest[len(p[0]):]
		}
		slices.Sort(labels)
		key := m[1] + "{" + strings.Join(labels, ",") + "}"
		if _, dup := out[key]; dup {
			t.Errorf("duplicate series %s", key)
		}
		out[key] = m[4]
	}
	return out
}

func mkdirs(t *testing.T, base string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
}

func TestUsage_SameBasenameWithoutPVIsNotDuplicated(t *testing.T) {
	base := t.TempDir()
	mkdirs(t, base, "ns1/data", "ns2/data")
	c := &Collector{agent: &fakeAgent{basePath: base, sample: collected(base)}}
	parseExposition(t, c.usageMetrics())
}

func wantSeries(t *testing.T, got map[string]string, key, value string) {
	t.Helper()
	if got[key] != value {
		t.Errorf("%s = %q, want %q; series: %v", key, got[key], value, got)
	}
}

func TestUsage_SameClaimNameInTwoNamespaces(t *testing.T) {
	base := t.TempDir()
	mkdirs(t, base, "ns1/data", "ns2/data")
	c := &Collector{agent: &fakeAgent{basePath: base, sample: collected(base), volumeLabels: map[string]status.VolumeLabels{
		filepath.Join(base, "ns1/data"): {PV: "pv-1", PVC: "data", Namespace: "ns1"},
		filepath.Join(base, "ns2/data"): {PV: "pv-2", PVC: "data", Namespace: "ns2"},
	}}}
	got := parseExposition(t, c.usageMetrics())
	wantSeries(t, got, "nfs_quota_used_bytes{directory=data,namespace=ns1,pv=pv-1,pvc=data}", "0")
	wantSeries(t, got, "nfs_quota_used_bytes{directory=data,namespace=ns2,pv=pv-2,pvc=data}", "0")
}

// namespace="" would make Prometheus, with honor_labels, drop the target's own
// namespace label, so an unknown namespace is left out instead.
func TestUsage_UnknownValues(t *testing.T) {
	var sb strings.Builder
	writeUsage(&sb, []status.DirUsage{
		{Path: "/e/plain", Used: 5, Quota: 10, QuotaPct: 50},
		{Path: "/e/unclaimed", Used: 1, Quota: 10, QuotaPct: 10},
	}, map[string]status.VolumeLabels{"/e/unclaimed": {PV: "pv-free"}})
	for _, want := range []string{
		`nfs_quota_used_bytes{directory="plain",pv="",pvc=""} 5`,
		`nfs_quota_limit_bytes{directory="plain",pv="",pvc=""} 10`,
		`nfs_quota_used_percent{directory="plain",pv="",pvc=""} 50.00`,
		`nfs_quota_used_bytes{directory="unclaimed",pv="pv-free",pvc=""} 1`,
	} {
		if !strings.Contains(sb.String(), want+"\n") {
			t.Errorf("missing %q in:\n%s", want, sb.String())
		}
	}
}

// Unlabelled directories of one name are one series: the one with a limit and
// the highest percentage, so a usage alert still sees the fullest, and all
// three metrics come from that one directory.
func TestUsage_SameBasenameKeepsTheFullest(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dirs        []status.DirUsage
		used, limit string
	}{
		{"highest percentage", []status.DirUsage{
			{Path: "/e/a/data", Used: 500, Quota: 1000, QuotaPct: 50},
			{Path: "/e/b/data", Used: 95, Quota: 100, QuotaPct: 95},
		}, "95", "100"},
		{"a limit before none", []status.DirUsage{
			{Path: "/e/a/data", Used: 900},
			{Path: "/e/b/data", Used: 0, Quota: 100},
		}, "0", "100"},
		{"then usage", []status.DirUsage{
			{Path: "/e/a/data", Used: 1},
			{Path: "/e/b/data", Used: 2},
		}, "2", ""},
		{"then path", []status.DirUsage{
			{Path: "/e/b/data", Used: 50, Quota: 200, QuotaPct: 25},
			{Path: "/e/a/data", Used: 50, Quota: 100, QuotaPct: 25},
		}, "50", "100"},
	} {
		for range 2 { // whatever order the directories come in
			var sb strings.Builder
			writeUsage(&sb, tc.dirs, nil)
			got := parseExposition(t, sb.String())
			wantSeries(t, got, "nfs_quota_used_bytes{directory=data,pv=,pvc=}", tc.used)
			wantSeries(t, got, "nfs_quota_limit_bytes{directory=data,pv=,pvc=}", tc.limit)
			slices.Reverse(tc.dirs)
		}
	}
}

func TestUsage_LabelValuesAreEscaped(t *testing.T) {
	var sb strings.Builder
	writeUsage(&sb, []status.DirUsage{
		{Path: "/e/q\"b\\s\nn", Used: 1},
		{Path: "/e/bad\xff", Used: 2},
		{Path: "/e/bad\xfe", Used: 3},
	}, nil)
	got := parseExposition(t, sb.String()) // the two bad names render alike
	wantSeries(t, got, `nfs_quota_used_bytes{directory=q\"b\\s\nn,pv=,pvc=}`, "1")
	wantSeries(t, got, "nfs_quota_used_bytes{directory=bad\uFFFD,pv=,pvc=}", "3")
}

package main

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s:\n--- got\n%s\n--- want\n%s", name, got, want)
	}
}

// fakeBtrfs answers detection and the qgroup report, so the commands show
// limits without a quota filesystem.
type fakeBtrfs struct{ reportFails bool }

func (f fakeBtrfs) Run(name string, args ...string) ([]byte, error) {
	switch {
	case name == "df":
		return []byte("Filesystem Type\n/dev/x btrfs\n"), nil
	case name == "btrfs" && !f.reportFails:
		return []byte("0/257 966656 966656 1048576 none pvc-full\n" +
			"0/258 4096 4096 1073741824 none pvc-low\n"), nil
	}
	return nil, errors.New("not available in tests")
}

// statusFixture is an export with a nearly full, a low and an unlimited volume.
func statusFixture(t *testing.T, runner fakeBtrfs) string {
	t.Helper()
	t.Cleanup(quota.SetCommandRunnerForTesting(runner))
	base := t.TempDir()
	for name, size := range map[string]int{"pvc-full": 1, "pvc-low": 1, "pvc-none": 100} {
		if err := os.Mkdir(filepath.Join(base, name), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, name, "f"), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return base
}

// hugeBtrfs has two limits whose sum does not fit in 64 bits.
type hugeBtrfs struct{ fakeBtrfs }

func (f hugeBtrfs) Run(name string, args ...string) ([]byte, error) {
	if name == "btrfs" {
		return []byte("0/257 966656 966656 1 none pvc-full\n" +
			"0/258 4096 4096 18446744073709551615 none pvc-low\n"), nil
	}
	return f.fakeBtrfs.Run(name, args...)
}

// The total saturates instead of wrapping to 0. Only the total lines are
// compared: they are what this golden is about.
func TestSaturatedTotalQuota(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	base := statusFixture(t, fakeBtrfs{})
	t.Cleanup(quota.SetCommandRunnerForTesting(hugeBtrfs{}))
	var got strings.Builder
	for _, run := range []func([]string){runStatus, func(a []string) { runReport(parseArgs(a)) }} {
		out := capture(t, &os.Stdout, func() { run([]string{"--path", base}) })
		got.WriteString(regexp.MustCompile(`(?m)^  Total quota:.*\n`).FindString(out))
	}
	golden(t, "total_quota_saturated", got.String())
}

// The disk figures, the clock and the temp directory differ between runs.
func normalize(out, base string) string {
	out = strings.ReplaceAll(out, base, "$BASE")
	out = regexp.MustCompile(`(?m)^(Total|Used|Available):( +).*$`).ReplaceAllString(out, "$1:$2<disk>")
	out = regexp.MustCompile(`(?m)^NFS Quota Top - .*$`).ReplaceAllString(out, "NFS Quota Top - <time>")
	return regexp.MustCompile(`(?m)^(Path: \S+) \| Total:.*$`).ReplaceAllString(out, "$1 | <disk>")
}

func TestStatusTableUnchanged(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	base := statusFixture(t, fakeBtrfs{})
	out := capture(t, &os.Stdout, func() { runStatus([]string{"--path", base}) })
	golden(t, "status_table", normalize(out, base))

	useStatusClient(t, fake.NewSimpleClientset(
		nfsPV("pv-full", "/data/pvc-full", "applied"), nfsPV("pv-broken", "/data/gone", "failed")))
	out = capture(t, &os.Stdout, func() { runStatus([]string{"--path", base, "--all"}) })
	golden(t, "status_pv_table", normalize(out, base))
}

func TestTopTableUnchanged(t *testing.T) {
	base := statusFixture(t, fakeBtrfs{})
	out := capture(t, &os.Stdout, func() { runTop([]string{"--path", base, "-n", "2"}) })
	golden(t, "top_table", normalize(out, base))
}

const auditFixture = `{"timestamp":"2026-01-02T03:04:05Z","action":"CREATE","pv_name":"pv-a","namespace":"team","pvc_name":"data","path":"/export/pvc-a","project_id":7,"new_quota_bytes":1048576,"fs_type":"xfs","success":true}
{"timestamp":"2026-01-02T04:00:00Z","action":"DELETE","pv_name":"pv-b","path":"/export/pvc-b","reason":"pv_deleted","success":true}
{"timestamp":"2026-01-03T00:00:00Z","action":"UPDATE","pv_name":"pv-a","path":"/export/pvc-a","success":false,"error":"boom","policy":{"name":"p","uid":"u","generation":2,"outcome":"ClampedToMax"}}
`

func auditFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path, []byte(auditFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAuditOutputUnchanged(t *testing.T) {
	file := auditFile(t)
	for name, args := range map[string][]string{
		"audit_table": nil,
		"audit_text":  {"--format", "text"},
		"audit_empty": {"--pv", "absent"},
	} {
		out := capture(t, &os.Stdout, func() { runAudit(append([]string{"--file", file}, args...)) })
		golden(t, name, out)
	}
}

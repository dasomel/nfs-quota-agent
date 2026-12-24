package status

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

const hostile = "a\x1b[2J\nb\tc"

// Directory and PV names come from the filesystem and the cluster.
func TestDirTableMakesEveryNamePrintable(t *testing.T) {
	long := strings.Repeat("볼", 50)
	got := table([]DirUsage{{Path: "/e/" + hostile, Used: 1}, {Path: "/e/" + long, Used: 1}},
		[]PVStatus{{PVName: hostile, Failed: true, Reason: hostile}})
	if strings.ContainsAny(got, "\x1b\t") || strings.Count(got, "\n") != 4 {
		t.Errorf("control characters reach the terminal:\n%q", got)
	}
	if !utf8.ValidString(got) || !strings.Contains(got, "볼볼볼...") {
		t.Errorf("a multi-byte name is not cut by rune:\n%q", got)
	}
}

type fakeDF struct{}

func (fakeDF) Run(name string, _ ...string) ([]byte, error) {
	if name == "df" {
		return []byte("Filesystem Type\n/dev/x other\n"), nil
	}
	return nil, errors.New("not available in tests")
}

func stdout(t *testing.T, f func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = old }()
	out := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		out <- string(b)
	}()
	if err := f(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	return <-out
}

// Failed volumes are printed also when the export has no directory at all.
func TestShowStatusListsFailedVolumesWithoutDirectories(t *testing.T) {
	t.Cleanup(quota.SetCommandRunnerForTesting(fakeDF{}))
	base := t.TempDir()
	got := stdout(t, func() error {
		return ShowStatus(base, false, []PVStatus{{PVName: "pv-gone", Path: filepath.Join(base, "gone"), Failed: true}})
	})
	if !strings.Contains(got, "gone") || !strings.Contains(got, "FAILED") || strings.Contains(got, "No project quotas") {
		t.Errorf("output = %s", got)
	}
}

// `top` prints directory names too.
func TestShowTopMakesDirectoryNamesPrintable(t *testing.T) {
	t.Cleanup(quota.SetCommandRunnerForTesting(fakeDF{}))
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, hostile), 0o750); err != nil {
		t.Fatal(err)
	}
	got := stdout(t, func() error { return ShowTop(base, 10, false) })
	if strings.Contains(got, "\x1b") || !strings.Contains(got, "a?[2J?b?c") {
		t.Errorf("output = %q", got)
	}
}

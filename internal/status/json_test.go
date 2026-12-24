package status

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// A directory name can be any bytes; the document still has to be JSON.
func TestJSONWithInvalidUTF8(t *testing.T) {
	s := snapshot{usages: []DirUsage{{Path: "/export/bad\xff\xfe\x1b[2J", Used: 1}}}
	for _, doc := range []any{
		newStatusDocument(s, PVData{PVs: []PVStatus{{PVName: "p\xff", Failed: true, Reason: "r\xff"}}}),
		newTopDocument(s, 1),
	} {
		var b bytes.Buffer
		if err := writeJSON(&b, doc, ""); err != nil {
			t.Fatal(err)
		}
		var got struct {
			Quotas []struct{ Directory *string }
		}
		if !utf8.Valid(b.Bytes()) || json.Unmarshal(b.Bytes(), &got) != nil || bytes.ContainsRune(b.Bytes(), 0x1b) ||
			!strings.Contains(*got.Quotas[len(got.Quotas)-1].Directory, "bad\ufffd\ufffd\x1b[2J") {
			t.Errorf("out = %q", b.String())
		}
	}
}

func TestStatusBoundaries(t *testing.T) {
	for pct, want := range map[float64]string{89.9: "ok", 90: "warning", 99.9: "warning", 100: "exceeded"} {
		s := snapshot{usages: []DirUsage{{Path: "/e/d", Quota: 1000, QuotaPct: pct}}}
		doc := newStatusDocument(s, PVData{})
		warn, over := doc.Summary.WarningCount, doc.Summary.ExceededCount
		if got := *doc.Quotas[0].Status; got != want || warn != map[string]int{"warning": 1}[want] ||
			over != map[string]int{"exceeded": 1}[want] {
			t.Errorf("%v%%: %s, %d warnings, %d exceeded", pct, got, warn, over)
		}
	}
}

// failingDF lets the filesystem detection succeed a number of times.
type failingDF struct{ left *int }

func (f failingDF) Run(name string, _ ...string) ([]byte, error) {
	if name == "df" && *f.left > 0 {
		*f.left--
		return []byte("Filesystem Type\n/dev/x other\n"), nil
	}
	return nil, errors.New("gone")
}

// `top --watch --format=json` is JSON Lines without terminal control codes.
func TestShowTopJSONWatch(t *testing.T) {
	left := 3
	t.Cleanup(quota.SetCommandRunnerForTesting(failingDF{&left}))
	old := topInterval
	t.Cleanup(func() { topInterval = old })
	topInterval = time.Millisecond

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	runErr := ShowTopJSON(t.TempDir(), 10, true)
	os.Stdout = stdout
	_ = w.Close()
	out, _ := io.ReadAll(r)

	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if runErr == nil || len(lines) != 3 || bytes.ContainsRune(out, 0x1b) {
		t.Fatalf("err %v, out %q", runErr, out)
	}
	for _, line := range lines {
		var doc TopDocument
		if err := json.Unmarshal([]byte(line), &doc); err != nil || doc.Quotas == nil {
			t.Errorf("line %q: %v", line, err)
		}
	}
}

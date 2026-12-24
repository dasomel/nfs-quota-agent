package audit

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	lineA = `{"timestamp":"2026-01-02T03:04:05Z","action":"CREATE","pv_name":"pv-a","path":"/e/a","success":true}`
	lineB = `{"timestamp":"2026-01-02T04:00:00Z","action":"DELETE","pv_name":"pv-b","path":"/e/b","success":true}`
)

func TestQueryLogBadLines(t *testing.T) {
	// long is a valid entry larger than bufio's buffers.
	long := `{"action":"UPDATE","pv_name":"pv-long","error":"` + strings.Repeat("e", 1<<20) + `"}`
	for name, tc := range map[string]struct {
		content string
		want    []string
		skipped int
	}{
		"truncated":          {lineA + "\n" + `{"timestamp":"2026-01-02T03:` + "\n" + lineB + "\n", []string{"pv-a", "pv-b"}, 1},
		"not json":           {lineA + "\nhello world\n" + lineB + "\n", []string{"pv-a", "pv-b"}, 1},
		"wrong type":         {lineA + "\n\"text\"\n" + lineB + "\n", []string{"pv-a", "pv-b"}, 1},
		"two on one line":    {lineA + lineB + "\n" + lineB + "\n", []string{"pv-b"}, 1},
		"long junk":          {lineA + "\n" + strings.Repeat("x", 1<<20) + "\n" + lineB + "\n", []string{"pv-a", "pv-b"}, 1},
		"long entry":         {lineA + "\n" + long + "\n", []string{"pv-a", "pv-long"}, 0},
		"blank lines":        {"\n" + lineA + "\r\n  \n" + lineB + "\n\n", []string{"pv-a", "pv-b"}, 0},
		"no final newline":   {lineA + "\n" + lineB, []string{"pv-a", "pv-b"}, 0},
		"half written entry": {lineA + "\n" + lineB + "\n" + `{"timestamp":"2026-`, []string{"pv-a", "pv-b"}, 1},
		"all bad":            {"a\nb\nc\n", nil, 3},
		"empty file":         {"", nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.log")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			entries, skipped, err := QueryLog(path, Filter{})
			var got []string
			for _, e := range entries {
				got = append(got, e.PVName)
			}
			if err != nil || skipped != tc.skipped || !slices.Equal(got, tc.want) {
				t.Errorf("got %q, skipped %d, err %v; want %q, %d", got, skipped, err, tc.want, tc.skipped)
			}
		})
	}
}

// A reader sees at most one unfinished line while the agent appends.
func TestQueryLogWhileAppending(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	f, err := os.Create(path) // #nosec G304 -- test temp dir
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	const n = 500
	done := make(chan error, 1)
	go func() {
		for range n {
			// Two writes, so a reader can land between them.
			for _, part := range []string{lineA[:20], lineA[20:] + "\n"} {
				if _, err := f.WriteString(part); err != nil {
					done <- err
					return
				}
			}
		}
		done <- nil
	}()
	seen := 0
	for finished := false; !finished; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			finished = true
		default:
		}
		entries, skipped, err := QueryLog(path, Filter{})
		// EOF can fall inside a line only once per read.
		if err != nil || skipped > 1 || len(entries) < seen || len(entries) > n {
			t.Fatalf("entries %d after %d, skipped %d, err %v", len(entries), seen, skipped, err)
		}
		seen = len(entries)
	}
	if seen != n {
		t.Errorf("entries = %d, want %d", seen, n)
	}
}

// A directory opens but cannot be read.
func TestQueryLogReadError(t *testing.T) {
	if _, _, err := QueryLog(t.TempDir(), Filter{}); err == nil {
		t.Fatal("no error")
	}
}

// Only a JSON object is an entry: other JSON values would decode, as null does,
// to an entry of zero values, or not at all.
func TestQueryLogNotAnObject(t *testing.T) {
	for _, line := range []string{"null", "[]", `[{"pv_name":"x"}]`, "42", "-1.5", `"text"`, "true", "false"} {
		path := filepath.Join(t.TempDir(), "audit.log")
		if err := os.WriteFile(path, []byte(lineA+"\n "+line+" \n"+lineB+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		entries, skipped, err := QueryLog(path, Filter{})
		if err != nil || skipped != 1 || len(entries) != 2 {
			t.Errorf("%s: %d entries, skipped %d, err %v", line, len(entries), skipped, err)
		}
	}
}

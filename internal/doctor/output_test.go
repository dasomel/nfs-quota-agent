package doctor

import (
	"bytes"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

func contains(s, sub string) bool  { return strings.Contains(s, sub) }
func expand(s, base string) string { return strings.ReplaceAll(s, "$B", base) }

func TestJSONIsValidForAnyBytes(t *testing.T) {
	f := newFixture(t, "xfs")
	f.write("etc/projects", "7:/x\xff\x1b[31m\u009b\n")
	var out bytes.Buffer
	if err := WriteJSON(&out, f.run()); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Timestamp string           `json:"timestamp"`
		Host      map[string]any   `json:"host"`
		Checks    []map[string]any `json:"checks"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err, out.String())
	}
	if doc.Timestamp != "2026-12-25T00:00:00Z" || doc.Host["mount"] == nil || len(doc.Checks) != 11 {
		t.Error(out.String())
	}
	for _, c := range doc.Checks {
		for _, key := range []string{"id", "status", "finding", "fix", "doc"} {
			if _, ok := c[key]; !ok {
				t.Error("missing", key, c)
			}
		}
	}
	if strings.ContainsAny(out.String(), "\x1b\u009b") {
		t.Error("raw control bytes")
	}
}

func TestTableIsSanitisedWithFixesBelow(t *testing.T) {
	f := newFixture(t, "xfs")
	f.runner.state = ""
	f.write("etc/projects", "7:/x\x1b[31m\n")
	var out bytes.Buffer
	if err := WriteTable(&out, f.run()); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if strings.Contains(s, "\x1b") {
		t.Error("escape sequence", s)
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "fail    enforcement") {
			if !strings.HasPrefix(lines[i+1], "        fix: ") || !strings.HasPrefix(lines[i+2], "        see: docs/troubleshooting.md#limitsnotenforced") {
				t.Error(s)
			}
			return
		}
	}
	t.Error("no enforcement line", s)
}

// Every doc pointer must be a heading of the guide.
func TestDocPointersExist(t *testing.T) {
	guide, err := os.ReadFile("../../docs/troubleshooting.md")
	if err != nil {
		t.Fatal(err)
	}
	anchors := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^#{2,4} (.+)$`).FindAllStringSubmatch(string(guide), -1) {
		anchors["docs/troubleshooting.md#"+strings.ReplaceAll(strings.ToLower(m[1]), " ", "-")] = true
	}
	for _, d := range []string{docNotEnforced, docEnforcementFailed, docPastLimit, docNoStatus} {
		if !anchors[d] {
			t.Error("no such heading", d)
		}
	}
}

func TestTableShowsTheFixOfAWarning(t *testing.T) {
	f := newFixture(t, "xfs")
	f.write("etc/exports", "/data *(no_root_squash)\n")
	var out bytes.Buffer
	if err := WriteTable(&out, f.run()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "fix: Export with root_squash") {
		t.Error(out.String())
	}
}

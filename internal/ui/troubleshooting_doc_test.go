/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ui

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// eventReasons returns the values of the events.Reason constants.
func eventReasons(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "../events/events.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		if id, ok := spec.Type.(*ast.Ident); !ok || id.Name != "Reason" {
			return true
		}
		for _, v := range spec.Values {
			if lit, ok := v.(*ast.BasicLit); ok {
				s, _ := strconv.Unquote(lit.Value)
				out = append(out, s)
			}
		}
		return true
	})
	return out
}

// headed splits markdown into the sections opened by lines starting with
// prefix, ignoring fenced code, and returns their titles in order.
func headed(text, prefix string) (titles []string, bodies map[string]string) {
	bodies = map[string]string{}
	title, fenced := "", false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "```") {
			fenced = !fenced
		}
		if !fenced && strings.HasPrefix(line, prefix) {
			title = strings.TrimPrefix(line, prefix)
			titles = append(titles, title)
			continue
		}
		bodies[title] += line + "\n"
	}
	return titles, bodies
}

var shellComment = regexp.MustCompile(`(?:^|\s+)#(?:\s.*)?$`)

// codeBlocks returns the fenced blocks of markdown, comments stripped.
func codeBlocks(text string) []string {
	var blocks []string
	var block strings.Builder
	fenced := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "```") {
			if fenced {
				blocks = append(blocks, block.String())
				block.Reset()
			}
			fenced = !fenced
			continue
		}
		if !fenced {
			continue
		}
		if code := shellComment.ReplaceAllString(line, ""); code != "" {
			block.WriteString(code + "\n")
		}
	}
	return blocks
}

// Every status reason, alert and event needs its entry in both guides (#304).
// The reasons are the dashboard catalogue's, which
// TestReasonCatalogueCoversAgentClassifier holds to the agent's classifier.
func TestTroubleshootingGuideIsComplete(t *testing.T) {
	rules, err := os.ReadFile("../../charts/nfs-quota-agent/templates/prometheusrule.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var alerts []string
	for _, m := range regexp.MustCompile(`(?m)^\s*- alert: (\w+)`).FindAllStringSubmatch(string(rules), -1) {
		alerts = append(alerts, m[1])
	}
	reasons := slices.Collect(maps.Keys(reasonCatalogue))
	events := eventReasons(t)
	if len(reasons) == 0 || len(alerts) == 0 || len(events) == 0 {
		t.Fatalf("nothing to check: %d reasons, %d alerts, %d events", len(reasons), len(alerts), len(events))
	}

	var english []string
	for _, guide := range []struct {
		file, reasons, alerts, events string
		parts                         []string
	}{
		{"troubleshooting.md", "Status reasons", "Alerts", "Events",
			[]string{"Meaning", "Likely causes", "Confirm", "Fix", "Retry and clearing"}},
		{"troubleshooting_ko.md", "상태 원인", "알림", "이벤트",
			[]string{"의미", "가능한 원인", "확인 방법", "해결 방법", "재시도와 해제"}},
	} {
		doc, err := os.ReadFile("../../docs/" + guide.file)
		if err != nil {
			t.Fatal(err)
		}
		// A command changed in one guide must change in the other.
		if blocks := codeBlocks(string(doc)); english == nil {
			english = blocks
		} else if len(blocks) != len(english) {
			t.Errorf("%s has %d code blocks, the English guide %d", guide.file, len(blocks), len(english))
		} else {
			for i := range blocks {
				if blocks[i] != english[i] {
					t.Errorf("%s: code block %d differs from the English guide:\n%s\nEnglish:\n%s", guide.file, i+1, blocks[i], english[i])
				}
			}
		}
		_, chapters := headed(string(doc), "## ")
		for chapter, want := range map[string][]string{guide.reasons: reasons, guide.alerts: alerts, guide.events: events} {
			titles, sections := headed(chapters[chapter], "### ")
			for _, name := range want {
				if !slices.Contains(titles, name) {
					t.Errorf("%s: %q has no section %q", guide.file, chapter, name)
				} else if strings.TrimSpace(sections[name]) == "" {
					t.Errorf("%s: section %q is empty", guide.file, name)
				}
			}
			for i, name := range titles {
				if !slices.Contains(want, name) || slices.Contains(titles[:i], name) {
					t.Errorf("%s: %q has an unknown or repeated section %q", guide.file, chapter, name)
				}
			}
		}

		_, sections := headed(chapters[guide.reasons], "### ")
		for reason, entry := range reasonCatalogue {
			section, ok := sections[reason]
			if !ok {
				continue // reported above
			}
			parts, bodies := headed(section, "#### ")
			if !slices.Equal(parts, guide.parts) {
				t.Errorf("%s: %s has parts %q, want %q", guide.file, reason, parts, guide.parts)
				continue
			}
			for _, part := range parts {
				if strings.TrimSpace(bodies[part]) == "" {
					t.Errorf("%s: %s: %q is empty", guide.file, reason, part)
				}
			}
			// parts[2] is how to confirm.
			if len(codeBlocks(bodies[parts[2]])) == 0 {
				t.Errorf("%s: %s: %q has no command block", guide.file, reason, parts[2])
			}
			if want := "`limitInForce`: `" + entry.LimitInForce + "`"; !strings.Contains(bodies[parts[0]], want) {
				t.Errorf("%s: %s must state %s", guide.file, reason, want)
			}
		}
	}
}

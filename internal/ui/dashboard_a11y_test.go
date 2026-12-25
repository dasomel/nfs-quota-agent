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
	"regexp"
	"strings"
	"testing"
)

// These are text checks of the embedded page: they prove the markup and CSS
// rules are there, not how a browser or a screen reader treats them.

var (
	scriptBlock = regexp.MustCompile(`(?s)<script>.*?</script>`)
	styleBlock  = regexp.MustCompile(`(?s)<style>.*?</style>`)
	htmlComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	hiddenNode  = regexp.MustCompile(`(?s)<(\w+)[^>]*aria-hidden="true"[^>]*>[^<]*</\w+>`)
	anyTag      = regexp.MustCompile(`<[^>]*>`)
	pictograph  = regexp.MustCompile(`[\x{1F000}-\x{1FAFF}\x{2190}-\x{21FF}\x{2300}-\x{23FF}\x{2600}-\x{27BF}]`)
)

func pageMarkup() string {
	return htmlComment.ReplaceAllString(styleBlock.ReplaceAllString(scriptBlock.ReplaceAllString(dashboardHTML, ""), ""), "")
}

func attr(tag, name string) string {
	m := regexp.MustCompile(`\s` + name + `="([^"]*)"`).FindStringSubmatch(tag)
	if m == nil {
		return ""
	}
	return m[1]
}

func TestEveryControlHasANameThatIsTranslated(t *testing.T) {
	markup := pageMarkup()
	// Their text is written by the script, in the current language.
	scripted := map[string]bool{"cleanupConfirmBtn": true, "attentionMore": true}
	// Option-like text that reads the same in both languages.
	neutral := regexp.MustCompile(`^(\?|\d+)$`)
	for _, at := range regexp.MustCompile(`<(input|select|textarea|button)\b[^>]*>`).FindAllStringSubmatchIndex(markup, -1) {
		tag, kind := markup[at[0]:at[1]], markup[at[2]:at[3]]
		id := attr(tag, "id")
		if scripted[id] {
			continue
		}
		if attr(tag, "aria-label") != "" {
			if attr(tag, "data-i18n-aria") == "" {
				t.Errorf("aria-label is not translated: %s", tag)
			}
			continue
		}
		if attr(tag, "aria-labelledby") != "" || (id != "" && strings.Contains(markup, `<label for="`+id+`"`)) ||
			(id != "" && regexp.MustCompile(`<label\b[^>]*\sfor="`+id+`"`).MatchString(markup)) {
			continue
		}
		before := markup[:at[0]]
		if strings.LastIndex(before, "<label") > strings.LastIndex(before, "</label>") {
			continue
		}
		if kind == "button" {
			inner, _, _ := strings.Cut(markup[at[1]:], "</button>")
			visible := hiddenNode.ReplaceAllString(inner, "")
			text := strings.TrimSpace(anyTag.ReplaceAllString(visible, ""))
			if text != "" && (neutral.MatchString(text) || strings.Contains(tag+visible, "data-i18n=")) {
				continue
			}
		}
		t.Errorf("no translated accessible name: %s", tag)
	}
}

func TestPictographsAreHiddenFromAssistiveTechnology(t *testing.T) {
	// A button with an aria-label is named by it, whatever it shows.
	markup := regexp.MustCompile(`(?s)(<button\b[^>]*aria-label="[^"]*"[^>]*>).*?</button>`).ReplaceAllString(pageMarkup(), "$1</button>")
	// The language and theme buttons are named by the script.
	markup = regexp.MustCompile(`(?s)(<button\b[^>]*id="(?:langToggleBtn|themeToggleBtn|autoRefreshToggleBtn|refreshBtn)"[^>]*>).*?</button>`).ReplaceAllString(markup, "$1</button>")
	// Arrow key names in the shortcut list are meant to be read.
	markup = regexp.MustCompile(`<kbd>[^<]*</kbd>`).ReplaceAllString(hiddenNode.ReplaceAllString(markup, ""), "")
	for _, line := range strings.Split(markup, "\n") {
		if pictograph.MatchString(line) {
			t.Errorf("pictograph read aloud: %s", strings.TrimSpace(line))
		}
	}
}

func TestPageStructure(t *testing.T) {
	markup := pageMarkup()
	for name, want := range map[string]string{
		"skip link":   `<a class="skip-link" href="#main"[^>]*data-i18n="skipLink"`,
		"header":      `<header>`,
		"nav":         `<nav\b[^>]*aria-label=`,
		"main":        `<main id="main" tabindex="-1">`,
		"tablist":     `<div class="tabs" role="tablist"`,
		"audit table": `<div class="table-container" role="region" tabindex="0" aria-labelledby="auditTitle">`,
		"file notice": `<div id="fileAnnounce" class="sr-only" role="status"></div>`,
		"auth dialog": `role="dialog" aria-modal="true" aria-labelledby="authTokenLabel"`,
		"confirm":     `role="alertdialog" aria-labelledby="cleanupConfirmMessage"`,
		"chips group": `<div class="chips" role="group" aria-label=`,
	} {
		if !regexp.MustCompile(want).MatchString(markup) {
			t.Errorf("%s: missing %s", name, want)
		}
	}
	for _, tab := range []string{"quotas", "orphans", "trends", "policies", "quotapolicies", "audit"} {
		button := regexp.MustCompile(`<button\b[^>]*id="tab-btn-` + tab + `"[^>]*>`).FindString(markup)
		if attr(button, "role") != "tab" || attr(button, "aria-controls") != "tab-"+tab || attr(button, "aria-selected") == "" {
			t.Errorf("tab %s: %s", tab, button)
		}
		panel := regexp.MustCompile(`<div id="tab-` + tab + `"[^>]*>`).FindString(markup)
		if attr(panel, "role") != "tabpanel" || attr(panel, "aria-labelledby") != "tab-btn-"+tab || attr(panel, "tabindex") != "0" {
			t.Errorf("panel %s: %s", tab, panel)
		}
	}
	if n := strings.Count(markup, "<h1"); n != 1 {
		t.Errorf("%d h1 elements", n)
	}
	level := 0
	headings := regexp.MustCompile(`<h([1-6])\b`).FindAllStringSubmatch(markup, -1)
	for _, h := range headings {
		next := int(h[1][0] - '0')
		if next > level+1 {
			t.Errorf("heading level jumps from %d to %d", level, next)
		}
		level = next
	}
	if len(headings) < 10 {
		t.Errorf("sections have no headings: %d", len(headings))
	}
	for _, th := range regexp.MustCompile(`<th\b[^>]*>`).FindAllString(markup, -1) {
		if attr(th, "scope") != "col" {
			t.Errorf("th without scope: %s", th)
		}
	}
}

func TestStylesForFocusMotionTargetsAndNarrowScreens(t *testing.T) {
	css := styleBlock.FindString(dashboardHTML)
	if regexp.MustCompile(`outline(-style|-width)?:\s*(none|0)\b`).MatchString(dashboardHTML) {
		t.Error("an outline is removed")
	}
	for name, want := range map[string]string{
		"focus ring":       `:focus-visible\s*\{[^}]*outline: 2px solid var\(--color-focus-ring\)`,
		"unclipped ring":   `\.expandable-row:focus-visible[^{]*\{[^}]*outline-offset: -2px`,
		"reduced motion":   `@media \(prefers-reduced-motion: reduce\)\s*\{\s*\*[^{]*\{[^}]*transition: none !important;[^}]*animation: none !important`,
		"target size":      `button, select, summary, input[^{]*\{\s*min-width: 24px;\s*min-height: 24px`,
		"checkbox size":    `input\[type="checkbox"\]\s*\{\s*width: 24px;\s*height: 24px`,
		"screen reader":    `\.sr-only\s*\{[^}]*position: absolute;[^}]*clip`,
		"skip link":        `\.skip-link:focus`,
		"bar names shrink": `\.dir-bar-name\s*\{[^}]*width: min\(180px, 35%\)`,
		"help fits":        `\.shortcut-help\s*\{[^}]*max-width: calc\(100vw - `,
		"auth input fits":  `\.auth-panel input\s*\{[^}]*max-width: 100%`,
	} {
		if !regexp.MustCompile(want).MatchString(css) {
			t.Errorf("%s: missing %s", name, want)
		}
	}
}

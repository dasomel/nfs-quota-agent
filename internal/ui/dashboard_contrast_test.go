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
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type rgb struct{ r, g, b, a float64 }

func parseColor(t *testing.T, s string) rgb {
	t.Helper()
	s = strings.TrimSpace(s)
	if h, ok := strings.CutPrefix(s, "#"); ok {
		if len(h) == 3 {
			h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
		}
		n, err := strconv.ParseUint(h, 16, 32)
		if err == nil && len(h) == 6 {
			return rgb{float64(n >> 16), float64(n >> 8 & 255), float64(n & 255), 1}
		}
	}
	if m := regexp.MustCompile(`^rgba\((\d+), (\d+), (\d+), ([\d.]+)\)$`).FindStringSubmatch(s); m != nil {
		var v [4]float64
		for i := range v {
			v[i], _ = strconv.ParseFloat(m[i+1], 64)
		}
		return rgb{v[0], v[1], v[2], v[3]}
	}
	t.Fatalf("color %q", s)
	return rgb{}
}

// over paints c, with the given opacity, on an opaque background.
func over(c rgb, alpha float64, bg rgb) rgb {
	a := c.a * alpha
	return rgb{c.r*a + bg.r*(1-a), c.g*a + bg.g*(1-a), c.b*a + bg.b*(1-a), 1}
}

// contrast is the WCAG 2.1 contrast ratio of two opaque colors.
func contrast(a, b rgb) float64 {
	luminance := func(c rgb) float64 {
		lin := func(v float64) float64 {
			v /= 255
			if v <= 0.04045 {
				return v / 12.92
			}
			return math.Pow((v+0.055)/1.055, 2.4)
		}
		return 0.2126*lin(c.r) + 0.7152*lin(c.g) + 0.0722*lin(c.b)
	}
	x, y := luminance(a), luminance(b)
	return (math.Max(x, y) + 0.05) / (math.Min(x, y) + 0.05)
}

func themeColors(t *testing.T) map[string]map[string]string {
	t.Helper()
	vars := func(selector string, into map[string]string) map[string]string {
		block := regexp.MustCompile(`(?s)\n\s*` + selector + `\s*\{(.*?)\n\s*\}`).FindStringSubmatch(dashboardHTML)
		if block == nil {
			t.Fatalf("no %s block", selector)
		}
		for _, m := range regexp.MustCompile(`(--color-[\w-]+):\s*([^;]+);`).FindAllStringSubmatch(block[1], -1) {
			into[m[1]] = m[2]
		}
		return into
	}
	light := vars(`:root`, map[string]string{})
	dark := map[string]string{}
	for k, v := range light {
		dark[k] = v
	}
	return map[string]map[string]string{"light": light, "dark": vars(`body\.dark`, dark)}
}

// TestContrast checks WCAG 2.1 AA for the color pairs the page draws: 4.5:1 for
// text, 3:1 for control boundaries, focus rings and chart marks. A background is
// a variable, or "tint:pct:under" for a color mixed into another.
func TestContrast(t *testing.T) {
	type pair struct {
		fg, bg string
		min    float64
	}
	pairs := []pair{}
	add := func(min float64, fg string, bgs ...string) {
		for _, bg := range bgs {
			pairs = append(pairs, pair{fg, bg, min})
		}
	}
	// Body text, on the page, on cards and under a hovered row.
	for _, ink := range []string{"ink-primary", "ink-secondary", "ink-muted", "accent"} {
		add(4.5, ink, "surface", "card", "row-hover:100:card", "row-hover:100:surface")
	}
	// Status text: plain, under hover, on its badge tint, in the result panel
	// and in the notices.
	for _, status := range []string{"status-good", "status-warning", "status-serious", "status-critical", "status-info"} {
		add(4.5, status, "surface", "card", "row-hover:100:card", status+":12:card")
	}
	add(4.5, "accent", "accent:12:card")
	add(4.5, "ink-secondary", "ink-secondary:12:card")        // the progress result panel
	add(4.5, "status-critical", "status-critical:10:surface") // the action error banner
	add(4.5, "ink-muted", "ink-muted:12:card")
	add(4.5, "ink-primary", "status-warning:10:card") // confirm panel
	add(4.5, "on-solid", "btn-accent-bg", "btn-danger-bg", "btn-neutral-bg")
	add(4.5, "on-warn", "btn-warn-bg")
	add(4.5, "disabled-text", "disabled-bg")
	add(3, "border-strong", "surface", "card")
	add(3, "focus-ring", "surface", "card", "row-hover:100:card")
	add(3, "accent", "surface") // selected tab and pressed chip
	add(3, "track", "card")
	// A usage bar's fill against its track.
	for _, fill := range []string{"status-good", "status-warning", "status-serious", "status-critical", "ink-muted", "series-1"} {
		add(3, fill, "bar-track")
	}
	add(3, "status-critical", "surface") // notice border
	for _, n := range []string{"1", "2", "3", "4", "5"} {
		add(3, "series-"+n, "card")
	}

	for theme, vars := range themeColors(t) {
		color := func(name string) rgb {
			v, ok := vars["--color-"+name]
			if name == "card" {
				v, ok = vars["--color-surface-card"], true
			}
			if !ok {
				t.Errorf("%s: no --color-%s", theme, name)
				return rgb{}
			}
			return parseColor(t, v)
		}
		for _, p := range pairs {
			var bg rgb
			if parts := strings.Split(p.bg, ":"); len(parts) == 3 {
				pct, _ := strconv.ParseFloat(parts[1], 64)
				bg = over(color(parts[0]), pct/100, color(parts[2]))
			} else {
				bg = color(p.bg)
			}
			if got := contrast(color(p.fg), bg); got < p.min {
				t.Errorf("%s: %s on %s is %.2f:1, want %.1f:1", theme, p.fg, p.bg, got, p.min)
			}
		}
	}
}

// A color written outside the two theme blocks escapes TestContrast.
func TestColorsComeFromTheTheme(t *testing.T) {
	page := regexp.MustCompile(`(?s)\n\s*(:root|body\.dark)\s*\{.*?\n\s*\}`).ReplaceAllString(dashboardHTML, "")
	page = regexp.MustCompile(`box-shadow:[^;]*;|boxShadow = '[^']*';`).ReplaceAllString(page, "")
	for _, line := range strings.Split(page, "\n") {
		if regexp.MustCompile(`#([0-9a-fA-F]{6}|[0-9a-fA-F]{3})\b|rgba?\(|color:\s*(white|black)\b`).MatchString(line) {
			t.Errorf("literal color: %.160s", strings.TrimSpace(line))
		}
	}
	// The placeholder is drawn in a checked color, and no text is faded.
	if !regexp.MustCompile(`::placeholder\s*\{[^}]*color: var\(--color-ink-muted\);[^}]*opacity: 1`).MatchString(dashboardHTML) {
		t.Error("placeholder color is left to the browser")
	}
	if regexp.MustCompile(`style\.opacity|:disabled[^{]*\{[^}]*opacity`).MatchString(dashboardHTML) {
		t.Error("text is faded with opacity")
	}
}

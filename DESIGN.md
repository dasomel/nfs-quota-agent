# DESIGN.md — nfs-quota-agent dashboard

Design tokens and rationale for the web UI, following the
[DESIGN.md format](https://github.com/google-labs-code/design.md): YAML tokens
carry exact values, prose carries intent. The dashboard (internal/ui/dashboard.html)
must reference these tokens as CSS custom properties — no ad-hoc hex in components.

## Colors

Deep ink for headlines, slate for metadata, one accent for interaction.
Chart colors are a separate, validated palette (see Charts) — UI chrome never
borrows chart series hues, and status colors are never reused as accents.

```yaml
colors:
  light:
    surface:      "#fcfcfb"   # page & chart surface
    surfaceCard:  "#ffffff"
    border:       "#e7e6e1"   # decorative card/panel outlines & in-container dividers
    borderStrong: "#949079"   # interactive controls, tooltips & chart/progress track borders (3:1 vs surfaceCard)
    track:        "#999580"   # donut free-arc fill (3:1 vs surfaceCard)
    barTrack:     "#e7e6e1"   # usage/namespace/directory bar track fill (3:1 under every fill)
    inkPrimary:   "#0b0b0b"   # headlines, values
    inkSecondary: "#52514e"   # metadata, labels
    inkMuted:     "#6c6b67"   # 4.5:1 on its own 12% tint, not just on surfaceCard
    accent:       "#256bc0"   # links, active tab, focus ring, primary button
    accentSoft:   "#cde2fb"
  dark:
    surface:      "#1a1a19"
    surfaceCard:  "#232322"
    border:       "#383835"   # decorative card/panel outlines & in-container dividers
    borderStrong: "#6d6d67"   # interactive controls, tooltips & chart/progress track borders (3:1 vs surfaceCard)
    track:        "#6d6d67"   # donut free-arc fill (3:1 vs surfaceCard)
    barTrack:     "#383835"   # usage/namespace/directory bar track fill (3:1 under every fill)
    inkPrimary:   "#ffffff"
    inkSecondary: "#c3c2b7"
    inkMuted:     "#999892"   # 4.5:1 on its own 12% tint, not just on surfaceCard
    accent:       "#589ae9"
    accentSoft:   "#104281"
  status:          # meaning fixed per role, value tuned per theme; always paired with icon or label
    light: { good: "#097c09", warning: "#8f6203", serious: "#b34213", critical: "#c63030", info: "#256bc0" }
    dark:  { good: "#0dae0d", warning: "#fab219", serious: "#ec835a", critical: "#df7a7a", info: "#589ae9" }
  buttons:         # shared across themes
    accentBg: "#256bc0"
    dangerBg: "#c63030"
    warnBg:   "#d9a441"   # toned amber (9.3:1 with #000000)
    neutralBg:"#64748b"
    onSolid:  "#ffffff"
    onWarn:   "#000000"
  disabled:
    light: { bg: "#e7e6e1", text: "#52514e" }
    dark:  { bg: "#383835", text: "#c3c2b7" }
```

## Typography

System stack (self-contained file, no webfonts). Space-Grotesk-like feel comes
from weight/letter-spacing, not from loading fonts.

```yaml
typography:
  body:     { fontFamily: "-apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif", fontSize: "0.875rem (14px)", fontWeight: 400, lineHeight: 1.5 }
  label:    { fontSize: "0.6875rem (11px)", fontWeight: 600, letterSpacing: 0.06em, transform: uppercase, color: inkSecondary }
  small:    { fontSize: "0.75rem (12px)" }
  heroValue:{ fontSize: "1.75rem (28px)", fontWeight: 700, letterSpacing: -0.02em, fontVariantNumeric: tabular-nums, color: inkPrimary }
  cardTitle:{ fontSize: "0.875rem (14px)", fontWeight: 650 }
  mono:     { fontFamily: "ui-monospace, SFMono-Regular, Menlo, monospace", fontSize: 12.5px }  # paths, bytes
```

## Spacing & rounding

```yaml
spacing: { xs: 4px, sm: 8px, md: 16px, lg: 24px, xl: 32px }
rounding: { sm: 6px, md: 10px, lg: 14px, pill: 999px }
```

## Components

```yaml
components:
  card:      { backgroundColor: surfaceCard, border: border, rounded: lg, padding: "md lg", shadow: "0 1px 2px rgb(0 0 0 / 4%)" }
  statTile:  { extends: card, valueTypography: heroValue, labelTypography: label }
  badge:     { rounded: pill, padding: "2px 10px", typography: label }   # status badges use status colors at 12% bg (color-mix, so it follows the theme) + full-color text/icon
  tab:       { activeIndicator: "2px accent underline", inactiveColor: inkSecondary }
  buttonPrimary: { backgroundColor: accent, textColor: "#ffffff", rounded: md }
  buttonGhost:   { border: borderStrong, textColor: inkSecondary, rounded: md }
  table:     { headerTypography: label, rowBorder: border, rowHover: accentSoft at 25% }
  formControl:   { border: borderStrong, rounded: md }   # search-input, filter-select
```

## Charts

Palette = the dataviz reference instance (validated: adjacent CVD ΔE ≥ 8,
normal-vision ΔE ≥ 15, both modes). Rules: one axis; thin marks; 2px surface
gaps between fills; text wears ink tokens, never series color; single series
gets no legend; status colors only for state, with icon/label.

```yaml
charts:
  categorical:            # fixed order, never cycled; ≤4 series then fold to "Other" (series-5)
    light: ["#2a78d6", "#008300", "#c2507d", "#a87200", "#8a8983"]
    dark:  ["#3987e5", "#008300", "#d55181", "#c98500", "#8a8983"]
  sequentialBlue:         # single-series magnitude (directory/namespace bars)
    light: ["#cde2fb", "#86b6ef", "#3987e5", "#1c5cab"]
    dark:  ["#104281", "#1c5cab", "#3987e5", "#86b6ef"]
  gauge:                  # disk usage donut: colored by state thresholds
    ok: good, warn80: warning, warn90: serious, crit95: critical
    track: track
```

## OpenForge alignment

This project participates in the
[OpenForge OSS Design System](https://github.com/dasomel/openforge/blob/main/docs/design-system.md),
which standardizes semantics (state, focus, accessibility, foundational tokens)
without erasing product identity (accent, density, navigation, data-viz) — see
[ADR-0007](https://github.com/dasomel/openforge/blob/main/docs/adr/0007-design-system-standardizes-semantics-not-identity.md).
Nothing in this section changes a color, spacing, or component value defined
above; it only declares this project's archetype and maps existing tokens to
OpenForge's semantic roles.

### Archetype

`Operations Dashboard` (design-system.md §6): metrics-first, self-contained UI;
capacity and remaining values shown together; chart palette separated from
status; dense resource tables. This matches what Colors, Charts, and Voice
above already prescribe — remaining is always paired with used, chart hues stay
out of the fixed status set, and tables run dense rather than airy.

### Semantic token mapping (§3)

```yaml
openforgeMapping:
  color/bg/canvas:      surface
  color/bg/surface:     surfaceCard
  color/bg/subtle:      accentSoft        # nearest existing wash — see deviations
  color/bg/inverse:     (unmapped)        # no inverse surface exists — see deviations
  color/text/primary:   inkPrimary
  color/text/secondary: inkSecondary
  color/text/muted:     inkMuted
  color/text/inverse:   (unmapped)        # only a hardcoded #fff button label — see deviations
  color/border/default: border            # in-container dividers (subtle)
  color/border/strong:  borderStrong      # structural boundaries & form controls (WCAG 1.4.11, ≥3:1) — see deviations
  color/action/primary: accent
  color/action/hover:   accent            # + accentSoft as hover backdrop — see deviations
  color/focus/ring:     accent            # dashboard.html `--color-focus-ring`, new; aliases accent
  color/status/success: status.good
  color/status/warning: status.warning
  color/status/serious: status.serious
  color/status/danger:  status.critical
  color/status/info:    accent            # dashboard.html `--color-status-info`, new; aliases accent
  (unmapped):           track             # data-viz surface (chart/progress track fills), not a border role — see deviations
```

### Intentional deviations (ADR-0007)

- **Accent stays project identity.** `accent` is this project's own blue, not a
  shared OpenForge hue — ADR-0007 reserves accent to the project by design.
- **`color/bg/subtle` has no clean analog.** This project has only two surface
  tiers (`surface`, `surfaceCard`), no third neutral "subtle" tier. Mapped to
  `accentSoft` as the closest existing wash, but that token is a hover/soft-accent
  color, not a neutral background — a real subtle-bg token would need to be
  introduced if this gap matters later.
- **`color/bg/inverse` / `color/text/inverse` left unmapped.** The only inverse
  value in the file is the hardcoded `#ffffff` label on `buttonPrimary`; there is
  no inverse surface anywhere in the UI. Left unmapped rather than invented.
- **`color/action/hover` is not one color.** Hover is conveyed by `accent`
  (border/text swap on ghost buttons and tabs) plus `--color-row-hover`, a
  translucent `accentSoft` wash — not a single distinct hover hue.
- **`color/status/info` and `color/focus/ring` are new tokens**, added to
  `dashboard.html` (`--color-status-info`, `--color-focus-ring`) to close this
  gap. Both alias `accent` rather than introduce a new hue, consistent with
  `accent`'s existing role above ("links, active tab, focus ring, primary
  button").
- **Density and data-viz stay exactly as documented** in Spacing & rounding and
  Charts above — ADR-0007 explicitly leaves density and chart-hue choices to
  the project.
- **`border` split into three roles.** The original single `border` token was
  doing structural-boundary, in-container-divider, and chart/progress-track
  duty at once — the last of those is a data-viz surface, not a border, and
  conflating it with a subtle divider color is why usage bars and the donut's
  free-arc were nearly invisible. `border` now covers decorative card/panel
  outlines and in-container dividers (header/tabs/table-header borders,
  `th`/`td` rules, trends-chart gridlines); `borderStrong` covers interactive
  controls, tooltips, and progress bar borders (ghost buttons, search/filter
  inputs, `.usage-bar`, `.ns-bar-bg`, `.dir-bar-track`); `track` covers the
  donut's free arc and `barTrack` covers usage/namespace/directory bar track
  fills. This keeps WCAG 1.4.11 3:1 contrast on every interactive control and
  data-viz mark without box-inside-box visual noise.

### Accessibility: measured, not assumed

Every color pair above was checked against WCAG 2.2 §1.4.3/§1.4.11 with a
throwaway contrast script, not eyeballed: normal text ≥ 4.5:1, large text
≥ 3:1, and UI-component/graphic boundaries ≥ 3:1, all against the surface
they actually sit on (status badge text is checked against its own 12%
`color-mix` tint over `surfaceCard`, since that tint — not the bare card — is
what the text renders over). Both light and dark were measured independently;
`warning` and `serious` needed no change in dark but did in light, which is
why the two themes now diverge on those two roles. Any future palette change
(new hue, new lightness, a new token added to an existing role) must be
re-measured against both themes before merging — a value that passes in one
theme is not evidence it passes in the other.

## Voice

Numbers are the heroes: big value, small label, human units (`363.9 GiB`), raw
bytes only in tooltips. Remaining capacity is always shown next to used — never
make the reader subtract.

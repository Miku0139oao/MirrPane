package main

import (
	"math"
	"testing"

	"github.com/egoist/mygo/ui"
)

// blend composites fg over bg, both straight-alpha ui.Colors, and returns
// the opaque result.
func blend(fg, bg ui.Color) ui.Color {
	a := float32(fg.A) / 255
	return ui.RGBA(
		uint8(float32(fg.R)*a+float32(bg.R)*(1-a)+0.5),
		uint8(float32(fg.G)*a+float32(bg.G)*(1-a)+0.5),
		uint8(float32(fg.B)*a+float32(bg.B)*(1-a)+0.5),
		1,
	)
}

// luminance is WCAG 2.x relative luminance.
func luminance(c ui.Color) float64 {
	lin := func(v uint8) float64 {
		s := float64(v) / 255
		if s <= 0.04045 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c.R) + 0.7152*lin(c.G) + 0.0722*lin(c.B)
}

// contrast is the WCAG contrast ratio between two opaque colors.
func contrast(a, b ui.Color) float64 {
	la, lb := luminance(a), luminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// TestPaletteTextContrast keeps every text pair the screens actually draw
// at WCAG AA for normal text (4.5:1), in both appearances. Each pair names
// the face it is drawn on; tinted faces (pills, danger buttons, warning
// banners, the Select's chosen row) are measured over the blended colour, as
// the screen shows them.
func TestPaletteTextContrast(t *testing.T) {
	type pair struct {
		name string
		fg   ui.Color
		bg   ui.Color
	}
	pairs := func(p palette) []pair {
		surface := p.surfaceSolid
		// pillFace is pill()/statusPill(): the text colour at pillTintA over
		// whatever the pill sits on.
		pillFace := func(c ui.Color, under ui.Color) ui.Color {
			return blend(c.Alpha(pillTintA), under)
		}
		// segFace is segmentedControl()'s chosen segment: the accent tint at
		// 0.14 over the surface track, deepening to 0.18 on hover.
		segFace := func(alpha float32) ui.Color {
			return blend(p.accent.Alpha(alpha), surface)
		}
		// dangerOn is softButton(danger)'s face: the danger tint at its rest,
		// hover or press alpha over whatever the button sits on.
		dangerOn := func(alpha float32, under ui.Color) ui.Color {
			return blend(p.danger.Alpha(alpha), under)
		}
		return []pair{
			{"ink on surface", p.ink, surface},
			{"ink on ground", p.ink, p.ground},
			{"ink on well", p.ink, p.well},
			{"ink on hovered menu row", p.ink, p.surfaceHi},
			{"secondary on surface", p.secondary, surface},
			{"secondary on ground", p.secondary, p.ground},
			{"muted on surface", p.muted, surface},
			{"muted on ground", p.muted, p.ground},
			{"muted on well", p.muted, p.well},
			{"faint on surface", p.faint, surface},
			{"faint on menu", p.faint, p.menuBg},
			{"faint on ground", p.faint, p.ground},
			{"faint on well", p.faint, p.well},
			{"faint on card", p.faint, p.cardBg},
			{"faint on hovered menu row", p.faint, p.surfaceHi},
			{"ink inverse on ink", p.inkInverse, p.ink},
			{"toast action on ink", p.toastAction, p.ink},
			{"toast action on hovered ink", p.toastAction, blend(p.inkInverse.Alpha(0.10), p.ink)},
			// The Select draws its chosen row with theme.AccentText on
			// theme.Accent, which this app maps to accentInk on accentFill.
			{"accent ink on accent fill", p.accentInk, p.accentFill},
			{"accent text on surface", p.accentText, surface},
			{"accent text on ground", p.accentText, p.ground},
			{"accent text pill on surface", p.accentText, pillFace(p.accentText, surface)},
			{"accent text pill on overlay", p.accentText, pillFace(p.accentText, p.overlayBg)},
			{"accent text pill on well", p.accentText, pillFace(p.accentText, p.well)},
			{"accent text on chosen segment", p.accentText, segFace(0.14)},
			{"accent text on hovered chosen segment", p.accentText, segFace(0.18)},
			{"accent text on pressed chosen segment", p.accentText, segFace(0.22)},
			{"danger on surface", p.danger, surface},
			{"danger on ground", p.danger, p.ground},
			{"danger on danger button", p.danger, dangerOn(0.06, surface)},
			{"danger on danger hover over surface", p.danger, dangerOn(0.09, surface)},
			{"danger on danger press over surface", p.danger, dangerOn(0.10, surface)},
			{"danger on danger rest over panel", p.danger, dangerOn(0.06, p.panel)},
			{"danger on danger hover over panel", p.danger, dangerOn(0.09, p.panel)},
			{"danger on danger press over panel", p.danger, dangerOn(0.10, p.panel)},
			{"danger on danger rest over well", p.danger, dangerOn(0.06, p.well)},
			{"danger on danger hover over well", p.danger, dangerOn(0.09, p.well)},
			{"danger on danger press over well", p.danger, dangerOn(0.10, p.well)},
			{"danger pill on well", p.danger, pillFace(p.danger, p.well)},
			{"warn on surface", p.warn, surface},
			{"warn on warn banner", p.warn, blend(p.warn.Alpha(0.10), p.panel)},
			{"warn on converting pill rest", p.warn, blend(p.warn.Alpha(0.10), p.glass)},
			{"warn on converting pill hover", p.warn, blend(p.warn.Alpha(0.16), p.glass)},
			{"warn on converting pill press", p.warn, blend(p.warn.Alpha(0.18), p.glass)},
			{"accent ink on recording pill hover", p.accentInk, p.accentFill.Mix(ui.Hex("#000000"), 0.12)},
			{"accent ink on recording pill press", p.accentInk, p.accentFill.Mix(ui.Hex("#000000"), 0.20)},
			{"warn pill on ground", p.warn, pillFace(p.warn, p.ground)},
			{"warn pill on well", p.warn, pillFace(p.warn, p.well)},
			{"warn pill on overlay", p.warn, pillFace(p.warn, p.overlayBg)},
			{"ok on surface", p.ok, surface},
			{"ok pill on well", p.ok, pillFace(p.ok, p.well)},
		}
	}
	for _, appearance := range []struct {
		name string
		p    palette
	}{{"light", lightPalette}, {"dark", darkPalette}} {
		ps := pairs(appearance.p)
		if appearance.name == "light" {
			// The wide settings footer is the only face that lays a danger soft
			// button over the stage wash, and only in the light palette: the
			// dark footer is colWell, measured above.
			stageWellFace := blend(appearance.p.stageWell, appearance.p.panel)
			for _, a := range []struct {
				name  string
				alpha float32
			}{{"rest", 0.06}, {"hover", 0.09}, {"press", 0.10}} {
				ps = append(ps, pair{"danger on danger " + a.name + " over stage well", appearance.p.danger,
					blend(appearance.p.danger.Alpha(a.alpha), stageWellFace)})
			}
		}
		for _, pr := range ps {
			if r := contrast(pr.fg, pr.bg); r < 4.5 {
				t.Errorf("%s: %s is %.2f:1, under 4.5:1", appearance.name, pr.name, r)
			}
		}
	}
}

// TestThemeAccentInkMatchesPalette pins the theme's accent mapping to the
// palette tokens the contrast guard measures: the Select's highlighted row is
// drawn by mygo from theme.Accent/AccentText, not from our own Draw code.
func TestThemeAccentInkMatchesPalette(t *testing.T) {
	t.Cleanup(useLightPalette)
	for _, appearance := range []struct {
		name string
		dark bool
		p    palette
	}{{"light", false, lightPalette}, {"dark", true, darkPalette}} {
		usePalette(appearance.p)
		th := mirrpaneTheme(appearance.dark)
		if th.Accent != appearance.p.accentFill || th.AccentText != appearance.p.accentInk {
			t.Fatalf("%s: theme accent (%v on %v) diverges from palette accentFill/accentInk",
				appearance.name, th.AccentText, th.Accent)
		}
		if r := contrast(th.AccentText, th.Accent); r < 4.5 {
			t.Errorf("%s: theme AccentText on Accent is %.2f:1, under 4.5:1", appearance.name, r)
		}
	}
}

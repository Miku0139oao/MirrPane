package main

import (
	"time"

	"github.com/egoist/mygo/ui"
)

// MirrPane's palette: a neutral graphite system with one amber accent — the
// same amber as the app mark — for selection, focus and the single primary
// action. Surfaces are flat and opaque, borders are hairlines, and colour is
// reserved for meaning: amber for the active choice, green for ready, red for
// danger and recording, yellow for attention. Light and dark are the same
// system on paper and on charcoal.
//
// The tokens below are pointers into the active appearance: useLightPalette or
// useDarkPalette writes them from the two value tables, and every screen reads
// them while it builds, so a switch shows from the next frame.
var (
	colGround, colStage, colWell              ui.Color
	colSurface, colSurfaceSolid, colPanel     ui.Color
	colSurfaceHi, colSurfacePr                ui.Color
	colBorder, colModalBorder, colHairline    ui.Color
	colRule                                   ui.Color
	colInk, colSecondary, colMuted, colFaint  ui.Color
	colAccent, colAccentHov, colAccentPrs     ui.Color
	colAccentText                             ui.Color
	colAccentFill                             ui.Color
	colAccentInk                              ui.Color
	colOK, colDanger, colWarn                 ui.Color
	colGlass, colHudBg, colOverlayBg          ui.Color
	colCardBg, colMenuBg                      ui.Color
	colHoverA                                 float32
	colInkHover, colInkPressed, colInkInverse ui.Color
	colToastAction, colToastBorder            ui.Color
	colShadowSoft, colShadow, colScrim        ui.Color
)

// palette is one appearance's token values.
type palette struct {
	ground, stage, well          ui.Color
	surface, surfaceSolid, panel ui.Color
	surfaceHi, surfacePr         ui.Color
	border, modalBorder          ui.Color
	hairline, rule               ui.Color
	ink, secondary, muted, faint ui.Color
	accent, accentHov, accentPrs ui.Color
	accentText                   ui.Color
	accentFill                   ui.Color
	accentInk                    ui.Color
	ok, danger, warn             ui.Color
	glass, hudBg, overlayBg      ui.Color
	stageWell, cardBg            ui.Color
	menuBg                       ui.Color
	hoverA                       float32
	inkHover, inkPressed         ui.Color
	inkInverse                   ui.Color
	toastAction, toastBorder     ui.Color
	shadowSoft, shadow, scrim    ui.Color
}

var lightPalette = palette{
	ground: ui.Hex("#F3F4F6"), stage: ui.Hex("#F3F4F6"),
	well:    ui.Hex("#ECEDF1"),
	surface: ui.Hex("#FFFFFF"), surfaceSolid: ui.Hex("#FFFFFF"), panel: ui.Hex("#F3F4F6"),
	surfaceHi: ui.Hex("#F1F2F5"), surfacePr: ui.Hex("#E5E7EB"),
	border: ui.RGBA(17, 24, 39, 0.14), modalBorder: ui.RGBA(17, 24, 39, 0.16),
	hairline: ui.RGBA(17, 24, 39, 0.08), rule: ui.RGBA(17, 24, 39, 0.12),
	ink: ui.Hex("#111827"), secondary: ui.Hex("#374151"),
	muted: ui.Hex("#4B5563"), faint: ui.Hex("#5F6673"),
	accent: ui.Hex("#F2A007"), accentHov: ui.Hex("#FFAE1F"), accentPrs: ui.Hex("#D98E00"),
	accentText: ui.Hex("#8C4F00"),
	// The fill theme widgets put ink text on, as the Select's chosen row.
	accentFill: ui.Hex("#F2A007"),
	accentInk:  ui.Hex("#1A1206"),
	ok:         ui.Hex("#1B6E36"), danger: ui.Hex("#B3261E"), warn: ui.Hex("#8A5A00"),
	glass: ui.Hex("#FFFFFF"), hudBg: ui.Hex("#FFFFFF"), overlayBg: ui.Hex("#FFFFFF"),
	stageWell: ui.RGBA(17, 24, 39, 0.04),
	cardBg:    ui.Hex("#FFFFFF"),
	hoverA:    0.05,
	menuBg:    ui.Hex("#FFFFFF"),
	// The primary button: ink fill, paper text.
	inkHover: ui.Hex("#1F2937"), inkPressed: ui.Hex("#030712"), inkInverse: ui.Hex("#FFFFFF"),
	toastAction: ui.Hex("#F2A007"), toastBorder: ui.RGBA(255, 255, 255, 0.16),
	shadowSoft: ui.RGBA(15, 23, 42, 0.10), shadow: ui.RGBA(15, 23, 42, 0.26),
	scrim: ui.RGBA(15, 23, 42, 0.45),
}

var darkPalette = palette{
	ground: ui.Hex("#0F1013"), stage: ui.Hex("#0F1013"),
	well:    ui.Hex("#101114"),
	surface: ui.Hex("#18191D"), surfaceSolid: ui.Hex("#18191D"), panel: ui.Hex("#0F1013"),
	surfaceHi: ui.Hex("#23252B"), surfacePr: ui.Hex("#2D3037"),
	border: ui.RGBA(255, 255, 255, 0.10), modalBorder: ui.RGBA(255, 255, 255, 0.14),
	hairline: ui.RGBA(255, 255, 255, 0.07), rule: ui.RGBA(255, 255, 255, 0.12),
	ink: ui.Hex("#F3F4F6"), secondary: ui.Hex("#C7CBD2"),
	muted: ui.Hex("#9CA3AF"), faint: ui.Hex("#8A91A0"),
	accent: ui.Hex("#F2A007"), accentHov: ui.Hex("#FFB52E"), accentPrs: ui.Hex("#D98E00"),
	accentText: ui.Hex("#F5B041"),
	accentFill: ui.Hex("#F2A007"),
	accentInk:  ui.Hex("#1A1206"),
	ok:         ui.Hex("#4CC38A"), danger: ui.Hex("#F87171"), warn: ui.Hex("#F5B942"),
	glass: ui.Hex("#1A1C21"), hudBg: ui.Hex("#16171B"), overlayBg: ui.Hex("#1A1C21"),
	stageWell: ui.RGBA(255, 255, 255, 0.04),
	cardBg:    ui.Hex("#18191D"),
	hoverA:    0.06,
	menuBg:    ui.Hex("#1D1F24"),
	// The primary button turns the page over: paper fill, ink text.
	inkHover: ui.Hex("#FFFFFF"), inkPressed: ui.Hex("#D5D8DE"), inkInverse: ui.Hex("#111318"),
	toastAction: ui.Hex("#8A4E00"), toastBorder: ui.RGBA(17, 24, 39, 0.14),
	shadowSoft: ui.RGBA(0, 0, 0, 0.35), shadow: ui.RGBA(0, 0, 0, 0.55),
	scrim: ui.RGBA(0, 0, 0, 0.55),
}

// usePalette writes the tokens from p.
func usePalette(p palette) {
	colGround, colStage, colWell = p.ground, p.stage, p.well
	colSurface, colSurfaceSolid, colPanel = p.surface, p.surfaceSolid, p.panel
	colSurfaceHi, colSurfacePr = p.surfaceHi, p.surfacePr
	colBorder, colModalBorder = p.border, p.modalBorder
	colHairline, colRule = p.hairline, p.rule
	colInk, colSecondary, colMuted, colFaint = p.ink, p.secondary, p.muted, p.faint
	colAccent, colAccentHov, colAccentPrs = p.accent, p.accentHov, p.accentPrs
	colAccentText = p.accentText
	colAccentFill = p.accentFill
	colAccentInk = p.accentInk
	colOK, colDanger, colWarn = p.ok, p.danger, p.warn
	colGlass, colHudBg, colOverlayBg = p.glass, p.hudBg, p.overlayBg
	colCardBg = p.cardBg
	colMenuBg = p.menuBg
	colHoverA = p.hoverA
	colInkHover, colInkPressed, colInkInverse = p.inkHover, p.inkPressed, p.inkInverse
	colToastAction, colToastBorder = p.toastAction, p.toastBorder
	colShadowSoft, colShadow, colScrim = p.shadowSoft, p.shadow, p.scrim
}

func useLightPalette() { usePalette(lightPalette) }
func useDarkPalette()  { usePalette(darkPalette) }

func init() { useLightPalette() }

const (
	fontDisplay = "Segoe UI Variable Display, Microsoft JhengHei UI"
	fontText    = "Segoe UI Variable Text, Microsoft JhengHei UI"
	fontMono    = "Cascadia Mono, Consolas"
)

// Rounded, calm geometry: full pills for tags, 8 for buttons, fields, icon
// buttons and rail rows, 10 for menus and wells, 12 for cards and 14 for the
// dialog and the floating live bar.
const (
	radiusBadge   = 999
	radiusIcon    = 8
	radiusControl = 8
	radiusMenu    = 10
	radiusCard    = 12
	radiusModal   = 14
)

func mirrpaneTheme(dark bool) *ui.Theme {
	var t *ui.Theme
	if dark {
		t = ui.DarkTheme()
	} else {
		t = ui.LightTheme()
	}
	t.Background = colGround
	// Controls sit on the card face; wells are the recessed step below it.
	t.Surface = colSurfaceSolid
	t.SurfaceHover = colSurfaceHi
	t.SurfacePressed = colSurfacePr
	t.Border = colBorder
	t.Text = colInk
	t.TextMuted = colMuted
	t.Accent = colAccentFill
	t.AccentHover = colAccentHov
	t.AccentPressed = colAccentPrs
	t.AccentText = colAccentInk
	t.InactiveAccent = colAccentFill
	t.Danger = colDanger
	t.Warning = colWarn
	t.Success = colOK
	t.Selection = colAccent.Alpha(0.22)
	t.Focus = colAccent
	t.FocusRingWidth = 2
	t.FocusRingOffset = 1
	// Toasts and tooltips turn the page over: ink ground, the text that
	// reads on it.
	t.Inverse = colInk
	t.InverseText = colInkInverse
	t.Scrollbar = colInk.Alpha(0.28)
	t.ScrollbarStyle = ui.ScrollbarStyle{ThumbWidth: 5, Thumb: colInk.Alpha(0.28), Hover: colInk.Alpha(0.46)}
	t.Radius = radiusControl
	t.Spacing = 4
	t.Font = fontText
	return t
}

// svgIcon parses one of the app's line icons: 24×24, drawn in the text
// colour wherever it is shown.
func svgIcon(body string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.1" stroke-linecap="round" stroke-linejoin="round">` + body + `</svg>`))
}

// icons are MirrPane's own line icons, parsed once at startup.
var icons = struct {
	volume, mute, camera, display, pin, fullscreen  *ui.SVG
	logs, settings, power, more, copy, folder       *ui.SVG
	refresh, rotate, flip, fill, hud, close         *ui.SVG
	check, chevron, alert, music, external, image   *ui.SVG
	phone, backArrow, homeIcon, recents, androidNav *ui.SVG
	screenOff                                       *ui.SVG
	record, recordStop                              *ui.SVG
	hide                                            *ui.SVG
	help                                            *ui.SVG
	system                                          *ui.SVG
	keyboard                                        *ui.SVG
}{
	volume:     svgIcon(`<path d="M4 9.5h3.2L11.5 6v12L7.2 14.5H4z"/><path d="M15.2 9.2a4.2 4.2 0 0 1 0 5.6"/><path d="M17.8 6.6a8 8 0 0 1 0 10.8"/>`),
	mute:       svgIcon(`<path d="M4 9.5h3.2L11.5 6v12L7.2 14.5H4z"/><path d="M15.5 9.7l4.6 4.6M20.1 9.7l-4.6 4.6"/>`),
	camera:     svgIcon(`<path d="M8.4 7.2 9.6 5h4.8l1.2 2.2"/><rect x="3.5" y="7.2" width="17" height="12.3" rx="3"/><circle cx="12" cy="13.2" r="3.4"/>`),
	display:    svgIcon(`<rect x="3" y="4.5" width="18" height="12.5" rx="2.6"/><path d="M9 20.5h6M12 17v3.5"/>`),
	pin:        svgIcon(`<path d="M9.2 4h5.6l-.5 5.6 2.6 3.4H7.1l2.6-3.4L9.2 4z"/><path d="M12 13v7"/>`),
	fullscreen: svgIcon(`<path d="M4.5 9V4.5H9M15 4.5h4.5V9M19.5 15v4.5H15M9 19.5H4.5V15"/>`),
	logs:       svgIcon(`<path d="M4.5 6h15M4.5 10.5h15M4.5 15h9.5M4.5 19.5h6.5"/>`),
	settings:   svgIcon(`<circle cx="12" cy="12" r="3"/><circle cx="12" cy="12" r="6.6"/><path d="M12 2.4v2.4M12 19.2v2.4M2.4 12h2.4M19.2 12h2.4M5.2 5.2l1.7 1.7M17.1 17.1l1.7 1.7M18.8 5.2l-1.7 1.7M6.9 17.1l-1.7 1.7"/>`),
	power:      svgIcon(`<path d="M12 3.5v7.5"/><path d="M7 6.6a8 8 0 1 0 10 0"/>`),
	more:       svgIcon(`<circle cx="5.2" cy="12" r="1.5" fill="currentColor" stroke="none"/><circle cx="12" cy="12" r="1.5" fill="currentColor" stroke="none"/><circle cx="18.8" cy="12" r="1.5" fill="currentColor" stroke="none"/>`),
	copy:       svgIcon(`<rect x="9" y="9" width="11" height="11" rx="2.4"/><path d="M6 14.8H5.2A2.2 2.2 0 0 1 3 12.6V5.2A2.2 2.2 0 0 1 5.2 3h7.4A2.2 2.2 0 0 1 14.8 5.2V6"/>`),
	folder:     svgIcon(`<path d="M3.5 7.2A2.7 2.7 0 0 1 6.2 4.5h3.6l1.9 2.4h6.1a2.7 2.7 0 0 1 2.7 2.7v7.7a2.7 2.7 0 0 1-2.7 2.7H6.2a2.7 2.7 0 0 1-2.7-2.7V7.2z"/>`),
	refresh:    svgIcon(`<path d="M19.5 12a7.5 7.5 0 1 1-2.2-5.3"/><path d="M19.8 3.8v4.2h-4.2"/>`),
	rotate:     svgIcon(`<path d="M6.7 17.3A7.5 7.5 0 1 1 19.2 10"/><path d="M19.2 5.2V10h-4.8"/>`),
	flip:       svgIcon(`<path d="M12 3.5v17"/><path d="M8.2 7.2 4.2 12l4 4.8V7.2z"/><path d="M15.8 7.2l4 4.8-4 4.8V7.2z"/>`),
	fill:       svgIcon(`<rect x="3.5" y="4.5" width="17" height="15" rx="2.6"/><rect x="12" y="11" width="6.4" height="6.2" rx="1.4" fill="currentColor" stroke="none"/>`),
	hud:        svgIcon(`<path d="M3.5 12h4l2.2-5.4 4.4 10.8 2.2-5.4h4.2"/>`),
	close:      svgIcon(`<path d="M6 6l12 12M18 6L6 18"/>`),
	check:      svgIcon(`<path d="M5 12.6l4.4 4.4L19 7.2"/>`),
	chevron:    svgIcon(`<path d="M6.5 9.2 12 14.8l5.5-5.6"/>`),
	alert:      svgIcon(`<path d="M12 4.2 21 20H3L12 4.2z"/><path d="M12 10.4v4.2"/><circle cx="12" cy="17.3" r="0.9" fill="currentColor" stroke="none"/>`),
	music:      svgIcon(`<path d="M9.2 17.4V6.2l10-1.7v11"/><circle cx="6.6" cy="17.8" r="2.7"/><circle cx="16.6" cy="15.9" r="2.7"/>`),
	external:   svgIcon(`<path d="M14 4.5h5.5V10"/><path d="M19.5 4.5 11 13"/><path d="M19.5 14.5v4A2.5 2.5 0 0 1 17 21H5.5A2.5 2.5 0 0 1 3 18.5V7A2.5 2.5 0 0 1 5.5 4.5h4"/>`),
	image:      svgIcon(`<rect x="3.5" y="4.5" width="17" height="15" rx="2.6"/><circle cx="9" cy="9.6" r="1.5"/><path d="M4.5 17l4.4-4.2 3.1 2.8 3.2-3.4 4.3 4.6"/>`),
	phone:      svgIcon(`<rect x="6.8" y="2.5" width="10.4" height="19" rx="2.6"/><path d="M10.6 5.2h2.8"/><circle cx="12" cy="18.2" r="0.9" fill="currentColor" stroke="none"/>`),
	backArrow:  svgIcon(`<path d="M15 4.5 7.5 12 15 19.5"/>`),
	homeIcon:   svgIcon(`<path d="M4 11.2 12 4l8 7.2"/><path d="M6.5 9.8v9.7h11V9.8"/>`),
	recents:    svgIcon(`<rect x="4.5" y="5" width="6" height="14" rx="1.6"/><rect x="13.5" y="5" width="6" height="14" rx="1.6"/>`),
	androidNav: svgIcon(`<rect x="3.5" y="6" width="17" height="13" rx="2.6"/><path d="M8 2.8 10 6M16 2.8 14 6"/><circle cx="9" cy="12" r="0.9" fill="currentColor" stroke="none"/><circle cx="15" cy="12" r="0.9" fill="currentColor" stroke="none"/>`),
	// A phone with its panel struck through: the panel is off, not the
	// session.
	screenOff: svgIcon(`<rect x="6.8" y="2.5" width="10.4" height="19" rx="2.6"/><path d="M10.6 5.2h2.8"/><path d="M3.6 3.4 20.4 20.6"/>`),
	// Recording: a dot to start, a stopped square while recording.
	record:     svgIcon(`<circle cx="12" cy="12" r="8.4"/><circle cx="12" cy="12" r="4.2" fill="currentColor" stroke="none"/>`),
	recordStop: svgIcon(`<circle cx="12" cy="12" r="8.4"/><rect x="8.4" y="8.4" width="7.2" height="7.2" rx="1.3" fill="currentColor" stroke="none"/>`),
	// An eye struck through: hides the toolbar.
	hide: svgIcon(`<path d="M3.5 12s3.2-6 8.5-6 8.5 6 8.5 6-3.2 6-8.5 6-8.5-6-8.5-6z"/><circle cx="12" cy="12" r="2.7"/><path d="M4.4 4.4l15.2 15.2"/>`),
	help: svgIcon(`<circle cx="12" cy="12" r="9"/><path d="M9.6 9.4a2.6 2.6 0 0 1 4.9.9c0 1.7-2.5 2.2-2.5 3.7"/><circle cx="12" cy="17.2" r="0.9" fill="currentColor" stroke="none"/>`),
	// A window with a taskbar strip and a notification dot: the 系統 tab.
	system:   svgIcon(`<rect x="3.5" y="4.5" width="17" height="15" rx="2.6"/><path d="M3.5 15.2h17"/><circle cx="7" cy="17.4" r="0.8" fill="currentColor" stroke="none"/>`),
	keyboard: svgIcon(`<rect x="2.5" y="6" width="19" height="12" rx="2.4"/><path d="M6 9.5h1M9.5 9.5h1M13 9.5h1M16.5 9.5h1M6 12.5h1M9.5 12.5h1M13 12.5h1M16.5 12.5h1M7.5 15.5h9"/>`),
}

// ---------- shared building blocks ----------

// heroRoot is the full-window paper canvas for compact idle screens.
func heroRoot(c *ui.Context) ui.Element {
	return ui.Column(c).Fill().Background(colStage)
}

// stageSurface is the right-hand main canvas beside the Console Rail.
func stageSurface(c *ui.Context) ui.Element {
	return ui.Box(c).Grow(1).FillHeight().Background(colStage).Clip()
}

// brandMark is MirrPane's own app icon redrawn as vector: the amber AirPlay
// screen with the cream phone overlapping it in front. The phone is filled
// with the tile's ink so it occludes the screen, exactly like the logo.
var brandMark = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24">
<rect x="7.1" y="4.7" width="14.2" height="10.4" rx="2.4" fill="none" stroke="#F2A007" stroke-width="2.4"/>
<rect x="2.6" y="8.9" width="7.3" height="10.5" rx="2.1" fill="#221F1A" stroke="#FFF6EC" stroke-width="2.4"/>
</svg>`))

// brandTile is MirrPane's own icon in an ink tile: the same mark the taskbar
// and installer carry, so the window and its masthead share one identity.
func brandTile(c *ui.Context, size float32) {
	ui.Box(c).Width(size).Height(size).Radius(size * 0.22).Background(colInk).
		Center().Shrink(0).Children(func() {
		ui.Image(c, brandMark).Width(size * 0.74).Height(size * 0.74)
	})
}

// statusDot is the small coloured lamp that marks a screen's state.
func statusDot(c *ui.Context, col ui.Color, size float32) ui.Element {
	return ui.Box(c).Width(size).Height(size).Radius(size / 2).Background(col).Shrink(0)
}

// pillTintA is the alpha of every pill's tinted face, shared by pill,
// statusPill and the contrast guard so the measured face is the drawn one.
const pillTintA = 0.09

// pill is a small status tag: a tinted pill face with a hairline edge, no glow.
func pill(c *ui.Context, text string, accent ui.Color) {
	ui.Text(c, text).FontSize(12.5).FontWeight(600).TextColor(accent).
		Padding(3, 9).Radius(radiusBadge).Background(accent.Alpha(pillTintA)).
		Border(1, accent.Alpha(0.22)).SingleLine()
}

// statusPill is a pill with a lamp inside, for stage status readouts.
func statusPill(c *ui.Context, text string, accent ui.Color) {
	ui.Row(c).Gap(7).AlignItems(ui.Center).Padding(4, 11).Radius(radiusBadge).
		Background(accent.Alpha(pillTintA)).Border(1, accent.Alpha(0.22)).Children(func() {
		statusDot(c, accent, 6)
		ui.Text(c, text).FontSize(12.5).FontWeight(600).TextColor(accent).SingleLine()
	})
}

// switchControl is the settings switch built on SwitchBase: the familiar
// 36x20 track and 16 knob stay the visual, the element grows to the 28 DIP
// hit minimum, the knob eases on the app's own 140ms curve, a hover wash
// fades into the track, a held press widens the knob, and the keyboard
// focus ring hugs the track rather than the taller hit box.
func switchControl(c *ui.Context, key any, label string, on *bool) ui.Element {
	sw := ui.SwitchBase(c.Key(key), on).Size(36, 28).Label(label).FocusRing(false)
	target := float32(0)
	if *on {
		target = 1
	}
	pos := sw.AnimateTo("knob", target, switchMotion)
	hov := progress(sw, "hover", sw.Hovered(), fadeMotion)
	hold := progress(sw, "hold", sw.Pressed(), pressMotion)
	off := colBorder.Mix(colInk, 0.15)
	rtl := c.Direction() == ui.RightToLeft
	sw.Draw(func(p *ui.Painter, r ui.Rect) {
		const trackH, knobIn = float32(20), float32(2)
		track := ui.Rect{X: r.X, Y: r.Y + (r.H-trackH)/2, W: r.W, H: trackH}
		p.Fill(track, off.Mix(colAccent, pos).Mix(colAccent, 0.14*hov), trackH/2)
		at := pos
		if rtl {
			at = 1 - pos
		}
		knobH := trackH - 2*knobIn
		knobW := knobH + 4*hold
		knob := ui.Rect{X: track.X + knobIn + at*(track.W-2*knobIn-knobW), Y: track.Y + knobIn, W: knobW, H: knobH}
		knobFace := ui.Hex("#FFFDF8")
		if c.Theme().Dark {
			knobFace = ui.Hex("#EDE7D9")
		}
		p.Shadow(knob, knobH/2, 0, 1, 3, 0, ui.RGBA(0, 0, 0, 0.25))
		p.Fill(knob, knobFace, knobH/2)
		if sw.FocusVisible() {
			p.FocusRing(track, [4]float32{trackH / 2, trackH / 2, trackH / 2, trackH / 2})
		}
	})
	return sw
}

// sliderControl is the app's slider built on SliderBase: the built-in look
// (a 6 DIP track, a 20x16 knob that grows into a lens while held, the
// accent fill, the knob-shaped focus ring) drawn centred in a 28 DIP hit
// box. mygo's own Slider paints its track at a fixed 10 DIP from the top,
// which would sit 4 DIP above the centre of the taller box.
func sliderControl(c *ui.Context, key any, v *float64, lo, hi float64, label string) ui.Element {
	return sliderControlAnchored(c, key, v, lo, hi, lo, label)
}

// sliderControlAnchored is sliderControl with an optional neutral anchor inside
// (lo, hi): bipolar picture adjustments fill outward from that neutral tick
// instead of appearing half-turned-up from the left edge at default values.
func sliderControlAnchored(c *ui.Context, key any, v *float64, lo, hi, anchor float64, label string) ui.Element {
	t := c.Theme()
	kw, kh := t.Space(5), t.Space(4)
	s := ui.SliderBase(c.Key(key), v, lo, hi).Height(28).
		PaddingX(kw / 2).FocusRing(false).Label(label)
	held := progress(s, "held", s.Pressed(), quickMotion)
	rtl := c.Direction() == ui.RightToLeft
	frac := float32(0)
	anchorFrac := float32(0)
	if hi > lo {
		frac = float32(min(max(*v, lo), hi)-lo) / float32(hi-lo)
		anchorFrac = float32(min(max(anchor, lo), hi)-lo) / float32(hi-lo)
	}
	if rtl {
		frac = 1 - frac
		anchorFrac = 1 - anchorFrac
	}
	centered := hi > lo && anchor > lo && anchor < hi
	face, rim, drop := ui.Hex("#FFFDF8"), ui.RGBA(0, 0, 0, 0.22), ui.RGBA(0, 0, 0, 0.14)
	if t.Dark {
		face, rim, drop = ui.Hex("#EDE7D9"), ui.RGBA(0, 0, 0, 0.7), ui.RGBA(0, 0, 0, 0.3)
	}
	s.Draw(func(p *ui.Painter, r ui.Rect) {
		const trackH = float32(6)
		cy := r.Y + r.H/2
		track := ui.Rect{X: r.X, Y: cy - trackH/2, W: r.W, H: trackH}
		x := r.X + kw/2 + (r.W-kw)*frac
		ax := r.X + kw/2 + (r.W-kw)*anchorFrac
		g := 1 + 0.35*held
		knob := ui.Rect{X: x - kw*g/2, Y: cy - kh*g/2, W: kw * g, H: kh * g}
		if held > 0 {
			// The lens lightens what is behind it, under the track.
			p.Fill(knob, ui.RGBA(255, 255, 255, 0.1*held), knob.H/2)
		}
		p.Fill(track, colBorder, trackH/2)
		if centered {
			tick := ui.Rect{X: ax - 1, Y: cy - trackH/2 - 2, W: 2, H: trackH + 4}
			p.Fill(tick, colMuted.Alpha(0.55), 1)
			left, right := min32(ax, x), max32(ax, x)
			if right > left {
				p.Fill(ui.Rect{X: left, Y: track.Y, W: right - left, H: trackH}, colAccent, trackH/2)
			}
		} else if rtl {
			p.Fill(ui.Rect{X: x, Y: track.Y, W: track.X + track.W - x, H: trackH}, colAccent, trackH/2)
		} else {
			p.Fill(ui.Rect{X: track.X, Y: track.Y, W: x - track.X, H: trackH}, colAccent, trackH/2)
		}
		rad := knob.H / 2
		if held > 0 {
			p.Shadow(knob, rad, 0, 8, 14, -3, drop.Alpha(held))
		}
		if held < 1 {
			// A tight shadow edges the knob, a soft one lifts it.
			p.Shadow(knob, rad, 0, 0.5, 1, 0, ui.RGBA(0, 0, 0, 0.08*(1-held)))
			p.Shadow(knob, rad, 0, 1.5, 7, 0, ui.RGBA(0, 0, 0, 0.1*(1-held)))
			p.Fill(knob, face.Alpha(1-held), rad)
			if !t.Dark {
				// The shadows alone leave a near-white knob invisible on white.
				p.Stroke(knob, colFaint.Alpha(0.75*(1-held)), rad, 1)
			}
		}
		if held > 0 {
			// The lens's rim, lit on the inside.
			p.Stroke(knob, rim.Alpha(held), rad, 1)
			p.Stroke(ui.Rect{X: knob.X + 1, Y: knob.Y + 1, W: knob.W - 2, H: knob.H - 2},
				ui.RGBA(255, 255, 255, 0.25*held), rad-1, 1)
		}
		if s.FocusVisible() {
			p.FocusRing(knob, [4]float32{rad, rad, rad, rad})
		}
	})
	return s
}

// softButton is a secondary action: a paper face with an ink hairline.
func softButton(c *ui.Context, key any, ic *ui.SVG, label string, danger bool, onClick func()) bool {
	b := pressable(ui.ButtonBase(c.Key(key)).Padding(8, 15).Radius(radiusControl).Gap(7), 0.96)
	fg := colInk
	bg := colSurfaceSolid
	border := colBorder
	hoverBg := colSurfaceHi
	if danger {
		fg = colDanger
		// The tint alphas are capped so colDanger stays >= 4.5:1 on every face
		// the button can sit on, hover and press included (palette_test.go
		// measures rest/hover/press over surface, panel, well and stageWell).
		bg = colDanger.Alpha(0.06)
		border = colDanger.Alpha(0.28)
		hoverBg = colDanger.Alpha(0.09)
	}
	h := progress(b, "hover", b.Hovered(), fadeMotion)
	b.Background(bg.Mix(hoverBg, h)).Border(1, border).TextColor(fg)
	if b.Pressed() {
		if danger {
			b.Background(colDanger.Alpha(0.10))
		} else {
			b.Background(colSurfacePr)
		}
	}
	b.Children(func() {
		if ic != nil {
			ui.Icon(c, ic).Width(15).Height(15)
		}
		ui.Text(c, label).FontSize(12.5).FontWeight(500).SingleLine()
	})
	clicked := b.Clicked()
	if clicked && onClick != nil {
		onClick()
	}
	return clicked
}

// primaryButton is the one filled action of a screen: ink on paper.
func primaryButton(c *ui.Context, key any, ic *ui.SVG, label string, onClick func()) bool {
	b := pressable(ui.ButtonBase(c.Key(key)).Padding(8, 16).Radius(radiusControl), 0.96)
	h := progress(b, "hover", b.Hovered(), fadeMotion)
	fill := colInk.Mix(colInkHover, h)
	if b.Pressed() {
		fill = colInkPressed
	}
	b.Background(fill).TextColor(colInkInverse)
	b.Children(func() {
		ui.Row(c).Gap(7).AlignItems(ui.Center).Children(func() {
			if ic != nil {
				ui.Icon(c, ic).Width(15).Height(15)
			}
			ui.Text(c, label).FontSize(12.5).Bold().SingleLine()
		})
	})
	clicked := b.Clicked()
	if clicked && onClick != nil {
		onClick()
	}
	return clicked
}

// iconButtonSized builds a bare icon control with custom padding.
func iconButtonSized(c *ui.Context, key any, ic *ui.SVG, tip string, active, danger bool, pad float32) ui.Element {
	b := pressable(ui.ButtonBase(c.Key(key)).Padding(pad).Radius(radiusIcon), 0.86)
	h := progress(b, "hover", b.Hovered(), fadeMotion)
	switch {
	case active:
		b.Background(colAccent.Alpha(0.10 + 0.08*h)).TextColor(colAccentText)
		if b.Pressed() {
			b.Background(colAccent.Alpha(0.22))
		}
	case danger:
		b.TextColor(colDanger)
		b.Background(colDanger.Alpha(0.14 * h))
		if b.Pressed() {
			b.Background(colDanger.Alpha(0.20))
		}
	default:
		b.Background(colInk.Alpha(colHoverA * h))
		b.TextColor(colMuted.Mix(colInk, h))
		if b.Pressed() {
			b.Background(colSurfacePr)
		}
	}
	if tip != "" {
		b.Tooltip(tip)
		b.Label(tip)
	}
	b.Children(func() { ui.Icon(c, ic).Width(18).Height(18) })
	return b
}

// iconButton is a bare icon control for the live capsule and window chrome.
func iconButton(c *ui.Context, key any, ic *ui.SVG, tip string, active, danger bool) ui.Element {
	return iconButtonSized(c, key, ic, tip, active, danger, 7)
}

// iconButtonQuiet is iconButtonSized without the hover tooltip: for dialog
// chrome that can be reached from the keyboard, where a focus tooltip would
// swallow the first Esc (mygo closes the tooltip before the dialog sees it).
// The accessible name and description stay, so the control is still announced.
func iconButtonQuiet(c *ui.Context, key any, ic *ui.SVG, label string, active, danger bool) ui.Element {
	b := iconButtonSized(c, key, ic, "", active, danger, 7)
	b.Label(label)
	b.Description(label)
	return b
}

// iconCaretButton is an icon button with a trailing mini chevron caret, used for
// the display-adjustment popover trigger on the live capsule.
func iconCaretButton(c *ui.Context, key any, ic *ui.SVG, tip string, active bool, pad float32) ui.Element {
	b := pressable(ui.ButtonBase(c.Key(key)).Padding(pad, pad, pad, pad+1).Gap(3).Radius(radiusIcon), 0.86)
	h := progress(b, "hover", b.Hovered(), fadeMotion)
	if active {
		b.Background(colAccent.Alpha(0.10 + 0.08*h)).TextColor(colAccentText)
		if b.Pressed() {
			b.Background(colAccent.Alpha(0.22))
		}
	} else {
		b.Background(colInk.Alpha(colHoverA * h))
		b.TextColor(colMuted.Mix(colInk, h))
		if b.Pressed() {
			b.Background(colSurfacePr)
		}
	}
	if tip != "" {
		b.Tooltip(tip)
		b.Label(tip)
	}
	b.Children(func() {
		ui.Icon(c, ic).Width(18).Height(18)
		ui.Icon(c, icons.chevron).Width(12).Height(12).TextColor(colorIf(active, colAccentText, colFaint))
	})
	return b
}

// segmentedControl is the app's segmented control built on mygo's
// SegmentedBase: the same radio-group semantics and keyboard behaviour as
// ui.Segmented (each segment is a radio button, arrows move the choice,
// Changed on the returned track reports a new one), with a chosen segment
// that can be told apart. mygo's built-in chosen face is SurfacePressed over
// the track — 1.05:1 in light and 1.26:1 in dark — so the chosen segment
// takes the app's selection look instead: accent tint, accent text and a
// heavier weight (accentText over the tint stays above 4.5:1 in both palettes).
// The track is 34 DIP high, above the 28 DIP target floor.
func segmentedControl(c *ui.Context, key any, selected *int, labels ...string) ui.Element {
	t := c.Theme()
	parts := ui.SegmentedBase(c.Key(key), selected, len(labels))
	track := parts.Track
	track.AlignItems(ui.Stretch).Height(36).Padding(3).Gap(2).
		Radius(radiusControl).Background(t.Surface).Border(1, t.Border)
	track.Children(func() {
		for i, label := range labels {
			s := parts.Segment(i)
			on := i == *selected
			h := progress(s, "hover", s.Hovered(), fadeMotion)
			fg := colMuted.Mix(colInk, h)
			if on {
				s.Background(colAccent.Alpha(0.14 + 0.04*h)).TextColor(colAccentText)
				if s.Pressed() {
					s.Background(colAccent.Alpha(0.22))
				}
				fg = colAccentText
			} else {
				s.Background(colSurfaceHi.Alpha(h)).TextColor(fg)
				if s.Pressed() {
					s.Background(colSurfacePr)
				}
			}
			s.Padding(t.Space(1), t.Space(3)).Radius(max(radiusControl-3, 0))
			s.Children(func() {
				txt := ui.Text(c, label).FontSize(13).TextColor(fg).SingleLine()
				if on {
					txt.FontWeight(600)
				} else {
					txt.FontWeight(500)
				}
			})
		}
	})
	return track
}

// idleChrome is the top-right window-control cluster shared by all idle screens.
func (a *mirrpaneApp) idleChrome(c *ui.Context) {
	row := ui.Row(c).Absolute().Top(16).Right(18).Padding(4).Gap(4).Radius(radiusControl).
		Background(colSurfaceSolid).Border(1, colHairline).ZIndex(80)
	// Handle Escape before a focus tooltip's overlay shortcut can consume it.
	if row.Shortcut(0, ui.KeyEscape) {
		a.handleEscapeShortcut(c)
	}
	row.Children(func() {
		if iconButton(c, "chrome-pin", icons.pin, pinLabel(a.alwaysOnTop), a.alwaysOnTop, false).KeyShortcuts(ui.Ctrl, ui.KeyT).Clicked() {
			a.toggleAlwaysOnTop()
		}
		if iconButton(c, "chrome-fs", icons.fullscreen, fullscreenLabel(a.fullscreen), a.fullscreen, false).KeyShortcuts(0, ui.KeyF11).Clicked() {
			a.toggleFullScreen()
		}
		if iconButton(c, "chrome-logs", icons.logs, tr("日誌 (Ctrl+L)"), false, false).KeyShortcuts(ui.Ctrl, ui.KeyL).Clicked() {
			a.openLogs()
		}
		if iconButton(c, "chrome-help", icons.help, tr("快捷鍵一覽 (F1)"), a.showShortcuts, false).KeyShortcuts(0, ui.KeyF1).Clicked() {
			a.openShortcuts()
		}
		if iconButton(c, "chrome-settings", icons.settings, tr("設定 (Ctrl+K)"), false, false).KeyShortcuts(ui.Ctrl, ui.KeyK).Clicked() {
			a.openSettings()
		}
	})
}

// vrule separates groups of controls in the live capsule.
func vrule(c *ui.Context) {
	ui.Box(c).Width(1).Height(18).Background(colRule).MarginX(3)
}

// menuPanel styles a popover menu's panel: a paper card just above the page.
// Assistive technology sees it as a menu, and it is one focus group whose
// arrow keys, Home and End move among the items.
func menuPanel(panel ui.Element) {
	panel.Role(ui.RoleMenu).FocusGroup(ui.Vertical).Padding(6).Gap(2).Radius(radiusMenu).Background(colMenuBg).
		Border(1, colModalBorder).
		Shadow(0, 12, 32, 0, colShadowSoft)
}

// menuItem is one row of a popover menu. Toggle rows are menu item check
// boxes carrying their checked state; action rows are plain menu items.
// Disabled items render muted, reject hover/press/click, and drop out of
// keyboard focus so unavailable options never masquerade as red danger
// actions. It returns the row so the caller can AutoFocus the first enabled
// one when the menu appears.
func menuItem(c *ui.Context, key any, ic *ui.SVG, label, hint string, toggle, checked, danger, disabled bool, action func()) ui.Element {
	row := ui.ButtonBase(c.Key(key)).Label(label).FillWidth().MinHeight(30).Padding(6, 10).Radius(radiusControl).Gap(10)
	if toggle {
		row.Role(ui.RoleMenuItemCheckBox).Checked(checked)
	} else {
		row.Role(ui.RoleMenuItem)
	}
	if disabled {
		// DimDisabled(false): the authored colFaint is the disabled ink; mygo's
		// default half-opacity fade would halve it to ~2.1:1 on the menu face.
		row.Disabled(true).DimDisabled(false).TextColor(colFaint)
	} else {
		row = pressable(row, 0.98)
		h := progress(row, "hover", row.Hovered(), fadeMotion)
		fg := colInk
		if danger {
			fg = colDanger
		}
		row.Background(colSurfaceHi.Alpha(h)).TextColor(fg)
	}
	row.Children(func() {
		if ic != nil {
			ui.Icon(c, ic).Width(17).Height(17)
		}
		ui.Text(c, label).FontSize(13.5).Grow(1).SingleLine()
		if hint != "" {
			ui.Text(c, hint).Font(fontMono).FontSize(12.5).TextColor(colFaint)
		}
		if checked {
			ui.Icon(c, icons.check).Width(15).Height(15).TextColor(colorIf(disabled, colFaint, colAccentText))
		}
	})
	if !disabled && row.Clicked() && action != nil {
		action()
	}
	return row
}

// masthead anchors the app's identity in the console rail or compact top-left.
func masthead(c *ui.Context, subtitle string) {
	ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
		brandTile(c, 40)
		ui.Column(c).Gap(2).Children(func() {
			ui.Text(c, tr("鏡屏")).Font(fontDisplay).FontSize(19).Bold().
				TextColor(colInk).LetterSpacing(0.4).SingleLine()
			ui.Text(c, subtitle).FontSize(12.5).TextColor(colFaint).SingleLine()
		})
	})
}

// statusLine marks a screen's state inline, at the start of its content block.
func statusLine(c *ui.Context, text string, accent ui.Color) {
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		statusDot(c, accent, 7)
		ui.Text(c, text).FontSize(12.5).Bold().TextColor(accent)
	})
}

// sectionLabel is the small muted overline heading of a section.
func sectionLabel(c *ui.Context, text string) {
	ui.Text(c, text).FontSize(13).FontWeight(600).TextColor(colMuted).LetterSpacing(0.4)
}

// railItem builds one item inside the left Console Rail or Settings Rail: a
// rounded row that lifts onto a surface card when selected, with an amber
// icon, never a pill. An item without an action is drawn as a plain selected
// row, not a button, so the current source is a status, not a dead control.
// It returns the row so callers can add the role and selected state their rail
// needs.
func railItem(c *ui.Context, key any, ic *ui.SVG, label string, selected, activeTint bool, trailing func(), onClick func()) ui.Element {
	interactive := onClick != nil
	var row ui.Element
	if interactive {
		row = pressable(ui.ButtonBase(c.Key(key)).Label(label).FillWidth().Padding(8, 10).Radius(radiusControl).Gap(10).Clip(), 0.98)
	} else {
		row = ui.Row(c).FillWidth().Padding(8, 10).Radius(radiusControl).Gap(10).Clip()
	}
	var h float32
	if interactive {
		h = progress(row, "hover", row.Hovered(), fadeMotion)
	}
	switch {
	case selected:
		row.Background(colSurface).TextColor(colInk)
		row.Shadow(0, 1, 2, 0, colShadowSoft)
	case interactive:
		row.Background(colInk.Alpha(colHoverA * h)).TextColor(colSecondary.Mix(colInk, h))
	default:
		row.TextColor(colSecondary)
	}
	row.Children(func() {
		if ic != nil {
			icEl := ui.Icon(c, ic).Width(17).Height(17)
			if selected {
				icEl.TextColor(colAccentText)
			}
		}
		txt := ui.Text(c, label).FontSize(13.5).Grow(1).SingleLine()
		if selected {
			txt.FontWeight(600)
		} else {
			txt.FontWeight(500)
		}
		if trailing != nil {
			trailing()
		}
	})
	if interactive && row.Clicked() {
		onClick()
	}
	return row
}

// card is the surface card used by the stage screens: a paper sheet with an
// ink hairline, lifted off the page by almost nothing.
func card(c *ui.Context, width float32) ui.Element {
	return ui.Column(c).Width(width).Padding(26, 28).Gap(18).Radius(radiusCard).
		Background(colSurface).Border(1, colBorder).
		Shadow(0, 1, 3, 0, colShadowSoft)
}

// well is a recessed container: a step below the card face.
func well(c *ui.Context) ui.Element {
	return ui.Column(c).Background(colWell).Border(1, colHairline).Radius(radiusMenu)
}

// colorIf picks one of two colours.
func colorIf(cond bool, yes, no ui.Color) ui.Color {
	if cond {
		return yes
	}
	return no
}

// toastFade matches the built-in toast fade: a toast enters and leaves over
// this long, on the runtime's clock, so a preview that advances time and a
// window both show it at full opacity once settled.
const toastFade = 200 * time.Millisecond

// mirrpaneToastViewport replaces mygo's built-in toast look with MirrPane's
// bordered inverse capsule so light-mode toasts keep crisp edge contrast over
// black letterbox bars and action buttons always reach the 28 DIP floor. It
// mirrors the built-in fade in and out (ui/toast.go buildToasts): a toast
// fades in over its first 200 ms, schedules one frame where its fade-out
// begins (left - 200 ms), fades out over its last 200 ms, and while the
// runtime freezes the toast's clock — the pointer rests on the viewport or
// the keyboard focus is in it and the window is active — it paints whole
// and asks for no frames. ToastParts exposes only Left, so mirror the
// runtime's pause condition using the public window-active signal.
func mirrpaneToastViewport(c *ui.Context) {
	w, _ := c.Size()
	maxW := max(240, w-48)
	ui.ToastViewportBase(c, func(viewport ui.Element, toasts []ui.Toast) {
		if len(toasts) == 0 {
			return
		}
		held := viewport.Hovered() || viewport.FocusWithin() && c.WindowActive()
		viewport.Bottom(24).AlignItems(ui.Center).Gap(8)
		for _, ts := range toasts {
			p := ui.ToastBase(c, ts)
			opacity := float32(1)
			life := ts.Timeout
			if life == 0 {
				life = 4 * time.Second
			}
			if !held && life > 0 {
				left := p.Left()
				age := max(life-left, time.Duration(0))
				switch {
				case age < toastFade:
					opacity = float32(age) / float32(toastFade)
					c.AnimationFrame()
				case left > 0 && left < toastFade:
					opacity = float32(left) / float32(toastFade)
					c.AnimationFrame()
				case left > 0:
					c.After(max(left-toastFade, time.Millisecond))
				}
			}
			box := p.Root.Row().AlignItems(ui.Center).Gap(12).
				Padding(9, 15).Radius(radiusCard).MaxWidth(maxW).
				Background(colInk).Border(1, colToastBorder).
				TextColor(colInkInverse).Shadow(0, 8, 24, 0, colShadow)
			box.Opacity(opacity)
			box.Children(func() {
				ui.Text(c, ts.Title).FontSize(13).TextColor(colInkInverse).MinWidth(0)
				if ts.Action == "" {
					return
				}
				b := pressable(p.ActionButton().MinHeight(28).Padding(5, 11).
					Radius(radiusControl).Label(ts.Action), 0.96)
				h := progress(b, "hover", b.Hovered(), fadeMotion)
				b.Background(colInkInverse.Alpha(0.10 * h)).TextColor(colToastAction)
				b.Children(func() {
					ui.Text(c, ts.Action).FontSize(12.5).FontWeight(600).SingleLine()
				})
			})
		}
	})
}

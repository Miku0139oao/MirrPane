package main

import (
	"github.com/egoist/mygo/ui"
)

func (a *mirrpaneApp) modalOverlay(c *ui.Context, title string, open *bool, width, height, padding, gap float32, clip bool, fn func()) {
	availW, availH := c.Size()
	ui.DialogBase(c, open, func(back, panel ui.Element) {
		back.Background(colScrim)
		panel.Label(title)
		panel.Width(min(width, availW-32))
		if height > 0 {
			panel.Height(min(height, availH-32))
		} else {
			panel.MaxHeight(availH - 32)
		}
		panel.Padding(padding).Gap(gap).Radius(radiusModal).Background(colPanel).
			Border(1, colModalBorder).
			Shadow(0, 26, 64, 0, colShadow)
		if clip {
			panel.Clip()
		}
		fn()
	})
}

// inputHeight is a text field's natural height at the theme's font size. The
// monospace fields use a smaller size and set it to line up with the others.
const inputHeight = 33

func primaryActionButton(c *ui.Context, key string, ic *ui.SVG, label string, disabled bool) bool {
	b := pressable(ui.ButtonBase(c.Key(key)).Padding(8, 16).Radius(radiusControl), 0.96)
	if disabled {
		b.Background(colSurfaceSolid).Border(1, colBorder).TextColor(colMuted).Disabled(true).DimDisabled(false)
	} else {
		h := progress(b, "hover", b.Hovered(), fadeMotion)
		b.Background(colInk.Mix(colInkHover, h)).TextColor(colInkInverse)
	}
	b.Children(func() {
		ui.Row(c).Gap(7).AlignItems(ui.Center).Children(func() {
			ui.Icon(c, ic).Width(15).Height(15)
			ui.Text(c, label).FontSize(12.5).Bold().SingleLine()
		})
	})
	return b.Clicked() && !disabled
}

// infoRow lays out one read-only telemetry line.
func infoRow(c *ui.Context, label, value string) {
	ui.Row(c).FillWidth().Children(func() {
		ui.Text(c, label).FontSize(12.5).TextColor(colMuted)
		ui.Spacer(c)
		ui.Text(c, value).Font(fontMono).FontSize(12.5).TextColor(colInk).FontFeatures("tnum")
	})
}

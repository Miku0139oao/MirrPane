package main

import (
	"github.com/egoist/mygo"
)

// applyAppearance selects the palette for dark, rebuilds the theme from it and
// repaints the native caption. Runs on the UI thread.
func (a *mirrpaneApp) applyAppearance(dark bool) {
	a.darkMode = dark
	if dark {
		useDarkPalette()
	} else {
		useLightPalette()
	}
	a.theme = mirrpaneTheme(dark)
	a.repaintTitleBar()
	if win := a.uiWindow(); win != nil && !win.IsDestroyed() {
		win.Invalidate()
	}
}

// resolveDark maps an 外觀 preference onto the appearance to draw: an explicit
// light or dark wins, anything else follows the desktop.
func resolveDark(preference string, systemDark bool) bool {
	switch preference {
	case "light":
		return false
	case "dark":
		return true
	}
	return systemDark
}

// appearanceDark resolves the saved preference against the desktop appearance.
// Real builds force mygo's theme source from the same preference, so the
// desktop value they report is already resolved; demo builds run no
// Theme.SetSource and must resolve locally, or attachWindow would stomp the
// saved choice with the desktop's.
func (a *mirrpaneApp) appearanceDark() bool {
	return resolveDark(a.prefs.Appearance, mygo.Theme.IsDark())
}

// watchAppearance keeps the palette in step with the desktop's light/dark
// setting for the whole run.
func (a *mirrpaneApp) watchAppearance() {
	mygo.Theme.OnUpdated(func() {
		a.dispatchUI(func() { a.applyAppearance(a.appearanceDark()) })
	})
}

// setAppearanceSource applies the 外觀 preference: an explicit light or dark
// forces mygo's appearance, anything else follows the desktop. Demo builds run
// no mygo app to consult, so the preference resolves locally there.
func (a *mirrpaneApp) setAppearanceSource(source string) {
	if a.demo {
		// Before the window exists there is no mygo runtime to ask, and
		// Theme.IsDark would block; the explicit values seed the palette here,
		// system defaults light until attachWindow resolves it once the runtime
		// is alive (and once a window exists, system queries IsDark directly).
		switch source {
		case "light":
			a.applyAppearance(false)
		case "dark":
			a.applyAppearance(true)
		default:
			dark := false
			if a.uiWindow() != nil {
				dark = mygo.Theme.IsDark()
			}
			a.applyAppearance(dark)
		}
		return
	}
	mygo.Theme.SetSource(mygo.ThemeSource(source))
	// Not every backend reports its own change; settling from IsDark keeps the
	// frame correct even when OnUpdated stays quiet.
	a.applyAppearance(mygo.Theme.IsDark())
}

// repaintTitleBar paints the native caption from the active palette, as
// 0x00BBGGRR words.
func (a *mirrpaneApp) repaintTitleBar() {
	if a.darkMode {
		applyTitleBarColors(0x0E1316, 0xD9E7ED, true) // #16130E on #EDE7D9
	} else {
		applyTitleBarColors(0xE7EFF2, 0x1A1F22, false) // #F2EFE7 on #221F1A
	}
}

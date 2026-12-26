package main

import (
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// cleanWindowTitle is the title OBS's Window Capture lists for the
// picture-only window; it stays fixed so a scene keeps matching it.
const cleanWindowTitle = "鏡屏 MirrPane 純畫面"

// cleanWindowOpen reports whether the picture-only window exists.
func (a *mirrpaneApp) cleanWindowOpen() bool {
	return a.cleanWin != nil && !a.cleanWin.IsDestroyed()
}

// toggleCleanWindow opens the frameless picture-only window or closes it when
// it is already open.
func (a *mirrpaneApp) toggleCleanWindow() {
	if a.cleanWindowOpen() {
		a.closeCleanWindow()
		return
	}
	a.openCleanWindow()
}

// openCleanWindow shows the frameless window that carries only the video
// picture, for OBS Window Capture: no toolbar, no HUD, no letterbox chrome.
// It draws the same bitmap the main window does, so filters, rotation and
// scaling preferences apply to both. Runs on the UI thread.
func (a *mirrpaneApp) openCleanWindow() {
	if a.cleanWindowOpen() {
		a.cleanWin.Show()
		a.cleanWin.Focus()
		return
	}
	stateKey := ""
	if !a.demo {
		stateKey = "clean"
	}
	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           tr(cleanWindowTitle),
		StateKey:        stateKey,
		Width:           960,
		Height:          540,
		MinWidth:        320,
		MinHeight:       180,
		Frameless:       true,
		BackgroundColor: "#000000",
		Content:         ui.View(a.cleanView),
	})
	a.cleanWin = win
	win.OnClosed(func() {
		if a.cleanWin == win {
			a.cleanWin = nil
		}
		if a.win != nil && !a.win.IsDestroyed() {
			a.win.Invalidate()
		}
	})
}

// closeCleanWindow closes the picture-only window if it is open.
func (a *mirrpaneApp) closeCleanWindow() {
	if a.cleanWindowOpen() {
		a.cleanWin.Close()
	}
	a.cleanWin = nil
}

// cleanView draws the picture-only window: the video surface fills the whole
// window, dragging anywhere moves it, and Esc closes it.
func (a *mirrpaneApp) cleanView(c *ui.Context) {
	if a.closed.Load() {
		return
	}
	c.SetTheme(a.theme)
	if shortcut(c, 0, ui.KeyEscape) {
		a.closeCleanWindow()
		return
	}
	ui.Box(c).Fill().Background(ui.RGB(0, 0, 0)).Children(func() {
		surf := a.buildVideoSurface(c, true)
		surf.DragWindow()
	})
}

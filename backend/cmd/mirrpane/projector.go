package main

import (
	"log"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

const projectorWindowTitle = "鏡屏 MirrPane 投影"

func (a *mirrpaneApp) projectorWindowOpen() bool {
	return a.projectorWin != nil && !a.projectorWin.IsDestroyed()
}

func (a *mirrpaneApp) toggleProjectorWindow() {
	if a.projectorWindowOpen() {
		a.closeProjectorWindow()
		return
	}
	a.openProjectorWindow()
}

// openProjectorWindow opens a borderless full-screen picture window on the
// first secondary display (or the primary display when there is only one),
// for direct output to a projector or TV without OBS.
func (a *mirrpaneApp) openProjectorWindow() {
	displays := mygo.Screen.Displays()
	if len(displays) == 0 {
		a.pendingToast = tr("找不到可用的顯示器")
		return
	}
	target := displays[0]
	for _, d := range displays {
		if !d.Primary {
			target = d
			break
		}
	}
	b := target.Bounds
	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           tr(projectorWindowTitle),
		Frameless:       true,
		AlwaysOnTop:     true,
		FullScreen:      true,
		BackgroundColor: "#000000",
		Width:           max(b.Width, 320),
		Height:          max(b.Height, 180),
		Position:        &mygo.Point{X: b.X + 10, Y: b.Y + 10},
		Content:         ui.View(a.projectorView),
	})
	a.projectorWin = win
	a.projectorDisplayName = target.Label
	win.OnClosed(func() {
		if a.projectorWin == win {
			a.projectorWin = nil
		}
		if a.win != nil && !a.win.IsDestroyed() {
			a.win.Invalidate()
		}
	})
	log.Printf("mirrpane: projector window opened on display %q (%dx%d)", target.Label, b.Width, b.Height)
}

func (a *mirrpaneApp) closeProjectorWindow() {
	if a.projectorWindowOpen() {
		a.projectorWin.Close()
	}
	a.projectorWin = nil
	a.projectorDisplayName = ""
}

func (a *mirrpaneApp) projectorView(c *ui.Context) {
	if a.closed.Load() {
		return
	}
	c.SetTheme(a.theme)
	if shortcut(c, 0, ui.KeyEscape) {
		a.closeProjectorWindow()
		return
	}
	ui.Box(c).Fill().Background(ui.RGB(0, 0, 0)).Children(func() {
		a.buildVideoSurface(c, true)
	})
}

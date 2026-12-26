package main

import (
	_ "embed"
	"log"
	"strings"

	"github.com/egoist/mygo"
)

// trayIconPNG is the 32×32 notification-area icon, a downscaled copy of the
// app logo (assets/logo.png).
//
//go:embed trayicon.png
var trayIconPNG []byte

// syncTray creates the notification-area icon while 關閉視窗時縮到系統匣 is on
// and removes it when the preference is turned off. Demo sessions never own a
// tray icon. Runs on the UI thread.
func (a *mirrpaneApp) syncTray() {
	want := !a.demo && a.prefs.CloseToTray
	if want && a.tray == nil {
		tray, err := mygo.NewTray(mygo.TrayOptions{
			ID:      "main",
			Icon:    trayIconPNG,
			ToolTip: "鏡屏 MirrPane",
		})
		if err != nil {
			log.Printf("mirrpane: tray icon unavailable: %v", err)
			return
		}
		// A left click on the tray icon brings the window back; the
		// right-click menu carries the current session actions. (On Windows
		// the click is delivered whether or not a menu is set.)
		tray.OnClick(a.showMainWindow)
		a.tray = tray
		a.traySig = ""
	}
	if !want && a.tray != nil {
		a.tray.Destroy()
		a.tray = nil
		a.traySig = ""
	}
	a.updateTray()
}

// updateTray refreshes the tray tooltip and menu when the mirroring or
// recording state changes. It rebuilds only on a state signature change, so
// the 350 ms snapshot poll does not churn native menu objects.
func (a *mirrpaneApp) updateTray() {
	if a.tray == nil || a.demo {
		return
	}
	st := a.snap.State
	parts := []string{"鏡屏 MirrPane"}
	rec := a.recordingState()
	recording := rec != nil && rec.Active
	converting := rec != nil && rec.Converting
	switch {
	case recording:
		parts = append(parts, "錄影中 "+formatRecordClock(rec.ElapsedMs))
	case converting:
		parts = append(parts, "轉換中…")
	}
	live := a.snap.Phase == PhaseLive || a.snap.Phase == PhaseInterrupted
	if live {
		if a.androidLive() {
			device := ""
			if as := a.androidState(); as != nil {
				device = nonEmpty(as.Device, nonEmpty(as.Model, as.Serial))
			}
			parts = append(parts, nonEmpty(device, "Android"))
		} else if st != nil && st.Sender != "" {
			parts = append(parts, st.Sender)
		}
	}
	tooltip := strings.Join(parts, " · ")

	var items []*mygo.MenuItem
	items = append(items,
		&mygo.MenuItem{ID: "tray-show", Label: "顯示鏡屏", Click: func(*mygo.MenuItem, *mygo.Window) {
			a.showMainWindow()
		}},
		&mygo.MenuItem{ID: "tray-clean", Label: "純畫面視窗", Click: func(*mygo.MenuItem, *mygo.Window) {
			a.openCleanWindow()
		}},
	)
	if recording {
		items = append(items, &mygo.MenuItem{ID: "tray-rec", Label: "停止錄影", Click: func(*mygo.MenuItem, *mygo.Window) {
			a.toggleRecording()
		}})
	} else if a.snap.Phase == PhaseLive && !converting {
		items = append(items, &mygo.MenuItem{ID: "tray-rec", Label: "開始錄影", Click: func(*mygo.MenuItem, *mygo.Window) {
			a.toggleRecording()
		}})
	}
	if live || a.androidActive() {
		items = append(items, &mygo.MenuItem{ID: "tray-disc", Label: "中斷連線", Click: func(*mygo.MenuItem, *mygo.Window) {
			if a.androidActive() {
				a.disconnectAndroid()
			} else {
				a.disconnect()
			}
		}})
	}
	items = append(items,
		&mygo.MenuItem{Type: mygo.MenuItemSeparator},
		&mygo.MenuItem{ID: "tray-quit", Label: "結束", Click: func(*mygo.MenuItem, *mygo.Window) {
			a.quitFromTray()
		}},
	)

	var sig strings.Builder
	sig.WriteString(tooltip)
	for _, it := range items {
		sig.WriteByte('|')
		sig.WriteString(it.ID)
		sig.WriteString(it.Label)
	}
	if sig.String() == a.traySig {
		return
	}
	a.traySig = sig.String()
	a.tray.SetToolTip(tooltip)
	a.tray.SetMenu(mygo.NewMenu(items))
}

// showMainWindow brings the main window back from the tray or the taskbar.
func (a *mirrpaneApp) showMainWindow() {
	if a.win == nil || a.win.IsDestroyed() {
		return
	}
	if a.win.IsMinimized() {
		a.win.Restore()
	}
	if !a.win.IsVisible() {
		a.win.Show()
	}
	a.win.Focus()
}

// quitFromTray ends the app from the tray menu: the close handler lets the
// window go this time instead of hiding it again.
func (a *mirrpaneApp) quitFromTray() {
	if a.quitting {
		return
	}
	a.quitting = true
	if a.tray != nil {
		a.tray.Destroy()
		a.tray = nil
		a.traySig = ""
	}
	a.closeCleanWindow()
	if a.globalShortcutsOn {
		mygo.GlobalShortcut.UnregisterAll()
		a.globalShortcutsOn = false
	}
	mygo.App.Quit()
}

// quitForUpdate ends the app when the installer asks for it to exit. It runs
// the same path as the tray's 結束 from the UI thread, so settings are flushed,
// an active recording is finalized, the receiver stops cleanly and the
// close-to-tray preference does not keep the window hidden and alive.
func (a *mirrpaneApp) quitForUpdate() {
	a.dispatchUI(a.quitFromTray)
}

// setLaunchAtStartup turns the per-user Windows startup entry on or off for
// the running executable. Demo sessions never write the registry. It reports
// whether the registry write succeeded; on failure a toast explains why.
func (a *mirrpaneApp) setLaunchAtStartup(enabled bool) bool {
	if a.demo {
		return true
	}
	if err := setAutostart(enabled, autostartCommand()); err != nil {
		a.toastAsync("設定開機自啟動失敗：" + err.Error())
		return false
	}
	return true
}

// syncAutostart refreshes the startup entry's command when the preference is
// on, so a moved portable folder still starts the current executable.
func (a *mirrpaneApp) syncAutostart() {
	if a.demo || !a.prefs.LaunchAtStartup {
		return
	}
	_ = setAutostart(true, autostartCommand())
}

package main

import (
	"log"

	"github.com/egoist/mygo"
)

// globalShortcutEntries lists the optional system-wide shortcuts. Each handler
// runs on the UI thread through dispatchUI, so it reuses the same actions as
// the in-window shortcut keys.
var globalShortcutEntries = []struct {
	acc string
	fn  func(*mirrpaneApp)
}{
	{"Ctrl+Alt+R", func(a *mirrpaneApp) {
		if a.snap.Phase == PhaseLive {
			a.toggleRecording()
		}
	}},
	{"Ctrl+Alt+S", func(a *mirrpaneApp) {
		if a.streaming() && !audioOnly(a.snap.State) {
			a.takeSnapshot()
		}
	}},
	{"Ctrl+Alt+M", func(a *mirrpaneApp) { a.toggleMute() }},
	{"Ctrl+Alt+O", func(a *mirrpaneApp) {
		if a.androidLive() {
			a.toggleAndroidDisplay()
		}
	}},
	{"Ctrl+Alt+Shift+R", func(a *mirrpaneApp) {
		if a.snap.Phase == PhaseLive {
			a.saveReplay()
		}
	}},
}

// syncGlobalShortcuts registers or unregisters the system-wide shortcuts to
// match the preference. Runs on the UI thread (WhenReady or a settings toggle).
func (a *mirrpaneApp) syncGlobalShortcuts() {
	want := !a.demo && a.prefs.GlobalShortcuts
	if want == a.globalShortcutsOn {
		return
	}
	if !want {
		mygo.GlobalShortcut.UnregisterAll()
		a.globalShortcutsOn = false
		return
	}
	failed := 0
	for _, entry := range globalShortcutEntries {
		entry := entry
		if err := mygo.GlobalShortcut.Register(entry.acc, func() {
			a.dispatchUI(func() {
				if !a.closed.Load() {
					entry.fn(a)
				}
			})
		}); err != nil {
			failed++
			log.Printf("mirrpane: global shortcut %s: %v", entry.acc, err)
		}
	}
	a.globalShortcutsOn = true
	if failed > 0 {
		a.pendingToast = tr("部分全域快捷鍵無法註冊（可能被其他程式占用）")
	}
}

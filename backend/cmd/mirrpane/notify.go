package main

import (
	"log"

	"github.com/egoist/mygo"
)

// windowInBackground reports whether native notifications are appropriate:
// the window exists but the user is not looking at it (hidden to the tray,
// minimized, or another application has focus). In tests there is no window,
// so notifications stay off.
func (a *mirrpaneApp) windowInBackground() bool {
	if a.win == nil || a.win.IsDestroyed() {
		return false
	}
	return !a.win.IsVisible() || a.win.IsMinimized() || !a.win.IsFocused()
}

// notifyDesktop shows a native Windows notification when notifications are
// enabled and the MirrPane window is in the background. Clicks run onClick on
// the UI thread.
func (a *mirrpaneApp) notifyDesktop(id, title, body string, onClick func()) {
	if a.demo || a.closed.Load() || !a.prefs.Notifications || !a.windowInBackground() {
		return
	}
	if body == "" {
		body = title
	}
	n := mygo.NewNotification(mygo.NotificationOptions{
		ID:    id,
		Title: title,
		Body:  body,
	})
	if onClick != nil {
		n.OnClick(func() {
			a.dispatchUI(onClick)
		})
	}
	go func() {
		if err := n.Show(); err != nil {
			log.Printf("mirrpane: notification: %v", err)
		}
	}()
}

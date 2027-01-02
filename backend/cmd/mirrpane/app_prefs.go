package main

import (
	"errors"
	"time"
)

// Only the UI thread enqueues changes. Coalesce slider events while keeping
// any pending disk write or audio update, so the final settings win.
func (a *mirrpaneApp) queuePrefs(change prefChange) {
	if a.closed.Load() {
		return
	}
	select {
	case pending := <-a.prefChanges:
		change.save = change.save || pending.save
		change.audio = change.audio || pending.audio
	default:
	}
	a.prefChanges <- change
}

// prefsSaveDebounce coalesces a burst of preference changes (a slider drag
// sends one per pointer move) into a single disk write. Audio changes are
// still applied to the receiver at once, so a volume drag is not delayed.
const prefsSaveDebounce = 300 * time.Millisecond

func (a *mirrpaneApp) writePreferences() {
	defer a.workers.Done()
	var (
		pending    UIPrefs
		hasPending bool
		timer      *time.Timer
		timerC     <-chan time.Time
	)
	flushSave := func() {
		if !hasPending {
			return
		}
		prefs := pending
		pending, hasPending = UIPrefs{}, false
		if err := prefs.Save(a.installDir); err != nil {
			a.toastAsync(tr("儲存偏好失敗：") + err.Error())
		}
	}
	for {
		select {
		case change, ok := <-a.prefChanges:
			if !ok {
				if timer != nil {
					timer.Stop()
				}
				flushSave()
				return
			}
			// Audio first: the audible change must not wait for disk I/O.
			if change.audio && !a.demo && !a.closed.Load() {
				if err := a.sidecar.SetAudio(&change.prefs.Muted, &change.prefs.Volume); err != nil && !errors.Is(err, ErrNotRunning) {
					a.toastAsync(tr("套用音量失敗：") + err.Error())
				}
			}
			if change.save {
				pending, hasPending = change.prefs, true
				if timer == nil {
					timer = time.NewTimer(prefsSaveDebounce)
					timerC = timer.C
				}
			}
		case <-timerC:
			timer, timerC = nil, nil
			flushSave()
		}
	}
}

// setUILanguage switches the interface language immediately without a
// restart: it updates the active translation table, retitles the open
// windows, rebuilds the tray menu (whose labels are cached by state signature)
// and repaints the window so the current screen re-renders in the new
// language. Runs on the UI thread.
func (a *mirrpaneApp) setUILanguage(lang string) {
	setLanguage(lang)
	a.updateTray()
	if win := a.uiWindow(); win != nil && !win.IsDestroyed() {
		win.SetTitle(mainWindowTitle())
		win.Invalidate()
	}
	if a.cleanWin != nil && !a.cleanWin.IsDestroyed() {
		a.cleanWin.SetTitle(cleanWindowTitle)
	}
	if a.projectorWin != nil && !a.projectorWin.IsDestroyed() {
		a.projectorWin.SetTitle(tr(projectorWindowTitle))
	}
}

func (a *mirrpaneApp) savePrefs(next UIPrefs) {
	next = next.Sanitize()
	if next == a.prefs {
		return
	}
	prevHud := a.prefs.ShowHud
	audio := next.Muted != a.prefs.Muted || next.Volume != a.prefs.Volume
	a.prefs = next
	a.hudVisible.Store(next.ShowHud)
	a.updateCheckOn.Store(next.CheckUpdates)
	a.updateBeta.Store(next.BetaUpdates)
	if !prevHud && next.ShowHud && !a.demo {
		a.sidecar.triggerPoll()
	}
	a.queuePrefs(prefChange{prefs: next, save: true, audio: audio})
}

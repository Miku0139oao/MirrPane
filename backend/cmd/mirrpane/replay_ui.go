package main

import (
	"fmt"
	"path/filepath"

	"github.com/Miku0139oao/MirrPane/backend/internal/recname"
)

// syncReplayEnabled tells the receiver whether to maintain the instant-replay
// ring buffer. Best effort; called when the receiver becomes ready and on toggle.
func (a *mirrpaneApp) syncReplayEnabled() {
	if a.demo || a.closed.Load() {
		return
	}
	enabled := a.prefs.ReplayEnabled
	go func() {
		_ = a.sidecar.SetReplayEnabled(enabled)
	}()
}

// saveReplay saves the last ReplaySeconds of the live stream using the user's
// recording folder, format, quality and file-name template.
func (a *mirrpaneApp) saveReplay() {
	if a.demo {
		a.pendingToast = tr("預覽模式無法儲存即時重播")
		return
	}
	if a.closed.Load() {
		return
	}
	if a.replayBusy {
		a.pendingToast = tr("正在儲存即時重播，請稍候")
		return
	}
	if a.snap.Phase != PhaseLive {
		a.pendingToast = tr("目前沒有進行中的鏡像")
		return
	}
	if !a.prefs.ReplayEnabled {
		a.pendingToast = tr("即時重播緩衝已停用，請先在設定開啟")
		return
	}
	seconds := a.prefs.ReplaySeconds
	if seconds <= 0 {
		seconds = 30
	}
	opt := ReplaySaveOptions{
		Seconds: seconds,
		Dir:     a.prefs.RecordDir,
		Format:  a.recordingFormat(),
		Quality: a.recordingQuality(),
		Name:    recname.SanitizeTemplate(a.prefs.RecordNameTemplate),
	}
	a.replayBusy = true
	a.pendingToast = fmt.Sprintf(tr("正在儲存最近 %d 秒的即時重播…"), seconds)
	go func() {
		res, err := a.sidecar.SaveReplay(opt)
		a.dispatchUI(func() {
			a.replayBusy = false
			if err != nil {
				a.pendingToast = tr("儲存即時重播失敗：") + translateMessage(err.Error())
				return
			}
			name := filepath.Base(res.Path)
			msg := tr("已儲存即時重播：") + name
			if res.Note != "" {
				msg = tr("已儲存即時重播（保留 MKV）：") + name
			}
			a.pendingToastAction = &toastAction{
				msg:    msg,
				label:  tr("開啟資料夾"),
				folder: filepath.Dir(res.Path),
			}
		})
	}()
}

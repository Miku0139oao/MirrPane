package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/recname"
	"github.com/egoist/mygo"
)

// syncRecordQuality tells the receiver the configured recording quality so
// its warm H.264 encoder is pre-opened at that quality; best effort, since
// /api/record/start still carries the quality. UI thread only.
func (a *mirrpaneApp) syncRecordQuality() {
	if a.demo || a.closed.Load() {
		return
	}
	quality := a.prefs.RecordQuality
	go func() {
		_ = a.sidecar.SetRecordQuality(quality)
	}()
}

// recordingState is the receiver's recording state, if it reports one.
func (a *mirrpaneApp) recordingState() *RecordingState {
	if st := a.snap.State; st != nil {
		return st.Recording
	}
	return nil
}

// recordingActive reports whether a recording is in progress.
func (a *mirrpaneApp) recordingActive() bool {
	r := a.recordingState()
	return r != nil && r.Active
}

// recordingConverting reports whether a finished recording is still being
// converted to MP4 in the background.
func (a *mirrpaneApp) recordingConverting() bool {
	r := a.recordingState()
	return r != nil && r.Converting
}

// recordingFormat is the container new recordings are saved in: the user's
// choice from the settings, MP4 by default.
func (a *mirrpaneApp) recordingFormat() string {
	if a.prefs.RecordFormat == "mkv" {
		return "mkv"
	}
	return "mp4"
}

// recordingQuality is the encoder quality target for re-encoded recordings:
// the user's choice from the settings, "high" by default.
func (a *mirrpaneApp) recordingQuality() string {
	switch a.prefs.RecordQuality {
	case "high", "standard", "small":
		return a.prefs.RecordQuality
	default:
		return "high"
	}
}

// recordingNameTemplate is the file name template sent with a new recording:
// the user's template from the settings, or "" for the receiver's default
// MirrPane-{date}-{time}.
func (a *mirrpaneApp) recordingNameTemplate() string {
	return recname.SanitizeTemplate(a.prefs.RecordNameTemplate)
}

// recordingNamePreview renders the template being edited as the next
// recording's file name, with the current source and format.
func (a *mirrpaneApp) recordingNamePreview() string {
	source := "airplay"
	if a.androidLive() {
		source = "android"
	}
	format := a.recordingFormat()
	name := recname.Render(a.recordNameDraft, recname.Values{Time: time.Now(), Source: source, Format: format})
	return name + "." + format
}

// toggleRecording starts a recording, or asks the receiver to finish the one
// in progress. Starting announces the new file here; finishing is announced
// by the snapshot transition that sees the finished record, so a stop caused
// by the stream ending is announced exactly like a manual stop.
func (a *mirrpaneApp) toggleRecording() {
	if a.demo {
		a.pendingToast = tr("預覽模式無法錄影")
		return
	}
	if a.recordingActive() {
		go func() {
			if err := a.sidecar.StopRecording(); err != nil {
				a.toastAsync(tr("停止錄影失敗：") + translateMessage(err.Error()))
			}
		}()
		return
	}
	if a.recordingConverting() {
		a.pendingToast = tr("正在轉換為 MP4，請稍候")
		return
	}
	dir := a.prefs.RecordDir
	format := a.recordingFormat()
	quality := a.recordingQuality()
	name := a.recordingNameTemplate()
	audioOnly := a.prefs.RecordAudioOnly
	forceEncode := a.prefs.RecordForceEncode
	go func() {
		path, err := a.sidecar.StartRecordingWithOptions(RecordStartOptions{
			Dir:         dir,
			Format:      format,
			Quality:     quality,
			Name:        name,
			AudioOnly:   audioOnly,
			ForceEncode: forceEncode,
		})
		if err != nil {
			a.toastAsync(tr("開始錄影失敗：") + translateMessage(err.Error()))
			return
		}
		a.toastAsync(tr("開始錄影：") + filepath.Base(path))
	}()
}

// recordingEndedToast announces a recording that just finished, whether the
// user stopped it, the source ended, or the picture format changed under it.
func (a *mirrpaneApp) recordingEndedToast(r *RecordingState) {
	body, folder := "", ""
	if r.Converting {
		// The receiver was killed before the MP4 conversion finished; the
		// Matroska capture next to the MP4 path is complete and playable.
		name := filepath.Base(mkvPathFor(r.Path))
		if r.Path == "" {
			a.pendingToast = tr("MP4 轉換尚未完成，已保留 MKV 檔")
			a.notifyDesktop("mirrpane-recording", tr("錄影已結束"), a.pendingToast, nil)
			return
		}
		msg := tr("MP4 轉換尚未完成，已保留 ") + name
		a.pendingToastAction = &toastAction{
			msg:    msg,
			label:  tr("開啟資料夾"),
			folder: filepath.Dir(r.Path),
		}
		body, folder = msg, filepath.Dir(r.Path)
	} else {
		hasFile := r.Path != ""
		name := ""
		if hasFile {
			name = filepath.Base(r.Path)
		}
		switch {
		case r.Note != "" && hasFile:
			msg := tr("錄影已結束：") + translateMessage(r.Note) + tr("（已儲存 ") + name + tr("）")
			a.pendingToastAction = &toastAction{
				msg:    msg,
				label:  tr("開啟資料夾"),
				folder: filepath.Dir(r.Path),
			}
			body, folder = msg, filepath.Dir(r.Path)
		case r.Note != "":
			a.pendingToast = tr("錄影已結束：") + translateMessage(r.Note)
			body = a.pendingToast
		case hasFile:
			detail := ""
			if r.ElapsedMs > 0 || r.Bytes > 0 {
				detail = fmt.Sprintf(tr("（%s · %s）"), formatRecordClock(r.ElapsedMs), formatRecordBytes(r.Bytes))
			}
			msg := tr("已儲存錄影：") + name + detail
			a.pendingToastAction = &toastAction{
				msg:    msg,
				label:  tr("開啟資料夾"),
				folder: filepath.Dir(r.Path),
			}
			body, folder = msg, filepath.Dir(r.Path)
		default:
			a.pendingToast = tr("錄影已結束")
			body = a.pendingToast
		}
	}
	var onClick func()
	if folder != "" {
		onClick = func() {
			if err := openFolder(folder); err != nil {
				a.pendingToast = tr("無法開啟資料夾：") + err.Error()
			}
		}
	}
	a.notifyDesktop("mirrpane-recording", tr("錄影已結束"), body, onClick)
}

// mkvPathFor returns the Matroska work file an MP4 recording was captured to:
// the same stem with the .mkv extension, or empty for an empty path.
func mkvPathFor(mp4Path string) string {
	if mp4Path == "" {
		return ""
	}
	return strings.TrimSuffix(mp4Path, filepath.Ext(mp4Path)) + ".mkv"
}

// formatRecordClock renders a recording length as m:ss (h:mm:ss past an hour).
func formatRecordClock(ms int64) string {
	s := ms / 1000
	if s < 0 {
		s = 0
	}
	h := s / 3600
	m := (s % 3600) / 60
	sec := s % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, sec)
	}
	return fmt.Sprintf("%d:%02d", m, sec)
}

// formatRecordBytes renders a recording size compactly in binary units,
// carrying a value that would round up to 1024 of its unit into the next one
// (1048575 bytes is 1.0 MiB, not 1024 KiB).
func formatRecordBytes(n uint64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		if n+(1<<19) >= 1<<30 {
			return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
		}
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		if n+512 >= 1<<20 {
			return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
		}
		return fmt.Sprintf("%.0f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// recordingsDir is where the receiver saves recordings: the folder chosen in
// the settings, or the default recordings folder beside the program.
func (a *mirrpaneApp) recordingsDir() string {
	if dir := sanitizeRecordDir(a.prefs.RecordDir); dir != "" {
		return dir
	}
	return filepath.Join(a.installDir, "recordings")
}

// recordingsDirLabel describes the recordings folder in the settings row.
func (a *mirrpaneApp) recordingsDirLabel() string {
	if dir := sanitizeRecordDir(a.prefs.RecordDir); dir != "" {
		return dir
	}
	return filepath.Join(a.installDir, "recordings") + tr("（預設）")
}

// openRecordings creates the recordings folder first and reports a failure
// to create or open it instead of doing nothing.
func (a *mirrpaneApp) openRecordings() {
	dir := a.recordingsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		a.pendingToast = tr("無法建立錄影資料夾：") + err.Error()
		return
	}
	if err := openFolder(dir); err != nil {
		a.pendingToast = tr("無法開啟錄影資料夾：") + err.Error()
	}
}

// pickFolder shows the system folder picker starting in start and returns the
// chosen folder, or "" when the user cancels. Tests replace it so they never
// open a native dialog.
var pickFolder = func(parent *mygo.Window, title, start string) (string, error) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:      parent,
		Title:       title,
		DefaultPath: start,
		Directory:   true,
	})
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

// chooseRecordingsDir lets the user pick the recordings folder in the native
// folder picker and stores the choice. Cancelling leaves the setting alone.
func (a *mirrpaneApp) chooseRecordingsDir() {
	start := a.recordingsDir()
	// Open the picker inside the current folder. A folder that cannot be
	// created (a disconnected drive, say) is left to the picker, which falls
	// back to its parent.
	_ = os.MkdirAll(start, 0o755)
	dir, err := pickFolder(a.uiWindow(), tr("選擇錄影儲存位置"), start)
	if err != nil {
		a.pendingToast = tr("無法開啟資料夾選擇器：") + err.Error()
		return
	}
	if dir == "" {
		return
	}
	next := a.prefs
	next.RecordDir = sanitizeRecordDir(dir)
	// Picking the default folder stores the empty value, so the default keeps
	// following the program folder.
	if next.RecordDir == filepath.Join(a.installDir, "recordings") {
		next.RecordDir = ""
	}
	if next.RecordDir == a.prefs.RecordDir {
		return
	}
	a.savePrefs(next)
	a.pendingToast = tr("錄影將儲存到：") + a.recordingsDir()
}

// restartConvertWait and shutdownConvertWait bound how long a receiver restart
// or window close waits for a finished MP4 recording to finish converting
// before the receiver is killed. Variables so tests can shorten them.
var (
	restartConvertWait  = 10 * time.Second
	shutdownConvertWait = 3 * time.Second
)

// settleRecording asks the receiver to finish any active recording and waits
// (bounded by wait) for an MP4 conversion already under way, returning the
// receiver's last recording state. A nil result means nothing was recording
// and nothing was converting. A conversion still running when wait expires is
// returned with Converting set; the caller kills the receiver and removes the
// partial file. stop, when not nil, ends the conversion wait early (the app
// is closing).
func (a *mirrpaneApp) settleRecording(wait time.Duration, stop func() bool) *RecordingState {
	var ended *RecordingState
	if a.sidecar.StopRecording() == nil {
		rec, err := a.sidecar.RecordingResult()
		if err != nil || rec == nil {
			return &RecordingState{Note: tr("接收器已重新啟動")}
		}
		ended = rec
	} else {
		// Nothing was recording, but a previous MP4 conversion may still be
		// running and must not be cut off either.
		rec, err := a.sidecar.RecordingResult()
		if err != nil || rec == nil || !rec.Converting {
			return nil
		}
		ended = rec
	}
	if ended.Converting {
		if settled := a.sidecar.waitRecordingSettled(wait, stop); settled != nil {
			ended = settled
		}
	}
	return ended
}

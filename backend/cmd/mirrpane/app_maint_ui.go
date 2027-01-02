package main

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
)

func (a *mirrpaneApp) openLogs() {
	a.logLines = a.sidecar.LogTail(40)
	a.logsScroll = ui.ScrollState{Y: math.MaxFloat32}
	a.showSettings = false
	a.showShortcuts = false
	a.showAndroidText = false
	a.settingsConfirm = ""
	a.settingsDiscardConfirm = false
	a.showLogs = true
}

func (a *mirrpaneApp) screenshotsDir() string {
	return filepath.Join(a.installDir, "screenshots")
}

// ensureScreenshotsDir creates the screenshots folder. A fresh portable
// install ships without it, and Explorer cannot open a path that does not
// exist.
func (a *mirrpaneApp) ensureScreenshotsDir() error {
	return os.MkdirAll(a.screenshotsDir(), 0o755)
}

// openScreenshots creates the screenshots folder first and reports a failure
// to create or open it instead of doing nothing.
func (a *mirrpaneApp) openScreenshots() {
	if err := a.ensureScreenshotsDir(); err != nil {
		a.pendingToast = tr("無法建立截圖資料夾：") + err.Error()
		return
	}
	if err := openFolder(a.screenshotsDir()); err != nil {
		a.pendingToast = tr("無法開啟截圖資料夾：") + err.Error()
	}
}

// openInstallDir opens the program folder and reports a failure.
func (a *mirrpaneApp) openInstallDir() {
	if err := openFolder(a.installDir); err != nil {
		a.pendingToast = tr("無法開啟程式資料夾：") + err.Error()
	}
}

func (a *mirrpaneApp) takeSnapshot() {
	go func() {
		path, err := a.sidecar.TakeSnapshot()
		if err != nil {
			a.toastAsync(tr("截圖失敗：") + translateMessage(err.Error()))
			return
		}
		msg := tr("已儲存截圖：") + filepath.Base(path)
		if copyPNGToClipboard(path) {
			msg = tr("已儲存截圖並複製到剪貼簿：") + filepath.Base(path)
		}
		a.toastActionAsync(msg, tr("開啟資料夾"), filepath.Dir(path))
	}()
}

// copyPNGToClipboard puts the PNG file at path on the system clipboard as an
// image. It reports whether the clipboard accepted it; the saved file stays
// the primary result either way.
func copyPNGToClipboard(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return false
	}
	return mygo.Clipboard.Write(transfer.New(transfer.NewItem(transfer.Bytes(transfer.PNG, data)))) == nil
}

func (a *mirrpaneApp) toastActionAsync(msg, label, folder string) {
	win := a.uiWindow()
	if win == nil || win.IsDestroyed() {
		return
	}
	win.Update(func() {
		a.pendingToastAction = &toastAction{msg: msg, label: label, folder: folder}
	})
}

// failNeedsConfigRepair reports a startup failure caused by a malformed
// config.json or trusted_senders.json, where offering a backup-and-rebuild is
// useful; unrelated failures keep only the retry action.
func failNeedsConfigRepair(msg string) bool {
	return strings.Contains(msg, "config: parse") || strings.Contains(msg, "trust: parse")
}

// repairConfigFiles renames damaged config files aside with a timestamp so no
// data is destroyed, allowing the next receiver start to create fresh files.
// A file counts as damaged when it is not valid JSON or when failure, the
// receiver's startup error, names it: valid JSON can still hold a value of the
// wrong type. Healthy files keep their settings and pairings.
func repairConfigFiles(installDir, failure string) error {
	stamp := time.Now().Format("20060102-150405")
	dir := filepath.Join(installDir, "config")
	for _, file := range []struct{ name, marker string }{
		{"config.json", "config: parse"},
		{"trusted_senders.json", "trust: parse"},
		{"ui_prefs.json", ""},
	} {
		path := filepath.Join(dir, file.name)
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		named := file.marker != "" && strings.Contains(failure, file.marker)
		if !named && json.Valid(data) {
			continue
		}
		backup := path + ".corrupt-" + stamp
		if err := os.Rename(path, backup); err != nil {
			return err
		}
	}
	return nil
}

func (a *mirrpaneApp) buildLogsModal(c *ui.Context) {
	a.modalOverlay(c.Key("logs-panel"), tr("接收器日誌"), &a.showLogs, 860, 560, 20, 13, false, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Icon(c, icons.logs).Width(17).Height(17).TextColor(colAccentText)
			ui.Text(c, tr("接收器日誌")).Font(fontDisplay).FontSize(16.5).Bold().TextColor(colInk)
			ui.Text(c, filepath.Base(a.sidecar.LogPath())).Font(fontMono).FontSize(12.5).
				TextColor(colFaint).SingleLine().Tooltip(a.sidecar.LogPath())
			ui.Spacer(c)
			if softButton(c, "logs-copy", icons.copy, tr("複製全部"), false, func() {
				if len(a.logLines) == 0 {
					a.logLines = a.sidecar.LogTail(40)
				}
				if len(a.logLines) == 0 {
					c.Toast(tr("目前沒有可複製的日誌"))
					return
				}
				// 複製全部 copies the whole recent tail of the log file, not
				// just the lines the dialog happened to load for display.
				text := a.sidecar.LogTailText()
				if text == "" {
					text = strings.Join(a.logLines, "\r\n")
				}
				c.WriteClipboard(text)
				c.Toast(tr("已複製日誌內容"))
			}) {
			}
			if iconButtonQuiet(c, "logs-close", icons.close, tr("關閉 (Esc)"), false, false).Clicked() {
				a.showLogs = false
			}
		})
		// The newest lines are at the bottom: follow the end unless the user
		// scrolled up from it.
		if a.logsScroll.Y >= a.logsScroll.MaxY {
			a.logsScroll.Y = math.MaxFloat32
		}
		ui.Scroll(c).Grow(1).FillWidth().Padding(14).Radius(radiusMenu).
			Background(colWell).Border(1, colHairline).TrackScroll(&a.logsScroll).Children(func() {
			ui.Column(c).FillWidth().Gap(2).Children(func() {
				if len(a.logLines) == 0 {
					ui.Text(c, tr("（目前沒有日誌記錄）")).Font(fontMono).FontSize(12.5).TextColor(colFaint)
				} else {
					for i, line := range a.logLines {
						ui.Text(c.Key(i), line).Font(fontMono).FontSize(12.5).
							TextColor(colMuted)
					}
				}
			})
		})
		ui.Text(c, a.sidecar.LogPath()).Font(fontMono).FontSize(12.5).
			TextColor(colFaint).FillWidth()
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			if softButton(c, "logs-refresh", icons.refresh, tr("重新整理"), false, func() {
				a.logLines = a.sidecar.LogTail(40)
			}) {
			}
			if softButton(c, "logs-open-dir", icons.folder, tr("開啟資料夾"), false, func() {
				if err := openFolder(filepath.Dir(a.sidecar.LogPath())); err != nil {
					a.pendingToast = tr("無法開啟資料夾：") + err.Error()
				}
			}) {
			}
			ui.Spacer(c)
			ui.Textf(c, tr("%d 行"), len(a.logLines)).Font(fontMono).FontSize(12.5).
				TextColor(colFaint).FontFeatures("tnum")
			softButton(c, "logs-done", nil, tr("關閉"), false, func() { a.showLogs = false })
		})
	})
}

package main

import (
	"strconv"
	"strings"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayd"
	"github.com/egoist/mygo/ui"
)

// refreshTrustedSenders loads the receiver's trusted-device list on a worker.
func (a *mirrpaneApp) refreshTrustedSenders() {
	if a.demo {
		a.trustedLoaded = true
		a.trustedSenders = nil
		a.trustedErr = tr("預覽模式無法讀取信任裝置")
		return
	}
	if a.trustedLoading {
		return
	}
	a.trustedLoading = true
	a.trustedErr = ""
	go func() {
		senders, err := a.sidecar.TrustedSenders()
		a.dispatchUI(func() {
			a.trustedLoading = false
			a.trustedLoaded = true
			if err != nil {
				a.trustedErr = tr("讀取已信任裝置失敗：") + translateMessage(err.Error())
				return
			}
			a.trustedSenders = senders
		})
	}()
}

func (a *mirrpaneApp) revokeTrustedSender(fp string) {
	a.trustedConfirmFP = ""
	go func() {
		if err := a.sidecar.RevokeTrustedSender(fp); err != nil {
			a.toastAsync(tr("移除已信任裝置失敗：") + translateMessage(err.Error()))
			return
		}
		a.toastAsync(tr("已移除已信任裝置"))
		a.dispatchUI(a.refreshTrustedSenders)
	}()
}

// friendlyTrustTime formats an RFC3339 last-seen time in local time; malformed
// values are returned clipped.
func friendlyTrustTime(raw string) string {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.Local().Format("2006-01-02 15:04")
	}
	if len(raw) > 16 {
		return raw[:16]
	}
	return raw
}

// runSelfCheck executes the read-only environment check on a worker and
// publishes the report to the System tab.
func (a *mirrpaneApp) runSelfCheck() {
	if a.selfCheckBusy {
		return
	}
	a.selfCheckBusy = true
	dir := a.installDir
	go func() {
		report := airplayd.SelfCheck(airplayd.SelfCheckOptions{InstallDir: dir})
		a.dispatchUI(func() {
			a.selfCheckBusy = false
			a.selfCheckReport = &report
		})
	}()
}

// buildSettingsSystem is the 系統 tab: how the window behaves with the
// notification area, Windows sign-in, and picture rotation, plus the
// picture-only window for OBS Window Capture. Everything here is an instant
// preference, saved as it changes.
func (a *mirrpaneApp) buildSettingsSystem(c *ui.Context) {
	settingsCard(c, func() {
		sectionLabel(c, tr("視窗與啟動"))
		tray := a.prefs.CloseToTray
		if switchRow(c, "set-tray", tr("關閉視窗時縮到系統匣"),
			tr("接收器與錄影會在背景繼續運作；從系統匣圖示可重新開啟視窗或結束程式"), &tray) {
			next := a.prefs
			next.CloseToTray = tray
			a.savePrefs(next)
			a.syncTray()
		}
		startup := a.prefs.LaunchAtStartup
		if switchRow(c, "set-autostart", tr("開機時自動啟動"),
			tr("登入 Windows 後自動啟動鏡屏（設為縮到系統匣時會直接待在系統匣）"), &startup) {
			if a.setLaunchAtStartup(startup) {
				next := a.prefs
				next.LaunchAtStartup = startup
				a.savePrefs(next)
			}
		}
		notify := a.prefs.Notifications
		if switchRow(c, "set-notify", tr("系統通知"),
			tr("視窗不在前景時，以 Windows 通知顯示連線核准、錄影完成、Android 錯誤與新版本"), &notify) {
			next := a.prefs
			next.Notifications = notify
			a.savePrefs(next)
		}
		globals := a.prefs.GlobalShortcuts
		if switchRow(c, "set-global-keys", tr("全域快捷鍵"),
			tr("在其他視窗使用 Ctrl+Alt+R 錄影、Ctrl+Alt+S 截圖、Ctrl+Alt+M 靜音、Ctrl+Alt+O 切換 Android 熄屏、Ctrl+Alt+Shift+R 儲存即時重播"), &globals) {
			next := a.prefs
			next.GlobalShortcuts = globals
			a.savePrefs(next)
			a.syncGlobalShortcuts()
		}
		resize := a.prefs.AutoResizeOnRotate
		if switchRow(c, "set-autoresize", tr("旋轉時自動調整視窗比例"),
			tr("畫面由直式變橫式（或相反）時，視窗寬高跟著對調，並縮到螢幕範圍內"), &resize) {
			next := a.prefs
			next.AutoResizeOnRotate = resize
			a.savePrefs(next)
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("OBS 純畫面視窗"))
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
			label := tr("開啟純畫面視窗")
			if a.cleanWindowOpen() {
				label = tr("關閉純畫面視窗")
			}
			if softButton(c, "sys-clean", icons.display, label, false, a.toggleCleanWindow) {
			}
			ui.Text(c, tr("無邊框、只有畫面的視窗，可在 OBS 以「視窗擷取」擷取（標題：鏡屏 MirrPane 純畫面）；拖曳移動、Esc 關閉。")).
				FontSize(12.5).TextColor(colMuted).Grow(1)
		})
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("投影模式"))
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
			label := tr("開啟投影模式")
			if a.projectorWindowOpen() {
				label = tr("關閉投影模式")
			}
			if softButton(c, "sys-projector", icons.display, label, false, a.toggleProjectorWindow) {
			}
			detail := tr("在次要螢幕以無邊框全螢幕顯示鏡像畫面（只有一個螢幕時使用主螢幕）；Esc 關閉。")
			if a.projectorWindowOpen() && a.projectorDisplayName != "" {
				detail = tr("投影中：") + a.projectorDisplayName + tr("。Esc 關閉投影視窗。")
			}
			ui.Text(c, detail).FontSize(12.5).TextColor(colMuted).Grow(1)
		})
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("已信任裝置"))
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
			label := tr("顯示已信任裝置")
			if a.showTrusted {
				label = tr("隱藏已信任裝置")
			}
			if softButton(c, "sys-trusted-toggle", icons.phone, label, false, func() {
				a.showTrusted = !a.showTrusted
				if a.showTrusted {
					a.refreshTrustedSenders()
				}
			}) {
			}
			if a.showTrusted {
				if softButton(c, "sys-trusted-refresh", icons.refresh, tr("重新整理"), false, a.refreshTrustedSenders) {
				}
			}
			ui.Text(c, tr("可查看已信任的手機名稱與最後連線時間，並只移除其中一台。")).
				FontSize(12.5).TextColor(colMuted).Grow(1)
		})
		if a.showTrusted {
			if a.trustedLoading {
				ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Spinner(c)
					ui.Text(c, tr("正在讀取已信任裝置…")).FontSize(12.5).TextColor(colMuted)
				})
			} else if a.trustedErr != "" {
				ui.Text(c, a.trustedErr).FontSize(12.5).TextColor(colWarn)
			} else if len(a.trustedSenders) == 0 {
				ui.Text(c, tr("目前沒有已信任的裝置。")).FontSize(12.5).TextColor(colMuted)
			}
			for i, s := range a.trustedSenders {
				s := s
				ui.Column(c).FillWidth().Padding(10, 12).Radius(radiusControl).Gap(6).
					Background(colWell).Border(1, colHairline).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
						ui.Column(c).Grow(1).Gap(2).Children(func() {
							name := nonEmpty(s.Label, nonEmpty(s.Model, tr("未命名裝置")))
							ui.Text(c, name).FontSize(13).FontWeight(600).TextColor(colInk).SingleLine()
							meta := shortFingerprint(s.Fingerprint)
							if s.LastSeen != "" {
								meta += tr(" · 最後連線 ") + friendlyTrustTime(s.LastSeen)
							}
							ui.Text(c, meta).Font(fontMono).FontSize(12).TextColor(colFaint).SingleLine().Tooltip(s.Fingerprint)
						})
						if a.trustedConfirmFP == s.Fingerprint {
							softButton(c, "trusted-cancel-"+strconv.Itoa(i), nil, tr("取消"), false, func() { a.trustedConfirmFP = "" })
							softButton(c, "trusted-confirm-"+strconv.Itoa(i), icons.close, tr("確認移除"), true, func() { a.revokeTrustedSender(s.Fingerprint) })
						} else {
							if softButton(c, "trusted-revoke-"+strconv.Itoa(i), icons.close, tr("移除"), true, func() { a.trustedConfirmFP = s.Fingerprint }) {
							}
						}
					})
				})
			}
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("診斷"))
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
			if softButton(c, "set-diag", icons.logs, tr("匯出診斷包"), false, a.exportDiagnostics) {
			}
			if softButton(c, "set-self-check", icons.check, tr("系統檢查"), false, a.runSelfCheck) {
			}
			ui.Text(c, tr("將日誌、環境與硬體狀態整理成 ZIP（不含配對金鑰與密碼），方便回報問題；系統檢查會確認 FFmpeg、硬體編碼器、音訊裝置、adb、虛擬攝影機、OBS 外掛、連接埠與網路介面。")).
				FontSize(12.5).TextColor(colMuted).Grow(1)
		})
		if a.selfCheckBusy {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Spinner(c)
				ui.Text(c, tr("正在執行系統檢查…")).FontSize(12.5).TextColor(colMuted)
			})
		} else if r := a.selfCheckReport; r != nil {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
				ui.Textf(c, tr("系統檢查：%d 正常、%d 警告、%d 失敗、%d 略過"), r.Summary.OK, r.Summary.Warn, r.Summary.Fail, r.Summary.Skip).
					FontSize(12.5).FontWeight(600).TextColor(colInk)
				ui.Spacer(c)
				if softButton(c, "self-check-copy", icons.copy, tr("複製完整報告"), false, func() {
					var b strings.Builder
					airplayd.FormatSelfCheck(&b, *r)
					c.WriteClipboard(b.String())
					c.Toast(tr("已複製系統檢查報告"))
				}) {
				}
			})
			for _, it := range r.Items {
				if it.Status == airplayd.SelfCheckOK {
					continue
				}
				col := colWarn
				label := tr("警告")
				if it.Status == airplayd.SelfCheckFail {
					col, label = colDanger, tr("失敗")
				} else if it.Status == airplayd.SelfCheckSkip {
					col, label = colMuted, tr("略過")
				}
				ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(8).Children(func() {
					ui.Text(c, label).FontSize(12).FontWeight(600).TextColor(col).Width(32).Shrink(0)
					ui.Text(c, translateMessage(it.Name)).FontSize(12.5).TextColor(colInk).Shrink(0)
					ui.Text(c, translateMessage(it.Detail)).FontSize(12).TextColor(colMuted).Grow(1)
				})
			}
		}
	})
}

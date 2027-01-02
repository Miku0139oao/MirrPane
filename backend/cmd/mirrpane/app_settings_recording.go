package main

import (
	"fmt"

	"github.com/egoist/mygo/ui"
)

// settingsDisclosure renders a compact, keyboard-accessible disclosure row
// (built on ui.CollapsibleBase) with a recessed reference panel below it.
func settingsDisclosure(c *ui.Context, key any, label string, open *bool, build func()) {
	ui.Column(c).FillWidth().Children(func() {
		p := ui.CollapsibleBase(c.Key(key), open)
		tr := p.Trigger.AlignSelf(ui.Start).AlignItems(ui.Center).
			MinHeight(28).Padding(4, 10, 4, 6).Gap(6).
			Radius(radiusControl).Label(label)
		h := progress(tr, "hover", tr.Hovered(), fadeMotion)
		fg := colMuted.Mix(colInk, h)
		tr.Background(colInk.Alpha(colHoverA * h)).TextColor(fg)
		if tr.Pressed() {
			tr.Background(colSurfacePr)
		}
		tr.Children(func() {
			ui.Icon(c, icons.chevron).Width(13).Height(13).
				TextColor(colFaint.Mix(colInk, h)).
				Rotate((p.Progress() - 1) * 90)
			ui.Text(c, label).FontSize(12.5).FontWeight(500).TextColor(fg).SingleLine()
		})
		if panel := p.Panel(func() {
			well(c).FillWidth().Padding(14, 16).Gap(10).Children(build)
		}); panel.Valid() {
			panel.FillWidth().Padding(6, 0, 0, 0)
		}
	})
}

// settingLabelWithHelp renders a setting title with a subtle ⓘ icon carrying
// the full explanation as a tooltip.
func settingLabelWithHelp(c *ui.Context, label, detail string) ui.Element {
	return ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
		ui.Text(c, label).FontSize(13.5).FontWeight(500).TextColor(colInk).Tooltip(detail)
		ui.Icon(c, icons.help).Width(13).Height(13).TextColor(colFaint).Tooltip(detail)
	})
}

// buildSettingsRecording is the 錄影與 OBS tab: the recording format, quality
// and folder, then the local FLV stream OBS connects to. Everything here is
// an instant preference, saved as it changes.
func (a *mirrpaneApp) buildSettingsRecording(c *ui.Context) {
	ui.Column(c).FillWidth().Gap(12).Children(func() {
		settingsCard(c, func() {
			sectionLabel(c, tr("錄影"))
			formatIdx := indexOf(allowedRecordFormats, a.prefs.RecordFormat)
			formatDesc := tr("MP4 通用・MKV 無損音訊")
			formatDetail := tr("MP4：通用格式，音訊 AAC；MKV：音訊無損 PCM（Windows 內建播放器不支援，請用 VLC／MPV）")
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
				var descEl ui.Element
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					settingLabelWithHelp(c, tr("格式"), formatDetail)
					descEl = ui.Text(c, formatDesc).FontSize(12.5).TextColor(colMuted).SingleLine().Tooltip(formatDetail)
				})
				if describe(segmentedControl(c, "set-rec-format", &formatIdx, "MP4", "MKV").Label(tr("格式")), descEl).Changed() {
					next := a.prefs
					next.RecordFormat = allowedRecordFormats[formatIdx]
					a.savePrefs(next)
				}
			})
			qualityIdx := indexOf(allowedRecordQualities, a.prefs.RecordQuality)
			qualityDetail := tr("僅影響重編碼（AirPlay 中途開始）的 H.264 品質；Android 與串流前直通錄影保留原始位元流")
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
				settingLabelWithHelp(c, tr("品質"), qualityDetail)
				ui.Spacer(c)
				if segmentedControl(c, "set-rec-quality", &qualityIdx, tr("高"), tr("標準"), tr("精簡")).
					Label(tr("品質")).Description(qualityDetail).Changed() {
					next := a.prefs
					next.RecordQuality = allowedRecordQualities[qualityIdx]
					a.savePrefs(next)
					a.syncRecordQuality()
				}
			})
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				settingRow(c, tr("檔名"),
					tr("支援 {date}、{time}、{source} 等參數"),
					func(d ui.Element) {
						ui.Column(c).Width(236).Gap(4).Children(func() {
							describe(ui.TextInput(c.Key("set-rec-name"), &a.recordNameDraft).
								Font(fontMono).FontSize(12.5).Height(inputHeight).FillWidth().Label(tr("錄影檔名範本")).
								OnChange(func() {
									next := a.prefs
									next.RecordNameTemplate = a.recordNameDraft
									a.savePrefs(next)
								}), d)
							ui.Text(c, tr("預覽：")+a.recordingNamePreview()).FontSize(12).TextColor(colFaint).SingleLine().TruncateMiddle()
						})
					})
				settingsDisclosure(c, "set-rec-name-help", tr("檔名參數說明"), &a.recNameHelpOpen, func() {
					paramRow := func(label, desc string) {
						ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(12).Children(func() {
							ui.Text(c, label).FontSize(12).FontWeight(500).TextColor(colInk).LineHeight(1.5).Width(60).Shrink(0)
							ui.Text(c, desc).FontSize(12).TextColor(colMuted).LineHeight(1.5).Grow(1)
						})
					}
					paramRow(tr("可用參數"), tr("{date}、{time}、{datetime}、{source}、{format}"))
					paramRow(tr("自訂格式"), tr("可加格式，如 {date:yyyy-MM-dd}、{time:HH.mm.ss}（yyyy、yy、MM、dd、HH、mm、ss）"))
					paramRow(tr("大括號"), tr("{{ 與 }} 代表大括號本身"))
				})
			})
			settingRowPath(c, tr("儲存位置"), a.recordingsDirLabel(), func(ui.Element) {
				ui.Row(c).Gap(8).Children(func() {
					if a.prefs.RecordDir != "" {
						if softButton(c, "set-rec-default", nil, tr("恢復預設"), false, func() {
							next := a.prefs
							next.RecordDir = ""
							a.savePrefs(next)
						}) {
						}
					}
					if softButton(c, "set-rec-open", icons.folder, tr("開啟"), false, a.openRecordings) {
					}
					if softButton(c, "set-rec-choose", nil, tr("變更…"), false, a.chooseRecordingsDir) {
					}
				})
			})
			settingsDisclosure(c, "set-rec-advanced", tr("進階錄影選項（自動錄影・純音訊・重新編碼・即時重播）"), &a.recAdvancedOpen, func() {
				autoRec := a.prefs.AutoRecord
				if switchRow(c, "set-auto-rec", tr("連線即自動錄影"),
					tr("AirPlay 或 Android 鏡像連線後自動開始錄影；連線結束時自動停止"), &autoRec) {
					next := a.prefs
					next.AutoRecord = autoRec
					a.savePrefs(next)
				}
				if a.prefs.AutoRecord {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
						ui.Column(c).Grow(1).Gap(2).Children(func() {
							ui.Text(c, tr("最長錄影時間")).FontSize(13.5).FontWeight(500).TextColor(colInk)
							ui.Text(c, tr("超過設定時間會自動停止並儲存")).FontSize(12.5).TextColor(colMuted)
						})
						idx := indexOfInt(autoRecordMaxChoices, a.prefs.AutoRecordMaxMinutes)
						if segmentedControl(c, "set-auto-rec-max", &idx, tr("不限制"), tr("15 分"), tr("30 分"), tr("60 分"), tr("120 分")).
							Label(tr("最長錄影時間")).Changed() {
							next := a.prefs
							next.AutoRecordMaxMinutes = autoRecordMaxChoices[idx]
							a.savePrefs(next)
						}
					})
				}
				audioOnlyRec := a.prefs.RecordAudioOnly
				if switchRow(c, "set-rec-audio-only", tr("只錄聲音（不錄畫面）"),
					tr("影片工作階段也只輸出純音訊的 MP4／MKV；下次錄影生效"), &audioOnlyRec) {
					next := a.prefs
					next.RecordAudioOnly = audioOnlyRec
					a.savePrefs(next)
				}
				forceEncode := a.prefs.RecordForceEncode
				if switchRow(c, "set-rec-force-encode", tr("一律使用錄影品質重新編碼"),
					tr("連 AirPlay 開頭與 Android 直通也重新編碼，讓品質設定生效（較耗 CPU／GPU）；下次錄影生效"), &forceEncode) {
					next := a.prefs
					next.RecordForceEncode = forceEncode
					a.savePrefs(next)
				}
				replayOn := a.prefs.ReplayEnabled
				if switchRow(c, "set-replay-enabled", tr("即時重播緩衝"),
					tr("持續保留最近幾秒的畫面與聲音，按 Ctrl+Shift+R 或下方按鈕立即存檔；AirPlay 會以硬體編碼器持續編碼（較耗電）"), &replayOn) {
					next := a.prefs
					next.ReplayEnabled = replayOn
					a.savePrefs(next)
					a.syncReplayEnabled()
				}
				if a.prefs.ReplayEnabled {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
						ui.Column(c).Grow(1).Gap(2).Children(func() {
							ui.Text(c, tr("重播長度")).FontSize(13.5).FontWeight(500).TextColor(colInk)
							ui.Text(c, tr("儲存最近 N 秒；越長使用越多記憶體")).FontSize(12.5).TextColor(colMuted)
						})
						idx := indexOfInt(replaySecondsChoices, a.prefs.ReplaySeconds)
						if segmentedControl(c, "set-replay-seconds", &idx, tr("15 秒"), tr("30 秒"), tr("60 秒")).
							Label(tr("重播長度")).Changed() {
							next := a.prefs
							next.ReplaySeconds = replaySecondsChoices[idx]
							a.savePrefs(next)
						}
					})
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
						if a.replayBusy {
							ui.Spinner(c)
							ui.Text(c, tr("正在儲存即時重播…")).FontSize(12.5).TextColor(colMuted)
						} else {
							if softButton(c, "set-replay-save", icons.record,
								fmt.Sprintf(tr("儲存最近 %d 秒"), a.prefs.ReplaySeconds), false, a.saveReplay) {
							}
						}
						status := ""
						if st := a.snap.State; st != nil && st.ReplayEnabled {
							switch {
							case a.snap.Phase != PhaseLive:
							case st.ReplayAvailable:
								status = fmt.Sprintf(tr("緩衝中：約 %.0f 秒可用"), st.ReplayBufferedSeconds)
							default:
								status = tr("正在建立重播緩衝…")
							}
						} else if a.snap.Phase == PhaseLive && !a.demo {
							status = tr("接收器未啟用即時重播緩衝")
						}
						if status != "" {
							ui.Text(c, status).FontSize(12.5).TextColor(colMuted)
						}
					})
				}
			})
		}).Padding(14, 18).Gap(12)

		settingsCard(c, func() {
			obsURL, obsClients, obsPlugin := "", 0, false
			mirroring := a.snap.Phase == PhaseLive
			if st := a.snap.State; st != nil {
				obsURL = st.ObsURL
				obsClients = st.ObsClients
				obsPlugin = st.ObsPlugin
				mirroring = mirroring || st.Status == "live"
			}
			obsStatus, obsDot, obsTextCol := tr("OBS 輸出未啟動"), colFaint, colMuted
			obsNote := tr("本機 FLV 串流監聽未啟動，請查看接收器日誌或重啟接收器。")
			switch {
			case a.snap.State == nil && a.snap.Phase == PhaseBooting:
				obsStatus, obsNote = tr("接收器啟動中…"), ""
			case a.snap.State == nil:
				obsStatus, obsNote = tr("接收器未啟動"), tr("接收器就緒後會顯示 OBS 輸出網址。")
			case obsPlugin && mirroring:
				// The plugin path is the low-latency one; report it over the FLV
				// status when both are connected.
				obsDot, obsTextCol = colOK, colOK
				obsStatus = tr("OBS 外掛已連線")
			case obsPlugin:
				obsDot, obsTextCol = colWarn, colMuted
				obsStatus = tr("OBS 外掛已連線・等待鏡像")
			case obsURL == "":
				// Receiver is running but the listener could not start.
			case obsClients > 0 && mirroring:
				obsDot, obsTextCol = colOK, colOK
				if obsClients == 1 {
					obsStatus = tr("OBS 已連線")
				} else {
					obsStatus = fmt.Sprintf(tr("OBS 已連線（%d）"), obsClients)
				}
			case obsClients > 0:
				// OBS connected while nothing is mirrored: the stream is idle.
				obsDot, obsTextCol = colWarn, colMuted
				if obsClients == 1 {
					obsStatus = tr("OBS 已連線・等待鏡像")
				} else {
					obsStatus = fmt.Sprintf(tr("OBS 已連線（%d）・等待鏡像"), obsClients)
				}
			default:
				obsStatus, obsDot, obsTextCol = tr("等待 OBS 連線"), colMuted, colMuted
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				sectionLabel(c, tr("OBS 輸出"))
				ui.Spacer(c)
				statusDot(c, obsDot, 6)
				ui.Text(c, obsStatus).FontSize(12.5).TextColor(obsTextCol).SingleLine()
			})
			if obsURL != "" {
				well(c).Row().FillWidth().MinHeight(40).Padding(4, 6, 4, 10).AlignItems(ui.Center).Gap(10).Children(func() {
					ui.Text(c, obsURL).Font(fontMono).FontSize(13).TextColor(colInk).
						FontFeatures("tnum").Grow(1).SingleLine().TruncateMiddle().Selectable().Tooltip(obsURL)
					softButton(c, "obs-copy-url", icons.copy, tr("複製網址"), false, func() {
						c.WriteClipboard(obsURL)
						c.Toast(tr("已複製 ") + obsURL)
					})
				})
			} else if obsNote != "" {
				ui.Text(c, obsNote).FontSize(12.5).TextColor(colMuted)
			}
			pluginStatus, pluginCol, pluginButton := tr("未安裝"), colMuted, tr("安裝 OBS 外掛")
			if a.obsPluginBusy {
				pluginStatus, pluginCol, pluginButton = tr("處理中…"), colMuted, ""
			} else {
				switch a.obsPluginStatus() {
				case obsPluginInstalled:
					pluginStatus, pluginCol, pluginButton = tr("已安裝"), colOK, tr("重新安裝")
				case obsPluginOutdated:
					pluginStatus, pluginCol, pluginButton = tr("有新版可更新"), colWarn, tr("更新外掛")
				case obsPluginBundledMissing:
					pluginStatus, pluginCol, pluginButton = tr("此建置未隨附外掛檔"), colFaint, ""
				case obsPluginIncompatible:
					pluginStatus, pluginCol, pluginButton = tr("隨附的外掛檔版本不相容"), colWarn, ""
				}
			}
			pluginHint := tr("推薦新增「鏡屏 MirrPane（低延遲）」來源；安裝或更新前請先關閉 OBS。")
			well(c).Row().FillWidth().MinHeight(40).Padding(4, 6, 4, 10).AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
					ui.Text(c, tr("OBS 外掛（低延遲）")).FontSize(13).TextColor(colInk).Tooltip(pluginHint)
					ui.Icon(c, icons.help).Width(13).Height(13).TextColor(colFaint).Tooltip(pluginHint)
				})
				statusDot(c, pluginCol, 6)
				ui.Text(c, pluginStatus).FontSize(12.5).TextColor(pluginCol).SingleLine()
				ui.Spacer(c)
				if pluginButton != "" && !a.obsPluginBusy {
					if softButton(c, "obs-plugin-install", nil, pluginButton, false, func() {
						if a.obsPluginBusy {
							return
						}
						a.obsPluginBusy = true
						bundled := a.obsPluginBundledPath()
						go func() {
							err := installOBSPlugin(bundled)
							a.dispatchUI(func() {
								a.obsPluginBusy = false
								a.invalidateOBSPluginStatus()
								if err != nil {
									a.pendingToast = tr("OBS 外掛安裝失敗：") + err.Error()
									return
								}
								a.pendingToast = tr("已安裝 OBS 外掛，重新啟動 OBS 後在來源新增「鏡屏 MirrPane（低延遲）」")
							})
						}()
					}) {
					}
				}
				if !a.obsPluginBusy {
					if st := a.obsPluginStatus(); st == obsPluginInstalled || st == obsPluginOutdated {
						if softButton(c, "obs-plugin-remove", nil, tr("移除"), true, func() {
							if a.obsPluginBusy {
								return
							}
							a.obsPluginBusy = true
							go func() {
								err := removeOBSPlugin()
								a.dispatchUI(func() {
									a.obsPluginBusy = false
									a.invalidateOBSPluginStatus()
									if err != nil {
										a.pendingToast = tr("移除 OBS 外掛失敗：") + err.Error()
										return
									}
									a.pendingToast = tr("已移除 OBS 外掛")
								})
							}()
						}) {
						}
					}
				}
			})
			cleanWindowDetail := tr("無邊框、只有畫面的視窗，可在 OBS 以「視窗擷取」擷取（標題：鏡屏 MirrPane 純畫面）；拖曳移動、Esc 關閉。")
			settingsDisclosure(c, "obs-help", tr("OBS 設定說明"), &a.obsHelpOpen, func() {
				groupIdx := 0
				helpGroup := func(title string, lines ...string) {
					if groupIdx > 0 {
						ui.Box(c).FillWidth().Height(1).Background(colHairline)
					}
					groupIdx++
					ui.Column(c).FillWidth().Gap(6).Children(func() {
						ui.Text(c, title).FontSize(12.5).FontWeight(600).TextColor(colInk).LineHeight(1.4)
						for _, line := range lines {
							ui.Text(c, line).FontSize(12).TextColor(colMuted).LineHeight(1.55)
						}
					})
				}
				helpGroup(tr("外掛模式（低延遲）"),
					tr("在 OBS 新增「鏡屏 MirrPane（低延遲）」來源後，畫面與聲音直接從共享記憶體讀取，不經編碼、網路或 FFmpeg 分析；使用 D3D11VA 解碼且與 OBS 同一張顯卡時走 GPU 零複製，鏡屏視窗同時顯示畫面也維持零複製（同一張解碼畫面另以下載 NV12 直接供應視窗）；只有不同顯卡或軟體解碼時才改用 CPU 複製。"),
					tr("安裝或更新前請先關閉 OBS；免安裝版 OBS 請改把 DLL 放進 obs-plugins\\64bit。"),
				)
				helpGroup(tr("媒體來源（FLV）"),
					tr("OBS 新增「媒體來源」→ 取消勾選「本機檔案」→ 在「輸入」貼上網址（請先開始鏡像）。"),
					tr("「網路緩衝」請設為 0（大於 0 會讓 OBS 重播分析時讀到的畫面，固定多出約 1 秒延遲）；「FFmpeg 選項」可填 fpsprobesize=0，把開始播放前的分析從約 40 個畫面縮到幾個。"),
					tr("AirPlay 在 OBS 先連上時直接重送開頭關鍵影格，第一張畫面約 0.05 秒就出現，不用等編碼器；OBS 較晚才連上時改由已在背景預先開啟的高品質編碼器補送關鍵影格。播放器收到第一張關鍵影格後的前 48 張畫面都是關鍵影格（涵蓋 OBS 預設 40 個畫面的分析），之後每 0.25 秒一個（軟體編碼器 0.5 秒），只影響中途加入或中斷後的恢復，不會加在已播放的畫面上。Android 為原始 H.264 直通，在這段期間會持續要求手機補送關鍵影格。"),
				)
				helpGroup(tr("純畫面視窗（視窗擷取）"),
					cleanWindowDetail,
					tr("可於「系統」分頁的「OBS 純畫面視窗」開啟。"),
				)
			})
		}).Padding(14, 18).Gap(12)

		settingsCard(c, func() {
			vircamInUse := false
			if st := a.snap.State; st != nil {
				vircamInUse = st.VirtualCamera
			}
			vircamStateNow := a.vircamStatus()
			vircamDet := a.vircamDetectCache
			vircamRegisteredNow := vircamDet.registered
			vircamStatus, vircamDot, vircamCol, vircamAction := tr("未安裝"), colMuted, colMuted, tr("安裝虛擬攝影機")
			switch vircamStateNow {
			case vircamInstalled:
				if vircamDet.machineWide {
					vircamStatus, vircamDot, vircamCol, vircamAction = tr("已安裝"), colOK, colOK, tr("重新安裝虛擬攝影機")
				} else {
					// Only the per-user registration exists: apps that do not
					// read HKCU\Software\Classes (抖音直播伴侶) cannot see it.
					vircamStatus, vircamDot, vircamCol, vircamAction = tr("已安裝（僅目前使用者）"), colWarn, colWarn, tr("安裝到全系統")
				}
			case vircamOutdated:
				vircamStatus, vircamDot, vircamCol, vircamAction = tr("有新版可更新"), colWarn, colWarn, tr("更新虛擬攝影機")
			case vircamBundledMissing:
				vircamStatus, vircamDot, vircamCol, vircamAction = tr("此建置未隨附虛擬攝影機元件"), colFaint, colMuted, ""
			case vircamBundledIncompatible:
				vircamStatus, vircamDot, vircamCol, vircamAction = tr("隨附的虛擬攝影機元件版本不相容"), colWarn, colWarn, ""
			}
			if a.vircamBusy {
				vircamStatus, vircamDot, vircamCol, vircamAction = tr("處理中…"), colMuted, colMuted, ""
			} else if vircamInUse {
				vircamStatus, vircamDot, vircamCol = tr("使用中"), colOK, colOK
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				sectionLabel(c, tr("虛擬攝影機"))
				ui.Spacer(c)
				statusDot(c, vircamDot, 6)
				ui.Text(c, vircamStatus).FontSize(12.5).TextColor(vircamCol).SingleLine()
			})
			vircamHint := tr("安裝後（可能需要重新啟動）在抖音直播伴侶等 DirectShow 應用程式的攝影機來源選擇「鏡屏 MirrPane」；只提供畫面，聲音請用應用程式的系統音來源。")
			well(c).Row().FillWidth().MinHeight(40).Padding(4, 6, 4, 10).AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
					ui.Text(c, tr("虛擬攝影機（其他直播軟體）")).FontSize(13).TextColor(colInk).Tooltip(vircamHint)
					ui.Icon(c, icons.help).Width(13).Height(13).TextColor(colFaint).Tooltip(vircamHint)
				})
				ui.Spacer(c)
				// Offer 移除 whenever any registration exists, including a
				// build whose bundled DLL is missing: otherwise the card could
				// not clear a registration left by an older folder.
				if vircamRegisteredNow && !a.vircamBusy {
					if softButton(c, "vircam-remove", nil, tr("移除"), false, a.startVircamRemove) {
					}
				}
				if vircamAction != "" && !a.vircamBusy {
					if softButton(c, "vircam-install", nil, vircamAction, false, func() {
						a.startVircamInstall()
					}) {
					}
				}
			})
			ui.Text(c, tr("安裝會先要求系統管理員權限寫入全系統（取消時改為只安裝到目前使用者），之後以系統管理員身分執行的應用程式（如抖音直播伴侶）也能選用；64 位元 DirectShow 應用程式可直接選取。只提供畫面，聲音請在應用程式選擇系統音來源。")).
				FontSize(12).TextColor(colFaint).LineHeight(1.5)
		}).Padding(14, 18).Gap(12)

		settingsCard(c, func() {
			var srtURL, srtErr string
			var srtPort, srtClients int
			mirroring := a.snap.Phase == PhaseLive
			if st := a.snap.State; st != nil {
				srtURL, srtPort, srtClients, srtErr = st.SRTURL, st.SRTPort, st.SRTClients, st.SRTError
				mirroring = mirroring || st.Status == "live"
			}
			srtOn := srtPort > 0
			srtStatus, srtDot, srtCol := tr("SRT 輸出未啟用"), colFaint, colMuted
			switch {
			case a.snap.State == nil && a.snap.Phase == PhaseBooting:
				srtStatus = tr("接收器啟動中…")
			case a.snap.State == nil:
				srtStatus = tr("接收器未啟動")
			case srtOn && srtClients > 0 && mirroring:
				srtDot, srtCol = colOK, colOK
				if srtClients == 1 {
					srtStatus = tr("SRT 已連線")
				} else {
					srtStatus = fmt.Sprintf(tr("SRT 已連線（%d）"), srtClients)
				}
			case srtOn && srtClients > 0:
				srtDot, srtCol = colWarn, colMuted
				srtStatus = tr("SRT 已連線・等待鏡像")
			case srtOn:
				srtStatus = tr("等待 SRT 連線")
			case srtErr != "":
				srtDot, srtCol = colWarn, colWarn
				srtStatus = tr("SRT 輸出啟動失敗")
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				sectionLabel(c, tr("SRT 輸出"))
				ui.Spacer(c)
				statusDot(c, srtDot, 6)
				ui.Text(c, srtStatus).FontSize(12.5).TextColor(srtCol).SingleLine()
			})
			want := srtOn
			srtDesc := tr("UDP 47822・未加密，請僅在可信任區網開啟")
			srtDetail := tr("以 MPEG-TS 透過 SRT 監聽（UDP 47822），OBS、VLC 等播放器可用 srt:// 網址連線。監聽所有網路介面且未加密，請只在可信任的區域網路開啟。")
			if a.srtEncrypted {
				srtDesc = tr("UDP 47822・已加密（SRT AES），需輸入密碼連線")
				srtDetail = tr("以 MPEG-TS 透過 SRT 監聽（UDP 47822），已設定密碼加密；播放器連線時需提供相同密碼（passphrase）。")
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
				var descEl ui.Element
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					settingLabelWithHelp(c, tr("啟用 SRT 輸出（實驗性）"), srtDetail)
					descEl = ui.Text(c, srtDesc).FontSize(12.5).TextColor(colMuted).SingleLine().Tooltip(srtDetail)
				})
				if describe(switchControl(c, "set-srt", tr("啟用 SRT 輸出（實驗性）"), &want), descEl).Changed() {
					a.setSRT(want)
				}
			})
			if srtURL != "" {
				well(c).Row().FillWidth().MinHeight(40).Padding(4, 6, 4, 10).AlignItems(ui.Center).Gap(10).Children(func() {
					ui.Text(c, srtURL).Font(fontMono).FontSize(13).TextColor(colInk).
						FontFeatures("tnum").Grow(1).SingleLine().TruncateMiddle().Selectable().Tooltip(srtURL)
					softButton(c, "srt-copy-url", icons.copy, tr("複製網址"), false, func() {
						c.WriteClipboard(srtURL)
						c.Toast(tr("已複製 ") + srtURL)
					})
				})
			} else if srtErr != "" {
				ui.Text(c, tr("SRT 輸出錯誤：")+translateMessage(srtErr)).FontSize(12.5).TextColor(colWarn)
			}
			if a.demo {
				ui.Text(c, tr("預覽模式不連接接收器，無法啟用 SRT 輸出。")).FontSize(12).TextColor(colFaint)
			} else {
				settingsDisclosure(c, "set-srt-options", tr("SRT 進階選項（加密・連線數・介面）"), &a.srtOptionsOpen, func() {
					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Text(c, tr("SRT 密碼（10–80 位元組；留空表示不變）")).FontSize(12.5).TextColor(colInk)
						ui.TextInput(c.Key("srt-pass"), &a.srtPassDraft).Password().
							FillWidth().Font(fontMono).FontSize(12.5).Height(inputHeight).
							Placeholder(tr("留空保留目前密碼；按「清除密碼」停用加密")).
							Label(tr("SRT 密碼"))
					})
					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Text(c, tr("最多連線數")).FontSize(12.5).TextColor(colInk)
						idx := indexOfInt(srtClientChoices, a.srtMaxChoice)
						if segmentedControl(c, "srt-max-clients", &idx, tr("無限制"), "4", "8", "16").Label(tr("SRT 最多連線數")).Changed() {
							a.srtMaxChoice = srtClientChoices[idx]
						}
					})
					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Text(c, tr("綁定介面 IP（留空表示所有介面）")).FontSize(12.5).TextColor(colInk)
						ui.TextInput(c.Key("srt-bind"), &a.srtBindDraft).Font(fontMono).FontSize(12.5).Height(inputHeight).
							FillWidth().Placeholder(tr("例如 192.168.1.10")).Label(tr("SRT 綁定介面 IP"))
					})
					ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
						if primaryActionButton(c, "srt-apply-options", icons.check, tr("套用 SRT 選項"), a.srtOptionBusy) {
							a.applySRTOptions(false)
						}
						if a.srtEncrypted {
							if softButton(c, "srt-clear-pass", icons.close, tr("清除密碼（停用加密）"), true, func() {
								a.applySRTOptions(true)
							}) {
							}
						}
						ui.Text(c, tr("變更後會重新啟動 SRT 監聽；密碼以 DPAPI 保護存放，不會顯示在日誌或狀態中。")).
							FontSize(12).TextColor(colMuted).Grow(1)
					})
				})
			}
		}).Padding(14, 18).Gap(12)
	})
}

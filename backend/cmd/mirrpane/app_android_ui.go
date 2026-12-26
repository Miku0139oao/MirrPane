package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
)

// buildAndroidPushBadge shows the transfer in progress over the live picture:
// the files being sent and, when the receiver reports it, how many of the
// batch are on the phone already.
func (a *mirrpaneApp) buildAndroidPushBadge(c *ui.Context, st *ReceiverState) {
	var total, done int
	if st != nil && st.Android != nil {
		total, done = st.Android.PushTotal, st.Android.PushDone
	}
	if done > total {
		done = total
	}
	ui.Column(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().IgnoreInput(true).ZIndex(66).
		Children(func() {
			ui.Column(c).Width(360).Padding(20, 24).Gap(10).Radius(radiusCard).
				Background(colOverlayBg).Border(1, colModalBorder).
				Shadow(0, 18, 44, 0, colShadow).AlignItems(ui.Center).Children(func() {
				ui.Spinner(c)
				ui.Text(c, tr("正在傳送到手機…")).Font(fontDisplay).FontSize(17).Bold().TextColor(colInk)
				if names := androidFileList(a.androidPushNames); names != "" {
					ui.Text(c, names).FontSize(12.5).TextColor(colMuted).
						TextAlign(ui.Center).SingleLine().TruncateMiddle().MaxWidth(320)
				}
				progress := tr("檔案會存到手機的 Download 資料夾；.apk 會直接安裝")
				if total > 0 {
					progress = fmt.Sprintf(tr("已傳送 %d／%d 個檔案"), done, total)
				}
				ui.Text(c, progress).FontSize(12.5).TextColor(colMuted).FontFeatures("tnum")
			})
		})
}

// androidPushToast summarizes a file drop transfer for the toast.
func androidPushToast(res AndroidPushResult) string {
	installed := map[string]bool{}
	for _, name := range res.Installed {
		installed[name] = true
	}
	var pushed []string
	for _, name := range res.Pushed {
		if !installed[name] {
			pushed = append(pushed, name)
		}
	}
	renamedSuffix := ""
	if len(res.Renamed) > 0 {
		r := res.Renamed[0]
		renamedSuffix = fmt.Sprintf(tr("（同名檔案已改名：%s → %s"), r.From, r.To)
		if len(res.Renamed) > 1 {
			renamedSuffix += fmt.Sprintf(tr(" 等 %d 個"), len(res.Renamed))
		}
		renamedSuffix += tr("）")
	}
	successSummary := func() string {
		switch {
		case len(res.Installed) > 0 && len(pushed) > 0:
			return tr("已安裝 APK：") + androidFileList(res.Installed) + tr("；已傳送到手機的 Download 資料夾：") + androidFileList(pushed)
		case len(res.Installed) > 0:
			return tr("已安裝 APK：") + androidFileList(res.Installed)
		default:
			return tr("已傳送到手機的 Download 資料夾：") + androidFileList(res.Pushed)
		}
	}
	successCount := len(res.Installed) + len(pushed)
	switch {
	case successCount == 0 && len(res.Failed) == 0:
		return tr("沒有可傳送的檔案") + renamedSuffix
	case len(res.Failed) == 0:
		return successSummary() + renamedSuffix
	case successCount == 0:
		f := res.Failed[0]
		return fmt.Sprintf(tr("傳送檔案失敗：%s（%s）%s"), filepath.Base(f.Path), translateMessage(f.Error), renamedSuffix)
	default:
		f := res.Failed[0]
		if len(res.Installed) == 0 && len(res.Renamed) == 0 {
			return fmt.Sprintf(tr("已傳送 %d 個檔案到手機；%d 個失敗（%s：%s）"), len(res.Pushed), len(res.Failed), filepath.Base(f.Path), translateMessage(f.Error))
		}
		return fmt.Sprintf(tr("%s；%d 個失敗（%s：%s）%s"), successSummary(), len(res.Failed), filepath.Base(f.Path), translateMessage(f.Error), renamedSuffix)
	}
}

// androidFileList names up to three files, then counts the rest.
func androidFileList(names []string) string {
	if len(names) <= 3 {
		return strings.Join(names, tr("、"))
	}
	return strings.Join(names[:3], tr("、")) + fmt.Sprintf(tr(" 等 %d 個檔案"), len(names))
}

// buildAndroidModal lists adb devices and starts a scrcpy session: USB
// devices, and wireless debugging split into first-time pairing and an
// already-paired connection.
func (a *mirrpaneApp) buildAndroidModal(c *ui.Context) {
	a.modalOverlay(c.Key("android-panel"), tr("Android 裝置"), &a.showAndroid, 640, 0, 20, 13, false, func() {
		st := a.androidState()
		active := a.androidActive()
		// Keep the USB and wireless lists current while the dialog is open:
		// the receiver's own state poll does not include adb's device list,
		// so plugging in a phone or allowing USB debugging would otherwise
		// stay invisible until the refresh button is pressed. Poll quickly for
		// the first ten seconds, then back off; pause while minimized/hidden.
		windowHidden := a.win != nil && !a.win.IsDestroyed() && (!a.win.IsVisible() || a.win.IsMinimized())
		if !active && !a.androidLoading && !a.androidBGLoading && !windowHidden {
			poll := 8 * time.Second
			if a.androidPollFastUntil.IsZero() || c.Now().Before(a.androidPollFastUntil) {
				poll = 2 * time.Second
			}
			switch {
			case a.androidPolledAt.IsZero():
				a.androidPolledAt = c.Now()
				if a.androidPollFastUntil.IsZero() {
					a.androidPollFastUntil = c.Now().Add(10 * time.Second)
				}
				c.After(poll)
			case c.Now().Sub(a.androidPolledAt) >= poll:
				a.androidPolledAt = c.Now()
				a.refreshAndroidDevicesQuiet()
			default:
				c.After(poll - c.Now().Sub(a.androidPolledAt) + time.Millisecond)
			}
		}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Icon(c, icons.phone).Width(17).Height(17).TextColor(colAccentText)
			ui.Text(c, tr("Android 裝置")).Font(fontDisplay).FontSize(16.5).Bold().TextColor(colInk)
			ui.Text(c, "ADB").Font(fontMono).FontSize(12.5).TextColor(colFaint)
			ui.Spacer(c)
			if !active {
				if iconButtonQuiet(c, "android-refresh", icons.refresh, tr("重新整理裝置"), a.androidLoading, false).Clicked() {
					a.androidPollFastUntil = c.Now().Add(10 * time.Second)
					a.androidPolledAt = c.Now()
					a.refreshAndroidDevices()
				}
			}
			if iconButtonQuiet(c, "android-close", icons.close, tr("關閉 (Esc)"), false, false).Clicked() {
				a.showAndroid = false
			}
		})

		ui.Scroll(c).Grow(1).FillWidth().Children(func() {
			ui.Column(c).FillWidth().Gap(13).Children(func() {
				if active {
					well(c).FillWidth().Padding(14).Gap(10).Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(9).Children(func() {
							if st != nil && st.Phase == "live" {
								statusDot(c, colOK, 8)
								ui.Text(c, tr("已連線")).FontSize(13).Bold().TextColor(colOK)
							} else {
								ui.Spinner(c)
								ui.Text(c, tr("正在啟動 scrcpy 伺服器…")).FontSize(13).Bold().TextColor(colAccentText)
							}
							ui.Spacer(c)
							if st != nil && st.Phase == "live" {
								ui.Textf(c, "%d × %d", st.Width, st.Height).Font(fontMono).
									FontSize(12.5).TextColor(colFaint).FontFeatures("tnum")
							}
						})
						device := ""
						if st != nil {
							device = nonEmpty(st.Device, nonEmpty(st.Model, st.Serial))
						}
						ui.Text(c, nonEmpty(device, tr("Android 裝置"))).Font(fontDisplay).FontSize(16).Bold().TextColor(colInk)
						ui.Text(c, tr("畫面會顯示在 MirrPane 視窗中；滑鼠與鍵盤會直接操作裝置。")).
							FontSize(12.5).TextColor(colMuted)
						ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
							softButton(c, "android-stop", icons.power, tr("中斷連線"), true, a.disconnectAndroid)
						})
					})
					return
				}

				if a.androidConnectErr != "" {
					ui.Column(c).FillWidth().Padding(10, 13).Radius(radiusControl).Gap(8).
						Background(colDanger.Alpha(0.10)).Border(1, colDanger.Alpha(0.30)).Children(func() {
						ui.Row(c).FillWidth().Gap(9).AlignItems(ui.Center).Children(func() {
							ui.Icon(c, icons.alert).Width(16).Height(16).TextColor(colDanger)
							ui.Text(c, tr("Android 連線失敗：")+a.androidConnectErr).FontSize(12.5).TextColor(colDanger).Grow(1)
						})
						if a.androidConnectSerial != "" {
							ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
								if softButton(c, "android-retry", icons.refresh, tr("重試"), false, func() {
									if a.androidConnectWireless {
										a.connectAndroidWireless()
									} else {
										a.connectAndroid(a.androidConnectSerial)
									}
								}) {
								}
							})
						}
					})
				}
				adbMissing := adbMissingError(a.androidErr)
				if a.androidErr != "" {
					ui.Column(c).FillWidth().Padding(10, 13).Radius(radiusControl).Gap(8).
						Background(colWarn.Alpha(0.10)).Border(1, colWarn.Alpha(0.30)).Children(func() {
						ui.Row(c).FillWidth().Gap(9).AlignItems(ui.Center).Children(func() {
							ui.Icon(c, icons.alert).Width(16).Height(16).TextColor(colWarn)
							ui.Text(c, a.androidErr).FontSize(12.5).TextColor(colWarn).Grow(1)
						})
						if adbMissing {
							if a.adbInstallBusy {
								ui.Row(c).FillWidth().Gap(9).AlignItems(ui.Center).Children(func() {
									ui.Spinner(c)
									label := tr("正在下載並安裝 adb…")
									if a.adbInstallPct >= 0 {
										label = fmt.Sprintf(tr("正在下載並安裝 adb… %d%%"), a.adbInstallPct)
									}
									ui.Text(c, label).FontSize(12.5).TextColor(colInk)
								})
							} else {
								ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
									if softButton(c, "android-install-adb", icons.external, tr("一鍵下載並安裝 adb"), false, a.installADB) {
									}
									ui.Text(c, tr("從 Google 下載 platform-tools、驗證校驗碼後安裝到程式資料夾的 platform-tools（約 8 MB）。")).
										FontSize(12).TextColor(colMuted).Grow(1)
								})
							}
							const cmd = "winget install --id Google.PlatformTools -e"
							ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
								ui.Text(c, cmd).Font(fontMono).FontSize(12.5).TextColor(colInk).Grow(1)
								softButton(c, "android-copy-adb", icons.copy, tr("複製安裝指令"), false, func() {
									c.WriteClipboard(cmd)
									c.Toast(tr("已複製安裝指令"))
								})
							})
						}
					})
				}

				sectionLabel(c, tr("USB 裝置"))
				well(c).FillWidth().Padding(14).Gap(10).Children(func() {
					sectionLabel(c, tr("鏡像品質（下次連線生效）"))
					sizeIdx := 0
					for i, v := range allowedAndroidMaxSizes {
						if v == a.prefs.AndroidMaxSize {
							sizeIdx = i
						}
					}
					if segmentedControl(c, "android-quality-size", &sizeIdx, tr("原生解析度"), "1080p", "720p").
						Label(tr("Android 鏡像解析度")).Changed() {
						next := a.prefs
						next.AndroidMaxSize = allowedAndroidMaxSizes[sizeIdx]
						a.savePrefs(next)
					}
					fpsIdx := 0
					for i, v := range allowedAndroidMaxFPS {
						if v == a.prefs.AndroidMaxFPS {
							fpsIdx = i
						}
					}
					if segmentedControl(c, "android-quality-fps", &fpsIdx, tr("自動 FPS"), tr("最高 60"), tr("最高 30")).
						Label(tr("Android 鏡像影格率")).Changed() {
						next := a.prefs
						next.AndroidMaxFPS = allowedAndroidMaxFPS[fpsIdx]
						a.savePrefs(next)
					}
					bitIdx := 0
					for i, v := range allowedAndroidBitRates {
						if v == a.prefs.AndroidBitRate {
							bitIdx = i
						}
					}
					if segmentedControl(c, "android-quality-bitrate", &bitIdx, tr("預設位元率"), "8 Mbps", "4 Mbps", "2 Mbps").
						Label(tr("Android 鏡像位元率")).Changed() {
						next := a.prefs
						next.AndroidBitRate = allowedAndroidBitRates[bitIdx]
						a.savePrefs(next)
					}
					ui.Text(c, tr("降低解析度、FPS 或位元率可減少無線鏡像的頻寬與延遲；Android 錄影直通時會沿用此品質。")).
						FontSize(12).TextColor(colMuted)
					autoReconnect := a.prefs.AndroidAutoReconnect
					if switchRow(c, "android-auto-reconnect", tr("自動重新連線上次的 Android 裝置"),
						tr("USB 或無線偵錯裝置重新出現時自動連線（手動中斷後不重試；需先成功連線過一次）"), &autoReconnect) {
						next := a.prefs
						next.AndroidAutoReconnect = autoReconnect
						a.savePrefs(next)
						a.syncAndroidAutoReconnect()
					}
				})
				ui.Scroll(c).MaxHeight(220).FillWidth().Children(func() {
					ui.Column(c).FillWidth().Gap(7).Children(func() {
						if len(a.androidDevices) == 0 {
							if a.androidLoading {
								ui.Row(c).AlignItems(ui.Center).Gap(9).Children(func() {
									ui.Spinner(c)
									ui.Text(c, tr("正在偵測裝置…")).FontSize(12.5).TextColor(colMuted)
								})
							} else {
								ui.Text(c, tr("尚未偵測到裝置。請以 USB 連接手機，並在開發人員選項開啟「USB 偵錯」。")).
									FontSize(12.5).TextColor(colMuted)
							}
						}
						for _, dev := range a.androidDevices {
							dev := dev
							label, color := androidDeviceLabel(dev.State)
							ui.Row(c).FillWidth().Padding(10, 13).Radius(radiusControl).Gap(11).
								Background(colWell).Border(1, colHairline).AlignItems(ui.Center).Children(func() {
								ui.Icon(c, icons.phone).Width(16).Height(16).TextColor(colMuted)
								ui.Column(c).Grow(1).Gap(1).Children(func() {
									model := nonEmpty(dev.Model, dev.Serial)
									ui.Text(c, model).FontSize(13).FontWeight(600).TextColor(colInk).SingleLine()
									ui.Text(c, dev.Serial).Font(fontMono).FontSize(12.5).
										TextColor(colFaint).FontFeatures("tnum").SingleLine()
								})
								pill(c, label, color)
								btn := pressable(ui.ButtonBase(c.Key("android-connect-"+dev.Serial)).
									Padding(6, 13).Radius(radiusControl), 0.96)
								h := progress(btn, "hover", btn.Hovered() && dev.State == "device", fadeMotion)
								btn.Background(colCardBg.Mix(colSurfaceHi, h)).Border(1, colBorder).
									TextColor(colorIf(dev.State == "device", colInk, colFaint))
								// DimDisabled(false): the explicit colFaint is the disabled
								// ink; mygo's half-opacity fade would halve it.
								btn.Disabled(dev.State != "device").DimDisabled(false)
								btn.Children(func() {
									ui.Text(c, tr("連線")).FontSize(12.5).FontWeight(500)
								})
								if btn.Clicked() && dev.State == "device" {
									a.connectAndroid(dev.Serial)
								}
							})
						}
					})
				})

				well(c).FillWidth().Padding(14).Gap(10).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
						sectionLabel(c, tr("無線偵錯"))
						ui.Spacer(c)
						segmentedControl(c, "android-wireless-mode", &a.androidWirelessTab, tr("首次配對"), tr("已配對連線")).
							Label(tr("無線偵錯方式"))
					})
					if a.androidWirelessTab == 0 {
						ui.Text(c, tr("在手機「開發人員選項 → 無線偵錯 → 使用配對碼配對裝置」取得配對埠與 6 位數配對碼，成功後會自動連線。")).
							FontSize(12.5).TextColor(colMuted)
						ui.Row(c).FillWidth().Gap(8).Children(func() {
							ui.TextInput(c.Key("android-addr"), &a.androidAddress).
								Placeholder(tr("配對 IP:連接埠（例 192.168.1.50:37235）")).Font(fontMono).FontSize(12.5).Grow(1).Label(tr("Android 配對位址")).
								OnSubmit(a.pairAndroidWireless)
							ui.TextInput(c.Key("android-code"), &a.androidPairCode).
								Placeholder(tr("6 位配對碼")).Width(124).Label(tr("配對碼")).
								OnSubmit(a.pairAndroidWireless)
						})
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.End).Gap(10).Children(func() {
							if a.androidActionBusy != "" {
								ui.Spinner(c)
								ui.Text(c, a.androidActionBusy).FontSize(12.5).TextColor(colMuted)
							}
							if primaryActionButton(c, "android-pair", icons.check, tr("配對並自動連線"), adbMissing || a.androidActionBusy != "") {
								a.pairAndroidWireless()
							}
						})
					} else {
						ui.Text(c, tr("已配對過的手機：在手機「無線偵錯」主頁查看目前的 IP:連接埠（重開無線偵錯後埠號會改變）。")).
							FontSize(12.5).TextColor(colMuted)
						ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
							ui.TextInput(c.Key("android-addr"), &a.androidAddress).
								Placeholder(tr("連線 IP:連接埠（例 192.168.1.50:5555）")).Font(fontMono).FontSize(12.5).Grow(1).Label(tr("Android 連線位址")).
								OnSubmit(a.connectAndroidWireless)
							if a.androidActionBusy != "" {
								ui.Spinner(c)
								ui.Text(c, a.androidActionBusy).FontSize(12.5).TextColor(colMuted)
							}
							if primaryActionButton(c, "android-wireless", icons.phone, tr("無線連線"), adbMissing || a.androidActionBusy != "") {
								a.connectAndroidWireless()
							}
						})
					}
					if len(a.androidMdns) > 0 {
						ui.Column(c).FillWidth().Gap(5).Children(func() {
							ui.Text(c, tr("已發現的無線偵錯服務（點選自動切換模式並填入位址）")).
								FontSize(12.5).TextColor(colFaint)
							for i, svc := range a.androidMdns {
								if i >= 6 {
									break
								}
								svc := svc
								label, ic := tr("連線服務"), icons.phone
								modeTab := 1
								if svc.Type == mdnsPairingType {
									label, ic = tr("配對服務"), icons.check
									modeTab = 0
								}
								row := pressable(ui.ButtonBase(c.Key("android-mdns-"+svc.Name+"\x00"+svc.Type+"\x00"+svc.Address)).
									FillWidth().Padding(6, 10).Radius(radiusControl).Gap(8).
									AlignItems(ui.Center), 0.98)
								h := progress(row, "hover", row.Hovered(), fadeMotion)
								row.Background(colCardBg.Mix(colSurfaceHi, h)).Border(1, colHairline).TextColor(colMuted)
								row.Children(func() {
									ui.Icon(c, ic).Width(13).Height(13).TextColor(colFaint)
									ui.Text(c, label).FontSize(12.5).TextColor(colFaint).SingleLine()
									ui.Text(c, svc.Address).Font(fontMono).FontSize(12.5).
										FontFeatures("tnum").TextColor(colInk).Grow(1).SingleLine()
									ui.Text(c, tr("填入")).FontSize(12.5).TextColor(colAccentText)
								})
								if row.Clicked() {
									// An explicit pick is the user's choice; later
									// refreshes must not overwrite it.
									a.androidAddress = svc.Address
									a.androidAddressAuto = ""
									a.androidWirelessTab = modeTab
								}
							}
						})
					}
				})
			})
		})
	})
}

// modalOverlay draws a centred modal panel above the app and runs fn inside
// it. Context.Size and element positions both use logical pixels. A height of
// zero lets the panel size itself to its content, up to the window height.
// buildAndroidTextModal is the small composer for sending text to the Android
// device's currently focused field. Short ASCII text is injected as key events;
// other text is sent through the device clipboard with paste=true.
func (a *mirrpaneApp) buildAndroidTextModal(c *ui.Context) {
	a.modalOverlay(c.Key("android-text-panel"), tr("輸入文字到 Android"), &a.showAndroidText, 480, 0, 20, 13, false, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Icon(c, icons.keyboard).Width(17).Height(17).TextColor(colAccentText)
			ui.Text(c, tr("輸入文字到 Android")).Font(fontDisplay).FontSize(16.5).Bold().TextColor(colInk)
			ui.Spacer(c)
			if iconButtonQuiet(c, "android-text-close", icons.close, tr("關閉 (Esc)"), false, false).Clicked() {
				a.showAndroidText = false
			}
		})
		if !a.androidLive() {
			ui.Text(c, tr("Android 鏡像連線後才能傳送文字。")).FontSize(12.5).TextColor(colMuted)
			return
		}
		input := ui.TextInput(c.Key("android-text-input"), &a.androidTextDraft).
			FillWidth().Label(tr("要送到 Android 的文字")).
			Placeholder(tr("輸入文字後按 Enter 送出")).
			OnSubmit(a.submitAndroidText)
		input.AutoFocus()
		ui.Text(c, tr("英數字短文字會直接輸入；中文或較長的文字會經手機剪貼簿貼上到目前欄位。")).
			FontSize(12).TextColor(colMuted)
		ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
			softButton(c, "android-text-cancel", nil, tr("取消"), false, func() { a.showAndroidText = false })
			primaryButton(c, "android-text-send", icons.check, tr("送出"), a.submitAndroidText)
		})
	})
}

func (a *mirrpaneApp) submitAndroidText() {
	text := a.androidTextDraft
	if text == "" {
		a.pendingToast = tr("請輸入要送到 Android 的文字")
		return
	}
	if !a.androidLive() {
		a.pendingToast = tr("Android 鏡像未連線")
		return
	}
	a.showAndroidText = false
	a.androidTextDraft = ""
	a.sendAndroidText(text)
}

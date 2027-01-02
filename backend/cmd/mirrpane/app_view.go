package main

import (
	"fmt"
	"math"
	"strings"

	"github.com/egoist/mygo/ui"
)

func (a *mirrpaneApp) view(c *ui.Context) {
	if a.closed.Load() {
		return
	}
	c.SetTheme(a.theme)

	if a.pendingToast != "" {
		c.Toast(translateMessage(a.pendingToast))
		a.pendingToast = ""
	}
	if a.pendingAnnounce != "" {
		c.Announce(translateMessage(a.pendingAnnounce))
		a.pendingAnnounce = ""
	}
	if ta := a.pendingToastAction; ta != nil {
		a.pendingToastAction = nil
		folder := ta.folder
		c.ToastAction(translateMessage(ta.msg), tr(ta.label), func() {
			if err := openFolder(folder); err != nil {
				a.pendingToast = tr("無法開啟資料夾：") + err.Error()
			}
		})
	}

	// Global keyboard shortcuts. Modifier shortcuts are checked first; the
	// single-letter ones are skipped while a text field has focus.
	//
	// MyGo only sets ShortcutRepeated when Shortcut consumes the key, so the
	// repeat check has to follow each match. Checking it once before the
	// matches let every auto-repeat frame run the action again.
	if shortcut(c, 0, ui.KeyF11) {
		a.toggleFullScreen()
	}
	modalOpen := a.showSettings || a.showLogs || a.showAndroid || a.showAndroidText || a.showShortcuts
	if !modalOpen {
		if shortcut(c, 0, ui.KeyF1) || (!c.FocusTakesText() && shortcut(c, ui.Shift, ui.KeySlash)) {
			a.openShortcuts()
		}
		if shortcut(c, 0, ui.KeyEscape) {
			a.handleEscapeShortcut(c)
		}
		// F10 only acts where the live toolbar can actually be built; the
		// interrupted screen hides the bar and carries its own actions, so a
		// press there must not queue a focus that lands on a later frame.
		if shortcut(c, 0, ui.KeyF10) && a.snap.Phase == PhaseLive {
			a.showLiveBar()
			a.focusLiveBar = true
		}
		if shortcut(c, 0, ui.KeyF2) && a.androidLive() {
			a.showAndroidText = true
			a.androidTextDraft = ""
		}
		if shortcut(c, ui.Ctrl, ui.KeyD) && a.streaming() {
			a.disconnect()
		}
		if shortcut(c, ui.Ctrl, ui.KeyO) && a.androidLive() {
			a.toggleAndroidDisplay()
		}
	}
	if shortcut(c, ui.Ctrl, ui.KeyT) {
		a.toggleAlwaysOnTop()
		if a.alwaysOnTop {
			a.pendingToast = tr("視窗已置頂")
		} else {
			a.pendingToast = tr("已取消視窗置頂")
		}
	}
	if shortcut(c, ui.Ctrl, ui.KeyL) {
		a.openLogs()
	}
	if shortcut(c, ui.Ctrl, ui.KeyComma) {
		a.openSettings()
	}
	if shortcut(c, ui.Ctrl, ui.KeyK) {
		// Alias for Ctrl+, because an active IME can swallow punctuation
		// chords before the app sees them.
		a.openSettings()
	}
	if shortcut(c, ui.Ctrl, ui.KeyS) && a.streaming() && !audioOnly(a.snap.State) {
		a.takeSnapshot()
	}
	if shortcut(c, ui.Ctrl, ui.KeyR) && a.snap.Phase == PhaseLive {
		a.toggleRecording()
	}
	if shortcut(c, ui.Ctrl|ui.Shift, ui.KeyR) && a.snap.Phase == PhaseLive {
		a.saveReplay()
	}
	if !modalOpen && !c.FocusTakesText() && a.streaming() {
		// Picture-only shortcuts stay off for an audio-only session: there is
		// no picture to rotate or fill, and persisting the change would
		// silently transform the next video session.
		if !audioOnly(a.snap.State) {
			if shortcut(c, 0, ui.KeyR) {
				a.rotateRight()
			}
			if shortcut(c, 0, ui.KeyH) {
				a.toggleFlip()
			}
			if shortcut(c, 0, ui.KeyZ) {
				a.toggleFill()
			}
		}
		if shortcut(c, 0, ui.KeyM) {
			a.toggleMute()
		}
		if shortcut(c, 0, ui.KeyI) {
			a.toggleHud()
		}
		if shortcut(c, 0, ui.KeyB) && a.snap.Phase == PhaseLive {
			a.toggleLiveBar()
		}
	}
	if a.androidLive() && !modalOpen && !a.barFocused && !a.barKeyboardHold && !a.displayMenuOpen && !a.moreMenuOpen && !c.FocusTakesText() {
		if shortcut(c, ui.Ctrl|ui.Shift, ui.KeyV) {
			if text := c.ReadClipboard(); text != "" {
				a.sendAndroidText(text)
			} else {
				a.pendingToast = tr("剪貼簿沒有可貼上的文字")
			}
		} else {
			a.forwardAndroidKeys(c)
		}
	} else {
		a.releaseAndroidKeys()
	}

	root := ui.Box(c).Fill().Background(colGround)
	// mygo reports punctuation keys as KeyUnknown while Ctrl is held, so the
	// settings shortcut is also matched by the physical key code.
	root.ObserveInput(func(ev ui.InputEvent) {
		switch ev.Kind {
		case ui.InputKeyDown, ui.InputKeyUp:
			a.lastInputWasKey = true
		case ui.InputPointerDown, ui.InputPointerMove, ui.InputPointerUp:
			a.lastInputWasKey = false
		}
		if ev.Kind == ui.InputKeyDown && !ev.Repeat && ev.Mods&ui.Ctrl != 0 &&
			(ev.Key == ui.KeyComma || ev.Code == ui.CodeComma) && !a.showSettings {
			a.openSettings()
			if a.win != nil && !a.win.IsDestroyed() {
				a.win.Invalidate()
			}
		}
	})
	root.Children(func() {
		switch a.snap.Phase {
		case PhaseBooting:
			a.buildBootingScreen(c)
		case PhaseWaiting:
			a.buildWaitingScreen(c)
		case PhaseConnecting:
			if a.snap.State != nil && a.snap.State.PendingSender != nil {
				a.buildWaitingScreen(c)
			} else {
				a.buildConnectingScreen(c)
			}
		case PhaseLive:
			a.buildLiveScreen(c, false)
		case PhaseInterrupted:
			a.buildLiveScreen(c, true)
		case PhaseFailed:
			a.buildFailedScreen(c)
		}
	})

	a.buildLogsModal(c)
	a.buildSettingsModal(c)
	a.buildAndroidModal(c)
	a.buildAndroidTextModal(c)
	a.buildShortcutsModal(c)
	mirrpaneToastViewport(c)
}

// idleShell lays out every non-streaming screen: at >= 920 DIPs wide the 248px
// Console Rail anchors the left edge beside the main stage; narrower windows
// collapse the rail into the top masthead row.
func (a *mirrpaneApp) idleShell(c *ui.Context, statusColor ui.Color, endpoint *ReceiverState, buildStage func(availW, innerW float32)) {
	availW, availH := c.Size()
	if availW >= 920 {
		ui.Row(c).Fill().Children(func() {
			a.consoleRail(c, statusColor, endpoint, availH)
			stage := stageSurface(c)
			stage.Children(func() {
				a.idleChrome(c)
				stageW := availW - 248
				pad := float32(48)
				if stageW < 920 {
					pad = 32
				}
				// The rail anchors the left edge; the stage's column centers in
				// what is left so a wide window does not read as left-heavy.
				ui.Scroll(c).Fill().Children(func() {
					ui.Column(c).FillWidth().MinHeight(availH).Padding(24, pad, 40, pad).
						Justify(ui.Center).AlignItems(ui.Center).Children(func() {
						buildStage(availW, stageW-pad*2)
					})
				})
			})
		})
		return
	}

	root := heroRoot(c)
	root.Children(func() {
		a.idleChrome(c)
		ui.Scroll(c).Grow(1).FillWidth().Children(func() {
			ui.Column(c).FillWidth().MinHeight(availH).Padding(20, 24).Children(func() {
				masthead(c, tr("AirPlay 接收器"))
				ui.Column(c).Grow(1).Justify(ui.Center).FillWidth().Padding(16, 0).Children(func() {
					buildStage(availW, availW-48)
				})
			})
		})
	})
}

// consoleRail is the 248px full-height left navigation and status rail. It owns
// the endpoint summary — address, canvas size and the copy button — so the
// stage never repeats them.
func (a *mirrpaneApp) consoleRail(c *ui.Context, statusColor ui.Color, st *ReceiverState, availH float32) {
	ui.Scroll(c).Width(248).FillHeight().Shrink(0).Background(colGround).
		BorderWidth(0, 1, 0, 0).BorderColor(colHairline).Children(func() {
		ui.Column(c).FillWidth().MinHeight(availH).Padding(22, 16, 26, 16).Gap(20).Children(func() {
			masthead(c, tr("AirPlay 接收器"))

			ui.Column(c).FillWidth().Gap(6).Children(func() {
				ui.Box(c).Padding(0, 8, 4, 8).Children(func() { sectionLabel(c, tr("端點摘要")) })
				well(c).FillWidth().Padding(13, 14).Gap(6).Children(func() {
					airplayStatus := tr("待機監聽")
					switch a.snap.Phase {
					case PhaseBooting:
						airplayStatus = tr("啟動中")
					case PhaseConnecting:
						airplayStatus = tr("配對中")
					case PhaseFailed:
						airplayStatus = a.failedTitle()
						if a.snap.Runtime {
							airplayStatus = tr("已中斷")
						}
					}
					if a.androidActive() {
						airplayStatus = "Android"
					}
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(7).Children(func() {
						statusDot(c, statusColor, 7)
						ui.Text(c, tr("AirPlay 無線鏡像")).FontSize(12.5).FontWeight(600).
							TextColor(colInk).Grow(1).SingleLine()
						pill(c, airplayStatus, statusColor)
					})
					ui.Box(c).FillWidth().Height(1).Background(colHairline).MarginY(2)
					if st != nil && (a.snap.Phase == PhaseWaiting || a.snap.Phase == PhaseConnecting) {
						addr := fmt.Sprintf("%s:%d", nonEmpty(st.IP, "127.0.0.1"), st.Port)
						ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
							ui.Column(c).Grow(1).Gap(2).Children(func() {
								ui.Text(c, tr("區域網路位址")).FontSize(12.5).TextColor(colFaint)
								ui.Text(c, addr).Font(fontMono).FontSize(13.5).FontWeight(600).
									TextColor(colInk).FontFeatures("tnum").SingleLine()
							})
							if iconButtonSized(c, "rail-copy-addr", icons.copy, tr("複製位址"), false, false, 6).Clicked() {
								c.WriteClipboard(addr)
								c.Toast(tr("已複製 ") + addr)
							}
						})
						ui.Textf(c, "%d × %d · %d fps", st.TargetWidth, st.TargetHeight, st.MaxFPS).
							Font(fontMono).FontSize(12.5).TextColor(colMuted).FontFeatures("tnum").SingleLine()
						if st.MDNSRetrying || st.MDNSLastError != "" {
							msg := tr("mDNS 廣播重試中…")
							if st.MDNSLastError != "" {
								msg = tr("mDNS 廣播失敗，重試中：") + st.MDNSLastError
							}
							ui.Text(c, msg).FontSize(12).TextColor(colWarn).SingleLine().TruncateMiddle().Tooltip(msg)
						} else if st.MDNSInterface != "" {
							ui.Text(c, tr("mDNS 廣播介面：")+st.MDNSInterface).FontSize(12).TextColor(colFaint).SingleLine()
						}
					} else {
						// Before the receiver reports the port it bound, name the
						// AirPlay convention port it prefers.
						port := 7000
						if st != nil && st.Port != 0 {
							port = st.Port
						}
						hint := tr("等待接收器啟動並開始 mDNS 廣播")
						if a.snap.Phase == PhaseFailed {
							hint = tr("可重試啟動或檢視記錄")
							if a.snap.Runtime {
								hint = tr("可重新啟動或檢視記錄")
							}
						}
						ui.Textf(c, tr("連接埠 %d"), port).Font(fontMono).FontSize(12.5).FontWeight(600).
							TextColor(colInk).FontFeatures("tnum").SingleLine()
						ui.Text(c, hint).FontSize(12.5).TextColor(colMuted).SingleLine()
					}
				})
			})

			ui.Column(c).FillWidth().Gap(6).Children(func() {
				ui.Box(c).Padding(0, 8, 4, 8).Children(func() { sectionLabel(c, tr("連接與工具")) })
				railItem(c, "rail-android", icons.phone, tr("Android 裝置"), a.androidActive(), true, func() {
					ui.Text(c, "ADB").Font(fontMono).FontSize(12.5).TextColor(colFaint)
				}, a.openAndroid).AccessSelected(a.androidActive())
				railItem(c, "rail-rebroadcast", icons.refresh, tr("重新廣播"), false, false, nil, func() {
					a.restartReceiver(nil, tr("接收器已重新啟動"))
				})
				railItem(c, "rail-screenshots", icons.folder, tr("開啟截圖資料夾"), false, false, nil, a.openScreenshots)
			})

			ui.Spacer(c)

			ui.Row(c).FillWidth().Padding(6, 10, 0, 10).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "MirrPane").Font(fontMono).FontSize(12.5).TextColor(colFaint)
				ui.Spacer(c)
				ui.Text(c, "v"+appVersion).Font(fontMono).FontSize(12.5).TextColor(colFaint).FontFeatures("tnum")
			})
		})
	})
}

func (a *mirrpaneApp) buildBootingScreen(c *ui.Context) {
	a.idleShell(c, colWarn, nil, func(availW, innerW float32) {
		cardW := min(float32(480), innerW)
		card(c, cardW).AlignItems(ui.Center).Gap(14).Children(func() {
			brandTile(c, 48)
			statusPill(c, tr("正在啟動接收器"), colWarn)
			msg := translateMessage(a.snap.Message)
			if msg == "" {
				msg = tr("正在初始化接收環境…")
			}
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Spinner(c)
				ui.Text(c, msg).FontSize(13.5).TextColor(colSecondary)
			})
			ui.Row(c).Gap(10).Children(func() {
				softButton(c, "boot-logs", icons.logs, tr("查看日誌"), false, a.openLogs)
				softButton(c, "boot-restart", icons.refresh, tr("重新啟動"), false, func() {
					a.restartReceiver(nil, "")
				})
			})
		})
	})
}

func (a *mirrpaneApp) buildWaitingScreen(c *ui.Context) {
	st := a.snap.State
	if st == nil {
		s := defaultReceiverState()
		st = &s
	}
	statusCol := colOK
	if st.PendingSender != nil {
		statusCol = colWarn
	}

	a.idleShell(c, statusCol, st, func(availW, innerW float32) {
		stackW := min(float32(780), innerW)
		ui.Column(c).Width(stackW).Gap(18).AlignItems(ui.Start).Children(func() {
			// A device waiting for manual approval is the one action that
			// matters: it replaces the connect card until it is answered.
			if p := st.PendingSender; p != nil {
				statusPill(c, tr("等待核准連線"), colWarn)
				a.buildApprovalCard(c, p, min(float32(500), stackW))
				if len(st.PendingSenders) > 1 {
					others := st.PendingSenders[1:]
					ui.Column(c).Width(min(float32(500), stackW)).Gap(4).Children(func() {
						ui.Textf(c, tr("另有 %d 個待核准裝置（較新的請求優先）"), len(others)).
							FontSize(12.5).TextColor(colMuted)
						for _, o := range others {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
								ui.Text(c, nonEmpty(o.Label, nonEmpty(o.Remote, tr("未知裝置")))).
									FontSize(12.5).TextColor(colInk).SingleLine().Grow(1)
								ui.Text(c, shortFingerprint(o.Fingerprint)).Font(fontMono).FontSize(12).
									TextColor(colFaint).FontFeatures("tnum")
								ui.Textf(c, tr("%d 秒前"), o.AgeSeconds).FontSize(12).TextColor(colFaint)
							})
						}
					})
				}
				return
			}
			a.buildConnectCard(c, st, availW, stackW)
			// Wide windows keep these actions in the rail; the compact layout
			// has no rail, so the row appears under the card instead. The
			// endpoint likewise lives in the rail when there is one.
			if availW < 920 {
				ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
					softButton(c, "wait-android", icons.phone, tr("Android 裝置"), false, a.openAndroid)
					softButton(c, "wait-rescan", icons.refresh, tr("重新廣播"), false, func() {
						a.restartReceiver(nil, tr("接收器已重新啟動"))
					})
					softButton(c, "wait-shots", icons.folder, tr("截圖資料夾"), false, a.openScreenshots)
				})
			}
		})
	})
}

// buildConnectCard is the waiting screen's single focal card: the state, the
// broadcast name to look for on the sender, and one line saying how to pick
// it. The endpoint (address, canvas, copy) lives once, in the rail summary;
// the compact layout has no rail and keeps it here.
func (a *mirrpaneApp) buildConnectCard(c *ui.Context, st *ReceiverState, availW, cardW float32) {
	name := nonEmpty(st.Name, tr("鏡屏"))
	compact := availW < 920
	titleSize, barH, addrSize := float32(40), float32(48), float32(16.5)
	if compact {
		titleSize, barH, addrSize = 28, 36, 15
	}
	el := card(c, cardW)
	if compact {
		el.Padding(18, 20).Gap(14)
	}
	el.Children(func() {
		statusLine(c, tr("等待手機或平板連線"), colOK)
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(14).Children(func() {
			ui.Box(c).Width(3).Height(barH).Radius(2).Background(colAccent).Shrink(0)
			ui.Column(c).Grow(1).Gap(3).Children(func() {
				ui.Text(c, tr("接收名稱")).FontSize(12.5).FontWeight(600).
					TextColor(colFaint).LetterSpacing(0.4)
				ui.Text(c, name).Font(fontDisplay).FontSize(titleSize).Bold().
					TextColor(colInk).SingleLine()
			})
		})

		if compact {
			addr := fmt.Sprintf("%s:%d", nonEmpty(st.IP, "127.0.0.1"), st.Port)
			well(c).Row().FillWidth().Padding(12, 16).AlignItems(ui.Center).Gap(16).Children(func() {
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					ui.Text(c, tr("區域網路位址")).FontSize(12.5).TextColor(colFaint)
					ui.Text(c, addr).Font(fontMono).FontSize(addrSize).FontWeight(600).
						TextColor(colInk).FontFeatures("tnum").SingleLine()
				})
				softButton(c, "copy-addr", icons.copy, tr("複製位址"), false, func() {
					c.WriteClipboard(addr)
					c.Toast(tr("已複製 ") + addr)
				})
			})
			ui.Text(c, tr("在 iPhone 控制中心 → 螢幕鏡像輸出 → 選擇「")+name+tr("」")).
				FontSize(12.5).TextColor(colMuted)
			ui.Text(c, tr("裝置與此電腦需在同一個 Wi-Fi 網路。")).
				FontSize(12.5).TextColor(colFaint)
			return
		}

		ui.Box(c).FillWidth().Height(1).Background(colHairline)
		ui.Text(c, tr("在 iPhone 或 iPad 的控制中心點「螢幕鏡像輸出」，選擇「")+name+tr("」。")).
			FontSize(13).TextColor(colSecondary)
		ui.Text(c, tr("裝置與此電腦需在同一個 Wi-Fi 網路。")).
			FontSize(12.5).TextColor(colFaint)
	})
}

// buildApprovalCard answers a sender that waits for manual approval.
func (a *mirrpaneApp) buildApprovalCard(c *ui.Context, p *PendingSender, cardW float32) {
	card(c, cardW).Border(1, colAccent.Alpha(0.45)).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			ui.Text(c, tr("新裝置配對請求")).FontSize(12.5).Bold().TextColor(colAccentText).LetterSpacing(0.6)
			ui.Spacer(c)
			ui.Textf(c, tr("%d 秒前"), p.AgeSeconds).Font(fontMono).FontSize(12.5).
				TextColor(colFaint).FontFeatures("tnum")
		})
		ui.Column(c).Gap(3).Children(func() {
			ui.Text(c, nonEmpty(p.Label, nonEmpty(p.Remote, tr("未知裝置")))).
				Font(fontDisplay).FontSize(24).Bold().TextColor(colInk)
			ui.Textf(c, tr("來源 %s"), nonEmpty(p.Remote, "-")).FontSize(12.5).TextColor(colMuted)
		})
		well(c).Row().FillWidth().Padding(10, 12).Radius(radiusControl).
			AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, tr("指紋")).FontSize(12.5).TextColor(colFaint)
			ui.Text(c, shortFingerprint(p.Fingerprint)).Font(fontMono).FontSize(12.5).
				TextColor(colMuted).FontFeatures("tnum").Grow(1).SingleLine()
		})
		fp := p.Fingerprint
		ui.Row(c).FillWidth().Justify(ui.End).Gap(10).Children(func() {
			softButton(c, "reject-sender", icons.close, tr("拒絕"), true, func() {
				go func() {
					if err := a.sidecar.RejectSender(fp); err != nil {
						a.toastAsync(tr("拒絕失敗：") + translateMessage(err.Error()))
					} else {
						a.toastAsync(tr("已拒絕連線請求"))
					}
				}()
			})
			primaryButton(c, "approve-sender", icons.check, tr("允許連線"), func() {
				go func() {
					if err := a.sidecar.ApproveSender(fp); err != nil {
						a.toastAsync(tr("核准失敗：") + translateMessage(err.Error()))
					} else {
						a.toastAsync(tr("已核准，請在裝置上再次選取接收器"))
					}
				}()
			})
		})
	})
}

func (a *mirrpaneApp) buildConnectingScreen(c *ui.Context) {
	st := a.snap.State
	a.idleShell(c, colAccentText, st, func(availW, innerW float32) {
		cardW := min(float32(480), innerW)
		card(c, cardW).AlignItems(ui.Center).Gap(14).Children(func() {
			brandTile(c, 48)
			statusPill(c, tr("正在建立鏡像串流"), colAccentText)
			device := tr("AirPlay 裝置")
			if st != nil && st.Sender != "" {
				device = st.Sender
			}
			ui.Text(c, device).Font(fontDisplay).FontSize(26).Bold().TextColor(colInk).TextAlign(ui.Center).
				MaxWidth(cardW - 56)
			reason := tr("正在配對與協商串流…")
			if st != nil {
				reason = reasonText(st.Reason, reason)
			}
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Spinner(c)
				ui.Text(c, reason).FontSize(13).TextColor(colMuted).Grow(1)
			})
			softButton(c, "cancel-connect", icons.power, tr("中斷連線"), true, a.disconnect)
		})
	})
}

// liveStatusSummary is the accessible live-region text: it stays in the
// accessibility tree after the toolbar auto-hides.
func liveStatusSummary(st *ReceiverState, interrupted bool) string {
	if interrupted {
		return tr("畫面暫時中斷")
	}
	if st == nil {
		return tr("正在鏡像畫面")
	}
	label := tr("正在鏡像")
	if st.Sender != "" {
		label += tr("：") + st.Sender
	}
	if st.Width > 0 && st.Height > 0 {
		label += fmt.Sprintf(tr("，%d×%d"), st.Width, st.Height)
	}
	if st.FPS > 0 {
		label += fmt.Sprintf(tr("，%.0f fps"), st.FPS)
	}
	return label
}

// handleEscapeShortcut runs the window-level Escape action. The live toolbar
// and idle chrome register it on their own rows so a keyboard-focused control
// there handles Escape before a focus tooltip's overlay shortcut can swallow it.
func (a *mirrpaneApp) handleEscapeShortcut(c *ui.Context) {
	if a.showSettings || a.showLogs || a.showAndroid || a.showAndroidText || a.showShortcuts {
		return
	}
	switch {
	case a.displayMenuOpen || a.moreMenuOpen:
		// Close the menu before exiting fullscreen or sending Back to
		// the Android device behind it.
		a.displayMenuOpen, a.moreMenuOpen = false, false
	case a.fullscreen:
		a.setFullScreen(false)
	case a.androidLive() && !c.FocusTakesText():
		// Escape is Android's Back while a device owns the picture.
		a.forwardInput(AndroidInput{Kind: "back"})
	}
}

// failedTitle names a PhaseFailed screen: a receiver that never started says
// 啟動失敗, one that died or stopped answering after it was serving says
// 接收器中斷.
func (a *mirrpaneApp) failedTitle() string {
	if a.snap.Runtime {
		return tr("接收器中斷")
	}
	return tr("啟動失敗")
}

func (a *mirrpaneApp) buildFailedScreen(c *ui.Context) {
	rawErr := a.snap.Error
	portHint := strings.Contains(rawErr, "7000") || strings.Contains(rawErr, "連接埠")
	// The title names the failure; keep only the cause here. Detection and the
	// prefix trim use the raw receiver text; display goes through
	// translateMessage so sidecar/receiver messages follow the UI language.
	errText := strings.TrimPrefix(nonEmpty(rawErr, tr("未知錯誤")), "無法啟動接收器：")
	if errText == "接收器無法啟動" || errText == tr("接收器無法啟動") {
		errText = tr("未收到錯誤細節")
	} else {
		errText = translateMessage(errText)
	}

	a.idleShell(c, colDanger, nil, func(availW, innerW float32) {
		cardW := min(float32(660), innerW)
		logH := float32(210)
		if len(a.logLines) == 0 {
			logH = 84
		}
		ui.Column(c).Width(cardW).Gap(16).AlignItems(ui.Start).Children(func() {
			ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Width(52).Height(52).Radius(radiusModal).Background(colDanger.Alpha(0.10)).
					Border(1, colDanger.Alpha(0.40)).
					Center().Shrink(0).Children(func() {
					ui.Icon(c, icons.alert).Width(24).Height(24).TextColor(colDanger)
				})
				ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
					ui.Text(c, a.failedTitle()).Font(fontDisplay).FontSize(24).Bold().TextColor(colInk)
					ui.Text(c, errText).FontSize(13).TextColor(colMuted)
				})
			})
			if portHint {
				ui.Row(c).FillWidth().Gap(9).AlignItems(ui.Center).Padding(10, 13).Radius(radiusControl).
					Background(colWarn.Alpha(0.10)).Border(1, colWarn.Alpha(0.30)).Children(func() {
					ui.Icon(c, icons.alert).Width(16).Height(16).TextColor(colWarn)
					ui.Text(c, tr("提示：請關閉其他 AirPlay 接收程式，或檢查防火牆的 7000 連接埠")).
						FontSize(12.5).TextColor(colWarn).Grow(1)
				})
			}

			card(c, cardW).Padding(18).Gap(12).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Icon(c, icons.logs).Width(15).Height(15).TextColor(colMuted)
					ui.Text(c, tr("airplayd.log 近期內容")).FontSize(12.5).Bold().TextColor(colInk)
					ui.Spacer(c)
					if softButton(c, "fail-refresh-log", icons.refresh, tr("重新整理"), false, func() {
						a.logLines = a.sidecar.LogTail(24)
					}) {
					}
				})
				if a.failLogScroll.Y >= a.failLogScroll.MaxY {
					a.failLogScroll.Y = math.MaxFloat32
				}
				ui.Scroll(c).Height(logH).FillWidth().Padding(12).Radius(radiusMenu).
					Background(colWell).Border(1, colHairline).TrackScroll(&a.failLogScroll).Children(func() {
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

			ui.Row(c).Gap(10).Wrap().Children(func() {
				primaryButton(c, "fail-retry", icons.refresh, tr("重試"), func() {
					a.restartReceiver(nil, "")
				})
				softButton(c, "fail-open-dir", icons.folder, tr("開啟程式資料夾"), false, a.openInstallDir)
				softButton(c, "fail-diag", icons.logs, tr("匯出診斷包"), false, a.exportDiagnostics)
				softButton(c, "fail-logs", icons.logs, tr("完整日誌"), false, a.openLogs)
				if failNeedsConfigRepair(a.snap.Error) && !a.failRepairConfirm {
					softButton(c, "fail-repair", icons.refresh, tr("備份並重建設定"), true, func() {
						a.failRepairConfirm = true
					})
				}
			})
			if a.failRepairConfirm && failNeedsConfigRepair(a.snap.Error) {
				well(c).FillWidth().Padding(12, 14).Gap(10).Children(func() {
					ui.Text(c, tr("設定檔無法解析。確定要將損壞的設定檔改名備份，重建接收器設定與配對身分？所有裝置需要重新配對，原檔會保留在 config 資料夾。")).
						FontSize(12.5).TextColor(colDanger)
					ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
						softButton(c, "fail-repair-cancel", nil, tr("取消"), false, func() { a.failRepairConfirm = false })
						softButton(c, "fail-repair-confirm", icons.refresh, tr("確認備份並重建"), true, func() {
							a.failRepairConfirm = false
							if err := repairConfigFiles(a.installDir, a.snap.Error); err != nil {
								a.pendingToast = tr("備份設定檔失敗：") + err.Error()
								return
							}
							a.restartReceiver(nil, tr("已備份損壞的設定，接收器已重建"))
						})
					})
				})
			}
		})
	})
}

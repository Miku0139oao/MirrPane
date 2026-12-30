package main

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/recname"
	"github.com/egoist/mygo/ui"
)

// resolutionPresets lists the display sizes offered in settings.
var resolutionPresets = map[string][2]int{
	"1280x720":  {1280, 720},
	"1920x1080": {1920, 1080},
	"2560x1440": {2560, 1440},
	"3840x2160": {3840, 2160},
}

var resolutionOrder = []string{"1280x720", "1920x1080", "2560x1440", "3840x2160"}

// defaultConfigDraft is the receiver configuration a fresh install runs with.
func defaultConfigDraft() configDraft {
	return configDraft{
		name:        "鏡屏",
		resKey:      "1920x1080",
		maxFps:      60,
		decoderMode: "auto",
		colorRange:  "auto",
		scaleFilter: "fast",
		audioBuffer: "balanced",
	}
}

// configDraftFromState seeds the settings draft from the receiver's live state.
func configDraftFromState(st *ReceiverState) configDraft {
	draft := defaultConfigDraft()
	if st == nil {
		return draft
	}
	if st.TargetWidth > 0 && st.TargetHeight > 0 {
		draft.resKey = fmt.Sprintf("%dx%d", st.TargetWidth, st.TargetHeight)
	}
	if st.MaxFPS == 30 {
		draft.maxFps = 30
	}
	if st.DecoderMode != "" {
		draft.decoderMode = st.DecoderMode
	}
	if st.ColorRange != "" {
		draft.colorRange = st.ColorRange
	}
	if st.ScaleFilter != "" {
		draft.scaleFilter = st.ScaleFilter
	}
	if st.AudioBuffer != "" {
		draft.audioBuffer = st.AudioBuffer
	}
	draft.requireApproval = st.RequireApproval
	draft.broadcastInterface = st.BroadcastInterface
	draft.name = st.Name
	return draft
}

// openSettings seeds the config.json drafts from the latest receiver state,
// or from config.json itself while the receiver is booting or failed and has
// no state to report, so the dialog never shows built-in defaults in place of
// the user's saved settings.
func (a *mirrpaneApp) openSettings() {
	if a.showSettings {
		return
	}
	a.showLogs = false
	a.showShortcuts = false
	a.showAndroidText = false
	a.settingsConfirm = ""
	a.settingsDiscardConfirm = false
	a.settingsScroll = ui.ScrollState{}
	var draft configDraft
	if st := a.snap.State; st != nil {
		draft = configDraftFromState(st)
	} else {
		draft = LoadConfigDraft(a.installDir)
	}
	a.configDraft = draft
	a.initialConfig = draft
	a.recordNameDraft = a.prefs.RecordNameTemplate
	if a.recordNameDraft == "" {
		a.recordNameDraft = recname.Default
	}
	// The playback device list is fetched fresh from the receiver.
	a.audioDevicesLoaded = false
	a.audioDevicesErr = ""
	a.showSettings = true
}

// saveConfigAndRestart writes the graphics/audio drafts into config.json and
// restarts the sidecar so they take effect, mirroring the old UI's
// "儲存並重啟" button.
//
// The settings dialog is closed only once the restart is accepted; while a
// previous restart is still running the draft stays open so an edit cannot be
// dropped without the user seeing it.
func (a *mirrpaneApp) saveConfigAndRestart() {
	if a.demo {
		a.pendingToast = tr("預覽模式使用模擬訊號")
		return
	}
	if a.restarting || a.closed.Load() {
		a.pendingToast = tr("接收器正在重新啟動，請稍候再儲存")
		return
	}
	patch := a.configDraft.changes(a.initialConfig)
	a.showSettings = false
	if len(patch) == 0 {
		a.restartReceiver(nil, "")
		return
	}
	a.restartReceiver(func() error { return SaveConfigPatch(a.installDir, patch) }, tr("接收設定已儲存"))
}

// An offline or starting receiver may not have supplied its real settings.
// Only fields the user edited should be merged into its existing config file.
func (draft configDraft) changes(original configDraft) map[string]any {
	patch := map[string]any{}
	// Compare trimmed names on both sides: a saved name with stray whitespace
	// must not open settings already dirty.
	if name := strings.TrimSpace(draft.name); name != "" && name != strings.TrimSpace(original.name) {
		patch["name"] = name
	}
	if res, ok := resolutionPresets[draft.resKey]; ok && draft.resKey != original.resKey {
		patch["width"], patch["height"] = res[0], res[1]
	}
	if draft.maxFps != original.maxFps {
		patch["maxFps"] = draft.maxFps
	}
	if draft.decoderMode != original.decoderMode {
		patch["decoderMode"] = draft.decoderMode
	}
	if draft.colorRange != original.colorRange {
		patch["colorRange"] = draft.colorRange
	}
	if draft.scaleFilter != original.scaleFilter {
		patch["scaleFilter"] = draft.scaleFilter
	}
	if draft.audioBuffer != original.audioBuffer {
		patch["audioBuffer"] = draft.audioBuffer
	}
	if draft.requireApproval != original.requireApproval {
		patch["requireApproval"] = draft.requireApproval
	}
	if iface := strings.TrimSpace(draft.broadcastInterface); iface != strings.TrimSpace(original.broadcastInterface) {
		patch["broadcastInterface"] = iface
	}
	return patch
}

func (draft configDraft) tabDirty(original configDraft, tab int) bool {
	switch tab {
	case 0:
		name := strings.TrimSpace(draft.name)
		return (name != "" && name != strings.TrimSpace(original.name)) || draft.requireApproval != original.requireApproval
	case 1:
		return draft.resKey != original.resKey ||
			draft.maxFps != original.maxFps ||
			draft.decoderMode != original.decoderMode ||
			draft.colorRange != original.colorRange ||
			draft.scaleFilter != original.scaleFilter ||
			strings.TrimSpace(draft.broadcastInterface) != strings.TrimSpace(original.broadcastInterface)
	case 3:
		return draft.audioBuffer != original.audioBuffer
	default:
		return false
	}
}

// Only one restart can own the settings and sidecar at a time. A failed edit
// still brings the receiver back with the original configuration. It reports
// whether this call took ownership, so a caller can keep its draft open when a
// previous restart is still running.
func (a *mirrpaneApp) restartReceiver(edit func() error, message string) bool {
	if a.demo {
		a.pendingToast = tr("預覽模式使用模擬訊號")
		return false
	}
	if a.restarting || a.closed.Load() {
		return false
	}
	a.restarting = true
	a.workers.Add(1)
	go func() {
		defer a.workers.Done()
		// The receiver process is killed, not asked to quit: an open recording
		// would lose its pending blocks and final index, so finish it first.
		// StopRecording fails with a conflict error when nothing records; on
		// success the state still names the saved file. A finished MP4
		// recording may still be converting: give the conversion time to
		// finish before the kill, and when it does not, keep the complete
		// Matroska capture and drop
		// only the partial MP4. The new receiver starts with Seq 0 and never
		// reports the old recording, so its ending is announced here.
		ended := a.settleRecording(restartConvertWait, a.closed.Load)
		a.sidecar.Stop()
		if ended != nil && ended.Converting {
			_ = os.Remove(ended.Path + ".partial")
		}
		if edit != nil {
			if err := edit(); err != nil {
				message = tr("更新設定失敗：") + err.Error()
			}
		}
		if !a.closed.Load() {
			a.sidecar.Start()
			a.dispatchUI(func() {
				a.restarting = false
				if ended != nil {
					a.recordingEndedToast(ended)
					return
				}
				a.pendingToast = message
			})
		}
	}()
	return true
}

// settingsTabNames are the settings dialog's tabs, in order.
var settingsTabNames = []string{"一般", "圖形與解碼", "畫面", "音訊", "錄影與 OBS", "系統"}

var settingsTabHeadTitles = []string{"一般設定", "圖形與解碼", "畫面設定", "音訊設定", "錄影與 OBS 輸出", "系統與視窗"}

var settingsTabIcons = []*ui.SVG{icons.settings, icons.display, icons.image, icons.volume, icons.record, icons.system}

// settingsDirty reports whether the dialog holds restart-required edits.
func (a *mirrpaneApp) settingsDirty() bool {
	return len(a.configDraft.changes(a.initialConfig)) > 0
}

func (a *mirrpaneApp) settingsTabDirty(tab int) bool {
	return a.configDraft.tabDirty(a.initialConfig, tab)
}

// requestCloseSettings closes Settings immediately when clean. While
// restart-required edits remain unsaved, a dismiss (Esc, backdrop, close
// button) only shows the discard confirmation in the footer; only the
// explicit 放棄並關閉 button discards the draft. Dismissals never confirm, so
// a held-down Esc that auto-repeats cannot drop the edits.
func (a *mirrpaneApp) requestCloseSettings() {
	if !a.settingsDirty() {
		a.settingsDiscardConfirm = false
		a.settingsConfirm = ""
		a.showSettings = false
		return
	}
	a.settingsDiscardConfirm = true
	a.showSettings = true
}

// armSettingsConfirm shows a destructive action's inline confirmation and
// scrolls the settings body to the end, so the buttons are on screen even
// when the action sits below the fold. The offset is set directly
// (MaxFloat32 = the end, clamped to the layout that now includes the
// confirmation) — a ScrollTo glide would resolve its target against the
// previous layout's max, which does not know the confirmation yet.
func (a *mirrpaneApp) armSettingsConfirm(kind string) {
	a.settingsConfirm = kind
	a.settingsConfirmTab = a.settingsTab
	a.settingsScroll.Y = math.MaxFloat32
}

// settingsRailHandles bind the settings rail rows across frames so keyboard
// focus moved by the focus group can select the focused tab on the next frame.
var settingsRailHandles = make([]ui.Handle, len(settingsTabNames))

// settingsNavItem is one row of the settings left rail: a rounded tab whose
// selected state lifts onto a surface card with an amber icon.
func settingsNavItem(c *ui.Context, key any, ic *ui.SVG, label string, selected, dirty bool, onClick func()) ui.Element {
	row := railItem(c, key, ic, label, selected, false, func() {
		if dirty {
			ui.Box(c).Width(6).Height(6).Radius(3).Background(colAccent)
		}
	}, onClick)
	// The settings rail is a tab list: each row is a tab whose selected state
	// assistive technology can read (the compact fallback uses ui.Tabs, which
	// already exposes the same).
	row.Role(ui.RoleTab).AccessSelected(selected)
	return row
}

// settingsCard is one section of the settings dialog: a raised sheet on the
// dialog's ground holding a section title and its rows.
func settingsCard(c *ui.Context, build func()) ui.Element {
	return ui.Column(c).FillWidth().Padding(14, 18).Gap(10).Radius(radiusCard).
		Background(colSurface).Border(1, colHairline).
		Shadow(0, 1, 2, 0, colShadowSoft).Children(build)
}

func (a *mirrpaneApp) buildSettingsModal(c *ui.Context) {
	availW, _ := c.Size()
	wide := availW >= 760
	pad, gap := float32(16), float32(12)
	if wide {
		pad, gap = 0, 0
	}

	dialogOpen := a.showSettings
	a.modalOverlay(c.Key("settings-panel"), tr("設定"), &dialogOpen, 920, 768, pad, gap, wide, func() {
		if !dialogOpen {
			a.requestCloseSettings()
			if !a.showSettings {
				return
			}
		}
		dirty := a.settingsDirty()
		if !dirty {
			a.settingsDiscardConfirm = false
		}
		// A pending destructive confirmation belongs to the tab that armed it;
		// any navigation away cancels it, in both the wide rail and the
		// compact tab bar.
		if a.settingsConfirm != "" && a.settingsTab != a.settingsConfirmTab {
			a.settingsConfirm = ""
		}
		if a.settingsTab < 0 || a.settingsTab >= len(settingsTabNames) {
			a.settingsTab = 0
		}

		builder := func() {
			ui.Column(c).FillWidth().Gap(10).Children(func() {
				switch a.settingsTab {
				case 0:
					a.buildSettingsGeneral(c)
				case 1:
					a.buildSettingsGraphics(c)
				case 2:
					a.buildSettingsRender(c)
				case 3:
					a.buildSettingsAudio(c)
				case 4:
					a.buildSettingsRecording(c)
				case 5:
					a.buildSettingsSystem(c)
				}
			})
		}

		renderFooter := func(wideFooter bool) {
			row := ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10)
			if wideFooter {
				row.Padding(10, 24)
			} else {
				row.Padding(8, 0, 0, 0)
			}
			row.Children(func() {
				if a.settingsDiscardConfirm && dirty {
					ui.Row(c).Gap(7).AlignItems(ui.Center).Children(func() {
						statusDot(c, colWarn, 6)
						ui.Text(c, tr("有未套用的設定變更，確定要放棄嗎？")).FontSize(12.5).TextColor(colWarn)
					})
					ui.Spacer(c)
					softButton(c, "set-discard-stay", nil, tr("繼續編輯"), false, func() {
						a.settingsDiscardConfirm = false
					})
					softButton(c, "set-discard-confirm", icons.close, tr("放棄並關閉"), true, func() {
						a.settingsDiscardConfirm = false
						a.settingsConfirm = ""
						a.showSettings = false
					})
					return
				}
				if dirty {
					ui.Row(c).Gap(7).AlignItems(ui.Center).Children(func() {
						statusDot(c, colWarn, 6)
						ui.Text(c, tr("已修改需重啟的設定")).FontSize(12.5).TextColor(colWarn)
					})
				} else {
					ui.Text(c, tr("即時偏好已自動儲存")).FontSize(12.5).TextColor(colFaint)
				}
				ui.Spacer(c)
				if a.settingsTab == 2 {
					if softButton(c, "set-reset-prefs", icons.refresh, tr("重設畫面偏好"), false, a.resetPicturePrefs) {
					}
				}
				if dirty {
					softButton(c, "set-cancel", nil, tr("放棄變更"), false, func() {
						a.settingsDiscardConfirm = false
						a.settingsConfirm = ""
						a.showSettings = false
					})
					primaryButton(c, "set-save", icons.check, tr("套用並重啟"), a.saveConfigAndRestart)
				} else {
					primaryButton(c, "set-done", icons.check, tr("完成"), func() {
						a.settingsConfirm = ""
						a.showSettings = false
					})
				}
			})
		}

		if wide {
			// Arrow keys move keyboard focus inside the rail's focus group;
			// mirror a focus move into the selected tab, as the compact ui.Tabs
			// fallback does. Only a change of focused row selects, so setting
			// settingsTab directly is not overridden by the old focus.
			focusedIdx := -1
			for i := range settingsRailHandles {
				if c.Focused(settingsRailHandles[i]) {
					focusedIdx = i
					break
				}
			}
			if focusedIdx >= 0 {
				if a.settingsRailFocus >= 0 && focusedIdx != a.settingsRailFocus && a.settingsTab != focusedIdx {
					a.settingsTab = focusedIdx
					a.settingsConfirm = ""
				}
				a.settingsRailFocus = focusedIdx
			} else {
				a.settingsRailFocus = -1
			}
			ui.Row(c).Fill().Children(func() {
				// Left rail on the dialog's ground, divided from the body by a hairline.
				ui.Column(c).Width(212).FillHeight().Shrink(0).
					BorderWidth(0, 1, 0, 0).BorderColor(colHairline).
					Padding(20, 14, 18, 14).Gap(16).Children(func() {
					ui.Row(c).Padding(4, 10).Gap(10).AlignItems(ui.Center).Children(func() {
						brandTile(c, 30)
						ui.Text(c, tr("設定")).Font(fontDisplay).FontSize(19).Bold().TextColor(colInk)
					})
					ui.Column(c).FillWidth().Gap(3).Role(ui.RoleTabList).Label(tr("設定分頁")).
						FocusGroup(ui.Vertical).Children(func() {
						for i, name := range settingsTabNames {
							idx := i
							tabDirty := a.settingsTabDirty(idx)
							row := settingsNavItem(c, "set-nav-"+strconv.Itoa(i), settingsTabIcons[i], tr(name),
								a.settingsTab == i, tabDirty, func() {
									a.settingsTab = idx
									a.settingsConfirm = ""
								})
							row.Bind(&settingsRailHandles[idx])
						}
					})
					ui.Spacer(c)
					ui.Column(c).FillWidth().Padding(10, 10, 4, 10).Gap(2).Children(func() {
						ui.Text(c, "MirrPane").FontSize(12.5).FontWeight(600).TextColor(colMuted)
						ui.Text(c, "v"+appVersion).Font(fontMono).FontSize(12.5).
							TextColor(colFaint).FontFeatures("tnum")
					})
				})

				// Right body column: header, scrollable cards, footer bar.
				ui.Column(c).Grow(1).FillHeight().Children(func() {
					ui.Row(c).FillWidth().Padding(18, 24, 10, 24).AlignItems(ui.Center).Children(func() {
						ui.Text(c, tr(settingsTabHeadTitles[a.settingsTab])).Font(fontDisplay).
							FontSize(20).FontWeight(600).TextColor(colInk)
						ui.Spacer(c)
						if iconButtonQuiet(c, "set-close", icons.close, tr("關閉 (Esc)"), false, false).Clicked() {
							a.requestCloseSettings()
						}
					})
					ui.Scroll(c).Grow(1).FillWidth().Padding(4, 24, 16, 24).TrackScroll(&a.settingsScroll).Children(builder)
					ui.Box(c).FillWidth().Height(1).Background(colHairline)
					renderFooter(true)
				})
			})
			return
		}

		// Narrow / compact fallback (e.g. 640×420 @ 150%): top tabs keep
		// controls reachable and the footer button visible without clipping.
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Icon(c, icons.settings).Width(17).Height(17).TextColor(colAccentText)
			ui.Text(c, tr("設定")).Font(fontDisplay).FontSize(16.5).Bold().TextColor(colInk)
			ui.Text(c, "v"+appVersion).Font(fontMono).FontSize(12.5).TextColor(colFaint)
			ui.Spacer(c)
			if iconButtonQuiet(c, "set-close", icons.close, tr("關閉 (Esc)"), false, false).Clicked() {
				a.requestCloseSettings()
			}
		})
		ui.Tabs(c.Key("set-tabs"), &a.settingsTab, trAll(settingsTabNames)...).Label(tr("設定分頁"))
		ui.Scroll(c).Grow(1).FillWidth().PaddingEnd(4).Children(builder)
		renderFooter(false)
	})
}

// snapStateVersion is the receiver's AirPlay version for the settings rail.
func (a *mirrpaneApp) snapStateVersion() string {
	if st := a.snap.State; st != nil {
		return st.Version
	}
	return ""
}

// settingRow lays out a labelled setting with its control on the right. The
// description text, when present, is handed to control so the control can
// point at it with DescribedBy: screen readers then read the explanation as
// part of the switch or field rather than as a stray paragraph.
func settingRow(c *ui.Context, label, desc string, control func(desc ui.Element)) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
		var descEl ui.Element
		ui.Column(c).Grow(1).Gap(2).Children(func() {
			ui.Text(c, label).FontSize(13.5).FontWeight(500).TextColor(colInk)
			if desc != "" {
				descEl = ui.Text(c, desc).FontSize(12.5).TextColor(colMuted)
			}
		})
		control(descEl)
	})
}

// describe links desc to el when the row has a description.
func describe(el, desc ui.Element) ui.Element {
	if desc.Valid() {
		return el.DescribedBy(desc)
	}
	return el
}

// settingRowPath is settingRow for a description that is a filesystem path:
// the path stays on one line and is cut in the middle when it does not fit,
// so the drive and the folder name both stay readable, with the full path as
// its tooltip. A wrapped path would change the row's height with the folder
// name.
func settingRowPath(c *ui.Context, label, desc string, control func(desc ui.Element)) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
		var descEl ui.Element
		ui.Column(c).Grow(1).Gap(2).Children(func() {
			ui.Text(c, label).FontSize(13.5).FontWeight(500).TextColor(colInk)
			descEl = ui.Text(c, desc).FontSize(12.5).TextColor(colMuted).SingleLine().TruncateMiddle().Tooltip(desc)
		})
		control(descEl)
	})
}

// switchRow is a settingRow with a switch.
func switchRow(c *ui.Context, key any, label, desc string, v *bool) bool {
	changed := false
	settingRow(c, label, desc, func(d ui.Element) {
		if describe(switchControl(c, key, label, v), d).Changed() {
			changed = true
		}
	})
	return changed
}

// selectField is a settingRow with a dropdown.
func selectField(c *ui.Context, key any, label, desc string, value *string, options []string) bool {
	changed := false
	settingRow(c, label, desc, func(d ui.Element) {
		if describe(ui.Select(c.Key(key), value, options).Width(236).Label(label), d).Changed() {
			changed = true
		}
	})
	return changed
}

// segmentedField is a settingRow with a segmented control. The track is
// stretched to the 28 DIP minimum height; the segments stay centred.
func segmentedField(c *ui.Context, key any, label, desc string, idx *int, labels ...string) bool {
	changed := false
	settingRow(c, label, desc, func(d ui.Element) {
		if describe(segmentedControl(c, key, idx, labels...).Label(label), d).Changed() {
			changed = true
		}
	})
	return changed
}

// indexOf returns the index of v in list, or 0.
func indexOf(list []string, v string) int {
	for i, s := range list {
		if s == v {
			return i
		}
	}
	return 0
}

func (a *mirrpaneApp) buildSettingsGeneral(c *ui.Context) {
	settingsCard(c, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			sectionLabel(c, tr("接收器"))
			ui.Spacer(c)
			statusDot(c, colWarn, 6)
			ui.Text(c, tr("此區變更需按「套用並重啟」生效")).FontSize(12.5).TextColor(colWarn).SingleLine()
		})
		settingRow(c, tr("接收名稱"), "", func(ui.Element) {
			ui.TextInput(c.Key("set-name-in"), &a.configDraft.name).Width(236).Label(tr("接收名稱"))
		})
		if switchRow(c, "set-approval", tr("首次連線需人工核准"),
			tr("關閉時，已配對的裝置第一次連線就自動加入信任名單"), &a.configDraft.requireApproval) {
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("連線資訊"))
		if st := a.snap.State; st != nil {
			ui.Row(c).FillWidth().Gap(16).Wrap().Children(func() {
				compactInfo := func(label, value string) {
					ui.Column(c).Grow(1).Gap(2).Children(func() {
						ui.Text(c, label).FontSize(12.5).TextColor(colMuted).SingleLine()
						ui.Text(c, value).Font(fontMono).FontSize(13).FontWeight(600).TextColor(colInk).FontFeatures("tnum").SingleLine()
					})
				}
				compactInfo(tr("區域網路位址"), fmt.Sprintf("%s:%d", nonEmpty(st.IP, "-"), st.Port))
				compactInfo(tr("當前解碼引擎"), nonEmpty(st.Decoder, tr("待機")))
				compactInfo(tr("協定版本"), "AirPlay "+nonEmpty(st.Version, "-"))
			})
		} else {
			ui.Text(c, tr("接收器啟動後會顯示連線資訊。")).FontSize(12.5).TextColor(colMuted)
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("更新"))
		auto := a.prefs.CheckUpdates
		if switchRow(c, "set-update-auto", tr("自動檢查更新"),
			tr("啟動時與之後每 12 小時向 GitHub Releases 檢查一次"), &auto) {
			was := a.prefs.CheckUpdates
			next := a.prefs
			next.CheckUpdates = auto
			a.savePrefs(next)
			if auto && !was {
				// The startup tick already passed without fetching, so re-enabling
				// should not wait for the next 12 h tick.
				a.updateChecking = true
				a.runUpdateCheck(false)
			}
		}
		if appVersion != "dev" {
			beta := a.prefs.BetaUpdates
			if switchRow(c, "set-update-beta", tr("接收測試版"),
				tr("更新檢查包含 GitHub Pre-release 測試版；關閉時只檢查正式版"), &beta) {
				next := a.prefs
				next.BetaUpdates = beta
				a.savePrefs(next)
				a.updateLatest, a.updateAssets, a.updateBody = "", nil, ""
				a.updateCheckedAt = time.Time{}
				if a.prefs.CheckUpdates {
					a.updateChecking = true
					a.runUpdateCheck(false)
				}
			}
		}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Wrap().Children(func() {
			if v := a.updateOffer(); v != "" {
				statusDot(c, colWarn, 6)
				ui.Textf(c, tr("有新版本 v%s 可用"), v).FontSize(12.5).TextColor(colInk)
				ui.Spacer(c)
				if a.updateDownloading {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Spinner(c)
						ui.Textf(c, tr("正在下載更新… %d%%"), a.updateDownloadPct).FontSize(12.5).TextColor(colMuted)
					})
				} else if _, ok := a.updateInstallerReady(); ok {
					if softButton(c, "set-update-install", icons.check, tr("下載並安裝"), false, a.startUpdateInstall) {
					}
				}
				if softButton(c, "set-update-get", icons.external, tr("前往下載"), false, a.openUpdatePage) {
				}
				if softButton(c, "set-update-skip", nil, tr("略過此版本"), false, func() {
					next := a.prefs
					next.SkippedUpdate = v
					a.savePrefs(next)
				}) {
				}
				if body := releaseNotesExcerpt(a.updateBody); body != "" {
					ui.Text(c, body).FontSize(12).TextColor(colMuted).Grow(1)
				}
			} else {
				if a.updateChecking {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Spinner(c)
						ui.Text(c, tr("正在檢查更新…")).FontSize(12.5).TextColor(colMuted)
					})
				} else {
					ui.Text(c, a.updateStatusText()).FontSize(12.5).TextColor(colMuted)
				}
				ui.Spacer(c)
				if !a.updateChecking {
					if softButton(c, "set-update-now", icons.refresh, tr("立即檢查"), false, a.checkUpdatesNow) {
					}
				}
			}
		})
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("Android 鏡像"))
		keepAwake := a.prefs.AndroidKeepAwake
		if switchRow(c, "set-keep-awake", tr("連線期間保持手機清醒"),
			tr("鏡像期間避免手機因螢幕逾時休眠；變更於下一次 Android 連線生效"), &keepAwake) {
			next := a.prefs
			next.AndroidKeepAwake = keepAwake
			a.savePrefs(next)
		}
		clipSync := a.prefs.AndroidClipboardSync
		if switchRow(c, "set-clip-sync", tr("同步剪貼簿（電腦 ↔ 手機）"),
			tr("鏡像期間自動同步兩邊的文字剪貼簿；變更於下一次 Android 連線生效"), &clipSync) {
			next := a.prefs
			next.AndroidClipboardSync = clipSync
			a.savePrefs(next)
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("維護"))
		ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
			if softButton(c, "set-open-shots", icons.image, tr("截圖資料夾"), false, a.openScreenshots) {
			}
			if softButton(c, "set-open-dir", icons.folder, tr("程式資料夾"), false, a.openInstallDir) {
			}
			if softButton(c, "set-reset-trust", icons.close, tr("清除信任裝置"), false, func() {
				a.armSettingsConfirm("reset-trust")
			}) {
			}
			if softButton(c, "set-reset-id", icons.power, tr("重設配對身分"), true, func() {
				a.armSettingsConfirm("reset-id")
			}) {
			}
		})
		if a.settingsConfirm == "reset-trust" {
			well(c).FillWidth().Padding(12, 14).Gap(10).Children(func() {
				ui.Text(c, tr("確定要清除所有已信任的裝置？下次連線時 iPhone / iPad 需重新配對或核准。")).
					FontSize(12.5).TextColor(colInk)
				ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
					softButton(c, "set-confirm-cancel", nil, tr("取消"), false, func() { a.settingsConfirm = "" })
					softButton(c, "set-confirm-trust", icons.close, tr("確認清除"), true, func() {
						a.settingsConfirm = ""
						go func() {
							if err := a.sidecar.ResetTrustedSenders(); err != nil {
								a.toastAsync(tr("清除失敗：") + translateMessage(err.Error()))
							} else {
								a.toastAsync(tr("已清除所有信任裝置"))
							}
						}()
					})
				})
			})
		} else if a.settingsConfirm == "reset-id" {
			well(c).FillWidth().Padding(12, 14).Gap(10).Children(func() {
				ui.Text(c, tr("確定要重設配對身分？這會刪除接收器金鑰與自訂設定、立即重啟接收器，並讓所有裝置重新配對。")).
					FontSize(12.5).TextColor(colDanger)
				ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
					softButton(c, "set-confirm-cancel", nil, tr("取消"), false, func() { a.settingsConfirm = "" })
					softButton(c, "set-confirm-id", icons.power, tr("確認重設並重啟"), true, func() {
						a.settingsConfirm = ""
						if a.restartReceiver(func() error { return ResetIdentity(a.installDir) }, tr("接收器已重設配對身分")) {
							a.showSettings = false
							a.settingsDiscardConfirm = false
						} else {
							a.pendingToast = tr("接收器正在重新啟動，請稍候再操作")
						}
					})
				})
			})
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("語言"))
		langIdx := indexOf(allowedLanguages, a.prefs.Language)
		if segmentedField(c, "set-language", tr("介面顯示語言"), tr("切換後立即生效，不需重新啟動"),
			&langIdx, languageLabels...) {
			next := a.prefs
			next.Language = allowedLanguages[langIdx]
			a.savePrefs(next)
			a.setUILanguage(next.Language)
		}
	})
}

// configOptionLists map the config.json values onto the labels the settings
// dialog offers.
var (
	decoderModes   = []string{"auto", "software"}
	decoderLabels  = []string{"自動（硬體）", "軟體解碼"}
	colorRanges    = []string{"auto", "full", "limited"}
	colorLabels    = []string{"自動", "完整", "有限"}
	scaleFilters   = []string{"fast", "bilinear", "bicubic"}
	scaleLabels    = []string{"快速", "雙線性", "雙三次"}
	audioBuffers   = []string{"low", "balanced", "stable"}
	audioBufLabels = []string{"低延遲", "平衡", "穩定"}
)

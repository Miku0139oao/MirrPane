package main

import (
	"strconv"

	"github.com/egoist/mygo/ui"
)

func (a *mirrpaneApp) buildSettingsGraphics(c *ui.Context) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Padding(10, 14).Radius(radiusControl).
		Background(colWarn.Alpha(0.08)).Border(1, colWarn.Alpha(0.22)).Children(func() {
		statusDot(c, colWarn, 6)
		ui.Text(c, tr("這些設定會在接收器重新啟動後生效")).FontSize(12.5).TextColor(colWarn)
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("虛擬顯示器"))
		selectField(c, "set-res", tr("解析度"), "",
			&a.configDraft.resKey, resolutionOrder)
		fps := strconv.Itoa(a.configDraft.maxFps)
		fpsIdx := 0
		if fps == "30" {
			fpsIdx = 1
		}
		if segmentedField(c, "set-fps", tr("宣告幀率上限"), "",
			&fpsIdx, "60 fps", "30 fps") {
			if fpsIdx == 1 {
				a.configDraft.maxFps = 30
			} else {
				a.configDraft.maxFps = 60
			}
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("解碼與色彩"))
		decIdx := indexOf(decoderModes, a.configDraft.decoderMode)
		if segmentedField(c, "set-dec", tr("H.264 解碼"), "",
			&decIdx, trAll(decoderLabels)...) {
			a.configDraft.decoderMode = decoderModes[decIdx]
		}
		rangeIdx := indexOf(colorRanges, a.configDraft.colorRange)
		if segmentedField(c, "set-range", tr("輸入色彩範圍"), "",
			&rangeIdx, trAll(colorLabels)...) {
			a.configDraft.colorRange = colorRanges[rangeIdx]
		}
		filterIdx := indexOf(scaleFilters, a.configDraft.scaleFilter)
		if segmentedField(c, "set-filter", tr("YUV → RGBA 轉換"), "",
			&filterIdx, trAll(scaleLabels)...) {
			a.configDraft.scaleFilter = scaleFilters[filterIdx]
		}
		settingRow(c, tr("mDNS 廣播介面"), tr("介面索引（例如 12）或 IPv4（例如 192.168.1.10）；留空自動選擇"),
			func(d ui.Element) {
				describe(ui.TextInput(c.Key("set-broadcast-if"), &a.configDraft.broadcastInterface).
					Width(236).Font(fontMono).FontSize(12.5).Height(inputHeight).Label(tr("mDNS 廣播介面")).
					Placeholder(tr("自動")), d)
			})
	})
}

func (a *mirrpaneApp) buildSettingsRender(c *ui.Context) {
	settingsCard(c, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			sectionLabel(c, tr("外觀"))
			ui.Spacer(c)
			statusDot(c, colOK, 6)
			ui.Text(c, tr("即時生效")).FontSize(12.5).TextColor(colOK)
		})
		appearanceIdx := indexOf(allowedAppearances, a.prefs.Appearance)
		if segmentedField(c, "set-appearance", tr("外觀"), tr("跟隨系統，或固定淺色／深色"),
			&appearanceIdx, tr("跟隨系統"), tr("淺色"), tr("深色")) {
			next := a.prefs
			next.Appearance = allowedAppearances[appearanceIdx]
			a.savePrefs(next)
			a.setAppearanceSource(next.Appearance)
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("構圖"))
		fill := a.prefs.FillViewport
		if switchRow(c, "set-fill", tr("填滿視窗（Z）"), "", &fill) {
			next := a.prefs
			next.FillViewport = fill
			a.savePrefs(next)
		}
		flip := a.prefs.FlipHorizontal
		if switchRow(c, "set-flip", tr("水平翻轉（H）"), "", &flip) {
			next := a.prefs
			next.FlipHorizontal = flip
			a.savePrefs(next)
		}
		quality := samplingChoice(a.prefs.FilterQuality)
		qualityIdx := indexOf(samplingChoices, quality)
		if segmentedField(c, "set-qual", tr("縮放取樣"), "",
			&qualityIdx, trAll(samplingChoices)...) {
			next := a.prefs
			next.FilterQuality = filterQualityForChoice(samplingChoices[qualityIdx])
			a.savePrefs(next)
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("工具列與 HUD"))
		hud := a.prefs.ShowHud
		if switchRow(c, "set-hud", tr("顯示效能 HUD（I）"), "", &hud) {
			next := a.prefs
			next.ShowHud = hud
			a.savePrefs(next)
		}
		cornerIdx := indexOf(allowedHudCorners, a.prefs.HudCorner)
		if segmentedField(c, "set-corner", tr("HUD 位置"), "", &cornerIdx, tr("左上"), tr("右上"), tr("左下"), tr("右下")) {
			next := a.prefs
			next.HudCorner = allowedHudCorners[cornerIdx]
			a.savePrefs(next)
		}
		hideIdx := indexOf([]string{"0", "2", "4"}, strconv.Itoa(a.prefs.BarHideSeconds))
		if segmentedField(c, "set-hide", tr("工具列自動隱藏"), "",
			&hideIdx, tr("不隱藏"), tr("2 秒"), tr("4 秒")) {
			if v, err := strconv.Atoi([]string{"0", "2", "4"}[hideIdx]); err == nil {
				next := a.prefs
				next.BarHideSeconds = v
				a.savePrefs(next)
				if v == 0 {
					// Choosing 不隱藏 brings a hidden toolbar back at once.
					a.showLiveBar()
				}
			}
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("色彩"))
		brightness := a.prefs.Brightness
		contrast := a.prefs.Contrast
		saturation := a.prefs.Saturation
		// One compact row of three sliders: the tab fits the dialog without
		// scrolling at 800 px window height.
		ui.Row(c).FillWidth().Gap(16).Children(func() {
			ui.Column(c).Grow(1).Gap(4).Children(func() {
				ui.Row(c).FillWidth().Children(func() {
					ui.Text(c, tr("亮度")).FontSize(12.5).TextColor(colInk)
					ui.Spacer(c)
					ui.Textf(c, "%+.2f", brightness).Font(fontMono).FontSize(12.5).
						TextColor(colFaint).FontFeatures("tnum")
				})
				if sliderControlAnchored(c, "set-bri", &brightness, -0.3, 0.3, 0.0, tr("亮度")).FillWidth().Changed() {
					next := a.prefs
					next.Brightness = brightness
					a.savePrefs(next)
				}
			})
			ui.Column(c).Grow(1).Gap(4).Children(func() {
				ui.Row(c).FillWidth().Children(func() {
					ui.Text(c, tr("對比")).FontSize(12.5).TextColor(colInk)
					ui.Spacer(c)
					ui.Textf(c, "%.2f", contrast).Font(fontMono).FontSize(12.5).
						TextColor(colFaint).FontFeatures("tnum")
				})
				if sliderControlAnchored(c, "set-con", &contrast, 0.7, 1.4, 1.0, tr("對比")).FillWidth().Changed() {
					next := a.prefs
					next.Contrast = contrast
					a.savePrefs(next)
				}
			})
			ui.Column(c).Grow(1).Gap(4).Children(func() {
				ui.Row(c).FillWidth().Children(func() {
					ui.Text(c, tr("飽和度")).FontSize(12.5).TextColor(colInk)
					ui.Spacer(c)
					ui.Textf(c, "%.2f", saturation).Font(fontMono).FontSize(12.5).
						TextColor(colFaint).FontFeatures("tnum")
				})
				if sliderControlAnchored(c, "set-sat", &saturation, 0.5, 1.5, 1.0, tr("飽和度")).FillWidth().Changed() {
					next := a.prefs
					next.Saturation = saturation
					a.savePrefs(next)
				}
			})
		})
	})
}

// resetPicturePrefs restores the picture preferences to their defaults,
// keeping every preference the render tab does not own (audio, update,
// Android, recording, tray and startup settings), and re-applies the restored
// appearance source immediately.
func (a *mirrpaneApp) resetPicturePrefs() {
	def := DefaultUIPrefs()
	next := a.prefs
	next.Appearance = def.Appearance
	next.FilterQuality = def.FilterQuality
	next.Brightness = def.Brightness
	next.Contrast = def.Contrast
	next.Saturation = def.Saturation
	next.FlipHorizontal = def.FlipHorizontal
	next.FillViewport = def.FillViewport
	next.ShowHud = def.ShowHud
	next.HudCorner = def.HudCorner
	next.BarHideSeconds = def.BarHideSeconds
	a.savePrefs(next)
	a.setAppearanceSource(next.Appearance)
	a.pendingToast = tr("已重設畫面偏好")
}

package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
)

// audioDeviceLabel is how the device selector names a choice: the system
// default shows the current default device's name when the receiver knows
// it, and every other entry is the device name itself.
func audioDeviceLabel(name, def string) string {
	if name == "" {
		if def != "" {
			return tr("系統預設（") + def + tr("）")
		}
		return tr("系統預設")
	}
	return name
}

// audioDeviceOptions builds the selector's choices for the current selection.
// A selected device that is no longer present (unplugged since it was chosen)
// stays listed so the selector shows the saved choice instead of snapping to
// the default.
func audioDeviceOptions(devices []string, selected, def string) []string {
	opts := []string{audioDeviceLabel("", def)}
	seen := map[string]bool{"": true}
	for _, d := range devices {
		if !seen[d] {
			seen[d] = true
			opts = append(opts, d)
		}
	}
	if !seen[selected] {
		opts = append(opts, selected)
	}
	return opts
}

// audioDeviceName maps a selector label back to the device name the receiver
// API expects: "" for the system default option.
func audioDeviceName(label, def string) string {
	if label == audioDeviceLabel("", def) {
		return ""
	}
	return label
}

// loadAudioDevices fetches the receiver's playback devices and selection for
// the settings selector. It is a no-op in demo mode.
func (a *mirrpaneApp) loadAudioDevices() {
	if a.demo || a.closed.Load() || a.audioDevicesLoading {
		return
	}
	a.audioDevicesLoading = true
	go func() {
		list, err := a.sidecar.AudioDevices()
		a.dispatchUI(func() {
			a.audioDevicesLoading = false
			if err != nil {
				if errors.Is(err, ErrNotRunning) {
					a.audioDevicesErr = tr("接收器尚未就緒，請稍候")
				} else {
					a.audioDevicesErr = translateMessage(err.Error())
				}
				return
			}
			a.audioDevicesErr = ""
			a.audioDevices = list.Devices
			a.audioDeviceDefault = list.Default
			a.audioDeviceChoice = list.Selected
			a.audioDevicesLoaded = true
		})
	}()
}

// selectAudioDevice switches the receiver's playback device ("" restores the
// system default) and updates the selector from the receiver's answer.
func (a *mirrpaneApp) selectAudioDevice(name string) {
	if a.demo || a.audioDeviceBusy || a.closed.Load() {
		return
	}
	a.audioDeviceBusy = true
	go func() {
		list, err := a.sidecar.SetAudioDevice(name)
		a.dispatchUI(func() {
			a.audioDeviceBusy = false
			if err != nil {
				if errors.Is(err, ErrNotRunning) {
					a.pendingToast = tr("接收器尚未就緒，請稍候")
				} else {
					a.pendingToast = tr("切換音訊輸出裝置失敗：") + translateMessage(err.Error())
				}
				return
			}
			a.audioDevices = list.Devices
			a.audioDeviceDefault = list.Default
			a.audioDeviceChoice = list.Selected
			if list.Selected == "" {
				a.pendingToast = tr("音訊輸出：") + audioDeviceLabel("", list.Default)
			} else {
				a.pendingToast = tr("音訊輸出：") + list.Selected
			}
		})
	}()
}

// setSRT turns the receiver's LAN SRT output on or off and reports the
// result on the toast; the settings card follows the polled state.
var srtClientChoices = []int{0, 4, 8, 16}

func indexOfInt(list []int, v int) int {
	for i, x := range list {
		if x == v {
			return i
		}
	}
	return 0
}

// applySRTOptions sends the advanced SRT settings (passphrase, caller limit,
// bind address) together with the current enabled state.
func (a *mirrpaneApp) applySRTOptions(clearPassphrase bool) {
	if a.demo {
		a.toastAsync(tr("預覽模式無法設定 SRT 輸出"))
		return
	}
	if a.srtOptionBusy || a.closed.Load() {
		return
	}
	enabled := a.snap.State != nil && a.snap.State.SRTPort > 0
	var pass *string
	switch {
	case clearPassphrase:
		empty := ""
		pass = &empty
	case a.srtPassDraft != "":
		p := a.srtPassDraft
		pass = &p
	}
	maxClients := a.srtMaxChoice
	bind := strings.TrimSpace(a.srtBindDraft)
	a.srtOptionBusy = true
	go func() {
		st, err := a.sidecar.SetSRTOptions(enabled, pass, &maxClients, &bind)
		a.dispatchUI(func() {
			a.srtOptionBusy = false
			if err != nil {
				a.pendingToast = tr("SRT 選項設定失敗：") + translateMessage(err.Error())
				return
			}
			a.srtPassDraft = ""
			a.srtEncrypted = st.Encrypted
			a.srtMaxClients = st.MaxClients
			a.srtBindAddress = st.BindAddress
			a.srtMaxChoice = st.MaxClients
			a.srtBindDraft = st.BindAddress
			a.pendingToast = tr("已套用 SRT 選項")
		})
	}()
}

func (a *mirrpaneApp) setSRT(enabled bool) {
	if a.demo {
		a.toastAsync(tr("預覽模式無法啟用 SRT 輸出"))
		return
	}
	if a.closed.Load() {
		return
	}
	go func() {
		st, err := a.sidecar.SetSRT(enabled)
		if err != nil {
			a.toastAsync(tr("SRT 輸出設定失敗：") + translateMessage(err.Error()))
			return
		}
		switch {
		case st.Error != "":
			a.toastAsync(tr("SRT 輸出啟動失敗：") + translateMessage(st.Error))
		case st.Enabled:
			url := st.URL
			if url == "" {
				url = fmt.Sprintf(tr("srt://<本機 IP>:%d"), st.Port)
			}
			a.toastAsync(tr("SRT 輸出已啟用：") + url)
		default:
			a.toastAsync(tr("SRT 輸出已停用"))
		}
	}()
}

func (a *mirrpaneApp) buildSettingsAudio(c *ui.Context) {
	settingsCard(c, func() {
		sectionLabel(c, tr("輸出裝置"))
		if a.demo {
			ui.Text(c, tr("預覽模式不連接接收器，無法列出輸出裝置。")).FontSize(12.5).TextColor(colMuted)
			return
		}
		if !a.audioDevicesLoaded && !a.audioDevicesLoading && a.audioDevicesErr == "" {
			a.loadAudioDevices()
		}
		if a.audioDevicesErr != "" {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
				ui.Text(c, tr("無法取得輸出裝置：")+a.audioDevicesErr).FontSize(12.5).TextColor(colWarn).Grow(1)
				if softButton(c, "set-audio-retry", icons.refresh, tr("重試"), false, func() {
					a.audioDevicesErr = ""
					a.loadAudioDevices()
				}) {
				}
			})
			return
		}
		if !a.audioDevicesLoaded {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(9).Children(func() {
				ui.Spinner(c)
				ui.Text(c, tr("正在列出輸出裝置…")).FontSize(12.5).TextColor(colMuted)
			})
			return
		}
		opts := audioDeviceOptions(a.audioDevices, a.audioDeviceChoice, a.audioDeviceDefault)
		choice := audioDeviceLabel(a.audioDeviceChoice, a.audioDeviceDefault)
		settingRow(c, tr("播放裝置"), tr("切換後立即生效並儲存；裝置拔除時會自動改用系統預設"), func(d ui.Element) {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				sel := describe(ui.Select(c.Key("set-audio-dev"), &choice, opts).Width(236).Label(tr("播放裝置")).Disabled(a.audioDeviceBusy), d)
				if sel.Changed() {
					a.selectAudioDevice(audioDeviceName(choice, a.audioDeviceDefault))
				}
				if iconButtonQuiet(c, "set-audio-refresh", icons.refresh, tr("重新整理輸出裝置"), a.audioDevicesLoading, false).Clicked() {
					a.loadAudioDevices()
				}
			})
		})
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("播放"))
		vol := a.prefs.Volume
		settingRow(c, tr("音量"), fmt.Sprintf("%.0f%%", vol*100), func(ui.Element) {
			if sliderControl(c, "set-vol", &vol, 0, 1, tr("音量")).Width(236).Changed() {
				next := a.prefs
				next.Volume = vol
				next.Muted = vol <= 0.001
				a.savePrefs(next)
			}
		})
		muted := a.prefs.Muted
		if switchRow(c, "set-mute", tr("靜音輸出"), tr("保留音量設定，暫時關閉播放（M）"), &muted) {
			next := a.prefs
			next.Muted = muted
			a.savePrefs(next)
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, tr("延遲與緩衝"))
		bufIdx := indexOf(audioBuffers, a.configDraft.audioBuffer)
		if segmentedField(c, "set-buf", tr("抗抖動緩衝"), tr("重新啟動後生效"),
			&bufIdx, trAll(audioBufLabels)...) {
			a.configDraft.audioBuffer = audioBuffers[bufIdx]
		}
	})
}

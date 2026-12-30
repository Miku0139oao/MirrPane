package main

import (
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/adb"
	"github.com/egoist/mygo/ui"
)

// ---------- Android (scrcpy) session ----------

// androidState is the receiver's Android session state, if it reports one.
func (a *mirrpaneApp) androidState() *AndroidState {
	if st := a.snap.State; st != nil {
		return st.Android
	}
	return nil
}

// androidLive reports a running Android session that owns the display.
func (a *mirrpaneApp) androidLive() bool {
	st := a.snap.State
	s := a.androidState()
	return st != nil && st.Source == "android" && s != nil && s.Phase == "live"
}

// androidActive reports a session that is starting or running.
func (a *mirrpaneApp) androidActive() bool {
	s := a.androidState()
	return s != nil && (s.Phase == "connecting" || s.Phase == "live")
}

// androidDisplayOff reports that the phone panel is blanked while the
// session keeps mirroring and accepting input.
func (a *mirrpaneApp) androidDisplayOff() bool {
	s := a.androidState()
	return s != nil && s.Phase == "live" && s.DisplayOff
}

// androidDisplayOffTarget reports the panel state a toggle acts on: the
// user's last requested target while a request or snapshot poll is in flight,
// otherwise the receiver's polled state.
func (a *mirrpaneApp) androidDisplayOffTarget() bool {
	if a.androidDisplayHaveWant {
		return a.androidDisplayWantOff
	}
	return a.androidDisplayOff()
}

// toggleAndroidDisplay blanks or restores the phone panel. Rapid presses flip
// the requested target and one worker sends the resulting states in order, so
// two quick Ctrl+O presses alternate instead of both targeting the stale
// polled snapshot; the receiver's polled state reconciles the target once it
// arrives.
func (a *mirrpaneApp) toggleAndroidDisplay() {
	if a.demo {
		a.pendingToast = tr("預覽模式無法使用熄屏操控")
		return
	}
	a.androidDisplayWantOff = !a.androidDisplayOffTarget()
	a.androidDisplayHaveWant = true
	a.androidDisplayPresses++
	if !a.androidDisplayBusy {
		a.androidDisplayBusy = true
		a.sendAndroidDisplay()
	}
}

// sendAndroidDisplay sends the pending panel target through the sidecar. A
// press while the request is in flight updates androidDisplayWantOff; the
// completion then sends the newer target, so requests reach the receiver in
// press order and the last press wins. A failed request still carries the
// chain on when a press landed meanwhile; only a failure with no newer press
// settles the toggle and reports the error.
func (a *mirrpaneApp) sendAndroidDisplay() {
	wantOff := a.androidDisplayWantOff
	epoch := a.androidDisplayEpoch
	presses := a.androidDisplayPresses
	go func() {
		err := a.sidecar.AndroidDisplayPower(!wantOff)
		a.dispatchUI(func() {
			if epoch != a.androidDisplayEpoch {
				// The session ended while the request was in flight; its
				// answer no longer describes the current session.
				a.androidDisplaySettled.Add(1)
				return
			}
			if err != nil {
				if a.androidDisplayHaveWant && a.androidDisplayPresses != presses {
					// A press landed while this request was failing, so the
					// last requested target has not reached the receiver yet:
					// send it rather than dropping it.
					a.sendAndroidDisplay()
					return
				}
				a.androidDisplayBusy = false
				a.androidDisplayHaveWant = false
				// Already on the UI thread (dispatchUI); set the toast directly.
				a.pendingToast = tr("切換手機螢幕失敗：") + translateMessage(err.Error())
				a.androidDisplaySettled.Add(1)
				return
			}
			if a.androidDisplayHaveWant && a.androidDisplayWantOff != wantOff {
				// A newer press changed the target meanwhile: send it next.
				a.sendAndroidDisplay()
				return
			}
			a.androidDisplayBusy = false
			a.reconcileAndroidDisplay()
			if a.androidLive() {
				if wantOff {
					a.pendingToast = tr("手機螢幕已熄滅，畫面與操作不中斷")
				} else {
					a.pendingToast = tr("手機螢幕已點亮")
				}
			}
			a.androidDisplaySettled.Add(1)
		})
	}()
}

// reconcileAndroidDisplay drops the pending target once the polled receiver
// state agrees with it, or when the Android session ends (which also
// invalidates any request still in flight from that session).
func (a *mirrpaneApp) reconcileAndroidDisplay() {
	if !a.androidLive() {
		if a.androidDisplayHaveWant || a.androidDisplayBusy {
			a.androidDisplayHaveWant = false
			a.androidDisplayBusy = false
			a.androidDisplayEpoch++
		}
		return
	}
	if a.androidDisplayBusy || !a.androidDisplayHaveWant {
		return
	}
	if a.androidDisplayOff() == a.androidDisplayWantOff {
		a.androidDisplayHaveWant = false
	}
}

func (a *mirrpaneApp) openAndroid() {
	a.showSettings = false
	a.showLogs = false
	a.showShortcuts = false
	a.showAndroid = true
	a.showAndroidText = false
	a.androidErr = ""
	a.androidPolledAt = time.Time{}
	a.androidPollFastUntil = time.Time{}
	a.refreshAndroidDevices()
}

// refreshAndroidDevices reloads the device list and mDNS discovery on a
// worker and publishes the result to the UI. The prologue runs through
// dispatchUI so worker goroutines may call it too: androidLoading and
// androidErr are UI-thread state.
func (a *mirrpaneApp) refreshAndroidDevices() { a.refreshAndroidDevicesMode(false) }

// refreshAndroidDevicesQuiet polls in the background without toggling the
// visible loading state, so a steady device list does not rebuild the dialog
// every poll interval.
func (a *mirrpaneApp) refreshAndroidDevicesQuiet() { a.refreshAndroidDevicesMode(true) }

func (a *mirrpaneApp) refreshAndroidDevicesMode(quiet bool) {
	a.dispatchUI(func() {
		if a.demo {
			if !quiet {
				a.androidErr = tr("預覽模式無法使用 ADB；請從正式版連接 Android 裝置")
			}
			return
		}
		if quiet {
			if a.androidBGLoading {
				return
			}
			a.androidBGLoading = true
		} else {
			if a.androidLoading {
				return
			}
			a.androidLoading = true
			a.androidErr = ""
		}
		go func() {
			// Both are separate adb CLI runs (~50 ms each); run them
			// concurrently so the list appears in about one adb spawn.
			var (
				devices  []AndroidDevice
				services []AndroidMdnsService
				err      error
				wg       sync.WaitGroup
			)
			wg.Add(2)
			go func() {
				defer wg.Done()
				devices, err = a.sidecar.AndroidDevices()
			}()
			go func() {
				defer wg.Done()
				// mDNS discovery feeds the wireless section; losing it only
				// costs the auto-fill, so its error is not shown as the
				// dialog's error.
				services, _ = a.sidecar.AndroidMdns()
			}()
			wg.Wait()
			msg := ""
			if err != nil {
				log.Printf("mirrpane: android devices: %v", err)
				msg = androidDeviceErrorText(err.Error())
			}
			a.dispatchUI(func() {
				if quiet {
					a.androidBGLoading = false
				} else {
					a.androidLoading = false
				}
				a.androidDevices = devices
				a.androidMdns = services
				// Refresh the address to the current pairing service while it
				// is app-managed and the user is on the pairing tab: the
				// pairing port changes every time its window opens, so a value
				// kept from an earlier pairing would send the next code to a
				// dead port. A connect endpoint that a successful pair+connect
				// filled in (now shown on the connect tab) is not a pairing
				// address and must not be replaced by one.
				if a.androidWirelessTab == 0 && androidAddressManaged(a.androidAddress, a.androidAddressAuto) {
					if addr, ok := pickPairingAddress(services); ok {
						a.androidAddress, a.androidAddressAuto = addr, addr
					}
				}
				a.androidErr = msg
			})
		}()
	})
}

func (a *mirrpaneApp) connectAndroid(serial string) {
	if a.demo {
		a.pendingToast = tr("預覽模式無法連接 Android 裝置")
		return
	}
	a.androidErr = ""
	a.androidSuppressAuto = false
	a.androidConnectErr = ""
	a.androidConnectSerial = serial
	a.androidConnectWireless = false
	nextPrefs := a.prefs
	nextPrefs.AndroidLastSerial = serial
	if !isAndroidWirelessSerial(serial) {
		nextPrefs.AndroidLastAddress = ""
	}
	a.savePrefs(nextPrefs)
	maxSize := a.prefs.AndroidMaxSize
	maxFPS := a.prefs.AndroidMaxFPS
	bitRate := a.prefs.AndroidBitRate
	keepActive := a.prefs.AndroidKeepAwake
	clipboardSync := a.prefs.AndroidClipboardSync
	go func() {
		if err := a.sidecar.AndroidConnect(serial, maxSize, maxFPS, bitRate, keepActive, clipboardSync); err != nil {
			msg := translateMessage(err.Error())
			a.dispatchUI(func() {
				if a.androidConnectSerial == serial {
					a.androidConnectErr = msg
				}
				a.pendingToast = tr("連接 Android 失敗：") + msg
			})
		}
	}()
}

// handleAndroidDroppedFiles sends files dropped on the live Android window to
// the phone's Download folder through the receiver.
func (a *mirrpaneApp) handleAndroidDroppedFiles(paths []string) {
	if len(paths) == 0 {
		return
	}
	if a.demo {
		a.pendingToast = tr("預覽模式無法傳送檔案到手機")
		return
	}
	if a.androidPushBusy {
		a.pendingToast = tr("正在傳送檔案到手機，請稍候")
		return
	}
	names := make([]string, 0, len(paths))
	for _, p := range paths {
		names = append(names, filepath.Base(p))
	}
	a.androidPushBusy = true
	a.androidPushNames = names
	go func() {
		defer a.dispatchUI(func() {
			a.androidPushBusy = false
			a.androidPushNames = nil
		})
		res, err := a.sidecar.AndroidPushFiles(paths)
		if err != nil {
			a.toastAsync(tr("傳送檔案失敗：") + translateMessage(err.Error()))
			return
		}
		a.toastAsync(androidPushToast(res))
	}()
}

func (a *mirrpaneApp) disconnectAndroid() {
	if a.demo {
		return
	}
	a.androidSuppressAuto = true
	go func() {
		if err := a.sidecar.AndroidDisconnect(); err != nil {
			a.toastAsync(tr("中斷 Android 失敗：") + translateMessage(err.Error()))
		}
	}()
}

func (a *mirrpaneApp) pairAndroidWireless() {
	if a.demo || a.androidActionBusy != "" || adbMissingError(a.androidErr) {
		return
	}
	address := strings.TrimSpace(a.androidAddress)
	code := strings.TrimSpace(a.androidPairCode)
	if address == "" || code == "" {
		a.pendingToast = tr("請輸入配對位址與 6 位數配對碼")
		return
	}
	a.androidActionBusy = tr("正在配對…")
	known := a.androidMdns
	go func() {
		defer a.dispatchUI(func() { a.androidActionBusy = "" })
		guid, err := a.sidecar.AndroidPair(address, code)
		if err != nil {
			a.toastAsync(tr("配對失敗：") + translateMessage(err.Error()) + androidConnHint("pair", err, address, known))
			a.refreshAndroidDevices()
			return
		}
		// Pairing uses its own port. The connect service carries the same
		// guid, so mDNS finds the wireless-debugging endpoint without asking
		// the user to retype the port that changes on every toggle. Another
		// phone's record may already be listed, so poll until this device's
		// endpoint appears; never fall back to an unrelated host.
		services, ep, ok := a.waitConnectEndpoint(guid, address)
		if len(services) > 0 {
			a.dispatchUI(func() { a.androidMdns = services })
		}
		if !ok {
			a.toastAsync(tr("配對成功，但沒有找到可自動連線的無線偵錯服務；請填入手機無線偵錯主頁顯示的 IP:連接埠，按「無線連線」"))
			a.refreshAndroidDevices()
			return
		}
		if err := a.sidecar.AndroidWireless(ep); err != nil {
			a.toastAsync(tr("配對成功，但自動無線連線失敗：") + translateMessage(err.Error()) +
				androidConnHint("wireless", err, ep, services))
			a.refreshAndroidDevices()
			return
		}
		a.dispatchUI(func() {
			// Show the endpoint that just connected on the 已配對連線 tab; it
			// is not a pairing address, so later device refreshes leave it
			// alone.
			a.androidAddress, a.androidAddressAuto, a.androidWirelessTab = ep, ep, 1
			a.androidConnectSerial = ep
			a.androidConnectWireless = true
			next := a.prefs
			next.AndroidLastAddress = ep
			a.savePrefs(next)
		})
		a.toastAsync(tr("配對成功，已無線連線 ") + ep)
		a.refreshAndroidDevices()
	}()
}

// waitConnectEndpoint polls adb's mDNS view after a successful pair until it
// yields the endpoint of the device just paired: the connect record can
// trail the pairing dialog by a moment, and another phone's record may
// already be listed, so a non-empty answer alone is not enough.
func (a *mirrpaneApp) waitConnectEndpoint(guid, pairedAddr string) ([]AndroidMdnsService, string, bool) {
	var services []AndroidMdnsService
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(600 * time.Millisecond)
		}
		if latest, err := a.sidecar.AndroidMdns(); err == nil {
			services = latest
		}
		if ep, ok := pickConnectEndpoint(services, guid, pairedAddr); ok {
			return services, ep, true
		}
	}
	return services, "", false
}

func (a *mirrpaneApp) connectAndroidWireless() {
	if a.demo || a.androidActionBusy != "" || adbMissingError(a.androidErr) {
		return
	}
	address := strings.TrimSpace(a.androidAddress)
	if address == "" {
		a.pendingToast = tr("請輸入「IP:連接埠」")
		return
	}
	a.androidActionBusy = tr("正在連線…")
	a.androidConnectErr = ""
	a.androidConnectSerial = address
	a.androidConnectWireless = true
	known := a.androidMdns
	go func() {
		defer a.dispatchUI(func() { a.androidActionBusy = "" })
		if err := a.sidecar.AndroidWireless(address); err != nil {
			a.toastAsync(tr("無線連線失敗：") + translateMessage(err.Error()) + androidConnHint("wireless", err, address, known))
			return
		}
		a.toastAsync(tr("已無線連線 ") + address)
		a.dispatchUI(func() {
			next := a.prefs
			next.AndroidLastAddress = address
			a.savePrefs(next)
		})
		a.refreshAndroidDevices()
	}()
}

// androidDeviceLabel maps adb's state words onto the chips the dialog shows.
func androidDeviceLabel(state string) (string, ui.Color) {
	switch state {
	case "device":
		return tr("已授權"), colOK
	case "unauthorized":
		return tr("待授權"), colWarn
	case "offline":
		return tr("離線"), colDanger
	default:
		return state, colMuted
	}
}

// mDNS service types a phone advertises for wireless debugging: the pairing
// dialog listens on its own port, and adb connect needs the connect port.
const (
	mdnsPairingType = "_adb-tls-pairing._tcp"
	mdnsConnectType = "_adb-tls-connect._tcp"
)

// pickPairingAddress returns the advertised pairing endpoint when exactly one
// is on the network, so the dialog can pre-fill the address whose port
// changes every time the pairing window opens.
func pickPairingAddress(services []AndroidMdnsService) (string, bool) {
	var found []string
	for _, svc := range services {
		if svc.Type == mdnsPairingType {
			found = append(found, svc.Address)
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return "", false
}

// androidAddressManaged reports whether the current address may be replaced
// by a freshly discovered pairing service: the field is empty, or still holds
// the value the app itself wrote and the user has not edited it.
func androidAddressManaged(addr, auto string) bool {
	return addr == "" || (auto != "" && addr == auto)
}

// pickConnectEndpoint chooses the _adb-tls-connect service belonging to the
// device that was just paired: the pairing guid names the service exactly,
// and without a guid match only an unambiguous same-host endpoint counts.
// Endpoints on other hosts never qualify — they belong to other phones — so
// the caller reports "no connect service" instead of connecting to the wrong
// device.
func pickConnectEndpoint(services []AndroidMdnsService, guid, pairedAddr string) (string, bool) {
	var onHost []string
	for _, svc := range services {
		if svc.Type != mdnsConnectType {
			continue
		}
		if guid != "" && svc.Name == guid {
			return svc.Address, true
		}
		if pairedAddr != "" && adb.SameEndpointHost(pairedAddr, svc.Address) {
			onHost = append(onHost, svc.Address)
		}
	}
	if len(onHost) == 1 {
		return onHost[0], true
	}
	return "", false
}

// androidConnHint explains the address mistakes behind the two frequent
// wireless-debugging failures: the pairing and connect ports are different,
// the pairing port dies with its window, and every toggle of wireless
// debugging changes the connect port.
func androidConnHint(action string, err error, addr string, services []AndroidMdnsService) string {
	msg := err.Error()
	refused := strings.Contains(msg, "cannot connect") ||
		strings.Contains(msg, "failed to connect") ||
		strings.Contains(msg, "refused") ||
		strings.Contains(msg, "拒絕連線") ||
		strings.Contains(msg, "10061")
	var svcType string
	for _, svc := range services {
		if svc.Address == addr {
			svcType = svc.Type
			break
		}
	}
	switch action {
	case "pair":
		if svcType == mdnsConnectType {
			return tr("；這是「連線」用的位址。配對請用「使用配對碼配對裝置」視窗顯示的 IP:連接埠")
		}
		if refused || strings.Contains(msg, "protocol fault") {
			return tr("；無法連上配對埠。請確認「使用配對碼配對裝置」視窗仍開著（關閉即失效），並使用該視窗顯示的 IP:連接埠")
		}
	case "wireless":
		if svcType == mdnsPairingType {
			return tr("；這是「配對」視窗的位址。請先按「配對」；連線請用無線偵錯主頁（或下方已發現服務）的 IP:連接埠")
		}
		if refused {
			return tr("；連線遭拒代表該埠沒有服務在監聽。請確認無線偵錯仍開啟，並以手機目前顯示的 IP:連接埠為準（重新開啟無線偵錯後埠號會改變）")
		}
	}
	return ""
}

// adbMissingError reports whether msg is the receiver's missing-adb error
// ("adb: executable not found; set MIRRPANE_ADB or install Android
// platform-tools") and not some other adb failure, so an installed-but-broken
// adb keeps the wireless flow enabled instead of being answered with an
// install hint.
func adbMissingError(msg string) bool {
	return strings.Contains(msg, "executable not found") || strings.Contains(msg, "找不到 adb") || strings.Contains(msg, "adb not found")
}

// androidDeviceErrorText is what the Android dialog shows when listing devices
// failed. The missing-adb message is translated (and still satisfies
// adbMissingError, so the one-click install controls appear); other errors
// pass through as the receiver reported them, mapped where known.
func androidDeviceErrorText(msg string) string {
	if adbMissingError(msg) {
		return tr("找不到 adb（Android Platform Tools）")
	}
	return translateMessage(msg)
}

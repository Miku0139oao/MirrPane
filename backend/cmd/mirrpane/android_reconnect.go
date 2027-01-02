package main

import (
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/adb"
)

// isAndroidWirelessSerial reports whether serial is an ip:port endpoint rather
// than a USB serial number.
func isAndroidWirelessSerial(serial string) bool {
	_, _, err := adb.ParseEndpoint(serial)
	return err == nil
}

// syncAndroidAutoReconnect starts or stops the background reconnect loop to
// match the preference. Runs on the UI thread (WhenReady or a settings toggle).
func (a *mirrpaneApp) syncAndroidAutoReconnect() {
	want := !a.demo && a.prefs.AndroidAutoReconnect
	if want && a.androidReconnectStop == nil {
		stop := make(chan struct{})
		a.androidReconnectStop = stop
		a.workers.Add(1)
		go a.androidAutoReconnectLoop(stop)
	} else if !want && a.androidReconnectStop != nil {
		close(a.androidReconnectStop)
		a.androidReconnectStop = nil
	}
}

// stopAndroidAutoReconnect ends the loop during shutdown.
func (a *mirrpaneApp) stopAndroidAutoReconnect() {
	if a.androidReconnectStop != nil {
		close(a.androidReconnectStop)
		a.androidReconnectStop = nil
	}
}

// reconnectStopped reports whether the loop must end: the app is shutting down
// or the preference was turned off.
func (a *mirrpaneApp) reconnectStopped(stop <-chan struct{}) bool {
	if a.closed.Load() {
		return true
	}
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// reconnectProbeAllowed asks the UI thread whether the loop may probe now and
// for which device. The answer travels through a buffered channel: one that
// comes after the timeout is dropped and never touches the returned values.
func (a *mirrpaneApp) reconnectProbeAllowed(stop <-chan struct{}) (serial, addr string, ready, stopped bool) {
	if a.reconnectStopped(stop) {
		return "", "", false, true
	}
	type target struct{ serial, addr string }
	answer := make(chan target, 1)
	a.dispatchUI(func() {
		var t target
		defer func() { answer <- t }()
		if a.closed.Load() || a.demo || !a.prefs.AndroidAutoReconnect || a.androidSuppressAuto ||
			a.androidActive() || a.androidActionBusy != "" {
			return
		}
		if p := a.snap.Phase; p == PhaseLive || p == PhaseConnecting || p == PhaseInterrupted {
			return
		}
		t = target{a.prefs.AndroidLastSerial, a.prefs.AndroidLastAddress}
	})
	select {
	case t := <-answer:
		return t.serial, t.addr, t != target{}, false
	case <-stop:
		return "", "", false, true
	case <-time.After(time.Second):
		return "", "", false, false
	}
}

// androidAutoReconnectLoop reconnects the last Android device when it appears
// again over USB or wireless debugging. It only probes adb while enabled, idle
// (no active session or AirPlay stream), and not suppressed by a manual
// disconnect.
func (a *mirrpaneApp) androidAutoReconnectLoop(stop <-chan struct{}) {
	defer a.workers.Done()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		serial, addr, ready, stopped := a.reconnectProbeAllowed(stop)
		if stopped {
			return
		}
		if !ready {
			continue
		}
		devices, err := a.sidecar.AndroidDevices()
		if a.reconnectStopped(stop) {
			return
		}
		if err != nil {
			continue
		}
		target := ""
		if serial != "" {
			for _, d := range devices {
				if d.Serial == serial && d.State == "device" {
					target = d.Serial
					break
				}
			}
		}
		if target == "" && addr != "" {
			for _, d := range devices {
				if d.Serial == addr && d.State == "device" {
					target = d.Serial
					break
				}
			}
		}
		wireless := false
		if target == "" && addr != "" {
			services, err := a.sidecar.AndroidMdns()
			if a.reconnectStopped(stop) {
				return
			}
			if err == nil {
				var matches []string
				for _, svc := range services {
					if svc.Type != mdnsConnectType {
						continue
					}
					if svc.Address == addr {
						matches = []string{svc.Address}
						break
					}
					if adb.SameEndpointHost(addr, svc.Address) {
						matches = append(matches, svc.Address)
					}
				}
				if len(matches) == 1 {
					_, _, stillReady, stopped := a.reconnectProbeAllowed(stop)
					if stopped {
						return
					}
					if !stillReady {
						continue
					}
					if err := a.sidecar.AndroidWireless(matches[0]); err == nil {
						target = matches[0]
						wireless = true
					}
					if a.reconnectStopped(stop) {
						return
					}
				}
			}
		}
		if target == "" {
			continue
		}
		targetCopy, wirelessCopy := target, wireless
		a.dispatchUI(func() {
			if a.closed.Load() || a.demo || !a.prefs.AndroidAutoReconnect || a.androidSuppressAuto ||
				a.androidActive() || a.androidActionBusy != "" {
				return
			}
			if p := a.snap.Phase; p == PhaseLive || p == PhaseConnecting || p == PhaseInterrupted {
				return
			}
			if wirelessCopy {
				a.pendingToast = tr("正在自動重新連線 Android：") + targetCopy
			}
			a.connectAndroid(targetCopy)
		})
	}
}

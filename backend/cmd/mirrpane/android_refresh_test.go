package main

import (
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/egoist/mygo/ui"
)

// refreshAndroidDevices asks the receiver for adb devices and mDNS discovery
// concurrently: the two adb CLI runs (~50 ms each) must overlap instead of
// adding up.
func TestRefreshAndroidDevicesRunsBothQueriesConcurrently(t *testing.T) {
	var inFlight, peak atomic.Int32
	handler := func(method string, params json.RawMessage) (any, error) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
		inFlight.Add(-1)
		switch method {
		case "android.devices":
			return rawResult(`{"devices":[{"serial":"SER1","state":"device","model":"Pixel"}]}`), nil
		case "android.mdns":
			return rawResult(`{"services":[{"name":"adb-1","type":"_adb-tls-pairing._tcp","address":"192.168.1.50:40001"}]}`), nil
		default:
			return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
		}
	}

	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	drain := queueTestUI(a)
	useFakeReceiver(a.sidecar, newFakeReceiver(t, handler))

	start := time.Now()
	a.refreshAndroidDevices()
	waitFor(t, "the device list to load", func() bool {
		drain()
		return len(a.androidDevices) == 1 && len(a.androidMdns) == 1 && !a.androidLoading
	})
	if elapsed := time.Since(start); elapsed > 260*time.Millisecond {
		t.Fatalf("refresh took %v; the two adb queries did not run concurrently", elapsed)
	}
	if peak.Load() < 2 {
		t.Fatalf("peak concurrent queries = %d, want 2", peak.Load())
	}
	if a.androidDevices[0].Serial != "SER1" || a.androidMdns[0].Address != "192.168.1.50:40001" {
		t.Fatalf("devices=%+v mdns=%+v", a.androidDevices, a.androidMdns)
	}
}

func TestConnectAndroidSnapshotsPrefsAndKeepsRetrySerial(t *testing.T) {
	var got struct {
		Serial  string `json:"serial"`
		MaxSize int    `json:"maxSize"`
		MaxFPS  int    `json:"maxFps"`
		BitRate int    `json:"bitRate"`
	}
	done := make(chan struct{}, 1)
	handler := func(method string, params json.RawMessage) (any, error) {
		if method == "android.connect" {
			_ = json.Unmarshal(params, &got)
			select {
			case done <- struct{}{}:
			default:
			}
			return nil, airplayrpc.Errorf(airplayrpc.CodeInternal, "device offline")
		}
		return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
	}

	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	drain := queueTestUI(a)
	useFakeReceiver(a.sidecar, newFakeReceiver(t, handler))
	a.prefs.AndroidMaxSize = 1920
	a.prefs.AndroidMaxFPS = 60
	a.prefs.AndroidBitRate = 8_000_000

	a.connectAndroid("SER-USB")
	// Mutate prefs immediately after starting the async connect to catch races.
	a.prefs.AndroidMaxSize = 1280
	a.prefs.AndroidMaxFPS = 30
	a.prefs.AndroidBitRate = 2_000_000

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for android.connect")
	}
	waitFor(t, "android.connect failure to reach UI", func() bool {
		drain()
		return a.androidConnectErr != ""
	})
	if a.androidConnectSerial != "SER-USB" {
		t.Fatalf("androidConnectSerial = %q, want SER-USB for retry button", a.androidConnectSerial)
	}
	if got.Serial != "SER-USB" || got.MaxSize != 1920 || got.MaxFPS != 60 || got.BitRate != 8_000_000 {
		t.Fatalf("android.connect got %+v, want snapshotted prefs (1920/60/8000000)", got)
	}
}

func TestShowAndroidTextBlocksEscapeAndClearedByOtherModals(t *testing.T) {
	a, view := androidLiveTestApp(t)
	a.fullscreen = true
	a.showAndroidText = true
	view.Frame()
	view.Key(0, ui.KeyEscape)
	if !a.fullscreen {
		t.Fatal("Escape while showAndroidText was open exited fullscreen")
	}

	for _, open := range []func(){a.openSettings, a.openLogs, a.openAndroid, a.openShortcuts} {
		a.showAndroidText = true
		open()
		if a.showAndroidText {
			t.Fatal("opening another modal left showAndroidText open")
		}
	}
}

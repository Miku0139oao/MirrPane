package main

import (
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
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
	useFakeReceiver(a.sidecar, newFakeReceiver(t, handler))

	start := time.Now()
	a.refreshAndroidDevices()
	waitFor(t, "the device list to load", func() bool {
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

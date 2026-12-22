package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// refreshAndroidDevices asks the receiver for adb devices and mDNS discovery
// concurrently: the two adb CLI runs (~50 ms each) must overlap instead of
// adding up.
func TestRefreshAndroidDevicesRunsBothQueriesConcurrently(t *testing.T) {
	var inFlight, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
		inFlight.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/android/devices":
			_, _ = w.Write([]byte(`{"devices":[{"serial":"SER1","state":"device","model":"Pixel"}]}`))
		case "/api/android/mdns":
			_, _ = w.Write([]byte(`{"services":[{"name":"adb-1","type":"_adb-tls-pairing._tcp","address":"192.168.1.50:40001"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	a.sidecar.mu.Lock()
	a.sidecar.baseURL = srv.URL
	a.sidecar.mu.Unlock()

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

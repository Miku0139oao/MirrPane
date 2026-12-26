package main

import (
	"image"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestToolbarAutoHideAfterPointerClick(t *testing.T) {
	a, view := liveTestApp(t)
	a.prefs.BarHideSeconds = 2
	a.barVisible = true
	a.barLastMove = view.Now()
	if err := view.Click("靜音 (M)"); err != nil {
		t.Fatalf("click mute: %v", err)
	}
	view.Frame()
	if a.barFocused {
		t.Fatal("a pointer click on a toolbar button pinned the bar as keyboard-focused")
	}
	view.Move(450, 500)
	view.Frame()
	a.barLastMove = view.Now().Add(-3 * time.Second)
	view.Frame()
	if a.barVisible {
		t.Fatal("toolbar did not auto-hide after a pointer click on a button")
	}
}

func TestToolbarKeyboardFocusStaysVisible(t *testing.T) {
	a, view := liveTestApp(t)
	a.prefs.BarHideSeconds = 2
	a.barVisible = true
	view.Frame()
	view.Key(0, ui.KeyF10)
	view.Frame()
	view.Move(450, 500)
	view.Frame()
	a.barLastMove = view.Now().Add(-3 * time.Second)
	view.Frame()
	if !a.barVisible {
		t.Fatal("toolbar auto-hid while its control had keyboard focus")
	}
}

func TestAndroidConnectionErrorStaysInDialog(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{image.NewRGBA(image.Rect(0, 0, 8, 8))}, true)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	a.showAndroid = true
	warn := "Android 連線失敗：boom"
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &ReceiverState{
		Status: "idle", Android: &AndroidState{Phase: "connecting", Serial: "SER1"},
	}})
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &ReceiverState{
		Status: "idle", Android: &AndroidState{Phase: "error", Serial: "SER1", Error: "boom"},
	}})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !view.HasText(warn) {
		t.Fatalf("dialog did not keep the Android error: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "重試"); !ok {
		t.Fatalf("dialog missing retry action: %v", view.AccessAll())
	}
	// A background refresh clears androidErr but must not clear the connection
	// failure.
	a.androidErr = ""
	view.Frame()
	if !view.HasText(warn) {
		t.Fatalf("connection error disappeared after a device refresh: %v", view.Texts())
	}
}

type orderedRoundTripper struct {
	mu      sync.Mutex
	next    int
	started []chan struct{}
	release []chan struct{}
}

func (rt *orderedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	i := rt.next
	rt.next++
	rt.mu.Unlock()
	rt.started[i] <- struct{}{}
	<-rt.release[i]
	body := `{"tag_name":"v99.0.0","html_url":"https://github.com/Miku0139oao/MirrPane/releases/tag/v99.0.0","draft":false,"prerelease":false}`
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

// A superseded update check finishing before the newest one must not clear
// updateChecking while the newest request is still in flight.
func TestStaleUpdateCheckKeepsCheckingFlag(t *testing.T) {
	rt := &orderedRoundTripper{
		started: []chan struct{}{make(chan struct{}), make(chan struct{})},
		release: []chan struct{}{make(chan struct{}), make(chan struct{})},
	}
	prevClient := updateHTTPClient
	updateHTTPClient = &http.Client{Transport: rt}
	t.Cleanup(func() { updateHTTPClient = prevClient })

	a := newMirrPaneApp(t.TempDir(), nil, false)
	t.Cleanup(a.shutdown)
	a.updateChecking = true
	first := a.runUpdateCheck(true)
	<-rt.started[0]
	second := a.runUpdateCheck(true)
	<-rt.started[1]

	// Let the older check finish first: it must not clear the spinner.
	close(rt.release[0])
	<-first
	if !a.updateChecking {
		t.Fatal("stale update check cleared updateChecking while the newer request was still running")
	}
	close(rt.release[1])
	<-second
	if a.updateChecking {
		t.Fatal("newest update check did not clear updateChecking")
	}
}

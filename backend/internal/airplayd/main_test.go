package airplayd

import (
	"io"
	"log"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
)

// Only a live AirPlay session preempts Android. StatusConnecting comes from
// unauthenticated /fp-setup and pair-setup probes (including abandoned pairing
// attempts), which must not end an Android mirror and its recording.
func TestHandleStatePreemptsAndroidOnlyWhenAirPlayIsLive(t *testing.T) {
	state := newRuntimeState()
	am := newAndroidManager(log.New(io.Discard, "", 0), nil, state, nil, nil, nil, nil)
	var cancels atomic.Int32
	am.mu.Lock()
	am.phase = androidLive
	am.cancel = func() { cancels.Add(1) }
	am.runDone = make(chan struct{})
	close(am.runDone)
	am.mu.Unlock()

	wiring := &receiverWiring{
		state:   state,
		android: am,
		running: func() *receiver.Receiver { return nil },
	}

	wiring.handleState(receiver.StatusConnecting, "fairplay setup")
	if cancels.Load() != 0 || am.Status().Phase != androidLive {
		t.Fatalf("an AirPlay probe stopped the Android session: cancels=%d phase=%q", cancels.Load(), am.Status().Phase)
	}
	if status, _, _, _ := state.snapshot(); status != receiver.StatusConnecting {
		t.Fatalf("state after connecting = %v", status)
	}

	wiring.handleState(receiver.StatusLive, "mirroring")
	if cancels.Load() != 1 || am.Status().Phase != androidIdle {
		t.Fatalf("a live AirPlay session did not preempt Android: cancels=%d phase=%q", cancels.Load(), am.Status().Phase)
	}
}

// The quit control method answers {"ok":true} and then signals the shutdown
// path the stop signal uses; it is inert when the control surface has no quit
// channel.
func TestQuitMethodSignalsShutdownAfterResponding(t *testing.T) {
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	quit := make(chan struct{}, 1)
	api := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, nil, quit)

	body := mustControl(t, api, "quit", nil)
	if strings.TrimSpace(string(body)) != `{"ok":true}` {
		t.Fatalf("quit = %s", body)
	}
	select {
	case <-quit:
	case <-time.After(2 * time.Second):
		t.Fatal("quit did not signal the shutdown path")
	}

	// Without a quit channel the method still answers and does not panic.
	noQuit := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, nil, nil)
	if body := mustControl(t, noQuit, "quit", nil); strings.TrimSpace(string(body)) != `{"ok":true}` {
		t.Fatalf("quit without a quit channel = %s", body)
	}
}

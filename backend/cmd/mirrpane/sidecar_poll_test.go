package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/frames"
)

// tickFor asks for the fast poll while a connection is in progress and
// returns to the slow interval once the receiver is live or idle.
func TestTickForAdaptsIntervalToPhase(t *testing.T) {
	var status atomic.Value
	status.Store(`{"status":"connecting"}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(status.Load().(string)))
	}))
	defer srv.Close()
	s := NewSidecar(t.TempDir(), nil)
	s.mu.Lock()
	s.baseURL = srv.URL
	s.mu.Unlock()

	delay, live := s.tickFor(t.Context(), 0)
	if live || delay != pollIntervalConnecting {
		t.Fatalf("connecting: delay=%v live=%v, want %v false", delay, live, pollIntervalConnecting)
	}
	status.Store(`{"status":"live"}`)
	delay, live = s.tickFor(t.Context(), 0)
	if !live || delay != pollInterval {
		t.Fatalf("live: delay=%v live=%v, want %v true", delay, live, pollInterval)
	}
	status.Store(`{"status":"idle"}`)
	delay, live = s.tickFor(t.Context(), 0)
	if live || delay != pollInterval {
		t.Fatalf("idle: delay=%v live=%v, want %v false", delay, live, pollInterval)
	}
}

// A picture published into the frame section wakes the poll at once, so the
// UI learns the session is live without waiting for the next periodic poll.
func TestPollLoopWakesOnPublishedFrame(t *testing.T) {
	name := fmt.Sprintf(`Local\MirrPanePollWake-%d`, os.Getpid())
	pub, err := frames.NewPublisher(name, 16, 16)
	if err != nil {
		t.Skipf("frames publisher unavailable: %v", err)
	}
	defer pub.Close()

	var live atomic.Bool
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if live.Load() {
			_, _ = w.Write([]byte(`{"status":"live"}`))
		} else {
			_, _ = w.Write([]byte(`{"status":"idle"}`))
		}
	}))
	defer srv.Close()

	col := &snapshots{}
	s := NewSidecar(t.TempDir(), col.add)
	s.mapping = name
	s.mu.Lock()
	s.baseURL = srv.URL
	s.mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	trigger := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		s.pollLoop(ctx, 0, trigger)
		close(done)
	}()

	// Wait for two periodic polls: the first is immediate, the second one
	// slow interval later. The watcher has the section open by then, and the
	// next periodic poll is another full interval away.
	deadline := time.Now().Add(2 * time.Second)
	for requests.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if requests.Load() < 2 {
		t.Fatal("poll loop did not poll twice")
	}
	if snap, ok := col.last(); !ok || snap.Phase != PhaseWaiting {
		t.Fatalf("snapshot before publish = %+v ok=%v, want waiting", snap, ok)
	}

	live.Store(true)
	start := time.Now()
	if err := pub.Publish(16, 16, 16*4, make([]byte, 16*16*4)); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	for {
		if snap, ok := col.last(); ok && snap.Phase == PhaseLive {
			break
		}
		if time.Since(start) > 150*time.Millisecond {
			t.Fatalf("live snapshot not seen within 150ms of publishing a frame (periodic poll is %v)", pollInterval)
		}
		time.Sleep(2 * time.Millisecond)
	}
	// Once live, published frames must not keep waking polls.
	atLive := requests.Load()
	time.Sleep(120 * time.Millisecond)
	if got := requests.Load(); got != atLive {
		t.Fatalf("live session triggered %d extra polls on published frames", got-atLive)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("poll loop did not stop")
	}
}

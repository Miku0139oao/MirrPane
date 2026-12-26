package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
)

// A ready event from a previous launch is ignored; the current launch's ready
// event marks the control channel usable; an unexpected exit clears it.
func TestReadyEventGenerationLifecycle(t *testing.T) {
	client := newFakeReceiver(t, func(method string, params json.RawMessage) (any, error) {
		return rawResult(`{"status":"idle"}`), nil
	})
	s := NewSidecar(t.TempDir(), nil)
	s.mu.Lock()
	s.gen = 4
	s.rpc = client
	s.mu.Unlock()

	s.handleEvent(3, "ready", nil)
	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()
	if ready {
		t.Fatal("stale ready event marked the sidecar ready")
	}

	s.handleEvent(4, "ready", nil)
	s.mu.Lock()
	ready = s.ready
	s.mu.Unlock()
	if !ready {
		t.Fatal("current ready event was ignored")
	}
	// A duplicate ready event is harmless.
	s.handleEvent(4, "ready", nil)

	// An unexpected exit clears the channel.
	s.handleExit(4, errors.New("exit status 7"))
	s.mu.Lock()
	rpc, ready := s.rpc, s.ready
	s.mu.Unlock()
	if rpc != nil || ready {
		t.Fatalf("exit retained rpc=%v ready=%v", rpc != nil, ready)
	}
}

func TestStopClearsControlChannel(t *testing.T) {
	client := newFakeReceiver(t, func(method string, params json.RawMessage) (any, error) {
		return rawResult(`{"status":"idle"}`), nil
	})
	s := NewSidecar(t.TempDir(), nil)
	s.mu.Lock()
	s.rpc = client
	s.ready = true
	s.mu.Unlock()
	s.stopLocked()
	s.mu.Lock()
	rpc, ready := s.rpc, s.ready
	s.mu.Unlock()
	if rpc != nil || ready {
		t.Fatalf("stopLocked retained rpc=%v ready=%v", rpc != nil, ready)
	}
}

// Every sidecar operation travels over the control channel as one named
// method with the expected params; nothing is sent over a network socket.
func TestSidecarUsesControlMethodsAndParams(t *testing.T) {
	var mu sync.Mutex
	methods := map[string]int{}
	paramsSeen := map[string]string{}
	client := newFakeReceiver(t, func(method string, params json.RawMessage) (any, error) {
		mu.Lock()
		methods[method]++
		if _, ok := paramsSeen[method]; !ok {
			paramsSeen[method] = string(params)
		}
		mu.Unlock()
		switch method {
		case "state":
			return rawResult(`{"status":"idle"}`), nil
		case "artwork":
			return map[string]string{
				"data": base64.StdEncoding.EncodeToString([]byte("\xff\xd8\xffjpeg")),
				"mime": "image/jpeg",
			}, nil
		case "audio.devices":
			return rawResult(`{"selected":"","devices":[],"default":""}`), nil
		case "trust.list":
			return rawResult(`{"senders":[{"fingerprint":"sha256:aa","label":"iPhone"}]}`), nil
		default:
			return map[string]bool{"ok": true}, nil
		}
	})

	s := NewSidecar(t.TempDir(), nil)
	useFakeReceiver(s, client)

	if _, live := s.tickFor(t.Context(), 0); live {
		t.Fatal("idle state reported live")
	}
	if data, err := s.FetchArtwork(); err != nil || string(data) != "\xff\xd8\xffjpeg" {
		t.Fatalf("FetchArtwork = %q, %v", data, err)
	}
	muted := true
	if err := s.SetAudio(&muted, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TrustedSenders(); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeTrustedSender("sha256:aa"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAudioDevice("Speakers"); err != nil {
		t.Fatal(err)
	}
	if !requestQuit(client) {
		t.Fatal("requestQuit was refused")
	}

	wantMethods := []string{
		"state", "artwork", "audio.set", "disconnect",
		"trust.list", "trust.revoke", "audio.device", "quit",
	}
	mu.Lock()
	defer mu.Unlock()
	for _, method := range wantMethods {
		if methods[method] != 1 {
			t.Errorf("method %s called %d times, want 1", method, methods[method])
		}
	}
	for method, want := range map[string]string{
		"audio.set":    `{"muted":true}`,
		"trust.revoke": `{"fingerprint":"sha256:aa"}`,
		"audio.device": `{"name":"Speakers"}`,
		"disconnect":   "",
		"quit":         "",
		"state":        "",
		"artwork":      "",
	} {
		if got := paramsSeen[method]; got != want {
			t.Errorf("%s params = %q, want %q", method, got, want)
		}
	}
}

// A receiver error on state surfaces as a poll failure without bogus state;
// once the receiver recovers the next poll publishes live state again.
func TestSidecarPollFailureWhenReceiverRejectsState(t *testing.T) {
	var mu sync.Mutex
	fail := true
	client := newFakeReceiver(t, func(method string, params json.RawMessage) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return nil, airplayrpc.Unavailable("receiver not ready")
		}
		return rawResult(`{"status":"live"}`), nil
	})
	col := &snapshots{}
	s := NewSidecar(t.TempDir(), col.add)
	useFakeReceiver(s, client)
	s.mu.Lock()
	s.lastProgress = time.Now().Add(-time.Minute)
	s.mu.Unlock()

	if _, live := s.tickFor(t.Context(), s.gen); live {
		t.Fatal("failed state call was treated as live")
	}
	if last, ok := col.last(); !ok || last.Phase != PhaseFailed || last.State != nil {
		t.Fatalf("failed poll snapshot = %+v ok=%v, want failure without state", last, ok)
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	delay, live := s.tickFor(t.Context(), s.gen)
	if !live || delay != pollInterval {
		t.Fatalf("recovered receiver: delay=%v live=%v", delay, live)
	}
}

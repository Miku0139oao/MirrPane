package main

import (
	"bytes"
	"encoding/json"
	"sync"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
)

// A full input queue must never drop key-down/key-up events: only pointer
// moves are coalesced. Previously a 128-slot channel discarded the release
// event under backpressure and left a finger or key stuck on the phone.
func TestAndroidInputNeverDropsNonMoveEvents(t *testing.T) {
	var mu sync.Mutex
	var got []AndroidInput
	first := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	handler := func(method string, params json.RawMessage) (any, error) {
		if method != "android.input" {
			return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
		}
		events, err := decodeTestAndroidInputs(bytes.NewReader(params))
		if err != nil {
			return nil, airplayrpc.BadRequest("bad request")
		}
		for _, in := range events {
			if in.Kind == "touch" && in.Action == "down" {
				once.Do(func() { close(first) })
				<-release
			}
			mu.Lock()
			got = append(got, in)
			mu.Unlock()
		}
		return map[string]bool{"ok": true}, nil
	}

	a := androidRecordingApp(t, handler, false, false)
	a.forwardInput(AndroidInput{Kind: "touch", Action: "down", X: 1, Y: 1})
	<-first
	for i := 0; i < 140; i++ {
		a.forwardInput(AndroidInput{Kind: "key", Action: "down", Keycode: 67})
		a.forwardInput(AndroidInput{Kind: "key", Action: "up", Keycode: 67})
	}
	a.forwardInput(AndroidInput{Kind: "touch", Action: "up", X: 2, Y: 2})
	close(release)
	waitFor(t, "all 282 queued events", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 282
	})
	mu.Lock()
	defer mu.Unlock()
	if got[len(got)-1].Kind != "touch" || got[len(got)-1].Action != "up" {
		t.Fatalf("last event = %+v, want touch up", got[len(got)-1])
	}
}

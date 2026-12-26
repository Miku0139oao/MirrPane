package main

import (
	"bytes"
	"encoding/json"
	"sync"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
)

// A burst of pointer moves queued while a request is in flight reaches the
// receiver as the newest position only; scrolls and the release keep their
// order around it.
func TestAndroidInputCoalescesQueuedMoves(t *testing.T) {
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
			if in.Action == "down" {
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
	for i := 0; i < 10; i++ {
		a.forwardInput(AndroidInput{Kind: "touch", Action: "move", X: 10 + i, Y: 20 + i})
	}
	a.forwardInput(AndroidInput{Kind: "scroll", X: 5, Y: 5, DX: 1, DY: -1})
	a.forwardInput(AndroidInput{Kind: "touch", Action: "move", X: 30, Y: 40})
	a.forwardInput(AndroidInput{Kind: "touch", Action: "move", X: 31, Y: 41})
	a.forwardInput(AndroidInput{Kind: "touch", Action: "up", X: 31, Y: 41})
	close(release)

	waitFor(t, "the coalesced inputs", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 5
	})
	mu.Lock()
	defer mu.Unlock()
	want := []struct {
		kind, action string
		x            int
	}{
		{"touch", "down", 1},
		{"touch", "move", 19},
		{"scroll", "", 5},
		{"touch", "move", 31},
		{"touch", "up", 31},
	}
	if len(got) != len(want) {
		t.Fatalf("inputs = %+v, want %d messages", got, len(want))
	}
	for i, w := range want {
		if got[i].Kind != w.kind || got[i].Action != w.action || got[i].X != w.x {
			t.Fatalf("input %d = %+v, want %+v", i, got[i], w)
		}
	}
}

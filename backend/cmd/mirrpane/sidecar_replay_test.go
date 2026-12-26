package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
)

// SaveReplay sends the options as the replay.save method params and decodes
// the receiver's path/format/duration/bytes/note answer.
func TestSaveReplayPostsOptionsAndDecodesResult(t *testing.T) {
	var gotMethod string
	var bodies []map[string]any
	s := NewSidecar(t.TempDir(), nil)
	attachFakeReceiver(t, s, func(method string, params json.RawMessage) (any, error) {
		gotMethod = method
		var body map[string]any
		if err := json.Unmarshal(params, &body); err != nil {
			t.Errorf("replay save params %q: %v", params, err)
		}
		bodies = append(bodies, body)
		return rawResult(`{"path":"C:\\rec\\clip.mp4","format":"mp4","durationSeconds":15.5,"bytes":1234}`), nil
	})

	res, err := s.SaveReplay(ReplaySaveOptions{
		Seconds: 15,
		Dir:     `C:\rec`,
		Format:  "mp4",
		Quality: "small",
		Name:    "clip-{date}",
	})
	if err != nil {
		t.Fatalf("SaveReplay: %v", err)
	}
	if gotMethod != "replay.save" {
		t.Fatalf("method = %q, want replay.save", gotMethod)
	}
	if res.Path != `C:\rec\clip.mp4` || res.Format != "mp4" || res.DurationSeconds != 15.5 || res.Bytes != 1234 || res.Note != "" {
		t.Fatalf("result = %+v", res)
	}
	if len(bodies) != 1 {
		t.Fatalf("requests = %d, want 1", len(bodies))
	}
	got := bodies[0]
	if got["seconds"] != float64(15) || got["dir"] != `C:\rec` || got["format"] != "mp4" ||
		got["quality"] != "small" || got["name"] != "clip-{date}" {
		t.Fatalf("options body = %v", got)
	}

	// Zero options send an empty object so the receiver applies its defaults.
	if _, err := s.SaveReplay(ReplaySaveOptions{}); err != nil {
		t.Fatalf("SaveReplay defaults: %v", err)
	}
	if got := bodies[1]; len(got) != 0 {
		t.Fatalf("default options body = %v, want {}", got)
	}
}

// A receiver refusal (409: no live stream / insufficient buffer / busy) is
// returned to the caller with the receiver's message.
func TestSaveReplayReportsReceiverError(t *testing.T) {
	s := NewSidecar(t.TempDir(), nil)
	attachFakeReceiver(t, s, func(method string, params json.RawMessage) (any, error) {
		return nil, airplayrpc.Conflict("緩衝資料不足，無法儲存即時重播：目前只有 2.0 秒，需要 30 秒")
	})
	res, err := s.SaveReplay(ReplaySaveOptions{Seconds: 30})
	if err == nil || !strings.Contains(err.Error(), "緩衝資料不足") {
		t.Fatalf("SaveReplay error = %v, want the receiver's 409 message", err)
	}
	if res.Path != "" {
		t.Fatalf("result on error = %+v, want zero", res)
	}
}

// A 200 answer without a path is rejected rather than treated as success.
func TestSaveReplayRequiresPath(t *testing.T) {
	s := NewSidecar(t.TempDir(), nil)
	attachFakeReceiver(t, s, func(method string, params json.RawMessage) (any, error) {
		return rawResult(`{"format":"mp4"}`), nil
	})
	if _, err := s.SaveReplay(ReplaySaveOptions{Seconds: 15}); err == nil || !strings.Contains(err.Error(), "missing path") {
		t.Fatalf("SaveReplay without path = %v, want missing-path error", err)
	}
}

// SetReplayEnabled sends the toggle as the replay.enable method params.
func TestSetReplayEnabledPosts(t *testing.T) {
	var gotMethod string
	var body map[string]any
	s := NewSidecar(t.TempDir(), nil)
	attachFakeReceiver(t, s, func(method string, params json.RawMessage) (any, error) {
		gotMethod = method
		if err := json.Unmarshal(params, &body); err != nil {
			t.Errorf("enable params %q: %v", params, err)
		}
		return rawResult(`{"ok":true,"enabled":false}`), nil
	})
	if err := s.SetReplayEnabled(false); err != nil {
		t.Fatalf("SetReplayEnabled: %v", err)
	}
	if gotMethod != "replay.enable" || body["enabled"] != false {
		t.Fatalf("enable request = %s %v", gotMethod, body)
	}
}

// ReceiverState decodes the replay readiness fields of state.
func TestReceiverStateDecodesReplayFields(t *testing.T) {
	var st ReceiverState
	body := `{"replayEnabled":true,"replayAvailable":true,"replayBufferedSeconds":42.5,"replaySaving":false}`
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if !st.ReplayEnabled || !st.ReplayAvailable || st.ReplayBufferedSeconds != 42.5 || st.ReplaySaving {
		t.Fatalf("replay fields = %+v", st)
	}
}

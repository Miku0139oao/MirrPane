package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// SaveReplay posts the options to POST /api/replay/save and decodes the
// receiver's path/format/duration/bytes/note answer.
func TestSaveReplayPostsOptionsAndDecodesResult(t *testing.T) {
	var gotMethod, gotPath string
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("replay save body %q: %v", raw, err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"path":"C:\\rec\\clip.mp4","format":"mp4","durationSeconds":15.5,"bytes":1234}`))
	}))
	defer srv.Close()

	s := NewSidecar(t.TempDir(), nil)
	s.baseURL = srv.URL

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
	if gotMethod != http.MethodPost || gotPath != "/api/replay/save" {
		t.Fatalf("request = %s %s, want POST /api/replay/save", gotMethod, gotPath)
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "緩衝資料不足，無法儲存即時重播：目前只有 2.0 秒，需要 30 秒", http.StatusConflict)
	}))
	defer srv.Close()
	s := NewSidecar(t.TempDir(), nil)
	s.baseURL = srv.URL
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"format":"mp4"}`))
	}))
	defer srv.Close()
	s := NewSidecar(t.TempDir(), nil)
	s.baseURL = srv.URL
	if _, err := s.SaveReplay(ReplaySaveOptions{Seconds: 15}); err == nil || !strings.Contains(err.Error(), "missing path") {
		t.Fatalf("SaveReplay without path = %v, want missing-path error", err)
	}
}

// SetReplayEnabled posts the toggle body to /api/replay/enable.
func TestSetReplayEnabledPosts(t *testing.T) {
	var gotPath string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("enable body %q: %v", raw, err)
		}
		_, _ = w.Write([]byte(`{"ok":true,"enabled":false}`))
	}))
	defer srv.Close()
	s := NewSidecar(t.TempDir(), nil)
	s.baseURL = srv.URL
	if err := s.SetReplayEnabled(false); err != nil {
		t.Fatalf("SetReplayEnabled: %v", err)
	}
	if gotPath != "/api/replay/enable" || body["enabled"] != false {
		t.Fatalf("enable request = %s %v", gotPath, body)
	}
}

// ReceiverState decodes the replay readiness fields of /api/state.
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

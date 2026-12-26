package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// StartRecordingWithOptions sends the audio-only and force-encode fields of
// POST /api/record/start, while StartRecording keeps its old behavior and
// omits them.
func TestStartRecordingWithOptionsSendsNewFields(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/record/start" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("record start body %q: %v", raw, err)
		}
		bodies = append(bodies, body)
		_, _ = w.Write([]byte(`{"path":"C:\\rec\\clip.mp4"}`))
	}))
	defer srv.Close()

	s := NewSidecar(t.TempDir(), nil)
	s.baseURL = srv.URL

	path, err := s.StartRecordingWithOptions(RecordStartOptions{
		Dir:         `C:\rec`,
		Format:      "mp4",
		Quality:     "small",
		Name:        "clip-{date}",
		AudioOnly:   true,
		ForceEncode: true,
	})
	if err != nil {
		t.Fatalf("StartRecordingWithOptions: %v", err)
	}
	if path != `C:\rec\clip.mp4` {
		t.Fatalf("path = %q", path)
	}
	if _, err := s.StartRecording(`C:\rec`, "mkv", "high", ""); err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("record start requests = %d, want 2", len(bodies))
	}
	got := bodies[0]
	if got["dir"] != `C:\rec` || got["format"] != "mp4" || got["quality"] != "small" || got["name"] != "clip-{date}" ||
		got["audioOnly"] != true || got["forceEncode"] != true {
		t.Fatalf("options body = %v", got)
	}
	old := bodies[1]
	if old["dir"] != `C:\rec` || old["format"] != "mkv" || old["quality"] != "high" {
		t.Fatalf("old-signature body = %v", old)
	}
	if _, ok := old["audioOnly"]; ok {
		t.Fatalf("old-signature body unexpectedly carries audioOnly: %v", old)
	}
	if _, ok := old["forceEncode"]; ok {
		t.Fatalf("old-signature body unexpectedly carries forceEncode: %v", old)
	}
	if _, ok := old["name"]; ok {
		t.Fatalf("old-signature body unexpectedly carries an empty name: %v", old)
	}
}

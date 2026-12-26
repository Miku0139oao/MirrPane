package main

import (
	"encoding/json"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
)

// StartRecordingWithOptions sends the audio-only and force-encode fields as
// record.start params, while StartRecording keeps its old behavior and omits
// them.
func TestStartRecordingWithOptionsSendsNewFields(t *testing.T) {
	var methods []string
	var bodies []map[string]any
	s := NewSidecar(t.TempDir(), nil)
	attachFakeReceiver(t, s, func(method string, params json.RawMessage) (any, error) {
		if method != "record.start" {
			return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
		}
		var body map[string]any
		if err := json.Unmarshal(params, &body); err != nil {
			t.Errorf("record start params %q: %v", params, err)
		}
		methods = append(methods, method)
		bodies = append(bodies, body)
		return rawResult(`{"path":"C:\\rec\\clip.mp4"}`), nil
	})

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
	if len(bodies) != 2 || methods[0] != "record.start" || methods[1] != "record.start" {
		t.Fatalf("record start requests = %v, want 2 record.start calls", methods)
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

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSystemPrefsDefaultsAndRoundTrip(t *testing.T) {
	def := DefaultUIPrefs()
	if def.CloseToTray || def.LaunchAtStartup {
		t.Fatalf("tray and autostart must default off: %+v", def)
	}
	if !def.AutoResizeOnRotate {
		t.Fatal("auto-resize on rotate must default on")
	}
	// A file written by an older version (no new keys) keeps the defaults.
	old := UIPrefsFromMap(map[string]any{"appearance": "dark"})
	if old.CloseToTray || old.LaunchAtStartup || !old.AutoResizeOnRotate {
		t.Fatalf("legacy prefs got wrong system defaults: %+v", old)
	}
	// Explicit values round-trip through the file.
	dir := t.TempDir()
	p := def
	p.CloseToTray = true
	p.LaunchAtStartup = true
	p.AutoResizeOnRotate = false
	if err := p.Save(dir); err != nil {
		t.Fatalf("save: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config", "ui_prefs.json"))
	if err != nil {
		t.Fatalf("read saved prefs: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("saved prefs are not JSON: %v", err)
	}
	if m["closeToTray"] != true || m["launchAtStartup"] != true || m["autoResizeOnRotate"] != false {
		t.Fatalf("saved JSON lacks the system prefs: %v", m)
	}
	got := LoadUIPrefs(dir)
	if !got.CloseToTray || !got.LaunchAtStartup || got.AutoResizeOnRotate {
		t.Fatalf("loaded prefs = %+v, want the saved values", got)
	}
	// Wrong JSON types fall back to defaults instead of failing the load.
	bad := UIPrefsFromMap(map[string]any{"closeToTray": "yes", "autoResizeOnRotate": 0})
	if bad.CloseToTray || !bad.AutoResizeOnRotate {
		t.Fatalf("mistyped prefs = %+v, want defaults", bad)
	}
}

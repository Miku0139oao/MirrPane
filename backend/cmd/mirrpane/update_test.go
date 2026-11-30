package main

import (
	"strings"
	"testing"
	"time"
)

func TestUpdateAvailable(t *testing.T) {
	cases := []struct {
		current, latest, skipped string
		want                     bool
	}{
		{"0.8.1", "0.8.2", "", true},
		{"v0.8.1", "0.8.2", "", true},
		{"0.8.1", "v0.9.0", "", true},
		{"0.8.1", "0.8.1", "", false},
		{"0.8.2", "0.8.1", "", false},
		{"0.8.1", "0.8.2", "0.8.2", false},
		{"0.8.1", "0.8.2", "v0.8.2", false},
		{"0.8.1", "0.8.2", "0.8.1", true},
		{"0.8.1", "0.8.2-rc.1", "", true},
		{"0.8.1", "", "", false},
		{"0.8.1", "0.8.1-rc.1", "", false},
		{"dev", "0.8.2", "", false},
	}
	for _, tc := range cases {
		if got := updateAvailable(tc.current, tc.latest, tc.skipped); got != tc.want {
			t.Errorf("updateAvailable(%q, %q, %q) = %v, want %v",
				tc.current, tc.latest, tc.skipped, got, tc.want)
		}
	}
}

func TestUpdateStatusText(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), nil, false)
	defer a.shutdown()

	if got := a.updateStatusText(); got != "尚未檢查更新" {
		t.Fatalf("fresh status = %q, want 尚未檢查更新", got)
	}
	a.updateCheckedAt = time.Now()
	if got := a.updateStatusText(); got != "已是最新版本" {
		t.Fatalf("up-to-date status = %q, want 已是最新版本", got)
	}
	a.updateErr = true
	if got := a.updateStatusText(); got != "上次檢查失敗，稍後會再試" {
		t.Fatalf("failed status = %q", got)
	}
	a.updateErr = false
	// The test binary runs as the "dev" build: a real tag parses, but the
	// running version cannot be compared, so no update is ever offered.
	a.updateLatest, a.updateURL = "0.8.2", "https://github.com/Miku0139oao/MirrPane/releases/tag/v0.8.2"
	if got := a.updateStatusText(); got != "開發版本，不檢查更新" {
		t.Fatalf("dev-build status = %q", got)
	}
	if got := a.updateOffer(); got != "" {
		t.Fatalf("dev build offered update %q", got)
	}
}

func TestUIPrefsUpdatePersistence(t *testing.T) {
	dir := t.TempDir()
	def := DefaultUIPrefs()
	if !def.CheckUpdates {
		t.Fatal("DefaultUIPrefs().CheckUpdates = false, want true")
	}

	p := def
	p.CheckUpdates = false
	p.SkippedUpdate = "0.9.0"
	if err := p.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got := LoadUIPrefs(dir)
	if got.CheckUpdates || got.SkippedUpdate != "0.9.0" {
		t.Fatalf("reloaded prefs = %+v, want CheckUpdates=false skippedUpdate=0.9.0", got)
	}

	// An oversized skipped version is dropped instead of persisted.
	p.SkippedUpdate = strings.Repeat("x", 70)
	if err := p.Save(dir); err != nil {
		t.Fatalf("Save oversized: %v", err)
	}
	if got := LoadUIPrefs(dir); got.SkippedUpdate != "" {
		t.Fatalf("oversized skippedUpdate survived: %q", got.SkippedUpdate)
	}
}

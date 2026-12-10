package main

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

// The audio-only card names the playing track when the sender announced one,
// and falls back to the plain explanation when it did not.
func TestAudioOnlyCardShowsAnnouncedTrack(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	st := defaultReceiverState()
	st.Status = "live"
	st.Reason = "audio"
	st.Sender = "Miku 的 iPhone"
	st.NowPlaying = &NowPlayingState{Title: "晴天", Artist: "周杰倫", Album: "葉惠美"}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	for _, want := range []string{"僅音訊", "晴天", "周杰倫", "葉惠美", "來源裝置：Miku 的 iPhone"} {
		if !view.HasText(want) {
			t.Fatalf("audio-only card lost %q: %v", want, view.Texts())
		}
	}
	if view.HasText("發送端正在播放音訊，沒有視訊畫面。") {
		t.Fatal("announced track still shows the fallback line")
	}

	b := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	st2 := defaultReceiverState()
	st2.Status = "live"
	st2.Reason = "audio"
	st2.Sender = "Miku 的 iPhone"
	b.applySnapshot(Snapshot{Phase: PhaseLive, State: &st2})
	view2 := ui.NewTester(b.view, 1280, 800)
	view2.Frame()
	if !view2.HasText("AirPlay 音訊串流") ||
		!view2.HasText("發送端正在播放音訊，沒有視訊畫面。") {
		t.Fatalf("fallback card lost its text: %v", view2.Texts())
	}
}

// The 外觀 preference switches the palette; demo builds resolve it locally.
func TestAppearancePreferenceSwitchesPalette(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	st := defaultReceiverState()
	st.Status = "idle"
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})

	if colGround != lightPalette.ground {
		t.Fatal("app did not start on the light palette")
	}
	a.setAppearanceSource("dark")
	if !a.darkMode || colGround != darkPalette.ground || a.theme.Background != darkPalette.ground {
		t.Fatalf("dark preference did not take: dark=%v ground=%v", a.darkMode, colGround)
	}
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame() // the dark palette must build without panicking

	a.setAppearanceSource("light")
	if a.darkMode || colGround != lightPalette.ground {
		t.Fatal("light preference did not restore the light palette")
	}
	a.setAppearanceSource("system") // demo resolves system to the current mode
	if a.darkMode {
		t.Fatal("system preference flipped the demo to dark")
	}
}

// The 外觀 preference resolves against the desktop appearance: an explicit
// light or dark always wins; system and junk follow the desktop. resolveDark
// is what keeps attachWindow in a demo run from stomping the saved choice with
// the desktop's (demo builds never force mygo's theme source).
func TestResolveDark(t *testing.T) {
	cases := []struct {
		preference string
		systemDark bool
		want       bool
	}{
		{"light", true, false},
		{"light", false, false},
		{"dark", false, true},
		{"dark", true, true},
		{"system", true, true},
		{"system", false, false},
		{"", true, true},
	}
	for _, c := range cases {
		if got := resolveDark(c.preference, c.systemDark); got != c.want {
			t.Errorf("resolveDark(%q, system %v) = %v, want %v", c.preference, c.systemDark, got, c.want)
		}
	}
}

// The appearance persists through config/ui_prefs.json and rejects junk.
func TestUIPrefsAppearanceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := DefaultUIPrefs()
	if p.Appearance != "system" {
		t.Fatalf("default appearance = %q", p.Appearance)
	}
	p.Appearance = "dark"
	if err := p.Save(dir); err != nil {
		t.Fatal(err)
	}
	if got := LoadUIPrefs(dir); got.Appearance != "dark" {
		t.Fatalf("loaded appearance = %q", got.Appearance)
	}
	if got := (UIPrefs{Appearance: "neon"}).Sanitize(); got.Appearance != "system" {
		t.Fatalf("junk appearance survived sanitize: %q", got.Appearance)
	}
}

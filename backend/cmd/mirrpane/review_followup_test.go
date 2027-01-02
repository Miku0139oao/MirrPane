package main

import (
	"errors"
	"image"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
	"github.com/egoist/mygo/ui"
)

// oneFrameSource publishes a single picture, as a static Android screen or a
// paused sender does.
type oneFrameSource struct {
	rgba *image.RGBA
	nv12 *NV12Frame
}

func (s *oneFrameSource) Latest() (*image.RGBA, bool) {
	img := s.rgba
	s.rgba = nil
	return img, img != nil
}

func (s *oneFrameSource) LatestNV12() (*NV12Frame, bool) {
	f := s.nv12
	s.nv12 = nil
	return f, f != nil
}

func (s *oneFrameSource) Close() error { return nil }

// The colour sliders change the picture on screen even when the stream sends
// no further frame.
func TestColorSlidersApplyToRestingPicture(t *testing.T) {
	gray := image.NewRGBA(image.Rect(0, 0, 16, 8))
	for i := range gray.Pix {
		gray.Pix[i] = 0x60
		if i%4 == 3 {
			gray.Pix[i] = 255
		}
	}
	for name, src := range map[string]*oneFrameSource{
		"rgba": {rgba: gray},
		"nv12": {nv12: solidNV12Frame(16, 8, 100, 128, 128, yuv.BT601)},
	} {
		t.Run(name, func(t *testing.T) {
			a := newVideoTestApp("medium")
			a.frameSrc = src
			tt := ui.NewTester(func(c *ui.Context) { a.buildVideoSurface(c, true) }, 64, 32)
			center := func() int {
				tt.Frame()
				return int(tt.Image().RGBAAt(32, 16).R)
			}
			raw := center()
			if raw < 60 || raw > 130 {
				t.Fatalf("raw picture center = %d", raw)
			}
			a.prefs.Brightness = 0.2
			if got := center(); got < raw+45 || got > raw+56 {
				t.Fatalf("brightness +0.2 on a resting picture: %d -> %d, want about +51", raw, got)
			}
			a.prefs.Brightness = 0.4
			if got := center(); got < raw+96 || got > raw+108 {
				t.Fatalf("brightness +0.4 on a resting picture: %d -> %d, want about +102", raw, got)
			}
			a.prefs.Brightness = 0
			if got := center(); got < raw-1 || got > raw+1 {
				t.Fatalf("resetting brightness: %d, want %d again", got, raw)
			}
			// A cleared surface must not bring the old picture back.
			a.clearVideoPicture()
			a.prefs.Brightness = 0.2
			if got := center(); got != 0 {
				t.Fatalf("a colour change after clearing shows %d, want black", got)
			}
		})
	}
}

// Rebuilding the settings moves only the damaged file aside.
func TestRepairConfigFilesKeepsHealthyFiles(t *testing.T) {
	const healthy = `{"ok":true}`
	for _, tc := range []struct {
		name, failure, damaged, content string
	}{
		{"invalid JSON", "config: parse config.json: invalid character", "config.json", "{broken"},
		{"valid JSON of the wrong type", "config: parse config.json: json: cannot unmarshal string", "config.json", `{"width":"x"}`},
		{"trust store", "trust: parse: json: cannot unmarshal", "trusted_senders.json", `{"a":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgDir := filepath.Join(dir, "config")
			if err := os.MkdirAll(cfgDir, 0o700); err != nil {
				t.Fatal(err)
			}
			names := []string{"config.json", "trusted_senders.json", "ui_prefs.json"}
			for _, name := range names {
				content := healthy
				if name == tc.damaged {
					content = tc.content
				}
				if err := os.WriteFile(filepath.Join(cfgDir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := repairConfigFiles(dir, tc.failure); err != nil {
				t.Fatal(err)
			}
			for _, name := range names {
				got, err := os.ReadFile(filepath.Join(cfgDir, name))
				backups, _ := filepath.Glob(filepath.Join(cfgDir, name+".corrupt-*"))
				if name == tc.damaged {
					if !os.IsNotExist(err) || len(backups) != 1 {
						t.Errorf("%s was not moved aside (err=%v, backups=%v)", name, err, backups)
					}
				} else if string(got) != healthy || len(backups) != 0 {
					t.Errorf("healthy %s was touched: %q (%v), backups %v", name, got, err, backups)
				}
			}
		})
	}
}

// The periodic check waking up while automatic checks are off must not discard
// the result of the manual check that is running.
func TestDisabledAutomaticCheckKeepsManualResult(t *testing.T) {
	release := make(chan struct{})
	prev := updateHTTPClient
	updateHTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		<-release
		return nil, errors.New("offline")
	})}
	t.Cleanup(func() { updateHTTPClient = prev })

	a := newMirrPaneApp(t.TempDir(), nil, false)
	defer a.shutdown()
	a.dispatchOverride = func(fn func()) { fn() }
	a.updateCheckOn.Store(false)
	a.updateChecking = true
	manual := a.runUpdateCheck(true)
	<-a.runUpdateCheck(false)
	close(release)
	<-manual
	if a.updateChecking || a.updateCheckedAt.IsZero() || !a.updateErr {
		t.Fatalf("manual result lost: checking=%v checkedAt=%v err=%v", a.updateChecking, a.updateCheckedAt, a.updateErr)
	}
}

// A UI thread that answers after the probe gave up must not write into the
// result the probe already returned (run with -race).
func TestReconnectProbeLateAnswer(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), nil, false)
	defer a.shutdown()
	a.prefs.AndroidAutoReconnect = true
	a.prefs.AndroidLastSerial = "serial-1"
	late := make(chan func(), 1)
	a.dispatchOverride = func(fn func()) { late <- fn }
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		fn := <-late
		time.Sleep(1200 * time.Millisecond)
		fn()
	}()
	serial, addr, ready, stopped := a.reconnectProbeAllowed(make(chan struct{}))
	if ready && serial != "serial-1" || !ready && serial != "" || addr != "" || stopped {
		t.Fatalf("probe = %q, %q, ready=%v, stopped=%v", serial, addr, ready, stopped)
	}
	<-finished
}

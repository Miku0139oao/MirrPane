package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/Miku0139oao/MirrPane/backend/internal/recname"
)

// TestUIPrefsRecordNameTemplate guards the recording file name template
// preference: empty means the default template, surrounding space and line
// breaks are normalized, and the template round-trips through ui_prefs.json.
func TestUIPrefsRecordNameTemplate(t *testing.T) {
	if got := DefaultUIPrefs().RecordNameTemplate; got != "" {
		t.Fatalf("default RecordNameTemplate = %q, want empty (default template)", got)
	}
	if got := UIPrefsFromMap(nil).RecordNameTemplate; got != "" {
		t.Fatalf("missing recordNameTemplate = %q, want empty", got)
	}
	for in, want := range map[string]string{
		"":                          "",
		recname.Default:             "",
		"  " + recname.Default + "": "",
		"clip-{date}":               "clip-{date}",
		"  clip-{source}  ":         "clip-{source}",
		"clip\n{date}\t{time}":      "clip {date} {time}",
		"bad\x00{date}":             "bad{date}",
	} {
		if got := UIPrefsFromMap(map[string]any{"recordNameTemplate": in}).RecordNameTemplate; got != want {
			t.Errorf("recordNameTemplate %q sanitized to %q, want %q", in, got, want)
		}
	}
	if got := UIPrefsFromMap(map[string]any{"recordNameTemplate": 3}).RecordNameTemplate; got != "" {
		t.Fatalf("non-string recordNameTemplate = %q, want empty", got)
	}
	if got := (UIPrefs{RecordNameTemplate: " clip-{date} "}).Sanitize().RecordNameTemplate; got != "clip-{date}" {
		t.Fatalf("Sanitize of padded template = %q, want clip-{date}", got)
	}

	install := t.TempDir()
	if err := os.MkdirAll(filepath.Join(install, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	prefs := DefaultUIPrefs()
	prefs.RecordNameTemplate = "clip-{source}-{date}"
	if err := prefs.Save(install); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := LoadUIPrefs(install).RecordNameTemplate; got != "clip-{source}-{date}" {
		t.Fatalf("reloaded RecordNameTemplate = %q", got)
	}
	data, err := os.ReadFile(UIPrefsPath(install))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"recordNameTemplate": "clip-{source}-{date}"`) {
		t.Fatalf("saved preferences lack recordNameTemplate: %s", data)
	}
}

// TestSettingsRecordNameTemplateRow guards the 檔名 row in the recordings
// section: the field shows the default template with a live preview of the
// next recording's file name, and editing it saves and previews the custom
// template immediately.
func TestSettingsRecordNameTemplateRow(t *testing.T) {
	install := t.TempDir()
	a := newMirrPaneApp(install, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.settingsTab = 4
	a.openSettings()
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	if !view.HasText("檔名") {
		t.Fatalf("settings lost the 檔名 row: %v", view.Texts())
	}
	if !view.HasText("支援 {date}、{time}、{source} 等參數") {
		t.Fatalf("settings lost the concise template description: %v", view.Texts())
	}
	disc, ok := view.AccessByRole(ui.RoleDisclosure, "檔名參數說明")
	if !ok || disc.Expanded {
		t.Fatalf("檔名參數說明 disclosure should start collapsed: ok=%v info=%+v", ok, disc)
	}
	if disc.Bounds.H < 28 {
		t.Fatalf("檔名參數說明 disclosure hit target too small: %+v", disc.Bounds)
	}
	if view.HasText("{{ 與 }} 代表大括號本身") {
		t.Fatalf("parameter details should stay collapsed initially: %v", view.Texts())
	}
	if err := view.Click("檔名參數說明"); err != nil {
		t.Fatalf("expanding 檔名參數說明: %v", err)
	}
	view.Advance(250 * time.Millisecond)
	view.Frame()
	if disc, ok := view.AccessByRole(ui.RoleDisclosure, "檔名參數說明"); !ok || !disc.Expanded {
		t.Fatalf("檔名參數說明 disclosure did not expand: ok=%v info=%+v", ok, disc)
	}
	for _, want := range []string{
		"{date}、{time}、{datetime}、{source}、{format}",
		"可加格式，如 {date:yyyy-MM-dd}、{time:HH.mm.ss}（yyyy、yy、MM、dd、HH、mm、ss）",
		"{{ 與 }} 代表大括號本身",
	} {
		if !view.HasText(want) {
			t.Fatalf("expanded 檔名參數說明 missing %q: %v", want, view.Texts())
		}
	}
	if err := view.Click("檔名參數說明"); err != nil {
		t.Fatalf("collapsing 檔名參數說明: %v", err)
	}
	view.Advance(250 * time.Millisecond)
	view.Frame()
	if disc, ok := view.AccessByRole(ui.RoleDisclosure, "檔名參數說明"); !ok || disc.Expanded {
		t.Fatalf("檔名參數說明 disclosure did not collapse: ok=%v info=%+v", ok, disc)
	}
	if view.HasText("{{ 與 }} 代表大括號本身") {
		t.Fatalf("parameter details stayed visible after collapsing: %v", view.Texts())
	}
	preview := func(substr string) string {
		for _, s := range view.Texts() {
			if strings.HasPrefix(s, "預覽：") && strings.Contains(s, substr) {
				return s
			}
		}
		return ""
	}
	tf, ok := view.AccessByRole(ui.RoleTextField, "錄影檔名範本")
	if !ok {
		t.Fatalf("settings lost the name template field: %v", view.Texts())
	}
	if tf.Value != recname.Default {
		t.Fatalf("name template field = %q, want the default %q", tf.Value, recname.Default)
	}
	if tf.Bounds.W == 0 || tf.Bounds.H == 0 {
		t.Fatalf("name template field is not visible: %+v", tf.Bounds)
	}
	if p := preview("MirrPane-"); p == "" || !strings.HasSuffix(p, ".mp4") {
		t.Fatalf("default preview = %q, want a MirrPane-….mp4 name: %v", p, view.Texts())
	}

	// Focus the field, replace the text, and check the preference, the
	// preview and the persisted file follow.
	view.ClickAt(tf.Bounds.X+tf.Bounds.W/2, tf.Bounds.Y+tf.Bounds.H/2)
	view.Frame()
	view.Key(ui.Cmd, ui.KeyA)
	view.Type("clip-{source}-{date:yyyyMMdd}")
	view.Frame()
	const tmpl = "clip-{source}-{date:yyyyMMdd}"
	if a.prefs.RecordNameTemplate != tmpl {
		t.Fatalf("typing the template set RecordNameTemplate = %q, want %q", a.prefs.RecordNameTemplate, tmpl)
	}
	waitFor(t, "the template to persist", func() bool {
		return LoadUIPrefs(install).RecordNameTemplate == tmpl
	})
	if tf, ok := view.AccessByRole(ui.RoleTextField, "錄影檔名範本"); !ok || tf.Value != tmpl {
		t.Fatalf("name template field after typing = %+v, want %q", tf, tmpl)
	}
	if p := preview("clip-airplay-"); p == "" || !strings.HasSuffix(p, ".mp4") {
		t.Fatalf("custom preview = %q, want clip-airplay-….mp4: %v", p, view.Texts())
	}
	if p := preview("MirrPane-"); p != "" {
		t.Fatalf("default preview stayed after editing: %q", p)
	}

	// Clearing the field stores the default template again.
	view.ClickAt(tf.Bounds.X+tf.Bounds.W/2, tf.Bounds.Y+tf.Bounds.H/2)
	view.Frame()
	view.Key(ui.Cmd, ui.KeyA)
	view.Key(0, ui.KeyBackspace)
	view.Frame()
	if a.prefs.RecordNameTemplate != "" {
		t.Fatalf("clearing the template set RecordNameTemplate = %q, want empty", a.prefs.RecordNameTemplate)
	}
	waitFor(t, "the cleared template to persist", func() bool {
		return LoadUIPrefs(install).RecordNameTemplate == ""
	})
	if p := preview("MirrPane-"); p == "" {
		t.Fatalf("cleared template did not return to the default preview: %v", view.Texts())
	}
}

// TestToggleRecordingPassesNameTemplate guards that the toolbar toggle sends a
// custom file name template with the folder, format and quality, and leaves
// "name" out when the default template is in use.
func TestToggleRecordingPassesNameTemplate(t *testing.T) {
	type call struct{ method, path, body string }
	var mu sync.Mutex
	var calls []call
	recPath := filepath.Join(t.TempDir(), "recordings", "clip-airplay-20261222.mp4")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, call{r.Method, r.URL.Path, string(body)})
		mu.Unlock()
		if r.URL.Path == "/api/record/start" {
			resp, _ := json.Marshal(map[string]string{"path": recPath})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(resp)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name, pref, wantBody string
	}{
		{"default", "", `{"dir":"D:\\rec","format":"mp4","quality":"high"}`},
		{"default text", recname.Default, `{"dir":"D:\\rec","format":"mp4","quality":"high"}`},
		{"custom", "clip-{source}-{date}", `{"dir":"D:\\rec","format":"mp4","name":"clip-{source}-{date}","quality":"high"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := androidToggleTestApp(t, srv)
			drain := queueTestUI(a)
			a.prefs.RecordFormat = "mp4"
			a.prefs.RecordQuality = "high"
			a.prefs.RecordDir = `D:\rec`
			a.prefs.RecordNameTemplate = tc.pref
			mu.Lock()
			calls = nil
			mu.Unlock()
			a.toggleRecording()
			waitFor(t, "the start recording request", func() bool {
				drain()
				mu.Lock()
				defer mu.Unlock()
				return len(calls) >= 1
			})
			mu.Lock()
			got := calls[0]
			mu.Unlock()
			if got.method != http.MethodPost || got.path != "/api/record/start" || got.body != tc.wantBody {
				t.Fatalf("record start call = %+v, want POST /api/record/start %s", got, tc.wantBody)
			}
		})
	}
}

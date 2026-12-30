package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayd"
	"github.com/egoist/mygo/ui"
)

// cjkTextRE matches Chinese ideographs and CJK/fullwidth punctuation: the
// characters that should not survive into the English UI.
var cjkTextRE = regexp.MustCompile(`[\x{3000}-\x{303f}\x{3400}-\x{9fff}\x{f900}-\x{faff}\x{ff00}-\x{ffef}]`)

// i18nEnglishApp builds a demo app whose saved prefs request English, so the
// language is applied at startup exactly like a real launch.
func i18nEnglishApp(t *testing.T) *mirrpaneApp {
	t.Helper()
	dir := t.TempDir()
	prefs := DefaultUIPrefs()
	prefs.Language = languageEn
	if err := prefs.Save(dir); err != nil {
		t.Fatalf("save prefs: %v", err)
	}
	a := newMirrPaneApp(dir, &stillPicture{}, true)
	t.Cleanup(func() {
		a.shutdown()
		setLanguage(languageZhHant)
	})
	if got := currentLanguage(); got != languageEn {
		t.Fatalf("currentLanguage() = %q after startup, want %q", got, languageEn)
	}
	return a
}

// i18nViewStrings returns every string the user can see or assistive
// technology can read from the rendered frame.
func i18nViewStrings(view *ui.Tester) []string {
	all := append([]string{}, view.Texts()...)
	for _, info := range view.AccessAll() {
		all = append(all, info.Name, info.Value, info.Description, info.Placeholder)
		all = append(all, info.ErrorMessage...)
	}
	return all
}

// i18nAssertNoChinese fails when any visible or accessible string contains
// Chinese text not listed in allowed. allowed maps exact strings that are
// intentional, such as the native language names in the language selector.
func i18nAssertNoChinese(t *testing.T, label string, view *ui.Tester, allowed map[string]bool) {
	t.Helper()
	var bad []string
	seen := map[string]bool{}
	for _, s := range i18nViewStrings(view) {
		if s == "" || seen[s] || allowed[s] {
			continue
		}
		if !cjkTextRE.MatchString(strings.ReplaceAll(s, cleanWindowTitle, "")) {
			continue
		}
		seen[s] = true
		bad = append(bad, s)
	}
	if len(bad) > 0 {
		t.Fatalf("%s still shows Chinese in English mode: %q", label, bad)
	}
}

// i18nAccessNames lists accessible names and text values for containment
// checks.
func i18nAccessNames(view *ui.Tester) []string {
	var out []string
	for _, info := range view.AccessAll() {
		out = append(out, info.Name, info.Value, info.Placeholder, info.Description)
	}
	return out
}

func i18nHasName(view *ui.Tester, want string) bool {
	for _, s := range i18nAccessNames(view) {
		if s == want {
			return true
		}
	}
	return false
}

func i18nAssertNames(t *testing.T, view *ui.Tester, label string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !i18nHasName(view, want) && !view.HasText(want) {
			t.Fatalf("%s: missing English text/accessible name %q; texts=%v", label, want, view.Texts())
		}
	}
}

// i18nAssertControlVisible checks a control is on screen at a usable size in
// the English layout, so longer English labels do not push it off the window.
func i18nAssertControlVisible(t *testing.T, view *ui.Tester, label, name string) {
	t.Helper()
	info, ok := view.Access(name)
	if !ok {
		t.Fatalf("%s: control %q not found", label, name)
	}
	if info.Offscreen || info.Bounds.W <= 0 || info.Bounds.H < 24 {
		t.Fatalf("%s: control %q is clipped or undersized in English: %+v", label, name, info)
	}
}

func TestLanguagePrefsDefaultRoundTripAndSanitize(t *testing.T) {
	if def := DefaultUIPrefs(); def.Language != languageZhHant {
		t.Fatalf("DefaultUIPrefs().Language = %q, want %q", def.Language, languageZhHant)
	}
	dir := t.TempDir()
	if got := LoadUIPrefs(dir); got.Language != languageZhHant {
		t.Fatalf("missing prefs language = %q, want %q", got.Language, languageZhHant)
	}

	cases := []struct{ raw, want string }{
		{"en", languageEn},
		{"zh-Hant", languageZhHant},
		{"en ", languageEn},
		{"fr", languageZhHant},
		{"EN", languageZhHant},
		{"", languageZhHant},
	}
	for _, tc := range cases {
		if got := sanitizeLanguage(tc.raw); got != tc.want {
			t.Errorf("sanitizeLanguage(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	if got := (UIPrefs{Language: "klingon"}).Sanitize().Language; got != languageZhHant {
		t.Fatalf("Sanitize(unknown language) = %q, want %q", got, languageZhHant)
	}

	// Map parsing: unknown, missing and non-string values fall back to zh-Hant.
	for name, raw := range map[string]map[string]any{
		"en":      {"language": "en"},
		"unknown": {"language": "fr"},
		"missing": {"appearance": "dark"},
		"number":  {"language": 1},
	} {
		want := languageZhHant
		if name == "en" {
			want = languageEn
		}
		if got := UIPrefsFromMap(raw).Language; got != want {
			t.Errorf("UIPrefsFromMap(%s).Language = %q, want %q", name, got, want)
		}
	}

	prefs := DefaultUIPrefs()
	prefs.Language = languageEn
	if err := prefs.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(UIPrefsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"language": "en"`) {
		t.Fatalf("ui_prefs.json does not persist language: %s", data)
	}
	if got := LoadUIPrefs(dir).Language; got != languageEn {
		t.Fatalf("reloaded language = %q, want %q", got, languageEn)
	}

	// Saving an unsanitized value stores the sanitized default.
	prefs.Language = "fr"
	if err := prefs.Save(dir); err != nil {
		t.Fatalf("Save unknown: %v", err)
	}
	if got := LoadUIPrefs(dir).Language; got != languageZhHant {
		t.Fatalf("reloaded unknown language = %q, want %q", got, languageZhHant)
	}
}

func TestEnglishDictionaryCompleteAndUnchangedInZh(t *testing.T) {
	if len(englishUI) == 0 {
		t.Fatal("englishUI dictionary is empty")
	}
	// Every dictionary entry has a non-empty English value free of Chinese.
	for zh, en := range englishUI {
		if strings.TrimSpace(en) == "" {
			t.Errorf("englishUI[%q] is empty", zh)
		}
		if cjkTextRE.MatchString(strings.ReplaceAll(en, cleanWindowTitle, "")) {
			t.Errorf("englishUI[%q] = %q still contains Chinese", zh, en)
		}
	}
	defer setLanguage(languageZhHant)

	// Traditional Chinese is the default and returns every source string
	// byte-for-byte.
	setLanguage(languageZhHant)
	for zh := range englishUI {
		if got := tr(zh); got != zh {
			t.Fatalf("tr(%q) in zh-Hant = %q, want unchanged", zh, got)
		}
		if got := translateMessage(zh); got != zh {
			t.Fatalf("translateMessage(%q) in zh-Hant = %q, want unchanged", zh, got)
		}
	}
	// English mode resolves every dictionary key, and unknown text passes
	// through unchanged.
	setLanguage(languageEn)
	for zh, en := range englishUI {
		if got := tr(zh); got != en {
			t.Errorf("tr(%q) in en = %q, want %q", zh, got, en)
		}
	}
	if got := tr("no dictionary entry"); got != "no dictionary entry" {
		t.Errorf("tr(unknown) = %q, want unchanged", got)
	}
	if got := tr(""); got != "" {
		t.Errorf("tr(\"\") = %q, want empty", got)
	}
}

// displayTranslationSlices are package-level label lists whose entries stay in
// Traditional Chinese at declaration time and are translated with tr/trAll at
// display. Their values must all exist in the dictionary.
var displayTranslationSlices = map[string]bool{
	"settingsTabNames":      true,
	"settingsTabHeadTitles": true,
	"decoderLabels":         true,
	"colorLabels":           true,
	"scaleLabels":           true,
	"audioBufLabels":        true,
	"samplingChoices":       true,
}

// displayTranslationConsts are window-title constants translated at use.
var displayTranslationConsts = map[string]bool{
	"projectorWindowTitle": true,
	"windowTitle":          true,
}

// i18nScanWhitelist lists intentional unwrapped Chinese literals outside
// display contexts, keyed by file and exact value:
//   - receiver/backend comparison targets that must stay in the source text
//     protocol ("拒絕連線", "找不到 adb", "連接埠", ...);
//   - the default receiver name written to config.json;
//   - the DirectShow friendly name registered in the registry;
//   - translatedError sentinel keys are handled separately (translatedError{...}).
//
// sidecar.go is not owned by this UI task and is deliberately skipped here; its
// user-facing messages are mapped by translateMessage and covered by tests.
var i18nScanWhitelist = map[string]map[string]bool{
	"app_android_session.go": {
		"拒絕連線":    true, // adb error detection (raw receiver text)
		"找不到 adb": true, // adb error detection (raw receiver text)
	},
	"app_view.go": {
		"連接埠":      true, // receiver error detection (raw text)
		"無法啟動接收器：": true, // TrimPrefix against raw receiver text
		"接收器無法啟動":  true, // raw receiver text comparison
	},
	"app_settings_ui.go": {
		"鏡屏": true, // default receiver name saved to config.json
	},
	"cleanwin.go": {
		"鏡屏 MirrPane 純畫面": true, // fixed window title matched by OBS Window Capture
	},
	"vircam_windows.go": {
		"鏡屏 MirrPane": true, // DirectShow friendly name registered in the registry
	},
}

func TestSourceChineseLiteralsAreWrapped(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	usedKeys := map[string]bool{}

	collectStrings := func(expr ast.Expr) map[*ast.BasicLit]bool {
		out := map[*ast.BasicLit]bool{}
		ast.Inspect(expr, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				out[lit] = true
			}
			return true
		})
		return out
	}

	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "i18n.go" || name == "sidecar.go" {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		wrapped := map[*ast.BasicLit]bool{}
		declared := map[*ast.BasicLit]bool{}

		// Display lists and title constants are translated at their use sites,
		// so their declaration literals are allowed unwrapped and count as
		// dictionary keys.
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, ident := range vs.Names {
					translate := displayTranslationSlices[ident.Name] || displayTranslationConsts[ident.Name]
					if !translate {
						continue
					}
					if i >= len(vs.Values) {
						continue
					}
					for lit := range collectStrings(vs.Values[i]) {
						declared[lit] = true
						val, err := strconv.Unquote(lit.Value)
						if err == nil {
							usedKeys[val] = true
						}
					}
				}
			}
		}

		// tr("literal") and translatedError{"key"} calls mark their literal as
		// translated and contribute a dictionary key.
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				ident, ok := x.Fun.(*ast.Ident)
				if !ok || len(x.Args) != 1 {
					return true
				}
				if ident.Name == "tr" {
					if lit, ok := x.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						wrapped[lit] = true
						if val, err := strconv.Unquote(lit.Value); err == nil {
							usedKeys[val] = true
						}
					}
				}
			case *ast.CompositeLit:
				if ident, ok := x.Type.(*ast.Ident); ok && ident.Name == "translatedError" && len(x.Elts) == 1 {
					if lit, ok := x.Elts[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						wrapped[lit] = true
						if val, err := strconv.Unquote(lit.Value); err == nil {
							usedKeys[val] = true
						}
					}
				}
			}
			return true
		})

		// Every remaining Chinese string literal must be declared display data
		// or an explicit whitelist entry.
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING || wrapped[lit] || declared[lit] {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil || !cjkTextRE.MatchString(val) {
				return true
			}
			if i18nScanWhitelist[name][val] {
				return true
			}
			pos := fset.Position(lit.Pos())
			t.Errorf("%s:%d: unwrapped Chinese UI literal %q; wrap it in tr() or add it to the documented whitelist", pos.Filename, pos.Line, val)
			return true
		})
	}

	// The i18n implementation itself may call tr() (for example
	// mainWindowTitle); its dictionary literals are not UI code, so only the
	// tr() call arguments are collected as used keys.
	if file, err := parser.ParseFile(fset, "i18n.go", nil, 0); err != nil {
		t.Fatalf("parse i18n.go: %v", err)
	} else {
		ast.Inspect(file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "tr" && len(call.Args) == 1 {
					if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if val, err := strconv.Unquote(lit.Value); err == nil {
							usedKeys[val] = true
						}
					}
				}
			}
			return true
		})
	}

	// Every dictionary key is used, and every used key exists: the English UI
	// cannot silently fall back to Chinese for a wrapped string.
	for zh := range usedKeys {
		if _, ok := englishUI[zh]; !ok && cjkTextRE.MatchString(zh) {
			t.Errorf("tr key %q has no English translation", zh)
		}
	}
	for zh := range englishUI {
		if !usedKeys[zh] {
			t.Errorf("englishUI has unused key %q", zh)
		}
	}
	// Every display list value is translated.
	for _, name := range []string{"decoderLabels", "colorLabels", "scaleLabels", "audioBufLabels", "samplingChoices"} {
		for _, v := range map[string][]string{
			"decoderLabels":   decoderLabels,
			"colorLabels":     colorLabels,
			"scaleLabels":     scaleLabels,
			"audioBufLabels":  audioBufLabels,
			"samplingChoices": samplingChoices,
		}[name] {
			if _, ok := englishUI[v]; !ok {
				t.Errorf("%s entry %q has no English translation", name, v)
			}
		}
	}
}

func TestEnglishStartupAppliesBeforeWindow(t *testing.T) {
	dir := t.TempDir()
	prefs := DefaultUIPrefs()
	prefs.Language = languageEn
	if err := prefs.Save(dir); err != nil {
		t.Fatal(err)
	}
	a := newMirrPaneApp(dir, &stillPicture{}, true)
	t.Cleanup(func() {
		a.shutdown()
		setLanguage(languageZhHant)
	})
	if currentLanguage() != languageEn {
		t.Fatalf("startup language = %q, want en", currentLanguage())
	}
	// The booting snapshot message is composed with the startup language.
	if got := a.snap.Message; got != "Starting receiver…" {
		t.Fatalf("booting snapshot message = %q, want English", got)
	}

	// Booting screen.
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	i18nAssertNames(t, view, "booting", "Starting receiver", "Starting receiver…", "View logs", "Restart")
	i18nAssertNoChinese(t, "booting", view, nil)

	// Waiting screen with an English receiver name.
	st := defaultReceiverState()
	st.Name = "Living Room"
	st.Status = "idle"
	st.IP, st.Port = "192.168.1.42", 7000
	st.TargetWidth, st.TargetHeight, st.MaxFPS = 2560, 1440, 60
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	view.Frame()
	i18nAssertNames(t, view, "waiting",
		"AirPlay receiver", "Endpoint", "Waiting", "AirPlay wireless mirroring",
		"LAN address", "Copy address", "Connect & tools", "Android Device",
		"Rebroadcast", "Open screenshots folder", "Receiver name", "Living Room",
		"Waiting for a phone or tablet to connect",
		"The device and this computer must be on the same Wi-Fi network.")
	i18nAssertNoChinese(t, "waiting", view, nil)

	// Compact layout (no rail) also lists its actions in English.
	compact := ui.NewTester(a.view, 900, 540)
	compact.Frame()
	i18nAssertNames(t, compact, "compact waiting",
		"Waiting for a phone or tablet to connect", "Copy address",
		"Android Device", "Rebroadcast", "Screenshots folder")
	i18nAssertNoChinese(t, "compact waiting", compact, nil)
	// The minimum window size stays usable in English too.
	small := ui.NewTester(a.view, 656, 459)
	small.Frame()
	i18nAssertNames(t, small, "small waiting", "Waiting for a phone or tablet to connect", "Copy address")
	i18nAssertNoChinese(t, "small waiting", small, nil)
}

func TestEnglishLiveToolbarMenusAndStatus(t *testing.T) {
	a := i18nEnglishApp(t)
	st := defaultReceiverState()
	st.Status = "live"
	st.Sender = "iPhone"
	st.Width, st.Height, st.FPS = 1920, 1080, 30
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.barVisible = true
	a.prefs.ShowHud = true

	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	i18nAssertNames(t, view, "live toolbar",
		"Logs (Ctrl+L)", "Settings (Ctrl+K)", "Screenshot (Ctrl+S)",
		"Start recording (Ctrl+R)", "Picture adjustments", "Mute (M)",
		"Always on top", "Full screen", "Hide toolbar (B)",
		"Disconnect (Ctrl+D)", "Volume")
	for _, name := range []string{"Logs (Ctrl+L)", "Settings (Ctrl+K)", "Screenshot (Ctrl+S)", "Start recording (Ctrl+R)", "Disconnect (Ctrl+D)"} {
		i18nAssertControlVisible(t, view, "live toolbar", name)
	}
	// Persistent status region stays accessible when the toolbar hides.
	if _, ok := view.Access("Mirroring: iPhone, 1920×1080, 30 fps"); !ok {
		t.Fatalf("live status region not in English: %v", i18nAccessNames(view))
	}
	// HUD labels.
	i18nAssertNames(t, view, "HUD", "Performance HUD", "Decode latency", "Audio buffer")
	i18nAssertNames(t, view, "HUD units", "0 frames behind · 0 dropped")
	i18nAssertNoChinese(t, "live", view, nil)

	// Display adjustments popover.
	if err := view.Click("Picture adjustments"); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	i18nAssertNames(t, view, "display menu", "Rotate 90°", "Horizontal flip", "Fill window", "Performance HUD")
	i18nAssertNoChinese(t, "display menu", view, nil)
	view.Key(0, ui.KeyEscape)
	view.Frame()

	// Compact layout folds actions into More.
	a.prefs.ShowHud = false
	compact := ui.NewTester(a.view, 640, 420)
	compact.Frame()
	if err := compact.Click("More"); err != nil {
		t.Fatal(err)
	}
	compact.Frame()
	i18nAssertNames(t, compact, "more menu", "Screenshot", "Start recording", "Picture-only window (OBS)", "Logs", "Keyboard shortcuts")
	i18nAssertNoChinese(t, "more menu", compact, nil)
	compact.Key(0, ui.KeyEscape)
	compact.Frame()

	// Interrupted screen.
	a.applySnapshot(Snapshot{Phase: PhaseInterrupted, State: &st})
	interrupted := ui.NewTester(a.view, 1280, 800)
	interrupted.Frame()
	i18nAssertNames(t, interrupted, "interrupted",
		"Stream interrupted", "Picture interrupted",
		"Waiting for the sender to resume or reconnect…",
		"Restart receiver", "Back to waiting screen")
	i18nAssertNoChinese(t, "interrupted", interrupted, nil)
}

func TestEnglishApprovalConnectingAndLogs(t *testing.T) {
	a := i18nEnglishApp(t)

	// Connecting screen with a receiver reason token.
	st := defaultReceiverState()
	st.Status = "connecting"
	st.Sender = "iPhone"
	st.Reason = "pair-setup"
	a.applySnapshot(Snapshot{Phase: PhaseConnecting, State: &st})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	i18nAssertNames(t, view, "connecting",
		"Establishing mirroring stream", "iPhone", "Pairing the device…", "Disconnect")
	i18nAssertNoChinese(t, "connecting", view, nil)

	// Approval card with one additional waiting device.
	pending := PendingSender{Label: "iPhone", Remote: "192.168.1.9", Fingerprint: "abcdef0123456789abcdef0123456789", AgeSeconds: 4}
	other := PendingSender{Label: "iPad", Remote: "192.168.1.10", Fingerprint: "1234567890abcdef1234567890abcdef", AgeSeconds: 9}
	st2 := defaultReceiverState()
	st2.Status = "connecting"
	a.applySnapshot(Snapshot{Phase: PhaseConnecting, State: &ReceiverState{
		Status: "connecting", PendingSender: &pending, PendingSenders: []PendingSender{pending, other},
	}})
	view.Frame()
	i18nAssertNames(t, view, "approval",
		"Waiting for connection approval", "New device pairing request",
		"iPhone", "From 192.168.1.9", "Fingerprint", "Reject", "Allow connection",
		"Other devices awaiting approval: 1 (newer requests first)", "iPad", "9 s ago")
	i18nAssertNoChinese(t, "approval", view, nil)

	// Logs modal.
	a.openLogs()
	logs := ui.NewTester(a.view, 1280, 800)
	logs.Frame()
	i18nAssertNames(t, logs, "logs", "Receiver logs", "Copy all", "Refresh", "Open folder", "Close")
	i18nAssertNoChinese(t, "logs", logs, nil)
}

func TestEnglishAndroidPushToast(t *testing.T) {
	defer setLanguage(languageZhHant)
	setLanguage(languageEn)
	cases := []struct {
		res  AndroidPushResult
		want string
	}{
		{AndroidPushResult{}, "No files to send"},
		{AndroidPushResult{Installed: []string{"app.apk"}}, "Installed APK: app.apk"},
		{AndroidPushResult{Pushed: []string{"a.txt", "b.txt"}}, "Sent to the phone's Download folder: a.txt, b.txt"},
		{AndroidPushResult{Pushed: []string{"a", "b", "c", "d", "e"}}, "Sent to the phone's Download folder: a, b, c and 5 files in total"},
		{AndroidPushResult{Pushed: []string{"a"}, Installed: []string{"b.apk"}}, "Installed APK: b.apk; sent to the phone's Download folder: a"},
		{AndroidPushResult{Failed: []AndroidPushFailure{{Path: `C:\x\bad.txt`, Error: "找不到檔案"}}}, "Failed to send bad.txt (File not found)"},
		{AndroidPushResult{Pushed: []string{"a"}, Failed: []AndroidPushFailure{{Path: "bad.txt", Error: "無效的檔案名稱"}}}, "Sent 1 file(s) to the phone; 1 failed (bad.txt: Invalid file name)"},
		{AndroidPushResult{Pushed: []string{"a"}, Renamed: []AndroidPushRename{{From: "same.txt", To: "same-1.txt"}}}, "Sent to the phone's Download folder: a (duplicate names renamed: same.txt → same-1.txt)"},
		{AndroidPushResult{Renamed: []AndroidPushRename{{From: "a", To: "a-1"}, {From: "b", To: "b-1"}}}, "No files to send (duplicate names renamed: a → a-1 and 2 in total)"},
	}
	for i, tc := range cases {
		if got := androidPushToast(tc.res); got != tc.want {
			t.Errorf("case %d: androidPushToast = %q, want %q", i, got, tc.want)
		}
	}
}

func TestEnglishTrustedDevices(t *testing.T) {
	a := i18nEnglishApp(t)
	a.showTrusted = true
	a.trustedLoaded = true
	a.trustedSenders = []TrustedSender{{Label: "iPhone", Fingerprint: "abcdef0123456789abcdef0123456789", LastSeen: "2026-01-02T03:04:05Z"}}
	a.openSettings()
	a.settingsTab = 5
	a.settingsScroll.Y = mathMaxFloat32ForTest
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	seen, _ := time.Parse(time.RFC3339, "2026-01-02T03:04:05Z")
	wantMeta := "abcdef01…23456789 · last seen " + seen.Local().Format("2006-01-02 15:04")
	i18nAssertNames(t, view, "trusted devices",
		"Trusted devices", "Hide trusted devices", "Refresh", "iPhone", wantMeta, "Remove")
	i18nAssertNoChinese(t, "trusted devices", view, nil)
}

func TestEnglishFailedScreenAndReceiverMessages(t *testing.T) {
	a := i18nEnglishApp(t)

	// Startup failure with the port hint and a receiver-originated detail.
	a.applySnapshot(Snapshot{Phase: PhaseFailed, Error: "無法啟動接收器：bind: port 7000 in use"})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	i18nAssertNames(t, view, "failed",
		"Startup failed",
		"bind: port 7000 in use",
		"Tip: close other AirPlay receiver apps, or check port 7000 in the firewall",
		"Recent airplayd.log lines",
		"Open program folder", "Export diagnostics bundle", "Full logs", "Retry")
	i18nAssertNoChinese(t, "failed", view, nil)

	// A bare "receiver could not start" message becomes the no-details text.
	a.applySnapshot(Snapshot{Phase: PhaseFailed, Error: "接收器無法啟動"})
	view.Frame()
	i18nAssertNames(t, view, "failed bare", "No error details were received")
	i18nAssertNoChinese(t, "failed bare", view, nil)

	// Runtime failure with a sidecar-composed message.
	a.applySnapshot(Snapshot{Phase: PhaseFailed, Runtime: true, Error: "接收器已停止回應，正在重新連線…"})
	view.Frame()
	i18nAssertNames(t, view, "runtime failed", "Receiver interrupted", "Receiver stopped responding; reconnecting…")
	i18nAssertNoChinese(t, "runtime failed", view, nil)
}

func TestEnglishSystemCheckReport(t *testing.T) {
	a := i18nEnglishApp(t)
	a.selfCheckReport = &airplayd.SelfCheckReport{
		Summary: airplayd.SelfCheckSummary{OK: 1, Warn: 1, Fail: 0, Skip: 0},
		Items: []airplayd.SelfCheckItem{
			{ID: "d3d11va", Name: "D3D11VA 硬體解碼", Status: airplayd.SelfCheckWarn, Detail: "可用"},
			{ID: "virtual_camera_dll", Name: "虛擬攝影機元件", Status: airplayd.SelfCheckWarn, Detail: "此建置未隨附虛擬攝影機元件"},
			{ID: "vircam_machine_registration", Name: "虛擬攝影機（全系統）", Status: airplayd.SelfCheckFail, Detail: "未登錄"},
		},
	}
	a.openSettings()
	a.settingsTab = 5
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	i18nAssertNames(t, view, "system check",
		"System check: 1 OK, 1 warning, 0 failed, 0 skipped",
		"D3D11VA hardware decoding", "Available",
		"Virtual camera component", "This build does not include the virtual camera component",
		"Virtual camera (system-wide)", "Not registered", "Warning")
	i18nAssertNoChinese(t, "system check", view, nil)
}

func TestEnglishConnectionAnnouncementsAndReasonText(t *testing.T) {
	defer setLanguage(languageZhHant)
	setLanguage(languageEn)

	pending := &PendingSender{Label: "iPhone", Remote: "192.168.1.9", Fingerprint: "abcdef0123456789abcdef0123456789"}
	if got := connectionAnnouncement(PhaseWaiting, nil, Snapshot{Phase: PhaseConnecting, State: &ReceiverState{PendingSender: pending}}); got != "New device pairing request: iPhone, awaiting approval" {
		t.Errorf("pairing announcement = %q", got)
	}
	unknown := &PendingSender{Fingerprint: "ff"}
	if got := connectionAnnouncement(PhaseWaiting, nil, Snapshot{Phase: PhaseConnecting, State: &ReceiverState{PendingSender: unknown}}); got != "New device pairing request: Unknown device, awaiting approval" {
		t.Errorf("unknown pairing announcement = %q", got)
	}
	if got := connectionAnnouncement(PhaseWaiting, nil, Snapshot{Phase: PhaseLive, State: &ReceiverState{Sender: "iPad"}}); got != "Connected: iPad" {
		t.Errorf("live announcement = %q", got)
	}
	if got := connectionAnnouncement(PhaseLive, nil, Snapshot{Phase: PhaseInterrupted}); got != "Stream interrupted" {
		t.Errorf("interrupted announcement = %q", got)
	}
	if got := connectionAnnouncement(PhaseLive, nil, Snapshot{Phase: PhaseFailed, Runtime: true, Error: "接收器意外結束（代碼 3）"}); got != "Receiver interrupted: Receiver exited unexpectedly (code 3)" {
		t.Errorf("runtime failure announcement = %q", got)
	}
	if got := connectionAnnouncement(PhaseBooting, nil, Snapshot{Phase: PhaseFailed, Error: "無法啟動接收器：boom"}); got != "Receiver failed to start: Could not start the receiver: boom" {
		t.Errorf("startup failure announcement = %q", got)
	}
	if got := reasonText("fairplay setup", ""); got != "Performing FairPlay verification…" {
		t.Errorf("reasonText(fairplay) = %q", got)
	}
	if got := reasonText("pair-setup", ""); got != "Pairing the device…" {
		t.Errorf("reasonText(pair-setup) = %q", got)
	}
	if got := reasonText("sender closed the stream", ""); got != "The sender ended the stream" {
		t.Errorf("reasonText(sender closed) = %q", got)
	}
	if got := reasonText("正在啟動 Android 連線…", ""); got != "Starting Android connection…" {
		t.Errorf("reasonText(android start) = %q", got)
	}
	if got := reasonText("other", "fallback"); got != "other" {
		t.Errorf("reasonText(other) = %q", got)
	}
	if got := reasonText("", "fallback"); got != "fallback" {
		t.Errorf("reasonText(empty) = %q", got)
	}
}

func TestTranslateMessageReceiverAndSidecarTexts(t *testing.T) {
	defer setLanguage(languageZhHant)
	setLanguage(languageEn)
	cases := map[string]string{
		"正在啟動接收器…":                 "Starting receiver…",
		"接收器已停止回應，正在重新連線…":         "Receiver stopped responding; reconnecting…",
		"接收器啟動逾時（30 分鐘）":           "Receiver startup timed out (30 minutes)",
		"接收器沒有回應":                  "Receiver is not responding",
		"接收器意外結束（代碼 3）":            "Receiver exited unexpectedly (code 3)",
		"接收器結束了（代碼 -1）":            "Receiver exited (code -1)",
		"無法啟動接收器：port busy":        "Could not start the receiver: port busy",
		"找不到接收器程式：missing":         "Receiver program not found: missing",
		"無法建立輸入管線：pipe":            "Could not create the input pipe: pipe",
		"無法建立輸出管線：pipe":            "Could not create the output pipe: pipe",
		"無法建立錯誤管線：pipe":            "Could not create the error pipe: pipe",
		"Android 串流結束：broken pipe": "Android stream ended: broken pipe",
		"安裝失敗：EOF":                 "Install failed: EOF",
		"第 2 個輸入事件失敗：bad":          "Input event 2 failed: bad",
		"一次最多送出 64 個輸入事件":          "At most 64 input events per batch",
		"虛擬攝影機（全系統）":               "Virtual camera (system-wide)",
		"已被占用（若鏡屏正在執行則屬正常；否則接收端會改用其他連接埠）": "In use (normal if MirrPane is running; otherwise the receiver chooses another port)",
		"無法使用 D3D11VA（將改用軟體解碼）：no device": "D3D11VA unavailable (falls back to software decoding): no device",
		"已登錄 → C:\\x":   "Registered → C:\\x",
		"共享記憶體協定 v2 相符": "Shared-memory protocol v2 matches",
		"元件為協定 v2（magic 0x1234），本程式需要 v2（magic 0x5678）；請重新安裝或更新鏡屏": "Component protocol v2 (magic 0x1234), this app requires v2 (magic 0x5678); reinstall or update MirrPane",
		"C:\\adb.exe（無法執行 adb version：boom）":                       "C:\\adb.exe (could not run adb version: boom)",
		"寫入錄影檔失敗：disk full":                                        "Failed to write the recording file: disk full",
		"下載中":                                                      "Downloading",
		"初始化完成":                                                    "Initialization complete",
		"正在偵測 FFmpeg…":                                             "Detecting FFmpeg…",
		"正在下載 FFmpeg（首次啟動可能需要幾分鐘）…":                                "Downloading FFmpeg (may take a few minutes on first launch)…",
		"FFmpeg 下載中斷，正在重試（2/2）…":                                   "FFmpeg download interrupted, retrying (2/2)…",
		"正在下載 FFmpeg：100 / 200 bytes（50.0%）":                       "Downloading FFmpeg: 100 / 200 bytes (50.0%)",
		"裝置儲存空間不足":                                                 "Not enough storage on the device",
		"正在查詢固定版本 FFmpeg v1.2…":                                    "Looking up pinned FFmpeg v1.2…",
		"拒絕連線":    "connection refused",
		"找不到 adb": "adb not found",
	}
	for in, want := range cases {
		if got := translateMessage(in); got != want {
			t.Errorf("translateMessage(%q) = %q, want %q", in, got, want)
		}
	}
	// Unknown backend error details pass through unchanged (documented
	// limitation: internal/airplayd error strings are not translated).
	if got := translateMessage("backend detail"); got != "backend detail" {
		t.Errorf("translateMessage(backend detail) = %q", got)
	}

	setLanguage(languageZhHant)
	for in := range cases {
		if got := translateMessage(in); got != in {
			t.Errorf("zh translateMessage(%q) = %q, want unchanged", in, got)
		}
	}
}

func TestEnglishSettingsTabsAndLanguageSwitch(t *testing.T) {
	// Start in Traditional Chinese to exercise the in-app switch.
	dir := t.TempDir()
	a := newMirrPaneApp(dir, &stillPicture{}, true)
	t.Cleanup(func() {
		a.shutdown()
		setLanguage(languageZhHant)
	})
	// The receiver name is user config data; keep it neutral so the no-Chinese
	// assertion checks the UI chrome rather than the saved device name.
	a.configDraft.name = "MirrPane"
	a.openSettings()
	a.settingsTab = 0
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !view.HasText("一般") || !view.HasText("接收名稱") {
		t.Fatalf("default settings are not Traditional Chinese: %v", view.Texts())
	}

	// Scroll to the bottom of General, where the language card lives, and pick
	// English: the UI switches immediately without a restart (no new app).
	a.settingsScroll.Y = mathMaxFloat32ForTest
	view.Frame()
	if !view.HasText("語言") || !view.HasText("介面顯示語言") {
		t.Fatalf("language control missing from General: %v", view.Texts())
	}
	if err := view.Click("English"); err != nil {
		t.Fatalf("click English: %v", err)
	}
	view.Frame()
	if a.prefs.Language != languageEn {
		t.Fatalf("prefs.Language after click = %q, want en", a.prefs.Language)
	}
	if currentLanguage() != languageEn {
		t.Fatalf("currentLanguage() after click = %q, want en", currentLanguage())
	}
	if !view.HasText("General") || !view.HasText("Receiver name") || !view.HasText("Interface language") || view.HasText("接收名稱") {
		t.Fatalf("settings did not switch to English immediately: %v", view.Texts())
	}
	waitFor(t, "English language to persist", func() bool {
		return LoadUIPrefs(dir).Language == languageEn
	})

	// Every settings tab translates its chrome. The native language names
	// ("繁體中文"/"English") are intentionally identical in every language.
	allowed := map[string]bool{
		"繁體中文": true,
		"A frameless, picture-only window you can capture in OBS with Window Capture (title: 鏡屏 MirrPane 純畫面); drag to move, Esc to close.": true,
	}
	tabs := map[int][]string{
		0: {"General", "General settings", "Receiver", "Receiver name", "Connection info", "Updates", "Android mirroring", "Maintenance", "Language", "Interface language"},
		1: {"Graphics & decoding", "Virtual display", "Resolution", "Decoding & color", "H.264 decoding", "Input color range", "YUV → RGBA conversion", "mDNS broadcast interface"},
		2: {"Picture", "Picture settings", "Appearance", "Framing", "Fill window (Z)", "Horizontal flip (H)", "Scaling filter", "Toolbar & HUD", "HUD position", "Auto-hide toolbar", "Color", "Brightness", "Contrast", "Saturation"},
		3: {"Audio", "Audio settings", "Output device", "Playback", "Mute output", "Latency & buffer", "Jitter buffer"},
		4: {"Recording & OBS", "Recording & OBS output", "Recording", "Format", "Quality", "File name", "Save location", "OBS output", "Virtual camera", "SRT output"},
		5: {"System", "System & window", "Window & startup", "Minimize to tray on close", "Launch at startup", "System notifications", "Global shortcuts", "Resize window on rotation", "OBS picture-only window", "Projector mode", "Trusted devices", "Diagnostics"},
	}
	for tab := 0; tab <= 5; tab++ {
		a.settingsTab = tab
		a.settingsScroll.Y = 0
		a.configDraft.name = "MirrPane"
		view.Frame()
		for _, want := range tabs[tab] {
			if !view.HasText(want) {
				t.Errorf("settings tab %d missing English text %q", tab, want)
			}
		}
		i18nAssertNoChinese(t, "settings tab", view, allowed)
	}

	// Switch back to Traditional Chinese from the same control.
	a.settingsTab = 0
	a.settingsScroll.Y = mathMaxFloat32ForTest
	view.Frame()
	if err := view.Click("繁體中文"); err != nil {
		t.Fatalf("click 繁體中文: %v", err)
	}
	view.Frame()
	if a.prefs.Language != languageZhHant || currentLanguage() != languageZhHant {
		t.Fatalf("language after switching back = %q/%q, want zh-Hant", a.prefs.Language, currentLanguage())
	}
	if !view.HasText("一般設定") || !view.HasText("接收名稱") || view.HasText("Receiver name") {
		t.Fatalf("settings did not switch back to Traditional Chinese: %v", view.Texts())
	}
}

// mathMaxFloat32ForTest is math.MaxFloat32 without importing math in this
// file for one constant.
const mathMaxFloat32ForTest = float32(3.4028234663852886e+38)

func TestEnglishAndroidDialogAndTextComposer(t *testing.T) {
	a := i18nEnglishApp(t)
	a.openAndroid()
	a.showAndroid = true
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	i18nAssertNames(t, view, "android dialog",
		"Android Device", "Refresh devices", "Close (Esc)", "USB devices",
		"Mirroring quality (applies next connection)", "Native resolution",
		"Auto FPS", "Default bitrate",
		"Android mirroring resolution", "Android mirroring frame rate", "Android mirroring bitrate",
		"Wireless debugging", "Pair first", "Paired device", "Wireless debugging mode",
		"Pair and connect", "Android pairing address", "Pairing code")
	i18nAssertControlVisible(t, view, "android dialog", "Pair and connect")
	i18nAssertNoChinese(t, "android dialog", view, nil)

	// Device state chips and the connect button.
	a.androidErr = ""
	a.androidDevices = []AndroidDevice{
		{Serial: "R58M12345", State: "device", Model: "Pixel 9"},
		{Serial: "192.168.1.50:5555", State: "unauthorized", Model: "Galaxy S25"},
		{Serial: "emulator-5554", State: "offline", Model: "Pixel_7_API_34"},
	}
	view.Frame()
	i18nAssertNames(t, view, "android devices", "Pixel 9", "Authorized", "Unauthorized", "Offline", "Connect", "Galaxy S25")
	i18nAssertNoChinese(t, "android devices", view, nil)

	// Text composer over a live Android session.
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9"
	st.Width, st.Height = 1920, 1080
	st.Android = &AndroidState{Phase: "live", Serial: "R58M12345", Device: "Pixel 9", Width: 1920, Height: 1080, Audio: true}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.showAndroid = false
	a.showAndroidText = true
	a.androidTextDraft = ""
	view.Frame()
	i18nAssertNames(t, view, "text composer",
		"Send text to Android", "Text to send to Android", "Type text and press Enter to send",
		"Cancel", "Send")
	i18nAssertNoChinese(t, "text composer", view, nil)

	// Live Android toolbar strings.
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.barVisible = true
	live := ui.NewTester(a.view, 1280, 800)
	live.Frame()
	i18nAssertNames(t, live, "android toolbar",
		"Back (Esc)", "Home", "Recents", "Rotate device",
		"Screen off (Ctrl+O)", "Start recording (Ctrl+R)", "Mute (M)", "Screenshot (Ctrl+S)")
	i18nAssertNoChinese(t, "android toolbar", live, nil)
}

func TestEnglishShortcutsModal(t *testing.T) {
	a := i18nEnglishApp(t)
	a.openShortcuts()
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	i18nAssertNames(t, view, "shortcuts",
		"Keyboard shortcuts", "Global & window",
		"Full screen / double-click picture (not Android)",
		"Open settings", "Open logs", "Close dialog / exit full screen",
		"Mirroring & sound", "Reveal and focus the stream toolbar",
		"Save screenshot", "Start/stop recording", "Disconnect",
		"Rotate 90° clockwise", "Horizontal flip", "Toggle fill window",
		"Toggle mute", "Toggle performance HUD",
		"Android mirroring controls", "Screen-off control (Android)",
		"Send text to Android (opens input dialog)",
		"Paste PC clipboard text to Android",
		"Device navigation keys (when the toolbar is not focused)",
		"Arrow keys / Enter / Tab / Backspace / Delete",
		"Close")
	// The footer's Close button stays on screen with English labels.
	if btn, ok := view.AccessByRole(ui.RoleButton, "Close"); !ok || btn.Offscreen || btn.Bounds.H < 28 {
		t.Fatalf("shortcuts Close button clipped in English: ok=%v info=%+v", ok, btn)
	}
	i18nAssertNoChinese(t, "shortcuts", view, nil)
}

func TestEnglishTrayAndNotificationStrings(t *testing.T) {
	a := i18nEnglishApp(t)

	// Tray tooltip and menu on the waiting screen.
	tooltip, entries := a.trayModel()
	if tooltip != "MirrPane" {
		t.Errorf("idle tray tooltip = %q, want MirrPane", tooltip)
	}
	wantEntries := []string{"Show MirrPane", "Picture-only window", "Quit"}
	var idleLabels []string
	for _, e := range entries {
		if !e.separator {
			idleLabels = append(idleLabels, e.label)
		}
	}
	if len(idleLabels) != len(wantEntries) {
		t.Fatalf("idle tray entries = %+v", entries)
	}
	for i, want := range wantEntries {
		if idleLabels[i] != want {
			t.Errorf("idle tray entry %d = %q, want %q", i, idleLabels[i], want)
		}
		if cjkTextRE.MatchString(idleLabels[i]) {
			t.Errorf("tray entry %q contains Chinese", idleLabels[i])
		}
	}

	// Live session with an active recording.
	st := defaultReceiverState()
	st.Status = "live"
	st.Sender = "iPhone"
	st.Width, st.Height, st.FPS = 1920, 1080, 30
	st.Recording = &RecordingState{Active: true, ElapsedMs: 65000, Path: `C:\rec\clip.mp4`, Bytes: 1024}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	a.barVisible = true
	tooltip, entries = a.trayModel()
	if tooltip != "MirrPane · Recording 1:05 · iPhone" {
		t.Errorf("recording tray tooltip = %q", tooltip)
	}
	labels := map[string]bool{}
	for _, e := range entries {
		labels[e.label] = true
		if !e.separator && cjkTextRE.MatchString(e.label) {
			t.Errorf("tray entry %q contains Chinese", e.label)
		}
	}
	for _, want := range []string{"Show MirrPane", "Picture-only window", "Stop recording", "Disconnect", "Quit"} {
		if !labels[want] {
			t.Errorf("recording tray menu missing %q: %+v", want, entries)
		}
	}

	// Converting state reports "Converting…" rather than the clock.
	st.Recording = &RecordingState{Converting: true, Path: `C:\rec\clip.mp4`}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	tooltip, _ = a.trayModel()
	if tooltip != "MirrPane · Converting… · iPhone" {
		t.Errorf("converting tray tooltip = %q", tooltip)
	}

	// Notification titles and bodies composed by the UI.
	if got := tr("有裝置要求連線"); got != "A device is requesting to connect" {
		t.Errorf("approval title = %q", got)
	}
	body := "iPhone" + tr("（") + shortFingerprint("abcdef0123456789abcdef0123456789") + tr("）")
	if body != "iPhone (abcdef01…23456789)" || cjkTextRE.MatchString(body) {
		t.Errorf("approval body = %q", body)
	}
	if got := tr("錄影已結束"); got != "Recording ended" {
		t.Errorf("recording notification title = %q", got)
	}
	// Saved recording toast/notification body.
	a.recordingEndedToast(&RecordingState{Path: `C:\rec\clip.mp4`, ElapsedMs: 65000, Bytes: 2 << 20})
	if a.pendingToastAction == nil {
		t.Fatal("recordingEndedToast did not queue a toast action")
	}
	if got := a.pendingToastAction.msg; got != "Recording saved: clip.mp4 (1:05 · 2.0 MiB)" {
		t.Errorf("recording saved body = %q", got)
	}
	if got := a.pendingToastAction.label; got != "Open folder" {
		t.Errorf("recording toast action = %q", got)
	}
	// Receiver note within the notification body.
	a.pendingToastAction = nil
	a.recordingEndedToast(&RecordingState{Path: `C:\rec\clip.mp4`, Note: "寫入錄影檔失敗：disk full"})
	if a.pendingToastAction == nil {
		t.Fatal("recording note toast missing")
	}
	if got := a.pendingToastAction.msg; got != "Recording ended: Failed to write the recording file: disk full (saved clip.mp4)" {
		t.Errorf("recording note body = %q", got)
	}
	if cjkTextRE.MatchString(a.pendingToastAction.msg) {
		t.Errorf("recording note body still has Chinese: %q", a.pendingToastAction.msg)
	}
	// Update notification strings.
	if got := tr("有新版本 v") + "1.2.3"; got != "New version v1.2.3" {
		t.Errorf("update title = %q", got)
	}
	if got := tr("開啟鏡屏設定即可查看版本資訊與下載連結。"); got != "Open MirrPane settings to see version info and the download link." {
		t.Errorf("update body = %q", got)
	}
	// Android error notification titles.
	if got := tr("Android 連線失敗"); got != "Android connection failed" {
		t.Errorf("android failed title = %q", got)
	}
	if got := tr("Android 鏡像中斷"); got != "Android mirroring interrupted" {
		t.Errorf("android interrupted title = %q", got)
	}
}

func TestEnglishControlMessagesAndMiscHelpers(t *testing.T) {
	a := i18nEnglishApp(t)
	if resp := a.applyControlCommand("bogus"); resp.Error != "Unknown command: bogus" {
		t.Errorf("unknown control = %q", resp.Error)
	}
	if resp := a.applyControlCommand("show"); resp.Message != "Window shown" {
		t.Errorf("show control = %q", resp.Message)
	}
	if resp := a.applyControlCommand("mute"); !resp.OK || resp.Message != "Mute toggled" {
		t.Errorf("mute control = %+v", resp)
	}
	if resp := a.applyControlCommand("screenshot"); resp.Error != "No picture available for a screenshot" {
		t.Errorf("screenshot control = %q", resp.Error)
	}
	if got := tr("MirrPane 未在執行"); got != "MirrPane is not running" {
		t.Errorf("control not running = %q", got)
	}

	// Android state chips.
	for state, want := range map[string]string{"device": "Authorized", "unauthorized": "Unauthorized", "offline": "Offline"} {
		if got, _ := androidDeviceLabel(state); got != want {
			t.Errorf("androidDeviceLabel(%q) = %q, want %q", state, got, want)
		}
	}
	// Update status strings.
	if got := a.updateStatusText(); got != "Development build; updates are not checked" {
		t.Errorf("update status (dev) = %q", got)
	}
	// Audio device label.
	if got := audioDeviceLabel("", "Speakers"); got != "System default (Speakers)" {
		t.Errorf("audioDeviceLabel(default) = %q", got)
	}
	if got := audioDeviceLabel("", ""); got != "System default" {
		t.Errorf("audioDeviceLabel(bare) = %q", got)
	}
	// Pin, fullscreen, flip and fill labels on the idle chrome/live toolbar.
	if got := pinLabel(true); got != "Unpin window" {
		t.Errorf("pinLabel(true) = %q", got)
	}
	if got := fullscreenLabel(false); got != "Full screen" {
		t.Errorf("fullscreenLabel(false) = %q", got)
	}
	if got := flipLabel(true); got != "Flip: on" {
		t.Errorf("flipLabel(true) = %q", got)
	}
	if got := fillLabel(false); got != "Fill: off" {
		t.Errorf("fillLabel(false) = %q", got)
	}
	// Window titles followed the interface language, except the clean window
	// title which stays fixed so OBS Window Capture keeps matching it.
	if got := tr(cleanWindowTitle); got != cleanWindowTitle {
		t.Errorf("clean window title = %q, want fixed %q", got, cleanWindowTitle)
	}
	if got := tr(projectorWindowTitle); got != "MirrPane Projector" {
		t.Errorf("projector window title = %q", got)
	}
	if got := tr(windowTitle); got != "MirrPane" {
		t.Errorf("main window title = %q", got)
	}
	if titles := mainWindowTitles(); len(titles) != 2 || titles[0] != "MirrPane" || titles[1] != windowTitle {
		t.Errorf("mainWindowTitles() = %q", titles)
	}
}

func TestEnglishProjectorAndCleanWindowStrings(t *testing.T) {
	a := i18nEnglishApp(t)
	// The clean and projector views render the video surface with an English
	// accessible label.
	st := defaultReceiverState()
	st.Status = "live"
	st.Sender = "iPhone"
	st.Width, st.Height = 1920, 1080
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})

	clean := ui.NewTester(a.cleanView, 640, 360)
	clean.Frame()
	if _, ok := clean.Access("Mirrored picture: iPhone, 1920×1080"); !ok {
		t.Fatalf("clean view label not in English: %v", i18nAccessNames(clean))
	}
	i18nAssertNoChinese(t, "clean view", clean, nil)

	proj := ui.NewTester(a.projectorView, 640, 360)
	proj.Frame()
	if _, ok := proj.Access("Mirrored picture: iPhone, 1920×1080"); !ok {
		t.Fatalf("projector view label not in English: %v", i18nAccessNames(proj))
	}
	i18nAssertNoChinese(t, "projector view", proj, nil)

	// The projector/clean window title constants follow the language, and
	// every title matched by the single-instance helpers is listed.
	if got := tr(projectorWindowTitle); got != "MirrPane Projector" {
		t.Errorf("projector title = %q", got)
	}
	// The projector toast when no display is found is English too.
	if got := tr("找不到可用的顯示器"); got != "No available display found" {
		t.Errorf("no display toast = %q", got)
	}
}

func TestEnglishPendingToastAndAnnouncementTranslation(t *testing.T) {
	a := i18nEnglishApp(t)
	a.pendingToast = "已中斷連線，等待重新連接"
	a.pendingAnnounce = "串流中斷"
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !view.HasText("Disconnected; waiting for a new connection") {
		t.Fatalf("pending toast not translated: %v", view.Texts())
	}
	foundAnnouncement := false
	for _, ann := range view.Announcements() {
		if ann == "Stream interrupted" {
			foundAnnouncement = true
		}
	}
	if !foundAnnouncement {
		t.Fatalf("announcement = %v, want Stream interrupted", view.Announcements())
	}
	// Receiver-originated toast text is mapped at display too.
	a.pendingToast = "接收器沒有回應"
	view.Frame()
	if !view.HasText("Receiver is not responding") {
		t.Fatalf("receiver toast not translated: %v", view.Texts())
	}
}

func TestEnglishLanguageChangeRepaintsIdleScreen(t *testing.T) {
	// Changing the language while the waiting screen is showing repaints it in
	// the new language without rebuilding the app.
	dir := t.TempDir()
	a := newMirrPaneApp(dir, &stillPicture{}, true)
	t.Cleanup(func() {
		a.shutdown()
		setLanguage(languageZhHant)
	})
	st := defaultReceiverState()
	st.Name = "Living Room"
	st.Status = "idle"
	st.IP, st.Port = "192.168.1.42", 7000
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &st})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !view.HasText("等待手機或平板連線") {
		t.Fatalf("expected zh-Hant waiting screen: %v", view.Texts())
	}
	next := a.prefs
	next.Language = languageEn
	a.savePrefs(next)
	a.setUILanguage(next.Language)
	view.Frame()
	if !view.HasText("Waiting for a phone or tablet to connect") || view.HasText("等待手機或平板連線") {
		t.Fatalf("idle screen did not repaint in English: %v", view.Texts())
	}
	i18nAssertNoChinese(t, "repainted waiting", view, nil)
}

//go:build windows

package main

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/Miku0139oao/MirrPane/backend/internal/setup"
)

// testPayload builds a tiny in-memory payload zip with the given entries,
// written in sorted order like installer/build-installer.ps1 does.
func testPayload(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(entries[name])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestStringsFromZip(t *testing.T) {
	payload := testPayload(t, map[string]string{
		"LICENSE":               "MIT License\n\nPermission is hereby granted.",
		"ffmpeg/avcodec-63.dll": "dll-bytes",
	})
	got, err := stringsFromZip(payload, "LICENSE")
	if err != nil {
		t.Fatalf("LICENSE: %v", err)
	}
	if got != "MIT License\n\nPermission is hereby granted." {
		t.Fatalf("LICENSE = %q", got)
	}
	// Case, slash direction and a leading ./ are tolerated.
	if got, err := stringsFromZip(payload, `./ffmpeg\AVCODEC-63.DLL`); err != nil || got != "dll-bytes" {
		t.Fatalf("dll entry = %q, %v", got, err)
	}
	if _, err := stringsFromZip(payload, "NOTICE"); err == nil {
		t.Fatal("missing entry returned no error")
	}
	if _, err := stringsFromZip(nil, "LICENSE"); err == nil {
		t.Fatal("empty payload returned no error")
	}
	if _, err := stringsFromZip([]byte("not a zip"), "LICENSE"); err == nil {
		t.Fatal("corrupt payload returned no error")
	}
}

func TestLicenseFromPayload(t *testing.T) {
	payload := testPayload(t, map[string]string{"LICENSE": "\ufeffMIT License\r\n\r\nline two\r\n"})
	text, err := licenseFromPayload(payload, nil)
	if err != nil {
		t.Fatal(err)
	}
	if text != "MIT License\n\nline two" {
		t.Fatalf("license = %q", text)
	}
	if _, err := licenseFromPayload(payload, errors.New("no payload")); err == nil || !strings.Contains(err.Error(), "no payload") {
		t.Fatalf("payload error not passed through: %v", err)
	}
	if _, err := licenseFromPayload(testPayload(t, map[string]string{"README.txt": "x"}), nil); err == nil {
		t.Fatal("missing LICENSE returned no error")
	}
}

func TestLocalizeError(t *testing.T) {
	if got := localizeError(nil, "english"); got != "" {
		t.Fatalf("nil error = %q", got)
	}
	dll := `D:\Apps\MirrPane\virtual-camera\MirrPaneVirtualCamera.dll`
	keys := []string{
		setup.ErrKeyCloseFailed,
		setup.ErrKeyVcamRename,
		setup.ErrKeyExtract,
		setup.ErrKeyShortcut,
		setup.ErrKeyRegistry,
		setup.ErrKeyManifest,
		setup.ErrKeyInstallDir,
		setup.ErrKeyUninstaller,
	}
	for _, lang := range []string{"chinesetraditional", "english"} {
		table := messages(lang)
		for _, key := range keys {
			if table[key] == "" {
				t.Errorf("%s: missing message for %q", lang, key)
				continue
			}
			err := &setup.UserError{Key: key, Arg: dll, Msg: "english engine text"}
			got := localizeError(err, lang)
			if key == setup.ErrKeyVcamRename {
				// vcamRenameFailed fills the DLL path into the message.
				if !strings.Contains(got, dll) || got == table[key] {
					t.Errorf("%s vcam = %q, want the DLL path filled in", lang, got)
				}
				if !strings.Contains(table[key], "%s") {
					t.Errorf("%s vcam template lost its %%s placeholder", lang)
				}
				continue
			}
			if got != table[key] || got == "english engine text" {
				t.Errorf("%s/%s = %q, want table entry %q", lang, key, got, table[key])
			}
		}
	}
	for _, key := range keys {
		if zhTW[key] == en[key] {
			t.Errorf("message %q is identical in both languages", key)
		}
	}

	// Wrapped engine errors still map by Key.
	wrapped := fmt.Errorf("install: %w", &setup.UserError{Key: setup.ErrKeyCloseFailed, Msg: "x"})
	if got := localizeError(wrapped, "english"); got != en[setup.ErrKeyCloseFailed] {
		t.Errorf("wrapped = %q", got)
	}
	// Unknown keys and plain errors fall back to the engine's text.
	if got := localizeError(&setup.UserError{Key: "somethingElse", Msg: "engine words"}, "english"); got != "engine words" {
		t.Errorf("unknown key = %q", got)
	}
	plain := errors.New("this development build has no embedded installer payload")
	if got := localizeError(plain, "chinesetraditional"); got != plain.Error() {
		t.Errorf("plain = %q", got)
	}
}

func TestMessagesLanguageSelection(t *testing.T) {
	for flag, want := range map[string]string{
		"english":            "Next",
		"en-US":              "Next",
		"chinesetraditional": "下一步",
		"zh-TW":              "下一步",
	} {
		lang := setup.ResolveLanguage(flag)
		if got := messages(lang)["next"]; got != want {
			t.Errorf("ResolveLanguage(%q)=%q next=%q, want %q", flag, lang, got, want)
		}
	}
	if got := messages("english")["windowTitle"]; got != "MirrPane %s Setup" {
		t.Errorf("english windowTitle template = %q", got)
	}
	if got := messages("zh-TW")["windowTitle"]; got != "鏡屏 MirrPane %s 安裝程式" {
		t.Errorf("chinese windowTitle template = %q", got)
	}
}

func TestProgressThrottle(t *testing.T) {
	var p progressThrottle
	if !p.allow(setup.ProgressEvent{Stage: "files", Fraction: 0.10}) {
		t.Fatal("first event dropped")
	}
	if p.allow(setup.ProgressEvent{Stage: "files", Fraction: 0.105}) {
		t.Fatal("sub-1% change was not throttled")
	}
	if !p.allow(setup.ProgressEvent{Stage: "files", Fraction: 0.12}) {
		t.Fatal("2% change was dropped")
	}
	if p.allow(setup.ProgressEvent{Stage: "files", Fraction: 0.125}) {
		t.Fatal("sub-1% change after 12% was not throttled")
	}
	if !p.allow(setup.ProgressEvent{Stage: "post", Fraction: 0.12}) {
		t.Fatal("stage change at the same fraction was dropped")
	}
	if p.allow(setup.ProgressEvent{Stage: "post", Fraction: 0.125}) {
		t.Fatal("sub-1% change in the new stage was not throttled")
	}
	if !p.allow(setup.ProgressEvent{Stage: "done", Fraction: 1}) {
		t.Fatal("final 100% was dropped")
	}
	if p.allow(setup.ProgressEvent{Stage: "done", Fraction: 1}) {
		t.Fatal("repeated 100% was not throttled")
	}
}

// testWizard builds an interactive wizard whose install folder sits inside a
// temp directory and whose quit hook counts calls instead of stopping MyGo.
func testWizard(t *testing.T, lang string, payload []byte, payloadErr error) (*wizard, *int) {
	t.Helper()
	opts := setup.ParseOptions([]string{"/DIR=" + filepath.Join(t.TempDir(), "MirrPane")})
	w := newWizard(opts, lang, "9.9.9-test", payload, payloadErr, setup.OpenLogger(""), false)
	quits := new(int)
	w.quit = func() { *quits++ }
	return w, quits
}

func TestWizardFlow(t *testing.T) {
	payload := testPayload(t, map[string]string{"LICENSE": "MIT License\nPermission is hereby granted."})
	w, quits := testWizard(t, "english", payload, nil)
	tt := ui.NewTester(w.view, 660, 540)
	tt.Frame()

	// 1. Welcome: title with app name and version, Next and Cancel.
	if !tt.HasText("Welcome to the 鏡屏 MirrPane 9.9.9-test Setup Wizard") {
		t.Fatalf("welcome heading missing; texts: %q", tt.Texts())
	}
	if !tt.HasText("Cancel") || !tt.HasText("Next") || !tt.HasText("Step 1 of 5") {
		t.Fatalf("welcome controls missing: %q", tt.Texts())
	}
	if err := tt.Click("Next"); err != nil {
		t.Fatalf("Next: %v", err)
	}
	if w.page != pageLicense {
		t.Fatalf("page = %d, want license", w.page)
	}

	// 2. License: the payload's LICENSE text is shown; Next is disabled until
	// the box is accepted, and Enter must not skip it either.
	if !tt.HasText("License Agreement") || !tt.HasText("Permission is hereby granted.") {
		t.Fatalf("license page incomplete: %q", tt.Texts())
	}
	if err := tt.Click("Next"); err != nil {
		// A disabled Next may reject the click or swallow it; either way the
		// wizard must stay on the license page.
		t.Logf("disabled Next click: %v", err)
	}
	if w.page != pageLicense || w.licenseAccepted {
		t.Fatalf("unaccepted license advanced: page=%d accepted=%v", w.page, w.licenseAccepted)
	}
	tt.Key(0, ui.KeyEnter)
	if w.page != pageLicense {
		t.Fatalf("Enter skipped an unaccepted license: page=%d", w.page)
	}

	// Back returns to the welcome page and Next comes back.
	if err := tt.Click("Back"); err != nil {
		t.Fatalf("Back from license: %v", err)
	}
	if w.page != pageWelcome || !tt.HasText("Step 1 of 5") {
		t.Fatalf("Back from license: page=%d", w.page)
	}
	if err := tt.Click("Next"); err != nil {
		t.Fatalf("Next again: %v", err)
	}
	if w.page != pageLicense {
		t.Fatalf("page = %d, want license", w.page)
	}

	if err := tt.Click("I accept the terms in the License Agreement"); err != nil {
		t.Fatalf("accept checkbox: %v", err)
	}
	if !w.licenseAccepted {
		t.Fatal("accept checkbox did not toggle")
	}
	if err := tt.Click("Next"); err != nil {
		t.Fatalf("Next after accept: %v", err)
	}
	if w.page != pageDirectory {
		t.Fatalf("page = %d, want directory", w.page)
	}

	// 3. Directory: an invalid folder stays put with an inline error.
	if !tt.HasText("Choose Install Folder") || !tt.HasText("Step 3 of 5") {
		t.Fatalf("directory page missing: %q", tt.Texts())
	}
	w.dir = `relative\folder`
	tt.Frame()
	if err := tt.Click("Next"); err != nil {
		t.Fatalf("Next with relative folder: %v", err)
	}
	if w.page != pageDirectory {
		t.Fatalf("invalid folder left the page: page=%d", w.page)
	}
	if w.dirErr == "" || !tt.HasText(w.msg["dirInvalid"]) {
		t.Fatalf("inline folder error not shown (dirErr=%q texts=%q)", w.dirErr, tt.Texts())
	}

	// A valid absolute folder proceeds and is normalized.
	w.dir = filepath.Join(t.TempDir(), "Apps", "MirrPane") + `\`
	tt.Frame()
	if err := tt.Click("Next"); err != nil {
		t.Fatalf("Next with valid folder: %v", err)
	}
	if w.page != pageTasks {
		t.Fatalf("page = %d, want tasks", w.page)
	}
	if strings.HasSuffix(w.dir, `\`) || w.dirErr != "" {
		t.Fatalf("folder not normalized: dir=%q dirErr=%q", w.dir, w.dirErr)
	}

	// 4. Tasks: desktop shortcut defaults off and toggles.
	if w.shortcut {
		t.Fatal("desktop shortcut should default off")
	}
	if !tt.HasText("Select Additional Tasks") || !tt.HasText("Create a desktop shortcut") {
		t.Fatalf("tasks page missing: %q", tt.Texts())
	}
	if err := tt.Click("Create a desktop shortcut"); err != nil {
		t.Fatalf("shortcut checkbox: %v", err)
	}
	if !w.shortcut {
		t.Fatal("desktop shortcut did not toggle")
	}
	if err := tt.Click("Next"); err != nil {
		t.Fatalf("Next from tasks: %v", err)
	}
	if w.page != pageReady {
		t.Fatalf("page = %d, want ready", w.page)
	}

	// 5. Ready: folder, version and task summary; Back returns to tasks.
	if !tt.HasText("Ready to Install") || !tt.HasText(w.dir) || !tt.HasText("9.9.9-test") || !tt.HasText("Install") {
		t.Fatalf("ready summary incomplete: %q", tt.Texts())
	}
	if err := tt.Click("Back"); err != nil {
		t.Fatalf("Back from ready: %v", err)
	}
	if w.page != pageTasks || !tt.HasText("Select Additional Tasks") {
		t.Fatalf("Back from ready: page=%d texts=%q", w.page, tt.Texts())
	}
	if err := tt.Click("Next"); err != nil {
		t.Fatalf("Next again: %v", err)
	}
	if w.page != pageReady {
		t.Fatalf("page = %d, want ready", w.page)
	}

	opts := w.installOptions()
	if opts.Dir != w.dir || !opts.HasTask("desktopicon") {
		t.Fatalf("installOptions = %+v, want Dir=%q with desktopicon", opts, w.dir)
	}

	// Cancel on a wizard page quits without installing and exits with Inno
	// Setup's cancel code 2.
	if err := tt.Click("Cancel"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if *quits != 1 {
		t.Fatalf("quit calls = %d, want 1", *quits)
	}
	if w.exitCode != 2 {
		t.Fatalf("exitCode after Cancel = %d, want 2", w.exitCode)
	}
}

// The welcome page offers a language picker only when the display language
// matched neither Chinese nor English (languageChoice), and choosing a
// language switches every text of the wizard.
func TestWizardLanguageChoice(t *testing.T) {
	payload := testPayload(t, map[string]string{"LICENSE": "MIT"})
	w, _ := testWizard(t, "chinesetraditional", payload, nil)
	w.languageChoice = true
	tt := ui.NewTester(w.view, 660, 540)
	tt.Frame()
	for _, want := range []string{"介面語言", "繁體中文", "English", "下一步"} {
		if !tt.HasText(want) {
			t.Fatalf("welcome page without %q: %q", want, tt.Texts())
		}
	}
	if err := tt.Click("English"); err != nil {
		t.Fatalf("click English: %v", err)
	}
	tt.Frame()
	if w.lang != "english" || w.msg["next"] != "Next" {
		t.Fatalf("language not switched: lang=%q next=%q", w.lang, w.msg["next"])
	}
	if !tt.HasText("Welcome to the 鏡屏 MirrPane 9.9.9-test Setup Wizard") || !tt.HasText("Next") {
		t.Fatalf("welcome page did not follow the language: %q", tt.Texts())
	}
	// Unknown languages are ignored.
	w.setLanguage("klingon")
	if w.lang != "english" {
		t.Fatalf("setLanguage(klingon) changed the language to %q", w.lang)
	}
	// Without an ambiguous display language the picker does not appear.
	plain, _ := testWizard(t, "english", payload, nil)
	plain.languageChoice = false
	tt2 := ui.NewTester(plain.view, 660, 540)
	tt2.Frame()
	if tt2.HasText("繁體中文") {
		t.Fatalf("language picker shown without languageChoice: %q", tt2.Texts())
	}
}

func TestWizardOptionsDefaults(t *testing.T) {
	payload := testPayload(t, map[string]string{"LICENSE": "MIT"})
	dir := filepath.Join(t.TempDir(), "Apps", "MirrPane")
	opts := setup.ParseOptions([]string{"/DIR=" + dir})
	w := newWizard(opts, "chinesetraditional", "9.9.9-test", payload, nil, setup.OpenLogger(""), false)

	if w.page != pageWelcome || w.shortcut || !w.launch || w.licenseAccepted {
		t.Fatalf("unexpected initial state: %+v", w)
	}
	if want := setup.NormalizeDir(dir); w.dir != want {
		t.Fatalf("initial dir = %q, want %q", w.dir, want)
	}
	if got, want := w.windowTitle(), "鏡屏 MirrPane 9.9.9-test 安裝程式"; got != want {
		t.Fatalf("windowTitle = %q, want %q", got, want)
	}
	wEn := newWizard(setup.ParseOptions([]string{"/DIR=" + dir}), "english", "9.9.9-test", payload, nil, setup.OpenLogger(""), false)
	if got, want := wEn.windowTitle(), "MirrPane 9.9.9-test Setup"; got != want {
		t.Fatalf("english windowTitle = %q, want %q", got, want)
	}

	// /TASKS=desktopicon pre-checks the box.
	taskOpts := setup.ParseOptions([]string{"/DIR=" + dir, "/TASKS=desktopicon"})
	w2 := newWizard(taskOpts, "english", "1.0.0", payload, nil, setup.OpenLogger(""), false)
	if !w2.shortcut || !w2.installOptions().HasTask("desktopicon") {
		t.Fatal("/TASKS=desktopicon was not carried into the wizard")
	}
	// Unchecking replaces the task list with an explicit exclusion, so an
	// upgrade without /TASKS= does not carry the old desktopicon forward.
	w2.shortcut = false
	if opts := w2.installOptions(); opts.HasTask("desktopicon") || len(opts.Tasks) != 1 || opts.Tasks[0] != "!desktopicon" {
		t.Fatalf("unchecked shortcut tasks = %v, want [!desktopicon]", opts.Tasks)
	}
}

func TestWizardLicenseMissing(t *testing.T) {
	// No embedded payload: the license page shows a notice and still allows
	// acceptance so the rest of the wizard stays reachable.
	w, _ := testWizard(t, "english", nil, errors.New("no payload"))
	if w.licenseErr == nil || w.license != "" {
		t.Fatalf("license = %q, err = %v", w.license, w.licenseErr)
	}
	w.page = pageLicense
	tt := ui.NewTester(w.view, 660, 540)
	tt.Frame()
	if !tt.HasText(w.msg["licenseMissing"]) {
		t.Fatalf("missing-license notice not shown: %q", tt.Texts())
	}
	if err := tt.Click("I accept the terms in the License Agreement"); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if !w.licenseAccepted {
		t.Fatal("accept checkbox did not toggle without license text")
	}
	if err := tt.Click("Next"); err != nil {
		t.Fatalf("Next: %v", err)
	}
	if w.page != pageDirectory {
		t.Fatalf("page = %d, want directory", w.page)
	}
}

func TestWizardErrorPageAndClose(t *testing.T) {
	w, quits := testWizard(t, "chinesetraditional", nil, errors.New("this development build has no embedded installer payload"))
	w.page = pageReady
	tt := ui.NewTester(w.view, 660, 540)
	tt.Frame()
	if err := tt.Click("安裝"); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if w.page != pageError || w.exitCode != 1 {
		t.Fatalf("page=%d exit=%d, want error/1", w.page, w.exitCode)
	}
	if !tt.HasText("安裝失敗") || !tt.HasText("this development build has no embedded installer payload") {
		t.Fatalf("error page incomplete: %q", tt.Texts())
	}
	if err := tt.Click("關閉"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if *quits != 1 || w.exitCode != 1 {
		t.Fatalf("quit calls=%d exit=%d, want 1/1", *quits, w.exitCode)
	}

	// Engine errors are localized by key on the error page; vcamRenameFailed
	// names the DLL path.
	dll := `D:\Apps\MirrPane\virtual-camera\MirrPaneVirtualCamera.dll`
	w2, _ := testWizard(t, "chinesetraditional", testPayload(t, map[string]string{"LICENSE": "MIT"}), nil)
	w2.fail(&setup.UserError{Key: setup.ErrKeyVcamRename, Arg: dll, Msg: "engine text"})
	tt2 := ui.NewTester(w2.view, 660, 540)
	tt2.Frame()
	if w2.page != pageError || w2.exitCode != 1 {
		t.Fatalf("fail: page=%d exit=%d", w2.page, w2.exitCode)
	}
	if !tt2.HasText("無法更新虛擬攝影機元件") || !tt2.HasText(dll) {
		t.Fatalf("localized vcam error missing: %q", tt2.Texts())
	}
	if tt2.HasText("engine text") {
		t.Fatalf("engine's English text leaked onto the localized error page: %q", tt2.Texts())
	}
}

func TestWizardDonePageFinish(t *testing.T) {
	w, quits := testWizard(t, "english", testPayload(t, map[string]string{"LICENSE": "MIT"}), nil)
	w.page = pageDone
	w.dir = filepath.Join(t.TempDir(), "Apps", "MirrPane")

	var launches []string
	oldLaunch := launchApp
	launchApp = func(exe, dir string) error {
		launches = append(launches, exe+"|"+dir)
		return nil
	}
	t.Cleanup(func() { launchApp = oldLaunch })

	tt := ui.NewTester(w.view, 660, 540)
	tt.Frame()
	if !tt.HasText("Installation Complete") || !tt.HasText(w.dir) {
		t.Fatalf("done page incomplete: %q", tt.Texts())
	}
	if !w.launch {
		t.Fatal("launch checkbox should default on")
	}
	if !tt.HasText(fmt.Sprintf(w.msg["launch"], setup.AppName)) {
		t.Fatalf("launch checkbox label missing: %q", tt.Texts())
	}
	if err := tt.Click("Finish"); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	want := setup.AppendPath(w.dir, setup.AppExe) + "|" + w.dir
	if len(launches) != 1 || launches[0] != want {
		t.Fatalf("launches = %v, want [%s]", launches, want)
	}
	if *quits != 1 {
		t.Fatalf("quit calls = %d, want 1", *quits)
	}
	// The quit closes the window; its OnClose handler runs complete() again
	// and must not launch or quit a second time.
	w.complete()
	if len(launches) != 1 || *quits != 1 {
		t.Fatalf("complete ran twice: launches=%v quits=%d", launches, *quits)
	}

	// Without the launch box, Finish starts nothing and still quits.
	w3, quits3 := testWizard(t, "english", testPayload(t, map[string]string{"LICENSE": "MIT"}), nil)
	w3.page = pageDone
	w3.dir = w.dir
	w3.launch = false
	launches = nil
	tt3 := ui.NewTester(w3.view, 660, 540)
	tt3.Frame()
	if err := tt3.Click("Finish"); err != nil {
		t.Fatalf("Finish without launch: %v", err)
	}
	if len(launches) != 0 || *quits3 != 1 {
		t.Fatalf("unchecked launch: launches=%v quits=%d", launches, *quits3)
	}
}

// checkInside asserts that text is rendered with a visible box inside a
// width×height window.
func checkInside(t *testing.T, tt *ui.Tester, text string, width, height int) {
	t.Helper()
	r, ok := tt.Find(text)
	if !ok {
		t.Fatalf("%q not found; texts: %q", text, tt.Texts())
	}
	if r.W <= 0 || r.H <= 0 || r.X < -0.5 || r.Y < -0.5 || r.X+r.W > float32(width)+0.5 || r.Y+r.H > float32(height)+0.5 {
		t.Fatalf("%q at %+v is not inside the %dx%d window", text, r, width, height)
	}
}

func TestWizardPagesRenderAtWindowSizes(t *testing.T) {
	payload := testPayload(t, map[string]string{"LICENSE": strings.Repeat("GNU GENERAL PUBLIC LICENSE\n", 80)})
	for _, lang := range []string{"chinesetraditional", "english"} {
		msg := messages(lang)
		for _, size := range [][2]int{{544, 421}, {640, 500}, {900, 700}} {
			w, _ := testWizard(t, lang, payload, nil)
			w.dir = `C:\Users\Example\AppData\Local\Programs\MirrPane`
			for _, tc := range []struct {
				page  wizardPage
				text  string // a text that must be visible and inside the window
				check func()
			}{
				{pageWelcome, msg["next"], nil},
				{pageLicense, msg["accept"], nil},
				{pageDirectory, msg["next"], func() { w.dirErr = "" }},
				{pageTasks, msg["taskDesktop"], nil},
				{pageReady, msg["install"], nil},
				{pageInstalling, msg["installingHeading"], func() {
					w.progress = setup.ProgressEvent{Stage: "files", Fraction: 0.42, Name: "ffmpeg/avcodec-63.dll"}
				}},
				{pageDone, msg["finish"], nil},
				{pageError, msg["close"], func() { w.installErrText = msg["errorGeneric"] }},
			} {
				w.page = tc.page
				if tc.check != nil {
					tc.check()
				}
				tt := ui.NewTester(w.view, size[0], size[1])
				tt.Frame()
				if tt.FramePending() {
					t.Fatalf("%s page %d at %v keeps asking for frames", lang, tc.page, size)
				}
				checkInside(t, tt, tc.text, size[0], size[1])
			}
		}
	}
}

func TestWizardDarkAndInstallingStatus(t *testing.T) {
	w, _ := testWizard(t, "english", testPayload(t, map[string]string{"LICENSE": "MIT"}), nil)
	w.page = pageInstalling
	w.progress = setup.ProgressEvent{Stage: "files", Fraction: 0.426, Name: "ffmpeg/avcodec-63.dll"}
	tt := ui.NewTesterWith(w.view, 640, 500, ui.TesterOptions{Dark: true})
	tt.Frame()
	if !tt.HasText("Installing...") || !tt.HasText(`Copying files: ffmpeg\avcodec-63.dll`) || !tt.HasText("43%") {
		t.Fatalf("installing page incomplete: %q", tt.Texts())
	}
	// No navigation while installing.
	for _, gone := range []string{"Back", "Next", "Cancel", "Finish"} {
		if tt.HasText(gone) {
			t.Fatalf("installing page shows %q", gone)
		}
	}

	if got, want := w.progressStatus(setup.ProgressEvent{Stage: "files"}), "Copying files..."; got != want {
		t.Fatalf("empty file status = %q, want %q", got, want)
	}
	for _, tc := range []struct {
		stage string
		want  string
	}{
		{"prepare", w.msg["stagePrepare"]},
		{"close", w.msg["stageClose"]},
		{"post", w.msg["stagePost"]},
		{"registry", w.msg["stageRegistry"]},
		{"done", w.msg["stageDone"]},
		{"unknown", w.msg["stagePrepare"]},
	} {
		if got := w.progressStatus(setup.ProgressEvent{Stage: tc.stage}); got != tc.want {
			t.Errorf("progressStatus(%q) = %q, want %q", tc.stage, got, tc.want)
		}
	}
}

func TestSilentWizardProgressView(t *testing.T) {
	opts := setup.ParseOptions([]string{"/DIR=" + filepath.Join(t.TempDir(), "MirrPane")})
	w := newSilentWizard(opts, "chinesetraditional", "1.0.0", []byte("zip"), nil, setup.OpenLogger(""))
	// Building the state does not start the engine; the window does.
	if w.page != pageInstalling || w.exitCode != 0 {
		t.Fatalf("page=%d exit=%d, want installing/0", w.page, w.exitCode)
	}
	w.progress = setup.ProgressEvent{Stage: "files", Fraction: 0.5, Name: "ffmpeg/avcodec-63.dll"}
	tt := ui.NewTester(w.view, 480, 280)
	tt.Frame()
	if !tt.HasText("正在安裝...") || !tt.HasText(`正在複製檔案：ffmpeg\avcodec-63.dll`) || !tt.HasText("50%") {
		t.Fatalf("silent progress incomplete: %q", tt.Texts())
	}
	for _, gone := range []string{"上一步", "下一步", "取消", "關閉"} {
		if tt.HasText(gone) {
			t.Fatalf("silent progress window shows %q", gone)
		}
	}
	// /SILENT passes the command line to the engine unchanged and never
	// launches the app.
	if opts := w.installOptions(); opts.Dir != w.opts.Dir || opts.HasTask("desktopicon") {
		t.Fatalf("silent installOptions changed the command line: %+v", opts)
	}
	if w.launch {
		t.Fatal("silent wizard must not launch the app after installing")
	}
}

func TestSilentWizardErrorAndClose(t *testing.T) {
	opts := setup.ParseOptions([]string{"/DIR=" + filepath.Join(t.TempDir(), "MirrPane")})
	payloadErr := errors.New("this development build has no embedded installer payload")
	w := newSilentWizard(opts, "english", "1.0.0", nil, payloadErr, setup.OpenLogger(""))
	quits := 0
	w.quit = func() { quits++ }
	if w.page != pageError || w.exitCode != 1 {
		t.Fatalf("page=%d exit=%d, want error/1", w.page, w.exitCode)
	}
	tt := ui.NewTester(w.view, 480, 280)
	tt.Frame()
	for _, gone := range []string{"Back", "Next", "Cancel"} {
		if tt.HasText(gone) {
			t.Fatalf("silent error window shows %q", gone)
		}
	}
	if !tt.HasText("Installation Failed") || !tt.HasText(payloadErr.Error()) {
		t.Fatalf("silent error incomplete: %q", tt.Texts())
	}
	if err := tt.Click("Close"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if quits != 1 || w.exitCode != 1 {
		t.Fatalf("quits=%d exit=%d, want 1/1", quits, w.exitCode)
	}
}

// TestVerySilentMissingPayload runs the real dispatch on a development build:
// /VERYSILENT with the placeholder payload must log the problem and exit 1
// without creating a window or installing anything.
func TestVerySilentMissingPayload(t *testing.T) {
	if _, err := loadPayload(); err == nil {
		t.Skip("built with an embedded installer payload; the missing-payload path does not apply")
	}
	dir := filepath.Join(t.TempDir(), "MirrPane")
	logPath := filepath.Join(t.TempDir(), "setup.log")
	code := run([]string{"/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART", "/DIR=" + dir, "/LOG=" + logPath})
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("log not written: %v", err)
	}
	if !strings.Contains(string(data), "no embedded installer payload") {
		t.Fatalf("log missing payload error:\n%s", data)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatalf("install folder %s was created despite the missing payload", dir)
	}
}

// A /VERYSILENT failure reports itself with a native message box unless
// /SUPPRESSMSGBOXES was given, and the text names the localized problem and
// the log file when /LOG= was passed.
func TestVerySilentFailureMessageBox(t *testing.T) {
	orig := showErrorBox
	defer func() { showErrorBox = orig }()
	var boxes [][2]string
	showErrorBox = func(title, text string) { boxes = append(boxes, [2]string{title, text}) }

	payloadErr := errors.New("this development build has no embedded installer payload")
	dir := filepath.Join(t.TempDir(), "MirrPane")
	logPath := filepath.Join(t.TempDir(), "setup.log")
	opts := setup.ParseOptions([]string{"/VERYSILENT", "/DIR=" + dir, "/LOG=" + logPath, "/LANG=english"})
	if code := installVerySilent(opts, "1.0.0", "english", nil, payloadErr, setup.OpenLogger("")); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if len(boxes) != 1 {
		t.Fatalf("message boxes = %d, want 1", len(boxes))
	}
	if boxes[0][0] != "Installation Failed" || !strings.Contains(boxes[0][1], payloadErr.Error()) || !strings.Contains(boxes[0][1], "Setup log: "+logPath) {
		t.Fatalf("message box = %q", boxes[0])
	}

	// /SUPPRESSMSGBOXES keeps the headless path silent.
	boxes = nil
	quiet := setup.ParseOptions([]string{"/VERYSILENT", "/SUPPRESSMSGBOXES", "/DIR=" + dir})
	if code := installVerySilent(quiet, "1.0.0", "english", nil, payloadErr, setup.OpenLogger("")); code != 1 || len(boxes) != 0 {
		t.Fatalf("suppressed failure: code=%d boxes=%d", code, len(boxes))
	}
}

// /RELAUNCH starts the installed app from its own folder; the in-app updater
// relies on it to reopen MirrPane after a silent update.
func TestRelaunchInstalled(t *testing.T) {
	orig := launchApp
	defer func() { launchApp = orig }()
	var gotExe, gotDir string
	launchApp = func(exe, dir string) error {
		gotExe, gotDir = exe, dir
		return nil
	}
	dir := filepath.Join(t.TempDir(), "Apps", "MirrPane")
	opts := setup.ParseOptions([]string{"/VERYSILENT", "/RELAUNCH", "/DIR=" + dir})
	relaunchInstalled(opts, setup.OpenLogger(""))
	if gotExe != filepath.Join(dir, setup.AppExe) || gotDir != dir {
		t.Fatalf("launchApp(%q, %q), want %q in %q", gotExe, gotDir, setup.AppExe, dir)
	}
}

// /SILENT honours /RELAUNCH like /VERYSILENT: the app starts again after a
// successful install only when the switch was given.
func TestRelaunchAfterSilentInstall(t *testing.T) {
	orig := launchApp
	defer func() { launchApp = orig }()
	calls := 0
	launchApp = func(exe, dir string) error { calls++; return nil }
	dir := filepath.Join(t.TempDir(), "MirrPane")
	mk := func(args ...string) *wizard {
		return newSilentWizard(setup.ParseOptions(args), "english", "1.0.0", []byte("zip"), nil, setup.OpenLogger(""))
	}
	w := mk("/SILENT", "/RELAUNCH", "/DIR="+dir)
	w.relaunchAfterSilentInstall()
	if calls != 1 {
		t.Fatalf("relaunch calls after /SILENT /RELAUNCH = %d, want 1", calls)
	}
	mk("/SILENT", "/DIR="+dir).relaunchAfterSilentInstall()
	if calls != 1 {
		t.Fatalf("/SILENT without /RELAUNCH launched the app: calls = %d", calls)
	}
	interactive := newWizard(setup.ParseOptions([]string{"/RELAUNCH", "/DIR=" + dir}), "english", "1.0.0", []byte("zip"), nil, setup.OpenLogger(""), false)
	interactive.relaunchAfterSilentInstall()
	if calls != 1 {
		t.Fatalf("interactive wizard relaunched through the silent path: calls = %d", calls)
	}
}

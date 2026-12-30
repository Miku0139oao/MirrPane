//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/Miku0139oao/MirrPane/backend/internal/setup"
)

// testAppDir is an install folder as the uninstaller sees it.
const testAppDir = `C:\Users\ada\AppData\Local\Programs\MirrPane`

// wizardHarness drives a wizard like the window does: the engine goroutine's
// update calls are queued and run later on the test goroutine, so the state
// is only ever touched from one goroutine at a time.
type wizardHarness struct {
	w     *wizard
	mu    sync.Mutex
	queue []func()
}

func newHarness(lang, appDir string, hasUserData bool, run uninstaller) *wizardHarness {
	h := &wizardHarness{w: newWizard(lang, appDir, hasUserData)}
	h.w.update = h.enqueue
	h.w.uninstaller = run
	h.w.dirExists = func() bool { return false }
	return h
}

func (h *wizardHarness) enqueue(fn func()) {
	h.mu.Lock()
	h.queue = append(h.queue, fn)
	h.mu.Unlock()
}

// drain runs the queued UI-thread updates.
func (h *wizardHarness) drain() {
	for {
		h.mu.Lock()
		if len(h.queue) == 0 {
			h.mu.Unlock()
			return
		}
		fn := h.queue[0]
		h.queue = h.queue[1:]
		h.mu.Unlock()
		fn()
	}
}

// waitDrains runs queued updates until done reports true.
func (h *wizardHarness) waitDrains(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.drain()
		if done() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s (page %v, running %v)", what, h.w.page, h.w.running)
		}
		time.Sleep(time.Millisecond)
	}
}

// The two string tables carry every piece of text, and nothing is left in
// English or in Chinese only.
func TestLanguageStringsComplete(t *testing.T) {
	zh := reflect.ValueOf(traditionalChineseStrings)
	en := reflect.ValueOf(englishStrings)
	for i := 0; i < zh.NumField(); i++ {
		name := zh.Type().Field(i).Name
		z, e := zh.Field(i).String(), en.Field(i).String()
		if strings.TrimSpace(z) == "" {
			t.Errorf("traditionalChineseStrings.%s is empty", name)
		}
		if strings.TrimSpace(e) == "" {
			t.Errorf("englishStrings.%s is empty", name)
		}
		if z == e {
			t.Errorf("%s is identical in both languages: %q", name, z)
		}
	}
}

// The copy the uninstaller flow is specified in.
func TestLanguageRequiredCopy(t *testing.T) {
	cases := []struct{ got, want, what string }{
		{traditionalChineseStrings.WindowTitle, "鏡屏 MirrPane 解除安裝", "zh window title"},
		{englishStrings.WindowTitle, "MirrPane Uninstall", "en window title"},
		{traditionalChineseStrings.PromptHeading, "保留您的設定？", "zh prompt heading"},
		{englishStrings.PromptHeading, "Keep your settings?", "en prompt heading"},
		{traditionalChineseStrings.KeepButton, "保留設定（建議）", "zh keep button"},
		{englishStrings.KeepButton, "Keep settings (Recommended)", "en keep button"},
		{traditionalChineseStrings.DeleteButton, "刪除設定", "zh delete button"},
		{englishStrings.DeleteButton, "Delete settings", "en delete button"},
		{traditionalChineseStrings.CancelButton, "取消", "zh cancel button"},
		{englishStrings.CancelButton, "Cancel", "en cancel button"},
		{traditionalChineseStrings.ProgressHeading, "正在解除安裝...", "zh progress heading"},
		{englishStrings.ProgressHeading, "Uninstalling...", "en progress heading"},
		{traditionalChineseStrings.DoneHeading, "解除安裝完成", "zh done heading"},
		{englishStrings.DoneHeading, "Uninstall Complete", "en done heading"},
		{traditionalChineseStrings.ErrorHeading, "解除安裝失敗", "zh error heading"},
		{englishStrings.ErrorHeading, "Uninstall Failed", "en error heading"},
		{traditionalChineseStrings.CloseButton, "關閉", "zh close button"},
		{englishStrings.CloseButton, "Close", "en close button"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.what, c.got, c.want)
		}
	}
	if !strings.HasPrefix(traditionalChineseStrings.PromptBody, "要保留鏡屏的設定、日誌與截圖嗎？按「保留設定」保留（建議），按「刪除設定」刪除它們。錄影檔一律保留。") {
		t.Errorf("zh prompt body = %q", traditionalChineseStrings.PromptBody)
	}

	// Both prompt bodies format with the folder path, and every one-verb
	// message formats cleanly.
	const dir = `C:\Users\ada\AppData\Local\Programs\MirrPane`
	for name, s := range map[string]*uiStrings{"zh": &traditionalChineseStrings, "en": &englishStrings} {
		body := fmt.Sprintf(s.PromptBody, dir)
		if !strings.Contains(body, dir) {
			t.Errorf("%s prompt body does not name the folder: %q", name, body)
		}
		for field, text := range map[string]string{
			"PromptBody":        s.PromptBody,
			"DoneRemaining":     s.DoneRemaining,
			"ErrorVcamRename":   s.ErrorVcamRename,
			"ErrorInstallDir":   s.ErrorInstallDir,
			"ErrorDeleteFailed": s.ErrorDeleteFailed,
		} {
			if strings.Count(text, "%s") != 1 {
				t.Errorf("%s.%s has %d placeholders, want 1: %q", name, field, strings.Count(text, "%s"), text)
			}
			if got := fmt.Sprintf(text, dir); strings.Contains(got, "%!") || !strings.Contains(got, dir) {
				t.Errorf("%s.%s does not format the path: %q", name, field, got)
			}
		}
	}
}

func TestStringsForLanguage(t *testing.T) {
	cases := []struct {
		lang string
		want *uiStrings
	}{
		{"english", &englishStrings},
		{"English", &englishStrings},
		{"en", &englishStrings},
		{"chinesetraditional", &traditionalChineseStrings},
		{"zh-tw", &traditionalChineseStrings},
		{"", &traditionalChineseStrings},
		{"klingon", &traditionalChineseStrings},
	}
	for _, c := range cases {
		if got := stringsFor(c.lang); got != c.want {
			t.Errorf("stringsFor(%q) = %p, want %p", c.lang, got, c.want)
		}
	}
}

// An explicit /LANG= overrides the manifest language (Inno Setup's
// uninstaller lets /LANG= override the install-time choice); without a flag
// the manifest's language wins over the system language, and an unsupported
// manifest value falls back to /LANG= or the system language.
func TestUninstallLanguage(t *testing.T) {
	dir := t.TempDir()
	if got := uninstallLanguage("english", dir); got != "english" {
		t.Fatalf("without a manifest: %q, want english", got)
	}
	m := &setup.Manifest{Language: "chinesetraditional"}
	if err := m.Write(setup.ManifestPath(dir)); err != nil {
		t.Fatal(err)
	}
	if got := uninstallLanguage("", dir); got != "chinesetraditional" {
		t.Fatalf("manifest language did not win without a flag: %q", got)
	}
	if got := uninstallLanguage("english", dir); got != "english" {
		t.Fatalf("/LANG= did not override the manifest language: %q", got)
	}
	if got := uninstallLanguage("klingon", dir); got != "chinesetraditional" {
		t.Fatalf("unsupported /LANG= overrode the manifest: %q", got)
	}
	m.Language = "klingon"
	if err := m.Write(setup.ManifestPath(dir)); err != nil {
		t.Fatal(err)
	}
	if got := uninstallLanguage("english", dir); got != "english" {
		t.Fatalf("unsupported manifest language: %q, want english", got)
	}
	if got := uninstallLanguage("", dir); got != setup.SystemLanguage() {
		t.Fatalf("unsupported manifest without a flag: %q, want the system language", got)
	}
	// A broken manifest falls back like a missing one.
	if err := os.WriteFile(setup.ManifestPath(dir), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := uninstallLanguage("english", dir); got != "english" {
		t.Fatalf("broken manifest: %q, want english", got)
	}
}

func TestStageText(t *testing.T) {
	en := &englishStrings
	for _, stage := range []string{"prepare", "close", "vcam", "files", "registry", "prune", "done"} {
		got := stageText(en, stage, false)
		if got == "" || got == en.StageDefault {
			t.Errorf("stage %q has no text of its own: %q", stage, got)
		}
	}
	if got := stageText(en, "files", true); got != stageText(en, "files", false) {
		t.Errorf("files stage depends on deleteData: %q", got)
	}
	if got := stageText(en, "userdata", false); got != en.StageUserDataKeep {
		t.Errorf("userdata kept = %q", got)
	}
	if got := stageText(en, "userdata", true); got != en.StageUserDataDelete {
		t.Errorf("userdata deleted = %q", got)
	}
	if got := stageText(en, "unknown-stage", false); got != en.StageDefault {
		t.Errorf("unknown stage = %q", got)
	}
	if stageText(&traditionalChineseStrings, "prepare", false) == en.StagePrepare {
		t.Error("zh and en stage text are the same")
	}
}

func TestDoneMessage(t *testing.T) {
	en := &englishStrings
	if got := doneMessage(en, false, false, testAppDir); got != en.DoneMessageKeep {
		t.Errorf("keep message = %q", got)
	}
	if got := doneMessage(en, true, false, testAppDir); got != en.DoneMessageDeleted {
		t.Errorf("delete message = %q", got)
	}
	got := doneMessage(en, false, true, testAppDir)
	if !strings.HasPrefix(got, en.DoneMessageKeep) || !strings.Contains(got, testAppDir) {
		t.Errorf("keep message with folder left = %q", got)
	}
	got = doneMessage(&traditionalChineseStrings, true, true, testAppDir)
	if !strings.Contains(got, testAppDir) || !strings.Contains(got, "已保留") {
		t.Errorf("zh delete message with folder left = %q", got)
	}
}

func TestLocalizeError(t *testing.T) {
	if got := localizeError("english", nil); got != "" {
		t.Errorf("localizeError(nil) = %q", got)
	}
	plain := errors.New("engine exploded")
	if got := localizeError("english", plain); got != "engine exploded" {
		t.Errorf("plain error = %q", got)
	}
	dll := testAppDir + `\virtual-camera\MirrPaneVirtualCamera.dll`
	vcam := &setup.UserError{Key: setup.ErrKeyVcamRename, Arg: dll, Msg: "engine english message"}
	zh := localizeError("chinesetraditional", vcam)
	en := localizeError("english", vcam)
	for _, got := range []string{zh, en} {
		if !strings.Contains(got, dll) {
			t.Errorf("vcam error does not name the DLL: %q", got)
		}
		if got == vcam.Msg {
			t.Errorf("vcam error was not localized: %q", got)
		}
	}
	if zh == en {
		t.Errorf("vcam error is the same in both languages: %q", zh)
	}
	// Wrapped user errors are localized too.
	wrapped := fmt.Errorf("uninstall: %w", &setup.UserError{Key: setup.ErrKeyInstallDir, Arg: `C:\`, Msg: "Invalid uninstall folder: C:\\"})
	if got := localizeError("english", wrapped); !strings.Contains(got, `C:\`) || got == wrapped.Error() {
		t.Errorf("wrapped install dir error = %q", got)
	}
	if got := localizeError("chinesetraditional", &setup.UserError{Key: setup.ErrKeyCloseFailed, Msg: "engine message"}); got != traditionalChineseStrings.ErrorCloseFailed {
		t.Errorf("close failed = %q", got)
	}
	// An unknown key keeps the engine's own message.
	if got := localizeError("english", &setup.UserError{Key: "somethingElse", Arg: "x", Msg: "engine says no"}); got != "engine says no" {
		t.Errorf("unknown key = %q", got)
	}
	// A known key without its argument falls back instead of printing %!s.
	if got := localizeError("english", &setup.UserError{Key: setup.ErrKeyVcamRename, Msg: "engine says no"}); got != "engine says no" {
		t.Errorf("vcam error without arg = %q", got)
	}
}

func TestClampFraction(t *testing.T) {
	cases := map[float64]float64{0.5: 0.5, 0: 0, 1: 1, -1: 0, 2.5: 1}
	for in, want := range cases {
		if got := clampFraction(in); got != want {
			t.Errorf("clampFraction(%v) = %v, want %v", in, got, want)
		}
	}
	nan := 0.0
	nan /= nan
	if got := clampFraction(nan); got != 0 {
		t.Errorf("clampFraction(NaN) = %v, want 0", got)
	}
}

func TestPromptDecision(t *testing.T) {
	if d := decidePrompt(choiceKeep); !d.start || d.deleteData || d.quit {
		t.Errorf("keep = %+v, want start without deleting data", d)
	}
	if d := decidePrompt(choiceDelete); !d.start || !d.deleteData || d.quit {
		t.Errorf("delete = %+v, want start deleting data", d)
	}
	if d := decidePrompt(choiceCancel); d.start || d.deleteData || !d.quit {
		t.Errorf("cancel = %+v, want quit without starting", d)
	}
	if d := decidePrompt(promptChoice(42)); d.start || d.deleteData || !d.quit {
		t.Errorf("unknown choice = %+v, want quit", d)
	}
}

// With settings, logs or screenshots present the wizard opens on the prompt
// page and does not start the engine on its own.
func TestWizardWaitsForPromptWhenUserDataExists(t *testing.T) {
	ran := false
	h := newHarness("english", testAppDir, true, func(string, bool, setup.UninstallProgressFunc) error {
		ran = true
		return nil
	})
	if h.w.page != pagePrompt {
		t.Fatalf("initial page = %v, want prompt", h.w.page)
	}
	if h.w.startIfReady() {
		t.Fatal("started without asking about existing user data")
	}
	if ran || h.w.running {
		t.Fatal("engine ran behind the prompt")
	}
}

// Without user data there is nothing to ask: the wizard starts at once with
// deleteData=false.
func TestWizardWithoutUserDataStartsImmediately(t *testing.T) {
	type call struct {
		appDir     string
		deleteData bool
	}
	calls := make(chan call, 1)
	h := newHarness("english", testAppDir, false, func(appDir string, deleteData bool, report setup.UninstallProgressFunc) error {
		calls <- call{appDir, deleteData}
		report(setup.UninstallProgress{Stage: "files", Fraction: 0.4})
		return nil
	})
	if !h.w.startIfReady() {
		t.Fatal("did not start without user data")
	}
	if h.w.page != pageProgress || !h.w.running {
		t.Fatalf("after start: page %v, running %v", h.w.page, h.w.running)
	}
	h.waitDrains(t, "the uninstall to finish", func() bool { return h.w.page == pageDone })
	c := <-calls
	if c.appDir != testAppDir {
		t.Errorf("engine got appDir %q, want %q", c.appDir, testAppDir)
	}
	if c.deleteData {
		t.Error("deleteData = true without asking")
	}
	if h.w.running {
		t.Error("still running on the done page")
	}
}

func TestWizardPromptChoices(t *testing.T) {
	t.Run("cancel quits without uninstalling", func(t *testing.T) {
		called := false
		h := newHarness("english", testAppDir, true, func(string, bool, setup.UninstallProgressFunc) error {
			called = true
			return nil
		})
		quits := 0
		h.w.quit = func() { quits++ }
		h.w.choose(choiceCancel)
		if quits != 1 {
			t.Errorf("quit called %d times, want 1", quits)
		}
		if !h.w.canceled {
			t.Error("cancel did not record canceled: the exit code would be 0")
		}
		if called || h.w.running || h.w.page != pagePrompt {
			t.Errorf("cancel started work: called %v, running %v, page %v", called, h.w.running, h.w.page)
		}
	})
	t.Run("keep starts without deleting data", func(t *testing.T) {
		deletes := make(chan bool, 1)
		h := newHarness("english", testAppDir, true, func(_ string, deleteData bool, _ setup.UninstallProgressFunc) error {
			deletes <- deleteData
			return nil
		})
		quits := 0
		h.w.quit = func() { quits++ }
		h.w.choose(choiceKeep)
		h.waitDrains(t, "the keep uninstall", func() bool { return h.w.page == pageDone })
		if <-deletes {
			t.Error("keep started with deleteData = true")
		}
		if quits != 0 {
			t.Errorf("keep quit the window %d times", quits)
		}
		if h.w.deleteData {
			t.Error("wizard recorded deleteData = true on keep")
		}
	})
	t.Run("delete starts deleting data", func(t *testing.T) {
		deletes := make(chan bool, 1)
		h := newHarness("english", testAppDir, true, func(_ string, deleteData bool, _ setup.UninstallProgressFunc) error {
			deletes <- deleteData
			return nil
		})
		h.w.choose(choiceDelete)
		h.waitDrains(t, "the delete uninstall", func() bool { return h.w.page == pageDone })
		if !<-deletes {
			t.Error("delete started with deleteData = false")
		}
		if !h.w.deleteData {
			t.Error("wizard did not record deleteData = true")
		}
	})
	t.Run("a later choice is ignored while running", func(t *testing.T) {
		release := make(chan struct{})
		h := newHarness("english", testAppDir, true, func(string, bool, setup.UninstallProgressFunc) error {
			<-release
			return nil
		})
		quits := 0
		h.w.quit = func() { quits++ }
		h.w.choose(choiceKeep)
		h.w.choose(choiceCancel)
		h.w.choose(choiceDelete)
		if quits != 0 {
			t.Errorf("a choice while running quit the window %d times", quits)
		}
		if h.w.page != pageProgress || !h.w.running || h.w.deleteData {
			t.Errorf("after extra choices: page %v, running %v, deleteData %v", h.w.page, h.w.running, h.w.deleteData)
		}
		close(release)
		h.waitDrains(t, "the uninstall to finish", func() bool { return h.w.page == pageDone })
		if h.w.deleteData {
			t.Error("a later choice changed deleteData")
		}
	})
}

func TestWizardProgressUpdatesAndFinishes(t *testing.T) {
	release := make(chan struct{})
	reported := make(chan struct{})
	h := newHarness("english", testAppDir, true, func(_ string, _ bool, report setup.UninstallProgressFunc) error {
		report(setup.UninstallProgress{Stage: "files", Fraction: 0.42})
		close(reported)
		<-release
		return nil
	})
	h.w.dirExists = func() bool { return true }
	h.w.choose(choiceKeep)
	<-reported
	h.waitDrains(t, "the files stage", func() bool { return h.w.stage == "files" })
	if h.w.fraction != 0.42 {
		t.Errorf("fraction = %v, want 0.42", h.w.fraction)
	}
	if !h.w.running || h.w.page != pageProgress {
		t.Errorf("during the run: running %v, page %v", h.w.running, h.w.page)
	}
	close(release)
	h.waitDrains(t, "the uninstall to finish", func() bool { return h.w.page == pageDone })
	if h.w.running {
		t.Error("still running on the done page")
	}
	if h.w.fraction != 1 || h.w.stage != "done" {
		t.Errorf("final progress = %v at stage %q, want 1 at done", h.w.fraction, h.w.stage)
	}
	if !h.w.folderLeft {
		t.Error("folderLeft = false although the folder exists")
	}
	if h.w.failed {
		t.Error("failed on a successful uninstall")
	}
}

func TestWizardErrorPage(t *testing.T) {
	dll := testAppDir + `\virtual-camera\MirrPaneVirtualCamera.dll`
	h := newHarness("chinesetraditional", testAppDir, false, func(string, bool, setup.UninstallProgressFunc) error {
		return &setup.UserError{Key: setup.ErrKeyVcamRename, Arg: dll, Msg: "The virtual camera DLL could not be moved aside."}
	})
	h.w.startIfReady()
	h.waitDrains(t, "the error page", func() bool { return h.w.page == pageError })
	if !h.w.failed || h.w.running {
		t.Errorf("on the error page: failed %v, running %v", h.w.failed, h.w.running)
	}
	if !strings.Contains(h.w.errText, dll) {
		t.Errorf("errText = %q, want it to name %q", h.w.errText, dll)
	}
	if h.w.errText == "The virtual camera DLL could not be moved aside." {
		t.Error("engine message was not localized")
	}
	if strings.Contains(h.w.errText, "%!") {
		t.Errorf("errText has a bad format verb: %q", h.w.errText)
	}
}

func TestWizardErrorFallsBackToEngineMessage(t *testing.T) {
	h := newHarness("english", testAppDir, false, func(string, bool, setup.UninstallProgressFunc) error {
		return errors.New("access is denied")
	})
	h.w.startIfReady()
	h.waitDrains(t, "the error page", func() bool { return h.w.page == pageError })
	if h.w.errText != "access is denied" {
		t.Errorf("errText = %q, want the engine message", h.w.errText)
	}
}

// The prompt page shows the question, the folder and the three choices;
// Keep settings runs the uninstall keeping data and leads to the done page.
func TestPromptViewKeepLeadsToDone(t *testing.T) {
	deletes := make(chan bool, 1)
	h := newHarness("chinesetraditional", testAppDir, true, func(_ string, deleteData bool, report setup.UninstallProgressFunc) error {
		deletes <- deleteData
		report(setup.UninstallProgress{Stage: "files", Fraction: 0.3})
		return nil
	})
	quits := make(chan struct{}, 1)
	h.w.quit = func() { quits <- struct{}{} }
	view := ui.NewTester(h.w.view, 560, 380)
	view.Frame()
	for _, want := range []string{"保留您的設定？", "保留設定（建議）", "刪除設定", "取消"} {
		if !view.HasText(want) {
			t.Errorf("prompt page missing %q: %v", want, view.Texts())
		}
	}
	if !view.HasText(testAppDir) {
		t.Errorf("prompt page does not name the folder %q: %v", testAppDir, view.Texts())
	}
	if err := view.Click("保留設定（建議）"); err != nil {
		t.Fatalf("click keep: %v", err)
	}
	if got := <-deletes; got {
		t.Error("keep started the engine with deleteData = true")
	}
	h.waitDrains(t, "the done page", func() bool { return h.w.page == pageDone })
	view.Frame()
	if !view.HasText("解除安裝完成") {
		t.Fatalf("done page not shown after the uninstall: %v", view.Texts())
	}
	if !view.HasText(traditionalChineseStrings.DoneMessageKeep) {
		t.Errorf("done page does not carry the keep message: %v", view.Texts())
	}
	if err := view.Click("關閉"); err != nil {
		t.Fatalf("click close: %v", err)
	}
	select {
	case <-quits:
	default:
		t.Error("Close did not quit the window")
	}
}

// Delete settings starts the uninstall with deleteData=true; the done page
// then says the settings were deleted.
func TestPromptViewDeleteStartsDeleting(t *testing.T) {
	deletes := make(chan bool, 1)
	h := newHarness("english", testAppDir, true, func(_ string, deleteData bool, _ setup.UninstallProgressFunc) error {
		deletes <- deleteData
		return nil
	})
	view := ui.NewTester(h.w.view, 560, 380)
	view.Frame()
	if err := view.Click("Delete settings"); err != nil {
		t.Fatalf("click delete: %v", err)
	}
	if !<-deletes {
		t.Error("Delete settings started the engine with deleteData = false")
	}
	h.waitDrains(t, "the done page", func() bool { return h.w.page == pageDone })
	view.Frame()
	if !view.HasText("Uninstall Complete") {
		t.Fatalf("done page not shown: %v", view.Texts())
	}
	if !view.HasText(englishStrings.DoneMessageDeleted) {
		t.Errorf("done page does not carry the delete message: %v", view.Texts())
	}
}

// Cancel quits without starting the engine.
func TestPromptViewCancelOnlyQuits(t *testing.T) {
	called := false
	h := newHarness("english", testAppDir, true, func(string, bool, setup.UninstallProgressFunc) error {
		called = true
		return nil
	})
	quits := make(chan struct{}, 1)
	h.w.quit = func() { quits <- struct{}{} }
	view := ui.NewTester(h.w.view, 560, 380)
	view.Frame()
	if err := view.Click("Cancel"); err != nil {
		t.Fatalf("click cancel: %v", err)
	}
	select {
	case <-quits:
	default:
		t.Error("Cancel did not quit the window")
	}
	if called || h.w.running || h.w.page != pagePrompt {
		t.Errorf("cancel started work: called %v, running %v, page %v", called, h.w.running, h.w.page)
	}
}

// The progress page names the running stage, shows the fraction and keeps
// the window busy (so OnClose can refuse to close it) until the engine ends.
func TestProgressViewShowsStageWhileRunning(t *testing.T) {
	release := make(chan struct{})
	reported := make(chan struct{})
	h := newHarness("english", testAppDir, true, func(_ string, _ bool, report setup.UninstallProgressFunc) error {
		report(setup.UninstallProgress{Stage: "vcam", Fraction: 0.2})
		close(reported)
		<-release
		return nil
	})
	view := ui.NewTester(h.w.view, 560, 380)
	view.Frame()
	if err := view.Click("Keep settings (Recommended)"); err != nil {
		t.Fatalf("click keep: %v", err)
	}
	<-reported
	h.waitDrains(t, "the vcam stage", func() bool { return h.w.stage == "vcam" })
	view.Frame()
	if !view.HasText("Uninstalling...") {
		t.Fatalf("progress heading missing: %v", view.Texts())
	}
	if !view.HasText(englishStrings.StageVcam) {
		t.Errorf("progress page does not name the vcam stage: %v", view.Texts())
	}
	if !view.HasText("20%") {
		t.Errorf("progress page does not show the percentage: %v", view.Texts())
	}
	if !h.w.running {
		t.Error("wizard is not marked running while the engine works")
	}
	info, ok := view.AccessByRole(ui.RoleProgress, "Uninstalling...")
	if !ok {
		t.Fatalf("no accessible progress bar: %v", view.Texts())
	}
	if info.Now < 0.19 || info.Now > 0.21 {
		t.Errorf("progress bar at %v, want 0.2", info.Now)
	}
	close(release)
	h.waitDrains(t, "the done page", func() bool { return h.w.page == pageDone })
	view.Frame()
	if !view.HasText("Uninstall Complete") {
		t.Fatalf("done page not shown after the run: %v", view.Texts())
	}
	if h.w.running {
		t.Error("wizard still marked running on the done page")
	}
}

// When the install folder itself is gone after the uninstall the done page
// does not talk about remaining files.
func TestDoneViewWithoutRemainingFiles(t *testing.T) {
	h := newHarness("english", testAppDir, false, func(string, bool, setup.UninstallProgressFunc) error {
		return nil
	})
	h.w.dirExists = func() bool { return false }
	h.w.startIfReady()
	h.waitDrains(t, "the done page", func() bool { return h.w.page == pageDone })
	view := ui.NewTester(h.w.view, 560, 380)
	view.Frame()
	if !view.HasText("Uninstall Complete") {
		t.Fatalf("done page missing: %v", view.Texts())
	}
	if view.HasText(testAppDir) {
		t.Errorf("done page names %q although the folder is gone: %v", testAppDir, view.Texts())
	}
}

// The error page shows the localized reason and a Close button that quits.
func TestErrorViewShowsLocalizedReason(t *testing.T) {
	dll := testAppDir + `\virtual-camera\MirrPaneVirtualCamera.dll`
	h := newHarness("english", testAppDir, false, func(string, bool, setup.UninstallProgressFunc) error {
		return &setup.UserError{Key: setup.ErrKeyVcamRename, Arg: dll, Msg: "engine message"}
	})
	quits := make(chan struct{}, 1)
	h.w.quit = func() { quits <- struct{}{} }
	h.w.startIfReady()
	h.waitDrains(t, "the error page", func() bool { return h.w.page == pageError })
	view := ui.NewTester(h.w.view, 560, 380)
	view.Frame()
	if !view.HasText("Uninstall Failed") {
		t.Fatalf("error heading missing: %v", view.Texts())
	}
	if !view.HasText(dll) {
		t.Errorf("localized error does not name %s: %v", dll, view.Texts())
	}
	if view.HasText("engine message") {
		t.Errorf("engine message shown instead of the localized text: %v", view.Texts())
	}
	if err := view.Click("Close"); err != nil {
		t.Fatalf("click close: %v", err)
	}
	select {
	case <-quits:
	default:
		t.Error("Close did not quit the window")
	}
}

// At the minimum window size the prompt still shows its heading and all
// three buttons; the body scrolls instead of pushing them out.
func TestPromptViewAtMinimumSize(t *testing.T) {
	h := newHarness("english", testAppDir, true, func(string, bool, setup.UninstallProgressFunc) error {
		return nil
	})
	view := ui.NewTester(h.w.view, 480, 320)
	view.Frame()
	if !view.HasText("Keep your settings?") {
		t.Errorf("heading missing at the minimum size: %v", view.Texts())
	}
	for _, label := range []string{"Keep settings (Recommended)", "Delete settings", "Cancel"} {
		if _, ok := view.Find(label); !ok {
			t.Errorf("button %q is not shown at the minimum window size: %v", label, view.Texts())
		}
	}
}

func TestHandoffCopyPath(t *testing.T) {
	got := handoffCopyPath(4242, 1735000000123456789)
	want := filepath.Join(os.TempDir(), "MirrPane-uninstall-4242-1735000000123456789.exe")
	if got != want {
		t.Fatalf("handoffCopyPath = %q, want %q", got, want)
	}
	if !pathWithinDir(got, os.TempDir()) {
		t.Fatalf("handoff copy %q is not inside the temp folder", got)
	}
}

func TestHandoffArgs(t *testing.T) {
	raw := []string{"/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART", "/DELETEUSERDATA", `/LOG=relative\uninstall.log`}
	absLog := `C:\Users\ada\uninstall.log`
	got := handoffArgs(`C:/Users/ada/AppData/Local/Programs/MirrPane/`, raw, absLog)
	want := []string{
		`--uninstall-dir=C:\Users\ada\AppData\Local\Programs\MirrPane`, "--uninstall-handoff",
		"/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART", "/DELETEUSERDATA", `/LOG=relative\uninstall.log`,
		"/LOG=" + absLog,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("handoffArgs = %q, want %q", got, want)
	}
	// The temp copy parses the handoff arguments as its own options; the
	// resolved absolute log path comes last and wins over the relative one.
	opts := setup.ParseOptions(got)
	if opts.UninstallDir != `C:\Users\ada\AppData\Local\Programs\MirrPane` {
		t.Errorf("parsed UninstallDir = %q", opts.UninstallDir)
	}
	if !opts.Handoff {
		t.Error("handoff flag lost in the handoff")
	}
	if !opts.IsSilent() || !opts.SuppressMsgBoxes || !opts.NoRestart || !opts.DeleteUserData {
		t.Errorf("switches lost in the handoff: %+v", opts)
	}
	if opts.LogPath != absLog {
		t.Errorf("parsed LogPath = %q, want %q", opts.LogPath, absLog)
	}
	// Without a log path no /LOG= argument is appended.
	if got := handoffArgs(`C:\Apps\MirrPane`, []string{"/SILENT"}, ""); len(got) != 3 || got[0] != `--uninstall-dir=C:\Apps\MirrPane` || got[1] != "--uninstall-handoff" || got[2] != "/SILENT" {
		t.Errorf("handoffArgs without log = %q", got)
	}
	// Caller-supplied internal switches are dropped: they cannot override the
	// injected install folder or trigger another handoff.
	filtered := handoffArgs(`C:\Apps\MirrPane`, []string{"--uninstall-dir=D:\\Other", "--uninstall-handoff", "/SILENT"}, "")
	wantFiltered := []string{`--uninstall-dir=C:\Apps\MirrPane`, "--uninstall-handoff", "/SILENT"}
	if !reflect.DeepEqual(filtered, wantFiltered) {
		t.Errorf("handoffArgs with caller internal switches = %q, want %q", filtered, wantFiltered)
	}
	if len(raw) != 5 || raw[0] != "/VERYSILENT" {
		t.Errorf("handoffArgs modified the caller's slice: %q", raw)
	}
}

// /VERYSILENT hides the temp copy; /SILENT and interactive runs must not set
// HideWindow, because Windows ignores the first ShowWindow of a process
// started that way and the window would open hidden.
func TestHandoffSysProcAttr(t *testing.T) {
	hidden := handoffSysProcAttr(true)
	if !hidden.HideWindow {
		t.Error("very silent handoff does not hide the temp copy")
	}
	shown := handoffSysProcAttr(false)
	if shown.HideWindow {
		t.Error("handoff sets HideWindow: the /SILENT or interactive window would open hidden")
	}
	for _, a := range []*syscall.SysProcAttr{hidden, shown} {
		if a.CreationFlags != createNoWindow {
			t.Errorf("CreationFlags = %#x, want %#x", a.CreationFlags, createNoWindow)
		}
	}
}

func TestCopyExecutable(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "unins000.exe")
	dst := filepath.Join(dir, "copy.exe")
	payload := []byte("MZ fake uninstaller payload")
	if err := os.WriteFile(src, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	// A file already at the destination is replaced.
	if err := os.WriteFile(dst, []byte("old contents"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := copyExecutable(src, dst); err != nil {
		t.Fatalf("copyExecutable: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("copy = %q, want %q", got, payload)
	}
	if err := copyExecutable(filepath.Join(dir, "missing.exe"), filepath.Join(dir, "new.exe")); err == nil {
		t.Fatal("copying a missing source succeeded")
	}
	if _, err := os.Stat(filepath.Join(dir, "new.exe")); !os.IsNotExist(err) {
		t.Fatalf("failed copy left a destination behind (err %v)", err)
	}
}

func TestPathWithinDir(t *testing.T) {
	const temp = `C:\Users\Ada\AppData\Local\Temp`
	cases := []struct {
		path, dir string
		want      bool
	}{
		{`C:\Users\Ada\AppData\Local\Temp\MirrPane-uninstall-1-2.exe`, temp, true},
		{`C:\Users\Ada\AppData\Local\Temp\sub\MirrPane-uninstall-1-2.exe`, temp, true},
		{`c:\users\ada\appdata\local\temp\MirrPane-uninstall-1-2.exe`, temp, true},
		{`C:\Users\Ada\AppData\Local\Temp\upper.exe`, `c:\users\ada\appdata\local\temp`, true},
		{temp, temp, false},
		{`C:\Users\Ada\AppData\Local\Temp\..\MirrPane-uninstall.exe`, temp, false},
		{`C:\Users\Ada\AppData\Local\Temp2\MirrPane-uninstall.exe`, temp, false},
		{`C:\Program Files\MirrPane\unins000.exe`, temp, false},
		{``, temp, false},
		{`C:\x`, ``, false},
	}
	for _, c := range cases {
		if got := pathWithinDir(c.path, c.dir); got != c.want {
			t.Errorf("pathWithinDir(%q, %q) = %v, want %v", c.path, c.dir, got, c.want)
		}
	}
}

func TestSelfDeleteCommand(t *testing.T) {
	temp := os.TempDir()
	path := filepath.Join(temp, "MirrPane-uninstall-99-123.exe")
	cmd, ok := selfDeleteCommand(path)
	if !ok || cmd == nil {
		t.Fatalf("no self-delete command for temp path %q", path)
	}
	attr := cmd.SysProcAttr
	if attr == nil {
		t.Fatal("missing SysProcAttr")
	}
	if !attr.HideWindow {
		t.Error("HideWindow is off: a console window would flash")
	}
	if attr.CreationFlags != createNoWindow {
		t.Errorf("CreationFlags = %#x, want %#x", attr.CreationFlags, createNoWindow)
	}
	script := `ping -n 3 127.0.0.1 >nul & del /f /q "!MP_TARGET!"`
	if !strings.Contains(attr.CmdLine, ` /d /v:on /s /c "`+script+`"`) {
		t.Errorf("CmdLine = %q is not in the delayed-expansion /s /c form", attr.CmdLine)
	}
	if strings.Contains(attr.CmdLine, path) {
		t.Errorf("CmdLine = %q should not interpolate raw path directly", attr.CmdLine)
	}
	foundEnv := false
	for _, e := range cmd.Env {
		if e == "MP_TARGET="+path {
			foundEnv = true
		}
	}
	if !foundEnv {
		t.Errorf("MP_TARGET=%s missing from cmd.Env", path)
	}

	// Literal %VAR% in a path must stay in the environment variable, never
	// interpolated into the cmd script text.
	evilPath := filepath.Join(temp, "MirrPane-uninstall-%COMSPEC%-1.exe")
	evilCmd, ok := selfDeleteCommand(evilPath)
	if !ok || evilCmd == nil {
		t.Fatalf("expected temp copy path %q to be accepted", evilPath)
	}
	if strings.Contains(evilCmd.SysProcAttr.CmdLine, "%COMSPEC%") {
		t.Errorf("CmdLine interpolated raw %%VAR%% path: %q", evilCmd.SysProcAttr.CmdLine)
	}

	// Paths outside direct MirrPane-uninstall-*.exe copies in %TEMP% are never
	// scheduled: an installed unins000.exe (even inside %TEMP%) must not be
	// deleted by this helper.
	for _, outside := range []string{
		`C:\Program Files\MirrPane\unins000.exe`,
		filepath.Join(temp, "app", "unins000.exe"),
		filepath.Join(temp, "sub", "MirrPane-uninstall-1-2.exe"),
		filepath.Join(temp, "unins000.exe"),
		temp,
		filepath.Join(filepath.Dir(temp), "MirrPane-uninstall-1-2.exe"),
		"",
	} {
		if cmd, ok := selfDeleteCommand(outside); ok || cmd != nil {
			t.Errorf("selfDeleteCommand(%q) = (%v, %v), want refused", outside, cmd, ok)
		}
	}
}

func TestIsHandoffTempCopy(t *testing.T) {
	temp := os.TempDir()
	if !isHandoffTempCopy(filepath.Join(temp, "MirrPane-uninstall-123-456.exe")) {
		t.Fatal("direct MirrPane-uninstall-*.exe in TEMP should be accepted")
	}
	for _, reject := range []string{
		filepath.Join(temp, "MirrPane-installer-test-abc", "app", "unins000.exe"),
		filepath.Join(temp, "sub", "MirrPane-uninstall-123-456.exe"),
		filepath.Join(temp, "unins000.exe"),
		`C:\Program Files\MirrPane\MirrPane-uninstall-123-456.exe`,
		"",
	} {
		if isHandoffTempCopy(reject) {
			t.Errorf("isHandoffTempCopy(%q) = true, want false", reject)
		}
	}
}

// A /SILENT run starts the engine without the prompt, uses the data choice
// from the command line, and closes itself when the uninstall succeeds.
func TestWizardSilentStartsDeletingAndAutoQuits(t *testing.T) {
	deletes := make(chan bool, 1)
	h := newHarness("english", testAppDir, true, func(_ string, deleteData bool, _ setup.UninstallProgressFunc) error {
		deletes <- deleteData
		return nil
	})
	quits := 0
	h.w.quit = func() { quits++ }
	h.w.silent = true
	h.w.begin(true)
	if h.w.page != pageProgress || !h.w.running || !h.w.deleteData {
		t.Fatalf("after begin: page %v running %v deleteData %v", h.w.page, h.w.running, h.w.deleteData)
	}
	h.waitDrains(t, "the silent uninstall to finish", func() bool { return h.w.page == pageDone })
	if !<-deletes {
		t.Error("silent /DELETEUSERDATA run did not delete user data")
	}
	if quits != 1 {
		t.Errorf("silent run quit %d times after success, want 1", quits)
	}
	if h.w.canceled || h.w.failed {
		t.Errorf("silent success recorded canceled=%v failed=%v", h.w.canceled, h.w.failed)
	}
}

// dirRemaining ignores the original unins000.exe during a handoff run: the
// original deletes it right after the window closes, so the done page must not
// report the folder as containing remaining files for it alone.
func TestDirRemaining(t *testing.T) {
	dir := t.TempDir()
	if dirRemaining(dir, true) || dirRemaining(dir, false) {
		t.Fatal("empty folder reported as remaining")
	}
	if err := os.WriteFile(filepath.Join(dir, setup.UninstallerName), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if dirRemaining(dir, true) {
		t.Fatal("handoff run counted the original unins000.exe as remaining")
	}
	if !dirRemaining(dir, false) {
		t.Fatal("non-handoff run ignored unins000.exe")
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !dirRemaining(dir, true) {
		t.Fatal("handoff run ignored a remaining user file")
	}
}

// rootDir refuses drive and share roots as install folders.
func TestRootDir(t *testing.T) {
	for _, root := range []string{"", `C:\`, `D:/`, `\\server\share`} {
		if !rootDir(root) {
			t.Errorf("rootDir(%q) = false, want true", root)
		}
	}
	for _, dir := range []string{`C:\Apps\MirrPane`, `\\server\share\MirrPane`} {
		if rootDir(dir) {
			t.Errorf("rootDir(%q) = true, want false", dir)
		}
	}
}

// hiddenScriptCommand puts the script in cmd's delayed-expansion /s /c form
// with no window and passes paths via env vars.
func TestHiddenScriptCommand(t *testing.T) {
	script := `ping -n 4 127.0.0.1 >nul & del /f /q "!MP_TARGET!"`
	cmd := hiddenScriptCommand(script, `MP_TARGET=C:\x\y.exe`)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.HideWindow || cmd.SysProcAttr.CreationFlags != createNoWindow {
		t.Fatalf("SysProcAttr = %+v", cmd.SysProcAttr)
	}
	if !strings.Contains(cmd.SysProcAttr.CmdLine, ` /d /v:on /s /c "`+script+`"`) {
		t.Errorf("CmdLine = %q is not in the delayed-expansion /s /c form", cmd.SysProcAttr.CmdLine)
	}
}

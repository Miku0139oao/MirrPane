//go:build windows

package main

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/Miku0139oao/MirrPane/backend/internal/setup"
)

// wizardPage is one screen of the setup wizard. The first five pages are the
// steps the user walks through; the last three belong to the installation
// itself.
type wizardPage int

const (
	pageWelcome wizardPage = iota
	pageLicense
	pageDirectory
	pageTasks
	pageReady
	pageInstalling
	pageDone
	pageError
)

// wizardStepCount is the number of pages the step indicator counts.
const wizardStepCount = 5

// wizard holds the state both setup windows show. The view runs on the UI
// thread and is a pure function of this state; the install goroutine reports
// back only through win.Update, which serializes its writes onto the UI
// thread.
type wizard struct {
	opts       setup.Options
	lang       string
	version    string
	payload    []byte
	payloadErr error
	log        *setup.Logger
	// msg is the localized string table for lang (see messages).
	msg map[string]string

	// silent is true for a /SILENT run: the view shows only progress (or an
	// error with a Close button), never wizard pages.
	silent bool
	win    *mygo.Window
	// quit ends the application; tests replace it with a counter so no
	// MyGo runtime is needed.
	quit func()

	// license is the LICENSE text from the payload; licenseErr is set when
	// the payload has none, and the license page then shows a notice and
	// still lets the user accept.
	license    string
	licenseErr error

	page wizardPage

	// languageChoice is set when the Windows display language is neither
	// Chinese nor English and no /LANG= was given: the welcome page then
	// offers a 繁體中文 / English choice, like Inno Setup's Select Setup
	// Language dialog, so those users can switch to English.
	languageChoice bool

	// Wizard inputs.
	licenseAccepted bool
	dir             string
	dirErr          string
	shortcut        bool
	launch          bool

	// Install state, written on the UI thread only.
	progress       setup.ProgressEvent
	installErrText string
	completed      bool
	exitCode       int
}

// newWizard builds the wizard state from the parsed command line and the
// loaded payload. lang is a setup.ResolveLanguage value.
func newWizard(opts setup.Options, lang, version string, payload []byte, payloadErr error, log *setup.Logger, silent bool) *wizard {
	if lang != "english" {
		lang = "chinesetraditional"
	}
	dir := setup.InstallDirFor(opts)
	// On an upgrade without /TASKS= the previous installation's desktopicon
	// task is carried forward (see setup.HasPreviousDesktopTask), so the box
	// starts ticked when the shortcut is already there.
	shortcut := opts.HasTask("desktopicon") || (len(opts.Tasks) == 0 && setup.HasPreviousDesktopTask(dir))
	w := &wizard{
		opts:       opts,
		lang:       lang,
		version:    version,
		payload:    payload,
		payloadErr: payloadErr,
		log:        log,
		msg:        messages(lang),
		silent:     silent,
		dir:        dir,
		shortcut:   shortcut,
		launch:     true,
		quit:       func() { mygo.App.Quit() },
	}
	if _, ambiguous := setup.SystemLanguageChoice(); ambiguous && setup.NormalizeLanguage(opts.Lang) == "" {
		w.languageChoice = true
	}
	w.license, w.licenseErr = licenseFromPayload(payload, payloadErr)
	return w
}

// setLanguage switches the wizard's language table in place. The welcome page
// offers it only when the display language matched neither Chinese nor
// English (languageChoice); everything rendered later reads w.msg, so the
// whole wizard follows.
func (w *wizard) setLanguage(lang string) {
	lang = setup.NormalizeLanguage(lang)
	if lang == "" || lang == w.lang {
		return
	}
	w.lang = lang
	w.msg = messages(lang)
	// The native window title was fixed when the window was created; follow
	// the new language too (SetTitle runs directly on the UI thread).
	if w.win != nil {
		w.win.SetTitle(w.windowTitle())
	}
}

// newSilentWizard builds a /SILENT run: the progress-only window starts the
// installation by itself, or shows the payload error when there is nothing to
// install.
func newSilentWizard(opts setup.Options, lang, version string, payload []byte, payloadErr error, log *setup.Logger) *wizard {
	w := newWizard(opts, lang, version, payload, payloadErr, log, true)
	// /SILENT never launches the app after installing.
	w.launch = false
	if payloadErr != nil {
		log.Printf("error: %v", payloadErr)
		w.fail(payloadErr)
	} else {
		w.page = pageInstalling
		w.progress = setup.ProgressEvent{Stage: "prepare", Fraction: 0}
	}
	return w
}

// ---------- strings, errors and payload helpers ----------

// zhTW and en are the wizard's string tables. The error keys equal the
// setup.ErrKey* constants so localizeError can look them up directly; the
// vcamRenameFailed message takes the DLL path with %s.
var zhTW = map[string]string{
	"appName":       "鏡屏 MirrPane 安裝程式",
	"windowTitle":   "鏡屏 MirrPane %s 安裝程式",
	"appSubtitle":   "安裝程式",
	"step":          "步驟 %d / %d",
	"languageLabel": "介面語言",
	"back":          "上一步",
	"next":          "下一步",
	"cancel":        "取消",
	"close":         "關閉",
	"browse":        "瀏覽...",
	"browseTitle":   "選擇安裝資料夾",
	"accept":        "我接受授權合約中的條款",

	"welcomeTitle": "歡迎使用 %s %s 安裝精靈",
	"welcomeIntro": "本精靈會將鏡屏 MirrPane（AirPlay 無線鏡像接收器）安裝到您的使用者資料夾，不需要系統管理員權限。",
	"welcomeBody":  "安裝過程會關閉從同一資料夾執行中的鏡屏 MirrPane，並更新虛擬攝影機元件。您可以隨時按「取消」結束安裝。",

	"licenseHeading": "授權合約",
	"licenseIntro":   "請閱讀下列授權合約。您必須接受條款才能繼續安裝。",
	"licenseMissing": "無法讀取授權合約內容。您仍可接受條款並繼續安裝。",

	"dirHeading": "選擇安裝資料夾",
	"dirIntro":   "請選擇要安裝鏡屏 MirrPane 的資料夾。預設會安裝在您的使用者資料夾，不需要系統管理員權限。",
	"dirLabel":   "安裝資料夾",
	"dirInvalid": `請輸入有效的完整資料夾路徑，例如 C:\Users\您的名稱\AppData\Local\Programs\MirrPane。`,

	"tasksHeading":      "選擇額外工作",
	"tasksIntro":        "請選擇安裝時要一併完成的工作。",
	"taskDesktop":       "建立桌面捷徑",
	"taskDesktopHint":   "在桌面建立鏡屏 MirrPane 的捷徑。",
	"taskStartMenuNote": "安裝程式一律會在「開始」功能表建立捷徑。",

	"readyHeading":      "準備安裝",
	"readyIntro":        "安裝程式已準備好將鏡屏 MirrPane 安裝到您的電腦。請按「安裝」開始，或按「上一步」變更設定。",
	"readyFolderLabel":  "安裝資料夾",
	"readyVersionLabel": "版本",
	"readyTasksLabel":   "額外工作",
	"install":           "安裝",

	"installingHeading": "正在安裝...",
	"installingHint":    "安裝期間請勿關閉視窗。",
	"stagePrepare":      "正在準備安裝...",
	"stageClose":        "正在關閉執行中的鏡屏 MirrPane...",
	"stageFiles":        "正在複製檔案：%s",
	"stageFilesEmpty":   "正在複製檔案...",
	"stagePost":         "正在設定安裝...",
	"stageRegistry":     "正在登錄解除安裝資訊...",
	"stageDone":         "正在完成安裝...",

	"doneHeading": "安裝完成",
	"doneMessage": "%s 已安裝到下列資料夾。",
	"launch":      "啟動%s",
	"finish":      "完成",

	"errorHeading": "安裝失敗",
	"errorIntro":   "安裝程式無法完成安裝。詳細資訊如下：",
	"errorHint":    "請關閉此視窗。修正問題後，再重新執行安裝程式。",
	"errorGeneric": "安裝程式發生未預期的錯誤。",

	"closeFailed":       "無法關閉執行中的鏡屏 MirrPane。請結束錄影並關閉程式後，再重新執行安裝程式。",
	"vcamRenameFailed":  "無法更新虛擬攝影機元件，因為 %s 無法移開。請關閉正在使用虛擬攝影機的應用程式，然後再試一次。",
	"extractFailed":     "無法寫入程式檔案。請確認您有權限寫入安裝資料夾，且磁碟空間足夠。",
	"shortcutFailed":    "無法建立捷徑。",
	"registryFailed":    "無法將解除安裝資訊寫入登錄。",
	"manifestFailed":    "無法寫入解除安裝資訊。",
	"installDirInvalid": "無法使用安裝資料夾。請確認路徑有效且您有權限寫入。",
	"uninstallerFailed": "無法安裝解除安裝程式。",
	"errorLogHint":      "安裝記錄：%s",
}

var en = map[string]string{
	"appName":       "MirrPane Setup",
	"windowTitle":   "MirrPane %s Setup",
	"appSubtitle":   "Setup",
	"step":          "Step %d of %d",
	"languageLabel": "Language",
	"back":          "Back",
	"next":          "Next",
	"cancel":        "Cancel",
	"close":         "Close",
	"browse":        "Browse...",
	"browseTitle":   "Choose Install Folder",
	"accept":        "I accept the terms in the License Agreement",

	"welcomeTitle": "Welcome to the %s %s Setup Wizard",
	"welcomeIntro": "This wizard installs 鏡屏 MirrPane, an AirPlay wireless mirroring receiver, into your user folder. Administrator rights are not required.",
	"welcomeBody":  "Setup closes any 鏡屏 MirrPane running from the same folder and updates the virtual camera component. You can click Cancel at any time to exit without installing.",

	"licenseHeading": "License Agreement",
	"licenseIntro":   "Please read the following license agreement. You must accept the terms to continue.",
	"licenseMissing": "The license text could not be read. You can still accept the terms and continue.",

	"dirHeading": "Choose Install Folder",
	"dirIntro":   "Choose the folder where 鏡屏 MirrPane will be installed. The default is in your user folder and does not require administrator rights.",
	"dirLabel":   "Install folder",
	"dirInvalid": `Enter a valid full folder path, for example C:\Users\YourName\AppData\Local\Programs\MirrPane.`,

	"tasksHeading":      "Select Additional Tasks",
	"tasksIntro":        "Choose the additional tasks Setup should perform.",
	"taskDesktop":       "Create a desktop shortcut",
	"taskDesktopHint":   "Place a 鏡屏 MirrPane shortcut on your desktop.",
	"taskStartMenuNote": "A Start Menu shortcut is always created.",

	"readyHeading":      "Ready to Install",
	"readyIntro":        "Setup is ready to install 鏡屏 MirrPane. Click Install to begin, or Back to review your choices.",
	"readyFolderLabel":  "Install folder",
	"readyVersionLabel": "Version",
	"readyTasksLabel":   "Additional tasks",
	"install":           "Install",

	"installingHeading": "Installing...",
	"installingHint":    "Please do not close this window while Setup runs.",
	"stagePrepare":      "Preparing installation...",
	"stageClose":        "Closing running 鏡屏 MirrPane...",
	"stageFiles":        "Copying files: %s",
	"stageFilesEmpty":   "Copying files...",
	"stagePost":         "Configuring the installation...",
	"stageRegistry":     "Registering the uninstaller...",
	"stageDone":         "Finishing up...",

	"doneHeading": "Installation Complete",
	"doneMessage": "%s has been installed to the following folder.",
	"launch":      "Launch %s",
	"finish":      "Finish",

	"errorHeading": "Installation Failed",
	"errorIntro":   "Setup could not complete the installation. Details:",
	"errorHint":    "You can close this window. Fix the problem and run Setup again.",
	"errorGeneric": "Setup encountered an unexpected error.",

	"closeFailed":       "Setup could not close the running MirrPane. Finish any recording, close it, then run Setup again.",
	"vcamRenameFailed":  "Setup cannot update the virtual camera component because %s cannot be moved aside. Close the application using it and run Setup again.",
	"extractFailed":     "Setup could not write the program files. Check that you can write to the install folder and that there is enough free disk space.",
	"shortcutFailed":    "Setup could not create shortcuts.",
	"registryFailed":    "Setup could not write the uninstall registration.",
	"manifestFailed":    "Setup could not write the uninstall information.",
	"installDirInvalid": "Setup could not use the install folder. Make sure the path is valid and that you can write to it.",
	"uninstallerFailed": "Setup could not install the uninstaller.",
	"errorLogHint":      "Setup log: %s",
}

// messages returns the localized string table for a resolved language code
// ("chinesetraditional" or "english"; anything else falls back to Chinese, as
// setup.ResolveLanguage does).
func messages(lang string) map[string]string {
	if setup.NormalizeLanguage(lang) == "english" {
		return en
	}
	return zhTW
}

// localizeError renders an installer failure for the error page: engine errors
// (*setup.UserError) are looked up by Key in the localized table, with %s
// filled from Arg (vcamRenameFailed names the DLL path). Errors without a
// table entry, or errors that are not UserErrors (a missing payload, say),
// show the engine's or payload's own text.
func localizeError(err error, lang string) string {
	if err == nil {
		return ""
	}
	table := messages(lang)
	var userErr *setup.UserError
	if errors.As(err, &userErr) {
		if userErr.Key != "" {
			if tpl, ok := table[userErr.Key]; ok {
				if strings.Contains(tpl, "%s") {
					return fmt.Sprintf(tpl, userErr.Arg)
				}
				return tpl
			}
		}
		if userErr.Msg != "" {
			return userErr.Msg
		}
	}
	return err.Error()
}

// maxZipTextBytes caps how much of a payload entry stringsFromZip reads, so a
// malformed archive cannot make the wizard allocate unbounded memory.
const maxZipTextBytes = 2 << 20

// stringsFromZip returns the contents of the entry name from an installer
// payload zip. Entry names are compared without regard to case or slash
// direction, since archives written on Windows may record backslashes.
func stringsFromZip(payload []byte, name string) (string, error) {
	want := zipEntryName(name)
	if len(payload) == 0 {
		return "", errors.New("installer payload is empty")
	}
	zr, err := zip.NewReader(bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		return "", fmt.Errorf("open payload: %w", err)
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !strings.EqualFold(zipEntryName(f.Name), want) {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		defer rc.Close()
		data, err := io.ReadAll(io.LimitReader(rc, maxZipTextBytes))
		if err != nil {
			return "", err
		}
		return string(data), nil
	}
	return "", fmt.Errorf("payload has no %s entry", name)
}

// zipEntryName normalizes a zip entry name for comparison: forward slashes
// and no leading "./" or "/".
func zipEntryName(name string) string {
	s := strings.ReplaceAll(name, `\`, "/")
	s = strings.TrimPrefix(s, "./")
	return strings.TrimPrefix(s, "/")
}

// licenseFromPayload reads the LICENSE entry shown on the license page. A
// payload error is passed through; a missing entry is an error too. The text
// is cleaned of a UTF-8 byte-order mark and CRLF line endings.
func licenseFromPayload(payload []byte, payloadErr error) (string, error) {
	if payloadErr != nil {
		return "", payloadErr
	}
	text, err := stringsFromZip(payload, "LICENSE")
	if err != nil {
		return "", err
	}
	text = strings.TrimPrefix(text, "\ufeff")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.TrimSpace(text), nil
}

// progressThrottle decides which engine progress reports deserve a redraw or
// log line: every stage change and every full percent (plus the step onto
// 100%), so the status line stays smooth without rebuilding for every 128 KiB
// chunk of the copy.
type progressThrottle struct {
	last setup.ProgressEvent
	set  bool
}

func (p *progressThrottle) allow(ev setup.ProgressEvent) bool {
	if p.set && ev.Stage == p.last.Stage && ev.Fraction-p.last.Fraction < 0.01 {
		// Only reaching 100% is worth a report without a full percent.
		if !(ev.Fraction >= 1 && p.last.Fraction < 1) {
			return false
		}
	}
	p.last = ev
	p.set = true
	return true
}

// ---------- wizard actions ----------

// windowTitle is the localized window title with the stamped version.
func (w *wizard) windowTitle() string {
	return fmt.Sprintf(w.msg["windowTitle"], w.version)
}

// step returns the 1-based wizard step for the current page and whether the
// page belongs to the walk-through at all (installing, done and error do not).
func (w *wizard) step() (int, bool) {
	switch w.page {
	case pageWelcome:
		return 1, true
	case pageLicense:
		return 2, true
	case pageDirectory:
		return 3, true
	case pageTasks:
		return 4, true
	case pageReady:
		return 5, true
	}
	return 0, false
}

// fail switches to the error page with a localized message and marks the
// process exit code non-zero.
func (w *wizard) fail(err error) {
	w.installErrText = localizeError(err, w.lang)
	w.exitCode = 1
	w.page = pageError
}

// next advances the wizard from the current page, validating the choices the
// page owns.
func (w *wizard) next() {
	switch w.page {
	case pageWelcome:
		w.page = pageLicense
	case pageLicense:
		if !w.licenseAccepted {
			return
		}
		w.page = pageDirectory
	case pageDirectory:
		w.directoryNext()
	case pageTasks:
		w.page = pageReady
	case pageReady:
		w.beginInstall()
	}
}

// back returns to the previous page.
func (w *wizard) back() {
	switch w.page {
	case pageLicense:
		w.page = pageWelcome
	case pageDirectory:
		w.page = pageLicense
	case pageTasks:
		w.page = pageDirectory
	case pageReady:
		w.page = pageTasks
	}
}

// cancel leaves the wizard without installing anything (Cancel on pages 1-5,
// or closing the window before installation starts). It sets exit code 2,
// the code Inno Setup returns when the user cancels before installing.
func (w *wizard) cancel() {
	w.log.Printf("Setup cancelled by the user.")
	w.exitCode = 2
	w.quit()
}

// directoryNext validates the install folder and moves on to the tasks page;
// an invalid folder keeps the user on the directory page with an inline error.
func (w *wizard) directoryNext() {
	dir := strings.TrimSpace(w.dir)
	if err := setup.ValidInstallDir(dir); err != nil {
		w.log.Printf("Invalid install folder %q: %v", w.dir, err)
		w.dirErr = w.msg["dirInvalid"]
		return
	}
	w.dir = setup.CleanInstallDir(dir)
	w.dirErr = ""
	w.page = pageTasks
}

// browse opens the native folder picker and stores the chosen folder.
func (w *wizard) browse() {
	dir, err := pickFolder(w.win, w.msg["browseTitle"], w.dir)
	if err != nil {
		w.log.Printf("Folder picker failed: %v", err)
		return
	}
	if strings.TrimSpace(dir) == "" {
		return
	}
	w.dir = setup.NormalizeDir(dir)
	w.dirErr = ""
}

// installOptions is the option set handed to the engine: the command line with
// the folder and tasks the wizard collected. A /SILENT run passes the command
// line as given.
func (w *wizard) installOptions() setup.Options {
	if w.silent {
		return w.opts
	}
	opts := w.opts
	opts.Dir = w.dir
	if w.shortcut {
		opts.Tasks = []string{"desktopicon"}
	} else {
		// An explicit exclusion: it stops Install from carrying the previous
		// installation's desktopicon task forward when the box was unchecked.
		opts.Tasks = []string{"!desktopicon"}
	}
	return opts
}

// beginInstall starts the installation from the ready page. Without an
// embedded payload it goes straight to the error page showing that problem.
func (w *wizard) beginInstall() {
	if w.payloadErr != nil {
		w.log.Printf("error: %v", w.payloadErr)
		w.fail(w.payloadErr)
		return
	}
	w.progress = setup.ProgressEvent{Stage: "prepare", Fraction: 0}
	w.page = pageInstalling
	w.startInstall()
}

// startInstall runs setup.Install on its own goroutine and feeds progress and
// the final result back to the window. win.Update serializes those writes onto
// the UI thread; the goroutine itself only reads immutable copies.
func (w *wizard) startInstall() {
	win := w.win
	opts := w.installOptions()
	version, lang, payload, log := w.version, w.lang, w.payload, w.log
	var throttle progressThrottle
	report := func(ev setup.ProgressEvent) {
		if !throttle.allow(ev) {
			return
		}
		win.Update(func() {
			if w.page == pageInstalling {
				w.progress = ev
			}
		})
	}
	go func() {
		err := setup.Install(opts, version, lang, payload, log, report)
		win.Update(func() {
			if err != nil {
				log.Printf("error: %v", err)
				w.fail(err)
				return
			}
			w.progress = setup.ProgressEvent{Stage: "done", Fraction: 1}
			// A /SILENT success closes itself; pageDone lets the quit pass the
			// OnClose guard that holds the window open while installing.
			w.page = pageDone
			if w.silent {
				w.relaunchAfterSilentInstall()
				w.quit()
			}
		})
	}()
}

// relaunchAfterSilentInstall starts the installed app when a /SILENT install
// was given /RELAUNCH (/VERYSILENT handles /RELAUNCH in installVerySilent).
func (w *wizard) relaunchAfterSilentInstall() {
	if w.silent && w.opts.Relaunch {
		relaunchInstalled(w.opts, w.log)
	}
}

// complete is Finish on the done page and closing the window there: start the
// installed app when the launch box is checked, then quit. It runs once.
func (w *wizard) complete() {
	if w.completed || w.page != pageDone {
		return
	}
	w.completed = true
	if w.launch {
		exe := setup.AppendPath(w.dir, setup.AppExe)
		if err := launchApp(exe, w.dir); err != nil {
			w.log.Printf("Could not launch %s: %v", exe, err)
		} else {
			w.log.Printf("Launched %s", exe)
		}
	}
	w.quit()
}

// launchApp starts the installed MirrPane executable with its own folder as
// the working directory, detached from Setup. Tests replace it so they never
// start a process.
var launchApp = func(exe, dir string) error {
	cmd := exec.Command(exe)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// pickFolder opens the system folder picker. Tests replace it so they never
// open a native dialog.
var pickFolder = func(parent *mygo.Window, title, start string) (string, error) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:      parent,
		Title:       title,
		DefaultPath: start,
		Directory:   true,
	})
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

// ---------- theme and shared building blocks ----------

// brandMark is MirrPane's app mark redrawn as vector: the amber AirPlay screen
// with the cream phone overlapping it, the same mark the app's masthead and
// window icon carry.
var brandMark = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24">
<rect x="7.1" y="4.7" width="14.2" height="10.4" rx="2.4" fill="none" stroke="#F2A007" stroke-width="2.4"/>
<rect x="2.6" y="8.9" width="7.3" height="10.5" rx="2.1" fill="#221F1A" stroke="#FFF6EC" stroke-width="2.4"/>
</svg>`))

// setupTheme starts from MyGo's appearance-following theme and moves it to
// MirrPane's neutral graphite palette with a single amber accent, so the
// installer matches the app it installs while keeping the default widget look.
func setupTheme(c *ui.Context) *ui.Theme {
	t := *c.Theme()
	if t.Dark {
		t.Background = ui.Hex("#0F1013")
		t.Surface = ui.Hex("#18191D")
		t.SurfaceHover = ui.Hex("#23252B")
		t.SurfacePressed = ui.Hex("#2D3037")
		t.Border = ui.RGBA(255, 255, 255, 0.14)
		t.Text = ui.Hex("#F3F4F6")
		t.TextMuted = ui.Hex("#9CA3AF")
		t.Danger = ui.Hex("#F87171")
		t.Success = ui.Hex("#4CC38A")
		t.Focus = ui.Hex("#FBBF24")
		t.Inverse = ui.Hex("#F3F4F6")
		t.InverseText = ui.Hex("#111318")
		t.Scrollbar = ui.RGBA(255, 255, 255, 0.28)
	} else {
		t.Background = ui.Hex("#F3F4F6")
		t.Surface = ui.Hex("#FFFFFF")
		t.SurfaceHover = ui.Hex("#F1F2F5")
		t.SurfacePressed = ui.Hex("#E5E7EB")
		t.Border = ui.RGBA(17, 24, 39, 0.16)
		t.Text = ui.Hex("#111827")
		t.TextMuted = ui.Hex("#4B5563")
		t.Danger = ui.Hex("#B3261E")
		t.Success = ui.Hex("#1B6E36")
		t.Focus = ui.Hex("#B45309")
		t.Inverse = ui.Hex("#111827")
		t.InverseText = ui.Hex("#FFFFFF")
		t.Scrollbar = ui.RGBA(17, 24, 39, 0.28)
	}
	t.Accent = ui.Hex("#F2A007")
	t.AccentHover = ui.Hex("#FFAE1F")
	t.AccentPressed = ui.Hex("#D98E00")
	t.AccentText = ui.Hex("#1A1206")
	t.InactiveAccent = ui.Hex("#F2A007")
	t.Selection = ui.Hex("#F2A007").Alpha(0.30)
	t.Radius = 8
	return &t
}

// brandTile is the app mark in a rounded ink tile, matching the window icon
// and the app's own masthead.
func brandTile(c *ui.Context, size float32) {
	tile := ui.Hex("#111827")
	if c.Theme().Dark {
		tile = ui.Hex("#F3F4F6")
	}
	ui.Box(c).Width(size).Height(size).Radius(size * 0.24).Background(tile).Center().Shrink(0).Children(func() {
		ui.Image(c, brandMark).Width(size * 0.74).Height(size * 0.74)
	})
}

// heading is the title at the top of a page card.
func heading(c *ui.Context, t *ui.Theme, text string) {
	ui.Text(c, text).FontSize(20).Bold().TextColor(t.Text).Balance().Role(ui.RoleHeading)
}

// infoWell is the recessed panel that lists the choices to confirm.
func infoWell(c *ui.Context, t *ui.Theme, fn func()) {
	ui.Column(c).FillWidth().Padding(12, 14).Gap(8).Radius(8).
		Background(t.Background).Border(1, t.Border).Children(fn)
}

// keyValue is one "label  value" row inside an infoWell. Long values such as
// the install folder wrap; short ones stay on one line.
func keyValue(c *ui.Context, t *ui.Theme, label, value string, wrap bool) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(14).Children(func() {
		ui.Text(c, label).FontSize(12.5).TextColor(t.TextMuted).Width(104).Shrink(0)
		txt := ui.Text(c, value).FontSize(13).TextColor(t.Text).Grow(1)
		if !wrap {
			txt.SingleLine()
		}
	})
}

// footerButton is a secondary action in the wizard's bottom row.
func footerButton(c *ui.Context, key any, label string) ui.Element {
	return ui.Button(c.Key(key), label).MinWidth(88).MinHeight(34)
}

// footerPrimary is the single primary action in the wizard's bottom row.
func footerPrimary(c *ui.Context, key any, label string) ui.Element {
	return ui.PrimaryButton(c.Key(key), label).MinWidth(96).MinHeight(34)
}

// keyPressed reports a press of key with mods as a shortcut, ignoring the
// auto-repeat frames of a held key.
func keyPressed(c *ui.Context, mods ui.Modifiers, key ui.Key) bool {
	return c.Shortcut(mods, key) && !c.ShortcutRepeated()
}

// ---------- view ----------

// view is the window content for both the wizard and the /SILENT progress
// window. It is a pure function of the wizard state; ui.Element values are
// never kept between frames.
func (w *wizard) view(c *ui.Context) {
	t := setupTheme(c)
	c.SetTheme(t)
	if w.silent {
		w.silentView(c, t)
		return
	}
	// Snapshot the page so the card and footer built in one frame agree even
	// if a control on this page changes the state while it is being built.
	page := w.page
	ui.Column(c).Fill().Background(t.Background).Padding(22, 28, 20, 28).Gap(16).Children(func() {
		w.header(c, t)
		w.card(c, t, page)
		w.footer(c, t, page)
	})
}

// header is the brand line at the top of the wizard: the app mark, name and
// "Setup", with the step indicator on the walk-through pages.
func (w *wizard) header(c *ui.Context, t *ui.Theme) {
	ui.Row(c).FillWidth().Gap(11).AlignItems(ui.Center).Children(func() {
		brandTile(c, 34)
		ui.Column(c).Gap(1).Children(func() {
			ui.Text(c, setup.AppName).FontSize(14.5).Bold().TextColor(t.Text).SingleLine()
			ui.Text(c, w.msg["appSubtitle"]).FontSize(12).TextColor(t.TextMuted).SingleLine()
		})
		ui.Spacer(c)
		if step, ok := w.step(); ok {
			ui.Text(c, fmt.Sprintf(w.msg["step"], step, wizardStepCount)).FontSize(12.5).TextColor(t.TextMuted).SingleLine()
		}
	})
}

// card holds the current page inside the one surface sheet of the window.
func (w *wizard) card(c *ui.Context, t *ui.Theme, page wizardPage) {
	ui.Column(c).Grow(1).FillWidth().Padding(24, 26).Gap(12).Radius(12).
		Background(t.Surface).Border(1, t.Border).Children(func() {
		switch page {
		case pageWelcome:
			w.welcomePage(c, t)
		case pageLicense:
			w.licensePage(c, t)
		case pageDirectory:
			w.directoryPage(c, t)
		case pageTasks:
			w.tasksPage(c, t)
		case pageReady:
			w.readyPage(c, t)
		case pageInstalling:
			w.installingPage(c, t)
		case pageDone:
			w.donePage(c, t)
		case pageError:
			w.errorPage(c, t)
		}
	})
}

// footer builds the bottom action row: Back on the left; Cancel and the single
// primary action on the right. Installing has no buttons at all; done shows
// only Finish and error only Close.
func (w *wizard) footer(c *ui.Context, t *ui.Theme, page wizardPage) {
	switch page {
	case pageInstalling:
		return
	case pageDone:
		ui.Row(c).FillWidth().Gap(10).Children(func() {
			ui.Spacer(c)
			if footerPrimary(c, "done-finish", w.msg["finish"]).Clicked() || keyPressed(c, 0, ui.KeyEnter) {
				w.complete()
			}
		})
	case pageError:
		ui.Row(c).FillWidth().Gap(10).Children(func() {
			ui.Spacer(c)
			if footerPrimary(c, "error-close", w.msg["close"]).Clicked() || keyPressed(c, 0, ui.KeyEnter) {
				w.quit()
			}
		})
	default:
		ui.Row(c).FillWidth().Gap(10).Children(func() {
			if page != pageWelcome {
				if footerButton(c, fmt.Sprintf("back-%d", page), w.msg["back"]).Clicked() {
					w.back()
				}
			}
			ui.Spacer(c)
			if footerButton(c, fmt.Sprintf("cancel-%d", page), w.msg["cancel"]).Clicked() {
				w.cancel()
			}
			label := w.msg["next"]
			if page == pageReady {
				label = w.msg["install"]
			}
			btn := footerPrimary(c, fmt.Sprintf("next-%d", page), label)
			if page == pageLicense {
				btn.Disabled(!w.licenseAccepted)
			}
			if btn.Clicked() || keyPressed(c, 0, ui.KeyEnter) {
				w.next()
			}
		})
	}
}

// --- page 1: welcome ---

func (w *wizard) welcomePage(c *ui.Context, t *ui.Theme) {
	heading(c, t, fmt.Sprintf(w.msg["welcomeTitle"], setup.AppName, w.version))
	ui.Text(c, w.msg["welcomeIntro"]).FontSize(13.5).TextColor(t.TextMuted).LineHeight(1.55)
	ui.Text(c, w.msg["welcomeBody"]).FontSize(13.5).TextColor(t.TextMuted).LineHeight(1.55)
	if w.languageChoice {
		ui.Spacer(c)
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, w.msg["languageLabel"]).FontSize(12.5).TextColor(t.TextMuted)
			for _, opt := range []struct{ code, label string }{
				{"chinesetraditional", "繁體中文"},
				{"english", "English"},
			} {
				btn := ui.Button(c.Key("welcome-lang-"+opt.code), opt.label).MinHeight(30)
				btn.Disabled(w.lang == opt.code)
				if btn.Clicked() {
					w.setLanguage(opt.code)
				}
			}
		})
	}
}

// --- page 2: license ---

func (w *wizard) licensePage(c *ui.Context, t *ui.Theme) {
	heading(c, t, w.msg["licenseHeading"])
	ui.Text(c, w.msg["licenseIntro"]).FontSize(13).TextColor(t.TextMuted).LineHeight(1.5)
	ui.Scroll(c.Key("license-scroll")).Grow(1).FillWidth().Padding(12, 14).Radius(8).
		Background(t.Background).Border(1, t.Border).Children(func() {
		if w.licenseErr != nil || strings.TrimSpace(w.license) == "" {
			ui.Text(c, w.msg["licenseMissing"]).FontSize(13).TextColor(t.TextMuted).LineHeight(1.5)
			return
		}
		ui.Text(c, w.license).FontSize(12.5).TextColor(t.Text).LineHeight(1.5)
	})
	ui.Checkbox(c.Key("license-accept"), &w.licenseAccepted, w.msg["accept"]).MinHeight(28)
}

// --- page 3: directory ---

func (w *wizard) directoryPage(c *ui.Context, t *ui.Theme) {
	heading(c, t, w.msg["dirHeading"])
	ui.Text(c, w.msg["dirIntro"]).FontSize(13).TextColor(t.TextMuted).LineHeight(1.5)
	ui.Column(c).Gap(6).Children(func() {
		ui.Text(c, w.msg["dirLabel"]).FontSize(12.5).FontWeight(600).TextColor(t.Text)
		ui.Row(c).Gap(8).Children(func() {
			input := ui.TextInput(c.Key("dir-input"), &w.dir).Label(w.msg["dirLabel"]).Grow(1)
			if input.Changed() {
				w.dirErr = ""
			}
			if input.Submitted() {
				w.directoryNext()
			}
			if ui.Button(c.Key("dir-browse"), w.msg["browse"]).MinWidth(84).MinHeight(34).Clicked() {
				w.browse()
			}
		})
	})
	if w.dirErr != "" {
		ui.Text(c.Key("dir-error"), w.dirErr).FontSize(12.5).TextColor(t.Danger).LineHeight(1.45).Role(ui.RoleAlert)
	}
}

// --- page 4: tasks ---

func (w *wizard) tasksPage(c *ui.Context, t *ui.Theme) {
	heading(c, t, w.msg["tasksHeading"])
	ui.Text(c, w.msg["tasksIntro"]).FontSize(13).TextColor(t.TextMuted).LineHeight(1.5)
	ui.Column(c).Gap(2).Children(func() {
		ui.Checkbox(c.Key("tasks-desktop"), &w.shortcut, w.msg["taskDesktop"]).MinHeight(28)
		ui.Text(c, w.msg["taskDesktopHint"]).FontSize(12.5).TextColor(t.TextMuted).PaddingLeft(24)
	})
	ui.Text(c, w.msg["taskStartMenuNote"]).FontSize(12.5).TextColor(t.TextMuted).LineHeight(1.5)
}

// --- page 5: ready ---

func (w *wizard) readyPage(c *ui.Context, t *ui.Theme) {
	heading(c, t, w.msg["readyHeading"])
	ui.Text(c, w.msg["readyIntro"]).FontSize(13).TextColor(t.TextMuted).LineHeight(1.5)
	infoWell(c, t, func() {
		keyValue(c, t, w.msg["readyFolderLabel"], w.dir, true)
		keyValue(c, t, w.msg["readyVersionLabel"], w.version, false)
		if w.shortcut {
			keyValue(c, t, w.msg["readyTasksLabel"], w.msg["taskDesktop"], false)
		}
	})
}

// --- page 6: installing ---

// progressFraction is the latest progress clamped to 0..1.
func (w *wizard) progressFraction() float64 {
	frac := w.progress.Fraction
	if frac < 0 || math.IsNaN(frac) {
		return 0
	}
	if frac > 1 {
		return 1
	}
	return frac
}

// percentText is the integer percentage shown under the progress bar.
func (w *wizard) percentText() string {
	return fmt.Sprintf("%d%%", int(math.Round(w.progressFraction()*100)))
}

// progressStatus localizes one engine progress event for the status line,
// appending the current relative file name while files are being copied.
func (w *wizard) progressStatus(ev setup.ProgressEvent) string {
	switch ev.Stage {
	case "prepare":
		return w.msg["stagePrepare"]
	case "close":
		return w.msg["stageClose"]
	case "files":
		name := strings.TrimSpace(ev.Name)
		if name == "" {
			return w.msg["stageFilesEmpty"]
		}
		return fmt.Sprintf(w.msg["stageFiles"], strings.ReplaceAll(name, "/", `\`))
	case "post":
		return w.msg["stagePost"]
	case "registry":
		return w.msg["stageRegistry"]
	case "done":
		return w.msg["stageDone"]
	}
	return w.msg["stagePrepare"]
}

func (w *wizard) installingPage(c *ui.Context, t *ui.Theme) {
	heading(c, t, w.msg["installingHeading"])
	ui.Text(c.Key("install-status"), w.progressStatus(w.progress)).FontSize(13).TextColor(t.Text).LineHeight(1.45).SingleLine()
	ui.Progress(c.Key("install-progress"), w.progressFraction()).Height(10).Label(w.msg["installingHeading"])
	ui.Row(c).FillWidth().Children(func() {
		ui.Spacer(c)
		ui.Text(c, w.percentText()).FontSize(12.5).TextColor(t.TextMuted).FontFeatures("tnum")
	})
	ui.Text(c, w.msg["installingHint"]).FontSize(12.5).TextColor(t.TextMuted).LineHeight(1.5)
}

// --- page 7: done ---

func (w *wizard) donePage(c *ui.Context, t *ui.Theme) {
	heading(c, t, w.msg["doneHeading"])
	ui.Text(c, fmt.Sprintf(w.msg["doneMessage"], setup.AppName)).FontSize(13.5).TextColor(t.TextMuted).LineHeight(1.5)
	infoWell(c, t, func() {
		keyValue(c, t, w.msg["readyFolderLabel"], w.dir, true)
	})
	ui.Spacer(c)
	ui.Checkbox(c.Key("done-launch"), &w.launch, fmt.Sprintf(w.msg["launch"], setup.AppName)).MinHeight(28)
}

// --- page 8: error ---

// errorText is the localized failure message; the generic line only shows if
// something failed without one.
func (w *wizard) errorText() string {
	if w.installErrText != "" {
		return w.installErrText
	}
	return w.msg["errorGeneric"]
}

func (w *wizard) errorPage(c *ui.Context, t *ui.Theme) {
	ui.Text(c, w.msg["errorHeading"]).FontSize(20).Bold().TextColor(t.Danger).Balance().Role(ui.RoleHeading)
	ui.Text(c, w.msg["errorIntro"]).FontSize(13).TextColor(t.TextMuted).LineHeight(1.5)
	infoWell(c, t, func() {
		ui.Text(c.Key("error-text"), w.errorText()).FontSize(13).TextColor(t.Text).LineHeight(1.5).Role(ui.RoleAlert)
	})
	ui.Text(c, w.msg["errorHint"]).FontSize(12.5).TextColor(t.TextMuted).LineHeight(1.5)
}

// ---------- /SILENT progress-only window ----------

// silentView is the whole content of a /SILENT run: progress while installing,
// or the failure with a Close button. It never shows wizard pages or
// navigation buttons.
func (w *wizard) silentView(c *ui.Context, t *ui.Theme) {
	ui.Column(c).Fill().Background(t.Background).Padding(22, 28, 20, 28).Gap(12).Children(func() {
		if w.page == pageError {
			ui.Text(c, w.msg["errorHeading"]).FontSize(18).Bold().TextColor(t.Danger).Role(ui.RoleHeading)
			ui.Text(c.Key("silent-error"), w.errorText()).FontSize(13).TextColor(t.Text).LineHeight(1.45).Role(ui.RoleAlert)
			ui.Spacer(c)
			ui.Row(c).FillWidth().Children(func() {
				ui.Spacer(c)
				if footerPrimary(c, "silent-close", w.msg["close"]).Clicked() || keyPressed(c, 0, ui.KeyEnter) {
					w.quit()
				}
			})
			return
		}
		ui.Text(c, w.msg["installingHeading"]).FontSize(18).Bold().TextColor(t.Text).Role(ui.RoleHeading)
		ui.Text(c.Key("silent-status"), w.progressStatus(w.progress)).FontSize(13).TextColor(t.TextMuted).LineHeight(1.45).SingleLine()
		ui.Progress(c.Key("silent-progress"), w.progressFraction()).Height(10).Label(w.msg["installingHeading"])
		ui.Row(c).FillWidth().Children(func() {
			ui.Spacer(c)
			ui.Text(c, w.percentText()).FontSize(12.5).TextColor(t.TextMuted).FontFeatures("tnum")
		})
	})
}

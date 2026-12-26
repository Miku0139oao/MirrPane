//go:build windows

package main

import (
	"errors"
	"fmt"
	"math"

	"github.com/egoist/mygo/ui"

	"github.com/Miku0139oao/MirrPane/backend/internal/setup"
)

// pageKind is the wizard page the window shows.
type pageKind int

const (
	pagePrompt pageKind = iota
	pageProgress
	pageDone
	pageError
)

// promptChoice is the user's answer on the prompt page.
type promptChoice int

const (
	choiceKeep promptChoice = iota
	choiceDelete
	choiceCancel
)

// promptDecision is what a prompt page choice does.
type promptDecision struct {
	start      bool // run the uninstall
	deleteData bool // remove config, logs and screenshots with it
	quit       bool // close the uninstaller without uninstalling
}

// decidePrompt maps a prompt page choice to its decision: keep keeps the user
// data, delete removes it, and cancel quits without uninstalling.
func decidePrompt(choice promptChoice) promptDecision {
	switch choice {
	case choiceKeep:
		return promptDecision{start: true}
	case choiceDelete:
		return promptDecision{start: true, deleteData: true}
	default:
		return promptDecision{quit: true}
	}
}

// uninstaller runs the engine on the worker goroutine. report may be called
// from any goroutine.
type uninstaller func(appDir string, deleteData bool, report setup.UninstallProgressFunc) error

// wizard is the uninstaller window's state. Everything here is read and
// written on the UI thread: the view builds from it, button handlers and
// update callbacks change it, and the engine goroutine touches it only
// through update.
type wizard struct {
	lang        string
	appDir      string
	hasUserData bool

	page       pageKind
	deleteData bool
	stage      string
	fraction   float64
	errText    string
	folderLeft bool // the install folder still exists after the uninstall

	running bool // the engine goroutine is in flight; closing the window is blocked
	failed  bool // the uninstall ended on the error page
	// silent is a /SILENT run: the window shows only progress and the result
	// and closes itself when the uninstall succeeds.
	silent bool
	// canceled is set when the user chose Cancel on the prompt page; the
	// process then exits with Inno Setup's cancel code 2.
	canceled bool

	// Hooks, connected to the window by main and replaced by tests.
	update      func(func()) // run fn on the UI thread and redraw
	quit        func()       // close the uninstaller
	dirExists   func() bool  // whether the install folder still exists
	uninstaller uninstaller
}

// newWizard prepares the window state for appDir. The prompt page is first;
// with no user data to ask about, startIfReady begins the uninstall at once
// and the window opens directly on the progress page.
func newWizard(lang, appDir string, hasUserData bool) *wizard {
	return &wizard{
		lang:        lang,
		appDir:      appDir,
		hasUserData: hasUserData,
		page:        pagePrompt,
		stage:       "prepare",
		update:      func(fn func()) { fn() },
		quit:        func() {},
	}
}

// startIfReady starts the uninstall without asking when there is no user data
// to keep or delete. It reports whether it started one.
func (w *wizard) startIfReady() bool {
	if w.hasUserData {
		return false
	}
	w.begin(false)
	return true
}

// choose applies a button from the prompt page. Choices on any other page are
// ignored: once the engine runs, the decision is made.
func (w *wizard) choose(choice promptChoice) {
	if w.page != pagePrompt || w.running {
		return
	}
	d := decidePrompt(choice)
	switch {
	case d.quit:
		w.canceled = true
		w.quit()
	case d.start:
		w.begin(d.deleteData)
	}
}

// begin switches to the progress page and runs the engine on its own
// goroutine. UI thread only.
func (w *wizard) begin(deleteData bool) {
	if w.running || w.page == pageDone || w.page == pageError {
		return
	}
	w.running = true
	w.deleteData = deleteData
	w.page = pageProgress
	w.stage = "prepare"
	w.fraction = 0
	w.errText = ""
	go w.runEngine(deleteData)
}

// runEngine runs the engine and brings its progress and result back to the UI
// thread.
func (w *wizard) runEngine(deleteData bool) {
	err := w.uninstaller(w.appDir, deleteData, func(p setup.UninstallProgress) {
		stage, fraction := p.Stage, clampFraction(p.Fraction)
		w.update(func() {
			if !w.running {
				return
			}
			w.stage = stage
			w.fraction = fraction
		})
	})
	errText := ""
	if err != nil {
		errText = localizeError(w.lang, err)
	}
	folderLeft := w.dirExists != nil && w.dirExists()
	w.update(func() {
		w.running = false
		if err != nil {
			w.failed = true
			w.errText = errText
			w.page = pageError
			return
		}
		w.stage = "done"
		w.fraction = 1
		w.folderLeft = folderLeft
		w.page = pageDone
		if w.silent {
			w.quit()
		}
	})
}

// stop closes the uninstaller window.
func (w *wizard) stop() {
	w.quit()
}

// view builds the window content for the current page. It runs on the UI
// thread for every frame.
func (w *wizard) view(c *ui.Context) {
	t := uninstallerTheme(c)
	c.SetTheme(t)
	s := stringsFor(w.lang)
	ui.Column(c).Fill().Background(groundColor(t)).Padding(20).Children(func() {
		ui.Column(c).Grow(1).FillWidth().Background(cardColor(t)).Border(1, t.Border).
			Radius(12).Padding(24).Gap(12).Children(func() {
			switch w.page {
			case pagePrompt:
				w.buildPrompt(c, t, s)
			case pageProgress:
				w.buildProgress(c, t, s)
			case pageDone:
				w.buildDone(c, t, s)
			default:
				w.buildError(c, t, s)
			}
		})
	})
}

// buildPrompt asks whether to keep the settings, logs and screenshots before
// the uninstall removes the program.
func (w *wizard) buildPrompt(c *ui.Context, t *ui.Theme, s *uiStrings) {
	heading(c, t, s.PromptHeading)
	scrollArea(c, func() {
		bodyText(c, t, fmt.Sprintf(s.PromptBody, w.appDir))
	})
	ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
		if ui.PrimaryButton(c.Key("prompt-keep"), s.KeepButton).AutoFocus().Clicked() {
			w.choose(choiceKeep)
		}
		if ui.Button(c.Key("prompt-delete"), s.DeleteButton).Clicked() {
			w.choose(choiceDelete)
		}
		ui.Spacer(c)
		if ui.Button(c.Key("prompt-cancel"), s.CancelButton).Clicked() {
			w.choose(choiceCancel)
		}
	})
}

// buildProgress shows the engine's current stage and how far it has come.
func (w *wizard) buildProgress(c *ui.Context, t *ui.Theme, s *uiStrings) {
	heading(c, t, s.ProgressHeading)
	bodyText(c, t, stageText(s, w.stage, w.deleteData))
	ui.Spacer(c)
	ui.Progress(c, w.fraction).Height(8).Label(s.ProgressHeading)
	ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Center).Children(func() {
		ui.Text(c, w.appDir).FontSize(12.5).TextColor(t.TextMuted).
			SingleLine().TruncateMiddle().Grow(1).Tooltip(w.appDir)
		ui.Textf(c, "%d%%", int(math.Round(w.fraction*100))).FontSize(13.5).
			TextColor(t.TextMuted).FontFeatures("tnum").Shrink(0)
	})
	ui.Spacer(c)
}

// buildDone reports a finished uninstall and offers the only action left:
// close the window.
func (w *wizard) buildDone(c *ui.Context, t *ui.Theme, s *uiStrings) {
	heading(c, t, s.DoneHeading)
	scrollArea(c, func() {
		bodyText(c, t, doneMessage(s, w.deleteData, w.folderLeft, w.appDir))
	})
	ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
		if ui.PrimaryButton(c.Key("done-close"), s.CloseButton).AutoFocus().Clicked() {
			w.stop()
		}
	})
}

// buildError shows a failed uninstall and the localized reason.
func (w *wizard) buildError(c *ui.Context, t *ui.Theme, s *uiStrings) {
	heading(c, t, s.ErrorHeading)
	scrollArea(c, func() {
		ui.Column(c).FillWidth().Padding(12, 14).Radius(8).Gap(6).
			Background(t.Danger.Alpha(0.08)).Border(1, t.Danger.Alpha(0.30)).Children(func() {
			ui.Text(c, w.errText).FontSize(13.5).TextColor(t.Text).LineHeight(1.5).FillWidth()
		})
	})
	ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
		if ui.PrimaryButton(c.Key("error-close"), s.CloseButton).AutoFocus().Clicked() {
			w.stop()
		}
	})
}

// heading is a page's title, announced as a top-level heading.
func heading(c *ui.Context, t *ui.Theme, text string) {
	ui.Text(c, text).FontSize(21).Bold().TextColor(t.Text).Level(1).FillWidth()
}

// bodyText is a page's body copy.
func bodyText(c *ui.Context, t *ui.Theme, text string) {
	ui.Text(c, text).FontSize(14.5).TextColor(t.TextMuted).LineHeight(1.5).FillWidth()
}

// scrollArea holds a page's body between the heading and the buttons: it
// grows to fill the card and scrolls when the window is at its minimum size
// and the message does not fit.
func scrollArea(c *ui.Context, build func()) {
	ui.Scroll(c).Grow(1).FillWidth().Children(func() {
		ui.Column(c).FillWidth().Children(build)
	})
}

// uninstallerTheme starts from MyGo's appearance-following theme and moves it
// to the same neutral graphite palette with the amber accent as the installer
// wizard (cmd/mirrpane-setup), so Setup and the uninstaller share one look.
func uninstallerTheme(c *ui.Context) *ui.Theme {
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

// groundColor is the page background around the card, the same colour as
// the window's light-dark(#F3F4F6, #0F1013) BackgroundColor.
func groundColor(t *ui.Theme) ui.Color {
	if t.Dark {
		return ui.Hex("#0F1013")
	}
	return ui.Hex("#F3F4F6")
}

// cardColor is the wizard card that sits on the ground.
func cardColor(t *ui.Theme) ui.Color {
	if t.Dark {
		return ui.Hex("#18191D")
	}
	return ui.Hex("#FFFFFF")
}

// clampFraction keeps a progress value inside 0..1.
func clampFraction(f float64) float64 {
	switch {
	case math.IsNaN(f), f < 0:
		return 0
	case f > 1:
		return 1
	default:
		return f
	}
}

// stageText names the engine's current uninstall stage in the window's
// language. The userdata stage says whether the user data is being removed or
// kept, matching the choice made on the prompt page.
func stageText(s *uiStrings, stage string, deleteData bool) string {
	switch stage {
	case "prepare":
		return s.StagePrepare
	case "close":
		return s.StageClose
	case "vcam":
		return s.StageVcam
	case "files":
		return s.StageFiles
	case "userdata":
		if deleteData {
			return s.StageUserDataDelete
		}
		return s.StageUserDataKeep
	case "registry":
		return s.StageRegistry
	case "prune":
		return s.StagePrune
	case "done":
		return s.StageDone
	default:
		return s.StageDefault
	}
}

// doneMessage is the done page's message for the user's data choice and
// whether the install folder survived the uninstall.
func doneMessage(s *uiStrings, deleteData, folderLeft bool, appDir string) string {
	msg := s.DoneMessageKeep
	if deleteData {
		msg = s.DoneMessageDeleted
	}
	if folderLeft && appDir != "" {
		msg += "\n\n" + fmt.Sprintf(s.DoneRemaining, appDir)
	}
	return msg
}

// localizeError turns an engine error into the window's language. Known
// setup.UserError keys get a sentence from the string table; anything else
// keeps the engine's own message.
func localizeError(lang string, err error) string {
	if err == nil {
		return ""
	}
	s := stringsFor(lang)
	var user *setup.UserError
	if !errors.As(err, &user) || user == nil {
		return err.Error()
	}
	switch user.Key {
	case setup.ErrKeyInstallDir:
		if user.Arg != "" {
			return fmt.Sprintf(s.ErrorInstallDir, user.Arg)
		}
	case setup.ErrKeyVcamRename:
		if user.Arg != "" {
			return fmt.Sprintf(s.ErrorVcamRename, user.Arg)
		}
	case setup.ErrKeyCloseFailed:
		return s.ErrorCloseFailed
	case setup.ErrKeyDeleteFailed:
		if user.Arg != "" {
			return fmt.Sprintf(s.ErrorDeleteFailed, user.Arg)
		}
	}
	return err.Error()
}

// uninstallLanguage picks the uninstaller's UI language: an explicitly given
// /LANG= wins (Inno Setup's uninstaller lets /LANG= override the language
// chosen at install time), then the language the installer recorded in the
// manifest, then the system display language.
func uninstallLanguage(flag, appDir string) string {
	if l := setup.NormalizeLanguage(flag); l != "" {
		return l
	}
	if m, err := setup.LoadManifest(setup.ManifestPath(appDir)); err == nil && m != nil {
		if l := setup.NormalizeLanguage(m.Language); l != "" {
			return l
		}
	}
	return setup.SystemLanguage()
}

// stringsFor returns the table for lang. Anything that is not English gets
// Traditional Chinese, the installer's default language.
func stringsFor(lang string) *uiStrings {
	if setup.NormalizeLanguage(lang) == "english" {
		return &englishStrings
	}
	return &traditionalChineseStrings
}

// uiStrings is every piece of text the uninstaller window shows, in one
// language. The wizard picks the table once, from /LANG=, the manifest or the
// system display language, and keeps it for the whole run.
type uiStrings struct {
	WindowTitle string

	// Prompt page: keep or delete the user's settings before uninstalling.
	PromptHeading string
	PromptBody    string // %s is the install folder
	KeepButton    string
	DeleteButton  string
	CancelButton  string

	// Progress page.
	ProgressHeading     string
	StagePrepare        string
	StageClose          string
	StageVcam           string
	StageFiles          string
	StageUserDataDelete string
	StageUserDataKeep   string
	StageRegistry       string
	StagePrune          string
	StageDone           string
	StageDefault        string

	// Done page.
	DoneHeading        string
	DoneMessageKeep    string
	DoneMessageDeleted string
	DoneRemaining      string // %s is the folder that is still there

	// Error page and the errors it localizes.
	ErrorHeading      string
	ErrorCloseFailed  string
	ErrorVcamRename   string // %s is the DLL path
	ErrorInstallDir   string // %s is the folder
	ErrorDeleteFailed string // %s is the path

	CloseButton string
}

var traditionalChineseStrings = uiStrings{
	WindowTitle: "鏡屏 MirrPane 解除安裝",

	PromptHeading: "保留您的設定？",
	PromptBody:    "要保留鏡屏的設定、日誌與截圖嗎？按「保留設定」保留（建議），按「刪除設定」刪除它們。錄影檔一律保留。\n\n設定、日誌與截圖位於：\n%s",
	KeepButton:    "保留設定（建議）",
	DeleteButton:  "刪除設定",
	CancelButton:  "取消",

	ProgressHeading:     "正在解除安裝...",
	StagePrepare:        "正在準備解除安裝…",
	StageClose:          "正在關閉鏡屏…",
	StageVcam:           "正在移除虛擬攝影機…",
	StageFiles:          "正在移除程式檔案…",
	StageUserDataDelete: "正在移除設定、日誌與截圖…",
	StageUserDataKeep:   "正在保留設定、日誌與截圖…",
	StageRegistry:       "正在移除捷徑與登錄項目…",
	StagePrune:          "正在清理安裝資料夾…",
	StageDone:           "正在完成解除安裝…",
	StageDefault:        "正在解除安裝…",

	DoneHeading:        "解除安裝完成",
	DoneMessageKeep:    "鏡屏已從這台電腦解除安裝。您的設定、日誌與截圖已保留。",
	DoneMessageDeleted: "鏡屏已從這台電腦解除安裝。設定、日誌與截圖已刪除，錄影檔已保留。",
	DoneRemaining:      "剩下的檔案位於：\n%s",

	ErrorHeading:      "解除安裝失敗",
	ErrorCloseFailed:  "無法關閉正在執行的鏡屏。請先關閉鏡屏，再重新執行解除安裝。",
	ErrorVcamRename:   "無法移除虛擬攝影機元件，因為 %s 正被其他程式使用。請關閉使用虛擬攝影機的程式後，再重新執行解除安裝。",
	ErrorInstallDir:   "解除安裝資料夾無效：%s",
	ErrorDeleteFailed: "無法刪除安裝檔案：%s",

	CloseButton: "關閉",
}

var englishStrings = uiStrings{
	WindowTitle: "MirrPane Uninstall",

	PromptHeading: "Keep your settings?",
	PromptBody:    "Keep MirrPane's settings, logs and screenshots? Choose “Keep settings” to keep them (recommended), or “Delete settings” to remove them. Recordings are always kept.\n\nSettings, logs and screenshots are in:\n%s",
	KeepButton:    "Keep settings (Recommended)",
	DeleteButton:  "Delete settings",
	CancelButton:  "Cancel",

	ProgressHeading:     "Uninstalling...",
	StagePrepare:        "Preparing to uninstall…",
	StageClose:          "Closing MirrPane…",
	StageVcam:           "Removing the virtual camera…",
	StageFiles:          "Removing program files…",
	StageUserDataDelete: "Removing settings, logs and screenshots…",
	StageUserDataKeep:   "Keeping settings, logs and screenshots…",
	StageRegistry:       "Removing shortcuts and registry entries…",
	StagePrune:          "Cleaning up the install folder…",
	StageDone:           "Finishing up…",
	StageDefault:        "Uninstalling…",

	DoneHeading:        "Uninstall Complete",
	DoneMessageKeep:    "MirrPane has been uninstalled from this computer. Your settings, logs and screenshots were kept.",
	DoneMessageDeleted: "MirrPane has been uninstalled from this computer. Settings, logs and screenshots were deleted; your recordings were kept.",
	DoneRemaining:      "Remaining files are in:\n%s",

	ErrorHeading:      "Uninstall Failed",
	ErrorCloseFailed:  "MirrPane could not be closed. Close it and run the uninstaller again.",
	ErrorVcamRename:   "The virtual camera component %s could not be removed because another program is using it. Close the program using the virtual camera and run the uninstaller again.",
	ErrorInstallDir:   "Invalid uninstall folder: %s",
	ErrorDeleteFailed: "Some installed files could not be deleted: %s",

	CloseButton: "Close",
}

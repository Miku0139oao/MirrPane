//go:build windows

// Command mirrpane-setup is the MirrPane installer for Windows. It unpacks the
// embedded payload with the setup engine in internal/setup and offers three
// modes, mirroring the Inno Setup switches the app's updater, docs and smoke
// tests already use:
//
//	/VERYSILENT  install headless and exit (no MyGo window or runtime)
//	/SILENT      install with a minimal progress-only window and no questions
//	(default)    interactive setup wizard
//
// The uninstaller is cmd/mirrpane-unsetup.
package main

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/Miku0139oao/MirrPane/backend/internal/setup"
)

// appVersion is stamped by installer/build-installer.ps1 with
// -ldflags "-X main.appVersion=<version>".
var appVersion = "dev"

// Window geometry, in outer-window DIPs. The wizard is roomy enough for the
// license text and stays usable at its minimum; the /SILENT window shows only
// a progress bar (or an error and its Close button).
const (
	wizardWidth     = 660
	wizardHeight    = 540
	wizardMinWidth  = 560
	wizardMinHeight = 460

	silentWidth     = 480
	silentHeight    = 280
	silentMinWidth  = 420
	silentMinHeight = 240
)

// wizardBackground matches the wizard's root background in both appearances
// so the window does not flash another colour before the first frame.
const wizardBackground = "light-dark(#F3F4F6, #0F1013)"

func main() {
	// All work happens in run so the deferred log.Close executes before
	// os.Exit hands back the exit code.
	os.Exit(run(os.Args[1:]))
}

// run parses the command line and dispatches to the headless, progress-only
// or wizard path. It returns the process exit code, matching Inno Setup's
// documented codes for these cases: 0 on success, 1 when the installation
// failed, 2 when the user cancelled the wizard before installing.
func run(args []string) int {
	opts := setup.ParseOptions(args)
	lang := setup.ResolveLanguage(opts.Lang)
	log := setup.OpenLogger(opts.LogPath)
	defer log.Close()

	payload, payloadErr := loadPayload()

	if opts.VerySilent {
		// Headless: never touch MyGo or create a window on this path.
		return installVerySilent(opts, appVersion, lang, payload, payloadErr, log)
	}
	if opts.Silent {
		return runSilent(opts, lang, payload, payloadErr, log)
	}
	return runInteractive(opts, lang, payload, payloadErr, log)
}

// installVerySilent performs a /VERYSILENT installation without the MyGo
// window. A failure is reported with a native error message box unless
// /SUPPRESSMSGBOXES was given (the in-app updater leaves it out so a failed
// update is not silent); with /RELAUNCH a successful install starts the
// installed app again, which the in-app updater uses because it quits itself
// before Setup replaces the files.
func installVerySilent(opts setup.Options, version, lang string, payload []byte, payloadErr error, log *setup.Logger) int {
	fail := func(err error) int {
		log.Printf("error: %v", err)
		if !opts.SuppressMsgBoxes {
			text := localizeError(err, lang)
			if opts.LogPath != "" {
				text += "\n\n" + fmt.Sprintf(messages(lang)["errorLogHint"], opts.LogPath)
			}
			showErrorBox(messages(lang)["errorHeading"], text)
		}
		return 1
	}
	if payloadErr != nil {
		return fail(payloadErr)
	}
	if err := setup.Install(opts, version, lang, payload, log, logProgress(log)); err != nil {
		return fail(err)
	}
	log.Printf("Installation finished successfully.")
	if opts.Relaunch {
		relaunchInstalled(opts, log)
	}
	return 0
}

// relaunchInstalled starts the installed app after a /RELAUNCH silent
// install. The in-app updater uses it because it quits itself before Setup
// replaces the files.
func relaunchInstalled(opts setup.Options, log *setup.Logger) {
	dir := setup.InstallDirFor(opts)
	exe := setup.AppendPath(dir, setup.AppExe)
	if err := launchApp(exe, dir); err != nil {
		log.Printf("Could not launch %s: %v", exe, err)
	} else {
		log.Printf("Launched %s", exe)
	}
}

var procMessageBoxW = windows.NewLazySystemDLL("user32.dll").NewProc("MessageBoxW")

// showErrorBox shows a native modal error box (MB_OK | MB_ICONERROR). It is
// used only by the headless /VERYSILENT path, where no MyGo window exists. It
// is a variable so tests can observe the message without opening a window.
var showErrorBox = func(title, text string) {
	t, err1 := windows.UTF16PtrFromString(title)
	m, err2 := windows.UTF16PtrFromString(text)
	if err1 != nil || err2 != nil {
		return
	}
	const mbOK, mbIconError = 0x00000000, 0x00000010
	_, _, _ = procMessageBoxW.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), mbOK|mbIconError)
}

// logProgress returns a Reporter for the headless path that logs every stage
// change and each full percent of progress.
func logProgress(log *setup.Logger) setup.Reporter {
	var throttle progressThrottle
	return func(ev setup.ProgressEvent) {
		if !throttle.allow(ev) {
			return
		}
		log.Printf("progress: stage=%s fraction=%.2f name=%s", ev.Stage, ev.Fraction, ev.Name)
	}
}

// runInteractive shows the setup wizard and returns the process exit code.
func runInteractive(opts setup.Options, lang string, payload []byte, payloadErr error, log *setup.Logger) int {
	w := newWizard(opts, lang, appVersion, payload, payloadErr, log, false)

	mygo.App.SetName(w.msg["appName"])
	mygo.App.OnWindowAllClosed(func() { mygo.App.Quit() })
	mygo.App.WhenReady(func() {
		win := mygo.NewWindow(mygo.WindowOptions{
			Title:           w.windowTitle(),
			Width:           wizardWidth,
			Height:          wizardHeight,
			MinWidth:        wizardMinWidth,
			MinHeight:       wizardMinHeight,
			BackgroundColor: wizardBackground,
			Content:         ui.View(w.view),
		})
		w.win = win
		win.OnClose(func(e *mygo.CloseEvent) {
			switch w.page {
			case pageInstalling:
				// The engine is writing files; closing now would leave a
				// partial installation behind.
				e.PreventDefault()
			case pageDone:
				// Closing the window on the last page does what Finish does.
				w.complete()
			case pageError:
				// The Close button already set the failure exit code.
			default:
				// Closing the window before installing is a cancel.
				if w.exitCode == 0 {
					w.exitCode = 2
					w.log.Printf("Setup cancelled by the user.")
				}
			}
		})
	})
	if err := mygo.App.Run(); err != nil {
		log.Printf("error: could not run the setup window: %v", err)
		return 1
	}
	return w.exitCode
}

// runSilent runs a /SILENT installation in a compact progress-only window: no
// wizard pages and no questions. The window closes itself on success; a
// failure stays on screen with a Close button and the process exits non-zero
// once the window is closed.
func runSilent(opts setup.Options, lang string, payload []byte, payloadErr error, log *setup.Logger) int {
	w := newSilentWizard(opts, lang, appVersion, payload, payloadErr, log)

	mygo.App.SetName(w.msg["appName"])
	mygo.App.OnWindowAllClosed(func() { mygo.App.Quit() })
	mygo.App.WhenReady(func() {
		win := mygo.NewWindow(mygo.WindowOptions{
			Title:           w.windowTitle(),
			Width:           silentWidth,
			Height:          silentHeight,
			MinWidth:        silentMinWidth,
			MinHeight:       silentMinHeight,
			BackgroundColor: wizardBackground,
			Content:         ui.View(w.view),
		})
		w.win = win
		win.OnClose(func(e *mygo.CloseEvent) {
			if w.page == pageInstalling {
				e.PreventDefault()
			}
		})
		if w.page == pageInstalling {
			w.startInstall()
		}
	})
	if err := mygo.App.Run(); err != nil {
		log.Printf("error: could not run the setup window: %v", err)
		return 1
	}
	return w.exitCode
}

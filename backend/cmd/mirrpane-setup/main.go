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
	"os"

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
// or wizard path. It returns the process exit code: 0 on success (or when the
// user cancels the wizard), 1 when the installation failed.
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

// installVerySilent performs a /VERYSILENT installation without any UI.
func installVerySilent(opts setup.Options, version, lang string, payload []byte, payloadErr error, log *setup.Logger) int {
	if payloadErr != nil {
		log.Printf("error: %v", payloadErr)
		return 1
	}
	err := setup.Install(opts, version, lang, payload, log, logProgress(log))
	if err != nil {
		log.Printf("error: %v", err)
		return 1
	}
	log.Printf("Installation finished successfully.")
	return 0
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

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayd"
)

// appVersion is stamped by the packaging script with
// -ldflags "-X main.appVersion=<version>".
var appVersion = "dev"

func main() {
	// Self re-exec: the receiver is this same executable with SelfExecArg as
	// its first argument. Dispatch before the UI registers flags or takes the
	// single-instance mutex, so the child never opens a window and never
	// competes with its own UI.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case airplayd.SelfExecArg:
			os.Args = append(os.Args[:1], os.Args[2:]...)
			airplayd.Main()
			return
		case vircamHelperInstallArg, vircamHelperRemoveArg:
			// Elevated helper that writes or removes the machine-wide (HKLM)
			// virtual camera registration; see vircam_windows.go.
			os.Exit(vircamMachineHelperMain(os.Args[1], os.Args[2:]))
		}
	}
	installDirFlag := flag.String("install-dir", "", "override the installation directory holding config\\ and logs\\ (default: the executable's folder)")
	shmFlag := flag.String("shm", fmt.Sprintf(`Local\MirrPaneFrames-%d`, os.Getpid()), "shared-memory section for this receiver and its viewer")
	demoFlag := flag.Bool("demo", false, "render a synthetic test picture instead of the receiver's frames (no sidecar)")
	demoAndroid := flag.Bool("demo-android", false, "with -demo, present an Android (scrcpy) session for UI testing")
	demoWaiting := flag.Bool("demo-waiting", false, "with -demo, start on the waiting screen instead of a live one (UI testing)")
	demoDevices := flag.Bool("demo-devices", false, "with -demo, open the Android device dialog over the waiting screen (UI testing)")
	demoSettings := flag.Bool("demo-settings", false, "open the settings dialog at startup (UI testing)")
	autostartFlag := flag.Bool("autostart", false, "launched by the Windows startup entry; starts hidden in the tray when minimize to tray is on")
	versionFlag := flag.Bool("version", false, "print the MirrPane version and exit")
	showFlag := flag.Bool("show", false, "control the running instance: show its window")
	hideFlag := flag.Bool("hide", false, "control the running instance: hide its window")
	toggleRecordFlag := flag.Bool("toggle-record", false, "control the running instance: toggle recording")
	startRecordFlag := flag.Bool("start-record", false, "control the running instance: start recording")
	stopRecordFlag := flag.Bool("stop-record", false, "control the running instance: stop recording")
	screenshotFlag := flag.Bool("screenshot", false, "control the running instance: take a screenshot")
	disconnectFlag := flag.Bool("disconnect", false, "control the running instance: disconnect the current source")
	muteFlag := flag.Bool("mute", false, "control the running instance: mute audio")
	unmuteFlag := flag.Bool("unmute", false, "control the running instance: unmute audio")
	statusFlag := flag.Bool("status", false, "control the running instance: print its state as JSON")
	flag.Parse()
	if *versionFlag {
		fmt.Println(appVersion)
		return
	}
	installDir := resolveInstallDir(*installDirFlag)
	// CLI control output follows the saved UI language. Pre-window CLI
	// messages (one-command errors, "not running") and the HTTP control errors
	// built in this process are translated with it.
	setLanguage(LoadUIPrefs(installDir).Language)
	controlCommand := ""
	for _, c := range []struct {
		on  bool
		cmd string
	}{
		{*showFlag, "show"}, {*hideFlag, "hide"},
		{*toggleRecordFlag, "toggle-record"}, {*startRecordFlag, "start-record"}, {*stopRecordFlag, "stop-record"},
		{*screenshotFlag, "screenshot"}, {*disconnectFlag, "disconnect"},
		{*muteFlag, "mute"}, {*unmuteFlag, "unmute"}, {*statusFlag, "status"},
	} {
		if !c.on {
			continue
		}
		if controlCommand != "" {
			fmt.Fprintln(os.Stderr, tr("一次只能指定一個控制指令"))
			os.Exit(2)
		}
		controlCommand = c.cmd
	}

	// One receiver per logon session: a second launch focuses the running
	// window instead of starting another sidecar that would fight over the
	// AirPlay port and advertise a duplicate name. Demo mode is a UI-test
	// harness that starts no sidecar, so it may run beside a live receiver
	// instead of focusing it. A CLI control command does not focus the window
	// and is forwarded to the running instance over its token-protected API.
	releaseInstance := func() {}
	ok := true
	if !*demoFlag {
		if controlCommand != "" {
			releaseInstance, ok = acquireSingleInstanceQuiet()
		} else {
			releaseInstance, ok = acquireSingleInstance()
		}
	}
	if !ok {
		if controlCommand == "" {
			return
		}
		resp, err := sendControlCommand(installDir, controlCommand, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if !resp.OK {
			fmt.Fprintln(os.Stderr, resp.Error)
			os.Exit(1)
		}
		if controlCommand == "status" {
			data, _ := json.MarshalIndent(resp.Status, "", "  ")
			fmt.Println(string(data))
		} else if resp.Message != "" {
			fmt.Println(resp.Message)
		}
		return
	}
	defer releaseInstance()
	if controlCommand != "" {
		releaseInstance()
		fmt.Fprintln(os.Stderr, tr("MirrPane 未在執行"))
		os.Exit(1)
	}
	if !*demoFlag {
		cleanupStaleVirtualCameraImages(installDir)
		logPath := filepath.Join(installDir, "logs", "mirrpane.log")
		if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err == nil {
			if lf, err := openUILog(logPath, 4<<20); err == nil {
				defer lf.Close()
				log.SetOutput(lf)
				log.SetFlags(log.LstdFlags | log.Lmicroseconds)
				log.Printf("mirrpane: starting %s install=%s pid=%d", appVersion, installDir, os.Getpid())
			}
		}
	}
	var frameSrc FrameSource
	if *demoFlag {
		frameSrc = NewDemoFrameSource(2560, 1178)
	} else {
		frameSrc = newPlatformFrameSource(*shmFlag)
	}
	app := newMirrPaneApp(installDir, frameSrc, *demoFlag)
	app.demoAndroid = *demoAndroid && *demoFlag
	app.demoWaiting = *demoWaiting && *demoFlag
	app.demoDevices = *demoDevices && *demoFlag
	app.sidecar.mapping = *shmFlag
	// The saved appearance applies before the window exists, so the first
	// frame and the native caption start in the right one.
	if *demoFlag {
		app.setAppearanceSource(app.prefs.Appearance)
	} else {
		mygo.Theme.SetSource(mygo.ThemeSource(app.prefs.Appearance))
	}
	if *demoSettings {
		app.openSettings()
	}
	if !*demoFlag {
		// Launch the sidecar before UI runtime/window initialization so its
		// boot (FFmpeg check, mDNS, the stdio control surface) overlaps window creation.
		app.sidecar.Start()
	}

	mygo.App.SetName(mainWindowTitle())
	// Keep window placement with the portable install, not in AppData. Demo
	// sessions never read or overwrite the receiver's saved placement.
	stateKey := ""
	if !*demoFlag {
		stateDir := filepath.Join(installDir, "config")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			log.Printf("mirrpane: window placement will not be saved: %v", err)
		} else {
			mygo.App.SetPath(mygo.PathUserData, stateDir)
			stateKey = "main"
		}
	}
	mygo.App.OnWindowAllClosed(func() {
		mygo.App.Quit()
	})
	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
		app.shutdown()
	})

	// A startup-entry launch stays in the notification area when the user
	// chose to keep MirrPane there; the tray icon opens the window.
	startHidden := *autostartFlag && !*demoFlag && app.prefs.CloseToTray
	mygo.App.WhenReady(func() {
		win := mygo.NewWindow(mygo.WindowOptions{
			Title: mainWindowTitle(),
			// StateKey remembers the window's position, size and maximized and
			// full-screen state across launches.
			StateKey: stateKey,
			Hidden:   startHidden,
			Width:    1280,
			Height:   800,
			// MinWidth/MinHeight are outer-window DIPs: 656×459 leaves at least
			// the 640×420 content area the compact layouts are designed and
			// tested for once the title bar and frame are subtracted.
			MinWidth:        656,
			MinHeight:       459,
			BackgroundColor: "light-dark(#F2EFE7, #16130E)",
			Content:         ui.View(app.view),
		})
		app.attachWindow(win)
		if !*demoFlag {
			// Let the installer ask this build to exit cleanly before it
			// replaces files; older builds fall back to a window close.
			watchUpdateQuit(installDir, app.quitForUpdate)
		}
	})

	if err := mygo.App.Run(); err != nil {
		app.shutdown()
		log.Fatalf("mirrpane: %v", err)
	}
	app.shutdown()
}

// resolveInstallDir finds the folder that holds config\ and logs\. Release
// builds run MirrPane.exe from that folder; development launches can point
// -install-dir at a staged build. A damaged portable installation must report
// its own location.
func resolveInstallDir(explicit string) string {
	if explicit != "" {
		if abs, err := filepath.Abs(explicit); err == nil {
			return abs
		}
		return explicit
	}

	if exe, err := os.Executable(); err == nil {
		return filepath.Dir(exe)
	}
	return "."
}

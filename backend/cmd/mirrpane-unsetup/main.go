//go:build windows

// Command mirrpane-unsetup is the MirrPane uninstaller, installed as
// unins000.exe. Like Inno Setup's uninstaller, the original unins000.exe in
// the install folder cannot delete itself or the folder it lives in while it
// runs: it copies itself into %TEMP% and starts that copy with
// --uninstall-dir=<the install folder>, then exits at once. The copy runs the
// setup engine's Uninstall (silently for /SILENT and /VERYSILENT, otherwise
// in a small MyGo window) and deletes itself shortly after it exits.
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/Miku0139oao/MirrPane/backend/internal/setup"
)

// appVersion is stamped by installer/build-installer.ps1 with
// -ldflags "-X main.appVersion=<version>".
var appVersion = "dev"

const (
	// createNoWindow (CREATE_NO_WINDOW) keeps the delayed self-delete helper
	// from flashing a console window.
	createNoWindow = 0x08000000
	// wizardBackground is the window's background before the first frame and
	// matches the wizard's ground in both appearances.
	wizardBackground = "light-dark(#F3F4F6, #0F1013)"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run returns the process exit code. The original unins000.exe exits 0 as
// soon as it has started the temp copy; the temp copy exits 0 on success and
// 1 when the uninstall failed or the window could not run.
func run(args []string) int {
	opts := setup.ParseOptions(args)
	log := setup.OpenLogger(opts.LogPath)
	defer log.Close()

	exe, err := os.Executable()
	if err != nil || exe == "" {
		log.Printf("Could not locate the uninstaller executable: %v", err)
		return 1
	}
	if opts.UninstallDir == "" {
		return handOff(exe, opts, log)
	}
	return runTempCopy(exe, opts, log)
}

// handOff is the original unins000.exe in the install folder. It copies
// itself to a fresh temp file, starts that copy with the install folder and
// every original switch, and returns so this process exits immediately: only
// a process outside the install folder can remove unins000.exe and the
// folder it lives in.
func handOff(exe string, opts setup.Options, log *setup.Logger) int {
	appDir := setup.NormalizeDir(filepath.Dir(exe))
	copyPath := handoffCopyPath(os.Getpid(), time.Now().UnixNano())
	log.Printf("MirrPane uninstaller %s: install folder %s", appVersion, appDir)
	if err := copyExecutable(exe, copyPath); err != nil {
		log.Printf("Could not copy the uninstaller to %s: %v", copyPath, err)
		return 1
	}
	cmd := exec.Command(copyPath, handoffArgs(appDir, opts.RawArgs)...)
	cmd.Dir = os.TempDir()
	cmd.SysProcAttr = handoffSysProcAttr(opts.IsSilent())
	log.Printf("Starting the temporary uninstaller %s", copyPath)
	if err := cmd.Start(); err != nil {
		log.Printf("Could not start the temporary uninstaller %s: %v", copyPath, err)
		_ = os.Remove(copyPath)
		return 1
	}
	// Do not Wait: the copy outlives this process. Nothing is written to the
	// log after Start, so the copy's own OpenLogger (which truncates the same
	// /LOG= file) cannot interleave with these lines.
	return 0
}

// handoffCopyPath names the temporary copy of the uninstaller. The pid and
// timestamp keep it unique, so a crashed earlier run cannot collide with it.
func handoffCopyPath(pid int, stamp int64) string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("MirrPane-uninstall-%d-%d.exe", pid, stamp))
}

// handoffSysProcAttr keeps the temp copy from bringing up a console window: a
// release uninstaller is a windowsgui executable with no console, and
// CREATE_NO_WINDOW keeps a console-subsystem development build from allocating
// one.
//
// Only a silent run may also set HideWindow: Go turns it into
// STARTF_USESHOWWINDOW with SW_HIDE, and Windows ignores the first ShowWindow
// of a process started that way. The interactive copy would then open its
// MyGo wizard hidden, with nothing on screen to answer. Silent runs show no
// window, so hiding everything is what they want.
func handoffSysProcAttr(silent bool) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: silent}
}

// handoffArgs builds the temp copy's command line: the install folder first,
// then every original argument, so /VERYSILENT, /SUPPRESSMSGBOXES,
// /DELETEUSERDATA, /LOG=... and the rest reach the engine unchanged.
func handoffArgs(appDir string, raw []string) []string {
	args := make([]string, 0, len(raw)+1)
	args = append(args, "--uninstall-dir="+setup.NormalizeDir(appDir))
	return append(args, raw...)
}

// copyExecutable copies src to dst, replacing any file already there.
func copyExecutable(src, dst string) error {
	_ = os.Remove(dst)
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	mode := os.FileMode(0o755)
	if info, err := in.Stat(); err == nil && info.Mode().Perm() != 0 {
		mode = info.Mode().Perm()
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

// runTempCopy is the temporary copy started by handOff (or a developer binary
// run with --uninstall-dir=...). opts.UninstallDir names the folder to remove;
// the copy itself lives in %TEMP% and deletes itself on exit.
func runTempCopy(exe string, opts setup.Options, log *setup.Logger) int {
	appDir := setup.NormalizeDir(opts.UninstallDir)
	lang := uninstallLanguage(opts.Lang, appDir)
	hasUserData := setup.HasUserData(appDir)
	log.Printf("Uninstall folder: %s (language %s, user data present: %v)", appDir, lang, hasUserData)

	if opts.IsSilent() {
		deleteData := opts.DeleteUserData
		log.Printf("Running silently; delete user data: %v", deleteData)
		err := setup.Uninstall(appDir, appVersion, opts, deleteData, log, logUninstallProgress(log))
		scheduleSelfDelete(exe)
		if err != nil {
			log.Printf("Uninstall failed: %v", err)
			return 1
		}
		return 0
	}
	// /SUPPRESSMSGBOXES alone (without /SILENT) suppresses the keep/delete
	// question with Inno Setup's default answer, "keep", while the progress
	// window still shows.
	if opts.SuppressMsgBoxes {
		hasUserData = false
	}
	return runInteractive(exe, opts, appDir, lang, hasUserData, log)
}

// logUninstallProgress records each engine stage in the /LOG= file.
func logUninstallProgress(log *setup.Logger) setup.UninstallProgressFunc {
	return func(p setup.UninstallProgress) {
		log.Printf("Progress: %s (%.0f%%)", p.Stage, p.Fraction*100)
	}
}

// runInteractive runs the uninstall in a small MyGo wizard window. The engine
// always runs on a worker goroutine; the window only shows its progress and
// result.
func runInteractive(exe string, opts setup.Options, appDir, lang string, hasUserData bool, log *setup.Logger) int {
	w := newWizard(lang, appDir, hasUserData)
	w.uninstaller = func(appDir string, deleteData bool, report setup.UninstallProgressFunc) error {
		return setup.Uninstall(appDir, appVersion, opts, deleteData, log, func(p setup.UninstallProgress) {
			log.Printf("Progress: %s (%.0f%%)", p.Stage, p.Fraction*100)
			report(p)
		})
	}
	w.dirExists = func() bool { return setup.DirExists(appDir) }

	title := stringsFor(lang).WindowTitle
	mygo.App.SetName(title)
	mygo.App.OnWindowAllClosed(func() { mygo.App.Quit() })
	// OnBeforeQuit fires for every way out of the window, including closing
	// it on the prompt page; the temp copy deletes itself then.
	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) { scheduleSelfDelete(exe) })
	mygo.App.WhenReady(func() {
		win := mygo.NewWindow(mygo.WindowOptions{
			Title:           title,
			Width:           560,
			Height:          380,
			MinWidth:        480,
			MinHeight:       320,
			BackgroundColor: wizardBackground,
			Content:         ui.View(w.view),
		})
		w.update = func(fn func()) { win.Update(fn) }
		w.quit = func() { mygo.App.Quit() }
		win.OnClose(func(e *mygo.CloseEvent) {
			// The window stays open while the engine works; once it has
			// finished, the title bar's close button ends the process like
			// the page's own Close button.
			if w.running {
				e.PreventDefault()
			}
		})
		w.startIfReady()
	})
	err := mygo.App.Run()
	scheduleSelfDelete(exe)
	if err != nil {
		log.Printf("Uninstall window failed: %v", err)
		return 1
	}
	if w.failed {
		return 1
	}
	return 0
}

// selfDeleteOnce makes scheduleSelfDelete idempotent: OnBeforeQuit and the
// return of App.Run both ask for the same cleanup.
var selfDeleteOnce sync.Once

// scheduleSelfDelete starts a hidden cmd.exe that deletes path about two
// seconds after this process exits: ping waits while the process ends, then
// del removes the temp copy. Only a file inside the temp folder is ever
// scheduled; the installed unins000.exe is removed by the engine via the
// manifest and known-file list, never by this command.
func scheduleSelfDelete(path string) {
	cmd, ok := selfDeleteCommand(path)
	if !ok {
		return
	}
	selfDeleteOnce.Do(func() {
		if err := cmd.Start(); err != nil {
			return
		}
		// The command is not waited on; it exits by itself right after del.
		_ = cmd.Process.Release()
	})
}

// selfDeleteCommand builds the hidden cmd.exe invocation for path. ok is
// false when path is not inside os.TempDir(): a mistaken --uninstall-dir-less
// run from a real install folder must never delete unins000.exe in place.
func selfDeleteCommand(path string) (cmd *exec.Cmd, ok bool) {
	if !pathWithinDir(path, os.TempDir()) {
		return nil, false
	}
	cmdExe := os.Getenv("ComSpec")
	if strings.TrimSpace(cmdExe) == "" {
		cmdExe = "cmd.exe"
	}
	script := fmt.Sprintf(`ping -n 3 127.0.0.1 >nul & del /f /q "%s"`, path)
	// cmd.exe does not read its /c text the way CreateProcess argument
	// escaping writes it: Go would turn the path's quotes into \" and del
	// would fail. /s /c with the whole script in one outer pair of quotes is
	// cmd's own convention and keeps the quoted path intact through its
	// parser, spaces and & included.
	line := `"` + cmdExe + `" /d /s /c "` + script + `"`
	cmd = exec.Command(cmdExe)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow, CmdLine: line}
	return cmd, true
}

// pathWithinDir reports whether path is strictly inside dir. Both are cleaned
// first; on Windows the comparison ignores case, as the file system does.
func pathWithinDir(path, dir string) bool {
	if strings.TrimSpace(path) == "" || strings.TrimSpace(dir) == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

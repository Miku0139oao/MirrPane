//go:build windows

// Command mirrpane-unsetup is the MirrPane uninstaller, installed as
// unins000.exe. Like Inno Setup's uninstaller, the original unins000.exe in
// the install folder cannot delete itself or the folder it lives in while it
// runs: it copies itself into %TEMP% and starts that copy with
// --uninstall-dir=<the install folder> and --uninstall-handoff, then waits for
// the copy and exits with its exit code (0 on success, 1 on failure, 2 when
// the user cancels), so scripted silent runs see the real result. The copy
// runs the setup engine's Uninstall (/VERYSILENT headless, /SILENT in a
// progress-only MyGo window, otherwise a small wizard), skips the installed
// unins000.exe and deletes itself shortly after it exits. Once the copy is
// done the original renames itself out of the way (freeing the unins000.exe
// path at once) and a short-lived hidden cmd removes the renamed file and the
// install folder if it is empty.
package main

import (
	"errors"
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
	"golang.org/x/sys/windows"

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

// run returns the process exit code: 0 on success, 1 when the uninstall failed
// or the window could not run, 2 when the user cancelled the prompt. The
// original unins000.exe returns the exit code of the temp copy it starts.
func run(args []string) int {
	opts := setup.ParseOptions(args)
	// Resolve a relative /LOG= against the caller's working folder now: the
	// temp copy runs with %TEMP% as its working folder, and both processes
	// must write the same file.
	if opts.LogPath != "" && !filepath.IsAbs(opts.LogPath) {
		if cwd, err := os.Getwd(); err == nil {
			opts.LogPath = filepath.Join(cwd, opts.LogPath)
		}
	}
	log := setup.OpenLogger(opts.LogPath)
	defer log.Close()

	exe, err := os.Executable()
	if err != nil || exe == "" {
		log.Printf("Could not locate the uninstaller executable: %v", err)
		return 1
	}
	// The %TEMP% copy deletes itself on every way out, including the early
	// refusals below; only a direct MirrPane-uninstall-*.exe copy in %TEMP%
	// counts, so an original unins000.exe installed under %TEMP% is never
	// scheduled for self-deletion on cancel/failure and cannot be invoked with
	// internal handoff switches.
	isTempCopy := isHandoffTempCopy(exe)
	if isTempCopy {
		defer scheduleSelfDelete(exe)
	} else {
		opts.UninstallDir = ""
		opts.Handoff = false
	}
	if opts.UninstallDir == "" {
		return handOff(exe, opts, log)
	}
	if sameDir(opts.UninstallDir, os.TempDir()) || pathWithinDir(exe, opts.UninstallDir) || rootDir(opts.UninstallDir) {
		log.Printf("Refusing to uninstall an invalid or temporary folder that holds the uninstaller: %s.", opts.UninstallDir)
		return 1
	}
	return runTempCopy(exe, opts, log)
}

// handOff is the original unins000.exe in the install folder. It copies
// itself to a fresh temp file, starts that copy with the install folder and
// every original switch, and waits for it: the copy runs the uninstall, and
// this process returns its exit code. Only a process outside the install
// folder can remove the folder it lives in, so once the copy has exited this
// process renames its own executable aside and leaves a hidden cmd to delete
// it and the now possibly empty folder right after this process ends.
func handOff(exe string, opts setup.Options, log *setup.Logger) int {
	appDir := setup.NormalizeDir(filepath.Dir(exe))
	if isHandoffTempCopy(exe) || sameDir(appDir, os.TempDir()) || rootDir(appDir) {
		log.Printf("Refusing to hand off uninstall for %s.", appDir)
		return 1
	}
	copyPath := handoffCopyPath(os.Getpid(), time.Now().UnixNano())
	log.Printf("MirrPane uninstaller %s: install folder %s", appVersion, appDir)
	if err := copyExecutable(exe, copyPath); err != nil {
		log.Printf("Could not copy the uninstaller to %s: %v", copyPath, err)
		return 1
	}
	cmd := exec.Command(copyPath, handoffArgs(appDir, opts.RawArgs, opts.LogPath)...)
	cmd.Dir = os.TempDir()
	cmd.SysProcAttr = handoffSysProcAttr(opts.VerySilent)
	log.Printf("Starting the temporary uninstaller %s", copyPath)
	if err := cmd.Start(); err != nil {
		log.Printf("Could not start the temporary uninstaller %s: %v", copyPath, err)
		_ = os.Remove(copyPath)
		return 1
	}
	// Close the original handle before waiting: the temp copy opens the same
	// /LOG= file and owns it from here on.
	log.Close()
	code := 0
	if err := cmd.Wait(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = 1
		}
	}
	if code == 0 {
		// Only a completed uninstall frees the install folder. On a cancelled
		// (2) or failed (1) run the original unins000.exe stays where it is so
		// the user can retry, and the Add/Remove Programs entry keeps pointing
		// at it.
		cleanupOriginalUninstaller(exe, appDir)
	}
	return code
}

// cleanupOriginalUninstaller frees the install folder after the temp copy has
// finished. The original unins000.exe is still running, so it cannot be
// deleted yet, but it can be renamed in place: renaming it makes the
// unins000.exe path free at once, so an immediate reinstall is not affected,
// and a hidden cmd removes the renamed file and the install folder (only if
// it is empty) about a second after this process exits.
func cleanupOriginalUninstaller(exe, appDir string) {
	if !strings.EqualFold(filepath.Base(exe), setup.UninstallerName) ||
		!sameDir(filepath.Dir(exe), appDir) || rootDir(appDir) {
		return
	}
	target := exe
	aside := fmt.Sprintf("%s.old-delete-%d-%d", exe, os.Getpid(), time.Now().UnixNano())
	if err := os.Rename(exe, aside); err == nil {
		target = aside
	}
	if !pathWithinDir(target, appDir) {
		return
	}
	script := `ping -n 4 127.0.0.1 >nul & del /f /q "!MP_TARGET!" & rmdir "!MP_DIR!"`
	cmd := hiddenScriptCommand(script, "MP_TARGET="+target, "MP_DIR="+appDir)
	if err := cmd.Start(); err != nil {
		return
	}
	// The command is not waited on; it exits by itself right after rmdir.
	_ = cmd.Process.Release()
}

// rootDir reports whether dir is a drive or share root (or empty).
func rootDir(dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return true
	}
	clean := filepath.Clean(dir)
	return filepath.Dir(clean) == clean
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
// Only a /VERYSILENT run may also set HideWindow: Go turns it into
// STARTF_USESHOWWINDOW with SW_HIDE, and Windows ignores the first ShowWindow
// of a process started that way. /SILENT and interactive runs do show a MyGo
// window, which would otherwise open hidden with nothing on screen to answer.
func handoffSysProcAttr(hide bool) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: hide}
}

// handoffArgs builds the temp copy's command line: the install folder and the
// internal handoff flag first, then every original argument, then the
// resolved absolute /LOG= path so the copy running in %TEMP% writes the same
// file the original opened (last, because ParseOptions lets the last /LOG=
// win over the caller's possibly relative one).
func handoffArgs(appDir string, raw []string, logPath string) []string {
	args := make([]string, 0, len(raw)+3)
	args = append(args, "--uninstall-dir="+setup.NormalizeDir(appDir), "--uninstall-handoff")
	for _, a := range raw {
		// Internal switches are injected above; a caller's own --uninstall-*
		// arguments are dropped so they cannot override them.
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(a)), "--uninstall-") {
			continue
		}
		args = append(args, a)
	}
	if logPath != "" {
		args = append(args, "/LOG="+logPath)
	}
	return args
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

// windowStart is how the MyGo window starts: silently (/SILENT: progress only,
// no prompt, closes itself on success), on the prompt page, or straight into
// the progress page when the data decision came from the command line.
type windowStart struct {
	silent      bool
	startNow    bool
	deleteData  bool
	hasUserData bool
}

// runTempCopy is the temporary copy started by handOff (or a developer binary
// run with --uninstall-dir=...). opts.UninstallDir names the folder to remove;
// the copy itself lives in %TEMP% and deletes itself on exit.
func runTempCopy(exe string, opts setup.Options, log *setup.Logger) int {
	appDir := setup.CleanInstallDir(opts.UninstallDir)
	if err := setup.ValidInstallDir(appDir); err != nil {
		log.Printf("Invalid uninstall folder %s: %v", appDir, err)
		return 1
	}
	lang := uninstallLanguage(opts.Lang, appDir)
	hasUserData := setup.HasUserData(appDir)
	log.Printf("Uninstall folder: %s (language %s, user data present: %v)", appDir, lang, hasUserData)

	if opts.VerySilent {
		deleteData := opts.DeleteUserData
		log.Printf("Running very silently; delete user data: %v", deleteData)
		return runSilentEngine(exe, opts, appDir, deleteData, log)
	}
	// /SILENT shows a progress-only window and asks nothing; the data choice
	// comes from /DELETEUSERDATA (keep without it), like Inno's silent
	// uninstall taking the default answer. /DELETEUSERDATA also skips the
	// question in the interactive wizard's window. /SUPPRESSMSGBOXES alone
	// (without /SILENT or /DELETEUSERDATA) suppresses the keep/delete question
	// with Inno Setup's default answer, "keep", while the progress window
	// still shows.
	start := windowStart{
		silent:      opts.Silent,
		startNow:    opts.Silent || opts.DeleteUserData,
		deleteData:  opts.DeleteUserData,
		hasUserData: hasUserData,
	}
	if !start.startNow && opts.SuppressMsgBoxes {
		start.hasUserData = false
	}
	return runWindow(exe, opts, appDir, lang, start, log)
}

// runSilentEngine runs a /VERYSILENT uninstall headless and returns the exit
// code.
func runSilentEngine(exe string, opts setup.Options, appDir string, deleteData bool, log *setup.Logger) int {
	err := setup.Uninstall(appDir, appVersion, opts, deleteData, log, logUninstallProgress(log))
	scheduleSelfDelete(exe)
	if err != nil {
		log.Printf("Uninstall failed: %v", err)
		return 1
	}
	return 0
}

// logUninstallProgress records each engine stage in the /LOG= file.
func logUninstallProgress(log *setup.Logger) setup.UninstallProgressFunc {
	return func(p setup.UninstallProgress) {
		log.Printf("Progress: %s (%.0f%%)", p.Stage, p.Fraction*100)
	}
}

// dirRemaining reports whether files the user should hear about are left in
// appDir after the engine finished. In a handoff run the original unins000.exe
// is still in the folder while the window shows; it is removed right after
// this process exits, so it alone does not count.
func dirRemaining(appDir string, handoff bool) bool {
	entries, err := os.ReadDir(appDir)
	if err != nil {
		return false
	}
	if !handoff {
		return len(entries) > 0
	}
	for _, e := range entries {
		if !strings.EqualFold(e.Name(), setup.UninstallerName) {
			return true
		}
	}
	return false
}

// runWindow runs the uninstall in a small MyGo window: the keep/delete prompt
// for an interactive run, or only the progress and result for /SILENT. The
// engine always runs on a worker goroutine; the window only shows its
// progress and result.
func runWindow(exe string, opts setup.Options, appDir, lang string, start windowStart, log *setup.Logger) int {
	w := newWizard(lang, appDir, start.hasUserData)
	w.silent = start.silent
	w.uninstaller = func(appDir string, deleteData bool, report setup.UninstallProgressFunc) error {
		return setup.Uninstall(appDir, appVersion, opts, deleteData, log, func(p setup.UninstallProgress) {
			log.Printf("Progress: %s (%.0f%%)", p.Stage, p.Fraction*100)
			report(p)
		})
	}
	w.dirExists = func() bool { return dirRemaining(appDir, opts.Handoff) }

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
			// the page's own Close button. Closing the prompt page without
			// choosing is a cancel and reports exit code 2.
			if w.running {
				e.PreventDefault()
				return
			}
			if w.page == pagePrompt && !w.canceled {
				w.canceled = true
				log.Printf("Uninstall cancelled by the user.")
			}
		})
		if start.startNow {
			w.begin(start.deleteData)
		} else {
			w.startIfReady()
		}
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
	if w.canceled {
		return 2
	}
	return 0
}

// selfDeleteOnce makes scheduleSelfDelete idempotent: OnBeforeQuit and the
// return of App.Run both ask for the same cleanup.
var selfDeleteOnce sync.Once

// scheduleSelfDelete starts a hidden cmd.exe that deletes path about two
// seconds after this process exits: ping waits while the process ends, then
// del removes the temp copy. Only a file inside the temp folder is ever
// scheduled; the installed unins000.exe is handled by the original process
// (cleanupOriginalUninstaller), never by this command.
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
// false when path is not a direct MirrPane-uninstall-*.exe temp copy inside
// os.TempDir(): an installed unins000.exe (even if installed under %TEMP%)
// must never be scheduled for self-deletion here.
func selfDeleteCommand(path string) (cmd *exec.Cmd, ok bool) {
	if !isHandoffTempCopy(path) {
		return nil, false
	}
	script := `ping -n 3 127.0.0.1 >nul & del /f /q "!MP_TARGET!"`
	return hiddenScriptCommand(script, "MP_TARGET="+path), true
}

// systemCmdExe resolves System32\cmd.exe without trusting ComSpec blindly.
func systemCmdExe() string {
	if sysDir, err := windows.GetSystemDirectory(); err == nil && sysDir != "" {
		candidate := filepath.Join(sysDir, "cmd.exe")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	if root := os.Getenv("SystemRoot"); root != "" {
		candidate := filepath.Join(root, "System32", "cmd.exe")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	if cmdExe := strings.TrimSpace(os.Getenv("ComSpec")); cmdExe != "" {
		return cmdExe
	}
	return "cmd.exe"
}

// hiddenScriptCommand builds a hidden cmd.exe invocation that runs script.
// Paths are passed via environment variables and referenced with delayed
// expansion (/v:on, !VAR!) so cmd.exe never expands %VAR% inside paths before
// quote parsing or interprets special characters inside path values.
func hiddenScriptCommand(script string, env ...string) *exec.Cmd {
	cmdExe := systemCmdExe()
	line := `"` + cmdExe + `" /d /v:on /s /c "` + script + `"`
	cmd := exec.Command(cmdExe)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow, CmdLine: line}
	return cmd
}

// resolvePath expands 8.3 short paths and symlinks. When p itself does not
// exist yet (for example a planned handoff copy path), it resolves the nearest
// existing ancestor directory and re-attaches the remaining path elements.
func resolvePath(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil && resolved != "" {
			out := resolved
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return filepath.Clean(out)
		}
	}
}

// sameDir compares two directories after resolving 8.3 short paths/symlinks.
func sameDir(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	return setup.PathsEqual(resolvePath(a), resolvePath(b))
}

// isHandoffTempCopy reports whether exe is a direct MirrPane-uninstall-*.exe
// copy placed in os.TempDir() by handOff.
func isHandoffTempCopy(exe string) bool {
	if strings.TrimSpace(exe) == "" {
		return false
	}
	name := strings.ToLower(filepath.Base(exe))
	if !strings.HasPrefix(name, "mirrpane-uninstall-") || !strings.HasSuffix(name, ".exe") {
		return false
	}
	return sameDir(filepath.Dir(exe), os.TempDir())
}

// pathWithinDir reports whether path is strictly inside dir. Both are
// resolved (for 8.3 short paths and symlinks) and cleaned first; on Windows
// the comparison ignores case, as the file system does.
func pathWithinDir(path, dir string) bool {
	if strings.TrimSpace(path) == "" || strings.TrimSpace(dir) == "" {
		return false
	}
	rel, err := filepath.Rel(resolvePath(dir), resolvePath(path))
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

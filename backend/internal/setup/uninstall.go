//go:build windows

package setup

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ProgressEvent is one installer progress report. Fraction runs from 0 to 1.
type ProgressEvent struct {
	Stage    string
	Fraction float64
	Name     string
}

// Reporter receives progress updates on the goroutine running the engine.
type Reporter func(ProgressEvent)

// Install runs the full installation into InstallDirFor(opts). payload is the
// embedded payload zip (program files plus unins000.exe). version stamps the
// manifest, ARP entry and the .old-<version> aside names; lang is stored in
// the manifest for the uninstaller's UI.
//
// The Add/Remove Programs entry is the commit point. A failure before it is
// undone: a fresh install removes the files, shortcuts and manifest it wrote,
// an upgrade restores the previous virtual camera image, and the previous
// virtual camera image is only discarded once the entry is written.
func Install(opts Options, version, lang string, payload []byte, log *Logger, report Reporter) error {
	if report == nil {
		report = func(ProgressEvent) {}
	}
	log.Printf("%s %s installer", AppName, version)
	if len(payload) == 0 {
		return &UserError{Key: ErrKeyExtract, Msg: "The installer payload is missing. Build the installer with installer\\build-installer.ps1."}
	}
	appDir := InstallDirFor(opts)
	log.Printf("Install folder: %s", appDir)
	if err := ValidInstallDir(appDir); err != nil {
		log.Printf("error: %v", err)
		return err
	}
	report(ProgressEvent{Stage: "prepare", Fraction: 0.02})
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		log.Printf("Could not create %s: %v", appDir, err)
		return userErr(ErrKeyInstallDir, appDir, "Setup could not create the install folder %s: %s", appDir, err.Error())
	}
	// A fresh install has neither uninstaller nor manifest. An upgrade keeps
	// the new program files when a late step fails: the old ones were already
	// replaced in place, the app still runs, and the previous Add/Remove
	// Programs entry still points at this folder.
	fresh := !fileExists(UninstallerPath(appDir)) && !fileExists(ManifestPath(appDir))

	report(ProgressEvent{Stage: "close", Fraction: 0.05})
	if !CloseRunningMirrPane(appDir, log) {
		err := userErr(ErrKeyCloseFailed, "", "Setup could not close the running MirrPane (it may be busy finishing a recording or be running as administrator). Close it and run Setup again.")
		log.Printf("error: %v", err)
		return err
	}
	// Leftovers from an earlier install that had to move locks aside.
	removeInstallAsides(appDir, log)

	aside, err := PrepareVcamAside(appDir, version, log)
	if err != nil {
		log.Printf("error: %v", err)
		return err
	}

	report(ProgressEvent{Stage: "files", Fraction: 0.08})
	files, dirs, totalBytes, err := ExtractPayload(payload, appDir, func(done, total int64, name string) {
		frac := 0.08
		if total > 0 {
			frac += 0.82 * float64(done) / float64(total)
		}
		report(ProgressEvent{Stage: "files", Fraction: frac, Name: name})
	})
	if err != nil {
		log.Printf("Payload extraction failed: %v", err)
		aside.Rollback(log)
		if fresh {
			removeExtractedFiles(appDir, files, dirs, log)
		}
		return &UserError{Key: ErrKeyExtract, Msg: "Setup could not write the program files: " + err.Error(), Err: err}
	}

	// rollback undoes what this attempt wrote when a step before the Add/Remove
	// Programs entry fails: a fresh install removes the extracted files, its
	// shortcuts and the manifest; every case restores the previous virtual
	// camera image.
	rollback := func(desktopCreated, manifestWritten bool) {
		if fresh {
			if manifestWritten {
				_ = os.Remove(ManifestPath(appDir))
			}
			RemoveShortcuts(desktopCreated, log)
			removeExtractedFiles(appDir, files, dirs, log)
		}
		aside.Rollback(log)
	}

	// A previous Inno Setup install left its uninstaller messages file behind;
	// the new installer and uninstaller do not use it.
	_ = os.Remove(AppendPath(appDir, "unins000.msg"))

	if _, err := os.Stat(UninstallerPath(appDir)); err != nil {
		log.Printf("Uninstaller missing after extraction: %v", err)
		rollback(false, false)
		return &UserError{Key: ErrKeyUninstaller, Msg: "Setup could not install the uninstaller.", Err: err}
	}

	report(ProgressEvent{Stage: "post", Fraction: 0.90})
	desktop := opts.HasTask("desktopicon")
	if len(opts.Tasks) == 0 && HasPreviousDesktopTask(appDir) {
		// Like Inno Setup's UsePreviousTasks: an upgrade without /TASKS= keeps
		// the previous installation's desktop shortcut task, so the shortcut
		// that stays on the desktop also stays recorded for the uninstaller.
		// An explicit list (including the wizard's "!desktopicon" when the box
		// is unchecked) decides on its own.
		desktop = true
	}
	desktopCreated, err := CreateShortcuts(appDir, desktop, log)
	if err != nil {
		log.Printf("error: %v", err)
		rollback(false, false)
		return err
	}

	sizeKB := uint64((totalBytes + 1023) / 1024)
	if sizeKB == 0 {
		sizeKB = 1
	}
	// Record only the tasks that were actually carried out, so the uninstaller
	// removes the desktop shortcut exactly when Setup created it.
	var tasks []string
	if desktopCreated {
		tasks = []string{"desktopicon"}
	}
	manifest := &Manifest{
		Version:    version,
		InstallDir: appDir,
		Files:      files,
		Dirs:       dirs,
		SizeKB:     sizeKB,
		Tasks:      tasks,
		Language:   lang,
	}
	if err := manifest.Write(ManifestPath(appDir)); err != nil {
		log.Printf("Could not write uninstall manifest: %v", err)
		rollback(desktopCreated, true)
		return &UserError{Key: ErrKeyManifest, Msg: "Setup could not write the uninstall information: " + err.Error(), Err: err}
	}

	report(ProgressEvent{Stage: "registry", Fraction: 0.96})
	if err := WriteUninstallEntry(appDir, version, sizeKB, lang, log); err != nil {
		log.Printf("Could not write uninstall entry: %v", err)
		rollback(desktopCreated, true)
		return &UserError{Key: ErrKeyRegistry, Msg: "Setup could not register the uninstaller: " + err.Error(), Err: err}
	}

	// The installation is committed: the previous virtual camera image must
	// not be restored over the new DLL any more. A locked image stays until
	// the apps using it exit and is removed on a later run.
	aside.PostInstall(log)

	report(ProgressEvent{Stage: "done", Fraction: 1})
	log.Printf("Installation complete: %s", appDir)
	return nil
}

// fileExists reports whether path exists.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// removeExtractedFiles removes the files an aborted fresh install wrote and
// prunes the folders it created. dirs may be incomplete when extraction
// itself failed, so the parent folders of the removed files are pruned too.
func removeExtractedFiles(appDir string, files, dirs []string, log *Logger) {
	dirSet := map[string]struct{}{}
	for _, rel := range dirs {
		if ValidRelativePath(rel) {
			dirSet[rel] = struct{}{}
		}
	}
	for _, rel := range files {
		if !ValidRelativePath(rel) {
			continue
		}
		removeFileLogged(filepath.Join(appDir, filepath.FromSlash(rel)), log)
		for d := path.Dir(strings.ReplaceAll(rel, `\`, "/")); d != "." && d != "/" && d != ""; d = path.Dir(d) {
			if ValidRelativePath(d) {
				dirSet[d] = struct{}{}
			}
		}
	}
	all := make([]string, 0, len(dirSet))
	for d := range dirSet {
		all = append(all, d)
	}
	sort.Slice(all, func(i, j int) bool { return pathDepth(all[i]) > pathDepth(all[j]) })
	for _, rel := range all {
		pruneDir(filepath.Join(appDir, filepath.FromSlash(rel)), log)
	}
}

// legacyReleaseFiles are release-owned files at the install root. They are
// removed on uninstall even when no manifest exists (an install created by
// the previous Inno Setup installer upgraded in place).
var legacyReleaseFiles = []string{
	"MirrPane.exe",
	"obs-plugin/MirrPaneOBS.dll",
	"LICENSE",
	"COPYING",
	"README.txt",
	"SOURCE.txt",
	"THIRD_PARTY_LICENSES.txt",
	"unins000.msg",
	"unins000.dat",
	"unins000.exe",
}

// UninstallProgress is one uninstall progress report.
type UninstallProgress struct {
	Stage    string
	Fraction float64
}

// UninstallProgressFunc receives uninstall progress updates.
type UninstallProgressFunc func(UninstallProgress)

// HasUserData reports whether config, logs or screenshots exist in appDir
// (the data the uninstaller can delete with /DELETEUSERDATA).
func HasUserData(appDir string) bool {
	for _, name := range []string{"config", "logs", "screenshots"} {
		if DirExists(AppendPath(appDir, name)) {
			return true
		}
	}
	return false
}

// Uninstall removes the installation in appDir. deleteUserData comes from
// /DELETEUSERDATA (silent runs keep data otherwise); recordings and unknown
// user files are never deleted. The caller runs the temp copy of the
// uninstaller, so appDir is the original install folder, not the temp folder
// the executable lives in. opts.Handoff says the original unins000.exe is
// still running and removes itself after this process exits, so the engine
// leaves that file to it. Release files that could not be deleted make the
// call fail after the rest of the cleanup ran.
func Uninstall(appDir, version string, opts Options, deleteUserData bool, log *Logger, report UninstallProgressFunc) error {
	if report == nil {
		report = func(UninstallProgress) {}
	}
	appDir = CleanInstallDir(appDir)
	log.Printf("Uninstalling %s %s from %s", AppName, version, appDir)
	if appDir == "" || !filepath.IsAbs(appDir) || filepath.Dir(appDir) == appDir {
		return userErr(ErrKeyInstallDir, appDir, "Invalid uninstall folder: %s", appDir)
	}
	report(UninstallProgress{Stage: "prepare", Fraction: 0.05})

	manifest, merr := LoadManifest(ManifestPath(appDir))
	if merr != nil {
		log.Printf("Uninstall manifest not readable (%v); removing known release files only.", merr)
		manifest = nil
	}
	if deleteUserData {
		log.Printf("Uninstall flag /DELETEUSERDATA: settings, logs and screenshots will be deleted.")
	} else {
		log.Printf("Uninstall: keeping settings, logs, screenshots and recordings.")
	}

	report(UninstallProgress{Stage: "close", Fraction: 0.10})
	// Close only this installation's MirrPane processes (path-scoped).
	closeOK := CloseRunningMirrPane(appDir, log)
	if !closeOK {
		log.Printf("Some MirrPane processes at %s could not be closed; continuing the uninstall.", appDir)
	}

	report(UninstallProgress{Stage: "vcam", Fraction: 0.20})
	// Machine-wide virtual camera registration needs the app's elevated
	// helper; run it while the executable still exists. Skip interactive UAC
	// prompts in unattended or suppressed runs.
	if !opts.VerySilent && !opts.SuppressMsgBoxes {
		RemoveMachineVirtualCamera(appDir, log)
	} else if MachineVcamRegistered() {
		log.Printf("Skipping elevated machine-wide virtual camera removal in unattended/suppressed mode.")
	}
	ReleaseVcamDllForUninstall(appDir, version, log)

	report(UninstallProgress{Stage: "files", Fraction: 0.35})
	failed := removeInstalledFiles(appDir, manifest, opts.Handoff, log)

	report(UninstallProgress{Stage: "userdata", Fraction: 0.70})
	if deleteUserData {
		if !closeOK || len(failed) > 0 {
			log.Printf("Skipping user data deletion because MirrPane could not be fully closed or removed.")
		} else {
			for _, name := range []string{"config", "logs", "screenshots"} {
				target := AppendPath(appDir, name)
				if err := os.RemoveAll(target); err != nil {
					log.Printf("Could not remove %s: %v", target, err)
					failed = append(failed, name)
				} else {
					log.Printf("Removed %s", target)
				}
			}
		}
	}

	report(UninstallProgress{Stage: "registry", Fraction: 0.80})
	if closeOK {
		RemoveShortcuts(manifest.HasTask("desktopicon"), log)
		DeleteRunValue(log)
		DeleteVcamUserKeys(log)
	} else {
		log.Printf("Skipping shortcut and registry cleanup because MirrPane is still running.")
	}

	report(UninstallProgress{Stage: "prune", Fraction: 0.90})
	finalPrune(appDir, log)

	if len(failed) > 0 {
		// Keep the Add/Remove Programs entry (and with it the uninstaller
		// path) so the uninstall can be retried once the locked file is free.
		list := strings.Join(failed, ", ")
		err := userErr(ErrKeyDeleteFailed, list, "Some installed files could not be deleted: %s", list)
		log.Printf("Uninstall finished with files left behind; the uninstall entry is kept for a retry: %v", err)
		report(UninstallProgress{Stage: "done", Fraction: 1})
		return err
	}
	if !closeOK {
		err := userErr(ErrKeyCloseFailed, "", "MirrPane could not be closed. Close it and run the uninstaller again.")
		log.Printf("Uninstall could not close MirrPane; the uninstall entry is kept for a retry: %v", err)
		report(UninstallProgress{Stage: "done", Fraction: 1})
		return err
	}
	// The Add/Remove Programs entry is removed last: once it is gone the
	// uninstall is complete, which the smoke test and Windows Settings use as
	// the completion signal.
	DeleteUninstallEntry(log)

	report(UninstallProgress{Stage: "done", Fraction: 1})
	log.Printf("Uninstall complete.")
	return nil
}

// removeInstalledFiles removes the release-owned files and returns the names
// of those it could not remove. Files the user added elsewhere in the install
// folder (including in obs-plugin and virtual-camera) are left in place; the
// folders are pruned only when empty.
func removeInstalledFiles(appDir string, m *Manifest, handoff bool, log *Logger) []string {
	var failed []string
	fail := func(name string) { failed = append(failed, name) }
	if m != nil {
		for _, rel := range m.Files {
			if !ValidRelativePath(rel) {
				log.Printf("Ignoring unsafe manifest entry %q", rel)
				continue
			}
			// The original unins000.exe is the process that started this temp
			// copy; it renames itself out of the way and deletes itself once
			// this process has exited.
			if handoff && strings.EqualFold(path.Clean(strings.ReplaceAll(rel, `\`, "/")), UninstallerName) {
				continue
			}
			target := filepath.Join(appDir, filepath.FromSlash(rel))
			if !removeFileLogged(target, log) {
				fail(rel)
			}
		}
	}
	// Files an earlier install moved aside because they were locked.
	removeInstallAsides(appDir, log)
	// Folders the release owns as a whole: downloaded or extracted runtimes
	// with no user content.
	for _, name := range []string{"ffmpeg", "platform-tools"} {
		dir := AppendPath(appDir, name)
		if DirExists(dir) {
			if err := os.RemoveAll(dir); err != nil {
				log.Printf("Could not remove %s: %v", dir, err)
				fail(name)
			} else {
				log.Printf("Removed %s", dir)
			}
		}
	}
	// Images moved aside inside virtual-camera by the previous installer or an
	// earlier update (the previous Inno Setup [UninstallDelete] removed the
	// same .old-* pattern). One still loaded by a streaming app stays.
	vcam := AppendPath(appDir, "virtual-camera")
	if entries, err := os.ReadDir(vcam); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasPrefix(e.Name(), "MirrPaneVirtualCamera.dll.old-") {
				continue
			}
			if err := os.Remove(AppendPath(vcam, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Printf("Left %s in place: %v", e.Name(), err)
			}
		}
	}
	// Legacy pre-merge layout: the receiver and its runtime lived under
	// backend\. Remove the release-owned files there and keep anything else.
	for _, rel := range []string{
		"backend/ffmpeg", "backend/airplayd.exe", "backend/COPYING", "backend/SHA256SUMS",
		"backend/avutil-61.dll", "backend/swresample-7.dll", "backend/swscale-10.dll", "backend/avcodec-63.dll",
	} {
		full := filepath.Join(appDir, filepath.FromSlash(rel))
		if DirExists(full) {
			if err := os.RemoveAll(full); err != nil {
				log.Printf("Could not remove %s: %v", full, err)
				fail(rel)
			}
		} else if !removeFileLogged(full, log) {
			fail(rel)
		}
	}
	if entries, err := os.ReadDir(AppendPath(appDir, "backend")); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".dll") {
				if !removeFileLogged(AppendPath(AppendPath(appDir, "backend"), e.Name()), log) {
					fail("backend/" + e.Name())
				}
			}
		}
	}
	for _, rel := range legacyReleaseFiles {
		if strings.EqualFold(rel, UninstallerName) || strings.EqualFold(rel, UninstallDataName) {
			continue // handled below with retries
		}
		full := filepath.Join(appDir, filepath.FromSlash(rel))
		if !removeFileLogged(full, log) {
			fail(rel)
		}
	}
	// The uninstall data, and the uninstaller when no original process waits
	// to remove itself. Retry briefly: a process that was just asked to exit
	// may still hold the executable.
	if !removeFileRetry(ManifestPath(appDir), 2*time.Second, log) {
		fail(UninstallDataName)
	}
	if !handoff {
		if !removeFileRetry(UninstallerPath(appDir), 5*time.Second, log) {
			fail(UninstallerName)
		}
	}

	if m != nil {
		dirs := append([]string(nil), m.Dirs...)
		sort.Slice(dirs, func(i, j int) bool { return pathDepth(dirs[i]) > pathDepth(dirs[j]) })
		for _, rel := range dirs {
			if ValidRelativePath(rel) {
				pruneDir(filepath.Join(appDir, filepath.FromSlash(rel)), log)
			}
		}
	}
	return failed
}

func pathDepth(rel string) int {
	return strings.Count(strings.ReplaceAll(rel, `\`, "/"), "/")
}

func finalPrune(appDir string, log *Logger) {
	for _, name := range []string{"virtual-camera", "obs-plugin", "ffmpeg", "platform-tools", "backend"} {
		pruneDir(AppendPath(appDir, name), log)
	}
	if entries, err := os.ReadDir(appDir); err == nil && len(entries) == 0 {
		if err := os.Remove(appDir); err == nil {
			log.Printf("Removed %s", appDir)
		}
	}
}

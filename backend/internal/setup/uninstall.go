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

	report(ProgressEvent{Stage: "close", Fraction: 0.05})
	if !CloseRunningMirrPane(appDir, log) {
		err := userErr(ErrKeyCloseFailed, "", "Setup could not close the running MirrPane (it may be busy finishing a recording). Close it and run Setup again.")
		log.Printf("error: %v", err)
		return err
	}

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
		return &UserError{Key: ErrKeyExtract, Msg: "Setup could not write the program files: " + err.Error(), Err: err}
	}

	// The new files are in place: the previous virtual camera image must not
	// be restored over the new DLL even if a later step fails. A locked image
	// stays until the apps using it exit.
	aside.PostInstall(log)

	// A previous Inno Setup install left its uninstaller messages file behind;
	// the new installer and uninstaller do not use it.
	_ = os.Remove(AppendPath(appDir, "unins000.msg"))

	if _, err := os.Stat(UninstallerPath(appDir)); err != nil {
		log.Printf("Uninstaller missing after extraction: %v", err)
		return &UserError{Key: ErrKeyUninstaller, Msg: "Setup could not install the uninstaller.", Err: err}
	}

	report(ProgressEvent{Stage: "post", Fraction: 0.92})
	sizeKB := uint64((totalBytes + 1023) / 1024)
	if sizeKB == 0 {
		sizeKB = 1
	}
	manifest := &Manifest{
		Version:    version,
		InstallDir: appDir,
		Files:      files,
		Dirs:       dirs,
		SizeKB:     sizeKB,
		Tasks:      opts.Tasks,
		Language:   lang,
	}
	if err := manifest.Write(ManifestPath(appDir)); err != nil {
		log.Printf("Could not write uninstall manifest: %v", err)
		return &UserError{Key: ErrKeyManifest, Msg: "Setup could not write the uninstall information: " + err.Error(), Err: err}
	}

	if err := CreateShortcuts(appDir, opts.HasTask("desktopicon"), log); err != nil {
		log.Printf("error: %v", err)
		return err
	}

	report(ProgressEvent{Stage: "registry", Fraction: 0.96})
	if err := WriteUninstallEntry(appDir, version, sizeKB, lang, log); err != nil {
		log.Printf("Could not write uninstall entry: %v", err)
		return &UserError{Key: ErrKeyRegistry, Msg: "Setup could not register the uninstaller: " + err.Error(), Err: err}
	}

	report(ProgressEvent{Stage: "done", Fraction: 1})
	log.Printf("Installation complete: %s", appDir)
	return nil
}

// legacyReleaseFiles are release-owned files at the install root. They are
// removed on uninstall even when no manifest exists (an install created by
// the previous Inno Setup installer upgraded in place).
var legacyReleaseFiles = []string{
	"MirrPane.exe",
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
// the executable lives in.
func Uninstall(appDir, version string, opts Options, deleteUserData bool, log *Logger, report UninstallProgressFunc) error {
	if report == nil {
		report = func(UninstallProgress) {}
	}
	appDir = NormalizeDir(appDir)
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
	if !CloseRunningMirrPane(appDir, log) {
		log.Printf("Some MirrPane processes at %s could not be closed; continuing the uninstall.", appDir)
	}

	report(UninstallProgress{Stage: "vcam", Fraction: 0.20})
	// Machine-wide virtual camera registration needs the app's elevated
	// helper; run it while the executable still exists. Best effort.
	RemoveMachineVirtualCamera(appDir, log)
	ReleaseVcamDllForUninstall(appDir, version, log)

	report(UninstallProgress{Stage: "files", Fraction: 0.35})
	removeInstalledFiles(appDir, manifest, log)

	report(UninstallProgress{Stage: "userdata", Fraction: 0.70})
	if deleteUserData {
		for _, name := range []string{"config", "logs", "screenshots"} {
			target := AppendPath(appDir, name)
			if err := os.RemoveAll(target); err != nil {
				log.Printf("Could not remove %s: %v", target, err)
			} else {
				log.Printf("Removed %s", target)
			}
		}
	}

	report(UninstallProgress{Stage: "registry", Fraction: 0.80})
	RemoveShortcuts(log)
	DeleteRunValue(log)
	DeleteVcamUserKeys(log)

	report(UninstallProgress{Stage: "prune", Fraction: 0.90})
	finalPrune(appDir, log)

	// The Add/Remove Programs entry is removed last: once it is gone the
	// uninstall is complete, which the smoke test and Windows Settings use as
	// the completion signal.
	DeleteUninstallEntry(log)

	report(UninstallProgress{Stage: "done", Fraction: 1})
	log.Printf("Uninstall complete.")
	return nil
}

func removeInstalledFiles(appDir string, m *Manifest, log *Logger) {
	if m != nil {
		for _, rel := range m.Files {
			if !ValidRelativePath(rel) {
				log.Printf("Ignoring unsafe manifest entry %q", rel)
				continue
			}
			target := filepath.Join(appDir, filepath.FromSlash(rel))
			if strings.EqualFold(path.Clean(strings.ReplaceAll(rel, `\`, "/")), UninstallerName) {
				removeFileRetry(target, 5*time.Second, log)
			} else {
				removeFileLogged(target, log)
			}
		}
	}
	// Release-managed folders that only hold downloaded or bundled files.
	for _, name := range []string{"ffmpeg", "platform-tools", "obs-plugin"} {
		dir := AppendPath(appDir, name)
		if DirExists(dir) {
			if err := os.RemoveAll(dir); err != nil {
				log.Printf("Could not remove %s: %v", dir, err)
			} else {
				log.Printf("Removed %s", dir)
			}
		}
	}
	// The virtual camera folder: ReleaseVcamDllForUninstall moved the live DLL
	// aside or deleted it; remove every remaining file that is not locked. A
	// locked .old-uninstall-* image stays until the apps using it exit.
	vcam := AppendPath(appDir, "virtual-camera")
	if entries, err := os.ReadDir(vcam); err == nil {
		for _, e := range entries {
			full := AppendPath(vcam, e.Name())
			if e.IsDir() {
				_ = os.RemoveAll(full)
				continue
			}
			if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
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
			_ = os.RemoveAll(full)
		} else {
			removeFileLogged(full, log)
		}
	}
	if entries, err := os.ReadDir(AppendPath(appDir, "backend")); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".dll") {
				removeFileLogged(AppendPath(AppendPath(appDir, "backend"), e.Name()), log)
			}
		}
	}
	for _, rel := range legacyReleaseFiles {
		full := filepath.Join(appDir, filepath.FromSlash(rel))
		if strings.EqualFold(rel, UninstallerName) {
			continue // removed with a retry below
		}
		removeFileLogged(full, log)
	}
	// The uninstall data and uninstaller. The original unins000.exe process
	// exits just after spawning this temp copy, so give it a moment.
	removeFileRetry(ManifestPath(appDir), 2*time.Second, log)
	removeFileRetry(UninstallerPath(appDir), 5*time.Second, log)

	if m != nil {
		dirs := append([]string(nil), m.Dirs...)
		sort.Slice(dirs, func(i, j int) bool { return pathDepth(dirs[i]) > pathDepth(dirs[j]) })
		for _, rel := range dirs {
			if ValidRelativePath(rel) {
				pruneDir(filepath.Join(appDir, filepath.FromSlash(rel)), log)
			}
		}
	}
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

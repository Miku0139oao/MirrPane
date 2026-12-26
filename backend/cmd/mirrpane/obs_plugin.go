package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// OBS loads per-user plugins on Windows from
// %ProgramData%\obs-studio\plugins\<module>\bin\64bit\<module>.dll (libobs
// resolves the folder through CSIDL_COMMON_APPDATA; %APPDATA% is not scanned).
// Release archives ship the plugin as obs-plugin\MirrPaneOBS.dll next to
// MirrPane.exe, and the OBS card in the settings installs it there with one
// click. (Portable OBS installs ignore the per-user folder; there the DLL goes
// into the portable copy's obs-plugins\64bit folder.)
const obsPluginModule = "MirrPaneOBS"

type obsPluginState int

const (
	obsPluginBundledMissing obsPluginState = iota
	// obsPluginIncompatible means the bundled DLL exists but was built for
	// another shared-memory protocol (or carries no protocol identity).
	obsPluginIncompatible
	obsPluginNotInstalled
	obsPluginInstalled
	obsPluginOutdated
)

// obsPluginBundledPath is the plugin DLL shipped with this build.
func (a *mirrpaneApp) obsPluginBundledPath() string {
	return filepath.Join(a.installDir, "obs-plugin", obsPluginModule+".dll")
}

// obsPluginInstallPath is where OBS loads the per-user plugin from. Standard
// users may create folders under ProgramData, so no elevation is needed.
func obsPluginInstallPath() (string, error) {
	dir := os.Getenv("ProgramData")
	if dir == "" {
		return "", errors.New(tr("找不到 ProgramData 目錄"))
	}
	return filepath.Join(dir, "obs-studio", "plugins", obsPluginModule, "bin", "64bit", obsPluginModule+".dll"), nil
}

// detectOBSPluginState compares the bundled DLL with the installed one.
func detectOBSPluginState(bundled string) obsPluginState {
	bundledBytes, err := os.ReadFile(bundled)
	if err != nil {
		return obsPluginBundledMissing
	}
	if err := checkNativeDLL(bundled, tr("隨附的 OBS 外掛")); err != nil {
		return obsPluginIncompatible
	}
	installed, err := obsPluginInstallPath()
	if err != nil {
		return obsPluginNotInstalled
	}
	installedBytes, err := os.ReadFile(installed)
	if err != nil {
		return obsPluginNotInstalled
	}
	if bytes.Equal(bundledBytes, installedBytes) {
		return obsPluginInstalled
	}
	return obsPluginOutdated
}

// obsPluginSignature identifies the bundled and installed plugin files by
// metadata (existence, size and modification time) without reading them.
type obsPluginSignature struct {
	bundled, installed fileStamp
}

type fileStamp struct {
	exists bool
	size   int64
	mod    time.Time
}

func stampOf(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{exists: true, size: info.Size(), mod: info.ModTime()}
}

func obsPluginSignatureOf(bundled string) obsPluginSignature {
	sig := obsPluginSignature{bundled: stampOf(bundled)}
	if installed, err := obsPluginInstallPath(); err == nil {
		sig.installed = stampOf(installed)
	}
	return sig
}

// obsPluginStatus caches the installed-plugin check for a second: the settings
// view runs every frame and reading both DLLs each time is wasteful. The
// cached verdict is revalidated once a second by file metadata only; the DLLs
// are read again only when their size or modification time changed, so an
// install or a new build is still noticed within a second.
func (a *mirrpaneApp) obsPluginStatus() obsPluginState {
	now := time.Now()
	if now.Before(a.obsPluginStatusAt) {
		return a.obsPluginStatusCache
	}
	a.obsPluginStatusAt = now.Add(time.Second)
	bundled := a.obsPluginBundledPath()
	sig := obsPluginSignatureOf(bundled)
	if a.obsPluginStatusValid && sig == a.obsPluginStatusSig {
		return a.obsPluginStatusCache
	}
	a.obsPluginStatusCache = detectOBSPluginState(bundled)
	a.obsPluginStatusSig = sig
	a.obsPluginStatusValid = true
	return a.obsPluginStatusCache
}

func (a *mirrpaneApp) invalidateOBSPluginStatus() {
	a.obsPluginStatusAt = time.Time{}
	a.obsPluginStatusValid = false
}

// installOBSPlugin copies the bundled plugin DLL into the per-user OBS plugins
// folder, creating it if needed. OBS must be closed when the plugin is already
// loaded, because the running process locks the DLL.
func installOBSPlugin(bundled string) error {
	data, err := os.ReadFile(bundled)
	if err != nil {
		return fmt.Errorf(tr("找不到隨附的外掛檔：%w"), err)
	}
	if err := checkNativeDLL(bundled, tr("隨附的 OBS 外掛")); err != nil {
		return err
	}
	target, err := obsPluginInstallPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	// Write beside the target and rename over it, so a failed copy never
	// leaves a truncated DLL behind.
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		// A running OBS locks the DLL, but so does a copy installed by an
		// elevated run or another Windows account (its owner keeps the file
		// read-only for this user). Name the file so the second case is
		// actionable instead of just blaming OBS.
		return fmt.Errorf(tr("請先關閉 OBS 再試一次；若仍失敗，請手動刪除 %s 後重試（%v）"), target, err)
	}
	return nil
}

// removeOBSPlugin deletes the installed plugin DLL and the now-empty folders
// it created, leaving the rest of OBS's plugins folder untouched. A running
// OBS keeps the DLL locked and gets an actionable error.
func removeOBSPlugin() error {
	target, err := obsPluginInstallPath()
	if err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf(tr("請先關閉 OBS 再試一次（%v）"), err)
	}
	for dir := filepath.Dir(target); dir != ""; dir = filepath.Dir(dir) {
		base := filepath.Base(dir)
		if base == obsPluginModule {
			_ = os.Remove(dir)
			break
		}
		if base == "64bit" || base == "bin" {
			_ = os.Remove(dir)
			continue
		}
		break
	}
	return nil
}

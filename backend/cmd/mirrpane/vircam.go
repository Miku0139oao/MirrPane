package main

import (
	"path/filepath"
	"time"
)

// Virtual camera states reported by the settings card. The DirectShow filter
// (virtual-camera\src\mirrpane_vircam.cpp) is registered per user under
// HKCU\Software\Classes; installVirtualCamera points its InprocServer32 at the
// bundled DLL next to MirrPane.exe, so no copy or elevation is needed.
type vircamState int

const (
	vircamBundledMissing vircamState = iota
	vircamNotInstalled
	vircamInstalled
	vircamOutdated
)

// vircamDefaultClasses is the per-user class root the installer writes.
// Tests point mirrpaneApp.vircamClassesPath at a scratch key instead.
const vircamDefaultClasses = `Software\Classes`

// vircamStatusSignature identifies the bundled DLL, the registered DLL path,
// both files' metadata and the registered values (name, ThreadingModel,
// Instance CLSID/FriendlyName/FilterData) so the cached verdict is rechecked
// when any of them changes.
type vircamStatusSignature struct {
	bundled     fileStamp
	installed   string
	instStamp   fileStamp
	hasInstance bool
	values      string
}

// vircamBundledPath is the filter DLL shipped with this build.
func (a *mirrpaneApp) vircamBundledPath() string {
	return filepath.Join(a.installDir, "virtual-camera", "MirrPaneVirtualCamera.dll")
}

func (a *mirrpaneApp) vircamClasses() string {
	if a.vircamClassesPath != "" {
		return a.vircamClassesPath
	}
	return vircamDefaultClasses
}

// vircamStatus caches the installed virtual camera check for a second, like
// obsPluginStatus: the settings view calls it every frame, and the cached
// verdict is revalidated by file metadata, the registered DLL path and the
// registered values only.
func (a *mirrpaneApp) vircamStatus() vircamState {
	now := time.Now()
	if now.Before(a.vircamStatusAt) {
		return a.vircamStatusCache
	}
	a.vircamStatusAt = now.Add(time.Second)
	bundled := a.vircamBundledPath()
	classes := a.vircamClasses()
	sig := vircamSignatureOf(bundled, classes)
	if a.vircamStatusValid && sig == a.vircamStatusSig {
		return a.vircamStatusCache
	}
	a.vircamStatusCache, a.vircamRegisteredCache = detectVircam(bundled, classes)
	a.vircamStatusSig = sig
	a.vircamStatusValid = true
	return a.vircamStatusCache
}

func (a *mirrpaneApp) invalidateVircamStatus() {
	a.vircamStatusAt = time.Time{}
	a.vircamStatusValid = false
}

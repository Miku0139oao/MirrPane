package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed"
)

// Virtual camera states reported by the settings card. The DirectShow filter
// (virtual-camera\src\mirrpane_vircam.cpp) is registered under the class root
// (HKCU or HKLM \Software\Classes); installVirtualCamera points its
// InprocServer32 at the bundled DLL next to MirrPane.exe, so no copy is needed.
// Apps that do not read the per-user class root (抖音直播伴侶) only see the
// machine-wide HKLM registration, so installing prefers that one and needs
// administrator rights.
type vircamState int

const (
	vircamBundledMissing vircamState = iota
	// vircamBundledIncompatible means the bundled DLL exists but was built for
	// another shared-memory protocol (or carries no protocol identity): the
	// filter could never match the section header, so it is refused up front.
	vircamBundledIncompatible
	vircamNotInstalled
	vircamInstalled
	vircamOutdated
)

// vircamDefaultClasses is the class root under HKCU and HKLM that DirectShow
// device registrations live in. Tests point mirrpaneApp.vircamClassesPath and
// vircamMachineClassesPath at scratch keys instead.
const vircamDefaultClasses = `Software\Classes`

// Hidden helper modes: MirrPane re-executes itself with one of these as the
// first argument through the UAC prompt to write or remove the machine-wide
// (HKLM) registration.
const (
	vircamHelperInstallArg = "--mirrpane-vircam-install"
	vircamHelperRemoveArg  = "--mirrpane-vircam-remove"
)

// errVircamCancelled reports that the user declined the administrator prompt;
// the install flow falls back to the per-user registration where that is safe.
var errVircamCancelled error = translatedError{"已取消系統管理員授權"}

// vircamDetection is the verdict of detectVircam.
type vircamDetection struct {
	state       vircamState
	registered  bool // any key exists under either root (the card offers 移除)
	machineWide bool // a machine-wide (HKLM) registration exists
}

// vircamRootSignature identifies one registration root's values so the cached
// verdict is rechecked when the keys change outside the app.
type vircamRootSignature struct {
	installed   string
	instStamp   fileStamp
	hasInstance bool
	values      string
}

// vircamStatusSignature identifies the bundled DLL and both registration
// roots' DLL paths, file metadata and registered values (name, ThreadingModel,
// Instance CLSID/FriendlyName/FilterData) so the cached verdict is rechecked
// when any of them changes.
type vircamStatusSignature struct {
	bundled fileStamp
	user    vircamRootSignature
	machine vircamRootSignature
}

// vircamBundledPath is the filter DLL shipped with this build.
func (a *mirrpaneApp) vircamBundledPath() string {
	return filepath.Join(a.installDir, "virtual-camera", "MirrPaneVirtualCamera.dll")
}

// cleanupStaleVirtualCameraImages removes virtual camera DLL images that the
// installer moved aside during an update while another application (a
// browser, Discord, OBS) had the filter loaded. Such a process keeps the
// renamed image locked until it exits, so removal fails quietly and is
// retried on every launch. If the live DLL is missing, an update was
// interrupted after moving the old image aside and before copying the new
// one: put a saved image back so the registered camera keeps working.
func cleanupStaleVirtualCameraImages(installDir string) {
	dir := filepath.Join(installDir, "virtual-camera")
	live := filepath.Join(dir, "MirrPaneVirtualCamera.dll")
	matches, err := filepath.Glob(filepath.Join(dir, "MirrPaneVirtualCamera.dll.old-*"))
	if err != nil || len(matches) == 0 {
		return
	}
	stale := matches[:0]
	for _, path := range matches {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			stale = append(stale, path)
		}
	}
	if len(stale) == 0 {
		return
	}
	if _, err := os.Stat(live); os.IsNotExist(err) {
		for i, path := range stale {
			if os.Rename(path, live) == nil {
				stale = append(stale[:i], stale[i+1:]...)
				break
			}
		}
	}
	for _, path := range stale {
		_ = os.Remove(path)
	}
}

// vircamRoots returns the per-user and machine-wide registration roots, with
// the test overrides applied.
func (a *mirrpaneApp) vircamRoots() (user, machine vircamRoot) {
	return vircamUserRoot(a.vircamClassesPath), vircamMachineRoot(a.vircamMachineClassesPath)
}

// checkNativeDLL verifies that a bundled native component (the OBS plugin or
// the virtual camera filter) was built for the shared-memory protocol this
// executable speaks. The DLLs export their protocol identity as data symbols
// (obs-plugin/src/mirrpane_shm.c), which obsfeed.InspectDLL reads from the PE
// export table without loading the DLL. An old component next to a new
// executable would otherwise fail every header check and silently show nothing.
func checkNativeDLL(path, what string) error {
	info, err := obsfeed.InspectDLL(path)
	if err != nil {
		return fmt.Errorf(tr("%s與本程式版本不相容（讀不到共享記憶體協定版本：%v）"), what, err)
	}
	if info.Magic != obsfeed.Magic || info.Protocol != obsfeed.Version {
		return fmt.Errorf(tr("%s與本程式版本不相容（元件為協定 v%d，本程式需要 v%d；請重新安裝或更新鏡屏）"),
			what, info.Protocol, obsfeed.Version)
	}
	return nil
}

// vircamBundledDLL checks the bundled filter DLL and returns its absolute
// path. Both the app and the elevated helper refuse to register a missing,
// empty or protocol-incompatible file.
func vircamBundledDLL(bundled string) (string, error) {
	info, err := os.Stat(bundled)
	if err != nil {
		return "", fmt.Errorf(tr("找不到隨附的虛擬攝影機檔案：%w"), err)
	}
	if info.IsDir() || info.Size() == 0 {
		return "", errors.New(tr("隨附的虛擬攝影機檔案是空的"))
	}
	if err := checkNativeDLL(bundled, tr("隨附的虛擬攝影機元件")); err != nil {
		return "", err
	}
	return filepath.Abs(bundled)
}

// vircamStatus caches the installed virtual camera check for a second, like
// obsPluginStatus: the settings view calls it every frame, and the cached
// verdict is revalidated by file metadata, the registered DLL paths and the
// registered values only.
func (a *mirrpaneApp) vircamStatus() vircamState {
	now := time.Now()
	if now.Before(a.vircamStatusAt) {
		return a.vircamStatusCache
	}
	a.vircamStatusAt = now.Add(time.Second)
	bundled := a.vircamBundledPath()
	user, machine := a.vircamRoots()
	sig := vircamSignatureOf(bundled, user, machine)
	if a.vircamStatusValid && sig == a.vircamStatusSig {
		return a.vircamStatusCache
	}
	det := detectVircam(bundled, user, machine)
	a.vircamDetectCache = det
	a.vircamStatusCache = det.state
	a.vircamStatusSig = sig
	a.vircamStatusValid = true
	return a.vircamStatusCache
}

func (a *mirrpaneApp) invalidateVircamStatus() {
	a.vircamStatusAt = time.Time{}
	a.vircamStatusValid = false
}

// vircamElevateFn returns the function that performs the machine-wide
// registration or removal with administrator rights. Tests replace
// mirrpaneApp.vircamElevate so no UAC prompt appears.
func (a *mirrpaneApp) vircamElevateFn() func(machineInstall bool, dll string) error {
	if a.vircamElevate != nil {
		return a.vircamElevate
	}
	return vircamRunElevated
}

// startVircamInstall runs from the card's install, update, reinstall or
// 安裝到全系統 button. It registers the bundled DLL machine-wide through the
// UAC prompt; when the user declines and no machine-wide registration exists
// yet, it falls back to the per-user registration so apps running as the user
// (Discord, browsers) can still use the camera. The toast is delivered through
// pendingToast when the operation finishes.
func (a *mirrpaneApp) startVircamInstall() {
	if a.vircamBusy {
		return
	}
	bundled := a.vircamBundledPath()
	user, machine := a.vircamRoots()
	machineWide := a.vircamDetectCache.machineWide
	elevate := a.vircamElevateFn()
	a.vircamBusy = true
	go func() {
		msg := vircamInstallWorker(bundled, user, machine, machineWide, elevate)
		a.dispatchUI(func() {
			a.vircamBusy = false
			a.invalidateVircamStatus()
			a.pendingToast = msg
		})
	}()
}

// vircamInstallWorker performs the install off the UI thread. machineWide is
// whether a machine-wide registration already exists: changing one always
// needs the elevated helper, while a fresh install or per-user registration
// falls back to the per-user keys when elevation is declined or unavailable.
func vircamInstallWorker(bundled string, user, machine vircamRoot, machineWide bool, elevate func(bool, string) error) string {
	dllPath, err := vircamBundledDLL(bundled)
	if err != nil {
		return tr("虛擬攝影機安裝失敗：") + err.Error()
	}
	err = elevate(true, dllPath)
	if err == nil {
		// The per-user keys shadow the machine-wide ones in the merged class
		// view. The helper only writes HKLM (it may run as another account), so
		// the signed-in user's keys are dropped here.
		_ = removeVirtualCamera(user)
		vircamNotifyDeviceChange()
		return tr("已安裝虛擬攝影機（全系統），請在直播或視訊應用程式的攝影機來源選擇「鏡屏 MirrPane」")
	}
	if machineWide {
		if errors.Is(err, errVircamCancelled) {
			return tr("需要系統管理員權限才能變更全系統的虛擬攝影機")
		}
		return tr("虛擬攝影機安裝失敗：") + err.Error()
	}
	if perr := installVirtualCamera(bundled, user); perr != nil {
		return tr("虛擬攝影機安裝失敗：") + perr.Error()
	}
	vircamNotifyDeviceChange()
	if errors.Is(err, errVircamCancelled) {
		return tr("已安裝虛擬攝影機（僅目前使用者）；抖音直播伴侶等以系統管理員身分執行的程式需要按「安裝到全系統」")
	}
	return tr("已安裝虛擬攝影機（僅目前使用者）；無法取得系統管理員權限，抖音直播伴侶等程式可能看不到")
}

// startVircamRemove runs from the card's 移除 button. The removal (including
// the device-change broadcast, which can wait for a busy window) runs on a
// worker so the UI thread never blocks; the result arrives through
// pendingToast either way.
func (a *mirrpaneApp) startVircamRemove() {
	if a.vircamBusy {
		return
	}
	user, _ := a.vircamRoots()
	machineWide := a.vircamDetectCache.machineWide
	elevate := a.vircamElevateFn()
	a.vircamBusy = true
	go func() {
		msg := tr("已移除虛擬攝影機「鏡屏 MirrPane」")
		if !machineWide {
			if err := removeVirtualCamera(user); err != nil {
				msg = tr("移除虛擬攝影機失敗：") + err.Error()
			} else {
				vircamNotifyDeviceChange()
			}
		} else {
			err := elevate(false, "")
			switch {
			case err == nil:
				_ = removeVirtualCamera(user)
				vircamNotifyDeviceChange()
			case errors.Is(err, errVircamCancelled):
				msg = tr("已取消移除虛擬攝影機")
			default:
				msg = tr("移除虛擬攝影機失敗：") + err.Error()
			}
		}
		a.dispatchUI(func() {
			a.vircamBusy = false
			a.invalidateVircamStatus()
			a.pendingToast = msg
		})
	}()
}

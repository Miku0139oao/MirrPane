//go:build windows

package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// The DirectShow video input device registration. The CLSID, friendly name and
// FilterData bytes must match virtual-camera\src\mirrpane_vircam.cpp, whose
// DllRegisterServer writes the same keys.
const (
	vircamModule        = "MirrPaneVirtualCamera"
	vircamFriendlyName  = "鏡屏 MirrPane"
	vircamCLSID         = "{7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57}"
	vircamCategoryCLSID = "{860BB310-5D01-11d0-BD3B-00A0C911CE86}" // CLSID_VideoInputDeviceCategory
)

// vircamFilterData is the 88-byte FilterData blob of OBS Virtual Camera's
// device registration: a description of the filter's single pin and its
// format type that some capture apps read from the device's Instance key.
var vircamFilterData = []byte{
	0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x20, 0x00, 0x01, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x30, 0x70, 0x69, 0x33, 0x08, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x30, 0x74, 0x79, 0x33, 0x00, 0x00, 0x00, 0x00,
	0x38, 0x00, 0x00, 0x00, 0x48, 0x00, 0x00, 0x00, 0x76, 0x69, 0x64, 0x73,
	0x00, 0x00, 0x10, 0x00, 0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71,
	0x4E, 0x56, 0x31, 0x32, 0x00, 0x00, 0x10, 0x00, 0x80, 0x00, 0x00, 0xAA,
	0x00, 0x38, 0x9B, 0x71,
}

// errVircamNotModule reports a bundled path whose file name is not the filter
// module, which the elevated helper refuses to register.
var errVircamNotModule error = translatedError{"不是虛擬攝影機元件"}

// vircamRoot is one class-registration root: HKCU\Software\Classes (per-user)
// or HKLM\Software\Classes (machine-wide). Tests point the roots at scratch
// HKCU keys through mirrpaneApp.vircamClassesPath and
// vircamMachineClassesPath.
//
// machine marks the machine-wide root: its InprocServer32 must point at the
// machine-readable ProgramData copy of the filter DLL, never at a path inside
// a user profile, because every account loads the DLL from that path.
type vircamRoot struct {
	hive    registry.Key
	path    string
	machine bool
}

// vircamUserRoot is the per-user class root; classes overrides it in tests.
func vircamUserRoot(classes string) vircamRoot {
	if classes == "" {
		classes = vircamDefaultClasses
	}
	return vircamRoot{hive: registry.CURRENT_USER, path: classes}
}

// vircamMachineRoot is the machine-wide class root; classes overrides it in
// tests (a scratch HKCU key, so the tests need no administrator rights).
func vircamMachineRoot(classes string) vircamRoot {
	if classes != "" {
		return vircamRoot{hive: registry.CURRENT_USER, path: classes, machine: true}
	}
	return vircamRoot{hive: registry.LOCAL_MACHINE, path: vircamDefaultClasses, machine: true}
}

// vircamMachineInstallPath is the machine-wide copy of the filter DLL:
// %ProgramData%\MirrPane\virtual-camera\MirrPaneVirtualCamera.dll. The
// elevated helper copies the bundled DLL there and registers HKLM against this
// path, so the camera stays usable for every account and survives a user
// moving or removing their own per-user installation folder.
func vircamMachineInstallPath() (string, error) {
	dir := strings.TrimSpace(os.Getenv("ProgramData"))
	if dir == "" {
		return "", errors.New(tr("找不到 ProgramData 目錄"))
	}
	return filepath.Join(dir, "MirrPane", "virtual-camera", vircamModule+".dll"), nil
}

// vircamExpectedDLL is the DLL path a registration root should point at: the
// bundled DLL for the per-user root, the machine-readable ProgramData copy for
// the machine-wide root.
func vircamExpectedDLL(bundled string, root vircamRoot) (string, error) {
	if !root.machine {
		return bundled, nil
	}
	return vircamMachineInstallPath()
}

func vircamCLSIDPath(root vircamRoot) string {
	return root.path + `\CLSID\` + vircamCLSID
}

func vircamInstancePath(root vircamRoot) string {
	return root.path + `\CLSID\` + vircamCategoryCLSID + `\Instance\` + vircamCLSID
}

// vircamReadString reads a non-empty string value; ok is false when the key
// or value is missing or empty.
func vircamReadString(root vircamRoot, path, value string) (string, bool) {
	k, err := registry.OpenKey(root.hive, path, registry.QUERY_VALUE)
	if err != nil {
		return "", false
	}
	defer k.Close()
	v, _, err := k.GetStringValue(value)
	if err != nil || v == "" {
		return "", false
	}
	return v, true
}

// vircamRegisteredDLL returns the DLL path in our InprocServer32 key.
func vircamRegisteredDLL(root vircamRoot) (string, bool) {
	return vircamReadString(root, vircamCLSIDPath(root)+`\InprocServer32`, "")
}

// vircamInstancePresent reports whether the device's Instance key under the
// video input device category exists, which is what makes the filter
// enumerable as a camera.
func vircamInstancePresent(root vircamRoot) bool {
	k, err := registry.OpenKey(root.hive, vircamInstancePath(root), registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	k.Close()
	return true
}

// vircamRegistrationComplete reports whether every value the app and the
// filter's DllRegisterServer write is present and still matches what the
// current build expects: the class name, InprocServer32 ThreadingModel, and
// the device Instance key's CLSID, FriendlyName and FilterData. A key left
// behind by a failed or partial install, or one written by an older build
// with different values, fails this check and is reported as outdated so the
// card offers to write every key again.
func vircamRegistrationComplete(root vircamRoot) bool {
	clsidPath := vircamCLSIDPath(root)
	if name, ok := vircamReadString(root, clsidPath, ""); !ok || name != vircamFriendlyName {
		return false
	}
	if tm, ok := vircamReadString(root, clsidPath+`\InprocServer32`, "ThreadingModel"); !ok || tm != "Both" {
		return false
	}
	instance := vircamInstancePath(root)
	if id, ok := vircamReadString(root, instance, "CLSID"); !ok || !strings.EqualFold(id, vircamCLSID) {
		return false
	}
	if name, ok := vircamReadString(root, instance, "FriendlyName"); !ok || name != vircamFriendlyName {
		return false
	}
	k, err := registry.OpenKey(root.hive, instance, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	data, _, err := k.GetBinaryValue("FilterData")
	k.Close()
	return err == nil && bytes.Equal(data, vircamFilterData)
}

// vircamRegistrationFingerprint is a compact string of the registered values,
// part of the status cache signature so a change made outside the app (or a
// partial write) re-runs detection.
func vircamRegistrationFingerprint(root vircamRoot) string {
	clsidPath := vircamCLSIDPath(root)
	instance := vircamInstancePath(root)
	name, _ := vircamReadString(root, clsidPath, "")
	tm, _ := vircamReadString(root, clsidPath+`\InprocServer32`, "ThreadingModel")
	id, _ := vircamReadString(root, instance, "CLSID")
	iname, _ := vircamReadString(root, instance, "FriendlyName")
	var data []byte
	if k, err := registry.OpenKey(root.hive, instance, registry.QUERY_VALUE); err == nil {
		data, _, _ = k.GetBinaryValue("FilterData")
		k.Close()
	}
	return fmt.Sprintf("%s|%s|%s|%s|%x", name, tm, id, iname, data)
}

func vircamRootSignatureOf(root vircamRoot) vircamRootSignature {
	sig := vircamRootSignature{hasInstance: vircamInstancePresent(root)}
	if dllPath, ok := vircamRegisteredDLL(root); ok {
		sig.installed = dllPath
		sig.instStamp = stampOf(dllPath)
	}
	sig.values = vircamRegistrationFingerprint(root)
	return sig
}

func vircamSignatureOf(bundled string, user, machine vircamRoot) vircamStatusSignature {
	return vircamStatusSignature{
		bundled: stampOf(bundled),
		user:    vircamRootSignatureOf(user),
		machine: vircamRootSignatureOf(machine),
	}
}

// vircamSamePath reports whether two DLL paths name the same location,
// ignoring case and lexical differences (Windows paths).
func vircamSamePath(a, b string) bool {
	aa, err := filepath.Abs(a)
	if err != nil {
		return false
	}
	bb, err := filepath.Abs(b)
	if err != nil {
		return false
	}
	return strings.EqualFold(filepath.Clean(aa), filepath.Clean(bb))
}

// vircamScopeState evaluates one registration root without checking the DLL's
// protocol (detectVircam does that once): not installed when neither key
// exists, outdated when the keys are incomplete, point at the wrong DLL, carry
// values this build does not write, or — for the machine-wide root — the
// ProgramData copy is missing or differs from the bundled DLL (an app update),
// and installed otherwise.
func vircamScopeState(bundled string, root vircamRoot) vircamState {
	dllPath, hasDLL := vircamRegisteredDLL(root)
	hasInstance := vircamInstancePresent(root)
	if !hasDLL && !hasInstance {
		return vircamNotInstalled
	}
	if !hasDLL || !hasInstance {
		// Half-registered (one of the two keys is missing): offer the
		// install/update button, which writes every key again.
		return vircamOutdated
	}
	expected, err := vircamExpectedDLL(bundled, root)
	if err != nil || !vircamSamePath(dllPath, expected) {
		// Another path (for example an older portable folder, or a legacy
		// machine registration pointing into a user's install folder): offer
		// 更新 even when the DLL bytes happen to match, so the registration
		// points at this build's target.
		return vircamOutdated
	}
	if root.machine && !vircamMachineCopyCurrent(expected, bundled) {
		// The ProgramData copy is missing or stale relative to the bundled DLL
		// (for example after an app update): the machine registration must be
		// refreshed by the elevated helper.
		return vircamOutdated
	}
	if !vircamRegistrationComplete(root) {
		// Keys exist at the right path but a value is missing or differs from
		// what this build writes (a partial install, or a registration from
		// an older build): offer 更新 to write every key again.
		return vircamOutdated
	}
	return vircamInstalled
}

// vircamMachineCopyCurrent reports whether the ProgramData copy still carries
// exactly the bundled DLL's bytes. The copy is small (a few hundred KiB), and
// detection is cached by file metadata, so the comparison only runs when the
// signature changed.
func vircamMachineCopyCurrent(copyPath, bundled string) bool {
	copyInfo, err := os.Stat(copyPath)
	if err != nil || !copyInfo.Mode().IsRegular() || copyInfo.Size() == 0 {
		return false
	}
	bundledInfo, err := os.Stat(bundled)
	if err != nil || !bundledInfo.Mode().IsRegular() || bundledInfo.Size() != copyInfo.Size() {
		return false
	}
	copyData, err := os.ReadFile(copyPath)
	if err != nil {
		return false
	}
	bundledData, err := os.ReadFile(bundled)
	if err != nil {
		return false
	}
	return bytes.Equal(copyData, bundledData)
}

// detectVircam inspects the bundled DLL and both registration roots. The
// merged HKCR view resolves the class from HKCU before HKLM and merges the
// category Instance keys, so an existing per-user registration is the
// effective one; otherwise the machine-wide one is. machineWide reports
// whether a machine-wide registration exists, which decides whether changing
// or removing the registration needs the elevated helper. registered is true
// whenever any key exists under either root, even without a bundled DLL, so
// the settings card can still offer 移除.
func detectVircam(bundled string, user, machine vircamRoot) vircamDetection {
	userState := vircamScopeState(bundled, user)
	machineState := vircamScopeState(bundled, machine)
	det := vircamDetection{
		registered:  userState != vircamNotInstalled || machineState != vircamNotInstalled,
		machineWide: machineState != vircamNotInstalled,
	}
	if _, err := os.Stat(bundled); err != nil {
		det.state = vircamBundledMissing
		return det
	}
	if err := checkNativeDLL(bundled, tr("隨附的虛擬攝影機元件")); err != nil {
		// A component built for another protocol could never match the section
		// header: report it as incompatible instead of offering an install
		// that would register a filter which silently shows nothing.
		det.state = vircamBundledIncompatible
		return det
	}
	if userState != vircamNotInstalled {
		det.state = userState
		return det
	}
	det.state = machineState
	return det
}

func detectVircamState(bundled string, user, machine vircamRoot) vircamState {
	return detectVircam(bundled, user, machine).state
}

// installVirtualCamera registers the bundled filter DLL for the current user
// under HKCU\Software\Classes (appears as "鏡屏 MirrPane" in capture apps that
// read the per-user class root). The InprocServer32 path points at the bundled
// DLL itself.
func installVirtualCamera(bundled string, user vircamRoot) error {
	dllPath, err := vircamBundledDLL(bundled)
	if err != nil {
		return err
	}
	wasInstalled := vircamScopeState(bundled, user) == vircamInstalled
	if err := writeVirtualCameraKeys(user, dllPath); err != nil {
		// Never leave a half-written registration behind: a partial install
		// would otherwise show up as "update available" rather than as a
		// failed install. A previously complete registration is kept as-is
		// (detection reports any incomplete update as outdated again).
		if !wasInstalled {
			_ = removeVirtualCamera(user)
		}
		return err
	}
	return nil
}

// installVirtualCameraMachine writes the machine-wide registration under
// HKLM\Software\Classes. It runs inside the elevated helper process (see
// vircamMachineHelperMain), so it only touches HKLM and ProgramData: the
// signed-in user's per-user keys are removed by the calling process
// afterwards, because the helper may run as a different administrator account.
//
// The bundled DLL is copied to %ProgramData%\MirrPane\virtual-camera first and
// HKLM is registered against that machine-readable copy, never against the
// bundled path inside a user's installation folder (which other accounts
// cannot rely on and which disappears when that user uninstalls or moves it).
func installVirtualCameraMachine(bundled string, machine vircamRoot) error {
	// The helper runs with administrator rights on a path taken from its
	// command line; only ever register the filter module itself. The name is
	// checked before the file is read.
	if !strings.EqualFold(filepath.Base(bundled), vircamModule+".dll") {
		return fmt.Errorf(tr("%w：%s"), errVircamNotModule, filepath.Base(bundled))
	}
	dllPath, err := vircamBundledDLL(bundled)
	if err != nil {
		return err
	}
	target, err := vircamMachineInstallPath()
	if err != nil {
		return err
	}
	wasInstalled := vircamScopeState(bundled, machine) == vircamInstalled
	if err := vircamInstallMachineCopy(dllPath, target); err != nil {
		if !wasInstalled {
			_ = removeVirtualCamera(machine)
		}
		return err
	}
	if err := writeVirtualCameraKeys(machine, target); err != nil {
		if !wasInstalled {
			_ = removeVirtualCamera(machine)
		}
		return err
	}
	return nil
}

// vircamInstallMachineCopy replaces target with a copy of bundled. The data
// is written to a temporary file in the same folder, granted read access for
// BUILTIN\Users (0x1200A9 = read + execute) before it is published, and
// renamed into place; the folder is given the matching inheritable DACL. A copy
// that a running application still has loaded is moved aside so the new file
// can take the registered path (Windows allows renaming a loaded image).
func vircamInstallMachineCopy(bundled, target string) error {
	data, err := os.ReadFile(bundled)
	if err != nil {
		return fmt.Errorf(tr("讀取虛擬攝影機元件失敗：%w"), err)
	}
	// %ProgramData% lets every user create folders, so MirrPane may already
	// exist and belong to a standard user, who could then replace what other
	// accounts load. Secure the parent first: from then on nobody else can
	// swap the folder inside it.
	dir := filepath.Dir(target)
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.Mkdir(d, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf(tr("建立 %s 失敗：%w"), d, err)
		}
		if err := vircamRequirePlainDir(d); err != nil {
			return fmt.Errorf(tr("建立 %s 失敗：%w"), d, err)
		}
		if err := vircamSetMachineReadACL(d, true); err != nil {
			return fmt.Errorf(tr("設定 %s 讀取權限失敗：%w"), d, err)
		}
		// Check again: until its access list changed, the folder could still
		// have been replaced with a link.
		if err := vircamRequirePlainDir(d); err != nil {
			return fmt.Errorf(tr("建立 %s 失敗：%w"), d, err)
		}
	}
	vircamCleanupOldCopies(dir)
	tmp, err := os.CreateTemp(dir, vircamModule+".*.tmp")
	if err != nil {
		return fmt.Errorf(tr("建立暫存檔失敗：%w"), err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	_, writeErr := tmp.Write(data)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return fmt.Errorf(tr("寫入暫存檔失敗：%w"), err)
	}
	if err := vircamSetMachineReadACL(tmpName, false); err != nil {
		return fmt.Errorf(tr("設定元件讀取權限失敗：%w"), err)
	}
	if err := vircamReplaceCopy(tmpName, target, os.Rename); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// vircamRequirePlainDir refuses anything but a real folder: a junction or
// symbolic link would send the elevated copy somewhere else.
func vircamRequirePlainDir(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil {
		return err
	}
	if attrs&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New(tr("這個位置不是一般資料夾"))
	}
	return nil
}

// vircamMachineSDDL is the security descriptor of the machine-wide copy and
// its folders: SYSTEM and Administrators get full control, and BUILTIN\Users
// gets read + execute (0x1200A9) so every account can map the filter DLL.
// Directories get an inheritable (OICI) DACL. An elevated install also makes
// Administrators the owner, because an owner can always rewrite the DACL. Only
// an unelevated one, which could not clean up otherwise, keeps full control
// for its own account.
func vircamMachineSDDL(directory, elevated bool, userSID string) string {
	flags := ""
	if directory {
		flags = "OICI"
	}
	ace := func(rights, sid string) string {
		return fmt.Sprintf("(A;%s;%s;;;%s)", flags, rights, sid)
	}
	owner, extra := "", ""
	if elevated {
		owner = "O:BA"
	} else if userSID != "S-1-5-18" && userSID != "S-1-5-32-544" {
		// SYSTEM and Administrators already have their entries.
		extra = ace("FA", userSID)
	}
	return owner + "D:P" + ace("FA", "SY") + ace("FA", "BA") + extra + ace("0x1200A9", "BU")
}

// vircamSetMachineReadACL applies vircamMachineSDDL to path. Filesystems
// without ACL support are tolerated.
func vircamSetMachineReadACL(path string, directory bool) error {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return fmt.Errorf("token user: %w", err)
	}
	sddl := vircamMachineSDDL(directory, token.IsElevated(), user.User.Sid.String())
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	info := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	if owner != nil {
		info |= windows.OWNER_SECURITY_INFORMATION
	}
	err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, info, owner, nil, dacl, nil)
	if err == nil {
		return nil
	}
	if errors.Is(err, windows.ERROR_NOT_SUPPORTED) || errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_CALL_NOT_IMPLEMENTED) {
		return nil
	}
	return err
}

// vircamReplaceCopy renames tmp over target. When target is locked (a running
// application has the filter loaded) an in-place replace fails, but the loaded
// image can be renamed aside; the fresh copy then takes the registered path.
// rename is injected so the fallback can be tested without a loaded DLL.
func vircamReplaceCopy(tmp, target string, rename func(oldpath, newpath string) error) error {
	if err := rename(tmp, target); err == nil {
		return nil
	}
	aside := fmt.Sprintf("%s.old-%d", target, time.Now().UnixNano())
	if err := rename(target, aside); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return rename(tmp, target)
		}
		return fmt.Errorf(tr("更新虛擬攝影機元件失敗（檔案可能正被使用）：%w"), err)
	}
	if err := rename(tmp, target); err != nil {
		if restoreErr := rename(aside, target); restoreErr != nil {
			return fmt.Errorf(tr("寫入虛擬攝影機元件失敗：%w（舊檔保留於 %s）"), err, aside)
		}
		return fmt.Errorf(tr("寫入虛擬攝影機元件失敗：%w"), err)
	}
	// The old image disappears once the applications using it exit; it is
	// removed by a later install when it is no longer locked.
	_ = os.Remove(aside)
	return nil
}

// vircamCleanupOldCopies removes stale images left by an earlier copy of a
// loaded DLL. Locked files are skipped and retried on a later install.
func vircamCleanupOldCopies(dir string) {
	matches, err := filepath.Glob(filepath.Join(dir, vircamModule+".dll.old-*"))
	if err != nil {
		return
	}
	for _, path := range matches {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			_ = os.Remove(path)
		}
	}
}

// vircamRemoveMachineCopy deletes the ProgramData copy (and any stale images)
// left by the machine-wide registration. Directories are removed only when
// they become empty, so unrelated files under the folder are preserved. A
// copy still loaded by an application is moved aside instead, freeing the
// registered path; it is best effort and does not fail the removal.
func vircamRemoveMachineCopy() error {
	target, err := vircamMachineInstallPath()
	if err != nil {
		return nil // no ProgramData folder: nothing was ever copied there
	}
	var firstErr error
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		aside := fmt.Sprintf("%s.old-%d", target, time.Now().UnixNano())
		if renameErr := os.Rename(target, aside); renameErr != nil {
			firstErr = err
		}
	}
	if matches, err := filepath.Glob(target + ".old-*"); err == nil {
		for _, path := range matches {
			if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
				_ = os.Remove(path)
			}
		}
	}
	dir := filepath.Dir(target)
	if strings.EqualFold(filepath.Base(dir), "virtual-camera") {
		_ = os.Remove(dir)
		parent := filepath.Dir(dir)
		if strings.EqualFold(filepath.Base(parent), "MirrPane") {
			_ = os.Remove(parent)
		}
	}
	return firstErr
}

func writeVirtualCameraKeys(root vircamRoot, dllPath string) error {
	clsidPath := vircamCLSIDPath(root)
	k, _, err := registry.CreateKey(root.hive, clsidPath, registry.SET_VALUE|registry.CREATE_SUB_KEY)
	if err != nil {
		return err
	}
	err = k.SetStringValue("", vircamFriendlyName)
	k.Close()
	if err != nil {
		return err
	}

	ik, _, err := registry.CreateKey(root.hive, clsidPath+`\InprocServer32`, registry.SET_VALUE)
	if err != nil {
		return err
	}
	err = ik.SetStringValue("", dllPath)
	if err == nil {
		err = ik.SetStringValue("ThreadingModel", "Both")
	}
	ik.Close()
	if err != nil {
		return err
	}

	dk, _, err := registry.CreateKey(root.hive, vircamInstancePath(root), registry.SET_VALUE)
	if err != nil {
		return err
	}
	err = dk.SetStringValue("CLSID", vircamCLSID)
	if err == nil {
		err = dk.SetStringValue("FriendlyName", vircamFriendlyName)
	}
	if err == nil {
		err = dk.SetBinaryValue("FilterData", vircamFilterData)
	}
	dk.Close()
	return err
}

// removeVirtualCamera deletes this device's registration under one root.
// Missing keys are ignored, so removing twice is harmless, and other devices
// under the video input device category are never touched. Removing the
// machine-wide root also deletes the ProgramData DLL copy the helper installed;
// the per-user root only removes the HKCU keys and leaves ProgramData alone.
func removeVirtualCamera(root vircamRoot) error {
	instanceParent := root.path + `\CLSID\` + vircamCategoryCLSID + `\Instance`
	paths := []string{
		vircamInstancePath(root),
		instanceParent,
		vircamCLSIDPath(root) + `\InprocServer32`,
		vircamCLSIDPath(root),
	}
	var firstErr error
	for _, p := range paths {
		err := registry.DeleteKey(root.hive, p)
		if err == nil || err == registry.ErrNotExist {
			continue
		}
		// The Instance key may still hold other cameras; that failure is
		// expected and not an error.
		if p == instanceParent {
			continue
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	// Only drop the machine copy once the HKLM keys are gone: if removing a key
	// failed, keep the copy the surviving registration points at.
	if root.machine && firstErr == nil {
		if err := vircamRemoveMachineCopy(); err != nil {
			firstErr = err
		}
	}
	return firstErr
}

// ---------------------------------------------------------------------------
// Machine-wide registration through the UAC prompt

// Exit codes of the elevated helper process.
const (
	vircamHelperOK      = 0
	vircamHelperFailed  = 1
	vircamHelperBadArgs = 2
	vircamHelperBadDLL  = 3
)

// vircamHelperBundledPath resolves the filter DLL bundled beside this
// executable so the elevated helper never accepts an arbitrary caller-supplied
// DLL path.
func vircamHelperBundledPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(exe), "virtual-camera", vircamModule+".dll"), nil
}

// vircamMachineHelperMain is the hidden helper mode of this executable: it
// runs with administrator rights and writes (or removes) the machine-wide
// HKLM registration. The parent waits for the process and reads its exit code;
// no output is exchanged, so nothing is written to a user-controlled file.
func vircamMachineHelperMain(mode string, args []string) int {
	fs := flag.NewFlagSet("mirrpane-vircam", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return vircamHelperBadArgs
	}
	machine := vircamMachineRoot("")
	switch mode {
	case vircamHelperInstallArg:
		bundled, err := vircamHelperBundledPath()
		if err != nil {
			return vircamHelperBadDLL
		}
		if _, err := vircamBundledDLL(bundled); err != nil {
			return vircamHelperBadDLL
		}
		if err := installVirtualCameraMachine(bundled, machine); err != nil {
			if errors.Is(err, errVircamNotModule) {
				return vircamHelperBadDLL
			}
			return vircamHelperFailed
		}
	case vircamHelperRemoveArg:
		if err := removeVirtualCamera(machine); err != nil {
			return vircamHelperFailed
		}
	default:
		return vircamHelperBadArgs
	}
	return vircamHelperOK
}

var (
	modShell32              = windows.NewLazySystemDLL("shell32.dll")
	procShellExecuteExW     = modShell32.NewProc("ShellExecuteExW")
	modUser32               = windows.NewLazySystemDLL("user32.dll")
	procSendMessageTimeoutW = modUser32.NewProc("SendMessageTimeoutW")
)

const (
	seeMaskNoCloseProcess = 0x00000040
	seeMaskFlagNoUI       = 0x00000400
	seeMaskNoAsync        = 0x00000100
	swHide                = 0
	hwndBroadcast         = 0xFFFF
	wmDeviceChange        = 0x0219
	dbtDevNodesChanged    = 0x0007
	smtoAbortIfHung       = 0x0002
)

// shellExecuteInfo mirrors SHELLEXECUTEINFOW (shellapi.h).
type shellExecuteInfo struct {
	cbSize         uint32
	fMask          uint32
	hwnd           windows.Handle
	lpVerb         *uint16
	lpFile         *uint16
	lpParameters   *uint16
	lpDirectory    *uint16
	nShow          int32
	hInstApp       windows.Handle
	lpIDList       uintptr
	lpClass        *uint16
	hkeyClass      windows.Handle
	dwHotKey       uint32
	hIconOrMonitor windows.Handle
	hProcess       windows.Handle
}

// vircamQuoteArg quotes one argument for a Windows command line.
func vircamQuoteArg(arg string) string {
	if arg != "" && !strings.ContainsAny(arg, " \t\"") {
		return arg
	}
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for _, r := range arg {
		switch r {
		case '\\':
			backslashes++
		case '"':
			b.WriteString(strings.Repeat("\\", backslashes*2+1))
			b.WriteByte('"')
			backslashes = 0
		default:
			if backslashes > 0 {
				b.WriteString(strings.Repeat("\\", backslashes))
				backslashes = 0
			}
			b.WriteRune(r)
		}
	}
	if backslashes > 0 {
		b.WriteString(strings.Repeat("\\", backslashes*2))
	}
	b.WriteByte('"')
	return b.String()
}

// vircamRunElevated runs this executable's hidden helper with administrator
// rights through the UAC prompt and waits for it. It returns nil when the
// helper succeeded, errVircamCancelled when the user declined the prompt, and
// an error otherwise.
func vircamRunElevated(machineInstall bool, _ string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := vircamQuoteArg(vircamHelperRemoveArg)
	if machineInstall {
		args = vircamQuoteArg(vircamHelperInstallArg)
	}
	verb, err := windows.UTF16PtrFromString("runas")
	if err != nil {
		return err
	}
	file, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	params, err := windows.UTF16PtrFromString(args)
	if err != nil {
		return err
	}
	info := shellExecuteInfo{
		cbSize:       uint32(unsafe.Sizeof(shellExecuteInfo{})),
		fMask:        seeMaskNoCloseProcess | seeMaskFlagNoUI | seeMaskNoAsync,
		lpVerb:       verb,
		lpFile:       file,
		lpParameters: params,
		nShow:        swHide,
	}
	r, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&info)))
	if r == 0 {
		if errors.Is(callErr, windows.ERROR_CANCELLED) {
			return errVircamCancelled
		}
		return fmt.Errorf(tr("無法啟動系統管理員權限的安裝程式：%w"), callErr)
	}
	if info.hProcess == 0 {
		return errors.New(tr("無法取得系統管理員權限的安裝程式"))
	}
	defer windows.CloseHandle(info.hProcess)
	wait, err := windows.WaitForSingleObject(info.hProcess, 120000)
	if err != nil {
		return fmt.Errorf(tr("等待系統管理員權限的安裝程式失敗：%w"), err)
	}
	if wait == uint32(windows.WAIT_TIMEOUT) {
		return errors.New(tr("等待系統管理員權限的安裝程式逾時"))
	}
	var code uint32
	if err := windows.GetExitCodeProcess(info.hProcess, &code); err != nil {
		return fmt.Errorf(tr("無法讀取系統管理員權限的安裝程式結果：%w"), err)
	}
	switch code {
	case vircamHelperOK:
		return nil
	case vircamHelperBadDLL:
		return errors.New(tr("找不到隨附的虛擬攝影機檔案"))
	default:
		return fmt.Errorf(tr("系統管理員權限的安裝程式執行失敗（代碼 %d）"), code)
	}
}

// vircamNotifyDeviceChange tells running windows a capture device may have
// appeared or disappeared so apps that keep a device list re-enumerate it
// instead of waiting for a restart. Best effort: hung windows are skipped.
func vircamNotifyDeviceChange() {
	procSendMessageTimeoutW.Call(hwndBroadcast, wmDeviceChange, dbtDevNodesChanged, 0, smtoAbortIfHung, 1000, 0)
}

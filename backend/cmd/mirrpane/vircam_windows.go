//go:build windows

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// The DirectShow video input device registration. The CLSID, friendly name and
// FilterData bytes must match virtual-camera\src\mirrpane_vircam.cpp, whose
// DllRegisterServer writes the same per-user keys.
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

func vircamCLSIDPath(classes string) string {
	return classes + `\CLSID\` + vircamCLSID
}

func vircamInstancePath(classes string) string {
	return classes + `\CLSID\` + vircamCategoryCLSID + `\Instance\` + vircamCLSID
}

// vircamReadString reads a non-empty string value; ok is false when the key
// or value is missing or empty.
func vircamReadString(path, value string) (string, bool) {
	k, err := registry.OpenKey(registry.CURRENT_USER, path, registry.QUERY_VALUE)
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
func vircamRegisteredDLL(classes string) (string, bool) {
	return vircamReadString(vircamCLSIDPath(classes)+`\InprocServer32`, "")
}

// vircamInstancePresent reports whether the device's Instance key under the
// video input device category exists, which is what makes the filter
// enumerable as a camera.
func vircamInstancePresent(classes string) bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, vircamInstancePath(classes), registry.QUERY_VALUE)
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
func vircamRegistrationComplete(classes string) bool {
	clsidPath := vircamCLSIDPath(classes)
	if name, ok := vircamReadString(clsidPath, ""); !ok || name != vircamFriendlyName {
		return false
	}
	if tm, ok := vircamReadString(clsidPath+`\InprocServer32`, "ThreadingModel"); !ok || tm != "Both" {
		return false
	}
	instance := vircamInstancePath(classes)
	if id, ok := vircamReadString(instance, "CLSID"); !ok || !strings.EqualFold(id, vircamCLSID) {
		return false
	}
	if name, ok := vircamReadString(instance, "FriendlyName"); !ok || name != vircamFriendlyName {
		return false
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, instance, registry.QUERY_VALUE)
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
func vircamRegistrationFingerprint(classes string) string {
	clsidPath := vircamCLSIDPath(classes)
	instance := vircamInstancePath(classes)
	name, _ := vircamReadString(clsidPath, "")
	tm, _ := vircamReadString(clsidPath+`\InprocServer32`, "ThreadingModel")
	id, _ := vircamReadString(instance, "CLSID")
	iname, _ := vircamReadString(instance, "FriendlyName")
	var data []byte
	if k, err := registry.OpenKey(registry.CURRENT_USER, instance, registry.QUERY_VALUE); err == nil {
		data, _, _ = k.GetBinaryValue("FilterData")
		k.Close()
	}
	return fmt.Sprintf("%s|%s|%s|%s|%x", name, tm, id, iname, data)
}

func vircamSignatureOf(bundled, classes string) vircamStatusSignature {
	sig := vircamStatusSignature{bundled: stampOf(bundled), hasInstance: vircamInstancePresent(classes)}
	if dllPath, ok := vircamRegisteredDLL(classes); ok {
		sig.installed = dllPath
		sig.instStamp = stampOf(dllPath)
	}
	sig.values = vircamRegistrationFingerprint(classes)
	return sig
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

// detectVircam inspects the bundled DLL, the registered DLL path and the
// device category entry. registered is true whenever any per-user
// registration exists, even without a bundled DLL, so the settings card can
// still offer 移除.
func detectVircam(bundled, classes string) (state vircamState, registered bool) {
	dllPath, hasDLL := vircamRegisteredDLL(classes)
	hasInstance := vircamInstancePresent(classes)
	registered = hasDLL || hasInstance
	if _, err := os.Stat(bundled); err != nil {
		return vircamBundledMissing, registered
	}
	if !hasDLL && !hasInstance {
		return vircamNotInstalled, registered
	}
	if !hasDLL || !hasInstance {
		// Half-registered (one of the two keys is missing): offer the
		// install/update button, which writes every key again.
		return vircamOutdated, registered
	}
	if !vircamSamePath(dllPath, bundled) {
		// Another path (for example an older portable folder that may since
		// have been deleted): offer 更新 even when the DLL bytes happen to
		// match, so the registration points at this copy.
		return vircamOutdated, registered
	}
	if !vircamRegistrationComplete(classes) {
		// Keys exist at the right path but a value is missing or differs from
		// what this build writes (a partial install, or a registration from
		// an older build): offer 更新 to write every key again.
		return vircamOutdated, registered
	}
	return vircamInstalled, registered
}

func detectVircamState(bundled, classes string) vircamState {
	state, _ := detectVircam(bundled, classes)
	return state
}

// installVirtualCamera registers the bundled filter DLL for the current user
// as a DirectShow video input device (appears as "鏡屏 MirrPane" in capture
// apps). The InprocServer32 path points at the bundled DLL itself.
func installVirtualCamera(bundled, classes string) error {
	data, err := os.ReadFile(bundled)
	if err != nil {
		return fmt.Errorf("找不到隨附的虛擬攝影機檔案：%w", err)
	}
	if len(data) == 0 {
		return fmt.Errorf("隨附的虛擬攝影機檔案是空的")
	}
	dllPath, err := filepath.Abs(bundled)
	if err != nil {
		return err
	}
	wasInstalled := detectVircamState(bundled, classes) == vircamInstalled
	if err := writeVirtualCameraKeys(classes, dllPath); err != nil {
		// Never leave a half-written registration behind: a partial install
		// would otherwise show up as "update available" rather than as a
		// failed install. A previously complete registration is kept as-is
		// (detection reports any incomplete update as outdated again).
		if !wasInstalled {
			_ = removeVirtualCamera(classes)
		}
		return err
	}
	return nil
}

func writeVirtualCameraKeys(classes, dllPath string) error {
	clsidPath := vircamCLSIDPath(classes)
	k, _, err := registry.CreateKey(registry.CURRENT_USER, clsidPath, registry.SET_VALUE|registry.CREATE_SUB_KEY)
	if err != nil {
		return err
	}
	err = k.SetStringValue("", vircamFriendlyName)
	k.Close()
	if err != nil {
		return err
	}

	ik, _, err := registry.CreateKey(registry.CURRENT_USER, clsidPath+`\InprocServer32`, registry.SET_VALUE)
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

	dk, _, err := registry.CreateKey(registry.CURRENT_USER, vircamInstancePath(classes), registry.SET_VALUE)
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

// removeVirtualCamera deletes this user's registration of the filter. Missing
// keys are ignored, so removing twice is harmless, and other devices under
// the video input device category are never touched.
func removeVirtualCamera(classes string) error {
	instanceParent := classes + `\CLSID\` + vircamCategoryCLSID + `\Instance`
	paths := []string{
		vircamInstancePath(classes),
		instanceParent,
		vircamCLSIDPath(classes) + `\InprocServer32`,
		vircamCLSIDPath(classes),
	}
	var firstErr error
	for _, p := range paths {
		err := registry.DeleteKey(registry.CURRENT_USER, p)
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
	return firstErr
}

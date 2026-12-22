//go:build windows

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"golang.org/x/sys/windows/registry"
)

// newTestVircamClasses isolates the virtual camera registration tests in a
// scratch HKCU key so the real per-user DirectShow registration is never
// touched, and removes every key they create.
func newTestVircamClasses(t *testing.T) string {
	t.Helper()
	classes := fmt.Sprintf(`Software\MirrPaneTest-vircam-%d`, os.Getpid())
	instanceParent := classes + `\CLSID\` + vircamCategoryCLSID + `\Instance`
	instancePath := instanceParent + `\` + vircamCLSID
	clsidPath := classes + `\CLSID\` + vircamCLSID
	cleanup := func() {
		_ = registry.DeleteKey(registry.CURRENT_USER, instancePath)
		_ = registry.DeleteKey(registry.CURRENT_USER, instanceParent)
		_ = registry.DeleteKey(registry.CURRENT_USER, classes+`\CLSID\`+vircamCategoryCLSID)
		_ = registry.DeleteKey(registry.CURRENT_USER, clsidPath+`\InprocServer32`)
		_ = registry.DeleteKey(registry.CURRENT_USER, clsidPath)
		_ = registry.DeleteKey(registry.CURRENT_USER, classes+`\CLSID`)
		_ = registry.DeleteKey(registry.CURRENT_USER, classes)
	}
	cleanup()
	t.Cleanup(cleanup)
	return classes
}

func readRegString(t *testing.T, path, value string) string {
	t.Helper()
	k, err := registry.OpenKey(registry.CURRENT_USER, path, registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer k.Close()
	got, _, err := k.GetStringValue(value)
	if err != nil {
		t.Fatalf("read %s\\%s: %v", path, value, err)
	}
	return got
}

func writeRegString(t *testing.T, path, value, data string) {
	t.Helper()
	k, err := registry.OpenKey(registry.CURRENT_USER, path, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("open %s for writing: %v", path, err)
	}
	defer k.Close()
	if err := k.SetStringValue(value, data); err != nil {
		t.Fatalf("write %s\\%s: %v", path, value, err)
	}
}

// installVirtualCamera writes the per-user DirectShow device registration:
// the COM class, its InprocServer32 pointing at the bundled DLL, and the
// video input device category instance. Detection follows the DLL content and
// the category entry, and removal cleans every key while leaving other
// cameras alone.
func TestVirtualCameraInstallDetectRemove(t *testing.T) {
	classes := newTestVircamClasses(t)
	installDir := t.TempDir()
	bundled := filepath.Join(installDir, "virtual-camera", "MirrPaneVirtualCamera.dll")

	if got := detectVircamState(bundled, classes); got != vircamBundledMissing {
		t.Fatalf("without bundled DLL: state = %v, want bundled missing", got)
	}
	if err := installVirtualCamera(bundled, classes); err == nil || !strings.Contains(err.Error(), "找不到隨附的虛擬攝影機檔案") {
		t.Fatalf("install without bundled DLL: err = %v", err)
	}

	writeTestFile(t, bundled, "vcam v1")
	if got := detectVircamState(bundled, classes); got != vircamNotInstalled {
		t.Fatalf("fresh: state = %v, want not installed", got)
	}
	if err := installVirtualCamera(bundled, classes); err != nil {
		t.Fatalf("install: %v", err)
	}

	abs, err := filepath.Abs(bundled)
	if err != nil {
		t.Fatal(err)
	}
	clsidPath := classes + `\CLSID\` + vircamCLSID
	if got := readRegString(t, clsidPath, ""); got != vircamFriendlyName {
		t.Fatalf("CLSID default = %q, want %q", got, vircamFriendlyName)
	}
	inproc := clsidPath + `\InprocServer32`
	if got := readRegString(t, inproc, ""); got != abs {
		t.Fatalf("InprocServer32 = %q, want %q", got, abs)
	}
	if got := readRegString(t, inproc, "ThreadingModel"); got != "Both" {
		t.Fatalf("ThreadingModel = %q, want Both", got)
	}
	instance := vircamInstancePath(classes)
	if got := readRegString(t, instance, "CLSID"); got != vircamCLSID {
		t.Fatalf("Instance CLSID = %q, want %q", got, vircamCLSID)
	}
	if got := readRegString(t, instance, "FriendlyName"); got != vircamFriendlyName {
		t.Fatalf("Instance FriendlyName = %q, want %q", got, vircamFriendlyName)
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, instance, registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("open instance: %v", err)
	}
	data, _, err := k.GetBinaryValue("FilterData")
	k.Close()
	if err != nil || !bytes.Equal(data, vircamFilterData) || len(data) != 88 {
		t.Fatalf("FilterData = %d bytes (%v), want the 88-byte blob", len(data), err)
	}
	if got := detectVircamState(bundled, classes); got != vircamInstalled {
		t.Fatalf("after install: state = %v, want installed", got)
	}

	// A registration whose values are missing or differ from what this build
	// writes is outdated, so the card offers to write every key again.
	writeRegString(t, inproc, "ThreadingModel", "Apartment")
	if got := detectVircamState(bundled, classes); got != vircamOutdated {
		t.Fatalf("wrong ThreadingModel: state = %v, want outdated", got)
	}
	if err := installVirtualCamera(bundled, classes); err != nil {
		t.Fatalf("repair ThreadingModel: %v", err)
	}
	writeRegString(t, instance, "FriendlyName", "Other Camera")
	if got := detectVircamState(bundled, classes); got != vircamOutdated {
		t.Fatalf("wrong Instance FriendlyName: state = %v, want outdated", got)
	}
	if err := installVirtualCamera(bundled, classes); err != nil {
		t.Fatalf("repair FriendlyName: %v", err)
	}
	ik, err := registry.OpenKey(registry.CURRENT_USER, instance, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("open instance for writing: %v", err)
	}
	if err := ik.DeleteValue("FilterData"); err != nil {
		ik.Close()
		t.Fatalf("delete FilterData: %v", err)
	}
	ik.Close()
	if got := detectVircamState(bundled, classes); got != vircamOutdated {
		t.Fatalf("missing FilterData: state = %v, want outdated", got)
	}
	if err := installVirtualCamera(bundled, classes); err != nil {
		t.Fatalf("repair FilterData: %v", err)
	}
	writeRegString(t, clsidPath, "", "Someone Else")
	if got := detectVircamState(bundled, classes); got != vircamOutdated {
		t.Fatalf("wrong CLSID name: state = %v, want outdated", got)
	}
	if err := installVirtualCamera(bundled, classes); err != nil {
		t.Fatalf("repair CLSID name: %v", err)
	}
	if got := detectVircamState(bundled, classes); got != vircamInstalled {
		t.Fatalf("after repairs: state = %v, want installed", got)
	}

	// Updating the bundled DLL in place keeps the registration current: the
	// InprocServer32 path is the bundled DLL itself.
	writeTestFile(t, bundled, "vcam v2 longer")
	if got := detectVircamState(bundled, classes); got != vircamInstalled {
		t.Fatalf("newer bundled DLL at the registered path: state = %v, want installed", got)
	}

	// A registration pointing at a different, stale DLL (an old install
	// folder, for example) is outdated until reinstalled.
	staleDLL := filepath.Join(installDir, "old", "MirrPaneVirtualCamera.dll")
	writeTestFile(t, staleDLL, "vcam v0")
	writeRegString(t, inproc, "", staleDLL)
	if got := detectVircamState(bundled, classes); got != vircamOutdated {
		t.Fatalf("stale registered DLL: state = %v, want outdated", got)
	}
	if err := installVirtualCamera(bundled, classes); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := readRegString(t, inproc, ""); got != abs {
		t.Fatalf("InprocServer32 after update = %q, want %q", got, abs)
	}
	if got := detectVircamState(bundled, classes); got != vircamInstalled {
		t.Fatalf("after update: state = %v, want installed", got)
	}
	// A registered DLL that disappeared is outdated too.
	writeRegString(t, inproc, "", filepath.Join(installDir, "gone", "MirrPaneVirtualCamera.dll"))
	if got := detectVircamState(bundled, classes); got != vircamOutdated {
		t.Fatalf("missing registered DLL: state = %v, want outdated", got)
	}
	if err := installVirtualCamera(bundled, classes); err != nil {
		t.Fatalf("restore: %v", err)
	}

	// A sibling camera device under the same category is never touched.
	sibling := classes + `\CLSID\{860BB310-5D01-11d0-BD3B-00A0C911CE86}\Instance\{11111111-2222-3333-4444-555555555555}`
	sk, _, err := registry.CreateKey(registry.CURRENT_USER, sibling, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("create sibling device: %v", err)
	}
	if err := sk.SetStringValue("FriendlyName", "Other Camera"); err != nil {
		sk.Close()
		t.Fatal(err)
	}
	sk.Close()
	t.Cleanup(func() { _ = registry.DeleteKey(registry.CURRENT_USER, sibling) })

	if err := removeVirtualCamera(classes); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if got := detectVircamState(bundled, classes); got != vircamNotInstalled {
		t.Fatalf("after remove: state = %v, want not installed", got)
	}
	if _, err := registry.OpenKey(registry.CURRENT_USER, clsidPath, registry.QUERY_VALUE); err == nil {
		t.Fatal("CLSID key survived remove")
	}
	if _, err := registry.OpenKey(registry.CURRENT_USER, instance, registry.QUERY_VALUE); err == nil {
		t.Fatal("Instance key survived remove")
	}
	if got := readRegString(t, sibling, "FriendlyName"); got != "Other Camera" {
		t.Fatalf("sibling camera changed: %q", got)
	}
	// Removing twice is harmless.
	if err := removeVirtualCamera(classes); err != nil {
		t.Fatalf("remove twice: %v", err)
	}

	// A CLSID without its category entry counts as outdated (half-registered).
	if err := installVirtualCamera(bundled, classes); err != nil {
		t.Fatalf("reinstall: %v", err)
	}
	if err := registry.DeleteKey(registry.CURRENT_USER, instance); err != nil {
		t.Fatalf("drop instance: %v", err)
	}
	if got := detectVircamState(bundled, classes); got != vircamOutdated {
		t.Fatalf("half-registered: state = %v, want outdated", got)
	}
}

// vircamStatus caches its verdict for a second, then revalidates by the
// registered path and the device entry. A registration at another path is
// outdated even when the DLL bytes are identical (an old portable folder that
// may have been deleted); an in-place update at the registered path stays
// installed.
func TestVirtualCameraStatusCachesByPath(t *testing.T) {
	classes := newTestVircamClasses(t)
	installDir := t.TempDir()
	bundled := filepath.Join(installDir, "virtual-camera", "MirrPaneVirtualCamera.dll")
	writeTestFile(t, bundled, "vcam v1")
	if err := installVirtualCamera(bundled, classes); err != nil {
		t.Fatalf("install: %v", err)
	}

	a := newMirrPaneApp(installDir, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.vircamClassesPath = classes
	if got := a.vircamStatus(); got != vircamInstalled {
		t.Fatalf("status = %v, want installed", got)
	}
	if !a.vircamRegisteredCache {
		t.Fatal("installed camera not reported as registered")
	}
	// Pin the cache window so the next call is guaranteed to hit the cache
	// regardless of how long the registry writes below take.
	a.vircamStatusAt = time.Now().Add(time.Minute)

	// A copy with the same bytes at another path is outdated: DirectShow
	// would load the other folder's DLL.
	other := filepath.Join(installDir, "other", "MirrPaneVirtualCamera.dll")
	writeTestFile(t, other, "vcam v1")
	writeRegString(t, vircamCLSIDPath(classes)+`\InprocServer32`, "", other)
	if got := a.vircamStatus(); got != vircamInstalled {
		t.Fatalf("status inside the one-second cache = %v, want cached installed", got)
	}
	a.vircamStatusAt = time.Time{} // let the one-second cache lapse
	if got := a.vircamStatus(); got != vircamOutdated {
		t.Fatalf("status for a DLL at another path = %v, want outdated", got)
	}

	// Repointing at the bundled DLL restores installed, and updating the
	// bundled DLL in place keeps it installed: DirectShow loads that path.
	if err := installVirtualCamera(bundled, classes); err != nil {
		t.Fatalf("repoint: %v", err)
	}
	a.vircamStatusAt = time.Time{}
	if got := a.vircamStatus(); got != vircamInstalled {
		t.Fatalf("status after repointing = %v, want installed", got)
	}
	info, err := os.Stat(bundled)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, bundled, "vcam v2") // same size, different bytes
	if err := os.Chtimes(bundled, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	a.vircamStatusAt = time.Time{}
	if got := a.vircamStatus(); got != vircamInstalled {
		t.Fatalf("in-place bundled update = %v, want installed", got)
	}
}

// A registration left by an older folder can still be removed from a build
// that does not ship the bundled DLL; the card explains the missing component
// and offers only 移除.
func TestVirtualCameraRemoveWithoutBundledDLL(t *testing.T) {
	classes := newTestVircamClasses(t)
	installDir := t.TempDir()
	bundled := filepath.Join(installDir, "virtual-camera", "MirrPaneVirtualCamera.dll")
	writeTestFile(t, bundled, "vcam bytes")
	if err := installVirtualCamera(bundled, classes); err != nil {
		t.Fatalf("install: %v", err)
	}
	if err := os.Remove(bundled); err != nil {
		t.Fatal(err)
	}
	state, registered := detectVircam(bundled, classes)
	if state != vircamBundledMissing || !registered {
		t.Fatalf("detectVircam without bundled DLL = (%v, %v), want bundled missing + registered", state, registered)
	}

	a := newMirrPaneApp(installDir, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.vircamClassesPath = classes
	a.settingsTab = 4
	a.openSettings()
	waiting := guardWaitingState()
	waiting.ObsURL = "http://127.0.0.1:47821/live.flv"
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &waiting})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !hasExactText(view, "此建置未隨附虛擬攝影機元件") {
		t.Fatalf("missing bundled DLL status missing: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "安裝虛擬攝影機"); ok {
		t.Fatalf("missing bundled DLL still offered install: %v", view.Texts())
	}
	btn, ok := view.AccessByRole(ui.RoleButton, "移除")
	if !ok || btn.Bounds.H < 30 {
		t.Fatalf("missing bundled DLL with a registration must offer 移除: ok=%v bounds=%+v", ok, btn.Bounds)
	}
	if err := view.Click("移除"); err != nil {
		t.Fatalf("clicking 移除: %v", err)
	}
	if vircamInstancePresent(classes) {
		t.Fatal("device Instance key survived remove")
	}
	view.Frame()
	if _, ok := view.AccessByRole(ui.RoleButton, "移除"); ok {
		t.Fatalf("移除 still offered after removing: %v", view.Texts())
	}
}

// The virtual camera card reports the install state, installs the bundled
// DLL's registration with one click, shows when the camera is pulling frames,
// updates an outdated registration, and removes it.
func TestSettingsVirtualCameraCard(t *testing.T) {
	classes := newTestVircamClasses(t)
	installDir := t.TempDir()
	writeTestFile(t, filepath.Join(installDir, "virtual-camera", "MirrPaneVirtualCamera.dll"), "vcam bytes")

	a := newMirrPaneApp(installDir, &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.vircamClassesPath = classes
	a.settingsTab = 4
	a.openSettings()

	waiting := guardWaitingState()
	waiting.ObsURL = "http://127.0.0.1:47821/live.flv"
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &waiting})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !view.HasText("虛擬攝影機（其他直播軟體）") || !hasExactText(view, "未安裝") {
		t.Fatalf("not-installed state missing: %v", view.Texts())
	}
	btn, ok := view.AccessByRole(ui.RoleButton, "安裝虛擬攝影機")
	if !ok || btn.Bounds.H < 30 {
		t.Fatalf("安裝虛擬攝影機 button missing or clipped: ok=%v bounds=%+v", ok, btn.Bounds)
	}

	// One click writes the per-user DirectShow registration.
	if err := view.Click("安裝虛擬攝影機"); err != nil {
		t.Fatalf("clicking 安裝虛擬攝影機: %v", err)
	}
	if got := readRegString(t, vircamCLSIDPath(classes)+`\InprocServer32`, ""); got == "" {
		t.Fatal("InprocServer32 not written by the card's install button")
	}
	if !vircamInstancePresent(classes) {
		t.Fatal("device Instance key not written by the card's install button")
	}
	view.Frame()
	if !view.HasText("已安裝虛擬攝影機，請在直播或視訊應用程式的攝影機來源選擇「鏡屏 MirrPane」") {
		t.Fatalf("install toast missing: %v", view.Texts())
	}
	if !hasExactText(view, "已安裝") {
		t.Fatalf("installed status missing: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "安裝虛擬攝影機"); ok {
		t.Fatalf("installed state still offers install: %v", view.Texts())
	}
	reinstall, ok := view.AccessByRole(ui.RoleButton, "重新安裝虛擬攝影機")
	if !ok || reinstall.Bounds.H < 30 {
		t.Fatalf("installed state does not offer 重新安裝虛擬攝影機: ok=%v bounds=%+v", ok, reinstall.Bounds)
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "移除"); !ok {
		t.Fatalf("installed state does not offer 移除: %v", view.Texts())
	}

	// While the filter is pulling frames the card says 使用中.
	live := guardLiveState()
	live.ObsURL = "http://127.0.0.1:47821/live.flv"
	live.VirtualCamera = true
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &live})
	view.Frame()
	if !hasExactText(view, "使用中") {
		t.Fatalf("in-use status missing: %v", view.Texts())
	}

	// A registration pointing at an obsolete DLL offers an update; updating
	// re-points it at the bundled DLL and restores 已安裝.
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &waiting})
	writeTestFile(t, filepath.Join(installDir, "old", "MirrPaneVirtualCamera.dll"), "vcam old")
	inprocPath := vircamCLSIDPath(classes) + `\InprocServer32`
	writeRegString(t, inprocPath, "", filepath.Join(installDir, "old", "MirrPaneVirtualCamera.dll"))
	a.invalidateVircamStatus()
	view.Frame()
	if !hasExactText(view, "有新版可更新") {
		t.Fatalf("outdated status missing: %v", view.Texts())
	}
	btn, ok = view.AccessByRole(ui.RoleButton, "更新虛擬攝影機")
	if !ok || btn.Bounds.H < 30 {
		t.Fatalf("outdated state does not offer 更新虛擬攝影機: ok=%v bounds=%+v", ok, btn.Bounds)
	}
	if err := view.Click("更新虛擬攝影機"); err != nil {
		t.Fatalf("clicking 更新虛擬攝影機: %v", err)
	}
	bundledAbs, err := filepath.Abs(filepath.Join(installDir, "virtual-camera", "MirrPaneVirtualCamera.dll"))
	if err != nil {
		t.Fatal(err)
	}
	if got := readRegString(t, inprocPath, ""); got != bundledAbs {
		t.Fatalf("InprocServer32 after update = %q, want %q", got, bundledAbs)
	}
	view.Frame()
	if !hasExactText(view, "已安裝") {
		t.Fatalf("updated status missing: %v", view.Texts())
	}

	// Removing clears the registration and offers install again.
	if err := view.Click("移除"); err != nil {
		t.Fatalf("clicking 移除: %v", err)
	}
	if !hasExactText(view, "已移除虛擬攝影機「鏡屏 MirrPane」") {
		t.Fatalf("remove toast missing: %v", view.Texts())
	}
	if vircamInstancePresent(classes) {
		t.Fatal("device Instance key survived remove")
	}
	view.Frame()
	if !hasExactText(view, "未安裝") {
		t.Fatalf("not-installed status missing after remove: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "安裝虛擬攝影機"); !ok {
		t.Fatalf("install button missing after remove: %v", view.Texts())
	}

	// A build without the bundled DLL explains it and offers no install.
	if err := os.Remove(filepath.Join(installDir, "virtual-camera", "MirrPaneVirtualCamera.dll")); err != nil {
		t.Fatal(err)
	}
	a.invalidateVircamStatus()
	view.Frame()
	if !hasExactText(view, "此建置未隨附虛擬攝影機元件") {
		t.Fatalf("missing bundled DLL status missing: %v", view.Texts())
	}
	for _, label := range []string{"安裝虛擬攝影機", "更新虛擬攝影機", "重新安裝虛擬攝影機", "移除"} {
		if _, ok := view.AccessByRole(ui.RoleButton, label); ok {
			t.Fatalf("missing bundled DLL still offered %q: %v", label, view.Texts())
		}
	}
}

// The CLSID, category CLSID, friendly name and FilterData bytes are shared by
// the Go registration, the filter's DllRegisterServer, its self-test and the
// installer's uninstall entries. This test reads the C++ source and the
// installer script so a change to one copy cannot silently drift from the
// others (the C++ self-test exercises DllRegisterServer against a scratch
// key; this ties that side to the Go constants).
func TestVirtualCameraConstantsMatchFilter(t *testing.T) {
	read := func(parts ...string) string {
		t.Helper()
		p := filepath.Join(parts...)
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(data)
	}
	cpp := read("..", "..", "..", "virtual-camera", "src", "mirrpane_vircam.cpp")
	iss := read("..", "..", "..", "installer", "MirrPane.iss")

	if !strings.Contains(cpp, `kFriendlyName[] = L"`+vircamFriendlyName+`"`) {
		t.Errorf("mirrpane_vircam.cpp friendly name does not match %q", vircamFriendlyName)
	}

	// The GUID literal in the C++ source must spell out vircamCLSID.
	parts := strings.Split(strings.Trim(vircamCLSID, "{}"), "-")
	if len(parts) != 5 || len(parts[3]) != 4 || len(parts[4]) != 12 {
		t.Fatalf("vircamCLSID %q is not a GUID", vircamCLSID)
	}
	data4Hex := parts[3] + parts[4]
	var data4 []string
	for i := 0; i < 16; i += 2 {
		data4 = append(data4, "0x"+strings.ToLower(data4Hex[i:i+2]))
	}
	wantLiteral := fmt.Sprintf("{0x%s, 0x%s, 0x%s, {%s}}", strings.ToLower(parts[0]), strings.ToLower(parts[1]),
		strings.ToLower(parts[2]), strings.Join(data4, ", "))
	if !strings.Contains(strings.ToLower(cpp), wantLiteral) {
		t.Errorf("mirrpane_vircam.cpp kVircamCLSID does not match %s (want literal %s)", vircamCLSID, wantLiteral)
	}
	if !strings.Contains(cpp, `L"CLSID\\`+vircamCLSID+`"`) {
		t.Errorf("mirrpane_vircam.cpp kClsidKey does not use %s", vircamCLSID)
	}
	if !strings.Contains(cpp, `L"CLSID\\`+vircamCategoryCLSID+`\\Instance\\`+vircamCLSID+`"`) {
		t.Errorf("mirrpane_vircam.cpp kCategoryKey does not use %s\\Instance\\%s", vircamCategoryCLSID, vircamCLSID)
	}
	if !strings.Contains(cpp, `L"`+vircamCLSID+`"`) {
		t.Errorf("mirrpane_vircam.cpp DllRegisterServer does not write %s as the Instance CLSID", vircamCLSID)
	}

	// The FilterData blob in the C++ source must equal the Go bytes.
	idx := strings.Index(cpp, "kFilterData[] = {")
	if idx < 0 {
		t.Fatal("mirrpane_vircam.cpp has no kFilterData array")
	}
	end := strings.Index(cpp[idx:], "};")
	if end < 0 {
		t.Fatal("mirrpane_vircam.cpp kFilterData array is not terminated")
	}
	block := cpp[idx : idx+end]
	hexRe := regexp.MustCompile(`0x([0-9A-Fa-f]{2})`)
	var got []byte
	for _, m := range hexRe.FindAllStringSubmatch(block, -1) {
		v, err := strconv.ParseUint(m[1], 16, 8)
		if err != nil {
			t.Fatalf("parse kFilterData byte %q: %v", m[1], err)
		}
		got = append(got, byte(v))
	}
	if !bytes.Equal(got, vircamFilterData) {
		t.Errorf("mirrpane_vircam.cpp kFilterData = %d bytes %x, want %d bytes %x", len(got), got, len(vircamFilterData), vircamFilterData)
	}

	// Inno Setup escapes a literal { as {{.
	for _, want := range []string{
		`Software\Classes\CLSID\{` + vircamCLSID,
		`Software\Classes\CLSID\{` + vircamCategoryCLSID + `\Instance\{` + vircamCLSID,
	} {
		if !strings.Contains(iss, want) {
			t.Errorf("installer/MirrPane.iss does not contain %q", want)
		}
	}
}

// The receiver's virtualCamera flag reaches the settings card: a change alone
// rebuilds the window, and the sidecar state decodes the field while older
// receivers omit it.
func TestSnapshotUIChangedTracksVirtualCamera(t *testing.T) {
	baseState := guardWaitingState()
	baseState.ObsURL = "http://127.0.0.1:47821/live.flv"
	base := Snapshot{Phase: PhaseWaiting, State: &baseState}

	sameState := baseState
	if snapshotUIChanged(base, Snapshot{Phase: PhaseWaiting, State: &sameState}, false) {
		t.Fatal("unchanged virtualCamera rebuilt the window")
	}
	inUse := baseState
	inUse.VirtualCamera = true
	if !snapshotUIChanged(base, Snapshot{Phase: PhaseWaiting, State: &inUse}, false) {
		t.Fatal("virtualCamera false -> true did not count as a UI change")
	}
	if !snapshotUIChanged(Snapshot{Phase: PhaseWaiting, State: &inUse}, base, false) {
		t.Fatal("virtualCamera true -> false did not count as a UI change")
	}

	var st ReceiverState
	if err := json.Unmarshal([]byte(`{"status":"live","virtualCamera":true}`), &st); err != nil || !st.VirtualCamera {
		t.Fatalf("unmarshal virtualCamera: %v %+v", err, st)
	}
	var omitted ReceiverState
	if err := json.Unmarshal([]byte(`{"status":"live"}`), &omitted); err != nil || omitted.VirtualCamera {
		t.Fatalf("unmarshal without virtualCamera: %v %+v", err, omitted)
	}
}

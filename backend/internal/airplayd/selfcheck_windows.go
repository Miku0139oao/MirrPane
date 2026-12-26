//go:build windows

package airplayd

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// hideSelfCheckWindow keeps the `adb version` helper from flashing a console
// window when the GUI-subsystem executable runs the self-check.
func hideSelfCheckWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

// D3D11 probe constants from d3d11.h / dxgicommon.h.
const (
	d3d11SDKVersion               = 7
	d3d11DriverTypeHardware       = 1
	d3d11CreateDeviceVideoSupport = 0x800
)

var (
	modSelfCheckD3D11     = windows.NewLazySystemDLL("d3d11.dll")
	procD3D11CreateDevice = modSelfCheckD3D11.NewProc("D3D11CreateDevice")

	// IID_ID3D11VideoDevice: a D3D11 device created with video support must
	// expose it for FFmpeg's h264_d3d11va2 decoder to work.
	iidSelfCheckID3D11VideoDevice = windows.GUID{
		Data1: 0x10ec4d5b, Data2: 0x975a, Data3: 0x4689,
		Data4: [8]byte{0xb9, 0xe4, 0xd0, 0xaa, 0xc3, 0x0f, 0xe3, 0x33},
	}
)

// selfCheckCOM is the leading vtable pointer of a COM interface, matching the
// layout of a COM object pointer returned by D3D11CreateDevice / QueryInterface.
type selfCheckCOM struct {
	vtbl *uintptr
}

func (o *selfCheckCOM) method(index uintptr) uintptr {
	return *(*uintptr)(unsafe.Add(unsafe.Pointer(o.vtbl), index*unsafe.Sizeof(uintptr(0))))
}

func (o *selfCheckCOM) release() {
	if o == nil {
		return
	}
	_, _, _ = syscall.SyscallN(o.method(2), uintptr(unsafe.Pointer(o)))
}

func (o *selfCheckCOM) queryInterface(iid *windows.GUID) *selfCheckCOM {
	if o == nil {
		return nil
	}
	var out *selfCheckCOM
	hr, _, _ := syscall.SyscallN(o.method(0),
		uintptr(unsafe.Pointer(o)),
		uintptr(unsafe.Pointer(iid)),
		uintptr(unsafe.Pointer(&out)))
	if int32(uint32(hr)) < 0 || out == nil {
		return nil
	}
	return out
}

// selfCheckD3D11Available creates and immediately releases a hardware D3D11
// device with video support, then asks it for ID3D11VideoDevice. That is the
// device path FFmpeg's D3D11VA hardware decoder uses, so a success here means
// hardware decoding can be initialized. No state is changed.
func selfCheckD3D11Available() (string, error) {
	if err := procD3D11CreateDevice.Find(); err != nil {
		return "", fmt.Errorf("載入 d3d11.dll：%w", err)
	}
	levels := [...]uint32{
		0xb100, // D3D_FEATURE_LEVEL_11_1
		0xb000, // D3D_FEATURE_LEVEL_11_0
		0xa100, // D3D_FEATURE_LEVEL_10_1
		0xa000, // D3D_FEATURE_LEVEL_10_0
	}
	var device, context *selfCheckCOM
	var level uint32
	hr, _, _ := procD3D11CreateDevice.Call(
		0,
		d3d11DriverTypeHardware,
		0,
		d3d11CreateDeviceVideoSupport,
		uintptr(unsafe.Pointer(&levels[0])),
		uintptr(len(levels)),
		d3d11SDKVersion,
		uintptr(unsafe.Pointer(&device)),
		uintptr(unsafe.Pointer(&level)),
		uintptr(unsafe.Pointer(&context)),
	)
	if context != nil {
		defer context.release()
	}
	if device != nil {
		defer device.release()
	}
	if int32(uint32(hr)) < 0 {
		return "", fmt.Errorf("D3D11CreateDevice 失敗（HRESULT 0x%08X）", uint32(hr))
	}
	if device == nil {
		return "", errors.New("D3D11CreateDevice 沒有建立裝置")
	}
	video := device.queryInterface(&iidSelfCheckID3D11VideoDevice)
	if video == nil {
		return "", errors.New("D3D11 裝置不支援視訊解碼介面 (ID3D11VideoDevice)")
	}
	video.release()
	return fmt.Sprintf("D3D11 視訊裝置可用（feature level 0x%X）", level), nil
}

// Virtual camera registration keys, matching
// cmd/mirrpane/vircam_windows.go and virtual-camera/src/mirrpane_vircam.cpp.
const (
	selfCheckVircamCLSID             = "{7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57}"
	selfCheckVircamCategoryCLSID     = "{860BB310-5D01-11d0-BD3B-00A0C911CE86}" // CLSID_VideoInputDeviceCategory
	selfCheckVircamProgramDataSubdir = `MirrPane\virtual-camera`
	selfCheckVircamModule            = "MirrPaneVirtualCamera.dll"
)

// vircamRegState is the read-only registration state of one class root.
type vircamRegState struct {
	Supported       bool
	Registered      bool
	InprocPresent   bool
	InstancePresent bool
	InprocPath      string
	ThreadingModel  string
}

func selfCheckRegString(hive registry.Key, path, value string) (string, bool) {
	k, err := registry.OpenKey(hive, path, registry.QUERY_VALUE)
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

func selfCheckRegKeyExists(hive registry.Key, path string) bool {
	k, err := registry.OpenKey(hive, path, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	k.Close()
	return true
}

// readVircamRegistration reads one DirectShow class root without writing
// anything. classes is normally `Software\Classes`; tests point it at a
// scratch HKCU key.
func readVircamRegistration(hive registry.Key, classes string) vircamRegState {
	state := vircamRegState{Supported: true}
	clsid := classes + `\CLSID\` + selfCheckVircamCLSID
	inproc := clsid + `\InprocServer32`
	if path, ok := selfCheckRegString(hive, inproc, ""); ok {
		state.InprocPath = path
		state.InprocPresent = true
	}
	state.ThreadingModel, _ = selfCheckRegString(hive, inproc, "ThreadingModel")
	instance := classes + `\CLSID\` + selfCheckVircamCategoryCLSID + `\Instance\` + selfCheckVircamCLSID
	state.InstancePresent = selfCheckRegKeyExists(hive, instance)
	state.Registered = state.InprocPresent || state.InstancePresent
	return state
}

func selfCheckSamePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return strings.EqualFold(filepath.Clean(aa), filepath.Clean(bb))
}

// selfCheckVircamItem turns one registration snapshot into a report item.
// expected is the DLL path this build should register there: the bundled DLL
// for the per-user root, the machine-readable ProgramData copy for HKLM.
func selfCheckVircamItem(id, name string, reg vircamRegState, expected string) SelfCheckItem {
	if !reg.Supported {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckSkip, Detail: "僅 Windows 支援"}
	}
	if !reg.Registered {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckOK, Detail: "未登錄"}
	}
	if !reg.InprocPresent || !reg.InstancePresent {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckWarn, Detail: "登錄不完整（InprocServer32 或裝置 Instance 缺少）"}
	}
	if reg.ThreadingModel != "Both" {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckWarn,
			Detail: fmt.Sprintf("登錄值不完整（ThreadingModel=%q，應為 \"Both\"）", reg.ThreadingModel)}
	}
	info, err := os.Stat(reg.InprocPath)
	if err != nil || info.IsDir() {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckWarn,
			Detail: fmt.Sprintf("指向不存在的檔案：%s", reg.InprocPath)}
	}
	if expected != "" && !selfCheckSamePath(reg.InprocPath, expected) {
		detail := fmt.Sprintf("指向舊路徑：%s（應為 %s）", reg.InprocPath, expected)
		if strings.Contains(strings.ToLower(reg.InprocPath), `\appdata\local\`) {
			detail = fmt.Sprintf("指向使用者目錄（AppData\\Local）的舊路徑：%s（應為 %s）", reg.InprocPath, expected)
		}
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckWarn, Detail: detail}
	}
	return SelfCheckItem{ID: id, Name: name, Status: SelfCheckOK, Detail: "已登錄 → " + reg.InprocPath}
}

func selfCheckVircamProgramDataPath() string {
	dir := strings.TrimSpace(os.Getenv("ProgramData"))
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, selfCheckVircamProgramDataSubdir, selfCheckVircamModule)
}

// selfCheckVircamItems reports the HKCU (per-user) and HKLM (machine-wide)
// virtual camera registrations read-only, flagging stale, incomplete or
// user-profile machine paths.
func selfCheckVircamItems(installDir string) []SelfCheckItem {
	machine := readVircamRegistration(registry.LOCAL_MACHINE, `Software\Classes`)
	user := readVircamRegistration(registry.CURRENT_USER, `Software\Classes`)
	bundled := ""
	if installDir != "" {
		bundled = filepath.Join(installDir, "virtual-camera", selfCheckVircamModule)
	}
	return []SelfCheckItem{
		selfCheckVircamItem("vircam_machine_registration", "虛擬攝影機（全系統）", machine, selfCheckVircamProgramDataPath()),
		selfCheckVircamItem("vircam_user_registration", "虛擬攝影機（目前使用者）", user, bundled),
	}
}

//go:build windows

package airplayd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// newSelfCheckScratchClasses isolates the registry tests in a scratch HKCU
// tree so no real DirectShow registration is read or written.
func newSelfCheckScratchClasses(t *testing.T) string {
	t.Helper()
	base := fmt.Sprintf(`Software\MirrPaneTest-selfcheck-%d`, os.Getpid())
	classes := base + `\Classes`
	instanceParent := classes + `\CLSID\` + selfCheckVircamCategoryCLSID + `\Instance`
	clsid := classes + `\CLSID\` + selfCheckVircamCLSID
	cleanup := func() {
		_ = registry.DeleteKey(registry.CURRENT_USER, instanceParent+`\`+selfCheckVircamCLSID)
		_ = registry.DeleteKey(registry.CURRENT_USER, instanceParent)
		_ = registry.DeleteKey(registry.CURRENT_USER, classes+`\CLSID\`+selfCheckVircamCategoryCLSID)
		_ = registry.DeleteKey(registry.CURRENT_USER, clsid+`\InprocServer32`)
		_ = registry.DeleteKey(registry.CURRENT_USER, clsid)
		_ = registry.DeleteKey(registry.CURRENT_USER, classes+`\CLSID`)
		_ = registry.DeleteKey(registry.CURRENT_USER, classes)
		_ = registry.DeleteKey(registry.CURRENT_USER, base)
	}
	cleanup()
	t.Cleanup(cleanup)
	return classes
}

func selfCheckRegCreate(t *testing.T, path string) registry.Key {
	t.Helper()
	k, _, err := registry.CreateKey(registry.CURRENT_USER, path, registry.SET_VALUE|registry.CREATE_SUB_KEY)
	if err != nil {
		t.Fatalf("create HKCU\\%s: %v", path, err)
	}
	return k
}

func selfCheckRegSet(t *testing.T, path, value, data string) {
	t.Helper()
	k := selfCheckRegCreate(t, path)
	if err := k.SetStringValue(value, data); err != nil {
		k.Close()
		t.Fatalf("set HKCU\\%s\\%s: %v", path, value, err)
	}
	k.Close()
}

func TestReadVircamRegistrationReadOnly(t *testing.T) {
	classes := newSelfCheckScratchClasses(t)

	empty := readVircamRegistration(registry.CURRENT_USER, classes)
	if !empty.Supported || empty.Registered || empty.InprocPresent || empty.InstancePresent || empty.InprocPath != "" {
		t.Fatalf("empty root = %+v, want supported and unregistered", empty)
	}

	// A bare CLSID key without InprocServer32 is not a usable registration.
	selfCheckRegSet(t, classes+`\CLSID\`+selfCheckVircamCLSID, "", "鏡屏 MirrPane")
	if got := readVircamRegistration(registry.CURRENT_USER, classes); got.Registered || got.InprocPresent || got.InstancePresent {
		t.Fatalf("bare CLSID key = %+v, want unregistered", got)
	}

	// An Instance key alone is a partial registration.
	instance := classes + `\CLSID\` + selfCheckVircamCategoryCLSID + `\Instance\` + selfCheckVircamCLSID
	selfCheckRegSet(t, instance, "FriendlyName", "鏡屏 MirrPane")
	partial := readVircamRegistration(registry.CURRENT_USER, classes)
	if !partial.Registered || partial.InprocPresent || !partial.InstancePresent {
		t.Fatalf("instance-only root = %+v, want registered with missing InprocServer32", partial)
	}

	inproc := classes + `\CLSID\` + selfCheckVircamCLSID + `\InprocServer32`
	selfCheckRegSet(t, inproc, "", `C:\ProgramData\MirrPane\virtual-camera\MirrPaneVirtualCamera.dll`)
	selfCheckRegSet(t, inproc, "ThreadingModel", "Both")
	full := readVircamRegistration(registry.CURRENT_USER, classes)
	if !full.Registered || !full.InprocPresent || !full.InstancePresent || full.ThreadingModel != "Both" ||
		full.InprocPath != `C:\ProgramData\MirrPane\virtual-camera\MirrPaneVirtualCamera.dll` {
		t.Fatalf("complete root = %+v", full)
	}

	// The read leaves the keys untouched.
	if got, ok := selfCheckRegString(registry.CURRENT_USER, inproc, ""); !ok || got != `C:\ProgramData\MirrPane\virtual-camera\MirrPaneVirtualCamera.dll` {
		t.Fatalf("InprocServer32 after read = %q (ok=%v)", got, ok)
	}
}

func TestSelfCheckVircamItemStatuses(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "MirrPaneVirtualCamera.dll")
	writeSelfCheckTestFile(t, existing)
	missing := filepath.Join(dir, "gone", "MirrPaneVirtualCamera.dll")
	other := filepath.Join(dir, "old", "MirrPaneVirtualCamera.dll")
	writeSelfCheckTestFile(t, other)
	legacy := filepath.Join(dir, "AppData", "Local", "Programs", "MirrPane", "virtual-camera", "MirrPaneVirtualCamera.dll")
	writeSelfCheckTestFile(t, legacy)

	complete := func(path string) vircamRegState {
		return vircamRegState{Supported: true, Registered: true, InprocPresent: true, InstancePresent: true, InprocPath: path, ThreadingModel: "Both"}
	}
	for _, tc := range []struct {
		name     string
		reg      vircamRegState
		expected string
		status   SelfCheckStatus
		want     []string
	}{
		{"unsupported", vircamRegState{}, existing, SelfCheckSkip, []string{"僅 Windows"}},
		{"not registered", vircamRegState{Supported: true}, existing, SelfCheckOK, []string{"未登錄"}},
		{"missing inproc", vircamRegState{Supported: true, Registered: true, InstancePresent: true}, existing, SelfCheckWarn, []string{"不完整"}},
		{"missing instance", vircamRegState{Supported: true, Registered: true, InprocPresent: true, InprocPath: existing, ThreadingModel: "Both"}, existing, SelfCheckWarn, []string{"不完整"}},
		{"wrong threading model", vircamRegState{Supported: true, Registered: true, InprocPresent: true, InstancePresent: true, InprocPath: existing, ThreadingModel: "Apartment"}, existing, SelfCheckWarn, []string{"ThreadingModel", "Both"}},
		{"missing file", complete(missing), missing, SelfCheckWarn, []string{"不存在的檔案", missing}},
		{"old path", complete(other), existing, SelfCheckWarn, []string{"舊路徑", existing}},
		{"user profile machine path", complete(legacy), existing, SelfCheckWarn, []string{"使用者目錄", "AppData\\Local", legacy}},
		{"matches expected", complete(existing), existing, SelfCheckOK, []string{"已登錄", existing}},
		{"no expected path still ok", complete(existing), "", SelfCheckOK, []string{"已登錄"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := selfCheckVircamItem("vircam_machine_registration", "虛擬攝影機（全系統）", tc.reg, tc.expected)
			if item.Status != tc.status {
				t.Fatalf("status = %s (%s), want %s", item.Status, item.Detail, tc.status)
			}
			for _, want := range tc.want {
				if !strings.Contains(item.Detail, want) {
					t.Errorf("detail = %q, missing %q", item.Detail, want)
				}
			}
		})
	}
}

// End to end for one root: scratch registry + temp ProgramData + real files.
func TestSelfCheckVircamScratchRootPipeline(t *testing.T) {
	classes := newSelfCheckScratchClasses(t)
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)

	expected := selfCheckVircamProgramDataPath()
	if expected == "" || !strings.Contains(expected, `MirrPane\virtual-camera\MirrPaneVirtualCamera.dll`) {
		t.Fatalf("ProgramData path = %q", expected)
	}
	writeSelfCheckTestFile(t, expected)
	inproc := classes + `\CLSID\` + selfCheckVircamCLSID + `\InprocServer32`
	instance := classes + `\CLSID\` + selfCheckVircamCategoryCLSID + `\Instance\` + selfCheckVircamCLSID
	selfCheckRegSet(t, inproc, "", expected)
	selfCheckRegSet(t, inproc, "ThreadingModel", "Both")
	selfCheckRegSet(t, instance, "FriendlyName", "鏡屏 MirrPane")

	reg := readVircamRegistration(registry.CURRENT_USER, classes)
	item := selfCheckVircamItem("vircam_machine_registration", "虛擬攝影機（全系統）", reg, expected)
	if item.Status != SelfCheckOK || !strings.Contains(item.Detail, expected) {
		t.Fatalf("matching scratch registration = %+v, want ok at %s", item, expected)
	}

	// A machine registration left pointing at a user-profile install folder is
	// flagged as outdated, which is what the C3 migration must report.
	bundled := filepath.Join(programData, "Users", "someone", "AppData", "Local", "Programs", "MirrPane", "virtual-camera", "MirrPaneVirtualCamera.dll")
	writeSelfCheckTestFile(t, bundled)
	selfCheckRegSet(t, inproc, "", bundled)
	reg = readVircamRegistration(registry.CURRENT_USER, classes)
	item = selfCheckVircamItem("vircam_machine_registration", "虛擬攝影機（全系統）", reg, expected)
	if item.Status != SelfCheckWarn || !strings.Contains(item.Detail, "使用者目錄") {
		t.Fatalf("legacy user-profile registration = %+v, want warn about the user profile", item)
	}

	// Without ProgramData the expected path is unknown, but the existing file
	// is still reported as registered.
	t.Setenv("ProgramData", "")
	if got := selfCheckVircamProgramDataPath(); got != "" {
		t.Fatalf("ProgramData path without env = %q, want empty", got)
	}
	reg = readVircamRegistration(registry.CURRENT_USER, classes)
	item = selfCheckVircamItem("vircam_machine_registration", "虛擬攝影機（全系統）", reg, selfCheckVircamProgramDataPath())
	if item.Status != SelfCheckOK || !strings.Contains(item.Detail, bundled) {
		t.Fatalf("registration without ProgramData = %+v", item)
	}
}

// The D3D11 probe creates and releases a device; on a headless machine it may
// legitimately report unavailable (software decoding is the fallback), so the
// test only requires a clean result without panics and a useful message.
func TestSelfCheckD3D11ProbeReturnsCleanResult(t *testing.T) {
	detail, err := selfCheckD3D11Available()
	if err != nil {
		if strings.TrimSpace(err.Error()) == "" {
			t.Fatal("D3D11 probe failed with an empty error")
		}
		t.Logf("D3D11 unavailable on this machine: %v", err)
		return
	}
	if !strings.Contains(detail, "feature level") {
		t.Fatalf("D3D11 detail = %q, want the feature level", detail)
	}
}

func writeSelfCheckTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("dll"), 0o644); err != nil {
		t.Fatal(err)
	}
}

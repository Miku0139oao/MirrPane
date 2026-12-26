package airplayd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/audioout"
	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed"
)

var selfCheckTestNow = time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)

// recordingSelfCheckDeps returns deps whose checks all pass and record what
// they were asked, so a test can assert the exact probe targets.
type selfCheckCalls struct {
	inspectPaths []string
	vircamDirs   []string
	adbPaths     []string
	tcpAddrs     []string
	udpAddrs     []string
	audioListed  bool
	audioDefault bool
	h264Asked    bool
	versionAsked bool
}

func allOKSelfCheckDeps(calls *selfCheckCalls) selfCheckDeps {
	return selfCheckDeps{
		ffmpegFind: func() (string, error) { return `C:\MirrPane\ffmpeg\runtime-test`, nil },
		decodeVersion: func() string {
			calls.versionAsked = true
			return "N-129166-gae9f4540cb-20261223"
		},
		d3d11Available: func() (string, error) { return "D3D11 視訊裝置可用（feature level 0xB000）", nil },
		h264Encoder: func() bool {
			calls.h264Asked = true
			return true
		},
		audioDevices: func() ([]audioout.OutputDevice, error) {
			calls.audioListed = true
			return []audioout.OutputDevice{{Name: "喇叭 (Realtek(R) Audio)", ID: 0}, {Name: "耳機", ID: 1}}, nil
		},
		defaultAudio: func() (audioout.OutputDevice, error) {
			calls.audioDefault = true
			return audioout.OutputDevice{Name: "喇叭 (Realtek(R) Audio)", ID: 0}, nil
		},
		adbFind: func() (string, error) { return `C:\tools\adb.exe`, nil },
		adbVersion: func(path string) (string, error) {
			calls.adbPaths = append(calls.adbPaths, path)
			return "Android Debug Bridge version 1.0.41", nil
		},
		inspectDLL: func(path string) (obsfeed.DLLInfo, error) {
			calls.inspectPaths = append(calls.inspectPaths, path)
			return obsfeed.DLLInfo{Protocol: obsfeed.Version, Magic: obsfeed.Magic}, nil
		},
		vircamItems: func(installDir string) []SelfCheckItem {
			calls.vircamDirs = append(calls.vircamDirs, installDir)
			return []SelfCheckItem{
				{ID: "vircam_machine_registration", Name: "虛擬攝影機（全系統）", Status: SelfCheckOK, Detail: "未登錄"},
				{ID: "vircam_user_registration", Name: "虛擬攝影機（目前使用者）", Status: SelfCheckOK, Detail: "未登錄"},
			}
		},
		tcpFree: func(addr string) bool {
			calls.tcpAddrs = append(calls.tcpAddrs, addr)
			return true
		},
		udpFree: func(addr string) bool {
			calls.udpAddrs = append(calls.udpAddrs, addr)
			return true
		},
		lan: func() (selfCheckLAN, error) {
			return selfCheckLAN{
				Interface: "Wi-Fi", Index: 7,
				IPv4: []string{"192.168.1.20"},
				IPv6: []string{"2001:db8::20"},
			}, nil
		},
		now: func() time.Time { return selfCheckTestNow },
	}
}

func selfCheckItemByID(t *testing.T, report SelfCheckReport, id string) SelfCheckItem {
	t.Helper()
	for _, it := range report.Items {
		if it.ID == id {
			return it
		}
	}
	t.Fatalf("report has no item %q; items: %+v", id, report.Items)
	return SelfCheckItem{}
}

func TestSelfCheckAllGreen(t *testing.T) {
	installDir := t.TempDir()
	var calls selfCheckCalls
	deps := allOKSelfCheckDeps(&calls)
	report := runSelfCheck(deps, SelfCheckOptions{InstallDir: installDir})

	if got := report.ExitCode(); got != 0 {
		t.Fatalf("ExitCode = %d, want 0 for an all-green report", got)
	}
	if report.Summary.OK != len(report.Items) || report.Summary.Warn != 0 || report.Summary.Fail != 0 || report.Summary.Skip != 0 {
		t.Fatalf("summary = %+v for %d items, want all ok", report.Summary, len(report.Items))
	}
	if !report.GeneratedAt.Equal(selfCheckTestNow) || report.GeneratedAt.Location() != time.UTC {
		t.Fatalf("GeneratedAt = %v, want %v UTC", report.GeneratedAt, selfCheckTestNow)
	}
	var ids []string
	for _, it := range report.Items {
		ids = append(ids, it.ID)
		if it.Status != SelfCheckOK {
			t.Errorf("item %s status = %s (%s), want ok", it.ID, it.Status, it.Detail)
		}
		if it.Name == "" || it.Detail == "" {
			t.Errorf("item %s missing name/detail: %+v", it.ID, it)
		}
	}
	wantIDs := []string{
		"ffmpeg_runtime", "ffmpeg_version", "h264_encoder", "d3d11va",
		"audio_output", "adb", "virtual_camera_dll", "obs_plugin_dll",
		"vircam_machine_registration", "vircam_user_registration",
		"tcp_7000", "tcp_47821", "udp_47822", "lan_interface",
	}
	if !slices.Equal(ids, wantIDs) {
		t.Fatalf("item order = %v, want %v", ids, wantIDs)
	}

	if got := selfCheckItemByID(t, report, "ffmpeg_runtime").Detail; got != `C:\MirrPane\ffmpeg\runtime-test` {
		t.Fatalf("runtime detail = %q", got)
	}
	if got := selfCheckItemByID(t, report, "ffmpeg_version").Detail; got != "N-129166-gae9f4540cb-20261223" {
		t.Fatalf("version detail = %q", got)
	}
	if detail := selfCheckItemByID(t, report, "h264_encoder").Detail; !strings.Contains(detail, "h264_mf") {
		t.Fatalf("h264 detail = %q", detail)
	}
	if detail := selfCheckItemByID(t, report, "audio_output").Detail; !strings.Contains(detail, "2 個裝置") ||
		!strings.Contains(detail, "喇叭 (Realtek(R) Audio)") || !strings.Contains(detail, "預設：喇叭 (Realtek(R) Audio)") {
		t.Fatalf("audio detail = %q", detail)
	}
	if detail := selfCheckItemByID(t, report, "adb").Detail; detail != `C:\tools\adb.exe（Android Debug Bridge version 1.0.41）` {
		t.Fatalf("adb detail = %q", detail)
	}
	if detail := selfCheckItemByID(t, report, "virtual_camera_dll").Detail; !strings.Contains(detail, fmt.Sprintf("v%d", obsfeed.Version)) {
		t.Fatalf("virtual camera DLL detail = %q", detail)
	}
	if detail := selfCheckItemByID(t, report, "obs_plugin_dll").Detail; !strings.Contains(detail, fmt.Sprintf("v%d", obsfeed.Version)) {
		t.Fatalf("OBS plugin DLL detail = %q", detail)
	}
	// The LAN item carries the adapter name, index and both address families.
	lanDetail := selfCheckItemByID(t, report, "lan_interface").Detail
	for _, want := range []string{"Wi-Fi", "index 7", "192.168.1.20", "2001:db8::20"} {
		if !strings.Contains(lanDetail, want) {
			t.Errorf("lan detail = %q, missing %q", lanDetail, want)
		}
	}

	absInstall, err := filepath.Abs(installDir)
	if err != nil {
		t.Fatal(err)
	}
	wantInspect := []string{
		filepath.Join(absInstall, "virtual-camera", "MirrPaneVirtualCamera.dll"),
		filepath.Join(absInstall, "obs-plugin", "MirrPaneOBS.dll"),
	}
	if !slices.Equal(calls.inspectPaths, wantInspect) {
		t.Fatalf("InspectDLL paths = %v, want %v", calls.inspectPaths, wantInspect)
	}
	if !slices.Equal(calls.vircamDirs, []string{absInstall}) {
		t.Fatalf("vircam dirs = %v, want [%s]", calls.vircamDirs, absInstall)
	}
	if !slices.Equal(calls.adbPaths, []string{`C:\tools\adb.exe`}) {
		t.Fatalf("adb version paths = %v", calls.adbPaths)
	}
	if !slices.Equal(calls.tcpAddrs, []string{":7000", "127.0.0.1:47821"}) {
		t.Fatalf("TCP probe addresses = %v, want :7000 and 127.0.0.1:47821", calls.tcpAddrs)
	}
	if !slices.Equal(calls.udpAddrs, []string{":47822"}) {
		t.Fatalf("UDP probe addresses = %v, want :47822", calls.udpAddrs)
	}
	if !calls.audioListed || !calls.audioDefault || !calls.versionAsked || !calls.h264Asked {
		t.Fatalf("missing probe calls: %+v", calls)
	}
}

func TestSelfCheckWarningsAndFailures(t *testing.T) {
	var calls selfCheckCalls
	deps := allOKSelfCheckDeps(&calls)
	deps.ffmpegFind = func() (string, error) { return "", errors.New("FFmpeg: compatible shared runtime not found") }
	deps.h264Encoder = func() bool {
		calls.h264Asked = true
		return true
	}
	deps.d3d11Available = func() (string, error) { return "", errors.New("no D3D11 device") }
	deps.audioDevices = func() ([]audioout.OutputDevice, error) { return nil, errors.New("winmm unavailable") }
	deps.adbFind = func() (string, error) { return "", errors.New("adb: executable not found") }
	deps.adbVersion = func(string) (string, error) {
		t.Fatal("adb version was run even though adb was not found")
		return "", nil
	}
	deps.inspectDLL = func(path string) (obsfeed.DLLInfo, error) {
		if strings.Contains(path, "virtual-camera") {
			return obsfeed.DLLInfo{}, fmt.Errorf("open %s: %w", path, os.ErrNotExist)
		}
		return obsfeed.DLLInfo{Protocol: obsfeed.Version + 1, Magic: obsfeed.Magic}, nil
	}
	deps.vircamItems = func(string) []SelfCheckItem {
		return []SelfCheckItem{
			{ID: "vircam_machine_registration", Name: "虛擬攝影機（全系統）", Status: SelfCheckWarn, Detail: "指向舊路徑"},
			{ID: "vircam_user_registration", Name: "虛擬攝影機（目前使用者）", Status: SelfCheckSkip, Detail: "僅 Windows 支援"},
		}
	}
	deps.tcpFree = func(string) bool { return false }
	deps.udpFree = func(string) bool { return false }
	deps.lan = func() (selfCheckLAN, error) {
		return selfCheckLAN{}, errors.New("找不到可用的區網 IPv4 介面")
	}

	report := runSelfCheck(deps, SelfCheckOptions{InstallDir: t.TempDir()})
	if got := report.ExitCode(); got != 1 {
		t.Fatalf("ExitCode = %d, want 1 when a check failed", got)
	}
	want := map[string]SelfCheckStatus{
		"ffmpeg_runtime":              SelfCheckFail,
		"ffmpeg_version":              SelfCheckSkip,
		"h264_encoder":                SelfCheckSkip,
		"d3d11va":                     SelfCheckWarn,
		"audio_output":                SelfCheckWarn,
		"adb":                         SelfCheckWarn,
		"virtual_camera_dll":          SelfCheckWarn,
		"obs_plugin_dll":              SelfCheckFail,
		"vircam_machine_registration": SelfCheckWarn,
		"vircam_user_registration":    SelfCheckSkip,
		"tcp_7000":                    SelfCheckWarn,
		"tcp_47821":                   SelfCheckWarn,
		"udp_47822":                   SelfCheckWarn,
		"lan_interface":               SelfCheckFail,
	}
	for id, status := range want {
		if it := selfCheckItemByID(t, report, id); it.Status != status {
			t.Errorf("item %s status = %s (%s), want %s", id, it.Status, it.Detail, status)
		}
	}
	if report.Summary.Fail != 3 || report.Summary.Skip != 3 || report.Summary.Warn != 8 || report.Summary.OK != 0 {
		t.Fatalf("summary = %+v, want 3 fail, 3 skip, 8 warn", report.Summary)
	}
	if calls.versionAsked || calls.h264Asked {
		t.Fatalf("decode was probed without a runtime: version=%v h264=%v", calls.versionAsked, calls.h264Asked)
	}
	if got := selfCheckItemByID(t, report, "virtual_camera_dll").Detail; !strings.Contains(got, "未隨附") {
		t.Fatalf("missing DLL detail = %q", got)
	}
	obsDetail := selfCheckItemByID(t, report, "obs_plugin_dll").Detail
	for _, w := range []string{fmt.Sprintf("v%d", obsfeed.Version+1), fmt.Sprintf("v%d", obsfeed.Version), "重新安裝"} {
		if !strings.Contains(obsDetail, w) {
			t.Errorf("incompatible DLL detail = %q, missing %q", obsDetail, w)
		}
	}
	if got := selfCheckItemByID(t, report, "d3d11va").Detail; !strings.Contains(got, "no D3D11 device") {
		t.Fatalf("D3D11 warning detail = %q", got)
	}
	if got := selfCheckItemByID(t, report, "adb").Detail; !strings.Contains(got, "找不到 adb") {
		t.Fatalf("adb warning detail = %q", got)
	}
}

func TestSelfCheckDecodeVersionFailure(t *testing.T) {
	var calls selfCheckCalls
	deps := allOKSelfCheckDeps(&calls)
	deps.decodeVersion = func() string {
		calls.versionAsked = true
		return "unavailable: decode: incompatible avcodec-63.dll version 62.0.0 (requires ABI 63)"
	}
	deps.h264Encoder = func() bool {
		t.Fatal("encoder availability was probed after the runtime failed to load")
		return false
	}
	report := runSelfCheck(deps, SelfCheckOptions{InstallDir: t.TempDir()})
	if got := selfCheckItemByID(t, report, "ffmpeg_runtime").Status; got != SelfCheckOK {
		t.Fatalf("runtime status = %s, want ok", got)
	}
	ver := selfCheckItemByID(t, report, "ffmpeg_version")
	if ver.Status != SelfCheckFail || !strings.Contains(ver.Detail, "incompatible avcodec") || strings.HasPrefix(ver.Detail, "unavailable:") {
		t.Fatalf("version item = %+v, want fail with the loader reason without the prefix", ver)
	}
	if got := selfCheckItemByID(t, report, "h264_encoder").Status; got != SelfCheckSkip {
		t.Fatalf("encoder status = %s, want skip", got)
	}
	if report.ExitCode() != 1 {
		t.Fatal("ExitCode = 0 with a failed version check")
	}
}

func TestSelfCheckNativeDLLBranches(t *testing.T) {
	for _, tc := range []struct {
		name   string
		info   obsfeed.DLLInfo
		err    error
		status SelfCheckStatus
		want   string
	}{
		{"match", obsfeed.DLLInfo{Protocol: obsfeed.Version, Magic: obsfeed.Magic}, nil, SelfCheckOK, fmt.Sprintf("v%d", obsfeed.Version)},
		{"missing", obsfeed.DLLInfo{}, os.ErrNotExist, SelfCheckWarn, "未隨附"},
		{"unreadable", obsfeed.DLLInfo{}, errors.New("not a PE file"), SelfCheckFail, "not a PE file"},
		{"foreign protocol", obsfeed.DLLInfo{Protocol: obsfeed.Version + 1, Magic: obsfeed.Magic}, nil, SelfCheckFail, "協定"},
		{"foreign magic", obsfeed.DLLInfo{Protocol: obsfeed.Version, Magic: obsfeed.Magic ^ 1}, nil, SelfCheckFail, "magic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := selfCheckDeps{inspectDLL: func(string) (obsfeed.DLLInfo, error) { return tc.info, tc.err }}
			item := selfCheckNativeDLL(deps, "virtual_camera_dll", "虛擬攝影機元件", `C:\x\MirrPaneVirtualCamera.dll`, "此建置未隨附虛擬攝影機元件")
			if item.Status != tc.status || !strings.Contains(item.Detail, tc.want) {
				t.Fatalf("item = %+v, want status %s with %q", item, tc.status, tc.want)
			}
		})
	}

	// Without an install directory the bundled-component checks are skipped.
	items := selfCheckNativeDLLItems(selfCheckDeps{}, "")
	if len(items) != 2 || items[0].Status != SelfCheckSkip || items[1].Status != SelfCheckSkip {
		t.Fatalf("items without install dir = %+v", items)
	}
}

func TestFormatAndJSONSelfCheck(t *testing.T) {
	report := SelfCheckReport{
		GeneratedAt: selfCheckTestNow,
		Items: []SelfCheckItem{
			{ID: "a", Name: "短", Status: SelfCheckOK, Detail: "好"},
			{ID: "b", Name: "長名稱項目", Status: SelfCheckWarn, Detail: "注意"},
			{ID: "c", Name: "失敗項目", Status: SelfCheckFail, Detail: "壞了"},
			{ID: "d", Name: "略過", Status: SelfCheckSkip, Detail: "不適用"},
		},
		Summary: SelfCheckSummary{OK: 1, Warn: 1, Fail: 1, Skip: 1},
	}

	var table bytes.Buffer
	FormatSelfCheck(&table, report)
	text := table.String()
	for _, want := range []string{
		"OK    短", "WARN  長名稱項目", "FAIL  失敗項目", "SKIP  略過",
		"好", "注意", "壞了", "不適用",
		"合計：1 正常、1 警告、1 失敗、1 略過",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("table missing %q:\n%s", want, text)
		}
	}
	// The status column is the first column on every item line.
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if line == "" || strings.HasPrefix(line, "合計") {
			continue
		}
		status, _, ok := strings.Cut(line, " ")
		if !ok || !slices.Contains([]string{"OK", "WARN", "FAIL", "SKIP"}, status) {
			t.Errorf("table line %q does not start with a status", line)
		}
	}

	var encoded bytes.Buffer
	if err := WriteSelfCheckJSON(&encoded, report); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(encoded.String(), "<") {
		t.Fatalf("JSON escaped HTML: %s", encoded.String())
	}
	var decoded SelfCheckReport
	if err := json.Unmarshal(encoded.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal report JSON: %v\n%s", err, encoded.String())
	}
	if !decoded.GeneratedAt.Equal(selfCheckTestNow) || len(decoded.Items) != 4 || decoded.Summary != report.Summary {
		t.Fatalf("decoded = %+v, want round trip of %+v", decoded, report)
	}
	if decoded.Items[1].ID != "b" || decoded.Items[1].Status != SelfCheckWarn || decoded.Items[1].Detail != "注意" {
		t.Fatalf("decoded item = %+v", decoded.Items[1])
	}
}

func TestWriteSelfCheckOutput(t *testing.T) {
	report := SelfCheckReport{
		GeneratedAt: selfCheckTestNow,
		Items: []SelfCheckItem{
			{ID: "a", Name: "項目", Status: SelfCheckOK, Detail: "正常"},
			{ID: "b", Name: "壞", Status: SelfCheckFail, Detail: "失敗"},
		},
		Summary: SelfCheckSummary{OK: 1, Fail: 1},
	}
	logPath := filepath.Join(t.TempDir(), "logs", "self-check.txt")

	var stdout, stderr bytes.Buffer
	code := writeSelfCheckOutput(&stdout, &stderr, report, false, logPath)
	if code != 1 || stderr.Len() != 0 {
		t.Fatalf("table output: code=%d stderr=%q", code, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "OK    項目") || !strings.Contains(stdout.String(), "合計：1 正常、0 警告、1 失敗、0 略過") {
		t.Fatalf("table stdout = %q", stdout.String())
	}
	logged, err := os.ReadFile(logPath)
	if err != nil || string(logged) != stdout.String() {
		t.Fatalf("log file = %q (%v), want the human table %q", logged, err, stdout.String())
	}

	// JSON goes to stdout while the log file keeps the human table, and a
	// successful report exits 0.
	okReport := report
	okReport.Items = []SelfCheckItem{{ID: "a", Name: "項目", Status: SelfCheckOK, Detail: "正常"}}
	okReport.Summary = SelfCheckSummary{OK: 1}
	stdout.Reset()
	stderr.Reset()
	jsonLog := filepath.Join(t.TempDir(), "self-check.txt")
	code = writeSelfCheckOutput(&stdout, &stderr, okReport, true, jsonLog)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("JSON output: code=%d stderr=%q", code, stderr.String())
	}
	var decoded SelfCheckReport
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil || len(decoded.Items) != 1 || decoded.Summary.OK != 1 {
		t.Fatalf("JSON stdout = %q (%v)", stdout.String(), err)
	}
	logged, err = os.ReadFile(jsonLog)
	if err != nil || !strings.HasPrefix(string(logged), "OK    項目") {
		t.Fatalf("JSON-mode log file = %q (%v), want the human table", logged, err)
	}

	// A log path that cannot be created warns on stderr but still prints the
	// report and keeps the check's exit code.
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = writeSelfCheckOutput(&stdout, &stderr, report, false, filepath.Join(blocked, "logs", "self-check.txt"))
	if code != 1 || stdout.Len() == 0 || !strings.Contains(stderr.String(), "無法寫入") {
		t.Fatalf("blocked log output: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestSelfCheckPortProbes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if selfCheckTCPFree(addr) {
		ln.Close()
		t.Fatalf("TCP %s reported free while a listener was bound", addr)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	waitForFree(t, "TCP", addr, selfCheckTCPFree)

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	udpAddr := pc.LocalAddr().String()
	if selfCheckUDPFree(udpAddr) {
		pc.Close()
		t.Fatalf("UDP %s reported free while a socket was bound", udpAddr)
	}
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	waitForFree(t, "UDP", udpAddr, selfCheckUDPFree)
}

func waitForFree(t *testing.T, network, addr string, probe func(string) bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if probe(addr) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s %s stayed occupied after closing the listener", network, addr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSelfCheckADBVersionParsesFirstLine(t *testing.T) {
	// Exercise firstNonEmptyLine directly; running a real adb is left to the
	// CLI self-check.
	if got := firstNonEmptyLine("\r\nAndroid Debug Bridge version 1.0.41\r\nVersion 35.0.2\r\n"); got != "Android Debug Bridge version 1.0.41" {
		t.Fatalf("firstNonEmptyLine = %q", got)
	}
	if got := firstNonEmptyLine(" \n\t\n"); got != "" {
		t.Fatalf("blank output = %q, want empty", got)
	}
}

package airplayd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/adb"
	"github.com/Miku0139oao/MirrPane/backend/internal/audioout"
	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/ffmpeg"
	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
)

// Ports the receiver prefers when nothing overrides them. They match
// listenControl, listenLive and defaultSRTPort; the UDP port is the SRT output.
const (
	selfCheckControlTCPPort = 7000
	selfCheckLiveTCPPort    = 47821
	selfCheckSRTUDPPort     = 47822
	selfCheckADBTimeout     = 5 * time.Second
)

// SelfCheckStatus is the outcome of one self-check item.
type SelfCheckStatus string

const (
	SelfCheckOK   SelfCheckStatus = "ok"
	SelfCheckWarn SelfCheckStatus = "warn"
	SelfCheckFail SelfCheckStatus = "fail"
	SelfCheckSkip SelfCheckStatus = "skip"
)

// SelfCheckItem is one check with a stable machine-readable ID, a short human
// name and a one-line detail.
type SelfCheckItem struct {
	ID     string          `json:"id"`
	Name   string          `json:"name"`
	Status SelfCheckStatus `json:"status"`
	Detail string          `json:"detail,omitempty"`
}

// SelfCheckSummary counts the items by status.
type SelfCheckSummary struct {
	OK   int `json:"ok"`
	Warn int `json:"warn"`
	Fail int `json:"fail"`
	Skip int `json:"skip"`
}

// SelfCheckReport is the result of a read-only environment self-check.
type SelfCheckReport struct {
	GeneratedAt time.Time        `json:"generatedAt"`
	Items       []SelfCheckItem  `json:"items"`
	Summary     SelfCheckSummary `json:"summary"`
}

// ExitCode is 1 when any check failed and 0 otherwise. Warnings are advisory:
// optional components (adb, the virtual camera, audio output, free preferred
// ports) do not make the receiver unusable.
func (r SelfCheckReport) ExitCode() int {
	for _, it := range r.Items {
		if it.Status == SelfCheckFail {
			return 1
		}
	}
	return 0
}

// SelfCheckOptions configures a self-check run.
type SelfCheckOptions struct {
	// InstallDir is the folder holding MirrPane.exe and its bundled native
	// components (virtual-camera\, obs-plugin\). Empty uses the folder of the
	// running executable.
	InstallDir string
}

// SelfCheck runs the read-only environment checks behind the
// `MirrPane.exe --airplayd -self-check` CLI mode. It does not download,
// install, prompt for elevation, lock the receiver, truncate logs or rewrite
// settings, so the UI can also call it while the receiver is running and
// encode the result as JSON.
//
// UI wiring (api.go is owned elsewhere): the main thread can add
//
//	mux.HandleFunc("/api/self-check", func(w http.ResponseWriter, r *http.Request) {
//		if r.Method != http.MethodGet {
//			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
//			return
//		}
//		w.Header().Set("Content-Type", "application/json")
//		_ = json.NewEncoder(w).Encode(airplayd.SelfCheck(airplayd.SelfCheckOptions{InstallDir: installDir}))
//	})
//
// where installDir is the UI's -install-dir value (empty lets the helper use
// its executable's folder). The receiver's apiHandler can also expose
// mdns.Advertiser.Status() on the same localhost API (see mdns.Status).
func SelfCheck(opts SelfCheckOptions) SelfCheckReport {
	return runSelfCheck(realSelfCheckDeps(), opts)
}

// FormatSelfCheck writes the compact human table for a report.
func FormatSelfCheck(w io.Writer, r SelfCheckReport) {
	width := 0
	for _, it := range r.Items {
		if n := selfCheckTextWidth(it.Name); n > width {
			width = n
		}
	}
	for _, it := range r.Items {
		pad := width - selfCheckTextWidth(it.Name)
		if pad < 0 {
			pad = 0
		}
		fmt.Fprintf(w, "%-4s  %s%s  %s\n", strings.ToUpper(string(it.Status)), it.Name, strings.Repeat(" ", pad), it.Detail)
	}
	fmt.Fprintf(w, "\n合計：%d 正常、%d 警告、%d 失敗、%d 略過\n", r.Summary.OK, r.Summary.Warn, r.Summary.Fail, r.Summary.Skip)
}

// WriteSelfCheckJSON writes the report as one JSON object.
func WriteSelfCheckJSON(w io.Writer, r SelfCheckReport) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(r)
}

// selfCheckTextWidth approximates the terminal cell width of s: East Asian
// wide runes count as two cells, everything else as one.
func selfCheckTextWidth(s string) int {
	w := 0
	for _, r := range s {
		switch {
		case r >= 0x1100 && (r <= 0x115F ||
			r == 0x2329 || r == 0x232A ||
			(r >= 0x2E80 && r <= 0xA4CF && r != 0x303F) ||
			(r >= 0xAC00 && r <= 0xD7A3) ||
			(r >= 0xF900 && r <= 0xFAFF) ||
			(r >= 0xFE30 && r <= 0xFE6F) ||
			(r >= 0xFF00 && r <= 0xFF60) ||
			(r >= 0xFFE0 && r <= 0xFFE6)):
			w += 2
		default:
			w++
		}
	}
	return w
}

var errSelfCheckUnsupported = errors.New("self-check: 不支援此平台")

// selfCheckDeps holds every external interaction of the self-check so the
// report logic can be tested without adapters, hardware, subprocesses or the
// real registry.
type selfCheckDeps struct {
	ffmpegFind     func() (string, error)
	decodeVersion  func() string
	d3d11Available func() (string, error)
	h264Encoder    func() bool
	audioDevices   func() ([]audioout.OutputDevice, error)
	defaultAudio   func() (audioout.OutputDevice, error)
	adbFind        func() (string, error)
	adbVersion     func(path string) (string, error)
	inspectDLL     func(path string) (obsfeed.DLLInfo, error)
	vircamItems    func(installDir string) []SelfCheckItem
	tcpFree        func(addr string) bool
	udpFree        func(addr string) bool
	lan            func() (selfCheckLAN, error)
	now            func() time.Time
}

func realSelfCheckDeps() selfCheckDeps {
	return selfCheckDeps{
		ffmpegFind:     ffmpeg.Find,
		decodeVersion:  decode.Version,
		d3d11Available: selfCheckD3D11Available,
		h264Encoder:    decode.H264EncoderAvailable,
		audioDevices:   audioout.OutputDevices,
		defaultAudio:   audioout.DefaultOutputDevice,
		adbFind:        adb.Find,
		adbVersion:     selfCheckADBVersion,
		inspectDLL:     obsfeed.InspectDLL,
		vircamItems:    selfCheckVircamItems,
		tcpFree:        selfCheckTCPFree,
		udpFree:        selfCheckUDPFree,
		lan:            selfCheckLANStatus,
		now:            time.Now,
	}
}

// selfCheckLAN is the adapter information the self-check reports.
type selfCheckLAN struct {
	Interface string
	Index     int
	IPv4      []string
	IPv6      []string
}

func runSelfCheck(deps selfCheckDeps, opts SelfCheckOptions) SelfCheckReport {
	installDir := strings.TrimSpace(opts.InstallDir)
	if installDir == "" {
		if exe, err := os.Executable(); err == nil {
			installDir = filepath.Dir(exe)
		}
	}
	if installDir != "" {
		if abs, err := filepath.Abs(installDir); err == nil {
			installDir = abs
		}
	}

	var items []SelfCheckItem
	items = append(items, selfCheckFFmpeg(deps)...)
	items = append(items, selfCheckD3D11Item(deps))
	items = append(items, selfCheckAudioItem(deps))
	items = append(items, selfCheckADBItem(deps))
	items = append(items, selfCheckNativeDLLItems(deps, installDir)...)
	if deps.vircamItems != nil {
		items = append(items, deps.vircamItems(installDir)...)
	}
	items = append(items, selfCheckPortItems(deps)...)
	items = append(items, selfCheckLANItem(deps))

	now := time.Now
	if deps.now != nil {
		now = deps.now
	}
	report := SelfCheckReport{GeneratedAt: now().UTC(), Items: items}
	for _, it := range items {
		switch it.Status {
		case SelfCheckOK:
			report.Summary.OK++
		case SelfCheckWarn:
			report.Summary.Warn++
		case SelfCheckFail:
			report.Summary.Fail++
		case SelfCheckSkip:
			report.Summary.Skip++
		}
	}
	return report
}

func selfCheckFFmpeg(deps selfCheckDeps) []SelfCheckItem {
	const (
		runtimeID   = "ffmpeg_runtime"
		runtimeName = "FFmpeg 執行時期"
		versionID   = "ffmpeg_version"
		versionName = "FFmpeg 版本"
		encoderID   = "h264_encoder"
		encoderName = "H.264 編碼器"
	)
	dir, err := deps.ffmpegFind()
	if err != nil {
		return []SelfCheckItem{
			{ID: runtimeID, Name: runtimeName, Status: SelfCheckFail, Detail: err.Error()},
			{ID: versionID, Name: versionName, Status: SelfCheckSkip, Detail: "FFmpeg 執行時期不可用"},
			{ID: encoderID, Name: encoderName, Status: SelfCheckSkip, Detail: "FFmpeg 執行時期不可用"},
		}
	}
	items := []SelfCheckItem{
		{ID: runtimeID, Name: runtimeName, Status: SelfCheckOK, Detail: dir},
	}
	version := deps.decodeVersion()
	if strings.HasPrefix(version, "unavailable:") {
		items = append(items,
			SelfCheckItem{ID: versionID, Name: versionName, Status: SelfCheckFail, Detail: strings.TrimSpace(strings.TrimPrefix(version, "unavailable:"))},
			SelfCheckItem{ID: encoderID, Name: encoderName, Status: SelfCheckSkip, Detail: "FFmpeg 執行時期無法載入"},
		)
		return items
	}
	items = append(items, SelfCheckItem{ID: versionID, Name: versionName, Status: SelfCheckOK, Detail: version})
	if deps.h264Encoder != nil && deps.h264Encoder() {
		items = append(items, SelfCheckItem{ID: encoderID, Name: encoderName, Status: SelfCheckOK, Detail: "Media Foundation h264_mf 可用"})
	} else {
		items = append(items, SelfCheckItem{ID: encoderID, Name: encoderName, Status: SelfCheckWarn, Detail: "此執行時期不含 h264_mf；Android 錄影可能無法重新編碼"})
	}
	return items
}

func selfCheckD3D11Item(deps selfCheckDeps) SelfCheckItem {
	const id, name = "d3d11va", "D3D11VA 硬體解碼"
	if deps.d3d11Available == nil {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckSkip, Detail: "未提供檢查"}
	}
	detail, err := deps.d3d11Available()
	if err == nil {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckOK, Detail: detail}
	}
	if errors.Is(err, errSelfCheckUnsupported) {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckSkip, Detail: "僅 Windows 支援"}
	}
	return SelfCheckItem{ID: id, Name: name, Status: SelfCheckWarn, Detail: fmt.Sprintf("無法使用 D3D11VA（將改用軟體解碼）：%v", err)}
}

func selfCheckAudioItem(deps selfCheckDeps) SelfCheckItem {
	const id, name = "audio_output", "音訊輸出"
	if deps.audioDevices == nil {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckSkip, Detail: "未提供檢查"}
	}
	devices, err := deps.audioDevices()
	if err != nil {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckWarn, Detail: fmt.Sprintf("無法列舉音訊輸出裝置：%v", err)}
	}
	if len(devices) == 0 {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckWarn, Detail: "找不到音訊輸出裝置（畫面仍可用，但沒有聲音）"}
	}
	names := make([]string, 0, len(devices))
	for _, d := range devices {
		if n := strings.TrimSpace(d.Name); n != "" {
			names = append(names, n)
		}
	}
	detail := fmt.Sprintf("%d 個裝置", len(devices))
	if len(names) > 0 {
		detail += "：" + strings.Join(names, "、")
	}
	if deps.defaultAudio != nil {
		if def, err := deps.defaultAudio(); err == nil && strings.TrimSpace(def.Name) != "" {
			detail += "；預設：" + strings.TrimSpace(def.Name)
		} else if err != nil {
			detail += fmt.Sprintf("；無法判定預設裝置：%v", err)
		}
	}
	return SelfCheckItem{ID: id, Name: name, Status: SelfCheckOK, Detail: detail}
}

func selfCheckADBItem(deps selfCheckDeps) SelfCheckItem {
	const id, name = "adb", "adb"
	if deps.adbFind == nil || deps.adbVersion == nil {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckSkip, Detail: "未提供檢查"}
	}
	path, err := deps.adbFind()
	if err != nil {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckWarn, Detail: fmt.Sprintf("找不到 adb（Android 鏡像停用）：%v", err)}
	}
	version, err := deps.adbVersion(path)
	if err != nil {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckWarn, Detail: fmt.Sprintf("%s（無法執行 adb version：%v）", path, err)}
	}
	return SelfCheckItem{ID: id, Name: name, Status: SelfCheckOK, Detail: fmt.Sprintf("%s（%s）", path, version)}
}

func selfCheckNativeDLLItems(deps selfCheckDeps, installDir string) []SelfCheckItem {
	if installDir == "" {
		return []SelfCheckItem{
			{ID: "virtual_camera_dll", Name: "虛擬攝影機元件", Status: SelfCheckSkip, Detail: "無法判定程式目錄"},
			{ID: "obs_plugin_dll", Name: "OBS 外掛元件", Status: SelfCheckSkip, Detail: "無法判定程式目錄"},
		}
	}
	return []SelfCheckItem{
		selfCheckNativeDLL(deps, "virtual_camera_dll", "虛擬攝影機元件",
			filepath.Join(installDir, "virtual-camera", "MirrPaneVirtualCamera.dll"),
			"此建置未隨附虛擬攝影機元件"),
		selfCheckNativeDLL(deps, "obs_plugin_dll", "OBS 外掛元件",
			filepath.Join(installDir, "obs-plugin", "MirrPaneOBS.dll"),
			"此建置未隨附 OBS 外掛元件"),
	}
}

func selfCheckNativeDLL(deps selfCheckDeps, id, name, path, missingDetail string) SelfCheckItem {
	if deps.inspectDLL == nil {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckSkip, Detail: "未提供檢查"}
	}
	info, err := deps.inspectDLL(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SelfCheckItem{ID: id, Name: name, Status: SelfCheckWarn, Detail: missingDetail}
		}
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckFail, Detail: fmt.Sprintf("讀不到共享記憶體協定：%v", err)}
	}
	if info.Magic != obsfeed.Magic || info.Protocol != obsfeed.Version {
		return SelfCheckItem{
			ID: id, Name: name, Status: SelfCheckFail,
			Detail: fmt.Sprintf("元件為協定 v%d（magic %#x），本程式需要 v%d（magic %#x）；請重新安裝或更新鏡屏",
				info.Protocol, info.Magic, obsfeed.Version, obsfeed.Magic),
		}
	}
	return SelfCheckItem{ID: id, Name: name, Status: SelfCheckOK, Detail: fmt.Sprintf("共享記憶體協定 v%d 相符", info.Protocol)}
}

func selfCheckPortItems(deps selfCheckDeps) []SelfCheckItem {
	tcp := func(id, name, addr string) SelfCheckItem {
		if deps.tcpFree != nil && deps.tcpFree(addr) {
			return SelfCheckItem{ID: id, Name: name, Status: SelfCheckOK, Detail: "可用"}
		}
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckWarn, Detail: "已被占用（若鏡屏正在執行則屬正常；否則接收端會改用其他連接埠）"}
	}
	udp := func(id, name, addr string) SelfCheckItem {
		if deps.udpFree != nil && deps.udpFree(addr) {
			return SelfCheckItem{ID: id, Name: name, Status: SelfCheckOK, Detail: "可用"}
		}
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckWarn, Detail: "已被占用（若鏡屏正在執行且已啟用 SRT 則屬正常）"}
	}
	return []SelfCheckItem{
		tcp("tcp_7000", "TCP 7000（AirPlay 控制）", fmt.Sprintf(":%d", selfCheckControlTCPPort)),
		tcp("tcp_47821", "TCP 47821（OBS 本機串流）", fmt.Sprintf("127.0.0.1:%d", selfCheckLiveTCPPort)),
		udp("udp_47822", "UDP 47822（SRT 輸出）", fmt.Sprintf(":%d", selfCheckSRTUDPPort)),
	}
}

func selfCheckLANItem(deps selfCheckDeps) SelfCheckItem {
	const id, name = "lan_interface", "區網介面"
	if deps.lan == nil {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckSkip, Detail: "未提供檢查"}
	}
	st, err := deps.lan()
	if err != nil {
		return SelfCheckItem{ID: id, Name: name, Status: SelfCheckFail, Detail: err.Error()}
	}
	detail := fmt.Sprintf("%s（index %d）%s", st.Interface, st.Index, strings.Join(st.IPv4, ", "))
	if len(st.IPv6) > 0 {
		detail += "；IPv6 " + strings.Join(st.IPv6, ", ")
	}
	return SelfCheckItem{ID: id, Name: name, Status: SelfCheckOK, Detail: detail}
}

func selfCheckLANStatus() (selfCheckLAN, error) {
	iface, ips, ok := protocol.LANInterfaceIPv4()
	if !ok {
		return selfCheckLAN{}, errors.New("找不到可用的區網 IPv4 介面（無法廣播 AirPlay）")
	}
	var v4 []string
	for _, ip := range ips {
		if a := ip.To4(); a != nil {
			v4 = append(v4, a.String())
		}
	}
	if len(v4) == 0 {
		return selfCheckLAN{}, fmt.Errorf("區網介面 %q 沒有可用的 IPv4 位址", iface.Name)
	}
	sort.Strings(v4)
	var v6 []string
	for _, ip := range protocol.UsableIPv6(iface) {
		v6 = append(v6, ip.String())
	}
	sort.Strings(v6)
	return selfCheckLAN{Interface: iface.Name, Index: iface.Index, IPv4: v4, IPv6: v6}, nil
}

func selfCheckTCPFree(addr string) bool {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

func selfCheckUDPFree(addr string) bool {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return false
	}
	_ = pc.Close()
	return true
}

// selfCheckADBVersion runs `adb version` with a short timeout. It never starts
// the adb server or lists devices, so no device state changes.
func selfCheckADBVersion(path string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), selfCheckADBTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "version")
	hideSelfCheckWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", errors.New("adb version 逾時")
		}
		if msg := firstNonEmptyLine(string(out)); msg != "" {
			return "", fmt.Errorf("%w：%s", err, msg)
		}
		return "", err
	}
	line := firstNonEmptyLine(string(out))
	if line == "" {
		return "", errors.New("adb version 沒有輸出")
	}
	return line, nil
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(strings.TrimRight(line, "\r")); line != "" {
			return line
		}
	}
	return ""
}

// selfCheckLogPath is logs/self-check.txt beside the executable, matching the
// location defaultLogPath uses for the receiver log.
func selfCheckLogPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(exe), "logs", "self-check.txt"), nil
}

// runSelfCheckCLI is the `--airplayd -self-check` entry point. stdout receives
// the table, or JSON when jsonOut is set; with writeLog the human table is
// also written to logs/self-check.txt beside the executable. It returns the
// process exit code.
func runSelfCheckCLI(stdout, stderr io.Writer, opts SelfCheckOptions, jsonOut, writeLog bool) int {
	report := SelfCheck(opts)
	logPath := ""
	if writeLog {
		path, err := selfCheckLogPath()
		if err != nil {
			fmt.Fprintf(stderr, "self-check: 無法判定 logs/self-check.txt：%v\n", err)
		} else {
			logPath = path
		}
	}
	return writeSelfCheckOutput(stdout, stderr, report, jsonOut, logPath)
}

// writeSelfCheckOutput renders report to stdout (table or JSON) and, when
// logPath is non-empty, writes the human table there as well. A log write
// failure is reported on stderr but does not change the exit code.
func writeSelfCheckOutput(stdout, stderr io.Writer, report SelfCheckReport, jsonOut bool, logPath string) int {
	var human bytes.Buffer
	FormatSelfCheck(&human, report)

	output := human.Bytes()
	if jsonOut {
		var encoded bytes.Buffer
		if err := WriteSelfCheckJSON(&encoded, report); err != nil {
			fmt.Fprintf(stderr, "self-check: encode JSON: %v\n", err)
			return 2
		}
		output = encoded.Bytes()
	}
	if logPath != "" {
		err := os.MkdirAll(filepath.Dir(logPath), 0o755)
		if err == nil {
			err = os.WriteFile(logPath, human.Bytes(), 0o644)
		}
		if err != nil {
			fmt.Fprintf(stderr, "self-check: 無法寫入 %s：%v\n", logPath, err)
		}
	}
	_, _ = stdout.Write(output)
	return report.ExitCode()
}

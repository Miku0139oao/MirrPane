package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/recname"
)

// UIPrefs holds the desktop settings stored in config/ui_prefs.json.
type UIPrefs struct {
	// Appearance is "system", "light" or "dark": which palette the app uses.
	Appearance string `json:"appearance"`
	// Language is the interface language: "zh-Hant" (the default) or "en".
	// Unknown saved values fall back to Traditional Chinese.
	Language       string  `json:"language"`
	FilterQuality  string  `json:"filterQuality"`
	Brightness     float64 `json:"brightness"`
	Contrast       float64 `json:"contrast"`
	Saturation     float64 `json:"saturation"`
	FlipHorizontal bool    `json:"flipHorizontal"`
	FillViewport   bool    `json:"fillViewport"`
	ShowHud        bool    `json:"showHud"`
	HudCorner      string  `json:"hudCorner"`
	BarHideSeconds int     `json:"barHideSeconds"`
	Muted          bool    `json:"muted"`
	Volume         float64 `json:"volume"`
	CheckUpdates   bool    `json:"checkUpdates"`
	BetaUpdates    bool    `json:"betaUpdates"`
	SkippedUpdate  string  `json:"skippedUpdate"`
	// AndroidKeepAwake asks the scrcpy server to keep the phone awake while
	// an Android session runs (keep_active); on by default.
	AndroidKeepAwake bool `json:"androidKeepAwake"`
	// AndroidClipboardSync syncs text between the PC clipboard and the
	// Android device's clipboard while mirroring; on by default.
	AndroidClipboardSync bool `json:"androidClipboardSync"`
	// AndroidMaxSize, AndroidMaxFPS and AndroidBitRate cap the scrcpy video
	// stream; zero keeps the server default (native size, unlimited fps,
	// default bitrate). Applied on the next Android connection.
	AndroidMaxSize int `json:"androidMaxSize"`
	AndroidMaxFPS  int `json:"androidMaxFps"`
	AndroidBitRate int `json:"androidBitRate"`
	// AndroidLastAddress remembers the last wireless debugging endpoint the
	// user connected to, so the connect field is prefilled on the next launch.
	AndroidLastAddress string `json:"androidLastAddress"`
	// AndroidLastSerial remembers the last connected device serial for
	// optional automatic reconnection.
	AndroidLastSerial string `json:"androidLastSerial"`
	// AndroidAutoReconnect automatically reconnects the last Android device
	// when it reappears (USB or wireless debugging); off by default.
	AndroidAutoReconnect bool `json:"androidAutoReconnect"`
	// RecordDir is the folder chosen for recordings; empty uses the default
	// recordings folder beside the program.
	RecordDir string `json:"recordDir"`
	// RecordFormat is the container new recordings are saved in: "mp4" (the
	// default, H.264 video with AAC audio) or "mkv" (lossless PCM audio).
	RecordFormat string `json:"recordFormat"`
	// RecordQuality is the encoder quality target for re-encoded recordings:
	// "high" (the default), "standard" or "small". Direct stream-copy
	// recordings keep the original bitstream regardless of this setting.
	RecordQuality string `json:"recordQuality"`
	// RecordNameTemplate is the file name template for new recordings (see
	// package recname); empty uses the default MirrPane-{date}-{time}.
	RecordNameTemplate string `json:"recordNameTemplate"`
	// AutoRecord starts a recording automatically when a mirror session goes
	// live; AutoRecordMaxMinutes stops it after that many minutes (0 = no
	// limit). Off by default.
	AutoRecord           bool `json:"autoRecord"`
	AutoRecordMaxMinutes int  `json:"autoRecordMaxMinutes"`
	// RecordAudioOnly records only the audio track even for video sessions.
	// RecordForceEncode re-encodes even passthrough recordings so the
	// RecordQuality setting applies. Both off by default.
	RecordAudioOnly   bool `json:"recordAudioOnly"`
	RecordForceEncode bool `json:"recordForceEncode"`
	// ReplayEnabled keeps a bounded rolling buffer of the live stream so the
	// last ReplaySeconds can be saved on demand; on by default.
	ReplayEnabled bool `json:"replayEnabled"`
	ReplaySeconds int  `json:"replaySeconds"`
	// CloseToTray keeps MirrPane running in the notification area when the
	// main window is closed; the tray icon reopens the window or quits.
	CloseToTray bool `json:"closeToTray"`
	// LaunchAtStartup registers MirrPane in the per-user Windows Run key so
	// it starts when the user signs in.
	LaunchAtStartup bool `json:"launchAtStartup"`
	// AutoResizeOnRotate swaps the window's width and height when the
	// displayed picture's orientation flips (the sender rotates, or the view
	// is rotated with R); on by default.
	AutoResizeOnRotate bool `json:"autoResizeOnRotate"`
	// Notifications shows native Windows notifications for device approval
	// requests, finished recordings, Android session errors and new versions
	// while the MirrPane window is in the background; on by default.
	Notifications bool `json:"notifications"`
	// GlobalShortcuts registers system-wide shortcuts (Ctrl+Alt+R record,
	// Ctrl+Alt+S screenshot, Ctrl+Alt+M mute, Ctrl+Alt+O Android screen);
	// off by default so they never surprise or conflict with other apps.
	GlobalShortcuts bool `json:"globalShortcuts"`
}

var (
	allowedAppearances     = []string{"system", "light", "dark"}
	allowedFilterQualities = []string{"none", "low", "medium", "high"}
	allowedHudCorners      = []string{"topLeft", "topRight", "bottomLeft", "bottomRight"}
	allowedBarHideSeconds  = []int{0, 2, 4}
	allowedRecordFormats   = []string{"mp4", "mkv"}
	allowedRecordQualities = []string{"high", "standard", "small"}
)

// DefaultUIPrefs returns the canonical default frontend preferences.
func DefaultUIPrefs() UIPrefs {
	return UIPrefs{
		Appearance:           "system",
		Language:             languageZhHant,
		FilterQuality:        "medium",
		Brightness:           0.0,
		Contrast:             1.0,
		Saturation:           1.0,
		FlipHorizontal:       false,
		FillViewport:         false,
		ShowHud:              false,
		HudCorner:            "bottomLeft",
		BarHideSeconds:       2,
		Muted:                false,
		Volume:               1.0,
		CheckUpdates:         true,
		AndroidKeepAwake:     true,
		AndroidClipboardSync: true,
		RecordFormat:         "mp4",
		RecordQuality:        "high",
		AutoResizeOnRotate:   true,
		Notifications:        true,
		ReplayEnabled:        true,
		ReplaySeconds:        30,
	}
}

// Sanitize clamps numeric values and replaces invalid enum fields with defaults.
func (p UIPrefs) Sanitize() UIPrefs {
	if !slices.Contains(allowedAppearances, p.Appearance) {
		p.Appearance = "system"
	}
	p.Language = sanitizeLanguage(p.Language)
	if !slices.Contains(allowedFilterQualities, p.FilterQuality) {
		p.FilterQuality = "medium"
	}
	if !slices.Contains(allowedHudCorners, p.HudCorner) {
		p.HudCorner = "bottomLeft"
	}
	if !slices.Contains(allowedBarHideSeconds, p.BarHideSeconds) {
		p.BarHideSeconds = 2
	}
	p.Brightness = round3(clampFloat(p.Brightness, -0.3, 0.3))
	p.Contrast = round3(clampFloat(p.Contrast, 0.7, 1.4))
	p.Saturation = round3(clampFloat(p.Saturation, 0.5, 1.5))
	p.Volume = round3(clampFloat(p.Volume, 0.0, 1.0))
	p.SkippedUpdate = strings.TrimSpace(p.SkippedUpdate)
	if len(p.SkippedUpdate) > 64 {
		p.SkippedUpdate = ""
	}
	p.RecordDir = sanitizeRecordDir(p.RecordDir)
	p.RecordFormat = strings.ToLower(strings.TrimSpace(p.RecordFormat))
	if !slices.Contains(allowedRecordFormats, p.RecordFormat) {
		p.RecordFormat = "mp4"
	}
	p.RecordQuality = strings.ToLower(strings.TrimSpace(p.RecordQuality))
	if !slices.Contains(allowedRecordQualities, p.RecordQuality) {
		p.RecordQuality = "high"
	}
	p.RecordNameTemplate = recname.SanitizeTemplate(p.RecordNameTemplate)
	if !slices.Contains(allowedAndroidMaxSizes, p.AndroidMaxSize) {
		p.AndroidMaxSize = 0
	}
	if !slices.Contains(allowedAndroidMaxFPS, p.AndroidMaxFPS) {
		p.AndroidMaxFPS = 0
	}
	if !slices.Contains(allowedAndroidBitRates, p.AndroidBitRate) {
		p.AndroidBitRate = 0
	}
	p.AndroidLastAddress = sanitizeAndroidLastAddress(p.AndroidLastAddress)
	p.AndroidLastSerial = sanitizeAndroidLastSerial(p.AndroidLastSerial)
	if !slices.Contains(autoRecordMaxChoices, p.AutoRecordMaxMinutes) {
		p.AutoRecordMaxMinutes = 0
	}
	if !slices.Contains(replaySecondsChoices, p.ReplaySeconds) {
		p.ReplaySeconds = 30
	}
	return p
}

var (
	autoRecordMaxChoices = []int{0, 15, 30, 60, 120}
	replaySecondsChoices = []int{15, 30, 60}
)

func sanitizeAndroidLastAddress(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" || len(addr) > 128 {
		return ""
	}
	for _, r := range addr {
		if r <= ' ' || r == 0x7f {
			return ""
		}
	}
	return addr
}

func sanitizeAndroidLastSerial(serial string) string {
	serial = strings.TrimSpace(serial)
	if serial == "" || len(serial) > 128 {
		return ""
	}
	for _, r := range serial {
		if r <= ' ' || r == 0x7f || r == '\\' || r == '/' {
			return ""
		}
	}
	return serial
}

var (
	allowedAndroidMaxSizes = []int{0, 1920, 1280}
	allowedAndroidMaxFPS   = []int{0, 60, 30}
	allowedAndroidBitRates = []int{0, 8_000_000, 4_000_000, 2_000_000}
)

// sanitizeRecordDir normalizes a chosen recordings folder. An empty value
// means the default folder beside the program; a relative, oversized or
// NUL-containing path is dropped back to the default rather than sent to the
// receiver.
func sanitizeRecordDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" || strings.ContainsRune(dir, 0) || !filepath.IsAbs(dir) {
		return ""
	}
	dir = filepath.Clean(dir)
	if len(dir) > 1024 {
		return ""
	}
	return dir
}

// IsColorDefault reports whether brightness, contrast and saturation are at
// their neutral values, matching the old frontend's isDefaultColor.
func (p UIPrefs) IsColorDefault() bool {
	return math.Abs(p.Brightness) < 0.001 &&
		math.Abs(p.Contrast-1.0) < 0.001 &&
		math.Abs(p.Saturation-1.0) < 0.001
}

// UIPrefsPath returns <installDir>\config\ui_prefs.json.
func UIPrefsPath(installDir string) string {
	return filepath.Join(installDir, "config", "ui_prefs.json")
}

// LoadUIPrefs loads and clamps config/ui_prefs.json, falling back to defaults on
// missing or unreadable files.
func LoadUIPrefs(installDir string) UIPrefs {
	def := DefaultUIPrefs()
	data, err := os.ReadFile(UIPrefsPath(installDir))
	if err != nil {
		return def
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return def
	}
	return UIPrefsFromMap(raw)
}

// UIPrefsFromMap parses a saved configuration, applying defaults and bounds.
func UIPrefsFromMap(raw map[string]any) UIPrefs {
	p := DefaultUIPrefs()
	if raw == nil {
		return p
	}
	if v, ok := raw["appearance"].(string); ok && slices.Contains(allowedAppearances, v) {
		p.Appearance = v
	}
	if v, ok := raw["language"].(string); ok && slices.Contains(allowedLanguages, v) {
		p.Language = v
	}
	if v, ok := raw["filterQuality"].(string); ok && slices.Contains(allowedFilterQualities, v) {
		p.FilterQuality = v
	}
	if v, ok := asFloat(raw["brightness"]); ok {
		p.Brightness = clampFloat(v, -0.3, 0.3)
	}
	if v, ok := asFloat(raw["contrast"]); ok {
		p.Contrast = clampFloat(v, 0.7, 1.4)
	}
	if v, ok := asFloat(raw["saturation"]); ok {
		p.Saturation = clampFloat(v, 0.5, 1.5)
	}
	if v, ok := raw["flipHorizontal"].(bool); ok {
		p.FlipHorizontal = v
	}
	if v, ok := raw["fillViewport"].(bool); ok {
		p.FillViewport = v
	}
	if v, ok := raw["showHud"].(bool); ok {
		p.ShowHud = v
	}
	if v, ok := raw["hudCorner"].(string); ok && slices.Contains(allowedHudCorners, v) {
		p.HudCorner = v
	}
	if v, ok := asFloat(raw["barHideSeconds"]); ok {
		iv := int(v)
		if slices.Contains(allowedBarHideSeconds, iv) {
			p.BarHideSeconds = iv
		}
	}
	if v, ok := raw["muted"].(bool); ok {
		p.Muted = v
	}
	if v, ok := asFloat(raw["volume"]); ok {
		p.Volume = clampFloat(v, 0.0, 1.0)
	}
	if v, ok := raw["checkUpdates"].(bool); ok {
		p.CheckUpdates = v
	}
	if v, ok := raw["betaUpdates"].(bool); ok {
		p.BetaUpdates = v
	}
	if v, ok := raw["skippedUpdate"].(string); ok {
		p.SkippedUpdate = v
	}
	if v, ok := raw["androidKeepAwake"].(bool); ok {
		p.AndroidKeepAwake = v
	}
	if v, ok := raw["androidClipboardSync"].(bool); ok {
		p.AndroidClipboardSync = v
	}
	if v, ok := asFloat(raw["androidMaxSize"]); ok {
		p.AndroidMaxSize = int(v)
	}
	if v, ok := asFloat(raw["androidMaxFps"]); ok {
		p.AndroidMaxFPS = int(v)
	}
	if v, ok := asFloat(raw["androidBitRate"]); ok {
		p.AndroidBitRate = int(v)
	}
	if v, ok := raw["androidLastAddress"].(string); ok {
		p.AndroidLastAddress = v
	}
	if v, ok := raw["androidLastSerial"].(string); ok {
		p.AndroidLastSerial = v
	}
	if v, ok := raw["androidAutoReconnect"].(bool); ok {
		p.AndroidAutoReconnect = v
	}
	if v, ok := raw["autoRecord"].(bool); ok {
		p.AutoRecord = v
	}
	if v, ok := asFloat(raw["autoRecordMaxMinutes"]); ok {
		p.AutoRecordMaxMinutes = int(v)
	}
	if v, ok := raw["recordAudioOnly"].(bool); ok {
		p.RecordAudioOnly = v
	}
	if v, ok := raw["recordForceEncode"].(bool); ok {
		p.RecordForceEncode = v
	}
	if v, ok := raw["replayEnabled"].(bool); ok {
		p.ReplayEnabled = v
	}
	if v, ok := asFloat(raw["replaySeconds"]); ok {
		p.ReplaySeconds = int(v)
	}
	if v, ok := raw["recordDir"].(string); ok {
		p.RecordDir = v
	}
	if v, ok := raw["recordFormat"].(string); ok {
		p.RecordFormat = v
	}
	if v, ok := raw["recordQuality"].(string); ok {
		p.RecordQuality = v
	}
	if v, ok := raw["recordNameTemplate"].(string); ok {
		p.RecordNameTemplate = v
	}
	if v, ok := raw["closeToTray"].(bool); ok {
		p.CloseToTray = v
	}
	if v, ok := raw["launchAtStartup"].(bool); ok {
		p.LaunchAtStartup = v
	}
	if v, ok := raw["autoResizeOnRotate"].(bool); ok {
		p.AutoResizeOnRotate = v
	}
	if v, ok := raw["notifications"].(bool); ok {
		p.Notifications = v
	}
	if v, ok := raw["globalShortcuts"].(bool); ok {
		p.GlobalShortcuts = v
	}
	return p.Sanitize()
}

// Save writes sanitized preferences to <installDir>\config\ui_prefs.json.
func (p UIPrefs) Save(installDir string) error {
	clean := p.Sanitize()
	path := UIPrefsPath(installDir)
	data, err := json.MarshalIndent(clean, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return config.WritePrivateFile(path, data)
}

// ConfigPath returns <installDir>\config\config.json.
func ConfigPath(installDir string) string {
	return filepath.Join(installDir, "config", "config.json")
}

// LoadConfigDraft reads the saved receiver settings from config/config.json
// without locking or writing, for the settings dialog when the receiver is
// not running to report them. Missing, damaged or out-of-range values leave
// the built-in defaults in place.
func LoadConfigDraft(installDir string) configDraft {
	draft := defaultConfigDraft()
	data, err := os.ReadFile(ConfigPath(installDir))
	if err != nil {
		return draft
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return draft
	}
	if s, ok := raw["name"].(string); ok && strings.TrimSpace(s) != "" {
		draft.name = strings.TrimSpace(s)
	}
	// Match the receiver's config.fill dimension defaults and bounds, including
	// custom (non-preset) resolutions. Do not rewrite the saved file here.
	dimension := func(key string, fallback, lo, hi int) int {
		v, ok := asFloat(raw[key])
		if !ok || v <= 0 || math.Trunc(v) != v {
			return fallback
		}
		return int(clampFloat(v, float64(lo), float64(hi)))
	}
	draft.resKey = fmt.Sprintf("%dx%d", dimension("width", 1920, 640, 4096), dimension("height", 1080, 480, 2304))
	if v, ok := asFloat(raw["maxFps"]); ok && v == 30 {
		draft.maxFps = 30
	}
	if s, ok := raw["decoderMode"].(string); ok && slices.Contains(decoderModes, s) {
		draft.decoderMode = s
	}
	if s, ok := raw["colorRange"].(string); ok && slices.Contains(colorRanges, s) {
		draft.colorRange = s
	}
	if s, ok := raw["scaleFilter"].(string); ok && slices.Contains(scaleFilters, s) {
		draft.scaleFilter = s
	}
	if s, ok := raw["audioBuffer"].(string); ok && slices.Contains(audioBuffers, s) {
		draft.audioBuffer = s
	}
	if b, ok := raw["requireApproval"].(bool); ok {
		draft.requireApproval = b
	}
	if s, ok := raw["broadcastInterface"].(string); ok {
		draft.broadcastInterface = strings.TrimSpace(s)
	}
	return draft
}

// SaveConfigPatch merges patch keys into config/config.json, creating the file
// if it does not exist yet.
func SaveConfigPatch(installDir string, patch map[string]any) error {
	path := ConfigPath(installDir)
	owner, err := config.LockReceiver(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer owner.Close()
	dataMap := map[string]json.RawMessage{}
	if existing, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(existing, &dataMap); err != nil {
			return fmt.Errorf("read receiver settings: %w", err)
		}
		if dataMap == nil {
			return errors.New("receiver settings must be a JSON object")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for k, v := range patch {
		value, err := json.Marshal(v)
		if err != nil {
			return err
		}
		dataMap[k] = value
	}
	encoded, err := json.MarshalIndent(dataMap, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return config.WritePrivateFile(path, encoded)
}

// SaveReceiverName updates the advertised receiver name in config/config.json.
func SaveReceiverName(installDir, name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return errors.New("receiver name cannot be empty")
	}
	return SaveConfigPatch(installDir, map[string]any{"name": trimmed})
}

// ResetIdentity removes config/config.json so the sidecar generates a fresh
// AirPlay identity on its next start.
func ResetIdentity(installDir string) error {
	path := ConfigPath(installDir)
	owner, err := config.LockReceiver(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer owner.Close()
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func clampFloat(v, lo, hi float64) float64 {
	if math.IsNaN(v) {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

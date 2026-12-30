package config

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestConfigDefaultsAndNormalization(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("Load fresh: %v", err)
	}
	if cfg.Name != "鏡屏" {
		t.Fatalf("Name = %q, want 鏡屏", cfg.Name)
	}
	if cfg.Width != 1920 || cfg.Height != 1080 || cfg.MaxFPS != 60 {
		t.Fatalf("display = %dx%d@%d, want 1920x1080@60", cfg.Width, cfg.Height, cfg.MaxFPS)
	}
	if cfg.DecoderMode != "auto" || cfg.ColorRange != "auto" ||
		cfg.ScaleFilter != "fast" || cfg.AudioBuffer != "balanced" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	// Write extreme / invalid values and verify Load normalizes them safely.
	bad := `{
		"name": "Custom",
		"width": 99999,
		"height": 100,
		"maxFps": 240,
		"decoderMode": "bogus",
		"colorRange": "bogus",
		"scaleFilter": "bogus",
		"audioBuffer": "bogus"
	}`
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg2, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("Load invalid: %v", err)
	}
	if cfg2.Name != "Custom" || cfg2.Width != 4096 || cfg2.Height != 480 || cfg2.MaxFPS != 60 {
		t.Fatalf("clamping failed: %+v", cfg2)
	}
	if cfg2.DecoderMode != "auto" || cfg2.ColorRange != "auto" ||
		cfg2.ScaleFilter != "fast" || cfg2.AudioBuffer != "balanced" {
		t.Fatalf("enum fallback failed: %+v", cfg2)
	}

	// Valid custom settings survive round-trip.
	cfg2.Width = 2560
	cfg2.Height = 1440
	cfg2.MaxFPS = 30
	cfg2.DecoderMode = "software"
	cfg2.ColorRange = "full"
	cfg2.ScaleFilter = "bicubic"
	cfg2.AudioBuffer = "low"
	if err := cfg2.Save(dir); err != nil {
		t.Fatal(err)
	}
	cfg3, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatal(err)
	}
	if cfg3.Width != 2560 || cfg3.Height != 1440 || cfg3.MaxFPS != 30 ||
		cfg3.DecoderMode != "software" || cfg3.ColorRange != "full" ||
		cfg3.ScaleFilter != "bicubic" || cfg3.AudioBuffer != "low" {
		t.Fatalf("round-trip mismatch: %+v", cfg3)
	}
}

func TestAudioDeviceNormalizationAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("Load fresh: %v", err)
	}
	if cfg.AudioDevice != "" {
		t.Fatalf("fresh AudioDevice = %q, want empty", cfg.AudioDevice)
	}

	// Valid names, including non-ASCII, survive a save/load round trip.
	const device = "喇叭 (Realtek(R) Audio)"
	cfg.AudioDevice = device
	if err := cfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.AudioDevice != device {
		t.Fatalf("AudioDevice round-trip = %q, want %q", reloaded.AudioDevice, device)
	}

	// Surrounding whitespace is trimmed.
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(`{"name":"鏡屏","audioDevice":"  Headphones  "}`), 0o600); err != nil {
		t.Fatal(err)
	}
	trimmed, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatal(err)
	}
	if trimmed.AudioDevice != "Headphones" {
		t.Fatalf("trimmed AudioDevice = %q, want Headphones", trimmed.AudioDevice)
	}

	// Oversized or malformed values fall back to the system default.
	long := strings.Repeat("a", maxAudioDeviceBytes+1)
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(`{"name":"鏡屏","audioDevice":"`+long+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	oversized, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatal(err)
	}
	if oversized.AudioDevice != "" {
		t.Fatalf("oversized AudioDevice kept %d bytes", len(oversized.AudioDevice))
	}
	malformed := &Config{AudioDevice: string([]byte{0xff, 0xfe})}
	if err := malformed.fill("鏡屏"); err != nil {
		t.Fatal(err)
	}
	if malformed.AudioDevice != "" {
		t.Fatalf("malformed AudioDevice = %q, want empty", malformed.AudioDevice)
	}
	withNUL := &Config{AudioDevice: "Speakers\x00"}
	if err := withNUL.fill("鏡屏"); err != nil {
		t.Fatal(err)
	}
	if withNUL.AudioDevice != "" {
		t.Fatalf("AudioDevice with NUL = %q, want empty", withNUL.AudioDevice)
	}
	blank := &Config{AudioDevice: "   "}
	if err := blank.fill("鏡屏"); err != nil {
		t.Fatal(err)
	}
	if blank.AudioDevice != "" {
		t.Fatalf("blank AudioDevice = %q, want empty", blank.AudioDevice)
	}
}

func TestRandomKeySeedAndPreservedExistingSeed(t *testing.T) {
	cfg1, err := Load(t.TempDir(), "鏡屏")
	if err != nil {
		t.Fatalf("Load 1: %v", err)
	}
	cfg2, err := Load(t.TempDir(), "鏡屏")
	if err != nil {
		t.Fatalf("Load 2: %v", err)
	}
	seed1, err := cfg1.Seed()
	if err != nil || len(seed1) != 32 {
		t.Fatalf("seed1 = %d bytes, err=%v", len(seed1), err)
	}
	seed2, err := cfg2.Seed()
	if err != nil || len(seed2) != 32 {
		t.Fatalf("seed2 = %d bytes, err=%v", len(seed2), err)
	}
	if cfg1.KeySeed == cfg2.KeySeed {
		t.Fatal("fresh configs generated identical key seeds; expected random CSPRNG seeds")
	}

	// Existing valid keySeed must be preserved without forced rotation.
	dir := t.TempDir()
	legacySeed := base64.StdEncoding.EncodeToString(make([]byte, 32))
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(`{"name":"Legacy","keySeed":"`+legacySeed+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}
	if loaded.KeySeed != legacySeed {
		t.Fatalf("existing keySeed rotated: got %q, want %q", loaded.KeySeed, legacySeed)
	}
}

func TestConfigSaveAtomicAndMode0600(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	if err := os.WriteFile(path, []byte(`{"name":"Existing"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Load(dir, "鏡屏"); err != nil {
		t.Fatalf("Load: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != FileName {
		t.Fatalf("unexpected files after atomic Save: %v", entries)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("config.json mode = %#o, want 0600", info.Mode().Perm())
	}
}

func TestLoadDoesNotRewriteUnchangedConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	keySeed, err := protectKeySeed(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"name":"Stable","deviceId":"AA:BB:CC:DD:EE:FF","pairingId":"11111111-2222-3333-4444-555555555555","keySeed":"` + keySeed + `","width":1920,"height":1080,"maxFps":60,"decoderMode":"auto","colorRange":"auto","scaleFilter":"fast","audioBuffer":"balanced"}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, "鏡屏"); err != nil {
		t.Fatalf("Load unchanged: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, after) {
		t.Fatalf("Load rewrote unchanged config.json:\n got: %s\nwant: %s", after, raw)
	}
}

func TestInvalidKeySeedFailsClosed(t *testing.T) {
	shortSeed := base64.StdEncoding.EncodeToString(make([]byte, 16))
	longSeed := base64.StdEncoding.EncodeToString(make([]byte, 33))
	for _, bad := range []string{
		"not-valid-base64!!!",
		shortSeed,
		longSeed,
		dpapiPrefix,
		dpapiPrefix + "not-valid-base64!!!",
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, FileName)
		raw := []byte(`{"name":"Corrupt","keySeed":"` + bad + `"}`)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(dir, "鏡屏"); err == nil {
			t.Fatalf("Load(%q) succeeded, want error", bad)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(raw, after) {
			t.Fatalf("Load(%q) overwrote config.json on error", bad)
		}
		if _, err := (&Config{KeySeed: bad}).Seed(); err == nil {
			t.Fatalf("Seed(%q) succeeded, want error", bad)
		}
	}
	if _, err := (&Config{}).Seed(); err == nil {
		t.Fatal("empty Config.Seed() succeeded, want error")
	}
}

// The SRT passphrase round-trips as plaintext in memory while the file on disk
// never contains it: DPAPI on Windows, a "b64:" marker elsewhere.
func TestSRTPassphraseRoundTripProtectedAtRest(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	const pass = "correct horse battery staple"
	cfg.SRTPassphrase = pass
	cfg.SRTMaxClients = 4
	cfg.SRTBindAddress = "192.168.1.20"
	if err := cfg.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(pass)) {
		t.Fatalf("config.json stores the SRT passphrase in plaintext:\n%s", raw)
	}
	if !bytes.Contains(raw, []byte("192.168.1.20")) {
		t.Fatalf("config.json lost the bind address:\n%s", raw)
	}
	if dpapiProtectAtRest && !bytes.Contains(raw, []byte(dpapiPrefix)) {
		t.Fatalf("Windows config.json does not mark the passphrase dpapi-protected:\n%s", raw)
	}
	if !dpapiProtectAtRest && !bytes.Contains(raw, []byte(srtBase64Prefix)) {
		t.Fatalf("config.json does not mark the passphrase base64-encoded:\n%s", raw)
	}
	loaded, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if loaded.SRTPassphrase != pass {
		t.Fatalf("SRTPassphrase round-trip = %q, want %q", loaded.SRTPassphrase, pass)
	}
	if loaded.SRTMaxClients != 4 || loaded.SRTBindAddress != "192.168.1.20" {
		t.Fatalf("SRT options round-trip = max %d bind %q", loaded.SRTMaxClients, loaded.SRTBindAddress)
	}
	// Clearing the passphrase removes it from the file.
	loaded.SRTPassphrase = ""
	if err := loaded.Save(dir); err != nil {
		t.Fatalf("Save cleared: %v", err)
	}
	raw, err = os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("srtPassphrase")) {
		t.Fatalf("cleared passphrase is still persisted:\n%s", raw)
	}
	again, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("reload cleared: %v", err)
	}
	if again.SRTPassphrase != "" {
		t.Fatalf("cleared passphrase reloaded as %q", again.SRTPassphrase)
	}
}

// Invalid SRT security options fail closed without overwriting config.json,
// while an over-limit maxClients clamps safely to the tighter cap.
func TestSRTOptionsNormalization(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"too-short passphrase", `{"name":"Srt","srtPassphrase":"short"}`},
		{"too-long passphrase", `{"name":"Srt","srtPassphrase":"` + strings.Repeat("x", srtPassphraseMaxBytes+1) + `"}`},
		{"invalid bind address", `{"name":"Srt","srtBindAddress":"not an ip"}`},
		{"zone-scoped bind address", `{"name":"Srt","srtBindAddress":"fe80::1%eth0"}`},
		{"negative max clients", `{"name":"Srt","srtMaxClients":-3}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, FileName)
			if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(dir, "鏡屏"); err == nil {
				t.Fatalf("Load(%s) succeeded, want error", tc.name)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != tc.raw {
				t.Fatalf("Load(%s) overwrote config.json:\n got: %s\nwant: %s", tc.name, after, tc.raw)
			}
		})
	}

	clampDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(clampDir, FileName), []byte(`{"name":"Srt","srtMaxClients":9999}`), 0o600); err != nil {
		t.Fatal(err)
	}
	clamped, err := Load(clampDir, "鏡屏")
	if err != nil {
		t.Fatalf("Load high maxClients: %v", err)
	}
	if clamped.SRTMaxClients != maxSRTClients {
		t.Fatalf("SRTMaxClients = %d, want clamp to %d", clamped.SRTMaxClients, maxSRTClients)
	}

	for _, tc := range []struct {
		in, want string
	}{
		{"  192.168.1.20  ", "192.168.1.20"},
		{"::1", "::1"},
		{"2001:0db8::0001", "2001:db8::1"},
		{"", ""},
	} {
		c := &Config{SRTBindAddress: tc.in}
		if err := c.fill("鏡屏"); err != nil {
			t.Fatalf("fill(%q): %v", tc.in, err)
		}
		if c.SRTBindAddress != tc.want {
			t.Fatalf("bind address %q normalized to %q, want %q", tc.in, c.SRTBindAddress, tc.want)
		}
	}
	for _, badBind := range []string{"fe80::1%eth0", "not an ip"} {
		if err := (&Config{SRTBindAddress: badBind}).fill("鏡屏"); err == nil {
			t.Fatalf("fill(%q) succeeded, want error", badBind)
		}
	}
	if err := (&Config{SRTMaxClients: -3}).fill("鏡屏"); err == nil {
		t.Fatal("fill negative max clients succeeded, want error")
	}

	// A hand-written plaintext passphrase is accepted and re-saved protected.
	dir := t.TempDir()
	plain := `{"name":"Srt","srtPassphrase":"plaintext-passphrase"}`
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(plain), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("Load plaintext: %v", err)
	}
	if loaded.SRTPassphrase != "plaintext-passphrase" {
		t.Fatalf("plaintext passphrase = %q", loaded.SRTPassphrase)
	}
	raw, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("plaintext-passphrase")) {
		t.Fatalf("plaintext passphrase was not re-saved protected:\n%s", raw)
	}
}

// BroadcastInterface accepts an interface index or IPv4 address, is trimmed
// and canonicalized, and falls back to automatic selection when invalid.
func TestBroadcastInterfaceNormalizationAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("Load fresh: %v", err)
	}
	if cfg.BroadcastInterface != "" {
		t.Fatalf("fresh BroadcastInterface = %q, want empty", cfg.BroadcastInterface)
	}

	for _, tc := range []struct {
		in, want string
	}{
		{"12", "12"},
		{" 7 ", "7"},
		{"192.168.1.20", "192.168.1.20"},
		{" 192.168.1.20 ", "192.168.1.20"},
		{"0", ""},
		{"012", ""},
		{"-1", ""},
		{"2147483648", ""},
		{"wifi", ""},
		{"fe80::1", ""},
		{"192.168.1.999", ""},
		{"192.168.1.20%12", ""},
		{"", ""},
		{"   ", ""},
	} {
		c := &Config{BroadcastInterface: tc.in}
		if err := c.fill("鏡屏"); err != nil {
			t.Fatalf("fill(%q): %v", tc.in, err)
		}
		if c.BroadcastInterface != tc.want {
			t.Fatalf("BroadcastInterface %q normalized to %q, want %q", tc.in, c.BroadcastInterface, tc.want)
		}
	}

	// Valid selectors survive a JSON save/load round trip; invalid ones are
	// dropped without failing the load.
	cfg.BroadcastInterface = "192.168.1.20"
	if err := cfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if reloaded.BroadcastInterface != "192.168.1.20" {
		t.Fatalf("BroadcastInterface round-trip = %q, want 192.168.1.20", reloaded.BroadcastInterface)
	}

	bad := `{"name":"鏡屏","broadcastInterface":"not an interface"}`
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("Load invalid selector: %v", err)
	}
	if loaded.BroadcastInterface != "" {
		t.Fatalf("invalid BroadcastInterface kept %q, want empty", loaded.BroadcastInterface)
	}
}

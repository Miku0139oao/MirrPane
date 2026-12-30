// Package config stores the receiver's persistent settings beside the
// executable, so the whole product stays portable: nothing outside its own
// folder is written.
package config

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
)

const (
	// FileName is the settings file inside the data directory.
	FileName = "config.json"

	dpapiPrefix  = "dpapi:"
	keySeedBytes = 32
	// srtBase64Prefix marks a base64-encoded SRT passphrase on platforms
	// without DPAPI (the file's ACL still restricts it to the user).
	srtBase64Prefix = "b64:"
	// SRT passphrase bounds, matching gosrt's SRTO_PASSPHRASE validation.
	srtPassphraseMinBytes = 10
	srtPassphraseMaxBytes = 80
	// maxSRTClients bounds the stored SRT caller limit.
	maxSRTClients = 64
	// maxAudioDeviceBytes caps the stored output device name; longer or
	// malformed values reset to the system default.
	maxAudioDeviceBytes = 256
)

// Config is everything that survives a restart.
type Config struct {
	// Name is the receiver name shown in the sender's list.
	Name string `json:"name"`
	// DeviceID is the MAC-style identifier the receiver presents.
	DeviceID string `json:"deviceId"`
	// PairingID is the stable `pi` UUID advertised over mDNS.
	PairingID string `json:"pairingId"`
	// KeySeed is the base64 Ed25519 seed for the pairing identity. On Windows,
	// Save persists this field DPAPI-encrypted with a "dpapi:" prefix while
	// keeping the decoded raw base64 seed in memory.
	KeySeed string `json:"keySeed"`

	// Graphics and audio runtime preferences (applied on receiver restart).
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	MaxFPS      int    `json:"maxFps,omitempty"`
	DecoderMode string `json:"decoderMode,omitempty"` // auto | software
	ColorRange  string `json:"colorRange,omitempty"`  // auto | full | limited
	ScaleFilter string `json:"scaleFilter,omitempty"` // fast | bilinear | bicubic
	AudioBuffer string `json:"audioBuffer,omitempty"` // low | balanced | stable
	// AudioDevice pins audio output to the named output device; empty uses the
	// system default.
	AudioDevice string `json:"audioDevice,omitempty"`

	// RequireApproval keeps the manual owner-approval gate for new senders.
	// Off by default: a sender that completes pair-verify is trusted on first
	// use, so a phone can connect without a trip to the PC.
	RequireApproval bool `json:"requireApproval,omitempty"`

	// SRTPort is the UDP port the SRT output listens on; 0 keeps the SRT
	// output off.
	SRTPort int `json:"srtPort,omitempty"`
	// SRTPassphrase encrypts the SRT listener (AES) when non-empty; empty keeps
	// the stream unencrypted, as before. gosrt requires 10-80 bytes. On
	// Windows, Save persists this field DPAPI-encrypted with a "dpapi:" prefix
	// while keeping the plaintext passphrase in memory (like KeySeed); other
	// platforms store it base64-encoded with a "b64:" prefix inside the
	// ACL-restricted config file.
	SRTPassphrase string `json:"srtPassphrase,omitempty"`
	// SRTMaxClients caps simultaneous SRT callers; 0 means no limit. The
	// listener rejects further callers with REJ_PEER while the limit is reached.
	SRTMaxClients int `json:"srtMaxClients,omitempty"`
	// SRTBindAddress pins the SRT listener to one local IP address; empty
	// listens on every interface.
	SRTBindAddress string `json:"srtBindAddress,omitempty"`

	// BroadcastInterface pins mDNS advertising to one network interface, either
	// its decimal index ("12") or one of its IPv4 addresses ("192.168.1.20").
	// Empty lets the receiver choose the best LAN interface automatically.
	BroadcastInterface string `json:"broadcastInterface,omitempty"`
}

// Load reads the config from dir, creating it on first run. The defaults are
// derived from the machine so that two installations do not collide.
func Load(dir, defaultName string) (*Config, error) {
	path := filepath.Join(dir, FileName)

	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		var c Config
		if err := json.Unmarshal(data, &c); err != nil {
			return nil, fmt.Errorf("config: parse %s: %w", path, err)
		}
		wasProtected := false
		if c.KeySeed != "" {
			seed, protected, err := decodeKeySeed(c.KeySeed)
			if err != nil {
				return nil, err
			}
			wasProtected = protected
			c.KeySeed = base64.StdEncoding.EncodeToString(seed)
			clear(seed)
		}
		if c.SRTPassphrase != "" {
			pass, protected, err := decodeSRTPassphrase(c.SRTPassphrase)
			if err != nil {
				return nil, err
			}
			wasProtected = wasProtected && protected
			c.SRTPassphrase = pass
		}
		before := c
		if err := c.fill(defaultName); err != nil {
			return nil, err
		}
		if c != before || (!wasProtected && dpapiProtectAtRest) {
			if err := c.Save(dir); err != nil {
				return nil, err
			}
		} else {
			if err := RestrictDirACL(dir); err != nil {
				return nil, fmt.Errorf("config: restrict dir %s: %w", dir, err)
			}
			if err := os.Chmod(path, 0o600); err != nil {
				return nil, fmt.Errorf("config: chmod %s: %w", path, err)
			}
			if err := RestrictFileACL(path); err != nil {
				return nil, fmt.Errorf("config: restrict %s: %w", path, err)
			}
		}
		return &c, nil
	case errors.Is(err, os.ErrNotExist):
		c := &Config{}
		if err := c.fill(defaultName); err != nil {
			return nil, err
		}
		if err := c.Save(dir); err != nil {
			return nil, err
		}
		return c, nil
	default:
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
}

// fill supplies anything a hand-edited or older file is missing.
func (c *Config) fill(defaultName string) error {
	if c.Name == "" {
		c.Name = defaultName
	}
	if c.DeviceID == "" {
		c.DeviceID = protocol.HardwareAddress()
	}
	if c.PairingID == "" {
		// PairingID is the advertised identity; it must be unique per install so
		// two copies of the product on one machine cannot advertise the same
		// identity with different keys.
		id, err := uuid.NewRandom()
		if err != nil {
			return fmt.Errorf("config: generate pairing id: %w", err)
		}
		c.PairingID = id.String()
	}
	if c.KeySeed == "" {
		seed, err := generateKeySeed()
		if err != nil {
			return err
		}
		c.KeySeed = seed
	}
	if c.Width <= 0 {
		c.Width = 1920
	} else if c.Width < 640 {
		c.Width = 640
	} else if c.Width > 4096 {
		c.Width = 4096
	}
	if c.Height <= 0 {
		c.Height = 1080
	} else if c.Height < 480 {
		c.Height = 480
	} else if c.Height > 2304 {
		c.Height = 2304
	}
	if c.MaxFPS != 30 && c.MaxFPS != 60 {
		c.MaxFPS = 60
	}
	switch c.DecoderMode {
	case "auto", "software":
	default:
		c.DecoderMode = "auto"
	}
	switch c.ColorRange {
	case "auto", "full", "limited":
	default:
		c.ColorRange = "auto"
	}
	switch c.ScaleFilter {
	case "fast", "bilinear", "bicubic":
	default:
		c.ScaleFilter = "fast"
	}
	switch c.AudioBuffer {
	case "low", "balanced", "stable":
	default:
		c.AudioBuffer = "balanced"
	}
	c.AudioDevice = strings.TrimSpace(c.AudioDevice)
	if len(c.AudioDevice) > maxAudioDeviceBytes || !utf8.ValidString(c.AudioDevice) || strings.ContainsRune(c.AudioDevice, 0) {
		c.AudioDevice = ""
	}
	if c.SRTPort < 0 || c.SRTPort > 65535 {
		c.SRTPort = 0
	}
	if !validSRTPassphrase(c.SRTPassphrase) {
		return fmt.Errorf("config: invalid srtPassphrase: must be %d-%d UTF-8 bytes without NUL", srtPassphraseMinBytes, srtPassphraseMaxBytes)
	}
	if c.SRTMaxClients < 0 {
		return errors.New("config: invalid srtMaxClients: must not be negative")
	} else if c.SRTMaxClients > maxSRTClients {
		c.SRTMaxClients = maxSRTClients
	}
	c.SRTBindAddress = strings.TrimSpace(c.SRTBindAddress)
	if c.SRTBindAddress != "" {
		ip := net.ParseIP(c.SRTBindAddress)
		if ip == nil || strings.ContainsAny(c.SRTBindAddress, "% \t\r\n\x00") {
			return fmt.Errorf("config: invalid srtBindAddress %q: must be an IP address without a zone", c.SRTBindAddress)
		}
		c.SRTBindAddress = ip.String()
	}
	c.BroadcastInterface = strings.TrimSpace(c.BroadcastInterface)
	if c.BroadcastInterface != "" {
		if selector, err := protocol.NormalizeInterfaceSelector(c.BroadcastInterface); err == nil {
			c.BroadcastInterface = selector
		} else {
			// An unusable selector falls back to automatic selection instead of
			// failing the whole config load, like the other validated fields.
			c.BroadcastInterface = ""
		}
	}
	return nil
}

// validSRTPassphrase reports whether pass is acceptable to gosrt: either empty
// (no encryption) or 10-80 bytes. Values outside that range or with NUL bytes
// are dropped rather than failing the whole config load.
func validSRTPassphrase(pass string) bool {
	if pass == "" {
		return true
	}
	if len(pass) < srtPassphraseMinBytes || len(pass) > srtPassphraseMaxBytes {
		return false
	}
	return utf8.ValidString(pass) && !strings.ContainsRune(pass, 0)
}

// generateKeySeed creates a fresh 32-byte random pairing seed.
func generateKeySeed() (string, error) {
	seed := make([]byte, keySeedBytes)
	if _, err := rand.Read(seed); err != nil {
		return "", fmt.Errorf("config: generate key seed: %w", err)
	}
	defer clear(seed)
	return base64.StdEncoding.EncodeToString(seed), nil
}

// Save writes the config atomically with mode 0600 via temp file + rename.
func (c *Config) Save(dir string) error {
	seed, err := c.Seed()
	if err != nil {
		return err
	}
	defer clear(seed)
	diskKeySeed, err := protectKeySeed(seed)
	if err != nil {
		return fmt.Errorf("config: protect keySeed: %w", err)
	}
	diskPassphrase, err := protectSRTSecret(c.SRTPassphrase)
	if err != nil {
		return fmt.Errorf("config: protect srtPassphrase: %w", err)
	}
	diskCfg := *c
	diskCfg.KeySeed = diskKeySeed
	diskCfg.SRTPassphrase = diskPassphrase

	data, err := json.MarshalIndent(&diskCfg, "", "  ")
	if err != nil {
		return err
	}
	return WritePrivateFile(filepath.Join(dir, FileName), append(data, '\n'))
}

// restrictedDirs remembers the directories whose DACL WritePrivateFile has
// already restricted in this process, so a burst of preference saves (a
// slider drag) does not call SetNamedSecurityInfo on the directory every
// time. The first write of each process run still restricts it.
var restrictedDirs sync.Map

// WritePrivateFile atomically replaces a file inside the receiver's private
// configuration directory. Protect the temporary copy before writing any data:
// the rename moves that protected DACL onto the final name, so the file is
// never readable by others under any name.
func WritePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: create %s: %w", dir, err)
	}
	if _, ok := restrictedDirs.Load(dir); !ok {
		if err := RestrictDirACL(dir); err != nil {
			return fmt.Errorf("config: restrict dir %s: %w", dir, err)
		}
		restrictedDirs.Store(dir, struct{}{})
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("config: create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: chmod %s: %w", tmpName, err)
	}
	if err := RestrictFileACL(tmpName); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: restrict %s: %w", tmpName, err)
	}
	_, writeErr := tmp.Write(data)
	var syncErr error
	if writeErr == nil {
		syncErr = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("config: write %s: %w", tmpName, err)
	}
	// The temp file's 0600 mode and protected DACL travel with the rename
	// (NTFS keeps the security descriptor when a file moves within a
	// volume), so the final path needs no second Chmod/RestrictFileACL.
	if err := renameReplace(tmpName, path); err != nil {
		return fmt.Errorf("config: rename %s: %w", path, err)
	}
	cleanup = false
	return nil
}

// renameReplace renames tmp over path, retrying briefly when the target is
// momentarily held open by another reader (on Windows an open handle or a
// scanner makes MoveFileEx fail with access denied). A short retry keeps a
// preference save from being lost to a transient reader.
func renameReplace(tmp, path string) error {
	delay := 2 * time.Millisecond
	var err error
	for attempt := 0; attempt < 6; attempt++ {
		if err = os.Rename(tmp, path); err == nil {
			return nil
		}
		if attempt < 5 {
			time.Sleep(delay)
			delay *= 2
		}
	}
	return err
}

// Seed decodes the stored 32-byte Ed25519 seed.
func (c *Config) Seed() ([]byte, error) {
	if c.KeySeed == "" {
		return nil, errors.New("config: empty keySeed")
	}
	seed, _, err := decodeKeySeed(c.KeySeed)
	if err != nil {
		return nil, err
	}
	return seed, nil
}

// protectSRTSecret encodes the SRT passphrase for config.json. On Windows it
// reuses the DPAPI protection of KeySeed (a "dpapi:" prefix, encrypted for the
// current user); elsewhere it stores base64 with a "b64:" prefix in the same
// ACL-restricted file as the other settings. An empty passphrase stays empty
// (unencrypted SRT, the default).
func protectSRTSecret(pass string) (string, error) {
	if pass == "" {
		return "", nil
	}
	if dpapiProtectAtRest {
		return protectKeySeed([]byte(pass))
	}
	return srtBase64Prefix + base64.StdEncoding.EncodeToString([]byte(pass)), nil
}

// decodeSRTPassphrase reverses protectSRTSecret. It reports whether the stored
// value was protected (so Load knows to re-save a hand-edited plaintext
// passphrase protected). A plaintext value is accepted as is.
func decodeSRTPassphrase(stored string) (pass string, protected bool, err error) {
	if stored == "" {
		return "", false, nil
	}
	if strings.HasPrefix(stored, dpapiPrefix) {
		raw, err := unprotectKeySeed(stored)
		if err != nil {
			return "", false, fmt.Errorf("config: decrypt srtPassphrase: %w", err)
		}
		defer clear(raw)
		return string(raw), true, nil
	}
	if encoded, ok := strings.CutPrefix(stored, srtBase64Prefix); ok {
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return "", false, fmt.Errorf("config: decode srtPassphrase: %w", err)
		}
		defer clear(raw)
		return string(raw), true, nil
	}
	return stored, false, nil
}

func decodeKeySeed(raw string) ([]byte, bool, error) {
	if strings.HasPrefix(raw, dpapiPrefix) {
		seed, err := unprotectKeySeed(raw)
		if err != nil {
			return nil, false, err
		}
		if len(seed) != keySeedBytes {
			clear(seed)
			return nil, false, fmt.Errorf("config: keySeed must decode to %d bytes, got %d", keySeedBytes, len(seed))
		}
		return seed, true, nil
	}
	seed, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, false, fmt.Errorf("config: decode keySeed: %w", err)
	}
	if len(seed) != keySeedBytes {
		clear(seed)
		return nil, false, fmt.Errorf("config: keySeed must decode to %d bytes, got %d", keySeedBytes, len(seed))
	}
	return seed, false, nil
}

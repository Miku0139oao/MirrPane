//go:build windows

package setup

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

var procGetUserDefaultUILanguage = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetUserDefaultUILanguage")

// SystemLanguage returns "chinesetraditional" or "english" from the Windows
// display language. Like the previous installer's language list (Traditional
// Chinese first, English second), Chinese and every other language default to
// Traditional Chinese; English display languages select English.
func SystemLanguage() string {
	if procGetUserDefaultUILanguage.Find() == nil {
		lid, _, _ := procGetUserDefaultUILanguage.Call()
		if uint32(lid)&0x3ff == 0x09 { // LANG_ENGLISH
			return "english"
		}
	}
	return "chinesetraditional"
}

// NormalizeLanguage maps a /LANG= value or manifest language to a supported
// language code; "" when unsupported.
func NormalizeLanguage(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "english", "en", "en-us", "en-gb":
		return "english"
	case "chinesetraditional", "zh-tw", "zh-hk", "zh-mo", "zh-hant", "chinese":
		return "chinesetraditional"
	}
	return ""
}

// ResolveLanguage picks the language for a run: /LANG when valid, otherwise
// the system language.
func ResolveLanguage(flag string) string {
	if lang := NormalizeLanguage(flag); lang != "" {
		return lang
	}
	return SystemLanguage()
}

// InstallDirFor is the folder the wizard shows and the engine installs into:
// /DIR when given, otherwise DefaultInstallDir (an existing installation's
// recorded folder, then %LOCALAPPDATA%\Programs\MirrPane).
func InstallDirFor(opts Options) string {
	if d := strings.TrimSpace(opts.Dir); d != "" {
		return NormalizeDir(d)
	}
	return NormalizeDir(DefaultInstallDir())
}

// ValidInstallDir reports whether dir can be used as an install folder.
func ValidInstallDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return userErr(ErrKeyInstallDir, dir, "Please enter an install folder.")
	}
	cleaned := NormalizeDir(dir)
	if !filepath.IsAbs(cleaned) || filepath.Dir(cleaned) == cleaned {
		return userErr(ErrKeyInstallDir, cleaned, "The install folder must be an absolute folder path: %s", cleaned)
	}
	return nil
}

// DirExists reports whether path is an existing directory.
func DirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

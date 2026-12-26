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
	lang, _ := SystemLanguageChoice()
	return lang
}

// SystemLanguageChoice returns the language the Windows display language
// selects and whether it matched neither Chinese nor English. The wizard uses
// the second result to offer a language picker, like Inno Setup's Select
// Setup Language dialog, so users of other display languages can switch to
// English.
func SystemLanguageChoice() (lang string, ambiguous bool) {
	if procGetUserDefaultUILanguage.Find() == nil {
		lid, _, _ := procGetUserDefaultUILanguage.Call()
		switch uint32(lid) & 0x3ff {
		case 0x09: // LANG_ENGLISH
			return "english", false
		case 0x04: // LANG_CHINESE
			return "chinesetraditional", false
		}
	}
	return "chinesetraditional", true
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
// recorded folder, then %LOCALAPPDATA%\Programs\MirrPane). The result is
// CleanInstallDir's canonical spelling.
func InstallDirFor(opts Options) string {
	if d := strings.TrimSpace(opts.Dir); d != "" {
		return CleanInstallDir(d)
	}
	return CleanInstallDir(DefaultInstallDir())
}

// ValidInstallDir reports whether dir can be used as an install folder: an
// absolute path that is not a drive or share root after "." and ".." are
// resolved, and that is not an existing regular file.
func ValidInstallDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return userErr(ErrKeyInstallDir, dir, "Please enter an install folder.")
	}
	cleaned := CleanInstallDir(dir)
	if !filepath.IsAbs(cleaned) || filepath.Dir(cleaned) == cleaned {
		return userErr(ErrKeyInstallDir, cleaned, "The install folder must be an absolute folder path: %s", cleaned)
	}
	if info, err := os.Stat(cleaned); err == nil && !info.IsDir() {
		return userErr(ErrKeyInstallDir, cleaned, "The install folder %s is a file.", cleaned)
	}
	return nil
}

// DirExists reports whether path is an existing directory.
func DirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

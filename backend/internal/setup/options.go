//go:build windows

package setup

import (
	"os"
	"path/filepath"
	"strings"
)

// Options are the installer/uninstaller command-line switches, mirroring the
// Inno Setup switches the app's updater, docs and smoke tests already use:
//
//	/VERYSILENT         no UI at all
//	/SILENT             no questions (the wizard is skipped)
//	/SUPPRESSMSGBOXES   never show a message box
//	/NORESTART          accepted for compatibility
//	/DELETEUSERDATA     uninstall: delete config, logs and screenshots
//	/DIR=<path>         install: destination folder
//	/TASKS=<list>       install: comma-separated tasks (desktopicon)
//	/LOG[=<path>]       write an install log
//	/LANG=<lang>        english or chinesetraditional
//
// UninstallDir is internal: the temp copy of the uninstaller receives the
// install folder of the original unins000.exe because its own executable
// lives in %TEMP%.
type Options struct {
	Silent           bool
	VerySilent       bool
	SuppressMsgBoxes bool
	NoRestart        bool
	DeleteUserData   bool
	Dir              string
	Tasks            []string
	LogPath          string
	Lang             string
	UninstallDir     string
	RawArgs          []string
}

// ParseOptions parses the command line. Unknown arguments are ignored, as
// Inno Setup ignores unknown switches.
func ParseOptions(args []string) Options {
	opts := Options{RawArgs: append([]string(nil), args...)}
	for _, arg := range args {
		a := strings.TrimSpace(arg)
		if a == "" {
			continue
		}
		switch strings.ToUpper(a) {
		case "/VERYSILENT", "-VERYSILENT", "--VERYSILENT":
			opts.VerySilent = true
		case "/SILENT", "-SILENT", "--SILENT":
			opts.Silent = true
		case "/SUPPRESSMSGBOXES", "-SUPPRESSMSGBOXES":
			opts.SuppressMsgBoxes = true
		case "/NORESTART", "-NORESTART":
			opts.NoRestart = true
		case "/DELETEUSERDATA", "-DELETEUSERDATA":
			opts.DeleteUserData = true
		case "/LOG", "-LOG":
			opts.LogPath = filepath.Join(os.TempDir(), "MirrPaneSetup.log")
		default:
			switch {
			case hasPrefixFold(a, "/DIR="):
				opts.Dir = unquote(a[len("/DIR="):])
			case hasPrefixFold(a, "/TASKS="):
				opts.Tasks = parseTaskList(a[len("/TASKS="):])
			case hasPrefixFold(a, "/LOG="):
				opts.LogPath = unquote(a[len("/LOG="):])
			case hasPrefixFold(a, "/LANG="):
				opts.Lang = strings.ToLower(unquote(a[len("/LANG="):]))
			case hasPrefixFold(a, "--uninstall-dir="):
				opts.UninstallDir = unquote(a[len("--uninstall-dir="):])
			}
		}
	}
	return opts
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

func parseTaskList(raw string) []string {
	var tasks []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.ToLower(strings.TrimSpace(unquote(part)))
		if part != "" {
			tasks = append(tasks, part)
		}
	}
	return tasks
}

// IsSilent reports whether the run must not ask questions (/SILENT or
// /VERYSILENT). The uninstaller treats both as "keep user data unless
// /DELETEUSERDATA", matching Inno's UninstallSilent.
func (o Options) IsSilent() bool { return o.Silent || o.VerySilent }

// HasTask reports whether the task list from /TASKS contains name.
func (o Options) HasTask(name string) bool {
	name = strings.ToLower(name)
	for _, t := range o.Tasks {
		if t == name {
			return true
		}
	}
	return false
}

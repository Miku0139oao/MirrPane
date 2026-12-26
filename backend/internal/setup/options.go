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
//	/SILENT             no questions (the installer shows a progress-only
//	                    window; the uninstaller does the same)
//	/SUPPRESSMSGBOXES   never show a message box
//	/NORESTART          accepted for compatibility
//	/RELAUNCH           install: start the installed app after a silent install
//	/DELETEUSERDATA     uninstall: delete config, logs and screenshots
//	/DIR=<path>         install: destination folder
//	/TASKS=<list>       install: comma-separated tasks (desktopicon, * for all,
//	                    !name to disable)
//	/LOG[=<path>]       write an install log
//	/LANG=<lang>        english or chinesetraditional
//
// UninstallDir and Handoff are internal to the uninstaller: the temp copy of
// unins000.exe receives the install folder of the original because its own
// executable lives in %TEMP%, and Handoff says the original unins000.exe is
// still running and will remove itself, so the engine leaves that file to it.
type Options struct {
	Silent           bool
	VerySilent       bool
	SuppressMsgBoxes bool
	NoRestart        bool
	Relaunch         bool
	DeleteUserData   bool
	Dir              string
	Tasks            []string
	LogPath          string
	Lang             string
	UninstallDir     string
	Handoff          bool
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
		case "/RELAUNCH", "-RELAUNCH":
			opts.Relaunch = true
		case "/DELETEUSERDATA", "-DELETEUSERDATA":
			opts.DeleteUserData = true
		case "--UNINSTALL-HANDOFF":
			opts.Handoff = true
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
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' && !strings.Contains(s[1:len(s)-1], `"`) {
		return s[1 : len(s)-1]
	}
	return s
}

// parseTaskList parses an Inno Setup task list: comma-separated names, with
// "*" selecting every task and a "!" prefix explicitly disabling one. The
// whole value is unquoted before splitting, so /TASKS="desktopicon,other"
// reaches the same list as /TASKS=desktopicon,other.
func parseTaskList(raw string) []string {
	raw = unquote(raw)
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
// /VERYSILENT). The uninstaller keeps user data unless /DELETEUSERDATA,
// matching Inno's UninstallSilent.
func (o Options) IsSilent() bool { return o.Silent || o.VerySilent }

// HasTask reports whether the task list from /TASKS enables name, honouring
// Inno's "*" (all tasks) and "!name" (disable) entries in list order.
func (o Options) HasTask(name string) bool {
	name = strings.ToLower(name)
	enabled := false
	for _, t := range o.Tasks {
		switch {
		case t == "*":
			enabled = true
		case t == "!"+name:
			enabled = false
		case t == name:
			enabled = true
		}
	}
	return enabled
}

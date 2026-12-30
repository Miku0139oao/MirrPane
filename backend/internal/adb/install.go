package adb

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// InstallError reports a device-side rejection of an APK install: adb printed
// an INSTALL_FAILED_* status (or another Failure [...] summary) instead of
// succeeding. Code holds the status token (for example
// "INSTALL_FAILED_VERSION_DOWNGRADE"), Detail adb's explanation when it gave
// one, and Output the combined stdout and stderr of the install command.
type InstallError struct {
	Code   string
	Detail string
	Output string
}

func (e *InstallError) Error() string {
	switch {
	case e.Code != "" && e.Detail != "":
		return fmt.Sprintf("adb install: %s: %s", e.Code, e.Detail)
	case e.Code != "":
		return "adb install: " + e.Code
	case e.Detail != "":
		return "adb install: " + e.Detail
	default:
		return "adb install failed"
	}
}

var (
	// installStatusCodePattern finds an Android Package Manager status token
	// (INSTALL_FAILED_*, INSTALL_PARSE_FAILED_*, ...) in adb's output, with the
	// explanation that follows "CODE:" up to the closing bracket or line end.
	installStatusCodePattern = regexp.MustCompile(`(INSTALL_[A-Z0-9_]+)(?::\s*([^\]\r\n]*))?`)
	// installFailurePattern catches a "Failure [...]" summary whose status is
	// not an INSTALL_* token (for example DELETE_FAILED_* from another command).
	installFailurePattern = regexp.MustCompile(`(?i)Failure\s*\[([^\]\r\n]*)\]`)
)

// Install installs an APK on the device identified by serial with
// `adb -s <serial> install -r <apkPath>`; -r reinstalls an existing app while
// keeping its data. A device-side rejection such as
// INSTALL_FAILED_VERSION_DOWNGRADE is returned as *InstallError carrying the
// status code and adb's explanation, so callers can show an actionable message.
func (c *Client) Install(ctx context.Context, serial, apkPath string) error {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return errors.New("adb install: empty serial")
	}
	if strings.HasPrefix(serial, "-") {
		return errors.New("adb install: invalid serial")
	}
	if strings.TrimSpace(apkPath) == "" {
		return errors.New("adb install: empty apk path")
	}
	if strings.HasPrefix(strings.TrimSpace(apkPath), "-") {
		return fmt.Errorf("adb install: invalid apk path %q", apkPath)
	}
	stdout, stderr, err := c.run(ctx, "-s", serial, "install", "-r", apkPath)
	combined := stdout
	if stderr != "" {
		combined += "\n" + stderr
	}
	if ie := parseInstallFailure(combined); ie != nil {
		return ie
	}
	if err != nil {
		return formatCmdError("adb install", err, stdout, stderr)
	}
	// Older adb releases sometimes exit 0 even when the install failed and
	// printed an error instead of a Failure [...] summary; do not report that
	// as success.
	lower := strings.ToLower(combined)
	if strings.Contains(lower, "failed to install") || strings.Contains(lower, "error:") {
		return formatCmdError("adb install", nil, stdout, stderr)
	}
	return nil
}

// parseInstallFailure extracts the device-side install failure summary from
// adb's output, or returns nil when the output carries none.
func parseInstallFailure(output string) *InstallError {
	trimmed := strings.TrimSpace(output)
	if m := installStatusCodePattern.FindStringSubmatch(output); m != nil {
		return &InstallError{
			Code:   m[1],
			Detail: cleanInstallDetail(m[2]),
			Output: trimmed,
		}
	}
	if m := installFailurePattern.FindStringSubmatch(output); m != nil {
		body := strings.TrimSpace(m[1])
		code, detail, found := strings.Cut(body, ":")
		if !found {
			return &InstallError{Code: body, Output: trimmed}
		}
		return &InstallError{
			Code:   strings.TrimSpace(code),
			Detail: cleanInstallDetail(detail),
			Output: trimmed,
		}
	}
	return nil
}

// cleanInstallDetail trims surrounding whitespace and trailing punctuation adb
// adds around a bracketed Failure summary.
func cleanInstallDetail(detail string) string {
	detail = strings.TrimSpace(detail)
	detail = strings.TrimRight(detail, "]")
	return strings.TrimSpace(detail)
}

//go:build windows

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// The startup entry is written, updated and removed under its own value name
// and nothing else in the key is touched.
func TestSetAutostartValueRoundTrip(t *testing.T) {
	// Use a scratch key so the real Run key is never written by tests.
	keyPath := `Software\MirrPaneTest-run`
	t.Cleanup(func() { _ = registry.DeleteKey(registry.CURRENT_USER, keyPath) })
	if err := registry.DeleteKey(registry.CURRENT_USER, keyPath); err != nil && err != registry.ErrNotExist {
		t.Skipf("cannot reset scratch key: %v", err)
	}
	other := `"C:\other.exe"`
	k, _, err := registry.CreateKey(registry.CURRENT_USER, keyPath, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("create scratch key: %v", err)
	}
	if err := k.SetStringValue("Other", other); err != nil {
		k.Close()
		t.Fatalf("seed other value: %v", err)
	}
	k.Close()

	cmd := `"C:\Program Files\MirrPane\MirrPane.exe" -autostart`
	if err := setAutostartValue(keyPath, autostartValueName, true, cmd); err != nil {
		t.Fatalf("enable: %v", err)
	}
	got := readAutostartValue(t, keyPath, autostartValueName)
	if got != cmd {
		t.Fatalf("enabled value = %q, want %q", got, cmd)
	}
	// Updating replaces the command in place.
	cmd2 := `"D:\portable\MirrPane.exe" -autostart`
	if err := setAutostartValue(keyPath, autostartValueName, true, cmd2); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := readAutostartValue(t, keyPath, autostartValueName); got != cmd2 {
		t.Fatalf("updated value = %q, want %q", got, cmd2)
	}
	// Disabling removes only our value.
	if err := setAutostartValue(keyPath, autostartValueName, false, ""); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if got := readAutostartValue(t, keyPath, autostartValueName); got != "" {
		t.Fatalf("value still present after disable: %q", got)
	}
	if got := readAutostartValue(t, keyPath, "Other"); got != other {
		t.Fatalf("other value changed: %q", got)
	}
	// Disabling again is harmless.
	if err := setAutostartValue(keyPath, autostartValueName, false, ""); err != nil {
		t.Fatalf("disable twice: %v", err)
	}
	// An empty command cannot be enabled.
	if err := setAutostartValue(keyPath, autostartValueName, true, "  "); err == nil {
		t.Fatal("enabling with an empty command succeeded")
	}
}

func TestAutostartCommandQuotesExecutable(t *testing.T) {
	cmd := autostartCommand()
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("no executable path: %v", err)
	}
	if !strings.HasPrefix(cmd, `"`+exe+`"`) || !strings.HasSuffix(cmd, " -autostart") {
		t.Fatalf("autostartCommand() = %q, want the quoted %q plus -autostart", cmd, exe)
	}
	// The command starts with an absolute path, which is what the Run key
	// needs.
	if _, err := exec.LookPath(exe); err != nil {
		t.Fatalf("executable path is not runnable: %v", err)
	}
}

func readAutostartValue(t *testing.T, keyPath, valueName string) string {
	t.Helper()
	k, err := registry.OpenKey(registry.CURRENT_USER, keyPath, registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("open scratch key: %v", err)
	}
	defer k.Close()
	s, _, err := k.GetStringValue(valueName)
	if err != nil {
		return ""
	}
	return s
}

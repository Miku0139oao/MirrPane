//go:build windows

package main

import "testing"

// TestScopedUpdateQuitEventMatchesInstaller pins the FNV-1a algorithm shared
// with installer/MirrPane.iss and scripts/test-installer.ps1.
func TestScopedUpdateQuitEventMatchesInstaller(t *testing.T) {
	cases := map[string]string{
		`C:\Users\Example\AppData\Local\Programs\MirrPane`: `Local\MirrPane.UpdateQuit-9d6ecebb`,
		`D:\Tools\MirrPane\`: `Local\MirrPane.UpdateQuit-98dfafa6`,
		`C:/Users/Example/AppData/Local/Programs/MirrPane/`: `Local\MirrPane.UpdateQuit-9d6ecebb`,
	}
	for in, want := range cases {
		if got := scopedUpdateQuitEventName(in); got != want {
			t.Errorf("scopedUpdateQuitEventName(%q) = %q, want %q", in, got, want)
		}
	}
}

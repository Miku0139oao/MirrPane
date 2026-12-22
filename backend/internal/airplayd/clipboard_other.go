//go:build !windows

package airplayd

import "errors"

// The receiver's clipboard sync targets Windows, where MirrPane runs. Other
// builds keep the feature inert instead of failing to compile.

func readPlatformClipboard() (string, bool) { return "", false }

func writePlatformClipboard(string) error {
	return errors.New("clipboard sync is only supported on Windows")
}

func platformClipboardSequence() uint32 { return 0 }

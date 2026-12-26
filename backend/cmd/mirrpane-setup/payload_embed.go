//go:build windows && installer_payload

package main

import _ "embed"

// payloadZip is the installer payload: the packaged MirrPane folder plus the
// uninstaller (unins000.exe). installer/build-installer.ps1 creates payload.zip
// in this directory and builds with -tags installer_payload; the zip is never
// committed.
//
//go:embed payload.zip
var payloadZip []byte

// loadPayload returns the embedded installer payload.
func loadPayload() ([]byte, error) {
	return payloadZip, nil
}

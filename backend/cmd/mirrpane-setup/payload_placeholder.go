//go:build windows && !installer_payload

package main

import "errors"

// loadPayload fails in a development build: payload.zip only exists while
// installer/build-installer.ps1 packs a release, and it is embedded under the
// installer_payload build tag.
func loadPayload() ([]byte, error) {
	return nil, errors.New("this development build has no embedded installer payload; build with installer/build-installer.ps1")
}

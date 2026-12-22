//go:build !windows

package main

import "errors"

// The DirectShow virtual camera exists only on Windows; outside Windows the
// card reports the component as missing and the actions explain that.

func vircamSignatureOf(bundled, classes string) vircamStatusSignature {
	return vircamStatusSignature{}
}

func detectVircam(bundled, classes string) (vircamState, bool) {
	return vircamBundledMissing, false
}

func detectVircamState(bundled, classes string) vircamState {
	return vircamBundledMissing
}

func installVirtualCamera(bundled, classes string) error {
	return errors.New("虛擬攝影機僅支援 Windows")
}

func removeVirtualCamera(classes string) error {
	return nil
}

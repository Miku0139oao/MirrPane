//go:build !windows

package main

import "errors"

// The DirectShow virtual camera exists only on Windows; outside Windows the
// card reports the component as missing and the actions explain that.

type vircamRoot struct{}

func vircamUserRoot(string) vircamRoot    { return vircamRoot{} }
func vircamMachineRoot(string) vircamRoot { return vircamRoot{} }

func vircamSignatureOf(bundled string, user, machine vircamRoot) vircamStatusSignature {
	return vircamStatusSignature{}
}

func detectVircam(bundled string, user, machine vircamRoot) vircamDetection {
	return vircamDetection{state: vircamBundledMissing}
}

func detectVircamState(bundled string, user, machine vircamRoot) vircamState {
	return vircamBundledMissing
}

func installVirtualCamera(bundled string, user vircamRoot) error {
	return errors.New(tr("虛擬攝影機僅支援 Windows"))
}

func removeVirtualCamera(root vircamRoot) error {
	return nil
}

func vircamRunElevated(machineInstall bool, dll string) error {
	return errors.New(tr("虛擬攝影機僅支援 Windows"))
}

func vircamNotifyDeviceChange() {}

func vircamMachineHelperMain(mode string, args []string) int {
	return 1
}

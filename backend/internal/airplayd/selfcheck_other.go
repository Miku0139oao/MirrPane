//go:build !windows

package airplayd

import "os/exec"

func hideSelfCheckWindow(*exec.Cmd) {}

func selfCheckD3D11Available() (string, error) {
	return "", errSelfCheckUnsupported
}

func selfCheckVircamItems(string) []SelfCheckItem {
	return []SelfCheckItem{
		{ID: "vircam_machine_registration", Name: "虛擬攝影機（全系統）", Status: SelfCheckSkip, Detail: "僅 Windows 支援"},
		{ID: "vircam_user_registration", Name: "虛擬攝影機（目前使用者）", Status: SelfCheckSkip, Detail: "僅 Windows 支援"},
	}
}

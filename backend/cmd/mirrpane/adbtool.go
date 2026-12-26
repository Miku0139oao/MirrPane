package main

import (
	"context"
	"fmt"

	"github.com/Miku0139oao/MirrPane/backend/internal/platformtools"
)

// installADB downloads Android platform-tools from Google, verifies the
// archive against the checksum published in Google's SDK repository manifest
// and installs it to <installDir>/platform-tools, where the receiver's adb
// lookup finds it. It runs from the Android dialog when adb is missing; the
// download reports progress through adbInstallPct on the UI thread.
func (a *mirrpaneApp) installADB() {
	if a.demo || a.adbInstallBusy || a.closed.Load() {
		return
	}
	a.adbInstallBusy = true
	a.adbInstallPct = -1
	go func() {
		// The download reports every 32 KiB chunk; only a change of the whole
		// percentage is worth a view rebuild.
		lastPct := -1
		res, err := platformtools.Install(context.Background(), a.installDir, func(done, total int64) {
			pct := -1
			if total > 0 {
				pct = int(done * 100 / total)
				if pct > 100 {
					pct = 100
				}
			}
			if pct == lastPct {
				return
			}
			lastPct = pct
			a.dispatchUI(func() {
				if a.adbInstallBusy {
					a.adbInstallPct = pct
				}
			})
		})
		a.dispatchUI(func() {
			a.adbInstallBusy = false
			a.adbInstallPct = -1
			if err != nil {
				a.androidErr = tr("下載 adb 失敗：") + err.Error()
				a.pendingToast = a.androidErr
				return
			}
			a.androidErr = ""
			a.pendingToast = fmt.Sprintf(tr("已安裝 adb %s（已驗證 Google 校驗碼，SHA-256 %s…）"), res.Version, shortSHA256(res.SHA256))
			a.refreshAndroidDevices()
		})
	}()
}

// shortSHA256 abbreviates a hex digest for the toast; the full value is in
// the installer result.
func shortSHA256(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
}

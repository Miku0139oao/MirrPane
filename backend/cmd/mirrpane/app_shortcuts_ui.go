package main

import (
	"github.com/egoist/mygo/ui"
)

func (a *mirrpaneApp) openShortcuts() {
	a.showSettings = false
	a.showLogs = false
	a.showAndroid = false
	a.showAndroidText = false
	a.settingsConfirm = ""
	a.settingsDiscardConfirm = false
	a.showShortcuts = true
}

// buildShortcutsModal shows an in-app keyboard shortcut reference sheet.
func (a *mirrpaneApp) buildShortcutsModal(c *ui.Context) {
	a.modalOverlay(c.Key("shortcuts-panel"), tr("快捷鍵一覽"), &a.showShortcuts, 520, 0, 20, 14, false, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Icon(c, icons.help).Width(17).Height(17).TextColor(colAccentText)
			ui.Text(c, tr("快捷鍵一覽")).Font(fontDisplay).FontSize(16.5).Bold().TextColor(colInk)
			ui.Spacer(c)
			if iconButtonQuiet(c, "help-close", icons.close, tr("關閉 (Esc)"), false, false).Clicked() {
				a.showShortcuts = false
			}
		})
		ui.Scroll(c).Grow(1).FillWidth().Children(func() {
			ui.Column(c).FillWidth().Gap(10).Children(func() {
				sectionLabel(c, tr("全域與視窗"))
				infoRow(c, tr("全螢幕／雙擊畫面（非 Android）"), "F11")
				infoRow(c, tr("視窗置頂"), "Ctrl+T")
				infoRow(c, tr("開啟設定"), "Ctrl+K / Ctrl+,")
				infoRow(c, tr("開啟日誌"), "Ctrl+L")
				infoRow(c, tr("快捷鍵一覽"), "F1 / ?")
				infoRow(c, tr("關閉對話框／離開全螢幕"), "Esc")

				ui.Box(c).FillWidth().Height(1).Background(colHairline).MarginY(2)
				sectionLabel(c, tr("鏡像畫面與聲音"))
				infoRow(c, tr("叫出並聚焦串流工具列"), "F10")
				infoRow(c, tr("隱藏／顯示工具列（移到視窗頂端或按 B 可叫回）"), "B")
				infoRow(c, tr("儲存截圖"), "Ctrl+S")
				infoRow(c, tr("開始／停止錄影"), "Ctrl+R")
				infoRow(c, tr("儲存最近幾秒的即時重播"), "Ctrl+Shift+R")
				infoRow(c, tr("中斷連線"), "Ctrl+D")
				infoRow(c, tr("順時針旋轉 90°"), "R")
				infoRow(c, tr("水平翻轉"), "H")
				infoRow(c, tr("切換填滿視窗"), "Z")
				infoRow(c, tr("切換靜音"), "M")
				infoRow(c, tr("切換效能 HUD"), "I")

				ui.Box(c).FillWidth().Height(1).Background(colHairline).MarginY(2)
				sectionLabel(c, tr("Android 鏡像控制"))
				infoRow(c, tr("返回鍵"), "Esc")
				infoRow(c, tr("熄屏操控（Android）"), "Ctrl+O")
				infoRow(c, tr("輸入文字到 Android（彈出輸入框）"), "F2")
				infoRow(c, tr("貼上電腦剪貼簿文字到 Android"), "Ctrl+Shift+V")
				infoRow(c, tr("裝置導覽按鍵（工具列未聚焦時）"), tr("方向鍵 / Enter / Tab / Backspace / Delete"))
			})
		})
		ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
			primaryButton(c, "help-done", icons.check, tr("關閉"), func() { a.showShortcuts = false })
		})
	})
}

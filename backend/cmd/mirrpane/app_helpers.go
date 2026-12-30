package main

import (
	"fmt"
	"net/url"
	"os/exec"
	"runtime"
	"strings"

	"github.com/egoist/mygo/ui"
)

// shortcut reports whether the key was pressed this frame for the first time.
// MyGo sets the auto-repeat flag when Shortcut consumes the key, so asking
// ShortcutRepeated right after the match distinguishes a held key from a
// fresh press.
func shortcut(c *ui.Context, mods ui.Modifiers, key ui.Key) bool {
	return c.Shortcut(mods, key) && !c.ShortcutRepeated()
}

func pinLabel(pinned bool) string {
	if pinned {
		return tr("取消置頂")
	}
	return tr("視窗置頂")
}

func fullscreenLabel(fs bool) string {
	if fs {
		return tr("離開全螢幕")
	}
	return tr("全螢幕")
}

func flipLabel(on bool) string {
	if on {
		return tr("翻轉：開")
	}
	return tr("翻轉：關")
}

func fillLabel(on bool) string {
	if on {
		return tr("填滿：開")
	}
	return tr("填滿：關")
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

// reasonText renders a receiver state reason for the active UI language.
// The receiver's internal tokens are compared in code too (for example
// "audio"), so the known tokens and common receiver progress messages are
// translated here instead of on the receiver side; any other text is shown
// as sent (mapped by translateMessage where known).
func reasonText(reason, fallback string) string {
	if strings.TrimSpace(reason) == "" {
		return fallback
	}
	switch reason {
	case "fairplay setup":
		return tr("正在進行 FairPlay 驗證…")
	case "pair-setup":
		return tr("正在進行裝置配對…")
	case "sender closed the stream":
		return tr("傳送端已中斷串流")
	}
	return translateMessage(reason)
}

func shortFingerprint(fp string) string {
	if len(fp) <= 16 {
		return fp
	}
	return fp[:8] + "…" + fp[len(fp)-8:]
}

// openFolder opens dir in the system file manager. Tests replace it so they
// never launch Explorer.
var openFolder = func(dir string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer.exe", dir)
	case "darwin":
		cmd = exec.Command("open", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// openURL opens an https link in the user's browser. Only GitHub links are
// expected (the release page the checker stored); anything else is refused so
// a tampered response cannot launch arbitrary schemes.
func openURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || !strings.EqualFold(u.Host, "github.com") {
		return fmt.Errorf("refusing to open %q", raw)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", raw)
	case "darwin":
		cmd = exec.Command("open", raw)
	default:
		cmd = exec.Command("xdg-open", raw)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

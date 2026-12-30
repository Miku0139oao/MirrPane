package main

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// writeDiagnosticsBundle writes a support archive into logs/ using an
// allowlist of files and redacted config values. It never includes pairing
// keys, SRT passphrases, trusted senders or recordings.
func writeDiagnosticsBundle(installDir, version string, state *ReceiverState) (string, error) {
	logsDir := filepath.Join(installDir, "logs")
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		return "", err
	}
	name := fmt.Sprintf("MirrPane-diag-%s-%s.zip", version, time.Now().Format("20060102-150405"))
	out := filepath.Join(logsDir, name)
	f, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	zw := zip.NewWriter(f)
	cleanup := func() {
		_ = zw.Close()
		_ = f.Close()
		_ = os.Remove(out)
	}
	add := func(entry string, data []byte) error {
		w, err := zw.Create(entry)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	addFile := func(entry, path string, maxBytes int64) error {
		src, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		defer src.Close()
		info, err := src.Stat()
		if err != nil || info.IsDir() {
			return nil
		}
		w, err := zw.Create(entry)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, io.LimitReader(src, maxBytes))
		return err
	}

	var info strings.Builder
	fmt.Fprintf(&info, "MirrPane diagnostics\n")
	fmt.Fprintf(&info, "version: %s\n", version)
	fmt.Fprintf(&info, "time: %s\n", time.Now().Format(time.RFC3339))
	fmt.Fprintf(&info, "os: %s/%s (%s)\n", runtime.GOOS, runtime.GOARCH, runtime.Version())
	fmt.Fprintf(&info, "installDir: %s\n", installDir)
	if state != nil {
		fmt.Fprintf(&info, "status: %s source=%s decoder=%s hwMode=%s\n", state.Status, state.Source, state.Decoder, state.HWMode)
	}
	if err := add("info.txt", []byte(info.String())); err != nil {
		cleanup()
		return "", err
	}
	stateJSON, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		cleanup()
		return "", err
	}
	if err := add("state.json", stateJSON); err != nil {
		cleanup()
		return "", err
	}

	// Redact secrets from config.json instead of copying it blindly.
	if raw, err := os.ReadFile(ConfigPath(installDir)); err == nil {
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil && m != nil {
			for k := range m {
				if strings.EqualFold(k, "keySeed") || strings.EqualFold(k, "srtPassphrase") {
					delete(m, k)
				}
			}
			if cleaned, err := json.MarshalIndent(m, "", "  "); err == nil {
				_ = add("config.json", cleaned)
			}
		}
	}
	_ = addFile("ui_prefs.json", UIPrefsPath(installDir), 1<<20)

	// Native component status (paths and sizes only).
	var native strings.Builder
	for _, rel := range []string{
		filepath.Join("virtual-camera", "MirrPaneVirtualCamera.dll"),
		filepath.Join("obs-plugin", obsPluginModule+".dll"),
		filepath.Join("ffmpeg", "avcodec-63.dll"),
	} {
		p := filepath.Join(installDir, rel)
		if info, err := os.Stat(p); err == nil {
			fmt.Fprintf(&native, "%s: present %d bytes\n", rel, info.Size())
		} else {
			fmt.Fprintf(&native, "%s: missing\n", rel)
		}
	}
	fmt.Fprintf(&native, "obs plugin state: %d\n", detectOBSPluginState(filepath.Join(installDir, "obs-plugin", obsPluginModule+".dll")))
	_ = add("native.txt", []byte(native.String()))

	for _, entry := range []struct {
		name string
		path string
	}{
		{"logs/airplayd.log", filepath.Join(logsDir, "airplayd.log")},
		{"logs/airplayd.log.1", filepath.Join(logsDir, "airplayd.log.1")},
		{"logs/airplayd.stderr.log", filepath.Join(logsDir, "airplayd.stderr.log")},
		{"logs/mirrpane.log", filepath.Join(logsDir, "mirrpane.log")},
		{"logs/mirrpane.log.1", filepath.Join(logsDir, "mirrpane.log.1")},
	} {
		if err := addFile(entry.name, entry.path, 8<<20); err != nil {
			cleanup()
			return "", err
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		_ = os.Remove(out)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(out)
		return "", err
	}
	return out, nil
}

// exportDiagnostics writes the bundle on a worker and reports the result on
// the UI thread.
func (a *mirrpaneApp) exportDiagnostics() {
	if a.demo {
		a.pendingToast = tr("預覽模式無法匯出診斷包")
		return
	}
	state := a.snap.State
	go func() {
		path, err := writeDiagnosticsBundle(a.installDir, appVersion, state)
		if err != nil {
			a.toastAsync(tr("匯出診斷包失敗：") + err.Error())
			return
		}
		a.toastAsync(tr("已匯出診斷包：") + filepath.Base(path))
	}()
}

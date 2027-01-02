package main

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepairConfigFilesBacksUpCorruptFiles(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"config.json", "trusted_senders.json"} {
		if err := os.WriteFile(filepath.Join(cfgDir, name), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "ui_prefs.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := repairConfigFiles(dir, "config: parse config.json: invalid character"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"config.json", "trusted_senders.json", "ui_prefs.json"} {
		if _, err := os.Stat(filepath.Join(cfgDir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s still at its original path (err=%v)", name, err)
		}
		matches, _ := filepath.Glob(filepath.Join(cfgDir, name+".corrupt-*"))
		if len(matches) != 1 {
			t.Fatalf("%s backups = %v, want one", name, matches)
		}
	}
	if !failNeedsConfigRepair("config: parse config.json: invalid character") {
		t.Fatal("parse failure not recognized as repairable")
	}
	if failNeedsConfigRepair("連接埠 7000 已被占用") {
		t.Fatal("unrelated failure offered config repair")
	}
}

func TestWriteDiagnosticsBundleRedactsSecrets(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "config.json"),
		[]byte(`{"name":"Test","KeySeed":"SUPERSECRETSEED","SRTPassphrase":"PASS12345678","width":1920}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "ui_prefs.json"), []byte(`{"closeToTray":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "logs", "mirrpane.log"), []byte("hello log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, err := writeDiagnosticsBundle(dir, "0.10.14", &ReceiverState{Status: "idle"})
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	seen := map[string]bool{}
	var all strings.Builder
	for _, f := range zr.File {
		seen[f.Name] = true
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "SUPERSECRETSEED") || strings.Contains(string(data), "PASS12345678") {
			t.Fatalf("%s leaked a secret", f.Name)
		}
		all.Write(data)
	}
	for _, want := range []string{"info.txt", "state.json", "config.json", "ui_prefs.json", "logs/mirrpane.log", "native.txt"} {
		if !seen[want] {
			t.Errorf("bundle missing %s", want)
		}
	}
	if !strings.Contains(all.String(), "hello log") {
		t.Errorf("bundle missing log contents")
	}
}

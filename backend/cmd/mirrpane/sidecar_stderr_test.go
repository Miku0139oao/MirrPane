package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// LogTail reads the previous run and captured stderr after the current log,
// so a crash trace from airplayd.stderr.log reaches the log dialog.
func TestLogTailIncludesPreviousRunAndStderr(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "logs", "airplayd.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath+".1", []byte("previous-run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("current-run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(logPath), "airplayd.stderr.log"), []byte("panic: boom\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewSidecar(dir, nil)
	got := strings.Join(s.LogTail(10), "\n")
	for _, want := range []string{"previous-run", "current-run", "panic: boom"} {
		if !strings.Contains(got, want) {
			t.Fatalf("LogTail missing %q: %q", want, got)
		}
	}
	if strings.Index(got, "previous-run") > strings.Index(got, "current-run") {
		t.Fatalf("previous run must come before current run: %q", got)
	}
}

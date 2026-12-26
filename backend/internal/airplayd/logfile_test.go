package airplayd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReceiverLogRotatesPreviousRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "airplayd.log")
	if err := os.WriteFile(path+".1", []byte("older"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("previous run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := openReceiverLog(path, 12<<10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Write([]byte("this run\n")); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path + ".1"); err != nil || string(got) != "previous run\n" {
		t.Fatalf("rotated log = %q, %v", got, err)
	}
	if got, err := os.ReadFile(path); err != nil || !strings.Contains(string(got), "this run") {
		t.Fatalf("current log = %q, %v", got, err)
	}
}

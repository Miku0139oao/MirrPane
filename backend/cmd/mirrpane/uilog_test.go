package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenUILogRotatesAndBounds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mirrpane.log")
	if err := os.WriteFile(path, []byte("previous ui run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := openUILog(path, 12<<10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Write([]byte("this ui run\n")); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path + ".1"); err != nil || string(got) != "previous ui run\n" {
		t.Fatalf("rotated UI log = %q, %v", got, err)
	}
	if got, err := os.ReadFile(path); err != nil || !strings.Contains(string(got), "this ui run") {
		t.Fatalf("current UI log = %q, %v", got, err)
	}
}

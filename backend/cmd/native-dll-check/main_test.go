package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed"
	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed/obsfeedtest"
)

func TestRunChecksProtocol(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "MirrPaneOBS.dll")
	bad := filepath.Join(dir, "MirrPaneVirtualCamera.dll")
	if err := os.WriteFile(good, obsfeedtest.BuildDLL(obsfeed.Version, obsfeed.Magic, nil), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, obsfeedtest.BuildDLL(obsfeed.Version+1, obsfeed.Magic, nil), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{good}, &out, &errOut); code != 0 {
		t.Fatalf("good DLL: exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "protocol v1 ok") {
		t.Fatalf("good DLL output = %q", out.String())
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{good, bad}, &out, &errOut); code != 1 {
		t.Fatalf("mixed DLLs: exit %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "protocol v2") {
		t.Fatalf("mismatch stderr = %q", errOut.String())
	}
	if code := run(nil, &out, &errOut); code != 2 {
		t.Fatalf("no args: exit %d, want 2", code)
	}
	if code := run([]string{filepath.Join(dir, "missing.dll")}, &out, &errOut); code != 1 {
		t.Fatalf("missing DLL: exit %d, want 1", code)
	}
}

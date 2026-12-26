package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Miku0139oao/MirrPane/backend/internal/updatecheck"
)

func TestUpdateInstallerDownloadValidation(t *testing.T) {
	assets := []updatecheck.Asset{
		{Name: "MirrPane-0.10.15-setup.exe", BrowserDownloadURL: "https://github.com/Miku0139oao/MirrPane/releases/download/v0.10.15/MirrPane-0.10.15-setup.exe"},
		{Name: "MirrPane-0.10.15-setup.exe.sha256", BrowserDownloadURL: "https://github.com/Miku0139oao/MirrPane/releases/download/v0.10.15/MirrPane-0.10.15-setup.exe.sha256"},
	}
	dl, ok := updateInstallerDownload(assets, "0.10.15")
	if !ok || dl.exeURL == "" || dl.shaURL == "" {
		t.Fatalf("download = %+v, ok=%v", dl, ok)
	}
	if _, ok := updateInstallerDownload(assets, "../evil"); ok {
		t.Fatal("accepted a path-traversal version")
	}
	bad := []updatecheck.Asset{{Name: "MirrPane-0.10.15-setup.exe", BrowserDownloadURL: "http://example.com/x.exe", Digest: "sha256:" + strings.Repeat("a", 64)}}
	if _, ok := updateInstallerDownload(bad, "0.10.15"); ok {
		t.Fatal("accepted a non-GitHub installer URL")
	}
	digest := strings.Repeat("b", 64)
	withDigest := []updatecheck.Asset{{Name: "MirrPane-0.10.15-setup.exe", BrowserDownloadURL: assets[0].BrowserDownloadURL, Digest: "sha256:" + digest}}
	dl, ok = updateInstallerDownload(withDigest, "0.10.15")
	if !ok || dl.digest != digest {
		t.Fatalf("digest download = %+v, ok=%v", dl, ok)
	}
}

func TestParseChecksumAndVerify(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	if got := parseChecksumSHA256([]byte(strings.ToUpper(sum) + "  MirrPane-0.10.15-setup.exe\n")); got != sum {
		t.Fatalf("checksum = %q", got)
	}
	if got := parseChecksumSHA256([]byte("not a checksum")); got != "" {
		t.Fatalf("invalid checksum parsed as %q", got)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "file.bin")
	data := []byte("installer bytes")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(data)
	if err := verifySHA256File(path, hex.EncodeToString(h[:])); err != nil {
		t.Fatalf("verify failed: %v", err)
	}
	if err := verifySHA256File(path, strings.Repeat("0", 64)); err == nil {
		t.Fatal("verify accepted a wrong digest")
	}
}

// A download whose bytes do not match the expected digest must fail and leave
// no installer (or .part) file behind. The URL validator only permits GitHub,
// so this test serves through an override-friendly round tripper.
func TestDownloadAndVerifyRejectsMismatch(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "MirrPane-0.10.15-setup.exe")
	// Redirect is not followed to another host; use a custom transport that
	// answers for the GitHub URL directly.
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       &readerNopCloser{strings.NewReader("tampered")},
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})}
	dl := updateDownload{
		version: "0.10.15",
		exeURL:  "https://github.com/Miku0139oao/MirrPane/releases/download/v0.10.15/MirrPane-0.10.15-setup.exe",
		digest:  strings.Repeat("0", 64),
		name:    "MirrPane-0.10.15-setup.exe",
	}
	err := downloadAndVerifyUpdate(context.Background(), client, dl, dest, nil)
	if err == nil {
		t.Fatal("download accepted mismatched installer")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("installer left behind: %v", err)
	}
	if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
		t.Fatalf("partial file left behind: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type readerNopCloser struct{ *strings.Reader }

func (readerNopCloser) Close() error { return nil }

// The download reports progress while it copies, not only when it finishes:
// the settings card's percentage follows the bytes as they arrive.
func TestDownloadReportsProgressDuringCopy(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "MirrPane-0.10.15-setup.exe")
	body := strings.Repeat("0123456789", 64)
	sum := sha256.Sum256([]byte(body))
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Body:          &anyNopCloser{iotest.OneByteReader(strings.NewReader(body))},
			ContentLength: int64(len(body)),
			Header:        make(http.Header),
			Request:       req,
		}, nil
	})}
	dl := updateDownload{
		version: "0.10.15",
		exeURL:  "https://github.com/Miku0139oao/MirrPane/releases/download/v0.10.15/MirrPane-0.10.15-setup.exe",
		digest:  hex.EncodeToString(sum[:]),
		name:    "MirrPane-0.10.15-setup.exe",
	}
	var calls []int64
	if err := downloadAndVerifyUpdate(context.Background(), client, dl, dest, func(done, total int64) {
		if total != int64(len(body)) {
			t.Errorf("progress total = %d, want %d", total, len(body))
		}
		calls = append(calls, done)
	}); err != nil {
		t.Fatal(err)
	}
	if len(calls) < 10 {
		t.Fatalf("progress calls = %v, want progressive updates", calls)
	}
	if !slices.IsSorted(calls) || calls[len(calls)-1] != int64(len(body)) {
		t.Fatalf("progress calls not increasing to the total: %v", calls)
	}
}

// The in-app updater runs Setup headless, relaunches the app on success, keeps
// a log, and leaves /SUPPRESSMSGBOXES out so a failure shows the installer's
// error box.
func TestUpdateInstallArgs(t *testing.T) {
	a := &mirrpaneApp{installDir: `C:\Users\ada\AppData\Local\Programs\MirrPane`}
	got := a.updateInstallArgs()
	want := []string{
		"/VERYSILENT", "/NORESTART", "/RELAUNCH",
		`/LOG=C:\Users\ada\AppData\Local\Programs\MirrPane\logs\updates\install.log`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("updateInstallArgs = %q, want %q", got, want)
	}
}

type anyNopCloser struct{ io.Reader }

func (anyNopCloser) Close() error { return nil }

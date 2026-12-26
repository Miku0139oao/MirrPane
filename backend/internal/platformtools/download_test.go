package platformtools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// shrinkDownloadTimings makes retries fast for a test and restores the
// package settings afterwards.
func shrinkDownloadTimings(t *testing.T, retries int, base time.Duration) {
	t.Helper()
	oldRetries, oldBase := downloadRetries, downloadRetryBaseDelay
	downloadRetries, downloadRetryBaseDelay = retries, base
	t.Cleanup(func() {
		downloadRetries, downloadRetryBaseDelay = oldRetries, oldBase
	})
}

func TestParseContentRange(t *testing.T) {
	valid := []struct {
		value string
		want  contentRange
	}{
		{"bytes 0-99/200", contentRange{Start: 0, End: 99, Total: 200}},
		{"bytes 100-199/200", contentRange{Start: 100, End: 199, Total: 200}},
		{"bytes 0-0/1", contentRange{Start: 0, End: 0, Total: 1}},
		{"bytes 50-99/*", contentRange{Start: 50, End: 99, Total: -1}},
		{"  Bytes 10-20/30 ", contentRange{Start: 10, End: 20, Total: 30}},
	}
	for _, tc := range valid {
		got, err := parseContentRange(tc.value)
		if err != nil {
			t.Errorf("parseContentRange(%q) error: %v", tc.value, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseContentRange(%q) = %+v, want %+v", tc.value, got, tc.want)
		}
	}

	for _, bad := range []string{
		"",
		"items 0-9/10",
		"bytes 0-9",
		"bytes 0/10",
		"bytes -1-9/10",
		"bytes 0--1/10",
		"bytes 10-5/20",
		"bytes 0-19/15", // total must be greater than end
		"bytes 0-19/20a",
		"bytes 0-19/*extra",
		"bytes 0-19/20, 30",
		"bytes +1-5/10",
	} {
		if got, err := parseContentRange(bad); err == nil {
			t.Errorf("parseContentRange(%q) = %+v, want error", bad, got)
		}
	}
}

// writeRangePart writes parts[start:end] with a 206 Partial Content response
// carrying the given Content-Range header value.
func writeRangePart(w http.ResponseWriter, body []byte, start, end int64, contentRange string) {
	w.Header().Set("Content-Range", contentRange)
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(body[start : end+1])
}

func TestInstallResumesPartialDownloadWithRange(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "resumed-adb-binary"))
	manifest := singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)})
	partial := len(zipBytes) * 3 / 5

	var archiveRequests atomic.Int32
	var rangeMu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repository2-3.xml":
			_, _ = w.Write(manifest)
		case "/repo/pt.zip":
			n := archiveRequests.Add(1)
			rangeMu.Lock()
			ranges = append(ranges, r.Header.Get("Range"))
			rangeMu.Unlock()
			if n == 1 {
				w.Header().Set("Content-Length", strconv.Itoa(len(zipBytes)))
				_, _ = w.Write(zipBytes[:partial])
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				// Abort the connection mid-body so the client sees a dropped
				// transfer and resumes from the bytes it already has.
				panic(http.ErrAbortHandler)
			}
			if got, want := r.Header.Get("Range"), fmt.Sprintf("bytes=%d-", partial); got != want {
				t.Errorf("second archive request Range = %q, want %q", got, want)
				http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
			writeRangePart(w, zipBytes, int64(partial), int64(len(zipBytes)-1),
				fmt.Sprintf("bytes %d-%d/%d", partial, len(zipBytes)-1, len(zipBytes)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv, "/repository2-3.xml", "/repo/")
	shrinkDownloadTimings(t, 2, 10*time.Millisecond)

	parentDir := t.TempDir()
	res, err := Install(context.Background(), parentDir, nil)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if res.Size != int64(len(zipBytes)) || res.SHA256 != hexSHA256(zipBytes) {
		t.Fatalf("result = %+v, want size %d and full SHA-256", res, len(zipBytes))
	}
	got, err := os.ReadFile(filepath.Join(parentDir, "platform-tools", "adb.exe"))
	if err != nil || string(got) != "resumed-adb-binary" {
		t.Fatalf("adb.exe = %q, %v; want resumed-adb-binary", got, err)
	}
	if archiveRequests.Load() != 2 {
		t.Fatalf("archive requests = %d, want 2 (initial + resumed)", archiveRequests.Load())
	}
	rangeMu.Lock()
	defer rangeMu.Unlock()
	if len(ranges) != 2 || ranges[0] != "" || ranges[1] != fmt.Sprintf("bytes=%d-", partial) {
		t.Fatalf("Range headers = %q", ranges)
	}
}

func TestInstallFallsBackToFullResponseWhenRangeIgnored(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "fallback-adb-binary"))
	manifest := singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)})
	partial := len(zipBytes) / 2

	var archiveRequests atomic.Int32
	var secondRange atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repository2-3.xml":
			_, _ = w.Write(manifest)
		case "/repo/pt.zip":
			n := archiveRequests.Add(1)
			if n == 1 {
				w.Header().Set("Content-Length", strconv.Itoa(len(zipBytes)))
				_, _ = w.Write(zipBytes[:partial])
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				panic(http.ErrAbortHandler)
			}
			secondRange.Store(r.Header.Get("Range"))
			// Ignore Range and answer with the complete archive as 200 OK.
			w.Header().Set("Content-Length", strconv.Itoa(len(zipBytes)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv, "/repository2-3.xml", "/repo/")
	shrinkDownloadTimings(t, 2, 10*time.Millisecond)

	parentDir := t.TempDir()
	res, err := Install(context.Background(), parentDir, nil)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if res.Size != int64(len(zipBytes)) || res.SHA256 != hexSHA256(zipBytes) {
		t.Fatalf("result = %+v, want the complete archive hash", res)
	}
	if got, _ := secondRange.Load().(string); !strings.HasPrefix(got, "bytes=") {
		t.Fatalf("second archive request Range = %q, want a resume attempt", got)
	}
	if archiveRequests.Load() != 2 {
		t.Fatalf("archive requests = %d, want 2", archiveRequests.Load())
	}
	st, err := os.Stat(filepath.Join(parentDir, "platform-tools", "adb.exe"))
	if err != nil || st.Size() != int64(len("fallback-adb-binary")) {
		t.Fatalf("adb.exe stat = %+v, %v", st, err)
	}
}

// A 206 whose declared total contradicts the manifest size is rejected rather
// than silently accepted.
func TestInstallRejectsMismatchedContentRangeTotal(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "adb-binary"))
	manifest := singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)})
	partial := len(zipBytes) / 2

	var archiveRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repository2-3.xml":
			_, _ = w.Write(manifest)
		case "/repo/pt.zip":
			n := archiveRequests.Add(1)
			if n == 1 {
				w.Header().Set("Content-Length", strconv.Itoa(len(zipBytes)))
				_, _ = w.Write(zipBytes[:partial])
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				panic(http.ErrAbortHandler)
			}
			writeRangePart(w, zipBytes, int64(partial), int64(len(zipBytes)-1),
				fmt.Sprintf("bytes %d-%d/%d", partial, len(zipBytes)-1, len(zipBytes)+10))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv, "/repository2-3.xml", "/repo/")
	shrinkDownloadTimings(t, 2, 10*time.Millisecond)

	parentDir := t.TempDir()
	_, err := Install(context.Background(), parentDir, nil)
	if err == nil || !strings.Contains(err.Error(), "Content-Range total") {
		t.Fatalf("Install error = %v, want a Content-Range total mismatch", err)
	}
	if archiveRequests.Load() != 2 {
		t.Fatalf("archive requests = %d, want 2 (no further retry after mismatch)", archiveRequests.Load())
	}
	assertDirEmpty(t, parentDir)
}

// A stalled body aborts after the idle timeout (not the whole-request timeout)
// and is retried; when every attempt stalls the install fails with an idle
// timeout error and leaves nothing behind.
func TestInstallIdleTimeoutAbortsStalledDownload(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", strings.Repeat("adb", 1000)))
	manifest := singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)})
	release := make(chan struct{})
	var archiveRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repository2-3.xml":
			_, _ = w.Write(manifest)
		case "/repo/pt.zip":
			archiveRequests.Add(1)
			w.Header().Set("Content-Length", strconv.Itoa(len(zipBytes)))
			_, _ = w.Write(zipBytes[:16])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	useServer(t, srv, "/repository2-3.xml", "/repo/")
	shrinkDownloadTimings(t, 1, 10*time.Millisecond)
	oldIdle := downloadIdleTimeout
	downloadIdleTimeout = 100 * time.Millisecond
	t.Cleanup(func() { downloadIdleTimeout = oldIdle })

	parentDir := t.TempDir()
	start := time.Now()
	_, err := Install(context.Background(), parentDir, nil)
	if err == nil {
		t.Fatal("Install succeeded on a stalled download")
	}
	if !strings.Contains(err.Error(), "idle timeout") {
		t.Fatalf("Install error = %v, want an idle timeout", err)
	}
	if got := archiveRequests.Load(); got != 2 {
		t.Fatalf("archive requests = %d, want 2 (initial + one retry)", got)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("stalled download took %v to fail, want idle timeout to keep it short", elapsed)
	}
	assertDirEmpty(t, parentDir)
}

// Transient manifest and archive failures are retried with backoff, and the
// install succeeds once the server recovers.
func TestInstallRetriesTransientErrors(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "retried-adb"))
	manifest := singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)})

	var manifestRequests, archiveRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repository2-3.xml":
			if manifestRequests.Add(1) == 1 {
				http.Error(w, "try later", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write(manifest)
		case "/repo/pt.zip":
			switch archiveRequests.Add(1) {
			case 1:
				http.Error(w, "busy", http.StatusTooManyRequests)
			case 2:
				http.Error(w, "gateway", http.StatusBadGateway)
			default:
				_, _ = w.Write(zipBytes)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv, "/repository2-3.xml", "/repo/")
	shrinkDownloadTimings(t, 3, 5*time.Millisecond)

	parentDir := t.TempDir()
	start := time.Now()
	res, err := Install(context.Background(), parentDir, nil)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if res.Size != int64(len(zipBytes)) || res.SHA256 != hexSHA256(zipBytes) {
		t.Fatalf("result = %+v", res)
	}
	if manifestRequests.Load() != 2 {
		t.Fatalf("manifest requests = %d, want 2", manifestRequests.Load())
	}
	if archiveRequests.Load() != 3 {
		t.Fatalf("archive requests = %d, want 3", archiveRequests.Load())
	}
	// Backoff: 5ms after the manifest failure, 5ms + 10ms after the two archive
	// failures.
	if elapsed := time.Since(start); elapsed < 15*time.Millisecond {
		t.Fatalf("install finished in %v, want backoff between retries", elapsed)
	}
	if got, err := os.ReadFile(filepath.Join(parentDir, "platform-tools", "adb.exe")); err != nil || string(got) != "retried-adb" {
		t.Fatalf("adb.exe = %q, %v", got, err)
	}
}

// The manifest request uses the same idle timeout and retry policy.
func TestManifestIdleTimeoutRetries(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "manifest-idle-adb"))
	manifest := singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)})
	release := make(chan struct{})
	var manifestRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repository2-3.xml":
			if manifestRequests.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte("<?xml version=\"1.0\""))
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			_, _ = w.Write(manifest)
		case "/repo/pt.zip":
			_, _ = w.Write(zipBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	useServer(t, srv, "/repository2-3.xml", "/repo/")
	shrinkDownloadTimings(t, 1, 10*time.Millisecond)
	oldIdle := downloadIdleTimeout
	downloadIdleTimeout = 100 * time.Millisecond
	t.Cleanup(func() { downloadIdleTimeout = oldIdle })

	parentDir := t.TempDir()
	if _, err := Install(context.Background(), parentDir, nil); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if manifestRequests.Load() != 2 {
		t.Fatalf("manifest requests = %d, want 2 (stalled + retried)", manifestRequests.Load())
	}
	if got, err := os.ReadFile(filepath.Join(parentDir, "platform-tools", "adb.exe")); err != nil || string(got) != "manifest-idle-adb" {
		t.Fatalf("adb.exe = %q, %v", got, err)
	}
}

// A non-retryable HTTP error is not retried.
func TestInstallDoesNotRetryPermanentHTTPErrors(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "adb"))
	manifest := singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)})
	var archiveRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repository2-3.xml" {
			_, _ = w.Write(manifest)
			return
		}
		archiveRequests.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv, "/repository2-3.xml", "/repo/")
	shrinkDownloadTimings(t, 3, 5*time.Millisecond)

	parentDir := t.TempDir()
	_, err := Install(context.Background(), parentDir, nil)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("Install error = %v, want HTTP 404", err)
	}
	if archiveRequests.Load() != 1 {
		t.Fatalf("archive requests = %d, want 1 (404 is not retryable)", archiveRequests.Load())
	}
	assertDirEmpty(t, parentDir)
}

// Stale .platform-tools-* leftovers from crashed installs are removed at the
// start of a new install, while fresh temp entries, unrelated files and the
// installed tree are preserved.
func TestInstallCleansStaleTempEntries(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "clean-adb"))
	repo := newFakeRepo(t)
	repo.setFile("/repo/pt.zip", zipBytes)
	repo.setManifest(singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)}))

	parentDir := t.TempDir()
	writeFile := func(rel, body string, age time.Duration) string {
		p := filepath.Join(parentDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if age > 0 {
			old := time.Now().Add(-age)
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatalf("chtimes %s: %v", p, err)
			}
		}
		return p
	}
	oldTime := time.Now().Add(-2 * staleTempAge)
	oldZip := writeFile(".platform-tools-stale123.zip", "old zip", 2*staleTempAge)
	oldStage := filepath.Join(parentDir, ".platform-tools-new-stale")
	if err := os.MkdirAll(oldStage, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(".platform-tools-new-stale/adb.exe", "staged", 2*staleTempAge)
	if err := os.Chtimes(oldStage, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes staging dir: %v", err)
	}
	oldBackup := filepath.Join(parentDir, ".platform-tools-old-stale")
	if err := os.MkdirAll(filepath.Join(oldBackup, "platform-tools"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(".platform-tools-old-stale/platform-tools/adb.exe", "backup", 2*staleTempAge)
	if err := os.Chtimes(oldBackup, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes backup dir: %v", err)
	}
	fresh := writeFile(".platform-tools-fresh.zip", "fresh", 0)
	keep := writeFile("notes.txt", "keep", 2*staleTempAge)

	res, err := Install(context.Background(), parentDir, nil)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if res.Version != "37.0.3" {
		t.Fatalf("Version = %q", res.Version)
	}
	if _, err := os.Stat(oldZip); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale temp zip still exists: %v", err)
	}
	if _, err := os.Stat(oldStage); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale staging dir still exists: %v", err)
	}
	if _, err := os.Stat(oldBackup); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale backup dir still exists: %v", err)
	}
	for _, p := range []string{fresh, keep, filepath.Join(parentDir, "platform-tools", "adb.exe")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("expected %s to survive: %v", p, err)
		}
	}
}

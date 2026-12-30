package platformtools

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// --- manifest fixture -------------------------------------------------------

type manifestChecksum struct {
	Type  string // omitted from the XML when empty
	Value string
}

type manifestArchive struct {
	HostOS    string // defaults to "windows" when empty
	URL       string
	Size      int64
	Checksums []manifestChecksum
}

type manifestPackage struct {
	Path     string // defaults to "platform-tools" when empty
	Major    int
	Minor    int
	Micro    int
	Channel  string // channelRef ref; omitted from the XML when empty
	Archives []manifestArchive
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// buildManifest renders an SDK repository manifest shaped like Google's
// repository2-3.xml (including its default namespace).
func buildManifest(pkgs ...manifestPackage) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<sdk-repository xmlns="http://schemas.android.com/sdk/android/repo/repository2/03">` + "\n")
	b.WriteString("  <channel id=\"channel-0\">Stable</channel>\n")
	b.WriteString("  <channel id=\"channel-2\">Preview</channel>\n")
	for _, p := range pkgs {
		path := p.Path
		if path == "" {
			path = "platform-tools"
		}
		fmt.Fprintf(&b, "  <remotePackage path=\"%s\">\n", xmlEscape(path))
		b.WriteString("    <revision>\n")
		fmt.Fprintf(&b, "      <major>%d</major><minor>%d</minor><micro>%d</micro>\n", p.Major, p.Minor, p.Micro)
		b.WriteString("    </revision>\n")
		if p.Channel != "" {
			fmt.Fprintf(&b, "    <channelRef ref=\"%s\"/>\n", xmlEscape(p.Channel))
		}
		b.WriteString("    <archives>\n")
		for _, a := range p.Archives {
			host := a.HostOS
			if host == "" {
				host = "windows"
			}
			b.WriteString("      <archive>\n")
			b.WriteString("        <complete>\n")
			fmt.Fprintf(&b, "          <size>%d</size>\n", a.Size)
			for _, c := range a.Checksums {
				if c.Type == "" {
					fmt.Fprintf(&b, "          <checksum>%s</checksum>\n", xmlEscape(c.Value))
				} else {
					fmt.Fprintf(&b, "          <checksum type=\"%s\">%s</checksum>\n", xmlEscape(c.Type), xmlEscape(c.Value))
				}
			}
			fmt.Fprintf(&b, "          <url>%s</url>\n", xmlEscape(a.URL))
			b.WriteString("        </complete>\n")
			fmt.Fprintf(&b, "        <host-os>%s</host-os>\n", xmlEscape(host))
			b.WriteString("      </archive>\n")
		}
		b.WriteString("    </archives>\n")
		b.WriteString("  </remotePackage>\n")
	}
	b.WriteString("</sdk-repository>\n")
	return []byte(b.String())
}

// singleStableManifest builds a manifest with one channel-0 platform-tools
// package for the given Windows archive.
func singleStableManifest(zipName string, zipBytes []byte, checksums ...manifestChecksum) []byte {
	return buildManifest(manifestPackage{
		Major: 37, Minor: 0, Micro: 3, Channel: "channel-0",
		Archives: []manifestArchive{{
			HostOS:    "windows",
			URL:       zipName,
			Size:      int64(len(zipBytes)),
			Checksums: checksums,
		}},
	})
}

func windowsArchiveFor(zipName string, zipBytes []byte) manifestArchive {
	return manifestArchive{
		HostOS:    "windows",
		URL:       zipName,
		Size:      int64(len(zipBytes)),
		Checksums: []manifestChecksum{{Type: "sha1", Value: hexSHA1(zipBytes)}},
	}
}

// --- zip fixture ------------------------------------------------------------

type zipEntry struct {
	name string
	body []byte
	mode fs.FileMode // zero means a plain regular file
}

func dirEntry(name string) zipEntry {
	return zipEntry{name: name, mode: fs.ModeDir | 0o755}
}

func fileEntry(name, body string) zipEntry {
	return zipEntry{name: name, body: []byte(body)}
}

func buildZip(t *testing.T, entries ...zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip create %q: %v", e.name, err)
		}
		if _, err := w.Write(e.body); err != nil {
			t.Fatalf("zip write %q: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

// --- fake repository server -------------------------------------------------

type fakeRepo struct {
	server *httptest.Server

	mu       sync.Mutex
	manifest []byte
	files    map[string][]byte
	requests []string
}

func newFakeRepo(t *testing.T) *fakeRepo {
	t.Helper()
	r := &fakeRepo{files: map[string][]byte{}}
	r.server = httptest.NewServer(http.HandlerFunc(r.handle))
	t.Cleanup(r.server.Close)
	useServer(t, r.server, "/repository2-3.xml", "/repo/")
	return r
}

func (r *fakeRepo) handle(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requests = append(r.requests, req.URL.Path)
	manifest := r.manifest
	body, ok := r.files[req.URL.Path]
	r.mu.Unlock()
	switch {
	case req.URL.Path == "/repository2-3.xml":
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write(manifest)
	case ok:
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(body)
	default:
		http.NotFound(w, req)
	}
}

func (r *fakeRepo) setManifest(manifest []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.manifest = manifest
}

func (r *fakeRepo) setFile(path string, data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files[path] = data
}

func (r *fakeRepo) requestPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.requests...)
}

// useServer points the package-level endpoints at srv and restores the
// previous values when the test ends.
func useServer(t *testing.T, srv *httptest.Server, manifestPath, basePath string) {
	t.Helper()
	oldManifestURL, oldBaseURL, oldClient := manifestURL, downloadBaseURL, httpClient
	manifestURL = srv.URL + manifestPath
	downloadBaseURL = srv.URL + basePath
	httpClient = srv.Client()
	t.Cleanup(func() {
		manifestURL, downloadBaseURL, httpClient = oldManifestURL, oldBaseURL, oldClient
	})
}

// --- small helpers ----------------------------------------------------------

func hexSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hexSHA1(b []byte) string {
	sum := sha1.Sum(b)
	return hex.EncodeToString(sum[:])
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		t.Fatalf("read dir %s: %v", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("expected %s to be empty, found %v", dir, names)
	}
}

func assertNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected %s not to exist (stat err: %v)", path, err)
	}
}

// --- tests ------------------------------------------------------------------

func TestInstallSuccess(t *testing.T) {
	zipBytes := buildZip(t,
		dirEntry("platform-tools/"),
		fileEntry("platform-tools/adb.exe", "new-adb"),
		fileEntry("platform-tools/AdbWinApi.dll", "new-winapi"),
		fileEntry("platform-tools/AdbWinUsbApi.dll", "new-winusb"),
		fileEntry("platform-tools/fastboot.exe", "new-fastboot"),
		fileEntry("platform-tools/source.properties", "Pkg.Revision=37.0.3"),
		fileEntry("platform-tools/empty.txt", ""),
		dirEntry("platform-tools/etc/"),
		fileEntry("platform-tools/etc/nested/data.txt", "nested-data"),
	)

	repo := newFakeRepo(t)
	repo.setFile("/repo/platform-tools_r37.0.3-win.zip", zipBytes)
	repo.setManifest(buildManifest(
		manifestPackage{
			Path:  "platforms;android-35",
			Major: 35, Channel: "channel-0",
			Archives: []manifestArchive{{HostOS: "windows", URL: "platforms.zip", Size: 1, Checksums: []manifestChecksum{{Type: "sha1", Value: strings.Repeat("0", 40)}}}},
		},
		manifestPackage{
			Major: 36, Minor: 0, Micro: 2, Channel: "channel-0",
			Archives: []manifestArchive{{HostOS: "windows", URL: "platform-tools_r36.0.2-win.zip", Size: 1, Checksums: []manifestChecksum{{Type: "sha1", Value: strings.Repeat("0", 40)}}}},
		},
		manifestPackage{
			Major: 37, Minor: 0, Micro: 3, Channel: "channel-0",
			Archives: []manifestArchive{
				{HostOS: "linux", URL: "platform-tools_r37.0.3-linux.zip", Size: 1, Checksums: []manifestChecksum{{Type: "sha1", Value: strings.Repeat("0", 40)}}},
				{HostOS: "macosx", URL: "platform-tools_r37.0.3-darwin.zip", Size: 1, Checksums: []manifestChecksum{{Type: "sha1", Value: strings.Repeat("0", 40)}}},
				{HostOS: "windows", URL: "platform-tools_r37.0.3-win.zip", Size: int64(len(zipBytes)), Checksums: []manifestChecksum{{Type: "sha1", Value: hexSHA1(zipBytes)}}},
			},
		},
		manifestPackage{
			Major: 38, Minor: 0, Micro: 0, Channel: "channel-2",
			Archives: []manifestArchive{{HostOS: "windows", URL: "platform-tools_r38.0.0-preview-win.zip", Size: int64(len(zipBytes)), Checksums: []manifestChecksum{{Type: "sha1", Value: hexSHA1(zipBytes)}}}},
		},
	))

	root := t.TempDir()
	parentDir := filepath.Join(root, "app")
	oldDir := filepath.Join(parentDir, "platform-tools")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "adb.exe"), []byte("old-adb"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "old-only.txt"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	type progressCall struct{ downloaded, total int64 }
	var calls []progressCall
	res, err := Install(context.Background(), parentDir, func(downloaded, total int64) {
		calls = append(calls, progressCall{downloaded, total})
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}

	wantADB := filepath.Join(parentDir, "platform-tools", "adb.exe")
	if res.ADBPath != wantADB {
		t.Errorf("ADBPath = %q, want %q", res.ADBPath, wantADB)
	}
	if res.Version != "37.0.3" {
		t.Errorf("Version = %q, want %q", res.Version, "37.0.3")
	}
	if res.SHA256 != hexSHA256(zipBytes) {
		t.Errorf("SHA256 = %q, want %q", res.SHA256, hexSHA256(zipBytes))
	}
	if res.Size != int64(len(zipBytes)) {
		t.Errorf("Size = %d, want %d", res.Size, len(zipBytes))
	}

	wantFiles := map[string]string{
		"adb.exe":             "new-adb",
		"AdbWinApi.dll":       "new-winapi",
		"AdbWinUsbApi.dll":    "new-winusb",
		"fastboot.exe":        "new-fastboot",
		"source.properties":   "Pkg.Revision=37.0.3",
		"empty.txt":           "",
		"etc/nested/data.txt": "nested-data",
	}
	for rel, want := range wantFiles {
		got, err := os.ReadFile(filepath.Join(parentDir, "platform-tools", filepath.FromSlash(rel)))
		if err != nil {
			t.Errorf("read extracted %s: %v", rel, err)
			continue
		}
		if string(got) != want {
			t.Errorf("extracted %s = %q, want %q", rel, got, want)
		}
	}
	assertNotExist(t, filepath.Join(parentDir, "platform-tools", "old-only.txt"))

	adbPath, ok := Installed(parentDir)
	if !ok || adbPath != wantADB {
		t.Errorf("Installed = %q, %v; want %q, true", adbPath, ok, wantADB)
	}

	if len(calls) < 2 {
		t.Fatalf("progress called %d times, want at least 2: %v", len(calls), calls)
	}
	wantTotal := int64(len(zipBytes))
	if calls[0] != (progressCall{0, wantTotal}) {
		t.Errorf("first progress call = %+v, want {0 %d}", calls[0], wantTotal)
	}
	if last := calls[len(calls)-1]; last != (progressCall{wantTotal, wantTotal}) {
		t.Errorf("last progress call = %+v, want {%d %d}", last, wantTotal, wantTotal)
	}
	for i, c := range calls {
		if c.total != wantTotal {
			t.Errorf("progress call %d total = %d, want %d", i, c.total, wantTotal)
		}
		if i > 0 && c.downloaded < calls[i-1].downloaded {
			t.Errorf("progress went backwards at call %d: %v", i, calls)
		}
	}

	// Only the installed tree remains: temp archive and staging dir are gone.
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "platform-tools" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("parentDir entries = %v, want [platform-tools]", names)
	}

	paths := repo.requestPaths()
	if len(paths) != 2 || paths[0] != "/repository2-3.xml" || paths[1] != "/repo/platform-tools_r37.0.3-win.zip" {
		t.Errorf("requests = %v, want manifest then stable windows zip", paths)
	}
}

func TestInstallSelectsStableOverPreview(t *testing.T) {
	stableZip := buildZip(t,
		fileEntry("platform-tools/adb.exe", "stable-adb"),
		fileEntry("platform-tools/version.txt", "37.0.3"),
	)
	previewZip := buildZip(t,
		fileEntry("platform-tools/adb.exe", "preview-adb"),
		fileEntry("platform-tools/version.txt", "38.0.0"),
	)

	repo := newFakeRepo(t)
	repo.setFile("/repo/platform-tools_r37.0.3-win.zip", stableZip)
	repo.setFile("/repo/platform-tools_r38.0.0-win.zip", previewZip)
	repo.setManifest(buildManifest(
		manifestPackage{
			Major: 38, Minor: 0, Micro: 0, Channel: "channel-2",
			Archives: []manifestArchive{windowsArchiveFor("platform-tools_r38.0.0-win.zip", previewZip)},
		},
		manifestPackage{
			Major: 37, Minor: 0, Micro: 3, Channel: "channel-0",
			Archives: []manifestArchive{windowsArchiveFor("platform-tools_r37.0.3-win.zip", stableZip)},
		},
	))

	parentDir := t.TempDir()
	res, err := Install(context.Background(), parentDir, nil)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if res.Version != "37.0.3" {
		t.Errorf("Version = %q, want stable 37.0.3", res.Version)
	}
	got, err := os.ReadFile(filepath.Join(parentDir, "platform-tools", "adb.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "stable-adb" {
		t.Errorf("adb.exe = %q, want stable-adb", got)
	}
	for _, p := range repo.requestPaths() {
		if strings.Contains(p, "r38") {
			t.Errorf("preview archive was requested: %v", repo.requestPaths())
		}
	}
}

func TestSelectPlatformTools(t *testing.T) {
	win := func(url string) manifestArchive {
		return manifestArchive{
			HostOS:    "windows",
			URL:       url,
			Size:      10,
			Checksums: []manifestChecksum{{Type: "sha1", Value: strings.Repeat("a", 40)}},
		}
	}
	linux := manifestArchive{
		HostOS:    "linux",
		URL:       "linux.zip",
		Size:      10,
		Checksums: []manifestChecksum{{Type: "sha1", Value: strings.Repeat("a", 40)}},
	}

	tests := []struct {
		name        string
		pkgs        []manifestPackage
		wantVersion string
		wantURL     string
		wantErr     bool
	}{
		{
			name: "higher preview loses to stable",
			pkgs: []manifestPackage{
				{Major: 38, Minor: 0, Micro: 1, Channel: "channel-2", Archives: []manifestArchive{win("preview.zip")}},
				{Major: 37, Minor: 0, Micro: 3, Channel: "channel-0", Archives: []manifestArchive{win("stable.zip")}},
			},
			wantVersion: "37.0.3",
			wantURL:     "stable.zip",
		},
		{
			name: "highest stable revision wins numerically",
			pkgs: []manifestPackage{
				{Major: 37, Minor: 0, Micro: 3, Channel: "channel-0", Archives: []manifestArchive{win("v37.0.3.zip")}},
				{Major: 37, Minor: 0, Micro: 10, Channel: "channel-0", Archives: []manifestArchive{win("v37.0.10.zip")}},
				{Major: 36, Minor: 9, Micro: 9, Channel: "channel-0", Archives: []manifestArchive{win("v36.9.9.zip")}},
			},
			wantVersion: "37.0.10",
			wantURL:     "v37.0.10.zip",
		},
		{
			name: "falls back to preview when no stable entry exists",
			pkgs: []manifestPackage{
				{Major: 38, Minor: 0, Micro: 0, Channel: "channel-2", Archives: []manifestArchive{win("p38.0.0.zip")}},
				{Major: 38, Minor: 0, Micro: 1, Channel: "channel-2", Archives: []manifestArchive{win("p38.0.1.zip")}},
			},
			wantVersion: "38.0.1",
			wantURL:     "p38.0.1.zip",
		},
		{
			name: "missing channelRef counts as stable",
			pkgs: []manifestPackage{
				{Major: 39, Minor: 0, Micro: 0, Channel: "channel-2", Archives: []manifestArchive{win("preview.zip")}},
				{Major: 37, Minor: 0, Micro: 4, Archives: []manifestArchive{win("nochannel.zip")}},
			},
			wantVersion: "37.0.4",
			wantURL:     "nochannel.zip",
		},
		{
			name: "ignores higher revisions without a windows archive",
			pkgs: []manifestPackage{
				{Major: 39, Minor: 0, Micro: 0, Channel: "channel-0", Archives: []manifestArchive{linux}},
				{Major: 37, Minor: 0, Micro: 3, Channel: "channel-0", Archives: []manifestArchive{win("stable.zip")}},
			},
			wantVersion: "37.0.3",
			wantURL:     "stable.zip",
		},
		{
			name: "ignores other packages",
			pkgs: []manifestPackage{
				{Path: "build-tools;37.0.0", Major: 99, Channel: "channel-0", Archives: []manifestArchive{win("build-tools.zip")}},
				{Path: "platforms;android-36", Major: 98, Channel: "channel-0", Archives: []manifestArchive{win("platform.zip")}},
				{Major: 37, Minor: 0, Micro: 3, Channel: "channel-0", Archives: []manifestArchive{win("stable.zip")}},
			},
			wantVersion: "37.0.3",
			wantURL:     "stable.zip",
		},
		{
			name: "no windows archive",
			pkgs: []manifestPackage{
				{Major: 37, Channel: "channel-0", Archives: []manifestArchive{linux}},
			},
			wantErr: true,
		},
		{
			name:    "empty repository",
			pkgs:    nil,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := selectFromManifest(buildManifest(tc.pkgs...))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("selectFromManifest: %v", err)
			}
			if got.version != tc.wantVersion {
				t.Errorf("version = %q, want %q", got.version, tc.wantVersion)
			}
			if got.archive.Complete.URL != tc.wantURL {
				t.Errorf("url = %q, want %q", got.archive.Complete.URL, tc.wantURL)
			}
		})
	}
}

func TestInstallChecksumMismatch(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "adb-binary"))

	t.Run("no platform-tools left behind", func(t *testing.T) {
		repo := newFakeRepo(t)
		repo.setFile("/repo/pt.zip", zipBytes)
		repo.setManifest(singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha1", Value: strings.Repeat("ab", 20)}))
		parentDir := t.TempDir()
		_, err := Install(context.Background(), parentDir, nil)
		if err == nil {
			t.Fatal("expected checksum mismatch error")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "checksum") {
			t.Fatalf("error = %v, want it to mention checksum", err)
		}
		assertDirEmpty(t, parentDir)
	})

	t.Run("sha256 mismatch", func(t *testing.T) {
		repo := newFakeRepo(t)
		repo.setFile("/repo/pt.zip", zipBytes)
		repo.setManifest(singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: strings.Repeat("cd", 32)}))
		parentDir := t.TempDir()
		_, err := Install(context.Background(), parentDir, nil)
		if err == nil {
			t.Fatal("expected checksum mismatch error")
		}
		assertDirEmpty(t, parentDir)
	})

	t.Run("existing install preserved on mismatch", func(t *testing.T) {
		repo := newFakeRepo(t)
		repo.setFile("/repo/pt.zip", zipBytes)
		repo.setManifest(singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: strings.Repeat("cd", 32)}))
		parentDir := t.TempDir()
		oldDir := filepath.Join(parentDir, "platform-tools")
		if err := os.MkdirAll(oldDir, 0o755); err != nil {
			t.Fatal(err)
		}
		oldADB := filepath.Join(oldDir, "adb.exe")
		if err := os.WriteFile(oldADB, []byte("old-adb"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Install(context.Background(), parentDir, nil); err == nil {
			t.Fatal("expected checksum mismatch error")
		}
		got, err := os.ReadFile(oldADB)
		if err != nil || string(got) != "old-adb" {
			t.Fatalf("existing adb.exe changed: %q, %v", got, err)
		}
		entries, err := os.ReadDir(parentDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "platform-tools" {
			t.Fatalf("parentDir entries after failure = %v, want only platform-tools", entries)
		}
	})
}

func TestInstallChecksumPreference(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "adb-binary"))
	wrongSHA1 := strings.Repeat("0", 40)
	wrongSHA256 := strings.Repeat("0", 64)
	wrongMD5 := strings.Repeat("0", 32)

	tests := []struct {
		name      string
		checksums []manifestChecksum
		wantErr   bool
	}{
		{
			name: "sha256 preferred over a wrong sha1",
			checksums: []manifestChecksum{
				{Type: "sha1", Value: wrongSHA1},
				{Type: "sha256", Value: hexSHA256(zipBytes)},
			},
		},
		{
			name: "sha256 preferred regardless of order",
			checksums: []manifestChecksum{
				{Type: "sha256", Value: hexSHA256(zipBytes)},
				{Type: "sha1", Value: wrongSHA1},
				{Type: "md5", Value: wrongMD5},
			},
		},
		{
			name: "sha256 enforced even when sha1 matches",
			checksums: []manifestChecksum{
				{Type: "sha1", Value: hexSHA1(zipBytes)},
				{Type: "sha256", Value: wrongSHA256},
			},
			wantErr: true,
		},
		{
			name:      "sha1 used when sha256 absent",
			checksums: []manifestChecksum{{Type: "sha1", Value: hexSHA1(zipBytes)}},
		},
		{
			name:      "untyped checksum defaults to sha1",
			checksums: []manifestChecksum{{Value: hexSHA1(zipBytes)}},
		},
		{
			name:      "md5 rejected as unsupported even when valid",
			checksums: []manifestChecksum{{Type: "md5", Value: strings.Repeat("a", 32)}},
			wantErr:   true,
		},
		{
			name:      "sha1 mismatch rejected",
			checksums: []manifestChecksum{{Type: "sha1", Value: wrongSHA1}},
			wantErr:   true,
		},
		{
			name:      "md5 mismatch rejected",
			checksums: []manifestChecksum{{Type: "md5", Value: wrongMD5}},
			wantErr:   true,
		},
		{
			name:      "unsupported checksum type rejected",
			checksums: []manifestChecksum{{Type: "sha512", Value: strings.Repeat("0", 128)}},
			wantErr:   true,
		},
		{
			name:      "malformed checksum rejected",
			checksums: []manifestChecksum{{Type: "sha256", Value: "not-a-hex-digest"}},
			wantErr:   true,
		},
		{
			name:      "missing checksum rejected",
			checksums: nil,
			wantErr:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeRepo(t)
			repo.setFile("/repo/pt.zip", zipBytes)
			repo.setManifest(singleStableManifest("pt.zip", zipBytes, tc.checksums...))
			parentDir := t.TempDir()
			res, err := Install(context.Background(), parentDir, nil)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				assertDirEmpty(t, parentDir)
				return
			}
			if err != nil {
				t.Fatalf("Install: %v", err)
			}
			if res.SHA256 != hexSHA256(zipBytes) {
				t.Errorf("SHA256 = %q, want %q", res.SHA256, hexSHA256(zipBytes))
			}
		})
	}
}

func TestInstallRejectsUnsafeEntries(t *testing.T) {
	cases := []struct {
		name    string
		entry   zipEntry
		wantErr string
	}{
		{"parent traversal", fileEntry("platform-tools/../../evil.txt", "evil"), "unsafe path segment"},
		{"single parent traversal", fileEntry("platform-tools/../evil.txt", "evil"), "unsafe path segment"},
		{"nested parent traversal", fileEntry("platform-tools/sub/../../evil.txt", "evil"), "unsafe path segment"},
		{"dot segment", fileEntry("platform-tools/./evil.txt", "evil"), "unsafe path segment"},
		{"empty segment", fileEntry("platform-tools/a//evil.txt", "evil"), "unsafe path segment"},
		{"absolute path", fileEntry("/etc/evil.txt", "evil"), "outside the platform-tools/ directory"},
		{"absolute after prefix", fileEntry("platform-tools//etc/evil.txt", "evil"), "absolute path"},
		{"absolute platform-tools path", fileEntry("/platform-tools/adb.exe", "evil"), "outside the platform-tools/ directory"},
		{"drive letter path", fileEntry("platform-tools/C:/evil.txt", "evil"), "drive letter or colon"},
		{"drive letter prefix", fileEntry("C:/evil.txt", "evil"), "outside the platform-tools/ directory"},
		{"drive relative path", fileEntry("platform-tools/C:evil.txt", "evil"), "drive letter or colon"},
		{"alternate data stream", fileEntry("platform-tools/evil.txt:stream", "evil"), "drive letter or colon"},
		{"backslash traversal", fileEntry(`platform-tools/..\evil.txt`, "evil"), "backslash or NUL"},
		{"backslash separators", fileEntry(`platform-tools\..\..\evil.txt`, "evil"), "backslash or NUL"},
		{"trailing space segment", fileEntry("platform-tools/.. /evil.txt", "evil"), "ending in a dot or space"},
		{"trailing dot segment", fileEntry("platform-tools/.. ./evil.txt", "evil"), "ending in a dot or space"},
		{"outside platform-tools", fileEntry("other/evil.txt", "evil"), "outside the platform-tools/ directory"},
		{"bare platform-tools file", fileEntry("platform-tools", "evil"), "outside the platform-tools/ directory"},
		{"symlink", zipEntry{name: "platform-tools/link", body: []byte("C:/Windows/System32"), mode: os.ModeSymlink | 0o777}, "symlink"},
		{"symlink directory", zipEntry{name: "platform-tools/link", body: []byte("../../"), mode: os.ModeSymlink | 0o777}, "symlink"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			zipBytes := buildZip(t,
				fileEntry("platform-tools/adb.exe", "adb"),
				tc.entry,
			)
			repo := newFakeRepo(t)
			repo.setFile("/repo/pt.zip", zipBytes)
			repo.setManifest(singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)}))

			root := t.TempDir()
			parentDir := filepath.Join(root, "install")
			_, err := Install(context.Background(), parentDir, nil)
			if err == nil {
				t.Fatalf("Install accepted unsafe entry %q", tc.entry.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %v, want it to mention %q", err, tc.wantErr)
			}

			for _, escaped := range []string{
				filepath.Join(root, "evil.txt"),
				filepath.Join(parentDir, "evil.txt"),
				filepath.Join(parentDir, "etc", "evil.txt"),
				filepath.Join(parentDir, "platform-tools"),
				filepath.Join(parentDir, "platform-tools", "link"),
			} {
				assertNotExist(t, escaped)
			}
			assertDirEmpty(t, parentDir)
		})
	}
}

func TestCleanEntryName(t *testing.T) {
	valid := []struct {
		name  string
		want  string
		isDir bool
	}{
		{"platform-tools/adb.exe", "adb.exe", false},
		{"platform-tools/etc/nested/data.txt", "etc/nested/data.txt", false},
		{"platform-tools/", "", true},
		{"platform-tools/etc/", "etc", true},
	}
	for _, tc := range valid {
		rel, isDir, err := cleanEntryName(tc.name)
		if err != nil {
			t.Errorf("cleanEntryName(%q) error: %v", tc.name, err)
			continue
		}
		if rel != tc.want || isDir != tc.isDir {
			t.Errorf("cleanEntryName(%q) = %q, %v; want %q, %v", tc.name, rel, isDir, tc.want, tc.isDir)
		}
	}

	invalid := []string{
		"",
		"platform-tools/..",
		"platform-tools/a/../../b",
		"platform-tools/a\\b",
		"platform-tools/a\x00b",
		"/platform-tools/adb.exe",
		"platform-tools//adb.exe",
		"platform-tools/D:/adb.exe",
		"platform-tools/adb.exe:zone",
		"platform-tools/.. /adb.exe",
		"platform-tools/name./adb.exe",
		"adb.exe",
		"other/adb.exe",
	}
	for _, name := range invalid {
		if rel, isDir, err := cleanEntryName(name); err == nil {
			t.Errorf("cleanEntryName(%q) = %q, %v; want error", name, rel, isDir)
		}
	}
}

func TestInstallRejectsOversizedArchive(t *testing.T) {
	oldLimit := maxUncompressedSize
	t.Cleanup(func() { maxUncompressedSize = oldLimit })
	maxUncompressedSize = 1024

	t.Run("single entry larger than cap", func(t *testing.T) {
		zipBytes := buildZip(t,
			fileEntry("platform-tools/adb.exe", "adb"),
			zipEntry{name: "platform-tools/big.bin", body: bytes.Repeat([]byte("A"), 4096)},
		)
		repo := newFakeRepo(t)
		repo.setFile("/repo/pt.zip", zipBytes)
		repo.setManifest(singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)}))
		parentDir := t.TempDir()
		_, err := Install(context.Background(), parentDir, nil)
		if err == nil {
			t.Fatal("expected oversized archive error")
		}
		assertNotExist(t, filepath.Join(parentDir, "platform-tools"))
		assertDirEmpty(t, parentDir)
	})

	t.Run("entries cumulatively larger than cap", func(t *testing.T) {
		zipBytes := buildZip(t,
			fileEntry("platform-tools/adb.exe", "adb"),
			zipEntry{name: "platform-tools/a.bin", body: bytes.Repeat([]byte("B"), 600)},
			zipEntry{name: "platform-tools/b.bin", body: bytes.Repeat([]byte("C"), 600)},
		)
		repo := newFakeRepo(t)
		repo.setFile("/repo/pt.zip", zipBytes)
		repo.setManifest(singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)}))
		parentDir := t.TempDir()
		_, err := Install(context.Background(), parentDir, nil)
		if err == nil {
			t.Fatal("expected cumulative size error")
		}
		assertDirEmpty(t, parentDir)
	})

	t.Run("within cap succeeds", func(t *testing.T) {
		zipBytes := buildZip(t,
			fileEntry("platform-tools/adb.exe", "adb"),
			zipEntry{name: "platform-tools/a.bin", body: bytes.Repeat([]byte("B"), 500)},
		)
		repo := newFakeRepo(t)
		repo.setFile("/repo/pt.zip", zipBytes)
		repo.setManifest(singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)}))
		parentDir := t.TempDir()
		if _, err := Install(context.Background(), parentDir, nil); err != nil {
			t.Fatalf("Install: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(parentDir, "platform-tools", "a.bin"))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 500 {
			t.Fatalf("extracted a.bin has %d bytes, want 500", len(got))
		}
	})
}

func TestInstallRejectsTooManyEntries(t *testing.T) {
	entries := make([]zipEntry, 0, maxEntries+1)
	entries = append(entries, fileEntry("platform-tools/adb.exe", "adb"))
	for i := 0; i < maxEntries; i++ {
		entries = append(entries, fileEntry(fmt.Sprintf("platform-tools/f%04d.txt", i), "x"))
	}
	zipBytes := buildZip(t, entries...)

	repo := newFakeRepo(t)
	repo.setFile("/repo/pt.zip", zipBytes)
	repo.setManifest(singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)}))
	parentDir := t.TempDir()
	_, err := Install(context.Background(), parentDir, nil)
	if err == nil {
		t.Fatal("expected too-many-entries error")
	}
	if !strings.Contains(err.Error(), "entries") {
		t.Fatalf("error = %v, want it to mention entries", err)
	}
	assertDirEmpty(t, parentDir)
}

func TestInstallCanceledDuringDownload(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", strings.Repeat("adb", 1000)))
	manifest := singleStableManifest("slow.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repository2-3.xml":
			_, _ = w.Write(manifest)
		case "/repo/slow.zip":
			w.Header().Set("Content-Length", strconv.Itoa(len(zipBytes)))
			_, _ = w.Write(zipBytes[:len(zipBytes)/2])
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	progressCalls := 0
	parentDir := t.TempDir()
	_, err := Install(ctx, parentDir, func(downloaded, total int64) {
		progressCalls++
		if downloaded > 0 {
			once.Do(cancel)
		}
	})
	if err == nil {
		t.Fatal("expected context cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if progressCalls == 0 {
		t.Fatal("progress was never called before cancellation")
	}
	assertDirEmpty(t, parentDir)
}

func TestInstallCanceledDuringManifest(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedOnce.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	useServer(t, srv, "/repository2-3.xml", "/repo/")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-started
		cancel()
	}()

	parentDir := t.TempDir()
	_, err := Install(ctx, parentDir, nil)
	if err == nil {
		t.Fatal("expected context cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	assertDirEmpty(t, parentDir)
}

func TestInstallCanceledBeforeStart(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "adb"))
	repo := newFakeRepo(t)
	repo.setFile("/repo/pt.zip", zipBytes)
	repo.setManifest(singleStableManifest("pt.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	parentDir := t.TempDir()
	_, err := Install(ctx, parentDir, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if paths := repo.requestPaths(); len(paths) != 0 {
		t.Fatalf("requests = %v, want none for an already canceled context", paths)
	}
	assertDirEmpty(t, parentDir)
}

func TestInstallSizeHandling(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "adb"))

	t.Run("manifest size mismatch rejected", func(t *testing.T) {
		repo := newFakeRepo(t)
		repo.setFile("/repo/pt.zip", zipBytes)
		repo.setManifest(buildManifest(manifestPackage{
			Major: 37, Minor: 0, Micro: 3, Channel: "channel-0",
			Archives: []manifestArchive{{
				HostOS:    "windows",
				URL:       "pt.zip",
				Size:      int64(len(zipBytes)) + 1,
				Checksums: []manifestChecksum{{Type: "sha256", Value: hexSHA256(zipBytes)}},
			}},
		}))
		parentDir := t.TempDir()
		_, err := Install(context.Background(), parentDir, nil)
		if err == nil || !strings.Contains(err.Error(), "size mismatch") {
			t.Fatalf("error = %v, want size mismatch", err)
		}
		assertDirEmpty(t, parentDir)
	})

	t.Run("unknown manifest size uses content length", func(t *testing.T) {
		repo := newFakeRepo(t)
		repo.setFile("/repo/pt.zip", zipBytes)
		repo.setManifest(buildManifest(manifestPackage{
			Major: 37, Minor: 0, Micro: 3, Channel: "channel-0",
			Archives: []manifestArchive{{
				HostOS:    "windows",
				URL:       "pt.zip",
				Size:      0,
				Checksums: []manifestChecksum{{Type: "sha256", Value: hexSHA256(zipBytes)}},
			}},
		}))
		parentDir := t.TempDir()
		var totals []int64
		res, err := Install(context.Background(), parentDir, func(downloaded, total int64) {
			totals = append(totals, total)
		})
		if err != nil {
			t.Fatalf("Install: %v", err)
		}
		if res.Size != int64(len(zipBytes)) {
			t.Errorf("Size = %d, want %d", res.Size, len(zipBytes))
		}
		if len(totals) == 0 {
			t.Fatal("progress was never called")
		}
		for _, total := range totals {
			if total != int64(len(zipBytes)) {
				t.Errorf("progress total = %d, want %d", total, len(zipBytes))
			}
		}
	})

	t.Run("declared size beyond cap rejected before download", func(t *testing.T) {
		repo := newFakeRepo(t)
		repo.setManifest(buildManifest(manifestPackage{
			Major: 37, Minor: 0, Micro: 3, Channel: "channel-0",
			Archives: []manifestArchive{{
				HostOS:    "windows",
				URL:       "huge.zip",
				Size:      maxArchiveBytes + 1,
				Checksums: []manifestChecksum{{Type: "sha1", Value: strings.Repeat("0", 40)}},
			}},
		}))
		parentDir := t.TempDir()
		if _, err := Install(context.Background(), parentDir, nil); err == nil {
			t.Fatal("expected error for oversized declared archive")
		}
		if paths := repo.requestPaths(); len(paths) != 1 {
			t.Fatalf("requests = %v, want only the manifest request", paths)
		}
		assertDirEmpty(t, parentDir)
	})
}

func TestInstallHTTPErrors(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "adb"))

	t.Run("manifest HTTP error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)
		useServer(t, srv, "/repository2-3.xml", "/repo/")
		parentDir := t.TempDir()
		_, err := Install(context.Background(), parentDir, nil)
		if err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("error = %v, want HTTP 500", err)
		}
		assertDirEmpty(t, parentDir)
	})

	t.Run("archive HTTP error", func(t *testing.T) {
		repo := newFakeRepo(t)
		repo.setManifest(singleStableManifest("missing.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)}))
		parentDir := t.TempDir()
		_, err := Install(context.Background(), parentDir, nil)
		if err == nil || !strings.Contains(err.Error(), "404") {
			t.Fatalf("error = %v, want HTTP 404", err)
		}
		assertDirEmpty(t, parentDir)
	})

	t.Run("malformed manifest", func(t *testing.T) {
		repo := newFakeRepo(t)
		repo.setManifest([]byte("<sdk-repository><remotePackage"))
		parentDir := t.TempDir()
		if _, err := Install(context.Background(), parentDir, nil); err == nil {
			t.Fatal("expected manifest parse error")
		}
		assertDirEmpty(t, parentDir)
	})

	t.Run("non repository document", func(t *testing.T) {
		repo := newFakeRepo(t)
		repo.setManifest([]byte(`<html><body>not the manifest</body></html>`))
		parentDir := t.TempDir()
		if _, err := Install(context.Background(), parentDir, nil); err == nil {
			t.Fatal("expected error for non-manifest document")
		}
		assertDirEmpty(t, parentDir)
	})
}

func TestInstallAbsoluteArchiveURL(t *testing.T) {
	zipBytes := buildZip(t, fileEntry("platform-tools/adb.exe", "absolute-adb"))
	repo := newFakeRepo(t)
	repo.setFile("/elsewhere/abs.zip", zipBytes)
	repo.setManifest(singleStableManifest(repo.server.URL+"/elsewhere/abs.zip", zipBytes, manifestChecksum{Type: "sha256", Value: hexSHA256(zipBytes)}))

	parentDir := t.TempDir()
	res, err := Install(context.Background(), parentDir, nil)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if res.Version != "37.0.3" {
		t.Errorf("Version = %q, want 37.0.3", res.Version)
	}
	got, err := os.ReadFile(filepath.Join(parentDir, "platform-tools", "adb.exe"))
	if err != nil || string(got) != "absolute-adb" {
		t.Fatalf("adb.exe = %q, %v; want absolute-adb", got, err)
	}
}

func TestResolveArchiveURLRejectsDowngradeOrForeignHost(t *testing.T) {
	oldBase := downloadBaseURL
	downloadBaseURL = "https://dl.google.com/android/repository/"
	t.Cleanup(func() { downloadBaseURL = oldBase })

	if _, err := resolveArchiveURL("platform-tools_r37-windows.zip"); err != nil {
		t.Fatalf("valid relative archive URL rejected: %v", err)
	}
	for _, bad := range []string{
		"http://dl.google.com/android/repository/platform-tools.zip",
		"https://evil.example/platform-tools.zip",
	} {
		if _, err := resolveArchiveURL(bad); err == nil {
			t.Errorf("resolveArchiveURL(%q) succeeded, want error", bad)
		}
	}
}

func TestInstalled(t *testing.T) {
	root := t.TempDir()

	if p, ok := Installed(root); ok || p != "" {
		t.Fatalf("Installed(empty dir) = %q, %v; want \"\", false", p, ok)
	}
	if p, ok := Installed(""); ok || p != "" {
		t.Fatalf("Installed(\"\") = %q, %v; want \"\", false", p, ok)
	}

	adbDir := filepath.Join(root, "platform-tools")
	if err := os.MkdirAll(adbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if p, ok := Installed(root); ok || p != "" {
		t.Fatalf("Installed(dir without adb) = %q, %v; want \"\", false", p, ok)
	}

	adbPath := filepath.Join(adbDir, "adb.exe")
	if err := os.WriteFile(adbPath, []byte("adb"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, ok := Installed(root)
	if !ok || got != adbPath {
		t.Fatalf("Installed = %q, %v; want %q, true", got, ok, adbPath)
	}
}

func TestInstalledRejectsDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "platform-tools", "adb.exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if p, ok := Installed(root); ok || p != "" {
		t.Fatalf("Installed = %q, %v; want \"\", false for a directory named adb.exe", p, ok)
	}
}

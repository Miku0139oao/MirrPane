// Package platformtools downloads and installs Android SDK platform-tools
// (adb) on demand from Google's SDK repository.
//
// Install fetches the SDK repository manifest, selects the newest stable
// platform-tools package with a Windows archive, streams the versioned zip to
// a temp file while hashing it, verifies the manifest checksum, extracts the
// archive safely, and replaces parentDir/platform-tools atomically. The
// resulting layout (platform-tools/adb.exe beside the executable) is the one
// adb.Find looks for.
package platformtools

import (
	"archive/zip"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// adbName is the executable name inside platform-tools on Windows.
	adbName = "adb.exe"
	// targetHostOS is the SDK repository host-os value of the archive installed.
	targetHostOS = "windows"
	// userAgent identifies the app to dl.google.com.
	userAgent = "MirrPane"
	// manifestMaxBytes caps the repository manifest read into memory. The real
	// manifest is about 450 KB.
	manifestMaxBytes = 8 << 20
	// maxArchiveBytes caps the platform-tools archive download size. The real
	// archive is around 15 MB.
	maxArchiveBytes = int64(512 << 20)
	// downloadBufferSize is the chunk size used for streaming downloads.
	downloadBufferSize = 32 << 10
)

// Endpoints and limits used by Install. Tests replace them to point at an
// httptest server and to shrink the extraction caps.
var (
	// manifestURL is Google's SDK repository manifest (repository schema v3).
	manifestURL = "https://dl.google.com/android/repository/repository2-3.xml"
	// downloadBaseURL resolves the relative archive URLs in the manifest.
	downloadBaseURL = "https://dl.google.com/android/repository/"
	// httpClient performs the manifest and archive requests.
	httpClient = &http.Client{Timeout: 15 * time.Minute}
	// maxEntries caps the number of entries extracted from the archive.
	maxEntries = 2000
	// maxUncompressedSize caps the total uncompressed bytes extracted.
	maxUncompressedSize = int64(256 << 20)
)

// Result describes an installed platform-tools tree.
type Result struct {
	// ADBPath is the path of the installed adb.exe.
	ADBPath string
	// Version is the installed platform-tools revision, e.g. "37.0.3".
	Version string
	// SHA256 is the lower-case hex SHA-256 of the downloaded archive.
	SHA256 string
	// Size is the downloaded archive size in bytes.
	Size int64
}

// Installed reports the adb.exe path under parentDir/platform-tools when the
// executable is already present there.
func Installed(parentDir string) (string, bool) {
	if strings.TrimSpace(parentDir) == "" {
		return "", false
	}
	adbPath := filepath.Join(parentDir, "platform-tools", adbName)
	info, err := os.Stat(adbPath)
	if err != nil || info.IsDir() {
		return "", false
	}
	return adbPath, true
}

// Install downloads Android SDK platform-tools and installs them at
// parentDir/platform-tools, replacing any existing copy only after the new
// tree has been verified and fully extracted.
//
// It fetches the SDK repository manifest, selects the highest revision among
// stable (channel-0) platform-tools packages that ship a Windows archive, and
// falls back to the highest revision overall only when no stable package
// exists. The archive is streamed to a temp file inside parentDir, verified
// against the manifest checksum (SHA-256 is preferred when the manifest offers
// it), and its SHA-256 is returned in the Result.
//
// progress, when non-nil, is called from the calling goroutine with the number
// of archive bytes downloaded so far and the expected total in bytes (the
// manifest size, or -1 when unknown).
func Install(ctx context.Context, parentDir string, progress func(downloaded, total int64)) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(parentDir) == "" {
		return Result{}, errors.New("platformtools: empty install directory")
	}
	parentDir, err := filepath.Abs(parentDir)
	if err != nil {
		return Result{}, fmt.Errorf("platformtools: resolve install directory: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("platformtools: %w", err)
	}

	manifest, err := fetchManifest(ctx)
	if err != nil {
		return Result{}, err
	}
	pkg, err := selectFromManifest(manifest)
	if err != nil {
		return Result{}, err
	}

	archiveURL, err := resolveArchiveURL(pkg.archive.Complete.URL)
	if err != nil {
		return Result{}, err
	}
	spec, err := pickChecksum(pkg.archive.Complete.Checksums)
	if err != nil {
		return Result{}, err
	}
	declaredSize := pkg.archive.Complete.Size
	if declaredSize < 0 {
		declaredSize = 0
	}
	if declaredSize > maxArchiveBytes {
		return Result{}, fmt.Errorf("platformtools: archive size %d exceeds the %d byte limit", declaredSize, maxArchiveBytes)
	}

	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("platformtools: create install directory: %w", err)
	}

	tmpFile, err := os.CreateTemp(parentDir, ".platform-tools-*.zip")
	if err != nil {
		return Result{}, fmt.Errorf("platformtools: create temp archive: %w", err)
	}
	zipPath := tmpFile.Name()
	defer os.Remove(zipPath)

	size, sum256, err := downloadArchive(ctx, archiveURL, tmpFile, declaredSize, spec, progress)
	closeErr := tmpFile.Close()
	if err != nil {
		return Result{}, err
	}
	if closeErr != nil {
		return Result{}, fmt.Errorf("platformtools: write temp archive: %w", closeErr)
	}

	// Extract into a fresh directory beside the target so the final rename
	// stays on one volume.
	stagingDir, err := os.MkdirTemp(parentDir, ".platform-tools-new-*")
	if err != nil {
		return Result{}, fmt.Errorf("platformtools: create staging directory: %w", err)
	}
	defer os.RemoveAll(stagingDir)

	if err := extractZip(ctx, zipPath, stagingDir); err != nil {
		return Result{}, err
	}
	adbStaged := filepath.Join(stagingDir, adbName)
	if info, err := os.Stat(adbStaged); err != nil || info.IsDir() {
		return Result{}, fmt.Errorf("platformtools: archive does not contain %s", adbName)
	}

	target := filepath.Join(parentDir, "platform-tools")
	// os.Rename cannot replace a non-empty directory on Windows, so move an
	// existing target aside first and put it back if the swap fails.
	var oldRoot string
	if _, err := os.Lstat(target); err == nil {
		oldRoot, err = os.MkdirTemp(parentDir, ".platform-tools-old-*")
		if err != nil {
			return Result{}, fmt.Errorf("platformtools: prepare backup directory: %w", err)
		}
		if err := os.Rename(target, filepath.Join(oldRoot, "platform-tools")); err != nil {
			os.RemoveAll(oldRoot)
			return Result{}, fmt.Errorf("platformtools: move existing platform-tools aside: %w", err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Result{}, fmt.Errorf("platformtools: inspect existing platform-tools: %w", err)
	}
	if err := os.Rename(stagingDir, target); err != nil {
		if oldRoot != "" {
			_ = os.Rename(filepath.Join(oldRoot, "platform-tools"), target)
			_ = os.RemoveAll(oldRoot)
		}
		return Result{}, fmt.Errorf("platformtools: activate platform-tools: %w", err)
	}
	if oldRoot != "" {
		_ = os.RemoveAll(oldRoot)
	}

	return Result{
		ADBPath: filepath.Join(target, adbName),
		Version: pkg.version,
		SHA256:  sum256,
		Size:    size,
	}, nil
}

// wrapContextError reports ctx's error instead of the transport error when the
// context was canceled, so callers can match context.Canceled and
// context.DeadlineExceeded with errors.Is.
func wrapContextError(ctx context.Context, op string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("platformtools: %s: %w", op, ctxErr)
	}
	return fmt.Errorf("platformtools: %s: %w", op, err)
}

func fetchManifest(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("platformtools: build manifest request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, wrapContextError(ctx, "fetch SDK repository manifest", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("platformtools: fetch SDK repository manifest: HTTP %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, manifestMaxBytes+1))
	if err != nil {
		return nil, wrapContextError(ctx, "read SDK repository manifest", err)
	}
	if len(data) > manifestMaxBytes {
		return nil, fmt.Errorf("platformtools: SDK repository manifest exceeds %d bytes", manifestMaxBytes)
	}
	return data, nil
}

// SDK repository manifest (repository2-3.xml) shapes. Tags are matched by
// local name, so the manifest's default XML namespace is ignored.
type xmlSDKRepository struct {
	XMLName        xml.Name           `xml:"sdk-repository"`
	RemotePackages []xmlRemotePackage `xml:"remotePackage"`
}

type xmlRemotePackage struct {
	Path     string         `xml:"path,attr"`
	Revision xmlRevision    `xml:"revision"`
	Channel  *xmlChannelRef `xml:"channelRef"`
	Archives xmlArchives    `xml:"archives"`
}

type xmlRevision struct {
	Major int `xml:"major"`
	Minor int `xml:"minor"`
	Micro int `xml:"micro"`
}

type xmlChannelRef struct {
	Ref string `xml:"ref,attr"`
}

type xmlArchives struct {
	Archive []xmlArchive `xml:"archive"`
}

type xmlArchive struct {
	HostOS   string      `xml:"host-os"`
	Complete xmlComplete `xml:"complete"`
}

type xmlComplete struct {
	Size      int64         `xml:"size"`
	Checksums []xmlChecksum `xml:"checksum"`
	URL       string        `xml:"url"`
}

type xmlChecksum struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

// selectedPackage is the platform-tools package chosen from the manifest.
type selectedPackage struct {
	version string
	archive xmlArchive
}

func selectFromManifest(data []byte) (selectedPackage, error) {
	var repo xmlSDKRepository
	if err := xml.Unmarshal(data, &repo); err != nil {
		return selectedPackage{}, fmt.Errorf("platformtools: parse SDK repository manifest: %w", err)
	}
	best, ok := selectPlatformTools(repo.RemotePackages)
	if !ok {
		return selectedPackage{}, fmt.Errorf("platformtools: SDK repository manifest has no %s platform-tools package", targetHostOS)
	}
	return selectedPackage{
		version: fmt.Sprintf("%d.%d.%d", best.revision.Major, best.revision.Minor, best.revision.Micro),
		archive: best.archive,
	}, nil
}

type platformToolsCandidate struct {
	revision xmlRevision
	archive  xmlArchive
	stable   bool
}

// selectPlatformTools picks the highest stable revision that has a Windows
// archive. When no stable package exists at all, it falls back to the highest
// revision overall. A missing channelRef means the stable default channel, as
// in the Android SDK repository schema.
func selectPlatformTools(pkgs []xmlRemotePackage) (platformToolsCandidate, bool) {
	var bestStable, bestAny platformToolsCandidate
	var haveStable, haveAny bool
	for _, p := range pkgs {
		if strings.TrimSpace(p.Path) != "platform-tools" {
			continue
		}
		archive, ok := windowsArchive(p.Archives.Archive)
		if !ok {
			continue
		}
		cand := platformToolsCandidate{
			revision: p.Revision,
			archive:  archive,
			stable:   isStableChannel(p.Channel),
		}
		if !haveAny || compareRevision(cand.revision, bestAny.revision) > 0 {
			bestAny, haveAny = cand, true
		}
		if cand.stable && (!haveStable || compareRevision(cand.revision, bestStable.revision) > 0) {
			bestStable, haveStable = cand, true
		}
	}
	if haveStable {
		return bestStable, true
	}
	return bestAny, haveAny
}

func windowsArchive(archives []xmlArchive) (xmlArchive, bool) {
	for _, a := range archives {
		if strings.EqualFold(strings.TrimSpace(a.HostOS), targetHostOS) {
			return a, true
		}
	}
	return xmlArchive{}, false
}

func isStableChannel(ref *xmlChannelRef) bool {
	if ref == nil {
		return true
	}
	value := strings.TrimSpace(ref.Ref)
	return value == "" || value == "channel-0"
}

func compareRevision(a, b xmlRevision) int {
	switch {
	case a.Major != b.Major:
		return compareInt(a.Major, b.Major)
	case a.Minor != b.Minor:
		return compareInt(a.Minor, b.Minor)
	default:
		return compareInt(a.Micro, b.Micro)
	}
}

func compareInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func resolveArchiveURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("platformtools: manifest archive has no URL")
	}
	baseRaw := downloadBaseURL
	if !strings.HasSuffix(baseRaw, "/") {
		baseRaw += "/"
	}
	base, err := url.Parse(baseRaw)
	if err != nil {
		return "", fmt.Errorf("platformtools: invalid download base URL: %w", err)
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("platformtools: invalid archive URL %q: %w", raw, err)
	}
	resolved := base.ResolveReference(ref)
	if resolved.Scheme != "https" && resolved.Scheme != "http" {
		return "", fmt.Errorf("platformtools: unsupported archive URL scheme %q", resolved.Scheme)
	}
	if resolved.Host == "" {
		return "", fmt.Errorf("platformtools: archive URL %q has no host", raw)
	}
	return resolved.String(), nil
}

// checksumSpec is the manifest checksum Install verifies the archive against.
type checksumSpec struct {
	algorithm string // "sha256", "sha1" or "md5"
	value     string // lower-case hex digest
}

func (s checksumSpec) newHash() hash.Hash {
	switch s.algorithm {
	case "sha256":
		return sha256.New()
	case "sha1":
		return sha1.New()
	case "md5":
		return md5.New()
	default:
		return nil
	}
}

func normalizeChecksumType(t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	t = strings.NewReplacer("-", "", "_", "").Replace(t)
	if t == "" {
		// The SDK repository schema defaults an untyped checksum to SHA-1.
		return "sha1"
	}
	return t
}

func checksumRank(algorithm string) int {
	switch algorithm {
	case "sha256":
		return 3
	case "sha1":
		return 2
	case "md5":
		return 1
	default:
		return -1
	}
}

func checksumDigestSize(algorithm string) int {
	switch algorithm {
	case "sha256":
		return sha256.Size
	case "sha1":
		return sha1.Size
	case "md5":
		return md5.Size
	default:
		return 0
	}
}

func validChecksumHex(value, algorithm string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == checksumDigestSize(algorithm)
}

// pickChecksum chooses the strongest checksum the manifest offers: SHA-256
// when present, otherwise SHA-1, otherwise MD5. Unsupported or malformed
// entries are skipped while a valid supported one remains; with none left the
// install fails rather than proceeding unverified.
func pickChecksum(entries []xmlChecksum) (checksumSpec, error) {
	var best checksumSpec
	bestRank := -1
	var rejected []string
	for _, e := range entries {
		algorithm := normalizeChecksumType(e.Type)
		rank := checksumRank(algorithm)
		if rank < 0 {
			rejected = append(rejected, fmt.Sprintf("unsupported type %q", strings.TrimSpace(e.Type)))
			continue
		}
		value := strings.ToLower(strings.TrimSpace(e.Value))
		if !validChecksumHex(value, algorithm) {
			rejected = append(rejected, fmt.Sprintf("malformed %s value", algorithm))
			continue
		}
		if rank > bestRank {
			best = checksumSpec{algorithm: algorithm, value: value}
			bestRank = rank
		}
	}
	if bestRank >= 0 {
		return best, nil
	}
	if len(rejected) == 0 {
		return checksumSpec{}, errors.New("platformtools: manifest archive has no checksum")
	}
	return checksumSpec{}, fmt.Errorf("platformtools: manifest archive has no usable checksum (%s)", strings.Join(rejected, "; "))
}

// downloadArchive streams archiveURL into dst, hashing as it goes, and returns
// the byte count and the lower-case hex SHA-256 of the archive. It enforces the
// declared size when known and verifies the manifest checksum before returning.
func downloadArchive(ctx context.Context, archiveURL string, dst io.Writer, declaredSize int64, spec checksumSpec, progress func(downloaded, total int64)) (int64, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, archiveURL, nil)
	if err != nil {
		return 0, "", fmt.Errorf("platformtools: build download request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	// Hashes and sizes are computed over the stored archive bytes, so ask for
	// the body without transport-level compression.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, "", wrapContextError(ctx, "download platform-tools", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("platformtools: download platform-tools: HTTP %s", resp.Status)
	}

	total := declaredSize
	if total <= 0 {
		total = resp.ContentLength
		if total <= 0 {
			total = -1
		}
	}
	limit := maxArchiveBytes
	if declaredSize > 0 && declaredSize < limit {
		limit = declaredSize
	}

	sha256Hash := sha256.New()
	manifestHash := sha256Hash
	writers := []io.Writer{dst, sha256Hash}
	if spec.algorithm != "sha256" {
		manifestHash = spec.newHash()
		writers = append(writers, manifestHash)
	}
	out := io.MultiWriter(writers...)

	if progress != nil {
		progress(0, total)
	}
	buf := make([]byte, downloadBufferSize)
	var downloaded int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, "", fmt.Errorf("platformtools: download platform-tools: %w", err)
		}
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			downloaded += int64(n)
			if downloaded > limit {
				return 0, "", fmt.Errorf("platformtools: archive is larger than expected (limit %d bytes)", limit)
			}
			if _, writeErr := out.Write(buf[:n]); writeErr != nil {
				return 0, "", fmt.Errorf("platformtools: write archive: %w", writeErr)
			}
			if progress != nil {
				progress(downloaded, total)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return 0, "", wrapContextError(ctx, "download platform-tools", readErr)
		}
	}

	if declaredSize > 0 && downloaded != declaredSize {
		return 0, "", fmt.Errorf("platformtools: archive size mismatch: manifest says %d bytes, downloaded %d", declaredSize, downloaded)
	}
	if got := hex.EncodeToString(manifestHash.Sum(nil)); got != spec.value {
		return 0, "", fmt.Errorf("platformtools: checksum mismatch: manifest %s %s, downloaded %s", spec.algorithm, spec.value, got)
	}
	return downloaded, hex.EncodeToString(sha256Hash.Sum(nil)), nil
}

// extractZip unpacks the platform-tools archive into destDir, stripping the
// top-level "platform-tools/" prefix. Only regular files and directories under
// that prefix are accepted; absolute paths, parent traversal, drive letters,
// backslashes, symlinks and other irregular entries are rejected, as are
// archives exceeding maxEntries or maxUncompressedSize.
func extractZip(ctx context.Context, zipPath, destDir string) error {
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("platformtools: open archive: %w", err)
	}
	defer reader.Close()

	if maxEntries > 0 && len(reader.File) > maxEntries {
		return fmt.Errorf("platformtools: archive has %d entries; limit is %d", len(reader.File), maxEntries)
	}

	limit := uint64(maxUncompressedSize)
	if maxUncompressedSize <= 0 {
		limit = 1
	}
	var declaredTotal uint64
	var writtenTotal int64

	for _, f := range reader.File {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("platformtools: extract archive: %w", err)
		}
		rel, isDir, err := cleanEntryName(f.Name)
		if err != nil {
			return fmt.Errorf("platformtools: unsafe archive entry: %w", err)
		}
		mode := f.Mode()
		if mode&os.ModeSymlink != 0 {
			return fmt.Errorf("platformtools: archive entry %q is a symlink", f.Name)
		}
		if isDir || mode.IsDir() {
			if rel != "" {
				if err := os.MkdirAll(filepath.Join(destDir, filepath.FromSlash(rel)), 0o755); err != nil {
					return fmt.Errorf("platformtools: create directory for %q: %w", f.Name, err)
				}
			}
			continue
		}
		if mode&os.ModeType != 0 {
			return fmt.Errorf("platformtools: archive entry %q is not a regular file", f.Name)
		}
		if declaredTotal > limit || f.UncompressedSize64 > limit-declaredTotal {
			return fmt.Errorf("platformtools: archive expands beyond the %d byte limit", limit)
		}
		declaredTotal += f.UncompressedSize64

		dest := filepath.Join(destDir, filepath.FromSlash(rel))
		if err := ensureWithin(destDir, dest); err != nil {
			return fmt.Errorf("platformtools: unsafe archive entry %q: %w", f.Name, err)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return fmt.Errorf("platformtools: create directory for %q: %w", f.Name, err)
		}
		written, err := extractEntry(f, dest, limit-uint64(writtenTotal))
		if err != nil {
			return err
		}
		writtenTotal += written
	}
	return nil
}

// cleanEntryName validates an archive entry name and returns its path relative
// to the platform-tools directory, plus whether the entry is a directory.
func cleanEntryName(name string) (rel string, isDir bool, err error) {
	if name == "" {
		return "", false, errors.New("entry has an empty name")
	}
	if strings.ContainsAny(name, "\\\x00") {
		return "", false, fmt.Errorf("entry %q contains a backslash or NUL byte", name)
	}
	isDir = strings.HasSuffix(name, "/")
	const prefix = "platform-tools/"
	if !strings.HasPrefix(name, prefix) {
		return "", false, fmt.Errorf("entry %q is outside the platform-tools/ directory", name)
	}
	rel = strings.TrimPrefix(name, prefix)
	if isDir {
		rel = strings.TrimSuffix(rel, "/")
	}
	if rel == "" {
		if isDir {
			// The platform-tools/ directory entry itself.
			return "", true, nil
		}
		return "", false, fmt.Errorf("entry %q has no file name", name)
	}
	if strings.HasPrefix(rel, "/") {
		return "", false, fmt.Errorf("entry %q is an absolute path", name)
	}
	if strings.Contains(rel, ":") {
		return "", false, fmt.Errorf("entry %q contains a drive letter or colon", name)
	}
	for _, segment := range strings.Split(rel, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", false, fmt.Errorf("entry %q contains an unsafe path segment", name)
		}
		// Windows drops trailing dots and spaces from path components, so a
		// segment like ".. " would otherwise resolve as "..".
		if strings.HasSuffix(segment, ".") || strings.HasSuffix(segment, " ") {
			return "", false, fmt.Errorf("entry %q has a segment ending in a dot or space", name)
		}
	}
	if !filepath.IsLocal(filepath.FromSlash(rel)) {
		return "", false, fmt.Errorf("entry %q is not a safe local path", name)
	}
	return rel, isDir, nil
}

func ensureWithin(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return err
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("path %q escapes the extraction directory", target)
	}
	return nil
}

// extractEntry writes one regular file entry to dest, refusing to write more
// than remaining bytes even if the archive header understates the real size.
func extractEntry(f *zip.File, dest string, remaining uint64) (int64, error) {
	rc, err := f.Open()
	if err != nil {
		return 0, fmt.Errorf("platformtools: open archive entry %q: %w", f.Name, err)
	}
	perm := f.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	// Keep owner-writable bits so a read-only entry cannot wedge later cleanup.
	perm |= 0o600
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		rc.Close()
		return 0, fmt.Errorf("platformtools: create %q: %w", f.Name, err)
	}
	written, copyErr := io.Copy(out, io.LimitReader(rc, int64(remaining)+1))
	closeOutErr := out.Close()
	closeInErr := rc.Close()
	if copyErr != nil {
		return 0, fmt.Errorf("platformtools: extract %q: %w", f.Name, copyErr)
	}
	if uint64(written) > remaining {
		return 0, fmt.Errorf("platformtools: archive expands beyond the %d byte limit", remaining)
	}
	if closeOutErr != nil {
		return 0, fmt.Errorf("platformtools: write %q: %w", f.Name, closeOutErr)
	}
	if closeInErr != nil {
		return 0, fmt.Errorf("platformtools: read %q: %w", f.Name, closeInErr)
	}
	return written, nil
}

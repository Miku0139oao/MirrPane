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
	"strconv"
	"strings"
	"sync/atomic"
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
	// downloadIdleTimeout bounds how long a single read (or the wait for the
	// response headers) may go without receiving bytes before the request is
	// aborted and retried.
	downloadIdleTimeout = 30 * time.Second
	// downloadRetries is the number of extra attempts after the first failure.
	downloadRetries = 3
	// downloadRetryBaseDelay is the initial backoff between attempts; it
	// doubles for every further retry.
	downloadRetryBaseDelay = 200 * time.Millisecond
	// staleTempAge is how old a leftover .platform-tools-* temp zip or staging
	// directory must be before Install removes it. Younger entries may belong
	// to an Install running concurrently in another process.
	staleTempAge = 10 * time.Minute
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
	// Drop zip/staging leftovers from earlier crashed installs before creating
	// our own temp entries; failures here never block the install.
	cleanupStaleInstallTemp(parentDir, time.Now())

	tmpFile, err := os.CreateTemp(parentDir, ".platform-tools-*.zip")
	if err != nil {
		return Result{}, fmt.Errorf("platformtools: create temp archive: %w", err)
	}
	zipPath := tmpFile.Name()
	defer os.Remove(zipPath)

	if err := downloadArchiveToFile(ctx, archiveURL, tmpFile, declaredSize, progress); err != nil {
		_ = tmpFile.Close()
		return Result{}, err
	}
	if err := tmpFile.Close(); err != nil {
		return Result{}, fmt.Errorf("platformtools: write temp archive: %w", err)
	}
	size, sum256, err := verifyArchiveFile(zipPath, declaredSize, spec)
	if err != nil {
		return Result{}, err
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

// idleTimeout aborts a request when a response read (or the wait for the
// response) receives no bytes for timeout. It cancels the request through a
// derived context; the parent context is never canceled by it. Callers touch
// it after every read that made progress.
type idleTimeout struct {
	timeout time.Duration
	timer   *time.Timer
	cancel  context.CancelFunc
	fired   atomic.Bool
}

func newIdleTimeout(parent context.Context, timeout time.Duration) (*idleTimeout, context.Context) {
	ctx, cancel := context.WithCancel(parent)
	it := &idleTimeout{timeout: timeout, cancel: cancel}
	if timeout > 0 {
		it.timer = time.AfterFunc(timeout, func() {
			it.fired.Store(true)
			cancel()
		})
	}
	return it, ctx
}

func (it *idleTimeout) touch() {
	if it.timer != nil {
		it.timer.Reset(it.timeout)
	}
}

func (it *idleTimeout) stop() {
	if it.timer != nil {
		it.timer.Stop()
	}
	it.cancel()
}

func (it *idleTimeout) timedOut() bool {
	return it.fired.Load()
}

// idleReader resets idle's timer whenever bytes arrive, so a transfer that
// keeps making progress may run for as long as it needs while a stalled read
// aborts after the idle timeout.
type idleReader struct {
	r    io.Reader
	idle *idleTimeout
}

func (ir idleReader) Read(p []byte) (int, error) {
	n, err := ir.r.Read(p)
	if n > 0 {
		ir.idle.touch()
	}
	return n, err
}

// idleErr merges an idle-timeout report into err. Parent cancellation is
// reported as-is (wrapContextError turns it into ctx.Err()).
func idleErr(ctx context.Context, idle *idleTimeout, err error) error {
	if ctx.Err() != nil {
		return err
	}
	if idle.timedOut() {
		return fmt.Errorf("idle timeout: no data for %s: %w", idle.timeout, os.ErrDeadlineExceeded)
	}
	return err
}

// sleepWithContext waits d, returning ctx.Err() if the context ends first.
func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retryBackoff returns the wait before retry number attempt (1 = first retry):
// base doubling per retry, capped at 30 seconds.
func retryBackoff(base time.Duration, attempt int) time.Duration {
	if base <= 0 {
		return 0
	}
	const maxBackoff = 30 * time.Second
	d := base
	for i := 1; i < attempt; i++ {
		if d >= maxBackoff/2 {
			return maxBackoff
		}
		d *= 2
	}
	if d > maxBackoff {
		return maxBackoff
	}
	return d
}

// retryableHTTPStatus reports whether an HTTP status is worth another attempt.
func retryableHTTPStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	}
	return code >= 500 && code <= 599
}

// fetchManifest downloads the SDK repository manifest, retrying transient
// network errors, idle timeouts and retryable HTTP statuses with backoff.
func fetchManifest(ctx context.Context) ([]byte, error) {
	attempts := downloadRetries + 1
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if err := sleepWithContext(ctx, retryBackoff(downloadRetryBaseDelay, attempt)); err != nil {
				return nil, wrapContextError(ctx, "fetch SDK repository manifest", err)
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, wrapContextError(ctx, "fetch SDK repository manifest", err)
		}
		data, retry, err := fetchManifestOnce(ctx)
		if err == nil {
			return data, nil
		}
		lastErr = err
		if !retry || ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

func fetchManifestOnce(ctx context.Context) ([]byte, bool, error) {
	idle, reqCtx := newIdleTimeout(ctx, downloadIdleTimeout)
	defer idle.stop()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return nil, false, fmt.Errorf("platformtools: build manifest request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, ctx.Err() == nil, wrapContextError(ctx, "fetch SDK repository manifest", idleErr(ctx, idle, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, retryableHTTPStatus(resp.StatusCode), fmt.Errorf("platformtools: fetch SDK repository manifest: HTTP %s", resp.Status)
	}
	idle.touch()
	data, err := io.ReadAll(io.LimitReader(idleReader{r: resp.Body, idle: idle}, manifestMaxBytes+1))
	if err != nil {
		return nil, ctx.Err() == nil, wrapContextError(ctx, "read SDK repository manifest", idleErr(ctx, idle, err))
	}
	if len(data) > manifestMaxBytes {
		return nil, false, fmt.Errorf("platformtools: SDK repository manifest exceeds %d bytes", manifestMaxBytes)
	}
	return data, false, nil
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
	if !strings.EqualFold(resolved.Scheme, base.Scheme) || !strings.EqualFold(resolved.Host, base.Host) {
		return "", fmt.Errorf("platformtools: archive URL %q must match repository origin %s://%s", resolved.String(), base.Scheme, base.Host)
	}
	return resolved.String(), nil
}

// checksumSpec is the manifest checksum Install verifies the archive against.
type checksumSpec struct {
	algorithm string // "sha256" or "sha1"
	value     string // lower-case hex digest
}

func (s checksumSpec) newHash() hash.Hash {
	switch s.algorithm {
	case "sha256":
		return sha256.New()
	case "sha1":
		return sha1.New()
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
	default:
		return 0
	}
}

func validChecksumHex(value, algorithm string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == checksumDigestSize(algorithm)
}

// pickChecksum chooses the strongest supported checksum the manifest offers:
// SHA-256 when present, otherwise SHA-1. Weak (MD5), unsupported, or malformed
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

// contentRange is a parsed HTTP Content-Range header for a byte range.
type contentRange struct {
	Start int64
	End   int64
	Total int64 // -1 when the server sent "*"
}

// parseContentRange parses a "bytes <start>-<end>/<total|*>" header.
func parseContentRange(value string) (contentRange, error) {
	v := strings.TrimSpace(value)
	const unit = "bytes "
	if len(v) < len(unit) || !strings.EqualFold(v[:len(unit)], unit) {
		return contentRange{}, errors.New("missing bytes unit")
	}
	span, totalText, ok := strings.Cut(strings.TrimSpace(v[len(unit):]), "/")
	if !ok {
		return contentRange{}, errors.New("missing total")
	}
	startText, endText, ok := strings.Cut(span, "-")
	if !ok {
		return contentRange{}, errors.New("missing range")
	}
	start, err := parseDecimal(startText)
	if err != nil {
		return contentRange{}, fmt.Errorf("invalid range start %q", startText)
	}
	end, err := parseDecimal(endText)
	if err != nil || end < start {
		return contentRange{}, fmt.Errorf("invalid range end %q", endText)
	}
	total := int64(-1)
	if totalText != "*" {
		total, err = parseDecimal(totalText)
		if err != nil || total <= end {
			return contentRange{}, fmt.Errorf("invalid total %q", totalText)
		}
	}
	return contentRange{Start: start, End: end, Total: total}, nil
}

// parseDecimal parses a non-negative base-10 integer, rejecting signs and
// whitespace.
func parseDecimal(s string) (int64, error) {
	if s == "" {
		return 0, errors.New("empty number")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("not a decimal number")
		}
	}
	return strconv.ParseInt(s, 10, 64)
}

func progressTotal(expected int64) int64 {
	if expected > 0 {
		return expected
	}
	return -1
}

// resetDownloadFile empties dst and rewinds the download bookkeeping so the
// next attempt starts from byte zero.
func resetDownloadFile(dst *os.File, downloaded, expectedTotal *int64, total int64, progress func(int64, int64)) error {
	if err := dst.Truncate(0); err != nil {
		return fmt.Errorf("platformtools: write archive: %w", err)
	}
	if _, err := dst.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("platformtools: write archive: %w", err)
	}
	*downloaded = 0
	*expectedTotal = total
	if progress != nil {
		progress(0, progressTotal(*expectedTotal))
	}
	return nil
}

// downloadArchiveToFile downloads archiveURL into dst with an idle timeout per
// read, bounded retries with exponential backoff, and Range resumption after a
// partial transfer. It returns once the file holds the complete archive;
// verifyArchiveFile then checks the full size and manifest checksum.
func downloadArchiveToFile(ctx context.Context, archiveURL string, dst *os.File, declaredSize int64, progress func(downloaded, total int64)) error {
	limit := maxArchiveBytes
	if declaredSize > 0 && declaredSize < limit {
		limit = declaredSize
	}
	expectedTotal := declaredSize
	var downloaded int64
	attempts := downloadRetries + 1
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if err := sleepWithContext(ctx, retryBackoff(downloadRetryBaseDelay, attempt)); err != nil {
				return wrapContextError(ctx, "download platform-tools", err)
			}
		}
		if err := ctx.Err(); err != nil {
			return wrapContextError(ctx, "download platform-tools", err)
		}
		done, retry, err := downloadArchiveAttempt(ctx, archiveURL, dst, declaredSize, &downloaded, &expectedTotal, limit, progress)
		if done {
			return nil
		}
		lastErr = err
		if !retry {
			return err
		}
	}
	return lastErr
}

// downloadArchiveAttempt performs one HTTP request for the archive. It resumes
// from the bytes already written when possible (Range + validated 206), falls
// back to a full 200 response when the server ignores Range, and reports
// whether a failed attempt is worth retrying.
func downloadArchiveAttempt(ctx context.Context, archiveURL string, dst *os.File, declaredSize int64, downloaded, expectedTotal *int64, limit int64, progress func(int64, int64)) (done, retry bool, err error) {
	idle, reqCtx := newIdleTimeout(ctx, downloadIdleTimeout)
	defer idle.stop()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, archiveURL, nil)
	if err != nil {
		return false, false, fmt.Errorf("platformtools: build download request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	// Hashes and sizes are computed over the stored archive bytes, so ask for
	// the body without transport-level compression.
	req.Header.Set("Accept-Encoding", "identity")
	resumeFrom := *downloaded
	if resumeFrom > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", resumeFrom))
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, false, wrapContextError(ctx, "download platform-tools", err)
		}
		if idle.timedOut() {
			return false, true, fmt.Errorf("platformtools: download platform-tools: idle timeout after %s without data", idle.timeout)
		}
		return false, true, wrapContextError(ctx, "download platform-tools", err)
	}
	defer resp.Body.Close()

	var cr *contentRange
	switch resp.StatusCode {
	case http.StatusOK:
		if resumeFrom > 0 {
			// The server ignored our Range header: discard the partial file and
			// start over from byte zero in this response.
			restartTotal := declaredSize
			if restartTotal <= 0 {
				restartTotal = resp.ContentLength
				if restartTotal <= 0 {
					restartTotal = -1
				}
			}
			if err := resetDownloadFile(dst, downloaded, expectedTotal, restartTotal, progress); err != nil {
				return false, false, err
			}
		} else if *expectedTotal <= 0 {
			if resp.ContentLength > 0 {
				*expectedTotal = resp.ContentLength
			} else {
				*expectedTotal = -1
			}
		}
	case http.StatusPartialContent:
		parsed, parseErr := parseContentRange(resp.Header.Get("Content-Range"))
		if parseErr != nil {
			if resetErr := resetDownloadFile(dst, downloaded, expectedTotal, declaredSize, progress); resetErr != nil {
				return false, false, resetErr
			}
			return false, true, fmt.Errorf("platformtools: download platform-tools: invalid Content-Range %q: %v", resp.Header.Get("Content-Range"), parseErr)
		}
		if parsed.Start != resumeFrom {
			if resetErr := resetDownloadFile(dst, downloaded, expectedTotal, declaredSize, progress); resetErr != nil {
				return false, false, resetErr
			}
			return false, true, fmt.Errorf("platformtools: download platform-tools: Content-Range starts at %d, wanted %d", parsed.Start, resumeFrom)
		}
		if parsed.Total >= 0 {
			if *expectedTotal > 0 && parsed.Total != *expectedTotal {
				return false, false, fmt.Errorf("platformtools: download platform-tools: Content-Range total %d does not match manifest size %d", parsed.Total, *expectedTotal)
			}
			*expectedTotal = parsed.Total
		}
		if want := parsed.End - parsed.Start + 1; resp.ContentLength >= 0 && resp.ContentLength != want {
			if resetErr := resetDownloadFile(dst, downloaded, expectedTotal, declaredSize, progress); resetErr != nil {
				return false, false, resetErr
			}
			return false, true, fmt.Errorf("platformtools: download platform-tools: Content-Range %q disagrees with Content-Length %d", resp.Header.Get("Content-Range"), resp.ContentLength)
		}
		if _, seekErr := dst.Seek(parsed.Start, io.SeekStart); seekErr != nil {
			return false, false, fmt.Errorf("platformtools: write archive: %w", seekErr)
		}
		cr = &parsed
	case http.StatusRequestedRangeNotSatisfiable:
		if resumeFrom > 0 {
			if resetErr := resetDownloadFile(dst, downloaded, expectedTotal, declaredSize, progress); resetErr != nil {
				return false, false, resetErr
			}
			return false, true, fmt.Errorf("platformtools: download platform-tools: HTTP %s", resp.Status)
		}
		return false, false, fmt.Errorf("platformtools: download platform-tools: HTTP %s", resp.Status)
	default:
		statusErr := fmt.Errorf("platformtools: download platform-tools: HTTP %s", resp.Status)
		return false, retryableHTTPStatus(resp.StatusCode), statusErr
	}

	if progress != nil {
		progress(*downloaded, progressTotal(*expectedTotal))
	}
	idle.touch()
	body := idleReader{r: resp.Body, idle: idle}
	buf := make([]byte, downloadBufferSize)
	var respRead int64
	for {
		if err := ctx.Err(); err != nil {
			return false, false, wrapContextError(ctx, "download platform-tools", err)
		}
		n, readErr := body.Read(buf)
		if n > 0 {
			respRead += int64(n)
			*downloaded += int64(n)
			if *downloaded > limit {
				return false, false, fmt.Errorf("platformtools: archive is larger than expected (limit %d bytes)", limit)
			}
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return false, false, fmt.Errorf("platformtools: write archive: %w", writeErr)
			}
			if progress != nil {
				progress(*downloaded, progressTotal(*expectedTotal))
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if ctx.Err() != nil {
				return false, false, wrapContextError(ctx, "download platform-tools", readErr)
			}
			if idle.timedOut() {
				return false, true, fmt.Errorf("platformtools: download platform-tools: idle timeout after %s without data", idle.timeout)
			}
			// A dropped connection resumes from the bytes already on disk.
			return false, true, wrapContextError(ctx, "download platform-tools", readErr)
		}
	}

	if cr != nil {
		if want := cr.End - cr.Start + 1; respRead != want {
			return false, true, fmt.Errorf("platformtools: download platform-tools: truncated range response (%d of %d bytes)", respRead, want)
		}
	} else if resp.ContentLength >= 0 && respRead != resp.ContentLength {
		return false, true, fmt.Errorf("platformtools: download platform-tools: truncated response (%d of %d bytes)", respRead, resp.ContentLength)
	}
	if *expectedTotal > 0 {
		if *downloaded > *expectedTotal {
			return false, false, fmt.Errorf("platformtools: archive is larger than expected (limit %d bytes)", limit)
		}
		if *downloaded < *expectedTotal {
			return false, true, fmt.Errorf("platformtools: archive size mismatch: manifest says %d bytes, downloaded %d", *expectedTotal, *downloaded)
		}
	}
	return true, false, nil
}

// verifyArchiveFile hashes the downloaded archive in full, enforces the
// manifest size when declared, and checks the manifest checksum. It returns
// the archive size and the lower-case hex SHA-256.
func verifyArchiveFile(path string, declaredSize int64, spec checksumSpec) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", fmt.Errorf("platformtools: open downloaded archive: %w", err)
	}
	defer f.Close()

	sha256Hash := sha256.New()
	manifestHash := sha256Hash
	writers := []io.Writer{sha256Hash}
	if spec.algorithm != "sha256" {
		manifestHash = spec.newHash()
		writers = append(writers, manifestHash)
	}
	size, err := io.Copy(io.MultiWriter(writers...), f)
	if err != nil {
		return 0, "", fmt.Errorf("platformtools: read downloaded archive: %w", err)
	}
	if declaredSize > 0 && size != declaredSize {
		return 0, "", fmt.Errorf("platformtools: archive size mismatch: manifest says %d bytes, downloaded %d", declaredSize, size)
	}
	if got := hex.EncodeToString(manifestHash.Sum(nil)); got != spec.value {
		return 0, "", fmt.Errorf("platformtools: checksum mismatch: manifest %s %s, downloaded %s", spec.algorithm, spec.value, got)
	}
	return size, hex.EncodeToString(sha256Hash.Sum(nil)), nil
}

// cleanupStaleInstallTemp removes leftover .platform-tools-* temp archive, zip
// and staging entries from an earlier crashed Install. Entries younger than
// staleTempAge are kept because a concurrent Install may still own them.
// Cleanup is best-effort: errors are ignored and never block an install.
func cleanupStaleInstallTemp(parentDir string, now time.Time) {
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".platform-tools-") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) < staleTempAge {
			continue
		}
		path := filepath.Join(parentDir, name)
		if entry.IsDir() {
			_ = os.RemoveAll(path)
		} else {
			_ = os.Remove(path)
		}
	}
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

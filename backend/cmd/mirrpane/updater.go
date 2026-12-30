package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/updatecheck"
)

// updateDownloadClient fetches the installer with a context deadline instead
// of the 10-second timeout used for the small release metadata request.
// Redirects are restricted to HTTPS on GitHub's release asset hosts.
var updateDownloadClient = &http.Client{
	Timeout:       0,
	CheckRedirect: checkUpdateDownloadRedirect,
}

const (
	updateAssetPathPrefix = "/Miku0139oao/MirrPane/releases/download/"
	maxUpdateRedirects    = 10
)

func checkUpdateDownloadRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxUpdateRedirects {
		return errors.New("too many redirects")
	}
	u := req.URL
	if u == nil || u.Scheme != "https" || u.User != nil {
		return errors.New(tr("下載網址不在 GitHub"))
	}
	if !allowedUpdateDownloadHost(u.Host) {
		return errors.New(tr("下載網址不在 GitHub"))
	}
	return nil
}

func allowedUpdateDownloadHost(host string) bool {
	return strings.EqualFold(host, "github.com") ||
		strings.EqualFold(host, "objects.githubusercontent.com") ||
		strings.EqualFold(host, "release-assets.githubusercontent.com")
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// execCommand is swapped in tests so launching an installer never runs one.
var execCommand = exec.Command

const maxUpdateDownloadBytes = 256 << 20

// updateDownload describes the installer and checksum to fetch for version.
type updateDownload struct {
	version string
	exeURL  string
	shaURL  string
	digest  string // expected sha256 hex when the API provides it
	name    string
}

// updateInstallerDownload finds the setup.exe and checksum assets for v in
// the release's asset list. It refuses unexpected hosts or unsafe file names.
func updateInstallerDownload(assets []updatecheck.Asset, v string) (updateDownload, bool) {
	if v == "" || strings.ContainsAny(v, `/\:"*?<>|`) || strings.Contains(v, "..") {
		return updateDownload{}, false
	}
	name := "MirrPane-" + v + "-setup.exe"
	var dl updateDownload
	dl.version, dl.name = v, name
	for _, a := range assets {
		switch a.Name {
		case name:
			if !validUpdateAssetURL(a.BrowserDownloadURL) {
				return updateDownload{}, false
			}
			dl.exeURL = a.BrowserDownloadURL
			if strings.HasPrefix(strings.ToLower(a.Digest), "sha256:") {
				candidate := strings.ToLower(strings.TrimSpace(a.Digest[len("sha256:"):]))
				if isValidSHA256Hex(candidate) {
					dl.digest = candidate
				}
			}
		case name + ".sha256":
			if validUpdateAssetURL(a.BrowserDownloadURL) {
				dl.shaURL = a.BrowserDownloadURL
			}
		}
	}
	if dl.exeURL == "" || (dl.shaURL == "" && dl.digest == "") {
		return updateDownload{}, false
	}
	return dl, true
}

func validUpdateAssetURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	return strings.EqualFold(u.Host, "github.com") && strings.HasPrefix(u.Path, updateAssetPathPrefix)
}

// updateInstalledBuild reports whether this install has an uninstaller, the
// marker that it was installed by Setup rather than run as a portable folder.
func (a *mirrpaneApp) updateInstalledBuild() bool {
	_, err := os.Stat(filepath.Join(a.installDir, "unins000.exe"))
	return err == nil
}

func (a *mirrpaneApp) updateInstallerReady() (updateDownload, bool) {
	v := a.updateOffer()
	if v == "" || !a.updateInstalledBuild() {
		return updateDownload{}, false
	}
	return updateInstallerDownload(a.updateAssets, v)
}

// parseChecksumSHA256 extracts the first 64-hex digest from a .sha256 file.
func parseChecksumSHA256(data []byte) string {
	for _, field := range strings.Fields(string(data)) {
		field = strings.ToLower(strings.TrimSpace(field))
		if len(field) != 64 {
			continue
		}
		if _, err := hex.DecodeString(field); err == nil {
			return field
		}
	}
	return ""
}

// verifySHA256File checks path against the expected lowercase hex digest.
func verifySHA256File(path, want string) error {
	want = strings.ToLower(strings.TrimSpace(want))
	if len(want) != 64 {
		return errors.New(tr("無效的校驗碼"))
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxUpdateDownloadBytes+1)); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		return fmt.Errorf(tr("校驗碼不符（預期 %s…，實際 %s…）"), want[:12], got[:12])
	}
	return nil
}

func fetchUpdateChecksum(ctx context.Context, client *http.Client, rawURL string) (string, error) {
	if !validUpdateAssetURL(rawURL) {
		return "", errors.New(tr("校驗檔網址不在 GitHub"))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "MirrPane/"+appVersion)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf(tr("下載校驗檔失敗（HTTP %d）"), resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", err
	}
	sum := parseChecksumSHA256(data)
	if sum == "" {
		return "", errors.New(tr("校驗檔內容無效"))
	}
	return sum, nil
}

// downloadAndVerifyUpdate downloads the installer to dest, verifies its
// SHA-256 and only then renames the temporary file into place.
func downloadAndVerifyUpdate(ctx context.Context, client *http.Client, dl updateDownload, dest string, progress func(done, total int64)) error {
	if !validUpdateAssetURL(dl.exeURL) {
		return errors.New(tr("下載網址不在 GitHub"))
	}
	want := strings.ToLower(strings.TrimSpace(dl.digest))
	if want == "" {
		sum, err := fetchUpdateChecksum(ctx, client, dl.shaURL)
		if err != nil {
			return err
		}
		want = sum
	}
	if len(want) != 64 {
		return errors.New(tr("無效的校驗碼"))
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dl.exeURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "MirrPane/"+appVersion)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf(tr("下載安裝檔失敗（HTTP %d）"), resp.StatusCode)
	}
	if resp.ContentLength > maxUpdateDownloadBytes {
		return fmt.Errorf(tr("安裝檔大小超出上限（%d bytes）"), resp.ContentLength)
	}
	tmp := dest + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	pr := &updateProgressReader{r: io.LimitReader(resp.Body, maxUpdateDownloadBytes+1), total: resp.ContentLength, fn: progress}
	written, copyErr := io.Copy(io.MultiWriter(f, h), pr)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if written > maxUpdateDownloadBytes {
		_ = os.Remove(tmp)
		return errors.New(tr("安裝檔大小超出上限"))
	}
	if progress != nil {
		progress(written, resp.ContentLength)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		_ = os.Remove(tmp)
		return fmt.Errorf(tr("安裝檔校驗碼不符（預期 %s…，實際 %s…）"), want[:12], got[:12])
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// updateProgressReader reports download progress after every read, so the
// settings card's percentage advances during the copy instead of staying at
// 0% until the installer is fully written.
type updateProgressReader struct {
	r     io.Reader
	total int64
	done  int64
	fn    func(done, total int64)
}

func (p *updateProgressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.done += int64(n)
		if p.fn != nil {
			p.fn(p.done, p.total)
		}
	}
	return n, err
}

// startUpdateInstall downloads, verifies and runs the installer for the
// offered release, then asks this instance to exit so Setup can replace files.
func (a *mirrpaneApp) startUpdateInstall() {
	if a.demo || a.updateDownloading {
		return
	}
	dl, ok := a.updateInstallerReady()
	if !ok {
		a.pendingToast = tr("找不到可用的安裝檔，請前往版本頁手動下載")
		return
	}
	a.updateDownloading = true
	a.updateDownloadPct = 0
	dest := filepath.Join(a.installDir, "logs", "updates", dl.name)
	go func() {
		pruneOldUpdateInstallers(filepath.Dir(dest), dl.name)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		stopWatch := make(chan struct{})
		defer close(stopWatch)
		go func() {
			t := time.NewTicker(500 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-stopWatch:
					return
				case <-ctx.Done():
					return
				case <-t.C:
					if a.closed.Load() {
						cancel()
						return
					}
				}
			}
		}()
		lastPct := -1
		err := downloadAndVerifyUpdate(ctx, updateDownloadClient, dl, dest, func(done, total int64) {
			if total <= 0 {
				return
			}
			pct := int(done * 100 / total)
			if pct == lastPct {
				return
			}
			lastPct = pct
			a.dispatchUI(func() { a.updateDownloadPct = pct })
		})
		if err != nil {
			a.dispatchUI(func() {
				a.updateDownloading = false
				a.pendingToast = tr("下載更新失敗：") + err.Error()
			})
			return
		}
		if err := a.launchUpdateInstaller(dest); err != nil {
			a.dispatchUI(func() {
				a.updateDownloading = false
				a.pendingToast = tr("啟動安裝程式失敗：") + err.Error()
			})
			return
		}
		a.dispatchUI(func() {
			a.updateDownloading = false
			a.quitForUpdate()
		})
	}()
}

// pruneOldUpdateInstallers removes previously downloaded installer binaries
// (and leftover .part files) from dir while keeping keepName intact.
func pruneOldUpdateInstallers(dir, keepName string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == keepName || name == keepName+".part" {
			continue
		}
		if strings.HasPrefix(name, "MirrPane-") &&
			(strings.HasSuffix(name, "-setup.exe") || strings.HasSuffix(name, "-setup.exe.part")) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// updateInstallArgs is the installer command line for an in-app update: run
// headless, target this installation folder explicitly, and on success start
// the installed app again (/RELAUNCH, because this process quits first so
// Setup can replace the files). /LOG= leaves a readable record, and
// /SUPPRESSMSGBOXES is deliberately left out so a failed silent install shows
// the installer's error box instead of closing MirrPane with no explanation.
func (a *mirrpaneApp) updateInstallArgs() []string {
	logPath := filepath.Join(a.installDir, "logs", "updates", "install.log")
	return []string{"/VERYSILENT", "/NORESTART", "/RELAUNCH", "/DIR=" + a.installDir, "/LOG=" + logPath}
}

func (a *mirrpaneApp) launchUpdateInstaller(path string) error {
	cmd := execCommand(path, a.updateInstallArgs()...)
	cmd.Dir = filepath.Dir(path)
	return cmd.Start()
}

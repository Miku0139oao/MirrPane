package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/updatecheck"
)

// updateCheckDelay lets startup settle before the first background check, and
// updateCheckInterval is the gap between checks after a successful one.
const (
	updateCheckDelay    = 5 * time.Second
	updateCheckInterval = 12 * time.Hour
)

// updateRetryBackoff is how long a failed background check waits before
// trying again: a network that is not up yet at logon (Wi-Fi, DNS, a proxy)
// must not suppress update checks for the whole session. After the last step
// the loop falls back to updateCheckInterval.
var updateRetryBackoff = [...]time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}

// updateHTTPClient fetches the releases API with a bounded timeout; the
// default transport keeps the environment's proxy settings. Redirects are
// restricted to HTTPS on api.github.com.
var updateHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if req.URL == nil || req.URL.Scheme != "https" || req.URL.User != nil || !strings.EqualFold(req.URL.Host, "api.github.com") {
			return errors.New("unexpected redirect host")
		}
		return nil
	},
}

// startUpdateChecks polls the newest published release in the background:
// shortly after startup, then every updateCheckInterval, retrying sooner
// after a failure. Development builds never auto-check (no release version to
// compare), and demo mode has no network traffic.
func (a *mirrpaneApp) startUpdateChecks() {
	if a.demo || appVersion == "dev" {
		return
	}
	go func() {
		timer := time.NewTimer(updateCheckDelay)
		defer timer.Stop()
		poll := time.NewTicker(500 * time.Millisecond)
		defer poll.Stop()
		for {
			select {
			case <-timer.C:
				goto run
			case <-poll.C:
				if a.closed.Load() {
					return
				}
			}
		}
	run:
		failures := 0
		for !a.closed.Load() {
			err := <-a.runUpdateCheck(false)
			wait := updateCheckInterval
			if err != nil {
				if failures >= len(updateRetryBackoff) {
					failures = len(updateRetryBackoff) - 1
				}
				wait = updateRetryBackoff[failures]
				failures++
			} else {
				failures = 0
			}
			deadline := time.Now().Add(wait)
			for !a.closed.Load() {
				rem := time.Until(deadline)
				if rem <= 0 {
					break
				}
				if rem > time.Second {
					rem = time.Second
				}
				t := time.NewTimer(rem)
				<-t.C
			}
		}
	}()
}

// checkUpdatesNow starts a manual check unless one is already running. The
// result clears updateChecking through the same dispatchUI path that applies
// the result.
func (a *mirrpaneApp) checkUpdatesNow() {
	if a.updateChecking {
		return
	}
	a.updateChecking = true
	a.runUpdateCheck(true)
}

// runUpdateCheck fetches the latest release and applies the result on the UI
// thread. A manual run (the settings button) ignores the check toggle; the
// skipped version only hides the announcement, it never blocks the fetch.
// When checks overlap, only the most recently started one applies its result.
// The returned channel receives the fetch error once the check finished (nil
// on success, or when automatic checks are off and nothing was fetched).
func (a *mirrpaneApp) runUpdateCheck(manual bool) <-chan error {
	done := make(chan error, 1)
	// Decide this before taking a sequence number: an automatic check that
	// fetches nothing must not discard the result of a running manual one.
	if a.closed.Load() || a.demo || (!manual && !a.updateCheckOn.Load()) {
		done <- nil
		return done
	}
	seq := a.updateSeq.Add(1)
	// Automatic checks start on a background goroutine, so this reads the
	// mirror and not a.prefs.
	beta := a.updateBeta.Load()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var (
			rel updatecheck.Release
			err error
		)
		if beta {
			var list []updatecheck.Release
			list, err = updatecheck.FetchList(ctx, updateHTTPClient, updatecheck.ListURL, "MirrPane/"+appVersion)
			if err == nil {
				if picked, ok := updatecheck.PickLatest(list, appVersion, true); ok {
					rel = picked
				} else {
					rel = updatecheck.Release{TagName: "v" + strings.TrimPrefix(appVersion, "v")}
				}
			}
		} else {
			rel, err = updatecheck.Fetch(ctx, updateHTTPClient, updatecheck.LatestURL, "MirrPane/"+appVersion)
		}
		a.dispatchUI(func() {
			if a.closed.Load() || a.updateSeq.Load() != seq {
				return
			}
			a.updateChecking = false
			a.updateCheckedAt = time.Now()
			a.updateErr = err != nil
			if err != nil {
				// Keep the last known release: a failed refresh only means
				// the app could not confirm it, not that it is gone.
				if manual {
					a.pendingToast = tr("檢查更新失敗：") + updateErrorText(err)
				}
				return
			}
			if rel.Draft || (rel.Prerelease && !beta) {
				// releases/latest never serves these; ignore if it ever does.
				return
			}
			latest := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v"), "V")
			a.updateLatest = latest
			a.updateAssets = rel.Assets
			a.updateBody = rel.Body
			if u, perr := url.Parse(rel.HTMLURL); perr == nil && u.Scheme == "https" && u.User == nil && strings.EqualFold(u.Host, "github.com") {
				a.updateURL = rel.HTMLURL
			} else {
				a.updateURL = ""
			}
			if manual {
				if cmp, ok := updatecheck.Compare(appVersion, latest); ok && cmp >= 0 {
					a.pendingToast = tr("已是最新版本（v") + strings.TrimPrefix(appVersion, "v") + tr("）")
				}
			} else if updateAvailable(appVersion, latest, a.prefs.SkippedUpdate) && a.notifiedUpdate != latest {
				a.notifiedUpdate = latest
				a.notifyDesktop("mirrpane-update", tr("有新版本 v")+latest,
					tr("開啟鏡屏設定即可查看版本資訊與下載連結。"), func() {
						a.showMainWindow()
						a.openSettings()
					})
			}
		})
		done <- err
	}()
	return done
}

// updateErrorText translates the update check's network errors for the active
// UI language; unexpected errors keep their original text.
func updateErrorText(err error) string {
	if err == nil {
		return ""
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Timeout() || errors.Is(urlErr.Err, context.DeadlineExceeded) {
			return tr("連線逾時，請檢查網路後再試")
		}
		return tr("無法連線到 GitHub，請檢查網路後再試")
	}
	const httpPrefix = "releases API answered HTTP "
	if msg := err.Error(); strings.HasPrefix(msg, httpPrefix) {
		return tr("GitHub 回應 HTTP ") + strings.TrimPrefix(msg, httpPrefix) + tr("，請稍後再試")
	}
	return err.Error()
}

// updateAvailable reports whether latest is a newer release than current and
// not the version the user chose to skip.
func updateAvailable(current, latest, skipped string) bool {
	if latest == "" {
		return false
	}
	skip := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(skipped), "v"), "V")
	if skip == latest {
		return false
	}
	cmp, ok := updatecheck.Compare(current, latest)
	return ok && cmp < 0
}

// releaseNotesExcerpt condenses a GitHub release body to a few readable lines
// for the settings update row.
func releaseNotesExcerpt(body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	lines := strings.Split(body, "\n")
	out := make([]string, 0, 3)
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "**Full Changelog**") {
			continue
		}
		out = append(out, line)
		if len(out) == 3 {
			break
		}
	}
	text := strings.Join(out, " · ")
	runes := []rune(text)
	if len(runes) > 180 {
		text = string(runes[:180]) + "…"
	}
	return text
}

// updateOffer returns the newer version the settings tab should announce, or "".
func (a *mirrpaneApp) updateOffer() string {
	if updateAvailable(appVersion, a.updateLatest, a.prefs.SkippedUpdate) {
		return a.updateLatest
	}
	return ""
}

// updateStatusText names the state of the check for the settings tab.
func (a *mirrpaneApp) updateStatusText() string {
	if appVersion == "dev" {
		return tr("開發版本，不檢查更新")
	}
	if a.updateCheckedAt.IsZero() {
		return tr("尚未檢查更新")
	}
	if a.updateErr {
		if !a.updateCheckOn.Load() {
			return tr("上次檢查失敗（自動檢查已關閉）")
		}
		return tr("上次檢查失敗，稍後會再試")
	}
	if a.updateLatest == "" {
		return tr("已是最新版本")
	}
	cmp, ok := updatecheck.Compare(appVersion, a.updateLatest)
	switch {
	case !ok:
		return tr("版本標籤無法辨識（v") + a.updateLatest + tr("）")
	case cmp >= 0:
		return tr("已是最新版本")
	default:
		return tr("已略過 v") + a.updateLatest
	}
}

func (a *mirrpaneApp) openUpdatePage() {
	if a.updateURL == "" {
		a.pendingToast = tr("找不到版本頁面，請開啟 GitHub Releases")
		return
	}
	if err := openURL(a.updateURL); err != nil {
		a.pendingToast = tr("無法開啟瀏覽器：") + err.Error()
	}
}

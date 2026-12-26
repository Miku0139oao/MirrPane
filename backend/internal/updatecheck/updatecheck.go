// Package updatecheck reads the app's newest published GitHub release and
// orders its version against the running build's.
package updatecheck

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// LatestURL is the GitHub API endpoint of the newest published MirrPane
// release. GitHub never serves drafts or prereleases here.
const LatestURL = "https://api.github.com/repos/Miku0139oao/MirrPane/releases/latest"

// ListURL returns recent releases, including prereleases when the user opted
// into the beta channel.
const ListURL = "https://api.github.com/repos/Miku0139oao/MirrPane/releases?per_page=20"

// Asset is a downloadable file attached to a release.
type Asset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
	Digest             string `json:"digest,omitempty"`
}

// Release is the subset of a GitHub release the updater needs.
type Release struct {
	TagName    string  `json:"tag_name"`
	HTMLURL    string  `json:"html_url"`
	Body       string  `json:"body,omitempty"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	Assets     []Asset `json:"assets,omitempty"`
}

// Fetch downloads the latest release from endpoint. userAgent identifies the
// app; GitHub's API rejects requests without one.
func Fetch(ctx context.Context, client *http.Client, endpoint, userAgent string) (Release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Release{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := client.Do(req)
	if err != nil {
		return Release{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Release{}, fmt.Errorf("releases API answered HTTP %d", resp.StatusCode)
	}
	var rel Release
	// The payload is a few KiB; cap it so a hostile or broken endpoint cannot
	// balloon memory.
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rel); err != nil {
		return Release{}, fmt.Errorf("decode release: %w", err)
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return Release{}, fmt.Errorf("release has no tag")
	}
	return rel, nil
}

// FetchList downloads recent releases for the optional beta channel.
func FetchList(ctx context.Context, client *http.Client, endpoint, userAgent string) ([]Release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("releases API answered HTTP %d", resp.StatusCode)
	}
	var releases []Release
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&releases); err != nil {
		return nil, fmt.Errorf("decode releases: %w", err)
	}
	return releases, nil
}

// PickLatest chooses the newest MirrPane release newer than current from the
// release list. Drafts and non-MirrPane tags are ignored; prereleases are only
// candidates when allowPrerelease is set.
func PickLatest(releases []Release, current string, allowPrerelease bool) (Release, bool) {
	var best Release
	bestOK := false
	for _, rel := range releases {
		if rel.Draft || (rel.Prerelease && !allowPrerelease) {
			continue
		}
		tag := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v"), "V")
		if tag == "" {
			continue
		}
		cmp, ok := Compare(current, tag)
		if !ok || cmp >= 0 {
			continue
		}
		if !bestOK {
			best, bestOK = rel, true
			continue
		}
		bestTag := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(best.TagName), "v"), "V")
		if newer, ok := Compare(bestTag, tag); ok && newer < 0 {
			best = rel
		}
	}
	if !bestOK {
		return Release{}, false
	}
	return best, true
}

// Compare orders two dotted versions, optionally prefixed with v/V and with a
// -prerelease suffix, the way semantic versioning does: a negative result
// means current is older than latest. ok is false when either side does not
// parse, as with the "dev" build's version.
func Compare(current, latest string) (result int, ok bool) {
	c, cok := parse(current)
	l, lok := parse(latest)
	if !cok || !lok {
		return 0, false
	}
	return c.compare(l), true
}

type version struct {
	core [3]int
	pre  []string
}

func parse(v string) (version, bool) {
	var out version
	v = strings.TrimSpace(v)
	if v == "" {
		return version{}, false
	}
	if v[0] == 'v' || v[0] == 'V' {
		v = v[1:]
	}
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i] // build metadata orders nothing
	}
	if i := strings.IndexByte(v, '-'); i >= 0 {
		out.pre = strings.Split(v[i+1:], ".")
		v = v[:i]
		for _, part := range out.pre {
			if part == "" {
				return version{}, false
			}
		}
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return version{}, false
	}
	for i, part := range parts {
		if part == "" {
			return version{}, false
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return version{}, false
		}
		out.core[i] = n
	}
	return out, true
}

func (v version) compare(o version) int {
	for i := range v.core {
		switch {
		case v.core[i] < o.core[i]:
			return -1
		case v.core[i] > o.core[i]:
			return 1
		}
	}
	// A release orders after any prerelease of the same core version.
	switch {
	case len(v.pre) == 0 && len(o.pre) == 0:
		return 0
	case len(v.pre) == 0:
		return 1
	case len(o.pre) == 0:
		return -1
	}
	for i := 0; i < len(v.pre) && i < len(o.pre); i++ {
		a, b := v.pre[i], o.pre[i]
		if a == b {
			continue
		}
		an, aerr := strconv.Atoi(a)
		bn, berr := strconv.Atoi(b)
		switch {
		case aerr == nil && berr == nil:
			if an < bn {
				return -1
			}
			return 1
		case aerr == nil:
			return -1 // numeric identifiers order before alphanumeric
		case berr == nil:
			return 1
		case a < b:
			return -1
		default:
			return 1
		}
	}
	switch {
	case len(v.pre) < len(o.pre):
		return -1
	case len(v.pre) > len(o.pre):
		return 1
	}
	return 0
}

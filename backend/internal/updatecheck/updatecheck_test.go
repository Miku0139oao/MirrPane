package updatecheck

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCompare(t *testing.T) {
	cases := []struct {
		current, latest string
		want            int
		ok              bool
	}{
		{"0.8.1", "0.8.2", -1, true},
		{"0.8.1", "0.9.0", -1, true},
		{"0.8.1", "1.0.0", -1, true},
		{"0.8.1", "0.8.1", 0, true},
		{"0.8.2", "0.8.1", 1, true},
		{"v0.8.1", "0.8.2", -1, true},
		{"V0.8.1", "v0.8.1", 0, true},
		{"0.10.0", "0.9.9", 1, true},
		// Prereleases order before their release and after the previous one.
		{"0.8.1-rc.1", "0.8.1", -1, true},
		{"0.8.1", "0.8.1-rc.1", 1, true},
		{"0.8.1-rc.1", "0.8.1-rc.2", -1, true},
		{"0.8.1-rc.10", "0.8.1-rc.9", 1, true},
		{"0.8.1-alpha", "0.8.1-alpha.1", -1, true},
		{"0.8.1-1", "0.8.1-alpha", -1, true}, // numeric before alphanumeric
		{"0.8.1+build5", "0.8.1", 0, true},
		// Unparseable sides, notably the development build, compare unknown.
		{"dev", "0.8.2", 0, false},
		{"0.8.1", "", 0, false},
		{"0.8.1", "0.8", 0, false},
		{"0.8.1", "0.8.1.", 0, false},
		{"0.8.1", "0.8.x", 0, false},
		{"0.8.1", "-0.8.2", 0, false},
	}
	for _, tc := range cases {
		got, ok := Compare(tc.current, tc.latest)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("Compare(%q, %q) = %d, %v; want %d, %v", tc.current, tc.latest, got, ok, tc.want, tc.ok)
		}
	}
}

func TestFetch(t *testing.T) {
	var gotUA, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v0.9.0","html_url":"https://github.com/Miku0139oao/MirrPane/releases/tag/v0.9.0","draft":false,"prerelease":false}`))
	}))
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	rel, err := Fetch(context.Background(), client, srv.URL, "MirrPane/0.8.1")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if rel.TagName != "v0.9.0" || rel.HTMLURL == "" || rel.Draft || rel.Prerelease {
		t.Fatalf("unexpected release: %+v", rel)
	}
	if gotUA != "MirrPane/0.8.1" || gotAccept != "application/vnd.github+json" {
		t.Fatalf("headers User-Agent=%q Accept=%q", gotUA, gotAccept)
	}
}

func TestFetchErrors(t *testing.T) {
	client := &http.Client{Timeout: 5 * time.Second}
	for name, handler := range map[string]http.HandlerFunc{
		"http error": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
		"bad json":   func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{`)) },
		"no tag":     func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"tag_name":"  "}`)) },
	} {
		srv := httptest.NewServer(handler)
		if _, err := Fetch(context.Background(), client, srv.URL, "MirrPane/test"); err == nil {
			t.Errorf("%s: Fetch succeeded, want error", name)
		}
		srv.Close()
	}
}

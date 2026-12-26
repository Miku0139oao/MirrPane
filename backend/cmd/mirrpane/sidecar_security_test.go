package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayd"
)

const sidecarTestToken = "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG"

// Sidecar parses api_ready with the receiver's token, keeps it across a
// duplicate line that omits it, ignores malformed values and clears it when
// the launch ends.
func TestAPIReadyTokenLifecycle(t *testing.T) {
	s := NewSidecar(t.TempDir(), nil)
	s.mu.Lock()
	s.gen = 4
	s.mu.Unlock()

	s.handleStartupLine(4, `{"event":"api_ready","port":45678,"token":"`+sidecarTestToken+`"}`)
	s.mu.Lock()
	baseURL, token := s.baseURL, s.token
	s.mu.Unlock()
	if baseURL != "http://127.0.0.1:45678" || token != sidecarTestToken {
		t.Fatalf("after api_ready: baseURL=%q token=%q", baseURL, token)
	}

	// A duplicate handshake without a token (or with a malformed one) must not
	// erase or replace the stored token.
	s.handleStartupLine(4, `{"event":"api_ready","port":45678}`)
	s.handleStartupLine(4, `{"event":"api_ready","port":45678,"token":"bad token\r\n"}`)
	s.handleStartupLine(4, `{"event":"api_ready","port":45678,"token":"short"}`)
	s.mu.Lock()
	token = s.token
	s.mu.Unlock()
	if token != sidecarTestToken {
		t.Fatalf("token changed to %q", token)
	}

	// A line from a stale generation is ignored entirely.
	s.handleStartupLine(3, `{"event":"api_ready","port":9999,"token":"stale-token-0123456789abcdef"}`)
	s.mu.Lock()
	baseURL, token = s.baseURL, s.token
	s.mu.Unlock()
	if baseURL != "http://127.0.0.1:45678" || token != sidecarTestToken {
		t.Fatalf("stale api_ready changed state: baseURL=%q token=%q", baseURL, token)
	}

	// An unexpected exit clears both the endpoint and the token.
	s.handleExit(4, errors.New("exit status 7"))
	s.mu.Lock()
	baseURL, token = s.baseURL, s.token
	s.mu.Unlock()
	if baseURL != "" || token != "" {
		t.Fatalf("exit retained baseURL=%q token=%q", baseURL, token)
	}
}

func TestStopClearsToken(t *testing.T) {
	s := NewSidecar(t.TempDir(), nil)
	s.mu.Lock()
	s.baseURL = "http://127.0.0.1:1"
	s.token = sidecarTestToken
	s.mu.Unlock()
	s.stopLocked()
	s.mu.Lock()
	baseURL, token := s.baseURL, s.token
	s.mu.Unlock()
	if baseURL != "" || token != "" {
		t.Fatalf("stopLocked retained baseURL=%q token=%q", baseURL, token)
	}
}

func TestSidecarSendsBearerTokenOnEveryRequest(t *testing.T) {
	var mu sync.Mutex
	type seen struct {
		auth   string
		ctype  string
		method string
	}
	requests := map[string]seen{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests[r.URL.Path] = seen{auth: r.Header.Get("Authorization"), ctype: r.Header.Get("Content-Type"), method: r.Method}
		mu.Unlock()
		switch r.URL.Path {
		case "/api/state":
			_, _ = w.Write([]byte(`{"status":"idle"}`))
		case "/api/artwork":
			_, _ = w.Write([]byte("\xff\xd8\xffjpeg"))
		case "/api/audio/devices":
			_, _ = w.Write([]byte(`{"selected":"","devices":[],"default":""}`))
		case "/api/pairing/trust":
			_, _ = w.Write([]byte(`{"senders":[{"fingerprint":"sha256:aa","label":"iPhone"}]}`))
		case "/api/quit":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()

	s := NewSidecar(t.TempDir(), nil)
	s.mu.Lock()
	s.baseURL = srv.URL
	s.token = sidecarTestToken
	s.mu.Unlock()

	if _, live := s.tickFor(t.Context(), 0); live {
		t.Fatal("idle state reported live")
	}
	if data, err := s.FetchArtwork(); err != nil || len(data) == 0 {
		t.Fatalf("FetchArtwork = %d bytes, %v", len(data), err)
	}
	muted := true
	if err := s.SetAudio(&muted, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TrustedSenders(); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeTrustedSender("sha256:aa"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAudioDevice("Speakers"); err != nil {
		t.Fatal(err)
	}
	if !requestQuit(srv.URL, s.token) {
		t.Fatal("requestQuit was refused")
	}

	want := map[string]string{
		"/api/state":                http.MethodGet,
		"/api/artwork":              http.MethodGet,
		"/api/audio":                http.MethodPost,
		"/api/disconnect":           http.MethodPost,
		"/api/pairing/trust":        http.MethodGet,
		"/api/pairing/trust/revoke": http.MethodPost,
		"/api/audio/device":         http.MethodPost,
		"/api/quit":                 http.MethodPost,
	}
	mu.Lock()
	defer mu.Unlock()
	for path, method := range want {
		got, ok := requests[path]
		if !ok {
			t.Errorf("%s %s was never requested", method, path)
			continue
		}
		if got.method != method {
			t.Errorf("%s method = %s, want %s", path, got.method, method)
		}
		if got.auth != "Bearer "+sidecarTestToken {
			t.Errorf("%s Authorization = %q, want bearer token", path, got.auth)
		}
		if method == http.MethodPost && got.ctype != "application/json" {
			t.Errorf("POST %s Content-Type = %q, want application/json", path, got.ctype)
		}
	}
}

// A sidecar without a token (fake receivers in lifecycle tests, or a receiver
// that predates tokens) sends no Authorization header rather than an empty one.
func TestSidecarOmitsAuthorizationWithoutToken(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"status":"idle"}`))
	}))
	defer srv.Close()
	s := NewSidecar(t.TempDir(), nil)
	s.mu.Lock()
	s.baseURL = srv.URL
	s.mu.Unlock()
	s.tickFor(t.Context(), 0)
	if auth != "" {
		t.Fatalf("Authorization sent without token: %q", auth)
	}
}

// A wrong token is refused by the real middleware: the sidecar surfaces the
// poll failure instead of showing bogus state.
func TestSidecarPollWithWrongTokenFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer right-token-0123456789abcdef" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"status":"live"}`))
	}))
	defer srv.Close()
	col := &snapshots{}
	s := NewSidecar(t.TempDir(), col.add)
	s.mu.Lock()
	s.baseURL = srv.URL
	s.token = "wrong-token-0123456789abcdef"
	s.lastProgress = time.Now().Add(-time.Minute)
	s.mu.Unlock()
	if _, live := s.tickFor(t.Context(), s.gen); live {
		t.Fatal("401 response was treated as live")
	}
	if last, ok := col.last(); !ok || last.Phase != PhaseFailed || last.State != nil {
		t.Fatalf("401 poll snapshot = %+v ok=%v, want failure without state", last, ok)
	}
	s.mu.Lock()
	s.token = "right-token-0123456789abcdef"
	s.mu.Unlock()
	delay, live := s.tickFor(t.Context(), s.gen)
	if !live || delay != pollInterval {
		t.Fatalf("corrected token: delay=%v live=%v", delay, live)
	}
}

func TestLaunchTokenShapeAndChildEnvironment(t *testing.T) {
	token := mintAPIToken()
	if token == "" || validAPIToken(token) != token {
		t.Fatalf("minted token %q is not in the accepted shape", token)
	}
	if other := mintAPIToken(); other == token {
		t.Fatal("two launches minted the same token")
	}
	if validAPIToken("bad token\r\n") != "" || validAPIToken("short") != "" || validAPIToken("") != "" {
		t.Fatal("malformed token accepted")
	}
	env := withLaunchTokenEnv([]string{"A=1"}, token)
	if len(env) != 2 || env[0] != "A=1" || env[1] != airplayd.APITokenEnv+"="+token {
		t.Fatalf("child env = %v", env)
	}
	if base := withLaunchTokenEnv(nil, token); len(base) == 0 || base[len(base)-1] != airplayd.APITokenEnv+"="+token {
		t.Fatal("nil env did not inherit os.Environ with the token appended")
	}
	if untouched := withLaunchTokenEnv([]string{"A=1"}, ""); len(untouched) != 1 {
		t.Fatalf("empty token changed env: %v", untouched)
	}
}

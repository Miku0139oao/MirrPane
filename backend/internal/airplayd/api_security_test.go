package airplayd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/trust"
)

const securityTestToken = "test-token-0123456789abcdefghijklmnopqrstuvwxyz"

func newAuthedTestAPIHandler(token string, receivers ...receiverControl) http.Handler {
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{
		Name:            "鏡屏",
		Width:           1920,
		Height:          1080,
		MaxFPS:          60,
		DecoderMode:     "auto",
		ColorRange:      "auto",
		ScaleFilter:     "fast",
		AudioBuffer:     "balanced",
		RequireApproval: true,
	}
	var recv receiverControl
	if len(receivers) > 0 {
		recv = receivers[0]
	}
	return apiHandler(info, 7000, cfg, newRuntimeState(), nil, recv, nil, "", nil, nil, nil, nil, nil, apiWithToken(token))
}

func authedLoopbackRequest(method, path, body string) *http.Request {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	req.Host, req.RemoteAddr = "127.0.0.1:54321", "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+securityTestToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func TestAPITokenIsPerProcessRandomLookingAndDeliveredInAPIReady(t *testing.T) {
	token := APIToken()
	if len(token) < 32 || len(token) > 128 {
		t.Fatalf("token length = %d", len(token))
	}
	for _, r := range token {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			t.Fatalf("token has unexpected character %q", r)
		}
	}
	if APIToken() != token {
		t.Fatal("APIToken returned a different value within one process")
	}
	raw, err := json.Marshal(APIReadyEvent(43210))
	if err != nil {
		t.Fatal(err)
	}
	var ev apiReadyEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Event != "api_ready" || ev.Port != 43210 || ev.Token != token {
		t.Fatalf("api_ready event = %+v (%s)", ev, raw)
	}
}

func TestBearerTokenIsRequiredOnEveryAPIRequest(t *testing.T) {
	h := newAuthedTestAPIHandler(securityTestToken)
	missing := authedLoopbackRequest(http.MethodGet, "/api/state", "")
	missing.Header.Del("Authorization")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, missing)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("missing token = %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	for name, mutate := range map[string]func(*http.Request){
		"wrong token":        func(r *http.Request) { r.Header.Set("Authorization", "Bearer wrong-token") },
		"wrong scheme":       func(r *http.Request) { r.Header.Set("Authorization", "Token "+securityTestToken) },
		"no credentials":     func(r *http.Request) { r.Header.Set("Authorization", "Bearer") },
		"empty header":       func(r *http.Request) { r.Header.Set("Authorization", "") },
		"token as suffix":    func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+securityTestToken+"x") },
		"prefix of token":    func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+securityTestToken[:8]) },
		"duplicate auth hdr": func(r *http.Request) { r.Header.Add("Authorization", "Bearer "+securityTestToken) },
	} {
		t.Run("reject/"+name, func(t *testing.T) {
			req := authedLoopbackRequest(http.MethodPost, "/api/disconnect", "")
			req.Header.Del("Authorization")
			mutate(req)
			if name == "duplicate auth hdr" {
				req.Header.Set("Authorization", "Bearer wrong")
				req.Header.Add("Authorization", "Bearer "+securityTestToken)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
		})
	}

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		path := "/api/state"
		if method == http.MethodPost {
			path = "/api/disconnect"
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, authedLoopbackRequest(method, path, ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s with token = %d %q", method, path, rec.Code, rec.Body.String())
		}
	}
	// The lowercase scheme spelling is valid per RFC 6750.
	req := authedLoopbackRequest(http.MethodGet, "/api/state", "")
	req.Header.Set("Authorization", "bearer "+securityTestToken)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("lowercase bearer scheme = %d", rec.Code)
	}
}

func TestAPIRejectsAnyNonEmptyOriginAndCrossSiteFetchMetadata(t *testing.T) {
	h := newAuthedTestAPIHandler(securityTestToken)
	for _, origin := range []string{
		"http://127.0.0.1:8080",
		"http://localhost:3000",
		"http://evil.example",
		"null",
		" ",
	} {
		t.Run("origin/"+origin, func(t *testing.T) {
			req := authedLoopbackRequest(http.MethodGet, "/api/state", "")
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("origin %q status = %d, want 403", origin, rec.Code)
			}
		})
	}
	for _, site := range []string{"cross-site", "same-site", "", "other"} {
		t.Run("site/"+site, func(t *testing.T) {
			req := authedLoopbackRequest(http.MethodGet, "/api/state", "")
			req.Header.Set("Sec-Fetch-Site", site)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("Sec-Fetch-Site %q status = %d, want 403", site, rec.Code)
			}
		})
	}
	for _, site := range []string{"none", "same-origin"} {
		req := authedLoopbackRequest(http.MethodGet, "/api/state", "")
		req.Header.Set("Sec-Fetch-Site", site)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Sec-Fetch-Site %q status = %d, want 200", site, rec.Code)
		}
	}
	// Token check comes before other reasons only after loopback/host/origin;
	// a foreign page never learns whether it guessed the token.
	req := authedLoopbackRequest(http.MethodGet, "/api/state", "")
	req.Header.Del("Authorization")
	req.Header.Set("Origin", "http://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("browser cross-origin without token = %d, want 403", rec.Code)
	}
}

func TestJSONPostEndpointsRequireApplicationJSONContentType(t *testing.T) {
	h := newAuthedTestAPIHandler(securityTestToken)
	body := `{"muted":true,"volume":0.5}`

	for name, contentType := range map[string]string{
		"missing":     "",
		"text/plain":  "text/plain",
		"form":        "application/x-www-form-urlencoded",
		"wrong json":  "application/jsonp",
		"two headers": "application/json",
	} {
		t.Run("reject/"+name, func(t *testing.T) {
			req := authedLoopbackRequest(http.MethodPost, "/api/audio", body)
			if name == "two headers" {
				req.Header.Add("Content-Type", "application/json")
				req.Header.Set("Content-Type", "text/plain")
				req.Header.Add("Content-Type", "application/json")
			} else if contentType == "" {
				req.Header.Del("Content-Type")
			} else {
				req.Header.Set("Content-Type", contentType)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Fatalf("status = %d, want 415 (body=%q)", rec.Code, rec.Body.String())
			}
		})
	}

	for _, contentType := range []string{"application/json", "application/json; charset=utf-8", "Application/JSON"} {
		req := authedLoopbackRequest(http.MethodPost, "/api/audio", body)
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("content-type %q status = %d %q", contentType, rec.Code, rec.Body.String())
		}
	}

	// Empty-body POSTs carry no JSON payload and need no Content-Type.
	for _, path := range []string{"/api/disconnect", "/api/quit", "/api/record/stop", "/api/pairing/trust/reset"} {
		req := authedLoopbackRequest(http.MethodPost, path, "")
		req.Header.Del("Content-Type")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusUnsupportedMediaType || rec.Code == http.StatusUnauthorized {
			t.Fatalf("empty POST %s = %d", path, rec.Code)
		}
	}

	// A chunked body (ContentLength -1) must still declare JSON.
	chunked := authedLoopbackRequest(http.MethodPost, "/api/audio", body)
	chunked.ContentLength = -1
	chunked.Header.Del("Content-Type")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, chunked)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("chunked body without content-type = %d, want 415", rec.Code)
	}

	// Trust revoke also enforces the JSON content type.
	revoke := authedLoopbackRequest(http.MethodPost, "/api/pairing/trust/revoke", `{"fingerprint":"bad"}`)
	revoke.Header.Del("Content-Type")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, revoke)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("revoke without content-type = %d, want 415", rec.Code)
	}
}

func TestAudioEndpointBodyIsBounded(t *testing.T) {
	h := newAuthedTestAPIHandler(securityTestToken)
	big := `{"muted":true}` + strings.Repeat(" ", 5000)
	req := authedLoopbackRequest(http.MethodPost, "/api/audio", big)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized /api/audio = %d %q, want 400", rec.Code, rec.Body.String())
	}
	// Trailing data after the JSON object is no longer silently ignored.
	req = authedLoopbackRequest(http.MethodPost, "/api/audio", `{"muted":true}{"muted":false}`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing /api/audio data = %d", rec.Code)
	}
}

func TestAPIStateExposesAllSanitizedPendingSenders(t *testing.T) {
	first := trust.Fingerprint([]byte("first"))
	second := trust.Fingerprint([]byte("second"))
	control := &trustResetControl{pending: []receiver.PendingSender{
		{Fingerprint: first, Remote: "192.168.1.20", AgeSeconds: 3, Label: "  iPhone\n\u202e" + strings.Repeat("界", 100), Model: "iPhone18,2"},
		{Fingerprint: "bad-fingerprint", Remote: "192.168.1.99", AgeSeconds: 1},
		{Fingerprint: second, Remote: "192.168.1.21\x1b", AgeSeconds: -5, Label: "\x00"},
	}}
	h := newAuthedTestAPIHandler(securityTestToken, control)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, authedLoopbackRequest(http.MethodGet, "/api/state", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("state = %d %q", rec.Code, rec.Body.String())
	}
	var body apiState
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.PendingSender == nil || body.PendingSender.Fingerprint != first {
		t.Fatalf("pendingSender = %+v, want first/newest", body.PendingSender)
	}
	if len(body.PendingSenders) != 2 || body.PendingSenders[0].Fingerprint != first || body.PendingSenders[1].Fingerprint != second {
		t.Fatalf("pendingSenders = %+v", body.PendingSenders)
	}
	got := body.PendingSenders[0]
	if len([]rune(got.Label)) != apiPendingLabelRunes || strings.ContainsAny(got.Label, "\n\u202e") || got.Model != "iPhone18,2" {
		t.Fatalf("label/model not sanitized: %+v", got)
	}
	last := body.PendingSenders[1]
	if last.AgeSeconds != 0 || strings.ContainsAny(last.Remote, "\x1b") || last.Label != "" {
		t.Fatalf("second pending sender not sanitized: %+v", last)
	}
}

func TestTrustListAndRevokeEndpoints(t *testing.T) {
	a := trust.Fingerprint([]byte("sender A"))
	b := trust.Fingerprint([]byte("sender B"))
	firstSeen := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	lastSeen := firstSeen.Add(2 * time.Hour)
	control := &trustResetControl{trusted: []trust.TrustedSender{
		{Fingerprint: a, Label: "  Miku\n的 iPhone\u202e" + strings.Repeat("界", 100), Model: "iPhone18,2", LastRemote: "192.168.1.20", FirstSeen: firstSeen, LastSeen: lastSeen},
		{Fingerprint: "not-a-fingerprint", Label: "dropped"},
		{Fingerprint: b},
	}}
	h := newAuthedTestAPIHandler(securityTestToken, control)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, authedLoopbackRequest(http.MethodGet, "/api/pairing/trust", ""))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("GET trust = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var list struct {
		Senders []struct {
			Fingerprint string `json:"fingerprint"`
			Label       string `json:"label"`
			Model       string `json:"model"`
			LastRemote  string `json:"lastRemote"`
			FirstSeen   string `json:"firstSeen"`
			LastSeen    string `json:"lastSeen"`
		} `json:"senders"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Senders) != 2 || list.Senders[0].Fingerprint != a || list.Senders[1].Fingerprint != b {
		t.Fatalf("trust list = %s", rec.Body.String())
	}
	s := list.Senders[0]
	if len([]rune(s.Label)) != apiPendingLabelRunes || strings.ContainsAny(s.Label, "\n\u202e") ||
		s.Model != "iPhone18,2" || s.LastRemote != "192.168.1.20" ||
		s.FirstSeen != firstSeen.Format(time.RFC3339) || s.LastSeen != lastSeen.Format(time.RFC3339) {
		t.Fatalf("trust entry = %+v", s)
	}
	if bEntry := list.Senders[1]; bEntry.Label != "" || bEntry.FirstSeen != "" || bEntry.LastSeen != "" {
		t.Fatalf("legacy trust entry = %+v", bEntry)
	}

	// Revoke one: the right fingerprint reaches the receiver.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedLoopbackRequest(http.MethodPost, "/api/pairing/trust/revoke", `{"fingerprint":"`+a+`"}`))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"ok":true}` {
		t.Fatalf("revoke = %d %q", rec.Code, rec.Body.String())
	}
	if len(control.revoked) != 1 || control.revoked[0] != a {
		t.Fatalf("revoke calls = %v", control.revoked)
	}
	remaining := 0
	for _, sender := range control.trusted {
		if sender.Fingerprint == a {
			t.Fatal("revoked fingerprint remained in the mock store")
		}
		if sender.Fingerprint == b {
			remaining++
		}
	}
	if remaining != 1 {
		t.Fatalf("revoke removed the wrong identity: %+v", control.trusted)
	}
	// Repeating the revoke is a 404, not a silent success.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedLoopbackRequest(http.MethodPost, "/api/pairing/trust/revoke", `{"fingerprint":"`+a+`"}`))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown revoke = %d, want 404", rec.Code)
	}
	for _, body := range []string{"", "{}", `{"fingerprint":"bad"}`, `{"fingerprint":"` + a + `","extra":true}`, `{"fingerprint":"` + a + `"}{}`} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, authedLoopbackRequest(http.MethodPost, "/api/pairing/trust/revoke", body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad revoke body %q = %d, want 400", body, rec.Code)
		}
	}
	for _, tc := range []struct {
		name    string
		control receiverControl
		want    int
	}{
		{"no receiver", nil, http.StatusInternalServerError},
		{"storage failure", &trustResetControl{revokeErr: receiver.ErrUnknownTrustedSender}, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hh := newAuthedTestAPIHandler(securityTestToken, tc.control)
			if tc.control == nil {
				rec := httptest.NewRecorder()
				hh.ServeHTTP(rec, authedLoopbackRequest(http.MethodGet, "/api/pairing/trust", ""))
				if rec.Code != http.StatusInternalServerError {
					t.Fatalf("list without receiver = %d", rec.Code)
				}
			}
			rec := httptest.NewRecorder()
			hh.ServeHTTP(rec, authedLoopbackRequest(http.MethodPost, "/api/pairing/trust/revoke", `{"fingerprint":"`+a+`"}`))
			if rec.Code != tc.want {
				t.Fatalf("revoke = %d, want %d (%q)", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedLoopbackRequest(http.MethodPost, "/api/pairing/trust", ""))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST trust list = %d, want 405", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedLoopbackRequest(http.MethodGet, "/api/pairing/trust/revoke", ""))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET revoke = %d, want 405", rec.Code)
	}
}

func TestResolveAPITokenPrefersWellFormedSuppliedValue(t *testing.T) {
	supplied := "supplied-token-0123456789abcdefghij"
	if got := resolveAPIToken(supplied); got != supplied {
		t.Fatalf("resolveAPIToken(supplied) = %q", got)
	}
	for _, bad := range []string{"", "short", "bad token", "abc\r\ndef"} {
		got := resolveAPIToken(bad)
		if got == bad || validAPIToken(got) != got || len(got) < 32 {
			t.Fatalf("resolveAPIToken(%q) = %q, want fresh random token", bad, got)
		}
	}
	if a, b := resolveAPIToken(""), resolveAPIToken(""); a == b {
		t.Fatal("random tokens repeated")
	}
}

func TestAPIStateJSONKeysCoverDiagnosticsPendingListAndNestedTypes(t *testing.T) {
	top, nested := APIStateJSONKeys()
	has := func(keys []string, want string) bool {
		for _, k := range keys {
			if k == want {
				return true
			}
		}
		return false
	}
	for _, want := range []string{
		"status", "pendingSender", "pendingSenders", "audioDevice",
		"audioMaxInFlight", "audioDeviceErrors", "audioDeviceReopens",
		"audioDataRx", "audioControlRx", "audioPeerDrops", "audioShortDrops",
		"audioSourceDrops", "audioControlRtpDrops", "nowPlaying", "android", "recording",
	} {
		if !has(top, want) {
			t.Errorf("APIStateJSONKeys() top missing %q", want)
		}
	}
	for _, nestedField := range []string{"pendingSender", "pendingSenders", "nowPlaying", "android", "recording"} {
		if len(nested[nestedField]) == 0 {
			t.Errorf("APIStateJSONKeys() nested keys missing for %q", nestedField)
		}
	}
	for _, key := range []string{"fingerprint", "remote", "ageSeconds", "label", "model"} {
		if !has(nested["pendingSender"], key) {
			t.Errorf("pendingSender nested keys missing %q: %v", key, nested["pendingSender"])
		}
	}
}

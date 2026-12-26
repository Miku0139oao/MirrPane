package airplayd

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
)

// APITokenEnv lets the UI parent hand the launch's bearer token to the
// receiver it spawns. When unset (a standalone receiver or go test), APIToken
// mints a random token itself. Either way the value is per launch, lives only
// in memory, and is never logged.
const APITokenEnv = "MIRRPANE_API_TOKEN"

// APIToken returns the per-process bearer token that guards /api/*. It prefers
// a well-formed token supplied in APITokenEnv (the sidecar mints one per
// launch so both sides agree even before api_ready is extended), otherwise it
// is generated from crypto/rand on first use. The receiver also announces it
// through the api_ready stdout event.
func APIToken() string {
	processAPITokenOnce.Do(func() {
		processAPIToken = resolveAPIToken(os.Getenv(APITokenEnv))
	})
	return processAPIToken
}

// resolveAPIToken prefers a well-formed token supplied by the parent through
// the environment, else mints a random one.
func resolveAPIToken(supplied string) string {
	if env := validAPIToken(supplied); env != "" {
		return env
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		// A security boundary cannot be established without randomness.
		panic("airplayd: crypto/rand: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// validAPIToken accepts only the base64url shape the receiver and sidecar
// generate, so an environment variable or stdout line cannot inject header
// bytes.
func validAPIToken(token string) string {
	if len(token) < 16 || len(token) > 256 {
		return ""
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return ""
		}
	}
	return token
}

var (
	processAPITokenOnce sync.Once
	processAPIToken     string
)

// apiReadyEvent is the machine-readable handshake the receiver writes to
// stdout once the localhost API is listening. The token field is additive;
// older UIs ignore it.
type apiReadyEvent struct {
	Event string `json:"event"`
	Port  int    `json:"port"`
	Token string `json:"token,omitempty"`
}

// APIReadyEvent returns the api_ready handshake for port, carrying the
// per-launch bearer token. The token belongs on the child→parent stdout pipe
// only and must never be logged.
func APIReadyEvent(port int) any {
	return apiReadyEvent{Event: "api_ready", Port: port, Token: APIToken()}
}

// apiTokenOption forces a fixed bearer token on one apiHandler instance. It is
// a test seam: production always uses the per-launch APIToken().
type apiTokenOption struct{ token string }

func apiWithToken(token string) apiTokenOption { return apiTokenOption{token: token} }

// requireLocalHostAndOrigin blocks DNS rebinding, cross-origin browser
// requests and unauthenticated local processes against the localhost UI API.
//
// The native UI is not a web page: it sends no Origin and no Sec-Fetch-Site
// header and always presents the per-launch bearer token. Therefore:
//   - the peer must be loopback and Host must name loopback (DNS rebinding);
//   - any non-empty Origin is rejected, and Sec-Fetch-Site may only be absent,
//     "none" or "same-origin" (browser CSRF);
//   - when a token is configured, Authorization: Bearer <token> is required
//     and compared in constant time;
//   - a request with a body must declare Content-Type: application/json.
//
// The bearer token and JSON content-type checks are active whenever a token is
// configured, which is every production launch (resolveAPIOptions falls back
// to APIToken() outside go test). The live FLV listener (liveLoopbackOnly in
// liveout.go) is deliberately separate and unchanged: OBS and ffmpeg need it
// without a token.
func requireLocalHostAndOrigin(next http.Handler, tokens ...string) http.Handler {
	token := ""
	if len(tokens) > 0 {
		token = tokens[0]
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Origin")
		w.Header().Set("Cache-Control", "no-store")
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		ip := net.ParseIP(host)
		if err != nil || ip == nil || !ip.IsLoopback() {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !isAllowedAPIHost(r.Host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if len(r.Header.Values("Origin")) > 0 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		for _, site := range r.Header.Values("Sec-Fetch-Site") {
			if !allowedFetchSite(site) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		if token != "" {
			// The token is always configured in a real receiver process; the
			// content-type rule rides with it so direct-handler unit tests that
			// predate this contract keep exercising the rest of the API.
			if !validBearerToken(r.Header.Values("Authorization"), token) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="mirrpane"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if requiresJSONBody(r) && !isJSONContentType(r.Header.Values("Content-Type")) {
				http.Error(w, "unsupported media type: use application/json", http.StatusUnsupportedMediaType)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// allowedFetchSite accepts the two Sec-Fetch-Site values a local native client
// or a same-origin fetch can send. Any other value ("cross-site",
// "same-site", an empty header) is rejected.
func allowedFetchSite(site string) bool {
	return strings.EqualFold(site, "none") || strings.EqualFold(site, "same-origin")
}

// validBearerToken reports whether exactly one Authorization header carries
// the expected Bearer token. Both values are hashed first so the constant-time
// compare neither short-circuits on a prefix nor reveals the token length.
func validBearerToken(values []string, want string) bool {
	if len(values) != 1 || want == "" {
		return false
	}
	scheme, rest, ok := strings.Cut(strings.TrimSpace(values[0]), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	candidate := strings.TrimSpace(rest)
	if candidate == "" {
		return false
	}
	sumWant := sha256.Sum256([]byte(want))
	sumGot := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(sumGot[:], sumWant[:]) == 1
}

// requiresJSONBody reports whether a request carries a body whose type must be
// declared. Empty-body POSTs (quit, disconnect, snapshot, reset) carry no
// state-changing payload, so they need no Content-Type. A chunked body reports
// ContentLength -1 and is therefore held to the same rule.
func requiresJSONBody(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		return r.ContentLength != 0
	default:
		return false
	}
}

// isJSONContentType accepts exactly one application/json Content-Type header,
// with parameters such as charset allowed.
func isJSONContentType(values []string) bool {
	if len(values) != 1 {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(values[0])
	return err == nil && strings.EqualFold(mediaType, "application/json")
}

func isAllowedAPIHost(raw string) bool {
	if raw == "" {
		return false
	}
	if strings.Contains(raw, ":") {
		if raw == "[::1]" {
			return true
		}
		host, port, err := net.SplitHostPort(raw)
		if err != nil || !isValidPort(port) {
			return false
		}
		return host == "127.0.0.1" || strings.EqualFold(host, "localhost") || host == "::1"
	}
	return raw == "127.0.0.1" || strings.EqualFold(raw, "localhost")
}

// isAllowedAPIOrigin is kept for the live FLV listener (liveout.go), whose
// browser protection is intentionally unchanged. The /api/* middleware above
// rejects every Origin header instead of allowing a loopback page.
func isAllowedAPIOrigin(origin string) bool {
	// "null" is the opaque origin of sandboxed iframes, data: and file: pages.
	// It is exactly the CSRF vector this check exists to block, so reject it.
	if origin == "null" || origin == "" || strings.ContainsAny(origin, "?#") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || !isValidPort(port) {
		return false
	}
	return host == "127.0.0.1" || strings.EqualFold(host, "localhost")
}

func isValidPort(port string) bool {
	if port == "" {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

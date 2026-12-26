package airplayd

import (
	"net"
	"net/url"
	"strconv"
	"strings"
)

// The live FLV listener (liveout.go) is the only loopback HTTP endpoint left
// in the receiver: OBS and ffmpeg connect to it without a token. Its Host and
// Origin checks keep a web page from embedding the mirrored picture (and a
// DNS-rebinding page from reading it). The stdio control channel does not use these:
// it runs over the child process's private stdin/stdout pipes.
//
// isLoopbackLiveHost reports whether raw (a Host header value) names the
// loopback interface, optionally with a valid port.
func isLoopbackLiveHost(raw string) bool {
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

// isLoopbackLiveOrigin reports whether origin is an http:// loopback origin
// with an explicit port. "null" is the opaque origin of sandboxed iframes,
// data: and file: pages; it is exactly the cross-site vector this check
// exists to block, so it is rejected.
func isLoopbackLiveOrigin(origin string) bool {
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

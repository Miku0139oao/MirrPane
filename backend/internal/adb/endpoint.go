package adb

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var (
	// ErrInvalidEndpoint reports an endpoint that is not a valid host:port
	// address (bad host, missing brackets around an IPv6 literal, control
	// characters, or a leading dash that adb could mistake for an option).
	ErrInvalidEndpoint = errors.New("adb: invalid endpoint")
	// ErrInvalidPort reports an endpoint whose port is not a decimal number in
	// the range 1..65535.
	ErrInvalidPort = errors.New("adb: invalid port")
)

var (
	endpointPortPattern = regexp.MustCompile(`^[0-9]{1,5}$`)
	endpointHostPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,252}$`)
	endpointZonePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// ParseEndpoint validates a wireless/TCP adb endpoint of the form host:port.
// The host may be an IPv4 address, a hostname, or a bracketed IPv6 literal
// with an optional zone such as "[fe80::1%wlan0]:5555". Whitespace, control
// characters and a leading dash anywhere in the endpoint are rejected so the
// value is safe to pass to adb as an argument.
//
// Errors wrap ErrInvalidEndpoint or ErrInvalidPort, so callers can tell a
// malformed address from a bad port when they want to show a specific message.
func ParseEndpoint(address string) (host, port string, err error) {
	raw := address
	if raw == "" || strings.HasPrefix(raw, "-") || hasEndpointUnsafeChars(raw) {
		return "", "", ErrInvalidEndpoint
	}
	host, port, err = net.SplitHostPort(raw)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrInvalidEndpoint, err)
	}
	if !endpointPortPattern.MatchString(port) {
		return "", "", fmt.Errorf("%w: %q", ErrInvalidPort, port)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", "", fmt.Errorf("%w: %q", ErrInvalidPort, port)
	}
	if err := validateEndpointHost(raw, host); err != nil {
		return "", "", err
	}
	return host, port, nil
}

// NormalizeEndpoint validates address with ParseEndpoint and returns the
// canonical host:port form (trimmed, with IPv6 literals bracketed). Hostnames
// and IPv4 literals are preserved as written.
func NormalizeEndpoint(address string) (string, error) {
	host, port, err := ParseEndpoint(address)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(host, port), nil
}

// EndpointHost returns the host portion of an adb endpoint: an IPv4 literal, a
// hostname, or an IPv6 literal (with any %zone) without its brackets. It
// returns "" when address is not a valid host:port endpoint. Endpoint
// selection (for example matching an mDNS connect service to a device) should
// split endpoints with this instead of strings.Cut, which breaks on IPv6.
func EndpointHost(address string) string {
	host, _, err := ParseEndpoint(address)
	if err != nil {
		return ""
	}
	return host
}

// SameEndpointHost reports whether two endpoints name the same host. Hostnames
// compare case-insensitively (ignoring a trailing dot); IP literals compare by
// value so different spellings of the same IPv6 address still match, while
// link-local zones must agree. Malformed endpoints never match.
func SameEndpointHost(a, b string) bool {
	ha, hb := EndpointHost(a), EndpointHost(b)
	if ha == "" || hb == "" {
		return false
	}
	addrA, errA := netip.ParseAddr(ha)
	addrB, errB := netip.ParseAddr(hb)
	if errA == nil || errB == nil {
		return errA == nil && errB == nil && addrA == addrB
	}
	ha = strings.TrimSuffix(ha, ".")
	hb = strings.TrimSuffix(hb, ".")
	return strings.EqualFold(ha, hb)
}

func hasEndpointUnsafeChars(s string) bool {
	for _, r := range s {
		if r == 0 || r == 0x7f || r < 0x20 || unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func validateEndpointHost(raw, host string) error {
	if host == "" {
		return ErrInvalidEndpoint
	}
	bracketed := strings.HasPrefix(raw, "[")
	if bracketed || strings.Contains(host, "%") {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.IsValid() || !addr.Is6() {
			return fmt.Errorf("%w: invalid IPv6 host %q", ErrInvalidEndpoint, host)
		}
		if zone := addr.Zone(); zone != "" && !endpointZonePattern.MatchString(zone) {
			return fmt.Errorf("%w: invalid IPv6 zone %q", ErrInvalidEndpoint, zone)
		}
		return nil
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !addr.IsValid() {
			return ErrInvalidEndpoint
		}
		return nil
	}
	if !endpointHostPattern.MatchString(host) {
		return fmt.Errorf("%w: invalid host %q", ErrInvalidEndpoint, host)
	}
	return nil
}

package adb

import (
	"errors"
	"testing"
)

func TestParseEndpoint(t *testing.T) {
	valid := []struct {
		address string
		host    string
		port    string
		want    string
	}{
		{"192.168.1.7:5555", "192.168.1.7", "5555", "192.168.1.7:5555"},
		{"host.local:37000", "host.local", "37000", "host.local:37000"},
		{"192.168.1.50:1", "192.168.1.50", "1", "192.168.1.50:1"},
		{"192.168.1.50:65535", "192.168.1.50", "65535", "192.168.1.50:65535"},
		{"[fe80::1]:5555", "fe80::1", "5555", "[fe80::1]:5555"},
		{"[fe80::1%wlan0]:5555", "fe80::1%wlan0", "5555", "[fe80::1%wlan0]:5555"},
		{"[2001:db8::1]:37000", "2001:db8::1", "37000", "[2001:db8::1]:37000"},
		{"[::1]:5555", "::1", "5555", "[::1]:5555"},
		{"[::ffff:192.168.1.7]:5555", "::ffff:192.168.1.7", "5555", "[::ffff:192.168.1.7]:5555"},
		{"[fe80::1%eth-0.1_a]:5555", "fe80::1%eth-0.1_a", "5555", "[fe80::1%eth-0.1_a]:5555"},
	}
	for _, tc := range valid {
		host, port, err := ParseEndpoint(tc.address)
		if err != nil {
			t.Errorf("ParseEndpoint(%q) error: %v", tc.address, err)
			continue
		}
		if host != tc.host || port != tc.port {
			t.Errorf("ParseEndpoint(%q) = (%q, %q), want (%q, %q)", tc.address, host, port, tc.host, tc.port)
		}
		got, err := NormalizeEndpoint(tc.address)
		if err != nil || got != tc.want {
			t.Errorf("NormalizeEndpoint(%q) = (%q, %v), want %q", tc.address, got, err, tc.want)
		}
	}

	invalid := []struct {
		address string
		portErr bool
	}{
		{"", false},
		{"   ", false},
		{"192.168.1.7", false},
		{"-h:1", false},
		{"-192.168.1.7:5555", false},
		{"a b:12", false},
		{" 192.168.1.50:5555", false},
		{"192.168.1.50:5555 ", false},
		{"192.168.1.7: 55", false},
		{"192.168.1.7:5555\n", false},
		{"host:1\x00", false},
		{"host:1\x07", false},
		{"h\x00st:1", false},
		{"h\tost:1", false},
		{"host:-1", true},
		{"host:0", true},
		{"host:65536", true},
		{"host:999999", true},
		{"host:", true},
		{"host:+1", true},
		{"host:12a", true},
		{"fe80::1:5555", false},         // unbracketed IPv6 is ambiguous
		{"[fe80::1]", false},            // missing port
		{"[fe80::1%]:5555", false},      // empty zone
		{"[fe80::1%wa n0]:5555", false}, // whitespace in zone
		{"[fe80::1%wlan0]:-1", true},    // bad port
		{"[fe80::1%wlan0]:99999", true}, // bad port
		{"[fe80::1%wlan0]:", true},      // empty port
		{"[-bad]:5555", false},          // not an IPv6 literal
		{"[host]:5555", false},          // bracketed hostname rejected
		{"[192.168.1.7]:5555", false},   // bracketed IPv4 rejected
		{"[fe80::1%wlan0]:5555 extra", false},
		{"[fe80::1%wlan0]:5555,5556", true},
		{":5555", false},
		{"host:5555:1", false},
	}
	for _, tc := range invalid {
		_, _, err := ParseEndpoint(tc.address)
		if err == nil {
			t.Errorf("ParseEndpoint(%q) accepted", tc.address)
			continue
		}
		if tc.portErr && !errors.Is(err, ErrInvalidPort) {
			t.Errorf("ParseEndpoint(%q) error = %v, want ErrInvalidPort", tc.address, err)
		}
		if !tc.portErr && errors.Is(err, ErrInvalidPort) {
			t.Errorf("ParseEndpoint(%q) error = %v, unexpectedly ErrInvalidPort", tc.address, err)
		}
	}
}

func TestEndpointHostAndMatching(t *testing.T) {
	cases := map[string]string{
		"192.168.1.50:5555":    "192.168.1.50",
		"host.local:37000":     "host.local",
		"[fe80::1%wlan0]:5555": "fe80::1%wlan0",
		"[2001:db8::1]:37000":  "2001:db8::1",
		"not an endpoint":      "",
		"fe80::1:5555":         "",
		"":                     "",
	}
	for address, want := range cases {
		if got := EndpointHost(address); got != want {
			t.Errorf("EndpointHost(%q) = %q, want %q", address, got, want)
		}
	}

	if !SameEndpointHost("192.168.1.50:40001", "192.168.1.50:5555") {
		t.Error("same IPv4 host with different ports should match")
	}
	if !SameEndpointHost("Host.Local:1", "host.local.:2") {
		t.Error("hostnames should compare case-insensitively and ignore a trailing dot")
	}
	if !SameEndpointHost("[fe80::1%wlan0]:40001", "[fe80:0:0:0::1%wlan0]:5555") {
		t.Error("equivalent IPv6 spellings should match")
	}
	if SameEndpointHost("[fe80::1%wlan0]:40001", "[fe80::1%eth0]:5555") {
		t.Error("link-local addresses with different zones must not match")
	}
	if SameEndpointHost("192.168.1.50:5555", "192.168.1.51:5555") {
		t.Error("different hosts must not match")
	}
	if SameEndpointHost("not an endpoint", "not an endpoint") {
		t.Error("malformed endpoints must not match")
	}
}

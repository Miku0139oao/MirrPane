package protocol

import (
	"net"
	"reflect"
	"strings"
	"testing"
)

func TestNormalizeInterfaceSelector(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "", true},
		{"   ", "", true},
		{"12", "12", true},
		{" 7 ", "7", true},
		{"2147483647", "2147483647", true},
		{"192.168.1.20", "192.168.1.20", true},
		{" 192.168.1.20 ", "192.168.1.20", true},
		{"0", "", false},
		{"012", "", false},
		{"+12", "", false},
		{"-1", "", false},
		{"2147483648", "", false},
		{"99999999999999999999", "", false},
		{"12.0", "", false},
		{"1e3", "", false},
		{"wifi", "", false},
		{"Wi-Fi", "", false},
		{"fe80::1", "", false},
		{"::1", "", false},
		{"192.168.1.999", "", false},
		{"192.168.1.20%12", "", false},
		{"192.168.1.20 extra", "", false},
		{"192.168.1.20\x00", "", false},
	} {
		t.Run(tc.in, func(t *testing.T) {
			got, err := NormalizeInterfaceSelector(tc.in)
			if tc.ok && err != nil {
				t.Fatalf("NormalizeInterfaceSelector(%q) error: %v", tc.in, err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("NormalizeInterfaceSelector(%q) = %q, want error", tc.in, got)
			}
			if got != tc.want {
				t.Fatalf("NormalizeInterfaceSelector(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func noRoute(net.IP) (int, bool) { return 0, false }
func noProbe() net.IP            { return nil }

func testLANCandidate(index int, name string, flags net.Flags, gateway bool, metric uint32, addrs ...string) lanCandidate {
	c := lanCandidate{
		iface: net.Interface{
			Index:        index,
			Name:         name,
			Flags:        flags,
			HardwareAddr: net.HardwareAddr{0, 1, 2, 3, 4, 5},
		},
		gateway: gateway,
		metric:  metric,
	}
	for _, a := range addrs {
		c.ips = append(c.ips, net.ParseIP(a))
	}
	return c
}

func TestResolveLANFromAutoSelection(t *testing.T) {
	lanFlags := net.FlagUp | net.FlagBroadcast | net.FlagMulticast
	// A Hyper-V external bridge without the "virtual" name and a Wi-Fi adapter
	// with a lower metric: the lower metric wins.
	wifi := testLANCandidate(7, "Wi-Fi", lanFlags, true, 20, "192.168.1.20")
	eth := testLANCandidate(12, "vEthernet (Ext)", lanFlags, true, 5, "192.168.1.50")
	ts := testLANCandidate(15, "Tailscale", net.FlagUp|net.FlagMulticast|net.FlagPointToPoint, false, 1, "100.64.1.2")
	cands := []lanCandidate{ts, wifi, eth}
	iface, ips, err := resolveLANFrom(cands, "", noRoute, noProbe)
	if err != nil {
		t.Fatal(err)
	}
	if iface.Index != 12 || len(ips) != 1 || !ips[0].Equal(net.ParseIP("192.168.1.50")) {
		t.Fatalf("auto chose %q (index %d) %v, want the lower-metric gateway adapter", iface.Name, iface.Index, ips)
	}

	// Without a gateway adapter the injected route lookup / UDP probe decides.
	routeIdx := func(net.IP) (int, bool) { return 7, true }
	iface, ips, err = resolveLANFrom([]lanCandidate{ts, wifi}, "", noRoute, noProbe)
	if err != nil || iface.Index != 7 || len(ips) != 1 {
		t.Fatalf("fallback ranking chose %q (index %d) %v, err=%v; want Wi-Fi", iface.Name, iface.Index, ips, err)
	}
	iface, _, err = resolveLANFrom([]lanCandidate{ts, wifi}, "", routeIdx, noProbe)
	if err != nil {
		t.Fatal(err)
	}
	if iface.Index != 7 {
		t.Fatalf("route lookup chose index %d, want 7", iface.Index)
	}
	// The probe resolves an address to its adapter even when the adapter name
	// is a VPN name, as long as the address passes the automatic heuristic.
	tunPublic := testLANCandidate(30, "TAP Adapter", net.FlagUp|net.FlagBroadcast|net.FlagMulticast, false, 1, "10.20.30.40")
	probe := func() net.IP { return net.ParseIP("10.20.30.40") }
	iface, _, err = resolveLANFrom([]lanCandidate{ts, tunPublic}, "", noRoute, probe)
	if err != nil {
		t.Fatal(err)
	}
	if iface.Index != 30 {
		t.Fatalf("probe chose index %d, want 30", iface.Index)
	}

	// No candidate at all is an error, not a zero interface.
	if _, _, err := resolveLANFrom(nil, "", noRoute, noProbe); err == nil || !strings.Contains(err.Error(), "no multicast-capable LAN interface") {
		t.Fatalf("empty candidates error = %v", err)
	}
}

func TestResolveLANFromPinnedInterface(t *testing.T) {
	lanFlags := net.FlagUp | net.FlagBroadcast | net.FlagMulticast
	wifi := testLANCandidate(7, "Wi-Fi", lanFlags, true, 20, "192.168.1.20", "10.0.0.7")
	ts := testLANCandidate(15, "Tailscale", net.FlagUp|net.FlagMulticast|net.FlagPointToPoint, false, 1, "100.64.1.2", "fd7a:115c:a1e0::2")
	down := testLANCandidate(20, "Ethernet 2", net.FlagBroadcast|net.FlagMulticast, false, 1, "10.0.0.5")
	noMulticast := testLANCandidate(21, "Bad", net.FlagUp|net.FlagBroadcast, false, 1, "10.0.0.6")
	loopback := testLANCandidate(22, "Loopback", net.FlagUp|net.FlagLoopback|net.FlagMulticast, false, 1, "127.0.0.1")
	linkLocalOnly := testLANCandidate(23, "LL", net.FlagUp|net.FlagBroadcast|net.FlagMulticast, false, 1, "169.254.3.4")
	cands := []lanCandidate{wifi, ts, down, noMulticast, loopback, linkLocalOnly}

	t.Run("by index picks the pinned adapter", func(t *testing.T) {
		iface, ips, err := resolveLANFrom(cands, "15", noRoute, noProbe)
		if err != nil {
			t.Fatal(err)
		}
		if iface.Index != 15 || iface.Name != "Tailscale" {
			t.Fatalf("chose %q (index %d), want Tailscale (15)", iface.Name, iface.Index)
		}
		want := []net.IP{net.ParseIP("100.64.1.2").To4()}
		if len(ips) != 1 || !ips[0].Equal(want[0]) {
			t.Fatalf("addresses = %v, want %v (IPv6 and non-global addresses excluded)", ips, want)
		}
	})

	t.Run("by address puts the pinned address first", func(t *testing.T) {
		iface, ips, err := resolveLANFrom(cands, "10.0.0.7", noRoute, noProbe)
		if err != nil {
			t.Fatal(err)
		}
		if iface.Index != 7 || len(ips) != 2 {
			t.Fatalf("chose %q (index %d) %v", iface.Name, iface.Index, ips)
		}
		if !ips[0].Equal(net.ParseIP("10.0.0.7")) || !ips[1].Equal(net.ParseIP("192.168.1.20")) {
			t.Fatalf("addresses = %v, want the pinned address first", ips)
		}
	})

	t.Run("errors", func(t *testing.T) {
		for _, tc := range []struct {
			selector string
			want     string
		}{
			{"20", "is down"},
			{"21", "does not support multicast"},
			{"22", "loopback"},
			{"23", "no usable IPv4"},
			{"99", "not found"},
			{"10.9.9.9", "no interface has the broadcast address"},
			{"fe80::1", "interface selector"},
			{"wifi", "interface selector"},
			{"0", "interface selector"},
		} {
			_, _, err := resolveLANFrom(cands, tc.selector, noRoute, noProbe)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("selector %q error = %v, want substring %q", tc.selector, err, tc.want)
			}
		}
	})

	// A pinned selector ignores the automatic heuristics: an adapter whose
	// name looks virtual or whose address is in a CGNAT range is honored.
	t.Run("explicit pin overrides automatic heuristics", func(t *testing.T) {
		onlyTS := []lanCandidate{ts}
		if _, _, err := resolveLANFrom(onlyTS, "", noRoute, noProbe); err == nil {
			t.Fatal("automatic selection accepted a CGNAT/virtual adapter")
		}
		iface, ips, err := resolveLANFrom(onlyTS, "100.64.1.2", noRoute, noProbe)
		if err != nil || iface.Index != 15 || !ips[0].Equal(net.ParseIP("100.64.1.2")) {
			t.Fatalf("pinned CGNAT adapter: %q (index %d) %v, err=%v", iface.Name, iface.Index, ips, err)
		}
	})
}

func TestUsableIPv6From(t *testing.T) {
	in := []net.IP{
		net.ParseIP("fe80::1"),
		net.ParseIP("2001:db8::20"),
		net.ParseIP("::1"),
		net.ParseIP("fd00::1"),
		net.ParseIP("2001:db8::20"),
		net.ParseIP("::ffff:192.168.1.20"),
		net.ParseIP("192.168.1.20"),
		nil,
	}
	got := usableIPv6From(in)
	var texts []string
	for _, ip := range got {
		texts = append(texts, ip.String())
	}
	want := []string{"2001:db8::20", "fd00::1"}
	if !reflect.DeepEqual(texts, want) {
		t.Fatalf("usableIPv6From = %v, want %v", texts, want)
	}
}

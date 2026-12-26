package protocol

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
)

// NormalizeInterfaceSelector validates a broadcast-interface selector for the
// config file and the mDNS advertiser. Accepted forms are:
//
//   - "" — automatic selection of the best LAN adapter
//   - a positive decimal interface index ("12"), as shown by the OS
//   - an IPv4 address assigned to the adapter ("192.168.1.20")
//
// The result is canonical: trimmed, a decimal without leading zeros, or a
// dotted IPv4 address without a zone or whitespace.
func NormalizeInterfaceSelector(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) == -1 {
		if len(s) > 1 && s[0] == '0' {
			return "", fmt.Errorf("invalid interface selector %q: interface index has leading zeros", s)
		}
		idx, err := strconv.ParseUint(s, 10, 31)
		if err != nil || idx == 0 {
			return "", fmt.Errorf("invalid interface selector %q: interface index is out of range", s)
		}
		return strconv.FormatUint(idx, 10), nil
	}
	if strings.ContainsAny(s, "% \t\r\n\x00") {
		return "", fmt.Errorf("invalid interface selector %q: want an interface index or IPv4 address", s)
	}
	ip := net.ParseIP(s)
	if ip == nil || ip.To4() == nil {
		return "", fmt.Errorf("invalid interface selector %q: want an interface index or IPv4 address", s)
	}
	return ip.To4().String(), nil
}

// pinnedUsableIPv4 reports whether ip can be advertised when its interface was
// pinned explicitly. Automatic selection also rejects CGNAT and benchmarking
// ranges that VPN adapters use; an explicit pin keeps those usable so a user on
// a mesh VPN can deliberately advertise on that adapter.
func pinnedUsableIPv4(ip net.IP) bool {
	v4 := ip.To4()
	return v4 != nil && v4.IsGlobalUnicast() && !v4.IsLoopback() && !v4.IsLinkLocalUnicast()
}

// pinnedInterfaceIPs returns the IPv4 addresses a pinned adapter may
// advertise, or a reason why the adapter cannot be used.
func pinnedInterfaceIPs(c *lanCandidate) ([]net.IP, string) {
	if c.iface.Flags&net.FlagUp == 0 {
		return nil, "is down"
	}
	if c.iface.Flags&net.FlagLoopback != 0 {
		return nil, "is a loopback interface"
	}
	if c.iface.Flags&net.FlagMulticast == 0 {
		return nil, "does not support multicast"
	}
	var ips []net.IP
	for _, ip := range c.ips {
		if pinnedUsableIPv4(ip) {
			ips = append(ips, append(net.IP(nil), ip.To4()...))
		}
	}
	if len(ips) == 0 {
		return nil, "has no usable IPv4 address"
	}
	return ips, ""
}

// resolveLANFrom resolves the advertising interface from one adapter snapshot.
//
// For an explicit selector the adapter must exist, be up, support multicast and
// carry a usable IPv4 address; adapter-name heuristics and the default route
// are deliberately ignored so the user's choice wins. When the selector is an
// IPv4 address, that address is returned first.
func resolveLANFrom(cands []lanCandidate, selector string, routeIndex func(net.IP) (int, bool), probeLocal func() net.IP) (net.Interface, []net.IP, error) {
	norm, err := NormalizeInterfaceSelector(selector)
	if err != nil {
		return net.Interface{}, nil, err
	}
	if norm == "" {
		iface, ips, ok := selectLANWith(cands, routeIndex, probeLocal)
		if !ok {
			return net.Interface{}, nil, errors.New("no multicast-capable LAN interface with a usable IPv4 address")
		}
		return iface, ips, nil
	}
	if idx, err := strconv.Atoi(norm); err == nil {
		for i := range cands {
			c := &cands[i]
			if c.iface.Index != idx {
				continue
			}
			ips, reason := pinnedInterfaceIPs(c)
			if reason != "" {
				return net.Interface{}, nil, fmt.Errorf("broadcast interface %d (%s) %s", idx, c.iface.Name, reason)
			}
			return c.iface, ips, nil
		}
		return net.Interface{}, nil, fmt.Errorf("broadcast interface %d not found", idx)
	}
	want := net.ParseIP(norm).To4()
	for i := range cands {
		c := &cands[i]
		matched := false
		for _, ip := range c.ips {
			if v4 := ip.To4(); v4 != nil && v4.Equal(want) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		ips, reason := pinnedInterfaceIPs(c)
		if reason != "" {
			return net.Interface{}, nil, fmt.Errorf("broadcast interface %s (%s) %s", want, c.iface.Name, reason)
		}
		for j, ip := range ips {
			if ip.Equal(want) {
				ips[0], ips[j] = ips[j], ips[0]
				break
			}
		}
		return c.iface, ips, nil
	}
	return net.Interface{}, nil, fmt.Errorf("no interface has the broadcast address %s", want)
}

// ResolveLANInterface returns the interface and IPv4 addresses chosen for mDNS
// advertising and the LAN address shown in the UI. selector is "" for
// automatic selection, an interface index, or an IPv4 address on the adapter
// (see NormalizeInterfaceSelector). Unlike the automatic path, an explicit
// selector accepts any global-unicast IPv4 address on the adapter, including
// CGNAT ranges used by mesh VPNs, and ignores adapter-name heuristics.
func ResolveLANInterface(selector string) (net.Interface, []net.IP, error) {
	return resolveLANFrom(lanCandidates(), selector, defaultRouteIndex, udpProbeLocalIPv4)
}

// LocalIPv4For is LocalIPv4 with an explicit interface selector. With an empty
// selector it behaves like LocalIPv4; otherwise it returns the pinned address
// first (the exact IPv4 address when one was selected).
func LocalIPv4For(selector string) (string, error) {
	norm, err := NormalizeInterfaceSelector(selector)
	if err != nil {
		return "", err
	}
	_, ips, err := resolveLANFrom(lanCandidates(), norm, defaultRouteIndex, udpProbeLocalIPv4)
	if err != nil {
		return "", err
	}
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil {
			if norm == "" && !isUsableIPv4(v4) {
				continue
			}
			return v4.String(), nil
		}
	}
	return "", errors.New("LAN interface has no usable IPv4 address")
}

// UsableIPv6 returns the global-unicast IPv6 addresses assigned to iface,
// sorted and deduplicated. Link-local addresses are excluded: they cannot be
// reached without a zone identifier and are not an address a sender should use.
func UsableIPv6(iface net.Interface) []net.IP {
	return usableIPv6From(addresses(&iface))
}

func usableIPv6From(addrs []net.IP) []net.IP {
	var out []net.IP
	seen := make(map[string]bool)
	for _, ip := range addrs {
		if ip == nil || ip.To4() != nil || !ip.IsGlobalUnicast() || ip.IsLinkLocalUnicast() {
			continue
		}
		s := ip.String()
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, ip)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// udpProbeLocalIPv4 resolves the route to 1.1.1.1 with a UDP "connect" without
// sending a packet; the local address names the adapter that owns the route.
func udpProbeLocalIPv4() net.IP {
	conn, err := net.Dial("udp4", "1.1.1.1:53")
	if err != nil {
		return nil
	}
	defer conn.Close()
	local, _ := conn.LocalAddr().(*net.UDPAddr)
	if local == nil {
		return nil
	}
	return local.IP
}

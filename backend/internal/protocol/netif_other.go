//go:build !windows

package protocol

import "net"

// defaultRouteIndex reports the adapter holding the default route. On non-Windows
// platforms it is answered by the UDP probe in selectLAN instead.
func defaultRouteIndex(dst net.IP) (int, bool) { return 0, false }

// lanCandidates lists every interface with its IPv4 addresses. Other platforms
// have no GetAdaptersAddresses equivalent here, so this is the plain net API.
func lanCandidates() []lanCandidate {
	all, err := net.Interfaces()
	if err != nil {
		return nil
	}
	out := make([]lanCandidate, 0, len(all))
	for i := range all {
		var ips []net.IP
		for _, ip := range addresses(&all[i]) {
			if ip.To4() != nil {
				ips = append(ips, ip)
			}
		}
		out = append(out, lanCandidate{iface: all[i], ips: ips})
	}
	return out
}

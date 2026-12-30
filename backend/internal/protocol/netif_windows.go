//go:build windows

package protocol

import (
	"encoding/binary"
	"net"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	iphlpapi             = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetBestInterface = iphlpapi.NewProc("GetBestInterface")
)

// defaultRouteIndex asks the Windows routing table which adapter would carry
// traffic to dst. No packet is sent and no interface name is guessed, so bridged
// Hyper-V switches, renamed adapters and localised Windows all work.
//
// DWORD GetBestInterface(IPAddr dwDestAddr, PDWORD pdwBestIfIndex) — IPAddr is a
// 32-bit address in network byte order.
func defaultRouteIndex(dst net.IP) (int, bool) {
	v4 := dst.To4()
	if v4 == nil {
		return 0, false
	}
	// IPAddr stores the network-order bytes in a native Windows ULONG.
	// Using BigEndian.Uint32 reverses non-palindromic addresses on Windows.
	dest := binary.NativeEndian.Uint32(v4)
	var idx uint32
	ret, _, _ := procGetBestInterface.Call(
		uintptr(dest),
		uintptr(unsafe.Pointer(&idx)),
	)
	if ret != 0 || idx == 0 {
		return 0, false
	}
	return int(idx), true
}

// lanCandidates enumerates every adapter in one GetAdaptersAddresses call.
// net.Interfaces, net.InterfaceByIndex and Interface.Addrs each make their own
// call, and Go's 15 KiB initial buffer overflows on machines with many adapters
// (retrying with the grown size), so selecting a LAN adapter used to take tens
// of milliseconds per lookup. One snapshot with a 64 KiB buffer answers all of
// it, including the gateway, metric and IPv4 addresses the selection needs.
func lanCandidates() []lanCandidate {
	size := uint32(64 << 10)
	for range 4 {
		if size == 0 || size > 1<<20 {
			return nil
		}
		buffer := make([]byte, size)
		head := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buffer[0]))
		err := windows.GetAdaptersAddresses(windows.AF_INET, windows.GAA_FLAG_INCLUDE_GATEWAYS, 0, head, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err != nil {
			return nil
		}
		var out []lanCandidate
		for adapter := head; adapter != nil; adapter = adapter.Next {
			c := lanCandidate{
				iface:   adapterInterface(adapter),
				gateway: physicalGatewayAdapter(adapter),
				metric:  adapter.Ipv4Metric,
			}
			for ua := adapter.FirstUnicastAddress; ua != nil; ua = ua.Next {
				if ip := ua.Address.IP(); ip != nil && ip.To4() != nil {
					c.ips = append(c.ips, net.IP(append([]byte(nil), ip.To4()...)))
				}
			}
			out = append(out, c)
		}
		runtime.KeepAlive(buffer)
		return out
	}
	return nil
}

// adapterInterface builds the net.Interface Go's net package would report for
// the same adapter (flags are inferred from the media type the same way).
func adapterInterface(adapter *windows.IpAdapterAddresses) net.Interface {
	index := adapter.IfIndex
	if index == 0 {
		index = adapter.Ipv6IfIndex
	}
	iface := net.Interface{
		Index: int(index),
		Name:  windows.UTF16PtrToString(adapter.FriendlyName),
		MTU:   int(adapter.Mtu),
	}
	if adapter.Mtu == 0xffffffff {
		iface.MTU = -1
	}
	if adapter.OperStatus == windows.IfOperStatusUp {
		iface.Flags |= net.FlagUp | net.FlagRunning
	}
	switch adapter.IfType {
	case windows.IF_TYPE_ETHERNET_CSMACD, windows.IF_TYPE_ISO88025_TOKENRING, windows.IF_TYPE_IEEE80211, windows.IF_TYPE_IEEE1394:
		iface.Flags |= net.FlagBroadcast | net.FlagMulticast
	case windows.IF_TYPE_PPP, windows.IF_TYPE_TUNNEL:
		iface.Flags |= net.FlagPointToPoint | net.FlagMulticast
	case windows.IF_TYPE_SOFTWARE_LOOPBACK:
		iface.Flags |= net.FlagLoopback | net.FlagMulticast
	case windows.IF_TYPE_ATM:
		iface.Flags |= net.FlagBroadcast | net.FlagPointToPoint | net.FlagMulticast
	}
	if n := adapter.PhysicalAddressLength; n > 0 && n <= uint32(len(adapter.PhysicalAddress)) {
		iface.HardwareAddr = append(net.HardwareAddr(nil), adapter.PhysicalAddress[:n]...)
	}
	return iface
}

func physicalGatewayAdapter(adapter *windows.IpAdapterAddresses) bool {
	if adapter.OperStatus != windows.IfOperStatusUp || adapter.PhysicalAddressLength < 6 {
		return false
	}
	if adapter.IfType != windows.IF_TYPE_ETHERNET_CSMACD && adapter.IfType != windows.IF_TYPE_IEEE80211 {
		return false
	}
	if virtualInterfaceName(windows.UTF16PtrToString(adapter.Description)) {
		return false
	}
	for gateway := adapter.FirstGatewayAddress; gateway != nil; gateway = gateway.Next {
		if isUsableIPv4(gateway.Address.IP()) {
			return true
		}
	}
	return false
}

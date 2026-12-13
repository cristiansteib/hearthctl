//go:build linux

package ddns

import (
	"net/netip"

	"github.com/vishvananda/netlink"
)

// interfaceAddrs returns the interface's usable global IPv6 addresses, best
// first (see selectIPv6).
func interfaceAddrs(name string) ([]netip.Addr, error) {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return nil, err
	}
	as, err := netlink.AddrList(link, netlink.FAMILY_V6)
	if err != nil {
		return nil, err
	}
	cands := make([]v6Addr, 0, len(as))
	for _, a := range as {
		if a.IPNet == nil {
			continue
		}
		ip, ok := netip.AddrFromSlice(a.IP)
		if !ok {
			continue
		}
		cands = append(cands, v6Addr{Addr: ip.Unmap(), Flags: a.Flags, Scope: a.Scope, PreferredLft: lifetimeFromKernel(a.PreferedLft)})
	}
	return selectIPv6(cands), nil
}

// lifetimeFromKernel converts netlink's int (the kernel's uint32, where
// 0xFFFFFFFF means "forever") to int64 without sign-wrapping on 32-bit ints.
func lifetimeFromKernel(v int) int64 { return int64(uint32(v)) }

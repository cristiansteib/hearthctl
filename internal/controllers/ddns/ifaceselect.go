package ddns

import (
	"net/netip"
	"sort"
)

// Linux IFA_F_* address flags and RT_SCOPE_UNIVERSE, duplicated here so the
// selection logic is portable and unit-testable.
const (
	ifaFTemporary  = 0x01
	ifaFDADFailed  = 0x08
	ifaFDeprecated = 0x20
	ifaFTentative  = 0x40

	scopeUniverse = 0
)

// v6Addr is one interface IPv6 address with its kernel attributes.
type v6Addr struct {
	Addr         netip.Addr
	Flags        int
	Scope        int
	PreferredLft int64 // seconds; 0xFFFFFFFF = forever
}

// selectIPv6 drops temporary (privacy), deprecated, tentative and DAD-failed
// addresses plus anything not global scope, then orders the rest by longest
// preferred lifetime (stable, manage-temp-addr base addresses are typically
// "forever"; SLAAC stable-privacy ones last as long as the prefix). Ties keep
// kernel order.
func selectIPv6(in []v6Addr) []netip.Addr {
	const bad = ifaFTemporary | ifaFDeprecated | ifaFTentative | ifaFDADFailed
	var keep []v6Addr
	for _, a := range in {
		if !a.Addr.Is6() || a.Flags&bad != 0 || a.Scope != scopeUniverse {
			continue
		}
		keep = append(keep, a)
	}
	sort.SliceStable(keep, func(i, j int) bool { return keep[i].PreferredLft > keep[j].PreferredLft })
	out := make([]netip.Addr, len(keep))
	for i, a := range keep {
		out[i] = a.Addr
	}
	return out
}

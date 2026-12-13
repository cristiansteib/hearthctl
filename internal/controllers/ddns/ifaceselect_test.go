package ddns

import (
	"net/netip"
	"testing"
)

func TestSelectIPv6(t *testing.T) {
	a := func(s string, flags, scope int, lft int64) v6Addr {
		return v6Addr{Addr: netip.MustParseAddr(s), Flags: flags, Scope: scope, PreferredLft: lft}
	}
	const forever = 0xFFFFFFFF
	in := []v6Addr{
		a("2001:db8::a", ifaFTemporary, 0, 80000),
		a("2001:db8::b", 0, 0, 3600),
		a("2001:db8::c", ifaFDeprecated, 0, 0),
		a("2001:db8::d", ifaFTentative, 0, forever),
		a("2001:db8::e", ifaFDADFailed, 0, forever),
		a("fe80::1", 0, 253, forever),
		a("2001:db8::f", 0, 0, forever),
		a("2001:db8::10", 0, 0, 7200),
	}
	got := selectIPv6(in)
	want := []string{"2001:db8::f", "2001:db8::10", "2001:db8::b"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	if len(selectIPv6([]v6Addr{a("2001:db8::a", ifaFTemporary, 0, 1)})) != 0 {
		t.Fatal("temporary-only must yield nothing")
	}
}

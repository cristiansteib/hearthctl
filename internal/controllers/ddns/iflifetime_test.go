//go:build linux

package ddns

import "testing"

func TestLifetimeFromKernel(t *testing.T) {
	cases := []struct {
		in   int
		want int64
	}{{0, 0}, {300, 300}, {-1, 0xFFFFFFFF}, {int(int32(-2)), 0xFFFFFFFE}}
	for _, c := range cases {
		if got := lifetimeFromKernel(c.in); got != c.want {
			t.Errorf("lifetimeFromKernel(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

// Package netlinksrc provides a runtime.Source that fires on local network
// changes (address and route add/remove: DHCP renew, PPP up, link flap).
// It cannot see a WAN change on an upstream router; periodic resync covers that.
package netlinksrc

import (
	"time"

	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// DefaultDebounce coalesces bursts of netlink messages into one request.
const DefaultDebounce = 3 * time.Second

// New returns a source emitting {Key: runtime.DefaultKey, Reason: "netlink"}
// at most once per quiet period of debounce (<= 0 means DefaultDebounce).
// On non-Linux systems it is a no-op that blocks until cancelled.
func New(debounce time.Duration) runtime.Source {
	if debounce <= 0 {
		debounce = DefaultDebounce
	}
	return &source{debounce: debounce}
}

type source struct {
	debounce time.Duration
}

func (*source) Name() string { return "netlink" }

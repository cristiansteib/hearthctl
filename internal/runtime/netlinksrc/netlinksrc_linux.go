//go:build linux

package netlinksrc

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/vishvananda/netlink"

	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// Start subscribes to address and route updates. If either subscription
// ends (its channel closes after a receive error) Start returns an error so
// the manager restarts it with backoff.
func (s *source) Start(ctx context.Context, enqueue func(runtime.Request)) error {
	done := make(chan struct{})
	addrs := make(chan netlink.AddrUpdate, 64)
	routes := make(chan netlink.RouteUpdate, 64)

	var errMu sync.Mutex
	var lastErr error
	onErr := func(err error) {
		errMu.Lock()
		lastErr = err
		errMu.Unlock()
	}
	cleanup := func() {
		close(done)
		// The library's reader goroutines block on send; drain until they
		// close the channels so they can exit.
		go func() {
			for range addrs {
			}
		}()
		go func() {
			for range routes {
			}
		}()
	}

	if err := netlink.AddrSubscribeWithOptions(addrs, done, netlink.AddrSubscribeOptions{ErrorCallback: onErr}); err != nil {
		close(done)
		return fmt.Errorf("netlink addr subscribe: %w", err)
	}
	if err := netlink.RouteSubscribeWithOptions(routes, done, netlink.RouteSubscribeOptions{ErrorCallback: onErr}); err != nil {
		cleanup()
		return fmt.Errorf("netlink route subscribe: %w", err)
	}
	defer cleanup()

	timer := time.NewTimer(s.debounce)
	timer.Stop()
	defer timer.Stop()
	closed := func(what string) error {
		errMu.Lock()
		defer errMu.Unlock()
		if lastErr != nil {
			return fmt.Errorf("netlink %s subscription closed: %w", what, lastErr)
		}
		return errors.New("netlink " + what + " subscription closed")
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-addrs:
			if !ok {
				return closed("addr")
			}
			timer.Reset(s.debounce)
		case _, ok := <-routes:
			if !ok {
				return closed("route")
			}
			timer.Reset(s.debounce)
		case <-timer.C:
			enqueue(runtime.Request{Key: runtime.DefaultKey, Reason: "netlink"})
		}
	}
}

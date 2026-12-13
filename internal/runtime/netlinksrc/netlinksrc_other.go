//go:build !linux

package netlinksrc

import (
	"context"

	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// Start is a no-op on non-Linux systems: it blocks until ctx is cancelled.
func (*source) Start(ctx context.Context, _ func(runtime.Request)) error {
	<-ctx.Done()
	return nil
}

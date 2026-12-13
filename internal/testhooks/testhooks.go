// Package testhooks gates overrides that exist only for tests, such as the
// hidden environment variables pointing hearthctl at fake GitHub and
// Cloudflare APIs. Release builds ignore them: they are honoured only in
// binaries linked with
//
//	-ldflags "-X github.com/cristiansteib/hearthctl/internal/testhooks.enabled=1"
//
// (test/e2e/run.sh does this) and in `go test` binaries.
package testhooks

import (
	"os"
	"testing"
)

// enabled is set to "1" at link time by the e2e build.
var enabled string

// Enabled reports whether test-only overrides are honoured.
func Enabled() bool { return enabled == "1" || testing.Testing() }

// Getenv is os.Getenv(k) when test hooks are enabled and "" otherwise.
func Getenv(k string) string {
	if !Enabled() {
		return ""
	}
	return os.Getenv(k)
}

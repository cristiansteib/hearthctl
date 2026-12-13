// Package cfzones lists the Cloudflare zones the stored token can read, for
// the CLI and the TUI: through the daemon (which owns the credentials) when
// it is reachable, otherwise directly with the locally readable token.
package cfzones

import (
	"context"
	"errors"
	"strings"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/providers/cloudflare"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Lookup says where to look.
type Lookup struct {
	// Daemon is asked first when set. If it answers unavailable and Store is
	// set, the lookup falls back to Store.
	Daemon api.ZoneLister
	// Store holds the token for the direct lookup; nil means none is possible
	// (the daemon is down and this user cannot read the credentials).
	Store secrets.Store
	// NewClient builds the direct Cloudflare client (default cloudflare.NewClient).
	NewClient func(token string) *cloudflare.Client
	// MapErr maps a direct Cloudflare error other than a rejected token
	// (default: returned as is).
	MapErr func(error) error
	// Alt is an alternative to zone discovery offered in hints, e.g. "pass
	// --zone <zone> to skip zone discovery" ("" for none).
	Alt string
}

// Names returns the zone names.
func (l Lookup) Names(ctx context.Context) ([]string, error) {
	if l.Daemon != nil {
		zs, err := l.Daemon.CloudflareZones(ctx)
		if err == nil {
			return names(zs, func(z api.Zone) string { return z.Name }), nil
		}
		if !unavailable(err) || l.Store == nil {
			return nil, withHint(err, l.Alt)
		}
	}
	if l.Store == nil {
		hint := "start it with `sudo systemctl start hearthctl`"
		if l.Alt != "" {
			hint += ", or " + l.Alt
		}
		return nil, &api.Error{Code: api.CodeUnavailable, Hint: hint, Message: "hearthctl daemon is not running, so Cloudflare zones cannot be looked up"}
	}
	raw, err := l.Store.Get(secrets.CloudflareToken)
	if errors.Is(err, secrets.ErrNotFound) || (err == nil && strings.TrimSpace(string(raw)) == "") {
		hint := "hearthctl auth cloudflare"
		if l.Alt != "" {
			hint += " (or " + l.Alt + ")"
		}
		return nil, &api.Error{Code: api.CodeNotFound, Hint: hint, Message: "no Cloudflare token stored"}
	}
	if err != nil {
		return nil, err
	}
	newClient := l.NewClient
	if newClient == nil {
		newClient = func(t string) *cloudflare.Client { return cloudflare.NewClient(t) }
	}
	zs, err := newClient(strings.TrimSpace(string(raw))).ListZones(ctx)
	if err != nil {
		if cloudflare.IsAuthError(err) {
			return nil, &api.Error{Code: api.CodePermissionDenied, Hint: "hearthctl auth cloudflare (token needs Zone:Read + DNS:Edit)",
				Message: "Cloudflare rejected the stored token: " + err.Error()}
		}
		if l.MapErr != nil {
			return nil, l.MapErr(err)
		}
		return nil, err
	}
	return names(zs, func(z cloudflare.Zone) string { return z.Name }), nil
}

func names[Z any](zs []Z, name func(Z) string) []string {
	out := make([]string, 0, len(zs))
	for _, z := range zs {
		out = append(out, name(z))
	}
	return out
}

func unavailable(err error) bool {
	var ae *api.Error
	return errors.As(err, &ae) && ae.Code == api.CodeUnavailable
}

// withHint appends extra to an *api.Error's hint (other errors, or an empty
// extra, pass through).
func withHint(err error, extra string) error {
	var ae *api.Error
	if extra == "" || !errors.As(err, &ae) {
		return err
	}
	c := *ae
	if c.Hint == "" {
		c.Hint = extra
	} else {
		c.Hint += "; or " + extra
	}
	return &c
}

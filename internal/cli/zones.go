package cli

import (
	"context"
	"strings"
	"time"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/cfzones"
	"github.com/cristiansteib/hearthctl/internal/controllers/ddns"
)

const hintPassZone = "pass --zone <zone> (or set spec.zone) to skip zone discovery"

// cloudflareZoneNames lists the Cloudflare zones the stored token can read:
// through the daemon (which owns the credentials) when it is reachable,
// otherwise directly when running as root with a readable token.
func (e *cliEnv) cloudflareZoneNames(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cl, err := e.reachableDaemon(ctx)
	if err != nil {
		return nil, err
	}
	l := cfzones.Lookup{NewClient: cfClient, MapErr: cfError, Alt: hintPassZone}
	switch {
	case cl != nil:
		zl, ok := cl.(api.ZoneLister)
		if !ok {
			return nil, newErr(api.CodeInternal, hintPassZone, "daemon client cannot list zones")
		}
		l.Daemon = zl
	case geteuid() == 0:
		l.Store = e.store()
	}
	return l.Names(ctx)
}

// resolveZone returns the Cloudflare zone owning fqdn: the longest zone name
// that is a label-aligned suffix of it.
func (e *cliEnv) resolveZone(ctx context.Context, fqdn string) (string, error) {
	names, err := e.cloudflareZoneNames(ctx)
	if err != nil {
		return "", err
	}
	z, ok := ddns.MatchZone(fqdn, names)
	if ok {
		return z, nil
	}
	avail := "none visible to the token"
	if sorted := ddns.SortedZoneNames(names); len(sorted) > 0 {
		avail = strings.Join(sorted, ", ")
	}
	return "", newErr(api.CodeInvalidArgument,
		"pick one of the listed zones with --zone, or give the token access to the zone (Zone:Read)",
		"no Cloudflare zone matches %q; available zones: %s", fqdn, avail)
}

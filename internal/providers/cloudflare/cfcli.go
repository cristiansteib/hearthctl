package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Integration with Cloudflare's official `cf` CLI (npm package "cf", v0.15+).
// With stdout not a TTY, `cf` prints JSON results on stdout and diagnostics on
// stderr. Commands used:
//
//	cf auth whoami                              -> {"authenticated": bool, ...}
//	cf user tokens permission-groups list       -> [{"id","name","scopes":[...]}]
//	cf zones list --name <zone>                 -> [{"id","name",...}]
//	cf user tokens create --name N --policies J -> {"id",...,"value":"<token>"}

var (
	// ErrCFCLINotFound: the `cf` binary is not on PATH.
	ErrCFCLINotFound = errors.New("cloudflare: `cf` CLI not found on PATH (npm install -g cf)")
	// ErrCFCLINotLoggedIn: `cf auth whoami` reports no session.
	ErrCFCLINotLoggedIn = errors.New("cloudflare: `cf` CLI is not logged in (run `cf auth login`)")
)

const (
	cfBinary        = "cf"
	zoneScope       = "com.cloudflare.api.account.zone"
	permZoneRead    = "Zone Read"
	permDNSWrite    = "DNS Write"
	maxStderrInErrs = 512
)

// runFunc executes a command without a shell and returns stdout/stderr.
type runFunc func(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error)

// Injectable for tests.
var (
	lookPath         = exec.LookPath
	runCmd   runFunc = execRun
)

func execRun(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return out.Bytes(), errb.Bytes(), err
}

// cf runs the cf CLI. On failure only stderr is included in the error:
// stdout may carry secrets (token create).
func cf(ctx context.Context, args ...string) ([]byte, error) {
	path, err := lookPath(cfBinary)
	if err != nil {
		return nil, ErrCFCLINotFound
	}
	stdout, stderr, err := runCmd(ctx, path, args...)
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if len(msg) > maxStderrInErrs {
			msg = msg[:maxStderrInErrs] + "..."
		}
		return nil, fmt.Errorf("cloudflare: `cf %s` failed: %w: %s", strings.Join(args[:min(len(args), 3)], " "), err, msg)
	}
	return stdout, nil
}

// CFCLIAvailable reports whether `cf` is installed and logged in.
// Returns ErrCFCLINotFound if it is not on PATH.
func CFCLIAvailable(ctx context.Context) (bool, error) {
	out, err := cf(ctx, "auth", "whoami")
	if err != nil {
		return false, err
	}
	var w struct {
		Authenticated bool `json:"authenticated"`
	}
	if err := json.Unmarshal(out, &w); err != nil {
		return false, fmt.Errorf("cloudflare: parse `cf auth whoami` output: %w", err)
	}
	return w.Authenticated, nil
}

// CreateTokenViaCFCLI creates a user API token named tokenName with Zone:Read
// and DNS:Write restricted to the given zone names (resolved to IDs via
// `cf zones list`), using the caller's `cf` login. Returns the token value.
func CreateTokenViaCFCLI(ctx context.Context, tokenName string, zones []string) (string, error) {
	if strings.TrimSpace(tokenName) == "" {
		return "", errors.New("cloudflare: token name is required")
	}
	if len(zones) == 0 {
		return "", errors.New("cloudflare: at least one zone is required to scope the token")
	}
	ok, err := CFCLIAvailable(ctx)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrCFCLINotLoggedIn
	}

	zoneRead, dnsWrite, err := cfPermissionGroups(ctx)
	if err != nil {
		return "", err
	}
	ids := make([]string, 0, len(zones))
	for _, z := range zones {
		id, err := cfZoneID(ctx, z)
		if err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	policies, err := TokenPolicies(ids, zoneRead, dnsWrite)
	if err != nil {
		return "", err
	}

	out, err := cf(ctx, "user", "tokens", "create", "--name", tokenName, "--policies", policies)
	if err != nil {
		return "", err
	}
	var created struct {
		Value  string `json:"value"`
		Result *struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &created); err != nil {
		return "", errors.New("cloudflare: `cf user tokens create` returned unparsable output (token may have been created; check the dashboard)")
	}
	v := created.Value
	if v == "" && created.Result != nil {
		v = created.Result.Value
	}
	if v == "" {
		return "", errors.New("cloudflare: `cf user tokens create` output has no token value (token may have been created; check the dashboard)")
	}
	return v, nil
}

// TokenPolicies builds the --policies JSON for a token allowing the given
// permission groups on exactly the given zone IDs.
func TokenPolicies(zoneIDs []string, permissionGroupIDs ...string) (string, error) {
	if len(zoneIDs) == 0 || len(permissionGroupIDs) == 0 {
		return "", errors.New("cloudflare: zone IDs and permission groups are required")
	}
	type pg struct {
		ID string `json:"id"`
	}
	res := make(map[string]string, len(zoneIDs))
	for _, id := range zoneIDs {
		res[zoneScope+"."+id] = "*"
	}
	pgs := make([]pg, len(permissionGroupIDs))
	for i, id := range permissionGroupIDs {
		pgs[i] = pg{id}
	}
	b, err := json.Marshal([]map[string]any{{
		"effect":            "allow",
		"resources":         res,
		"permission_groups": pgs,
	}})
	return string(b), err
}

func cfPermissionGroups(ctx context.Context) (zoneRead, dnsWrite string, err error) {
	out, err := cf(ctx, "user", "tokens", "permission-groups", "list")
	if err != nil {
		return "", "", err
	}
	type group struct {
		ID     string   `json:"id"`
		Name   string   `json:"name"`
		Scopes []string `json:"scopes"`
	}
	gs, err := decodeCFList[group](out)
	if err != nil {
		return "", "", fmt.Errorf("cloudflare: parse permission groups: %w", err)
	}
	find := func(name string) string {
		for _, g := range gs {
			if g.Name != name {
				continue
			}
			if len(g.Scopes) == 0 {
				return g.ID
			}
			for _, s := range g.Scopes {
				if s == zoneScope {
					return g.ID
				}
			}
		}
		return ""
	}
	zoneRead, dnsWrite = find(permZoneRead), find(permDNSWrite)
	if zoneRead == "" || dnsWrite == "" {
		return "", "", fmt.Errorf("cloudflare: permission groups %q/%q not found via `cf`", permZoneRead, permDNSWrite)
	}
	return zoneRead, dnsWrite, nil
}

func cfZoneID(ctx context.Context, zone string) (string, error) {
	zone = normName(zone)
	out, err := cf(ctx, "zones", "list", "--name", zone)
	if err != nil {
		return "", err
	}
	zs, err := decodeCFList[Zone](out)
	if err != nil {
		return "", fmt.Errorf("cloudflare: parse zones: %w", err)
	}
	for _, z := range zs {
		if normName(z.Name) == zone || z.ID == zone {
			return z.ID, nil
		}
	}
	return "", fmt.Errorf("zone %q: %w (not visible to the `cf` login)", zone, ErrNotFound)
}

// decodeCFList accepts a bare JSON array or an API envelope {"result": [...]}.
func decodeCFList[T any](b []byte) ([]T, error) {
	b = bytes.TrimSpace(b)
	var out []T
	if len(b) > 0 && b[0] == '[' {
		return out, json.Unmarshal(b, &out)
	}
	var env struct {
		Result []T `json:"result"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, err
	}
	return env.Result, nil
}

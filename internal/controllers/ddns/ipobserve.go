package ddns

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

type family int

const (
	v4 family = iota
	v6
)

func (f family) String() string {
	if f == v6 {
		return "ipv6"
	}
	return "ipv4"
}

func famOfType(t string) family {
	if t == "AAAA" {
		return v6
	}
	return v4
}

const (
	sourceTimeout = 5 * time.Second
	plainBodyMax  = 256
	traceBodyMax  = 2048
)

var defaultTraceURLs = map[family]string{
	v4: "https://1.1.1.1/cdn-cgi/trace",
	v6: "https://[2606:4700:4700::1111]/cdn-cgi/trace",
}

// errNoQuorum / errNonPublic classify observation failures.
var (
	errNoQuorum  = errors.New("no IP quorum")
	errNonPublic = errors.New("non-public IP")
)

// observation is the result of detecting one family's public address.
type observation struct {
	Addr    netip.Addr
	Agreed  []string          // sources that reported Addr
	Failed  map[string]string // source -> error/other value
	Err     error             // wraps errNoQuorum or errNonPublic
	Checked time.Time
}

// ipObserver detects public addresses via HTTP sources with a quorum.
type ipObserver struct {
	clientFor  func(family) *http.Client
	traceURLs  map[family]string
	ifaceAddrs func(name string) ([]netip.Addr, error)
}

func newFamilyClient(f family) *http.Client {
	network := "tcp4"
	if f == v6 {
		network = "tcp6"
	}
	d := &net.Dialer{Timeout: sourceTimeout}
	return &http.Client{
		Timeout: sourceTimeout,
		Transport: &http.Transport{
			Proxy: nil, // a proxy would report its own address
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				return d.DialContext(ctx, network, addr)
			},
			TLSHandshakeTimeout:   sourceTimeout,
			ResponseHeaderTimeout: sourceTimeout,
			// Connections would not survive the resync interval anyway.
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func defaultIPObserver() *ipObserver {
	clients := map[family]*http.Client{v4: newFamilyClient(v4), v6: newFamilyClient(v6)}
	return &ipObserver{
		clientFor:  func(f family) *http.Client { return clients[f] },
		traceURLs:  defaultTraceURLs,
		ifaceAddrs: interfaceAddrs,
	}
}

// observe queries all sources concurrently and applies the quorum.
func (o *ipObserver) observe(ctx context.Context, f family, srcs []string, quorum int) observation {
	type res struct {
		src  string
		addr netip.Addr
		err  error
	}
	results := make([]res, len(srcs))
	var wg sync.WaitGroup
	for i, src := range srcs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := o.fetch(ctx, f, src)
			results[i] = res{src, a, err}
		}()
	}
	wg.Wait()

	obs := observation{Failed: map[string]string{}}
	votes := map[netip.Addr][]string{}
	answered := 0
	for _, r := range results {
		if r.err == nil {
			answered++
		}
		if r.err != nil {
			obs.Failed[r.src] = r.err.Error()
			continue
		}
		votes[r.addr] = append(votes[r.addr], r.src)
	}
	var best netip.Addr
	tie := false
	for a, v := range votes {
		switch n := len(v); {
		case !best.IsValid() || n > len(votes[best]):
			best, tie = a, false
		case n == len(votes[best]):
			tie = true
		}
	}
	for a, v := range votes {
		if a != best {
			for _, s := range v {
				obs.Failed[s] = "reported " + a.String()
			}
		}
	}
	if !best.IsValid() || tie || len(votes[best]) < quorum {
		n := 0
		if best.IsValid() {
			n = len(votes[best])
		}
		obs.Err = fmt.Errorf("%w: %s needs %d agreeing sources, best had %d (%d answered, %d sources)",
			errNoQuorum, f, quorum, n, answered, len(srcs))
		return obs
	}
	obs.Addr, obs.Agreed = best, votes[best]
	sort.Strings(obs.Agreed)
	if err := checkPublic(best); err != nil {
		obs.Err = err
	}
	return obs
}

// observeInterface takes the first public IPv6 address of iface.
func (o *ipObserver) observeInterface(iface string) observation {
	obs := observation{Failed: map[string]string{}}
	src := "interface:" + iface
	addrs, err := o.ifaceAddrs(iface)
	if err != nil {
		obs.Err = fmt.Errorf("%w: %s: %v", errNoQuorum, src, err)
		return obs
	}
	for _, a := range addrs {
		if a.Is6() && !a.Is4In6() && checkPublic(a) == nil {
			obs.Addr, obs.Agreed = a, []string{src}
			return obs
		}
	}
	obs.Err = fmt.Errorf("%w: %s has no public IPv6 address", errNoQuorum, src)
	return obs
}

func (o *ipObserver) fetch(ctx context.Context, f family, src string) (netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	u, limit := src, plainBodyMax
	if src == SourceCloudflareTrace {
		u, limit = o.traceURLs[f], traceBodyMax
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return netip.Addr{}, err
	}
	req.Header.Set("User-Agent", "hearthctl")
	req.Header.Set("Accept", "text/plain")
	resp, err := o.clientFor(f).Do(req)
	if err != nil {
		return netip.Addr{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return netip.Addr{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return netip.Addr{}, err
	}
	if len(body) > limit {
		return netip.Addr{}, fmt.Errorf("response larger than %d bytes", limit)
	}
	var raw string
	if src == SourceCloudflareTrace {
		raw, err = parseTrace(body)
		if err != nil {
			return netip.Addr{}, err
		}
	} else {
		raw = strings.TrimSpace(string(body))
	}
	return parseFamilyAddr(raw, f)
}

func parseTrace(body []byte) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(body))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "ip="); ok {
			return strings.TrimSpace(v), nil
		}
	}
	return "", errors.New("no ip= line in trace")
}

func parseFamilyAddr(raw string, f family) (netip.Addr, error) {
	a, err := netip.ParseAddr(raw)
	if err != nil {
		if len(raw) > 64 {
			raw = raw[:64] + "..."
		}
		return netip.Addr{}, fmt.Errorf("not an IP address: %q", raw)
	}
	if a.Zone() != "" {
		return netip.Addr{}, fmt.Errorf("scoped address %s", a)
	}
	if a.Is4In6() {
		if f == v6 {
			return netip.Addr{}, fmt.Errorf("wrong family: got IPv4-mapped %s, want %s", a, f)
		}
		a = a.Unmap()
	}
	if (f == v4) != a.Is4() {
		return netip.Addr{}, fmt.Errorf("wrong family: got %s, want %s", a, f)
	}
	return a, nil
}

type namedPrefix struct {
	p    netip.Prefix
	name string
}

func mustPrefixes(kv ...string) []namedPrefix {
	out := make([]namedPrefix, 0, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		out = append(out, namedPrefix{netip.MustParsePrefix(kv[i]), kv[i+1]})
	}
	return out
}

// Non-global ranges (IANA special-purpose registries) that must never be published.
var nonPublic = mustPrefixes(
	"0.0.0.0/8", "this network",
	"10.0.0.0/8", "private",
	"100.64.0.0/10", "CGNAT",
	"127.0.0.0/8", "loopback",
	"169.254.0.0/16", "link-local",
	"172.16.0.0/12", "private",
	"192.0.0.0/24", "IETF protocol assignments",
	"192.0.2.0/24", "documentation",
	"192.88.99.0/24", "6to4 relay anycast",
	"192.168.0.0/16", "private",
	"198.18.0.0/15", "benchmarking",
	"198.51.100.0/24", "documentation",
	"203.0.113.0/24", "documentation",
	"224.0.0.0/4", "multicast",
	"240.0.0.0/4", "reserved",
	"::/128", "unspecified",
	"::1/128", "loopback",
	"::ffff:0:0/96", "IPv4-mapped",
	"64:ff9b::/96", "NAT64",
	"64:ff9b:1::/48", "local NAT64",
	"100::/64", "discard-only",
	"2001::/32", "Teredo",
	"2001:2::/48", "benchmarking",
	"2001:10::/28", "ORCHID",
	"2001:20::/28", "ORCHIDv2",
	"2001:db8::/32", "documentation",
	"2002::/16", "6to4",
	"3fff::/20", "documentation",
	"fc00::/7", "ULA",
	"fe80::/10", "link-local",
	"fec0::/10", "site-local",
	"ff00::/8", "multicast",
)

var globalUnicast6 = netip.MustParsePrefix("2000::/3")

// checkPublic returns an error wrapping errNonPublic unless a is a globally
// routable unicast address.
func checkPublic(a netip.Addr) error {
	if !a.IsValid() {
		return fmt.Errorf("%w: invalid address", errNonPublic)
	}
	a = a.WithZone("")
	for _, np := range nonPublic {
		if np.p.Contains(a) {
			return fmt.Errorf("%w: %s is in %s range %s", errNonPublic, a, np.name, np.p)
		}
	}
	if a.Is6() && !globalUnicast6.Contains(a) {
		return fmt.Errorf("%w: %s is outside IPv6 global unicast 2000::/3", errNonPublic, a)
	}
	if a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsMulticast() || a.IsUnspecified() {
		return fmt.Errorf("%w: %s is not globally routable", errNonPublic, a)
	}
	return nil
}

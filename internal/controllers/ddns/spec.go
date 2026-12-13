// Package ddns keeps Cloudflare DNS A/AAAA records pointed at this host's
// public IP addresses.
package ddns

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Name is the controller name used in config, CLI and API.
const Name = "ddns"

// Description is shown in `hearthctl controller list`.
const Description = "Keep Cloudflare DNS records pointed at this host's public IP"

// SourceCloudflareTrace is the special source name for Cloudflare's /cdn-cgi/trace.
const SourceCloudflareTrace = "cloudflare-trace"

const (
	DefaultInterval = 5 * time.Minute
	MinInterval     = time.Minute
	DefaultQuorum   = 2
)

// Spec is the ddns controller's desired state.
type Spec struct {
	Interval      time.Duration `yaml:"interval,omitempty" json:"interval,omitempty"`
	IPv4          bool          `yaml:"ipv4" json:"ipv4"`
	IPv6          bool          `yaml:"ipv6" json:"ipv6"`
	Records       []RecordSpec  `yaml:"records,omitempty" json:"records,omitempty"`
	Sources       SourcesSpec   `yaml:"sources,omitempty" json:"sources,omitempty"`
	IPv6Interface string        `yaml:"ipv6Interface,omitempty" json:"ipv6Interface,omitempty"`
}

// RecordSpec is one managed DNS record. Type "" means A when ipv4 is enabled
// and AAAA when ipv6 is enabled (one record each).
type RecordSpec struct {
	Zone    string `yaml:"zone" json:"zone"`
	Name    string `yaml:"name" json:"name"`
	Type    string `yaml:"type,omitempty" json:"type,omitempty"`
	Proxied bool   `yaml:"proxied,omitempty" json:"proxied,omitempty"` // only applied when creating
	TTL     int    `yaml:"ttl,omitempty" json:"ttl,omitempty"`         // 0 = keep existing / auto on create
	Create  bool   `yaml:"create,omitempty" json:"create,omitempty"`   // create if missing
}

// SourcesSpec configures public IP detection.
type SourcesSpec struct {
	IPv4   []string `yaml:"ipv4,omitempty" json:"ipv4,omitempty"`
	IPv6   []string `yaml:"ipv6,omitempty" json:"ipv6,omitempty"`
	Quorum int      `yaml:"quorum,omitempty" json:"quorum,omitempty"`
}

// DefaultSpec returns the spec used when fields are omitted.
func DefaultSpec() Spec {
	return Spec{
		Interval: DefaultInterval,
		IPv4:     true,
		Sources: SourcesSpec{
			IPv4:   []string{"https://api4.ipify.org", "https://ipv4.icanhazip.com", "https://v4.ident.me", SourceCloudflareTrace},
			IPv6:   []string{"https://api6.ipify.org", "https://ipv6.icanhazip.com", "https://v6.ident.me", SourceCloudflareTrace},
			Quorum: DefaultQuorum,
		},
	}
}

// Validate checks the spec without doing I/O.
func (s Spec) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if s.Interval < MinInterval {
		add("interval %s is below the minimum %s", s.Interval, MinInterval)
	}
	if !s.IPv4 && !s.IPv6 {
		add("at least one of ipv4/ipv6 must be enabled")
	}
	if s.Sources.Quorum < 1 {
		add("sources.quorum must be >= 1")
	}
	checkSources := func(fam string, enabled bool, srcs []string) {
		if !enabled {
			return
		}
		if fam == "ipv6" && s.IPv6Interface != "" {
			return // address taken from the interface
		}
		if len(srcs) < s.Sources.Quorum {
			add("sources.%s has %d entries, fewer than quorum %d", fam, len(srcs), s.Sources.Quorum)
		}
		seen := map[string]bool{}
		for _, src := range srcs {
			if seen[src] {
				add("sources.%s: duplicate %q", fam, src)
			}
			seen[src] = true
			if err := validateSource(src); err != nil {
				add("sources.%s: %v", fam, err)
			}
		}
	}
	checkSources("ipv4", s.IPv4, s.Sources.IPv4)
	checkSources("ipv6", s.IPv6, s.Sources.IPv6)
	if s.IPv6Interface != "" && (strings.ContainsAny(s.IPv6Interface, "/ \t") || len(s.IPv6Interface) > 15) {
		add("ipv6Interface %q is not a valid interface name", s.IPv6Interface)
	}

	seen := map[string]bool{}
	for i, r := range s.Records {
		zone, name := normName(r.Zone), normName(r.Name)
		switch {
		case !validDomain(zone):
			add("records[%d]: invalid zone %q", i, r.Zone)
		case !validDomain(name):
			add("records[%d]: invalid name %q", i, r.Name)
		case name != zone && !strings.HasSuffix(name, "."+zone):
			add("records[%d]: name %q is not inside zone %q", i, r.Name, r.Zone)
		}
		switch t := strings.ToUpper(r.Type); t {
		case "":
		case "A":
			if !s.IPv4 {
				add("records[%d]: type A requires ipv4: true", i)
			}
		case "AAAA":
			if !s.IPv6 {
				add("records[%d]: type AAAA requires ipv6: true", i)
			}
		default:
			add("records[%d]: type %q not supported (A or AAAA)", i, r.Type)
		}
		if r.TTL != 0 && r.TTL != 1 && (r.TTL < 30 || r.TTL > 86400) {
			add("records[%d]: ttl %d must be 0, 1 (auto) or 30..86400", i, r.TTL)
		}
		for _, t := range expandTypes(r.Type, s.IPv4, s.IPv6) {
			k := name + " " + t
			if seen[k] {
				add("records[%d]: duplicate record %s %s", i, name, t)
			}
			seen[k] = true
		}
	}
	return errors.Join(errs...)
}

// managedRecord is a RecordSpec with its type resolved and names normalized.
type managedRecord struct {
	RecordSpec
	fam family
}

func (r managedRecord) key() string { return r.Name + " " + r.Type }

// expand resolves Type "" into one record per enabled family.
func (s Spec) expand() []managedRecord {
	var out []managedRecord
	for _, r := range s.Records {
		for _, t := range expandTypes(r.Type, s.IPv4, s.IPv6) {
			mr := managedRecord{RecordSpec: r, fam: famOfType(t)}
			mr.Type, mr.Zone, mr.Name = t, normName(r.Zone), normName(r.Name)
			out = append(out, mr)
		}
	}
	return out
}

func expandTypes(t string, v4, v6 bool) []string {
	if t != "" {
		return []string{strings.ToUpper(t)}
	}
	var out []string
	if v4 {
		out = append(out, "A")
	}
	if v6 {
		out = append(out, "AAAA")
	}
	return out
}

func validateSource(src string) error {
	if src == SourceCloudflareTrace {
		return nil
	}
	u, err := url.Parse(src)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%q is not a URL or %q", src, SourceCloudflareTrace)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if h := u.Hostname(); h != "localhost" && h != "127.0.0.1" && h != "::1" {
			return fmt.Errorf("%q: plain http is only allowed for loopback; use https", src)
		}
	default:
		return fmt.Errorf("%q: scheme must be https", src)
	}
	return nil
}

func normName(s string) string { return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".") }

func validDomain(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, l := range strings.Split(s, ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, c := range l {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '*') {
				return false
			}
		}
	}
	return true
}

package ddns

import (
	"sort"
	"strings"
)

func normDomain(s string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
}

// MatchZone picks, from the given zone names, the one that owns fqdn: the
// longest zone name that equals fqdn or is a label-aligned suffix of it
// ("lab.example.com" owns "home.lab.example.com", but "ample.com" does not own
// "example.com"). Comparison ignores case and a trailing dot. The returned
// zone is lowercase without a trailing dot; ok is false when none matches.
func MatchZone(fqdn string, zones []string) (zone string, ok bool) {
	name := normDomain(fqdn)
	for _, z := range zones {
		z = normDomain(z)
		if z == "" || len(z) <= len(zone) {
			continue
		}
		if name == z || strings.HasSuffix(name, "."+z) {
			zone, ok = z, true
		}
	}
	return zone, ok
}

// SortedZoneNames returns normalized, de-duplicated, sorted zone names (for
// listing in error messages).
func SortedZoneNames(zones []string) []string {
	seen := make(map[string]bool, len(zones))
	out := make([]string, 0, len(zones))
	for _, z := range zones {
		if z = normDomain(z); z != "" && !seen[z] {
			seen[z] = true
			out = append(out, z)
		}
	}
	sort.Strings(out)
	return out
}

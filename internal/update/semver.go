package update

import (
	"strconv"
	"strings"
)

// Version is a parsed semantic version (vX.Y.Z[-pre][+build]).
type Version struct {
	Major, Minor, Patch int
	Pre                 string // without the leading '-'
}

// ParseVersion parses "vX.Y.Z" or "X.Y.Z" with an optional prerelease
// ("-rc.1") and build metadata suffix. ok is false for anything else (dev builds).
func ParseVersion(s string) (v Version, ok bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		if !validIdents(s[i+1:]) {
			return Version{}, false
		}
		s = s[:i]
	}
	if i := strings.IndexByte(s, '-'); i >= 0 {
		v.Pre = s[i+1:]
		if !validIdents(v.Pre) {
			return Version{}, false
		}
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Version{}, false
	}
	nums := [3]*int{&v.Major, &v.Minor, &v.Patch}
	for i, p := range parts {
		n, ok := numeric(p)
		if !ok {
			return Version{}, false
		}
		*nums[i] = n
	}
	return v, true
}

// IsDevBuild reports whether s is not a release version: "dev", "abc123-dirty",
// or a `git describe` string past a tag ("v1.2.3-4-gabc123[-dirty]").
func IsDevBuild(s string) bool {
	v, ok := ParseVersion(s)
	if !ok {
		return true
	}
	if strings.HasSuffix(v.Pre, "dirty") {
		return true
	}
	// git describe: <n>-g<hex>
	if n, h, found := strings.Cut(v.Pre, "-g"); found {
		if _, isNum := numeric(n); isNum && h != "" && strings.Trim(h, "0123456789abcdef") == "" {
			return true
		}
	}
	return false
}

// IsPrerelease reports whether s parses and carries a -prerelease suffix.
func IsPrerelease(s string) bool {
	v, ok := ParseVersion(s)
	return ok && v.Pre != ""
}

// CompareVersions compares two version strings by semver precedence.
// Unparseable versions sort below every valid one.
func CompareVersions(a, b string) int {
	va, oka := ParseVersion(a)
	vb, okb := ParseVersion(b)
	switch {
	case !oka && !okb:
		return 0
	case !oka:
		return -1
	case !okb:
		return 1
	}
	return va.Compare(vb)
}

// Compare returns -1, 0 or 1 by semver precedence (build metadata ignored).
func (v Version) Compare(o Version) int {
	for _, d := range [3]int{v.Major - o.Major, v.Minor - o.Minor, v.Patch - o.Patch} {
		if d != 0 {
			return sign(d)
		}
	}
	switch {
	case v.Pre == o.Pre:
		return 0
	case v.Pre == "":
		return 1
	case o.Pre == "":
		return -1
	}
	a, b := strings.Split(v.Pre, "."), strings.Split(o.Pre, ".")
	for i := 0; i < len(a) && i < len(b); i++ {
		na, aNum := numeric(a[i])
		nb, bNum := numeric(b[i])
		switch {
		case aNum && bNum:
			if na != nb {
				return sign(na - nb)
			}
		case aNum:
			return -1
		case bNum:
			return 1
		default:
			if c := strings.Compare(a[i], b[i]); c != 0 {
				return c
			}
		}
	}
	return sign(len(a) - len(b))
}

func numeric(s string) (int, bool) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func validIdents(s string) bool {
	if s == "" {
		return false
	}
	for _, id := range strings.Split(s, ".") {
		if id == "" {
			return false
		}
		for _, c := range id {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-') {
				return false
			}
		}
	}
	return true
}

func sign(d int) int {
	switch {
	case d < 0:
		return -1
	case d > 0:
		return 1
	}
	return 0
}

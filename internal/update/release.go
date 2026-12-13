// Package update discovers, verifies and installs signed hearthctl releases.
//
// Releases are GitHub release assets (see docs/DESIGN.md "Release artifacts"):
// a tar.gz per arch, checksums.txt (sha256sum format) and checksums.txt.sig,
// the base64 ed25519 signature of checksums.txt by the key in pubkey.go.
package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	goruntime "runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/cristiansteib/hearthctl/internal/testhooks"
)

const (
	DefaultRepo        = "cristiansteib/hearthctl"
	DefaultAPIBase     = "https://api.github.com"
	DefaultBinPath     = "/usr/local/bin/hearthctl"
	ChecksumsFile      = "checksums.txt"
	SignatureFile      = ChecksumsFile + ".sig"
	EnvAPIBase         = "HEARTHCTL_UPDATE_API_BASE"
	EnvReleaseBase     = "HEARTHCTL_RELEASE_BASE"
	maxAPIBody         = 1 << 20
	defaultHTTPTimeout = 60 * time.Second
)

// CurrentVersion is the running binary's version. main sets it before
// executing the CLI so in-daemon controllers can read it.
var CurrentVersion = "dev"

// ErrNoRelease means the repository has no (matching) published release.
var ErrNoRelease = errors.New("no published release found")

var repoRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)

// ValidRepo reports whether s looks like "owner/name".
func ValidRepo(s string) bool { return repoRE.MatchString(s) && !strings.Contains(s, "..") }

// APIBase returns $HEARTHCTL_UPDATE_API_BASE (e2e builds only) or the GitHub API.
func APIBase() string { return envOr(EnvAPIBase, DefaultAPIBase) }

// ReleaseBase returns $HEARTHCTL_RELEASE_BASE (e2e builds only) or the repo's release download
// base. Files live at <base>/<tag>/<file>.
func ReleaseBase(repo string) string {
	return envOr(EnvReleaseBase, "https://github.com/"+repo+"/releases/download")
}

// envOr returns the test-only override k (e2e builds only, see
// internal/testhooks) or def.
func envOr(k, def string) string {
	if v := testhooks.Getenv(k); v != "" {
		return strings.TrimRight(v, "/")
	}
	return def
}

// DefaultHTTPClient is used when none is injected.
func DefaultHTTPClient() *http.Client { return &http.Client{Timeout: defaultHTTPTimeout} }

// AssetArch returns the release arch of this binary: amd64, arm64, armv7, armv6...
func AssetArch() string { return assetArch(goruntime.GOARCH, GOARM()) }

func assetArch(goarch, goarm string) string {
	if goarch != "arm" {
		return goarch
	}
	if goarm == "" {
		goarm = "6" // the most compatible guess
	}
	return "armv" + goarm
}

// GOARM returns the GOARM this binary was built with ("" when not arm).
func GOARM() string {
	if goruntime.GOARCH != "arm" {
		return ""
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "GOARM" {
				v, _, _ := strings.Cut(s.Value, ",") // e.g. "7,softfloat"
				return v
			}
		}
	}
	return ""
}

// AssetName is the archive file name for a release tag and arch.
func AssetName(tag, goos, arch string) string {
	return fmt.Sprintf("hearthctl_%s_%s_%s.tar.gz", strings.TrimPrefix(tag, "v"), goos, arch)
}

// Discovery finds the latest release via the GitHub API with conditional requests.
type Discovery struct {
	HTTP      *http.Client
	APIBase   string // default APIBase()
	UserAgent string
}

// Latest is the outcome of a discovery request.
type Latest struct {
	Tag         string // empty when NotModified
	ETag        string
	NotModified bool
}

type ghRelease struct {
	TagName    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

// Latest returns the newest release tag of repo. With prerelease=false it
// uses /releases/latest (never drafts or prereleases); otherwise it picks the
// highest semver tag among the most recent releases. etag, if set, is sent as
// If-None-Match; a 304 returns NotModified (and costs no rate limit).
func (d Discovery) Latest(ctx context.Context, repo string, prerelease bool, etag string) (Latest, error) {
	if !ValidRepo(repo) {
		return Latest{}, fmt.Errorf("invalid repo %q (want owner/name)", repo)
	}
	base := d.APIBase
	if base == "" {
		base = APIBase()
	}
	path := "/repos/" + repo + "/releases/latest"
	if prerelease {
		path = "/repos/" + repo + "/releases?per_page=30"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return Latest{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	ua := d.UserAgent
	if ua == "" {
		ua = "hearthctl/" + CurrentVersion
	}
	req.Header.Set("User-Agent", ua)
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	hc := d.HTTP
	if hc == nil {
		hc = DefaultHTTPClient()
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Latest{}, fmt.Errorf("release check: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIBody))
	if err != nil {
		return Latest{}, fmt.Errorf("release check: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusNotModified:
		return Latest{ETag: etag, NotModified: true}, nil
	case resp.StatusCode == http.StatusNotFound:
		return Latest{}, ErrNoRelease
	case resp.StatusCode != http.StatusOK:
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return Latest{}, fmt.Errorf("release check: GitHub API %s: %s", resp.Status, msg)
	}
	out := Latest{ETag: resp.Header.Get("ETag")}
	if !prerelease {
		var r ghRelease
		if err := json.Unmarshal(body, &r); err != nil {
			return Latest{}, fmt.Errorf("release check: decode: %w", err)
		}
		out.Tag = r.TagName
	} else {
		var rs []ghRelease
		if err := json.Unmarshal(body, &rs); err != nil {
			return Latest{}, fmt.Errorf("release check: decode: %w", err)
		}
		for _, r := range rs {
			if !r.Draft && !IsDevBuild(r.TagName) && (out.Tag == "" || CompareVersions(r.TagName, out.Tag) > 0) {
				out.Tag = r.TagName
			}
		}
	}
	if out.Tag == "" {
		return Latest{}, ErrNoRelease
	}
	if IsDevBuild(out.Tag) {
		return Latest{}, fmt.Errorf("%w: latest tag %q is not a semver release", ErrNoRelease, out.Tag)
	}
	return out, nil
}

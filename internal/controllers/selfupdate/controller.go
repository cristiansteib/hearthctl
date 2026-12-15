package selfupdate

import (
	"strings"

	"context"
	"errors"
	"fmt"
	"github.com/cristiansteib/hearthctl/deploy"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/cristiansteib/hearthctl/internal/jsonc"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/safefs"
	"github.com/cristiansteib/hearthctl/internal/update"
)

// Condition reasons (CamelCase, stable).
const (
	ReasonDevBuild         = "DevBuild"
	ReasonUpToDate         = "UpToDate"
	ReasonNoRelease        = "NoRelease"
	ReasonUpdateAvailable  = "UpdateAvailable"
	ReasonUpdateRequested  = "UpdateRequested"
	ReasonBadVersion       = "BadVersion"
	ReasonUpdateFailed     = "UpdateFailed"
	ReasonCheckFailed      = "CheckFailed"
	ReasonUpdateNotApplied = "UpdateNotApplied"
	ReasonDryRun           = "DryRun"
)

const (
	stateFile   = "state.jsonc"
	stateHeader = "hearthctl selfupdate controller state (release check ETag and last result).\n" +
		"Written by the hearthctl daemon, which rewrites this file; safe to delete."
)

// staleRequestAge: a request for the latest version that is this old with no
// result for it means the root helper did not run (path unit disabled or
// broken); the request is rewritten so the path unit fires again.
const staleRequestAge = time.Hour

// Details is the controller-specific status (StatusRecorder.SetDetails).
type Details struct {
	Current          string         `json:"current"`
	Latest           string         `json:"latest,omitempty"`
	UpdateAvailable  bool           `json:"updateAvailable"`
	LastCheck        *time.Time     `json:"lastCheck,omitempty"`
	DevBuild         bool           `json:"devBuild"`
	Auto             bool           `json:"auto"`
	DryRun           bool           `json:"dryRun"`
	Requested        string         `json:"requested,omitempty"` // pending request.jsonc version
	LastUpdateResult *update.Result `json:"lastUpdateResult,omitempty"`
	BadVersions      []string       `json:"badVersions,omitempty"`
}

// state is persisted in StateDir so the ETag survives restarts.
type state struct {
	Repo       string    `json:"repo"`
	Prerelease bool      `json:"prerelease"`
	ETag       string    `json:"etag,omitempty"`
	Latest     string    `json:"latest,omitempty"`
	LastCheck  time.Time `json:"lastCheck"`
}

func init() {
	runtime.Register(runtime.Registration{Name: Name, Description: Description, Factory: New})
}

type options struct {
	apiBase string
	http    *http.Client
	now     func() time.Time
	version func() string
	jitter  func(time.Duration) time.Duration
	// resultDir is where root writes result.jsonc and bad-versions.jsonc
	// (default update.DefaultStateDir; the daemon can only read it).
	resultDir update.Dir
	// unitDir is where the systemd units are installed (default
	// /etc/systemd/system).
	unitDir string
}

// unitSettle: how long the daemon runs before it asks for a unit refresh,
// so that the update that started it has finished its stability window.
const unitSettle = 2 * time.Minute

const ReasonUnitsRefreshRequested = "UnitsRefreshRequested"

type controller struct {
	started   time.Time // when this controller (and so the daemon) started
	deps      runtime.Deps
	opts      options
	updateDir update.Dir
	stateDir  update.Dir

	mu   sync.RWMutex
	spec Spec

	recMu     sync.Mutex
	lastNotes map[string]string
}

// New builds the selfupdate controller. No I/O happens here.
func New(deps runtime.Deps) runtime.Controller { return newController(deps, options{}) }

func newController(deps runtime.Deps, opts options) *controller {
	if deps.Log == nil {
		deps.Log = slog.New(slog.DiscardHandler)
	}
	if deps.Status == nil {
		deps.Status = runtime.NopStatus{}
	}
	if opts.now == nil {
		opts.now = time.Now
	}
	if opts.version == nil {
		opts.version = func() string { return update.CurrentVersion }
	}
	if opts.resultDir == "" {
		opts.resultDir = update.Dir(update.DefaultStateDir)
	}
	if opts.unitDir == "" {
		opts.unitDir = "/etc/systemd/system"
	}
	if opts.jitter == nil {
		opts.jitter = func(d time.Duration) time.Duration {
			return time.Duration(float64(d) * (0.9 + 0.2*rand.Float64()))
		}
	}
	return &controller{
		deps:      deps,
		opts:      opts,
		updateDir: UpdateDir(deps.StateDir),
		stateDir:  update.Dir(deps.StateDir),

		spec:      DefaultSpec(),
		started:   opts.now(),
		lastNotes: map[string]string{},
	}
}

// UpdateDir is <state root>/update, where the root helper picks up requests.
// controllerStateDir is the controller's own dir (<state root>/selfupdate).
func UpdateDir(controllerStateDir string) update.Dir {
	if controllerStateDir == "" {
		return ""
	}
	return update.Dir(filepath.Join(filepath.Dir(controllerStateDir), "update"))
}

func (c *controller) Name() string                  { return Name }
func (c *controller) Description() string           { return Description }
func (c *controller) Sources() []runtime.Source     { return nil }
func (c *controller) ResyncInterval() time.Duration { return c.snapshot().Interval }
func (c *controller) snapshot() Spec                { c.mu.RLock(); defer c.mu.RUnlock(); return c.spec }
func (c *controller) setSpec(s Spec)                { c.mu.Lock(); c.spec = s; c.mu.Unlock() }
func (c *controller) event(k runtime.EventKind, r, m string) {
	c.deps.Log.Info(m, "reason", r)
	c.deps.Status.Event(k, r, m)
}

func (c *controller) Configure(decode func(v any) error) error {
	s := DefaultSpec()
	if decode != nil {
		if err := decode(&s); err != nil {
			return fmt.Errorf("decode selfupdate spec: %w", err)
		}
	}
	if err := s.Validate(); err != nil {
		return fmt.Errorf("invalid selfupdate spec: %w", err)
	}
	c.setSpec(s)
	return nil
}

func (c *controller) Reconcile(ctx context.Context, _ runtime.Request) (runtime.Result, error) {
	c.recMu.Lock()
	defer c.recMu.Unlock()

	spec := c.snapshot()
	now := c.opts.now().UTC()
	cur := c.opts.version()
	next := runtime.Result{RequeueAfter: c.opts.jitter(spec.Interval)}

	d := Details{Current: cur, DevBuild: update.IsDevBuild(cur), Auto: spec.Auto, DryRun: c.deps.DryRun}
	results := c.opts.resultDir
	if r, err := results.ReadResult(); err == nil {
		d.LastUpdateResult = &r
	}
	d.BadVersions, _ = results.BadVersions()
	var pending update.Request
	if r, err := c.updateDir.ReadRequest(); err == nil {
		pending = r
		d.Requested = r.Version
	}

	if d.DevBuild {
		c.deps.Status.SetDetails(d)
		c.ready(runtime.ConditionTrue, ReasonDevBuild, fmt.Sprintf("dev build %q is never auto-updated", cur))
		c.degraded(false, ReasonDevBuild, "")
		return next, nil
	}

	st := c.loadState()
	etag := ""
	if st.Repo == spec.Repo && st.Prerelease == spec.Prerelease && st.Latest != "" {
		etag = st.ETag
		d.Latest = st.Latest
		if !st.LastCheck.IsZero() {
			d.LastCheck = &st.LastCheck
		}
	}

	disc := update.Discovery{HTTP: c.opts.http, APIBase: c.opts.apiBase, UserAgent: "hearthctl/" + cur}
	l, err := disc.Latest(ctx, spec.Repo, spec.Prerelease, etag)
	if errors.Is(err, update.ErrNoRelease) {
		d.Latest, d.LastCheck = "", &now
		c.deps.Status.SetDetails(d)
		c.ready(runtime.ConditionTrue, ReasonNoRelease, fmt.Sprintf("%s has no published release", spec.Repo))
		c.degraded(false, ReasonNoRelease, "")
		return next, nil
	}
	if err != nil {
		c.deps.Status.SetDetails(d)
		c.ready(runtime.ConditionFalse, ReasonCheckFailed, err.Error())
		return runtime.Result{}, err
	}
	latest := l.Tag
	if l.NotModified {
		latest = st.Latest
	}
	c.saveState(state{Repo: spec.Repo, Prerelease: spec.Prerelease, ETag: l.ETag, Latest: latest, LastCheck: now})
	d.Latest, d.LastCheck = latest, &now
	d.UpdateAvailable = update.CompareVersions(latest, cur) > 0

	var reason, msg string
	stale := false
	switch {
	case !d.UpdateAvailable:
		reason, msg = ReasonUpToDate, fmt.Sprintf("running %s, latest %s", cur, latest)
		if spec.Auto && !c.deps.DryRun {
			if wait, err := c.requestUnitRefresh(now, cur, pending); err != nil {
				c.deps.Status.SetDetails(d)
				return runtime.Result{}, err
			} else if wait > 0 && wait < next.RequeueAfter {
				next.RequeueAfter = wait
			}
		}
	case slices.Contains(d.BadVersions, latest):
		reason, msg = ReasonBadVersion, fmt.Sprintf("%s failed to install before; skipped (remove it from %s/%s, or run `sudo hearthctl self-update --force`, to retry)", latest, results, update.BadVersionFile)
		c.note("bad", runtime.EventWarning, "SkippedBadVersion", msg)
	case !spec.Auto:
		reason, msg = ReasonUpdateAvailable, fmt.Sprintf("%s available (running %s); run `sudo hearthctl self-update`", latest, cur)
		c.note("avail", runtime.EventNormal, ReasonUpdateAvailable, msg)
	case c.deps.DryRun:
		reason, msg = ReasonDryRun, fmt.Sprintf("dry-run: would request update %s -> %s", cur, latest)
	default:
		lr := d.LastUpdateResult
		stale = d.Requested == latest && now.Sub(pending.RequestedAt) > staleRequestAge && (lr == nil || lr.Version != latest)
		if d.Requested != latest || stale {
			if err := c.updateDir.WriteRequest(update.Request{Version: latest, RequestedAt: now}); err != nil {
				c.deps.Status.SetDetails(d)
				return runtime.Result{}, fmt.Errorf("write update request: %w", err)
			}
			d.Requested = latest
			if stale {
				c.event(runtime.EventWarning, ReasonUpdateNotApplied, fmt.Sprintf("update request for %s was not picked up since %s; requested again", latest, pending.RequestedAt.Format(time.RFC3339)))
			} else {
				c.event(runtime.EventNormal, ReasonUpdateRequested, fmt.Sprintf("requested update %s -> %s", cur, latest))
			}
		}
		reason, msg = ReasonUpdateRequested, fmt.Sprintf("update %s -> %s requested", cur, latest)
	}
	c.ready(runtime.ConditionTrue, reason, msg)
	if lr := d.LastUpdateResult; lr != nil && !lr.Success && lr.Version == latest {
		c.degraded(true, ReasonUpdateFailed, fmt.Sprintf("update to %s failed: %s", latest, lr.Error))
	} else if stale {
		c.degraded(true, ReasonUpdateNotApplied, fmt.Sprintf("update to %s requested at %s was not applied; requested again; check `systemctl status hearthctl-update.path`", latest, pending.RequestedAt.Format(time.RFC3339)))
	} else {
		c.degraded(false, reason, "")
	}
	c.deps.Status.SetDetails(d)
	return next, nil
}

func (c *controller) ready(s runtime.ConditionStatus, reason, msg string) {
	c.deps.Status.SetCondition(runtime.Condition{Type: runtime.ConditionReady, Status: s, Reason: reason, Message: msg})
}

func (c *controller) degraded(on bool, reason, msg string) {
	s := runtime.ConditionFalse
	if on {
		s = runtime.ConditionTrue
	}
	c.deps.Status.SetCondition(runtime.Condition{Type: runtime.ConditionDegraded, Status: s, Reason: reason, Message: msg})
}

// note emits an event only when msg differs from the last one for key.
func (c *controller) note(key string, kind runtime.EventKind, reason, msg string) {
	if c.lastNotes[key] == msg {
		return
	}
	c.lastNotes[key] = msg
	c.event(kind, reason, msg)
}

func (c *controller) loadState() state {
	var s state
	if c.deps.StateDir == "" {
		return s
	}
	if b, err := c.stateDir.ReadFile(stateFile, safefs.MaxSmallFile); err == nil {
		_ = jsonc.Unmarshal(b, &s)
	}
	return s
}

func (c *controller) saveState(s state) {
	if c.deps.StateDir == "" {
		return
	}
	b, err := jsonc.Marshal(s, stateHeader)
	if err == nil {
		err = c.stateDir.WriteFile(stateFile, b, 0o600)
	}
	if err != nil {
		c.deps.Log.Warn("cannot persist selfupdate state", "err", err)
	}
}

// requestUnitRefresh asks root (through the update request) to rewrite the
// systemd units when the installed ones differ from those of this binary:
// a self-update replaces the binary, and the updater that did it (the
// previous version) knows nothing of the new units. It waits until the
// daemon has run for unitSettle, so the update is over, and asks again only
// after staleRequestAge. It returns how long to wait before checking again.
func (c *controller) requestUnitRefresh(now time.Time, cur string, pending update.Request) (time.Duration, error) {
	stale := deploy.StaleUnits(c.opts.unitDir)
	if len(stale) == 0 {
		return 0, nil
	}
	if up := now.Sub(c.started); up < unitSettle {
		return unitSettle - up, nil
	}
	if pending.RefreshUnits && pending.Version == cur && now.Sub(pending.RequestedAt) < staleRequestAge {
		return 0, nil
	}
	if err := c.updateDir.WriteRequest(update.Request{Version: cur, RequestedAt: now, RefreshUnits: true}); err != nil {
		return 0, fmt.Errorf("write unit refresh request: %w", err)
	}
	c.event(runtime.EventNormal, ReasonUnitsRefreshRequested,
		fmt.Sprintf("service units differ from %s (%s); requested a refresh", cur, strings.Join(stale, ", ")))
	return 0, nil
}

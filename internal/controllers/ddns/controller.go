package ddns

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cristiansteib/hearthctl/internal/providers/cloudflare"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/runtime/netlinksrc"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Condition reasons (CamelCase, stable).
const (
	ReasonInSync          = "InSync"
	ReasonNoIPQuorum      = "NoIPQuorum"
	ReasonNonPublicIP     = "NonPublicIP"
	ReasonNoCredentials   = "NoCredentials"
	ReasonAuthFailed      = "AuthFailed"
	ReasonZoneNotFound    = "ZoneNotFound"
	ReasonAmbiguousZone   = "AmbiguousZone"
	ReasonRecordMissing   = "RecordMissing"
	ReasonAmbiguousRecord = "AmbiguousRecord"
	ReasonCloudflareError = "CloudflareError"
	ReasonDryRun          = "DryRun"
)

// reasonPriority orders problems; the first present becomes the condition reason.
var reasonPriority = []string{
	ReasonAuthFailed, ReasonNoCredentials, ReasonNonPublicIP, ReasonNoIPQuorum,
	ReasonCloudflareError, ReasonZoneNotFound, ReasonAmbiguousZone, ReasonAmbiguousRecord, ReasonRecordMissing,
}

const (
	fullVerifyEvery = time.Hour
	netlinkDebounce = 3 * time.Second
	hintAuth        = "run `hearthctl auth cloudflare` to store a token with Zone:Read + DNS:Edit"
	hintNonPublic   = "this host is behind CGNAT or a private network; DDNS cannot reach it. Ask your ISP for a public IP or use Cloudflare Tunnel"
)

// ReconcileError carries a CamelCase reason and an actionable hint.
// Error() starts with the reason so logs and LastError show it.
type ReconcileError struct {
	Reason string
	Hint   string
	Err    error

	retryAfter time.Duration // largest server retry hint among this reconcile's problems
}

// RetryAfter implements runtime.RetryAfterError.
func (e *ReconcileError) RetryAfter() time.Duration { return e.retryAfter }

func (e *ReconcileError) Error() string { return e.Reason + ": " + e.Err.Error() }
func (e *ReconcileError) Unwrap() error { return e.Err }

func rerr(reason, hint string, err error) *ReconcileError {
	return &ReconcileError{Reason: reason, Hint: hint, Err: err}
}

// Details is the controller-specific status (StatusRecorder.SetDetails).
type Details struct {
	DryRun         bool                  `json:"dryRun"`
	IPs            map[string]ObservedIP `json:"ips,omitempty"` // "ipv4"/"ipv6"
	Records        []RecordStatus        `json:"records"`
	Zones          map[string]string     `json:"zones,omitempty"` // zone name -> ID
	LastFullVerify *time.Time            `json:"lastFullVerify,omitempty"`
	// FastPath: the last reconcile skipped Cloudflare reads (IP unchanged, verified < 1h ago).
	FastPath bool `json:"fastPath"`
}

// StableDetails implements runtime.StableDetailer: d without the fields that
// move on every reconcile, so an idle, in-sync daemon does not rewrite its
// status file.
func (d Details) StableDetails() any {
	d.LastFullVerify, d.FastPath = nil, false
	if d.IPs != nil {
		ips := make(map[string]ObservedIP, len(d.IPs))
		for k, v := range d.IPs {
			v.ObservedAt = time.Time{}
			ips[k] = v
		}
		d.IPs = ips
	}
	return d
}

// ObservedIP is one family's detected public address.
type ObservedIP struct {
	Address    string            `json:"address,omitempty"`
	Sources    []string          `json:"sources,omitempty"` // sources that agreed
	Failed     map[string]string `json:"failed,omitempty"`  // source -> error or dissenting value
	Error      string            `json:"error,omitempty"`
	ObservedAt time.Time         `json:"observedAt"`
}

// RecordStatus is the observed state of one managed record.
type RecordStatus struct {
	Name        string     `json:"name"`
	Type        string     `json:"type"`
	Zone        string     `json:"zone"`
	RecordID    string     `json:"recordId,omitempty"`
	Current     string     `json:"current,omitempty"`
	Desired     string     `json:"desired,omitempty"`
	InSync      bool       `json:"inSync"`
	LastChanged *time.Time `json:"lastChanged,omitempty"`
	LastError   string     `json:"lastError,omitempty"`
	Reason      string     `json:"reason,omitempty"`
}

// fail marks the record out of sync for reason.
func (st *RecordStatus) fail(reason, msg string) {
	st.InSync, st.Reason, st.LastError = false, reason, msg
}

func init() {
	runtime.Register(runtime.Registration{
		Name:        Name,
		Description: Description,
		Factory:     New,
		// The Cloudflare token is the only secret ddns reads.
		Secrets: func(func(any) error) ([]string, error) { return []string{secrets.CloudflareToken}, nil },
	})
}

type options struct {
	cfBaseURL string
	cfHTTP    *http.Client
	observer  *ipObserver
	now       func() time.Time
}

type controller struct {
	deps runtime.Deps
	log  *slog.Logger
	opts options

	mu   sync.RWMutex
	spec Spec
	gen  uint64

	// Reconcile-owned state, guarded by recMu.
	recMu       sync.Mutex
	cf          *cloudflare.Client // without a token; WithToken per reconcile
	cache       *zoneCache
	records     map[string]*RecordStatus
	seenIPs     map[family]netip.Addr
	verifiedIPs map[family]netip.Addr
	lastFull    time.Time
	lastFullGen uint64
	lastFullOK  bool
	lastNotes   map[string]string // de-dupes repeated events
}

// New builds the ddns controller. No I/O happens here.
func New(deps runtime.Deps) runtime.Controller { return newController(deps, options{}) }

func newController(deps runtime.Deps, opts options) *controller {
	if deps.Log == nil {
		deps.Log = slog.New(slog.DiscardHandler)
	}
	if deps.Status == nil {
		deps.Status = runtime.NopStatus{}
	}
	if opts.observer == nil {
		opts.observer = defaultIPObserver()
	}
	if opts.now == nil {
		opts.now = time.Now
	}
	return &controller{
		deps:        deps,
		log:         deps.Log, // already scoped with controller=<name> by the manager,
		opts:        opts,
		spec:        DefaultSpec(),
		cf:          cloudflare.NewClient("", cloudflare.WithBaseURL(opts.cfBaseURL), cloudflare.WithHTTPClient(opts.cfHTTP)),
		cache:       newZoneCache(deps.StateDir),
		records:     map[string]*RecordStatus{},
		seenIPs:     map[family]netip.Addr{},
		verifiedIPs: map[family]netip.Addr{},
		lastNotes:   map[string]string{},
	}
}

func (c *controller) Name() string        { return Name }
func (c *controller) Description() string { return Description }

func (c *controller) Configure(decode func(v any) error) error {
	s := DefaultSpec()
	if decode != nil {
		if err := decode(&s); err != nil {
			return fmt.Errorf("decode ddns spec: %w", err)
		}
	}
	if err := s.Validate(); err != nil {
		return fmt.Errorf("invalid ddns spec: %w", err)
	}
	c.mu.Lock()
	c.spec = s
	c.gen++
	c.mu.Unlock()
	return nil
}

func (c *controller) Sources() []runtime.Source {
	return []runtime.Source{netlinksrc.New(netlinkDebounce)}
}

func (c *controller) ResyncInterval() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.spec.Interval
}

func (c *controller) snapshot() (Spec, uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.spec, c.gen
}

// Reconcile observes the public IPs, then converges every managed record.
func (c *controller) Reconcile(ctx context.Context, req runtime.Request) (runtime.Result, error) {
	c.recMu.Lock()
	defer c.recMu.Unlock()

	spec, gen := c.snapshot()
	now := c.opts.now()
	recs := spec.expand()

	// 1. Desired: public IP per needed family.
	obs := c.observeIPs(ctx, spec, recs)
	details := Details{DryRun: c.deps.DryRun, IPs: map[string]ObservedIP{}}
	var problems []*ReconcileError
	for f, o := range obs {
		oi := ObservedIP{Failed: o.Failed, ObservedAt: now}
		if len(oi.Failed) == 0 {
			oi.Failed = nil
		}
		if o.Addr.IsValid() {
			oi.Address, oi.Sources = o.Addr.String(), o.Agreed
		}
		if o.Err != nil {
			oi.Error = o.Err.Error()
			if errors.Is(o.Err, errNonPublic) {
				problems = append(problems, rerr(ReasonNonPublicIP, hintNonPublic, o.Err))
			} else {
				problems = append(problems, rerr(ReasonNoIPQuorum, "check outbound connectivity and sources."+f.String()+"; DNS left untouched", o.Err))
			}
		} else if prev := c.seenIPs[f]; prev != o.Addr {
			if prev.IsValid() {
				c.deps.Status.Event(runtime.EventNormal, "IPChanged", fmt.Sprintf("public %s changed %s -> %s", f, prev, o.Addr))
			}
			c.seenIPs[f] = o.Addr
		}
		details.IPs[f.String()] = oi
	}

	statuses := make([]*RecordStatus, len(recs))
	for i, r := range recs {
		st := c.records[r.key()]
		if st == nil {
			st = &RecordStatus{}
			c.records[r.key()] = st
		}
		st.Name, st.Type, st.Zone = r.Name, r.Type, r.Zone
		st.Desired = ""
		if o := obs[r.fam]; o.Err == nil && o.Addr.IsValid() {
			st.Desired = o.Addr.String()
		}
		statuses[i] = st
	}
	c.pruneRecords(recs)

	// 2. Credentials (read every time so re-auth needs no restart).
	token, terr := c.token()
	if terr != nil {
		problems = append(problems, terr)
		for _, st := range statuses {
			st.fail(terr.Reason, terr.Error())
		}
		return c.finish(details, statuses, problems, now, gen, obs)
	}

	// Cheap fast path: nothing changed since a recent full verify. A human or
	// a spec change ("manual", "config") wants the truth, so verify fully.
	if req.Reason != "manual" && req.Reason != "config" && len(problems) == 0 && c.lastFullOK && c.lastFullGen == gen &&
		now.Sub(c.lastFull) < fullVerifyEvery && sameIPs(obs, c.verifiedIPs) {
		details.FastPath = true
		return c.finish(details, statuses, nil, now, gen, obs)
	}

	// 3. Observe actual + converge.
	cl := c.cf.WithToken(token)
	deniedZones := map[string]bool{}
	for i, r := range recs {
		st := statuses[i]
		if deniedZones[r.Zone] {
			continue
		}
		if st.Desired == "" {
			st.fail(ReasonNoIPQuorum, "no trusted "+r.fam.String()+" address; record left untouched")
			continue
		}
		if err := c.reconcileRecord(ctx, cl, r, st, now); err != nil {
			st.fail(err.Reason, err.Error())
			problems = append(problems, err)
			if err.Reason == ReasonAuthFailed {
				// Token-wide failure: every later call would fail too. Otherwise
				// it is a permission error scoped to this zone: skip only that zone.
				wide := cloudflare.IsTokenWideError(err)
				for j := i + 1; j < len(recs); j++ {
					if wide || recs[j].Zone == r.Zone {
						statuses[j].fail(ReasonAuthFailed, "skipped: authentication failed")
					}
				}
				if wide {
					break
				}
				deniedZones[r.Zone] = true
			}
			continue
		}
		st.LastError = ""
	}
	return c.finish(details, statuses, problems, now, gen, obs)
}

func (c *controller) observeIPs(ctx context.Context, spec Spec, recs []managedRecord) map[family]observation {
	need := map[family]bool{}
	for _, r := range recs {
		need[r.fam] = true
	}
	if len(recs) == 0 {
		need[v4], need[v6] = spec.IPv4, spec.IPv6
	}
	out := map[family]observation{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for f, ok := range need {
		if !ok {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			var o observation
			switch {
			case f == v6 && spec.IPv6Interface != "":
				o = c.opts.observer.observeInterface(spec.IPv6Interface)
			case f == v6:
				o = c.opts.observer.observe(ctx, f, spec.Sources.IPv6, spec.Sources.Quorum)
			default:
				o = c.opts.observer.observe(ctx, f, spec.Sources.IPv4, spec.Sources.Quorum)
			}
			mu.Lock()
			out[f] = o
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

func (c *controller) token() (string, *ReconcileError) {
	if c.deps.Secrets == nil {
		return "", rerr(ReasonNoCredentials, hintAuth, errors.New("no secrets store"))
	}
	b, err := c.deps.Secrets.Get(secrets.CloudflareToken)
	switch {
	case errors.Is(err, secrets.ErrNotFound):
		return "", rerr(ReasonNoCredentials, hintAuth, errors.New("no Cloudflare token stored"))
	case err != nil:
		return "", rerr(ReasonNoCredentials, hintAuth, fmt.Errorf("read Cloudflare token: %w", err))
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", rerr(ReasonNoCredentials, hintAuth, errors.New("stored Cloudflare token is empty"))
	}
	return t, nil
}

func (c *controller) reconcileRecord(ctx context.Context, cl *cloudflare.Client, r managedRecord, st *RecordStatus, now time.Time) *ReconcileError {
	desired := st.Desired
	zoneID, err := c.zoneID(ctx, cl, r.Zone)
	if err != nil {
		return cfError(err, "resolve zone "+r.Zone)
	}
	found, err := cl.ListDNSRecords(ctx, zoneID, r.Name, r.Type)
	if ae, ok := cloudflare.AsAPIError(err); ok && (ae.IsNotFound() || ae.IsAuth()) {
		// Stale cached zone ID (deleted zone, or the token now belongs to
		// another account): invalidate and resolve once more.
		if ierr := c.cache.invalidate(r.Zone); ierr != nil {
			c.log.Warn("zone cache write failed", "err", ierr)
		}
		if zoneID, err = c.zoneID(ctx, cl, r.Zone); err != nil {
			return cfError(err, "resolve zone "+r.Zone)
		}
		found, err = cl.ListDNSRecords(ctx, zoneID, r.Name, r.Type)
	}
	if err != nil {
		return cfError(err, "list "+r.key())
	}

	switch len(found) {
	case 0:
		st.RecordID, st.Current = "", ""
		if !r.Create {
			return rerr(ReasonRecordMissing, fmt.Sprintf("create %s %s in Cloudflare or set create: true", r.Name, r.Type),
				fmt.Errorf("%s %s does not exist in zone %s", r.Name, r.Type, r.Zone))
		}
		if c.deps.DryRun {
			st.InSync, st.Reason = false, ReasonDryRun
			c.note(r.key(), runtime.EventNormal, "WouldCreate", fmt.Sprintf("would create %s %s %s (dry-run)", r.Name, r.Type, desired))
			return nil
		}
		created, err := cl.CreateDNSRecord(ctx, zoneID, cloudflare.DNSRecord{
			Name: r.Name, Type: r.Type, Content: desired, Proxied: r.Proxied, TTL: r.TTL,
		})
		if err != nil {
			return cfError(err, "create "+r.key())
		}
		if verr := c.verify(ctx, cl, zoneID, created.ID, desired, st); verr != nil {
			return verr
		}
		st.LastChanged = &now
		c.event(runtime.EventNormal, "Created", fmt.Sprintf("Created %s %s %s", r.Name, r.Type, desired))
		return nil

	case 1:
		cur := found[0]
		st.RecordID, st.Current = cur.ID, cur.Content
		if sameAddr(cur.Content, desired) {
			st.InSync, st.Reason = true, ReasonInSync
			return nil
		}
		if c.deps.DryRun {
			st.InSync, st.Reason = false, ReasonDryRun
			c.note(r.key(), runtime.EventNormal, "WouldUpdate", fmt.Sprintf("would update %s %s %s -> %s (dry-run)", r.Name, r.Type, cur.Content, desired))
			return nil
		}
		if _, err := cl.PatchDNSRecordContent(ctx, zoneID, cur.ID, desired); err != nil {
			return cfError(err, "update "+r.key())
		}
		if verr := c.verify(ctx, cl, zoneID, cur.ID, desired, st); verr != nil {
			return verr
		}
		st.LastChanged = &now
		c.event(runtime.EventNormal, "Updated", fmt.Sprintf("Updated %s %s %s -> %s", r.Name, r.Type, cur.Content, desired))
		return nil

	default:
		ids := make([]string, len(found))
		for i, f := range found {
			ids[i] = f.ID + "=" + f.Content
		}
		st.RecordID, st.Current = "", ""
		return rerr(ReasonAmbiguousRecord, "delete the duplicates in Cloudflare so exactly one remains",
			fmt.Errorf("%d records match %s %s (%s); refusing to pick one", len(found), r.Name, r.Type, strings.Join(ids, ", ")))
	}
}

// verify re-reads the record after a write.
func (c *controller) verify(ctx context.Context, cl *cloudflare.Client, zoneID, id, desired string, st *RecordStatus) *ReconcileError {
	got, err := cl.GetDNSRecord(ctx, zoneID, id)
	if err != nil {
		return cfError(err, "verify "+st.Name)
	}
	st.RecordID, st.Current = got.ID, got.Content
	if !sameAddr(got.Content, desired) {
		return rerr(ReasonCloudflareError, "", fmt.Errorf("verify %s %s: content is %q after write, want %q", st.Name, st.Type, got.Content, desired))
	}
	st.InSync, st.Reason = true, ReasonInSync
	return nil
}

func (c *controller) zoneID(ctx context.Context, cl *cloudflare.Client, zone string) (string, error) {
	if id, ok := c.cache.get(zone); ok {
		return id, nil
	}
	id, err := cl.ZoneIDByName(ctx, zone)
	if err != nil {
		return "", err
	}
	if err := c.cache.set(zone, id); err != nil {
		c.log.Warn("zone cache write failed", "err", err)
	}
	return id, nil
}

func cfError(err error, what string) *ReconcileError {
	err = fmt.Errorf("%s: %w", what, err)
	switch {
	case cloudflare.IsAuthError(err):
		return rerr(ReasonAuthFailed, hintAuth, err)
	case errors.Is(err, cloudflare.ErrAmbiguousZone):
		return rerr(ReasonAmbiguousZone, "more than one active zone has this name (token spans several accounts); use a token scoped to one account/zone", err)
	case errors.Is(err, cloudflare.ErrNotFound):
		return rerr(ReasonZoneNotFound, "check the zone name and that the token has Zone:Read on it", err)
	default:
		return rerr(ReasonCloudflareError, "", err)
	}
}

// finish publishes details + conditions and records fast-path bookkeeping.
func (c *controller) finish(d Details, statuses []*RecordStatus, problems []*ReconcileError, now time.Time, gen uint64, obs map[family]observation) (runtime.Result, error) {
	d.Records = make([]RecordStatus, len(statuses))
	pending := 0
	for i, st := range statuses {
		d.Records[i] = *st
		if st.Reason == ReasonDryRun {
			pending++
		}
	}

	if !d.FastPath {
		if len(problems) == 0 && pending == 0 {
			c.lastFull, c.lastFullGen, c.lastFullOK = now, gen, true
			c.verifiedIPs = map[family]netip.Addr{}
			for f, o := range obs {
				c.verifiedIPs[f] = o.Addr
			}
		} else {
			c.lastFullOK = false
		}
	}
	if c.lastFullOK {
		t := c.lastFull
		d.LastFullVerify = &t
	}
	d.Zones = c.cache.snapshot()
	c.deps.Status.SetDetails(d)

	set := func(typ string, s runtime.ConditionStatus, reason, msg string) {
		c.deps.Status.SetCondition(runtime.Condition{Type: typ, Status: s, Reason: reason, Message: msg, LastTransitionTime: now})
	}

	if len(problems) > 0 {
		top := problems[0]
		for _, r := range reasonPriority {
			if i := slices.IndexFunc(problems, func(p *ReconcileError) bool { return p.Reason == r }); i >= 0 {
				top = problems[i]
				break
			}
		}
		msg := top.Error()
		if len(problems) > 1 {
			msg += fmt.Sprintf(" (+%d more)", len(problems)-1)
		}
		if top.Hint != "" {
			msg += "; hint: " + top.Hint
		}
		set(runtime.ConditionReady, runtime.ConditionFalse, top.Reason, msg)
		set(runtime.ConditionDegraded, runtime.ConditionTrue, top.Reason, msg)
		c.note("_problem", runtime.EventWarning, top.Reason, msg)
		c.log.Warn("reconcile failed", "reason", top.Reason, "err", top.Err, "problems", len(problems))
		var ra time.Duration
		for _, pr := range problems {
			var h runtime.RetryAfterError
			if errors.As(pr.Err, &h) {
				ra = max(ra, h.RetryAfter())
			}
		}
		out := *top
		out.retryAfter = ra
		return runtime.Result{}, &out
	}
	delete(c.lastNotes, "_problem")

	if pending > 0 {
		msg := fmt.Sprintf("dry-run: %d of %s would change", pending, records(len(statuses)))
		// Pending writes are the expected outcome of a dry run, not a fault:
		// the controller is healthy, it just was told not to write.
		set(runtime.ConditionReady, runtime.ConditionTrue, ReasonDryRun, msg)
		set(runtime.ConditionDegraded, runtime.ConditionFalse, ReasonDryRun, "")
		return runtime.Result{}, nil
	}

	// No relative time in the message: it would change (and be persisted) on
	// every fast-path run. Details.LastFullVerify has the time.
	msg := records(len(statuses)) + " in sync"
	set(runtime.ConditionReady, runtime.ConditionTrue, ReasonInSync, msg)
	set(runtime.ConditionDegraded, runtime.ConditionFalse, ReasonInSync, "")
	// Re-verify fully within the hour even if the resync interval is longer.
	next := time.Duration(0)
	if left := fullVerifyEvery - now.Sub(c.lastFull); left > 0 && left < c.ResyncInterval() {
		next = left
	}
	return runtime.Result{RequeueAfter: next}, nil
}

func (c *controller) event(kind runtime.EventKind, reason, msg string) {
	c.log.Info(msg, "reason", reason)
	c.deps.Status.Event(kind, reason, msg)
}

// note emits an event only when msg differs from the last one for key.
func (c *controller) note(key string, kind runtime.EventKind, reason, msg string) {
	if c.lastNotes[key] == msg {
		return
	}
	c.lastNotes[key] = msg
	c.event(kind, reason, msg)
}

func (c *controller) pruneRecords(recs []managedRecord) {
	keep := make(map[string]bool, len(recs))
	for _, r := range recs {
		keep[r.key()] = true
	}
	for k := range c.records {
		if !keep[k] {
			delete(c.records, k)
			delete(c.lastNotes, k)
		}
	}
}

func sameIPs(obs map[family]observation, verified map[family]netip.Addr) bool {
	if len(obs) != len(verified) {
		return false
	}
	for f, o := range obs {
		if v, ok := verified[f]; !ok || v != o.Addr {
			return false
		}
	}
	return true
}

func sameAddr(content, desired string) bool {
	a, err1 := netip.ParseAddr(strings.TrimSpace(content))
	b, err2 := netip.ParseAddr(desired)
	return err1 == nil && err2 == nil && a.Unmap() == b.Unmap()
}

// records counts records in words: "1 record", "2 records".
func records(n int) string {
	if n == 1 {
		return "1 record"
	}
	return fmt.Sprintf("%d records", n)
}

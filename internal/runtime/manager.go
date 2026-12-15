package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/procstat"
	"github.com/cristiansteib/hearthctl/internal/providers/cloudflare"
	"github.com/cristiansteib/hearthctl/internal/secrets"
	"github.com/cristiansteib/hearthctl/internal/systemd"
)

var (
	ErrUnknownController  = errors.New("unknown controller")
	ErrControllerDisabled = errors.New("controller is disabled")
	// ErrControllerNotRunning: enabled, but it could not be started (e.g. its
	// spec was never valid). See the controller's InvalidSpec condition.
	ErrControllerNotRunning = errors.New("controller is enabled but not running")
	// ErrTriggerTimeout: Trigger's wait elapsed before the reconcile finished.
	ErrTriggerTimeout = errors.New("timed out waiting for reconcile")
	ErrNotRunning     = errors.New("manager is not running")
	// ErrInvalidSpec: the controller's current spec was rejected by Configure.
	ErrInvalidSpec = errors.New("invalid controller spec")
	// ErrTooManySecrets: storing a new secret would exceed MaxSecrets.
	ErrTooManySecrets = errors.New("too many stored secrets")
	// ErrNoSecrets: the manager has no secrets store configured.
	ErrNoSecrets = errors.New("no secrets store configured")
)

// checkTimeout bounds the single reconcile run by Check.
const checkTimeout = 60 * time.Second

// MaxSecrets caps the number of stored secrets.
const MaxSecrets = 32

type ManagerOptions struct {
	Paths   config.Paths
	Secrets secrets.Store
	Log     *slog.Logger
	DryRun  bool // --dry-run on daemon: forces all controllers
	Version string
	// StartupWarning, if set, is recorded as a Warning event at start
	// (e.g. controller isolation unavailable).
	StartupWarning string
	// LogLevel, if set, is updated from daemon.logLevel on every (re)load.
	LogLevel *slog.LevelVar
	// Spawn, if set, runs every controller in its own process started by it
	// (see remote.go). Nil runs controllers in-process (tests, `check`).
	Spawn SpawnFunc
	// StartProcess, if set, starts a spawned process (default cmd.Start).
	StartProcess func(*exec.Cmd) error
}

// HealthInfo is the API-agnostic daemon health; api.Server maps it to api.Health.
type HealthInfo struct {
	StartedAt     time.Time
	ConfigLoaded  time.Time
	ConfigError   string
	DryRun        bool
	Running       int
	SystemdNotify bool
	ConfigPath    string
	// ReconcilesOK counts successful reconciles (any controller) since start.
	ReconcilesOK int64
	// Process is the daemon process's own CPU and memory use (not its
	// controller processes), when /proc is readable.
	Process *ProcessStats
}

// tunables are unexported knobs, overridden by tests.
type tunables struct {
	queue            queueConfig
	reconcileTimeout time.Duration
	watchdogGrace    time.Duration // extra time past reconcileTimeout before a worker counts as stuck
	loopStale        time.Duration // main loop counts as stuck after this without a beat
	loopTick         time.Duration
	sourceBackoff    time.Duration
	sourceBackoffMax time.Duration
	stopTimeout      time.Duration
	persistDebounce  time.Duration
	defaultResync    time.Duration
	processGrace     time.Duration // a controller process's time to answer a cancel or exit
}

func defaultTunables() tunables {
	return tunables{
		queue:            defaultQueueConfig(),
		reconcileTimeout: 2 * time.Minute,
		watchdogGrace:    30 * time.Second,
		loopStale:        time.Minute,
		loopTick:         5 * time.Second,
		sourceBackoff:    time.Second,
		sourceBackoffMax: time.Minute,
		stopTimeout:      10 * time.Second,
		persistDebounce:  time.Second,
		defaultResync:    5 * time.Minute,
		processGrace:     5 * time.Second,
	}
}

// Manager is the controller manager. Only the main loop (Run) mutates the
// controller set; API-facing methods are safe for concurrent use.
type Manager struct {
	opts      ManagerOptions
	log       *slog.Logger
	tun       tunables
	regs      map[string]Registration
	book      *statusBook
	startedAt time.Time

	notify     func(string) (bool, error)
	wdInterval func() (time.Duration, bool)

	mu        sync.RWMutex
	cfg       *config.Config // last good config
	cfgLoaded time.Time
	cfgErr    string
	runners   map[string]*runner
	zombies   []*runner // workers that ignored cancellation; still watched by the watchdog

	running   atomic.Bool
	sdNotify  atomic.Bool
	loopBeat  atomic.Int64 // monotonic offset (ns since monoBase)
	monoBase  time.Time    // carries a monotonic reading; immune to wall-clock steps
	monoNow   func() time.Duration
	reconcOK  atomic.Int64
	self      procstat.Tracker
	putMu     sync.Mutex // serializes PutSecret (cap check + write)
	reloadReq chan chan error
	fsChange  chan struct{}
	done      chan struct{}
}

// runner is one started controller.
type runner struct {
	name   string
	ctrl   Controller
	core   *statusCore
	q      *workQueue
	log    *slog.Logger
	dryRun bool
	cancel context.CancelFunc
	exited chan struct{} // closed when the worker and all sources returned
	scope  *secretScope  // the secrets its current spec refers to
	// timeout bounds one Reconcile (Registration.ReconcileTimeout or the default).
	timeout time.Duration

	specKey string // last spec handed to Configure (main loop only)
	resync  atomic.Int64

	pendMu  sync.Mutex
	pending *config.ControllerConfig // spec to Configure before the next reconcile

	busySince atomic.Int64 // monotonic offset (ns, >=1) while inside Reconcile, else 0

	finMu    sync.Mutex
	finished uint64        // seq of the last completed reconcile
	finCh    chan struct{} // closed and replaced on every completion
}

func NewManager(opts ManagerOptions) *Manager {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	m := &Manager{
		opts:       opts,
		log:        opts.Log,
		tun:        defaultTunables(),
		regs:       Registered(),
		book:       newStatusBook(filepath.Join(opts.Paths.State, "status.jsonc"), opts.Log),
		notify:     systemd.Notify,
		wdInterval: systemd.WatchdogInterval,
		cfg:        config.Default(),
		runners:    map[string]*runner{},
		reloadReq:  make(chan chan error),
		fsChange:   make(chan struct{}, 1),
		done:       make(chan struct{}),
		monoBase:   time.Now(),
	}
	m.monoNow = func() time.Duration { return time.Since(m.monoBase) }
	return m
}

// Run loads config, starts enabled controllers and supervises them until ctx
// is cancelled. It does not start the API server (the daemon command does).
func (m *Manager) Run(ctx context.Context) error {
	if !m.running.CompareAndSwap(false, true) {
		return errors.New("manager already running")
	}
	defer close(m.done)
	m.mu.Lock()
	m.startedAt = time.Now()
	m.mu.Unlock()
	m.loopBeat.Store(m.mono())

	if err := os.MkdirAll(m.opts.Paths.State, 0o700); err != nil {
		return fmt.Errorf("state dir: %w", err)
	}
	var lastAlive time.Time // the status file is written while the daemon runs
	if fi, err := os.Stat(m.book.path); err == nil {
		lastAlive = fi.ModTime()
	}
	if err := m.book.load(); err != nil {
		m.log.Warn("ignoring unreadable status file", "err", err)
	}
	if !m.opts.DryRun {
		m.book.events.add(Event{Time: time.Now(), Controller: NotifySource, Kind: EventNormal,
			Reason: ReasonStarted, Message: startedMessage(m.opts.Version, lastAlive, time.Now())})
		if m.opts.StartupWarning != "" {
			m.book.events.add(Event{Time: time.Now(), Controller: NotifySource, Kind: EventWarning,
				Reason: ReasonNotIsolated, Message: m.opts.StartupWarning})
		}
	}
	for name, r := range m.regs {
		m.book.core(name, r.Description)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var bg sync.WaitGroup
	bg.Go(func() { m.book.persist(ctx, m.tun.persistDebounce) })

	_ = m.reload(ctx) // a bad initial config is reported via Health, not fatal

	sent, err := m.notify("STATUS=" + m.summary()) // READY=1 is sent by the daemon once the API socket listens
	if err != nil {
		m.log.Warn("sd_notify failed", "err", err)
	}
	m.sdNotify.Store(sent)

	bg.Go(func() { m.watchdog(ctx) })
	bg.Go(func() { m.sampleSelf(ctx) })
	bg.Go(func() {
		supervise(ctx, m.log, "config-watch", m.tun.sourceBackoff, m.tun.sourceBackoffMax, func(ctx context.Context) error {
			return config.Watch(ctx, m.opts.Paths.Config, func() {
				select {
				case m.fsChange <- struct{}{}:
				default:
				}
			})
		})
	})

	m.loop(ctx)

	_, _ = m.notify("STOPPING=1")
	m.log.Info("shutting down")
	m.stopAll()
	cancel()
	bg.Wait() // persister flushes on exit
	return nil
}

func (m *Manager) loop(ctx context.Context) {
	tick := time.NewTicker(m.tun.loopTick)
	defer tick.Stop()
	lastStatus := ""
	for {
		m.loopBeat.Store(m.mono())
		select {
		case <-ctx.Done():
			return
		case ch := <-m.reloadReq:
			ch <- m.reload(ctx)
		case <-m.fsChange:
			_ = m.reload(ctx)
		case <-tick.C:
			if !m.sdNotify.Load() {
				continue
			}
			if s := m.summary(); s != lastStatus {
				lastStatus = s
				_, _ = m.notify("STATUS=" + s)
			}
		}
	}
}

// Reload re-reads the config file now. On error the previous config stays
// active and the error is exposed via Health().ConfigError.
func (m *Manager) Reload() error {
	if !m.running.Load() {
		return ErrNotRunning
	}
	ch := make(chan error, 1)
	select {
	case m.reloadReq <- ch:
	case <-m.done:
		return ErrNotRunning
	}
	select {
	case err := <-ch:
		return err
	case <-m.done:
		return ErrNotRunning
	}
}

// reload runs on the main loop only.
func (m *Manager) reload(ctx context.Context) error {
	cfg, err := config.Load(m.opts.Paths.Config)
	if err != nil {
		m.mu.Lock()
		m.cfgErr = err.Error()
		m.mu.Unlock()
		m.log.Error("config invalid, keeping previous", "path", m.opts.Paths.Config, "err", err)
		return err
	}
	m.mu.Lock()
	m.cfg, m.cfgLoaded, m.cfgErr = cfg, time.Now(), ""
	m.mu.Unlock()
	if m.opts.LogLevel != nil && cfg.Daemon.LogLevel != "" {
		var lvl slog.Level
		if err := lvl.UnmarshalText([]byte(cfg.Daemon.LogLevel)); err == nil {
			m.opts.LogLevel.Set(lvl)
		}
	}
	m.apply(ctx, cfg)
	return nil
}

// apply converges the running controller set toward cfg (level-based).
func (m *Manager) apply(ctx context.Context, cfg *config.Config) {
	for name := range cfg.Controllers {
		if _, ok := m.regs[name]; !ok {
			m.log.Warn("config references unknown controller; ignored", "controller", name)
		}
	}
	for _, name := range m.names() {
		cc := cfg.Controller(name)
		dry := m.opts.DryRun || cfg.Daemon.DryRun || cc.DryRun
		m.mu.RLock()
		r := m.runners[name]
		m.mu.RUnlock()

		if r != nil && (!cc.Enabled || r.dryRun != dry) {
			// DryRun is baked into Deps, so a change means a restart.
			m.stop(r)
			r = nil
		}
		core := m.book.core(name, m.regs[name].Description)
		switch {
		case !cc.Enabled:
			core.setRuntime(false, false, dry)
		case r == nil:
			m.start(ctx, m.regs[name], cc, dry)
		case specKey(cc) != r.specKey:
			r.specKey = specKey(cc)
			r.pendMu.Lock()
			r.pending = &cc
			r.pendMu.Unlock()
			r.q.AddNow(Request{Key: DefaultKey, Reason: "config"})
		}
	}
}

func (m *Manager) start(ctx context.Context, reg Registration, cc config.ControllerConfig, dry bool) {
	log := m.log.With("controller", reg.Name)
	core := m.book.core(reg.Name, reg.Description)
	core.setRuntime(true, false, dry)

	stateDir := filepath.Join(m.opts.Paths.State, reg.Name)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		core.setSpecError(fmt.Errorf("state dir: %w", err))
		return
	}
	scope := newSecretScope(m.opts.Secrets, reg)
	deps := Deps{Log: log, Status: core, Secrets: scope, StateDir: stateDir, DryRun: dry, Events: m}
	if reg.Process == ProcessInDaemon {
		deps.Daemon = m
	}
	ctrl, err := m.instantiate(log, reg, cc, deps, scope)
	var srcs []Source
	if err == nil {
		err = safeCall(log, "sources", func() error { srcs = ctrl.Sources(); return nil })
	}
	if err != nil {
		log.Error("controller not started", "err", err)
		core.setSpecError(err)
		return
	}
	core.setSpecError(nil)

	rctx, cancel := context.WithCancel(ctx)
	r := &runner{
		name: reg.Name, ctrl: ctrl, core: core, log: log, dryRun: dry,
		q: newWorkQueue(m.tun.queue), cancel: cancel, exited: make(chan struct{}),
		specKey: specKey(cc), finCh: make(chan struct{}), scope: scope,
		timeout: cmp.Or(reg.ReconcileTimeout, m.tun.reconcileTimeout),
	}
	r.resync.Store(int64(m.resyncOf(r)))

	var wg sync.WaitGroup
	wg.Go(func() { m.work(rctx, r) })
	addSource := func(s Source, enqueue func(Request)) {
		wg.Go(func() {
			supervise(rctx, log, s.Name(), m.tun.sourceBackoff, m.tun.sourceBackoffMax, func(ctx context.Context) error {
				return s.Start(ctx, enqueue)
			})
		})
	}
	addSource(resyncSource{interval: func() time.Duration { return time.Duration(r.resync.Load()) }}, r.q.AddIfIdle)
	for _, s := range srcs {
		addSource(s, r.q.Add)
	}
	if len(reg.Watches) > 0 {
		unwatch := m.watchSource(reg.Name, reg.Watches, r.q.Add)
		wg.Go(func() { <-rctx.Done(); unwatch() })
	}
	go func() { wg.Wait(); close(r.exited) }()

	r.q.Add(Request{Key: DefaultKey, Reason: "start"})
	m.mu.Lock()
	m.runners[reg.Name] = r
	m.mu.Unlock()
	core.setRuntime(true, true, dry)
	log.Info("controller started", "dryRun", dry)
}

// instantiate builds a controller with reg's factory, or a process proxy
// when Spawn is set (unless it runs in the daemon), and configures it from
// cc; scope then allows the secrets that spec refers to.
func (m *Manager) instantiate(log *slog.Logger, reg Registration, cc config.ControllerConfig, deps Deps, scope *secretScope) (Controller, error) {
	var ctrl Controller
	err := safeCall(log, "factory", func() error {
		if m.opts.Spawn != nil && reg.Process != ProcessInDaemon {
			rc := newRemoteController(reg, deps, m.opts.Spawn, m.logLevel)
			rc.startProcess = m.opts.StartProcess
			rc.grace = m.tun.processGrace
			if reg.Process == ProcessOnDemand {
				rc.idle = cmp.Or(reg.IdleExit, defaultIdleExit)
			}
			ctrl = rc
			return nil
		}
		ctrl = reg.Factory(deps)
		if ctrl == nil {
			return errors.New("factory returned nil")
		}
		return nil
	})
	if err == nil {
		err = safeCall(log, "configure", func() error { return ctrl.Configure(decoder(cc)) })
	}
	if err == nil {
		err = scope.update(decoder(cc))
	}
	if err != nil {
		closeController(ctrl)
	}
	return ctrl, err
}

// defaultIdleExit is how long an on-demand controller process outlives its
// last reconcile.
const defaultIdleExit = 30 * time.Second

// closeController ends a controller's process, if it has one.
func closeController(c Controller) {
	if cl, ok := c.(io.Closer); ok {
		_ = cl.Close()
	}
}

func (m *Manager) logLevel() string {
	if m.opts.LogLevel == nil {
		return ""
	}
	return m.opts.LogLevel.Level().String()
}

// sampleSelf measures the daemon process every few seconds.
func (m *Manager) sampleSelf(ctx context.Context) {
	m.self.Attach(os.Getpid(), false)
	if m.self.Sample() != nil {
		return // no /proc: no figures
	}
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = m.self.Sample()
		}
	}
}

// withProcess adds the live process figures of name's controller to s.
func (m *Manager) withProcess(s ControllerStatus) ControllerStatus {
	m.mu.RLock()
	r := m.runners[s.Name]
	m.mu.RUnlock()
	if r == nil {
		return s
	}
	if ps, ok := r.ctrl.(ProcessStatser); ok {
		if st, ok := ps.ProcessStats(); ok {
			s.Process = &st
		}
	}
	return s
}

// stop cancels r and waits up to stopTimeout. A worker that ignores
// cancellation is abandoned but stays visible to the watchdog.
func (m *Manager) stop(r *runner) {
	m.mu.Lock()
	delete(m.runners, r.name)
	m.mu.Unlock()
	r.cancel()
	r.q.ShutDown()
	select {
	case <-r.exited:
		r.log.Info("controller stopped")
	case <-time.After(m.tun.stopTimeout):
		r.log.Error("controller did not stop in time; abandoning it")
		m.mu.Lock()
		m.zombies = append(m.zombies, r)
		m.mu.Unlock()
	}
	closeController(r.ctrl)
	r.core.setRuntime(false, false, r.dryRun)
}

// stopAll stops every runner concurrently (bounded by stopTimeout each).
func (m *Manager) stopAll() {
	m.mu.RLock()
	rs := make([]*runner, 0, len(m.runners))
	for _, r := range m.runners {
		rs = append(rs, r)
	}
	m.mu.RUnlock()
	var wg sync.WaitGroup
	for _, r := range rs {
		wg.Go(func() { m.stop(r) })
	}
	wg.Wait()
}

// work is the single worker goroutine of a controller. Configure, Reconcile
// and ResyncInterval are only ever called from here (after start), so
// controllers need no locking between them.
func (m *Manager) work(ctx context.Context, r *runner) {
	for {
		req, seq, ok := r.q.Get(ctx)
		if !ok {
			return
		}
		m.applyPending(r)
		m.reconcile(ctx, r, req)
		r.q.Done(req.Key)
		r.finMu.Lock()
		r.finished = seq
		close(r.finCh)
		r.finCh = make(chan struct{})
		r.finMu.Unlock()
	}
}

func (m *Manager) applyPending(r *runner) {
	r.pendMu.Lock()
	cc := r.pending
	r.pending = nil
	r.pendMu.Unlock()
	if cc == nil {
		return
	}
	err := safeCall(r.log, "configure", func() error { return r.ctrl.Configure(decoder(*cc)) })
	if err == nil {
		err = r.scope.update(decoder(*cc))
	}
	if err != nil {
		r.log.Warn("spec rejected; keeping previous", "err", err)
	}
	r.core.setSpecError(err)
	r.resync.Store(int64(m.resyncOf(r)))
}

func (m *Manager) reconcile(ctx context.Context, r *runner, req Request) {
	r.busySince.Store(m.mono())
	defer r.busySince.Store(0)
	r.core.beginReconcile()

	rctx, cancel := context.WithTimeout(ctx, r.timeout)
	var res Result
	start := time.Now()
	err := safeCall(r.log, "reconcile", func() (err error) {
		res, err = r.ctrl.Reconcile(rctx, req)
		return err
	})
	cancel()
	if err != nil && ctx.Err() != nil {
		return // shutting down; not a controller failure
	}
	if err != nil {
		d := r.q.Backoff(req.Key)
		d = retryDelay(d, err)
		r.q.AddAfter(Request{Key: req.Key, Reason: "retry"}, d)
		r.core.recordFailure(err, time.Now().Add(d))
		r.log.Warn("reconcile failed", "key", req.Key, "reason", req.Reason, "err", err, "retryIn", d.Round(time.Millisecond))
		return
	}
	r.q.Forget(req.Key)
	m.reconcOK.Add(1)
	d := res.RequeueAfter
	if d <= 0 {
		d = time.Duration(r.resync.Load())
	}
	// The next run is periodic: do not carry over "manual"/"config", which
	// would make every later reconcile do the expensive full verification.
	r.q.AddAfter(Request{Key: req.Key, Reason: "resync"}, d)
	r.core.recordSuccess(time.Now().Add(d))
	r.log.Debug("reconciled", "key", req.Key, "reason", req.Reason, "took", time.Since(start).Round(time.Millisecond), "next", d)
}

func (m *Manager) resyncOf(r *runner) time.Duration {
	var d time.Duration
	_ = safeCall(r.log, "resync-interval", func() error { d = r.ctrl.ResyncInterval(); return nil })
	if d <= 0 {
		d = m.tun.defaultResync
	}
	return d
}

// ---- watchdog ----

// maxRetryAfter caps a controller-supplied retry hint.
const maxRetryAfter = time.Hour

// retryDelay is max(backoff, the error's RetryAfter hint capped at maxRetryAfter).
func retryDelay(backoff time.Duration, err error) time.Duration {
	var ra RetryAfterError
	if errors.As(err, &ra) {
		return max(backoff, min(ra.RetryAfter(), maxRetryAfter))
	}
	return backoff
}

// mono returns nanoseconds since the manager's monotonic base (always >= 1).
func (m *Manager) mono() int64 { return max(int64(m.monoNow()), 1) }

// watchdog pings WATCHDOG=1 only while the main loop and every worker are
// responsive; otherwise systemd kills and restarts the daemon.
func (m *Manager) watchdog(ctx context.Context) {
	usec, ok := m.wdInterval()
	if !ok {
		return
	}
	iv := usec / 2
	m.mu.RLock()
	if o := m.cfg.Daemon.WatchdogInterval; o > 0 && o < usec {
		iv = o
	}
	m.mu.RUnlock()
	t := time.NewTicker(iv)
	defer t.Stop()
	warned := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if why := m.stuck(); why != "" {
			if !warned {
				m.log.Error("withholding watchdog ping; systemd will restart the daemon", "why", why)
				warned = true
			}
			continue
		}
		warned = false
		_, _ = m.notify("WATCHDOG=1")
	}
}

// stuck returns a reason when something is unresponsive, else "".
func (m *Manager) stuck() string {
	now := m.mono()
	if last := m.loopBeat.Load(); time.Duration(now-last) > m.tun.loopStale {
		return "main loop unresponsive for " + time.Duration(now-last).Round(time.Second).String()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	check := func(r *runner) string {
		limit := cmp.Or(r.timeout, m.tun.reconcileTimeout) + m.tun.watchdogGrace
		if b := r.busySince.Load(); b != 0 && time.Duration(now-b) > limit {
			return "controller " + r.name + " stuck in Reconcile"
		}
		return ""
	}
	for _, r := range m.runners {
		if s := check(r); s != "" {
			return s
		}
	}
	for _, r := range m.zombies {
		select {
		case <-r.exited:
		default:
			if s := check(r); s != "" {
				return s
			}
		}
	}
	return ""
}

// summary is the systemd STATUS= line.
func (m *Manager) summary() string {
	var parts []string
	n := 0
	for _, s := range m.Statuses() {
		if s.Enabled {
			n++
			parts = append(parts, s.Name+" "+string(s.Phase))
		}
	}
	out := fmt.Sprintf("%d controllers", n)
	if len(parts) > 0 {
		out += ", " + strings.Join(parts, ", ")
	}
	m.mu.RLock()
	cfgErr := m.cfgErr
	m.mu.RUnlock()
	if cfgErr != "" {
		out += "; config error (previous config active)"
	}
	return out
}

// ---- API-facing accessors ----

func (m *Manager) Health() HealthInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return HealthInfo{
		StartedAt:     m.startedAt,
		ConfigLoaded:  m.cfgLoaded,
		ConfigError:   m.cfgErr,
		DryRun:        m.opts.DryRun || m.cfg.Daemon.DryRun,
		Running:       len(m.runners),
		SystemdNotify: m.sdNotify.Load(),
		ConfigPath:    m.opts.Paths.Config,
		ReconcilesOK:  m.reconcOK.Load(),
		Process:       m.selfStats(),
	}
}

func (m *Manager) selfStats() *ProcessStats {
	if st, ok := m.self.Stats(); ok && st.MemoryBytes > 0 {
		return &st
	}
	return nil
}

// Statuses returns every compiled-in controller, sorted by name.
func (m *Manager) Statuses() []ControllerStatus {
	names := m.names()
	out := make([]ControllerStatus, 0, len(names))
	for _, n := range names {
		out = append(out, m.withProcess(m.book.core(n, m.regs[n].Description).snapshot()))
	}
	return out
}

func (m *Manager) Status(name string) (ControllerStatus, bool) {
	reg, ok := m.regs[name]
	if !ok {
		return ControllerStatus{}, false
	}
	return m.withProcess(m.book.core(name, reg.Description).snapshot()), true
}

// Trigger enqueues an immediate reconcile (bypassing error backoff). With
// wait > 0 it blocks until that reconcile completes, wait elapses
// (ErrTriggerTimeout) or ctx ends, and returns the resulting status.
func (m *Manager) Trigger(ctx context.Context, name string, wait time.Duration) (ControllerStatus, error) {
	if _, ok := m.regs[name]; !ok {
		return ControllerStatus{}, ErrUnknownController
	}
	m.mu.RLock()
	enabled := m.cfg.Controller(name).Enabled
	r := m.runners[name]
	m.mu.RUnlock()
	switch {
	case !enabled:
		return ControllerStatus{}, ErrControllerDisabled
	case r == nil:
		return ControllerStatus{}, ErrControllerNotRunning
	}
	seq := r.q.AddNow(Request{Key: DefaultKey, Reason: "manual"})
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for {
			r.finMu.Lock()
			done, ch := r.finished > seq, r.finCh
			r.finMu.Unlock()
			if done {
				break
			}
			select {
			case <-ch:
			case <-r.exited:
				return ControllerStatus{}, ErrControllerDisabled
			case <-timer.C:
				s, _ := m.Status(name)
				return s, ErrTriggerTimeout
			case <-ctx.Done():
				return ControllerStatus{}, ctx.Err()
			}
		}
	}
	s, _ := m.Status(name)
	return s, nil
}

// Events returns recent events, newest first; limit <= 0 means all.
func (m *Manager) Events(controller string, limit int) []Event {
	return m.book.events.list(controller, limit)
}

func (m *Manager) names() []string {
	names := make([]string, 0, len(m.regs))
	for n := range m.regs {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

func decoder(cc config.ControllerConfig) func(any) error {
	return func(v any) error { return config.DecodeSpec(cc, v) }
}

// specKey is a canonical form of a spec used to detect changes.
func specKey(cc config.ControllerConfig) string {
	if cc.Spec.Kind == 0 {
		return ""
	}
	b, err := yaml.Marshal(&cc.Spec)
	if err != nil {
		return fmt.Sprintf("unmarshalable:%p", &cc)
	}
	return string(b)
}

// ---- provider helpers ----

// CloudflareZones lists the Cloudflare zones the stored token can read. It
// returns secrets.ErrNotFound when no token is stored, ErrNoSecrets when the
// manager has no secrets store, and *cloudflare.APIError for API failures
// (cloudflare.IsAuthError distinguishes a rejected token).
func (m *Manager) CloudflareZones(ctx context.Context) ([]cloudflare.Zone, error) {
	st, err := m.secretStore()
	if err != nil {
		return nil, err
	}
	raw, err := st.Get(secrets.CloudflareToken)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return nil, fmt.Errorf("stored Cloudflare token is empty: %w", secrets.ErrNotFound)
	}
	zs, err := cloudflare.NewClient(token).ListZones(ctx)
	if err != nil {
		return nil, err
	}
	if zs == nil {
		zs = []cloudflare.Zone{}
	}
	return zs, nil
}

// ---- secrets (values never logged or returned) ----

// secretStore returns the secrets store, or ErrNoSecrets when none is configured.
func (m *Manager) secretStore() (secrets.Store, error) {
	if m.opts.Secrets == nil {
		return nil, ErrNoSecrets
	}
	return m.opts.Secrets, nil
}

// ListSecrets returns metadata for every stored secret.
func (m *Manager) ListSecrets() ([]secrets.Info, error) {
	st, err := m.secretStore()
	if err != nil {
		return nil, err
	}
	out, err := st.List()
	if out == nil {
		out = []secrets.Info{}
	}
	return out, err
}

// PutSecret stores a secret, then enqueues a reconcile of every running
// controller so a new credential takes effect immediately.
func (m *Manager) PutSecret(name string, value []byte) (secrets.Info, error) {
	st, err := m.secretStore()
	if err != nil {
		return secrets.Info{}, err
	}
	m.putMu.Lock()
	defer m.putMu.Unlock()
	if _, err := st.Stat(name); err != nil {
		// New name (or unreadable): enforce the cap.
		if list, lerr := st.List(); lerr == nil && len(list) >= MaxSecrets {
			return secrets.Info{}, fmt.Errorf("%w (limit %d); delete one first", ErrTooManySecrets, MaxSecrets)
		}
	}
	if err := st.Put(name, value); err != nil {
		return secrets.Info{}, err
	}
	info, err := st.Stat(name)
	if err != nil {
		return secrets.Info{}, err
	}
	m.log.Info("secret stored", "name", name)
	m.mu.RLock()
	for _, r := range m.runners {
		r.q.AddNow(Request{Key: DefaultKey, Reason: "secret"})
	}
	m.mu.RUnlock()
	return info, nil
}

// DeleteSecret removes a stored secret (secrets.ErrNotFound if absent).
func (m *Manager) DeleteSecret(name string) error {
	st, err := m.secretStore()
	if err != nil {
		return err
	}
	if err := st.Delete(name); err != nil {
		return err
	}
	m.log.Info("secret deleted", "name", name)
	return nil
}

// Check runs one dry-run reconcile on a fresh throwaway instance of the named
// controller, configured from the current config, and returns its status
// snapshot. The live controller and its persisted status are untouched, and
// it works even when the controller is disabled. A failing reconcile is
// reported in the snapshot (LastError, Phase); only a timeout, an unknown
// controller or an invalid spec are returned as errors.
func (m *Manager) Check(ctx context.Context, name string) (ControllerStatus, error) {
	reg, ok := m.regs[name]
	if !ok {
		return ControllerStatus{}, ErrUnknownController
	}
	m.mu.RLock()
	cc := m.cfg.Controller(name)
	m.mu.RUnlock()

	stateDir, err := os.MkdirTemp("", "hearthctl-check-*")
	if err != nil {
		return ControllerStatus{}, err
	}
	defer os.RemoveAll(stateDir)

	log := m.log.With("controller", name, "check", true)
	ms := NewMemoryStatus(name, reg.Description)
	scope := newSecretScope(m.opts.Secrets, reg)
	ctrl, err := m.instantiate(log, reg, cc, Deps{Log: log, Status: ms, Secrets: scope, StateDir: stateDir, DryRun: true, Events: m}, scope)
	if err != nil {
		return ControllerStatus{}, fmt.Errorf("%w: %v", ErrInvalidSpec, err)
	}
	defer closeController(ctrl)

	rctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	rerr := safeCall(log, "reconcile", func() error {
		_, err := ctrl.Reconcile(rctx, Request{Key: DefaultKey, Reason: "check"})
		return err
	})
	if rerr != nil && (errors.Is(rerr, context.DeadlineExceeded) || errors.Is(rerr, context.Canceled)) && rctx.Err() != nil {
		return ControllerStatus{}, rerr
	}
	if rerr != nil {
		ms.core.recordFailure(rerr, time.Now())
	} else {
		ms.core.recordSuccess(time.Now())
	}
	st := ms.Snapshot()
	st.NextReconcileTime = nil
	st.DryRun, st.Enabled = true, cc.Enabled
	return st, nil
}

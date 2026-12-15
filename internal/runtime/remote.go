package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/procstat"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Process isolation: with ManagerOptions.Spawn set, each controller runs in
// its own child process (the same binary, re-executed as a controller host),
// so a crash, leak or hang in one controller cannot take down the daemon or
// another controller, and each one's CPU and memory are measured on its own.
//
// The manager is unchanged: it drives a remoteController, a Controller proxy
// that forwards Configure and Reconcile to the child over its stdin/stdout,
// one JSON object per line. The child sends status (conditions, details,
// events) and source events back on the same stream, always before the reply
// to the call that caused them, so the manager sees them in order.

// ProcessStats is a controller process's (or the daemon's) resource use.
type ProcessStats = procstat.Stats

// SpawnFunc returns the command that runs the controller host for name. The
// manager connects stdin and stdout; the command's stderr should be the
// daemon's, so the child's logs reach the journal.
type SpawnFunc func(name string) *exec.Cmd

// ProcessStatser is implemented by controllers that run in their own process.
type ProcessStatser interface {
	ProcessStats() (ProcessStats, bool)
}

// hostProtocol is bumped on any incompatible change to wireMsg.
const hostProtocol = 2

// wireMsg is one line of the parent/child protocol.
type wireMsg struct {
	ID uint64 `json:"id,omitempty"`
	Op string `json:"op"`

	// parent -> child
	Protocol int      `json:"protocol,omitempty"` // init
	Name     string   `json:"name,omitempty"`     // init
	DryRun   bool     `json:"dryRun,omitempty"`   // init
	StateDir string   `json:"stateDir,omitempty"` // init
	LogLevel string   `json:"logLevel,omitempty"` // init, configure
	Spec     *string  `json:"spec,omitempty"`     // init, configure: YAML; nil means no spec
	Req      *Request `json:"req,omitempty"`      // reconcile, enqueue

	// child -> parent requests (getSecret, getEvents) and their answers
	Secret string     `json:"secret,omitempty"` // getSecret: name
	Value  []byte     `json:"value,omitempty"`  // answer to getSecret
	Since  *time.Time `json:"since,omitempty"`  // getEvents
	Events []Event    `json:"events,omitempty"` // answer to getEvents

	// child -> parent
	Err          string          `json:"err,omitempty"`
	ErrKind      string          `json:"errKind,omitempty"` // "canceled", "deadline"
	RetryAfter   time.Duration   `json:"retryAfter,omitempty"`
	RequeueAfter time.Duration   `json:"requeueAfter,omitempty"`
	Resync       time.Duration   `json:"resync,omitempty"`
	Cond         *Condition      `json:"cond,omitempty"`
	Details      json.RawMessage `json:"details,omitempty"`
	Stable       json.RawMessage `json:"stable,omitempty"`
	Kind         EventKind       `json:"kind,omitempty"`
	Reason       string          `json:"reason,omitempty"`
	Message      string          `json:"message,omitempty"`
	PSS          uint64          `json:"pss,omitempty"` // memory
}

const (
	opInit      = "init"
	opConfigure = "configure"
	opSources   = "sources"
	opReconcile = "reconcile"
	opCancel    = "cancel"
	opReply     = "reply"
	opEnqueue   = "enqueue"
	opCondition = "condition"
	opDetails   = "details"
	opEvent     = "event"
	// A controller asks the daemon (its API server) for what it may read:
	// a secret its spec refers to, or the events since a time. The daemon
	// replies with opAnswer and the same ID (the child's own ID space).
	opGetSecret = "getSecret"
	opGetEvents = "getEvents"
	opAnswer    = "answer"
	// opMemory: the child's own PSS (the daemon cannot read it: controller
	// processes are not dumpable).
	opMemory = "memory"
)

// remoteError is a reconcile error reported by a child process.
type remoteError struct {
	msg        string
	retryAfter time.Duration
}

func (e *remoteError) Error() string { return e.msg }

// RetryAfter keeps a server retry hint across the process boundary.
func (e *remoteError) RetryAfter() time.Duration { return e.retryAfter }

func replyError(m wireMsg) error {
	switch {
	case m.Err == "":
		return nil
	case m.ErrKind == "canceled":
		return fmt.Errorf("%s: %w", m.Err, context.Canceled)
	case m.ErrKind == "deadline":
		return fmt.Errorf("%s: %w", m.Err, context.DeadlineExceeded)
	case m.RetryAfter > 0:
		return &remoteError{msg: m.Err, retryAfter: m.RetryAfter}
	}
	return errors.New(m.Err)
}

// rawDetails carries details already marshalled by the child.
type rawDetails struct{ full, stable json.RawMessage }

func (d rawDetails) MarshalJSON() ([]byte, error) { return d.full, nil }
func (d rawDetails) StableDetails() any {
	if d.stable == nil {
		return d.full
	}
	return d.stable
}

// child is one running controller-host process.
type child struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	wmu  sync.Mutex
	enc  *json.Encoder
	done chan struct{} // closed when the read loop ended (process gone)
	// stopping is set before the daemon ends the process on purpose.
	stopping atomic.Bool

	mu      sync.Mutex
	nextID  uint64
	waiting map[uint64]chan wireMsg
}

func (c *child) send(m wireMsg) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.enc.Encode(m)
}

// call sends m and waits for its reply. When ctx ends first it asks the child
// to cancel and gives it grace to answer before returning ctx's error.
func (c *child) call(ctx context.Context, m wireMsg, grace time.Duration) (wireMsg, error) {
	ch := make(chan wireMsg, 1)
	c.mu.Lock()
	c.nextID++
	m.ID = c.nextID
	c.waiting[m.ID] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.waiting, m.ID)
		c.mu.Unlock()
	}()
	if err := c.send(m); err != nil {
		return wireMsg{}, fmt.Errorf("controller process: %w", err)
	}
	select {
	case r := <-ch:
		return r, nil
	case <-c.done:
		return wireMsg{}, errProcessExited
	case <-ctx.Done():
	}
	_ = c.send(wireMsg{Op: opCancel, ID: m.ID})
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case r := <-ch:
		return r, nil
	case <-c.done:
		return wireMsg{}, errProcessExited
	case <-t.C:
		return wireMsg{}, errNoCancel
	}
}

var (
	errProcessExited = errors.New("controller process exited")
	errNoCancel      = errors.New("controller process ignored cancellation")
)

// remoteController is the in-daemon proxy of a controller process.
type remoteController struct {
	reg   Registration
	deps  Deps
	spawn SpawnFunc
	// startProcess starts a spawned process (nil: cmd.Start).
	startProcess func(*exec.Cmd) error
	level        func() string
	sample       time.Duration
	grace        time.Duration

	stats procstat.Tracker
	// idle > 0 makes the process on demand: it ends after idle without a
	// call and the next call starts a new one.
	idle time.Duration

	mu      sync.Mutex
	busy    int         // calls in flight
	idleT   *time.Timer // ends the process when it fires
	retired bool        // the last process ended because it was idle
	ch      *child
	spec    *string
	sources bool
	resync  time.Duration
	enqueue func(Request)
	closed  bool
	spawned int
}

func newRemoteController(reg Registration, deps Deps, spawn SpawnFunc, level func() string) *remoteController {
	return &remoteController{reg: reg, deps: deps, spawn: spawn, level: level, sample: 2 * time.Second, grace: 5 * time.Second}
}

func (r *remoteController) Name() string        { return r.reg.Name }
func (r *remoteController) Description() string { return r.reg.Description }

func (r *remoteController) ResyncInterval() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resync
}

func (r *remoteController) ProcessStats() (ProcessStats, bool) { return r.stats.Stats() }

// Configure sends the spec; the first call starts the process.
func (r *remoteController) Configure(decode func(v any) error) error {
	var n yaml.Node
	if err := decode(&n); err != nil {
		return err
	}
	var spec *string
	if n.Kind != 0 {
		b, err := yaml.Marshal(&n)
		if err != nil {
			return fmt.Errorf("spec: %w", err)
		}
		s := string(b)
		spec = &s
	}
	defer r.enter()()
	c, fresh, err := r.process(spec)
	if err != nil {
		return err
	}
	if !fresh {
		rep, err := c.call(context.Background(), wireMsg{Op: opConfigure, Spec: spec, LogLevel: r.level()}, r.grace)
		if err != nil {
			return err
		}
		if rep.Err != "" {
			return errors.New(rep.Err)
		}
		r.mu.Lock()
		r.resync = rep.Resync
		r.mu.Unlock()
	}
	r.mu.Lock()
	r.spec = spec
	r.mu.Unlock()
	return nil
}

// Sources starts the controller's own sources in the child; their events
// arrive through the single source returned here.
func (r *remoteController) Sources() []Source {
	r.mu.Lock()
	r.sources = true
	c := r.ch
	r.mu.Unlock()
	if c != nil {
		_ = c.send(wireMsg{Op: opSources})
	}
	return []Source{remoteSource{r}}
}

func (r *remoteController) Reconcile(ctx context.Context, req Request) (Result, error) {
	defer r.enter()()
	r.mu.Lock()
	spec := r.spec
	r.mu.Unlock()
	c, _, err := r.process(spec)
	if err != nil {
		return Result{}, err
	}
	rep, err := c.call(ctx, wireMsg{Op: opReconcile, Req: &req}, r.grace)
	if errors.Is(err, errNoCancel) {
		r.kill(c, "it ignored cancellation")
		return Result{}, ctx.Err()
	}
	if err != nil {
		return Result{}, err
	}
	return Result{RequeueAfter: rep.RequeueAfter}, replyError(rep)
}

// enter marks a call in flight; the returned func ends it and, for an
// on-demand controller, arms the idle timer that ends the process.
func (r *remoteController) enter() func() {
	r.mu.Lock()
	r.busy++
	if r.idleT != nil {
		r.idleT.Stop()
		r.idleT = nil
	}
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.busy--
		if r.idle > 0 && r.busy == 0 && !r.closed && r.ch != nil {
			r.idleT = time.AfterFunc(r.idle, r.retire)
		}
	}
}

// retire ends an idle on-demand process; the next call starts a new one.
func (r *remoteController) retire() {
	r.mu.Lock()
	c := r.ch
	if r.busy > 0 || r.closed || c == nil {
		r.mu.Unlock()
		return
	}
	r.ch, r.retired, r.idleT = nil, true, nil
	r.mu.Unlock()
	r.deps.Log.Debug("controller process idle; ending it", "pid", c.cmd.Process.Pid)
	r.end(c)
}

// Close stops the process: stdin is closed so it exits on its own, and it is
// killed if it has not after grace.
func (r *remoteController) Close() error {
	r.mu.Lock()
	r.closed = true
	c := r.ch
	r.ch = nil
	if r.idleT != nil {
		r.idleT.Stop()
		r.idleT = nil
	}
	r.mu.Unlock()
	if c == nil {
		return nil
	}
	r.end(c)
	return nil
}

// end closes c's stdin and waits for it to exit, killing it after grace.
func (r *remoteController) end(c *child) {
	c.stopping.Store(true)
	_ = c.in.Close()
	select {
	case <-c.done:
	case <-time.After(r.grace):
		_ = c.cmd.Process.Kill()
		<-c.done
	}
}

func (r *remoteController) kill(c *child, why string) {
	r.deps.Log.Error("killing controller process", "why", why, "pid", c.cmd.Process.Pid)
	r.deps.Status.Event(EventWarning, "ProcessKilled", "controller process killed: "+why+"; it is restarted on the next reconcile")
	c.stopping.Store(true)
	_ = c.cmd.Process.Kill()
	<-c.done
}

// process returns the live child, starting one (initialised with spec) when
// there is none. fresh reports a new process.
func (r *remoteController) process(spec *string) (*child, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, false, errors.New("controller stopped")
	}
	if r.ch != nil {
		select {
		case <-r.ch.done:
			r.ch = nil
		default:
			return r.ch, false, nil
		}
	}
	c, err := r.start()
	if err != nil {
		return nil, false, err
	}
	rep, err := c.call(context.Background(), wireMsg{
		Op: opInit, Protocol: hostProtocol, Name: r.reg.Name, DryRun: r.deps.DryRun,
		StateDir: r.deps.StateDir, LogLevel: r.level(), Spec: spec,
	}, r.grace)
	if err == nil && rep.Err != "" {
		err = errors.New(rep.Err)
	}
	if err != nil {
		c.stopping.Store(true)
		_ = c.in.Close()
		_ = c.cmd.Process.Kill()
		<-c.done
		return nil, false, err
	}
	r.resync, r.ch = rep.Resync, c
	if r.sources {
		_ = c.send(wireMsg{Op: opSources})
	}
	return c, true, nil
}

// start launches the process and its read and sampling loops (r.mu held).
func (r *remoteController) start() (*child, error) {
	cmd := r.spawn(r.reg.Name)
	setParentDeathSignal(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	startProc := (*exec.Cmd).Start
	if r.startProcess != nil {
		startProc = r.startProcess
	}
	if err := startProc(cmd); err != nil {
		return nil, fmt.Errorf("start controller process: %w", err)
	}
	c := &child{cmd: cmd, in: in, enc: json.NewEncoder(in), done: make(chan struct{}), waiting: map[uint64]chan wireMsg{}}
	restart := r.spawned > 0 && !r.retired // an idle exit is not a restart
	r.spawned++
	r.retired = false
	r.stats.Attach(cmd.Process.Pid, restart)
	go r.sampleLoop(c)
	go r.readLoop(c, out)
	r.deps.Log.Info("controller process started", "pid", cmd.Process.Pid)
	return c, nil
}

func (r *remoteController) sampleLoop(c *child) {
	_ = r.stats.Sample()
	t := time.NewTicker(r.sample)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			_ = r.stats.Sample()
		}
	}
}

// readLoop applies status messages and routes replies until the child's
// stdout closes, then reaps the process.
func (r *remoteController) readLoop(c *child, out io.Reader) {
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		var m wireMsg
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			r.deps.Log.Warn("bad message from controller process", "err", err)
			continue
		}
		r.handle(c, m)
	}
	err := c.cmd.Wait()
	close(c.done)
	r.stats.Detach(c.cmd.Process.Pid)
	if !c.stopping.Load() {
		msg := "controller process exited"
		if err != nil {
			msg += ": " + err.Error()
		}
		r.deps.Status.Event(EventWarning, "ProcessExited", msg+"; restarting it")
		// Its sources died with it: reconcile now, which starts a new one
		// (the queue's backoff paces a crash loop).
		r.mu.Lock()
		enq := r.enqueue
		r.mu.Unlock()
		if enq != nil {
			enq(Request{Key: DefaultKey, Reason: "process-exit"})
		}
	}
}

func (r *remoteController) handle(c *child, m wireMsg) {
	st := r.deps.Status
	switch m.Op {
	case opReply:
		c.mu.Lock()
		ch := c.waiting[m.ID]
		c.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	case opCondition:
		if m.Cond != nil {
			st.SetCondition(*m.Cond)
		}
	case opDetails:
		st.SetDetails(rawDetails{full: m.Details, stable: m.Stable})
	case opEvent:
		st.Event(m.Kind, m.Reason, m.Message)
	case opEnqueue:
		r.mu.Lock()
		enq := r.enqueue
		r.mu.Unlock()
		if enq != nil && m.Req != nil {
			enq(*m.Req)
		}
	case opGetSecret, opGetEvents:
		go func() { _ = c.send(r.answer(m)) }()
	case opMemory:
		r.stats.ReportPSS(c.cmd.Process.Pid, m.PSS)
	}
}

// answer serves a controller's request: only the secrets its spec refers
// to (deps.Secrets is the controller's secretScope), and recent events.
func (r *remoteController) answer(m wireMsg) wireMsg {
	a := wireMsg{Op: opAnswer, ID: m.ID}
	var err error
	switch m.Op {
	case opGetSecret:
		if r.deps.Secrets == nil {
			err = ErrNoSecrets
		} else {
			a.Value, err = r.deps.Secrets.Get(m.Secret)
		}
		if errors.Is(err, secrets.ErrNotFound) {
			a.ErrKind = "notFound"
		}
	case opGetEvents:
		if r.deps.Events == nil {
			err = errors.New("events are not available")
		} else {
			var since time.Time
			if m.Since != nil {
				since = *m.Since
			}
			a.Events, err = r.deps.Events.EventsSince(since)
		}
	}
	if err != nil {
		a.Err = err.Error()
	}
	return a
}

// remoteSource delivers the child's source events to the manager's queue.
type remoteSource struct{ r *remoteController }

func (remoteSource) Name() string { return "process" }

func (s remoteSource) Start(ctx context.Context, enqueue func(Request)) error {
	s.r.mu.Lock()
	s.r.enqueue = enqueue
	s.r.mu.Unlock()
	<-ctx.Done()
	s.r.mu.Lock()
	s.r.enqueue = nil
	s.r.mu.Unlock()
	return nil
}

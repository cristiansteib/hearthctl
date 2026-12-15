package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/procstat"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// HostOptions are the controller host's streams. The process never opens
// the secrets store: it asks the daemon, which answers only for the secrets
// the controller's spec refers to.
type HostOptions struct {
	In  io.Reader // requests from the daemon
	Out io.Writer // replies, status and source events to the daemon
	Log io.Writer // JSON log lines (the daemon's stderr, i.e. the journal)
}

// ServeHost runs one controller for the daemon that started this process,
// until the daemon closes In or ctx ends. See remote.go for the protocol.
func ServeHost(ctx context.Context, o HostOptions) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	h := &host{ctx: ctx, enc: json.NewEncoder(o.Out), logW: o.Log, inflight: map[uint64]context.CancelFunc{}, asks: map[uint64]chan wireMsg{}}
	h.level.Set(slog.LevelInfo)
	go h.reportMemory(ctx)
	sc := bufio.NewScanner(o.In)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		var m wireMsg
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			return fmt.Errorf("controller host: bad request: %w", err)
		}
		if err := h.handle(m); err != nil {
			return err
		}
	}
	cancel()
	h.wg.Wait()
	return sc.Err()
}

type host struct {
	ctx   context.Context
	logW  io.Writer
	level slog.LevelVar
	log   *slog.Logger

	wmu sync.Mutex
	enc *json.Encoder

	ctrl    Controller
	sources bool
	wg      sync.WaitGroup

	mu       sync.Mutex
	inflight map[uint64]context.CancelFunc
	askID    uint64
	asks     map[uint64]chan wireMsg
}

// askTimeout bounds a request to the daemon. Asking from Configure would
// deadlock (the answer is read by the loop that runs Configure): it times out.
const askTimeout = 15 * time.Second

// ask sends a request to the daemon and waits for its answer.
func (h *host) ask(m wireMsg) (wireMsg, error) {
	ch := make(chan wireMsg, 1)
	h.mu.Lock()
	h.askID++
	m.ID = h.askID
	h.asks[m.ID] = ch
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.asks, m.ID)
		h.mu.Unlock()
	}()
	h.send(m)
	t := time.NewTimer(askTimeout)
	defer t.Stop()
	select {
	case a := <-ch:
		return a, nil
	case <-h.ctx.Done():
		return wireMsg{}, h.ctx.Err()
	case <-t.C:
		return wireMsg{}, fmt.Errorf("daemon did not answer %s in %s", m.Op, askTimeout)
	}
}

// hostSecrets reads secrets through the daemon (read-only).
type hostSecrets struct{ h *host }

func (s hostSecrets) Get(name string) ([]byte, error) {
	a, err := s.h.ask(wireMsg{Op: opGetSecret, Secret: name})
	switch {
	case err != nil:
		return nil, err
	case a.ErrKind == "notFound":
		return nil, fmt.Errorf("%w: %s", secrets.ErrNotFound, name)
	case a.Err != "":
		return nil, errors.New(a.Err)
	}
	return a.Value, nil
}

func (s hostSecrets) Stat(name string) (secrets.Info, error) {
	if _, err := s.Get(name); err != nil {
		return secrets.Info{}, err
	}
	return secrets.Info{Name: name, Source: "daemon"}, nil
}
func (hostSecrets) Put(string, []byte) error      { return errSecretsReadOnly }
func (hostSecrets) Delete(string) error           { return errSecretsReadOnly }
func (hostSecrets) List() ([]secrets.Info, error) { return nil, errSecretsReadOnly }

// hostEvents reads the daemon's events.
type hostEvents struct{ h *host }

func (e hostEvents) EventsSince(t time.Time) ([]Event, error) {
	a, err := e.h.ask(wireMsg{Op: opGetEvents, Since: &t})
	if err != nil {
		return nil, err
	}
	if a.Err != "" {
		return nil, errors.New(a.Err)
	}
	return a.Events, nil
}

func (h *host) send(m wireMsg) {
	h.wmu.Lock()
	defer h.wmu.Unlock()
	_ = h.enc.Encode(m)
}

func (h *host) reply(id uint64, err error, f func(*wireMsg)) {
	m := wireMsg{Op: opReply, ID: id}
	if err != nil {
		m.Err = err.Error()
		var ra RetryAfterError
		switch {
		case errors.Is(err, context.Canceled):
			m.ErrKind = "canceled"
		case errors.Is(err, context.DeadlineExceeded):
			m.ErrKind = "deadline"
		case errors.As(err, &ra):
			m.RetryAfter = ra.RetryAfter()
		}
	}
	if f != nil {
		f(&m)
	}
	h.send(m)
}

func (h *host) setLevel(s string) {
	if s != "" {
		var l slog.Level
		if l.UnmarshalText([]byte(strings.ToLower(s))) == nil {
			h.level.Set(l)
		}
	}
}

func (h *host) resync() time.Duration {
	var d time.Duration
	_ = safeCall(h.log, "resync-interval", func() error { d = h.ctrl.ResyncInterval(); return nil })
	return d
}

func (h *host) handle(m wireMsg) error {
	switch m.Op {
	case opInit:
		if h.ctrl != nil {
			return errors.New("controller host: init twice")
		}
		if m.Protocol != hostProtocol {
			h.reply(m.ID, fmt.Errorf("controller host speaks protocol %d, daemon %d", hostProtocol, m.Protocol), nil)
			return nil
		}
		reg, ok := Registered()[m.Name]
		if !ok {
			h.reply(m.ID, fmt.Errorf("unknown controller %q", m.Name), nil)
			return nil
		}
		h.setLevel(m.LogLevel)
		h.log = slog.New(slog.NewJSONHandler(h.logW, &slog.HandlerOptions{Level: &h.level})).
			With("controller", m.Name, "pid", os.Getpid())
		deps := Deps{Log: h.log, Status: hostStatus{h}, Secrets: hostSecrets{h}, Events: hostEvents{h}, StateDir: m.StateDir, DryRun: m.DryRun}
		var ctrl Controller
		err := safeCall(h.log, "factory", func() error {
			if ctrl = reg.Factory(deps); ctrl == nil {
				return errors.New("factory returned nil")
			}
			return nil
		})
		if err == nil {
			err = safeCall(h.log, "configure", func() error { return ctrl.Configure(specDecoder(m.Spec)) })
		}
		if err != nil {
			h.reply(m.ID, err, nil)
			return nil
		}
		h.ctrl = ctrl
		h.reply(m.ID, nil, func(r *wireMsg) { r.Resync = h.resync() })
	case opConfigure:
		if h.ctrl == nil {
			return errors.New("controller host: configure before init")
		}
		h.setLevel(m.LogLevel)
		err := safeCall(h.log, "configure", func() error { return h.ctrl.Configure(specDecoder(m.Spec)) })
		h.reply(m.ID, err, func(r *wireMsg) { r.Resync = h.resync() })
	case opSources:
		if h.ctrl == nil || h.sources {
			return nil
		}
		h.sources = true
		var srcs []Source
		if err := safeCall(h.log, "sources", func() error { srcs = h.ctrl.Sources(); return nil }); err != nil {
			h.log.Error("sources failed", "err", err)
			return nil
		}
		enqueue := func(req Request) { h.send(wireMsg{Op: opEnqueue, Req: &req}) }
		for _, s := range srcs {
			h.wg.Go(func() {
				supervise(h.ctx, h.log, s.Name(), time.Second, time.Minute, func(ctx context.Context) error {
					return s.Start(ctx, enqueue)
				})
			})
		}
	case opReconcile:
		if h.ctrl == nil || m.Req == nil {
			return errors.New("controller host: reconcile before init")
		}
		rctx, cancel := context.WithCancel(h.ctx)
		h.mu.Lock()
		h.inflight[m.ID] = cancel
		h.mu.Unlock()
		h.wg.Go(func() {
			defer func() {
				h.mu.Lock()
				delete(h.inflight, m.ID)
				idle := len(h.inflight) == 0
				h.mu.Unlock()
				cancel()
				if idle {
					// A reconcile's garbage (TLS, HTTP, JSON) is a few MiB the
					// runtime would otherwise keep for minutes; the process
					// then idles until the next one, so give it back now.
					debug.FreeOSMemory()
				}
			}()
			var res Result
			err := safeCall(h.log, "reconcile", func() (err error) {
				res, err = h.ctrl.Reconcile(rctx, *m.Req)
				return err
			})
			h.reply(m.ID, err, func(r *wireMsg) { r.RequeueAfter = res.RequeueAfter })
		})
	case opCancel:
		h.mu.Lock()
		if c := h.inflight[m.ID]; c != nil {
			c()
		}
		h.mu.Unlock()
	case opAnswer:
		h.mu.Lock()
		ch := h.asks[m.ID]
		h.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
	return nil
}

// specDecoder decodes a spec the way config.DecodeSpec does: strictly.
func specDecoder(spec *string) func(any) error {
	return func(v any) error {
		if spec == nil {
			return nil
		}
		dec := yaml.NewDecoder(bytes.NewReader([]byte(*spec)))
		dec.KnownFields(true)
		if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("spec: %w", err)
		}
		return nil
	}
}

// hostStatus forwards a controller's status to the daemon.
type hostStatus struct{ h *host }

func (s hostStatus) SetCondition(c Condition) { s.h.send(wireMsg{Op: opCondition, Cond: &c}) }

func (s hostStatus) SetDetails(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		s.Event(EventWarning, "DetailsInvalid", "status details not JSON-marshalable: "+err.Error())
		return
	}
	m := wireMsg{Op: opDetails, Details: b}
	if sd, ok := v.(StableDetailer); ok {
		if sb, err := json.Marshal(sd.StableDetails()); err == nil {
			m.Stable = sb
		}
	}
	s.h.send(m)
}

func (s hostStatus) Event(kind EventKind, reason, message string) {
	s.h.send(wireMsg{Op: opEvent, Kind: kind, Reason: reason, Message: message})
}

// memoryReportInterval: how often a controller process reports its PSS.
var memoryReportInterval = 10 * time.Second

// reportMemory sends the process's own PSS to the daemon, which cannot
// read it (the process is not dumpable). Reading /proc/self is always
// allowed.
func (h *host) reportMemory(ctx context.Context) {
	t := time.NewTicker(memoryReportInterval)
	defer t.Stop()
	for {
		if s, err := procstat.Read("/proc", os.Getpid()); err == nil && s.PSS > 0 {
			h.send(wireMsg{Op: opMemory, PSS: s.PSS})
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

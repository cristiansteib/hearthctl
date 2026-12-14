package resources

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/cfzones"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// StoreOptions configures NewStore.
type StoreOptions struct {
	// ConfigPath is the config file (the only source of truth for specs).
	ConfigPath string
	// Client reaches the daemon for status, events and secret metadata, and
	// is asked to reload after a write. nil: no status (Status stays nil).
	Client api.Client
	// Secrets is the local credentials store. It is only used for secret
	// metadata when the daemon is unreachable and to build controllers for
	// spec validation; values are never read by the store.
	Secrets secrets.Store
	// ZoneNames lists the Cloudflare zones for zone discovery (DNSRecord
	// apply without spec.zone). nil: ask the daemon through Client.
	ZoneNames func(ctx context.Context) ([]string, error)
	// Timeout bounds each daemon call (default 3s).
	Timeout time.Duration
	// NoReload skips the daemon reload after a write (the daemon also picks
	// changes up through fsnotify).
	NoReload bool
}

// Env is what a Handler sees during one store operation: the config as it
// is now and lazily fetched, cached daemon state. Not safe for concurrent use;
// the store builds one per call.
type Env struct {
	opts StoreOptions
	cfg  *config.Config

	statusDone bool
	statusOK   bool
	statuses   map[string]runtime.ControllerStatus

	eventsDone bool
	events     []runtime.Event
	eventsErr  error

	touched map[string]bool
	// noDaemon: no daemon calls (inside the config lock).
	noDaemon bool
}

// NewEnv builds an Env for handlers used outside a Store (tests).
func NewEnv(opts StoreOptions, cfg *config.Config) *Env {
	if cfg == nil {
		cfg = config.Default()
	}
	return &Env{opts: opts, cfg: cfg, touched: map[string]bool{}}
}

// Config is the decoded config (inside Apply/Delete: the document before
// this call's edits).
func (e *Env) Config() *config.Config { return e.cfg }

func (e *Env) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	t := e.opts.Timeout
	if t <= 0 {
		t = 3 * time.Second
	}
	return context.WithTimeout(ctx, t)
}

func (e *Env) loadStatuses(ctx context.Context) {
	if e.statusDone {
		return
	}
	e.statusDone = true
	if e.opts.Client == nil || e.noDaemon {
		return
	}
	c, cancel := e.ctx(ctx)
	defer cancel()
	l, err := e.opts.Client.ListControllers(c)
	if err != nil {
		return
	}
	e.statusOK = true
	e.statuses = make(map[string]runtime.ControllerStatus, len(l))
	for _, s := range l {
		e.statuses[s.Name] = s
	}
}

// DaemonReachable reports whether the daemon answered the status call.
func (e *Env) DaemonReachable(ctx context.Context) bool {
	e.loadStatuses(ctx)
	return e.statusOK
}

// ControllerStatus returns the live status of a controller (false when the
// daemon is unreachable or does not know it).
func (e *Env) ControllerStatus(ctx context.Context, name string) (runtime.ControllerStatus, bool) {
	e.loadStatuses(ctx)
	s, ok := e.statuses[name]
	return s, ok
}

// Events returns the daemon's recent events, newest first.
func (e *Env) Events(ctx context.Context) ([]runtime.Event, error) {
	if !e.eventsDone {
		e.eventsDone = true
		if e.opts.Client == nil {
			e.eventsErr = &api.Error{Code: api.CodeUnavailable, Message: "no daemon client", Hint: "sudo systemctl start hearthctl"}
		} else {
			c, cancel := e.ctx(ctx)
			e.events, e.eventsErr = e.opts.Client.Events(c, "", 200)
			cancel()
		}
	}
	return e.events, e.eventsErr
}

// SecretInfos lists secret metadata (never values): through the daemon, or
// from the local store when the daemon is down and the store is readable.
func (e *Env) SecretInfos(ctx context.Context) ([]secrets.Info, error) {
	var derr error
	if e.opts.Client != nil {
		c, cancel := e.ctx(ctx)
		l, err := e.opts.Client.ListSecrets(c)
		cancel()
		if err == nil {
			return l, nil
		}
		var ae *api.Error
		if !errors.As(err, &ae) || ae.Code != api.CodeUnavailable {
			return nil, err
		}
		derr = err
	}
	if e.opts.Secrets == nil {
		if derr == nil {
			derr = &api.Error{Code: api.CodeUnavailable, Message: "no daemon client", Hint: "sudo systemctl start hearthctl"}
		}
		return nil, derr
	}
	l, err := e.opts.Secrets.List()
	if errors.Is(err, fs.ErrPermission) {
		return nil, &api.Error{Code: api.CodeUnavailable, Hint: "start it with `sudo systemctl start hearthctl`",
			Message: "hearthctl daemon is not running and the credentials directory is not readable by this user"}
	}
	return l, err
}

// ZoneNames lists Cloudflare zones for zone discovery.
func (e *Env) ZoneNames(ctx context.Context) ([]string, error) {
	if e.opts.ZoneNames != nil {
		return e.opts.ZoneNames(ctx)
	}
	l := cfzones.Lookup{Alt: "set spec.zone"}
	if zl, ok := e.opts.Client.(api.ZoneLister); ok && e.opts.Client != nil {
		l.Daemon = zl
	}
	return l.Names(ctx)
}

// Touch marks a controller whose spec changed; the store validates it.
func (e *Env) Touch(controller string) { e.touched[controller] = true }

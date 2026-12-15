// Package runtime is hearthctl's controller manager: a small, dependency-light
// take on the Kubernetes controller-runtime model for a single bare-metal host.
//
// Desired state lives in the config file (one "spec" per controller), observed
// state is reported through StatusRecorder, and each controller converges the
// two in Reconcile. Reconcile is triggered by Sources (timers, netlink events,
// manual API calls, config changes) through a deduplicating, rate-limited
// work queue. Reconcile must be idempotent and level-based: it must compute
// what to do from current observed state, never from the event that woke it.
package runtime

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Request identifies what to reconcile. Key is controller-defined; controllers
// that manage a single object use DefaultKey.
type Request struct {
	Key string `json:"key"`
	// Reason says why the reconcile runs ("start", "resync", "retry", "config",
	// "manual", "secret", "check", or a controller source name). Reconcile must
	// not branch on Reason for correctness; it may use it to choose how much
	// (cost) to verify, e.g. skip a cheap fast path on "manual" or "config".
	Reason string `json:"reason,omitempty"`
}

// DefaultKey is the key used by controllers that reconcile one logical object.
const DefaultKey = "default"

// Result tells the manager when to reconcile again after a successful run.
// RequeueAfter == 0 means "use the controller's resync interval".
// On error the manager ignores Result and requeues with exponential backoff.
type Result struct {
	RequeueAfter time.Duration
}

// RetryAfterError is optionally implemented by (or wrapped in) reconcile
// errors that carry a server retry hint. The manager requeues a failed
// reconcile after max(backoff, RetryAfter()), capped at one hour.
type RetryAfterError interface{ RetryAfter() time.Duration }

// Controller is one pluggable feature (ddns, backups, ...).
type Controller interface {
	// Name is the stable identifier used in config, CLI and API (e.g. "ddns").
	Name() string
	// Description is a one-line human summary shown in `hearthctl get controllers`.
	Description() string
	// Configure validates and applies the controller's spec. decode unmarshals
	// the raw spec into the controller's own struct. Called before Start and on
	// every config change; returning an error keeps the previous spec active
	// and marks the controller Degraded with reason "InvalidSpec".
	Configure(decode func(v any) error) error
	// Sources returns the event sources that should trigger reconciliation.
	// The manager always adds a resync ticker and the manual-trigger source.
	Sources() []Source
	// ResyncInterval is the periodic level-triggered resync period.
	ResyncInterval() time.Duration
	// Reconcile converges observed state toward the spec. It must be idempotent.
	Reconcile(ctx context.Context, req Request) (Result, error)
}

// Source emits reconcile requests. Start blocks until ctx is cancelled and
// returns nil on cancellation; a non-nil error is logged and the source is
// restarted with backoff by the manager (self-healing).
type Source interface {
	Name() string
	Start(ctx context.Context, enqueue func(Request)) error
}

// Deps are the shared services handed to a controller factory.
type Deps struct {
	Log     *slog.Logger
	Status  StatusRecorder
	Secrets secrets.Store
	// StateDir is a private, persistent, writable directory for this controller
	// (e.g. /var/lib/hearthctl/ddns). Created by the manager.
	StateDir string
	// DryRun: controllers must observe and report but never mutate external state.
	DryRun bool
	// Events reads the daemon's recent events (the watch side of the API
	// server): controllers that declare Watches use it to see what changed.
	Events EventReader
	// Daemon is the daemon itself, for controllers that run in it
	// (ProcessInDaemon) and act for a person, like the chat bot; nil in a
	// controller process.
	Daemon DaemonAPI
}

// DaemonAPI is what an in-daemon controller may ask of the daemon: what a
// CLI user can see and run over the socket, nothing more.
type DaemonAPI interface {
	Health() HealthInfo
	Statuses() []ControllerStatus
	Status(name string) (ControllerStatus, bool)
	Events(controller string, limit int) []Event
	Trigger(ctx context.Context, name string, wait time.Duration) (ControllerStatus, error)
	Check(ctx context.Context, name string) (ControllerStatus, error)
}

var _ DaemonAPI = (*Manager)(nil)

// EventReader reads recent events, oldest first.
type EventReader interface {
	// EventsSince returns the events recorded after t, oldest first.
	EventsSince(t time.Time) ([]Event, error)
}

// ProcessMode says where a controller runs.
type ProcessMode int

const (
	// ProcessLongLived (default): its own process, started with the
	// controller and kept until it is disabled.
	ProcessLongLived ProcessMode = iota
	// ProcessOnDemand: its own process, started for a reconcile and ended
	// once it has been idle for IdleExit. It costs no memory between runs;
	// it must not have Sources of its own (nothing would run them).
	ProcessOnDemand
	// ProcessInDaemon: a goroutine of the daemon. Only for small controllers
	// that hold no secrets and do no network I/O (node).
	ProcessInDaemon
)

// KindEvent is the object kind a controller watches to react to events.
const KindEvent = "Event"

// Factory builds a controller. It must not do I/O; do that in Reconcile.
type Factory func(Deps) Controller

// Registration describes a compiled-in controller.
type Registration struct {
	Name        string
	Description string
	Factory     Factory
	// Process says where the controller runs (default: its own process).
	Process ProcessMode
	// IdleExit is how long an on-demand process stays after its last
	// reconcile (default 30s).
	IdleExit time.Duration
	// Watches lists the kinds of object changes that trigger a reconcile
	// (KindEvent: any event of another controller). The daemon is the API
	// server: it sees every change and enqueues the watchers.
	Watches []string
	// Secrets returns the names of the stored secrets the spec refers to.
	// A controller can read only those: the daemon hands them over on
	// request (the controller process never holds the data key). Nil means
	// the controller reads no secrets.
	Secrets func(decode func(v any) error) ([]string, error)
	// ReconcileTimeout overrides the 2m reconcile timeout (backups).
	ReconcileTimeout time.Duration
}

var (
	regMu    sync.RWMutex
	registry = map[string]Registration{}
)

// Register adds a controller to the compiled-in registry. Call from init().
func Register(r Registration) {
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := registry[r.Name]; dup {
		panic("runtime: duplicate controller " + r.Name)
	}
	registry[r.Name] = r
}

// Registered returns all compiled-in controllers.
func Registered() map[string]Registration {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make(map[string]Registration, len(registry))
	for k, v := range registry {
		out[k] = v
	}
	return out
}

// ---- Status (the ".status" half of the k8s object model) ----

type ConditionStatus string

const (
	ConditionTrue    ConditionStatus = "True"
	ConditionFalse   ConditionStatus = "False"
	ConditionUnknown ConditionStatus = "Unknown"
)

// Well-known condition types. Controllers may add their own.
const (
	ConditionReady    = "Ready"    // observed state matches spec
	ConditionDegraded = "Degraded" // controller is running but something is wrong
)

type Condition struct {
	Type               string          `json:"type"`
	Status             ConditionStatus `json:"status"`
	Reason             string          `json:"reason,omitempty"` // CamelCase machine-readable
	Message            string          `json:"message,omitempty"`
	LastTransitionTime time.Time       `json:"lastTransitionTime"`
}

type Phase string

const (
	PhaseDisabled Phase = "Disabled"
	PhaseStarting Phase = "Starting"
	PhaseReady    Phase = "Ready"
	PhaseDegraded Phase = "Degraded"
	PhaseFailed   Phase = "Failed"
)

// ControllerStatus is what `hearthctl status --json` and the API return.
type ControllerStatus struct {
	Name                string      `json:"name"`
	Description         string      `json:"description"`
	Enabled             bool        `json:"enabled"`
	Phase               Phase       `json:"phase"`
	DryRun              bool        `json:"dryRun"`
	Conditions          []Condition `json:"conditions"`
	LastReconcileTime   *time.Time  `json:"lastReconcileTime,omitempty"`
	LastSuccessTime     *time.Time  `json:"lastSuccessTime,omitempty"`
	LastError           string      `json:"lastError,omitempty"`
	ConsecutiveFailures int         `json:"consecutiveFailures"`
	NextReconcileTime   *time.Time  `json:"nextReconcileTime,omitempty"`
	// Details is controller-specific observed state (e.g. ddns records).
	Details json.RawMessage `json:"details,omitempty"`
	// Process is the controller process's CPU and memory use, with peaks,
	// while it runs in its own process (never persisted).
	Process *ProcessStats `json:"process,omitempty"`
}

// StatusRecorder is how a controller reports observed state. Safe for
// concurrent use. The manager persists status to disk so it survives restarts.
type StatusRecorder interface {
	// SetCondition upserts by Type; LastTransitionTime only changes when Status changes.
	SetCondition(c Condition)
	// SetDetails replaces the controller-specific details (must be JSON-marshalable).
	SetDetails(v any)
	// Event records a notable, human-readable occurrence (e.g. "updated home.example.com A 1.2.3.4").
	// Kept in a bounded ring buffer and exposed via the API.
	Event(kind EventKind, reason, message string)
}

type EventKind string

const (
	EventNormal  EventKind = "Normal"
	EventWarning EventKind = "Warning"
)

type Event struct {
	Time       time.Time `json:"time"`
	Controller string    `json:"controller"`
	Kind       EventKind `json:"kind"`
	Reason     string    `json:"reason"`
	Message    string    `json:"message"`
}

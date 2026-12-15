// Package api is the daemon's local control API: HTTP+JSON over a Unix
// socket (mode 0660, root:hearthctl). The CLI and TUI are clients. There is
// no TCP listener; remote access is via SSH.
package api

import (
	"context"
	"time"

	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Routes (all JSON). Errors always use ErrorResponse with a non-2xx status.
//
//	GET  /v1/health                          -> Health
//	GET  /v1/controllers                     -> []runtime.ControllerStatus (includes disabled, compiled-in ones)
//	GET  /v1/controllers/{name}              -> runtime.ControllerStatus
//	POST /v1/controllers/{name}/reconcile    body ReconcileRequest -> runtime.ControllerStatus
//	GET  /v1/events?controller=&limit=&since= -> []runtime.Event (newest first; since: RFC 3339, events after it)
//	POST /v1/events {kind, message}  -> 201 runtime.Event (a notification: the notifier sends it to every receiver)
//	GET  /v1/watch                           -> stream of runtime.Change, one JSON object per line, until the
//	                                          client hangs up; a {"type":"Bookmark"} line every 30s keeps it alive
//	POST /v1/reload                          -> Health (re-read config now; normally fsnotify does it)
//	POST /v1/controllers/{name}/check        -> runtime.ControllerStatus (dry-run on a throwaway instance; works when disabled)
//	                                          (429 "unavailable": one check at a time, one per 10s per controller)
//	GET  /v1/secrets                         -> []secrets.Info (metadata only)
//	PUT  /v1/secrets/{name}                  body SecretPutRequest -> secrets.Info (then reconciles running controllers; max 32 secrets)
//	DELETE /v1/secrets/{name}                -> 204
//	GET  /v1/providers/cloudflare/zones      -> []Zone (zones the stored token can read; the daemon reads the token itself)
const (
	PathHealth      = "/v1/health"
	PathControllers = "/v1/controllers"
	PathEvents      = "/v1/events"
	PathReload      = "/v1/reload"
	PathSecrets     = "/v1/secrets"
	PathWatch       = "/v1/watch"
	// PathCloudflareZones lists Cloudflare zones visible to the stored token.
	// Errors: not_found (no token stored; hint `hearthctl auth cloudflare`),
	// permission_denied (Cloudflare rejected the token).
	PathCloudflareZones = "/v1/providers/cloudflare/zones"
)

// Zone is one Cloudflare zone (GET /v1/providers/cloudflare/zones).
type Zone struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

type Health struct {
	Status        string    `json:"status"` // "ok" | "degraded"
	Version       string    `json:"version"`
	StartedAt     time.Time `json:"startedAt"`
	ConfigPath    string    `json:"configPath"`
	ConfigLoaded  time.Time `json:"configLoadedAt"`
	ConfigError   string    `json:"configError,omitempty"` // last reload failed; previous config still active
	DryRun        bool      `json:"dryRun"`
	Controllers   int       `json:"controllers"`   // enabled & running
	SystemdNotify bool      `json:"systemdNotify"` // running under systemd Type=notify
	// ReconcilesOK counts successful reconciles (any controller) since daemon start.
	ReconcilesOK int64 `json:"reconcilesOK"`
	// Process is the daemon process's own CPU and memory use, with peaks.
	Process *runtime.ProcessStats `json:"process,omitempty"`
}

type ReconcileRequest struct {
	// Wait blocks until that reconcile finishes (or the timeout elapses) and
	// returns the resulting status. 0 = fire and forget.
	Wait time.Duration `json:"wait,omitempty"`
}

// SecretPutRequest is the body of PUT /v1/secrets/{name}. The value is never
// returned or logged.
type SecretPutRequest struct {
	Value string `json:"value"`
}

// Stable machine-readable error codes (also used as CLI exit-code mapping).
const (
	CodeNotFound         = "not_found"
	CodeInvalidArgument  = "invalid_argument"
	CodeUnavailable      = "unavailable" // daemon not running / socket missing
	CodePermissionDenied = "permission_denied"
	CodeTimeout          = "timeout"
	CodeInternal         = "internal"
	CodeNotReady         = "not_ready" // controller(s) not Ready (CLI exit 7)
)

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"` // actionable next step for humans and AI agents
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

type ErrorResponse struct {
	Error Error `json:"error"`
}

// Client is implemented in client.go; the CLI and TUI depend only on this.
type Client interface {
	Health(ctx context.Context) (Health, error)
	ListControllers(ctx context.Context) ([]runtime.ControllerStatus, error)
	GetController(ctx context.Context, name string) (runtime.ControllerStatus, error)
	Reconcile(ctx context.Context, name string, req ReconcileRequest) (runtime.ControllerStatus, error)
	Events(ctx context.Context, controller string, limit int) ([]runtime.Event, error)
	Reload(ctx context.Context) (Health, error)
	// CheckController runs a dry-run reconcile on a throwaway instance inside the daemon.
	CheckController(ctx context.Context, name string) (runtime.ControllerStatus, error)
	ListSecrets(ctx context.Context) ([]secrets.Info, error)
	PutSecret(ctx context.Context, name, value string) (secrets.Info, error)
	DeleteSecret(ctx context.Context, name string) error
}

// NotifyRequest is the body of POST /v1/events.
type NotifyRequest struct {
	Kind    runtime.EventKind `json:"kind,omitempty"` // Normal (default) or Warning
	Message string            `json:"message"`
}

// Notifier is implemented by the Client returned from NewClient.
type Notifier interface {
	Notify(ctx context.Context, kind runtime.EventKind, message string) (runtime.Event, error)
}

// Watcher is implemented by the Client returned from NewClient (a separate
// interface, like ZoneLister, so Client fakes keep compiling).
type Watcher interface {
	// Watch calls f for every change the daemon records until ctx ends, f
	// returns an error, or the daemon drops the stream (then it returns an
	// error: list again and re-watch).
	Watch(ctx context.Context, f func(runtime.Change) error) error
}

// ChangeBookmark is the keep-alive line of GET /v1/watch.
const ChangeBookmark = "Bookmark"

// ZoneLister is implemented by the Client returned from NewClient. It is a
// separate interface (instead of a Client method) so existing Client fakes
// keep compiling; callers type-assert and treat a miss as "unsupported".
type ZoneLister interface {
	// CloudflareZones calls GET /v1/providers/cloudflare/zones.
	CloudflareZones(ctx context.Context) ([]Zone, error)
}

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/cristiansteib/hearthctl/internal/providers/cloudflare"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Backend is what the server needs from the controller manager.
type Backend interface {
	Health() runtime.HealthInfo
	Statuses() []runtime.ControllerStatus
	Status(name string) (runtime.ControllerStatus, bool)
	Trigger(ctx context.Context, name string, wait time.Duration) (runtime.ControllerStatus, error)
	Events(controller string, limit int) []runtime.Event
	Reload() error
	Check(ctx context.Context, name string) (runtime.ControllerStatus, error)
	ListSecrets() ([]secrets.Info, error)
	PutSecret(name string, value []byte) (secrets.Info, error)
	DeleteSecret(name string) error
	CloudflareZones(ctx context.Context) ([]cloudflare.Zone, error)
	Watch() (<-chan runtime.Change, func())
	Notify(kind runtime.EventKind, message string) (runtime.Event, error)
}

// *runtime.Manager's methods match Backend exactly, so it is used directly;
// runtime does not (and must not) import api.
var _ Backend = (*runtime.Manager)(nil)

// SocketGroup owns the socket when it exists, so non-root admins can use the CLI.
const SocketGroup = "hearthctl"

const (
	maxWait      = 10 * time.Minute
	maxBodyBytes = 64 << 10
	// maxSecretBytes bounds PUT /v1/secrets/{name} request bodies.
	maxSecretBytes = 16 << 10
	// checkTimeout bounds POST .../check (the reconcile itself is capped at 60s).
	checkTimeout = 75 * time.Second
	// checkMinInterval is the minimum spacing between accepted checks of one controller.
	checkMinInterval = 10 * time.Second
	// writeSlack is added to a request's own deadline for its write deadline.
	writeSlack = 30 * time.Second
)

type Server struct {
	socket  string
	b       Backend
	version string
	log     *slog.Logger

	checkSem  chan struct{} // capacity 1: one check at a time
	checkMu   sync.Mutex
	checkLast map[string]time.Time
	now       func() time.Time
	checkGap  time.Duration
}

// WithCheckInterval overrides the minimum spacing between checks of one
// controller (default 10s). Intended for tests.
func (s *Server) WithCheckInterval(d time.Duration) *Server { s.checkGap = d; return s }

func NewServer(socketPath string, b Backend, version string, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{socket: socketPath, b: b, version: version, log: log,
		checkSem: make(chan struct{}, 1), checkGap: checkMinInterval, checkLast: map[string]time.Time{}, now: time.Now}
}

// Serve listens on the unix socket until ctx is cancelled, then shuts down
// gracefully and removes the socket.
func (s *Server) Serve(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(s.socket), 0o755); err != nil {
		return err
	}
	if err := removeStale(s.socket); err != nil {
		return err
	}
	ln, err := net.Listen("unix", s.socket)
	if err != nil {
		return err
	}
	if err := os.Chmod(s.socket, 0o660); err != nil {
		ln.Close()
		return err
	}
	if g, err := user.LookupGroup(SocketGroup); err == nil {
		if gid, err := strconv.Atoi(g.Gid); err == nil {
			if err := os.Chown(s.socket, -1, gid); err != nil {
				s.log.Warn("chgrp socket failed", "group", SocketGroup, "err", err)
			}
		}
	}

	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		// WriteTimeout bounds every response, but reconcile(wait<=10m) and
		// check(<=75s) legitimately respond later; those handlers extend
		// their own write deadline via http.ResponseController.
		WriteTimeout: 30 * time.Second,
		BaseContext:  func(net.Listener) context.Context { return ctx },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	s.log.Info("api listening", "socket", s.socket)

	select {
	case err := <-errc:
		os.Remove(s.socket)
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = srv.Shutdown(sctx)
	os.Remove(s.socket)
	if errors.Is(err, context.DeadlineExceeded) {
		srv.Close()
		return nil
	}
	return err
}

// removeStale deletes a leftover socket file, refusing if a daemon answers on it.
func removeStale(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s exists and is not a socket", path)
	}
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return fmt.Errorf("another hearthctl daemon is listening on %s", path)
	}
	return os.Remove(path)
}

// Handler returns the HTTP handler (exposed for tests).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+PathHealth, s.health)
	mux.HandleFunc("GET "+PathControllers, s.listControllers)
	mux.HandleFunc("GET "+PathControllers+"/{name}", s.getController)
	mux.HandleFunc("POST "+PathControllers+"/{name}/reconcile", s.reconcile)
	mux.HandleFunc("POST "+PathControllers+"/{name}/check", s.check)
	mux.HandleFunc("GET "+PathSecrets, s.listSecrets)
	mux.HandleFunc("PUT "+PathSecrets+"/{name}", s.putSecret)
	mux.HandleFunc("DELETE "+PathSecrets+"/{name}", s.deleteSecret)
	mux.HandleFunc("GET "+PathCloudflareZones, s.cloudflareZones)
	mux.HandleFunc("GET "+PathEvents, s.events)
	mux.HandleFunc("POST "+PathEvents, s.notify)
	mux.HandleFunc("GET "+PathWatch, s.watch)
	mux.HandleFunc("POST "+PathReload, s.reload)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, Error{Code: CodeNotFound, Message: r.Method + " " + r.URL.Path + " is not an API route"})
	})
	return s.logRequests(mux)
}

func (s *Server) logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		h.ServeHTTP(w, r)
		s.log.Debug("api request", "method", r.Method, "path", r.URL.Path, "took", time.Since(start).Round(time.Millisecond))
	})
}

func (s *Server) healthDoc() Health {
	h := s.b.Health()
	out := Health{
		Status: "ok", Version: s.version, StartedAt: h.StartedAt, ConfigPath: h.ConfigPath,
		ConfigLoaded: h.ConfigLoaded, ConfigError: h.ConfigError, DryRun: h.DryRun,
		Controllers: h.Running, SystemdNotify: h.SystemdNotify, ReconcilesOK: h.ReconcilesOK,
		Process: h.Process,
	}
	if h.ConfigError != "" {
		out.Status = "degraded"
	}
	for _, c := range s.b.Statuses() {
		if c.Phase == runtime.PhaseDegraded || c.Phase == runtime.PhaseFailed {
			out.Status = "degraded"
		}
	}
	return out
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.healthDoc())
}

func (s *Server) listControllers(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.b.Statuses())
}

func (s *Server) getController(w http.ResponseWriter, r *http.Request) {
	st, ok := s.b.Status(r.PathValue("name"))
	if !ok {
		s.fail(w, r.PathValue("name"), runtime.ErrUnknownController)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) reconcile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req ReconcileRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, Error{Code: CodeInvalidArgument, Message: "invalid request body: " + err.Error()})
		return
	}
	if req.Wait < 0 || req.Wait > maxWait {
		writeError(w, http.StatusBadRequest, Error{Code: CodeInvalidArgument, Message: fmt.Sprintf("wait must be between 0 and %s", maxWait)})
		return
	}
	extendWrite(w, req.Wait+writeSlack)
	st, err := s.b.Trigger(r.Context(), name, req.Wait)
	if err != nil {
		s.fail(w, name, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) check(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	select {
	case s.checkSem <- struct{}{}:
		defer func() { <-s.checkSem }()
	default:
		tooMany(w, "a check is already running; retry shortly", 5)
		return
	}
	s.checkMu.Lock()
	now := s.now()
	if last, ok := s.checkLast[name]; ok && now.Sub(last) < s.checkGap {
		wait := int((s.checkGap-now.Sub(last))/time.Second) + 1
		s.checkMu.Unlock()
		tooMany(w, fmt.Sprintf("controller %q was checked less than %s ago; retry in %ds", name, s.checkGap, wait), wait)
		return
	}
	for k, t := range s.checkLast { // bound the map: drop expired entries
		if now.Sub(t) >= s.checkGap {
			delete(s.checkLast, k)
		}
	}
	s.checkLast[name] = now
	s.checkMu.Unlock()
	extendWrite(w, checkTimeout+writeSlack)
	ctx, cancel := context.WithTimeout(r.Context(), checkTimeout)
	defer cancel()
	st, err := s.b.Check(ctx, name)
	if err != nil {
		s.fail(w, name, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) listSecrets(w http.ResponseWriter, _ *http.Request) {
	out, err := s.b.ListSecrets()
	if err != nil {
		s.fail(w, "", err)
		return
	}
	if out == nil {
		out = []secrets.Info{}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) putSecret(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req SecretPutRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSecretBytes))
	if err := dec.Decode(&req); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, Error{Code: CodeInvalidArgument, Message: fmt.Sprintf("request body exceeds %d bytes", maxSecretBytes)})
			return
		}
		writeError(w, http.StatusBadRequest, Error{Code: CodeInvalidArgument, Message: "invalid request body (want {\"value\":\"...\"})"})
		return
	}
	if req.Value == "" {
		writeError(w, http.StatusBadRequest, Error{Code: CodeInvalidArgument, Message: "secret value must not be empty"})
		return
	}
	info, err := s.b.PutSecret(name, []byte(req.Value))
	if err != nil {
		s.fail(w, name, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) notify(w http.ResponseWriter, r *http.Request) {
	var req NotifyRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, Error{Code: CodeInvalidArgument, Message: "invalid request body (want {\"kind\":\"Normal\",\"message\":\"...\"})"})
		return
	}
	if req.Kind == "" {
		req.Kind = runtime.EventNormal
	}
	e, err := s.b.Notify(req.Kind, req.Message)
	if err != nil {
		s.fail(w, "", err)
		return
	}
	writeJSON(w, http.StatusCreated, e)
}

func (s *Server) deleteSecret(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.b.DeleteSecret(name); err != nil {
		s.fail(w, name, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) cloudflareZones(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	zs, err := s.b.CloudflareZones(ctx)
	if err != nil {
		var apiErr *cloudflare.APIError
		switch {
		case errors.Is(err, secrets.ErrNotFound):
			writeError(w, http.StatusNotFound, Error{Code: CodeNotFound, Message: "no Cloudflare token stored", Hint: "hearthctl auth cloudflare"})
		case cloudflare.IsAuthError(err):
			writeError(w, http.StatusForbidden, Error{Code: CodePermissionDenied, Message: "Cloudflare rejected the stored token: " + err.Error(), Hint: "hearthctl auth cloudflare (token needs Zone:Read + DNS:Edit)"})
		case errors.As(err, &apiErr) && apiErr.Retryable():
			writeError(w, http.StatusServiceUnavailable, Error{Code: CodeUnavailable, Message: "Cloudflare API error: " + err.Error(), Hint: "retry in a minute"})
		default:
			s.fail(w, "", err)
		}
		return
	}
	out := make([]Zone, 0, len(zs))
	for _, z := range zs {
		out = append(out, Zone{ID: z.ID, Name: z.Name, Status: z.Status})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, Error{Code: CodeInvalidArgument, Message: "limit must be a non-negative integer"})
			return
		}
		limit = n
	}
	ctrl := q.Get("controller")
	if ctrl != "" {
		if _, ok := s.b.Status(ctrl); !ok {
			s.fail(w, ctrl, runtime.ErrUnknownController)
			return
		}
	}
	evs := s.b.Events(ctrl, limit)
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, Error{Code: CodeInvalidArgument, Message: "since must be an RFC 3339 time"})
			return
		}
		evs = slices.DeleteFunc(evs, func(e runtime.Event) bool { return !e.Time.After(t) })
	}
	writeJSON(w, http.StatusOK, evs)
}

// watchBookmark is how often an idle watch stream gets a keep-alive line.
var watchBookmark = 30 * time.Second

// watch streams every change the daemon records, one JSON line each.
func (s *Server) watch(w http.ResponseWriter, r *http.Request) {
	ch, stop := s.b.Watch()
	defer stop()
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	t := time.NewTicker(watchBookmark)
	defer t.Stop()
	for {
		var c runtime.Change
		select {
		case <-r.Context().Done():
			return
		case <-t.C:
			c = runtime.Change{Type: ChangeBookmark, Time: time.Now()}
		case next, ok := <-ch:
			if !ok {
				return // too slow: the client lists again and re-watches
			}
			c = next
		}
		_ = rc.SetWriteDeadline(time.Now().Add(writeSlack))
		if enc.Encode(c) != nil || rc.Flush() != nil {
			return
		}
	}
}

func (s *Server) reload(w http.ResponseWriter, r *http.Request) {
	if err := s.b.Reload(); err != nil {
		if errors.Is(err, runtime.ErrNotRunning) {
			s.fail(w, "", err)
			return
		}
		writeError(w, http.StatusBadRequest, Error{
			Code: CodeInvalidArgument, Message: "config rejected, previous config still active: " + err.Error(),
			Hint: "hearthctl config validate",
		})
		return
	}
	writeJSON(w, http.StatusOK, s.healthDoc())
}

// fail maps backend errors to HTTP status + stable error codes.
func (s *Server) fail(w http.ResponseWriter, name string, err error) {
	var (
		status = http.StatusInternalServerError
		e      = Error{Code: CodeInternal, Message: err.Error()}
	)
	switch {
	case errors.Is(err, runtime.ErrUnknownController):
		status, e = http.StatusNotFound, Error{Code: CodeNotFound, Message: fmt.Sprintf("unknown controller %q", name), Hint: "hearthctl get controllers"}
	case errors.Is(err, runtime.ErrControllerDisabled):
		status, e = http.StatusConflict, Error{Code: CodeInvalidArgument, Message: fmt.Sprintf("controller %q is disabled", name), Hint: "hearthctl enable " + name}
	case errors.Is(err, runtime.ErrControllerNotRunning):
		status, e = http.StatusConflict, Error{Code: CodeInvalidArgument, Message: fmt.Sprintf("controller %q is enabled but not running", name), Hint: "hearthctl describe ctl " + name}
	case errors.Is(err, runtime.ErrInvalidNotification):
		status, e = http.StatusBadRequest, Error{Code: CodeInvalidArgument, Message: err.Error()}
	case errors.Is(err, runtime.ErrInvalidSpec):
		status, e = http.StatusConflict, Error{Code: CodeInvalidArgument, Message: err.Error(), Hint: "hearthctl config validate"}
	case errors.Is(err, runtime.ErrTooManySecrets):
		status, e = http.StatusBadRequest, Error{Code: CodeInvalidArgument, Message: err.Error(), Hint: "delete unused secrets first"}
	case errors.Is(err, secrets.ErrInvalidName):
		status, e = http.StatusBadRequest, Error{Code: CodeInvalidArgument, Message: err.Error()}
	case errors.Is(err, secrets.ErrNoDataKey):
		status, e = http.StatusServiceUnavailable, Error{Code: CodeUnavailable, Message: err.Error(), Hint: "sudo hearthctl install"}
	case errors.Is(err, secrets.ErrNotFound):
		status, e = http.StatusNotFound, Error{Code: CodeNotFound, Message: fmt.Sprintf("secret %q not found", name), Hint: "hearthctl auth status"}
	case errors.Is(err, runtime.ErrNoSecrets):
		status, e = http.StatusServiceUnavailable, Error{Code: CodeUnavailable, Message: err.Error()}
	case errors.Is(err, runtime.ErrTriggerTimeout), errors.Is(err, context.DeadlineExceeded):
		status, e = http.StatusGatewayTimeout, Error{Code: CodeTimeout, Message: err.Error(), Hint: "the reconcile is still running; check hearthctl describe ctl " + name}
	case errors.Is(err, runtime.ErrNotRunning), errors.Is(err, context.Canceled):
		status, e = http.StatusServiceUnavailable, Error{Code: CodeUnavailable, Message: err.Error()}
	default:
		s.log.Error("api internal error", "err", err)
	}
	writeError(w, status, e)
}

// tooMany writes a 429 mapped to the "unavailable" code.
func tooMany(w http.ResponseWriter, hint string, retrySecs int) {
	w.Header().Set("Retry-After", strconv.Itoa(retrySecs))
	writeError(w, http.StatusTooManyRequests, Error{Code: CodeUnavailable, Message: "too many check requests", Hint: hint})
}

// extendWrite moves this response's write deadline to d from now (no-op when
// the ResponseWriter does not support deadlines, e.g. httptest).
func extendWrite(w http.ResponseWriter, d time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(d))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, e Error) {
	writeJSON(w, status, ErrorResponse{Error: e})
}

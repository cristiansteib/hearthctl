package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"syscall"
	"time"

	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

const (
	hintStartDaemon = "sudo systemctl start hearthctl (or run `hearthctl daemon`)"
	hintPermission  = "add your user to the hearthctl group (sudo usermod -aG hearthctl $USER, then log in again) or use sudo"
)

type client struct {
	socket string
	hc     *http.Client
}

// NewClient returns a Client speaking HTTP over the unix socket. Transport
// failures are returned as *Error with codes unavailable / permission_denied
// / timeout and an actionable hint.
func NewClient(socketPath string) Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: 5 * time.Second} // no http.Client.Timeout: reconcile waits can be long; callers pass per-request contexts
			return d.DialContext(ctx, "unix", socketPath)
		},
		DisableCompression: true,
	}
	return &client{socket: socketPath, hc: &http.Client{Transport: tr}}
}

func (c *client) Health(ctx context.Context) (Health, error) {
	var h Health
	return h, c.do(ctx, http.MethodGet, PathHealth, nil, &h)
}

func (c *client) ListControllers(ctx context.Context) ([]runtime.ControllerStatus, error) {
	var out []runtime.ControllerStatus
	return out, c.do(ctx, http.MethodGet, PathControllers, nil, &out)
}

func (c *client) GetController(ctx context.Context, name string) (runtime.ControllerStatus, error) {
	var out runtime.ControllerStatus
	return out, c.do(ctx, http.MethodGet, PathControllers+"/"+url.PathEscape(name), nil, &out)
}

func (c *client) Reconcile(ctx context.Context, name string, req ReconcileRequest) (runtime.ControllerStatus, error) {
	var out runtime.ControllerStatus
	return out, c.do(ctx, http.MethodPost, PathControllers+"/"+url.PathEscape(name)+"/reconcile", req, &out)
}

func (c *client) Events(ctx context.Context, controller string, limit int) ([]runtime.Event, error) {
	q := url.Values{}
	if controller != "" {
		q.Set("controller", controller)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	p := PathEvents
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	var out []runtime.Event
	return out, c.do(ctx, http.MethodGet, p, nil, &out)
}

// Watch follows GET /v1/watch (see Watcher).
func (c *client) Watch(ctx context.Context, f func(runtime.Change) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://hearthctl"+PathWatch, nil)
	if err != nil {
		return &Error{Code: CodeInternal, Message: err.Error()}
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return c.transportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return &Error{Code: codeForStatus(resp.StatusCode), Message: fmt.Sprintf("watch: HTTP %d", resp.StatusCode)}
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var ch runtime.Change
		if err := dec.Decode(&ch); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &Error{Code: CodeUnavailable, Message: "watch stream ended: " + err.Error(), Hint: "run the command again"}
		}
		if ch.Type == ChangeBookmark {
			continue
		}
		if err := f(ch); err != nil {
			return err
		}
	}
}

var _ Watcher = (*client)(nil)

func (c *client) Notify(ctx context.Context, kind runtime.EventKind, message string) (runtime.Event, error) {
	var out runtime.Event
	return out, c.do(ctx, http.MethodPost, PathEvents, NotifyRequest{Kind: kind, Message: message}, &out)
}

func (c *client) Reload(ctx context.Context) (Health, error) {
	var h Health
	return h, c.do(ctx, http.MethodPost, PathReload, nil, &h)
}

func (c *client) CheckController(ctx context.Context, name string) (runtime.ControllerStatus, error) {
	var out runtime.ControllerStatus
	return out, c.do(ctx, http.MethodPost, PathControllers+"/"+url.PathEscape(name)+"/check", nil, &out)
}

func (c *client) ListSecrets(ctx context.Context) ([]secrets.Info, error) {
	var out []secrets.Info
	return out, c.do(ctx, http.MethodGet, PathSecrets, nil, &out)
}

func (c *client) PutSecret(ctx context.Context, name, value string) (secrets.Info, error) {
	var out secrets.Info
	return out, c.do(ctx, http.MethodPut, PathSecrets+"/"+url.PathEscape(name), SecretPutRequest{Value: value}, &out)
}

func (c *client) DeleteSecret(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, PathSecrets+"/"+url.PathEscape(name), nil, nil)
}

func (c *client) CloudflareZones(ctx context.Context) ([]Zone, error) {
	var out []Zone
	return out, c.do(ctx, http.MethodGet, PathCloudflareZones, nil, &out)
}

var _ ZoneLister = (*client)(nil)

func (c *client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return &Error{Code: CodeInternal, Message: err.Error()}
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://hearthctl"+path, rd)
	if err != nil {
		return &Error{Code: CodeInternal, Message: err.Error()}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return c.transportError(ctx, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return c.transportError(ctx, err)
	}
	if resp.StatusCode/100 != 2 {
		var er ErrorResponse
		if json.Unmarshal(data, &er) == nil && er.Error.Code != "" {
			return &er.Error
		}
		return &Error{Code: codeForStatus(resp.StatusCode), Message: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(data))}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return &Error{Code: CodeInternal, Message: "decode response: " + err.Error()}
		}
	}
	return nil
}

func (c *client) transportError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return &Error{Code: CodeTimeout, Message: "request to daemon timed out"}
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return &Error{Code: CodePermissionDenied, Message: "permission denied on " + c.socket, Hint: hintPermission}
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ECONNREFUSED):
		return &Error{Code: CodeUnavailable, Message: "hearthctl daemon is not running (no socket at " + c.socket + ")", Hint: hintStartDaemon}
	default:
		return &Error{Code: CodeUnavailable, Message: "cannot reach daemon at " + c.socket + ": " + err.Error(), Hint: hintStartDaemon}
	}
}

func codeForStatus(status int) string {
	switch status {
	case http.StatusNotFound:
		return CodeNotFound
	case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity:
		return CodeInvalidArgument
	case http.StatusForbidden, http.StatusUnauthorized:
		return CodePermissionDenied
	case http.StatusGatewayTimeout, http.StatusRequestTimeout:
		return CodeTimeout
	case http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusTooManyRequests:
		return CodeUnavailable
	default:
		return CodeInternal
	}
}

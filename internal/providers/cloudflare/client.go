// Package cloudflare is a minimal, dependency-free Cloudflare API v4 client
// covering what hearthctl needs: token verification, zones and DNS records.
package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cristiansteib/hearthctl/internal/testhooks"
)

// DefaultBaseURL is the Cloudflare API v4 endpoint.
const DefaultBaseURL = "https://api.cloudflare.com/client/v4"

const (
	maxBody      = 4 << 20
	zonesPerPg   = 50
	recordsPerPg = 100
	userAgent    = "hearthctl"
)

// Client talks to the Cloudflare API with a bearer token. Safe for concurrent use.
type Client struct {
	token   string
	baseURL string
	hc      *http.Client
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL overrides the API base URL (tests: httptest server URL).
func WithBaseURL(u string) Option {
	return func(c *Client) {
		if u != "" {
			c.baseURL = strings.TrimRight(u, "/")
		}
	}
}

// WithHTTPClient overrides the HTTP client.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.hc = hc
		}
	}
}

// defaultBaseURL honours the hidden HEARTHCTL_CLOUDFLARE_API_BASE override,
// used only by end-to-end tests against a fake Cloudflare API (e2e builds only,
// see internal/testhooks).
func defaultBaseURL() string {
	if v := testhooks.Getenv("HEARTHCTL_CLOUDFLARE_API_BASE"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return DefaultBaseURL
}

// NewClient returns a client authenticating with token.
func NewClient(token string, opts ...Option) *Client {
	c := &Client{
		token:   strings.TrimSpace(token),
		baseURL: defaultBaseURL(),
		hc:      &http.Client{Timeout: 30 * time.Second},
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// WithToken returns a copy of c that authenticates with token; the copy shares
// c's base URL and HTTP client (and so its connection pool).
func (c *Client) WithToken(token string) *Client {
	cp := *c
	cp.token = strings.TrimSpace(token)
	return &cp
}

// String never reveals the token.
func (c *Client) String() string { return "cloudflare.Client{" + c.baseURL + "}" }

// TokenStatus is the result of VerifyToken.
type TokenStatus struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// Zone is a Cloudflare zone.
type Zone struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// DNSRecord is a Cloudflare DNS record.
type DNSRecord struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	TTL     int    `json:"ttl"`
}

type cfMessage struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type resultInfo struct {
	Page       int `json:"page"`
	PerPage    int `json:"per_page"`
	TotalPages int `json:"total_pages"`
	Count      int `json:"count"`
	TotalCount int `json:"total_count"`
}

type envelope struct {
	Success    bool            `json:"success"`
	Errors     []cfMessage     `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo *resultInfo     `json:"result_info"`
}

// do performs one API call and decodes envelope.result into out (if non-nil).
func (c *Client) do(ctx context.Context, method, path string, q url.Values, body, out any) (*resultInfo, error) {
	u := c.baseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("cloudflare: encode request: %w", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, fmt.Errorf("cloudflare: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		// *url.Error carries method+URL only; headers (token) are never included.
		return nil, &APIError{Message: fmt.Sprintf("%s %s: %v", method, path, errors.Unwrap(err)), err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, &APIError{StatusCode: 0, Message: fmt.Sprintf("%s %s: read body: %v", method, path, err), err: err}
	}

	var env envelope
	decErr := json.Unmarshal(raw, &env)
	if resp.StatusCode >= 300 || decErr != nil || !env.Success {
		ae := &APIError{
			StatusCode:     resp.StatusCode,
			RetryAfterHint: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
		if decErr == nil && len(env.Errors) > 0 {
			ae.Code, ae.Message = env.Errors[0].Code, env.Errors[0].Message
			for _, m := range env.Errors[1:] {
				ae.Message += "; " + m.Message
			}
		}
		if ae.Message == "" {
			ae.Message = http.StatusText(resp.StatusCode)
			if decErr != nil && resp.StatusCode < 300 {
				ae.Message = "malformed response: " + decErr.Error()
			}
		}
		return nil, ae
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return nil, &APIError{StatusCode: resp.StatusCode, Message: "malformed result: " + err.Error()}
		}
	}
	return env.ResultInfo, nil
}

// VerifyToken checks the token (GET /user/tokens/verify). A usable token has Status "active".
func (c *Client) VerifyToken(ctx context.Context) (TokenStatus, error) {
	var ts TokenStatus
	_, err := c.do(ctx, http.MethodGet, "/user/tokens/verify", nil, nil, &ts)
	return ts, err
}

// ListZones returns every zone the token can read, following pagination.
func (c *Client) ListZones(ctx context.Context) ([]Zone, error) {
	return c.listZones(ctx, "")
}

func (c *Client) listZones(ctx context.Context, name string) ([]Zone, error) {
	var all []Zone
	for page := 1; ; page++ {
		q := url.Values{"page": {strconv.Itoa(page)}, "per_page": {strconv.Itoa(zonesPerPg)}}
		if name != "" {
			q.Set("name", name)
		}
		var zs []Zone
		ri, err := c.do(ctx, http.MethodGet, "/zones", q, nil, &zs)
		if err != nil {
			return nil, err
		}
		all = append(all, zs...)
		if ri == nil || page >= ri.TotalPages || len(zs) == 0 {
			return all, nil
		}
	}
}

// ZoneIDByName resolves a zone name to its ID, considering only active zones.
// Returns an error wrapping ErrNotFound when there is none, or ErrAmbiguousZone
// when several active zones share the name.
func (c *Client) ZoneIDByName(ctx context.Context, name string) (string, error) {
	name = normName(name)
	zs, err := c.listZones(ctx, name)
	if err != nil {
		return "", err
	}
	var ids []string
	for _, z := range zs {
		if normName(z.Name) == name && z.Status == "active" {
			ids = append(ids, z.ID)
		}
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("zone %q: %w (missing, not active, or not accessible with this token)", name, ErrNotFound)
	case 1:
		return ids[0], nil
	}
	return "", fmt.Errorf("zone %q: %w (%d active zones with this name)", name, ErrAmbiguousZone, len(ids))
}

// ListDNSRecords lists records in zoneID matching the exact name and type
// (either may be empty to not filter), following pagination.
func (c *Client) ListDNSRecords(ctx context.Context, zoneID, name, rtype string) ([]DNSRecord, error) {
	var all []DNSRecord
	for page := 1; ; page++ {
		q := url.Values{"page": {strconv.Itoa(page)}, "per_page": {strconv.Itoa(recordsPerPg)}}
		if name != "" {
			q.Set("name", normName(name))
		}
		if rtype != "" {
			q.Set("type", strings.ToUpper(rtype))
		}
		var rs []DNSRecord
		ri, err := c.do(ctx, http.MethodGet, recordsPath(zoneID, ""), q, nil, &rs)
		if err != nil {
			return nil, err
		}
		all = append(all, rs...)
		if ri == nil || page >= ri.TotalPages || len(rs) == 0 {
			return all, nil
		}
	}
}

// GetDNSRecord fetches one record by ID.
func (c *Client) GetDNSRecord(ctx context.Context, zoneID, id string) (DNSRecord, error) {
	var r DNSRecord
	_, err := c.do(ctx, http.MethodGet, recordsPath(zoneID, id), nil, nil, &r)
	return r, err
}

// CreateDNSRecord creates r in zoneID. TTL 0 means automatic (1).
func (c *Client) CreateDNSRecord(ctx context.Context, zoneID string, r DNSRecord) (DNSRecord, error) {
	if r.Name == "" || r.Type == "" || r.Content == "" {
		return DNSRecord{}, errors.New("cloudflare: create record: name, type and content are required")
	}
	r.ID = ""
	if r.TTL == 0 {
		r.TTL = 1
	}
	var out DNSRecord
	_, err := c.do(ctx, http.MethodPost, recordsPath(zoneID, ""), nil, r, &out)
	return out, err
}

// PatchDNSRecordContent changes only the content of an existing record.
func (c *Client) PatchDNSRecordContent(ctx context.Context, zoneID, id, content string) (DNSRecord, error) {
	var out DNSRecord
	_, err := c.do(ctx, http.MethodPatch, recordsPath(zoneID, id), nil, map[string]string{"content": content}, &out)
	return out, err
}

func recordsPath(zoneID, id string) string {
	p := "/zones/" + url.PathEscape(zoneID) + "/dns_records"
	if id != "" {
		p += "/" + url.PathEscape(id)
	}
	return p
}

func normName(s string) string { return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".") }

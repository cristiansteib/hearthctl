package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testToken = "s3cr3t-token-value"

func ok(w http.ResponseWriter, result any, ri *resultInfo) {
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "errors": []any{}, "result": result, "result_info": ri})
}

func fail(w http.ResponseWriter, status, code int, msg string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []cfMessage{{code, msg}}, "result": nil})
}

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
			fail(w, 401, 10000, "Authentication error")
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return NewClient(testToken, WithBaseURL(srv.URL))
}

func TestVerifyToken(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/tokens/verify" || r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		ok(w, TokenStatus{ID: "tok1", Status: "active"}, nil)
	})
	ts, err := c.VerifyToken(context.Background())
	if err != nil || ts.ID != "tok1" || ts.Status != "active" {
		t.Fatalf("got %+v, %v", ts, err)
	}
}

func TestListZonesPagination(t *testing.T) {
	const total = 120
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		var zs []Zone
		for i := (page - 1) * per; i < min(page*per, total); i++ {
			zs = append(zs, Zone{ID: fmt.Sprintf("z%d", i), Name: fmt.Sprintf("d%d.com", i), Status: "active"})
		}
		ok(w, zs, &resultInfo{Page: page, PerPage: per, Count: len(zs), TotalCount: total, TotalPages: (total + per - 1) / per})
	})
	zs, err := c.ListZones(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(zs) != total || zs[0].ID != "z0" || zs[total-1].ID != fmt.Sprintf("z%d", total-1) {
		t.Fatalf("got %d zones", len(zs))
	}
}

func TestZoneIDByName(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("name") {
		case "example.com":
			ok(w, []Zone{{ID: "zid", Name: "example.com", Status: "active"}, {ID: "pend", Name: "example.com", Status: "pending"}}, &resultInfo{Page: 1, TotalPages: 1})
		default:
			ok(w, []Zone{}, &resultInfo{Page: 1, TotalPages: 0})
		}
	})
	id, err := c.ZoneIDByName(context.Background(), "Example.COM.")
	if err != nil || id != "zid" {
		t.Fatalf("got %q, %v", id, err)
	}
	if _, err := c.ZoneIDByName(context.Background(), "nope.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestZoneIDByNameActiveOnlyAndAmbiguous(t *testing.T) {
	zones := map[string][]Zone{
		"pending.com": {{ID: "p1", Name: "pending.com", Status: "pending"}},
		"dup.com":     {{ID: "d1", Name: "dup.com", Status: "active"}, {ID: "d2", Name: "dup.com", Status: "active"}},
	}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		ok(w, zones[r.URL.Query().Get("name")], &resultInfo{Page: 1, TotalPages: 1})
	})
	if _, err := c.ZoneIDByName(context.Background(), "pending.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pending zone: want ErrNotFound, got %v", err)
	}
	id, err := c.ZoneIDByName(context.Background(), "dup.com")
	if !errors.Is(err, ErrAmbiguousZone) || errors.Is(err, ErrNotFound) || id != "" {
		t.Fatalf("dup zone: %q %v", id, err)
	}
}

func TestAPIErrorRetryAfterMethod(t *testing.T) {
	var e error = &APIError{StatusCode: 429, RetryAfterHint: 7 * time.Second}
	ra, ok := e.(interface{ RetryAfter() time.Duration })
	if !ok || ra.RetryAfter() != 7*time.Second {
		t.Fatal("APIError must expose RetryAfter()")
	}
}

func TestDNSRecordsCRUD(t *testing.T) {
	var patched, created map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/zones/z1/dns_records":
			q := r.URL.Query()
			if q.Get("name") != "home.example.com" || q.Get("type") != "A" {
				t.Errorf("bad query %v", q)
			}
			ok(w, []DNSRecord{{ID: "r1", Name: "home.example.com", Type: "A", Content: "1.2.3.4", TTL: 1}}, &resultInfo{Page: 1, TotalPages: 1})
		case r.Method == http.MethodPatch && r.URL.Path == "/zones/z1/dns_records/r1":
			_ = json.Unmarshal(body, &patched)
			ok(w, DNSRecord{ID: "r1", Name: "home.example.com", Type: "A", Content: "5.6.7.8", TTL: 1}, nil)
		case r.Method == http.MethodGet && r.URL.Path == "/zones/z1/dns_records/r1":
			ok(w, DNSRecord{ID: "r1", Name: "home.example.com", Type: "A", Content: "5.6.7.8", TTL: 1}, nil)
		case r.Method == http.MethodPost && r.URL.Path == "/zones/z1/dns_records":
			_ = json.Unmarshal(body, &created)
			ok(w, DNSRecord{ID: "r2", Name: "new.example.com", Type: "AAAA", Content: "2001:4860::1", TTL: 1}, nil)
		default:
			fail(w, 404, 7003, "not found")
		}
	})
	ctx := context.Background()
	rs, err := c.ListDNSRecords(ctx, "z1", "home.example.com.", "a")
	if err != nil || len(rs) != 1 || rs[0].Content != "1.2.3.4" {
		t.Fatalf("list: %+v %v", rs, err)
	}
	r, err := c.PatchDNSRecordContent(ctx, "z1", "r1", "5.6.7.8")
	if err != nil || r.Content != "5.6.7.8" {
		t.Fatalf("patch: %+v %v", r, err)
	}
	if len(patched) != 1 || patched["content"] != "5.6.7.8" {
		t.Fatalf("patch body must only contain content: %v", patched)
	}
	if r, err = c.GetDNSRecord(ctx, "z1", "r1"); err != nil || r.Content != "5.6.7.8" {
		t.Fatalf("get: %+v %v", r, err)
	}
	r, err = c.CreateDNSRecord(ctx, "z1", DNSRecord{ID: "ignored", Name: "new.example.com", Type: "AAAA", Content: "2001:4860::1"})
	if err != nil || r.ID != "r2" {
		t.Fatalf("create: %+v %v", r, err)
	}
	if _, has := created["id"]; has || created["ttl"] != float64(1) || created["proxied"] != false {
		t.Fatalf("create body: %v", created)
	}
	_, err = c.GetDNSRecord(ctx, "z1", "missing")
	if ae, ok := AsAPIError(err); !ok || !ae.IsNotFound() || ae.Retryable() || ae.IsAuth() {
		t.Fatalf("want not-found APIError, got %v", err)
	}
}

func TestErrorMapping(t *testing.T) {
	cases := []struct {
		name                string
		status, code        int
		retryAfter          string
		wantRetry, wantAuth bool
		wantRA              time.Duration
	}{
		{"401", 401, 10000, "", false, true, 0},
		{"403", 403, 9109, "", false, true, 0},
		{"400 auth code", 400, 9109, "", false, true, 0},
		{"400 invalid token code", 400, 1000, "", false, true, 0},
		{"429", 429, 971, "7", true, false, 7 * time.Second},
		{"500", 500, 0, "", true, false, 0},
		{"503 date retry-after", 503, 0, time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat), true, false, 0},
		{"400", 400, 9005, "", false, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				if tc.code == 0 {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte("<html>bad gateway</html>"))
					return
				}
				fail(w, tc.status, tc.code, "boom")
			})
			_, err := c.VerifyToken(context.Background())
			ae, ok := AsAPIError(err)
			if !ok {
				t.Fatalf("want *APIError, got %T %v", err, err)
			}
			if ae.StatusCode != tc.status || ae.Code != tc.code || ae.Retryable() != tc.wantRetry || ae.IsAuth() != tc.wantAuth {
				t.Fatalf("got %+v retry=%v auth=%v", ae, ae.Retryable(), ae.IsAuth())
			}
			if tc.wantRA != 0 && ae.RetryAfter() != tc.wantRA {
				t.Fatalf("RetryAfter %v want %v", ae.RetryAfter(), tc.wantRA)
			}
			if strings.HasPrefix(tc.name, "503") && (ae.RetryAfter() < 60*time.Second || ae.RetryAfter() > 91*time.Second) {
				t.Fatalf("RetryAfter from date: %v", ae.RetryAfter())
			}
			if strings.Contains(err.Error(), testToken) {
				t.Fatal("token leaked into error")
			}
		})
	}
}

func TestSuccessFalseWith200(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":1003,"message":"Invalid or missing zone id."}]}`))
	})
	_, err := c.ListZones(context.Background())
	if ae, ok := AsAPIError(err); !ok || ae.Code != 1003 || ae.Retryable() {
		t.Fatalf("got %v", err)
	}
}

func TestNetworkErrorRetryable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	u := srv.URL
	srv.Close()
	c := NewClient(testToken, WithBaseURL(u))
	_, err := c.VerifyToken(context.Background())
	ae, ok := AsAPIError(err)
	if !ok || ae.StatusCode != 0 || !ae.Retryable() || ae.IsAuth() {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatal("token leaked")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.VerifyToken(ctx)
	if IsRetryable(err) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx must not be retryable: %v", err)
	}
}

func TestTokenNotInString(t *testing.T) {
	if s := fmt.Sprintf("%v %s", NewClient(testToken), NewClient(testToken)); strings.Contains(s, testToken) {
		t.Fatal("token leaked via String")
	}
}

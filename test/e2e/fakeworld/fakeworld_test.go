package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func do(t *testing.T, method, url, body string, hdr map[string]string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func TestFakeWorld(t *testing.T) {
	dir := t.TempDir()
	for tag, content := range map[string]string{"v1.0.0": "old", "v1.0.10": "new", "v1.0.9": "mid"} {
		os.MkdirAll(filepath.Join(dir, tag), 0o755)
		os.WriteFile(filepath.Join(dir, tag, "checksums.txt"), []byte(content), 0o644)
	}
	w := newWorld(dir)
	w.published["v1.0.0"] = true
	srv := httptest.NewServer(w.handler())
	defer srv.Close()
	u := srv.URL
	auth := map[string]string{"Authorization": "Bearer e2e-token"}

	// IP
	if _, b, _ := do(t, "GET", u+"/ip/a", "", nil); strings.TrimSpace(b) != "1.2.3.4" {
		t.Fatalf("ip: %q", b)
	}
	do(t, "POST", u+"/_ctl/ip/b", "5.6.7.8", nil)
	if _, b, _ := do(t, "GET", u+"/ip/b", "", nil); strings.TrimSpace(b) != "5.6.7.8" {
		t.Fatalf("ip b: %q", b)
	}

	// CF auth
	if c, _, _ := do(t, "GET", u+"/cf/client/v4/user/tokens/verify", "", map[string]string{"Authorization": "Bearer nope"}); c != 401 {
		t.Fatalf("bad token: %d", c)
	}
	if c, b, _ := do(t, "GET", u+"/cf/client/v4/user/tokens/verify", "", auth); c != 200 || !strings.Contains(b, `"active"`) {
		t.Fatalf("verify: %d %s", c, b)
	}
	// list + patch
	_, b, _ := do(t, "GET", u+"/cf/client/v4/zones?name=example.com", "", auth)
	if !strings.Contains(b, "zone-example") || !strings.Contains(b, "total_pages") {
		t.Fatalf("zones: %s", b)
	}
	_, b, _ = do(t, "GET", u+"/cf/client/v4/zones/zone-example/dns_records?name=home.example.com&type=A", "", auth)
	if !strings.Contains(b, "rec-home") || !strings.Contains(b, "9.9.9.9") {
		t.Fatalf("records: %s", b)
	}
	if c, b, _ := do(t, "PATCH", u+"/cf/client/v4/zones/zone-example/dns_records/rec-home", `{"content":"1.2.3.4"}`, auth); c != 200 || !strings.Contains(b, "1.2.3.4") {
		t.Fatalf("patch: %d %s", c, b)
	}
	if _, b, _ := do(t, "GET", u+"/_ctl/cf/writes", "", nil); !strings.Contains(b, "PATCH") {
		t.Fatalf("writes: %s", b)
	}
	do(t, "POST", u+"/_ctl/cf/fail?status=503&count=1", "", nil)
	if c, _, _ := do(t, "GET", u+"/cf/client/v4/zones", "", auth); c != 503 {
		t.Fatalf("fail inject: %d", c)
	}
	if c, _, _ := do(t, "GET", u+"/cf/client/v4/zones", "", auth); c != 200 {
		t.Fatalf("after fail: %d", c)
	}

	// GitHub ETag/304 + publish
	c, b, h := do(t, "GET", u+"/gh/repos/o/r/releases/latest", "", nil)
	etag := h.Get("ETag")
	if c != 200 || etag == "" || !strings.Contains(b, `"v1.0.0"`) {
		t.Fatalf("latest: %d %s %q", c, b, etag)
	}
	if c, _, _ := do(t, "GET", u+"/gh/repos/o/r/releases/latest", "", map[string]string{"If-None-Match": etag}); c != 304 {
		t.Fatalf("etag: %d", c)
	}
	if c, _, _ := do(t, "GET", u+"/releases/download/v1.0.10/checksums.txt", "", nil); c != 404 {
		t.Fatalf("unpublished download: %d", c)
	}
	do(t, "POST", u+"/_ctl/gh/publish?tag=v1.0.9", "", nil)
	do(t, "POST", u+"/_ctl/gh/publish?tag=v1.0.10", "", nil)
	c, b, h = do(t, "GET", u+"/gh/repos/o/r/releases/latest", "", map[string]string{"If-None-Match": etag})
	if c != 200 || !strings.Contains(b, `"v1.0.10"`) || h.Get("ETag") == etag {
		t.Fatalf("after publish: %d %s", c, b)
	}
	if c, b, _ := do(t, "GET", u+"/releases/download/v1.0.10/checksums.txt", "", nil); c != 200 || b != "new" {
		t.Fatalf("download: %d %q", c, b)
	}
	if _, b, _ := do(t, "GET", u+"/_ctl/gh/stats", "", nil); !strings.Contains(b, `"notModified":1`) || !strings.Contains(b, `"latestCalls":3`) {
		t.Fatalf("stats: %s", b)
	}
}

// Command fakeworld is a hermetic fake of the external services hearthctl talks
// to (GitHub releases API + downloads, Cloudflare API v4, public-IP echo) for
// end-to-end tests. Stdlib only. Control endpoints live under /_ctl/.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type record struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	TTL     int    `json:"ttl"`
	ZoneID  string `json:"zone_id,omitempty"`
}

type zone struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// WriteLog is one mutating Cloudflare call.
type WriteLog struct {
	Time   time.Time       `json:"time"`
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Body   json.RawMessage `json:"body,omitempty"`
}

type world struct {
	mu          sync.Mutex
	ip          string
	ipOverride  map[string]string // per-source ("a","b","c") override
	token       string
	zones       []zone
	records     []record
	writes      []WriteLog
	failStatus  int
	failCount   int
	nextID      int
	releasesDir string
	published   map[string]bool
	latestCalls int
	notModified int
	tgMessages  []map[string]any
	tgUpdates   []map[string]any
	tgCalls     []string
}

// tgToken is the bot token fakeworld's Telegram accepts.
const tgToken = "123456:e2e-bot-token"

func newWorld(dir string) *world {
	w := &world{
		ip: "1.2.3.4", ipOverride: map[string]string{}, token: "e2e-token",
		zones:       []zone{{ID: "zone-example", Name: "example.com", Status: "active"}},
		records:     []record{{ID: "rec-home", Name: "home.example.com", Type: "A", Content: "9.9.9.9", TTL: 1, ZoneID: "zone-example"}},
		releasesDir: dir, published: map[string]bool{},
	}
	w.tgPush(4242, "hi") // so `auth telegram` lists the chat
	return w
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8099", "listen address")
	dir := flag.String("releases", "", "directory containing release dirs (DIR/<tag>/<file>)")
	pub := flag.String("publish", "", "comma-separated tags to publish initially")
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	w := newWorld(*dir)
	for _, t := range strings.Split(*pub, ",") {
		if t = strings.TrimSpace(t); t != "" {
			w.published[t] = true
		}
	}
	log.Printf("fakeworld listening on %s (releases=%q)", *addr, *dir)
	log.Fatal(http.ListenAndServe(*addr, w.handler()))
}

func (w *world) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/_ctl/health", func(rw http.ResponseWriter, _ *http.Request) { io.WriteString(rw, "ok\n") })
	mux.HandleFunc("/ip/", w.handleIP)
	mux.HandleFunc("/_ctl/ip", w.ctlIP)
	mux.HandleFunc("/_ctl/ip/", w.ctlIP)
	mux.HandleFunc("/cf/client/v4/", w.handleCF)
	mux.HandleFunc("/_ctl/cf/records", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		writeJSON(rw, 200, w.records)
	})
	mux.HandleFunc("/_ctl/cf/writes", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		out := w.writes
		if out == nil {
			out = []WriteLog{}
		}
		writeJSON(rw, 200, out)
	})
	mux.HandleFunc("/_ctl/cf/token", func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
		w.mu.Lock()
		w.token = strings.TrimSpace(string(b))
		w.mu.Unlock()
		io.WriteString(rw, "ok\n")
	})
	mux.HandleFunc("/_ctl/cf/fail", func(rw http.ResponseWriter, r *http.Request) {
		st, _ := strconv.Atoi(r.URL.Query().Get("status"))
		n, err := strconv.Atoi(r.URL.Query().Get("count"))
		if err != nil {
			n = 1
		}
		w.mu.Lock()
		w.failStatus, w.failCount = st, n
		w.mu.Unlock()
		io.WriteString(rw, "ok\n")
	})
	mux.HandleFunc("/tg/", w.handleTG)
	// POST /_ctl/tg/push?from=ID with a text body: a user writes to the bot.
	mux.HandleFunc("/_ctl/tg/push", func(rw http.ResponseWriter, r *http.Request) {
		from, _ := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)
		text, _ := io.ReadAll(r.Body)
		w.tgPush(from, string(text))
	})
	mux.HandleFunc("/_ctl/tg/calls", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		json.NewEncoder(rw).Encode(w.tgCalls)
	})
	mux.HandleFunc("/_ctl/tg/messages", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		json.NewEncoder(rw).Encode(append([]map[string]any{}, w.tgMessages...))
	})
	mux.HandleFunc("/gh/repos/", w.handleGH)
	mux.HandleFunc("/_ctl/gh/stats", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		writeJSON(rw, 200, map[string]int{"latestCalls": w.latestCalls, "notModified": w.notModified})
	})
	mux.HandleFunc("/_ctl/gh/publish", func(rw http.ResponseWriter, r *http.Request) {
		tag := r.URL.Query().Get("tag")
		if !validTag(tag) || !w.isDir(tag) {
			http.Error(rw, "unknown release dir", 404)
			return
		}
		w.mu.Lock()
		w.published[tag] = true
		w.mu.Unlock()
		io.WriteString(rw, "ok\n")
	})
	mux.HandleFunc("/releases/download/", w.handleDownload)
	return logging(mux)
}

func logging(h http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		sr := &statusRec{ResponseWriter: rw, code: 200}
		h.ServeHTTP(sr, r)
		fmt.Fprintf(os.Stderr, "%s %s %s -> %d\n", time.Now().Format("15:04:05.000"), r.Method, r.URL.RequestURI(), sr.code)
	})
}

type statusRec struct {
	http.ResponseWriter
	code int
}

func (s *statusRec) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }

func writeJSON(rw http.ResponseWriter, code int, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(code)
	json.NewEncoder(rw).Encode(v)
}

// ---- IP echo ----

func (w *world) handleIP(rw http.ResponseWriter, r *http.Request) {
	src := strings.TrimPrefix(r.URL.Path, "/ip/")
	if src != "a" && src != "b" && src != "c" {
		http.NotFound(rw, r)
		return
	}
	w.mu.Lock()
	ip := w.ip
	if o, ok := w.ipOverride[src]; ok {
		ip = o
	}
	w.mu.Unlock()
	rw.Header().Set("Content-Type", "text/plain")
	io.WriteString(rw, ip+"\n")
}

// ctlIP: POST /_ctl/ip sets the global IP (clearing overrides); POST /_ctl/ip/b
// sets an override for one source only; an empty body on /_ctl/ip/b clears it.
func (w *world) ctlIP(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(rw, "POST only", 405)
		return
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 256))
	v := strings.TrimSpace(string(b))
	w.mu.Lock()
	defer w.mu.Unlock()
	if src := strings.TrimPrefix(r.URL.Path, "/_ctl/ip"); src != "" {
		src = strings.Trim(src, "/")
		if src != "a" && src != "b" && src != "c" {
			http.NotFound(rw, r)
			return
		}
		if v == "" {
			delete(w.ipOverride, src)
		} else {
			w.ipOverride[src] = v
		}
	} else {
		if v == "" {
			http.Error(rw, "empty ip", 400)
			return
		}
		w.ip = v
		w.ipOverride = map[string]string{}
	}
	io.WriteString(rw, "ok\n")
}

// ---- Cloudflare ----

func cfErr(rw http.ResponseWriter, status, code int, msg string) {
	writeJSON(rw, status, map[string]any{
		"success": false, "errors": []map[string]any{{"code": code, "message": msg}},
		"messages": []any{}, "result": nil,
	})
}

func cfOK(rw http.ResponseWriter, result any, ri map[string]int) {
	env := map[string]any{"success": true, "errors": []any{}, "messages": []any{}, "result": result}
	if ri != nil {
		env["result_info"] = ri
	}
	writeJSON(rw, 200, env)
}

func paginate(q map[string][]string, total, defPer int) (lo, hi int, ri map[string]int) {
	page, per := 1, defPer
	if v, err := strconv.Atoi(first(q["page"])); err == nil && v > 0 {
		page = v
	}
	if v, err := strconv.Atoi(first(q["per_page"])); err == nil && v > 0 {
		per = v
	}
	lo = (page - 1) * per
	if lo > total {
		lo = total
	}
	hi = lo + per
	if hi > total {
		hi = total
	}
	pages := (total + per - 1) / per
	if pages == 0 {
		pages = 1
	}
	return lo, hi, map[string]int{"page": page, "per_page": per, "total_pages": pages, "count": hi - lo, "total_count": total}
}

func first(s []string) string {
	if len(s) > 0 {
		return s[0]
	}
	return ""
}

func (w *world) handleCF(rw http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/cf/client/v4")
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(io.LimitReader(r.Body, 1<<20))
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.failCount > 0 {
		w.failCount--
		cfErr(rw, w.failStatus, 10000, "injected failure")
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+w.token {
		cfErr(rw, 401, 1000, "Invalid API Token")
		return
	}
	if path == "/user/tokens/verify" && r.Method == http.MethodGet {
		cfOK(rw, map[string]string{"id": "tok1", "status": "active"}, nil)
		return
	}
	if path == "/zones" && r.Method == http.MethodGet {
		name := strings.ToLower(r.URL.Query().Get("name"))
		var zs []zone
		for _, z := range w.zones {
			if name == "" || z.Name == name {
				zs = append(zs, z)
			}
		}
		lo, hi, ri := paginate(r.URL.Query(), len(zs), 20)
		cfOK(rw, append([]zone{}, zs[lo:hi]...), ri)
		return
	}
	parts := strings.Split(strings.Trim(path, "/"), "/") // zones, {zid}, dns_records[, {id}]
	if len(parts) < 3 || len(parts) > 4 || parts[0] != "zones" || parts[2] != "dns_records" {
		cfErr(rw, 404, 7003, "No route for that URI")
		return
	}
	zid := parts[1]
	if !w.hasZone(zid) {
		cfErr(rw, 404, 7003, "Could not route to /zones/"+zid+", perhaps your object identifier is invalid?")
		return
	}
	if r.Method != http.MethodGet {
		w.writes = append(w.writes, WriteLog{Time: time.Now().UTC(), Method: r.Method, Path: path, Body: json.RawMessage(validJSON(body))})
	}
	if len(parts) == 3 {
		switch r.Method {
		case http.MethodGet:
			q := r.URL.Query()
			var rs []record
			for _, rec := range w.records {
				if rec.ZoneID == zid && (q.Get("name") == "" || rec.Name == strings.ToLower(q.Get("name"))) &&
					(q.Get("type") == "" || rec.Type == strings.ToUpper(q.Get("type"))) {
					rs = append(rs, rec)
				}
			}
			lo, hi, ri := paginate(q, len(rs), 100)
			cfOK(rw, append([]record{}, rs[lo:hi]...), ri)
		case http.MethodPost:
			var in record
			if json.Unmarshal(body, &in) != nil || in.Name == "" || in.Type == "" || in.Content == "" {
				cfErr(rw, 400, 9004, "Invalid request body")
				return
			}
			w.nextID++
			in.ID, in.ZoneID = fmt.Sprintf("rec-new-%d", w.nextID), zid
			in.Name, in.Type = strings.ToLower(in.Name), strings.ToUpper(in.Type)
			if in.TTL == 0 {
				in.TTL = 1
			}
			w.records = append(w.records, in)
			cfOK(rw, in, nil)
		default:
			cfErr(rw, 405, 10000, "Method not allowed")
		}
		return
	}
	for i := range w.records {
		rec := &w.records[i]
		if rec.ID != parts[3] || rec.ZoneID != zid {
			continue
		}
		switch r.Method {
		case http.MethodGet:
			cfOK(rw, rec, nil)
		case http.MethodPatch:
			var in map[string]json.RawMessage
			if json.Unmarshal(body, &in) != nil {
				cfErr(rw, 400, 9004, "Invalid request body")
				return
			}
			for k, v := range in {
				switch k {
				case "content":
					json.Unmarshal(v, &rec.Content)
				case "proxied":
					json.Unmarshal(v, &rec.Proxied)
				case "ttl":
					json.Unmarshal(v, &rec.TTL)
				case "name":
					json.Unmarshal(v, &rec.Name)
				}
			}
			cfOK(rw, rec, nil)
		default:
			cfErr(rw, 405, 10000, "Method not allowed")
		}
		return
	}
	cfErr(rw, 404, 81044, "Record does not exist.")
}

func (w *world) hasZone(id string) bool {
	for _, z := range w.zones {
		if z.ID == id {
			return true
		}
	}
	return false
}

func validJSON(b []byte) []byte {
	if json.Valid(b) {
		return b
	}
	return []byte("null")
}

// ---- GitHub ----

var tagRE = regexp.MustCompile(`^v?\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

func validTag(t string) bool { return tagRE.MatchString(t) }

func (w *world) isDir(tag string) bool {
	if w.releasesDir == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(w.releasesDir, tag))
	return err == nil && st.IsDir()
}

// semverLess compares vX.Y.Z[-pre]; a release outranks its own prerelease.
func semverLess(a, b string) bool {
	pa, pb := splitVer(a), splitVer(b)
	for i := 0; i < 3; i++ {
		if pa.n[i] != pb.n[i] {
			return pa.n[i] < pb.n[i]
		}
	}
	if (pa.pre == "") != (pb.pre == "") {
		return pa.pre != ""
	}
	return pa.pre < pb.pre
}

type ver struct {
	n   [3]int
	pre string
}

func splitVer(s string) ver {
	s = strings.TrimPrefix(s, "v")
	var v ver
	if i := strings.IndexByte(s, '-'); i >= 0 {
		s, v.pre = s[:i], s[i+1:]
	}
	for i, p := range strings.SplitN(s, ".", 3) {
		v.n[i], _ = strconv.Atoi(p)
	}
	return v
}

// handleGH serves the subset of the GitHub releases API used by hearthctl
// (releases/latest with ETag) and by mise's github backend (release list and
// releases/tags/{tag}).
func (w *world) handleGH(rw http.ResponseWriter, r *http.Request) {
	p := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/gh/repos/"), "/"), "/")
	if r.Method != http.MethodGet || len(p) < 3 || p[2] != "releases" {
		http.NotFound(rw, r)
		return
	}
	w.mu.Lock()
	tags := w.publishedTags() // ascending
	w.mu.Unlock()
	switch {
	case len(p) == 3: // list, newest first
		rels := []map[string]any{}
		for i := len(tags) - 1; i >= 0; i-- {
			rels = append(rels, w.releaseJSON(tags[i], r.Host))
		}
		writeJSON(rw, 200, rels)
	case len(p) == 5 && p[3] == "tags":
		for _, t := range tags {
			if t == p[4] {
				writeJSON(rw, 200, w.releaseJSON(t, r.Host))
				return
			}
		}
		writeJSON(rw, 404, map[string]string{"message": "Not Found"})
	case len(p) == 4 && p[3] == "latest":
		w.handleLatest(rw, r, tags)
	default:
		http.NotFound(rw, r)
	}
}

// publishedTags returns published release dirs sorted ascending by semver. Caller holds w.mu.
func (w *world) publishedTags() []string {
	var tags []string
	for t := range w.published {
		if w.isDir(t) {
			tags = append(tags, t)
		}
	}
	sort.Slice(tags, func(i, j int) bool { return semverLess(tags[i], tags[j]) })
	return tags
}

func (w *world) releaseJSON(tag, host string) map[string]any {
	base := "http://" + host + "/releases/download/" + tag + "/"
	type asset struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
		API  string `json:"url"`
		Size int64  `json:"size"`
		Type string `json:"content_type"`
	}
	assets := []asset{}
	ents, _ := os.ReadDir(filepath.Join(w.releasesDir, tag))
	for i, e := range ents {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			assets = append(assets, asset{i + 1, e.Name(), base + e.Name(), base + e.Name(), info.Size(), "application/octet-stream"})
		}
	}
	return map[string]any{
		"tag_name": tag, "name": tag, "draft": false, "prerelease": false,
		"published_at": "2026-01-01T00:00:00Z", "created_at": "2026-01-01T00:00:00Z", "assets": assets,
	}
}

func (w *world) handleLatest(rw http.ResponseWriter, r *http.Request, tags []string) {
	w.mu.Lock()
	w.latestCalls++
	w.mu.Unlock()
	if len(tags) == 0 {
		writeJSON(rw, 404, map[string]string{"message": "Not Found"})
		return
	}
	out, _ := json.Marshal(w.releaseJSON(tags[len(tags)-1], r.Host))
	sum := sha256.Sum256(out)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	rw.Header().Set("ETag", etag)
	if inm := r.Header.Get("If-None-Match"); inm == etag || inm == "W/"+etag {
		w.mu.Lock()
		w.notModified++
		w.mu.Unlock()
		rw.WriteHeader(http.StatusNotModified)
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	rw.Write(out)
}

// GET /releases/download/{tag}/{file}; only published tags are served.
func (w *world) handleDownload(rw http.ResponseWriter, r *http.Request) {
	p := strings.Split(strings.TrimPrefix(r.URL.Path, "/releases/download/"), "/")
	if len(p) != 2 || !validTag(p[0]) || p[1] == "" || p[1] == "." || p[1] == ".." {
		http.NotFound(rw, r)
		return
	}
	w.mu.Lock()
	ok := w.published[p[0]] && w.releasesDir != ""
	w.mu.Unlock()
	if !ok {
		http.NotFound(rw, r)
		return
	}
	http.ServeFile(rw, r, filepath.Join(w.releasesDir, p[0], p[1]))
}

// handleTG fakes the Telegram Bot API: /tg/bot<token>/<method>.
func (w *world) handleTG(rw http.ResponseWriter, r *http.Request) {
	tok, method, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/tg/bot"), "/")
	rw.Header().Set("Content-Type", "application/json")
	if tok != tgToken {
		rw.WriteHeader(http.StatusUnauthorized)
		io.WriteString(rw, `{"ok":false,"error_code":401,"description":"Unauthorized"}`)
		return
	}
	switch method {
	case "getMe":
		io.WriteString(rw, `{"ok":true,"result":{"id":123456,"is_bot":true,"username":"e2e_bot"}}`)
	case "getUpdates":
		var q struct {
			Offset  int64 `json:"offset"`
			Timeout int   `json:"timeout"`
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		deadline := time.Now().Add(min(time.Duration(q.Timeout)*time.Second, time.Second))
		for {
			w.mu.Lock()
			var out []map[string]any
			for _, u := range w.tgUpdates {
				if u["update_id"].(int64) >= q.Offset {
					out = append(out, u)
				}
			}
			w.mu.Unlock()
			if len(out) > 0 || time.Now().After(deadline) {
				json.NewEncoder(rw).Encode(map[string]any{"ok": true, "result": out})
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	case "setMyCommands":
		io.WriteString(rw, `{"ok":true,"result":true}`)
	case "sendMessage":
		var m map[string]any
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			rw.WriteHeader(http.StatusBadRequest)
			io.WriteString(rw, `{"ok":false,"error_code":400,"description":"Bad Request"}`)
			return
		}
		w.mu.Lock()
		w.tgMessages = append(w.tgMessages, m)
		w.mu.Unlock()
		io.WriteString(rw, `{"ok":true,"result":{"message_id":1}}`)
	case "setMyDescription", "setMyShortDescription", "setMyProfilePhoto", "leaveChat", "setChatPhoto":
		w.mu.Lock()
		w.tgCalls = append(w.tgCalls, method)
		w.mu.Unlock()
		io.WriteString(rw, `{"ok":true,"result":true}`)
	default:
		rw.WriteHeader(http.StatusNotFound)
		io.WriteString(rw, `{"ok":false,"error_code":404,"description":"Not Found"}`)
	}
}

// tgPush queues a message from user from (also the private chat id).
func (w *world) tgPush(from int64, text string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	id := int64(len(w.tgUpdates) + 1)
	w.tgUpdates = append(w.tgUpdates, map[string]any{"update_id": id, "message": map[string]any{
		"message_id": id, "date": time.Now().Unix(), "text": text,
		"from": map[string]any{"id": from, "is_bot": false, "first_name": "Alice"},
		"chat": map[string]any{"id": from, "type": "private", "first_name": "Alice"},
	}})
}

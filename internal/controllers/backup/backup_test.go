package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

func tree(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	for p, c := range map[string]string{
		"a.txt": "alpha", "sub/b.txt": "beta", "sub/skip.tmp": "nope", "cache/x": "cached",
	} {
		f := filepath.Join(d, p)
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("a.txt", filepath.Join(d, "link")); err != nil {
		t.Fatal(err)
	}
	return d
}

// open decrypts and untars an archive into name -> content ("->target" for links).
func open(t *testing.T, id age.Identity, data []byte) map[string]string {
	t.Helper()
	r, err := age.Decrypt(bytes.NewReader(data), id)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		switch h.Typeflag {
		case tar.TypeReg:
			b, _ := io.ReadAll(tr)
			out[h.Name] = string(b)
		case tar.TypeSymlink:
			out[h.Name] = "->" + h.Linkname
		}
	}
}

func TestArchiveRoundTrip(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	d := tree(t)
	var buf bytes.Buffer
	st, err := writeArchive(context.Background(), &buf, []string{d}, []string{"*.tmp", filepath.Join(d, "cache")}, []age.Recipient{id.Recipient()})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(buf.Bytes(), []byte("alpha")) {
		t.Fatal("plaintext in the archive")
	}
	got := open(t, id, buf.Bytes())
	root := strings.TrimPrefix(d, "/")
	want := map[string]string{root + "/a.txt": "alpha", root + "/sub/b.txt": "beta", root + "/link": "->a.txt"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if st.Files != 2 || st.Bytes != 9 {
		t.Fatalf("stats %+v", st)
	}
	if _, err := writeArchive(context.Background(), io.Discard, []string{d + "/missing"}, nil, []age.Recipient{id.Recipient()}); err == nil {
		t.Fatal("a missing path is not an error")
	}
}

func TestRetention(t *testing.T) {
	base := time.Date(2026, 12, 15, 3, 0, 0, 0, time.Local)
	var snaps []snapshot
	for i := range 60 { // one a day for 60 days, plus an extra one today
		snaps = append(snaps, snapshot{Name: fmt.Sprint(i), Time: base.AddDate(0, 0, -i)})
	}
	snaps = append([]snapshot{{Name: "today2", Time: base.Add(time.Hour)}}, snaps...)
	gone := expired(snaps, Retention{KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 3})
	kept := map[string]bool{}
	for _, s := range snaps {
		kept[s.Name] = true
	}
	for _, g := range gone {
		delete(kept, g.Name)
	}
	if !kept["today2"] || kept["0"] {
		t.Fatalf("daily keeps the newest of a day only: %v", kept)
	}
	if n := len(kept); n < 9 || n > 12 {
		t.Fatalf("kept %d: %v", n, kept)
	}
	if got := expired(snaps, Retention{}); got != nil {
		t.Fatal("zero retention deletes")
	}
	if got := expired(snaps[:1], Retention{KeepLast: 0, KeepDaily: 0, KeepMonthly: 1}); got != nil {
		t.Fatal("the only snapshot is deleted")
	}
}

func TestSnapshotNamesAndSchedule(t *testing.T) {
	ts := time.Date(2026, 12, 15, 3, 30, 0, 0, time.UTC)
	n := snapshotName("etc", ts)
	if n != "etc-20261215T033000Z.tar.gz.age" {
		t.Fatal(n)
	}
	if got, ok := parseSnapshot("etc", n); !ok || !got.Equal(ts) {
		t.Fatal("parse")
	}
	for _, other := range []string{"etc-x-20261215T033000Z.tar.gz.age", "etcd-20261215T033000Z.tar.gz.age", "etc-20261215T033000Z.tar.gz", "notes.txt"} {
		if _, ok := parseSnapshot("etc", other); ok {
			t.Errorf("%s parsed as a snapshot of etc", other)
		}
	}
	last := time.Date(2026, 12, 15, 4, 0, 0, 0, time.Local)
	if got := (Schedule{At: "03:30"}).next(last); !got.Equal(time.Date(2026, 12, 16, 3, 30, 0, 0, time.Local)) {
		t.Fatalf("at: %v", got)
	}
	if got := (Schedule{Interval: 6 * time.Hour}).next(last); !got.Equal(last.Add(6 * time.Hour)) {
		t.Fatalf("interval: %v", got)
	}
	if !(Schedule{Interval: time.Hour}).next(time.Time{}).IsZero() {
		t.Fatal("never ran must be due")
	}
}

type memSecrets map[string]string

func (m memSecrets) Get(n string) ([]byte, error) {
	if v, ok := m[n]; ok {
		return []byte(v), nil
	}
	return nil, secrets.ErrNotFound
}
func (m memSecrets) Put(string, []byte) error          { return nil }
func (m memSecrets) Delete(string) error               { return nil }
func (m memSecrets) Stat(string) (secrets.Info, error) { return secrets.Info{}, nil }
func (m memSecrets) List() ([]secrets.Info, error)     { return nil, nil }

func decoder(s string) func(any) error {
	return func(v any) error {
		dec := yaml.NewDecoder(strings.NewReader(s))
		dec.KnownFields(true)
		return dec.Decode(v)
	}
}

func TestLocalBackupEndToEnd(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	src, dst := tree(t), t.TempDir()
	// An old snapshot that retention removes and a foreign file it never touches.
	old := filepath.Join(dst, "etc")
	_ = os.MkdirAll(old, 0o755)
	for _, n := range []string{"etc-20200101T000000Z.tar.gz.age", "etc-20200102T000000Z.tar.gz.age", "notes.txt"} {
		_ = os.WriteFile(filepath.Join(old, n), []byte("x"), 0o644)
	}
	ms := runtime.NewMemoryStatus(Name, Description)
	c := New(runtime.Deps{Status: ms, StateDir: t.TempDir()}).(*controller)
	spec := fmt.Sprintf(`backups:
  - name: etc
    paths: [%s]
    exclude: ["*.tmp"]
    destination: {local: {path: %s}}
    encryption: {recipients: [%s]}
    retention: {keepLast: 2}
`, src, dst, id.Recipient())
	if err := c.Configure(decoder(spec)); err != nil {
		t.Fatal(err)
	}
	res, err := c.Reconcile(context.Background(), runtime.Request{Key: runtime.DefaultKey, Reason: "start"})
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter < 23*time.Hour {
		t.Fatalf("next run in %s", res.RequeueAfter)
	}
	ents, _ := os.ReadDir(old)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if len(names) != 3 || names[0] != "etc-20200102T000000Z.tar.gz.age" || names[2] != "notes.txt" {
		t.Fatalf("after retention: %v", names)
	}
	data, err := os.ReadFile(filepath.Join(old, names[1]))
	if err != nil {
		t.Fatal(err)
	}
	if got := open(t, id, data); got[strings.TrimPrefix(src, "/")+"/a.txt"] != "alpha" {
		t.Fatalf("restored %v", got)
	}
	var d Details
	_ = json.Unmarshal(ms.Snapshot().Details, &d)
	if len(d.Backups) != 1 || d.Backups[0].Phase != "Succeeded" || d.Backups[0].Snapshots != 2 || d.Backups[0].LastRun.Files != 3 {
		t.Fatalf("details %+v", d)
	}
	// Not due again: nothing runs.
	if _, err := c.Reconcile(context.Background(), runtime.Request{Key: runtime.DefaultKey, Reason: "resync"}); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(old); len(ents) != 3 {
		t.Fatalf("ran again when not due: %d files", len(ents))
	}
}

func TestBackupValidation(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	r := id.Recipient().String()
	bad := []string{
		`backups: [{name: a, paths: [/etc], destination: {local: {path: /b}}, encryption: {recipients: []}}]`,
		`backups: [{name: a, paths: [/etc], destination: {local: {path: /b}}, encryption: {recipients: [nope]}}]`,
		`backups: [{name: a, paths: [etc], destination: {local: {path: /b}}, encryption: {recipients: [` + r + `]}}]`,
		`backups: [{name: a, paths: [/etc], destination: {}, encryption: {recipients: [` + r + `]}}]`,
		`backups: [{name: a, paths: [/etc], destination: {local: {path: /etc/b}}, encryption: {recipients: [` + r + `]}}]`,
		`backups: [{name: a, paths: [/etc], destination: {s3: {bucket: B, accessKeyID: k, secretAccessKeySecretRef: s}}, encryption: {recipients: [` + r + `]}}]`,
		`backups: [{name: a, paths: [/etc], destination: {s3: {endpoint: "http://x", bucket: bb, accessKeyID: k, secretAccessKeySecretRef: s}}, encryption: {recipients: [` + r + `]}}]`,
		`backups: [{name: a, paths: [/etc], schedule: {at: "25:00"}, destination: {local: {path: /b}}, encryption: {recipients: [` + r + `]}}]`,
		`backups: [{name: a, paths: [/etc], schedule: {interval: 1m}, destination: {local: {path: /b}}, encryption: {recipients: [` + r + `]}}]`,
	}
	for _, s := range bad {
		if err := New(runtime.Deps{}).Configure(decoder(s)); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
	s := DefaultSpec()
	_ = decoder(`backups: [{name: a, paths: [/etc], destination: {gdrive: {}}, encryption: {recipients: [` + r + `]}},
  {name: b, paths: [/etc], destination: {s3: {bucket: bb, accessKeyID: k, secretAccessKeySecretRef: r2}}, encryption: {recipients: [` + r + `]}}]`)(&s)
	if got := strings.Join(s.secretRefs(), ","); got != "gdrive,r2" {
		t.Fatalf("refs %s", got)
	}
}

// AWS's documented SigV4 example (GET Bucket, list objects).
func TestSigV4KnownVector(t *testing.T) {
	s := &s3Driver{region: "us-east-1", keyID: "AKIAIOSFODNN7EXAMPLE", secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		now: func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) }}
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", nil)
	s.sign(req, nil)
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// fakeS3 is a path-style S3 with multipart uploads.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	uploads map[string]map[int][]byte
	parts   int
	aborted int
	failPut int // fail this part number
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=KEY/") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/bucket/")
	q := r.URL.Query()
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("X-Amz-Content-Sha256") != sha256hex(body) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	switch {
	case r.Method == http.MethodGet && q.Get("list-type") == "2":
		type c struct {
			Key  string
			Size int
		}
		var res struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []c
		}
		keys := make([]string, 0, len(f.objects))
		for k := range f.objects {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.HasPrefix(k, q.Get("prefix")) {
				res.Contents = append(res.Contents, c{k, len(f.objects[k])})
			}
		}
		_ = xml.NewEncoder(w).Encode(res)
	case r.Method == http.MethodPost && q.Has("uploads"):
		id := strconv.Itoa(len(f.uploads) + 1)
		f.uploads[id] = map[int][]byte{}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>", id)
	case r.Method == http.MethodPut && q.Has("partNumber"):
		n, _ := strconv.Atoi(q.Get("partNumber"))
		if n == f.failPut {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("<Error><Code>InternalError</Code><Message>boom</Message></Error>"))
			return
		}
		f.uploads[q.Get("uploadId")][n] = body
		f.parts++
		w.Header().Set("ETag", `"p`+strconv.Itoa(n)+`"`)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		up := f.uploads[q.Get("uploadId")]
		var all []byte
		for i := 1; i <= len(up); i++ {
			all = append(all, up[i]...)
		}
		f.objects[key] = all
		delete(f.uploads, q.Get("uploadId"))
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		delete(f.uploads, q.Get("uploadId"))
		f.aborted++
	case r.Method == http.MethodPut:
		f.objects[key] = body
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func TestS3Driver(t *testing.T) {
	f := &fakeS3{objects: map[string][]byte{}, uploads: map[string]map[int][]byte{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	d := newS3Driver(S3Dest{Endpoint: srv.URL, Region: "auto", Bucket: "bucket", Prefix: "pi", AccessKeyID: "KEY"}, "etc", "SECRET", srv.Client())
	d.partSize = 1024
	ctx := context.Background()

	big := make([]byte, 2500)
	_, _ = rand.Read(big)
	if n, err := d.Put(ctx, "etc-1.tar.gz.age", bytes.NewReader(big)); err != nil || n != 2500 {
		t.Fatalf("multipart put: %d %v", n, err)
	}
	if !bytes.Equal(f.objects["pi/etc/etc-1.tar.gz.age"], big) || f.parts != 3 {
		t.Fatalf("multipart object wrong (%d parts)", f.parts)
	}
	if _, err := d.Put(ctx, "etc-2.tar.gz.age", strings.NewReader("small")); err != nil {
		t.Fatal(err)
	}
	f.failPut = 2
	if _, err := d.Put(ctx, "etc-3.tar.gz.age", bytes.NewReader(big)); err == nil || !strings.Contains(err.Error(), "InternalError") {
		t.Fatalf("failed part: %v", err)
	}
	if f.aborted != 1 || len(f.uploads) != 0 {
		t.Fatal("failed upload not aborted")
	}
	objs, err := d.List(ctx, "etc-")
	if err != nil || len(objs) != 2 || objs[0].Name != "etc-1.tar.gz.age" || objs[0].Size != 2500 {
		t.Fatalf("list %v %v", objs, err)
	}
	if err := d.Delete(ctx, "etc-2.tar.gz.age"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.objects["pi/etc/etc-2.tar.gz.age"]; ok {
		t.Fatal("not deleted")
	}
	if d.Describe() != "s3://bucket/pi/etc/" {
		t.Fatal(d.Describe())
	}
}

// fakeDrive implements the bits of OAuth and Drive v3 the driver uses.
type fakeDrive struct {
	mu      sync.Mutex
	files   map[string]map[string]string // id -> fields
	content map[string][]byte
	session []byte
	chunks  int
	trashed []string
}

func (f *fakeDrive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/token" {
		_ = r.ParseForm()
		if r.Form.Get("refresh_token") != "RT" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Token has been revoked"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"AT","expires_in":3600}`))
		return
	}
	if r.Header.Get("Authorization") != "Bearer AT" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	newID := func(fields map[string]string) string {
		id := "id" + strconv.Itoa(len(f.files)+1)
		f.files[id] = fields
		return id
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
		q := r.URL.Query().Get("q")
		var out []map[string]string
		for id, fl := range f.files {
			ok := false
			switch {
			case strings.Contains(q, "mimeType = 'application/vnd.google-apps.folder'"):
				ok = fl["mimeType"] == "application/vnd.google-apps.folder" && strings.Contains(q, "'"+fl["name"]+"'")
			case strings.Contains(q, "in parents"):
				ok = strings.Contains(q, "'"+fl["parent"]+"'") && fl["trashed"] != "true"
			}
			if ok {
				out = append(out, map[string]string{"id": id, "name": fl["name"], "size": strconv.Itoa(len(f.content[id]))})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": out})
	case r.Method == http.MethodPost && r.URL.Path == "/drive/v3/files":
		var m map[string]string
		_ = json.NewDecoder(r.Body).Decode(&m)
		fmt.Fprintf(w, `{"id":%q}`, newID(m))
	case r.Method == http.MethodPost && r.URL.Path == "/upload/drive/v3/files":
		var m struct {
			Name    string   `json:"name"`
			Parents []string `json:"parents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		f.session = nil
		w.Header().Set("Location", "http://"+r.Host+"/session/"+url.PathEscape(m.Name)+"/"+m.Parents[0])
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/session/"):
		b, _ := io.ReadAll(r.Body)
		f.session = append(f.session, b...)
		f.chunks++
		if strings.HasSuffix(r.Header.Get("Content-Range"), "/*") {
			w.WriteHeader(http.StatusPermanentRedirect)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/session/"), "/")
		id := newID(map[string]string{"name": parts[0], "parent": parts[1]})
		f.content[id] = f.session
		fmt.Fprintf(w, `{"id":%q}`, id)
	case r.Method == http.MethodPatch:
		id := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
		f.files[id]["trashed"] = "true"
		f.trashed = append(f.trashed, f.files[id]["name"])
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func TestGDriveDriver(t *testing.T) {
	f := &fakeDrive{files: map[string]map[string]string{}, content: map[string][]byte{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	t.Setenv("HEARTHCTL_GOOGLE_OAUTH_BASE", srv.URL)
	t.Setenv("HEARTHCTL_GDRIVE_API_BASE", srv.URL)
	secret, _ := json.Marshal(GDriveCredentials{ClientID: "C", ClientSecret: "S", RefreshToken: "RT"})
	d, err := newGDriveDriver(GDriveDest{Folder: "hb"}, secret, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	big := make([]byte, gdriveChunk*2+100)
	_, _ = rand.Read(big)
	if n, err := d.Put(ctx, "etc-1.tar.gz.age", bytes.NewReader(big)); err != nil || n != int64(len(big)) {
		t.Fatalf("put %d %v", n, err)
	}
	if f.chunks != 3 {
		t.Fatalf("%d chunks", f.chunks)
	}
	if _, err := d.Put(ctx, "etc-2.tar.gz.age", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	objs, err := d.List(ctx, "etc-")
	if err != nil || len(objs) != 2 {
		t.Fatalf("list %v %v", objs, err)
	}
	for _, o := range objs {
		if o.Name == "etc-1.tar.gz.age" && o.Size != int64(len(big)) {
			t.Fatalf("size %d", o.Size)
		}
	}
	if err := d.Delete(ctx, "etc-1.tar.gz.age"); err != nil {
		t.Fatal(err)
	}
	if len(f.trashed) != 1 || f.trashed[0] != "etc-1.tar.gz.age" {
		t.Fatalf("trashed %v", f.trashed)
	}
	folders := 0
	for _, fl := range f.files {
		if fl["mimeType"] == "application/vnd.google-apps.folder" {
			folders++
		}
	}
	if folders != 1 {
		t.Fatalf("%d folders created", folders)
	}

	bad, _ := json.Marshal(GDriveCredentials{ClientID: "C", ClientSecret: "S", RefreshToken: "revoked"})
	d2, _ := newGDriveDriver(GDriveDest{Folder: "hb"}, bad, srv.Client())
	if _, err := d2.List(ctx, ""); err == nil || !strings.Contains(err.Error(), "auth gdrive") {
		t.Fatalf("revoked token: %v", err)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	src, dst := tree(t), t.TempDir()
	c := New(runtime.Deps{StateDir: t.TempDir(), DryRun: true, Secrets: memSecrets{}}).(*controller)
	spec := fmt.Sprintf("backups: [{name: etc, paths: [%s], destination: {local: {path: %s}}, encryption: {recipients: [%s]}}]", src, dst, id.Recipient())
	if err := c.Configure(decoder(spec)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reconcile(context.Background(), runtime.Request{Key: runtime.DefaultKey, Reason: "check"}); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(dst); len(ents) != 0 {
		t.Fatal("dry run wrote a snapshot")
	}
}

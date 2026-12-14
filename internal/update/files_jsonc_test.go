package update

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/jsonc"
)

func TestStateFilesAreJSONC(t *testing.T) {
	d := Dir(t.TempDir())
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := d.WriteRequest(Request{Version: "v1.0.1", RequestedAt: at}); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteResult(Result{Version: "v1.0.1", Success: true}); err != nil {
		t.Fatal(err)
	}
	if err := d.AddBadVersion("v1.0.2", "sanity check failed", at); err != nil {
		t.Fatal(err)
	}
	if err := d.AddBadVersion("v1.0.2", "again", at); err != nil { // kept once
		t.Fatal(err)
	}
	if err := d.AddBadVersion("v1.0.3", "", at); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{RequestFile, ResultFile, BadVersionFile} {
		b, err := os.ReadFile(filepath.Join(string(d), n))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(n, ".jsonc") || !strings.HasPrefix(string(b), "// hearthctl") || !strings.Contains(string(b), "hearthctl") {
			t.Fatalf("%s lacks the JSONC header:\n%s", n, b)
		}
		var v any
		if err := jsonc.Unmarshal(b, &v); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
	}
	var bad []map[string]any
	b, _ := os.ReadFile(filepath.Join(string(d), BadVersionFile))
	if err := jsonc.Unmarshal(b, &bad); err != nil || len(bad) != 2 || bad[0]["version"] != "v1.0.2" || bad[0]["reason"] != "sanity check failed" || bad[0]["at"] != "2026-01-02T03:04:05Z" {
		t.Fatalf("bad-versions: %v %v", bad, err)
	}
	// An admin may annotate the file; it still parses.
	os.WriteFile(filepath.Join(string(d), BadVersionFile), []byte("// mine\n[{\"version\":\"v9\", /* why */ \"at\":\"2026-01-02T03:04:05Z\"},]\n"), 0o644)
	if v, err := d.BadVersions(); err != nil || len(v) != 1 || v[0] != "v9" {
		t.Fatalf("annotated: %v %v", v, err)
	}
	os.WriteFile(filepath.Join(string(d), BadVersionFile), []byte("// cleared\n"), 0o644)
	if v, err := d.BadVersions(); err != nil || len(v) != 0 {
		t.Fatalf("cleared: %v %v", v, err)
	}
	r, err := d.ReadRequest()
	if err != nil || r.Version != "v1.0.1" || !r.RequestedAt.Equal(at) {
		t.Fatalf("request: %+v %v", r, err)
	}
}

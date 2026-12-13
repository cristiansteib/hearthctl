package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestTokenTemplateURL(t *testing.T) {
	got := TokenTemplateURL("hearthctl-my pi")
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme+"://"+u.Host+u.Path != TokenDashboardURL {
		t.Fatalf("base: %s", got)
	}
	if strings.ContainsAny(u.RawQuery, `[]{}" +`) {
		t.Fatalf("query not encoded: %s", u.RawQuery)
	}
	if !strings.HasPrefix(u.RawQuery, "permissionGroupKeys=") {
		t.Fatalf("order: %s", u.RawQuery)
	}
	q := u.Query()
	if q.Get("permissionGroupKeys") != `[{"key":"zone","type":"read"},{"key":"dns","type":"edit"}]` || q.Get("name") != "hearthctl-my pi" {
		t.Fatalf("query: %v", q)
	}
}

type fakeCF struct {
	calls     [][]string
	loggedIn  bool
	createOut string
}

func (f *fakeCF) run(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
	f.calls = append(f.calls, args)
	switch strings.Join(args[:min(len(args), 3)], " ") {
	case "auth whoami":
		b, _ := json.Marshal(map[string]any{"authenticated": f.loggedIn})
		return b, nil, nil
	case "user tokens permission-groups":
		return []byte(`[{"id":"pg-dns-acct","name":"DNS Write","scopes":["com.cloudflare.api.account"]},
			{"id":"pg-dns","name":"DNS Write","scopes":["com.cloudflare.api.account.zone"]},
			{"id":"pg-zone","name":"Zone Read","scopes":["com.cloudflare.api.account.zone"]}]`), nil, nil
	case "zones list --name":
		switch args[3] {
		case "example.com":
			return []byte(`[{"id":"zid1","name":"example.com"}]`), nil, nil
		case "example.org":
			return []byte(`{"result":[{"id":"zid2","name":"example.org"}]}`), nil, nil
		}
		return []byte(`[]`), nil, nil
	case "user tokens create":
		return []byte(f.createOut), nil, nil
	}
	return nil, []byte("unknown command"), errors.New("exit status 1")
}

func withFakeCF(t *testing.T, f *fakeCF, onPath bool) {
	t.Helper()
	oldLook, oldRun := lookPath, runCmd
	t.Cleanup(func() { lookPath, runCmd = oldLook, oldRun })
	lookPath = func(string) (string, error) {
		if !onPath {
			return "", exec.ErrNotFound
		}
		return "/usr/bin/cf", nil
	}
	runCmd = f.run
}

func TestCFCLIAvailable(t *testing.T) {
	withFakeCF(t, &fakeCF{}, false)
	if _, err := CFCLIAvailable(context.Background()); !errors.Is(err, ErrCFCLINotFound) {
		t.Fatalf("got %v", err)
	}
	withFakeCF(t, &fakeCF{loggedIn: false}, true)
	if ok, err := CFCLIAvailable(context.Background()); ok || err != nil {
		t.Fatalf("got %v %v", ok, err)
	}
	withFakeCF(t, &fakeCF{loggedIn: true}, true)
	if ok, err := CFCLIAvailable(context.Background()); !ok || err != nil {
		t.Fatalf("got %v %v", ok, err)
	}
}

func TestCreateTokenViaCFCLI(t *testing.T) {
	f := &fakeCF{loggedIn: true, createOut: `{"id":"t1","name":"hearthctl-pi","value":"NEWTOKEN"}`}
	withFakeCF(t, f, true)
	tok, err := CreateTokenViaCFCLI(context.Background(), "hearthctl-pi", []string{"Example.com", "example.org"})
	if err != nil || tok != "NEWTOKEN" {
		t.Fatalf("got %q %v", tok, err)
	}
	last := f.calls[len(f.calls)-1]
	if !slices.Equal(last[:5], []string{"user", "tokens", "create", "--name", "hearthctl-pi"}) || last[5] != "--policies" {
		t.Fatalf("create args: %v", last)
	}
	var pol []struct {
		Effect          string                `json:"effect"`
		Resources       map[string]string     `json:"resources"`
		PermissionGroup []struct{ ID string } `json:"permission_groups"`
	}
	if err := json.Unmarshal([]byte(last[6]), &pol); err != nil {
		t.Fatal(err)
	}
	if len(pol) != 1 || pol[0].Effect != "allow" || len(pol[0].Resources) != 2 ||
		pol[0].Resources["com.cloudflare.api.account.zone.zid1"] != "*" ||
		pol[0].Resources["com.cloudflare.api.account.zone.zid2"] != "*" {
		t.Fatalf("policy: %+v", pol)
	}
	ids := []string{pol[0].PermissionGroup[0].ID, pol[0].PermissionGroup[1].ID}
	if !slices.Equal(ids, []string{"pg-zone", "pg-dns"}) {
		t.Fatalf("permission groups: %v", ids)
	}
}

func TestCreateTokenViaCFCLIErrors(t *testing.T) {
	ctx := context.Background()
	withFakeCF(t, &fakeCF{loggedIn: true}, true)
	if _, err := CreateTokenViaCFCLI(ctx, "n", nil); err == nil {
		t.Fatal("empty zones must fail")
	}
	if _, err := CreateTokenViaCFCLI(ctx, "n", []string{"unknown.net"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	withFakeCF(t, &fakeCF{loggedIn: false}, true)
	if _, err := CreateTokenViaCFCLI(ctx, "n", []string{"example.com"}); !errors.Is(err, ErrCFCLINotLoggedIn) {
		t.Fatalf("got %v", err)
	}
	f := &fakeCF{loggedIn: true, createOut: `{"id":"t1"}`}
	withFakeCF(t, f, true)
	if _, err := CreateTokenViaCFCLI(ctx, "n", []string{"example.com"}); err == nil {
		t.Fatal("missing value must fail")
	}
	f.createOut = `{"result":{"value":"ENV"}}`
	if tok, err := CreateTokenViaCFCLI(ctx, "n", []string{"example.com"}); err != nil || tok != "ENV" {
		t.Fatalf("envelope: %q %v", tok, err)
	}
}

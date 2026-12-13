package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const commented = `# top comment
apiVersion: hearthctl/v1

daemon:
  # log level comment
  logLevel: info # inline

controllers:
  # ddns comment
  ddns:
    enabled: false # off for now
    spec:
      interval: 5m
      # records comment
      records: []

  # other comment
  other:
    enabled: true
`

func TestUpdateKeepsCommentsAndOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte(commented), 0o640); err != nil {
		t.Fatal(err)
	}
	err := Update(path, func(d *Doc) error {
		if err := d.SetControllerEnabled("ddns", true); err != nil {
			return err
		}
		if err := d.SetControllerDryRun("ddns", true); err != nil {
			return err
		}
		spec, err := d.ControllerSpec("ddns")
		if err != nil {
			return err
		}
		MapSet(spec, "interval", strNode("10m"))
		return d.SetPath(true, "controllers", "ddns", "spec", "ipv6")
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	out := string(b)
	for _, want := range []string{"# top comment", "# log level comment", "# inline", "# ddns comment", "# off for now", "# records comment", "# other comment"} {
		if !strings.Contains(out, want) {
			t.Errorf("lost %q in:\n%s", want, out)
		}
	}
	order := []string{"apiVersion", "daemon", "logLevel", "controllers", "ddns:", "enabled: true", "dryRun: true", "spec:", "interval: 10m", "records:", "ipv6: true", "other:"}
	pos := 0
	for _, w := range order {
		i := strings.Index(out[pos:], w)
		if i < 0 {
			t.Fatalf("%q missing or out of order in:\n%s", w, out)
		}
		pos += i + len(w)
	}
	c, err := Load(path)
	if err != nil || !c.Controller("ddns").Enabled || !c.Controller("ddns").DryRun || !c.Controller("other").Enabled {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestUpdateMissingFileAndCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "etc", "c.yaml")
	if err := Update(path, func(d *Doc) error {
		if err := d.SetControllerEnabled("ddns", true); err != nil {
			return err
		}
		_, err := d.ControllerSpec("ddns")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil || !c.Controller("ddns").Enabled {
		t.Fatalf("%+v %v", c, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o660 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestUpdateInvalidWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(path, []byte(commented), 0o640)
	if err := Update(path, func(d *Doc) error { return d.SetPath("bogus", "apiVersion") }); err == nil {
		t.Fatal("want validation error")
	}
	if err := Update(path, func(d *Doc) error { return d.SetControllerEnabled("Bad Name", true) }); err == nil {
		t.Fatal("want name error")
	}
	if b, _ := os.ReadFile(path); string(b) != commented {
		t.Fatalf("file modified:\n%s", b)
	}
}

func TestUpdateNoChangeDoesNotRewriteAndKeepsMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(path, []byte(commented), 0o640)
	changed, err := UpdateChanged(path, func(d *Doc) error { return d.SetControllerEnabled("other", true) })
	if err != nil || changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if b, _ := os.ReadFile(path); string(b) != commented {
		t.Fatal("rewritten")
	}
	if changed, err := UpdateChanged(path, func(d *Doc) error { return d.SetControllerEnabled("other", false) }); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestUpdateConcurrentAllSurvive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- Update(path, func(d *Doc) error {
				return d.SetPath(true, "controllers", fmt.Sprintf("c%d", i), "enabled")
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, ok := cfg.Controllers[fmt.Sprintf("c%d", i)]; !ok {
			t.Fatalf("c%d lost", i)
		}
	}
	if fi, err := os.Stat(path + ".lock"); err != nil || fi.Mode().Perm()&0o600 != 0o600 {
		t.Fatalf("lock file: %v %v", fi, err)
	}
}

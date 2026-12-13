package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/safefs"
)

// setController is a test helper: c.Controllers[name] = cc.
func (c *Config) setController(name string, cc ControllerConfig) {
	if c.Controllers == nil {
		c.Controllers = map[string]ControllerConfig{}
	}
	c.Controllers[name] = cc
}

type spec struct {
	Interval time.Duration `yaml:"interval"`
	Names    []string      `yaml:"names"`
}

func TestLoadMissingIsDefault(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "nope.yaml"))
	if err != nil || c.APIVersion != APIVersion || c.Controllers == nil {
		t.Fatalf("%+v %v", c, err)
	}
	empty := filepath.Join(t.TempDir(), "empty.yaml")
	os.WriteFile(empty, nil, 0o640)
	if c, err := Load(empty); err != nil || c.APIVersion != APIVersion {
		t.Fatalf("empty file: %+v %v", c, err)
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "etc", "hearthctl", "config.yaml")
	c := Default()
	c.Daemon.LogLevel = "debug"
	c.Daemon.WatchdogInterval = 20 * time.Second
	cc := ControllerConfig{Enabled: true, DryRun: true}
	if err := EncodeSpec(&cc, spec{Interval: 5 * time.Minute, Names: []string{"a", "b"}}); err != nil {
		t.Fatal(err)
	}
	c.setController("ddns", cc)
	c.setController("off", ControllerConfig{})
	if err := Save(path, c); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o660 {
		t.Fatalf("mode %v", fi.Mode())
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "watchdogInterval: 20s") {
		t.Fatalf("duration not rendered as string:\n%s", raw)
	}

	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Daemon.WatchdogInterval != 20*time.Second || got.Daemon.LogLevel != "debug" {
		t.Fatalf("daemon %+v", got.Daemon)
	}
	d := got.Controller("ddns")
	var s spec
	if err := DecodeSpec(d, &s); err != nil {
		t.Fatal(err)
	}
	if !d.Enabled || !d.DryRun || s.Interval != 5*time.Minute || len(s.Names) != 2 {
		t.Fatalf("%+v %+v", d, s)
	}
	// Empty spec leaves v unchanged.
	s2 := spec{Names: []string{"keep"}}
	if err := DecodeSpec(got.Controller("off"), &s2); err != nil || s2.Names[0] != "keep" {
		t.Fatalf("%v %+v", err, s2)
	}
	if got.Controller("absent").Enabled {
		t.Fatal("absent controller enabled")
	}

	// Mode is preserved on rewrite.
	os.Chmod(path, 0o600)
	if err := Save(path, got); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode not preserved: %v", fi.Mode())
	}
}

func TestValidateAndStrictness(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"apiVersion": "apiVersion: v0\n",
		"name":       "apiVersion: hearthctl/v1\ncontrollers:\n  ../x: {enabled: true}\n",
		"logLevel":   "apiVersion: hearthctl/v1\ndaemon: {logLevel: loud}\n",
		"unknown":    "apiVersion: hearthctl/v1\ncontrolers: {}\n",
		"syntax":     "apiVersion: [\n",
	}
	for name, body := range cases {
		p := filepath.Join(dir, name+".yaml")
		os.WriteFile(p, []byte(body), 0o640)
		if _, err := Load(p); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	cc := ControllerConfig{}
	EncodeSpec(&cc, map[string]any{"interval": "1m", "typo": 1})
	var s spec
	if err := DecodeSpec(cc, &s); err == nil {
		t.Error("unknown spec field accepted")
	}
}

func TestWatchRenameReplace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	var n atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- watch(ctx, path, 30*time.Millisecond, func() { n.Add(1) }) }()
	time.Sleep(50 * time.Millisecond) // let the watcher register

	waitFor := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for n.Load() < want {
			if time.Now().After(deadline) {
				t.Fatalf("got %d notifications, want %d", n.Load(), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// Creation of a previously missing file.
	os.WriteFile(path, []byte("a: 1\n"), 0o640)
	waitFor(1)
	// Editor-style rename-replace, as a burst: debounced into one call.
	tmp := filepath.Join(dir, ".config.yaml.swp")
	os.WriteFile(tmp, []byte("a: 2\n"), 0o640)
	os.Rename(tmp, path)
	waitFor(2)
	time.Sleep(100 * time.Millisecond)
	if n.Load() != 2 {
		t.Fatalf("burst not debounced: %d", n.Load())
	}
	// Unrelated files are ignored; the watch survived the replace.
	os.WriteFile(filepath.Join(dir, "other"), nil, 0o640)
	os.WriteFile(path, []byte("a: 3\n"), 0o640)
	waitFor(3)

	cancel()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
}

func TestSavePreservesGroup(t *testing.T) {
	groups, _ := os.Getgroups()
	other := -1
	for _, g := range groups {
		if g != os.Getegid() {
			other = g
			break
		}
	}
	if other < 0 {
		t.Skip("caller has no supplementary group to chown to")
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := Save(path, Default()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, -1, other); err != nil {
		t.Skipf("cannot chgrp: %v", err)
	}
	if err := Save(path, Default()); err != nil {
		t.Fatal(err)
	}
	d, err := safefs.OpenDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	info, err := d.Lstat(filepath.Base(path))
	if err != nil {
		t.Fatal(err)
	}
	if info.GID != other {
		t.Fatalf("group not preserved: got %d want %d", info.GID, other)
	}
	if info.Mode.Perm() != 0o660 {
		t.Fatalf("mode %v", info.Mode)
	}
}

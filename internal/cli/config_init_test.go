package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteDefaultConfigForceKeepsModeAndHonorsExisting(t *testing.T) {
	p := filepath.Join(t.TempDir(), "etc", "config.yaml")
	if err := writeDefaultConfig(p, false); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o660 {
		t.Fatalf("new file mode %v", fi.Mode().Perm())
	}
	if err := writeDefaultConfig(p, false); err == nil {
		t.Fatal("overwrote without --force")
	}
	// An existing file's mode (and group) is kept by --force.
	if err := os.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(p, []byte("junk: ["), 0o640)
	if err := writeDefaultConfig(p, true); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("--force changed mode to %v", fi.Mode().Perm())
	}
	if b, _ := os.ReadFile(p); string(b) != defaultConfigTemplate {
		t.Fatal("content not replaced")
	}
	ents, _ := os.ReadDir(filepath.Dir(p))
	for _, e := range ents {
		if e.Name() != "config.yaml" && e.Name() != "config.yaml.lock" {
			t.Fatalf("stray file %s", e.Name())
		}
	}
}

// Package deploy embeds the systemd units installed by `hearthctl install`.
package deploy

import (
	"bytes"
	"embed"
	"io/fs"
	"os"
	"path/filepath"
)

// Systemd holds deploy/systemd/*.service and *.path (flat, no subdirectories).
//
//go:embed systemd/*.service systemd/*.path
var Systemd embed.FS

// StaleUnits lists the units installed in dir that differ from the ones this
// binary carries, or that it carries and are missing: after a self-update
// replaced the binary, its units are refreshed (see `hearthctl install
// --refresh-units`). Nothing is reported when hearthctl does not run as a
// service (no hearthctl.service in dir).
func StaleUnits(dir string) []string {
	if _, err := os.Stat(filepath.Join(dir, "hearthctl.service")); err != nil {
		return nil
	}
	ents, err := fs.ReadDir(Systemd, "systemd")
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		want, err := Systemd.ReadFile("systemd/" + e.Name())
		if err != nil {
			continue
		}
		have, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil || !bytes.Equal(have, want) {
			out = append(out, e.Name())
		}
	}
	return out
}

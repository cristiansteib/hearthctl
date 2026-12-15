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
// binary carries: after a self-update replaced the binary, its units are
// refreshed (see `hearthctl install --refresh-units`). Units not installed
// at all (hearthctl not run as a service) are not reported.
func StaleUnits(dir string) []string {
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
		if err == nil && !bytes.Equal(have, want) {
			out = append(out, e.Name())
		}
	}
	return out
}

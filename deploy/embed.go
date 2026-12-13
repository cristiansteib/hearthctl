// Package deploy embeds the systemd units installed by `hearthctl install`.
package deploy

import "embed"

// Systemd holds deploy/systemd/*.service and *.path (flat, no subdirectories).
//
//go:embed systemd/*.service systemd/*.path
var Systemd embed.FS

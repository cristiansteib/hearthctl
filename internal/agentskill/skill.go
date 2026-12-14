// Package agentskill ships the hearthctl agent skill (SKILL.md for Claude
// Code and compatible agents) inside the binary.
package agentskill

import (
	_ "embed"
	"strings"
)

//go:embed SKILL.md
var raw string

// VersionPlaceholder is replaced with the hearthctl version at install time.
const VersionPlaceholder = "{{HEARTHCTL_VERSION}}"

// Render returns SKILL.md for version.
func Render(version string) []byte {
	if version == "" {
		version = "dev"
	}
	return []byte(strings.ReplaceAll(raw, VersionPlaceholder, version))
}

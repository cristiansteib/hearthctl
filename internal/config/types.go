// Package config holds the desired state: one YAML file listing which
// controllers are enabled and their specs. Both the daemon (read + watch) and
// the CLI/TUI (read + atomic write) use it, so enabling a feature works even
// when the daemon is down; the daemon picks changes up via fsnotify.
package config

import (
	"github.com/cristiansteib/hearthctl/internal/columns"

	"os"
	"time"

	"gopkg.in/yaml.v3"
)

const APIVersion = "hearthctl/v1"

// Default paths (root install). Each can be overridden by env var so the tool
// also runs unprivileged for development: HEARTHCTL_CONFIG, HEARTHCTL_STATE_DIR,
// HEARTHCTL_SECRETS_DIR, HEARTHCTL_SOCKET.
const (
	DefaultConfigPath = "/etc/hearthctl/config.yaml"
	DefaultSecretsDir = "/var/lib/hearthctl/credentials"
	DefaultStateDir   = "/var/lib/hearthctl"
	DefaultSocketPath = "/run/hearthctl/hearthctl.sock"
)

type Paths struct {
	Config  string
	Secrets string
	State   string
	Socket  string
}

// ResolvePaths applies env overrides on top of defaults. A non-empty
// configFlag (from --config) wins over HEARTHCTL_CONFIG.
func ResolvePaths(configFlag string) Paths {
	p := Paths{
		Config:  env("HEARTHCTL_CONFIG", DefaultConfigPath),
		Secrets: env("HEARTHCTL_SECRETS_DIR", DefaultSecretsDir),
		State:   env("HEARTHCTL_STATE_DIR", DefaultStateDir),
		Socket:  env("HEARTHCTL_SOCKET", DefaultSocketPath),
	}
	if configFlag != "" {
		p.Config = configFlag
	}
	return p
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// Config is the whole file.
//
//	apiVersion: hearthctl/v1
//	daemon:
//	  logLevel: info
//	  dryRun: false
//	controllers:
//	  ddns:
//	    enabled: true
//	    spec: { ... controller-specific ... }
type Config struct {
	APIVersion  string                      `yaml:"apiVersion"`
	Daemon      DaemonConfig                `yaml:"daemon"`
	Controllers map[string]ControllerConfig `yaml:"controllers"`
	// AdditionalPrinterColumns adds columns to `get` and the TUI, per kind
	// (its name, plural or short name), like a CRD's
	// additionalPrinterColumns. A column named like a built-in one
	// replaces it.
	AdditionalPrinterColumns map[string][]columns.Column `yaml:"additionalPrinterColumns,omitempty"`
}

// KnownKind reports whether a resource kind exists, for validating
// additionalPrinterColumns (set by package resources; nil skips the check).
var KnownKind func(name string) bool

type DaemonConfig struct {
	LogLevel string `yaml:"logLevel,omitempty"` // debug|info|warn|error
	// DryRun forces every controller into dry-run (observe + report only).
	DryRun bool `yaml:"dryRun,omitempty"`
	// WatchdogInterval overrides the systemd watchdog ping cadence (default: WATCHDOG_USEC/2).
	WatchdogInterval time.Duration `yaml:"watchdogInterval,omitempty"`
}

type ControllerConfig struct {
	Enabled bool `yaml:"enabled"`
	// DryRun for this controller only.
	DryRun bool `yaml:"dryRun,omitempty"`
	// Spec is decoded by the controller itself (Controller.Configure).
	Spec yaml.Node `yaml:"spec,omitempty"`
}

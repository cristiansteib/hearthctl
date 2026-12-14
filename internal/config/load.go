package config

import (
	"github.com/cristiansteib/hearthctl/internal/columns"

	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/safefs"
)

// controllerName matches valid controller names (also used as directory names).
var controllerName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// Default returns an empty config: apiVersion set, no controllers.
func Default() *Config {
	return &Config{APIVersion: APIVersion, Controllers: map[string]ControllerConfig{}}
}

// Load reads and validates the config at path. A missing file yields
// Default() and a nil error.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return parse(path, data)
}

// parse decodes and validates config bytes (empty input yields Default()).
func parse(path string, data []byte) (*Config, error) {
	c := &Config{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(c); errors.Is(err, io.EOF) {
		return Default(), nil // empty file
	} else if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if c.Controllers == nil {
		c.Controllers = map[string]ControllerConfig{}
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Save validates c and writes it atomically (temp + fsync + rename), creating
// the parent directory (0755). An existing file's mode and group are
// preserved; a new file is 0660 and inherits the directory's group (the
// install layout makes /etc/hearthctl setgid hearthctl, so any member of that
// group can save the config without being its owner).
func Save(path string, c *Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	return saveBytes(path, data)
}

// saveBytes writes data to path with Save's directory, mode and group rules.
func saveBytes(path string, data []byte) error {
	dir, name := filepath.Split(filepath.Clean(path))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	d, err := safefs.OpenDir(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	perm, gid := os.FileMode(0o660), -1
	if info, err := d.Lstat(name); err == nil && info.IsRegular() {
		perm, gid = info.Mode.Perm(), info.GID
	}
	return d.WriteFile(name, data, perm, func(f *os.File) error {
		if gid >= 0 {
			_ = f.Chown(-1, gid) // best effort: a non-member keeps the directory's group
		}
		return nil
	})
}

// Validate checks structure only (apiVersion, names, daemon fields). Specs
// are validated by each controller's Configure.
func (c *Config) Validate() error {
	if c.APIVersion != APIVersion {
		return fmt.Errorf("apiVersion must be %q, got %q", APIVersion, c.APIVersion)
	}
	switch c.Daemon.LogLevel {
	case "", "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("daemon.logLevel must be one of debug|info|warn|error, got %q", c.Daemon.LogLevel)
	}
	if c.Daemon.WatchdogInterval < 0 {
		return errors.New("daemon.watchdogInterval must not be negative")
	}
	for name := range c.Controllers {
		if !controllerName.MatchString(name) {
			return fmt.Errorf("invalid controller name %q (want lowercase letters, digits, '-')", name)
		}
	}
	for kind, cols := range c.AdditionalPrinterColumns {
		if KnownKind != nil && !KnownKind(kind) {
			return fmt.Errorf("additionalPrinterColumns.%s: unknown kind (see `hearthctl api-resources`)", kind)
		}
		if err := columns.ValidateAll(cols); err != nil {
			return fmt.Errorf("additionalPrinterColumns.%s: %w", kind, err)
		}
	}
	return nil
}

// Controller returns the named controller's config (zero value if absent).
func (c *Config) Controller(name string) ControllerConfig {
	if c == nil || c.Controllers == nil {
		return ControllerConfig{}
	}
	return c.Controllers[name]
}

// DecodeSpec decodes cc.Spec into v, rejecting unknown fields so typos in a
// spec are reported instead of silently ignored. An empty spec leaves v as is.
func DecodeSpec(cc ControllerConfig, v any) error {
	if cc.Spec.Kind == 0 {
		return nil
	}
	if cc.Spec.Kind == yaml.ScalarNode && cc.Spec.Tag == "!!null" {
		return nil
	}
	raw, err := yaml.Marshal(&cc.Spec)
	if err != nil {
		return fmt.Errorf("spec: %w", err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("spec: %w", err)
	}
	return nil
}

// EncodeSpec encodes v into cc.Spec.
func EncodeSpec(cc *ControllerConfig, v any) error {
	var n yaml.Node
	if err := n.Encode(v); err != nil {
		return fmt.Errorf("spec: %w", err)
	}
	cc.Spec = n
	return nil
}

// MarshalYAML renders WatchdogInterval as a duration string ("30s") instead
// of yaml.v3's default integer nanoseconds. Decoding accepts both.
func (d DaemonConfig) MarshalYAML() (any, error) {
	type plain struct {
		LogLevel         string `yaml:"logLevel,omitempty"`
		DryRun           bool   `yaml:"dryRun,omitempty"`
		WatchdogInterval string `yaml:"watchdogInterval,omitempty"`
	}
	p := plain{LogLevel: d.LogLevel, DryRun: d.DryRun}
	if d.WatchdogInterval != 0 {
		p.WatchdogInterval = d.WatchdogInterval.String()
	}
	return p, nil
}

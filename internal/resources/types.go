// Package resources exposes everything hearthctl manages as Kubernetes-style
// resources (apiVersion/kind/metadata/spec/status), so humans and agents can
// get, describe, edit and apply YAML instead of learning one flag set per
// feature. Resources are views over the one source of truth, the config file
// (edited with config.Update, comments preserved), plus live status from the
// daemon. There is no second store.
//
// This file is the frozen contract shared by the CLI verbs (get, describe,
// edit, apply, delete, api-resources), the TUI and the MCP servers.
package resources

import (
	"context"
	"errors"
	"time"

	"gopkg.in/yaml.v3"
)

// APIVersion is the only API version. It matches the config file's.
const APIVersion = "hearthctl/v1"

// Kind names. Controllers register their own kinds (ddns registers DNSRecord).
const (
	KindController = "Controller"
	KindEvent      = "Event"
	KindSecret     = "Secret"
	KindDNSRecord  = "DNSRecord"
)

// Object is one resource. Spec is what the user edits; Status is read-only
// and filled from the daemon when it is reachable (nil otherwise). Apply
// ignores Status.
type Object struct {
	APIVersion string     `yaml:"apiVersion" json:"apiVersion"`
	Kind       string     `yaml:"kind" json:"kind"`
	Metadata   Metadata   `yaml:"metadata" json:"metadata"`
	Spec       *yaml.Node `yaml:"spec,omitempty" json:"-"`
	// SpecJSON mirrors Spec for JSON output (filled by the store).
	SpecJSON any `yaml:"-" json:"spec,omitempty"`
	Status   any `yaml:"status,omitempty" json:"status,omitempty"`
}

// Metadata identifies a resource. Name is unique within a kind (a DNSRecord
// is named by its fqdn, plus "/AAAA" when an explicit AAAA record sits next
// to an A record of the same name). Owner is the controller that acts on it.
type Metadata struct {
	Name    string            `yaml:"name" json:"name"`
	Owner   string            `yaml:"owner,omitempty" json:"owner,omitempty"`
	Created *time.Time        `yaml:"created,omitempty" json:"created,omitempty"` // events only
	Labels  map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
	// ResourceVersion identifies the stored spec the object was read at
	// (a 16-hex-digit hash). Apply with a stale one fails with ErrConflict;
	// empty means last writer wins.
	ResourceVersion string `yaml:"resourceVersion,omitempty" json:"resourceVersion,omitempty"`
}

// Column is one table column, for `get` and the TUI. Priority 0 columns are
// always shown; higher numbers are dropped first when the terminal is narrow
// (`get -o wide` shows all).
type Column struct {
	Name     string // sentence case, e.g. "In sync"
	Priority int
	MinWidth int
	// Value renders the cell; "" is shown as "-".
	Value func(Object) string
	// Health optionally classifies the row for colour: "ok", "info" (in
	// progress), "warn" (degraded or pending), "bad" (failed) or "".
	Health func(Object) string
}

// Kind describes one resource type.
type Kind struct {
	Name        string   // DNSRecord
	Plural      string   // dnsrecords
	ShortNames  []string // rec
	Description string   // one line, user language
	ReadOnly    bool     // Event, Secret (values never exposed)
	Deletable   bool     // DNSRecord: stops managing; never deletes in Cloudflare
	Creatable   bool     // DNSRecord via apply / `a` in the TUI
	Columns     []Column
	// Template is the YAML a new object starts from (`a` in the TUI,
	// `hearthctl create --dry-run`), with comments explaining each field.
	Template func() string
	// DeleteNote is shown before deleting, e.g. what delete does NOT do.
	DeleteNote string
}

// ApplyResult reports what apply did to one object.
type ApplyResult struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Action  string `json:"action"` // created | configured | unchanged | deleted
	DryRun  bool   `json:"dryRun,omitempty"`
	Message string `json:"message,omitempty"`
}

// Store is the resource API. Implementations: the config-backed store used by
// the CLI and TUI (status via the daemon client when reachable).
type Store interface {
	Kinds() []Kind
	// Kind resolves a name, plural or short name, case-insensitively.
	Kind(name string) (Kind, bool)
	List(ctx context.Context, kind string) ([]Object, error)
	Get(ctx context.Context, kind, name string) (Object, error)
	// Apply creates or updates every object in one config.Update (all or
	// nothing), validating with the owning controller's spec validation.
	Apply(ctx context.Context, objs []Object, dryRun bool) ([]ApplyResult, error)
	Delete(ctx context.Context, kind, name string, dryRun bool) (ApplyResult, error)
}

// Errors. The CLI maps them to api codes (not_found, invalid_argument,
// permission_denied) with hints.
var (
	ErrUnknownKind = errors.New("unknown resource kind")
	ErrNotFound    = errors.New("resource not found")
	ErrReadOnly    = errors.New("resource kind is read-only")
	ErrInvalid     = errors.New("invalid resource")
)

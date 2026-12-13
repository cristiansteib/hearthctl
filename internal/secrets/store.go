// Package secrets stores credentials (e.g. Cloudflare API tokens) on disk.
//
// Layout: <dir>/<name> with mode 0600, <dir> itself 0700, writes are atomic
// (temp file + fsync + rename). When running under systemd with
// LoadCredential=, $CREDENTIALS_DIRECTORY is consulted first (read-only).
// Secret values must never be logged or returned by the API/CLI; only
// metadata (Info) is exposed.
package secrets

import (
	"errors"
	"time"
)

// Well-known secret names.
const (
	CloudflareToken = "cloudflare-token"
)

var ErrNotFound = errors.New("secret not found")

type Info struct {
	Name     string    `json:"name"`
	Source   string    `json:"source"` // "file" or "systemd-credential"
	Path     string    `json:"path"`
	Modified time.Time `json:"modified"`
}

type Store interface {
	Get(name string) ([]byte, error) // ErrNotFound if absent
	Put(name string, value []byte) error
	Delete(name string) error
	Stat(name string) (Info, error)
	List() ([]Info, error)
}

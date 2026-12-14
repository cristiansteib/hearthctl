// Package secrets stores credentials (e.g. Cloudflare API tokens) on disk,
// encrypted at rest.
//
// Layout: <dir>/<name>.enc (mode 0600, <dir> 0700), each an AES-256-GCM
// envelope (see envelope.go) under a 32-byte data key that never lives next
// to the files: under systemd the daemon reads it from
// $CREDENTIALS_DIRECTORY/hearthctl-data-key (LoadCredentialEncrypted= or
// LoadCredential=), root unseals it with systemd-creds or reads the fallback
// key file (KeyLoader). Writes are atomic (temp file + fsync + rename + dir
// fsync, internal/safefs). Secret values must never be logged or returned by
// the API/CLI; only metadata (Info) is exposed.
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
	Source   string    `json:"source"` // "file" (an encrypted <name>.enc)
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

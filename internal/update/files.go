package update

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/cristiansteib/hearthctl/internal/jsonc"
	"github.com/cristiansteib/hearthctl/internal/safefs"
)

// Update locations (see docs/DESIGN.md "Self-update").
//
// DefaultRequestDir is owned by the unprivileged daemon user: the selfupdate
// controller drops request.jsonc there and root only reads and deletes it,
// through RequestDir (symlink-safe, owner-checked).
//
// DefaultStateDir is root:root 0755 and only root writes it: result.jsonc and
// bad-versions.jsonc (0644, read by the daemon) at its top; the previous
// binary and the pending-update marker in PrivateDir (0700).
//
// Every state file is JSONC (internal/jsonc) with a leading comment, written
// atomically through internal/safefs.
const (
	DefaultRequestDir = "/var/lib/hearthctl/update"
	DefaultStateDir   = "/var/lib/hearthctl-update"
	DefaultLockPath   = "/run/hearthctl-update.lock"
	PrivateDir        = "private"

	RequestFile    = "request.jsonc"
	ResultFile     = "result.jsonc"
	BadVersionFile = "bad-versions.jsonc"
	PrevBinaryFile = "hearthctl.prev" // in PrivateDir
	PendingFile    = "pending.jsonc"  // in PrivateDir

	maxRequestSize = 4 << 10
)

// File headers (leading `//` comments of each JSONC state file).
const (
	requestHeader = "hearthctl self-update request: written by the hearthctl daemon (selfupdate controller),\n" +
		"consumed and deleted by `hearthctl self-update --from-request` (root). Rewritten by hearthctl."
	resultHeader = "hearthctl self-update result: outcome of the last install attempt.\n" +
		"Written by `hearthctl self-update` (root); hearthctl rewrites this file."
	badVersionsHeader = "hearthctl self-update: versions that failed to install; automatic updates skip them.\n" +
		"Written by `hearthctl self-update` (root); remove an entry to retry that version."
	PendingHeader = "hearthctl self-update in progress: the previous binary is restored from this marker\n" +
		"after an interruption (`hearthctl self-update --recover`). Written by hearthctl; do not edit."
)

// Request is written by the selfupdate controller; the root helper consumes it.
type Request struct {
	Version     string    `json:"version"`
	RequestedAt time.Time `json:"requestedAt"`
	// RefreshUnits asks root to rewrite the systemd units (and the AppArmor
	// profile) from the installed binary, which carries newer ones than the
	// updater that installed it knew about. Version is then the running one.
	RefreshUnits bool `json:"refreshUnits,omitempty"`
}

// Result is the outcome of the last install attempt.
type Result struct {
	Version    string    `json:"version"`            // target
	Previous   string    `json:"previous,omitempty"` // version before the attempt
	Success    bool      `json:"success"`
	RolledBack bool      `json:"rolledBack,omitempty"`
	Restarted  bool      `json:"restarted,omitempty"` // daemon was restarted
	Error      string    `json:"error,omitempty"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
}

// Pending marks an update in progress: written to PrivateDir before the
// binary is swapped and removed once it succeeded or was rolled back. If it
// survives (power loss, killed updater), `self-update --recover` restores
// the previous binary.
type Pending struct {
	Version        string    `json:"version"`            // target
	Previous       string    `json:"previous,omitempty"` // version before the attempt
	PreviousSHA256 string    `json:"previousSha256"`     // of the backed-up binary
	StartedAt      time.Time `json:"startedAt"`
}

// Dir is an update directory accessed through safefs (the directory itself
// and every entry in it are opened without following a symlink): the daemon
// writes requests and reads results with it, root writes results and
// bad-versions.jsonc into its own DefaultStateDir with it.
type Dir string

func (d Dir) open(create bool) (*safefs.Dir, error) {
	if create {
		if err := os.MkdirAll(string(d), 0o750); err != nil {
			return nil, err
		}
	}
	return safefs.OpenDir(string(d))
}

// ReadFile reads name, which must be a regular file with one link and at most
// limit bytes; a missing file or directory returns fs.ErrNotExist.
func (d Dir) ReadFile(name string, limit int64) ([]byte, error) {
	sd, err := d.open(false)
	if err != nil {
		return nil, err
	}
	defer sd.Close()
	return sd.ReadFile(name, limit)
}

// WriteFile atomically replaces name with data (mode set umask-independently:
// the daemon must read 0644 results).
func (d Dir) WriteFile(name string, data []byte, mode os.FileMode) error {
	sd, err := d.open(true)
	if err != nil {
		return err
	}
	defer sd.Close()
	return sd.WriteFile(name, data, mode, nil)
}

// Remove deletes name; missing is not an error.
func (d Dir) Remove(name string) error {
	sd, err := d.open(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer sd.Close()
	if err := sd.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (d Dir) readJSONC(name string, v any) error {
	sd, err := d.open(false)
	if err != nil {
		return err
	}
	defer sd.Close()
	return sd.ReadJSONC(name, safefs.MaxSmallFile, v)
}

func (d Dir) writeJSONC(name, header string, v any) error {
	sd, err := d.open(true)
	if err != nil {
		return err
	}
	defer sd.Close()
	return sd.WriteJSONC(name, v, header, 0o644)
}

// ReadRequest returns the pending request (fs.ErrNotExist if none).
func (d Dir) ReadRequest() (Request, error) {
	var r Request
	err := d.readJSONC(RequestFile, &r)
	return r, err
}

func (d Dir) WriteRequest(r Request) error { return d.writeJSONC(RequestFile, requestHeader, r) }

// ReadResult returns the last install result (fs.ErrNotExist if none).
func (d Dir) ReadResult() (Result, error) {
	var r Result
	err := d.readJSONC(ResultFile, &r)
	return r, err
}

func (d Dir) WriteResult(r Result) error { return d.writeJSONC(ResultFile, resultHeader, r) }

// BadVersion is one entry of bad-versions.jsonc.
type BadVersion struct {
	Version string    `json:"version"`
	Reason  string    `json:"reason,omitempty"`
	At      time.Time `json:"at"`
}

// ReadBadVersions returns the entries of bad-versions.jsonc (none if the file
// is missing, or empty after an admin cleared it).
func (d Dir) ReadBadVersions() ([]BadVersion, error) {
	b, err := d.ReadFile(BadVersionFile, safefs.MaxSmallFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if s, err := jsonc.Strip(b); err == nil && len(bytes.TrimSpace(s)) == 0 {
		return nil, nil
	}
	var out []BadVersion
	if err := jsonc.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("%s/%s: %w", d, BadVersionFile, err)
	}
	return out, nil
}

// BadVersions lists the versions that failed to install.
func (d Dir) BadVersions() ([]string, error) {
	entries, err := d.ReadBadVersions()
	var out []string
	for _, e := range entries {
		if v := strings.TrimSpace(e.Version); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out, err
}

// AddBadVersion records v (with why it failed) so automatic updates skip it.
// The file is rewritten atomically; an existing entry for v is kept.
func (d Dir) AddBadVersion(v, reason string, at time.Time) error {
	cur, err := d.ReadBadVersions()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(cur, func(b BadVersion) bool { return b.Version == v }) {
		return nil
	}
	return d.writeJSONC(BadVersionFile, badVersionsHeader, append(cur, BadVersion{Version: v, Reason: reason, At: at.UTC()}))
}

// IsBad reports whether v is listed in bad-versions.jsonc.
func (d Dir) IsBad(v string) bool {
	bad, _ := d.BadVersions()
	return slices.Contains(bad, v)
}

// RequestDir is the daemon-owned request directory, opened by root without
// following symlinks and checked to belong to the daemon user.
type RequestDir struct{ d *safefs.Dir }

// OpenRequestDir opens path (O_NOFOLLOW|O_DIRECTORY) and, when owner >= 0,
// refuses it unless it is owned by that uid. A missing directory returns an
// error matching fs.ErrNotExist.
func OpenRequestDir(path string, owner int) (*RequestDir, error) {
	d, err := safefs.OpenDir(path)
	if err != nil {
		return nil, err
	}
	if owner >= 0 {
		info, err := d.Stat()
		if err == nil && info.UID != owner {
			err = &safefs.UnsafeError{Path: path, Reason: fmt.Sprintf("is owned by uid %d, expected the %s user (uid %d)", info.UID, "hearthctl", owner)}
		}
		if err != nil {
			d.Close()
			return nil, err
		}
	}
	return &RequestDir{d: d}, nil
}

// Read returns the pending request (fs.ErrNotExist if none). request.jsonc
// must be a regular file with one link and at most 4 KiB.
func (r *RequestDir) Read() (Request, error) {
	var req Request
	err := r.d.ReadJSONC(RequestFile, maxRequestSize, &req)
	return req, err
}

// Remove deletes request.jsonc (unlinkat on the open directory); missing is fine.
func (r *RequestDir) Remove() error {
	if err := r.d.Remove(RequestFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (r *RequestDir) Close() error { return r.d.Close() }

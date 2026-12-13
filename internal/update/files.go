package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/cristiansteib/hearthctl/internal/safefs"
)

// Update locations (see docs/DESIGN.md "Self-update").
//
// DefaultRequestDir is owned by the unprivileged daemon user: the selfupdate
// controller drops request.json there and root only reads and deletes it,
// through RequestDir (symlink-safe, owner-checked).
//
// DefaultStateDir is root:root 0755 and only root writes it: result.json and
// bad-versions (0644, read by the daemon) at its top; the previous binary and
// the pending-update marker in PrivateDir (0700).
const (
	DefaultRequestDir = "/var/lib/hearthctl/update"
	DefaultStateDir   = "/var/lib/hearthctl-update"
	DefaultLockPath   = "/run/hearthctl-update.lock"
	PrivateDir        = "private"

	RequestFile    = "request.json"
	ResultFile     = "result.json"
	BadVersionFile = "bad-versions"
	PrevBinaryFile = "hearthctl.prev" // in PrivateDir
	PendingFile    = "pending.json"   // in PrivateDir

	maxRequestSize = 4 << 10
)

// Request is written by the selfupdate controller; the root helper consumes it.
type Request struct {
	Version     string    `json:"version"`
	RequestedAt time.Time `json:"requestedAt"`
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
// bad-versions into its own DefaultStateDir with it.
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

func (d Dir) readJSON(name string, v any) error {
	b, err := d.ReadFile(name, safefs.MaxSmallFile)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s/%s: %w", d, name, err)
	}
	return nil
}

func (d Dir) writeJSON(name string, v any) error {
	sd, err := d.open(true)
	if err != nil {
		return err
	}
	defer sd.Close()
	return sd.WriteJSON(name, v, 0o644)
}

// ReadRequest returns the pending request (fs.ErrNotExist if none).
func (d Dir) ReadRequest() (Request, error) {
	var r Request
	err := d.readJSON(RequestFile, &r)
	return r, err
}

func (d Dir) WriteRequest(r Request) error { return d.writeJSON(RequestFile, r) }

// ReadResult returns the last install result (fs.ErrNotExist if none).
func (d Dir) ReadResult() (Result, error) {
	var r Result
	err := d.readJSON(ResultFile, &r)
	return r, err
}

func (d Dir) WriteResult(r Result) error { return d.writeJSON(ResultFile, r) }

// BadVersions lists versions that failed to install (one per line).
func (d Dir) BadVersions() ([]string, error) {
	b, err := d.ReadFile(BadVersionFile, safefs.MaxSmallFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" && !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out, nil
}

// AddBadVersion records v so automatic updates skip it.
func (d Dir) AddBadVersion(v string) error {
	cur, err := d.BadVersions()
	if err != nil {
		return err
	}
	if slices.Contains(cur, v) {
		return nil
	}
	return d.WriteFile(BadVersionFile, []byte(strings.Join(append(cur, v), "\n")+"\n"), 0o644)
}

// IsBad reports whether v is listed in bad-versions.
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

// Read returns the pending request (fs.ErrNotExist if none). request.json
// must be a regular file with one link and at most 4 KiB.
func (r *RequestDir) Read() (Request, error) {
	var req Request
	b, err := r.d.ReadFile(RequestFile, maxRequestSize)
	if err != nil {
		return req, err
	}
	if err := json.Unmarshal(b, &req); err != nil {
		return req, fmt.Errorf("%s/%s: %w", r.d.Name(), RequestFile, err)
	}
	return req, nil
}

// Remove deletes request.json (unlinkat on the open directory); missing is fine.
func (r *RequestDir) Remove() error {
	if err := r.d.Remove(RequestFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (r *RequestDir) Close() error { return r.d.Close() }

package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"

	"github.com/cristiansteib/hearthctl/internal/jsonc"
	"github.com/cristiansteib/hearthctl/internal/safefs"
	"github.com/cristiansteib/hearthctl/internal/testhooks"
)

const (
	ServiceName      = "hearthctl.service"
	maxArchiveSize   = 64 << 20
	maxBinarySize    = 128 << 20
	maxChecksumsSize = 64 << 10
	defaultHealthTO  = 60 * time.Second
)

// Runner executes a command and returns its stdout.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// ExecRunner runs real processes.
func ExecRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil && stderr.Len() > 0 {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, err
}

// Health is what the installer needs from the daemon's GET /v1/health.
type Health struct {
	Version      string
	StartedAt    time.Time
	ConfigError  string
	Controllers  int   // enabled and running
	ReconcilesOK int64 // successful reconciles since start
}

// HealthFunc queries the running daemon.
type HealthFunc func(ctx context.Context) (Health, error)

// ErrBusy means another self-update (or recovery) holds the update lock.
var ErrBusy = errors.New("another update is running")

// EnvStability overrides the post-restart stability window (a Go duration;
// hidden, honoured by e2e builds only, see internal/testhooks).
const EnvStability = "HEARTHCTL_UPDATE_STABILITY"

const (
	defaultStability = 45 * time.Second
	// The updater gives up (and rolls back) well before systemd's
	// TimeoutStartSec=15min on hearthctl-update.service would kill it.
	defaultDeadline = 12 * time.Minute
	rollbackTimeout = 2 * time.Minute
)

// Installer downloads, verifies and installs a release, rolling back on failure.
// Every path and side effect is injectable; zero values mean production defaults.
type Installer struct {
	Repo        string // default DefaultRepo
	ReleaseBase string // default ReleaseBase(Repo)
	HTTP        *http.Client
	PublicKey   ed25519.PublicKey // default PublicKey()
	BinPath     string            // default DefaultBinPath
	StateDir    string            // root-only state dir, default DefaultStateDir; its parent must exist
	LockPath    string            // default DefaultLockPath
	GOOS, Arch  string            // default runtime.GOOS, AssetArch()
	Run         Runner            // default ExecRunner
	Health      HealthFunc        // required to verify a restarted daemon
	Now         func() time.Time
	Log         *slog.Logger

	HealthTimeout   time.Duration // new version must answer within this; default 60s
	PollInterval    time.Duration // default 1s
	StabilityWindow time.Duration // then stay healthy this long; default $HEARTHCTL_UPDATE_STABILITY or 45s
	Deadline        time.Duration // whole install; default 12m
}

func (in *Installer) defaults() {
	if in.Repo == "" {
		in.Repo = DefaultRepo
	}
	if in.ReleaseBase == "" {
		in.ReleaseBase = ReleaseBase(in.Repo)
	}
	if in.HTTP == nil {
		in.HTTP = DefaultHTTPClient()
	}
	if in.BinPath == "" {
		in.BinPath = DefaultBinPath
	}
	if in.StateDir == "" {
		in.StateDir = DefaultStateDir
	}
	if in.LockPath == "" {
		in.LockPath = DefaultLockPath
	}
	if in.GOOS == "" {
		in.GOOS = goruntime.GOOS
	}
	if in.Arch == "" {
		in.Arch = AssetArch()
	}
	if in.Run == nil {
		in.Run = ExecRunner
	}
	if in.Now == nil {
		in.Now = time.Now
	}
	if in.Log == nil {
		in.Log = slog.New(slog.DiscardHandler)
	}
	if in.HealthTimeout <= 0 {
		in.HealthTimeout = defaultHealthTO
	}
	if in.PollInterval <= 0 {
		in.PollInterval = time.Second
	}
	if in.StabilityWindow <= 0 {
		in.StabilityWindow = defaultStability
		if d, err := time.ParseDuration(testhooks.Getenv(EnvStability)); err == nil && d >= 0 {
			in.StabilityWindow = d
		}
	}
	if in.Deadline <= 0 {
		in.Deadline = defaultDeadline
	}
}

// StepError tags an install failure with the stage it happened in.
type StepError struct {
	Step string // lock | state | download | verify | sanity | swap | restart | health | rollback | recover
	Err  error
}

func (e *StepError) Error() string { return e.Step + ": " + e.Err.Error() }
func (e *StepError) Unwrap() error { return e.Err }

func step(s string, err error) error {
	if err == nil {
		return nil
	}
	return &StepError{Step: s, Err: err}
}

// Results is the root-only state dir as a Dir (result.jsonc, bad-versions.jsonc).
func (in *Installer) Results() Dir {
	in.defaults()
	return Dir(in.StateDir)
}

// lock takes the update lock for the whole install or recovery.
func (in *Installer) lock() (func(), error) {
	unlock, err := safefs.Lock(in.LockPath)
	if errors.Is(err, safefs.ErrLocked) {
		return nil, step("lock", fmt.Errorf("%w (%v)", ErrBusy, err))
	}
	return unlock, step("lock", err)
}

// openState makes sure StateDir (0755) and its PrivateDir (0700) exist, are
// directories owned by us (root) and not symlinks, and opens PrivateDir.
func (in *Installer) openState() (*safefs.Dir, error) {
	sd, err := safefs.EnsureOwnDirPath(in.StateDir, 0o755)
	if err != nil {
		return nil, step("state", err)
	}
	defer sd.Close()
	priv, err := sd.EnsureOwnDir(PrivateDir, 0o700)
	return priv, step("state", err)
}

// Install installs release tag (from version `from`). It always writes
// result.jsonc when it gets past the lock and argument checks; on a failure
// after the binary was swapped it restores the previous binary and records
// tag in bad-versions.jsonc. Only one Install or Recover runs at a time: a second
// caller fails fast with ErrBusy.
func (in *Installer) Install(ctx context.Context, tag, from string) (res Result, err error) {
	in.defaults()
	if IsDevBuild(tag) {
		return Result{}, fmt.Errorf("target %q is not a release version", tag)
	}
	unlock, err := in.lock()
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	priv, err := in.openState()
	if err != nil {
		return Result{}, err
	}
	defer priv.Close()
	if p, ok, err := in.readPending(priv); err != nil {
		return Result{}, step("recover", err)
	} else if ok {
		// An earlier update was interrupted: put things back first.
		if _, err := in.recoverLocked(ctx, priv, p); err != nil {
			return Result{}, err
		}
		return Result{}, step("recover", fmt.Errorf("an interrupted update to %s was rolled back first; re-run to install %s", p.Version, tag))
	}

	ctx, cancel := context.WithTimeout(ctx, in.Deadline)
	defer cancel()

	res = Result{Version: tag, Previous: from, StartedAt: in.Now().UTC()}
	defer func() {
		res.Success = err == nil
		if err != nil {
			res.Error = err.Error()
		}
		in.writeResult(&res)
	}()

	pub := in.PublicKey
	if pub == nil {
		if pub, err = PublicKey(); err != nil {
			return res, step("verify", err)
		}
	}

	// 1. Signed checksums.
	sums, err := in.fetch(ctx, tag, ChecksumsFile, maxChecksumsSize)
	if err != nil {
		return res, step("download", err)
	}
	sig, err := in.fetch(ctx, tag, SignatureFile, 1<<10)
	if err != nil {
		return res, step("download", err)
	}
	if err := VerifySignature(pub, sums, sig); err != nil {
		return res, step("verify", err)
	}
	table, err := ParseChecksums(sums)
	if err != nil {
		return res, step("verify", err)
	}
	asset := AssetName(tag, in.GOOS, in.Arch)
	want, ok := table[asset]
	if !ok {
		return res, step("verify", fmt.Errorf("release %s has no asset %s for this platform", tag, asset))
	}

	// 2. Archive, sha256.
	archive, err := in.fetch(ctx, tag, asset, maxArchiveSize)
	if err != nil {
		return res, step("download", err)
	}
	if sha256Hex(archive) != want {
		return res, step("verify", fmt.Errorf("sha256 mismatch for %s", asset))
	}

	// 3. Extract next to the target (same filesystem → atomic rename), under
	// a unique name.
	newPath, err := in.writeNew(bytes.NewReader(archive))
	if err != nil {
		return res, step("swap", err)
	}
	defer os.Remove(newPath) // no-op after a successful rename

	// 4. Sanity-run the new binary.
	if bad, err := in.sanity(ctx, newPath, tag); err != nil {
		if bad {
			in.markBad(tag, "sanity check failed: "+err.Error())
		}
		return res, step("sanity", err)
	}

	// 5. Decide about the restart before anything changes.
	active, err := in.serviceActive(ctx)
	if err != nil {
		return res, step("restart", fmt.Errorf("cannot tell whether %s is running: %w", ServiceName, err))
	}

	// 6. Back up the current binary into the root-only dir (hash kept in
	// memory and in the marker, re-verified before any restore) and mark the
	// update as pending, so an interrupted run can be recovered.
	prevSum, err := in.backup(priv)
	if err != nil {
		return res, step("swap", fmt.Errorf("backup current binary: %w", err))
	}
	if err := in.writePending(priv, Pending{Version: tag, Previous: from, PreviousSHA256: prevSum, StartedAt: res.StartedAt}); err != nil {
		return res, step("swap", fmt.Errorf("write pending marker: %w", err))
	}

	// 7. Swap.
	if err := os.Rename(newPath, in.BinPath); err != nil {
		in.clearPending(priv)
		return res, step("swap", err)
	}
	in.Log.Info("installed new binary", "version", tag, "path", in.BinPath)

	// 8. Restart + health gate, rollback on any failure.
	if !active {
		in.clearPending(priv)
		return res, nil
	}
	res.Restarted = true
	ferr := in.restartAndWait(ctx, tag)
	if ferr == nil {
		in.clearPending(priv)
		return res, nil
	}
	in.Log.Error("new version unhealthy, rolling back", "version", tag, "err", ferr)
	in.markBad(tag, "unhealthy after the restart, rolled back: "+ferr.Error())
	res.RolledBack = true
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer rcancel()
	if rerr := in.restore(priv, prevSum); rerr != nil {
		// The marker stays: --recover (at boot) retries the restore.
		return res, errors.Join(ferr, step("rollback", rerr))
	}
	in.clearPending(priv)
	if _, rerr := in.Run(rctx, "systemctl", "restart", ServiceName); rerr != nil {
		return res, errors.Join(ferr, step("rollback", fmt.Errorf("previous binary restored, but restart failed: %w", rerr)))
	}
	return res, ferr
}

// Recover finishes an interrupted update: when a pending marker exists it
// restores the previous binary, records the target in bad-versions.jsonc, writes
// result.jsonc and clears the marker. recovered is false when there was
// nothing to do.
func (in *Installer) Recover(ctx context.Context) (res Result, recovered bool, err error) {
	in.defaults()
	unlock, err := in.lock()
	if err != nil {
		return Result{}, false, err
	}
	defer unlock()
	priv, err := in.openState()
	if err != nil {
		return Result{}, false, err
	}
	defer priv.Close()
	p, ok, err := in.readPending(priv)
	if err != nil || !ok {
		return Result{}, false, step("recover", err)
	}
	res, err = in.recoverLocked(ctx, priv, p)
	return res, true, err
}

func (in *Installer) recoverLocked(ctx context.Context, priv *safefs.Dir, p Pending) (Result, error) {
	in.Log.Warn("found an interrupted update, restoring the previous binary", "version", p.Version, "since", p.StartedAt)
	res := Result{Version: p.Version, Previous: p.Previous, RolledBack: true, StartedAt: in.Now().UTC()}
	// Only ban the version when the swap really happened, i.e. BinPath is not
	// already the previous binary (a crash between writePending and rename).
	if cur, rerr := os.ReadFile(in.BinPath); rerr != nil || sha256Hex(cur) != p.PreviousSHA256 {
		in.markBad(p.Version, "update was interrupted after the binary swap; previous binary restored")
	}
	err := in.restore(priv, p.PreviousSHA256)
	if err == nil {
		in.clearPending(priv)
		res.Error = fmt.Sprintf("update to %s was interrupted (started %s); previous binary restored", p.Version, p.StartedAt.Format(time.RFC3339))
		// At boot the daemon is not running yet (the recover unit runs
		// before it); when run by hand, restart it onto the restored binary.
		if active, aerr := in.serviceActive(ctx); aerr == nil && active {
			if _, rerr := in.Run(ctx, "systemctl", "restart", ServiceName); rerr != nil {
				in.Log.Warn("restart after recovery failed", "err", rerr)
			}
		}
	} else {
		err = step("recover", err)
		res.Error = err.Error()
	}
	in.writeResult(&res)
	return res, err
}

// writeResult stamps res.FinishedAt and writes result.jsonc (best effort).
func (in *Installer) writeResult(res *Result) {
	res.FinishedAt = in.Now().UTC()
	if err := in.Results().WriteResult(*res); err != nil {
		in.Log.Warn("cannot write update result", "err", err)
	}
}

func (in *Installer) readPending(priv *safefs.Dir) (Pending, bool, error) {
	var p Pending
	b, err := priv.ReadFile(PendingFile, safefs.MaxSmallFile)
	if errors.Is(err, fs.ErrNotExist) {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	if err := jsonc.Unmarshal(b, &p); err != nil || p.PreviousSHA256 == "" {
		return p, false, fmt.Errorf("corrupt pending marker %s/%s (%v); inspect and remove it", priv.Name(), PendingFile, err)
	}
	return p, true, nil
}

func (in *Installer) writePending(priv *safefs.Dir, p Pending) error {
	return priv.WriteJSONC(PendingFile, p, PendingHeader, 0o600)
}

func (in *Installer) clearPending(priv *safefs.Dir) {
	if err := priv.Remove(PendingFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		in.Log.Warn("cannot remove pending marker", "err", err)
	}
	_ = priv.Sync()
}

func (in *Installer) fetch(ctx context.Context, tag, file string, limit int64) ([]byte, error) {
	u := in.ReleaseBase + "/" + tag + "/" + file
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "hearthctl/"+CurrentVersion)
	resp, err := in.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", u, err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("GET %s: larger than %d bytes", u, limit)
	}
	return b, nil
}

// writeNew extracts the binary to a fresh, uniquely named file next to BinPath.
func (in *Installer) writeNew(archive io.Reader) (string, error) {
	return in.writeExec(".hearthctl.new-*", func(w io.Writer) error { return ExtractBinary(archive, w, maxBinarySize) })
}

// writeExec creates a unique temp file (pattern as for os.CreateTemp) next to
// BinPath, fills it with write, makes it 0755 (umask-independent) and fsyncs
// it. The caller renames it into place, or removes it.
func (in *Installer) writeExec(pattern string, write func(io.Writer) error) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(in.BinPath), pattern)
	if err != nil {
		return "", err
	}
	err = write(f)
	if err == nil {
		err = f.Chmod(0o755)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// sanity runs the new binary. bad is true only when it ran and is wrong for
// this host/release (clean non-zero exit, wrong version or OS, garbage
// output). Timeouts, cancellation and transient exec errors (ENOENT, ETXTBSY,
// ...) return a retryable error with bad=false so the version is not banned.
func (in *Installer) sanity(ctx context.Context, path, tag string) (bad bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := in.Run(ctx, path, "version", "--json")
	if err != nil {
		err = fmt.Errorf("new binary does not run on this host: %w", err)
		var ee *exec.ExitError
		if ctx.Err() == nil && errors.As(err, &ee) && ee.ExitCode() > 0 {
			return true, err
		}
		return false, err
	}
	var v struct {
		Version string `json:"version"`
		GOOS    string `json:"goos"`
		GOARCH  string `json:"goarch"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return true, fmt.Errorf("new binary: bad `version --json` output: %w", err)
	}
	if v.Version != tag {
		return true, fmt.Errorf("new binary reports version %q, want %q", v.Version, tag)
	}
	if v.GOOS != "" && v.GOOS != in.GOOS {
		return true, fmt.Errorf("new binary is for %s, want %s", v.GOOS, in.GOOS)
	}
	return false, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (in *Installer) backup(priv *safefs.Dir) (string, error) {
	data, err := os.ReadFile(in.BinPath)
	if err != nil {
		return "", err
	}
	if err := priv.WriteFile(PrevBinaryFile, data, 0o600, nil); err != nil {
		return "", err
	}
	return sha256Hex(data), nil
}

// restore puts the backed-up binary back, after checking it still has the
// recorded hash. It is a no-op when BinPath already holds those bytes.
func (in *Installer) restore(priv *safefs.Dir, prevSum string) error {
	if cur, err := os.ReadFile(in.BinPath); err == nil && sha256Hex(cur) == prevSum {
		return nil
	}
	data, err := priv.ReadFile(PrevBinaryFile, maxBinarySize)
	if err != nil {
		return err
	}
	if sha256Hex(data) != prevSum {
		return errors.New("backup binary was modified; refusing to restore it")
	}
	tmp, err := in.writeExec(".hearthctl.rollback-*", func(w io.Writer) error { _, err := w.Write(data); return err })
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, in.BinPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	in.Log.Info("restored previous binary", "path", in.BinPath)
	return nil
}

// serviceActive asks systemd whether the daemon runs. Unlike `is-active
// --quiet`, it tells "not running" (a state on stdout) from "cannot tell".
func (in *Installer) serviceActive(ctx context.Context) (bool, error) {
	out, err := in.Run(ctx, "systemctl", "is-active", ServiceName)
	switch s := strings.TrimSpace(string(out)); s {
	case "active", "activating", "reloading", "refreshing":
		return true, nil
	case "inactive", "failed", "deactivating", "maintenance":
		return false, nil
	default:
		if err == nil {
			err = fmt.Errorf("unexpected state %q", s)
		}
		return false, err
	}
}

func (in *Installer) nRestarts(ctx context.Context) (int, error) {
	out, err := in.Run(ctx, "systemctl", "show", "-p", "NRestarts", "--value", ServiceName)
	if err != nil {
		return 0, fmt.Errorf("systemctl show NRestarts: %w", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("systemctl show NRestarts: bad value %q", strings.TrimSpace(string(out)))
	}
	return n, nil
}

// restartAndWait restarts the daemon and passes only when it reports tag
// within HealthTimeout and then stays stable for StabilityWindow: the same
// StartedAt, no config error, no systemd restart, at least one running
// controller and at least one successful reconcile.
func (in *Installer) restartAndWait(ctx context.Context, tag string) error {
	if in.Health == nil {
		return step("health", errors.New("no health checker configured"))
	}
	if _, err := in.Run(ctx, "systemctl", "restart", ServiceName); err != nil {
		return step("restart", err)
	}
	first, err := in.waitVersion(ctx, tag)
	if err != nil {
		return step("health", err)
	}
	return step("health", in.waitStable(ctx, tag, first))
}

func (in *Installer) waitVersion(ctx context.Context, tag string) (Health, error) {
	ctx, cancel := context.WithTimeout(ctx, in.HealthTimeout)
	defer cancel()
	var last string
	for {
		h, err := in.healthOnce(ctx)
		if err == nil && h.Version == tag {
			return h, nil
		}
		if err != nil {
			last = err.Error()
		} else {
			last = "daemon reports version " + h.Version
		}
		select {
		case <-ctx.Done():
			return Health{}, fmt.Errorf("daemon did not report %s within %s (last: %s)", tag, in.HealthTimeout, last)
		case <-time.After(in.PollInterval):
		}
	}
}

func checkStable(h Health, err error, first Health, tag string) error {
	switch {
	case err != nil:
		return fmt.Errorf("health check failed: %w", err)
	case h.Version != tag:
		return fmt.Errorf("daemon now reports version %q", h.Version)
	case !h.StartedAt.Equal(first.StartedAt):
		return errors.New("daemon restarted during the stability window")
	case h.ConfigError != "":
		return fmt.Errorf("daemon reports a config error: %s", h.ConfigError)
	}
	return nil
}

// healthOnce is one Health call bounded by a per-call timeout, so a hung
// daemon counts as an unhealthy tick instead of stalling the gate.
func (in *Installer) healthOnce(ctx context.Context) (Health, error) {
	to := 10 * time.Second
	if p := in.PollInterval * 5; p > 0 && p < to {
		to = p
	}
	ctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	return in.Health(ctx)
}

func (in *Installer) waitStable(ctx context.Context, tag string, first Health) error {
	if err := checkStable(first, nil, first, tag); err != nil {
		return err
	}
	n0, err := in.nRestarts(ctx)
	if err != nil {
		return err
	}
	window := time.NewTimer(in.StabilityWindow)
	defer window.Stop()
	tick := time.NewTicker(in.PollInterval)
	defer tick.Stop()
	for done := false; !done; {
		select {
		case <-ctx.Done():
			return fmt.Errorf("stability window interrupted: %w", ctx.Err())
		case <-window.C:
			done = true
		case <-tick.C:
			h, err := in.healthOnce(ctx)
			if err := checkStable(h, err, first, tag); err != nil {
				return err
			}
		}
	}
	h, err := in.healthOnce(ctx)
	if err := checkStable(h, err, first, tag); err != nil {
		return err
	}
	if h.Controllers <= 0 {
		return errors.New("no controller is running")
	}
	if h.ReconcilesOK <= 0 {
		return fmt.Errorf("no successful reconcile within %s of the restart", in.StabilityWindow)
	}
	n1, err := in.nRestarts(ctx)
	if err != nil {
		return err
	}
	if n1 != n0 {
		return fmt.Errorf("systemd restarted the daemon %d time(s) during the stability window", n1-n0)
	}
	in.Log.Info("new version is stable", "version", tag, "window", in.StabilityWindow)
	return nil
}

func (in *Installer) markBad(tag, reason string) {
	if err := in.Results().AddBadVersion(tag, reason, in.Now()); err != nil {
		in.Log.Warn("cannot record bad version", "version", tag, "err", err)
	}
}

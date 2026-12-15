package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cristiansteib/hearthctl/internal/jsonc"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/safefs"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

func init() {
	runtime.Register(runtime.Registration{
		Name: Name, Description: Description, Factory: New,
		// Its process exists only while a backup runs.
		Process: runtime.ProcessOnDemand,
		// A backup of a few GB over a home uplink takes a while.
		ReconcileTimeout: 6 * time.Hour,
		Secrets: func(decode func(any) error) ([]string, error) {
			s := DefaultSpec()
			if err := decode(&s); err != nil {
				return nil, err
			}
			return s.secretRefs(), nil
		},
	})
}

const (
	stateFile   = "state.jsonc"
	stateHeader = "hearthctl backup controller state: the last run of each backup.\n" +
		"Written by the hearthctl daemon after every backup; safe to delete (the next run is then due at once)."
	// failRetry: a failed backup is not retried sooner (it reads everything again).
	failRetry = 15 * time.Minute
	// maxSkippedShown bounds the unreadable paths kept in status.
	maxSkippedShown = 10
)

// Run is the outcome of one backup run.
type Run struct {
	Time      time.Time     `json:"time"`
	Duration  time.Duration `json:"duration"`
	Snapshot  string        `json:"snapshot,omitempty"`
	Bytes     int64         `json:"bytes"`     // stored (compressed, encrypted)
	DataBytes int64         `json:"dataBytes"` // read
	Files     int           `json:"files"`
	Skipped   int           `json:"skipped,omitempty"`
	Error     string        `json:"error,omitempty"`
}

type backupState struct {
	LastRun     *Run       `json:"lastRun,omitempty"`
	LastSuccess *time.Time `json:"lastSuccess,omitempty"`
	Snapshots   int        `json:"snapshots"`
	Newest      string     `json:"newest,omitempty"`
	Oldest      string     `json:"oldest,omitempty"`
	StoredBytes int64      `json:"storedBytes"`
}

type state struct {
	Backups map[string]*backupState `json:"backups"`
}

// BackupStatus is one backup's observed state (the Backup object's status).
type BackupStatus struct {
	Name        string     `json:"name"`
	Destination string     `json:"destination"`
	Phase       string     `json:"phase"` // Pending | Succeeded | Failed | DryRun
	LastRun     *Run       `json:"lastRun,omitempty"`
	LastSuccess *time.Time `json:"lastSuccess,omitempty"`
	NextRun     *time.Time `json:"nextRun,omitempty"`
	Snapshots   int        `json:"snapshots"`
	Newest      string     `json:"newest,omitempty"`
	Oldest      string     `json:"oldest,omitempty"`
	StoredBytes int64      `json:"storedBytes"`
	SkippedPath []string   `json:"skippedPaths,omitempty"`
}

// Details is the controller's status details.
type Details struct {
	Backups []BackupStatus `json:"backups"`
}

type controller struct {
	deps runtime.Deps
	http *http.Client
	now  func() time.Time
	// driverFor is replaced in tests.
	driverFor func(ctx context.Context, b Backup) (Driver, error)

	mu   sync.Mutex
	spec Spec
}

// New builds the backup controller. No I/O happens here.
func New(deps runtime.Deps) runtime.Controller {
	if deps.Log == nil {
		deps.Log = slog.New(slog.DiscardHandler)
	}
	if deps.Status == nil {
		deps.Status = runtime.NopStatus{}
	}
	c := &controller{deps: deps, http: &http.Client{Timeout: 10 * time.Minute}, now: time.Now, spec: DefaultSpec()}
	c.driverFor = c.driver
	return c
}

func (c *controller) Name() string              { return Name }
func (c *controller) Description() string       { return Description }
func (c *controller) Sources() []runtime.Source { return nil }

// ResyncInterval is a fallback; Reconcile asks to be woken when the next
// backup is due.
func (c *controller) ResyncInterval() time.Duration { return 6 * time.Hour }

func (c *controller) Configure(decode func(any) error) error {
	s := DefaultSpec()
	if err := decode(&s); err != nil {
		return err
	}
	if err := s.Validate(); err != nil {
		return err
	}
	for i := range s.Backups {
		s.Backups[i].BackupSpec = s.Backups[i].withDefaults()
	}
	c.mu.Lock()
	c.spec = s
	c.mu.Unlock()
	return nil
}

func (c *controller) secret(name string) ([]byte, error) {
	if c.deps.Secrets == nil {
		return nil, errors.New("no secrets available")
	}
	b, err := c.deps.Secrets.Get(name)
	if errors.Is(err, secrets.ErrNotFound) {
		return nil, fmt.Errorf("secret %s is not stored (hearthctl auth secret %s, or auth gdrive)", name, name)
	}
	return b, err
}

// driver builds b's destination driver.
func (c *controller) driver(_ context.Context, b Backup) (Driver, error) {
	d := b.Destination
	switch {
	case d.Local != nil:
		return localDriver{dir: filepath.Join(d.Local.Path, b.Name)}, nil
	case d.S3 != nil:
		sec, err := c.secret(d.S3.SecretAccessKeySecretRef)
		if err != nil {
			return nil, err
		}
		return newS3Driver(*d.S3, b.Name, strings.TrimSpace(string(sec)), c.http), nil
	case d.GDrive != nil:
		sec, err := c.secret(d.GDrive.CredentialsSecretRef)
		if err != nil {
			return nil, err
		}
		return newGDriveDriver(*d.GDrive, sec, c.http)
	}
	return nil, errors.New("no destination")
}

func describe(b Backup) string {
	d := b.Destination
	switch {
	case d.Local != nil:
		return filepath.Join(d.Local.Path, b.Name)
	case d.S3 != nil:
		p := strings.Trim(d.S3.Prefix, "/")
		if p != "" {
			p += "/"
		}
		return "s3://" + d.S3.Bucket + "/" + p + b.Name + "/"
	case d.GDrive != nil:
		return "gdrive:" + d.GDrive.Folder
	}
	return ""
}

func (c *controller) Reconcile(ctx context.Context, req runtime.Request) (runtime.Result, error) {
	c.mu.Lock()
	spec := c.spec
	c.mu.Unlock()
	st := c.load()
	for name := range st.Backups {
		if !slices.ContainsFunc(spec.Backups, func(b Backup) bool { return b.Name == name }) {
			delete(st.Backups, name)
		}
	}

	// A manual reconcile (`hearthctl reconcile ctl/backup`) runs every
	// backup now; otherwise only those that are due.
	manual := req.Reason == "manual"
	var errs []error
	details := Details{Backups: []BackupStatus{}}
	next := time.Time{}
	ran := false
	for _, b := range spec.Backups {
		bs := st.Backups[b.Name]
		if bs == nil {
			bs = &backupState{}
			st.Backups[b.Name] = bs
		}
		var last time.Time
		if bs.LastRun != nil {
			last = bs.LastRun.Time
		}
		due := b.Schedule.next(last)
		if bs.LastRun != nil && bs.LastRun.Error != "" {
			due = last.Add(failRetry) // retry a failure soon, not at the next slot
		}
		var skipped []string
		if manual || !c.now().Before(due) {
			if !ran {
				lowerPriority()
				ran = true
			}
			var err error
			skipped, err = c.run(ctx, b, bs)
			if err != nil {
				errs = append(errs, fmt.Errorf("backup %s: %w", b.Name, err))
			}
			last = bs.LastRun.Time
			due = b.Schedule.next(last)
			if err != nil {
				due = last.Add(failRetry)
			}
		}
		if next.IsZero() || due.Before(next) {
			next = due
		}
		details.Backups = append(details.Backups, c.status(b, bs, due, skipped))
	}
	if ran {
		c.save(st)
	}
	c.deps.Status.SetDetails(details)

	err := errors.Join(errs...)
	ready := runtime.Condition{Type: runtime.ConditionReady, Status: runtime.ConditionTrue, Reason: "UpToDate",
		Message: fmt.Sprintf("%d backup(s) up to date", len(spec.Backups))}
	switch {
	case len(spec.Backups) == 0:
		ready.Reason, ready.Message = "NoBackups", "no backups: add one with `hearthctl apply` (kind Backup)"
	case err != nil:
		ready = runtime.Condition{Type: runtime.ConditionReady, Status: runtime.ConditionFalse, Reason: "BackupFailed", Message: err.Error()}
	case c.deps.DryRun:
		ready.Reason, ready.Message = "DryRun", "dry run: backups are checked, not written"
	}
	c.deps.Status.SetCondition(ready)
	if err != nil {
		return runtime.Result{}, retryAfter{err, failRetry}
	}
	res := runtime.Result{}
	if !next.IsZero() {
		res.RequeueAfter = max(time.Until(next), time.Minute)
	}
	return res, nil
}

// retryAfter makes the manager wait at least d before retrying.
type retryAfter struct {
	error
	d time.Duration
}

func (r retryAfter) RetryAfter() time.Duration { return r.d }
func (r retryAfter) Unwrap() error             { return r.error }

func (c *controller) status(b Backup, bs *backupState, next time.Time, skipped []string) BackupStatus {
	s := BackupStatus{
		Name: b.Name, Destination: describe(b), Phase: "Pending",
		LastRun: bs.LastRun, LastSuccess: bs.LastSuccess, Snapshots: bs.Snapshots,
		Newest: bs.Newest, Oldest: bs.Oldest, StoredBytes: bs.StoredBytes,
	}
	if !next.IsZero() {
		n := next.UTC()
		s.NextRun = &n
	}
	switch {
	case c.deps.DryRun:
		s.Phase = "DryRun"
	case bs.LastRun == nil:
	case bs.LastRun.Error != "":
		s.Phase = "Failed"
	default:
		s.Phase = "Succeeded"
	}
	if len(skipped) > maxSkippedShown {
		skipped = skipped[:maxSkippedShown]
	}
	s.SkippedPath = skipped
	return s
}

// run makes one snapshot of b, then applies retention.
func (c *controller) run(ctx context.Context, b Backup, bs *backupState) ([]string, error) {
	start := c.now()
	run := &Run{Time: start.UTC()}
	prevSkipped := 0
	if bs.LastRun != nil {
		prevSkipped = bs.LastRun.Skipped
	}
	bs.LastRun = run
	fail := func(err error) ([]string, error) {
		run.Error, run.Duration = err.Error(), c.now().Sub(start).Round(time.Second)
		c.deps.Status.Event(runtime.EventWarning, "BackupFailed", b.Name+": "+err.Error())
		return nil, err
	}
	rcpts, err := parseRecipients(b.Encryption.Recipients)
	if err != nil {
		return fail(err)
	}
	if c.deps.DryRun {
		// Read everything (proves the paths are readable), write nothing.
		st, err := writeArchive(ctx, io.Discard, b.Paths, b.Exclude, rcpts)
		run.Files, run.DataBytes, run.Skipped, run.Duration = st.Files, st.Bytes, len(st.Skipped), c.now().Sub(start).Round(time.Second)
		if err != nil {
			run.Error = err.Error()
		}
		return st.Skipped, err
	}
	drv, err := c.driverFor(ctx, b)
	if err != nil {
		return fail(err)
	}
	name := snapshotName(b.Name, start)
	pr, pw := io.Pipe()
	var ast archiveStats
	done := make(chan error, 1)
	go func() {
		var err error
		ast, err = writeArchive(ctx, pw, b.Paths, b.Exclude, rcpts)
		pw.CloseWithError(err)
		done <- err
	}()
	n, perr := drv.Put(ctx, name, pr)
	pr.CloseWithError(errors.New("upload ended")) // unblock the writer if Put stopped early
	aerr := <-done
	if aerr != nil {
		return fail(fmt.Errorf("archive: %w", aerr))
	}
	if perr != nil {
		return fail(fmt.Errorf("upload to %s: %w", drv.Describe(), perr))
	}
	run.Snapshot, run.Bytes, run.Files, run.DataBytes, run.Skipped = name, n, ast.Files, ast.Bytes, len(ast.Skipped)
	run.Duration = c.now().Sub(start).Round(time.Second)
	t := run.Time
	bs.LastSuccess = &t
	c.deps.Log.Info("backup stored", "backup", b.Name, "snapshot", name, "bytes", n, "files", ast.Files, "took", run.Duration)
	c.deps.Status.Event(runtime.EventNormal, "BackupSucceeded",
		fmt.Sprintf("%s: %d files, %s stored in %s", b.Name, ast.Files, size(n), run.Duration))
	if len(ast.Skipped) > 0 && len(ast.Skipped) != prevSkipped {
		c.deps.Status.Event(runtime.EventWarning, "FilesSkipped",
			fmt.Sprintf("%s: %d paths could not be read (first: %s); give the daemon read access or exclude them", b.Name, len(ast.Skipped), ast.Skipped[0]))
	}

	// Retention, only now that a new snapshot is safely stored.
	objs, err := drv.List(ctx, b.Name+"-")
	if err != nil {
		c.deps.Log.Warn("listing snapshots failed; retention skipped", "backup", b.Name, "err", err)
		return ast.Skipped, nil
	}
	snaps := snapshotsOf(b.Name, objs)
	if !slices.ContainsFunc(snaps, func(s snapshot) bool { return s.Name == name }) {
		return ast.Skipped, fmt.Errorf("the new snapshot %s is not listed at %s; retention skipped", name, drv.Describe())
	}
	gone := expired(snaps, b.Retention)
	for _, s := range gone {
		if err := drv.Delete(ctx, s.Name); err != nil {
			c.deps.Log.Warn("deleting an expired snapshot failed", "backup", b.Name, "snapshot", s.Name, "err", err)
			continue
		}
		snaps = slices.DeleteFunc(snaps, func(x snapshot) bool { return x.Name == s.Name })
	}
	if len(gone) > 0 {
		c.deps.Log.Info("retention", "backup", b.Name, "removed", len(gone), "kept", len(snaps))
	}
	bs.Snapshots, bs.StoredBytes = len(snaps), 0
	for _, s := range snaps {
		bs.StoredBytes += s.Size
	}
	if len(snaps) > 0 {
		bs.Newest, bs.Oldest = snaps[0].Name, snaps[len(snaps)-1].Name
	}
	return ast.Skipped, nil
}

func size(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func (c *controller) load() *state {
	st := &state{Backups: map[string]*backupState{}}
	if c.deps.StateDir == "" {
		return st
	}
	b, err := os.ReadFile(filepath.Join(c.deps.StateDir, stateFile))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.deps.Log.Warn("ignoring unreadable backup state", "err", err)
		}
		return st
	}
	if err := jsonc.Unmarshal(b, st); err != nil || st.Backups == nil {
		c.deps.Log.Warn("ignoring unreadable backup state", "err", err)
		return &state{Backups: map[string]*backupState{}}
	}
	return st
}

func (c *controller) save(st *state) {
	if c.deps.StateDir == "" || c.deps.DryRun {
		return
	}
	b, err := jsonc.Marshal(st, stateHeader)
	if err == nil {
		err = safefs.WriteFileAtomic(filepath.Join(c.deps.StateDir, stateFile), b, 0o600, nil)
	}
	if err != nil {
		c.deps.Log.Warn("saving backup state failed", "err", err)
	}
}

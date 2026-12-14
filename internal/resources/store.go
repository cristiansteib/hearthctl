package resources

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/cristiansteib/hearthctl/internal/columns"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// Apply actions.
const (
	ActionCreated    = "created"
	ActionConfigured = "configured"
	ActionUnchanged  = "unchanged"
	ActionDeleted    = "deleted"
)

type store struct {
	opts StoreOptions

	mu      sync.Mutex
	colStat os.FileInfo
	extra   map[string][]Column // kind name → the config's additional columns
}

// NewStore returns the config-backed Store. Every call reads the config and
// asks the daemon afresh (only the config's additional printer columns are
// cached, until the file changes), so it is safe for concurrent use.
func NewStore(opts StoreOptions) Store { return &store{opts: opts} }

func init() {
	config.KnownKind = func(name string) bool { _, ok := lookup(name); return ok }
}

func (s *store) Kinds() []Kind {
	ks := RegisteredKinds()
	for i := range ks {
		ks[i] = s.withColumns(ks[i])
	}
	return ks
}

func (s *store) Kind(name string) (Kind, bool) {
	r, ok := lookup(name)
	if !ok {
		return Kind{}, false
	}
	return s.withColumns(r.kind), true
}

// withColumns adds the config's additionalPrinterColumns for k: a column
// named like a built-in one replaces it, others are appended.
func (s *store) withColumns(k Kind) Kind {
	extra := s.additionalColumns()[k.Name]
	if len(extra) == 0 {
		return k
	}
	cols := append([]Column(nil), k.Columns...)
next:
	for _, c := range extra {
		for i := range cols {
			if strings.EqualFold(cols[i].Name, c.Name) {
				cols[i] = c
				continue next
			}
		}
		cols = append(cols, c)
	}
	k.Columns = cols
	return k
}

func (s *store) additionalColumns() map[string][]Column {
	if s.opts.ConfigPath == "" {
		return nil
	}
	fi, err := os.Stat(s.opts.ConfigPath)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.colStat, s.extra = nil, nil
		return nil
	}
	if s.colStat != nil && fi.ModTime().Equal(s.colStat.ModTime()) && fi.Size() == s.colStat.Size() {
		return s.extra
	}
	s.colStat, s.extra = fi, nil
	cfg, err := config.Load(s.opts.ConfigPath)
	if err != nil {
		return nil // reported by every other call that reads the config
	}
	for name, cols := range cfg.AdditionalPrinterColumns {
		if r, ok := lookup(name); ok {
			if s.extra == nil {
				s.extra = map[string][]Column{}
			}
			s.extra[r.kind.Name] = append(s.extra[r.kind.Name], cols...)
		}
	}
	return s.extra
}

// Cells renders cols for o: each column reads the object's JSON form.
func Cells(cols []Column, o Object) []columns.Cell {
	if o.SpecJSON == nil {
		FillSpecJSON(&o)
	}
	d, err := columns.Document(o)
	if err != nil {
		return make([]columns.Cell, len(cols))
	}
	return columns.Render(cols, d)
}

func (s *store) resolve(kind string) (registration, error) {
	r, ok := lookup(kind)
	if !ok {
		names := []string{}
		for _, k := range RegisteredKinds() {
			names = append(names, strings.ToLower(k.Plural))
		}
		return r, fmt.Errorf("%w %q (known: %s)", ErrUnknownKind, kind, strings.Join(names, ", "))
	}
	return r, nil
}

func (s *store) env() (*Env, error) {
	cfg, err := config.Load(s.opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	return NewEnv(s.opts, cfg), nil
}

func (s *store) List(ctx context.Context, kind string) ([]Object, error) {
	r, err := s.resolve(kind)
	if err != nil {
		return nil, err
	}
	env, err := s.env()
	if err != nil {
		return nil, err
	}
	objs, err := r.handler.List(ctx, env)
	if err != nil {
		return nil, err
	}
	for i := range objs {
		objs[i].APIVersion, objs[i].Kind = APIVersion, r.kind.Name
		objs[i].Metadata.ResourceVersion = ResourceVersion(objs[i])
		FillSpecJSON(&objs[i])
	}
	if r.kind.Name != KindEvent { // events stay newest first
		sort.SliceStable(objs, func(i, j int) bool { return objs[i].Metadata.Name < objs[j].Metadata.Name })
	}
	if objs == nil {
		objs = []Object{}
	}
	return objs, nil
}

// NormalizeName lowercases a name and drops a trailing dot (fqdn style).
func NormalizeName(n string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(n), "."))
}

func (s *store) Get(ctx context.Context, kind, name string) (Object, error) {
	objs, err := s.List(ctx, kind)
	if err != nil {
		return Object{}, err
	}
	for _, o := range objs {
		if o.Metadata.Name == name {
			return o, nil
		}
	}
	for _, o := range objs {
		if NormalizeName(o.Metadata.Name) == NormalizeName(name) {
			return o, nil
		}
	}
	k, _ := s.Kind(kind)
	return Object{}, fmt.Errorf("%w: %s %q", ErrNotFound, k.Name, name)
}

var (
	errDryRun = errors.New("dry run")
	errNoop   = errors.New("no change")
)

type applyItem struct {
	reg registration
	obj Object
}

func (s *store) Apply(ctx context.Context, objs []Object, dryRun bool) ([]ApplyResult, error) {
	return s.apply(ctx, objs, dryRun, false)
}

// Create implements Creator.
func (s *store) Create(ctx context.Context, objs []Object, dryRun bool) ([]ApplyResult, error) {
	return s.apply(ctx, objs, dryRun, true)
}

func (s *store) apply(ctx context.Context, objs []Object, dryRun, createOnly bool) ([]ApplyResult, error) {
	if len(objs) == 0 {
		return nil, fmt.Errorf("%w: no objects to apply", ErrInvalid)
	}
	env, err := s.env()
	if err != nil {
		return nil, err
	}
	items := make([]applyItem, 0, len(objs))
	for i, o := range objs {
		where := fmt.Sprintf("object %d", i+1)
		if o.Metadata.Name != "" {
			where = fmt.Sprintf("%s %q", o.Kind, o.Metadata.Name)
		}
		if o.APIVersion != APIVersion {
			return nil, fmt.Errorf("%w: %s: apiVersion must be %q, got %q", ErrInvalid, where, APIVersion, o.APIVersion)
		}
		r, err := s.resolve(o.Kind)
		if err != nil {
			return nil, err
		}
		if r.kind.ReadOnly {
			return nil, fmt.Errorf("%w: %s", ErrReadOnly, r.kind.Name)
		}
		if strings.TrimSpace(o.Metadata.Name) == "" {
			return nil, fmt.Errorf("%w: %s: metadata.name is required", ErrInvalid, where)
		}
		o.Kind = r.kind.Name
		if p, ok := r.handler.(Preparer); ok {
			if o, err = p.Prepare(ctx, env, o); err != nil {
				return nil, err
			}
		}
		items = append(items, applyItem{reg: r, obj: o})
	}

	results := make([]ApplyResult, len(items))
	changed, err := s.update(env, dryRun, func(d *config.Doc) (bool, error) {
		for _, it := range items {
			if createOnly {
				if err := s.checkAbsent(ctx, env, it.reg, it.obj.Metadata.Name); err != nil {
					return false, err
				}
				continue
			}
			if err := s.checkVersion(ctx, env, it.reg, it.obj.Metadata.Name, it.obj.Metadata.ResourceVersion); err != nil {
				return false, err
			}
		}
		mod := false
		for i, it := range items {
			r, err := it.reg.handler.Apply(ctx, env, d, it.obj)
			if err != nil {
				return false, err
			}
			r.Kind, r.Name, r.DryRun = it.reg.kind.Name, it.obj.Metadata.Name, dryRun
			if r.Action == "" {
				r.Action = ActionUnchanged
			}
			results[i] = r
			mod = mod || r.Action != ActionUnchanged
		}
		return mod, nil
	})
	if err != nil {
		return nil, err
	}
	s.reload(ctx, changed)
	return results, nil
}

func (s *store) Delete(ctx context.Context, kind, name string, dryRun bool) (ApplyResult, error) {
	return s.DeleteVersion(ctx, kind, name, "", dryRun)
}

// DeleteVersion implements VersionedDeleter.
func (s *store) DeleteVersion(ctx context.Context, kind, name, rv string, dryRun bool) (ApplyResult, error) {
	r, err := s.resolve(kind)
	if err != nil {
		return ApplyResult{}, err
	}
	if r.kind.ReadOnly {
		return ApplyResult{}, fmt.Errorf("%w: %s", ErrReadOnly, r.kind.Name)
	}
	if !r.kind.Deletable {
		return ApplyResult{}, fmt.Errorf("%w: %s objects cannot be deleted", ErrInvalid, r.kind.Name)
	}
	env, err := s.env()
	if err != nil {
		return ApplyResult{}, err
	}
	var res ApplyResult
	changed, err := s.update(env, dryRun, func(d *config.Doc) (bool, error) {
		if err := s.checkVersion(ctx, env, r, name, rv); err != nil {
			return false, err
		}
		res, err = r.handler.Delete(ctx, env, d, name)
		if err != nil {
			return false, err
		}
		res.Kind, res.DryRun = r.kind.Name, dryRun
		if res.Name == "" {
			res.Name = name
		}
		if res.Action == "" {
			res.Action = ActionDeleted
		}
		if res.Message == "" {
			res.Message = r.kind.DeleteNote
		}
		return res.Action != ActionUnchanged, nil
	})
	if err != nil {
		return ApplyResult{}, err
	}
	s.reload(ctx, changed)
	return res, nil
}

// update runs edit inside one config.Update, then validates every touched
// and every enabled controller. Dry runs and no-ops write nothing.
func (s *store) update(env *Env, dryRun bool, edit func(d *config.Doc) (bool, error)) (bool, error) {
	changed, err := config.UpdateChanged(s.opts.ConfigPath, func(d *config.Doc) error {
		cfg, err := d.Config()
		if err != nil {
			return err
		}
		env.cfg, env.touched = cfg, map[string]bool{}
		mod, err := edit(d)
		if err != nil {
			return err
		}
		after, err := d.Config()
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if err := s.validate(after, env.touched); err != nil {
			return err
		}
		switch {
		case !mod:
			return errNoop
		case dryRun:
			return errDryRun
		}
		return nil
	})
	if errors.Is(err, errNoop) || errors.Is(err, errDryRun) {
		return false, nil
	}
	return changed, err
}

// validate runs Configure on each touched controller and on every enabled
// one (the same check the daemon runs on reload).
func (s *store) validate(cfg *config.Config, touched map[string]bool) error {
	names := map[string]bool{}
	for n := range touched {
		names[n] = true
	}
	for n, cc := range cfg.Controllers {
		if cc.Enabled {
			names[n] = true
		}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	regs := runtime.Registered()
	for _, n := range sorted {
		reg, ok := regs[n]
		if !ok {
			return fmt.Errorf("%w: unknown controller %q in config", ErrInvalid, n)
		}
		ctl := reg.Factory(runtime.Deps{
			Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
			Status:  runtime.NewMemoryStatus(n, reg.Description),
			Secrets: s.opts.Secrets,
		})
		cc := cfg.Controller(n)
		if err := ctl.Configure(func(v any) error { return config.DecodeSpec(cc, v) }); err != nil {
			return fmt.Errorf("%w: %s: %s", ErrInvalid, n, settingsErr(err))
		}
	}
	return nil
}

// checkVersion compares rv ("" = no precondition) with the stored object's
// current resourceVersion. It runs inside the config lock, on the document
// as it is now, so a concurrent writer cannot slip in between.
func (s *store) checkVersion(ctx context.Context, env *Env, r registration, name, rv string) error {
	if rv == "" {
		return nil
	}
	env.noDaemon = true
	defer func() { env.noDaemon = false; env.statusDone = false }()
	objs, err := r.handler.List(ctx, env)
	if err != nil {
		return err
	}
	for _, o := range objs {
		if NormalizeName(o.Metadata.Name) != NormalizeName(name) {
			continue
		}
		o.Kind = r.kind.Name
		if cur := ResourceVersion(o); cur != rv {
			return fmt.Errorf("%w: %s %q is at resourceVersion %s, not %s", ErrConflict, r.kind.Name, name, cur, rv)
		}
		return nil
	}
	return fmt.Errorf("%w: %s %q no longer exists (it was read at resourceVersion %s)", ErrConflict, r.kind.Name, name, rv)
}

// checkAbsent fails with ErrConflict when name already exists.
func (s *store) checkAbsent(ctx context.Context, env *Env, r registration, name string) error {
	env.noDaemon = true
	defer func() { env.noDaemon = false; env.statusDone = false }()
	objs, err := r.handler.List(ctx, env)
	if err != nil {
		return err
	}
	for _, o := range objs {
		if NormalizeName(o.Metadata.Name) == NormalizeName(name) {
			return fmt.Errorf("%w: %s %q already exists", ErrConflict, r.kind.Name, name)
		}
	}
	return nil
}

func (s *store) reload(ctx context.Context, changed bool) {
	if !changed || s.opts.Client == nil || s.opts.NoReload {
		return
	}
	c, cancel := NewEnv(s.opts, nil).ctx(ctx)
	defer cancel()
	_, _ = s.opts.Client.Reload(c)
}

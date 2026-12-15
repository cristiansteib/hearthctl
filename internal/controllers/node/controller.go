package node

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/cristiansteib/hearthctl/internal/jsonc"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/safefs"
)

// Node condition types. Like Kubernetes' Node conditions, True means the
// problem is present (except Ready).
const (
	CondMemoryPressure      = "MemoryPressure"
	CondDiskPressure        = "DiskPressure"
	CondThermalPressure     = "ThermalPressure"
	CondUnderVoltage        = "UnderVoltage"
	CondReadOnlyFilesystem  = "ReadOnlyFilesystem"
	CondRebootRequired      = "RebootRequired"
	CondClockUnsynchronized = "ClockUnsynchronized"

	// ReasonRebooted is the Normal event recorded when the host booted
	// since the last observation.
	ReasonRebooted = "Rebooted"
	// ResolvedSuffix ends the reason of the Normal event recorded when a
	// problem condition clears (DiskPressureResolved).
	ResolvedSuffix = "Resolved"
)

// problemTypes are the node conditions, in display order.
var problemTypes = []string{
	CondMemoryPressure, CondDiskPressure, CondThermalPressure, CondUnderVoltage,
	CondReadOnlyFilesystem, CondRebootRequired, CondClockUnsynchronized,
}

// NodeCondition is one condition of the Node object.
type NodeCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"` // True | False
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// Details is the controller's status details: the Node object's status.
type Details struct {
	Info
	Ready      bool            `json:"ready"`
	Conditions []NodeCondition `json:"conditions"`
	// Problems names the conditions that are True.
	Problems   []string  `json:"problems,omitempty"`
	ObservedAt time.Time `json:"observedAt"`
}

// StableDetails leaves out what moves on every observation, so an idle,
// healthy host does not rewrite status.jsonc each minute.
func (d Details) StableDetails() any {
	return struct {
		Hostname   string          `json:"hostname"`
		Conditions []NodeCondition `json:"conditions"`
	}{d.Hostname, d.Conditions}
}

func init() {
	runtime.Register(runtime.Registration{
		Name: Name, Description: Description, Factory: New,
		// Reading /proc and /sys costs a few KiB: a process of its own
		// would cost ~10 MiB for nothing.
		Process: runtime.ProcessInDaemon,
	})
}

const (
	stateFile   = "state.jsonc"
	stateHeader = "hearthctl node controller state: the last boot and which node conditions were True.\n" +
		"Written by the hearthctl daemon when a condition changes; safe to delete."
)

// state survives restarts so a daemon restart does not repeat the events
// of problems already reported.
type state struct {
	BootTime time.Time       `json:"bootTime"`
	Active   map[string]bool `json:"active"`
}

type controller struct {
	deps runtime.Deps
	obs  observer

	mu   sync.Mutex
	spec Spec
	st   *state
}

// New builds the node controller. No I/O happens here.
func New(deps runtime.Deps) runtime.Controller {
	if deps.Log == nil {
		deps.Log = slog.New(slog.DiscardHandler)
	}
	if deps.Status == nil {
		deps.Status = runtime.NopStatus{}
	}
	return &controller{deps: deps, spec: DefaultSpec(), obs: observer{statfs: unix.Statfs, now: time.Now}}
}

func (c *controller) Name() string        { return Name }
func (c *controller) Description() string { return Description }
func (c *controller) Sources() []runtime.Source {
	return nil
}

func (c *controller) Configure(decode func(any) error) error {
	s := DefaultSpec()
	if err := decode(&s); err != nil {
		return err
	}
	s = s.withDefaults()
	if err := s.Validate(); err != nil {
		return err
	}
	c.mu.Lock()
	c.spec = s
	c.mu.Unlock()
	return nil
}

func (c *controller) ResyncInterval() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.spec.Interval
}

func (c *controller) Reconcile(ctx context.Context, _ runtime.Request) (runtime.Result, error) {
	c.mu.Lock()
	spec := c.spec
	c.mu.Unlock()
	info, err := c.obs.observe(spec.Filesystems)
	if err != nil {
		c.deps.Status.SetCondition(runtime.Condition{Type: runtime.ConditionReady, Status: runtime.ConditionFalse, Reason: "ObserveFailed", Message: err.Error()})
		return runtime.Result{}, fmt.Errorf("observe host: %w", err)
	}
	if c.st == nil {
		c.st = c.loadState()
	}
	conds := evaluate(info, spec, c.st.Active)
	d := Details{Info: info, Ready: true, Conditions: conds, ObservedAt: c.obs.now().UTC()}
	for _, nc := range conds {
		if nc.Status == "True" {
			d.Problems = append(d.Problems, nc.Type)
		}
	}
	c.deps.Status.SetDetails(d)
	c.transitions(info, conds)

	ready := runtime.Condition{Type: runtime.ConditionReady, Status: runtime.ConditionTrue, Reason: "Observed", Message: "host observed"}
	deg := runtime.Condition{Type: runtime.ConditionDegraded, Status: runtime.ConditionFalse, Reason: "Healthy", Message: "no node problems"}
	if len(d.Problems) > 0 {
		var msgs []string
		for _, nc := range conds {
			if nc.Status == "True" {
				msgs = append(msgs, nc.Message)
			}
		}
		deg = runtime.Condition{Type: runtime.ConditionDegraded, Status: runtime.ConditionTrue, Reason: d.Problems[0], Message: strings.Join(msgs, "; ")}
	}
	c.deps.Status.SetCondition(ready)
	c.deps.Status.SetCondition(deg)
	return runtime.Result{}, ctx.Err()
}

// evaluate turns observations into the node conditions.
// Hysteresis: a True condition clears only past these margins, so a value
// hovering at its threshold does not flip (and send messages) every minute.
const (
	memoryClearMargin = 5.0 // points of available memory
	diskClearMargin   = 2.0 // points of used space
	tempClearMargin   = 5.0 // °C
)

// evaluate computes the node conditions; active holds the ones True at the
// previous observation (for hysteresis).
func evaluate(in Info, s Spec, active map[string]bool) []NodeCondition {
	out := make([]NodeCondition, 0, len(problemTypes))
	th := s.Thresholds
	if active[CondMemoryPressure] {
		th.MemoryAvailablePercent += memoryClearMargin
	}
	if active[CondDiskPressure] {
		th.DiskUsedPercent -= diskClearMargin
	}
	if active[CondThermalPressure] {
		th.TemperatureCelsius -= tempClearMargin
	}
	set := func(typ string, on bool, reason, msg string) {
		nc := NodeCondition{Type: typ, Status: "False"}
		if on {
			nc.Status, nc.Reason, nc.Message = "True", reason, msg
		}
		out = append(out, nc)
	}

	avail := 100.0
	if in.Memory.TotalBytes > 0 {
		avail = 100 * float64(in.Memory.AvailableBytes) / float64(in.Memory.TotalBytes)
	}
	set(CondMemoryPressure, avail < th.MemoryAvailablePercent, "LowMemory",
		fmt.Sprintf("only %.0f%% of memory available (threshold %g%%)", avail, s.Thresholds.MemoryAvailablePercent))

	var full []string
	for _, f := range in.Filesystems {
		if f.UsedPercent >= th.DiskUsedPercent {
			full = append(full, fmt.Sprintf("%s is %.0f%% full", f.MountPoint, f.UsedPercent))
		} else if f.InodesPercent >= th.DiskUsedPercent {
			full = append(full, fmt.Sprintf("%s has used %.0f%% of its inodes", f.MountPoint, f.InodesPercent))
		}
	}
	set(CondDiskPressure, len(full) > 0, "DiskFull", strings.Join(full, ", ")+fmt.Sprintf(" (threshold %g%%)", s.Thresholds.DiskUsedPercent))

	var hot []string
	if t := in.TemperatureCelsius; t != nil && *t >= th.TemperatureCelsius {
		hot = append(hot, fmt.Sprintf("%.0f°C (threshold %g°C)", *t, s.Thresholds.TemperatureCelsius))
	}
	if p := in.Power; p != nil && (p.Throttled || p.FrequencyCapped) {
		hot = append(hot, "the firmware is throttling the CPU")
	}
	set(CondThermalPressure, len(hot) > 0, "Hot", strings.Join(hot, "; "))

	uv := in.Power != nil && (in.Power.UnderVoltage || in.Power.UnderVoltageOccurred)
	uvMsg := "under-voltage detected since boot: use a better power supply or cable"
	if in.Power != nil && in.Power.UnderVoltage {
		uvMsg = "under-voltage now: use a better power supply or cable"
	}
	set(CondUnderVoltage, uv, "UnderVoltage", uvMsg)

	var ro []string
	for _, f := range in.Filesystems {
		if f.ReadOnly && f.MountPoint == "/" {
			ro = append(ro, f.MountPoint)
		}
	}
	set(CondReadOnlyFilesystem, len(ro) > 0, "MountedReadOnly",
		"the root filesystem is read-only (often a failing SD card or disk; check dmesg)")

	set(CondRebootRequired, in.RebootRequired, "UpdatesPending", "installed updates need a reboot")

	unsync := in.ClockSynchronized != nil && !*in.ClockSynchronized
	set(CondClockUnsynchronized, unsync, "NoTimeSync", "the system clock is not synchronised (TLS and schedules depend on it)")
	return out
}

// transitions records an event for every condition that changed since the
// last observation (or the last daemon run, through the state file), and a
// Rebooted event when the host booted since.
func (c *controller) transitions(in Info, conds []NodeCondition) {
	if c.st == nil {
		c.st = c.loadState()
	}
	prev := c.st
	next := &state{Active: map[string]bool{}}
	if in.BootTime != nil {
		next.BootTime = *in.BootTime
	}
	for _, nc := range conds {
		on := nc.Status == "True"
		if on {
			next.Active[nc.Type] = true
		}
		switch {
		case on && !prev.Active[nc.Type]:
			c.deps.Status.Event(runtime.EventWarning, nc.Type, nc.Message)
		case !on && prev.Active[nc.Type]:
			c.deps.Status.Event(runtime.EventNormal, nc.Type+ResolvedSuffix, resolvedMessage(nc.Type))
		}
	}
	rebooted := !prev.BootTime.IsZero() && !next.BootTime.IsZero() && !next.BootTime.Equal(prev.BootTime)
	if rebooted {
		c.deps.Status.Event(runtime.EventNormal, ReasonRebooted, "host booted at "+next.BootTime.Local().Format(time.DateTime))
	}
	if rebooted || prev.BootTime.IsZero() != next.BootTime.IsZero() || !maps.Equal(prev.Active, next.Active) {
		c.saveState(next)
	}
	c.st = next
}

func resolvedMessage(typ string) string {
	switch typ {
	case CondMemoryPressure:
		return "memory available again"
	case CondDiskPressure:
		return "filesystems below the threshold again"
	case CondThermalPressure:
		return "temperature back to normal"
	case CondUnderVoltage:
		return "no under-voltage since boot"
	case CondReadOnlyFilesystem:
		return "the root filesystem is writable again"
	case CondRebootRequired:
		return "no reboot pending"
	case CondClockUnsynchronized:
		return "the clock is synchronised"
	}
	return typ + " cleared"
}

func (c *controller) loadState() *state {
	st := &state{Active: map[string]bool{}}
	if c.deps.StateDir == "" {
		return st
	}
	b, err := os.ReadFile(filepath.Join(c.deps.StateDir, stateFile))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.deps.Log.Warn("ignoring unreadable node state", "err", err)
		}
		return st
	}
	if err := jsonc.Unmarshal(b, st); err != nil {
		c.deps.Log.Warn("ignoring unreadable node state", "err", err)
		return &state{Active: map[string]bool{}}
	}
	if st.Active == nil {
		st.Active = map[string]bool{}
	}
	return st
}

func (c *controller) saveState(st *state) {
	if c.deps.StateDir == "" || c.deps.DryRun {
		return
	}
	b, err := jsonc.Marshal(st, stateHeader)
	if err == nil {
		err = safefs.WriteFileAtomic(filepath.Join(c.deps.StateDir, stateFile), b, 0o600, nil)
	}
	if err != nil {
		c.deps.Log.Warn("saving node state failed", "err", err)
	}
}

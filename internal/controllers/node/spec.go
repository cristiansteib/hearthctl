// Package node observes the host itself, like a Kubernetes Node: memory,
// disks, temperature, Raspberry Pi under-voltage and throttling, a read-only
// root filesystem, a pending reboot and clock synchronisation. It reports
// them as conditions on a read-only Node object and records an event when
// one changes, which the notifier can forward. It runs inside the daemon
// (no process of its own): it only reads /proc and /sys.
package node

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

const (
	Name        = "node"
	Description = "Watch this host's health: memory, disks, temperature, power, clock, pending reboot"

	DefaultInterval = time.Minute
	MinInterval     = 10 * time.Second
)

// Spec is the node controller's desired state: what counts as a problem.
type Spec struct {
	Interval time.Duration `yaml:"interval,omitempty" json:"interval,omitempty"`
	// Filesystems to watch, by mount point. Empty: every mounted
	// block-device filesystem (/, /boot/firmware, USB disks, ...).
	Filesystems []string   `yaml:"filesystems,omitempty" json:"filesystems,omitempty"`
	Thresholds  Thresholds `yaml:"thresholds,omitempty" json:"thresholds,omitempty"`
}

// Thresholds turn observations into conditions.
type Thresholds struct {
	// MemoryAvailablePercent: MemoryPressure below this much available memory.
	MemoryAvailablePercent float64 `yaml:"memoryAvailablePercent,omitempty" json:"memoryAvailablePercent,omitempty"`
	// DiskUsedPercent: DiskPressure when a filesystem is fuller (space or inodes).
	DiskUsedPercent float64 `yaml:"diskUsedPercent,omitempty" json:"diskUsedPercent,omitempty"`
	// TemperatureCelsius: ThermalPressure at or above it (also when the
	// firmware throttles or caps the CPU frequency).
	TemperatureCelsius float64 `yaml:"temperatureCelsius,omitempty" json:"temperatureCelsius,omitempty"`
}

// DefaultSpec returns the spec used when fields are omitted.
func DefaultSpec() Spec {
	return Spec{Interval: DefaultInterval, Thresholds: Thresholds{
		MemoryAvailablePercent: 10, DiskUsedPercent: 90, TemperatureCelsius: 80,
	}}
}

// withDefaults fills the zero thresholds.
func (s Spec) withDefaults() Spec {
	d := DefaultSpec()
	if s.Interval == 0 {
		s.Interval = d.Interval
	}
	if s.Thresholds.MemoryAvailablePercent == 0 {
		s.Thresholds.MemoryAvailablePercent = d.Thresholds.MemoryAvailablePercent
	}
	if s.Thresholds.DiskUsedPercent == 0 {
		s.Thresholds.DiskUsedPercent = d.Thresholds.DiskUsedPercent
	}
	if s.Thresholds.TemperatureCelsius == 0 {
		s.Thresholds.TemperatureCelsius = d.Thresholds.TemperatureCelsius
	}
	return s
}

// Validate checks the spec without doing I/O.
func (s Spec) Validate() error {
	var errs []error
	if s.Interval < MinInterval {
		errs = append(errs, fmt.Errorf("interval %s is below the minimum %s", s.Interval, MinInterval))
	}
	pct := func(name string, v float64) {
		if v <= 0 || v >= 100 {
			errs = append(errs, fmt.Errorf("thresholds.%s %g: want a percentage between 0 and 100", name, v))
		}
	}
	pct("memoryAvailablePercent", s.Thresholds.MemoryAvailablePercent)
	pct("diskUsedPercent", s.Thresholds.DiskUsedPercent)
	if t := s.Thresholds.TemperatureCelsius; t < 30 || t > 120 {
		errs = append(errs, fmt.Errorf("thresholds.temperatureCelsius %g: want 30..120", t))
	}
	for _, f := range s.Filesystems {
		if !filepath.IsAbs(f) {
			errs = append(errs, fmt.Errorf("filesystems: %q is not an absolute mount point", f))
		}
	}
	return errors.Join(errs...)
}

// Package procstat samples a process's CPU and memory use from /proc, and
// keeps the peaks. It reads three small files per sample and never blocks.
//
// Memory is the proportional set size (PSS, from smaps_rollup): private
// memory plus an equal share of pages shared with other processes, such as
// the hearthctl binary the daemon and its controllers all map. PSS figures
// add up to what the processes really use together; RSS would count the
// shared binary once per process. Where smaps_rollup cannot be read, RSS is
// used instead.
package procstat

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// clockTicks is USER_HZ, the unit of utime/stime in /proc/<pid>/stat. Linux
// fixes it at 100 on every architecture hearthctl ships for.
const clockTicks = 100

// Stats is one process's resource use. CPU percentages are of one core.
type Stats struct {
	PID             int       `json:"pid"`
	StartedAt       time.Time `json:"startedAt"`
	CPUPercent      float64   `json:"cpuPercent"`
	CPUPeakPercent  float64   `json:"cpuPeakPercent"`
	CPUSeconds      float64   `json:"cpuSeconds"`
	MemoryBytes     uint64    `json:"memoryBytes"`
	MemoryPeakBytes uint64    `json:"memoryPeakBytes"`
	// Restarts counts processes that exited unexpectedly and were replaced.
	Restarts int `json:"restarts"`
}

// Sample is one raw reading.
type Sample struct {
	CPUTicks uint64 // utime + stime
	RSS, HWM uint64 // bytes; HWM is the kernel's peak RSS for the process
	PSS      uint64 // bytes; 0 when smaps_rollup is not readable
}

// Memory is the figure reported: PSS, or RSS when PSS is unknown.
func (s Sample) Memory() uint64 {
	if s.PSS > 0 {
		return s.PSS
	}
	return s.RSS
}

// Read reads /proc/<pid>/stat, status and smaps_rollup.
func Read(proc string, pid int) (Sample, error) {
	var s Sample
	b, err := os.ReadFile(fmt.Sprintf("%s/%d/stat", proc, pid))
	if err != nil {
		return s, err
	}
	// The command name is in parentheses and may contain spaces.
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return s, errors.New("procstat: malformed stat")
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 13 {
		return s, errors.New("procstat: short stat")
	}
	ut, err1 := strconv.ParseUint(f[11], 10, 64)
	st, err2 := strconv.ParseUint(f[12], 10, 64)
	if err := errors.Join(err1, err2); err != nil {
		return s, err
	}
	s.CPUTicks = ut + st
	b, err = os.ReadFile(fmt.Sprintf("%s/%d/status", proc, pid))
	if err != nil {
		return s, err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok || (k != "VmRSS" && k != "VmHWM") {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
		if err != nil {
			continue
		}
		if k == "VmRSS" {
			s.RSS = n * 1024
		} else {
			s.HWM = n * 1024
		}
	}
	if b, err := os.ReadFile(fmt.Sprintf("%s/%d/smaps_rollup", proc, pid)); err == nil {
		s.PSS = kBField(b, "Pss")
	}
	return s, nil
}

// kBField returns the "<name>: <n> kB" line of b in bytes (0 if absent).
func kBField(b []byte, name string) uint64 {
	for line := range strings.SplitSeq(string(b), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || k != name {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
		if err == nil {
			return n * 1024
		}
	}
	return 0
}

// Tracker follows one process at a time (Attach a new one after a restart)
// and keeps the peaks across all of them. Safe for concurrent use.
type Tracker struct {
	Proc string // default /proc
	Now  func() time.Time

	mu sync.Mutex
	// reportedPID, reportedPSS: the last PSS a process reported itself.
	reportedPID int
	reportedPSS uint64
	st          Stats
	attached    bool
	last        Sample
	lastAt      time.Time
	base        float64 // CPU seconds of earlier processes
}

func (t *Tracker) proc() string {
	if t.Proc == "" {
		return "/proc"
	}
	return t.Proc
}

func (t *Tracker) now() time.Time {
	if t.Now == nil {
		return time.Now()
	}
	return t.Now()
}

// Attach starts following pid. restart says it replaces a crashed process.
func (t *Tracker) Attach(pid int, restart bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.attached {
		t.base = t.st.CPUSeconds
	}
	if restart {
		t.st.Restarts++
	}
	t.st.PID, t.st.StartedAt, t.st.CPUPercent, t.st.MemoryBytes = pid, t.now(), 0, 0
	t.attached, t.last, t.lastAt = true, Sample{}, time.Time{}
}

// Detach stops following pid if it is the current process; peaks are kept.
func (t *Tracker) Detach(pid int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.attached && t.st.PID == pid {
		t.base = t.st.CPUSeconds
		t.attached = false
		t.st.PID, t.st.CPUPercent, t.st.MemoryBytes = 0, 0, 0
	}
}

// Sample takes one reading of the attached process.
func (t *Tracker) Sample() error {
	t.mu.Lock()
	pid, attached := t.st.PID, t.attached
	t.mu.Unlock()
	if !attached {
		return nil
	}
	s, err := Read(t.proc(), pid)
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil || !t.attached || t.st.PID != pid {
		return err
	}
	if s.PSS == 0 && t.reportedPID == pid {
		s.PSS = t.reportedPSS // the process's own report (its smaps are not readable)
	}
	if !t.lastAt.IsZero() && s.CPUTicks >= t.last.CPUTicks {
		if dt := now.Sub(t.lastAt).Seconds(); dt > 0 {
			t.st.CPUPercent = float64(s.CPUTicks-t.last.CPUTicks) / clockTicks / dt * 100
			t.st.CPUPeakPercent = max(t.st.CPUPeakPercent, t.st.CPUPercent)
		}
	}
	t.st.CPUSeconds = t.base + float64(s.CPUTicks)/clockTicks
	t.st.MemoryBytes = s.Memory()
	// The kernel keeps the exact RSS peak (VmHWM) but no PSS peak: with
	// PSS the peak is the highest sample.
	peak := s.Memory()
	if s.PSS == 0 {
		peak = max(s.HWM, s.RSS)
	}
	t.st.MemoryPeakBytes = max(t.st.MemoryPeakBytes, peak)
	t.last, t.lastAt = s, now
	return nil
}

// ReportPSS records the PSS a process reported about itself, used when its
// smaps_rollup cannot be read (a process that is not dumpable).
func (t *Tracker) ReportPSS(pid int, pss uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reportedPID, t.reportedPSS = pid, pss
}

// Stats returns a copy of the current figures, or false before any process
// was attached.
func (t *Tracker) Stats() (Stats, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.st, !t.st.StartedAt.IsZero()
}

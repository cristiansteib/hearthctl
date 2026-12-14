package procstat

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func writeProc(t *testing.T, dir string, ticks [2]int, rssKB, hwmKB int) {
	t.Helper()
	p := filepath.Join(dir, "42")
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	stat := "42 (hearth ctl) S 1 42 42 0 -1 4194560 100 0 0 0 " +
		itoa(ticks[0]) + " " + itoa(ticks[1]) + " 0 0 20 0 8 0 100 0 0\n"
	status := "Name:\thearthctl\nVmHWM:\t" + itoa(hwmKB) + " kB\nVmRSS:\t" + itoa(rssKB) + " kB\n"
	if err := os.WriteFile(filepath.Join(p, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "status"), []byte(status), 0o644); err != nil {
		t.Fatal(err)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestTrackerPeaks(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1000, 0)
	tr := &Tracker{Proc: dir, Now: func() time.Time { return now }}
	if _, ok := tr.Stats(); ok {
		t.Fatal("stats before attach")
	}
	tr.Attach(42, false)
	writeProc(t, dir, [2]int{100, 50}, 8000, 9000)
	if err := tr.Sample(); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	writeProc(t, dir, [2]int{150, 60}, 10000, 12000) // +60 ticks in 2s = 30%
	if err := tr.Sample(); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	writeProc(t, dir, [2]int{152, 60}, 7000, 12000) // +2 ticks = 1%
	if err := tr.Sample(); err != nil {
		t.Fatal(err)
	}
	s, _ := tr.Stats()
	if s.CPUPercent != 1 || s.CPUPeakPercent != 30 || s.MemoryBytes != 7000*1024 || s.MemoryPeakBytes != 12000*1024 || s.CPUSeconds != 2.12 {
		t.Fatalf("%+v", s)
	}
	tr.Attach(42, true)
	writeProc(t, dir, [2]int{1, 0}, 5000, 5000)
	if err := tr.Sample(); err != nil {
		t.Fatal(err)
	}
	s, _ = tr.Stats()
	if s.Restarts != 1 || s.CPUPeakPercent != 30 || s.MemoryPeakBytes != 12000*1024 || s.CPUSeconds != 2.13 {
		t.Fatalf("after restart %+v", s)
	}
}

func TestReadSelf(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc")
	}
	s, err := Read("/proc", os.Getpid())
	if err != nil || s.RSS == 0 || s.HWM < s.RSS || s.PSS == 0 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestTrackerPrefersPSS(t *testing.T) {
	dir := t.TempDir()
	tr := &Tracker{Proc: dir}
	tr.Attach(42, false)
	rollup := func(pssKB int) {
		b := "00400000-ffffffff ---p 00000000 00:00 0 [rollup]\nRss: 20000 kB\nPss: " + itoa(pssKB) + " kB\nPss_Anon: 3000 kB\n"
		if err := os.WriteFile(filepath.Join(dir, "42", "smaps_rollup"), []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, pss := range []int{9000, 11000, 8000} {
		writeProc(t, dir, [2]int{1, 1}, 20000, 21000)
		rollup(pss)
		if err := tr.Sample(); err != nil {
			t.Fatal(err)
		}
	}
	// Memory and its peak are PSS (the kernel's RSS peak is not used).
	if s, _ := tr.Stats(); s.MemoryBytes != 8000*1024 || s.MemoryPeakBytes != 11000*1024 {
		t.Fatalf("%+v", s)
	}
}

package node

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/runtime"
)

func write(t *testing.T, root, p, data string) {
	t.Helper()
	f := filepath.Join(root, p)
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeHost writes a Raspberry Pi-like /proc and /sys under a temp dir.
func fakeHost(t *testing.T, availKB int, throttled string, btime int) string {
	root := t.TempDir()
	write(t, root, "/proc/meminfo", "MemTotal:        1000000 kB\nMemFree:  1000 kB\nMemAvailable:   "+itoa(availKB)+" kB\nSwapTotal: 100 kB\nSwapFree: 40 kB\n")
	write(t, root, "/proc/loadavg", "0.52 0.40 0.30 1/123 4567\n")
	write(t, root, "/proc/stat", "cpu  1 2 3\nbtime "+itoa(btime)+"\n")
	write(t, root, "/etc/os-release", "NAME=Debian\nPRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\n")
	write(t, root, "/proc/device-tree/model", "Raspberry Pi 3 Model B Rev 1.2\x00")
	write(t, root, "/proc/1/mountinfo",
		"22 1 179:2 / / ro,relatime shared:1 - ext4 /dev/mmcblk0p2 rw\n"+
			"23 22 179:1 / /boot/firmware rw,relatime shared:2 - vfat /dev/mmcblk0p1 rw\n"+
			"24 22 0:21 / /proc rw - proc proc rw\n"+
			"25 22 179:2 /srv /srv\\040data rw - ext4 /dev/mmcblk0p2 rw\n")
	write(t, root, "/sys/class/thermal/thermal_zone0/temp", "83500\n")
	write(t, root, "/sys/devices/platform/soc/soc:firmware/get_throttled", throttled+"\n")
	write(t, root, "/run/reboot-required", "")
	return root
}

func itoa(n int) string { return strconv.Itoa(n) }

func yamlDecoder(s string) func(any) error {
	return func(v any) error {
		dec := yaml.NewDecoder(strings.NewReader(s))
		dec.KnownFields(true)
		return dec.Decode(v)
	}
}

func fakeStatfs(root string, full map[string]uint64) func(string, *unix.Statfs_t) error {
	return func(p string, st *unix.Statfs_t) error {
		used := uint64(50)
		if v, ok := full["/"+strings.TrimPrefix(strings.TrimPrefix(p, root), "/")]; ok {
			used = v
		}
		*st = unix.Statfs_t{Bsize: 4096, Blocks: 100, Bfree: 100 - used, Bavail: 100 - used, Files: 10, Ffree: 9}
		return nil
	}
}

func TestObserveAndEvaluate(t *testing.T) {
	root := fakeHost(t, 50000, "0x50005", 1700000000)
	o := observer{root: root, statfs: fakeStatfs(root, map[string]uint64{"/": 95}), now: time.Now}
	in, err := o.observe(nil)
	if err != nil {
		t.Fatal(err)
	}
	if in.OS != "Debian GNU/Linux 13 (trixie)" || in.Model != "Raspberry Pi 3 Model B Rev 1.2" || in.Load[0] != 0.52 {
		t.Fatalf("info: %+v", in)
	}
	if len(in.Filesystems) != 2 || in.Filesystems[0].MountPoint != "/" || !in.Filesystems[0].ReadOnly || in.Filesystems[1].MountPoint != "/boot/firmware" {
		t.Fatalf("filesystems (bind mount of the same device and /proc left out): %+v", in.Filesystems)
	}
	if in.Memory.SwapUsedBytes != 60*1024 || in.Memory.UsedPercent != 95 {
		t.Fatalf("memory: %+v", in.Memory)
	}
	if in.TemperatureCelsius == nil || *in.TemperatureCelsius != 83.5 {
		t.Fatalf("temperature: %v", in.TemperatureCelsius)
	}
	if p := in.Power; p == nil || !p.UnderVoltage || !p.Throttled || !p.UnderVoltageOccurred || p.FrequencyCapped {
		t.Fatalf("power: %+v", in.Power)
	}
	conds := evaluate(in, DefaultSpec(), nil)
	var on []string
	for _, c := range conds {
		if c.Status == "True" {
			on = append(on, c.Type)
		}
	}
	want := "MemoryPressure DiskPressure ThermalPressure UnderVoltage ReadOnlyFilesystem RebootRequired"
	if strings.Join(on, " ") != want {
		t.Fatalf("conditions %v, want %s", on, want)
	}

	// Only the filesystems asked for.
	in, _ = o.observe([]string{"/srv data"})
	if len(in.Filesystems) != 1 || in.Filesystems[0].MountPoint != "/srv data" {
		t.Fatalf("explicit filesystems: %+v", in.Filesystems)
	}
}

func TestEventsOnTransitionsOnlyAndAcrossRestarts(t *testing.T) {
	root := fakeHost(t, 500000, "0x0", 1700000000)
	state := t.TempDir()
	run := func(c *controller) []runtime.Event {
		t.Helper()
		ms := runtime.NewMemoryStatus(Name, Description)
		c.deps.Status = ms
		if _, err := c.Reconcile(context.Background(), runtime.Request{Key: runtime.DefaultKey}); err != nil {
			t.Fatal(err)
		}
		return ms.Events()
	}
	newC := func(full uint64) *controller {
		c := New(runtime.Deps{StateDir: state}).(*controller)
		c.obs = observer{root: root, statfs: fakeStatfs(root, map[string]uint64{"/": full}), now: time.Now}
		return c
	}
	reasons := func(evs []runtime.Event) string {
		var r []string
		for i := len(evs) - 1; i >= 0; i-- { // oldest first
			r = append(r, evs[i].Reason)
		}
		return strings.Join(r, " ")
	}

	c := newC(95)
	if got := reasons(run(c)); got != "DiskPressure ThermalPressure ReadOnlyFilesystem RebootRequired" {
		t.Fatalf("first run: %q", got)
	}
	if got := reasons(run(c)); got != "" {
		t.Fatalf("second run repeats events: %q", got)
	}
	// A daemon restart remembers what was reported.
	c = newC(95)
	if got := reasons(run(c)); got != "" {
		t.Fatalf("after restart: %q", got)
	}
	// The disk frees up; then the host reboots.
	c.obs.statfs = fakeStatfs(root, map[string]uint64{"/": 40})
	if got := reasons(run(c)); got != "DiskPressureResolved" {
		t.Fatalf("resolved: %q", got)
	}
	write(t, root, "/proc/stat", "btime 1700009999\n")
	if got := reasons(run(c)); got != "Rebooted" {
		t.Fatalf("reboot: %q", got)
	}
}

func TestSpecValidation(t *testing.T) {
	c := New(runtime.Deps{})
	bad := []string{"interval: 1s", "thresholds: {diskUsedPercent: 120}", "thresholds: {temperatureCelsius: 5}", "filesystems: [relative]"}
	for _, y := range bad {
		if err := c.Configure(yamlDecoder(y)); err == nil {
			t.Errorf("%s: accepted", y)
		}
	}
	if err := c.Configure(yamlDecoder("thresholds: {diskUsedPercent: 80}")); err != nil {
		t.Fatal(err)
	}
	if s := c.(*controller).spec; s.Thresholds.DiskUsedPercent != 80 || s.Thresholds.MemoryAvailablePercent != 10 || s.Interval != time.Minute {
		t.Fatalf("defaults not kept: %+v", s)
	}
}

func TestHysteresis(t *testing.T) {
	s := DefaultSpec()
	disk := func(used float64, active map[string]bool) string {
		in := Info{Memory: Memory{TotalBytes: 100, AvailableBytes: 50}, Filesystems: []Filesystem{{MountPoint: "/", UsedPercent: used}}}
		for _, c := range evaluate(in, s, active) {
			if c.Type == CondDiskPressure {
				return c.Status
			}
		}
		return ""
	}
	on := map[string]bool{CondDiskPressure: true}
	if disk(90, nil) != "True" || disk(89, nil) != "False" {
		t.Fatal("threshold")
	}
	if disk(89, on) != "True" || disk(88.5, on) != "True" || disk(87.9, on) != "False" {
		t.Fatal("a True condition must clear only 2 points below the threshold")
	}
}

package node

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Info is the observed state of the host: the Node object's status (minus
// conditions, which the controller adds).
type Info struct {
	Hostname    string       `json:"hostname"`
	OS          string       `json:"os,omitempty"`
	Kernel      string       `json:"kernel,omitempty"`
	Arch        string       `json:"arch"`
	Model       string       `json:"model,omitempty"`
	CPUs        int          `json:"cpus"`
	BootTime    *time.Time   `json:"bootTime,omitempty"`
	Load        [3]float64   `json:"load"`
	Memory      Memory       `json:"memory"`
	Filesystems []Filesystem `json:"filesystems"`
	// TemperatureCelsius is the hottest thermal zone (nil: none readable).
	TemperatureCelsius *float64 `json:"temperatureCelsius,omitempty"`
	// Power is the Raspberry Pi firmware's throttling report (nil elsewhere).
	Power          *Power `json:"power,omitempty"`
	RebootRequired bool   `json:"rebootRequired"`
	// ClockSynchronized is nil when it cannot be told.
	ClockSynchronized *bool `json:"clockSynchronized,omitempty"`
}

type Memory struct {
	TotalBytes     uint64  `json:"totalBytes"`
	AvailableBytes uint64  `json:"availableBytes"`
	UsedPercent    float64 `json:"usedPercent"`
	SwapTotalBytes uint64  `json:"swapTotalBytes"`
	SwapUsedBytes  uint64  `json:"swapUsedBytes"`
}

type Filesystem struct {
	MountPoint    string  `json:"mountPoint"`
	Device        string  `json:"device"`
	Type          string  `json:"type"`
	TotalBytes    uint64  `json:"totalBytes"`
	FreeBytes     uint64  `json:"freeBytes"` // available to unprivileged users
	UsedPercent   float64 `json:"usedPercent"`
	InodesPercent float64 `json:"inodesUsedPercent"`
	ReadOnly      bool    `json:"readOnly"`
}

// Power decodes the Raspberry Pi get_throttled bits (or the rpi_volt
// hwmon alarm on kernels without it).
type Power struct {
	UnderVoltage         bool `json:"underVoltage"`
	FrequencyCapped      bool `json:"frequencyCapped"`
	Throttled            bool `json:"throttled"`
	UnderVoltageOccurred bool `json:"underVoltageOccurred"` // since boot
	ThrottledOccurred    bool `json:"throttledOccurred"`    // since boot
}

// observer reads the host. root prefixes every path (tests use a fake tree).
type observer struct {
	root   string
	statfs func(path string, st *unix.Statfs_t) error
	now    func() time.Time
}

func (o observer) path(p string) string { return filepath.Join(o.root, p) }

func (o observer) read(p string) (string, error) {
	b, err := os.ReadFile(o.path(p))
	return strings.TrimSpace(string(b)), err
}

func (o observer) exists(p string) bool {
	_, err := os.Stat(o.path(p))
	return err == nil
}

// observe gathers everything; only memory is required (a host without
// /proc/meminfo is not one hearthctl can watch).
func (o observer) observe(wantFS []string) (Info, error) {
	in := Info{Arch: goruntime.GOARCH, CPUs: goruntime.NumCPU(), Filesystems: []Filesystem{}}
	in.Hostname, _ = os.Hostname()
	if v, err := o.read("/etc/os-release"); err == nil {
		in.OS = osRelease(v)
	}
	if v, err := o.read("/proc/sys/kernel/osrelease"); err == nil {
		in.Kernel = v
	}
	if v, err := o.read("/proc/device-tree/model"); err == nil {
		in.Model = strings.TrimRight(v, "\x00")
	}
	if v, err := o.read("/proc/stat"); err == nil {
		in.BootTime = bootTime(v)
	}
	if v, err := o.read("/proc/loadavg"); err == nil {
		f := strings.Fields(v)
		for i := 0; i < 3 && i < len(f); i++ {
			in.Load[i], _ = strconv.ParseFloat(f[i], 64)
		}
	}
	v, err := o.read("/proc/meminfo")
	if err != nil {
		return in, err
	}
	in.Memory = memInfo(v)
	in.Filesystems = o.filesystems(wantFS)
	in.TemperatureCelsius = o.temperature()
	in.Power = o.power()
	in.RebootRequired = o.exists("/run/reboot-required") || o.exists("/var/run/reboot-required")
	in.ClockSynchronized = o.clock()
	return in, nil
}

func osRelease(s string) string {
	for l := range strings.Lines(s) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "PRETTY_NAME="); ok {
			return strings.Trim(v, `"'`)
		}
	}
	return ""
}

func bootTime(stat string) *time.Time {
	for l := range strings.Lines(stat) {
		if v, ok := strings.CutPrefix(l, "btime "); ok {
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				t := time.Unix(n, 0).UTC()
				return &t
			}
		}
	}
	return nil
}

func memInfo(s string) Memory {
	kv := map[string]uint64{}
	for l := range strings.Lines(s) {
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue
		}
		if len(f) > 1 && f[1] == "kB" {
			n *= 1024
		}
		kv[k] = n
	}
	m := Memory{TotalBytes: kv["MemTotal"], AvailableBytes: kv["MemAvailable"], SwapTotalBytes: kv["SwapTotal"]}
	if kv["SwapTotal"] >= kv["SwapFree"] {
		m.SwapUsedBytes = kv["SwapTotal"] - kv["SwapFree"]
	}
	if m.TotalBytes > 0 {
		m.UsedPercent = round1(100 * float64(m.TotalBytes-min(m.AvailableBytes, m.TotalBytes)) / float64(m.TotalBytes))
	}
	return m
}

// realFS are the filesystem types worth watching by default.
var realFS = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "vfat": true,
	"exfat": true, "f2fs": true, "zfs": true, "ntfs": true, "ntfs3": true,
}

type mount struct {
	point, device, fstype string
	ro                    bool
}

// mounts reads PID 1's mount table: the daemon's own is a sandboxed view
// (systemd's ProtectSystem= remounts / read-only for it), PID 1's is the
// host's. Falls back to our own (then read-only cannot be told).
func (o observer) mounts() ([]mount, bool) {
	data, err := os.ReadFile(o.path("/proc/1/mountinfo"))
	host := err == nil
	if err != nil {
		if data, err = os.ReadFile(o.path("/proc/self/mountinfo")); err != nil {
			return nil, false
		}
	}
	var out []mount
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		// id parent maj:min root mountpoint options [optional...] - fstype source superoptions
		pre, post, ok := strings.Cut(sc.Text(), " - ")
		if !ok {
			continue
		}
		a, b := strings.Fields(pre), strings.Fields(post)
		if len(a) < 6 || len(b) < 2 {
			continue
		}
		opts := strings.Split(a[5], ",")
		out = append(out, mount{point: unescape(a[4]), device: unescape(b[1]), fstype: b[0], ro: slices.Contains(opts, "ro")})
	}
	return out, host
}

// unescape undoes mountinfo's octal escapes (\040 for a space).
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func (o observer) filesystems(want []string) []Filesystem {
	ms, host := o.mounts()
	out := []Filesystem{}
	seen := map[string]bool{}
	for _, m := range ms {
		if len(want) > 0 {
			if !slices.Contains(want, m.point) {
				continue
			}
		} else if !realFS[m.fstype] || !strings.HasPrefix(m.device, "/dev/") || seen[m.device] {
			continue // pseudo filesystems, and a device mounted twice (bind mounts)
		}
		seen[m.device] = true
		var st unix.Statfs_t
		if err := o.statfs(o.path(m.point), &st); err != nil {
			continue
		}
		bs := uint64(st.Bsize)
		f := Filesystem{
			MountPoint: m.point, Device: m.device, Type: m.fstype,
			TotalBytes: st.Blocks * bs, FreeBytes: st.Bavail * bs, ReadOnly: host && m.ro,
		}
		// Used as df shows it: of the space usable by non-root users.
		if used, usable := st.Blocks-st.Bfree, st.Blocks-st.Bfree+st.Bavail; usable > 0 {
			f.UsedPercent = round1(100 * float64(used) / float64(usable))
		}
		if st.Files > 0 {
			f.InodesPercent = round1(100 * float64(st.Files-st.Ffree) / float64(st.Files))
		}
		out = append(out, f)
	}
	return out
}

func (o observer) temperature() *float64 {
	zones, _ := filepath.Glob(o.path("/sys/class/thermal/thermal_zone*/temp"))
	var best *float64
	for _, z := range zones {
		b, err := os.ReadFile(z)
		if err != nil {
			continue
		}
		n, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
		if err != nil || n <= 0 {
			continue
		}
		c := round1(n / 1000)
		if best == nil || c > *best {
			best = &c
		}
	}
	return best
}

// power reads the Pi firmware's get_throttled (Raspberry Pi kernels), else
// the rpi_volt hwmon under-voltage alarm (mainline kernels).
func (o observer) power() *Power {
	if v, err := o.read("/sys/devices/platform/soc/soc:firmware/get_throttled"); err == nil {
		if n, err := strconv.ParseUint(strings.TrimPrefix(v, "0x"), 16, 32); err == nil {
			return &Power{
				UnderVoltage: n&1 != 0, FrequencyCapped: n&2 != 0, Throttled: n&4 != 0,
				UnderVoltageOccurred: n&(1<<16) != 0, ThrottledOccurred: n&(1<<18) != 0,
			}
		}
	}
	hw, _ := filepath.Glob(o.path("/sys/class/hwmon/hwmon*/name"))
	for _, n := range hw {
		b, err := os.ReadFile(n)
		if err != nil || strings.TrimSpace(string(b)) != "rpi_volt" {
			continue
		}
		a, err := os.ReadFile(filepath.Join(filepath.Dir(n), "in0_lcrit_alarm"))
		if err != nil {
			return nil
		}
		uv := strings.TrimSpace(string(a)) == "1"
		return &Power{UnderVoltage: uv, UnderVoltageOccurred: uv}
	}
	return nil
}

// clock: systemd-timesyncd marks a synchronised clock with a file; else ask
// the kernel (adjtimex, refused under systemd's ProtectClock=).
func (o observer) clock() *bool {
	if o.exists("/run/systemd/timesync/synchronized") {
		t := true
		return &t
	}
	var tx unix.Timex
	state, err := unix.Adjtimex(&tx)
	if err != nil || o.root != "" {
		if o.exists("/run/systemd/timesync") {
			f := false // timesyncd runs but has not synchronised yet
			return &f
		}
		return nil
	}
	ok := state != unix.TIME_ERROR
	return &ok
}

func round1(f float64) float64 { return float64(int64(f*10+0.5)) / 10 }

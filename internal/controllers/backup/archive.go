package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"
	"golang.org/x/sys/unix"
)

// archiveStats describes one archive.
type archiveStats struct {
	Files   int      // regular files written
	Bytes   int64    // their size before compression
	Skipped []string // paths that could not be read (permission, vanished)
}

// writeArchive streams paths as tar, gzip-compressed and age-encrypted to
// the recipients, into w. Unreadable files are skipped and reported, not
// fatal; a missing top-level path is an error.
func writeArchive(ctx context.Context, w io.Writer, paths, exclude []string, rcpts []age.Recipient) (archiveStats, error) {
	var st archiveStats
	enc, err := age.Encrypt(w, rcpts...)
	if err != nil {
		return st, fmt.Errorf("encrypt: %w", err)
	}
	gz, err := gzip.NewWriterLevel(enc, gzip.DefaultCompression)
	if err != nil {
		return st, err
	}
	tw := tar.NewWriter(gz)
	buf := make([]byte, 64<<10)

	for _, root := range paths {
		if _, err := os.Lstat(root); err != nil {
			return st, fmt.Errorf("path %s: %w", root, err)
		}
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				st.Skipped = append(st.Skipped, p)
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if excluded(p, exclude) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			return addEntry(tw, p, d, buf, &st)
		})
		if err != nil {
			return st, err
		}
	}
	if err := tw.Close(); err != nil {
		return st, err
	}
	if err := gz.Close(); err != nil {
		return st, err
	}
	return st, enc.Close()
}

func excluded(p string, patterns []string) bool {
	base := path.Base(p)
	for _, pat := range patterns {
		if ok, _ := path.Match(pat, p); ok {
			return true
		}
		if ok, _ := path.Match(pat, base); ok {
			return true
		}
	}
	return false
}

// addEntry writes one file, directory or symlink. Sockets, devices and
// FIFOs are left out (they cannot be restored meaningfully).
func addEntry(tw *tar.Writer, p string, d fs.DirEntry, buf []byte, st *archiveStats) error {
	info, err := d.Info()
	if err != nil {
		st.Skipped = append(st.Skipped, p)
		return nil
	}
	mode := info.Mode()
	if !mode.IsRegular() && !mode.IsDir() && mode&fs.ModeSymlink == 0 {
		return nil
	}
	link := ""
	if mode&fs.ModeSymlink != 0 {
		if link, err = os.Readlink(p); err != nil {
			st.Skipped = append(st.Skipped, p)
			return nil
		}
	}
	var f *os.File
	if mode.IsRegular() {
		// Open before writing the header: an unreadable file is skipped
		// without leaving a broken entry behind.
		if f, err = os.Open(p); err != nil {
			st.Skipped = append(st.Skipped, p)
			return nil
		}
		defer f.Close()
	}
	h, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	h.Name = strings.TrimPrefix(filepath.ToSlash(p), "/")
	if mode.IsDir() {
		h.Name += "/"
	}
	h.Format = tar.FormatPAX
	h.Uname, h.Gname = "", "" // numeric ids only: restore maps them back
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	if f == nil {
		return nil
	}
	// A file that grows while it is read is cut at its size in the header;
	// one that shrinks is padded with zeros, keeping the archive valid.
	n, err := io.CopyBuffer(tw, io.LimitReader(f, h.Size), buf)
	if err != nil {
		return fmt.Errorf("read %s: %w", p, err)
	}
	if n < h.Size {
		if _, err := io.CopyN(tw, zeros{}, h.Size-n); err != nil {
			return err
		}
	}
	st.Files++
	st.Bytes += h.Size
	return nil
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// ---- snapshot names and retention ----

const (
	snapshotExt  = ".tar.gz.age"
	snapshotTime = "20060102T150405Z"
)

// snapshotName is <backup>-<UTC time>.tar.gz.age.
func snapshotName(backup string, t time.Time) string {
	return backup + "-" + t.UTC().Format(snapshotTime) + snapshotExt
}

// parseSnapshot returns the time of a snapshot of backup, or false for any
// other name (retention never touches those).
func parseSnapshot(backup, name string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(name, backup+"-")
	if !ok {
		return time.Time{}, false
	}
	ts, ok := strings.CutSuffix(rest, snapshotExt)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(snapshotTime, ts)
	return t, err == nil
}

type snapshot struct {
	Name string
	Time time.Time
	Size int64
}

// snapshotsOf filters a destination listing down to backup's snapshots,
// newest first.
func snapshotsOf(backup string, objs []Object) []snapshot {
	var out []snapshot
	for _, o := range objs {
		if t, ok := parseSnapshot(backup, o.Name); ok {
			out = append(out, snapshot{Name: o.Name, Time: t, Size: o.Size})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out
}

// expired returns the snapshots retention removes (snaps newest first).
func expired(snaps []snapshot, r Retention) []snapshot {
	if r == (Retention{}) || len(snaps) == 0 {
		return nil
	}
	keep := make([]bool, len(snaps))
	keep[0] = true // the newest, always
	for i := 0; i < r.KeepLast && i < len(snaps); i++ {
		keep[i] = true
	}
	bucket := func(n int, key func(time.Time) string) {
		last := ""
		for i := 0; i < len(snaps) && n > 0; i++ {
			k := key(snaps[i].Time.Local())
			if k != last {
				keep[i] = true
				last = k
				n--
			}
		}
	}
	bucket(r.KeepDaily, func(t time.Time) string { return t.Format(time.DateOnly) })
	bucket(r.KeepWeekly, func(t time.Time) string {
		y, w := t.ISOWeek()
		return strconv.Itoa(y) + "-" + strconv.Itoa(w)
	})
	bucket(r.KeepMonthly, func(t time.Time) string { return t.Format("2006-01") })
	var out []snapshot
	for i, s := range snaps {
		if !keep[i] {
			out = append(out, s)
		}
	}
	return out
}

// lowerPriority makes this process yield CPU and disk to everything else:
// nice 10 and the lowest best-effort I/O priority, for every thread (new
// threads inherit it from the one that creates them).
func lowerPriority() {
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return
	}
	const ioprioWhoProcess, ioprioClassBE = 1, 2
	prio := ioprioClassBE<<13 | 7
	for _, t := range tasks {
		tid, err := strconv.Atoi(t.Name())
		if err != nil {
			continue
		}
		_ = unix.Setpriority(unix.PRIO_PROCESS, tid, 10)
		_, _, _ = unix.Syscall(unix.SYS_IOPRIO_SET, ioprioWhoProcess, uintptr(tid), uintptr(prio))
	}
}

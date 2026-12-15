package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	execpkg "os/exec"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// Controller isolation. Controller processes run as the daemon's user, so
// without more they could open what the daemon can: the data key that
// systemd hands the service ($CREDENTIALS_DIRECTORY) and the encrypted
// secrets. Each controller process therefore starts in a user and mount
// namespace of its own (unprivileged: the namespace's root is the daemon's
// user, nothing more), covers those directories with an empty read-only
// tmpfs, drops its capabilities and re-executes itself. From then on it can
// neither see the files nor undo the mount, and, not dumpable, its daemon is
// out of reach too: it only gets the secrets its spec names, from the daemon.

const (
	sandboxHideFlag = "sandbox-hide" // a directory to hide (repeatable)
	sandboxedFlag   = "sandboxed"    // set on the re-executed, capability-free process
)

// sandboxAttr makes a child start in new user and mount namespaces where
// it is root of nothing but itself.
func sandboxAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Cloneflags:                 syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
	}
}

// spawnMu serializes starting sandboxed processes (dumpable is process-wide).
var spawnMu sync.Mutex

// startSandboxed starts cmd (built with sandboxAttr). The daemon is not
// dumpable, and a forked child stays so until it executes: then its parent
// may not write the child's uid_map, and the start fails. So the daemon is
// dumpable for the few milliseconds of the start. That reopens nothing: the
// only other processes of its user are controllers, each in its own user
// namespace, which may not trace a process of the parent namespace; other
// users never could.
func startSandboxed(cmd *execpkg.Cmd) error {
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Cloneflags&syscall.CLONE_NEWUSER == 0 {
		return cmd.Start()
	}
	spawnMu.Lock()
	defer spawnMu.Unlock()
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 1, 0, 0, 0); err != nil {
		return err
	}
	defer func() { _ = unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }()
	return cmd.Start()
}

// enterSandbox runs first in a controller process started with
// sandboxAttr: it hides dirs and re-executes itself without capabilities.
// It returns only on error.
func enterSandbox(hide []string) error {
	if os.Getuid() != 0 {
		return errors.New("not started in a user namespace")
	}
	// Bounding-set drops and exec act on this thread's credentials.
	goruntime.LockOSThread()
	// Our mounts must not reach the parent namespace (it is private to us
	// already; this makes sure).
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make mounts private: %w", err)
	}
	for _, d := range hide {
		if err := unix.Mount("hearthctl-hidden", d, "tmpfs",
			unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "size=4k,mode=0"); err != nil {
			return fmt.Errorf("hide %s: %w", d, err)
		}
	}
	for c := 0; c <= 63; c++ {
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, uintptr(c), 0, 0, 0); err != nil && !errors.Is(err, unix.EINVAL) {
			return fmt.Errorf("drop capability %d: %w", c, err)
		}
	}
	args := slices.DeleteFunc(slices.Clone(os.Args), func(a string) bool { return strings.HasPrefix(a, "--"+sandboxHideFlag+"=") })
	args = append(args, "--"+sandboxedFlag+"="+strings.Join(hide, ":"))
	return unix.Exec("/proc/self/exe", args, os.Environ())
}

// checkSandboxed verifies, in the re-executed process, that it holds no
// capabilities and that the hidden directories are empty and unreadable.
// A controller that is not isolated as intended does not run.
func checkSandboxed(hidden []string) error {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), ":")
		if (k == "CapEff" || k == "CapPrm" || k == "CapBnd") && strings.Trim(strings.TrimSpace(v), "0") != "" {
			return fmt.Errorf("sandbox: still holds capabilities (%s %s)", k, strings.TrimSpace(v))
		}
	}
	for _, d := range hidden {
		if es, err := os.ReadDir(d); err == nil && len(es) > 0 {
			return fmt.Errorf("sandbox: %s is still visible", d)
		}
	}
	return nil
}

package cli

import "golang.org/x/sys/unix"

// noDump marks the process not dumpable: other processes of the same user
// (another controller, a compromised one) can no longer ptrace it or read
// its memory and environment through /proc, and it writes no core dumps.
// The daemon holds the data key in memory; controllers hold their secrets.
func noDump() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }

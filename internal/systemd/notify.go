// Package systemd implements the bits of the sd_notify protocol hearthctl
// needs (READY=1, STATUS=, WATCHDOG=1, STOPPING=1) without libsystemd.
package systemd

import (
	"net"
	"os"
	"strconv"
	"time"
)

// Notify sends state (newline-separated KEY=VALUE pairs) to $NOTIFY_SOCKET.
// It returns (false, nil) when not running under a notify-aware supervisor.
func Notify(state string) (sent bool, err error) {
	sock := os.Getenv("NOTIFY_SOCKET")
	if sock == "" {
		return false, nil
	}
	// A leading '@' denotes a Linux abstract socket; Go's net package maps it
	// to the leading NUL byte itself, so the name is passed through unchanged.
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(state)); err != nil {
		return false, err
	}
	return true, nil
}

// WatchdogInterval returns the watchdog timeout from $WATCHDOG_USEC (the full
// timeout; ping at least twice per period). ok is false when the watchdog is
// not enabled for this process (unset, invalid, or $WATCHDOG_PID is another pid).
func WatchdogInterval() (time.Duration, bool) {
	usec, err := strconv.ParseInt(os.Getenv("WATCHDOG_USEC"), 10, 64)
	if err != nil || usec <= 0 {
		return 0, false
	}
	if p := os.Getenv("WATCHDOG_PID"); p != "" {
		pid, err := strconv.Atoi(p)
		if err != nil || pid != os.Getpid() {
			return 0, false
		}
	}
	return time.Duration(usec) * time.Microsecond, true
}

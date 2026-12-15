package runtime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestMain doubles as the controller host: the process tests re-execute the
// test binary with HEARTHCTL_TEST_HOST=1.
func TestMain(m *testing.M) {
	if os.Getenv("HEARTHCTL_TEST_HOST") == "1" {
		if err := ServeHost(context.Background(), HostOptions{In: os.Stdin, Out: os.Stdout, Log: os.Stderr}); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func testSpawn(string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "HEARTHCTL_TEST_HOST=1")
	cmd.Stderr = os.Stderr
	return cmd
}

func hasEvent(e *testEnv, reason string) bool {
	for _, ev := range e.m.Events(fakeName, 0) {
		if ev.Reason == reason {
			return true
		}
	}
	return false
}

func TestProcessIsolation(t *testing.T) {
	e := startManagerOpts(t, fakeCfg(true, "{value: a}"), nil, testSpawn)
	eventually(t, "Ready in a child", func() bool {
		s := e.status(t)
		return s.Phase == PhaseReady && string(s.Details) == `{"value":"a"}`
	})
	s := e.status(t)
	if s.Process == nil || s.Process.PID == os.Getpid() || s.Process.PID <= 0 {
		t.Fatalf("process %+v", s.Process)
	}
	pid := s.Process.PID
	if _, err := os.Stat("/proc/self/stat"); err == nil {
		eventually(t, "memory sampled", func() bool {
			p := e.status(t).Process
			return p != nil && p.MemoryBytes > 0 && p.MemoryPeakBytes >= p.MemoryBytes
		})
		eventually(t, "daemon sampled", func() bool { return e.m.Health().Process != nil })
		if h := e.m.Health(); h.Process.PID != os.Getpid() {
			t.Fatalf("daemon process %+v", h.Process)
		}
	}

	// A spec change is applied in the same process.
	writeCfg(t, e.paths.Config, fakeCfg(true, "{value: b}"))
	if err := e.m.Reload(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "value b", func() bool { return string(e.status(t).Details) == `{"value":"b"}` })
	if got := e.status(t).Process.PID; got != pid {
		t.Fatalf("spec change restarted the process: %d -> %d", pid, got)
	}

	// A crash is contained, reported, and the next spec runs in a new process.
	writeCfg(t, e.paths.Config, fakeCfg(true, "{value: c, exit: true}"))
	_ = e.m.Reload()
	eventually(t, "ProcessExited", func() bool { return hasEvent(e, "ProcessExited") })
	eventually(t, "failure recorded", func() bool { return e.status(t).ConsecutiveFailures > 0 })
	writeCfg(t, e.paths.Config, fakeCfg(true, "{value: d}"))
	_ = e.m.Reload()
	eventually(t, "Ready again", func() bool {
		s := e.status(t)
		return s.Phase == PhaseReady && string(s.Details) == `{"value":"d"}`
	})
	s = e.status(t)
	if s.Process.PID == pid || s.Process.Restarts < 1 {
		t.Fatalf("after crash %+v", s.Process)
	}
}

func TestProcessRestartsRightAfterACrash(t *testing.T) {
	e := startManagerOpts(t, fakeCfg(true, "{value: a}"), nil, testSpawn)
	eventually(t, "Ready", func() bool { return e.status(t).Phase == PhaseReady })
	pid := e.status(t).Process.PID
	p, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Kill()
	eventually(t, "new process without waiting for resync", func() bool {
		s := e.status(t)
		return s.Process != nil && s.Process.PID != pid && s.Process.PID != 0 && s.Process.Restarts == 1
	})
}

func TestProcessRetryAfterCrossesBoundary(t *testing.T) {
	e := startManagerOpts(t, fakeCfg(true, "{fail: true, retryMs: 1500}"), nil, testSpawn)
	eventually(t, "failed", func() bool { return e.status(t).ConsecutiveFailures > 0 })
	s := e.status(t)
	if d := s.NextReconcileTime.Sub(*s.LastReconcileTime); d < 1400*time.Millisecond {
		t.Fatalf("retry in %v, want >= 1.5s hint", d)
	}
	if !strings.Contains(s.LastError, "rate limited") {
		t.Fatalf("error %q", s.LastError)
	}
}

func TestProcessKilledWhenItIgnoresCancel(t *testing.T) {
	e := startManagerOpts(t, fakeCfg(false, "{hang: true}"), nil, testSpawn)
	e.m.tun.reconcileTimeout = 200 * time.Millisecond
	e.m.tun.processGrace = 200 * time.Millisecond
	writeCfg(t, e.paths.Config, fakeCfg(true, "{hang: true}"))
	_ = e.m.Reload()
	eventually(t, "ProcessKilled", func() bool { return hasEvent(e, "ProcessKilled") })
}

func TestReplyErrorKinds(t *testing.T) {
	if !errors.Is(replyError(wireMsg{Err: "x", ErrKind: "canceled"}), context.Canceled) {
		t.Error("canceled lost")
	}
	if !errors.Is(replyError(wireMsg{Err: "x", ErrKind: "deadline"}), context.DeadlineExceeded) {
		t.Error("deadline lost")
	}
	if replyError(wireMsg{}) != nil {
		t.Error("no error expected")
	}
}

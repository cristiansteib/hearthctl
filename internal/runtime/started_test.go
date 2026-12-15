package runtime

import (
	"testing"
	"time"
)

func TestStartedMessage(t *testing.T) {
	now := time.Date(2026, 12, 15, 18, 0, 0, 0, time.Local)
	if got := startedMessage("v1.2.3", time.Time{}, now); got != "hearthctl v1.2.3 started" {
		t.Fatal(got)
	}
	if got := startedMessage("v1.2.3", now.Add(-30*time.Second), now); got != "hearthctl v1.2.3 started" {
		t.Fatal("a quick restart is not downtime:", got)
	}
	if got := startedMessage("", now.Add(-125*time.Minute), now); got != "hearthctl dev started (down about 2h5m0s, since 2026-12-15 15:55)" {
		t.Fatal(got)
	}
}

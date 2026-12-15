package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/controllers/bot"
	"github.com/cristiansteib/hearthctl/internal/update"
)

func TestJoinCode(t *testing.T) {
	c := joinCode(-1005550001, []int64{42, 7})
	j, err := parseJoinCode(c)
	if err != nil || j.Chat != -1005550001 || len(j.Users) != 2 || j.Users[0] != 42 {
		t.Fatalf("%q -> %+v %v", c, j, err)
	}
	for _, bad := range []string{"", "hj1.", "hj1.e30", joinCode(5, []int64{1}), joinCode(-5, nil), joinCode(-5, []int64{-1}), strings.TrimPrefix(c, "hj1.")} {
		if _, err := parseJoinCode(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestRebootRequest(t *testing.T) {
	state := t.TempDir()
	t.Setenv("HEARTHCTL_STATE_DIR", state)
	old, oldNow, oldOwner := geteuid, rebootNow, selfUpdateRequestOwner
	t.Cleanup(func() { geteuid, rebootNow, selfUpdateRequestOwner = old, oldNow, oldOwner })
	geteuid = func() int { return 0 }
	selfUpdateRequestOwner = func() int { return os.Getuid() }
	reboots := 0
	rebootNow = func() error { reboots++; return nil }
	dir := update.Dir(filepath.Join(state, bot.RebootDir))

	if r := exec(t, "", "reboot-request"); r.code != 0 || reboots != 0 || !strings.Contains(r.out, "no reboot request") {
		t.Fatalf("no request: %+v", r)
	}
	_ = dir.WriteRequest(update.Request{Version: "reboot", RequestedAt: time.Now().Add(-10 * time.Minute)})
	if r := exec(t, "", "reboot-request"); r.code != 0 || reboots != 0 || !strings.Contains(r.out, "not fresh") {
		t.Fatalf("stale: %+v", r)
	}
	_ = dir.WriteRequest(update.Request{Version: "reboot", RequestedAt: time.Now()})
	if r := exec(t, "", "reboot-request"); r.code != 0 || reboots != 1 {
		t.Fatalf("fresh: %+v reboots %d", r, reboots)
	}
	if _, err := dir.ReadRequest(); err == nil {
		t.Fatal("request not consumed")
	}
	geteuid = func() int { return 1000 }
	if r := exec(t, "", "reboot-request"); r.code == 0 {
		t.Fatal("ran without root")
	}
}

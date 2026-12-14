package runtime

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

type volatileDetails struct {
	N  int       `json:"n"`
	At time.Time `json:"at"`
}

func (v volatileDetails) StableDetails() any { v.At = time.Time{}; return v }

func TestStatusBookSkipsVolatileWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.jsonc")
	b := newStatusBook(path, slog.New(slog.DiscardHandler))
	c := b.core("x", "test")
	c.setRuntime(true, true, false)
	now := time.Now()
	step := func(n int, final bool) bool {
		t.Helper()
		now = now.Add(time.Minute)
		c.SetDetails(volatileDetails{N: n, At: now})
		c.recordSuccess(now.Add(5 * time.Minute))
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		if err := b.flush(final); err != nil {
			t.Fatal(err)
		}
		_, err := os.Stat(path)
		return err == nil
	}
	if !step(1, false) {
		t.Fatal("first flush did not write")
	}
	if step(1, false) {
		t.Fatal("only timestamps changed, but status.jsonc was rewritten")
	}
	if !step(2, false) {
		t.Fatal("details changed, but status.jsonc was not rewritten")
	}
	if !step(2, true) {
		t.Fatal("final flush must write changed timestamps")
	}
}

func TestEventRingWraps(t *testing.T) {
	r := newEventRing(3)
	for i := range 5 {
		r.add(Event{Message: strconv.Itoa(i)})
	}
	all := r.all()
	if len(all) != 3 || all[0].Message != "2" || all[2].Message != "4" {
		t.Fatalf("all = %+v", all)
	}
	if l := r.list("", 2); len(l) != 2 || l[0].Message != "4" || l[1].Message != "3" {
		t.Fatalf("list = %+v", l)
	}
	r.load(all)
	r.add(Event{Message: "5"})
	if all := r.all(); all[0].Message != "3" || all[2].Message != "5" {
		t.Fatalf("after load: %+v", all)
	}
}

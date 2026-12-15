package tui

import (
	"context"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/resources"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

var update = flag.Bool("update", false, "rewrite testdata/*.golden")

var testNow = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

// newTest builds a model on the fake store with ticks disabled and the editor
// run synchronously.
func newTest(t *testing.T, w, h int) (*Model, *fakeStore, *fakeClient) {
	t.Helper()
	fs := newFakeStore()
	fc := &fakeClient{started: testNow.Add(-3 * time.Hour)}
	m := New(context.Background(), Options{Store: fs, Client: fc, Version: "v0.1.0", Host: "raspberrypi"})
	m.now = func() time.Time { return testNow }
	m.after = func(time.Duration, tea.Msg) tea.Cmd { return nil }
	m.runEditor = func(path string, done func(error) tea.Msg) tea.Cmd {
		return func() tea.Msg { return done(exec.Command(os.Getenv("EDITOR"), path).Run()) }
	}
	m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	drive(t, m, m.Init())
	return m, fs, fc
}

// drive runs cmd and feeds our own messages back until nothing is left.
func drive(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			drive(t, m, c)
		}
	case bootMsg, listMsg, headerMsg, docMsg, actionMsg, editReadyMsg, editorDoneMsg, editAppliedMsg, authInfoMsg, authVerifyMsg:
		_, next := m.Update(msg)
		drive(t, m, next)
	}
}

func press(t *testing.T, m *Model, keys ...string) {
	t.Helper()
	for _, k := range keys {
		var msg tea.KeyMsg
		switch k {
		case "enter":
			msg = tea.KeyMsg{Type: tea.KeyEnter}
		case "esc":
			msg = tea.KeyMsg{Type: tea.KeyEsc}
		case "tab":
			msg = tea.KeyMsg{Type: tea.KeyTab}
		case "down":
			msg = tea.KeyMsg{Type: tea.KeyDown}
		case "ctrl+d":
			msg = tea.KeyMsg{Type: tea.KeyCtrlD}
		case "backspace":
			msg = tea.KeyMsg{Type: tea.KeyBackspace}
		default:
			msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		}
		_, cmd := m.Update(msg)
		drive(t, m, cmd)
	}
}

func typeText(t *testing.T, m *Model, s string) {
	t.Helper()
	for _, r := range s {
		press(t, m, string(r))
	}
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)

func plain(m *Model) string { return ansi.ReplaceAllString(m.View(), "") }

// checkFrame asserts the screen is exactly w x h cells at most.
func checkFrame(t *testing.T, m *Model) string {
	t.Helper()
	v := plain(m)
	lines := strings.Split(v, "\n")
	if len(lines) != m.h {
		t.Errorf("%d lines, want %d", len(lines), m.h)
	}
	for i, l := range lines {
		if w := width(l); w > m.w {
			t.Errorf("line %d is %d wide (max %d): %q", i, w, m.w, l)
		}
	}
	return v
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", name+".golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run go test -update)", err)
	}
	if string(want) != got {
		t.Errorf("%s differs (run go test -update to accept):\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func recRows(t *testing.T) ([]resources.Column, []row) {
	fs := newFakeStore()
	k, _ := fs.Kind("rec")
	objs, _ := fs.List(context.Background(), "rec")
	return k.Columns, buildRows(k.Columns, objs)
}

func TestFitColumns(t *testing.T) {
	cols, rows := recRows(t)
	for _, tc := range []struct {
		width   int
		hidden  int
		visible []string
	}{
		{160, 0, []string{"Name", "Type", "Zone", "Current", "In sync", "Age"}},
		{60, 2, []string{"Name", "Type", "Zone", "In sync"}},
		{40, 3, []string{"Name", "Type", "In sync"}},
		{30, 4, []string{"Name", "In sync"}},
	} {
		l := fitColumns(cols, rows, tc.width)
		var names []string
		for _, j := range l.idx {
			names = append(names, cols[j].Name)
		}
		if strings.Join(names, ",") != strings.Join(tc.visible, ",") || l.hidden != tc.hidden {
			t.Errorf("width %d: visible %v hidden %d, want %v hidden %d", tc.width, names, l.hidden, tc.visible, tc.hidden)
		}
		if l.total() > tc.width {
			t.Errorf("width %d: total %d overflows", tc.width, l.total())
		}
	}
	// Age is right-aligned (numeric), Name is not.
	l := fitColumns(cols, rows, 160)
	if !l.right[5] || l.right[0] {
		t.Errorf("alignment %v", l.right)
	}
	// 100 cells fits everything for these rows.
	if l := fitColumns(cols, rows, 100); l.hidden != 0 || l.total() > 100 {
		t.Errorf("100: hidden %d total %d", l.hidden, l.total())
	}
}

func TestTruncateWideRunes(t *testing.T) {
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{
		{"hello", 10, "hello"},
		{"hello world", 6, "hello…"},
		{"日本語テキスト", 7, "日本語…"},
		{"日本語", 6, "日本語"},
		{"日本語", 5, "日本…"},
		{"x", 0, ""},
	} {
		got := truncate(tc.in, tc.n)
		if got != tc.want || width(got) > max(tc.n, 0) {
			t.Errorf("truncate(%q,%d) = %q (w %d), want %q", tc.in, tc.n, got, width(got), tc.want)
		}
	}
	if c := cell("日本語テキスト", 8, false); width(c) != 8 {
		t.Errorf("cell width %d", width(c))
	}
	if c := cell("3h", 5, true); c != "   3h" {
		t.Errorf("right cell %q", c)
	}
}

func TestDefaultKindAndTitle(t *testing.T) {
	m, _, _ := newTest(t, 120, 30)
	if m.kind.Name != resources.KindDNSRecord {
		t.Fatalf("default kind %s, want DNSRecord (ddns enabled)", m.kind.Name)
	}
	v := checkFrame(t, m)
	if !strings.Contains(v, "DNSRecords(all)[3]") || strings.Contains(v, "[3] …") {
		t.Errorf("title:\n%s", v)
	}
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 20})
	if v := checkFrame(t, m); !strings.Contains(v, "DNSRecords(all)[3] …") {
		t.Errorf("narrow title should mark hidden columns:\n%s", v)
	}
}

func TestDefaultKindControllersWhenDDNSOff(t *testing.T) {
	fs := newFakeStore()
	fs.objs[resources.KindController][0].Spec = node("enabled: false\n")
	m := New(context.Background(), Options{Store: fs, Client: &fakeClient{err: &api.Error{Code: api.CodeUnavailable, Message: "daemon not running"}}, Host: "h"})
	m.after = func(time.Duration, tea.Msg) tea.Cmd { return nil }
	drive(t, m, m.Init())
	if m.kind.Name != resources.KindController {
		t.Fatalf("kind %s", m.kind.Name)
	}
	if v := plain(m); !strings.Contains(v, "Daemon:      down") || !strings.Contains(v, "ddns") {
		t.Errorf("daemon down view:\n%s", v)
	}
}

func TestSelectionKeptAcrossRefresh(t *testing.T) {
	m, fs, _ := newTest(t, 120, 30)
	press(t, m, "j")
	if m.selName != "nas.home.example.com" {
		t.Fatalf("selected %q", m.selName)
	}
	fs.objs[resources.KindDNSRecord] = append([]resources.Object{{Kind: resources.KindDNSRecord, Metadata: resources.Metadata{Name: "aaa.example.com"}}}, fs.objs[resources.KindDNSRecord]...)
	drive(t, m, m.listCmd())
	if name, _ := m.selected(); name != "nas.home.example.com" || m.sel != 2 {
		t.Fatalf("after refresh selected %q at %d", name, m.sel)
	}
}

func TestFilter(t *testing.T) {
	m, _, _ := newTest(t, 120, 30)
	press(t, m, "/")
	typeText(t, m, "VPN")
	if n := len(m.visible()); n != 1 {
		t.Fatalf("visible %d", n)
	}
	press(t, m, "enter")
	if v := plain(m); !strings.Contains(v, "DNSRecords(VPN)[1]") {
		t.Errorf("title:\n%s", v)
	}
	press(t, m, "/")
	typeText(t, m, "zzz")
	if v := plain(m); !strings.Contains(v, "Press esc to clear the filter") {
		t.Errorf("empty filter view:\n%s", v)
	}
	press(t, m, "esc")
	if m.filter != "" || len(m.visible()) != 3 {
		t.Fatalf("filter not cleared: %q", m.filter)
	}
}

func TestCommandAutocomplete(t *testing.T) {
	m, _, _ := newTest(t, 120, 30)
	for in, want := range map[string]string{"dn": "dnsrecords", "re": "rec", "co": "controllers", "e": "events", "qu": "quit", "dnsrecords": "", "zz": ""} {
		if got := m.suggest(in); got != want {
			t.Errorf("suggest(%q) = %q, want %q", in, got, want)
		}
	}
	press(t, m, ":")
	typeText(t, m, "ev")
	if v := plain(m); !strings.Contains(v, "🔥> ev█ents") || !strings.Contains(v, "┌──") {
		t.Errorf("prompt:\n%s", v)
	}
	press(t, m, "tab", "enter")
	if m.kind.Name != resources.KindEvent {
		t.Fatalf("kind %s", m.kind.Name)
	}
	press(t, m, ":")
	typeText(t, m, "nope")
	press(t, m, "enter")
	if m.flash.level != "bad" || !strings.Contains(m.flash.text, ":ctl") {
		t.Errorf("flash %+v", m.flash)
	}
	press(t, m, ":")
	typeText(t, m, "q")
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Error(":q did not quit")
	}
}

func TestDeleteConfirmOnlyForDeletable(t *testing.T) {
	m, fs, _ := newTest(t, 120, 30)
	press(t, m, "ctrl+d")
	if m.mode != mConfirm {
		t.Fatal("no confirm on a deletable kind")
	}
	v := plain(m)
	if !strings.Contains(v, "Delete DNSRecord vpn.example.com?") || !strings.Contains(v, "It is not deleted") {
		t.Errorf("dialog:\n%s", v)
	}
	press(t, m, "n")
	if m.mode != mNone || len(fs.deleted) != 0 {
		t.Fatal("n must cancel")
	}
	press(t, m, "ctrl+d", "y")
	if len(fs.deleted) != 1 || fs.deleted[0] != "vpn.example.com" || len(m.rows) != 2 {
		t.Fatalf("deleted %v rows %d", fs.deleted, len(m.rows))
	}
	if !strings.Contains(m.flash.text, "Deleted vpn.example.com") {
		t.Errorf("flash %q", m.flash.text)
	}
	press(t, m, ":")
	typeText(t, m, "ctl")
	press(t, m, "enter", "ctrl+d")
	if m.mode == mConfirm || len(fs.deleted) != 1 {
		t.Fatal("controllers must not be deletable")
	}
}

func TestReadOnlyKindsDisableEditAddDelete(t *testing.T) {
	m, fs, _ := newTest(t, 140, 30)
	press(t, m, ":")
	typeText(t, m, "ev")
	press(t, m, "enter")
	t.Setenv("EDITOR", "/nonexistent-editor")
	press(t, m, "e", "a", "ctrl+d")
	if fs.applied != 0 || m.mode == mConfirm || m.flash.level != "warn" {
		t.Fatalf("read-only kind allowed a change: applied=%d mode=%v flash=%+v", fs.applied, m.mode, m.flash)
	}
	v := plain(m)
	for _, bad := range []string{"<e> edit", "<a> add", "<ctrl-d> delete"} {
		if strings.Contains(v, bad) {
			t.Errorf("hint %q shown for a read-only kind:\n%s", bad, v)
		}
	}
	if !strings.Contains(v, "<d> describe") {
		t.Errorf("describe hint missing:\n%s", v)
	}
}

// writeEditor writes a fake editor script and points $EDITOR at it.
func writeEditor(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "editor.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nset -e\nf=\"$1\"\nd="+dir+"\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EDITOR", p)
	return dir
}

func TestEditErrorReopensEditor(t *testing.T) {
	m, fs, _ := newTest(t, 120, 30)
	dir := writeEditor(t, `
n=$(cat "$d/count" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$d/count"
ls -l "$f" | cut -c1-10 > "$d/mode"
if [ $n -eq 1 ]; then sed -i 's/type: A$/type: BOGUS/' "$f"; exit 0; fi
grep '^# error: ' "$f" > "$d/errors"
sed -i 's/type: BOGUS$/type: AAAA/' "$f"
`)
	press(t, m, "e")
	b, _ := os.ReadFile(filepath.Join(dir, "count"))
	if strings.TrimSpace(string(b)) != "2" {
		t.Fatalf("editor ran %q times, want 2; flash %+v", b, m.flash)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "mode")); strings.TrimSpace(string(b)) != "-rw-------" {
		t.Errorf("temp file mode %q", b)
	}
	errs, _ := os.ReadFile(filepath.Join(dir, "errors"))
	if !strings.Contains(string(errs), "spec.type must be A or AAAA") {
		t.Errorf("reopened file lacks the error header: %q", errs)
	}
	o, _ := fs.Get(context.Background(), "rec", "vpn.example.com")
	if specVal(o, "type") != "AAAA" {
		t.Errorf("type = %q", specVal(o, "type"))
	}
	if !strings.Contains(m.flash.text, "Updated vpn.example.com") || m.busy != 0 {
		t.Errorf("flash %+v busy %d", m.flash, m.busy)
	}
}

func TestEditConflictReopensWithLatest(t *testing.T) {
	m, fs, _ := newTest(t, 120, 30)
	fs.conflict = 1
	dir := writeEditor(t, `
n=$(cat "$d/count" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$d/count"
if [ $n -eq 2 ]; then head -3 "$f" > "$d/head"; fi
sed -i 's/type: A$/type: AAAA/' "$f"
`)
	press(t, m, "e")
	b, _ := os.ReadFile(filepath.Join(dir, "count"))
	head, _ := os.ReadFile(filepath.Join(dir, "head"))
	if strings.TrimSpace(string(b)) != "2" || !strings.HasPrefix(string(head), mineHeader+"\n# apiVersion:") {
		t.Fatalf("runs %q, reopened head %q", b, head)
	}
	o, _ := fs.Get(context.Background(), "rec", "vpn.example.com")
	if specVal(o, "type") != "AAAA" || fs.applied != 1 {
		t.Errorf("type %q applied %d", specVal(o, "type"), fs.applied)
	}
	if got := stripErrors(mineHeader + "\n# x: 1\n" + mineTrailer + "\nkind: A\n"); got != "kind: A\n" {
		t.Errorf("stripErrors = %q", got)
	}
}

func TestEditUnchangedCancels(t *testing.T) {
	m, fs, _ := newTest(t, 120, 30)
	writeEditor(t, "exit 0\n")
	press(t, m, "e")
	if fs.applied != 0 || m.flash.text != "Edit cancelled, no changes made" {
		t.Errorf("applied %d flash %q", fs.applied, m.flash.text)
	}
}

func TestEditErrorThenUnchangedCancels(t *testing.T) {
	m, fs, _ := newTest(t, 120, 30)
	writeEditor(t, `
n=$(cat "$d/count" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$d/count"
if [ $n -eq 1 ]; then sed -i 's/type: A$/type: BOGUS/' "$f"; fi
`)
	press(t, m, "e")
	if fs.applied != 0 || !strings.Contains(m.flash.text, "no valid changes") {
		t.Errorf("applied %d flash %q", fs.applied, m.flash.text)
	}
}

func TestAddFromTemplate(t *testing.T) {
	m, fs, _ := newTest(t, 120, 30)
	writeEditor(t, `sed -i 's/home.example.com/new.example.com/' "$f"`+"\n")
	press(t, m, "a")
	if _, err := fs.Get(context.Background(), "rec", "new.example.com"); err != nil {
		t.Fatal(err, m.flash)
	}
	if m.selName != "new.example.com" || !strings.Contains(m.flash.text, "Created new.example.com") {
		t.Errorf("sel %q flash %q", m.selName, m.flash.text)
	}
}

func TestToggleAndReconcile(t *testing.T) {
	m, fs, fc := newTest(t, 120, 30)
	press(t, m, ":")
	typeText(t, m, "ctl")
	press(t, m, "enter", "t")
	o, _ := fs.Get(context.Background(), "ctl", "ddns")
	if v, _ := specBool(o, "enabled"); v {
		t.Fatal("ddns still enabled")
	}
	if m.flash.text != "Disabled ddns" {
		t.Errorf("flash %q", m.flash.text)
	}
	press(t, m, ":")
	typeText(t, m, "rec")
	press(t, m, "enter", "r")
	if len(fc.reconciled) != 1 || fc.reconciled[0] != "ddns" {
		t.Fatalf("reconciled %v", fc.reconciled)
	}
	if !strings.HasPrefix(m.flash.text, "Reconciled ddns") || m.busy != 0 {
		t.Errorf("flash %q busy %d", m.flash.text, m.busy)
	}
}

func TestBusyGlyphAnimatesOnlyWhileBusy(t *testing.T) {
	m, _, _ := newTest(t, 120, 30)
	idle := m.glyph()
	m.Update(spinMsg{})
	if m.frame != 0 || m.glyph() != idle {
		t.Fatal("glyph moved while idle")
	}
	m.startBusy()
	m.Update(spinMsg{})
	if m.frame != 1 {
		t.Fatal("glyph static while busy")
	}
}

func TestTooSmall(t *testing.T) {
	m, _, _ := newTest(t, 59, 20)
	if v := plain(m); !strings.Contains(v, "Terminal too small (need 60x12)") {
		t.Errorf("view:\n%s", v)
	}
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 11})
	if v := plain(m); !strings.Contains(v, "Terminal too small") {
		t.Errorf("view:\n%s", v)
	}
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 12})
	checkFrame(t, m)
}

func TestHeaderCollapses(t *testing.T) {
	for _, sz := range [][2]int{{120, 21}, {79, 30}} {
		m, _, _ := newTest(t, sz[0], sz[1])
		v := checkFrame(t, m)
		if strings.Contains(v, "Controllers:") || strings.Contains(v, "<:> command") || !strings.Contains(v, "daemon up 3h") {
			t.Errorf("%dx%d should have a one-line header:\n%s", sz[0], sz[1], v)
		}
	}
	m, _, _ := newTest(t, 100, 30)
	v := checkFrame(t, m)
	for _, want := range []string{"Controllers: ddns Ready", "<1> controllers", "<:> command"} {
		if !strings.Contains(v, want) {
			t.Errorf("full header missing %q:\n%s", want, v)
		}
	}
	if strings.Contains(v, "┏━╸") {
		t.Errorf("logo should give way at 100 columns:\n%s", v)
	}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 30})
	if v := checkFrame(t, m); !strings.Contains(v, "┏━╸") {
		t.Errorf("logo missing at 140 columns:\n%s", v)
	}
}

func TestNumberKeysSwitchKind(t *testing.T) {
	m, _, _ := newTest(t, 120, 30)
	press(t, m, "3")
	if m.kind.Name != resources.KindEvent {
		t.Fatalf("3 -> %s", m.kind.Name)
	}
	press(t, m, "9")
	if m.kind.Name != resources.KindEvent {
		t.Fatalf("9 changed kind to %s", m.kind.Name)
	}
}

func TestPhaseColours(t *testing.T) {
	m, _, _ := newTest(t, 120, 30)
	got := map[runtime.Phase]any{}
	for _, p := range []runtime.Phase{runtime.PhaseReady, runtime.PhaseStarting, runtime.PhaseDegraded, runtime.PhaseFailed} {
		got[p] = m.phaseStyle(p).GetForeground()
	}
	if got[runtime.PhaseDegraded] == got[runtime.PhaseFailed] || got[runtime.PhaseStarting] == got[runtime.PhaseDegraded] || got[runtime.PhaseReady] == got[runtime.PhaseStarting] {
		t.Errorf("phases share a colour: %v", got)
	}
}

func TestEmptyViewInvites(t *testing.T) {
	m, fs, _ := newTest(t, 100, 30)
	fs.objs[resources.KindDNSRecord] = nil
	drive(t, m, m.listCmd())
	if v := plain(m); !strings.Contains(v, "No DNS records yet. Press a to add one.") {
		t.Errorf("view:\n%s", v)
	}
}

func TestHelpListsKinds(t *testing.T) {
	m, _, _ := newTest(t, 100, 40)
	press(t, m, "?")
	v := checkFrame(t, m)
	for _, want := range []string{"Help", "Resource", "General", "Navigation", "<1>", ":rec", ":ctl", "read-only", "<ctrl-d>", "<shift-g>"} {
		if !strings.Contains(v, want) {
			t.Errorf("help missing %q", want)
		}
	}
	press(t, m, "esc")
	if m.cur() != vTable {
		t.Fatal("esc did not leave help")
	}
}

func TestErrText(t *testing.T) {
	got := errText(&api.Error{Code: api.CodeUnavailable, Message: "daemon not running", Hint: "sudo systemctl start hearthctl"})
	if got != "Daemon not running. Try: sudo systemctl start hearthctl" {
		t.Errorf("got %q", got)
	}
}

func TestSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name string
		w, h int
		keys []string
	}{
		{"rec_80x24", 80, 24, nil},
		{"rec_140x40", 140, 40, nil},
		{"rec_100x30", 100, 30, nil},
		{"describe_100x30", 100, 30, []string{"d"}},
		{"yaml_80x24", 80, 24, []string{"y"}},
		{"ctl_140x40", 140, 40, []string{":", "c", "t", "l", "enter"}},
		{"help_140x40", 140, 40, []string{"?"}},
		{"help_80x30", 80, 30, []string{"?"}},
		{"prompt_100x30", 100, 30, []string{":", "r", "e"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, _ := newTest(t, tc.w, tc.h)
			press(t, m, tc.keys...)
			golden(t, tc.name, checkFrame(t, m))
		})
	}
}

// TestShortCellsAreNeverCut reproduces a 140-column Controllers table: short
// values (memory, booleans) must keep their width, and low-priority columns
// drop instead.
func TestShortCellsAreNeverCut(t *testing.T) {
	cols := []resources.Column{
		{Name: "Name", MinWidth: 12}, {Name: "Status", MinWidth: 9},
		{Name: "CPU", Priority: 1, MinWidth: 10}, {Name: "Memory", Priority: 1, MinWidth: 11},
		{Name: "Restarts", Priority: 2, MinWidth: 8}, {Name: "Last success", Priority: 2, MinWidth: 12},
		{Name: "Dry-run", Priority: 3}, {Name: "Failures", Priority: 3},
		{Name: "Message", Priority: 1, MinWidth: 20},
	}
	rows := []row{
		{cells: []string{"ddns", "Ready", "0.0% ↑17%", "9.1Mi ↑10Mi", "0", "1m", "false", "0", "1 record in sync"}},
		{cells: []string{"selfupdate", "Ready", "0.0% ↑11%", "8.2Mi ↑9.3Mi", "0", "16m", "false", "0", "running v0.0.6, latest v0.0.6"}},
	}
	for _, width := range []int{70, 90, 110, 130, 140} {
		l := fitColumns(cols, rows, width)
		if l.total() > width {
			t.Errorf("%d: table is %d wide", width, l.total())
		}
		for k, j := range l.idx {
			natural := width2(cols[j].Name, rows, j)
			if natural <= shortCell && l.w[k] < natural {
				t.Errorf("%d: %s cut to %d (needs %d)", width, cols[j].Name, l.w[k], natural)
			}
		}
	}
	// Wide enough for everything but the low-priority columns, the message
	// is kept whole.
	l := fitColumns(cols, rows, 110)
	for k, j := range l.idx {
		if cols[j].Name == "Message" && l.w[k] < width("running v0.0.6, latest v0.0.6") {
			t.Errorf("110: message cut to %d while columns could drop: %v", l.w[k], l.idx)
		}
	}
}

func width2(name string, rows []row, j int) int {
	n := width(name)
	for _, r := range rows {
		n = max(n, width(r.cells[j]))
	}
	return n
}

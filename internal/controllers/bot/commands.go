package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/cristiansteib/hearthctl/internal/controllers/node"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/telegram"
)

// menu is the command list registered with setMyCommands.
var menu = []telegram.Command{
	{Command: "status", Description: "This node and its controllers"},
	{Command: "node", Description: "Memory, disk, temperature, load, uptime"},
	{Command: "ip", Description: "Public IP address"},
	{Command: "events", Description: "Recent events"},
	{Command: "reconcile", Description: "Run a controller now: /reconcile ddns"},
	{Command: "check", Description: "Dry run of a controller: /check ddns"},
	{Command: "help", Description: "What I can do"},
}

// session is what a command needs: the daemon, and how to render tappable
// commands in this chat.
type session struct {
	daemon    runtime.DaemonAPI
	host      string
	botName   string // without @
	group     bool   // a group: tappable commands name the bot
	reconcile bool
	lookupIP  func(ctx context.Context) (v4, v6 string)
}

// cmd renders a tappable command: in a group, /x@bot so only this node answers.
func (s session) cmd(c string) string {
	if s.group && s.botName != "" {
		return "/" + c + "@" + s.botName
	}
	return "/" + c
}

func (s session) header() string { return "<b>" + html.EscapeString(s.host) + "</b>" }

// parse splits "/reconcile@bot ddns" or "/reconcile_ddns" into command and
// argument; ok is false when the command is addressed to another bot.
func parse(text, botName string) (cmd, arg string, ok bool) {
	cmd, arg, _, ok = parseAddressed(text, botName)
	return cmd, arg, ok
}

// parseAddressed is parse, also telling whether the command names this bot
// (/status@bot).
func parseAddressed(text, botName string) (cmd, arg string, named, ok bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return "", "", false, false
	}
	first, rest, _ := strings.Cut(text, " ")
	first = strings.TrimPrefix(first, "/")
	if c, at, found := strings.Cut(first, "@"); found {
		if !strings.EqualFold(at, botName) {
			return "", "", false, false
		}
		first, named = c, true
	}
	cmd, arg = strings.ToLower(first), strings.TrimSpace(rest)
	for _, p := range []string{"reconcile_", "check_"} {
		if a, found := strings.CutPrefix(cmd, p); found && arg == "" {
			cmd, arg = strings.TrimSuffix(p, "_"), a
		}
	}
	return cmd, arg, named, true
}

// run executes one command and returns the reply (HTML).
func (s session) run(ctx context.Context, cmd, arg string) string {
	switch cmd {
	case "start", "help":
		return s.help()
	case "status":
		return s.status()
	case "node":
		return s.node()
	case "ip":
		return s.ip(ctx)
	case "events":
		return s.events()
	case "reconcile":
		if !s.reconcile {
			return s.header() + "\n/reconcile is turned off on this node (bot spec.reconcile: false)."
		}
		return s.trigger(ctx, arg, false)
	case "check":
		return s.trigger(ctx, arg, true)
	}
	return s.header() + "\nUnknown command. " + s.cmd("help")
}

func (s session) help() string {
	var b strings.Builder
	b.WriteString(s.header() + " · hearthctl\n")
	for _, c := range menu {
		if c.Command == "reconcile" && !s.reconcile {
			continue
		}
		fmt.Fprintf(&b, "%s · %s\n", s.cmd(c.Command), html.EscapeString(c.Description))
	}
	b.WriteString("\nIn a group, plain commands go to every node; add @" + html.EscapeString(s.botName) + " for this one.")
	return b.String()
}

func readyMessage(st runtime.ControllerStatus) string {
	for _, c := range st.Conditions {
		if c.Type == runtime.ConditionReady {
			return c.Message
		}
	}
	return st.LastError
}

func phaseIcon(p runtime.Phase) string {
	switch p {
	case runtime.PhaseReady:
		return "✅"
	case runtime.PhaseDegraded:
		return "⚠️"
	case runtime.PhaseFailed:
		return "❌"
	case runtime.PhaseStarting:
		return "⏳"
	}
	return "⏸"
}

func (s session) status() string {
	var b strings.Builder
	b.WriteString(s.header() + "\n")
	var off, run []string
	for _, st := range s.daemon.Statuses() {
		if !st.Enabled {
			off = append(off, st.Name)
			continue
		}
		run = append(run, st.Name)
		msg := readyMessage(st)
		if st.DryRun {
			msg = "dry run · " + msg
		}
		fmt.Fprintf(&b, "%s %s · %s\n", phaseIcon(st.Phase), html.EscapeString(st.Name), html.EscapeString(cut(msg, 160)))
	}
	if len(off) > 0 {
		fmt.Fprintf(&b, "⏸ off: %s\n", html.EscapeString(strings.Join(off, ", ")))
	}
	if h := s.daemon.Health(); h.ConfigError != "" {
		fmt.Fprintf(&b, "❌ config: %s\n", html.EscapeString(cut(h.ConfigError, 200)))
	}
	if s.reconcile && len(run) > 0 {
		b.WriteString("\nRun now:")
		for _, n := range run {
			if n != Name {
				b.WriteString(" " + s.cmd("reconcile_"+n))
			}
		}
	}
	return b.String()
}

func (s session) node() string {
	st, ok := s.daemon.Status(node.Name)
	var d node.Details
	if !ok || !st.Enabled || len(st.Details) == 0 || json.Unmarshal(st.Details, &d) != nil || d.ObservedAt.IsZero() {
		return s.header() + "\nThe node controller is off: hearthctl enable node"
	}
	var b strings.Builder
	b.WriteString(s.header())
	if d.Model != "" {
		b.WriteString(" · " + html.EscapeString(d.Model))
	}
	b.WriteString("\n")
	if len(d.Problems) == 0 {
		b.WriteString("✅ no problems\n")
	}
	for _, c := range d.Conditions {
		if c.Status == "True" {
			fmt.Fprintf(&b, "⚠️ %s: %s\n", html.EscapeString(c.Type), html.EscapeString(cut(c.Message, 200)))
		}
	}
	fmt.Fprintf(&b, "Load %.2f %.2f %.2f · %d CPUs\n", d.Load[0], d.Load[1], d.Load[2], d.CPUs)
	if d.Memory.TotalBytes > 0 {
		fmt.Fprintf(&b, "Memory %.0f%% used · %s free of %s\n", d.Memory.UsedPercent, bytes(d.Memory.AvailableBytes), bytes(d.Memory.TotalBytes))
	}
	for _, f := range d.Filesystems {
		fmt.Fprintf(&b, "Disk %s %.0f%% · %s free\n", html.EscapeString(f.MountPoint), f.UsedPercent, bytes(f.FreeBytes))
	}
	if t := d.TemperatureCelsius; t != nil {
		fmt.Fprintf(&b, "Temperature %.0f°C\n", *t)
	}
	if d.BootTime != nil {
		fmt.Fprintf(&b, "Up %s\n", since(*d.BootTime))
	}
	return strings.TrimRight(b.String(), "\n")
}

func (s session) ip(ctx context.Context) string {
	v4, v6 := s.ddnsIPs()
	src := "ddns"
	if v4 == "" && v6 == "" && s.lookupIP != nil {
		v4, v6 = s.lookupIP(ctx)
		src = "looked up now"
	}
	if v4 == "" && v6 == "" {
		return s.header() + "\nNo public IP found."
	}
	var b strings.Builder
	b.WriteString(s.header() + "\n")
	if v4 != "" {
		fmt.Fprintf(&b, "IPv4 <code>%s</code>\n", html.EscapeString(v4))
	}
	if v6 != "" {
		fmt.Fprintf(&b, "IPv6 <code>%s</code>\n", html.EscapeString(v6))
	}
	b.WriteString("<i>" + src + "</i>")
	return b.String()
}

// ddnsIPs reads the addresses ddns observed (quorum of sources).
func (s session) ddnsIPs() (v4, v6 string) {
	st, ok := s.daemon.Status("ddns")
	if !ok || !st.Enabled || len(st.Details) == 0 {
		return "", ""
	}
	var d struct {
		IPs map[string]struct {
			Address string `json:"address"`
		} `json:"ips"`
	}
	if json.Unmarshal(st.Details, &d) != nil {
		return "", ""
	}
	return d.IPs["ipv4"].Address, d.IPs["ipv6"].Address
}

func (s session) events() string {
	evs := s.daemon.Events("", 10)
	if len(evs) == 0 {
		return s.header() + "\nNo events yet."
	}
	var b strings.Builder
	b.WriteString(s.header() + "\n")
	for _, e := range evs {
		icon := "·"
		if e.Kind == runtime.EventWarning {
			icon = "⚠️"
		}
		fmt.Fprintf(&b, "%s %s ago · %s · %s: %s\n", icon, since(e.Time), html.EscapeString(e.Controller), html.EscapeString(e.Reason),
			html.EscapeString(cut(e.Message, 140)))
	}
	return strings.TrimRight(b.String(), "\n")
}

// trigger runs /reconcile or /check of one enabled controller.
func (s session) trigger(ctx context.Context, name string, dry bool) string {
	verb := "reconcile"
	if dry {
		verb = "check"
	}
	var names []string
	for _, st := range s.daemon.Statuses() {
		if st.Enabled && st.Name != Name {
			names = append(names, st.Name)
		}
	}
	if !slices.Contains(names, name) {
		var b strings.Builder
		b.WriteString(s.header() + "\nWhich controller?")
		for _, n := range names {
			b.WriteString(" " + s.cmd(verb+"_"+n))
		}
		return b.String()
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var st runtime.ControllerStatus
	var err error
	if dry {
		st, err = s.daemon.Check(ctx, name)
	} else {
		st, err = s.daemon.Trigger(ctx, name, 60*time.Second)
	}
	if err != nil {
		return fmt.Sprintf("%s\n❌ %s %s: %s", s.header(), verb, html.EscapeString(name), html.EscapeString(cut(err.Error(), 300)))
	}
	label := "reconciled"
	if dry {
		label = "dry run"
	}
	return fmt.Sprintf("%s\n%s %s %s: %s", s.header(), phaseIcon(st.Phase), html.EscapeString(name), label, html.EscapeString(cut(readyMessage(st), 400)))
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n] + "…"
}

func bytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func since(t time.Time) string {
	d := time.Since(t).Round(time.Minute)
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// cloudflareTrace asks Cloudflare's trace endpoint for this host's address,
// over IPv4 and IPv6 (one small request each; used when ddns is off).
func cloudflareTrace(ctx context.Context) (v4, v6 string) {
	get := func(u string) string {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return ""
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		for line := range strings.SplitSeq(string(b), "\n") {
			if ip, ok := strings.CutPrefix(line, "ip="); ok {
				return strings.TrimSpace(ip)
			}
		}
		return ""
	}
	return get("https://1.1.1.1/cdn-cgi/trace"), get("https://[2606:4700:4700::1111]/cdn-cgi/trace")
}

// Menu is the bot's command menu (setMyCommands).
func Menu() []telegram.Command { return slices.Clone(menu) }

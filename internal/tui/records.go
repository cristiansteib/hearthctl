package tui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/controllers/ddns"
)

// zoneState tracks the async Cloudflare zone lookup behind the add form.
type zoneState int

const (
	zonesIdle zoneState = iota
	zonesLoading
	zonesReady
	zonesFailed
)

type recMode int

const (
	recList recMode = iota
	recAdd
	recSettings
	recConfirm
)

type recordsLoadedMsg struct {
	spec ddns.Spec
	err  error
}
type recordsSavedMsg struct {
	spec ddns.Spec
	text string
	err  error
}

type records struct {
	e      *env
	w, h   int
	spec   ddns.Spec
	loaded bool
	cursor int
	mode   recMode
	form   *form
	formEr string
	st     statusLine

	zones    []string  // Cloudflare zone names, once loaded
	zoneSt   zoneState // lookup state
	zoneErr  string
	lastFQDN string // fqdn the zone field was last derived from
	autoZone string // value the zone field was auto-filled with ("" = user-owned)
}

func newRecords(e *env) *records { return &records{e: e, w: 80, h: 21} }

func (r *records) Title() string   { return "DDNS records" }
func (r *records) Capturing() bool { return r.mode == recAdd || r.mode == recSettings }
func (r *records) Resize(w, h int) { r.w, r.h = w, h }

func (r *records) Keys() string {
	switch r.mode {
	case recAdd, recSettings:
		return "tab/↑/↓ field  space toggle  enter next/save  ctrl+s save  esc cancel"
	case recConfirm:
		return "y confirm remove  any other key cancels"
	}
	return "↑/↓ select  a add  x remove  s settings  esc back  ? help"
}

func (r *records) Help() string {
	return strings.Join([]string{
		"DDNS records editor",
		"  a    add a managed record (fqdn, zone, A/AAAA, create, proxied)",
		"  x    stop managing the selected record (never deletes it in Cloudflare)",
		"  s    settings: interval, IPv4/IPv6, source quorum",
		"  esc  back",
		"",
		"Every change is validated, written to the config file and the",
		"daemon is asked to reload. Records are only created in Cloudflare",
		"when 'create' is yes.",
	}, "\n")
}

func (r *records) Init() tea.Cmd {
	e := r.e
	return func() tea.Msg {
		_, spec, err := e.loadSpec()
		return recordsLoadedMsg{spec: spec, err: err}
	}
}

func (r *records) save(text string, apply func(m *yaml.Node) error) tea.Cmd {
	e := r.e
	return func() tea.Msg {
		spec, warn, err := e.editSpec(apply)
		if err == nil && warn != "" {
			text += " (" + warn + ")"
		}
		return recordsSavedMsg{spec: spec, text: text, err: err}
	}
}

func (r *records) Update(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case recordsLoadedMsg:
		r.loaded = true
		if m.err != nil {
			r.st.fail(m.err)
			return nil
		}
		r.spec = m.spec
		return nil
	case recordsSavedMsg:
		if m.err != nil {
			if r.mode == recAdd || r.mode == recSettings {
				r.formEr = errText(m.err)
			} else {
				r.st.fail(m.err)
			}
			return nil
		}
		r.spec, r.mode, r.form, r.formEr = m.spec, recList, nil, ""
		r.st.ok(m.text)
		r.cursor = min(r.cursor, max(0, len(r.spec.Records)-1))
		return nil
	case zonesLoadedMsg:
		if m.err != nil {
			r.zoneSt, r.zoneErr = zonesFailed, errText(m.err)
			return nil
		}
		r.zoneSt, r.zones, r.zoneErr = zonesReady, m.names, ""
		r.lastFQDN = "" // re-derive the zone for what was typed meanwhile
		r.prefillZone()
		return nil
	case tea.KeyMsg:
		switch r.mode {
		case recAdd, recSettings:
			return r.formKey(msg)
		case recConfirm:
			if m.String() == "y" && r.cursor < len(r.spec.Records) {
				rec := r.spec.Records[r.cursor]
				r.mode = recList
				return r.save(fmt.Sprintf("removed %s %s from config (record left untouched in Cloudflare)", rec.Name, rec.Type),
					func(m *yaml.Node) error { return removeRecordNode(m, rec.Name, rec.Type) })
			}
			r.mode = recList
			return nil
		}
		return r.listKey(m)
	}
	return nil
}

func (r *records) listKey(m tea.KeyMsg) tea.Cmd {
	switch m.String() {
	case "esc", "left", "backspace":
		return pop()
	case "up", "k":
		if r.cursor > 0 {
			r.cursor--
		}
	case "down", "j":
		if r.cursor < len(r.spec.Records)-1 {
			r.cursor++
		}
	case "a":
		r.st.clear()
		r.formEr = ""
		r.mode = recAdd
		r.lastFQDN, r.autoZone = "", ""
		r.form = newForm(
			textField("fqdn", "", "home.example.com"),
			textField("zone", "", "auto-detected from your Cloudflare zones"),
			choiceField("type", []string{"A", "AAAA"}, 0),
			choiceField("create", []string{"no", "yes"}, 0),
			choiceField("proxied", []string{"no", "yes"}, 0),
		)
		if r.zoneSt != zonesReady && r.zoneSt != zonesLoading {
			r.zoneSt = zonesLoading
			return tea.Batch(textBlink(), r.e.zonesCmd())
		}
		return textBlink()
	case "x":
		if len(r.spec.Records) > 0 {
			r.mode = recConfirm
		}
	case "s":
		r.st.clear()
		r.formEr = ""
		s := specSettings(r.spec)
		r.mode = recSettings
		r.form = newForm(
			textField("interval", s.Interval, "5m"),
			choiceField("ipv4", []string{"no", "yes"}, b2i(s.IPv4)),
			choiceField("ipv6", []string{"no", "yes"}, b2i(s.IPv6)),
			textField("quorum", s.Quorum, "2"),
		)
		return textBlink()
	}
	return nil
}

func (r *records) formKey(msg tea.Msg) tea.Cmd {
	submit, cancel, cmd := r.form.Update(msg)
	if cancel {
		r.mode, r.form, r.formEr = recList, nil, ""
		return nil
	}
	if !submit {
		if r.mode == recAdd {
			r.prefillZone()
		}
		return cmd
	}
	r.formEr = ""
	if r.mode == recAdd {
		fqdn := strings.ToLower(strings.TrimSuffix(r.form.get("fqdn"), "."))
		zone := strings.ToLower(strings.TrimSuffix(r.form.get("zone"), "."))
		if fqdn == "" {
			r.formEr = "fqdn is required"
			return nil
		}
		if zone == "" {
			zone, _ = ddns.MatchZone(fqdn, r.zones)
		}
		if zone == "" {
			r.formEr = r.zoneRequiredMsg(fqdn)
			return nil
		}
		rec := ddns.RecordSpec{
			Zone: zone, Name: fqdn, Type: r.form.get("type"),
			Create: r.form.get("create") == "yes", Proxied: r.form.get("proxied") == "yes",
		}
		for _, x := range r.spec.Records {
			if strings.EqualFold(x.Name, rec.Name) && x.Type == rec.Type {
				r.formEr = fmt.Sprintf("%s %s is already managed", rec.Name, rec.Type)
				return nil
			}
		}
		ns := r.spec
		ns.Records = append(append([]ddns.RecordSpec{}, ns.Records...), rec)
		if err := ns.Validate(); err != nil {
			r.formEr = errText(err)
			return nil
		}
		return r.save(fmt.Sprintf("added %s %s (zone %s)", rec.Name, rec.Type, rec.Zone),
			func(m *yaml.Node) error { return addRecordNode(m, rec) })
	}
	ns, err := applySettings(r.spec, settings{
		Interval: r.form.get("interval"), IPv4: r.form.get("ipv4") == "yes",
		IPv6: r.form.get("ipv6") == "yes", Quorum: r.form.get("quorum"),
	})
	if err == nil {
		err = ns.Validate()
	}
	if err != nil {
		r.formEr = errText(err)
		return nil
	}
	cur := r.spec
	return r.save("settings saved", func(m *yaml.Node) error { return settingsNode(m, cur, ns) })
}

// prefillZone fills the zone field from the Cloudflare zones whenever the fqdn
// changed, unless the user typed their own zone.
func (r *records) prefillZone() {
	if r.form == nil || r.mode != recAdd {
		return
	}
	fqdn := strings.ToLower(strings.TrimSuffix(r.form.get("fqdn"), "."))
	if fqdn == r.lastFQDN {
		return
	}
	r.lastFQDN = fqdn
	if cur := r.form.get("zone"); cur != "" && cur != r.autoZone {
		return // user-owned
	}
	z, _ := ddns.MatchZone(fqdn, r.zones)
	r.form.set("zone", z)
	r.autoZone = z
}

func (r *records) zoneRequiredMsg(fqdn string) string {
	switch r.zoneSt {
	case zonesLoading:
		return "zone lookup still running; wait a moment or type the zone"
	case zonesFailed:
		return "zone is required (lookup failed: " + r.zoneErr + ")"
	case zonesReady:
		return fmt.Sprintf("no Cloudflare zone matches %s; available: %s", fqdn, nonEmpty(strings.Join(ddns.SortedZoneNames(r.zones), ", "), "none"))
	}
	return "zone is required"
}

// zoneHint is the dim line under the add form.
func (r *records) zoneHint() string {
	switch r.zoneSt {
	case zonesLoading:
		return "looking up your Cloudflare zones..."
	case zonesFailed:
		return "zone lookup failed (" + r.zoneErr + "); type the zone yourself"
	case zonesReady:
		if r.autoZone != "" {
			return "zone auto-detected from your Cloudflare zones; type to override"
		}
		return fmt.Sprintf("%d Cloudflare zones loaded; zone is filled in from the fqdn", len(r.zones))
	}
	return ""
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (r *records) View() string {
	st := r.e.st
	var b strings.Builder
	switch r.mode {
	case recAdd, recSettings:
		title := "Add record"
		if r.mode == recSettings {
			title = "Settings"
		}
		b.WriteString(st.bold.Render(title) + "\n\n" + r.form.View(st))
		if h := r.zoneHint(); r.mode == recAdd && h != "" {
			b.WriteString("\n" + st.dim.Render(h) + "\n")
		}
		if r.formEr != "" {
			b.WriteString("\n" + st.errLine.Render("! "+r.formEr) + "\n")
		}
		return b.String()
	}
	s := specSettings(r.spec)
	b.WriteString(fmt.Sprintf("interval %s   ipv4 %s   ipv6 %s   quorum %s\n\n", nonEmpty(s.Interval, "-"), yesNo(s.IPv4), yesNo(s.IPv6), nonEmpty(s.Quorum, "-")))
	if !r.loaded {
		b.WriteString(st.dim.Render("loading config...") + "\n")
	} else if len(r.spec.Records) == 0 {
		b.WriteString(st.dim.Render("no managed records yet - press a to add one") + "\n")
	} else {
		rows := make([][]string, len(r.spec.Records))
		for i, x := range r.spec.Records {
			rows[i] = []string{x.Name, nonEmpty(x.Type, "auto"), x.Zone, yesNo(x.Create), yesNo(x.Proxied)}
		}
		b.WriteString(renderTable(st, []string{"NAME", "TYPE", "ZONE", "CREATE", "PROXIED"}, rows, r.w, r.cursor) + "\n")
	}
	if r.mode == recConfirm && r.cursor < len(r.spec.Records) {
		x := r.spec.Records[r.cursor]
		b.WriteString("\n" + st.warn.Render(fmt.Sprintf("Stop managing %s %s? It will not be deleted in Cloudflare. [y/N]", x.Name, x.Type)) + "\n")
	}
	if l := r.st.render(st); l != "" {
		b.WriteString("\n" + l + "\n")
	}
	return b.String()
}

package tui

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/cristiansteib/hearthctl/internal/controllers/ddns"
)

// renderControllerDetails renders a controller's details, with a dedicated
// layout for ddns and the generic tree for everything else.
func renderControllerDetails(st styles, name string, raw json.RawMessage, width int) []string {
	if name == ddns.Name && len(raw) > 0 {
		var d ddns.Details
		if err := json.Unmarshal(raw, &d); err == nil {
			return renderDDNS(st, d, width)
		}
	}
	return renderDetails(st, raw, width)
}

func renderDDNS(st styles, d ddns.Details, width int) []string {
	var out []string
	fams := make([]string, 0, len(d.IPs))
	for k := range d.IPs {
		fams = append(fams, k)
	}
	sort.Strings(fams)
	for _, fam := range fams {
		ip := d.IPs[fam]
		line := fmt.Sprintf("  %s: %s", fam, nonEmpty(ip.Address, "-"))
		if len(ip.Sources) > 0 {
			line += st.dim.Render("  (" + strings.Join(ip.Sources, ", ") + ")")
		}
		out = append(out, line)
		if ip.Error != "" {
			out = append(out, "    "+st.bad.Render(truncate(ip.Error, width-6)))
		}
	}
	extra := fmt.Sprintf("  last full verify: %s   fast path: %s", ago(d.LastFullVerify), yesNo(d.FastPath))
	if d.DryRun {
		extra += "   " + st.warn.Render("dry-run")
	}
	out = append(out, extra)
	if len(d.Records) == 0 {
		return append(out, st.dim.Render("  no managed records"))
	}
	rows := make([][]string, len(d.Records))
	for i, r := range d.Records {
		sync := st.ok.Render("in sync")
		if !r.InSync {
			sync = st.warn.Render("drift")
		}
		note := r.LastError
		if note == "" {
			note = r.Reason
		}
		rows[i] = []string{r.Name, r.Type, nonEmpty(r.Current, "-"), nonEmpty(r.Desired, "-"), sync, ago(r.LastChanged), nonEmpty(note, "-")}
	}
	tbl := renderTable(st, []string{"RECORD", "TYPE", "CURRENT", "DESIRED", "STATE", "CHANGED", "NOTE"}, rows, width, -1)
	for _, l := range strings.Split(tbl, "\n") {
		out = append(out, l)
	}
	return out
}

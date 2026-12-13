package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/cristiansteib/hearthctl/internal/api"
)

// printer renders command results. In JSON mode stdout receives exactly one
// JSON document per invocation (the result, or {"error":{...}}).
type printer struct {
	json bool
	out  io.Writer
	err  io.Writer
}

// emit prints v as JSON (--json) or calls human to render text.
func (p *printer) emit(v any, human func(w io.Writer)) error {
	if p.json {
		return writeJSON(p.out, v)
	}
	if human != nil {
		human(p.out)
	}
	return nil
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// fail prints err in the active format and returns its exit code.
func (p *printer) fail(err error) int {
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	var ae *api.Error
	if !errors.As(err, &ae) {
		ae = newErr(api.CodeInternal, "", "%v", err)
	}
	if p.json {
		_ = writeJSON(p.out, api.ErrorResponse{Error: *ae})
	} else {
		fmt.Fprintf(p.err, "error: %s\n", ae.Message)
		if ae.Hint != "" {
			fmt.Fprintf(p.err, "hint: %s\n", ae.Hint)
		}
	}
	return exitCodeForCode(ae.Code)
}

// table renders an aligned plain-text table.
func table(w io.Writer, header []string, rows [][]string) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, r := range rows {
		fmt.Fprintln(tw, strings.Join(r, "\t"))
	}
	_ = tw.Flush()
}

func kv(w io.Writer, pairs ...string) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for i := 0; i+1 < len(pairs); i += 2 {
		fmt.Fprintf(tw, "%s:\t%s\n", pairs[i], pairs[i+1])
	}
	_ = tw.Flush()
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// ago renders a timestamp relative to now ("3m ago", "in 2m"); "-" if nil/zero.
func ago(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return agoTime(*t)
}

func agoTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	if d < 0 {
		return "in " + shortDur(-d)
	}
	return shortDur(d) + " ago"
}

func shortDur(d time.Duration) string {
	switch {
	case d < time.Second:
		return "0s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

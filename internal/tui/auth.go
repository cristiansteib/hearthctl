package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/cristiansteib/hearthctl/internal/providers/cloudflare"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

type authInfoMsg struct {
	info   secrets.Info
	stored bool
	err    error
}

type authVerifyMsg struct {
	zones  []string
	stored bool // true when the token was saved by this operation
	err    error
}

type auth struct {
	e        *env
	w, h     int
	info     secrets.Info
	stored   bool
	loaded   bool
	entering bool
	busy     string // non-empty: description of the running operation
	zones    []string
	verified bool
	input    textinput.Model
	spin     spinner.Model
	st       statusLine
}

func newAuth(e *env) *auth {
	ti := textinput.New()
	ti.Prompt = ""
	ti.Placeholder = "paste API token (hidden)"
	ti.EchoMode = textinput.EchoPassword
	ti.EchoCharacter = '•'
	ti.CharLimit = 512
	ti.Width = 48
	return &auth{e: e, w: 80, h: 21, input: ti, spin: spinner.New(spinner.WithSpinner(spinner.Dot))}
}

func (a *auth) Title() string   { return "Authentication / Cloudflare" }
func (a *auth) Capturing() bool { return a.entering }
func (a *auth) Resize(w, h int) { a.w, a.h = w, h }
func (a *auth) Keys() string {
	if a.entering {
		return "enter verify & store  esc cancel"
	}
	return "v verify now  n new token  esc back  ? help"
}
func (a *auth) Help() string {
	return strings.Join([]string{
		"Cloudflare authentication",
		"  v    verify the stored token and list the zones it can access",
		"  n    enter a new token: open the URL shown to create a scoped",
		"       token (Zone:Read + DNS:Edit), paste it into the masked field.",
		"       It is verified against Cloudflare before it is stored.",
		"  esc  back",
		"",
		"The token is never displayed. Stored under the secrets dir (0600).",
	}, "\n")
}

func (a *auth) Init() tea.Cmd {
	e := a.e
	return func() tea.Msg {
		info, err := e.opts.Secrets.Stat(secrets.CloudflareToken)
		if errors.Is(err, secrets.ErrNotFound) {
			return authInfoMsg{}
		}
		return authInfoMsg{info: info, stored: err == nil, err: err}
	}
}

func (a *auth) Update(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case authInfoMsg:
		a.loaded = true
		a.info, a.stored = m.info, m.stored
		if m.err != nil {
			a.st.fail(m.err)
		}
	case authVerifyMsg:
		a.busy = ""
		if m.err != nil {
			a.verified, a.zones = false, nil
			a.st.fail(m.err)
			return nil
		}
		a.verified, a.zones = true, m.zones
		if m.stored {
			a.entering = false
			a.input.Reset()
			a.st.ok("token verified and stored")
			return a.Init()
		}
		a.st.ok("token is active")
	case spinner.TickMsg:
		if a.busy == "" {
			return nil
		}
		var c tea.Cmd
		a.spin, c = a.spin.Update(msg)
		return c
	case tea.KeyMsg:
		return a.key(m)
	}
	return nil
}

func (a *auth) key(m tea.KeyMsg) tea.Cmd {
	if a.busy != "" {
		return nil
	}
	if a.entering {
		switch m.String() {
		case "esc":
			a.entering = false
			a.input.Reset()
			return nil
		case "enter":
			tok := strings.TrimSpace(a.input.Value())
			a.input.Reset()
			if tok == "" {
				a.st.fail(errors.New("empty token"))
				return nil
			}
			a.busy = "verifying token"
			a.st.clear()
			return tea.Batch(a.storeCmd(tok), a.spin.Tick)
		}
		var c tea.Cmd
		a.input, c = a.input.Update(m)
		return c
	}
	switch m.String() {
	case "esc", "left", "backspace":
		return pop()
	case "v":
		if !a.stored {
			a.st.fail(errors.New("no token stored; press n to add one"))
			return nil
		}
		a.busy = "verifying stored token"
		a.st.clear()
		return tea.Batch(a.verifyCmd(), a.spin.Tick)
	case "n":
		a.entering = true
		a.st.clear()
		a.input.Focus()
		return textinput.Blink
	}
	return nil
}

func verifyToken(ctx context.Context, token string) ([]string, error) {
	c := cloudflare.NewClient(token)
	ts, err := c.VerifyToken(ctx)
	if err != nil {
		return nil, err
	}
	if ts.Status != "active" {
		return nil, fmt.Errorf("token is not active (status %q)", ts.Status)
	}
	zs, err := c.ListZones(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(zs))
	for i, z := range zs {
		names[i] = z.Name
	}
	return names, nil
}

func (a *auth) verifyCmd() tea.Cmd {
	e := a.e
	return func() tea.Msg {
		b, err := e.opts.Secrets.Get(secrets.CloudflareToken)
		if err != nil {
			return authVerifyMsg{err: err}
		}
		ctx, cancel := e.apiCtx(20 * time.Second)
		defer cancel()
		zones, err := verifyToken(ctx, strings.TrimSpace(string(b)))
		return authVerifyMsg{zones: zones, err: err}
	}
}

// storeCmd verifies the token and only then stores it.
func (a *auth) storeCmd(tok string) tea.Cmd {
	e := a.e
	return func() tea.Msg {
		ctx, cancel := e.apiCtx(20 * time.Second)
		defer cancel()
		zones, err := verifyToken(ctx, tok)
		if err != nil {
			return authVerifyMsg{err: fmt.Errorf("token rejected, not stored: %w", err)}
		}
		if err := e.opts.Secrets.Put(secrets.CloudflareToken, []byte(tok)); err != nil {
			return authVerifyMsg{err: err}
		}
		return authVerifyMsg{zones: zones, stored: true}
	}
}

func tokenName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		h = "host"
	}
	return "hearthctl-" + h
}

func (a *auth) View() string {
	st := a.e.st
	var b strings.Builder
	switch {
	case !a.loaded:
		b.WriteString(st.dim.Render("loading...") + "\n")
	case a.stored:
		b.WriteString(fmt.Sprintf("%s  token stored\n  source:   %s\n  path:     %s\n  modified: %s\n",
			st.ok.Render("●"), a.info.Source, a.info.Path, a.info.Modified.Local().Format("2006-01-02 15:04:05")))
	default:
		b.WriteString(st.warn.Render("○ no Cloudflare token stored") + "\n")
	}
	if a.verified {
		b.WriteString("\n" + st.ok.Render("verified: active") + fmt.Sprintf(", %d zone(s) accessible\n", len(a.zones)))
		for _, z := range a.zones {
			b.WriteString("  - " + z + "\n")
		}
	}
	if a.entering {
		b.WriteString("\n" + st.bold.Render("New token") + "\n")
		b.WriteString("1. Open this URL in a browser and create the token (Zone:Read + DNS:Edit).\n")
		b.WriteString("   Plain text below, select/copy with the terminal:\n\n")
		for _, l := range wrapChunks(cloudflare.TokenTemplateURL(tokenName()), a.w-1) {
			b.WriteString(l + "\n")
		}
		b.WriteString("\n2. Paste the token (input is hidden):\n   " + a.input.View() + "\n")
	}
	if a.busy != "" {
		b.WriteString("\n" + a.spin.View() + " " + a.busy + "...\n")
	}
	if l := a.st.render(st); l != "" {
		b.WriteString("\n" + l + "\n")
	}
	return b.String()
}

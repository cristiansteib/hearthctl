package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/cristiansteib/hearthctl/internal/providers/cloudflare"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// authView is the guided Cloudflare token prompt, opened with `a` on Secrets.
// The token is typed into a masked field, verified against Cloudflare and
// only then stored. It is never displayed.
type authView struct {
	m        *Model
	info     secrets.Info
	stored   bool
	loaded   bool
	entering bool
	busy     string
	zones    []string
	verified bool
	input    textinput.Model
	msg      string
	isErr    bool
	// verify is replaceable in tests.
	verify func(ctx context.Context, token string) ([]string, error)
}

type authInfoMsg struct {
	info   secrets.Info
	stored bool
	err    error
}

type authVerifyMsg struct {
	zones  []string
	stored bool
	err    error
}

func newAuthView(m *Model) *authView {
	ti := textinput.New()
	ti.Prompt = ""
	ti.Placeholder = "paste the API token (hidden)"
	ti.EchoMode = textinput.EchoPassword
	ti.EchoCharacter = '•'
	ti.CharLimit = 512
	ti.Width = 48
	ti.TextStyle = m.st.input
	return &authView{m: m, input: ti, entering: true, verify: verifyToken}
}

func (a *authView) capturing() bool { return a.entering || a.busy != "" }

func (a *authView) init() tea.Cmd {
	s := a.m.o.Secrets
	a.input.Focus()
	return tea.Batch(textinput.Blink, func() tea.Msg {
		info, err := s.Stat(secrets.CloudflareToken)
		if errors.Is(err, secrets.ErrNotFound) {
			return authInfoMsg{}
		}
		return authInfoMsg{info: info, stored: err == nil, err: err}
	})
}

func (a *authView) fail(err error) { a.msg, a.isErr = errText(err), true }
func (a *authView) ok(t string)    { a.msg, a.isErr = t, false }

func (a *authView) update(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case authInfoMsg:
		a.loaded = true
		a.info, a.stored = m.info, m.stored
		if m.err != nil {
			a.fail(m.err)
		}
	case authVerifyMsg:
		a.busy = ""
		a.m.endBusy()
		if m.err != nil {
			a.verified, a.zones = false, nil
			a.fail(m.err)
			return nil
		}
		a.verified, a.zones = true, m.zones
		if m.stored {
			a.entering = false
			a.input.Reset()
			a.ok("Token verified and stored. Press esc to go back")
			return tea.Batch(a.init(), a.m.setFlash("Stored the Cloudflare token", ""))
		}
		a.ok("The stored token is active")
	case tea.KeyMsg:
		return a.key(m)
	default:
		if a.entering {
			var c tea.Cmd
			a.input, c = a.input.Update(msg)
			return c
		}
	}
	return nil
}

func (a *authView) key(m tea.KeyMsg) tea.Cmd {
	if a.busy != "" {
		return nil
	}
	if a.entering {
		switch m.String() {
		case "esc":
			a.entering = false
			a.input.Reset()
			a.msg = ""
			return nil
		case "enter":
			tok := strings.TrimSpace(a.input.Value())
			a.input.Reset()
			if tok == "" {
				a.fail(errors.New("the token is empty; paste it and press enter"))
				return nil
			}
			a.busy, a.msg = "Verifying the token with Cloudflare…", ""
			return tea.Batch(a.m.startBusy(), a.storeCmd(tok))
		}
		var c tea.Cmd
		a.input, c = a.input.Update(m)
		return c
	}
	switch m.String() {
	case "v":
		if !a.stored {
			a.fail(errors.New("no token is stored yet; press n to add one"))
			return nil
		}
		a.busy, a.msg = "Verifying the stored token…", ""
		return tea.Batch(a.m.startBusy(), a.verifyCmd())
	case "n":
		a.entering, a.msg = true, ""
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
		return nil, fmt.Errorf("the token is not active (status %q); create a new one", ts.Status)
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

func (a *authView) verifyCmd() tea.Cmd {
	s, ctx, verify := a.m.o.Secrets, a.m.ctx, a.verify
	return func() tea.Msg {
		b, err := s.Get(secrets.CloudflareToken)
		if err != nil {
			return authVerifyMsg{err: err}
		}
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		zones, err := verify(c, strings.TrimSpace(string(b)))
		return authVerifyMsg{zones: zones, err: err}
	}
}

// storeCmd verifies the token and only then stores it.
func (a *authView) storeCmd(tok string) tea.Cmd {
	s, ctx, verify := a.m.o.Secrets, a.m.ctx, a.verify
	return func() tea.Msg {
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		zones, err := verify(c, tok)
		if err != nil {
			return authVerifyMsg{err: fmt.Errorf("cloudflare rejected the token, so it was not stored: %w", err)}
		}
		if err := s.Put(secrets.CloudflareToken, []byte(tok)); err != nil {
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

// view renders the prompt for an inner width.
func (a *authView) view(inner int) []string {
	st := a.m.st
	w := inner - 2
	var out []string
	add := func(s string) { out = append(out, " "+s) }
	switch {
	case !a.loaded:
		add(st.dim.Render("Loading…"))
	case a.stored:
		add(st.ok.Render("A Cloudflare token is stored"))
		add(st.smoke.Render("Source    ") + st.text.Render(truncate(a.info.Source, w-10)))
		if !a.info.Modified.IsZero() {
			add(st.smoke.Render("Modified  ") + st.text.Render(a.info.Modified.Local().Format("2006-01-02 15:04:05")))
		}
	default:
		add(st.warn.Render("No Cloudflare token is stored yet"))
	}
	if a.verified {
		add("")
		add(st.ok.Render(fmt.Sprintf("Active. It can reach %d zone(s)", len(a.zones))))
		for _, z := range a.zones {
			add("  " + st.text.Render(truncate(z, w-2)))
		}
	}
	if a.entering {
		add("")
		add(st.title.Render("Add a token"))
		add(st.text.Render("1. Open this link and create the token (Zone:Read and DNS:Edit):"))
		url := cloudflare.TokenTemplateURL(tokenName())
		for len(url) > 0 {
			n := min(len(url), max(10, w-3))
			add("   " + st.smoke.Render(url[:n]))
			url = url[n:]
		}
		add(st.text.Render("2. Paste the token here. It stays hidden:"))
		add("   " + a.input.View())
		add(st.dim.Render("enter verify and store   esc cancel"))
	} else {
		add("")
		add(st.key.Render("<n>") + " " + st.smoke.Render("new token") + "   " + st.key.Render("<v>") + " " + st.smoke.Render("verify stored token") + "   " + st.key.Render("<esc>") + " " + st.smoke.Render("back"))
	}
	if a.busy != "" {
		add("")
		add(st.text.Render(a.busy))
	}
	if a.msg != "" {
		add("")
		s := st.ok
		if a.isErr {
			s = st.bad
		}
		for _, l := range wrap(a.msg, w) {
			add(s.Render(l))
		}
	}
	return out
}

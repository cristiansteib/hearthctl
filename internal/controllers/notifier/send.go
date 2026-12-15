package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/telegram"
)

// sendError is a failed delivery. It never contains the token (the bot
// token is part of Telegram's URL: transport errors are reduced to their
// cause).
type sendError struct {
	msg        string
	retryAfter time.Duration
	auth       bool
}

func (e *sendError) Error() string             { return e.msg }
func (e *sendError) RetryAfter() time.Duration { return e.retryAfter }

// scrub drops the request URL from a transport error.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return &sendError{msg: ue.Op + ": " + ue.Err.Error()}
	}
	return err
}

// telegramMax keeps a message under Telegram's 4096-character limit.
const telegramMax = telegram.MaxText

// telegramText renders events as one message, oldest first. Repeats of a
// controller/reason are folded into one line with their count and the
// latest message; entries that do not fit are summarised at the end.
func telegramText(host string, evs []runtime.Event) string {
	type group struct {
		first, last runtime.Event
		n           int
	}
	var groups []*group
	byKey := map[string]*group{}
	for _, e := range evs {
		key := e.Controller + "/" + e.Reason + "/" + string(e.Kind)
		if isNotification(e) {
			key += "/" + e.Message
		}
		if g := byKey[key]; g != nil {
			g.last, g.n = e, g.n+1
			continue
		}
		g := &group{first: e, last: e, n: 1}
		byKey[key] = g
		groups = append(groups, g)
	}
	var b strings.Builder
	shown := 0
	for _, g := range groups {
		entry := telegramEntry(host, g.last, g.n, len(evs) > 1)
		if shown == maxPerMessage || b.Len()+len(entry)+2 > telegramMax-80 {
			break
		}
		if shown > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(entry)
		shown++
	}
	if rest := len(groups) - shown; rest > 0 {
		fmt.Fprintf(&b, "\n\n… and %d more (hearthctl get events)", rest)
	}
	return b.String()
}

// telegramEntry renders one (folded) event; it never exceeds telegramMax/2.
func telegramEntry(host string, e runtime.Event, n int, stamp bool) string {
	limit := 600
	if isNotification(e) {
		limit = runtime.MaxNotificationBytes
	}
	for {
		var b strings.Builder
		if isNotification(e) {
			icon := "💬"
			if e.Kind == runtime.EventWarning {
				icon = "⚠️"
			}
			fmt.Fprintf(&b, "%s <b>%s</b>\n%s", icon, html.EscapeString(host), html.EscapeString(truncate(e.Message, limit)))
		} else {
			icon := "✅"
			switch {
			case e.Kind == runtime.EventWarning:
				icon = "⚠️"
			case e.Reason == "Rebooted":
				icon = "🔄"
			case e.Reason == runtime.ReasonStarted:
				icon = "🟢"
			case !isRecovery(e):
				icon = "ℹ️"
			}
			fmt.Fprintf(&b, "%s <b>%s</b> · %s · %s", icon, html.EscapeString(host), html.EscapeString(e.Controller), html.EscapeString(e.Reason))
			if n > 1 {
				fmt.Fprintf(&b, " ×%d", n)
			}
			fmt.Fprintf(&b, "\n%s", html.EscapeString(truncate(e.Message, limit)))
		}
		if stamp || time.Since(e.Time) > 2*time.Minute {
			fmt.Fprintf(&b, "\n<i>%s</i>", e.Time.Local().Format("Jan 2 15:04:05"))
		}
		if b.Len() <= telegramMax/2 || limit <= 100 {
			return b.String()
		}
		limit /= 2 // escaping grew it: cut the text, never the markup
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8Start(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// postWebhook sends {"host": ..., "events": [...]} as JSON.
func postWebhook(ctx context.Context, hc *http.Client, u, host string, evs []runtime.Event) error {
	b, err := json.Marshal(map[string]any{"host": host, "events": evs})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return &sendError{msg: "webhook: bad URL"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "hearthctl-notifier")
	resp, err := hc.Do(req)
	if err != nil {
		return scrub(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		e := &sendError{msg: "webhook: HTTP " + strconv.Itoa(resp.StatusCode)}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			e.retryAfter = time.Duration(s) * time.Second
		}
		return e
	}
	return nil
}

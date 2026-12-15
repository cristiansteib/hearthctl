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
	"github.com/cristiansteib/hearthctl/internal/testhooks"
)

// TelegramAPIBase is the Bot API endpoint.
const TelegramAPIBase = "https://api.telegram.org"

func telegramBase() string {
	if v := testhooks.Getenv("HEARTHCTL_TELEGRAM_API_BASE"); v != "" {
		return v
	}
	return TelegramAPIBase
}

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

// Telegram talks to the Bot API.
type TelegramClient struct {
	Token string
	Base  string
	HTTP  *http.Client
}

func (t TelegramClient) call(ctx context.Context, method string, body any, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	base := t.Base
	if base == "" {
		base = telegramBase()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/bot"+t.Token+"/"+method, bytes.NewReader(b))
	if err != nil {
		return &sendError{msg: "telegram: bad request"}
	}
	req.Header.Set("Content-Type", "application/json")
	hc := t.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return scrub(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return scrub(err)
	}
	var r struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return &sendError{msg: fmt.Sprintf("telegram %s: HTTP %d", method, resp.StatusCode)}
	}
	if !r.OK {
		e := &sendError{msg: fmt.Sprintf("telegram %s: %s (HTTP %d)", method, r.Description, resp.StatusCode)}
		e.retryAfter = time.Duration(r.Parameters.RetryAfter) * time.Second
		e.auth = resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound
		return e
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

// Bot is what getMe returns.
type Bot struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

// GetMe verifies the token.
func (t TelegramClient) GetMe(ctx context.Context) (Bot, error) {
	var b Bot
	return b, t.call(ctx, "getMe", struct{}{}, &b)
}

// Chat is a chat the bot recently received a message from.
type Chat struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title,omitempty"`
	Name  string `json:"name,omitempty"`
}

// RecentChats lists the chats of the updates Telegram holds for the bot
// (send the bot a message first). It does not consume them.
func (t TelegramClient) RecentChats(ctx context.Context) ([]Chat, error) {
	var ups []struct {
		Message *struct {
			Chat struct {
				ID        int64  `json:"id"`
				Type      string `json:"type"`
				Title     string `json:"title"`
				Username  string `json:"username"`
				FirstName string `json:"first_name"`
			} `json:"chat"`
		} `json:"message"`
	}
	if err := t.call(ctx, "getUpdates", map[string]any{"limit": 50, "timeout": 0}, &ups); err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var out []Chat
	for _, u := range ups {
		if u.Message == nil || seen[u.Message.Chat.ID] {
			continue
		}
		c := u.Message.Chat
		seen[c.ID] = true
		name := c.Username
		if name == "" {
			name = c.FirstName
		}
		out = append(out, Chat{ID: c.ID, Type: c.Type, Title: c.Title, Name: name})
	}
	return out, nil
}

// SendMessage sends HTML text.
func (t TelegramClient) SendMessage(ctx context.Context, chatID, text string) error {
	return t.call(ctx, "sendMessage", map[string]any{
		"chat_id": chatID, "text": text, "parse_mode": "HTML", "disable_web_page_preview": true,
	}, nil)
}

// telegramText renders events as one message (Telegram allows 4096 chars).
func telegramText(host string, evs []runtime.Event) string {
	var b strings.Builder
	shown := evs
	if len(shown) > maxPerMessage {
		shown = shown[:maxPerMessage]
	}
	for i, e := range shown {
		if i > 0 {
			b.WriteString("\n\n")
		}
		if isNotification(e) {
			icon := "💬"
			if e.Kind == runtime.EventWarning {
				icon = "⚠️"
			}
			fmt.Fprintf(&b, "%s <b>%s</b>\n%s", icon, html.EscapeString(host), html.EscapeString(truncate(e.Message, runtime.MaxNotificationBytes)))
			continue
		}
		icon := "✅"
		switch {
		case e.Kind == runtime.EventWarning:
			icon = "⚠️"
		case e.Reason == "Rebooted":
			icon = "🔄"
		case !isRecovery(e):
			icon = "ℹ️"
		}
		fmt.Fprintf(&b, "%s <b>%s</b> · %s · %s\n%s", icon, html.EscapeString(host), html.EscapeString(e.Controller),
			html.EscapeString(e.Reason), html.EscapeString(truncate(e.Message, 600)))
		if len(evs) > 1 || time.Since(e.Time) > 2*time.Minute {
			fmt.Fprintf(&b, "\n<i>%s</i>", e.Time.Local().Format("Jan 2 15:04:05"))
		}
	}
	if n := len(evs) - len(shown); n > 0 {
		fmt.Fprintf(&b, "\n\n… and %d more (hearthctl get events)", n)
	}
	return b.String()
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

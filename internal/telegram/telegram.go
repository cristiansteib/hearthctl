// Package telegram is a minimal Telegram Bot API client: the few methods
// hearthctl uses, stdlib only. The bot token is part of every request URL,
// so errors never carry the URL (transport errors are reduced to their cause).
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/cristiansteib/hearthctl/internal/testhooks"
)

// APIBase is the Bot API endpoint.
const APIBase = "https://api.telegram.org"

// MaxText keeps a message under Telegram's 4096-character limit, with room.
const MaxText = 3900

func base() string {
	if v := testhooks.Getenv("HEARTHCTL_TELEGRAM_API_BASE"); v != "" {
		return v
	}
	return APIBase
}

// Error is a failed call. It never contains the token.
type Error struct {
	Method      string
	StatusCode  int // HTTP status; 0 for a transport error
	Description string
	retryAfter  time.Duration
}

func (e *Error) Error() string {
	if e.StatusCode == 0 {
		return "telegram " + e.Method + ": " + e.Description
	}
	return fmt.Sprintf("telegram %s: %s (HTTP %d)", e.Method, e.Description, e.StatusCode)
}

// RetryAfter is Telegram's flood-control hint (429), or 0.
func (e *Error) RetryAfter() time.Duration { return e.retryAfter }

// Unauthorized reports a revoked or wrong token.
func (e *Error) Unauthorized() bool {
	return e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusNotFound
}

// Conflict reports another reader of the bot's updates: a second getUpdates
// poller (another host using the same bot) or a webhook. A bot has one reader.
func (e *Error) Conflict() bool { return e.StatusCode == http.StatusConflict }

// IsConflict reports whether err is a Conflict.
func IsConflict(err error) bool {
	var te *Error
	return errors.As(err, &te) && te.Conflict()
}

// IsUnauthorized reports whether err means the token is not valid.
func IsUnauthorized(err error) bool {
	var te *Error
	return errors.As(err, &te) && te.Unauthorized()
}

// Client talks to the Bot API as one bot.
type Client struct {
	Token string
	Base  string       // default APIBase
	HTTP  *http.Client // default: 20s timeout
}

// Call invokes method with a JSON body and decodes the result into out.
func (c Client) Call(ctx context.Context, method string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return c.do(ctx, method, "application/json", bytes.NewReader(b), out)
}

// do posts one request and decodes the result into out.
func (c Client) do(ctx context.Context, method, contentType string, body io.Reader, out any) error {
	bs := c.Base
	if bs == "" {
		bs = base()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, bs+"/bot"+c.Token+"/"+method, body)
	if err != nil {
		return &Error{Method: method, Description: "bad request"}
	}
	req.Header.Set("Content-Type", contentType)
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return &Error{Method: method, Description: Scrub(err).Error()}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return &Error{Method: method, Description: Scrub(err).Error()}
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
		return &Error{Method: method, StatusCode: resp.StatusCode, Description: "unreadable response"}
	}
	if !r.OK {
		return &Error{Method: method, StatusCode: resp.StatusCode, Description: r.Description,
			retryAfter: time.Duration(r.Parameters.RetryAfter) * time.Second}
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

// Scrub drops the request URL (which holds the token) from a transport error.
func Scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return errors.New(ue.Op + ": " + ue.Err.Error())
	}
	return err
}

// Bot is what getMe returns.
type Bot struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

// GetMe verifies the token.
func (c Client) GetMe(ctx context.Context) (Bot, error) {
	var b Bot
	return b, c.Call(ctx, "getMe", struct{}{}, &b)
}

// SendMessage sends HTML text; replyTo, when not 0, makes it a reply.
//
// topicID, when not 0, is the forum topic (message_thread_id) to write in.
func (c Client) SendMessage(ctx context.Context, chatID, text string, topicID, replyTo int64) error {
	_, err := c.Send(ctx, chatID, text, topicID, replyTo)
	return err
}

// Send is SendMessage returning the sent message's id (to edit it later).
func (c Client) Send(ctx context.Context, chatID, text string, topicID, replyTo int64) (int64, error) {
	m, err := c.SendFull(ctx, chatID, text, topicID, replyTo)
	return m.ID, err
}

// SendFull is SendMessage returning the sent message; a reply carries the
// message it answers (ReplyTo), with its real sender, date and text.
func (c Client) SendFull(ctx context.Context, chatID, text string, topicID, replyTo int64) (Message, error) {
	body := map[string]any{"chat_id": chatID, "text": text, "parse_mode": "HTML",
		"link_preview_options": map[string]bool{"is_disabled": true}}
	if topicID != 0 {
		body["message_thread_id"] = topicID
	}
	if replyTo != 0 {
		body["reply_parameters"] = map[string]any{"message_id": replyTo, "allow_sending_without_reply": true}
	}
	var m Message
	err := c.Call(ctx, "sendMessage", body, &m)
	return m, err
}

// Note posts plain text silently (no notification) in a chat's main thread
// (General, in a group with topics) and returns its id.
func (c Client) Note(ctx context.Context, chatID int64, text string) (int64, error) {
	var m struct {
		ID int64 `json:"message_id"`
	}
	err := c.Call(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text, "disable_notification": true}, &m)
	return m.ID, err
}

// EditText replaces the text (HTML) of a message the bot sent.
func (c Client) EditText(ctx context.Context, chatID, messageID int64, text string) error {
	return c.Call(ctx, "editMessageText", map[string]any{"chat_id": chatID, "message_id": messageID, "text": text,
		"parse_mode": "HTML", "link_preview_options": map[string]bool{"is_disabled": true}}, nil)
}

// React sets the bot's reaction on a message: one of Telegram's standard
// reaction emoji (👀, 👌, 👍, ...); "" removes it.
func (c Client) React(ctx context.Context, chatID, messageID int64, emoji string) error {
	r := []map[string]string{}
	if emoji != "" {
		r = append(r, map[string]string{"type": "emoji", "emoji": emoji})
	}
	return c.Call(ctx, "setMessageReaction", map[string]any{"chat_id": chatID, "message_id": messageID, "reaction": r}, nil)
}

// Pin pins a message without notifying the members.
func (c Client) Pin(ctx context.Context, chatID, messageID int64) error {
	return c.Call(ctx, "pinChatMessage", map[string]any{"chat_id": chatID, "message_id": messageID, "disable_notification": true}, nil)
}

// Unpin unpins one message.
func (c Client) Unpin(ctx context.Context, chatID, messageID int64) error {
	return c.Call(ctx, "unpinChatMessage", map[string]any{"chat_id": chatID, "message_id": messageID}, nil)
}

// Delete deletes a message.
func (c Client) Delete(ctx context.Context, chatID, messageID int64) error {
	return c.Call(ctx, "deleteMessage", map[string]any{"chat_id": chatID, "message_id": messageID}, nil)
}

// Command is one entry of the bot's command menu.
type Command struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// SetMyCommands sets the menu shown when typing "/".
func (c Client) SetMyCommands(ctx context.Context, cmds []Command) error {
	return c.Call(ctx, "setMyCommands", map[string]any{"commands": cmds}, nil)
}

// User is a message's sender.
type User struct {
	ID       int64  `json:"id"`
	IsBot    bool   `json:"is_bot"`
	Username string `json:"username"`
	First    string `json:"first_name"`
}

// Chat is where a message was sent.
type Chat struct {
	ID       int64  `json:"id"`
	Type     string `json:"type"`               // private, group, supergroup, channel
	IsForum  bool   `json:"is_forum,omitempty"` // a group with topics
	Title    string `json:"title,omitempty"`
	Username string `json:"username,omitempty"`
	First    string `json:"first_name,omitempty"`
}

// Message is the part of a message hearthctl reads.
type Message struct {
	ID   int64  `json:"message_id"`
	From *User  `json:"from"`
	Chat Chat   `json:"chat"`
	Date int64  `json:"date"`
	Text string `json:"text"`
	// TopicID is the forum topic (message_thread_id) when IsTopic; a message
	// in a forum's General topic has none.
	TopicID int64 `json:"message_thread_id,omitempty"`
	IsTopic bool  `json:"is_topic_message,omitempty"`
	// Pinned is set on the service message that says a message was pinned.
	Pinned *Message `json:"pinned_message,omitempty"`
	// ReplyTo is the message this one answers, as Telegram has it.
	ReplyTo *Message `json:"reply_to_message,omitempty"`
}

// Update is one incoming update (only messages are asked for).
type Update struct {
	ID      int64    `json:"update_id"`
	Message *Message `json:"message"`
	// MyChatMember: the bot was added to, or removed from, a chat.
	MyChatMember *MemberUpdate `json:"my_chat_member"`
}

// MemberUpdate is a change of the bot's membership in a chat.
type MemberUpdate struct {
	Chat Chat  `json:"chat"`
	From *User `json:"from"`
	New  struct {
		Status string `json:"status"` // member, administrator, left, kicked, ...
	} `json:"new_chat_member"`
}

// Joined says whether the bot is now in the chat.
func (m MemberUpdate) Joined() bool {
	return m.New.Status == "member" || m.New.Status == "administrator" || m.New.Status == "restricted"
}

// LeaveChat makes the bot leave a group or channel.
func (c Client) LeaveChat(ctx context.Context, chatID int64) error {
	return c.Call(ctx, "leaveChat", map[string]any{"chat_id": chatID}, nil)
}

// GetUpdates long-polls for messages after offset (wait: the long-poll time;
// the client's HTTP timeout must be longer). Reading confirms the updates
// before offset: a bot has a single reader.
func (c Client) GetUpdates(ctx context.Context, offset int64, wait time.Duration) ([]Update, error) {
	var ups []Update
	return ups, c.Call(ctx, "getUpdates", map[string]any{
		"offset": offset, "timeout": int(wait / time.Second), "limit": 20, "allowed_updates": []string{"message", "my_chat_member"},
	}, &ups)
}

// RecentChat is a chat the bot recently received a message from.
type RecentChat struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title,omitempty"`
	Name  string `json:"name,omitempty"`
}

// RecentChats lists the chats of the updates Telegram holds for the bot
// (send the bot a message first). It does not consume them.
func (c Client) RecentChats(ctx context.Context) ([]RecentChat, error) {
	var ups []Update
	if err := c.Call(ctx, "getUpdates", map[string]any{"limit": 50, "timeout": 0}, &ups); err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var out []RecentChat
	for _, u := range ups {
		if u.Message == nil || seen[u.Message.Chat.ID] {
			continue
		}
		ch := u.Message.Chat
		seen[ch.ID] = true
		name := ch.Username
		if name == "" {
			name = ch.First
		}
		out = append(out, RecentChat{ID: ch.ID, Type: ch.Type, Title: ch.Title, Name: name})
	}
	return out, nil
}

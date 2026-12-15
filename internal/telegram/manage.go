package telegram

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"math/rand/v2"
	"mime/multipart"
	"slices"
	"strings"
)

// Icon is hearthctl's icon (JPEG), for the bot's profile and the group.
//
//go:embed assets/icon.jpg
var Icon []byte

// callFile invokes method with form fields and one JPEG file attached as
// attach://file (fields may refer to it).
func (c Client) callFile(ctx context.Context, method string, fields map[string]string, file []byte) error {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			return err
		}
	}
	fw, err := w.CreateFormFile("file", "icon.jpg")
	if err != nil {
		return err
	}
	if _, err := fw.Write(file); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.do(ctx, method, w.FormDataContentType(), &b, nil)
}

// SetProfile gives the bot its photo, descriptions and command menu.
func (c Client) SetProfile(ctx context.Context, description, short string, cmds []Command, photo []byte) error {
	if err := c.Call(ctx, "setMyDescription", map[string]any{"description": description}, nil); err != nil {
		return err
	}
	if err := c.Call(ctx, "setMyShortDescription", map[string]any{"short_description": short}, nil); err != nil {
		return err
	}
	if err := c.SetMyCommands(ctx, cmds); err != nil {
		return err
	}
	ph, _ := json.Marshal(map[string]string{"type": "static", "photo": "attach://file"})
	return c.callFile(ctx, "setMyProfilePhoto", map[string]string{"photo": string(ph)}, photo)
}

// SetChatPhoto sets a group's photo (the bot needs the "change group info"
// right).
func (c Client) SetChatPhoto(ctx context.Context, chatID int64, photo []byte) error {
	return c.callFile(ctx, "setChatPhoto", map[string]string{"chat_id": itoa(chatID), "photo": "attach://file"}, photo)
}

// ChatInfo is the part of getChat hearthctl reads.
type ChatInfo struct {
	ID      int64     `json:"id"`
	Type    string    `json:"type"`
	Title   string    `json:"title"`
	IsForum bool      `json:"is_forum"`
	Photo   *struct{} `json:"photo"`
	// Pinned is the most recent pinned message (by sending date).
	Pinned *Message `json:"pinned_message"`
}

// GetChat reads a chat.
func (c Client) GetChat(ctx context.Context, chatID int64) (ChatInfo, error) {
	var ci ChatInfo
	return ci, c.Call(ctx, "getChat", map[string]any{"chat_id": chatID}, &ci)
}

// Rights is the bot's membership in a group.
type Rights struct {
	Status          string `json:"status"`
	CanManageTopics bool   `json:"can_manage_topics"`
	CanChangeInfo   bool   `json:"can_change_info"`
	CanPin          bool   `json:"can_pin_messages"`
	CanDelete       bool   `json:"can_delete_messages"`
}

// MyRights reads the bot's own rights in a chat.
func (c Client) MyRights(ctx context.Context, chatID, botID int64) (Rights, error) {
	var r Rights
	return r, c.Call(ctx, "getChatMember", map[string]any{"chat_id": chatID, "user_id": botID}, &r)
}

// IconPool are the topic icons a node picks from (Telegram allows only
// its own set; these suit a server).
var IconPool = []string{"💻", "📱", "🏠", "⚡", "💡", "🔭", "🔬", "🤖", "🧠", "🧪", "🧮", "🖨", "🚂", "🛥",
	"🏔", "🏕", "⛅", "🦄", "🐈", "🦮", "🔮", "⭐", "💎", "🎩", "☕", "🐟", "🎨", "🚗", "✈", "🎓"}

// TopicIcon is an icon a forum topic may use.
type TopicIcon struct {
	Emoji         string `json:"emoji"`
	CustomEmojiID string `json:"custom_emoji_id"`
}

// TopicIcons lists the icons Telegram allows for forum topics.
func (c Client) TopicIcons(ctx context.Context) ([]TopicIcon, error) {
	var out []TopicIcon
	return out, c.Call(ctx, "getForumTopicIconStickers", struct{}{}, &out)
}

// RandomIcon picks an icon from IconPool that Telegram offers (emoji
// variation selectors aside); ok is false when none is offered.
func RandomIcon(icons []TopicIcon, pick func(n int) int) (TopicIcon, bool) {
	var ok []TopicIcon
	for _, ic := range icons {
		e := strings.TrimSuffix(ic.Emoji, "\ufe0f")
		if slices.Contains(IconPool, e) {
			ok = append(ok, ic)
		}
	}
	if len(ok) == 0 {
		return TopicIcon{}, false
	}
	return ok[pick(len(ok))], true
}

// CreateTopic creates a forum topic with a random icon (when Telegram
// offers one) and returns its id.
func (c Client) CreateTopic(ctx context.Context, chatID int64, name string) (int64, error) {
	body := map[string]any{"chat_id": chatID, "name": name}
	if icons, err := c.TopicIcons(ctx); err == nil {
		if ic, ok := RandomIcon(icons, rand.IntN); ok {
			body["icon_custom_emoji_id"] = ic.CustomEmojiID
		}
	}
	var t struct {
		ID int64 `json:"message_thread_id"`
	}
	return t.ID, c.Call(ctx, "createForumTopic", body, &t)
}

// SetTopicIcon changes a forum topic's icon (the bot needs "manage topics").
func (c Client) SetTopicIcon(ctx context.Context, chatID, topicID int64, customEmojiID string) error {
	err := c.Call(ctx, "editForumTopic", map[string]any{"chat_id": chatID, "message_thread_id": topicID,
		"icon_custom_emoji_id": customEmojiID}, nil)
	if err != nil && strings.Contains(err.Error(), "TOPIC_NOT_MODIFIED") {
		return nil
	}
	return err
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

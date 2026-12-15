package telegram

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"mime/multipart"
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

// CreateTopic creates a forum topic and returns its id. icon is an emoji
// that Telegram offers as a topic icon (🖥, 💻, ...); unknown ones are
// skipped.
func (c Client) CreateTopic(ctx context.Context, chatID int64, name, icon string) (int64, error) {
	body := map[string]any{"chat_id": chatID, "name": name}
	var stickers []struct {
		Emoji         string `json:"emoji"`
		CustomEmojiID string `json:"custom_emoji_id"`
	}
	if icon != "" && c.Call(ctx, "getForumTopicIconStickers", struct{}{}, &stickers) == nil {
		for _, s := range stickers {
			if strings.HasPrefix(s.Emoji, icon) {
				body["icon_custom_emoji_id"] = s.CustomEmojiID
				break
			}
		}
	}
	var t struct {
		ID int64 `json:"message_thread_id"`
	}
	return t.ID, c.Call(ctx, "createForumTopic", body, &t)
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Package bot is the chat bot controller: it answers commands sent to this
// node's Telegram bot (/status, /node, /ip, /events, /reconcile, /check) for
// the allowed users.
//
// A Telegram bot has a single reader of its incoming messages: two hosts
// polling the same bot cancel each other (HTTP 409). So every node that
// answers commands has its own bot; put them all in one group to talk to the
// fleet (/status there is answered by every node, /status@<bot> by one).
//
// In a group with topics (a forum), give each node a topic (spec.group): its
// bot answers in its own topic and in General, and ignores the other nodes'
// topics, so /status in a node's topic gets one reply and in General a roll
// call. The node's alerts can go to the same topic (receiver topicID).
// Sending (the notifier) has no such limit: any number of hosts can send
// through one bot.
//
// It runs in the daemon (one long-poll request at a time, a few KiB) and only
// runs fixed commands; it never runs a shell.
package bot

import (
	"errors"
	"fmt"
	"regexp"
	"time"
)

const (
	Name        = "bot"
	Description = "Answer commands from Telegram (/status, /node, /ip, /events, /reconcile) for allowed users"

	// DefaultTokenSecret is the secret `hearthctl auth telegram` stores.
	DefaultTokenSecret = "telegram-bot-token"
)

// Spec is the bot controller's desired state.
type Spec struct {
	// BotTokenSecretRef names the stored secret with this node's bot token
	// (default telegram-bot-token). One bot per node: see the package doc.
	BotTokenSecretRef string `yaml:"botTokenSecretRef,omitempty" json:"botTokenSecretRef,omitempty"`
	// AllowedUsers are the Telegram user ids allowed to send commands
	// (required, unless pairing). Everyone else is ignored without a reply.
	AllowedUsers []int64 `yaml:"allowedUsers" json:"allowedUsers"`
	// Reconcile allows /reconcile <controller> (default true). The read-only
	// commands and /check (a dry run) are always allowed.
	Reconcile *bool `yaml:"reconcile,omitempty" json:"reconcile,omitempty"`
	// Group is the one group the bot answers in (private chats with allowed
	// users always work). Without it the bot answers in no group, and it
	// leaves any group it is added to other than this one.
	Group *Group `yaml:"group,omitempty" json:"group,omitempty"`
	// Pairing is set by `hearthctl telegram setup` for a few minutes: whoever
	// sends /pair <code> becomes the owner (allowed user), and the chat it is
	// sent in (a group topic, or a private chat) becomes the bot's place.
	Pairing *Pairing `yaml:"pairing,omitempty" json:"pairing,omitempty"`
}

// Pairing is a one-time pairing code (only its hash is stored).
type Pairing struct {
	CodeHash string    `yaml:"codeHash" json:"codeHash"` // sha256 of the code, hex
	Expires  time.Time `yaml:"expires" json:"expires"`
}

// active says whether the pairing can still be used.
func (p *Pairing) active(now time.Time) bool { return p != nil && now.Before(p.Expires) }

// Group is the fleet group.
type Group struct {
	// ChatID is the group's id (negative, -100...).
	ChatID int64 `yaml:"chatID" json:"chatID"`
	// TopicID is this node's topic in a group with topics: the bot answers
	// there and in General, not in other topics (unless named: /status@bot).
	TopicID int64 `yaml:"topicID,omitempty" json:"topicID,omitempty"`
}

// DefaultSpec returns the spec used when fields are omitted.
func DefaultSpec() Spec { return Spec{AllowedUsers: []int64{}} }

func (s Spec) withDefaults() Spec {
	if s.BotTokenSecretRef == "" {
		s.BotTokenSecretRef = DefaultTokenSecret
	}
	if s.Reconcile == nil {
		t := true
		s.Reconcile = &t
	}
	return s
}

var (
	secretNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	hashRe       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Validate checks the spec without I/O.
func (s Spec) Validate() error {
	var errs []error
	if len(s.AllowedUsers) == 0 && s.Pairing == nil {
		errs = append(errs, errors.New("allowedUsers: list the Telegram user ids allowed to send commands (`hearthctl auth telegram` shows yours after you message the bot)"))
	}
	for _, u := range s.AllowedUsers {
		if u <= 0 {
			errs = append(errs, fmt.Errorf("allowedUsers: %d is not a user id (groups are negative; list people)", u))
		}
	}
	if p := s.Pairing; p != nil && !hashRe.MatchString(p.CodeHash) {
		errs = append(errs, errors.New("pairing.codeHash: want a sha256 in hex (set by hearthctl telegram setup)"))
	}
	if g := s.Group; g != nil {
		if g.ChatID >= 0 {
			errs = append(errs, fmt.Errorf("group.chatID %d: a group id is negative (-100...)", g.ChatID))
		}
		if g.TopicID < 0 {
			errs = append(errs, fmt.Errorf("group.topicID %d: want a topic id (positive)", g.TopicID))
		}
	}
	if s.BotTokenSecretRef != "" && !secretNameRe.MatchString(s.BotTokenSecretRef) {
		errs = append(errs, fmt.Errorf("botTokenSecretRef %q: not a secret name", s.BotTokenSecretRef))
	}
	return errors.Join(errs...)
}

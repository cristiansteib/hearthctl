// Package bot is the chat bot controller: it answers commands sent to the
// fleet's Telegram bot (/status, /node, /ip, /events, /reconcile, /check,
// reboot) for the allowed users.
//
// One bot serves the whole fleet. A Telegram bot has a single reader of its
// incoming messages (two hosts polling the same bot cancel each other, HTTP
// 409), so one node is the leader: it reads the messages and answers those
// for itself. A command for another node (status@node2, c:reboot@node2, or
// a plain command in that node's topic) is relayed through the group
// itself: the leader pins the message, the members watch the group's pinned
// message (getChat, which any number of hosts may call) and the one it is
// for answers and unpins it. The nodes never talk to each other; Telegram is
// the only go-between, and a member acts only on a message whose sender
// (which Telegram reports, and nobody can forge) is an allowed user.
//
// It runs in the daemon (one long-poll request at a time, a few KiB) and only
// runs fixed commands; it never runs a shell.
package bot

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	Name        = "bot"
	Description = "Answer commands from Telegram (/status, /node, /ip, /events, /reconcile, reboot) for allowed users"

	// RoleLeader reads the bot's messages and relays the other nodes'
	// commands; RoleMember answers the commands relayed to it.
	RoleLeader = "leader"
	RoleMember = "member"

	// DefaultTokenSecret is the secret `hearthctl auth telegram` stores.
	DefaultTokenSecret = "telegram-bot-token"
)

// Spec is the bot controller's desired state.
type Spec struct {
	// Node is this node's name in the fleet: status@<node> (default: the
	// host name). Letters, digits, '-', '_' and '.'.
	Node string `yaml:"node,omitempty" json:"node,omitempty"`
	// Role is leader (default: reads the bot's messages) or member (needs
	// group; answers what the leader relays). One leader per bot.
	Role string `yaml:"role,omitempty" json:"role,omitempty"`
	// BotTokenSecretRef names the stored secret with the fleet's bot token
	// (default telegram-bot-token).
	BotTokenSecretRef string `yaml:"botTokenSecretRef,omitempty" json:"botTokenSecretRef,omitempty"`
	// AllowedUsers are the Telegram user ids allowed to send commands
	// (required, unless pairing). Everyone else is ignored without a reply.
	AllowedUsers []int64 `yaml:"allowedUsers" json:"allowedUsers"`
	// Reconcile allows /reconcile <controller> (default true). The read-only
	// commands and /check (a dry run) are always allowed.
	Reconcile *bool `yaml:"reconcile,omitempty" json:"reconcile,omitempty"`
	// Reboot allows reboot@<node> (default true): the node restarts through
	// a root helper (hearthctl-reboot.path) and says when it is back.
	Reboot *bool `yaml:"reboot,omitempty" json:"reboot,omitempty"`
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
	if s.Reboot == nil {
		t := true
		s.Reboot = &t
	}
	if s.Role == "" {
		s.Role = RoleLeader
	}
	if s.Node == "" {
		h, _ := os.Hostname()
		s.Node = strings.ToLower(h)
	}
	return s
}

var (
	secretNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	hashRe       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	nodeRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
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
	if s.Node != "" && (!nodeRe.MatchString(s.Node) || s.Node == "all") {
		errs = append(errs, fmt.Errorf("node %q: lowercase letters, digits, '.', '-' and '_' (and not \"all\")", s.Node))
	}
	switch s.Role {
	case "", RoleLeader:
	case RoleMember:
		if s.Group == nil {
			errs = append(errs, errors.New("role member: set group (the fleet group the leader relays commands through)"))
		}
		if s.Pairing != nil {
			errs = append(errs, errors.New("role member: pairing is the leader's (a member reads no messages)"))
		}
	default:
		errs = append(errs, fmt.Errorf("role %q: leader or member", s.Role))
	}
	if s.BotTokenSecretRef != "" && !secretNameRe.MatchString(s.BotTokenSecretRef) {
		errs = append(errs, fmt.Errorf("botTokenSecretRef %q: not a secret name", s.BotTokenSecretRef))
	}
	return errors.Join(errs...)
}

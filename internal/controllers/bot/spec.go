// Package bot is the chat bot controller: it answers commands sent to this
// node's Telegram bot (/status, /node, /ip, /events, /reconcile, /check) for
// the allowed users.
//
// A Telegram bot has a single reader of its incoming messages: two hosts
// polling the same bot cancel each other (HTTP 409). So every node that
// answers commands has its own bot; put them all in one group to talk to the
// fleet (/status there is answered by every node, /status@<bot> by one).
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
	// (required). Everyone else is ignored without a reply.
	AllowedUsers []int64 `yaml:"allowedUsers" json:"allowedUsers"`
	// Reconcile allows /reconcile <controller> (default true). The read-only
	// commands and /check (a dry run) are always allowed.
	Reconcile *bool `yaml:"reconcile,omitempty" json:"reconcile,omitempty"`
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

var secretNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Validate checks the spec without I/O.
func (s Spec) Validate() error {
	var errs []error
	if len(s.AllowedUsers) == 0 {
		errs = append(errs, errors.New("allowedUsers: list the Telegram user ids allowed to send commands (`hearthctl auth telegram` shows yours after you message the bot)"))
	}
	for _, u := range s.AllowedUsers {
		if u <= 0 {
			errs = append(errs, fmt.Errorf("allowedUsers: %d is not a user id (groups are negative; list people)", u))
		}
	}
	if s.BotTokenSecretRef != "" && !secretNameRe.MatchString(s.BotTokenSecretRef) {
		errs = append(errs, fmt.Errorf("botTokenSecretRef %q: not a secret name", s.BotTokenSecretRef))
	}
	return errors.Join(errs...)
}

// Package notifier sends hearthctl's events to people: Telegram, or any
// webhook. It watches the daemon's events (the daemon is the API server and
// wakes it on every new one), picks those each Receiver asks for and sends
// them, at least once: a cursor in its state file survives restarts, and a
// failed send is retried with backoff. It runs on demand: its process exists
// only while there is something to send.
//
// Credentials are never in the spec: a receiver names the stored secret
// (botTokenSecretRef), the daemon hands that secret, and only that one, to
// the notifier process when it asks.
package notifier

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/cristiansteib/hearthctl/internal/runtime"
)

const (
	Name        = "notifier"
	Description = "Send hearthctl events (warnings, recoveries, reboots) to Telegram or a webhook"

	// DefaultTelegramSecret is the secret `hearthctl auth telegram` stores.
	DefaultTelegramSecret = "telegram-bot-token"

	DefaultRepeatInterval = time.Hour
	// DefaultMinInterval batches what happens within a minute into one message.
	DefaultMinInterval = time.Minute
	// DefaultMaxPerHour caps the messages a receiver gets in an hour.
	DefaultMaxPerHour = 20
	// maxPerMessage bounds the events listed in one message.
	maxPerMessage = 15
)

// Spec is the notifier controller's desired state.
type Spec struct {
	// Node names this node in messages (default: the hostname); the bot's
	// spec.node, so alerts and replies use the same name.
	Node      string     `yaml:"node,omitempty" json:"node,omitempty"`
	Receivers []Receiver `yaml:"receivers" json:"receivers"`
}

// Receiver is one destination with its filter (the Receiver kind).
type Receiver struct {
	Name         string `yaml:"name" json:"name"`
	ReceiverSpec `yaml:",inline" json:",inline"`
}

// ReceiverSpec is a Receiver object's spec. Exactly one of Telegram and
// Webhook is set.
type ReceiverSpec struct {
	Telegram *Telegram `yaml:"telegram,omitempty" json:"telegram,omitempty"`
	Webhook  *Webhook  `yaml:"webhook,omitempty" json:"webhook,omitempty"`
	Match    Match     `yaml:"match,omitempty" json:"match,omitempty"`
	// RepeatInterval: an event with the same controller and reason as one
	// sent less than this ago is not sent again (default 1h).
	RepeatInterval time.Duration `yaml:"repeatInterval,omitempty" json:"repeatInterval,omitempty"`
	// MinInterval: at most one message per this interval; what happens in
	// between goes into the next message (default 1m, minimum 10s).
	MinInterval time.Duration `yaml:"minInterval,omitempty" json:"minInterval,omitempty"`
	// MaxPerHour caps the messages in any hour (default 20); past it, events
	// wait and are sent together as one digest.
	MaxPerHour int `yaml:"maxPerHour,omitempty" json:"maxPerHour,omitempty"`
}

// Telegram sends with a bot (create one with @BotFather).
type Telegram struct {
	// ChatID is the chat to write to: your user id for a private chat, or a
	// group's (negative) id. `hearthctl auth telegram` lists recent ones.
	ChatID string `yaml:"chatID" json:"chatID"`
	// BotTokenSecretRef names the stored secret holding the bot token
	// (default telegram-bot-token).
	BotTokenSecretRef string `yaml:"botTokenSecretRef,omitempty" json:"botTokenSecretRef,omitempty"`
	// TopicID is the topic to write in, in a group with topics (forum): the
	// number at the end of the topic's link (t.me/c/<group>/<topic>).
	TopicID int64 `yaml:"topicID,omitempty" json:"topicID,omitempty"`
}

// Webhook POSTs JSON. The URL may carry a token, so it can come from a
// stored secret instead of the spec.
type Webhook struct {
	URL          string `yaml:"url,omitempty" json:"url,omitempty"`
	URLSecretRef string `yaml:"urlSecretRef,omitempty" json:"urlSecretRef,omitempty"`
}

// Match selects the events a receiver gets. Every list holds shell
// patterns (path.Match: "*Resolved").
type Match struct {
	// Kinds: Warning and/or Normal (default [Warning]).
	Kinds []string `yaml:"kinds,omitempty" json:"kinds,omitempty"`
	// Reasons: events with these reasons are sent whatever their kind
	// (default [Rebooted, Started]: the host booted, hearthctl started).
	Reasons []string `yaml:"reasons,omitempty" json:"reasons,omitempty"`
	// ExcludeReasons are never sent (default [ReconcileFailed]: a single
	// failed attempt; persistent failures are sent as Failed).
	ExcludeReasons []string `yaml:"excludeReasons,omitempty" json:"excludeReasons,omitempty"`
	// Controllers limits the events to these controllers (default: all).
	Controllers []string `yaml:"controllers,omitempty" json:"controllers,omitempty"`
	// NoResolved turns off the recovery messages: by default, after a
	// warning was sent for a controller, its Recovered and *Resolved events
	// are sent too.
	NoResolved bool `yaml:"noResolved,omitempty" json:"noResolved,omitempty"`
}

// DefaultSpec returns the spec used when fields are omitted.
func DefaultSpec() Spec { return Spec{Receivers: []Receiver{}} }

func (m Match) withDefaults() Match {
	if m.Kinds == nil {
		m.Kinds = []string{string(runtime.EventWarning)}
	}
	if m.Reasons == nil {
		m.Reasons = []string{"Rebooted", runtime.ReasonStarted}
	}
	if m.ExcludeReasons == nil {
		m.ExcludeReasons = []string{"ReconcileFailed"}
	}
	return m
}

func (r ReceiverSpec) withDefaults() ReceiverSpec {
	r.Match = r.Match.withDefaults()
	if r.RepeatInterval == 0 {
		r.RepeatInterval = DefaultRepeatInterval
	}
	if r.MinInterval == 0 {
		r.MinInterval = DefaultMinInterval
	}
	if r.MaxPerHour == 0 {
		r.MaxPerHour = DefaultMaxPerHour
	}
	if r.Telegram != nil && r.Telegram.BotTokenSecretRef == "" {
		t := *r.Telegram
		t.BotTokenSecretRef = DefaultTelegramSecret
		r.Telegram = &t
	}
	return r
}

var (
	chatIDRe     = regexp.MustCompile(`^(-?[0-9]{1,20}|@[A-Za-z][A-Za-z0-9_]{4,31})$`)
	secretNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
)

// Validate checks one receiver's spec without I/O.
func (r ReceiverSpec) Validate() error {
	var errs []error
	switch {
	case r.Telegram == nil && r.Webhook == nil:
		errs = append(errs, errors.New("set telegram or webhook"))
	case r.Telegram != nil && r.Webhook != nil:
		errs = append(errs, errors.New("set only one of telegram and webhook"))
	}
	if t := r.Telegram; t != nil {
		if !chatIDRe.MatchString(t.ChatID) {
			errs = append(errs, fmt.Errorf("telegram.chatID %q: want a numeric chat id (or @channelname)", t.ChatID))
		}
		if t.TopicID < 0 {
			errs = append(errs, fmt.Errorf("telegram.topicID %d: want a topic id (positive)", t.TopicID))
		}
		if t.BotTokenSecretRef != "" && !secretNameRe.MatchString(t.BotTokenSecretRef) {
			errs = append(errs, fmt.Errorf("telegram.botTokenSecretRef %q: not a secret name", t.BotTokenSecretRef))
		}
	}
	if w := r.Webhook; w != nil {
		switch {
		case (w.URL == "") == (w.URLSecretRef == ""):
			errs = append(errs, errors.New("webhook: set exactly one of url and urlSecretRef"))
		case w.URL != "":
			if err := checkURL(w.URL); err != nil {
				errs = append(errs, fmt.Errorf("webhook.url: %w", err))
			}
		case !secretNameRe.MatchString(w.URLSecretRef):
			errs = append(errs, fmt.Errorf("webhook.urlSecretRef %q: not a secret name", w.URLSecretRef))
		}
	}
	for _, k := range r.Match.Kinds {
		if k != string(runtime.EventWarning) && k != string(runtime.EventNormal) {
			errs = append(errs, fmt.Errorf("match.kinds: %q: want Warning or Normal", k))
		}
	}
	for _, l := range [][]string{r.Match.Reasons, r.Match.ExcludeReasons, r.Match.Controllers} {
		for _, p := range l {
			if _, err := path.Match(p, ""); err != nil || p == "" {
				errs = append(errs, fmt.Errorf("match: bad pattern %q", p))
			}
		}
	}
	if r.RepeatInterval < 0 {
		errs = append(errs, errors.New("repeatInterval must not be negative"))
	}
	if r.MinInterval != 0 && (r.MinInterval < 10*time.Second || r.MinInterval > time.Hour) {
		errs = append(errs, errors.New("minInterval must be between 10s and 1h"))
	}
	if r.MaxPerHour < 0 || r.MaxPerHour > 300 {
		errs = append(errs, errors.New("maxPerHour must be between 1 and 300"))
	}
	return errors.Join(errs...)
}

// checkURL accepts https URLs (http only to localhost).
func checkURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return errors.New("not an absolute URL")
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"):
	default:
		return errors.New("use https (http only to localhost)")
	}
	return nil
}

// Validate checks the whole spec.
func (s Spec) Validate() error {
	var errs []error
	seen := map[string]bool{}
	for i, r := range s.Receivers {
		if r.Name == "" {
			errs = append(errs, fmt.Errorf("receivers[%d]: name is required", i))
		}
		if seen[r.Name] {
			errs = append(errs, fmt.Errorf("receivers: duplicate name %q", r.Name))
		}
		seen[r.Name] = true
		if err := r.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("receiver %s: %w", r.Name, err))
		}
	}
	return errors.Join(errs...)
}

// secretRefs returns the secrets the spec refers to.
func (s Spec) secretRefs() []string {
	var out []string
	for _, r := range s.Receivers {
		r.ReceiverSpec = r.withDefaults()
		if r.Telegram != nil {
			out = append(out, r.Telegram.BotTokenSecretRef)
		}
		if r.Webhook != nil && r.Webhook.URLSecretRef != "" {
			out = append(out, r.Webhook.URLSecretRef)
		}
	}
	return out
}

func matchAny(patterns []string, s string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, s); ok {
			return true
		}
	}
	return false
}

// openKey identifies a warning that a recovery can close.
func openKey(e runtime.Event) string { return e.Controller + "/" + e.Reason }

// closes reports whether recovery e closes the open warning key: Recovered
// closes every warning of its controller, <X>Resolved closes <X>.
func closes(e runtime.Event, key string) bool {
	if e.Reason == "Recovered" {
		return strings.HasPrefix(key, e.Controller+"/")
	}
	x, ok := strings.CutSuffix(e.Reason, "Resolved")
	return ok && key == e.Controller+"/"+x
}

// isRecovery reports the Normal events that close a warning.
func isRecovery(e runtime.Event) bool {
	return e.Kind == runtime.EventNormal && (e.Reason == "Recovered" || strings.HasSuffix(e.Reason, "Resolved"))
}

// isNotification reports a message sent with `hearthctl notify`.
func isNotification(e runtime.Event) bool {
	return e.Controller == runtime.NotifySource && e.Reason == runtime.ReasonNotification
}

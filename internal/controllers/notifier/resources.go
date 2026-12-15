package notifier

import (
	"encoding/json"

	"github.com/cristiansteib/hearthctl/internal/columns"
	"github.com/cristiansteib/hearthctl/internal/resources"
)

// KindReceiver is where the notifier sends events.
const KindReceiver = "Receiver"

const receiverTemplate = `apiVersion: hearthctl/v1
kind: Receiver
metadata:
  # lowercase letters, digits and '-'
  name: me
spec:
  telegram:
    # Your Telegram user id (private chat with the bot) or a group id.
    # ` + "`hearthctl auth telegram`" + ` stores the bot token and lists recent chats.
    chatID: "123456789"
    # The stored secret with the bot token; the notifier process can read
    # only the secrets its receivers name.
    botTokenSecretRef: telegram-bot-token
  # Which events to send (these are the defaults).
  match:
    kinds: [Warning]
    reasons: [Rebooted]
    excludeReasons: [ReconcileFailed]
  # Do not repeat the same controller/reason within this time.
  repeatInterval: 1h
`

func init() {
	resources.RegisterKind(resources.Kind{
		Name: KindReceiver, Plural: "receivers", ShortNames: []string{"rcv"},
		Description: "Where the notifier sends events: a Telegram chat or a webhook",
		Creatable:   true, Deletable: true,
		Template: func() string { return receiverTemplate },
		Columns: []resources.Column{
			{Name: "Name", MinWidth: 10, JSONPath: ".metadata.name"},
			{Name: "Status", MinWidth: 8,
				Expression: `!has(self.status) ? "Unknown" : self.status.ready ? "Ready" : "Failing"`,
				Health:     `value == "Ready" ? "ok" : value == "Failing" ? "bad" : "info"`},
			{Name: "Type", MinWidth: 8, Expression: `has(self.spec.telegram) ? "telegram" : "webhook"`},
			{Name: "Sent", Priority: 1, Type: columns.TypeInteger, JSONPath: ".status.sent"},
			{Name: "Last sent", Priority: 1, MinWidth: 9, Type: columns.TypeDate, JSONPath: ".status.lastSent"},
			{Name: "Pending", Priority: 2, Type: columns.TypeInteger, JSONPath: ".status.pending",
				Health: `value == "" || value == "0" ? "" : "warn"`},
			{Name: "Message", Priority: 1, MinWidth: 20, JSONPath: ".status.lastError"},
		},
	}, resources.NamedList[ReceiverSpec]{
		Kind: KindReceiver, Controller: Name, Key: "receivers",
		Defaults: func() any { return DefaultSpec() },
		Check:    func(_ string, s ReceiverSpec) error { return s.Validate() },
		Status: func(name string, d json.RawMessage) any {
			return resources.DetailsEntry(d, "receivers", name)
		},
	})
}

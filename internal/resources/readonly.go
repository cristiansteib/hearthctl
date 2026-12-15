package resources

import (
	"context"
	"fmt"

	"github.com/cristiansteib/hearthctl/internal/columns"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

func init() {
	RegisterKind(Kind{
		Name: KindEvent, Plural: "events", ShortNames: []string{"ev"}, ReadOnly: true,
		Description: "Something a controller did or noticed (newest first, kept by the daemon)",
		Columns: []Column{
			{Name: "Age", MinWidth: 4, Type: columns.TypeDate, JSONPath: ".metadata.created"},
			{Name: "Kind", MinWidth: 7, JSONPath: ".status.kind", Health: `value == "Warning" ? "warn" : ""`},
			{Name: "Controller", Priority: 1, MinWidth: 10, JSONPath: ".metadata.owner"},
			{Name: "Reason", MinWidth: 12, JSONPath: ".status.reason"},
			{Name: "Message", MinWidth: 30, JSONPath: ".status.message"},
			{Name: "Name", Priority: 3, MinWidth: 20, JSONPath: ".metadata.name"},
		},
	}, eventHandler{})

	RegisterKind(Kind{
		Name: KindSecret, Plural: "secrets", ShortNames: []string{"sec"}, ReadOnly: true,
		Description: "A stored credential (metadata only; values are never shown). Set with `hearthctl auth`",
		Columns: []Column{
			{Name: "Name", MinWidth: 16, JSONPath: ".metadata.name"},
			{Name: "Status", MinWidth: 7, Expression: `self.status.present ? "Present" : "Missing"`,
				Health: `value == "Present" ? "ok" : "warn"`},
			{Name: "Provider", Priority: 1, MinWidth: 10, JSONPath: ".status.provider"},
			{Name: "Source", Priority: 1, MinWidth: 6, JSONPath: ".status.source"},
			{Name: "Age", Priority: 2, MinWidth: 4, Type: columns.TypeDate, JSONPath: ".status.modified"},
		},
	}, secretHandler{})
}

type eventHandler struct{}

func (eventHandler) List(ctx context.Context, env *Env) ([]Object, error) {
	evs, err := env.Events(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(evs))
	seen := map[string]int{}
	for _, ev := range evs {
		t := ev.Time
		name := fmt.Sprintf("%s.%d", ev.Controller, t.UnixNano())
		if n := seen[name]; n > 0 {
			name = fmt.Sprintf("%s.%d", name, n)
		}
		seen[name]++
		out = append(out, Object{
			APIVersion: APIVersion, Kind: KindEvent,
			Metadata: Metadata{Name: name, Owner: ev.Controller, Created: &t},
			Status:   &EventStatus{Kind: string(ev.Kind), Controller: ev.Controller, Reason: ev.Reason, Message: ev.Message},
		})
	}
	return out, nil
}

func (eventHandler) Apply(context.Context, *Env, *config.Doc, Object) (ApplyResult, error) {
	return ApplyResult{}, ErrReadOnly
}

func (eventHandler) Delete(context.Context, *Env, *config.Doc, string) (ApplyResult, error) {
	return ApplyResult{}, ErrReadOnly
}

// knownSecrets are always listed, present or not.
var knownSecrets = map[string]string{secrets.CloudflareToken: "cloudflare", "telegram-bot-token": "telegram"}

type secretHandler struct{}

func (secretHandler) List(ctx context.Context, env *Env) ([]Object, error) {
	infos, err := env.SecretInfos(ctx)
	if err != nil {
		return nil, err
	}
	byName := map[string]*SecretStatus{}
	for n, p := range knownSecrets {
		byName[n] = &SecretStatus{Provider: p, SetWith: "hearthctl auth " + p}
	}
	for _, i := range infos {
		st := byName[i.Name]
		if st == nil {
			st = &SecretStatus{}
			byName[i.Name] = st
		}
		m := i.Modified
		st.Present, st.Source = true, i.Source
		if !m.IsZero() {
			st.Modified = &m
		}
	}
	out := make([]Object, 0, len(byName))
	for n, st := range byName {
		out = append(out, Object{APIVersion: APIVersion, Kind: KindSecret, Metadata: Metadata{Name: n}, Status: st})
	}
	return out, nil
}

func (secretHandler) Apply(context.Context, *Env, *config.Doc, Object) (ApplyResult, error) {
	return ApplyResult{}, ErrReadOnly
}

func (secretHandler) Delete(context.Context, *Env, *config.Doc, string) (ApplyResult, error) {
	return ApplyResult{}, ErrReadOnly
}

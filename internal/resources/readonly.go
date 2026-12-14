package resources

import (
	"context"
	"fmt"
	"time"

	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Age renders how long ago t was ("3m", "2h", "5d"); "" for nil/zero.
func Age(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	d := time.Since(*t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func eventStatus(o Object) *EventStatus {
	st, _ := o.Status.(*EventStatus)
	if st == nil {
		return &EventStatus{}
	}
	return st
}

func secretStatus(o Object) *SecretStatus {
	st, _ := o.Status.(*SecretStatus)
	if st == nil {
		return &SecretStatus{}
	}
	return st
}

func init() {
	RegisterKind(Kind{
		Name: KindEvent, Plural: "events", ShortNames: []string{"ev"}, ReadOnly: true,
		Description: "Something a controller did or noticed (newest first, kept by the daemon)",
		Columns: []Column{
			{Name: "Age", Priority: 0, MinWidth: 4, Value: func(o Object) string { return Age(o.Metadata.Created) }},
			{Name: "Kind", Priority: 0, MinWidth: 7, Value: func(o Object) string { return eventStatus(o).Kind },
				Health: func(o Object) string {
					if eventStatus(o).Kind == "Warning" {
						return "warn"
					}
					return ""
				}},
			{Name: "Controller", Priority: 1, MinWidth: 10, Value: func(o Object) string { return o.Metadata.Owner }},
			{Name: "Reason", Priority: 0, MinWidth: 12, Value: func(o Object) string { return eventStatus(o).Reason }},
			{Name: "Message", Priority: 0, MinWidth: 30, Value: func(o Object) string { return eventStatus(o).Message }},
			{Name: "Name", Priority: 3, MinWidth: 20, Value: func(o Object) string { return o.Metadata.Name }},
		},
	}, eventHandler{})

	RegisterKind(Kind{
		Name: KindSecret, Plural: "secrets", ShortNames: []string{"sec"}, ReadOnly: true,
		Description: "A stored credential (metadata only; values are never shown). Set with `hearthctl auth`",
		Columns: []Column{
			{Name: "Name", Priority: 0, MinWidth: 16, Value: func(o Object) string { return o.Metadata.Name }},
			{Name: "Status", Priority: 0, MinWidth: 7, Value: func(o Object) string {
				if secretStatus(o).Present {
					return "Present"
				}
				return "Missing"
			}, Health: func(o Object) string {
				if secretStatus(o).Present {
					return "ok"
				}
				return "warn"
			}},
			{Name: "Provider", Priority: 1, MinWidth: 10, Value: func(o Object) string { return secretStatus(o).Provider }},
			{Name: "Source", Priority: 1, MinWidth: 6, Value: func(o Object) string { return secretStatus(o).Source }},
			{Name: "Age", Priority: 2, MinWidth: 4, Value: func(o Object) string { return Age(secretStatus(o).Modified) }},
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
var knownSecrets = map[string]string{secrets.CloudflareToken: "cloudflare"}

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

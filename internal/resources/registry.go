package resources

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/cristiansteib/hearthctl/internal/config"
)

// Handler implements one kind on top of the config file and the daemon.
// The store calls List outside the config lock with a fresh Env; Apply and
// Delete run inside one config.Update (the doc is the file being edited) and
// must only touch the part of the document their kind owns, keeping
// comments. They report created/configured/unchanged/deleted in the result's
// Action (Kind, Name and DryRun are filled by the store) and call Env.Touch
// for every controller whose spec they changed, so the store validates it.
type Handler interface {
	List(ctx context.Context, env *Env) ([]Object, error)
	Apply(ctx context.Context, env *Env, doc *config.Doc, obj Object) (ApplyResult, error)
	Delete(ctx context.Context, env *Env, doc *config.Doc, name string) (ApplyResult, error)
}

// Preparer is optionally implemented by a Handler that needs I/O before
// applying (e.g. Cloudflare zone discovery). Prepare runs outside the config
// lock and returns the object to apply.
type Preparer interface {
	Prepare(ctx context.Context, env *Env, obj Object) (Object, error)
}

// SpecKeysOwner is optionally implemented by a Handler whose objects live
// inside a controller's spec (ddns records). The Controller kind leaves
// those keys out of spec.settings and refuses them on apply.
type SpecKeysOwner interface {
	OwnedSpecKeys() (controller string, keys []string)
}

// Owned is optionally implemented by a Handler whose kind belongs to one
// controller (DNSRecord → ddns). MCP feature servers expose get/apply
// pre-scoped to the kinds their controller owns.
type Owned interface {
	Owner() string
}

type registration struct {
	kind    Kind
	handler Handler
}

var (
	regMu sync.RWMutex
	kinds = map[string]registration{}
)

// RegisterKind adds a kind. Call it from init(); a duplicate name panics.
// Its columns are compiled on first use, not here, so processes that never
// print a table (the daemon, controller processes) do not pay for CEL;
// TestRegisteredColumnsCompile checks them.
func RegisterKind(k Kind, h Handler) {
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := kinds[k.Name]; dup {
		panic("resources: duplicate kind " + k.Name)
	}
	kinds[k.Name] = registration{kind: k, handler: h}
}

// RegisteredKinds returns every registered kind, sorted by name.
func RegisteredKinds() []Kind {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]Kind, 0, len(kinds))
	for _, r := range kinds {
		out = append(out, r.kind)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// lookup resolves a kind by name, plural, singular or short name (case-insensitive).
func lookup(name string) (registration, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	n := strings.ToLower(strings.TrimSpace(name))
	for _, r := range kinds {
		k := r.kind
		if n == strings.ToLower(k.Name) || n == strings.ToLower(k.Plural) {
			return r, true
		}
		for _, s := range k.ShortNames {
			if n == strings.ToLower(s) {
				return r, true
			}
		}
	}
	return registration{}, false
}

// KindsOwnedBy returns the kinds whose handler reports controller as owner.
func KindsOwnedBy(controller string) []Kind {
	regMu.RLock()
	defer regMu.RUnlock()
	var out []Kind
	for _, r := range kinds {
		if o, ok := r.handler.(Owned); ok && o.Owner() == controller {
			out = append(out, r.kind)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ownedSpecKeys returns the spec keys of controller that other kinds own.
func ownedSpecKeys(controller string) map[string]string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := map[string]string{}
	for _, r := range kinds {
		if o, ok := r.handler.(SpecKeysOwner); ok {
			if c, keys := o.OwnedSpecKeys(); c == controller {
				for _, k := range keys {
					out[k] = r.kind.Name
				}
			}
		}
	}
	return out
}

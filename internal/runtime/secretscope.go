package runtime

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// ErrSecretNotReferenced: a controller asked for a secret its spec does not
// refer to.
var ErrSecretNotReferenced = errors.New("secret is not referenced by the controller's spec")

// errSecretsReadOnly: controllers read secrets; they never write them.
var errSecretsReadOnly = errors.New("controllers cannot change stored secrets")

// secretScope is the read-only view of the secrets store a controller gets,
// like a Kubernetes pod that mounts only the secrets its spec names: Get
// works for the names the current spec refers to (Registration.Secrets) and
// nothing else. Controller processes never open the store themselves; the
// daemon answers their requests through this scope.
type secretScope struct {
	store secrets.Store
	refs  func(decode func(any) error) ([]string, error)

	mu      sync.RWMutex
	allowed []string
}

func newSecretScope(store secrets.Store, reg Registration) *secretScope {
	return &secretScope{store: store, refs: reg.Secrets}
}

// update recomputes the allowed names from a spec (called with every spec
// the controller accepts).
func (s *secretScope) update(decode func(any) error) error {
	var names []string
	if s.refs != nil {
		var err error
		if names, err = s.refs(decode); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.allowed = names
	s.mu.Unlock()
	return nil
}

func (s *secretScope) check(name string) error {
	s.mu.RLock()
	ok := slices.Contains(s.allowed, name)
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrSecretNotReferenced, name)
	}
	if s.store == nil {
		return ErrNoSecrets
	}
	return nil
}

func (s *secretScope) Get(name string) ([]byte, error) {
	if err := s.check(name); err != nil {
		return nil, err
	}
	return s.store.Get(name)
}

func (s *secretScope) Stat(name string) (secrets.Info, error) {
	if err := s.check(name); err != nil {
		return secrets.Info{}, err
	}
	return s.store.Stat(name)
}

func (s *secretScope) Put(string, []byte) error      { return errSecretsReadOnly }
func (s *secretScope) Delete(string) error           { return errSecretsReadOnly }
func (s *secretScope) List() ([]secrets.Info, error) { return nil, errSecretsReadOnly }

var _ secrets.Store = (*secretScope)(nil)

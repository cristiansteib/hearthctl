package cli

import (
	"context"
	"errors"
	"time"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// daemonSecrets lets the TUI manage credentials as a non-root group member:
// writes and metadata go through the daemon API; Get (needed only to re-verify
// a stored token) falls back to the file store, which works for root/dev only.
type daemonSecrets struct {
	client api.Client
	file   secrets.Store
}

var _ secrets.Store = daemonSecrets{}

func ctx10() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}

func (d daemonSecrets) Get(name string) ([]byte, error) {
	b, err := d.file.Get(name)
	if err != nil && !errors.Is(err, secrets.ErrNotFound) {
		return nil, newErr(api.CodePermissionDenied, "run `hearthctl check ddns` to test the stored token through the daemon",
			"the stored token is only readable by the daemon")
	}
	return b, err
}

func (d daemonSecrets) Put(name string, value []byte) error {
	ctx, cancel := ctx10()
	defer cancel()
	_, err := d.client.PutSecret(ctx, name, string(value))
	return err
}

func (d daemonSecrets) Delete(name string) error {
	ctx, cancel := ctx10()
	defer cancel()
	return d.client.DeleteSecret(ctx, name)
}

func (d daemonSecrets) Stat(name string) (secrets.Info, error) {
	infos, err := d.List()
	if err != nil {
		return secrets.Info{}, err
	}
	for _, i := range infos {
		if i.Name == name {
			return i, nil
		}
	}
	return secrets.Info{}, secrets.ErrNotFound
}

func (d daemonSecrets) List() ([]secrets.Info, error) {
	ctx, cancel := ctx10()
	defer cancel()
	return d.client.ListSecrets(ctx)
}

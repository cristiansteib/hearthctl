package cli

import (
	"context"
	"errors"
	"os"
	"os/user"
	"strconv"
	"time"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Values of the "via" field in JSON outputs: how a command reached its data.
const (
	viaDaemon    = "daemon"
	viaFile      = "file"
	viaInProcess = "in-process"
)

// ServiceUser is the system user (and group) that runs the daemon.
const ServiceUser = "hearthctl"

// Seams for tests.
var (
	geteuid    = os.Geteuid
	lookupUser = user.Lookup
	chownFile  = func(f *os.File, uid, gid int) error { return f.Chown(uid, gid) }
)

// reachableDaemon returns a client when the daemon answers on the socket, nil
// (and no error) when it is simply not running, and the error otherwise
// (e.g. permission_denied on the socket).
func (e *cliEnv) reachableDaemon(ctx context.Context) (api.Client, error) {
	cl := e.client()
	hctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := cl.Health(hctx)
	if err == nil {
		return cl, nil
	}
	var ae *api.Error
	if errors.As(err, &ae) && ae.Code == api.CodeUnavailable {
		return nil, nil
	}
	return nil, err
}

// credBackend is where credentials are read and written: through the daemon
// (the normal path, works for any member of the hearthctl group) or directly
// on disk (root only, when the daemon is down).
type credBackend struct {
	via  string
	put  func(name string, value []byte) error
	del  func(name string) error
	stat func(name string) (secrets.Info, error)
}

// credentials picks the backend: daemon if reachable; else direct file access
// when running as root; else an `unavailable` error.
func (e *cliEnv) credentials(ctx context.Context) (*credBackend, error) {
	cl, err := e.reachableDaemon(ctx)
	if err != nil {
		return nil, err
	}
	if cl != nil {
		return &credBackend{
			via: viaDaemon,
			put: func(name string, v []byte) error {
				_, err := cl.PutSecret(ctx, name, string(v))
				return err
			},
			del: func(name string) error {
				err := cl.DeleteSecret(ctx, name)
				var ae *api.Error
				if errors.As(err, &ae) && ae.Code == api.CodeNotFound {
					return secrets.ErrNotFound
				}
				return err
			},
			stat: func(name string) (secrets.Info, error) {
				l, err := cl.ListSecrets(ctx)
				if err != nil {
					return secrets.Info{}, err
				}
				for _, i := range l {
					if i.Name == name {
						return i, nil
					}
				}
				return secrets.Info{}, secrets.ErrNotFound
			},
		}, nil
	}
	if geteuid() != 0 {
		return nil, newErr(api.CodeUnavailable,
			"start it with `sudo systemctl start hearthctl` (credentials are stored through the daemon), or run this command as root",
			"hearthctl daemon is not running, and only root may write credentials directly")
	}
	return e.fileCredentials(), nil
}

// fileCredentials accesses the secrets directory directly (root, or dev
// mode), symlink-safe. As root, the directory and every file written are
// fchowned to the service user (when it exists) so the daemon can read them.
func (e *cliEnv) fileCredentials() *credBackend {
	st := secrets.NewFileStore(e.paths().Secrets)
	if geteuid() == 0 {
		if uid, gid, ok := serviceIDs(); ok {
			st = st.WithFix(func(f *os.File) error { return chownFile(f, uid, gid) })
		}
	}
	return &credBackend{via: viaFile, put: st.Put, del: st.Delete, stat: st.Stat}
}

// serviceIDs returns the hearthctl user's uid and gid, if that user exists
// (it does not on dev machines).
func serviceIDs() (uid, gid int, ok bool) {
	u, err := lookupUser(ServiceUser)
	if err != nil {
		return 0, 0, false
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	return uid, gid, err1 == nil && err2 == nil
}

// statusBackend is like credentials but read-only: when the daemon is down it
// reads the secrets directory directly if this user may (root, dev mode), and
// reports `unavailable` otherwise.
func (e *cliEnv) statusBackend(ctx context.Context) (*credBackend, error) {
	cl, err := e.reachableDaemon(ctx)
	if err != nil {
		return nil, err
	}
	if cl != nil || geteuid() == 0 {
		return e.credentials(ctx)
	}
	fb := e.fileCredentials()
	if _, err := fb.stat(secrets.CloudflareToken); err != nil && !errors.Is(err, secrets.ErrNotFound) {
		return nil, newErr(api.CodeUnavailable,
			"start it with `sudo systemctl start hearthctl`, or run this command as root",
			"hearthctl daemon is not running and the credentials are not readable by this user")
	}
	return fb, nil
}

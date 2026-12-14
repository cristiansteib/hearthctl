package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/safefs"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Data key handling (see docs/DESIGN.md "Storage"): `install` creates the
// key, `auth rotate-key` replaces it; both root only. The key travels to
// systemd-creds on stdin and comes back on a pipe; it is never put in argv,
// the environment, a log line or a temp file, and buffers holding it are
// zeroed after use.

const (
	keyStorageTPM2 = "sealed with systemd-creds (tpm2)"
	keyStorageHost = "sealed with systemd-creds (host)"
	keyStorageFile = "key file (systemd-creds unavailable)"
	nextSuffix     = ".next" // new key written before a rotation commits
)

// pipeCommand runs name with stdin and returns its stdout; stderr goes into
// the error message.
func pipeCommand(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := osexec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		clear(out.Bytes())
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

type pipeFunc func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)

// unsealDataKey decrypts a systemd-creds credential (stdin -> stdout).
func unsealDataKey(ctx context.Context, pipe pipeFunc, sealed []byte) ([]byte, error) {
	return pipe(ctx, sealed, "systemd-creds", "decrypt", "--name="+secrets.DataKeyName, "-", "-")
}

var errNoSystemdCreds = errors.New("systemd-creds not found")

// sealKey encrypts key with `systemd-creds encrypt --with-key=auto` (TPM2
// and/or the host key), checks that it decrypts back, and reports which
// storage it got.
func (in *Installer) sealKey(ctx context.Context, key []byte) (sealed []byte, storage string, err error) {
	if in.Pipe == nil || !in.Has("systemd-creds") {
		return nil, "", errNoSystemdCreds
	}
	sealed, err = in.Pipe(ctx, key, "systemd-creds", "encrypt", "--with-key=auto", "--tpm2-pcrs=", "--name="+secrets.DataKeyName, "-", "-")
	if err != nil {
		return nil, "", err
	}
	back, err := unsealDataKey(ctx, in.Pipe, sealed)
	ok := err == nil && bytes.Equal(back, key)
	clear(back)
	if !ok {
		return nil, "", fmt.Errorf("systemd-creds: the sealed key does not decrypt back (%v)", err)
	}
	return sealed, in.sealedStorage(ctx), nil
}

func (in *Installer) sealedStorage(ctx context.Context) string {
	if in.Has("systemd-creds") && in.run(ctx, "systemd-creds", "has-tpm2") == nil {
		return keyStorageTPM2
	}
	return keyStorageHost
}

func fileStorage(sealErr error) string {
	if sealErr == nil || errors.Is(sealErr, errNoSystemdCreds) {
		return keyStorageFile
	}
	return strings.TrimSuffix(keyStorageFile, ")") + ": " + sealErr.Error() + ")"
}

// readKeyAt reads name in d (symlink-safe, one link) after checking through
// the descriptor that one of uids owns it: /etc/hearthctl is group-writable,
// so a group member could plant a key file there.
func (in *Installer) readKeyAt(d *safefs.Dir, name string, uids ...int) ([]byte, error) {
	f, err := d.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if u, _, ok := in.Owner(f); !ok || !slices.Contains(uids, u) {
		return nil, &safefs.UnsafeError{Path: f.Name(), Reason: fmt.Sprintf("is owned by uid %d, expected root or the %s user", u, ServiceUser)}
	}
	return io.ReadAll(io.LimitReader(f, 64<<10))
}

// openCredstore opens /etc/hearthctl/credstore.encrypted, creating it
// root:root 0700 (symlink-safe) when create is set.
func (in *Installer) openCredstore(etc *safefs.Dir, create bool) (*safefs.Dir, error) {
	if !create {
		return etc.OpenDir(secrets.SealedDirName)
	}
	d, _, err := in.ensureSubDir(etc, installCredstoreDir, 0, 0, 0o700)
	return d, err
}

func exists(d *safefs.Dir, name string) (bool, error) {
	if d == nil {
		return false, nil
	}
	_, err := d.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// ensureDataKey makes sure a data key exists: sealed with systemd-creds when
// possible, else the key file. An existing key is kept (a key file is sealed
// once systemd-creds works); it is never replaced, which would orphan the
// stored secrets. sealed reports which form is in place.
func (in *Installer) ensureDataKey(ctx context.Context, svcUID, svcGID int) (act InstallAction, sealed bool, err error) {
	act = InstallAction{Step: "data-key", Target: installSealedKey}
	etc, err := safefs.OpenDir(in.p(installConfigDir))
	if err != nil {
		return act, false, err
	}
	defer etc.Close()
	cs, err := in.openCredstore(etc, false)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return act, false, err
	}
	if cs != nil {
		defer cs.Close()
	}
	haveSealed, err := exists(cs, secrets.DataKeyName)
	if err != nil {
		return act, false, err
	}
	havePlain, err := exists(etc, secrets.PlainKeyName)
	if err != nil {
		return act, false, err
	}
	fixPlain := func(f *os.File) error { return in.Chown(f, svcUID, svcGID) }

	switch {
	case haveSealed:
		cs2, err := in.openCredstore(etc, true) // fix credstore owner/mode
		if err != nil {
			return act, true, err
		}
		cs2.Close()
		ch, err := in.fixFileAt(cs, secrets.DataKeyName, 0, 0, 0o600)
		if err != nil {
			return act, true, err
		}
		act.Changed, act.Detail = ch, in.sealedStorage(ctx)
		if havePlain { // left by an interrupted switch between the two forms
			same, err := in.sameKeys(ctx, etc, cs, svcUID)
			if err != nil {
				return act, true, err
			}
			if !same {
				return act, true, newErr(CodeConflict, "finish the interrupted key rotation: sudo hearthctl auth rotate-key",
					"%s and %s hold different data keys", installSealedKey, installPlainKey)
			}
			if err := etc.Remove(secrets.PlainKeyName); err != nil {
				return act, true, err
			}
			act.Changed = true
		}
		return act, true, nil

	case havePlain:
		key, err := in.readKeyAt(etc, secrets.PlainKeyName, 0, svcUID)
		if err != nil {
			return act, false, err
		}
		defer clear(key)
		if len(key) != secrets.KeySize {
			return act, false, newErr(api.CodeInternal, "inspect "+installPlainKey, "data key %s has %d bytes, want %d", installPlainKey, len(key), secrets.KeySize)
		}
		blob, storage, serr := in.sealKey(ctx, key)
		if serr != nil {
			act.Target = installPlainKey
			ch, err := in.fixFileAt(etc, secrets.PlainKeyName, svcUID, svcGID, 0o400)
			act.Changed, act.Detail = ch, fileStorage(serr)
			return act, false, err
		}
		// Upgrade: the same key, now sealed; the key file goes away.
		if err := in.writeSealed(etc, secrets.DataKeyName, blob); err != nil {
			return act, false, err
		}
		if err := etc.Remove(secrets.PlainKeyName); err != nil {
			return act, true, err
		}
		_ = etc.Sync()
		act.Changed, act.Detail = true, storage+"; replaced the key file"
		return act, true, nil
	}

	key, err := secrets.NewDataKey()
	if err != nil {
		return act, false, err
	}
	defer clear(key)
	act.Changed = true
	blob, storage, serr := in.sealKey(ctx, key)
	if serr == nil {
		act.Detail = storage
		return act, true, in.writeSealed(etc, secrets.DataKeyName, blob)
	}
	act.Target, act.Detail = installPlainKey, fileStorage(serr)
	if err := etc.WriteFileExclusive(secrets.PlainKeyName, key, 0o400, fixPlain); err != nil {
		return act, false, err
	}
	_, err = in.fixFileAt(etc, secrets.PlainKeyName, svcUID, svcGID, 0o400) // verifies what got linked in
	return act, false, err
}

// sameKeys reports whether the sealed key and the key file hold the same key
// (false when systemd-creds is unavailable to tell).
func (in *Installer) sameKeys(ctx context.Context, etc, cs *safefs.Dir, svcUID int) (bool, error) {
	plain, err := in.readKeyAt(etc, secrets.PlainKeyName, 0, svcUID)
	if err != nil {
		return false, err
	}
	defer clear(plain)
	blob, err := in.readKeyAt(cs, secrets.DataKeyName, 0)
	if err != nil {
		return false, err
	}
	if in.Pipe == nil || !in.Has("systemd-creds") {
		return false, nil
	}
	sealed, err := unsealDataKey(ctx, in.Pipe, blob)
	if err != nil {
		return false, err
	}
	defer clear(sealed)
	return bytes.Equal(plain, sealed), nil
}

// writeSealed atomically writes a sealed key (root:root 0600) into the
// credstore, creating it root:root 0700.
func (in *Installer) writeSealed(etc *safefs.Dir, name string, blob []byte) error {
	cs, err := in.openCredstore(etc, true)
	if err != nil {
		return err
	}
	defer cs.Close()
	if err := cs.WriteFile(name, blob, 0o600, func(f *os.File) error { return in.Chown(f, 0, 0) }); err != nil {
		return err
	}
	_, err = in.fixFileAt(cs, name, 0, 0, 0o600) // verifies what got renamed in
	return err
}

// dataKeyDropInContent hands the key to the daemon as the systemd credential
// hearthctl-data-key ($CREDENTIALS_DIRECTORY, a tmpfs only the service sees).
func dataKeyDropInContent(sealed bool) []byte {
	line := "LoadCredential=" + secrets.DataKeyName + ":" + installPlainKey
	about := "# Fallback (systemd-creds unavailable): the plain key file, readable only by hearthctl."
	if sealed {
		line = "LoadCredentialEncrypted=" + secrets.DataKeyName + ":" + installSealedKey
		about = "# Sealed with systemd-creds (TPM2 and/or the host key); systemd decrypts it at start."
	}
	return []byte("# Written by `hearthctl install` / `hearthctl auth rotate-key`; rewritten by hearthctl.\n" +
		"# Hands the data key that encrypts /var/lib/hearthctl/credentials/*.enc to the\n" +
		"# daemon as the credential " + secrets.DataKeyName + " in $CREDENTIALS_DIRECTORY.\n" +
		about + "\n[Service]\n" + line + "\n")
}

func (in *Installer) ensureDataKeyDropIn(sealed bool) (InstallAction, error) {
	act := InstallAction{Step: "unit", Target: dataKeyDropIn}
	want := dataKeyDropInContent(sealed)
	dst := in.p(dataKeyDropIn)
	if have, err := os.ReadFile(dst); err == nil && bytes.Equal(have, want) {
		return act, in.fixFile(dst, 0, 0, 0o644)
	}
	if err := in.writeRoot(dst, want, 0o644); err != nil {
		return act, err
	}
	act.Changed = true
	return act, nil
}

// ---- rotate-key ----

// AuthRotateKeyOutput is the JSON shape of `hearthctl auth rotate-key`.
type AuthRotateKeyOutput struct {
	Rotated    int    `json:"rotated"`    // secrets re-encrypted under the new key
	KeyID      string `json:"keyId"`      // public id of the new key (see secrets.KeyID)
	KeyStorage string `json:"keyStorage"` // sealed with systemd-creds (tpm2|host) | key file (...)
	Restarted  bool   `json:"restarted"`  // the daemon was stopped for the swap and started again
}

// currentKeys returns every data key found: the sealed key and the key file,
// plus the ".next" key of an interrupted rotation, so secrets under any of
// them can be re-encrypted. A key that exists but cannot be read is an error.
func (in *Installer) currentKeys(ctx context.Context, etc *safefs.Dir, svcUID int) ([][]byte, error) {
	var keys [][]byte
	add := func(k []byte, err error, where string, optional bool) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil && len(k) != secrets.KeySize {
			err = fmt.Errorf("%d bytes, want %d", len(k), secrets.KeySize)
		}
		if err != nil {
			clear(k)
			if optional {
				return nil
			}
			return fmt.Errorf("data key %s: %w", where, err)
		}
		keys = append(keys, k)
		return nil
	}
	cs, err := in.openCredstore(etc, false)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		defer cs.Close()
		for _, n := range []string{secrets.DataKeyName, secrets.DataKeyName + nextSuffix} {
			blob, err := in.readKeyAt(cs, n, 0)
			var k []byte
			if err == nil {
				k, err = unsealDataKey(ctx, in.Pipe, blob)
			}
			if err := add(k, err, filepath.Join(installCredstoreDir, n), n != secrets.DataKeyName); err != nil {
				return keys, err
			}
		}
	}
	for _, n := range []string{secrets.PlainKeyName, secrets.PlainKeyName + nextSuffix} {
		k, err := in.readKeyAt(etc, n, 0, svcUID)
		if err := add(k, err, filepath.Join(installConfigDir, n), n != secrets.PlainKeyName); err != nil {
			return keys, err
		}
	}
	return keys, nil
}

// RotateKey replaces the data key and re-encrypts every secret with it:
//
//  1. read the current key(s) (a leftover ".next" key of an interrupted run too);
//  2. stop the daemon (it caches nothing, but must not write meanwhile, and
//     only reads the new key from $CREDENTIALS_DIRECTORY after a start);
//  3. seal a new key and write it durably as "<key>.next";
//  4. re-encrypt: every new <name>.enc is written to a temp file first, then
//     all are renamed into place (secrets.Reencrypt);
//  5. commit: rename "<key>.next" over the key, remove the other form if the
//     storage changed, update the drop-in;
//  6. start the daemon again if it was running.
//
// A crash before 4 leaves everything on the old key; during 4 or before 5,
// some secrets are under the ".next" key, which step 1 of the next run picks
// up, so running it again completes the rotation.
func (in *Installer) RotateKey(ctx context.Context) (out *AuthRotateKeyOutput, err error) {
	if err := in.requireRoot("sudo hearthctl auth rotate-key"); err != nil {
		return nil, err
	}
	svcUID, svcGID, ok := in.LookupUser(ServiceUser)
	if !ok {
		return nil, newErr(api.CodeNotFound, "sudo hearthctl install", "user %s does not exist; hearthctl is not installed", ServiceUser)
	}
	etc, err := safefs.OpenDir(in.p(installConfigDir))
	if err != nil {
		return nil, err
	}
	defer etc.Close()
	oldKeys, err := in.currentKeys(ctx, etc, svcUID)
	defer func() {
		for _, k := range oldKeys {
			clear(k)
		}
	}()
	if err != nil {
		return nil, err
	}
	if len(oldKeys) == 0 {
		return nil, newErr(api.CodeNotFound, "sudo hearthctl install", "no data key found in %s", installConfigDir)
	}

	out = &AuthRotateKeyOutput{}
	hasSystemctl := in.Has("systemctl")
	wasActive := hasSystemctl && in.run(ctx, "systemctl", "is-active", "--quiet", daemonUnit) == nil
	if wasActive {
		if err := in.run(ctx, "systemctl", "stop", daemonUnit); err != nil {
			return nil, newErr(api.CodeInternal, "", "stop the daemon before the key swap: %v", err)
		}
		defer func() {
			if serr := in.run(context.WithoutCancel(ctx), "systemctl", "start", daemonUnit); serr != nil {
				err = errors.Join(err, newErr(api.CodeInternal, "check `journalctl -u hearthctl`", "start the daemon: %v", serr))
				return
			}
			if out != nil {
				out.Restarted = true
			}
		}()
	}

	newKey, err := secrets.NewDataKey()
	if err != nil {
		return nil, err
	}
	defer clear(newKey)
	blob, storage, serr := in.sealKey(ctx, newKey)
	sealed := serr == nil
	if !sealed {
		storage = fileStorage(serr)
	}
	// 3. the new key, durably, under its ".next" name.
	var keyDir *safefs.Dir
	var keyName string
	if sealed {
		keyDir, err = in.openCredstore(etc, true)
		if err != nil {
			return nil, err
		}
		defer keyDir.Close()
		keyName = secrets.DataKeyName
		err = keyDir.WriteFile(keyName+nextSuffix, blob, 0o600, func(f *os.File) error { return in.Chown(f, 0, 0) })
	} else {
		keyDir, keyName = etc, secrets.PlainKeyName
		err = etc.WriteFile(keyName+nextSuffix, newKey, 0o400, func(f *os.File) error { return in.Chown(f, svcUID, svcGID) })
	}
	if err != nil {
		return nil, err
	}

	// 4. re-encrypt.
	store := secrets.NewEncryptedStore(in.p(installCredsDir), nil).WithFix(func(f *os.File) error { return in.Chown(f, svcUID, svcGID) })
	n, err := store.Reencrypt(oldKeys, newKey)
	if err != nil {
		if n == 0 { // nothing switched: drop the new key, all stays on the old one
			_ = keyDir.Remove(keyName + nextSuffix)
			return nil, err
		}
		return nil, newErr(api.CodeInternal, "run `sudo hearthctl auth rotate-key` again to finish", "%v", err)
	}

	// 5. commit.
	if err := keyDir.Rename(keyName+nextSuffix, keyDir, keyName); err != nil {
		return nil, newErr(api.CodeInternal, "run `sudo hearthctl auth rotate-key` again to finish", "commit the new key: %v", err)
	}
	if err := keyDir.Sync(); err != nil {
		return nil, err
	}
	if sealed {
		_, err = in.fixFileAt(keyDir, keyName, 0, 0, 0o600)
	} else {
		_, err = in.fixFileAt(keyDir, keyName, svcUID, svcGID, 0o400)
	}
	if err != nil {
		return nil, err
	}
	if sealed {
		if err := etc.Remove(secrets.PlainKeyName); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	} else if cs, cerr := in.openCredstore(etc, false); cerr == nil {
		err := cs.Remove(secrets.DataKeyName)
		cs.Close()
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	// Leftover ".next" keys of an interrupted run in the other form.
	_ = etc.Remove(secrets.PlainKeyName + nextSuffix)
	if cs, cerr := in.openCredstore(etc, false); cerr == nil {
		_ = cs.Remove(secrets.DataKeyName + nextSuffix)
		cs.Close()
	}
	_ = etc.Sync()
	act, err := in.ensureDataKeyDropIn(sealed)
	if err != nil {
		return nil, err
	}
	if act.Changed && hasSystemctl {
		if err := in.run(ctx, "systemctl", "daemon-reload"); err != nil {
			return nil, newErr(api.CodeInternal, "", "%v", err)
		}
	}
	out.Rotated, out.KeyID, out.KeyStorage = n, secrets.KeyID(newKey), storage
	return out, nil
}

func newRotateKeyCmd(e *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rotate-key",
		Short: "Replace the data key and re-encrypt every stored secret with it (root; restarts the daemon)",
		Args:  cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
			defer cancel()
			out, err := newInstaller(e).RotateKey(ctx)
			if err != nil {
				return err
			}
			return e.p().emit(out, func(w io.Writer) {
				fmt.Fprintf(w, "data key rotated (%s, key id %s); %d secret(s) re-encrypted\n", out.KeyStorage, out.KeyID, out.Rotated)
				if out.Restarted {
					fmt.Fprintln(w, "daemon restarted with the new key")
				}
			})
		}),
	}
	return annotate(cmd, "no", true, "AuthRotateKeyOutput")
}

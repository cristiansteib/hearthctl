# Security

Permissions, credentials, signing and update safety. Back to the [README](../README.md).

## Permissions

The daemon runs as the unprivileged `hearthctl` user. Members of the `hearthctl` group
administer it without `sudo`. There is no network listener: the control API is a Unix
socket, and remote administration is over SSH.

| Who | What they can do |
|---|---|
| `hearthctl` user | runs the daemon; owns `/var/lib/hearthctl` (including `credentials/`) and `/run/hearthctl` |
| members of group `hearthctl` | everything else: `status`, `controller ...`, `ddns ...`, `auth ...`, `config ...`, `ui`. They talk to the daemon over its socket and edit the config file |
| root (`sudo`) | only `install`, `uninstall`, `self-update` (and the update helper units that run it) and `auth rotate-key` |

Add yourself to the group (needs a new login, or `newgrp hearthctl`, to take effect):

```sh
sudo usermod -aG hearthctl "$USER"
```

Paths and modes: [Operations](operations.md#where-state-lives).

Root never works through a link a less trusted user planted. Group members can write
`/etc/hearthctl` and the daemon user can write `/var/lib/hearthctl`, so everything root
does below them (`install`, `uninstall`, the root `auth` fallback, reading an update
request) opens each entry without following symlinks, checks on the open descriptor
that it is a plain directory or a regular file with a single link (and the expected
owner where it matters), and changes modes and owners through that descriptor. A
symlink, FIFO, device or hard link found there is refused with `permission_denied`
(exit 5) and a hint to inspect and remove it; it is never "fixed". Root's own update
state lives in `/var/lib/hearthctl-update`, which only root can write.

## Credentials

Credentials are stored **through the daemon**, so group members never read or write
`/var/lib/hearthctl/credentials` (`hearthctl:hearthctl` 0700, inside the daemon's state
directory, not in the group-writable `/etc/hearthctl`). If the daemon is down,
`hearthctl auth ...` works as root only, and otherwise fails with `unavailable` and a
hint. The token is verified before it is stored, is least-privilege (Zone:Read and
DNS:Edit), and is never printed or logged. Tokens are not kept in the config file. How
to store one: [CLI reference](cli.md#storing-a-cloudflare-token).

### Mounted secrets

A controller gets only the secrets its spec names (`botTokenSecretRef`,
`secretAccessKeySecretRef`, `credentialsSecretRef`, `urlSecretRef`, and the Cloudflare
token for ddns), read-only. Controller processes never open the secret store: they
lack `CREDENTIALS_DIRECTORY` and ask the daemon for a secret by name over their pipe,
and the daemon refuses any name their current spec does not reference. A compromised
notifier cannot read the Cloudflare token, and no controller can write or list secrets.
Errors are scrubbed so a token in a URL (Telegram puts it in the path) is never logged.

### Chat bot

The owner is set by pairing: `hearthctl telegram setup` (run by an admin on the host)
makes a random 6-digit code; only its SHA-256 goes in the config, it expires after 10
minutes, works once, and stops working after 5 wrong attempts (compared in constant
time). The bot leaves every group or channel other than the one it was paired in, so
nobody can add it to their group to read or talk to it.

The bot acts only for the Telegram user ids in `allowedUsers` (Telegram sets the
sender; it cannot be forged by a chat member). Everyone else gets no reply at all, and
messages older than 2 minutes are dropped, so nothing queued while a node was offline
is replayed. Its commands are fixed. The only one that changes anything is
`/reconcile`, which converges to the configured state and can be turned off
(`reconcile: false`); there is no shell and no command takes free input. Each user
can send at most 20 commands a minute. It runs in the daemon, with the daemon's view
of the host (the same as `hearthctl status`), and can read only its own bot token.

All nodes share one bot token, so any node can post as the bot. A member therefore
never trusts what the bot itself wrote: a pinned command must come from an allowed
user, and a relay ticket from another node is only a pointer. The member replies to the
message the ticket names and checks the sender, date and text Telegram returns with
that reply. A node that holds the token can still send messages, but it cannot make
another node act on anything the user did not send. A ticket may name the node for a
command that names none (a reply, or `/use`); a member follows that only for such a
command and never for `reboot`, which must name its node in the text or come from the
node's topic. `reboot` can be turned off (`reboot: false`). The bot never runs
`systemctl reboot` itself: it writes a request file, and a root-only path unit
reboots only for a fresh request owned by the hearthctl user.

### Who can read secrets

- Secrets are encrypted with a data key (AES-GCM). The data key is sealed with
  `systemd-creds` (TPM2 when present, else the host key) in a root-only directory, and
  systemd hands it only to the hearthctl service.
- The encrypted files are in `/var/lib/hearthctl/credentials`, mode 0700, owned by the
  `hearthctl` user. Other users (including members of the `hearthctl` admin group) can
  store, list and remove secrets through the daemon but never read them.
- Controllers get only the secrets their spec names, from the daemon; they are not told
  where the data key is.
- The daemon and every controller process are not dumpable (`PR_SET_DUMPABLE=0`): no
  other process of the same user can ptrace them or read their memory or environment,
  and they write no core dumps.
- root can always read everything on a running host; that is true of any secret store.

#### Controller isolation

Controller processes run as the daemon's user, so they are isolated from what only
the daemon should open:

1. Each controller process starts in a user and mount namespace of its own. These are
   unprivileged: the namespace's root is the `hearthctl` user and nothing more.
2. It covers the data key directory (`$CREDENTIALS_DIRECTORY`) and
   `/var/lib/hearthctl/credentials` with an empty, read-only tmpfs.
3. It drops every capability, including the bounding set, and re-executes itself.
4. It checks that it holds no capability and sees no file there, or it refuses to run.

From then on it cannot see the files, cannot undo the mount, and cannot trace the
daemon or another controller. The only secrets it can get are the ones its spec names,
which the daemon hands over.

The daemon checks that this works when it starts. If it doesn't (an old service unit,
or a kernel without unprivileged user namespaces), controllers still run, and a
`NotIsolated` Warning (sent to your receivers) says what to fix. The service unit
allows only user and mount namespaces (`RestrictNamespaces=user mnt`). Its capability
bounding set (`CAP_SYS_ADMIN CAP_SETPCAP`) is usable only inside a controller's own
namespace, and only until it drops them; the daemon itself holds none. On Ubuntu 23.10
and later, which restrict unprivileged user namespaces through AppArmor,
`hearthctl install` adds a profile (`/etc/apparmor.d/hearthctl`) that allows them for
hearthctl only.

Updates need no manual step. A few minutes after a self-update, the new daemon sees
that the installed units differ from the ones its binary carries and asks root for a
refresh through the same update request. The root updater then rewrites the units and
the AppArmor profile in a transient unit (`hearthctl-refresh-units`), reloads systemd
and restarts the daemon.

### Backups

Snapshots are encrypted with [age](https://age-encryption.org) (X25519, ChaCha20-Poly1305)
to the recipients in the spec before they leave the host, so the storage provider sees
only ciphertext. The private identity is never needed on the host. Google Drive access
uses the `drive.file` scope: hearthctl can see only the files it created, not the rest
of the Drive; old snapshots are moved to the trash, not erased. Retention never touches a
file whose name is not one of that backup's snapshot names.

### Encryption at rest

Every secret is a file `<name>.enc` (0600), encrypted with AES-256-GCM under a 32-byte
**data key**: a random 96-bit nonce per write, and the secret's name bound into the
authentication tag, so a file copied to another name, edited or truncated does not
decrypt. The data key never sits next to the secrets:

- **Sealed (default)**: when `systemd-creds` is available (systemd 250 or newer),
  `install` seals the key with `systemd-creds encrypt --with-key=auto --tpm2-pcrs=` into
  `/etc/hearthctl/credstore.encrypted/hearthctl-data-key` (`root:root` 0600 in a
  `root:root` 0700 directory). It is bound to the TPM2 chip when the machine has one
  (and the host key `/var/lib/systemd/credential.secret`), otherwise to the host key
  only. The install step `data-key` says which: `sealed with systemd-creds (tpm2)` or
  `(host)`.
- **Fallback**: without `systemd-creds` (or when it fails), the key is a plain file
  `/etc/hearthctl/data.key` (`hearthctl:hearthctl` 0400); the step says
  `key file (systemd-creds unavailable)`. Re-running `install` once `systemd-creds`
  works seals the same key and removes the file.

systemd hands the key to the daemon at start (`LoadCredentialEncrypted=`, or
`LoadCredential=` for the fallback, in the drop-in
`/etc/systemd/system/hearthctl.service.d/data-key.conf`); the daemon reads it from
`$CREDENTIALS_DIRECTORY`, a tmpfs only the service can see. Root commands that need a
secret while the daemon is down unseal the key with `systemd-creds decrypt` through a
pipe (or read the key file). The key is never logged, put in a command line, the
environment or a temporary file, and is zeroed after use where Go allows it.

What it protects against, honestly:

| Key storage | A copy of the disk, SD card or backup ... |
|---|---|
| sealed, TPM2 | cannot decrypt the secrets: the key needs this machine's TPM |
| sealed, host key | cannot decrypt the secrets unless it also contains `/var/lib/systemd/credential.secret` (a full-disk image does: then it is only obfuscation) |
| key file | only someone who copied the secrets directory alone is stopped; a copy that includes `/etc/hearthctl` decrypts them |

It does not protect against root, or anyone running code as the `hearthctl` user, on
the live machine: the daemon must be able to use the token. Secrets never leave the
daemon through the API either way.

### Rotating the data key

```sh
sudo hearthctl auth rotate-key
```

It stops the daemon, writes a new key (sealed again when possible) as
`<key>.next`, re-encrypts every secret into temporary files, renames them all into
place, then commits the key and starts the daemon again. If it is interrupted, run it
again: it finds secrets under either key and finishes. A secret under a key that no
longer exists (for example after the host key or TPM was reset) cannot be recovered;
store it again with `hearthctl auth cloudflare`.

## Safety properties

- Nothing external is ever deleted. `hearthctl delete rec/<name>` only stops managing a
  record. The one exception is backup retention, which removes only its own expired
  snapshots, and only after a new one was stored.
- Data that fails validation is never written. A record is updated only when
  `quorum` independent sources agree on the address.
- Every command supports dry-run.
- A bad config reload keeps the last good config.

## CGNAT

DDNS can only make a host reachable if the router's WAN address is public. Many ISPs
put customers behind carrier-grade NAT, using addresses in `100.64.0.0/10`. hearthctl
refuses to publish such an address (`NonPublicIP`). Publishing it would not make the
host reachable. If `hearthctl check ddns` reports `NonPublicIP`, use
[Cloudflare Tunnel](https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/)
for inbound access instead.

## Update safety

hearthctl updates itself from signed GitHub releases. The `selfupdate` controller
(on by default) checks once a day with a single conditional request to the GitHub
API (an unchanged answer is a bodyless `304`). When a newer release exists and
`auto: true`, the unprivileged daemon only writes
`/var/lib/hearthctl/update/request.jsonc`; the root-only `hearthctl-update.path` unit
then runs `hearthctl self-update --from-request`, which reads that file without
following links (at most 4 KiB). The daemon never downloads or installs anything
itself, and the worst a compromised daemon or group member can do to updates is make
one be skipped.

Every update:

1. takes the lock `/run/hearthctl-update.lock`; a second update started meanwhile
   fails at once ("another update is running");
2. verifies the ed25519 signature of `checksums.txt` against the key compiled into
   the binary (no valid signature, no update);
3. verifies the archive's sha256 and runs the new binary once (`version --json`);
4. keeps the old binary in the root-only `/var/lib/hearthctl-update/private/` (its
   hash is re-checked before any restore), writes a pending marker there, and
   replaces `/usr/local/bin/hearthctl`;
5. restarts the daemon, waits up to 60s for it to report the new version, then
   requires it to stay healthy for 45s: no restart (same start time, systemd
   `NRestarts` unchanged), no config error, at least one running controller and at
   least one successful reconcile;
6. on any failure restores the old binary and lists the version in
   `/var/lib/hearthctl-update/bad-versions.jsonc` (version, reason, time), which
   auto-update skips (delete the entry, or run `sudo hearthctl self-update --force`,
   to retry).

If the machine loses power or the updater is killed mid-update, the pending marker
survives and `hearthctl-update-recover.service` restores the previous binary at the
next boot, before the daemon starts (by hand: `sudo hearthctl self-update --recover`).
The outcome is written to `/var/lib/hearthctl-update/result.jsonc`. Dev builds
(version not `vX.Y.Z`) are never auto-updated. Commands and config:
[Operations](operations.md#updates).

## Verifying a release by hand

Release key (ed25519, base64): `5rv20NORJGR9unm81pVjBpvulfFASPzc8riT6DKRFJU=`

```sh
go run ./scripts/sign -verify -pub 5rv20NORJGR9unm81pVjBpvulfFASPzc8riT6DKRFJU= checksums.txt
sha256sum -c --ignore-missing checksums.txt
```

The install script performs the same checks with `openssl`. mise does not
([Install](install.md#with-mise)).

# Operations

Running, updating and troubleshooting the service. Back to the [README](../README.md).

## How it works

hearthctl keeps a home-lab or bare-metal Linux host in its desired state. It is a
single Go binary that runs as a systemd service. Each feature is a **controller**,
modelled on the Kubernetes controller-manager: you declare desired state in a
config file, and the controller continuously converges the host toward it.

Controllers:

- **ddns** (available): keeps Cloudflare DNS records pointed at this host's public IP.
- **selfupdate** (available, on by default): keeps hearthctl itself up to date.
- **backups** (next, see [Roadmap](development.md#roadmap)).

Features are opt-in. A disabled controller costs nothing.

- **Reconcile loop.** Each controller is level-based and idempotent. It reads the
  desired state and the observed state, and makes a minimal change to converge them.
  Running it twice does nothing the second time.
- **Event triggers plus periodic resync.** Network changes (netlink) trigger a
  reconcile immediately. A resync interval catches changes that the host cannot see,
  such as a router's WAN address changing.
- **Self-healing.** A crash is restarted by systemd. A hung loop is killed by the
  systemd watchdog. A failing source or reconcile is retried with exponential backoff.
  A bad config reload keeps the last good config.
- **No network listener.** The control API is a Unix socket.

## Day to day

```sh
systemctl status hearthctl
hearthctl logs -f                  # journalctl -u hearthctl
sudo systemctl restart hearthctl
hearthctl status
hearthctl describe ctl/ddns
hearthctl get events
```

- **Watchdog.** The daemon pings systemd only while its main loop and every controller
  worker are responsive. A worker stuck past its timeout makes systemd restart the
  service (`WatchdogSec=60`).
- **Restarts.** `Restart=always` with no start-rate limit.
- **Shutdown.** On SIGTERM the daemon stops controllers and flushes state within
  `TimeoutStopSec=15`.

## Where state lives

| Path | Contents |
|---|---|
| `/usr/local/bin/hearthctl` | the binary (`root:root` 0755; only root can replace it) |
| `/etc/hearthctl/` | `root:hearthctl` 2770 (setgid, so new files inherit the group) |
| `/etc/hearthctl/config.yaml` | desired state (`root:hearthctl` 0660; group members edit it) |
| `/etc/hearthctl/credstore.encrypted/hearthctl-data-key` | the data key, sealed with `systemd-creds` (`root:root` 0600; directory `root:root` 0700) |
| `/etc/hearthctl/data.key` | the data key as a plain file, only when `systemd-creds` is unavailable (`hearthctl:hearthctl` 0400) |
| `/etc/systemd/system/hearthctl.service.d/data-key.conf` | drop-in that hands the data key to the daemon (`LoadCredentialEncrypted=` or `LoadCredential=`) |
| `/var/lib/hearthctl/status.jsonc` | persisted status and recent events, loaded at start (`hearthctl:hearthctl`) |
| `/var/lib/hearthctl/ddns/cache.jsonc` | Cloudflare zone IDs (safe to delete) |
| `/var/lib/hearthctl/selfupdate/state.jsonc` | release-check ETag and last check (safe to delete) |
| `/var/lib/hearthctl/credentials/<name>.enc` | encrypted secrets, e.g. `cloudflare-token.enc` (files 0600, directory `hearthctl:hearthctl` 0700) |
| `/var/lib/hearthctl/update/request.jsonc` | update request dropped by the daemon (directory `hearthctl:hearthctl` 0750) |
| `/var/lib/hearthctl-update/result.jsonc` | outcome of the last update (root only writes `/var/lib/hearthctl-update`, `root:root` 0755) |
| `/var/lib/hearthctl-update/bad-versions.jsonc` | versions that failed to install: `[{version, reason, at}]`; auto-update skips them |
| `/var/lib/hearthctl-update/private/` | `hearthctl.prev` (previous binary) and `pending.jsonc` (in-progress marker), 0700 |
| `/run/hearthctl/hearthctl.sock` | control socket (`hearthctl:hearthctl` 0660) |

State files are JSONC: JSON that may carry `//` and `/* */` comments. Each starts with
a comment saying what it is; hearthctl rewrites them atomically (temp file, fsync,
rename, directory fsync), so your own comments in them do not survive the next write.
Config and resource manifests stay YAML. Nothing is kept in a database.

The daemon runs as the unprivileged `hearthctl` user with no capabilities. See
[Security](security.md#permissions) for who can do what, and
[Security](security.md#encryption-at-rest) for how secrets are encrypted.

## Updates

How they are verified and rolled back: [Security](security.md#update-safety).

```sh
hearthctl self-update --check              # current vs latest; no root needed
sudo hearthctl self-update                 # install the latest release now
sudo hearthctl self-update --version v1.4.0 [--allow-downgrade]
hearthctl describe ctl/selfupdate          # last check, last result, skipped versions
sudo hearthctl self-update --recover       # after a crash mid-update (also runs at boot)
```

An update counts as good only when the restarted daemon reports the new version
within 60s and then stays up for 45s with no config error, at least one running
controller and at least one successful reconcile; otherwise it is rolled back. With
every controller disabled an update therefore always rolls back.

Config (`controllers.selfupdate.spec`): `interval: 24h` (min `1h`, plus or minus 10%
jitter), `auto: true`, `prerelease: false`, `repo: cristiansteib/hearthctl`. Set
`auto: false` to only get notified in `status`. Details:
[Configuration](configuration.md#selfupdate-spec-controllersselfupdatespec).

Installed with mise? Use `mise upgrade hearthctl` for the CLI copy; the service copy
in `/usr/local/bin` still self-updates.

## Troubleshooting

| Symptom | What to do |
|---|---|
| Exit 4 / `unavailable` | the daemon is down: `sudo systemctl start hearthctl`, then `journalctl -u hearthctl` |
| Exit 5 / `permission_denied` | not in the group: `sudo usermod -aG hearthctl "$USER"`, then log in again. For `install`, `uninstall` and `self-update`, use `sudo` |
| `NonPublicIP` from `check ddns` | your ISP uses CGNAT; see [Security](security.md#cgnat) |
| No zone matches in `create rec` | the error lists the zones the token can see; pass `--zone` or fix the token |
| Config change ignored | `hearthctl config validate`; an invalid file keeps the last good config and reports the error in `status` |
| An update was skipped | the version is in `/var/lib/hearthctl-update/bad-versions.jsonc`; delete its entry (as root) or run `sudo hearthctl self-update --force` to retry |
| `no data key` / `unavailable` from `auth` or `check` | the data key is missing: `sudo hearthctl install` creates it |
| `secret was encrypted with a different data key` | an interrupted `auth rotate-key`: run `sudo hearthctl auth rotate-key` again. If the key itself was lost (TPM or `/var/lib/systemd/credential.secret` reset), store the token again with `hearthctl auth cloudflare` |
| `unseal the data key` errors | `systemd-creds` cannot decrypt the sealed key on this machine (disk moved to other hardware, TPM cleared, `/var/lib/systemd/credential.secret` lost); the secrets are unrecoverable. As root: remove `/etc/hearthctl/credstore.encrypted` and `/var/lib/hearthctl/credentials/*.enc`, run `hearthctl install` (new key), then `hearthctl auth cloudflare` again |
| `UpdateNotApplied` in `status` | the update helper did not pick up the request: `systemctl status hearthctl-update.path`, `journalctl -u hearthctl-update` |
| `another update is running` | wait for `hearthctl-update.service` to finish, then retry |
| `permission_denied` from `install` / `uninstall` / `self-update` mentioning a symlink or unexpected file | someone planted a link in `/etc/hearthctl` or `/var/lib/hearthctl`; inspect it, remove it, re-run |
| DNS edited by hand in the dashboard | `hearthctl reconcile ctl/ddns` re-reads Cloudflare |
| Exit 8 / `conflict` | the object changed since you read it: `hearthctl get <kind>/<name> -o yaml` again and re-apply |

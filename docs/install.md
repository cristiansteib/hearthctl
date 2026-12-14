# Install

How to install, upgrade and remove hearthctl. Back to the [README](../README.md).

## What install does

`hearthctl install` does the real work, as root and idempotently. It creates the
`hearthctl` system user and group, adds your admin user to that group, copies the
binary to `/usr/local/bin/hearthctl`, creates `/etc/hearthctl`, `/var/lib/hearthctl`
(with `credentials/`) and the root-only `/var/lib/hearthctl-update` with the right
owners and modes, writes a default config, creates the **data key** that encrypts
stored credentials, installs the systemd units (the daemon, the update helper and its
boot-time recovery unit, plus a drop-in that hands the data key to the daemon), and
starts the service. Re-running it upgrades the binary and restarts the daemon; an
existing data key is always kept. It refuses (exit 5) to work through a symlink or
unexpected file found in those directories.

The `data-key` step reports how the key is stored:

```
STEP      TARGET                                                 STATE    DETAIL
data-key  /etc/hearthctl/credstore.encrypted/hearthctl-data-key  changed  sealed with systemd-creds (host)
```

`sealed with systemd-creds (tpm2)` when the machine has a TPM2 chip, `(host)` with the
host key only (`systemd-creds`, systemd 250 or newer: Debian 12, Raspberry Pi OS
bookworm), or `key file (systemd-creds unavailable)` with the target
`/etc/hearthctl/data.key` on older systems. What each protects against:
[Security](security.md#encryption-at-rest).

The install script is a thin front-end for it. It detects the architecture (amd64,
arm64, armv7, armv6), downloads the release archive and `checksums.txt`, verifies the
sha256 checksum and the ed25519 signature of `checksums.txt` (with `openssl`), and runs
`hearthctl install` from the extracted binary.

## One-liner

```sh
curl -fsSL https://raw.githubusercontent.com/cristiansteib/hearthctl/main/scripts/install.sh | sudo sh
```

## Download, inspect, then run

```sh
curl -fsSLO https://raw.githubusercontent.com/cristiansteib/hearthctl/main/scripts/install.sh
less install.sh
sudo sh install.sh
```

## With mise

[mise](https://mise.jdx.dev) installs the CLI for your user. The second command sets up
the service:

```sh
mise use -g github:cristiansteib/hearthctl
sudo "$(mise which hearthctl)" install
```

Note: mise downloads over HTTPS from GitHub but does not check hearthctl's release
signature; the curl installer and `self-update` do. All later updates of the service
copy go through the signed `self-update` path either way. Use `mise upgrade hearthctl`
for the CLI copy; the service copy in `/usr/local/bin` still self-updates.

## Script options

`--admin` and `--no-start` are passed through to `hearthctl install`.

| Flag | Meaning |
|---|---|
| `--version vX.Y.Z` | install a specific release tag (default: latest) |
| `--admin USER` | add `USER` to the `hearthctl` group (repeatable; default: `$SUDO_USER`) |
| `--no-start` | write files and units, but do not enable or start the services |
| `--uninstall` | run `hearthctl uninstall` from the installed binary |
| `--purge` | with `--uninstall`: also remove config, credentials, state, update history, and the system user |

## After install

Log out and back in (or run `newgrp hearthctl`) so your new group membership takes
effect. From then on you do not need `sudo` for day-to-day use. To add another user
later:

```sh
sudo usermod -aG hearthctl "$USER"
```

See [Security](security.md#permissions) for who can do what.

## Uninstall

Uninstall keeps `/etc/hearthctl` (config), `/var/lib/hearthctl` (state and
credentials) and `/var/lib/hearthctl-update` (update history) unless you pass `--purge`:

```sh
sudo hearthctl uninstall            # or: sudo hearthctl uninstall --purge
```

Where everything lives: [Operations](operations.md#where-state-lives).

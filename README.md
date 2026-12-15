<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg">
    <img src="docs/assets/logo-light.svg" alt="hearthctl logo" width="120">
  </picture>
</p>

<h1 align="center">hearthctl</h1>

<p align="center"><em>Keeps your home server the way you left it.</em></p>

<p align="center">
  <a href="LICENSE"><img alt="License: MIT" src="https://img.shields.io/badge/license-MIT-E2582B"></a>
  <img alt="Go version" src="https://img.shields.io/github/go-mod/go-version/cristiansteib/hearthctl">
</p>

A small caretaker for your Raspberry Pi or any Linux box. It keeps your domain pointing
home when your IP changes, updates itself safely, and puts things back when they drift.
Turn on only what you need.

## Install in one line

```sh
curl -fsSL https://raw.githubusercontent.com/cristiansteib/hearthctl/main/scripts/install.sh | sudo sh
```

Prefer [mise](https://mise.jdx.dev)? Run `mise use -g github:cristiansteib/hearthctl`,
then `sudo "$(mise which hearthctl)" install`.

That is the last time you need sudo. (Log out and back in once, so your new
`hearthctl` group membership takes effect.) More options in [docs/install.md](docs/install.md).

## Your domain follows you home, in three steps

1. Give it a Cloudflare token. It shows you a link with the right permissions
   prefilled, checks the token, and stores it safely.

   ```sh
   hearthctl auth cloudflare
   ```

2. Tell it which name to keep up to date. The zone is found automatically.

   ```sh
   hearthctl create rec home.example.com
   hearthctl check ddns      # dry run: shows what would change, changes nothing
   ```

3. Turn it on.

   ```sh
   hearthctl enable ddns
   ```

## What it takes care of

- **Dynamic DNS (Cloudflare):** available. Keeps your records pointed at this host.
- **Self-update:** available. Signed releases, with automatic rollback.
- **Node health:** available. Memory, disk, temperature, under-voltage, a read-only
  disk, a pending reboot and the clock, as conditions you can `get node`.
- **Notifications:** available. Warnings, recoveries and reboots to Telegram or a webhook,
  with no repeats and no history flood.
- **Backups:** available. Encrypted (age) snapshots on a schedule to a local disk,
  S3-compatible storage (AWS, R2, B2, MinIO) or Google Drive, with rotation.

## Safe to forget about

- It never deletes DNS records. Removing one only stops hearthctl managing it.
- It writes an IP only when several independent sources agree on it, and never a
  private or CGNAT address.
- If it crashes or hangs, systemd restarts it.
- It runs as its own unprivileged user, with no network listener.
- Updates are signed and checked, and a bad one is rolled back on its own.
- Every command has a dry run, and your token is never printed or logged.

## See it at a glance

Everything it manages is a resource you can `get`, `describe`, `patch`, `edit` or
`apply`, the way `kubectl` works.


```sh
hearthctl status    # health of everything
hearthctl get rec   # your DNS records: zone, current IP, in sync or not
hearthctl get node  # this host: memory, disk, temperature, conditions
hearthctl get events --watch   # follow changes as they happen
hearthctl tui       # a live terminal UI, k9s-style
```

## Hear about it on your phone

```sh
hearthctl auth telegram        # paste the token from @BotFather; prints your chat id
hearthctl apply -f - <<'EOF'
apiVersion: hearthctl/v1
kind: Receiver
metadata: {name: me}
spec: {telegram: {chatID: "<your chat id>"}}
EOF
hearthctl enable notifier
```

The bot token is stored encrypted, and only the notifier process can read it. Scripts
can talk to you too, without the token: `some-job || hearthctl notify --warning "some-job failed"`.
Repeats are held back and bursts become one message, so a flapping disk or a chatty
script never floods your phone.

And you can talk back. Create one bot with @BotFather, run `hearthctl telegram setup`
on one node, paste the token and tap the link it prints; then `hearthctl telegram join`
on the others. Each node gets its own topic in your fleet group, posts its alerts there,
and answers `/status`, `/node`, `/ip` or `/reconcile ddns`, for you only. Address a
node from anywhere with `status@pi`, every node with `status@all`, or reboot one
with `c:reboot@pi`.

## Works with your AI agents

Every command takes `--json` and returns clear exit codes. Each feature is also its own
small MCP server, so an agent only sees the tools it needs: `hearthctl mcp serve ddns`,
or over SSH, `ssh pi hearthctl mcp serve ddns`. No tool ever handles a secret.
`hearthctl skill install` (run for you by `sudo hearthctl install` when you use Claude
Code) adds a short agent skill that teaches your agent the safe way to drive hearthctl. See
[docs/agents.md](docs/agents.md).

## Questions people ask

**My IP starts with 100.64.x.x. Will it work?**
That is CGNAT: your ISP shares one public address between customers, so a DNS record
cannot reach you. hearthctl refuses to publish it. Use
[Cloudflare Tunnel](https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/)
instead. See [docs/security.md](docs/security.md#cgnat).

**Do I need Cloudflare?**
For DNS today, yes. Other providers are not supported yet.

**Where are the details?**

- [Install](docs/install.md): all install options, uninstall
- [Configuration](docs/configuration.md): the config file and its fields
- [CLI reference](docs/cli.md): every command
- [AI agents](docs/agents.md): JSON, exit codes, MCP
- [Security](docs/security.md): permissions, signing, update safety
- [Operations](docs/operations.md): logs, state, troubleshooting
- [Development](docs/development.md): build, test, release
- [Design](docs/DESIGN.md): the full spec

---

License: [MIT](LICENSE) · Contributing: [AGENTS.md](AGENTS.md), [docs/development.md](docs/development.md)

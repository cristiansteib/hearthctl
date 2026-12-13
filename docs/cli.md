# CLI reference

Every command and flag. Back to the [README](../README.md).

Global flags: `--json`, `--config`, `--socket`, `--yes`, `--log-level`.

Commands marked "daemon" need the running service. Without it they fail with
exit code 4 and the hint `sudo systemctl start hearthctl`. Commands that only edit
config work without the daemon. `auth` and `ddns check` use the daemon when it is
reachable; without it they fall back to direct access, which needs root.

| Command | Purpose |
|---|---|
| `hearthctl version` | print the version |
| `hearthctl schema` | print the whole command tree as JSON (for agents) |
| `hearthctl daemon [--dry-run]` | run the controller manager (systemd runs this) |
| `hearthctl status [--check]` | health and all controllers; `--check` exits 7 unless all are Ready |
| `hearthctl controller list` | list controllers and their phase |
| `hearthctl controller enable <name> [--dry-run]` | enable a controller in the config; the daemon reloads it |
| `hearthctl controller disable <name>` | disable a controller in the config |
| `hearthctl controller describe <name>` | status, conditions, details, recent events |
| `hearthctl controller reconcile <name> [--wait 30s]` | reconcile now (daemon). A manual reconcile is a full verify: ddns re-reads Cloudflare instead of using its cheap "IP unchanged" fast path, so hand edits in the dashboard show up |
| `hearthctl events [--controller ddns] [--limit 50]` | recent events (daemon) |
| `hearthctl config path \| show \| validate \| init` | manage the config file |
| `hearthctl install [--admin USER]... [--no-start]` | set up the system user, directories, binary and systemd units (root) |
| `hearthctl uninstall [--purge]` | remove the service, units and binary (root); `--purge` also removes config, state and the user |
| `hearthctl auth cloudflare [--token-stdin] [--via-cf-cli --zone example.com]` | store a Cloudflare token (through the daemon) |
| `hearthctl auth status` | provider, whether a token is stored, its source, verification, and zones (never the token) |
| `hearthctl auth remove cloudflare` | delete the stored token |
| `hearthctl ddns add-record <fqdn> [--zone <zone>] [--type A\|AAAA] [--create] [--proxied]` | manage a record. `--zone` is optional: the zone is looked up in your Cloudflare account |
| `hearthctl ddns remove-record <fqdn> [--type A]` | stop managing a record. Never deletes it in Cloudflare |
| `hearthctl ddns set --interval 5m --ipv4=true --ipv6=false --quorum 2` | change ddns settings |
| `hearthctl ddns check` | one-shot dry-run reconcile. Runs in the daemon when reachable, else in-process (root or dev mode) |
| `hearthctl self-update [--check] [--version vX.Y.Z] [--allow-downgrade]` | update hearthctl from a signed release (root, except `--check`). See [Operations](operations.md#updates) |
| `hearthctl ui` | interactive terminal UI |
| `hearthctl mcp serve <feature> \| list \| config [--feature F]... [--ssh user@host]` | MCP servers for AI agents, one per feature (see [MCP](agents.md#mcp-model-context-protocol)) |

## Storing a Cloudflare token

Choose one of three flows.

### Guided (interactive)

```sh
hearthctl auth cloudflare
```

hearthctl prints a link to the Cloudflare dashboard with the token template prefilled
(Zone:Read and DNS:Edit, named `hearthctl-<hostname>`). Create the token, then paste it
at the hidden prompt. The token is verified before it is stored. An invalid token is
refused. The token is then stored by the daemon, and a new token takes effect
immediately (running controllers are reconciled).

### Automation (`--token-stdin`)

For scripts and agents. The token is read from stdin, so it does not appear in the
process list or shell history:

```sh
printf '%s' "$CF_TOKEN" | hearthctl auth cloudflare --token-stdin
```

### Cloudflare `cf` CLI (`--via-cf-cli`)

If Cloudflare's `cf` CLI is on the PATH and logged in (`cf auth whoami` succeeds),
hearthctl creates a token scoped to the zones you name, and stores it:

```sh
hearthctl auth cloudflare --via-cf-cli --zone example.com
```

This needs `cf` on the same machine. On a Pi without `cf`, mint the token on your
workstation (dashboard link or `cf user tokens create`) and send it over SSH, so it
never lands in a file or shell history on either side:

```sh
read -rs TOKEN && printf '%s' "$TOKEN" | ssh pi hearthctl auth cloudflare --token-stdin
```

(The SSH user must be in the `hearthctl` group.)

### Check and remove

```sh
hearthctl auth status
```

The token itself is never shown. `auth status` verifies the token against Cloudflare
only when the calling user can read it (root). A group member sees whether a token is
stored; use `hearthctl ddns check` to test it end to end. Remove the token with
`hearthctl auth remove cloudflare`.

## Terminal UI (`hearthctl ui`)

The dashboard shows health and controllers, refreshing every 2 seconds. Select a
controller to see its conditions, details, and events. From there you can reconcile,
enable or disable it, and toggle dry-run. The DDNS screen edits records and pre-fills
the zone from your Cloudflare zones (empty, with a hint, when the lookup fails). The
Auth screen shows Cloudflare status and accepts a token with masked input. The TUI also
works when the daemon is down, showing a banner, and config editing still works. Press
`?` for help and `q` to quit.

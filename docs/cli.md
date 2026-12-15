# CLI reference

Every command and flag. Back to the [README](../README.md).

Global flags: `--json`, `--config`, `--socket`, `--yes`, `--log-level`.

hearthctl works like `kubectl`: everything it manages is a resource with
`apiVersion`, `kind`, `metadata`, `spec` and (read-only) `status`, and a few verbs act
on any kind. Name an object as `<kind> <name>` or `<kind>/<name>` (`rec/home.example.com`,
`ctl/ddns`). Resources are views of the config file plus live status from the daemon;
see [Resources](#resources).

Commands marked "daemon" need the running service. Without it they fail with exit
code 4 and the hint `sudo systemctl start hearthctl`. Everything that only edits the
config works without the daemon (status fields are then empty). `auth` and `check` use
the daemon when it is reachable; without it they fall back to direct access, which needs
root.

### Resources

| Command | Purpose |
|---|---|
| `hearthctl api-resources` | list kinds, short names, read-only or not |
| `hearthctl get <kind> [name] [-o table\|wide\|yaml\|json\|custom-columns=…\|jsonpath=…] [-w]` | list, or show one. `--watch`/`-w` then prints each object again when it changes (with `-o json`, one object per line). `-o yaml` prints applyable YAML (several objects as `---` documents); `-o json`/`--json` a `List`; `custom-columns` and `jsonpath` work as in kubectl (see [Columns](#columns)) |
| `hearthctl describe <kind> <name>` | spec, status, conditions and recent events of one object |
| `hearthctl create rec <fqdn> [--zone Z] [--type A\|AAAA] [--ttl N] [--proxied] [--create] [--dry-run]` | add a DNS record. The zone is discovered from your Cloudflare account when `--zone` is omitted. Fails with `conflict` if it exists |
| `hearthctl patch <kind> <name> -p '<merge patch>' [--dry-run]` | change fields with a JSON merge patch (RFC 7386, JSON or YAML): `-p '{"spec":{"ttl":300}}'`; `null` removes a key |
| `hearthctl apply -f <file\|-> [--dry-run]` | create or update full objects; all documents land in one atomic write, or none |
| `hearthctl edit <kind> <name>` | open the YAML in `$VISUAL`/`$EDITOR`; saving applies it; on an error the editor reopens with the error on top (interactive only) |
| `hearthctl delete <kind> <name> [--dry-run] [--resource-version V]` | delete. A DNS record only stops being managed; it stays in Cloudflare |

### Controllers

| Command | Purpose |
|---|---|
| `hearthctl enable <controller>` / `disable <controller>` | turn a controller on or off (same as patching `spec.enabled`); the daemon reloads |
| `hearthctl check [controller]` | dry-run reconcile, changes nothing; exit 7 when not in sync. With a name the JSON is one `CheckOutput`; without, `{"ok":..,"controllers":{name: CheckOutput}}` for every enabled controller plus ddns |
| `hearthctl reconcile <kind>/<name> [--wait 30s]` | reconcile now (daemon): a controller, or the controller that owns the object (`reconcile rec/home.example.com` runs ddns). A manual reconcile is a full verify: ddns re-reads Cloudflare instead of its "IP unchanged" fast path |
| `hearthctl status [--check] [--wait-ready 2m]` | health and all controllers; `--check` exits 7 unless all are Ready |
| `hearthctl notify [--warning] [--wait 30s] <message\|->` | send a message to every notifier receiver now, through the daemon (no token needed: for scripts, cron jobs and agents). Fails unless every receiver got it within `--wait` |
| `hearthctl logs [-f] [-n 100] [--since "1h ago"]` | the daemon's logs (`journalctl -u hearthctl`; text only). Needs membership in `systemd-journal` (or `adm`), or `sudo` |

### Host and tooling

| Command | Purpose |
|---|---|
| `hearthctl auth cloudflare [--token-stdin] [--via-cf-cli --zone example.com]` | store a Cloudflare token (through the daemon) |
| `hearthctl auth status` | provider, whether a token is stored, its source, verification, and zones (never the token) |
| `hearthctl telegram setup [--token-stdin] [--node NAME] [--wait 10m]` | connect this node to Telegram in one step: store its bot token (or BotFather's whole message), set the bot's photo, description and menu, then pair with the one-time link it prints (a group topic, created for the node, or your private chat): the owner, the place and the alerts Receiver are written in one config update |
| `hearthctl telegram join <code> [--token-stdin] [--node NAME] [--topic ID]` | join the fleet group as a member with the shared bot token and the leader's join code: makes (or reuses) this node's topic, and writes the bot (member), the notifier and its Receiver |
| `hearthctl telegram join-code` | print the join code for this node's group |
| `hearthctl auth export <provider\|secret/name>` | root only; writes a stored secret's value to a pipe (never a terminal), e.g. `sudo hearthctl auth export telegram \| ssh other hearthctl telegram join … --token-stdin` |
| `hearthctl auth telegram [--token-stdin] [--secret NAME]` | store a Telegram bot token for the notifier (verified with Telegram first); lists the bot's recent chats and their ids |
| `hearthctl auth gdrive --client-id ID [--client-secret-stdin]` | authorise Google Drive for backups (device flow, scope `drive.file`) |
| `hearthctl auth secret <name> [--from-stdin]` | store any secret a spec refers to (S3 secret key, webhook URL) |
| `hearthctl auth remove cloudflare\|telegram\|gdrive\|secret/<name>` | delete a stored secret |
| `sudo hearthctl auth rotate-key` | replace the data key and re-encrypt every stored secret (root; restarts the daemon) |
| `hearthctl config path \| show \| validate \| init` | manage the config file |
| `hearthctl tui` | interactive terminal UI |
| `hearthctl install [--admin USER]... [--no-start]` | set up the system user, directories, binary, systemd units, and the agent skill for admins who use Claude Code (root) |
| `hearthctl uninstall [--purge]` | remove the service, units and binary (root); `--purge` also removes config, state and the user |
| `hearthctl self-update [--check] [--version vX.Y.Z] [--allow-downgrade]` | update from a signed release (root, except `--check`). See [Operations](operations.md#updates) |
| `hearthctl mcp serve <feature> \| list \| config [--feature F]... [--ssh user@host]` | MCP servers for AI agents, one per feature (see [MCP](agents.md#mcp-model-context-protocol)) |
| `hearthctl skill print \| path \| install [--dir DIR] [--user NAME]` | the agent skill (`~/.claude/skills/hearthctl/SKILL.md`) |
| `hearthctl schema` | the whole command tree as JSON (for agents) |
| `hearthctl version` | print the version |

`hearthctl daemon [--dry-run]` (the controller manager, started by systemd) is hidden
from help.

## Resources

| Kind | Short | Plural | What it is | Writable |
|---|---|---|---|---|
| `Controller` | `ctl` | `controllers` | one per feature, each running in its own process: `spec.enabled`, `spec.dryRun`, `spec.settings` (the controller's config spec, minus what other kinds own). Status: phase, conditions, last success, failures, `process` (pid, CPU and memory (PSS) with peaks, restarts), details | apply/patch/edit; not creatable or deletable |
| `DNSRecord` | `rec` | `dnsrecords` | a ddns record, named by its fqdn (`<fqdn>/AAAA` for an explicit AAAA next to an A of the same name). Spec: `zone` (empty: discovered), `type`, `proxied`, `ttl`, `create`. Status: current, desired, in sync, reason, record ID | yes |
| `Event` | `ev` | `events` | what a controller did or noticed, newest first (from the daemon) | read-only |
| `Secret` | `sec` | `secrets` | a stored credential: provider, present, source (`file`: an encrypted `<name>.enc`). Values are never shown; set one with `hearthctl auth cloudflare` | read-only |

```sh
hearthctl get rec                                   # NAME STATUS ZONE TYPE CURRENT
hearthctl get rec/home.example.com -o yaml > rec.yaml
$EDITOR rec.yaml && hearthctl apply -f rec.yaml --dry-run && hearthctl apply -f rec.yaml
hearthctl patch ctl/ddns -p '{"spec":{"settings":{"interval":"10m"}}}'
hearthctl get controllers -o yaml | hearthctl apply -f -    # round trip: unchanged
hearthctl delete rec/old.example.com --dry-run              # prints what delete does not do
```

### Columns

Table columns work like a CRD's `additionalPrinterColumns`: each one reads the
object as `get -o json` prints it, through a `jsonPath` or a CEL `expression`, so
what a table shows is always in the object's `status` or `spec`. `hearthctl
api-resources --json` lists every kind's columns. A cell with no value shows `-`.

| Field | Meaning |
|---|---|
| `name` | header |
| `jsonPath` | kubectl subset: `.status.phase`, `.spec.labels['a.b']`, `.items[0]`, `.items[*].name`, `.status.conditions[?(@.type=="Ready")].message` |
| `expression` | CEL over `self` (the object), with `quantity(n)` (`12Mi`), `percent(n)` (`3.1%`), `age(t)` (`5m`) and the CEL strings extension |
| `type` | `string` (default), `integer`, `number`, `boolean`, `date` (printed as an age) |
| `format` | for integer and number: `bytes` (`12Mi`) or `percent` |
| `priority` | `0` is always shown; higher numbers are dropped first when the terminal is narrow (`-o wide` shows all) |
| `health` | CEL over `self` and `value` (the printed cell) returning `ok`, `info`, `warn`, `bad` or `""`: the cell's and the row's colour |
| `description`, `minWidth` | documentation; the narrowest the TUI shrinks the column to |

The Controller kind's CPU and Memory columns show the current value and the peak
since the daemon started in one cell (`0.4% ↑3.1%`, `9.8Mi ↑12Mi`); Restarts reads
like kubectl's (`1 (5m ago)`).

Add your own in the config file, per kind (name, plural or short name). A column
named like a built-in one replaces it; the others are added at the end. A bad
expression or an unknown kind fails config validation.

```yaml
additionalPrinterColumns:
  ctl:
    - name: PID
      type: integer
      jsonPath: .status.process.pid
    - name: CPU time
      priority: 2
      expression: 'string(self.status.process.cpuSeconds) + "s"'
  rec:
    - name: Desired
      jsonPath: .status.desired
      health: 'value == self.status.current ? "" : "warn"'
```

One-off columns, without touching the config:

```sh
hearthctl get ctl -o custom-columns=NAME:.metadata.name,PID:.status.process.pid
hearthctl get ctl ddns -o jsonpath='{.status.process.memoryPeakBytes}'
hearthctl get rec -o jsonpath='{.items[*].metadata.name}'
```

**Consistency.** Every write (apply, patch, create, edit, delete, enable, disable) runs
inside one `config.Update`: under an exclusive lock, validated with the owning
controller's spec check, and written atomically (temp file, fsync, rename), keeping the
comments in the file. A multi-document `apply` is all or nothing. Objects from `get`
carry `metadata.resourceVersion`; applying one that is no longer current fails with
`conflict` (exit 8) and writes nothing. Without it, the last writer wins. `patch`
re-reads and retries by itself unless the patch pins a `resourceVersion`.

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
stored; use `hearthctl check ddns` to test it end to end. Remove the token with
`hearthctl auth remove cloudflare`.

## Terminal UI (`hearthctl tui`)

A full-screen, k9s-style browser for the same resources as `hearthctl get`:
Controllers (`:ctl`), DNS records (`:rec`), Events (`:ev`) and Secrets (`:sec`). It
opens on DNS records when ddns is enabled, otherwise on Controllers, and refreshes
every 2 seconds. The header shows the host, version, daemon uptime, the public IP and
each controller's phase, next to the number keys for each resource and the keys that
work on the current screen. Colour carries meaning: green is ready, blue is
information or in progress, amber is degraded or pending, red is failed. When the daemon is down, tables still list what the config holds
and the status columns show `-`. Edits go through the same validation as
`hearthctl apply`; a save that fails reopens your editor with the error on top, like
`kubectl edit`. Tokens are never shown: `a` on Secrets opens the guided Cloudflare
token prompt (masked input, verified before it is stored).

| Key | Action |
|---|---|
| `j` `k` / `↑` `↓`, `PgUp` `PgDn`, `g` `G` | move, page, first or last row |
| `enter`, `d` | describe the selected object (spec, conditions, recent events) |
| `y` | show its YAML |
| `e` | edit in `$VISUAL` / `$EDITOR` (default `vi`); saving applies it |
| `a` | add a new object from a template (DNS records; Cloudflare token on Secrets) |
| `ctrl-d` | delete, after a confirmation (DNS records: stops managing only) |
| `r` | reconcile the owning controller now |
| `t` | enable or disable a controller |
| `1`–`9` | switch resource by its number in the header |
| `:` | open the command box: switch resource, `tab` completes; `:q` quits |
| `/` | filter rows; `esc` clears |
| `ctrl-r` | refresh now |
| `esc`, `q` | back; `q` on the main table quits |
| `?` | help: every key, in resource, general and navigation columns |

Keys that do not apply to a resource (for example `e` on Events) are not offered.

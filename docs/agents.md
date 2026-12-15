# Using hearthctl from AI agents

JSON conventions, exit codes and the MCP servers. Back to the [README](../README.md).

hearthctl is built to be driven by scripts and agents as well as people. The operating
rules for agents are also in [AGENTS.md](../AGENTS.md).

## Rules for scripts and agents

- Pass `--json` on every command. Stdout then contains exactly one JSON document.
  Logs go to stderr only.
- On success the document is the result object. On failure it is
  `{"error":{"code":"...","message":"...","hint":"..."}}`. Follow the `hint`.
- Check the exit code (table below).
- Run `hearthctl schema` to discover commands, flags, and arguments as JSON.
- Non-interactive: with `--json`, `--yes`, or a non-TTY stdin, hearthctl never prompts.
  Supply tokens with `--token-stdin`.
- Read before you write: `hearthctl api-resources`, `hearthctl get <kind> -o json`,
  `hearthctl describe <kind>/<name> --json`. Write with `create`, `patch -p '<merge patch>'`
  or `apply -f -` (full objects from `get -o yaml`), `--dry-run` first. `edit` and `logs`
  are for humans. See [CLI resources](cli.md#resources).
- Keep `metadata.resourceVersion` from `get` in what you apply. If the object changed
  meanwhile, the write fails with exit 8 (`conflict`) and nothing is written: re-read
  with `hearthctl get <kind> <name> -o yaml` and re-apply your change.
- Run `hearthctl check ddns` before `hearthctl enable ddns`. It shows what would change
  without changing anything. `check <name> --json` returns
  `{"ok","dryRun","via","error","status"}`; `check --json` with no name returns
  `{"ok","controllers":{"<name>":{...same shape...}}}`.
- Never read files under `/var/lib/hearthctl/credentials` or the data key in `/etc/hearthctl` (`credstore.encrypted/`, `data.key`).

## Exit codes

| Code | Meaning |
|---|---|
| 0 | success |
| 1 | internal error |
| 2 | invalid argument or usage |
| 3 | not found (unknown controller, record, or similar) |
| 4 | unavailable (daemon not running; error code `unavailable`) |
| 5 | permission denied (not in group `hearthctl`, or a root-only command run without `sudo`) |
| 6 | timeout |
| 7 | not ready (`status --check` fails, `check` not in sync, or a controller is Degraded) |
| 8 | conflict (stale `metadata.resourceVersion`, or `create` of an object that exists) |

## MCP (Model Context Protocol)

hearthctl ships one MCP server **per feature**, so an agent attaches only what it
needs and sees a short tool list instead of the whole command tree:

| Feature | Server command | Manages |
|---|---|---|
| `core` | `hearthctl mcp serve core` | health, every resource kind (get/describe/create/apply/patch/delete), controllers, config, auth status, feature discovery |
| `ddns` | `hearthctl mcp serve ddns` | Cloudflare DNS records pointed at this host |
| `selfupdate` | `hearthctl mcp serve selfupdate` | release checks for hearthctl itself |
| `node` | `hearthctl mcp serve node` | this host's health conditions (read-only) |
| `notifier` | `hearthctl mcp serve notifier` | receivers for event notifications |
| `backup` | `hearthctl mcp serve backup` | encrypted, scheduled backups |
| `bot` | `hearthctl mcp serve bot` | the Telegram chat bot that answers /status, /ip, ... |

Every controller compiled into the binary gets its own server. `hearthctl mcp list`
shows them with their tools.

Each tool runs the matching CLI command in the same process with `--json`, so a tool
behaves exactly like the command. The result's `structuredContent` is the command's JSON
document. On failure `isError` is true and the document is
`{"error":{"code","message","hint"}}`. The server speaks newline-delimited JSON-RPC
over stdio. Logs go to stderr only.

### Attach from Claude Code

Print a ready-to-paste `.mcp.json` (all features unless `--feature` is given):

```sh
hearthctl mcp config --feature ddns                    # hearthctl runs locally
hearthctl mcp config --feature ddns --ssh pi@raspberrypi  # hearthctl runs on the Pi
```

Local:

```json
{"mcpServers": {"hearthctl-ddns": {"command": "hearthctl", "args": ["mcp", "serve", "ddns"]}}}
```

Over SSH (key-based login; the remote user must be in the `hearthctl` group):

```json
{"mcpServers": {"hearthctl-ddns": {"command": "ssh", "args": ["pi@raspberrypi", "hearthctl", "mcp", "serve", "ddns"]}}}
```

`--config` and `--socket` given to `mcp config` are passed on to the server command.

### Tools

Tool names are the CLI path in snake_case. Core tools have no prefix. Feature tools
start with the feature name and are pre-scoped: every feature has `<feature>_status`
(describe its Controller), `<feature>_reconcile`, `<feature>_enable`,
`<feature>_disable`, `<feature>_check` and `<feature>_configure` (patch its
`spec.settings`), plus `<feature>_get|describe|create|apply|patch|delete` for each
resource kind it owns (`create` only where the kind supports it). `apply` takes the
manifest as the `stdin` argument (YAML or JSON); nothing goes through a shell.

| Server | Tools |
|---|---|
| `core` | `status`, `version`, `api_resources`, `get`, `describe`, `create`, `apply`, `patch`, `delete`, `enable`, `disable`, `reconcile`, `check`, `config_show`, `config_validate`, `auth_status`, `features` |
| `ddns` | `ddns_status`, `ddns_reconcile`, `ddns_enable`, `ddns_disable`, `ddns_check`, `ddns_configure`, `ddns_get`, `ddns_describe`, `ddns_create`, `ddns_apply`, `ddns_patch`, `ddns_delete` (DNSRecord) |
| `selfupdate` | `selfupdate_check` (release check, `self-update --check`), `selfupdate_status`, `selfupdate_reconcile`, `selfupdate_enable`, `selfupdate_disable`, `selfupdate_configure` |

Events are read with `get` (`{"kind":"events"}`). Secrets appear only as metadata
(`get secrets`: provider, present, source), never values.

Tools carry MCP annotations: `readOnlyHint` for commands that change nothing,
`destructiveHint` for `delete`, `*_delete`, `disable` and `*_disable`, and
`openWorldHint` for tools that reach the internet (`check`, `create`, `reconcile`,
`selfupdate_check`, `auth_status` and their feature variants).

### MCP security

- No tool handles secrets. `auth cloudflare`, `auth remove` and `auth rotate-key` are not exposed. The
  server instructions tell the agent to ask a human to run `hearthctl auth cloudflare`.
- Root-only and long-running commands are never exposed: `install`, `uninstall`,
  `self-update` (only `self-update --check` is, as `selfupdate_check`), `daemon`,
  `config init`. Interactive or streaming commands are not exposed either: `edit`,
  `tui`, `logs`, `skill`.
- Tools run with the permissions of the user who starts the server. A member of the
  `hearthctl` group needs no `sudo` for any of them.
- `delete` / `ddns_delete` of a DNSRecord stops managing it. It never deletes anything in Cloudflare.

## Agent skill

`hearthctl skill install` writes `~/.claude/skills/hearthctl/SKILL.md`, a short (under
60 lines) skill that tells Claude Code and similar agents how to drive hearthctl
safely: `--json`, read before write, `--dry-run`, exit codes, conflicts, and never
touching credentials. `sudo hearthctl install` does this for every `--admin` that already
has a `~/.claude` directory, running as that user (`runuser`, or `su`), never writing into
a home as root. The install is idempotent and refuses symlinked directories.

```sh
hearthctl skill print                 # the skill, as installed
hearthctl skill path                  # where it goes
hearthctl skill install [--dir DIR]   # (re)write it; --dir for a project's .claude/skills
```

`self-update` replaces the binary but cannot reach user homes, so a skill can be a
version behind. It is written to stay valid across versions; run
`hearthctl skill install` after an upgrade to refresh the version line.

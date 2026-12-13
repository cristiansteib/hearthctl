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
- Run `hearthctl ddns check` before `controller enable ddns`. It shows what would change
  without changing anything.
- Never read files under `/var/lib/hearthctl/credentials` (or the old `/etc/hearthctl/credentials`).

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
| 7 | not ready (`status --check` fails, or a controller is Degraded) |

## MCP (Model Context Protocol)

hearthctl ships one MCP server **per feature**, so an agent attaches only what it
needs and sees a short tool list instead of the whole command tree:

| Feature | Server command | Manages |
|---|---|---|
| `core` | `hearthctl mcp serve core` | health, controllers, events, config, auth status, feature discovery |
| `ddns` | `hearthctl mcp serve ddns` | Cloudflare DNS records pointed at this host |
| `selfupdate` | `hearthctl mcp serve selfupdate` | release checks for hearthctl itself |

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
start with the feature name, and every feature has `<feature>_status`,
`<feature>_reconcile`, `<feature>_enable` and `<feature>_disable`, bound to its
controller.

| Server | Tools |
|---|---|
| `core` | `status`, `version`, `controller_list`, `controller_describe`, `controller_enable`, `controller_disable`, `controller_reconcile`, `events`, `config_show`, `config_validate`, `auth_status`, `features` |
| `ddns` | `ddns_status`, `ddns_reconcile`, `ddns_enable`, `ddns_disable`, `ddns_add_record`, `ddns_remove_record`, `ddns_set`, `ddns_check` |
| `selfupdate` | `selfupdate_status`, `selfupdate_reconcile`, `selfupdate_enable`, `selfupdate_disable`, `selfupdate_check` |

Tools carry MCP annotations: `readOnlyHint` for commands that change nothing,
`destructiveHint` for `*_remove_record` and `*_disable`, and `openWorldHint` for tools
that reach the internet (`ddns_check`, `selfupdate_check`, `*_reconcile`, `auth_status`).

### MCP security

- No tool handles secrets. `auth cloudflare` and `auth remove` are not exposed. The
  server instructions tell the agent to ask a human to run `hearthctl auth cloudflare`.
- Root-only and long-running commands are never exposed: `install`, `uninstall`,
  `self-update` (only `self-update --check` is, as `selfupdate_check`), `daemon`, `ui`,
  and `config init`.
- Tools run with the permissions of the user who starts the server. A member of the
  `hearthctl` group needs no `sudo` for any of them.
- `ddns_remove_record` stops managing a record. It never deletes anything in Cloudflare.

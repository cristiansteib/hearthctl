# AGENTS.md

Operating manual for AI agents using or developing hearthctl. Read `docs/DESIGN.md`
for the full design; it is the source of truth for commands, paths, and behaviour.
User-facing details: [docs/agents.md](docs/agents.md) (JSON, exit codes, MCP) and
[docs/development.md](docs/development.md) (make targets, dev setup, releasing).

## Using hearthctl on a host

- Always pass `--json`. Stdout then holds exactly one JSON document. Read logs from
  stderr or `journalctl -u hearthctl`, never from stdout.
- On failure, parse `{"error":{"code","message","hint"}}` and follow the `hint`.
- Check the exit code: 0 ok, 1 internal, 2 invalid argument, 3 not found,
  4 unavailable (daemon down), 5 permission denied, 6 timeout, 7 not ready, 8 conflict.
- Discover commands and flags with `hearthctl schema` instead of guessing.
- Never prompt a human when `--json`, `--yes`, or a non-TTY stdin is in effect. Pass
  secrets with `--token-stdin`.
- Read before you write: `hearthctl api-resources`, `hearthctl get <kind>`,
  `hearthctl get <kind>/<name> -o yaml`. Write with `create`, `patch` (JSON merge patch),
  or `apply -f -` with full objects; try `--dry-run` first. Keep
  `metadata.resourceVersion`: a stale one fails with exit 8 (`conflict`); re-read and
  retry. `edit` is interactive (humans only).
- Run `hearthctl check ddns` before `hearthctl enable ddns`. It is a
  dry-run and changes nothing.
- Never read files under `/var/lib/hearthctl/credentials` or the data key in `/etc/hearthctl` (`credstore.encrypted/`, `data.key`). Never print, log, or echo a token.
  Store credentials with `hearthctl auth cloudflare --token-stdin`: it goes through the
  daemon, so it needs no `sudo` when your user is in the `hearthctl` group.
- Permission model: the daemon runs as the unprivileged `hearthctl` user. Group
  `hearthctl` members run every command without `sudo`. Only `install`, `uninstall`,
  `self-update` and `auth rotate-key` need root; run without it they fail with `permission_denied` (exit 5)
  and the hint `sudo hearthctl install` (or the matching command). Exit 5 on any other
  command means the user is not in the group: `sudo usermod -aG hearthctl <user>`, then
  log in again.
- `auth` and `check` use the daemon when it is reachable. When it is not, they fall
  back to direct access, which needs root; otherwise they fail with `unavailable` (exit 4)
  and the hint `sudo systemctl start hearthctl`.
- `hearthctl auth status` reports whether a token exists. It never shows the value.
- Deleting a DNS record (`hearthctl delete rec/<name>`) stops management only. It does not
  delete anything in Cloudflare.

### MCP feature servers

- Prefer MCP over shelling out when your client supports it. Attach only the feature you
  need: `hearthctl mcp serve core`, `hearthctl mcp serve ddns`, and so on. With only core
  attached, call `features` to find the others. `hearthctl mcp config --feature ddns
  [--ssh user@host]` prints the `.mcp.json` entry.
- Call `<feature>_status` first. Tool results are the CLI's `--json` documents. On
  `isError`, follow `error.hint`.
- No tool takes a secret, and no tool needs `sudo`. For credentials, ask the human to
  run `hearthctl auth cloudflare`. For updates, ask them to run `sudo hearthctl self-update`.

## Developing hearthctl

Commands:

```sh
make build      # bin/hearthctl
make test       # go test -race ./...
make lint       # go vet + gofmt check; must pass before commit
make release    # dist/ archives + checksums.txt (then make sign / verify-release)
make e2e        # systemd-in-Docker end-to-end test (install, ddns, self-update)
make help
```

Run unprivileged against `./.dev/` (git-ignored; start the daemon there too, because
`auth` writes credentials through it) with `HEARTHCTL_CONFIG`,
`HEARTHCTL_STATE_DIR`, `HEARTHCTL_SECRETS_DIR`, and `HEARTHCTL_SOCKET` pointing there.
Do not run the daemon against `/etc` or `/var/lib` from a development checkout.

Rules:

- **Do not add dependencies** to `go.mod` without asking the integrator first. Use the
  pinned set and the standard library (`log/slog`, `net/http`).
- Do not change the frozen contracts without asking: `internal/config/types.go`,
  `internal/secrets/store.go`, `internal/runtime/types.go`, `internal/api/types.go`.
- Do not change the interfaces listed in DESIGN's "Internal Go APIs" section.
- Packaging: the systemd units live only in `deploy/systemd/` and are embedded into the
  binary by `deploy/embed.go`; `hearthctl install` writes them. There is no copy of a
  unit in `scripts/install.sh`. Check unit edits with `systemd-analyze verify
  deploy/systemd/*.service deploy/systemd/*.path` (a missing-binary warning is fine).
  `scripts/install.sh` is a thin POSIX sh front-end (download, verify, run
  `hearthctl install`); keep it `shellcheck`-clean and its embedded public key in sync
  with `internal/update/pubkey.go`.
- Root-only code (`internal/cli/install.go`) takes its command runner, user database and
  filesystem root through the `Installer` struct. Test it against a temp root with a fake
  runner; never run it for real in tests.
- Anything that stores a secret goes through the daemon API (`PUT /v1/secrets/{name}`),
  not the credentials directory. Secret values must never be logged or returned.
- **Storage.** No database. Config and resource manifests are YAML. Every
  machine-written state file is JSONC (`*.jsonc`, a leading `//` comment saying what it
  is and that hearthctl rewrites it): encode with `jsonc.Marshal` and decode with
  `jsonc.Unmarshal` (`internal/jsonc`), and write only through `internal/safefs`
  (`Dir.WriteJSONC` / `Dir.WriteFile`: temp file, fsync, rename, dir fsync). Never
  hand-roll a write.
- **Secrets** live only in the encrypted store (`secrets.EncryptedStore`: `<name>.enc`,
  AES-256-GCM under the data key). Never write a secret, or the data key, anywhere
  else, and never put key material in argv, the environment, a log or a temp file;
  pipe it to `systemd-creds` on stdin.
- Edit the config with `config.Update` (node-level, keeps the comments `config init`
  wrote), not by decoding to `*Config` and calling `config.Save`. Both write mode 0660
  and keep the file's group, so a group member can save the config in the setgid
  `/etc/hearthctl`. Do not write the config another way.
- `Reconcile` must not branch on `Request.Reason` for correctness; it may use it to
  choose how much to verify (ddns skips its fast path on `manual` and `config`).
- Documentation changes go in the same commit as the code they describe. DESIGN.md is
  the spec. README.md is the short, human-first front page; the user guide lives in `docs/` (index: `docs/README.md`).

### Adding a controller

1. Create `internal/controllers/<name>/`. Implement `runtime.Controller`. Keep the
   reconcile logic level-based and idempotent. Dry-run must make no writes.
2. Define `Spec` (yaml and json tags) with `Validate()` and a defaults function.
   Decode it with `config.DecodeSpec`. Never write unvalidated data.
3. Register it in `init()` with `runtime.Register`.
4. Add a blank import in `cmd/hearthctl/main.go`, so the controller is compiled in and
   registered.
5. **Expose it as resources.** Every controller is a `Controller` object automatically
   (its spec becomes `spec.settings`). Anything users manage *inside* a controller
   (records, backup targets, ...) must be its own resource kind, not new CLI flags:
   register it from the controller package with `resources.RegisterKind` (see
   `internal/controllers/ddns/resources.go`: `Handler` with `List`/`Apply`/`Delete`,
   `Owner()`, `OwnedSpecKeys()`, columns, a commented `Template`, `DeleteNote`). Apply
   edits the config doc in place (comments kept) and calls `env.Touch(<controller>)`
   so the store validates the spec. The CLI verbs, the TUI and the MCP servers pick
   the kind up with no further code. Do not add per-feature CLI command groups.
6. Document it: a section in `docs/DESIGN.md` (spec, reconcile steps, errors, status
   conditions), a config example, and a user section in `docs/configuration.md` (plus one line in README.md's "What it takes care of").
7. Write tests with a fake `StatusRecorder` (`runtime.NewMemoryStatus` or a hand-written
   fake). Cover: converged no-op, drift corrected, dry-run makes no writes, ambiguous or
   missing records refused, bad input rejected, and error classification (retryable
   versus auth). Use `httptest` for any HTTP API. Never call the real Cloudflare API in
   tests.
8. Run `make lint test` before committing.

### MCP for a new controller

A controller gets its MCP server (`hearthctl mcp serve <name>`) automatically. It
always has `<name>_status|reconcile|enable|disable|check|configure`, plus
`<name>_get|describe|create|apply|patch|delete` for each resource kind it owns. A
visible CLI group with the controller's name would add its leaves as `<name>_<sub>`, but
prefer resource kinds over new command groups. Set `annotate(cmd, daemon,
mutates, output)` correctly: `mutates` drives `readOnlyHint`. Edit
`internal/cli/mcp_catalog.go` only for an alias (a CLI group named differently, like
`self-update`), commands to exclude, extra tools, `openWorldHint` / `idempotentHint`
overrides, or feature instructions. Never expose a command that needs root, runs
forever, prompts, or carries a secret. Add those to `mcpNever`.

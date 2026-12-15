# hearthctl — design

A single Go binary for keeping a bare-metal / home-lab host (Raspberry Pi first)
in its desired state. Each feature is a **controller**, modelled on the Kubernetes
controller-manager: desired state in a spec, observed state in a status,
a level-based idempotent `Reconcile` that converges them, triggered by events
**and** periodic resync, with backoff on failure.

First controller: **ddns** (keep Cloudflare DNS records pointed at this host's
public IP). Next: **backups**. Features are opt-in; a disabled controller costs nothing.

## Goals / non-goals

- Safe by default: never delete external resources; never write unvalidated data;
  dry-run everywhere; least-privilege credentials.
- Self-healing: crashes → systemd restart; hung loop → systemd watchdog kill;
  failing source → restarted with backoff; failing reconcile → exponential backoff
  (honouring a server `Retry-After`, max 1h) + periodic resync; the watchdog uses
  monotonic time only (immune to clock steps); bad config reload → keep last good config.
- **AI-agent ready**: every command supports `--json`, never prompts when
  `--json` / `--yes` / non-TTY, stable error codes + exit codes, actionable
  `hint`s, and `hearthctl schema --json` describes the whole CLI.
- No network listener. Local control API on a Unix socket; remote = SSH.
- Non-goal: multi-host orchestration (that is lsvbot's job, if ever).

## Binary and processes

```
hearthctl daemon        # controller manager, run by systemd (Type=notify, watchdog)
  hearthctl controller-host <name>   # one child process per enabled controller
hearthctl <command>     # CLI, talks to daemon over Unix socket, edits config file
hearthctl tui           # TUI (Bubble Tea), a client of the same API + config
```

## Layout and package ownership

| Path | Contents |
|---|---|
| `cmd/hearthctl/main.go` | calls `cli.Execute()`; blank-imports controllers to register them |
| `internal/runtime` | `types.go` (contract, frozen), `manager.go`, `workqueue.go`, `sources.go` (ticker, manual), `status.go` (StatusRecorder impl + persistence + event ring) |
| `internal/runtime/netlinksrc` | Linux netlink source (addr + route changes, debounced); stub on non-linux |
| `internal/config` | `types.go` (contract, frozen), `load.go` (Load/Save atomic/Validate/Default), `edit.go` (node-level `Update`/`Doc`, comment-preserving; `WriteValidated` for whole-file writes), `lock_unix.go` (flock on `<config>.lock`), `watch.go` (fsnotify, debounced, handles editor rename-replace) |
| `internal/secrets` | `store.go` (contract, frozen), `encrypted.go` (EncryptedStore: `<name>.enc`, atomic, symlink-safe; `Reencrypt` for key rotation), `envelope.go` (AES-256-GCM envelope), `key.go` (KeyLoader: data key from $CREDENTIALS_DIRECTORY, the systemd-creds credential, or the key file). See [Storage](#storage) |
| `internal/jsonc` | JSONC for state files: `Strip` (comments, trailing commas), `Unmarshal`, `Marshal(v, header)` |
| `internal/safefs` | symlink-safe, descriptor-based file primitives; every durable write (`WriteFile`, `WriteFileExclusive`, `WriteJSONC`: temp, fsync, rename or link, dir fsync) |
| `internal/systemd` | `notify.go`: sd_notify (READY=1 sent only by the daemon once the API socket listens; the manager sends STATUS=, WATCHDOG=1, STOPPING=1) over $NOTIFY_SOCKET, watchdog interval from $WATCHDOG_USEC; hand-written, no dep |
| `internal/api` | `types.go` (contract, frozen), `server.go`, `client.go` |
| `internal/cli` | cobra commands, output helpers (`--json`/table), exit codes, `schema` |
| `internal/tui` | Bubble Tea app |
| `internal/providers/cloudflare` | raw net/http Cloudflare API v4 client |
| `internal/controllers/ddns` | ddns controller, IP observation, CLI subcommands registration helper |
| `deploy/systemd/hearthctl.service`, `scripts/install.sh`, `Makefile`, `README.md`, `AGENTS.md` | packaging/docs |

Dependencies are pinned in go.mod (cobra, yaml.v3, fsnotify, bubbletea/bubbles/lipgloss,
vishvananda/netlink, x/term). **Do not add dependencies** without the integrator's OK.
Use `log/slog` for logging; stdlib `net/http` for HTTP.

## Runtime (controller manager)

- `Manager` owns: config (current good copy), one worker goroutine per enabled
  controller, its work queue, its sources, and its StatusRecorder.
- Work queue (per controller): dedupes pending keys; a key is never processed
  concurrently with itself; `AddAfter` for delayed requeue; per-key exponential
  backoff on error (base 5s, factor 2, max 10m, ±20% jitter), reset on success;
  rate limit ≥ 1s between reconciles of the same key.
- After a successful reconcile: requeue after `Result.RequeueAfter` or
  `ResyncInterval()`. After an error: requeue with backoff, increment
  `ConsecutiveFailures`, set Degraded condition, Phase=Degraded (≥1 failure)
  or Failed (≥5 failures). Reconcile gets a timeout context (2m).
- `Request.Reason` ("start", "resync", "retry", "config", "manual", "secret", "check", ...):
  Reconcile must not branch on it for correctness; it may use it to choose how much
  (cost) to verify.
- Events: when a controller records its own Warning event during a reconcile that then
  fails, the manager does not add its generic `ReconcileFailed` Warning (same text,
  different reason). Without a controller Warning it still does; crossing into Failed
  always emits `Failed`.
- Panics in Reconcile or Sources are recovered, logged with stack, treated as errors.
- Sources: manager always adds `resync` ticker + `manual` (API trigger) + `config`
  (enqueue when this controller's spec changed). Controller adds its own
  (ddns: netlink). Source errors → restart with backoff; never crash the daemon.
- Config reload (fsnotify, debounced 500ms, or `POST /v1/reload`): parse+validate;
  on error keep previous config and expose `Health.ConfigError`. Diff: start newly
  enabled controllers, stop disabled ones (cancel ctx, wait), call `Configure` on
  changed specs then enqueue. The manager reconciling its own controller set is
  itself level-based.
- Status persisted (atomic write, JSONC) to `<state>/status.jsonc` on change (debounced),
  loaded at start so `status` is meaningful right after restart. To spare SD
  cards, a change of only the reconcile timestamps (`lastReconcileTime`,
  `lastSuccessTime`, `nextReconcileTime`) or of volatile details (a controller's
  details may implement `runtime.StableDetailer`; ddns drops `observedAt`,
  `lastFullVerify` and `fastPath`) does not cause a write; the final flush at
  shutdown writes them. An idle, in-sync daemon writes nothing. Events: ring
  buffer of 200, also logged.
- Process isolation: every enabled controller runs in its own child process,
  the same binary re-executed from `/proc/self/exe` (so it always matches the
  running daemon, even after a self-update replaced the file) as the hidden
  `hearthctl controller-host <name>`. The manager is unchanged: it drives a
  proxy `Controller` (`runtime/remote.go`) that forwards `Configure` and
  `Reconcile` over the child's stdin/stdout as JSON lines; the child
  (`runtime/host.go`) runs the controller's own sources and sends status
  (conditions, details, events) and source events back, always before the reply
  to the call that caused them. Retry-After hints and cancellation cross the
  boundary. A crash is contained: the daemon records `ProcessExited`, reconciles
  at once in a new process (queue backoff paces a crash loop) and counts the
  restart. A child that ignores a cancel for 5s is killed (`ProcessKilled`).
  Children die with the daemon (`PR_SET_PDEATHSIG`), ignore systemd's stop
  signal (the daemon ends them in order by closing stdin) and log to the
  journal through the daemon's stderr. A spec change is applied in the running
  process; only dry-run changes restart it. `check` runs in a throwaway child.
- Memory: controller processes run with `GOMAXPROCS=1` and `GOGC=50` (they wait
  on the network and keep a heap of 1–2 MiB) and return freed memory to the OS
  after each reconcile, as they then idle until the next one.
- Metrics: the daemon samples each child's `/proc/<pid>/stat` and `status` every
  2s: CPU (% of one core) and memory, with peaks since the daemon started,
  CPU seconds and restarts. Memory is PSS (`smaps_rollup`): private memory plus an
  equal share of the pages processes share, mostly the hearthctl binary, so the
  daemon's and its controllers' figures add up to what they really use (RSS would
  count the binary once per process); RSS is the fallback. They are
  in `status.process` of each Controller, the `CPU`/`Memory` columns of
  `get ctl` and the TUI (now and ↑peak in one cell), and (for the daemon process itself) `Health.process`.
  Never persisted.
- Watchdog: a supervisor goroutine pings `WATCHDOG=1` only while the manager's
  main loop and every worker are responsive (each worker heartbeats; a worker
  stuck in Reconcile past its timeout+grace makes the daemon stop pinging →
  systemd restarts it). `STATUS=` line summarises e.g. "2 controllers, ddns Ready".
- Shutdown on SIGINT/SIGTERM: `STOPPING=1`, stop accepting API, cancel controllers,
  wait ≤10s, flush status.
- Process modes (`Registration.Process`): `ProcessLongLived` (default, above);
  `ProcessOnDemand`: the child is spawned for a reconcile and retired after
  `IdleExit` (default 30s) without one, so a controller that runs rarely (notifier,
  backup) holds no memory in between; an idle exit is not a restart and the CPU/Memory
  columns show `idle ↑peak`; `ProcessInDaemon`: a goroutine of the daemon, for a
  controller cheaper than a process (node: a few /proc reads a minute).
  `Registration.ReconcileTimeout` overrides the 2m timeout (backup: 6h), and the
  watchdog uses the same per-controller limit.
- API server and watches: the daemon publishes a `Change{type, kind, name, controller,
  object}` for every event (Added) and controller status change (Modified) on an
  in-memory bus. `GET /v1/watch` streams it as NDJSON (a Bookmark line every 30s;
  `get --watch` uses it); a subscriber that falls 256 changes behind is dropped and must
  re-list. `Registration.Watches` names kinds a controller reacts to: the manager
  enqueues a reconcile (reason `watch`) when one changes, ignoring changes the
  controller caused itself. The notifier watches `Event`; a controller in a child
  reads events since a time through the daemon (`getEvents`).
- Mounted secrets: `Registration.Secrets(decode)` returns the secret names a spec
  references. The controller's `Deps.Secrets` is a read-only scope of only those names,
  updated with the spec. Children never get `CREDENTIALS_DIRECTORY`; they ask the
  daemon (`getSecret`, protocol 2), which answers from the scope. Asks time out after
  15s.

## Config

`/etc/hearthctl/config.yaml` (see `internal/config/types.go`). CLI writes it
atomically (temp+fsync+rename, preserve mode 0640) and validates the spec via
the controller's `Configure` before saving (build controller with no-op deps).
Example:

```yaml
apiVersion: hearthctl/v1
daemon:
  logLevel: info
controllers:
  ddns:
    enabled: true
    spec:
      interval: 5m
      ipv4: true
      ipv6: false
      records:
        - zone: example.com
          name: home.example.com
          type: A            # A | AAAA (if omitted: A when ipv4, AAAA when ipv6 -> one entry each)
          proxied: false     # only applied when creating
          ttl: 0             # 0 = keep existing / auto(1) on create
          create: false      # create record if missing; default false (safe)
      sources:               # optional; defaults below
        ipv4: [https://api4.ipify.org, https://ipv4.icanhazip.com, https://v4.ident.me, cloudflare-trace]
        ipv6: [https://api6.ipify.org, https://ipv6.icanhazip.com, https://v6.ident.me, cloudflare-trace]
        quorum: 2            # min agreeing sources
      ipv6Interface: ""      # optional: take global IPv6 from this iface instead of HTTP (Linux: skips temporary/deprecated/tentative addrs, prefers longest preferred lifetime)
```

## ddns controller

Reconcile (key = DefaultKey; one pass handles all records):
1. **Observe desired IP** per family: query sources concurrently (timeout 5s each,
   body limit 256B, must parse with `netip.ParseAddr`, family must match). Pick the
   value reported by ≥ quorum sources; if no quorum → error `NoIPQuorum` (do not
   touch DNS). `cloudflare-trace` = GET https://1.1.1.1/cdn-cgi/trace (v4) /
   https://[2606:4700:4700::1111]/cdn-cgi/trace (v6), parse `ip=` line.
   Reject non-global addresses: private, loopback, link-local, multicast,
   unspecified, CGNAT 100.64.0.0/10, 192.0.0.0/24, documentation ranges,
   198.18.0.0/15, 240.0.0.0/4, ULA fc00::/7, 64:ff9b::/96 → error `NonPublicIP`
   with hint mentioning CGNAT / Cloudflare Tunnel.
2. **Observe actual**: for each record, resolve zone ID by name (cache in status
   details + `<StateDir>/cache.jsonc`; invalidate on 404/401/403) and list records by
   name+type. Only `active` zones count: none → `ZoneNotFound`; more than one
   active zone with that name → `AmbiguousZone` (no writes). 0 records found → create if `create: true` else condition `RecordMissing`.
   >1 found → refuse (`AmbiguousRecord`), never pick one.
3. **Converge**: if content differs → PATCH content only (do not touch proxied/ttl
   unless creating). Then GET again and verify. DryRun → only report "would update"; pending writes leave the controller Ready (reason DryRun, "N of M records would change"), so `check ddns` exits 0 and lists them.
4. Status details: per record {name, type, zone, recordId, current, desired,
   inSync, lastChanged, lastError}; observed IPs with which sources agreed.
   Events on change: Normal "Updated home.example.com A 1.2.3.4 -> 5.6.7.8".
   Conditions: Ready (all in sync), plus Degraded with reason.
5. Errors: Cloudflare 429/5xx → retryable error (backoff); 401/403 → condition
   reason `AuthFailed`, hint `hearthctl auth cloudflare`. A token-wide failure (HTTP 401, Cloudflare code 1000/6111/9103/9106) aborts the pass and marks the remaining records AuthFailed; a permission error (403, code 10000/9109) is treated as scoped to that record's zone: the records of that zone are marked AuthFailed and the records of other zones are still reconciled (the Ready/Degraded condition still reports AuthFailed); missing token → `NoCredentials`.
- Sources: netlink addr/route changes (debounced 3s) + resync `interval` (default 5m,
  min 1m). Netlink sees LAN-side changes (DHCP renew, PPP up, link flap), not the
  router's WAN change → that is what periodic resync is for.
- Cloudflare calls: ≤ 1 GET+list per record per reconcile; if IP unchanged since last
  successful verify and last verify < 1h ago, skip the API reads (cheap fast path),
  but always do a full verify at least hourly (drift from manual edits). The fast path
  is skipped when `Request.Reason` is `manual` (`reconcile`, API trigger) or
  `config` (spec changed): a human who edited DNS by hand and then reconciles must see
  the truth. The manager passes `manual` for `Trigger` and re-queues the next run with
  `resync` (never carrying `manual`/`config` forward); when requests coalesce in the work
  queue, `manual` beats `config` beats the rest.

## node controller

Reads /proc and /sys only (meminfo, loadavg, uptime, PID 1's mountinfo because the
daemon's own view is its sandbox, statfs, thermal zones, the Pi firmware's
`get_throttled` or the `rpi_volt` hwmon, `/run/reboot-required`, timesync). It runs
in the daemon, publishes a read-only `Node` object named after the host, and keeps the
last conditions in `node/state.jsonc`, written only on a transition, so it emits
Warning/`*Resolved`/`Rebooted` events across restarts without repeating them. Its own
conditions: Ready, and Degraded while any node condition is True.

## notifier controller

On demand, watching `Event`. A reconcile reads events since each receiver's cursor
(state `notifier/state.jsonc`), sends the matching ones (Telegram: HTML, escaped, at
most 15 per message; webhook: JSON), and advances the cursor only after a send
succeeded (at least once). It remembers which warnings it sent (`open`) to send their
recovery and to rate-limit repeats (`repeatInterval`). Telegram 429 `retry_after` is
honoured. `POST /v1/events` (`hearthctl notify`) records an event of source
`hearthctl` with reason `Notification`; the notifier sends those to every receiver,
ignoring `match` and `repeatInterval`.

Anti-flood, per receiver: `repeatInterval` per controller/reason; open warnings are
tracked per controller/reason, so a recovery is sent once and only after its warning;
at most one message per `minInterval` (a burst waits, `RequeueAfter`, and goes out as
one message); at most `maxPerHour`, past which events wait and become one digest. A
message folds repeats (`×N`) and stays under 4096 characters.

## Controller isolation

Out-of-process controllers are spawned with `CLONE_NEWUSER|CLONE_NEWNS`, with one uid
and gid mapped (the daemon's) to root inside. The daemon is dumpable only while it
starts one, so that it can write the uid_map. `controller-host --sandbox-hide=<dir>`
mounts an empty read-only tmpfs over each directory, drops the bounding set and
re-executes with `--sandboxed`, which checks that no capability is left and that the
directories are empty. Mounts inherited by any namespace it could create next are
locked. A controller reports its own PSS (`memory` messages), since the daemon cannot
read the smaps of a process that is not dumpable. At startup the daemon probes this
once and records a `NotIsolated` Warning when it fails.

## bot controller

In the daemon (`Deps.Daemon`, the `DaemonAPI` subset of the manager: statuses,
events, trigger, check). One bot serves the fleet; nodes never talk to each other.

- **Leader** (`role: leader`): long-polls `getUpdates` (50s), registers the `/` menu,
  parses `cmd[@node|@all]` (`c:` optional; `fleet.go` `parseFleet`) and routes it:
  for itself, run it; for others, relay it. A 409 sets `ConflictingListener` and backs
  off 10 minutes.
- **Relay**: `getChat` shows only General's pinned message, so a command sent in
  General is pinned as is; one sent in a topic gets a ticket in General
  (`🔁 relay #<id> topic <t> → <node|topic|all>`) that is pinned instead. Pins are
  silent; the leader deletes the bot's own "pinned" service notices. For one node, it
  waits up to 20s for the node to unpin (its ack), then says the node did not answer;
  for all, it keeps the pin 12s. Then it unpins and deletes the ticket.
- **Member** (`role: member`): polls `getChat` every 3s. A pinned command is checked
  like the leader's (sender in `allowedUsers`, under 2 minutes old, rate limit, each
  message id once; the ids are kept in `relayed.jsonc`, so a restart does not answer a command that is still pinned again). A ticket is only a pointer that any token holder could write, so
  the member replies to the message it names ("👀 <node>…") and checks
  `reply_to_message` from Telegram's answer (real sender, date, text) instead; when
  that fails it deletes its reply.
- **Reply**: react 👀, answer (slow commands edit a "working…" reply), react 👌.
  `reboot` writes `<state>/reboot/request.jsonc`; the root-only
  `hearthctl-reboot.path` runs `hearthctl reboot-request`, which accepts a fresh
  request (under 2 minutes, owned by the hearthctl user) and runs `systemctl reboot`.
  The bot keeps `reboot-pending.jsonc` and, after the boot, edits its reply with the
  time it took.

The Reconcile publishes the listener's state; a dry run only verifies the token
(reading messages would consume them).

## backup controller

On demand, 6h timeout. Each backup is due by `schedule` (interval since the last
success, or a daily time); a manual reconcile runs all. A run streams tar → gzip →
age → a `Driver` (`Put/List/Delete/Describe`): `local` (write `.partial`, fsync,
rename, `O_NOFOLLOW`), `s3` (SigV4 by hand, PutObject below 5 MiB, else multipart in
5 MiB parts, aborted on error), `gdrive` (OAuth refresh token, resumable upload in
1 MiB chunks, delete = trash). Memory is bounded by one part buffer. After a successful
upload, retention (keepLast/Daily/Weekly/Monthly, restic-like) deletes expired
snapshots of that backup only. The process lowers its CPU and I/O priority. A failed
run is retried after 15m (`RetryAfter`). State: `backup/state.jsonc`.

## Cloudflare provider + auth

- Zone discovery: `GET /v1/providers/cloudflare/zones` (daemon reads the stored token and
  calls `ListZones`) returns `[{id,name,status}]`. No token: `not_found`, hint
  `hearthctl auth cloudflare`. Cloudflare rejects the token: `permission_denied`, same
  hint. `create rec <fqdn>` without `--zone` (a DNSRecord with an empty `spec.zone`) picks the longest zone name that is a
  label-aligned suffix of the fqdn (case-insensitive, trailing dot ignored;
  `ddns.MatchZone`); an already-managed record keeps its zone without a lookup. With the
  daemon down it lists zones directly when running as root with a readable token,
  otherwise fails `unavailable`. No match: `invalid_argument` listing the zones. The TUI
  add form pre-fills the zone the same way, asynchronously, and never guesses.

- `internal/providers/cloudflare`: `Client{token}` with context-aware methods:
  `VerifyToken`, `ListZones`, `ZoneIDByName`, `ListDNSRecords(zoneID, name, type)`,
  `CreateDNSRecord`, `PatchDNSRecordContent`, `GetDNSRecord`. Typed `*APIError`
  {StatusCode, Code, Message} with `Retryable()` and `IsAuth()`. Respect
  `Retry-After`. Never log the token. Base URL overridable for tests (httptest).
- `hearthctl auth cloudflare` flows (store in secrets as `cloudflare-token`):
  1. `--token-stdin` (agent/automation path) or interactive hidden prompt (x/term).
  2. Interactive guided: print the dashboard URL prefilled with the
     template (Zone:Read + DNS:Edit, name "hearthctl-<hostname>"):
     `https://dash.cloudflare.com/profile/api-tokens?permissionGroupKeys=[{"key":"zone","type":"read"},{"key":"dns","type":"edit"}]&name=hearthctl-<host>`
     (URL-encoded), then hidden prompt.
  3. `--via-cf-cli`: if `cf` (Cloudflare's official CLI) is on PATH and logged in
     (`cf auth whoami`), create a scoped token with
     `cf user tokens create --name hearthctl-<host> --policies <json>` restricted to
     the zones given by `--zone` (resolve permission group IDs via
     `cf user tokens permission-groups` for "DNS Write" and "Zone Read"), parse the
     token value from its JSON output, then store it. Useful on a workstation; on a
     Pi without `cf`, mint the token on a workstation and pipe it over SSH:
     `cf user tokens create ... | jq -r .value | ssh pi sudo hearthctl auth cloudflare --token-stdin`.
  Always verify (`GET /user/tokens/verify` must be "active") and list accessible
  zones before storing; refuse to store an invalid token. `hearthctl auth status`
  shows {provider, stored, source, verified, zones} — never the token.
  `hearthctl auth remove cloudflare`.

## CLI surface

Global flags: `--json`, `--config`, `--socket`, `--yes` (assume yes / non-interactive),
`--log-level`. Output: human table by default; with `--json` exactly one JSON
document on stdout (success: the object; failure: `{"error":{code,message,hint}}`),
logs only on stderr. Exit codes: 0 ok, 1 internal, 2 invalid argument/usage,
3 not found, 4 unavailable (daemon down), 5 permission denied, 6 timeout,
7 not ready (`status --check`, `status --wait-ready <dur>` timing out, `check` not in sync),
8 conflict (stale `metadata.resourceVersion`, or `create` of an existing object).

```
hearthctl api-resources                          # kinds, short names, read-only or not
hearthctl get <kind> [name] [-o table|wide|yaml|json]
hearthctl describe <kind> <name>                 # spec + status + conditions + recent events
hearthctl create rec <fqdn> [--zone Z] [--type A|AAAA] [--ttl N] [--proxied] [--create] [--dry-run]
hearthctl patch <kind> <name> -p '<merge patch>' [--type merge] [--dry-run]   # RFC 7386
hearthctl apply -f <file|-> [--dry-run]          # multi-doc, all-or-nothing
hearthctl edit <kind> <name>                     # $VISUAL/$EDITOR, error re-open loop (TTY only)
hearthctl delete <kind> <name> [--dry-run] [--resource-version V]
hearthctl enable|disable <controller>            # sugar for patch spec.enabled
hearthctl reconcile <kind>/<name> [--wait 30s]   # a controller, or the owner of an object (daemon)
hearthctl check [controller]                     # dry-run reconcile; default: enabled controllers + ddns
hearthctl logs [-f] [-n N] [--since T]           # journalctl -u hearthctl (argv, no shell)
hearthctl status [--check] [--wait-ready 2m]     # health + all controllers; --check → exit 7 unless all Ready
hearthctl auth cloudflare [--token-stdin] [--via-cf-cli --zone example.com]... | status | remove cloudflare
hearthctl config path | show | validate | init   # init writes a commented default config
hearthctl tui
hearthctl install | uninstall | self-update      # root
hearthctl mcp serve|list|config ; skill print|path|install ; schema ; version
hearthctl daemon [--dry-run]                     # hidden; run by systemd
```

Every object is named `<kind> <name>` or `<kind>/<name>`. There are no per-feature
command groups: a feature exposes resource kinds (see [Resources](#resources)).

## Resources

The CLI, TUI and MCP servers work on Kubernetes-style objects:

```yaml
apiVersion: hearthctl/v1
kind: DNSRecord
metadata: {name: home.example.com, owner: ddns, resourceVersion: 776bf05a39c34055}
spec: {zone: example.com, type: A, proxied: false, ttl: 0, create: false}
status: {inSync: true, current: 1.2.3.4, recordId: ...}   # read-only, from the daemon
```

Objects are views: `spec` lives in `config.yaml` (edited in place, comments kept),
`status` comes from the daemon (empty when it is down). Kinds: `Controller` (ctl;
spec `enabled`, `dryRun`, `settings` = the controller spec minus keys other kinds own),
`DNSRecord` (rec; registered by the ddns package, owns `controllers.ddns.spec.records`),
`Event` (ev, read-only), `Secret` (sec, read-only, metadata only, never values).

Columns are declared, not coded, like a CRD's `additionalPrinterColumns`
(`internal/columns`): a `jsonPath` (kubectl subset) or a CEL `expression` over the
object's JSON form, with `type`, `format`, `priority` and a CEL `health` (cell and row
colour). The CLI, TUI, `-o custom-columns`/`-o jsonpath` and `api-resources` all use
the same definitions, and the config's `additionalPrinterColumns` add or replace them
per kind. CEL programs are compiled on first use and cached (cost-limited, so a user
expression cannot stall a render); processes that never print a table (the daemon and
the controller processes) never compile any. A test compiles every built-in column.

Contract (`internal/resources`, `types.go` frozen, additive changes only):
`NewStore(StoreOptions)` with `List/Get/Apply/Delete/DeleteVersion/Create/Kinds`;
`RegisterKind(Kind, Handler)` where `Handler` has `List(ctx, env)`,
`Apply(ctx, env, doc, obj)`, `Delete(ctx, env, doc, name)` and may implement
`Preparer` (work outside the lock, e.g. zone discovery), `Owned` and `SpecKeysOwner`.
`DecodeObjects` reads multi-document YAML/JSON (and `kind: List`); an unknown field is
`ErrInvalid` naming its path (`spec.tll: unknown field (allowed: ...)`). Errors:
`ErrUnknownKind`, `ErrNotFound`, `ErrReadOnly`, `ErrInvalid`, `ErrConflict`.

### Consistency (ACID)

- **Atomicity.** One `apply` (any number of documents), `patch`, `create`, `edit` or
  `delete` is one `config.Update`: every object is applied to the in-memory tree, then
  the file is written once (temp file in the same directory, fsync, rename, dir fsync)
  or not at all. A failure in any document leaves the file and its inode untouched and
  no temp file behind.
- **Consistency.** Before writing, the store decodes and validates the spec of every
  controller the change touched (and every enabled one) with the controller's own
  `Configure`, the same check the daemon runs on reload. Invalid states are never
  written.
- **Isolation.** The whole read-check-modify-write runs under an exclusive `flock` on
  `<config>.lock`, so concurrent writers from any process serialise. Optimistic
  concurrency on top: `metadata.resourceVersion` = first 16 hex of
  sha256(kind, name, spec). It is checked inside the lock; a stale one is `ErrConflict`
  (CLI code `conflict`, exit 8, hint "re-read with `hearthctl get <kind> <name> -o yaml`,
  re-apply your change"), and the whole apply is rejected. No resourceVersion means last
  writer wins. `create` checks absence inside the lock. `patch` retries up to 3 times on
  conflict unless the patch pins a resourceVersion. `edit` on conflict reopens the
  current object with the attempted change as `# your change (not applied):` comments.
- **Durability.** The rename happens after fsync of the file and is followed by fsync
  of the directory; the daemon picks the change up via fsnotify (the CLI also asks it to
  reload, best effort).

Config edits (CLI and TUI) go through `config.Update(path, fn)` (the whole read, edit, validate, rename cycle runs under an exclusive `flock` on `<config>.lock`, created 0660 `O_NOFOLLOW` with the config's group, so concurrent edits from several processes all land; `config init --force` goes through `config.WriteValidated`, same lock and same mode/group rules): the file is parsed as a
`yaml.Node` tree, `fn` mutates it through `Doc` helpers (`SetControllerEnabled`,
`SetControllerDryRun`, `ControllerSpec`, `SeedSpec`, `SetPath`), the result must decode
(unknown fields rejected) and validate, then it is saved atomically with `Save`'s
ownership/mode rules. Comments and key order from `config init` survive; blank lines do
not (yaml.v3). An edit that changes nothing does not rewrite the file.

Commands that only edit config work without the daemon. Commands that need the
daemon fail with code `unavailable` and hint `sudo systemctl start hearthctl`.
`check` builds the controller in-process with DryRun=true when the daemon is down (great for agents
and for first-time setup).

## TUI (`hearthctl tui`)

k9s-style: a five-line header (host, version, daemon, public IP, controller
phases; resource number keys; the keys valid on this screen; the logo, which
gives way first on narrow screens, then the number keys), a bordered `:`/`/`
command box, one table per resource kind, describe/YAML views, breadcrumbs, and a
three-column `?` help. Below 80x22 the header collapses to one line. Palette:
cool colours (frost, sky, iris) for information and keys; green ready, blue in
progress, amber degraded/pending, red failed; no warm colour is used for
anything that is not a state needing attention. Works when the daemon is down.

## Storage

No database. Three kinds of files, each with one format and one write path:

| What | Format | Written by |
|---|---|---|
| desired state: `config.yaml`, resource manifests | YAML (comments kept by `config.Update`) | `config.Update` / `config.WriteValidated` |
| machine-written state | JSONC, `*.jsonc` | `jsonc.Marshal` + `safefs` |
| secrets | encrypted envelope, `<name>.enc` | `secrets.EncryptedStore` |

**State files (JSONC).** `status.jsonc` (daemon), `ddns/cache.jsonc` and
`selfupdate/state.jsonc` (controller state dirs), `update/request.jsonc` (daemon →
root: a version to install, or `refreshUnits` once the running version has settled and
finds the installed systemd units older than its own), `/var/lib/hearthctl-update/{result.jsonc,bad-versions.jsonc}` and
`private/pending.jsonc` (root). Each starts with `//` lines saying what it is and that
hearthctl rewrites it, then indented JSON. Readers accept `//` and `/* */` comments
and trailing commas (`jsonc.Strip`, string- and escape-aware), so a human can annotate
or hand-fix a file; the next write drops their comments. `bad-versions.jsonc` is an
array of `{version, reason, at}`; an empty file means none. There are no fallbacks to
older names or formats.

**ACID writes.** Every write goes through `internal/safefs`: exclusive temp file in the
same directory, write, `fchmod`, optional `fchown`, `fsync`, `renameat` (or `linkat`
for `WriteFileExclusive`, which never replaces), directory `fsync`. Readers see the old
file or the new one, never a mix. Root opens everything below directories a less
trusted user can write without following links (see [Users and permissions](#users-and-permissions-least-privilege-few-sudos)).

**Secrets.** `/var/lib/hearthctl/credentials/<name>.enc` (dir `hearthctl:hearthctl`
0700, files 0600). Envelope, one JSON object:
`{"v":1,"alg":"AES-256-GCM","kid":"<16 hex>","nonce":"<b64>","ct":"<b64>"}`. Random
96-bit nonce per write (`crypto/rand`); AAD = `"hearthctl-secret\0v1\0" + name`, so a
file renamed to another secret, a changed version field or any bit flip fails
authentication. `kid` = first 8 bytes of SHA-256 over a domain-separated key (public;
it tells which key a file needs). Values are trimmed of trailing newlines on read and
never logged or returned by the API.

**Data key.** 32 random bytes, created by `hearthctl install` (root) when absent and
never replaced by it (that would orphan every secret):

1. `systemd-creds` present (systemd ≥ 250): `systemd-creds encrypt --with-key=auto --tpm2-pcrs=
   --name=hearthctl-data-key - -` (key on stdin, credential on stdout; decrypted once
   to check), written through safefs to
   `/etc/hearthctl/credstore.encrypted/hearthctl-data-key` (`root:root` 0600; the
   directory `root:root` 0700, created with `ensureSubDir` inside the group-writable,
   setgid `/etc/hearthctl`). Drop-in `/etc/systemd/system/hearthctl.service.d/data-key.conf`:
   `LoadCredentialEncrypted=hearthctl-data-key:<that path>`. Install step `data-key`,
   detail `sealed with systemd-creds (tpm2)` when `systemd-creds has-tpm2` succeeds,
   else `(host)`.
2. Otherwise (missing, or encrypt/decrypt-back failed): `/etc/hearthctl/data.key`
   `hearthctl:hearthctl` 0400 (`WriteFileExclusive`), drop-in
   `LoadCredential=hearthctl-data-key:/etc/hearthctl/data.key`, detail
   `key file (systemd-creds unavailable)` (plus `: <error>` when it failed). A later
   install with a working `systemd-creds` seals the same key and removes the file.

Who reads it (`secrets.KeyLoader`, first match wins): the daemon from
`$CREDENTIALS_DIRECTORY/hearthctl-data-key` (a per-service ramfs systemd fills at
start); root (the `auth` fallback, `auth status` verification, `create rec` zone
lookup while the daemon is down) by piping the sealed file through `systemd-creds
decrypt --name=hearthctl-data-key - -`, or by reading the key file; a key file not
owned by root or `hearthctl` is refused (a group member could plant one). Non-root
users get `permission_denied`. In a development checkout (config outside
`/etc/hearthctl`) the first use creates `<config dir>/data.key`. The key never appears
in argv, the environment, logs or temp files, and buffers holding it are cleared after
use where practical (Go may still leave copies in memory).

**Rotation** (`hearthctl auth rotate-key`, root): read the current key(s), including
a `.next` key of an interrupted run → stop the daemon if active → seal a new key and
write it as `<key>.next` (durable) → `EncryptedStore.Reencrypt`: decrypt each secret
with the key matching its `kid`, write every new envelope to a temp file (fsync), and
only then rename them all into place, dir fsync; any failure before the renames removes
the temps and the `.next` key and leaves everything on the old key → rename
`<key>.next` over the key, remove the other form if the storage changed, update the
drop-in (daemon-reload) → start the daemon again. A crash mid-swap leaves secrets
under the old or the `.next` key; re-running finishes. Output
`{rotated, keyId, keyStorage, restarted}`. Never exposed over MCP.

**Threat model.** Encryption at rest protects copies of the storage, not the running
host: root, or code running as `hearthctl`, can always use the token.

- TPM2 sealing: a copy of the SD card, disk or a backup cannot decrypt the secrets
  (the key needs this machine's TPM). `--tpm2-pcrs=` disables PCR binding on purpose:
  a firmware or Secure Boot update on a home server must not lock the secrets away.
- Host-key sealing: protects files copied without `/var/lib/systemd/credential.secret`
  (e.g. a backup of `/etc` and `/var/lib/hearthctl` only); a full-disk image contains
  the host key and can decrypt.
- Key file fallback: only protects against someone reading the secrets directory
  alone; anyone with `/etc/hearthctl/data.key` can decrypt.

`uninstall` keeps the credstore, the key file and the secrets; `uninstall --purge`
removes them with `/etc/hearthctl` and `/var/lib/hearthctl`.

## systemd

`Type=notify`, `NotifyAccess=main`, `WatchdogSec=60`, `Restart=always`, `RestartSec=5`,
`StartLimitIntervalSec=0`, `RuntimeDirectory=hearthctl` (socket), `StateDirectory=hearthctl`,
hardening: `NoNewPrivileges`, `ProtectSystem=strict`,
`ProtectHome=read-only`, `PrivateTmp`, `ProtectKernelTunables/Modules`,
`RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK`, `MemoryMax=192M` (daemon plus controller processes).
Runs as root with `Group=hearthctl` (so /run/hearthctl and the 0660 socket are group-accessible) for now (future backups need broad read access); capabilities
bounded to none (`CapabilityBoundingSet=` empty; revisit for backups, which will
need CAP_DAC_READ_SEARCH). Socket group `hearthctl` so a non-root admin can use the CLI.
The data key comes in as the systemd credential `hearthctl-data-key` through the drop-in
`hearthctl.service.d/data-key.conf` written by `install` (see [Storage](#storage)).

## Internal Go APIs between packages (fixed — implement exactly these)

Parallel work depends on these signatures. Add more exported helpers if needed,
but do not change these.

```go
// internal/config  (load.go / watch.go)
func Default() *Config                                  // apiVersion set, empty controllers map
func Load(path string) (*Config, error)                 // missing file -> Default(), nil ; wraps os.ErrNotExist never
func Save(path string, c *Config) error                 // atomic, mkdir parent 0755, file 0640
func Update(path string, fn func(*Doc) error) error     // node-level, comment-preserving edit; validates before the atomic save
func (c *Config) Validate() error                       // structural only (apiVersion, names)
func (c *Config) Controller(name string) ControllerConfig            // zero value if absent
func (c *Config) SetController(name string, cc ControllerConfig)
func DecodeSpec(cc ControllerConfig, v any) error       // decodes cc.Spec (empty node -> leaves v unchanged)
func EncodeSpec(cc *ControllerConfig, v any) error      // encodes v into cc.Spec
func Watch(ctx context.Context, path string, onChange func()) error  // blocks; debounced 500ms; survives rename-replace

// internal/secrets (encrypted.go / key.go / envelope.go)
func NewEncryptedStore(dir string, keys KeySource) *EncryptedStore // implements Store; <name>.enc
func (s *EncryptedStore) Reencrypt(keys [][]byte, newKey []byte) (int, error)
type KeySource interface{ DataKey() ([]byte, error) }   // fresh copy per call; caller clears it
type KeyLoader struct{ Files KeyFiles; CredentialsDir string; Unseal func([]byte) ([]byte, error); CreatePlain bool; TrustedUIDs []int }
func Seal(key []byte, name string, plaintext []byte) ([]byte, error)
func Open(key []byte, name string, data []byte) ([]byte, error)  // ErrWrongKey, ErrCorrupt

// internal/jsonc
func Strip(data []byte) ([]byte, error)
func Unmarshal(data []byte, v any) error
func Marshal(v any, header string) ([]byte, error)      // "// " header lines + indented JSON + "\n"

// internal/systemd (notify.go)
func Notify(state string) (sent bool, err error)        // no-op (false,nil) when $NOTIFY_SOCKET unset
func WatchdogInterval() (time.Duration, bool)           // from $WATCHDOG_USEC (+$WATCHDOG_PID check)

// internal/runtime (manager.go / status.go)
type ManagerOptions struct {
    Paths   config.Paths
    Secrets secrets.Store
    Log     *slog.Logger
    DryRun  bool                                        // --dry-run on daemon: forces all controllers
    Version string
}
func NewManager(opts ManagerOptions) *Manager
func (m *Manager) Run(ctx context.Context) error        // loads config, starts api server? NO: api is started by cli daemon cmd
func (m *Manager) Health() api-agnostic HealthInfo     // see below
func (m *Manager) Statuses() []ControllerStatus         // all compiled-in controllers, sorted by name, disabled ones Phase=Disabled
func (m *Manager) Status(name string) (ControllerStatus, bool)
func (m *Manager) Trigger(ctx context.Context, name string, wait time.Duration) (ControllerStatus, error) // ErrUnknownController / ErrControllerDisabled
func (m *Manager) Events(controller string, limit int) []Event
func (m *Manager) Reload() error
type HealthInfo struct { StartedAt, ConfigLoaded time.Time; ConfigError string; DryRun bool; Running int; SystemdNotify bool; ConfigPath string }
var ErrUnknownController, ErrControllerDisabled error

func NewMemoryStatus(name, description string) *MemoryStatus // StatusRecorder for in-process use (check)
func (s *MemoryStatus) Snapshot() ControllerStatus

// internal/api (server.go / client.go)
type Backend interface {                                 // *runtime.Manager satisfies this via a thin adapter in api
    Health() runtime.HealthInfo
    Statuses() []runtime.ControllerStatus
    Status(name string) (runtime.ControllerStatus, bool)
    Trigger(ctx context.Context, name string, wait time.Duration) (runtime.ControllerStatus, error)
    Events(controller string, limit int) []runtime.Event
    Reload() error
}
func NewServer(socketPath string, b Backend, version string, log *slog.Logger) *Server
func (s *Server) Serve(ctx context.Context) error       // creates socket dir, removes stale socket, chmod 0660, chgrp "hearthctl" if group exists
func NewClient(socketPath string) Client                // returns *api.Error{Code: CodeUnavailable, Hint: "sudo systemctl start hearthctl"} when socket missing/refused

// internal/providers/cloudflare
func NewClient(token string, opts ...Option) *Client   // Option: WithBaseURL, WithHTTPClient
func (c *Client) VerifyToken(ctx) (TokenStatus, error)  // TokenStatus{ID, Status string}
func (c *Client) ListZones(ctx) ([]Zone, error)         // Zone{ID, Name, Status}
func (c *Client) ZoneIDByName(ctx, name string) (string, error)
func (c *Client) ListDNSRecords(ctx, zoneID, name, rtype string) ([]DNSRecord, error)
func (c *Client) GetDNSRecord(ctx, zoneID, id string) (DNSRecord, error)
func (c *Client) CreateDNSRecord(ctx, zoneID string, r DNSRecord) (DNSRecord, error)
func (c *Client) PatchDNSRecordContent(ctx, zoneID, id, content string) (DNSRecord, error)
type DNSRecord struct{ ID, Name, Type, Content string; Proxied bool; TTL int }
type APIError struct{ StatusCode, Code int; Message string }  // Retryable(), IsAuth()
func TokenTemplateURL(tokenName string) string
func CFCLIAvailable(ctx) (loggedIn bool, err error)     // err if `cf` not on PATH
func CreateTokenViaCFCLI(ctx, tokenName string, zones []string) (token string, err error)

// internal/controllers/ddns
const Name = "ddns"
type Spec struct { ... yaml+json tags, as in the config example ... }
type RecordSpec struct { Zone, Name, Type string; Proxied bool; TTL int; Create bool }
func DefaultSpec() Spec
func (s Spec) Validate() error
func New(deps runtime.Deps) runtime.Controller          // also registered via init() with runtime.Register
type Details struct { ... status details, JSON ... }    // what SetDetails receives; CLI/TUI may decode it

// internal/tui
type Options struct { Client api.Client; Paths config.Paths; Secrets secrets.Store; Version string }
func Run(ctx context.Context, opts Options) error

// internal/cli
func Execute(version string) int                         // returns exit code; main does os.Exit(cli.Execute(version))
```

---

# Phase 2: users, install, self-update, distribution

The repo is **public** (github.com/cristiansteib/hearthctl). No personal data in the
repo. Releases are free to download and **ed25519-signed**; nothing needs a token.

## Users and permissions (least privilege, few sudos)

| Who | What |
|---|---|
| `hearthctl` system user+group | runs the daemon (`User=hearthctl`, `Group=hearthctl`), owns /var/lib/hearthctl (including credentials/), /run/hearthctl |
| members of group `hearthctl` (admins) | use the CLI/TUI **without sudo**: talk to the socket, edit config, store credentials (through the daemon) |
| root (sudo) | only `install`, `uninstall`, `self-update` (manual), `auth rotate-key`, and the update helper units |

Filesystem:
- `/usr/local/bin/hearthctl` root:root 0755 (only root can replace it).
- `/etc/hearthctl` root:hearthctl **2770** (setgid so new files get the group); `config.yaml` 0660 root:hearthctl; the data key: `credstore.encrypted/` root:root 0700 with `hearthctl-data-key` root:root 0600, or the fallback `data.key` hearthctl:hearthctl 0400 (see [Storage](#storage)). `config.Save` / `config.Update` keep group + mode 0660 and works for group members (atomic temp+rename in the setgid dir).
- `/var/lib/hearthctl` hearthctl:hearthctl 0750 (StateDirectory); `/var/lib/hearthctl/update/` 0750 is where the daemon drops update requests (only `request.jsonc`).
- `/var/lib/hearthctl/credentials` hearthctl:hearthctl 0700 (`config.DefaultSecretsDir`; daemon + root only): encrypted `<name>.enc` files, 0600. Credentials never live in the group-writable `/etc/hearthctl`.
- `/var/lib/hearthctl-update` root:root 0755: `result.jsonc` and `bad-versions.jsonc` (0644, read by the daemon); `private/` 0700 holds `hearthctl.prev` (previous binary) and `pending.jsonc` (in-progress marker). Only root writes here.
- `/run/hearthctl-update.lock` root 0600: flock held by `self-update` for a whole install or recovery.
- `/run/hearthctl` hearthctl:hearthctl 0750 + socket 0660 → group members can connect. (RuntimeDirectory is chowned to User/Group by systemd.)

Root never follows a link planted by a less trusted user. `/etc/hearthctl` is writable
by the group and `/var/lib/hearthctl` by the daemon user, so every root operation below
them (install, uninstall, the root `auth` fallback, reading the update request) goes
through `internal/safefs`: directories are opened with `O_NOFOLLOW|O_DIRECTORY` and
walked by descriptor (`openat`/`fstatat(AT_SYMLINK_NOFOLLOW)`/`unlinkat`/`renameat`),
files with `O_NOFOLLOW|O_NONBLOCK`, then `fstat` checks the type (regular file with one
link, or directory, plus the owner where it matters) and `fchmod`/`fchown` act on the
descriptor. A symlink, FIFO, device, hard link or wrong owner is refused with
`permission_denied` and a hint to inspect it; it is never "fixed" through.

Credentials go **through the daemon** so non-root admins never need to read/write the
credentials dir:
- API: `GET /v1/secrets` → []secrets.Info ; `PUT /v1/secrets/{name}` body `{"value":"..."}` → secrets.Info ; `DELETE /v1/secrets/{name}`. Name validated; values never returned or logged; body limit 16 KiB. `GET /v1/providers/cloudflare/zones` → `[]api.Zone{id,name,status}` (see "Cloudflare provider + auth").
- CLI `auth cloudflare|remove|status` use the API when the daemon is reachable. When it is not: if euid==0 use the encrypted store directly (data key unsealed with `systemd-creds decrypt` or read from the key file; symlink-safe; the directory and the new file are fchowned to hearthctl before the rename); otherwise error `unavailable` with hint.
- `check <controller>` when the daemon is reachable runs **in the daemon**: `POST /v1/controllers/{name}/check` → builds a fresh, throwaway instance of the controller with DryRun=true + MemoryStatus, Configure from current config, one Reconcile (60s), returns ControllerStatus (doesn't touch the live controller's status). Falls back to in-process when the daemon is down (works as root or in dev mode).

Commands that need root: `install`, `uninstall`, `self-update` (without `--check`). Everything else must work for a group member. New group membership needs a re-login (`newgrp hearthctl`) — `install` prints that.

## Install

`hearthctl install [--admin USER]... [--no-start] [--json]` (root, idempotent):
1. Create group+user `hearthctl` (`groupadd --system`, `useradd --system --gid hearthctl --home-dir /var/lib/hearthctl --no-create-home --shell /usr/sbin/nologin`; fall back to busybox `addgroup -S`/`adduser -S` if needed).
2. Add admins to the group: `--admin` values, default `$SUDO_USER` if set and not root.
3. Copy the running executable to `/usr/local/bin/hearthctl` (atomic; skip if same path / identical sha256).
4. Create dirs with the ownership/modes above (symlink-safe; a new dir is made 0700 and then chmodded); hand credential files to hearthctl 0600; write the default config if none (exclusive temp + rename), else fix its owner/mode through the descriptor.
5. Data key (step `data-key`): keep an existing one, else create and seal it, or fall back to the key file ([Storage](#storage)).
6. Write the systemd units (embedded in the binary from `deploy/systemd/` via a tiny `deploy` package with `//go:embed`) and the data-key drop-in, `systemctl daemon-reload`, `enable hearthctl-update-recover.service`, `enable --now hearthctl.service hearthctl-update.path hearthctl-reboot.path` unless `--no-start` (restart a running daemon when the binary, a unit or the drop-in changed).
7. Print (or JSON) what changed + next steps.
`hearthctl uninstall [--purge]` reverses it (removes the units and the data-key drop-in; keeps /etc/hearthctl — with the data key —, /var/lib/hearthctl — with the encrypted secrets — and /var/lib/hearthctl-update unless --purge, which removes them symlink-safely plus the update lock; never removes the user's other data; removes the system user only with --purge).

Front-ends (thin; all real logic is in `hearthctl install`):
- **curl**: `curl -fsSL https://raw.githubusercontent.com/cristiansteib/hearthctl/main/scripts/install.sh | sudo sh` → detects arch, resolves latest tag via `https://api.github.com/repos/cristiansteib/hearthctl/releases/latest` (or `--version`), downloads the archive + `checksums.txt` (+ `.sig`), verifies sha256 (and the ed25519 signature with `openssl pkeyutl -verify -rawin` when openssl ≥1.1.1 is present; warn if not), extracts to a temp dir, runs `./hearthctl install`. Env `HEARTHCTL_RELEASE_BASE` overrides the download base (for e2e tests).
- **mise**: `mise use -g github:cristiansteib/hearthctl` (user-level CLI), then `sudo "$(mise which hearthctl)" install` to set up the service. Asset names below are chosen so mise's github backend autodetects them.

## Release artifacts (per tag `vX.Y.Z`)

```
hearthctl_X.Y.Z_linux_amd64.tar.gz
hearthctl_X.Y.Z_linux_arm64.tar.gz
hearthctl_X.Y.Z_linux_armv7.tar.gz
hearthctl_X.Y.Z_linux_armv6.tar.gz     # each contains: hearthctl, LICENSE, README.md
checksums.txt                           # sha256sum format: "<hex>  <filename>"
checksums.txt.sig                       # base64(ed25519 signature over the exact bytes of checksums.txt)
```
- Signing key: ed25519. Public key committed at `internal/update/pubkey.go` (`var publicKeyB64 = "..."`, overridable by `-ldflags -X` for tests). Private key lives only in the GitHub Actions secret `HEARTHCTL_SIGNING_KEY` (base64 of the 64-byte private key) and offline with the maintainer. `go run ./scripts/sign -key-env HEARTHCTL_SIGNING_KEY checksums.txt` writes `checksums.txt.sig`; `go run ./scripts/sign -genkey` prints a new keypair.
- Version is injected with `-X main.version=vX.Y.Z`; non-semver versions (e.g. `dev`, `abc123-dirty`) are "dev builds": never auto-updated.

## Self-update ("hypercheap")

Split by privilege:
1. **`selfupdate` controller** (in the daemon, unprivileged, enabled by default by `config init`/`install`). Spec: `interval: 24h` (min 1h, ±10% jitter), `auto: true`, `prerelease: false`, `repo: cristiansteib/hearthctl`. Reconcile: one **conditional** `GET https://api.github.com/repos/<repo>/releases/latest` with `If-None-Match: <etag>` (ETag persisted in StateDir; 304 = no body, doesn't count against rate limits); compare semver with the running version. Status details: `{current, latest, updateAvailable, lastCheck, devBuild, requested, lastUpdateResult}`. If newer and `auto` → atomically write `/var/lib/hearthctl/update/request.jsonc` `{"version":"vX.Y.Z","requestedAt":...}` and emit an event. `lastUpdateResult` and the skipped versions are read from the root-written `/var/lib/hearthctl-update/{result.jsonc,bad-versions.jsonc}` (`update.DefaultStateDir`), never from the daemon's own writable dir. No downloads in the daemon. Cost: one tiny HTTPS request per day.
2. **`hearthctl-update.path`** (root) watches `PathModified=/var/lib/hearthctl/update/request.jsonc` → starts **`hearthctl-update.service`** (`Type=oneshot`, root, `ExecStart=/usr/local/bin/hearthctl self-update --yes --from-request`, hardened, `TimeoutStartSec=15min`; the updater's own deadline is 12min so it can still roll back before systemd kills it). A request for the latest version that is older than 1h with no `result.jsonc` for that version means the helper did not run: the controller rewrites it (new `requestedAt`, so the path unit fires again) and sets `Degraded` reason `UpdateNotApplied` with the hint `systemctl status hearthctl-update.path`.
3. **`hearthctl-update-recover.service`** (root, `Type=oneshot`, `Before=hearthctl.service`, `WantedBy=multi-user.target`, hardened, no network) runs `hearthctl self-update --recover` at boot.
4. **`hearthctl self-update [--check] [--version vX.Y.Z] [--allow-downgrade] [--force] [--from-request] [--recover] [--yes]`**:
   - `--check`: no root needed; prints `{current, latest, updateAvailable, devBuild}`.
   - Install path (root): take an exclusive non-blocking `flock` on `/run/hearthctl-update.lock` (created 0600, `O_NOFOLLOW`) for the whole install/rollback — a second caller fails fast with `unavailable` and the hint "another update is running" → make sure `/var/lib/hearthctl-update` (0755) and `private/` (0700) exist, are directories owned by root and not symlinks → if `private/pending.jsonc` exists, recover first (see `--recover`) and stop → resolve target (request file / flag / latest) → refuse downgrades unless `--allow-downgrade` → refuse dev builds unless `--force` → download `checksums.txt` + `.sig`, **verify signature with the embedded key** (hard fail), download the arch archive, verify sha256, extract `hearthctl` to a unique temp file in `/usr/local/bin` (`os.CreateTemp`) → run it with `version --json` and check reported version + that it executes on this arch (the version is recorded in `bad-versions.jsonc` (with the reason and time) only when the binary ran and was wrong: clean non-zero exit, wrong version/OS, bad output; timeouts, cancellation and transient exec errors fail the update without banning the version) → ask `systemctl is-active hearthctl` (an error here aborts before anything changed) → copy the old binary to `private/hearthctl.prev` (its sha256 kept in memory) → write `private/pending.jsonc` `{version, previous, previousSha256, startedAt}` → atomic rename → if the daemon was active: `systemctl restart hearthctl`, poll `GET /v1/health` (each call bounded by min(10s, 5x poll interval); a hung call counts as an unhealthy tick) up to 60s until it reports the new version, then require it to stay stable for a window (default 45s; hidden env `HEARTHCTL_UPDATE_STABILITY` overrides it in e2e builds only): same `startedAt`, empty `configError`, and at the end `controllers > 0`, `reconcilesOK > 0` and an unchanged `systemctl show -p NRestarts --value hearthctl` → any failure or error after the swap: restore `.prev` (after re-checking its sha256), restart, record the version in `/var/lib/hearthctl-update/bad-versions.jsonc` (auto-update skips it) and exit non-zero; never report success on an error path → remove `pending.jsonc` (kept if the restore itself failed, for `--recover`). Write `/var/lib/hearthctl-update/result.jsonc` (read by the controller into status). `--from-request` reads `request.jsonc` symlink-safely (the dir is opened `O_NOFOLLOW|O_DIRECTORY` and must be owned by the hearthctl user; the file is opened by `openat` `O_NOFOLLOW|O_NONBLOCK`, must be a regular file of at most 4 KiB) and deletes it with `unlinkat` when done (not when another update holds the lock).
   - `--recover` (root): under the same lock, if `private/pending.jsonc` exists (power loss or killed mid-update) restore the previous binary (sha256 checked against the marker), record the target in `bad-versions.jsonc` only if the swap happened (the installed binary's sha256 differs from the marker's `previousSha256`), write `result.jsonc` (`rolledBack`), clear the marker, and restart the daemon if it is running. Without a marker it does nothing.
   - Test-only crash hook: a binary built with `-ldflags "-X github.com/cristiansteib/hearthctl/internal/cli.e2eCrashDaemon=1"` makes `hearthctl daemon` log `e2e crash hook` and exit 1 before READY (`version --json` still works), so the e2e suite can exercise health-check failure and rollback. Never set in release builds.
   - If the running executable is not `/usr/local/bin/hearthctl` (e.g. a mise install), refuse with hint `mise upgrade hearthctl` (unless `--force`).
   - Base URLs overridable by hidden env vars `HEARTHCTL_UPDATE_API_BASE` (default https://api.github.com) and `HEARTHCTL_RELEASE_BASE` (default https://github.com/<repo>/releases/download) for e2e tests. Likewise `HEARTHCTL_CLOUDFLARE_API_BASE` for the Cloudflare client default base URL. These test-only overrides (and `HEARTHCTL_UPDATE_STABILITY`) work in e2e builds only: `internal/testhooks` ignores them unless the binary is linked with `-X github.com/cristiansteib/hearthctl/internal/testhooks.enabled=1` (as `test/e2e/run.sh` does) or runs under `go test`, so a release binary cannot be pointed at another update or DNS server through its environment. `scripts/install.sh` keeps honouring `HEARTHCTL_RELEASE_BASE` for its own download.

## CI (public repo, GitHub-hosted runners only, frugal)

- Only `runs-on: ubuntu-latest`. **Never** `self-hosted`.
- `ci.yml`: on push to main + pull_request; `paths` filter (Go files, go.mod/sum, Makefile, .github/workflows, deploy, scripts, test); `concurrency: {group: ci-${{ github.ref }}, cancel-in-progress: true}`; `timeout-minutes: 10`; `permissions: contents: read`; setup-go with module cache; `make lint test` + one cross build (linux/arm64) as a smoke check. No artifact uploads.
- `release.yml`: on `workflow_run` of a successful CI push run on `main` (plus manual dispatch); job in the `release` environment (holds `HEARTHCTL_SIGNING_KEY`, deployable from `main` only); `permissions: contents: write` on the job only; `timeout-minutes: 20`. Runs semantic-release (exact versions locked in `.github/release/package-lock.json`, `npm ci --ignore-scripts`) with the conventionalcommits preset; `@semantic-release/exec` runs `make release sign verify-release`; `@semantic-release/github` creates the tag and release with the assets, no comments or labels. No commits are pushed back. The first release (v0.0.1) is cut by hand from the same signed build; semantic-release continues from that tag.
- Pin actions to full commit SHAs (with a version comment).

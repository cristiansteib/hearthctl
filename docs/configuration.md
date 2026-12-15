# Configuration

The config file, the ddns and selfupdate specs, and examples. Back to the [README](../README.md).

The config file is `/etc/hearthctl/config.yaml`. `hearthctl config init` writes a
commented default. The daemon reloads the file when it changes. If the new file is
invalid, the daemon keeps the last good config and reports the error in `status`.
Use `hearthctl config validate` before saving edits by hand.

The CLI and the TUI edit the file in place, so the comments and key order that
`config init` wrote survive `enable`, `create`, `patch`, `apply` and the other edit
commands. Every edit is validated with the controller's own spec check before the file
is replaced. (Blank lines between sections are not kept.)

Tokens and other secrets are not stored in this file. They live encrypted in
`/var/lib/hearthctl/credentials/` (mode 0700, owned by the `hearthctl` user) and are
managed through the daemon (`hearthctl auth ...`). See
[Security](security.md#encryption-at-rest).

## Example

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

## ddns spec (`controllers.ddns.spec`)

- `interval`: resync period, default `5m`, minimum `1m`.
- `quorum`: how many sources must agree on an address. If no quorum is reached,
  DNS is not touched.
- `create`: create a missing record. Default `false`.
- `proxied`, `ttl`: applied only when a record is created. Existing records keep
  their values.

Each record is a `DNSRecord` resource: `hearthctl get rec`, `hearthctl create rec <fqdn>`,
`hearthctl patch rec/<fqdn> -p '{"spec":{"ttl":300}}'`. hearthctl only updates records that
already exist in Cloudflare, unless you pass `--create` to `create rec` (or set
`spec.create: true`). Use `--type AAAA` for IPv6. Without `--zone`, hearthctl asks
Cloudflare (through the daemon, using the stored token) for your zones and picks the
longest zone name that contains the record, so `example.co.uk` and delegated sub-zones
work. If no zone matches, it fails with `invalid_argument` and lists the zones it can
see. Pass `--zone example.com` to skip the lookup (for example before a token is
stored).

`hearthctl check ddns` is a dry-run of the reconcile. It makes no changes. It runs
inside the daemon when the daemon is reachable, so it uses the stored token without you
needing to read it.

If `check ddns` reports `NonPublicIP`, see the CGNAT note in
[Security](security.md#cgnat).

## selfupdate spec (`controllers.selfupdate.spec`)

| Key | Default | Notes |
|---|---|---|
| `interval` | `24h` | minimum `1h`, plus or minus 10% jitter |
| `auto` | `true` | set `false` to only get notified in `status` |
| `prerelease` | `false` | |
| `repo` | `cristiansteib/hearthctl` | |

How updates work: [Security](security.md#update-safety) and
[Operations](operations.md#updates).

## node spec (`controllers.node.spec`)

Runs inside the daemon (no extra process). Read-only: it never changes the host.

| Key | Default | Notes |
|---|---|---|
| `interval` | `1m` | minimum `10s` |
| `filesystems` | every real filesystem | mount points to watch, e.g. `[/, /var/lib/hearthctl]` |
| `thresholds.memoryAvailablePercent` | `10` | `MemoryPressure` below it |
| `thresholds.diskUsedPercent` | `90` | `DiskPressure` above it, on any watched filesystem |
| `thresholds.temperatureCelsius` | `80` | `ThermalPressure` above it |

Conditions: `MemoryPressure`, `DiskPressure`, `ThermalPressure`, `UnderVoltage`
(Raspberry Pi, now or since boot), `ReadOnlyFilesystem`, `RebootRequired`,
`ClockUnsynchronized`. A condition turning True emits a Warning event with its type as
reason; clearing emits a Normal `<Type>Resolved`; a reboot emits Normal `Rebooted`.

## notifier spec (`controllers.notifier.spec`)

Wakes only when an event is recorded, sends what matches, and exits after 30s idle.
Each receiver is also a `Receiver` resource (`hearthctl get rcv`, `apply`, `delete`).

| Key | Default | Notes |
|---|---|---|
| `node` | the hostname | the node name messages carry (`telegram setup` / `join` set it to the bot's `node`) |
| `receivers[].name` | | DNS label |
| `receivers[].telegram.chatID` | | from `hearthctl auth telegram` |
| `receivers[].telegram.botTokenSecretRef` | `telegram-bot-token` | the secret holding the bot token |
| `receivers[].webhook.url` / `urlSecretRef` | | JSON POST; use `urlSecretRef` when the URL holds a token (`hearthctl auth secret <name>`) |
| `receivers[].match.kinds` | `[Warning]` | event kinds to send |
| `receivers[].match.reasons` | `[Rebooted]` | extra reasons sent whatever their kind |
| `receivers[].match.excludeReasons` | `[ReconcileFailed]` | never sent |
| `receivers[].match.controllers` | all | only events of these controllers |
| `receivers[].match.noResolved` | `false` | `true`: do not send `Recovered`/`*Resolved` |
| `receivers[].repeatInterval` | `1h` | the same warning is sent again at most this often |
| `receivers[].minInterval` | `1m` | at most one message per interval; what happens in between is batched into the next one (10s to 1h) |
| `receivers[].telegram.topicID` | none | in a group with topics, the topic to write in |
| `receivers[].match.reasons` | `[Rebooted, Started]` | sent whatever their kind: the host booted, hearthctl started (after a boot, an update or a crash, with the downtime) |
| `receivers[].maxPerHour` | `20` | messages in any hour; past it, events wait and go out together as one digest |

`hearthctl notify "<message>"` (and the MCP tool `notifier_send`) sends a message to
every receiver, whatever its `match`, never rate-limited.

Telegram is never flooded: repeats of a warning are held for `repeatInterval`, and a
recovery is sent only for a warning that was sent, once. A burst becomes one message,
with repeated events folded (`×3`) and the message kept under Telegram's size limit.
On top of that, node conditions have hysteresis (a True condition clears 2 points
below the disk threshold, 5 above the memory one, 5 °C below the temperature one), so
a value hovering at a threshold does not flip.

A recovery is sent only when its warning was. A new receiver starts from now; it does
not replay history. Delivery is at least once: a failed send is retried.

## bot spec (`controllers.bot.spec`)

Answers commands sent to this node's Telegram bot. Runs inside the daemon: one
long-poll request a minute while idle.

**One bot for the whole fleet.** One node is the *leader*: it reads the bot's
messages and answers or passes them on. The others are *members*: they never read the
bot's messages (Telegram allows one reader per bot), only what the leader pins in the
group. Nodes never talk to each other; the group is the only link.

**Set it up with one command on the leader** (you rarely edit this spec by hand):

1. In Telegram, create one bot with @BotFather (`/newbot`).
2. On the node: `hearthctl telegram setup`, and paste the token (or
   `hearthctl telegram setup --token-stdin < botfather.txt` with BotFather's whole message).
3. Tap one of the links it prints:
   - the group link: pick your fleet group (with Topics on). The bot joins as an admin
     that may only manage topics and the group photo, creates a topic named after the
     host with a 🖥 icon, gives the group the hearthctl photo if it has none, and posts there;
   - the private link: the bot lives in your private chat with it.

Whoever taps the link (it carries a one-time code) becomes the only user the bot
answers. The setup writes `allowedUsers`, `group`, and a Receiver named `telegram` that
posts this node's alerts in the same place, and sets the bot's photo, description and
`/` menu. The code works once, for 10 minutes; after 5 wrong codes it stops working; only
its hash is stored. Run it again to move a node to another chat. After pairing in a group it prints a
join code (also `hearthctl telegram join-code`).

**Add the other nodes as members** with the same token and that code:

```sh
hearthctl telegram join hj1.<code> --token-stdin < token.txt     # creates the node's topic
hearthctl telegram join hj1.<code> --token-stdin --topic 7 < token.txt   # or reuses one
```

The bot must be a group admin allowed to **pin messages** and **delete messages**
(the leader pins what it passes on, and deletes the "pinned" notices). With
**manage topics**, each node gives its topic a random icon once (kept in
`topic-icon.jsonc` in the bot's state; delete it to pick another). With **change group
info**, the leader gives the group hearthctl's photo when it has none.

| Key | Default | Notes |
|---|---|---|
| `node` | the hostname, lowercased | this node's name in addresses (`status@<node>`); not `all` |
| `role` | `leader` | `leader` reads the bot's messages; `member` answers what the leader pins (needs `group`) |
| `reboot` | `true` | allow `c:reboot@<node>` |
| `allowedUsers` | required | Telegram user ids allowed to send commands; everyone else is ignored, without a reply |
| `botTokenSecretRef` | `telegram-bot-token` | the secret with this node's bot token |
| `reconcile` | `true` | allow `/reconcile <controller>`; read-only commands and `/check` (a dry run) are always allowed |
| `group.chatID` | none | the one group to answer in (negative id); private chats with allowed users always work |
| `group.topicID` | none | this node's topic, in a group with topics: its alerts go there, and plain commands sent there are for this node |
| `pairing` | none | set by `hearthctl telegram setup` while it waits (a code hash and an expiry) |

The bot leaves any group or channel it is added to other than `group` (a Warning
event, `LeftChat`, tells you), and without `group` it answers in no group at all.

Commands (also in the bot's `/` menu): `/status`, `/node`, `/ip`, `/events`,
`/reconcile <controller>` (or tap `/reconcile_ddns`), `/check <controller>`, `/reboot`,
`/help` (or `/menu`). It never runs anything else, and ignores messages older than 2 minutes, such
as ones sent while the node was offline. Each user can send at most 20 commands a minute.

**Talking to one node**, from the easiest:

- write in the node's topic: `/status`;
- reply to any message of the node (an answer or an alert) with `/status`;
- name it anywhere: `status@pi` (`c:` in front is optional: `c:reboot@pi`);
- `/use pi` in General: your plain commands there go to `pi` until `/use all`.

`status@all`, or a plain command in General (without `/use`), goes to every node. `reboot` always needs one node named in the text (or the node's topic):
`reboot@all`, a plain `/reboot` in General, and a reboot by reply or `/use` are refused. The node that takes a command reacts 👀,
replies (a slow command replies "working…" and edits it with the result), and reacts
👌 when done. After a reboot it edits its reply to "back after 1m10s". If the one
node a command is for does not take it within 20 seconds, the leader says so.

**One reader per bot.** Two leaders polling one bot cancel each other (HTTP 409);
hearthctl reports `ConflictingListener` (a Warning) and backs off instead of
competing: set `role: member` on the other nodes. Sending is different: every node
posts its own alerts and replies through the shared bot.

The group shares Telegram's limit of about 20 messages a minute; the notifier sends at
most one message a minute per receiver, and members retry a 429 after the delay
Telegram asks for.

```sh
hearthctl auth telegram --secret telegram-bot-token   # this node's bot; lists your user id
hearthctl patch ctl bot -p '{"spec":{"enabled":true,"settings":{"allowedUsers":[123456789]}}}'
```

## backup spec (`controllers.backup.spec`)

Each entry is also a `Backup` resource (`hearthctl get bk`).

| Key | Default | Notes |
|---|---|---|
| `backups[].name` | | DNS label; snapshots are `<name>-<UTC time>.tar.gz.age` |
| `backups[].paths` | | absolute paths |
| `backups[].exclude` | | globs on the base name, or absolute paths |
| `backups[].schedule.interval` / `at` | `24h` | an interval (minimum `15m`) or a daily local time `"03:30"` |
| `backups[].destination.local.path` | | a directory (see below for the permission) |
| `backups[].destination.s3` | | `endpoint` (default AWS), `region` (`us-east-1`; R2: `auto`), `bucket`, `prefix`, `accessKeyID`, `secretAccessKeySecretRef` |
| `backups[].destination.gdrive` | | `folder` (`hearthctl-backups`), `credentialsSecretRef` (`gdrive`) |
| `backups[].encryption.recipients` | required | age public keys (`age1...`) |
| `backups[].retention` | `keepDaily: 7, keepWeekly: 4, keepMonthly: 6` | also `keepLast`; the newest snapshot is always kept |

Data streams from the files through tar, gzip and age to the destination: nothing is
staged on disk and memory stays at a few MiB, whatever the size. Retention runs only
after a successful upload and only touches this backup's snapshots. A failed run is
retried after 15 minutes. `hearthctl reconcile backup` runs every backup now; `check
backup` writes nothing.

The backup runs as the `hearthctl` user with the daemon's sandbox, so it reads what
that user can read and writes only to the state directory. A local destination needs
a drop-in:

```sh
sudo install -d -o hearthctl -g hearthctl -m 0700 /var/backups/hearthctl
sudo systemctl edit hearthctl     # add:
# [Service]
# ReadWritePaths=-/var/backups/hearthctl
sudo systemctl restart hearthctl
```

(The `-` lets the service start even if the directory is missing.)

To back up files the user cannot read, add `AmbientCapabilities=CAP_DAC_READ_SEARCH`
and `CapabilityBoundingSet=CAP_DAC_READ_SEARCH` in the same drop-in (read-only access
to every file; think twice).

Restore anywhere with the stock tools: `age -d -i key.txt etc-….tar.gz.age | tar -xz`.
Keep the age identity off the host, or a thief who takes the disk takes the backups too.

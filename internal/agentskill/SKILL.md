---
name: hearthctl
description: Operate hearthctl, the daemon + kubectl-like CLI that keeps a home server or Raspberry Pi in its desired state (dynamic DNS for Cloudflare records, self-update). Use when the user asks about their home server, Pi, dynamic DNS, Cloudflare DNS records pointing at their IP, or hearthctl itself.
---

# hearthctl (skill for hearthctl {{HEARTHCTL_VERSION}})

hearthctl runs controllers (ddns, selfupdate, node, notifier, backup, bot) in a daemon; its CLI manages them as
Kubernetes-style resources stored in `/etc/hearthctl/config.yaml`. Newer versions keep these rules.

## Golden rules

- Always pass `--json`. Stdout is exactly one JSON document; errors are
  `{"error":{"code","message","hint"}}`. Follow the `hint`.
- Read before you write: `hearthctl api-resources`, `hearthctl get <kind>`,
  `hearthctl describe <kind>/<name>`, `hearthctl get <kind>/<name> -o yaml`.
- Write with the verbs, `--dry-run` first:
  - `hearthctl create rec home.example.com` (zone discovered; `--type`, `--ttl`, `--create`)
  - `hearthctl patch rec/home.example.com -p '{"spec":{"ttl":300}}'` (JSON merge patch)
  - full objects: `hearthctl get rec/home.example.com -o yaml`, edit, `| hearthctl apply -f -`
  - `hearthctl enable ddns`, `hearthctl disable ddns`, `hearthctl reconcile ctl/ddns`
  A stale `metadata.resourceVersion` fails with exit 8 (conflict): re-read and retry.
  `hearthctl edit` is interactive (humans only).
- `hearthctl check ddns` is a dry run that changes nothing: run it before `enable ddns`.
- `hearthctl delete rec/<name>` only stops managing the record; Cloudflare keeps it.
- Never read files under `/var/lib/hearthctl/credentials`, never print a token.
  `hearthctl get secrets` shows metadata only. To store a token the human runs
  `hearthctl auth cloudflare`, or pipes it from a source they control into
  `hearthctl auth cloudflare --token-stdin`. The same goes for `auth telegram`,
  `auth gdrive` and `auth secret <name>` (S3 keys, webhook URLs).
- Backups are encrypted to age public keys (`age1...`); never ask for, create on the
  host, or print the private identity.
- Only `install`, `uninstall` and `self-update` need `sudo`; ask the human to run them.
  Exit 5 elsewhere means the user is not in the `hearthctl` group.

## Kinds

Controller (`ctl`): `spec.enabled`, `spec.dryRun`, `spec.settings`. DNSRecord (`rec`):
`spec.zone`, `type` A|AAAA, `proxied`, `ttl`, `create`. Event (`ev`), Secret (`sec`):
read-only. Overview: `hearthctl status`. Daemon logs: `hearthctl logs -n 50` (text).

## Exit codes

0 ok, 1 internal, 2 invalid argument, 3 not found, 4 unavailable (daemon down:
`sudo systemctl start hearthctl`), 5 permission denied, 6 timeout, 7 not ready, 8 conflict.

## Remote hosts and MCP

- Another machine: `ssh <host> hearthctl <command> --json`.
- MCP instead of shell: `hearthctl mcp serve core` or `hearthctl mcp serve ddns`;
  `hearthctl mcp config --ssh <user@host>` prints the `.mcp.json` entry.
- Refresh this skill after an upgrade: `hearthctl skill install`.

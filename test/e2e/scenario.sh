#!/usr/bin/env bash
# Runs inside the systemd container (see run.sh). Exits non-zero on the first failed check.
set -euo pipefail

FW=http://127.0.0.1:8099
SOCK=/run/hearthctl/hearthctl.sock
PASS=0

log() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
ok() { PASS=$((PASS + 1)); printf '  \033[32mok\033[0m %s\n' "$*"; }
fail() {
	printf '  \033[31mFAIL\033[0m %s\n' "$*"
	echo "--- journal (hearthctl*)"
	journalctl -u hearthctl -u hearthctl-update --no-pager -n 60 || true
	exit 1
}
# wait_for <seconds> <description> <command...>
wait_for() {
	local t=$1 d=$2
	shift 2
	for _ in $(seq 1 "$t"); do
		if "$@" >/dev/null 2>&1; then ok "$d"; return 0; fi
		sleep 1
	done
	fail "$d (timed out after ${t}s)"
}
# alice's login shell also talks to fakeworld (the CLI verifies tokens / checks releases itself).
as_alice() { su - alice -c "export HEARTHCTL_CLOUDFLARE_API_BASE=$FW/cf/client/v4 HEARTHCTL_UPDATE_API_BASE=$FW/gh HEARTHCTL_RELEASE_BASE=$FW/releases/download HEARTHCTL_TELEGRAM_API_BASE=$FW/tg; $*"; }
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print($1)"; }
health_version() { curl -s --unix-socket "$SOCK" http://x/v1/health | json 'd["version"]'; }
cf_record() { curl -s "$FW/_ctl/cf/records" | json "[r['content'] for r in d if r['name']=='home.example.com' and r['type']=='A'][0]"; }
daemon_pid() { systemctl show -p MainPID --value hearthctl; }
TOKEN=e2e-token
# no_token_on_disk: `strings` finds the token in no file under the config and state trees.
no_token_on_disk() {
	local hits
	hits=$(find /etc/hearthctl /var/lib/hearthctl /var/lib/hearthctl-update -type f -print0 2>/dev/null | xargs -0 -r strings -a -n 4 | grep -c "$TOKEN" || true)
	[ "$hits" = 0 ] && ok "strings: token found in no file under /etc/hearthctl, /var/lib/hearthctl*" || fail "token readable on disk ($hits hits)"
}
# jsonc_get <file> <python expr on d>: parse a JSONC file (comments stripped) and print the expression.
jsonc_get() {
	python3 - "$1" "$2" <<'PY'
import json, re, sys
s = open(sys.argv[1]).read()
s = re.sub(r'/\*.*?\*/', '', s, flags=re.S)
s = "\n".join(re.sub(r'^\s*//.*$', '', l) for l in s.splitlines())
d = json.loads(s)
print(eval(sys.argv[2]))
PY
}
# state_files_jsonc <files...>: each is *.jsonc, starts with a // comment and parses after stripping comments.
state_files_jsonc() {
	local old f
	old=$(find /var/lib/hearthctl /var/lib/hearthctl-update \( -name '*.json' -o -name 'bad-versions' \) -print | tr '\n' ' ')
	[ -z "$old" ] && ok "no old-format state files (*.json, bad-versions)" || fail "old-format state files: $old"
	for f in "$@"; do
		case "$f" in *.jsonc) ;; *) fail "$f is not .jsonc" ;; esac
		head -c 3 "$f" | grep -x '// ' >/dev/null || fail "$f lacks the leading // comment"
		jsonc_get "$f" 'type(d).__name__' >/dev/null || fail "$f does not parse"
	done
	ok "state files are JSONC with a header comment: $*"
}
write_config() { # [auto-update] alice edits the group-writable config directly (sources -> fakeworld IP echo).
	as_alice "cat > /etc/hearthctl/config.yaml" <<EOF
apiVersion: hearthctl/v1
daemon:
  logLevel: debug
controllers:
  selfupdate:
    enabled: true
    spec:
      interval: 24h
      auto: ${1:-true}
  ddns:
    enabled: true
    spec:
      interval: 1m
      ipv4: true
      ipv6: false
      records:
        - zone: example.com
          name: home.example.com
          type: A
      sources:
        ipv4: [$FW/ip/a, $FW/ip/b, $FW/ip/c]
        quorum: 2
EOF
}
data_key_detail() { json '[a["detail"] for a in d["actions"] if a["step"]=="data-key"][0]'; }
update_succeeded() { ! systemctl is-active -q hearthctl-update.service && [ "$(jsonc_get /var/lib/hearthctl-update/result.jsonc 'd["success"]')" = True ]; }
enc_kid() { python3 -c 'import json;print(json.load(open("/var/lib/hearthctl/credentials/cloudflare-token.enc"))["kid"])'; }

log "fake external world"
systemd-run --quiet --unit fakeworld /e2e/fakeworld -addr 127.0.0.1:8099 -releases /e2e/releases -publish v1.0.0
wait_for 10 "fakeworld up" curl -fs "$FW/_ctl/health"

# Point the services at fakeworld and make the watchdog fast. Drop-ins exist
# before install, exactly like an admin's local override would.
for u in hearthctl hearthctl-update; do
	mkdir -p /etc/systemd/system/$u.service.d
	cat >/etc/systemd/system/$u.service.d/e2e.conf <<EOF
[Service]
Environment=HEARTHCTL_UPDATE_API_BASE=$FW/gh
Environment=HEARTHCTL_RELEASE_BASE=$FW/releases/download
Environment=HEARTHCTL_CLOUDFLARE_API_BASE=$FW/cf/client/v4
Environment=HEARTHCTL_UPDATE_STABILITY=5s
Environment=HEARTHCTL_TELEGRAM_API_BASE=$FW/tg
EOF
done
# The local backup destination, as an admin would allow it.
# The directory exists when the service starts (chowned once the user exists).
install -d -m 0700 /var/backups/hearthctl
printf '[Service]\nReadWritePaths=-/var/backups/hearthctl\n' >/etc/systemd/system/hearthctl.service.d/backup.conf
printf '[Service]\nWatchdogSec=10s\n' >/etc/systemd/system/hearthctl.service.d/watchdog.conf

log "install with curl | sh (as root, admin alice)"
curl -fsSL file:///e2e/install.sh |
	HEARTHCTL_RELEASE_BASE=$FW/releases/download HEARTHCTL_API_BASE=$FW/gh sh -s -- --admin alice
wait_for 20 "hearthctl.service active" systemctl is-active hearthctl
systemctl is-active --quiet hearthctl-update.path && ok "hearthctl-update.path active" || fail "update path unit inactive"
[ "$(hearthctl version --json | json 'd["version"]')" = v1.0.0 ] && ok "installed v1.0.0" || fail "wrong version"
[ "$(ps -o user= -p "$(daemon_pid)")" = hearthctl ] && ok "daemon runs as user hearthctl" || fail "daemon user"
id -nG alice | grep -w hearthctl >/dev/null && ok "alice added to group hearthctl" || fail "alice not in group"
[ "$(stat -c '%U:%G %a' /etc/hearthctl)" = "root:hearthctl 2770" ] && ok "/etc/hearthctl root:hearthctl 2770" || fail "/etc/hearthctl perms: $(stat -c '%U:%G %a' /etc/hearthctl)"
[ "$(stat -c '%U:%G %a' /var/lib/hearthctl/credentials)" = "hearthctl:hearthctl 700" ] && ok "credentials dir private to daemon (/var/lib/hearthctl/credentials)" || fail "credentials perms: $(stat -c '%U:%G %a' /var/lib/hearthctl/credentials 2>&1)"
[ "$(stat -c '%a' $SOCK)" = 660 ] && ok "socket 0660" || fail "socket perms"
i_out=$(hearthctl install --admin alice --json) && ok "install is idempotent" || fail "re-install failed"
echo "$i_out" | data_key_detail | grep -E '^sealed with systemd-creds \((tpm2|host)\)$' >/dev/null && ok "data-key step: $(echo "$i_out" | data_key_detail)" || fail "data-key step: $i_out"
[ "$(stat -c '%U:%G %a' /etc/hearthctl/credstore.encrypted)" = "root:root 700" ] && ok "credstore.encrypted root:root 0700" || fail "credstore perms: $(stat -c '%U:%G %a' /etc/hearthctl/credstore.encrypted 2>&1)"
[ "$(stat -c '%U:%G %a' /etc/hearthctl/credstore.encrypted/hearthctl-data-key)" = "root:root 600" ] && ok "sealed data key root:root 0600" || fail "sealed key perms"
test -e /etc/hearthctl/data.key && fail "plain key file next to the sealed key" || ok "no plain data.key"
grep -x 'LoadCredentialEncrypted=hearthctl-data-key:/etc/hearthctl/credstore.encrypted/hearthctl-data-key' /etc/systemd/system/hearthctl.service.d/data-key.conf >/dev/null && ok "drop-in: LoadCredentialEncrypted" || fail "drop-in: $(cat /etc/systemd/system/hearthctl.service.d/data-key.conf 2>&1)"
test -s /run/credentials/hearthctl.service/hearthctl-data-key && ok "daemon gets the key in \$CREDENTIALS_DIRECTORY (tmpfs)" || fail "no credential for the daemon"
systemctl show -p Paths hearthctl-update.path | grep -F '/var/lib/hearthctl/update/request.jsonc' >/dev/null && ok "update path unit watches request.jsonc" || fail "path unit: $(systemctl show -p Paths hearthctl-update.path)"
echo "$i_out" | json '[a["detail"] for a in d["actions"] if a["step"]=="agent-skill" and a["target"]=="alice"][0]' | grep '^skipped: no ~/.claude' >/dev/null && ok "agent-skill step skipped for alice (no ~/.claude)" || fail "agent-skill step: $i_out"
as_alice "mkdir -p ~/.claude"
i_out=$(hearthctl install --admin alice --json) || fail "install with ~/.claude"
echo "$i_out" | json '[a["changed"] for a in d["actions"] if a["step"]=="agent-skill" and a["target"]=="alice"][0]' | grep -x True >/dev/null && ok "agent-skill step installed the skill for alice" || fail "agent-skill: $i_out"
[ "$(stat -c '%U %a' /home/alice/.claude/skills/hearthctl/SKILL.md)" = "alice 644" ] && ok "  SKILL.md owned by alice, 0644" || fail "SKILL.md: $(stat -c '%U %a' /home/alice/.claude/skills/hearthctl/SKILL.md 2>&1)"
grep -q 'skill for hearthctl v1.0.0' /home/alice/.claude/skills/hearthctl/SKILL.md && ok "  version placeholder replaced" || fail "skill version line"
# Regression (review finding): a group member plants a symlink where root's install
# will "fix" ownership/modes. Install must refuse, and the target must stay untouched.
shadow_before=$(stat -c '%U:%G %a' /etc/shadow)
as_alice "mv /etc/hearthctl/config.yaml /etc/hearthctl/config.yaml.bak && ln -s /etc/shadow /etc/hearthctl/config.yaml"
hearthctl install --admin alice --json >/dev/null 2>&1 && fail "install followed a planted symlink" || ok "install refuses a planted config.yaml symlink"
[ "$(stat -c '%U:%G %a' /etc/shadow)" = "$shadow_before" ] && ok "/etc/shadow untouched ($shadow_before)" || fail "/etc/shadow changed: $(stat -c '%U:%G %a' /etc/shadow)"
as_alice "rm /etc/hearthctl/config.yaml && mv /etc/hearthctl/config.yaml.bak /etc/hearthctl/config.yaml"

log "operate without sudo (alice)"
as_alice "hearthctl status --json" >/dev/null && ok "status as alice" || fail "status as alice"
rc=0; as_alice "hearthctl self-update" >/dev/null 2>&1 || rc=$?
[ "$rc" = 5 ] && ok "self-update without root -> exit 5 (permission_denied)" || fail "self-update as alice exited $rc"
as_alice "ls /var/lib/hearthctl/credentials" >/dev/null 2>&1 && fail "alice can read credentials dir" || ok "alice cannot read credentials dir"
as_alice "ls /etc/hearthctl/credstore.encrypted" >/dev/null 2>&1 && fail "alice can read the credstore" || ok "alice cannot read the credstore"
as_alice "printf $TOKEN | hearthctl auth cloudflare --token-stdin --json" | json 'd["via"]' | grep -x daemon >/dev/null && ok "token stored via daemon (verified against fake CF)" || fail "auth via daemon"
[ "$(ls /var/lib/hearthctl/credentials)" = cloudflare-token.enc ] && ok "token file is cloudflare-token.enc" || fail "credentials dir: $(ls -a /var/lib/hearthctl/credentials)"
[ "$(stat -c '%U %a' /var/lib/hearthctl/credentials/cloudflare-token.enc)" = "hearthctl 600" ] && ok "token file hearthctl 0600" || fail "token file perms"
grep -c "$TOKEN" /var/lib/hearthctl/credentials/cloudflare-token.enc >/dev/null && fail "token in plaintext" || ok "cloudflare-token.enc does not contain the token"
python3 -c 'import json;d=json.load(open("/var/lib/hearthctl/credentials/cloudflare-token.enc"));assert d["v"]==1 and d["alg"]=="AES-256-GCM"' && ok "  envelope v1 AES-256-GCM" || fail "envelope format"
as_alice "printf bad | hearthctl auth cloudflare --token-stdin --json" >/dev/null 2>&1 && fail "invalid token accepted" || ok "invalid token refused"

write_config
ok "alice edited config without sudo"

log "ddns reconcile"
wait_for 30 "home.example.com -> 1.2.3.4 (9.9.9.9 before)" bash -c "[ \"\$(curl -s $FW/_ctl/cf/records | python3 -c 'import json,sys;print([r[\"content\"] for r in json.load(sys.stdin) if r[\"name\"]==\"home.example.com\"][0])')\" = 1.2.3.4 ]"
as_alice "hearthctl status --check" >/dev/null && ok "status --check: all Ready" || fail "not Ready: $(hearthctl describe ctl ddns)"
as_alice "hearthctl check ddns --json" | json 'd["via"]' | grep -x daemon >/dev/null && ok "check ddns runs in daemon for non-root" || fail "check ddns via daemon"

curl -fs -X POST -d 5.6.7.8 "$FW/_ctl/ip" >/dev/null
as_alice "hearthctl reconcile ctl/ddns --wait 30s" >/dev/null || true
[ "$(cf_record)" = 5.6.7.8 ] && ok "IP change 1.2.3.4 -> 5.6.7.8 propagated" || fail "record is $(cf_record)"

curl -fs -X POST -d 10.0.0.1 "$FW/_ctl/ip/b" >/dev/null
as_alice "hearthctl reconcile ctl/ddns --wait 30s" >/dev/null || true
[ "$(cf_record)" = 5.6.7.8 ] && ok "one dissenting source ignored (quorum 2 of 3)" || fail "quorum"
curl -fs -X POST -d 10.0.0.1 "$FW/_ctl/ip" >/dev/null
as_alice "hearthctl reconcile ctl/ddns --wait 30s" >/dev/null || true
[ "$(cf_record)" = 5.6.7.8 ] && ok "private IP never written (NonPublicIP)" || fail "wrote a private IP"
hearthctl describe ctl ddns --json | grep NonPublicIP >/dev/null && ok "NonPublicIP reported in status" || fail "NonPublicIP missing from status"
curl -fs -X POST -d 5.6.7.8 "$FW/_ctl/ip" >/dev/null
writes=$(curl -s "$FW/_ctl/cf/writes" | json 'len(d)')
[ "$writes" = 2 ] && ok "exactly 2 Cloudflare writes so far (no churn)" || fail "unexpected CF writes: $writes"

log "node, notifier (telegram), backup, watch"
# A throwaway age public key (its identity was discarded): the snapshot only has to be encrypted.
AGE_RECIPIENT=age1vjczatsph8kjz83a0fsw62zgs8qtxg0gmv0up4lxxtgwry6fsveqagcgct
as_alice "hearthctl enable node" >/dev/null || fail "enable node"
wait_for 20 "node observed" bash -c "hearthctl get node --json | grep -q totalBytes"
as_alice "hearthctl get node --json" | json 'd["items"][0]["status"]["memory"]["totalBytes"] > 0' | grep -x True >/dev/null && ok "get node: memory observed (node runs in the daemon)" || fail "get node: $(as_alice 'hearthctl get node' 2>&1)"
as_alice "printf wrong:token | hearthctl auth telegram --token-stdin --json" >/dev/null 2>&1 && fail "bad telegram token accepted" || ok "bad telegram token refused"
tg=$(as_alice "printf %s 123456:e2e-bot-token | hearthctl auth telegram --token-stdin --json") || fail "auth telegram: $tg"
[ "$(echo "$tg" | json 'd["bot"], d["chats"][0]["id"], d["via"]')" = "@e2e_bot 4242 daemon" ] && ok "auth telegram verified the bot, listed the chat, stored via daemon" || fail "auth telegram: $tg"
grep -c 'e2e-bot-token' /var/lib/hearthctl/credentials/telegram-bot-token.enc >/dev/null && fail "telegram token in plaintext" || ok "  telegram-bot-token.enc encrypted"
printf 'apiVersion: hearthctl/v1\nkind: Receiver\nmetadata: {name: alice}\nspec: {telegram: {chatID: "4242"}, match: {kinds: [Warning]}, minInterval: 10s}\n' >/tmp/receiver.yaml
as_alice "hearthctl apply -f /tmp/receiver.yaml" >/dev/null && ok "Receiver applied" || fail "apply receiver: $(as_alice 'hearthctl apply -f /tmp/receiver.yaml' 2>&1)"
as_alice "hearthctl enable notifier" >/dev/null || fail "enable notifier"
as_alice "timeout 40 hearthctl get node --watch -o json" >/tmp/watch.out 2>&1 &
watch_pid=$!
sleep 2
as_alice "hearthctl patch ctl node -p '{\"spec\":{\"settings\":{\"interval\":\"10s\",\"thresholds\":{\"diskUsedPercent\":0.01}}}}'" >/dev/null || fail "patch node thresholds: $(as_alice "hearthctl patch ctl node -p '{\"spec\":{\"settings\":{\"interval\":\"10s\",\"thresholds\":{\"diskUsedPercent\":0.01}}}}'" 2>&1)"
wait_for 40 "DiskPressure warning delivered to telegram" bash -c "curl -s $FW/_ctl/tg/messages | grep -q DiskPressure"
[ "$(curl -s $FW/_ctl/tg/messages | json 'd[0]["chat_id"]')" = 4242 ] && ok "  sent to chat 4242" || fail "chat: $(curl -s $FW/_ctl/tg/messages)"
wait_for 40 "get --watch printed the node change" grep -q DiskPressure /tmp/watch.out
kill "$watch_pid" 2>/dev/null || true
wait_for 40 "notifier process retired when idle" bash -c "[ \"\$(hearthctl get ctl notifier -o jsonpath='{.status.process.pid}')\" = 0 ]"
journalctl -u hearthctl --no-pager | grep -q 'e2e-bot-token' && fail "telegram token in the journal" || ok "telegram token never logged"
n=$(curl -s $FW/_ctl/tg/messages | json 'len(d)')
as_alice "hearthctl reconcile ctl/notifier --wait 30s" >/dev/null || true
[ "$(curl -s $FW/_ctl/tg/messages | json 'len(d)')" = "$n" ] && ok "  no repeat within repeatInterval" || fail "warning repeated"
as_alice "hearthctl patch ctl node -p '{\"spec\":{\"settings\":{\"thresholds\":{\"diskUsedPercent\":99.99}}}}'" >/dev/null || fail "patch node back"
wait_for 40 "DiskPressureResolved delivered" bash -c "curl -s $FW/_ctl/tg/messages | grep -q DiskPressureResolved"
nt=$(as_alice "hearthctl notify --json 'hello <from> e2e'") && [ "$(echo "$nt" | json 'd["delivered"] or d["queued"]')" = True ] && ok "hearthctl notify accepted (no token needed): delivered=$(echo "$nt" | json 'd["delivered"]')" || fail "notify: $nt"
wait_for 30 "  notification delivered" bash -c "curl -s $FW/_ctl/tg/messages | grep -q 'hello'"
[ "$(curl -s $FW/_ctl/tg/messages | json 'any("hello &lt;from&gt; e2e" in m["text"] for m in d)')" = True ] && ok "  message escaped for Telegram" || fail "notify text: $(curl -s $FW/_ctl/tg/messages)"
as_alice "echo piped | hearthctl notify -" >/dev/null || fail "notify stdin"
wait_for 30 "  notify - reads stdin" bash -c "curl -s $FW/_ctl/tg/messages | grep -q piped"
tg_reply_has() { curl -s "$FW/_ctl/tg/messages" | python3 -c 'import json,sys;d=json.load(sys.stdin);sys.exit(0 if any(m.get("reply_parameters") and sys.argv[1] in m["text"] for m in d) else 1)' "$1"; }
tg_replies() { curl -s "$FW/_ctl/tg/messages" | json 'len([m for m in d if m.get("reply_parameters")])'; }
# One command: paste BotFather's message, tap the printed link (here: /start <code> from user 4242).
printf 'Done! Congratulations on your new bot.\nUse this token to access the HTTP API:\n123456:e2e-bot-token\nKeep your token secure\n' >/tmp/botfather.txt
chmod 644 /tmp/botfather.txt
as_alice "hearthctl telegram setup --token-stdin --wait 2m < /tmp/botfather.txt" >/tmp/setup.out 2>&1 &
setup_pid=$!
wait_for 120 "telegram setup prints the pairing link" grep -q 'start=' /tmp/setup.out
code=$(grep -oE '/pair [0-9]{6}' /tmp/setup.out | head -1 | cut -d' ' -f2)
grep -q "https://t.me/e2e_bot?startgroup=$code&admin=manage_topics+change_info" /tmp/setup.out && ok "  group link asks only for topic and group-info rights" || fail "setup output: $(cat /tmp/setup.out)"
curl -fs -X POST --data-binary "/start 000000" "$FW/_ctl/tg/push?from=999" >/dev/null   # a stranger guessing
curl -fs -X POST --data-binary "/start $code" "$FW/_ctl/tg/push?from=4242" >/dev/null
wait "$setup_pid" && grep -q 'paired: @e2e_bot answers only you (user 4242)' /tmp/setup.out && ok "telegram setup paired the owner" || fail "setup: $(cat /tmp/setup.out)"
[ "$(hearthctl get ctl bot -o json | json 'd["spec"]["settings"].get("allowedUsers"), d["spec"]["settings"].get("pairing")')" = "[4242] None" ] && ok "  owner written, pairing closed (only the code's hash was stored)" || fail "bot spec: $(hearthctl get ctl bot -o json)"
[ "$(hearthctl get receiver telegram -o json | json 'd["spec"]["telegram"]["chatID"]')" = 4242 ] && ok "  alerts receiver created for the chat" || fail "receiver telegram"
[ "$(curl -s $FW/_ctl/tg/calls | json '"setMyProfilePhoto" in d and "setMyDescription" in d')" = True ] && ok "  bot profile (photo, description, menu) set" || fail "profile calls: $(curl -s $FW/_ctl/tg/calls)"
tg_reply_has "is paired" && ok "  the bot confirmed in the chat" || fail "no pairing reply"
grep -q "$code" /etc/hearthctl/config.yaml && fail "pairing code stored in clear" || ok "  the code itself never touched the config"
wait_for 30 "bot listening (in the daemon)" bash -c "[ \"\$(hearthctl get ctl bot -o jsonpath='{.status.phase}')\" = Ready ]"
curl -fs -X POST --data-binary /status "$FW/_ctl/tg/push?from=4242" >/dev/null
wait_for 20 "/status answered over Telegram" tg_reply_has "ddns ·"
curl -fs -X POST --data-binary /ip "$FW/_ctl/tg/push?from=4242" >/dev/null
wait_for 20 "/ip answered" tg_reply_has "IPv4"
curl -fs -X POST --data-binary /reconcile_ddns "$FW/_ctl/tg/push?from=4242" >/dev/null
wait_for 30 "/reconcile_ddns ran ddns" tg_reply_has "ddns reconciled"
n=$(tg_replies)
curl -fs -X POST --data-binary /status "$FW/_ctl/tg/push?from=999" >/dev/null
sleep 3
[ "$(tg_replies)" = "$n" ] && ok "  a user not allowed gets no reply" || fail "answered a stranger"
[ "$(hearthctl get ctl bot -o jsonpath='{.status.details.ignored}')" -ge 1 ] && ok "  ...and is counted as ignored" || fail "ignored count"
pgrep -f 'controller-host bot' >/dev/null && fail "bot has a process" || ok "  bot runs inside the daemon (no process)"
# Controller isolation: every controller process covers the data key and the secrets.
cpid=$(pgrep -f 'controller-host ddns' | head -1)
if [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)" = 1 ] && ! command -v apparmor_parser >/dev/null; then
  # This test host's kernel restricts user namespaces and the container has no AppArmor tools:
  # the daemon must say so (a Warning, sent to receivers) and run controllers anyway.
  hearthctl get events -o json | grep -q '"NotIsolated"' && ok "isolation unavailable on this test host: NotIsolated warning recorded" || fail "no NotIsolated warning"
  hearthctl get events -o json | grep -q 'user namespaces' && ok "  ...saying what it needs" || fail "NotIsolated without a hint"
else
  grep -q '/var/lib/hearthctl/credentials .* - tmpfs hearthctl-hidden' /proc/$cpid/mountinfo \
    && ok "controller process: secrets directory covered by an empty mount" || fail "no hiding mount: $(journalctl -u hearthctl --no-pager | grep -iE "isolat|sandbox" | tail -3)"
  [ "$(grep -c hearthctl-hidden /proc/$cpid/mountinfo)" -ge 2 ] && ok "  ...and the data key directory too" || fail "data key dir not hidden: $(grep hearthctl-hidden /proc/$cpid/mountinfo)"
  [ "$(awk '/^CapEff/{print $2}' /proc/$cpid/status)" = 0000000000000000 ] && [ "$(awk '/^CapBnd/{print $2}' /proc/$cpid/status)" = 0000000000000000 ] && ok "  ...with no capabilities at all" || fail "caps: $(grep ^Cap /proc/$cpid/status)"
  [ "$(readlink /proc/$cpid/ns/user)" != "$(readlink /proc/$(pgrep -x -u hearthctl hearthctl | head -1)/ns/user)" ] && ok "  ...in its own user namespace" || fail "same user namespace as the daemon"
  hearthctl get events -o json | grep -q '"NotIsolated"' && fail "NotIsolated warning recorded" || ok "  ...and no NotIsolated warning"
fi
wait_for 30 "controller memory still reported (its own PSS)" bash -c "[ \"\$(hearthctl get ctl ddns -o jsonpath='{.status.process.memoryBytes}')\" -gt 0 ]"

# Units refreshed by self-update (no `sudo hearthctl install` after an update): the updater runs
# `install --refresh-units` in a transient unit; a stale unit is rewritten and the daemon restarted.
pid0=$(systemctl show -p MainPID --value hearthctl)
echo "# stale" >> /etc/systemd/system/hearthctl.service
systemd-run --wait --collect --quiet --unit=hearthctl-refresh-units -- /usr/local/bin/hearthctl install --refresh-units >/dev/null \
  && ! grep -q '^# stale' /etc/systemd/system/hearthctl.service && ok "refresh-units rewrites a stale unit" || fail "unit not refreshed"
wait_for 30 "  ...and restarts the daemon" bash -c "p=\$(systemctl show -p MainPID --value hearthctl); [ \"\$p\" != 0 ] && [ \"\$p\" != $pid0 ] && hearthctl status >/dev/null 2>&1"
pid1=$(systemctl show -p MainPID --value hearthctl)
hearthctl install --refresh-units >/dev/null 2>&1; [ "$(systemctl show -p MainPID --value hearthctl)" = "$pid1" ] && ok "  ...and is a no-op when units are current" || fail "restarted with current units"
as_alice "hearthctl disable bot" >/dev/null

chown hearthctl:hearthctl /var/backups/hearthctl
printf 'apiVersion: hearthctl/v1\nkind: Backup\nmetadata: {name: config}\nspec:\n  paths: [/etc/hearthctl]\n  destination: {local: {path: /var/backups/hearthctl}}\n  encryption: {recipients: [%s]}\n  retention: {keepLast: 1}\n' "$AGE_RECIPIENT" >/tmp/backup.yaml
as_alice "hearthctl apply -f /tmp/backup.yaml" >/dev/null && ok "Backup applied" || fail "apply backup: $(as_alice 'hearthctl apply -f /tmp/backup.yaml' 2>&1)"
as_alice "hearthctl enable backup" >/dev/null || fail "enable backup"
wait_for 30 "first snapshot written" bash -c "ls /var/backups/hearthctl/config/config-*.tar.gz.age"
grep -q apiVersion /var/backups/hearthctl/config/config-*.tar.gz.age && fail "snapshot not encrypted" || ok "  snapshot encrypted"
head -c 21 /var/backups/hearthctl/config/config-*.tar.gz.age | grep -q 'age-encryption.org/v1' && ok "  age format" || fail "not an age file"
sleep 1.1
as_alice "hearthctl reconcile ctl/backup --wait 60s" >/dev/null || fail "manual backup"
[ "$(ls /var/backups/hearthctl/config | wc -l)" = 1 ] && ok "  retention keepLast 1 rotated the old snapshot" || fail "snapshots: $(ls /var/backups/hearthctl/config)"
[ "$(as_alice "hearthctl get bk config -o jsonpath='{.status.phase}'")" = Succeeded ] && ok "  get bk: Succeeded" || fail "backup status: $(as_alice 'hearthctl describe bk config' 2>&1 | tail -5)"
as_alice "hearthctl disable notifier && hearthctl disable backup" >/dev/null

log "storage: encrypted secrets, JSONC state, key rotation"
HEARTHCTL_CLOUDFLARE_API_BASE=$FW/cf/client/v4 hearthctl auth status --json | json 'd["providers"][0]["verified"]' | grep -x True >/dev/null && ok "root auth status unseals the key (systemd-creds) and verifies the token" || fail "root auth status: $(HEARTHCTL_CLOUDFLARE_API_BASE=$FW/cf/client/v4 hearthctl auth status --json 2>&1)"
no_token_on_disk
state_files_jsonc /var/lib/hearthctl/status.jsonc /var/lib/hearthctl/ddns/cache.jsonc
kid_before=$(enc_kid)
rk=$(hearthctl auth rotate-key --json 2>&1) || fail "rotate-key: $rk"
echo "$rk" | json 'd["rotated"]==2 and d["restarted"] and d["keyStorage"].startswith("sealed with systemd-creds")' | grep -x True >/dev/null && ok "auth rotate-key: 2 secrets re-encrypted (cloudflare, telegram), daemon restarted ($(echo "$rk" | json 'd["keyStorage"]'))" || fail "rotate-key output: $rk"
kid_after=$(enc_kid)
[ "$kid_before" != "$kid_after" ] && [ "$kid_after" = "$(echo "$rk" | json 'd["keyId"]')" ] && ok "  token re-encrypted under the new key ($kid_before -> $kid_after)" || fail "kid: $kid_before -> $kid_after"
left=$(find /etc/hearthctl /var/lib/hearthctl/credentials \( -name '*.next' -o -name '.*.tmp-*' \) -print)
[ -z "$left" ] && ok "  no rotation leftovers" || fail "rotation leftovers: $left"
wait_for 20 "daemon back after rotation" systemctl is-active hearthctl
wait_for 20 "socket back after rotation" test -S "$SOCK"
curl -fs -X POST -d 1.2.3.4 "$FW/_ctl/ip" >/dev/null
as_alice "hearthctl reconcile ctl/ddns --wait 30s" >/dev/null || true
[ "$(cf_record)" = 1.2.3.4 ] && ok "ddns still works after rotate-key (5.6.7.8 -> 1.2.3.4)" || fail "record is $(cf_record) after rotation"
curl -fs -X POST -d 5.6.7.8 "$FW/_ctl/ip" >/dev/null
as_alice "hearthctl reconcile ctl/ddns --wait 30s" >/dev/null || true
[ "$(cf_record)" = 5.6.7.8 ] && ok "  and back (1.2.3.4 -> 5.6.7.8)" || fail "record is $(cf_record)"
no_token_on_disk

log "resources (get / apply / delete)"
as_alice "hearthctl reconcile rec/home.example.com --wait 30s" >/dev/null && ok "reconcile rec/home.example.com (owner ddns) back in sync" || fail "reconcile rec"
as_alice "hearthctl get dnsrecords -o json" | json '[i["status"]["inSync"] for i in d["items"] if i["metadata"]["name"]=="home.example.com"][0]' | grep -x True >/dev/null && ok "get dnsrecords -o json: home.example.com InSync" || fail "get dnsrecords: $(as_alice 'hearthctl get dnsrecords -o json' 2>&1)"
ap=$(as_alice "hearthctl get dnsrecord home.example.com -o yaml | sed 's/ttl: 0/ttl: 300/' | hearthctl apply -f -" 2>&1)
echo "$ap" | grep -x "dnsrecord/home.example.com configured" >/dev/null && ok "get -o yaml | sed ttl | apply -f - -> configured" || fail "apply: $ap"
grep -q 'ttl: 300' /etc/hearthctl/config.yaml && ok "  ttl 300 in config.yaml" || fail "ttl not written"
wait_for 30 "ddns Ready after apply" bash -c "su - alice -c 'hearthctl status --check' >/dev/null"
as_alice "hearthctl delete dnsrecord home.example.com --dry-run" | grep "stays in Cloudflare" >/dev/null && ok "delete --dry-run prints the note" || fail "delete dry-run note"
as_alice "hearthctl get dnsrecord home.example.com -o json" >/dev/null && ok "  dry-run delete kept the record" || fail "dry-run deleted"
as_alice "hearthctl create rec vpn.example.com --dry-run --json" | json 'd["results"][0]["action"]+" "+str(d["dryRun"])' | grep -x "created True" >/dev/null && ok "create rec (zone discovered through the daemon) --dry-run" || fail "create rec: $(as_alice 'hearthctl create rec vpn.example.com --dry-run --json' 2>&1)"
as_alice "hearthctl get events -o json" | json 'len(d["items"])>0 and all(i["kind"]=="Event" for i in d["items"])' | grep -x True >/dev/null && ok "get events lists daemon events" || fail "get events"
as_alice "hearthctl get ctl/ddns -o json" | json 'd["status"]["phase"]' | grep -x Ready >/dev/null && ok "get ctl/ddns: Ready" || fail "get ctl/ddns"

log "controller processes"
ctl_pid() { as_alice "hearthctl get ctl/$1 -o json" | json 'd["status"]["process"]["pid"]'; }
cpid=$(ctl_pid ddns)
[ -n "$cpid" ] && [ "$cpid" != "$(daemon_pid)" ] && tr '\0' ' ' </proc/"$cpid"/cmdline | grep -q "^hearthctl controller-host ddns" && ok "ddns runs in its own process ($cpid)" || fail "ddns process: $cpid"
[ "$(awk '{print $4}' /proc/"$cpid"/stat)" = "$(daemon_pid)" ] && ok "  child of the daemon" || fail "parent of $cpid"
[ "$(stat -c %U /proc/"$cpid")" = hearthctl ] && ok "  runs as hearthctl" || fail "owner of $cpid"
[ "$(ctl_pid selfupdate)" != "$cpid" ] && ok "  selfupdate has a process of its own" || fail "shared process"
wait_for 10 "  memory and peak reported" bash -c "su - alice -c 'hearthctl get ctl/ddns -o json' | python3 -c 'import json,sys; p=json.load(sys.stdin)[\"status\"][\"process\"]; sys.exit(0 if p[\"memoryBytes\"]>0 and p[\"memoryPeakBytes\"]>=p[\"memoryBytes\"] else 1)'"
as_alice "hearthctl get ctl" | head -1 | grep -q "CPU .*MEMORY" && ok "  get ctl shows CPU and memory columns" || fail "columns: $(as_alice 'hearthctl get ctl' | head -1)"
as_alice "hearthctl get ctl" | grep "^ddns " | grep -q "% ↑.*i ↑" && ok "  CPU and memory cells carry their peaks" || fail "peaks: $(as_alice 'hearthctl get ctl')"
[ "$(as_alice "hearthctl get ctl ddns -o jsonpath='{.status.process.pid}'")" = "$(ctl_pid ddns)" ] && ok "  -o jsonpath reads the status" || fail "jsonpath: $(as_alice "hearthctl get ctl ddns -o jsonpath='{.status.process.pid}'" 2>&1)"
as_alice "hearthctl get ctl -o custom-columns=NAME:.metadata.name,PID:.status.process.pid" | grep -Eq "^ddns +$(ctl_pid ddns) *$" && ok "  -o custom-columns reads the status" || fail "custom-columns: $(as_alice 'hearthctl get ctl -o custom-columns=NAME:.metadata.name,PID:.status.process.pid' 2>&1)"
dpid=$(daemon_pid)
kill -9 "$cpid"
wait_for 20 "crashed controller restarted in a new process" bash -c "p=\$(su - alice -c 'hearthctl get ctl/ddns -o json' | python3 -c 'import json,sys; print(json.load(sys.stdin)[\"status\"].get(\"process\",{}).get(\"pid\",0))'); [ \"\$p\" != 0 ] && [ \"\$p\" != $cpid ]"
systemctl is-active -q hearthctl && [ "$(daemon_pid)" = "$dpid" ] && ok "  daemon unaffected (no restart)" || fail "daemon restarted after a controller crash"
as_alice "hearthctl get ev" | grep -q ProcessExited && ok "  ProcessExited event recorded" || fail "no ProcessExited event"
wait_for 30 "  ddns Ready again" bash -c "su - alice -c 'hearthctl status --check' >/dev/null"

log "self-healing"
pid=$(daemon_pid)
cpid=$(ctl_pid ddns)
kill -9 "$pid"
wait_for 10 "controller processes die with the daemon" bash -c "! kill -0 $cpid"
wait_for 20 "restarted after SIGKILL" bash -c "p=\$(systemctl show -p MainPID --value hearthctl); [ \"\$p\" != 0 ] && [ \"\$p\" != $pid ] && systemctl is-active -q hearthctl"
pid=$(daemon_pid)
kill -STOP "$pid"
wait_for 40 "hung daemon killed by watchdog and restarted" bash -c "p=\$(systemctl show -p MainPID --value hearthctl); [ \"\$p\" != 0 ] && [ \"\$p\" != $pid ] && systemctl is-active -q hearthctl"
wait_for 20 "socket back" test -S "$SOCK"
as_alice "hearthctl status --wait-ready 30s" >/dev/null && ok "Ready again after restarts (status survived)" || fail "not ready after restart"

log "self-update"
curl -fs -X POST "$FW/_ctl/gh/publish?tag=v1.0.1" >/dev/null
as_alice "hearthctl self-update --check --json" | json 'd["updateAvailable"]' | grep -x True >/dev/null && ok "self-update --check sees v1.0.1 (no root)" || fail "check"
as_alice "hearthctl reconcile ctl/selfupdate --wait 30s" >/dev/null || true
wait_for 120 "auto-updated to v1.0.1 via request -> path unit -> root updater" bash -c "[ \"\$(curl -s --unix-socket $SOCK http://x/v1/health | python3 -c 'import json,sys;print(json.load(sys.stdin)[\"version\"])')\" = v1.0.1 ]"
[ "$(hearthctl version --json | json 'd["version"]')" = v1.0.1 ] && ok "/usr/local/bin/hearthctl is v1.0.1" || fail "binary not replaced"
wait_for 90 "updater finished its stability window (result.jsonc: success)" update_succeeded
test -e /var/lib/hearthctl/update/request.jsonc && fail "request.jsonc not consumed" || ok "request.jsonc consumed by the root updater"
test -f /var/lib/hearthctl-update/private/hearthctl.prev && ok "previous binary kept for rollback" || fail "no .prev"
as_alice "hearthctl reconcile ctl/selfupdate --wait 30s" >/dev/null || true
nm=$(curl -s "$FW/_ctl/gh/stats" | json 'd["notModified"]')
[ "$nm" -ge 1 ] && ok "update checks are conditional (304 Not Modified: $nm)" || fail "no 304s"

curl -fs -X POST "$FW/_ctl/gh/publish?tag=v1.0.2" >/dev/null
sudo_out=$(HEARTHCTL_UPDATE_API_BASE=$FW/gh HEARTHCTL_RELEASE_BASE=$FW/releases/download HEARTHCTL_UPDATE_STABILITY=5s hearthctl self-update --yes --json 2>&1) && fail "tampered v1.0.2 was installed" || ok "tampered archive refused"
echo "$sudo_out" | grep -i "sha256\|checksum" >/dev/null && ok "  reason: checksum mismatch" || fail "unexpected error: $sudo_out"
[ "$(health_version)" = v1.0.1 ] && ok "still running v1.0.1" || fail "version changed"

curl -fs -X POST "$FW/_ctl/gh/publish?tag=v1.0.3" >/dev/null
sudo_out=$(HEARTHCTL_UPDATE_API_BASE=$FW/gh HEARTHCTL_RELEASE_BASE=$FW/releases/download HEARTHCTL_UPDATE_STABILITY=5s hearthctl self-update --yes --json 2>&1) && fail "v1.0.3 with foreign signature was installed" || ok "release signed by unknown key refused"
echo "$sudo_out" | grep -i "signature" >/dev/null && ok "  reason: signature" || fail "unexpected error: $sudo_out"
[ "$(health_version)" = v1.0.1 ] && ok "still running v1.0.1" || fail "version changed"

curl -fs -X POST "$FW/_ctl/gh/publish?tag=v1.0.4" >/dev/null
sudo_out=$(HEARTHCTL_UPDATE_API_BASE=$FW/gh HEARTHCTL_RELEASE_BASE=$FW/releases/download HEARTHCTL_UPDATE_STABILITY=5s hearthctl self-update --version v1.0.4 --yes --json 2>&1) && fail "crashing v1.0.4 reported success" || ok "v1.0.4 (signed, but daemon crashes) failed the health gate"
wait_for 60 "rolled back: daemon healthy on v1.0.1 again" bash -c "[ \"\$(curl -s --unix-socket $SOCK http://x/v1/health | python3 -c 'import json,sys;print(json.load(sys.stdin)[\"version\"])')\" = v1.0.1 ]"
[ "$(hearthctl version --json | json 'd["version"]')" = v1.0.1 ] && ok "/usr/local/bin/hearthctl restored to v1.0.1" || fail "binary not restored"
[ "$(jsonc_get /var/lib/hearthctl-update/bad-versions.jsonc '[e["version"] for e in d]==["v1.0.4"] and bool(d[0]["reason"]) and bool(d[0]["at"])')" = True ] && ok "v1.0.4 recorded in bad-versions.jsonc with reason and time (auto-update will skip it)" || fail "bad-versions: $(cat /var/lib/hearthctl-update/bad-versions.jsonc 2>&1)"
state_files_jsonc /var/lib/hearthctl/status.jsonc /var/lib/hearthctl/ddns/cache.jsonc /var/lib/hearthctl/selfupdate/state.jsonc /var/lib/hearthctl-update/result.jsonc /var/lib/hearthctl-update/bad-versions.jsonc
no_token_on_disk

log "MCP feature server over stdio (alice)"
mcp_out=$(printf '%s\n' \
	'{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"1"}}}' \
	'{"jsonrpc":"2.0","method":"notifications/initialized"}' \
	'{"jsonrpc":"2.0","id":2,"method":"tools/list"}' \
	'{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ddns_status","arguments":{}}}' |
	su - alice -c "hearthctl mcp serve ddns" 2>/dev/null)
echo "$mcp_out" | python3 -c '
import json,sys
r={m["id"]:m for m in map(json.loads,sys.stdin) if "id" in m}
names=[t["name"] for t in r[2]["result"]["tools"]]
assert r[1]["result"]["serverInfo"]["name"]=="hearthctl-ddns", r[1]
assert "ddns_create" in names and "ddns_patch" in names and "get" not in names and not any("auth_cloudflare" in n for n in names), names
st=r[3]["result"]; assert not st["isError"], st
assert st["structuredContent"]["object"]["status"]["phase"]=="Ready", st["structuredContent"]
print(len(names))' >/tmp/mcp_tools && ok "ddns MCP server: $(cat /tmp/mcp_tools) tools, no secrets/core tools, ddns_status Ready" || fail "MCP session: $mcp_out"

log "uninstall"
u_out=$(hearthctl uninstall --purge --json 2>&1) && ok "uninstall --purge" || fail "uninstall: $u_out"
systemctl is-active -q hearthctl && fail "service still active" || ok "service gone"
test -e /usr/local/bin/hearthctl && fail "binary still present" || ok "binary removed"

log "install without systemd-creds (key file fallback)"
mv /usr/bin/systemd-creds /usr/bin/systemd-creds.hidden
rel=$(mktemp -d)
tar -xzf /e2e/releases/v1.0.1/hearthctl_1.0.1_linux_amd64.tar.gz -C "$rel"
# --no-start + auto-update off: the fake GitHub still offers the crashing v1.0.4,
# which must not restart the daemon in the middle of this section.
i_out=$("$rel/hearthctl" install --admin alice --no-start --json 2>&1) && ok "install with systemd-creds missing" || fail "install: $i_out"
write_config false
systemctl enable -q hearthctl-update-recover.service && systemctl enable -q --now hearthctl.service hearthctl-update.path
[ "$(echo "$i_out" | data_key_detail)" = "key file (systemd-creds unavailable)" ] && ok "data-key step: key file (systemd-creds unavailable)" || fail "data-key step: $i_out"
[ "$(stat -c '%U:%G %a' /etc/hearthctl/data.key)" = "hearthctl:hearthctl 400" ] && ok "/etc/hearthctl/data.key hearthctl:hearthctl 0400" || fail "data.key perms: $(stat -c '%U:%G %a' /etc/hearthctl/data.key 2>&1)"
test -e /etc/hearthctl/credstore.encrypted/hearthctl-data-key && fail "sealed key without systemd-creds" || ok "no sealed key"
grep -x 'LoadCredential=hearthctl-data-key:/etc/hearthctl/data.key' /etc/systemd/system/hearthctl.service.d/data-key.conf >/dev/null && ok "drop-in: LoadCredential (key file)" || fail "drop-in: $(cat /etc/systemd/system/hearthctl.service.d/data-key.conf 2>&1)"
as_alice "cat /etc/hearthctl/data.key" >/dev/null 2>&1 && fail "alice can read data.key" || ok "alice cannot read data.key"
wait_for 20 "hearthctl.service active (key file)" systemctl is-active hearthctl
wait_for 20 "socket up (key file)" test -S "$SOCK"
as_alice "printf $TOKEN | hearthctl auth cloudflare --token-stdin --json" | json 'd["via"]' | grep -x daemon >/dev/null && ok "token stored via daemon (key file)" || fail "auth via daemon (key file)"
curl -fs -X POST -d 1.2.3.4 "$FW/_ctl/ip" >/dev/null
wait_for 30 "ddns works with the key file (5.6.7.8 -> 1.2.3.4)" bash -c "[ \"\$(curl -s $FW/_ctl/cf/records | python3 -c 'import json,sys;print([r[\"content\"] for r in json.load(sys.stdin) if r[\"name\"]==\"home.example.com\"][0])')\" = 1.2.3.4 ]"
HEARTHCTL_CLOUDFLARE_API_BASE=$FW/cf/client/v4 hearthctl auth status --json | json 'd["providers"][0]["verified"]' | grep -x True >/dev/null && ok "root auth status reads the key file" || fail "root auth status (key file): $(HEARTHCTL_CLOUDFLARE_API_BASE=$FW/cf/client/v4 hearthctl auth status --json 2>&1)"
rk=$("$rel/hearthctl" auth rotate-key --json 2>&1) || fail "rotate-key (key file): $rk"
[ "$(echo "$rk" | json 'd["keyStorage"]')" = "key file (systemd-creds unavailable)" ] && ok "rotate-key keeps the key file" || fail "rotate-key: $rk"
wait_for 20 "daemon back after rotation (key file)" systemctl is-active hearthctl
wait_for 20 "socket back (key file)" test -S "$SOCK"
curl -fs -X POST -d 5.6.7.8 "$FW/_ctl/ip" >/dev/null
as_alice "hearthctl reconcile ctl/ddns --wait 30s" >/dev/null || true
[ "$(cf_record)" = 5.6.7.8 ] && ok "ddns still works after rotate-key (key file)" || fail "record is $(cf_record)"
no_token_on_disk
mv /usr/bin/systemd-creds.hidden /usr/bin/systemd-creds
i_out=$(hearthctl install --admin alice --json 2>&1) || fail "re-install with systemd-creds: $i_out"
echo "$i_out" | data_key_detail | grep -E '^sealed with systemd-creds \((tpm2|host)\); replaced the key file$' >/dev/null && ok "re-install seals the existing key once systemd-creds is back" || fail "data-key: $i_out"
test -e /etc/hearthctl/data.key && fail "data.key kept after sealing" || ok "  data.key removed"
wait_for 20 "socket back after sealing" test -S "$SOCK"
as_alice "hearthctl status --wait-ready 30s" >/dev/null && ok "  daemon reads the same key, now sealed (Ready)" || fail "not ready after sealing: $(hearthctl describe ctl ddns 2>&1 | tail -5)"
u_out=$(hearthctl uninstall --json 2>&1) && ok "plain uninstall" || fail "uninstall: $u_out"
test -e /etc/hearthctl/credstore.encrypted/hearthctl-data-key && test -e /var/lib/hearthctl/credentials/cloudflare-token.enc && ok "  kept the data key and the encrypted token" || fail "uninstall removed the key or secrets"
test -e /etc/systemd/system/hearthctl.service.d/data-key.conf && fail "drop-in left behind" || ok "  data-key drop-in removed"
u_out=$("$rel/hearthctl" uninstall --purge --json 2>&1) && ok "uninstall --purge" || fail "uninstall --purge: $u_out"
test -e /etc/hearthctl && fail "/etc/hearthctl (credstore, key) left after --purge" || ok "  credstore and key removed by --purge"
rm -rf "$rel"

log "install with mise (alice, no sudo) + system setup"
if [ -x /e2e/mise ]; then
	install -m 0755 /e2e/mise /usr/local/bin/mise
	as_alice "MISE_YES=1 mise use -g 'github:cristiansteib/hearthctl[api_url=$FW/gh]@1.0.3'" >/dev/null 2>&1 && ok "mise use -g github:cristiansteib/hearthctl" || fail "mise install: $(as_alice "MISE_YES=1 mise use -g 'github:cristiansteib/hearthctl[api_url=$FW/gh]@1.0.3'" 2>&1 | tail -3)"
	mbin=$(as_alice "mise which hearthctl")
	as_alice "mise exec -- hearthctl version --json" | json 'd["version"]' | grep -x v1.0.3 >/dev/null && ok "alice's mise copy is the pinned v1.0.3" || fail "mise version"
	"$mbin" install --admin alice --json >/dev/null && ok "sudo \$(mise which hearthctl) install" || fail "install from mise copy"
	wait_for 20 "service active from mise-installed binary" systemctl is-active hearthctl
	rc=0; "$mbin" self-update --yes >/dev/null 2>&1 || rc=$?
	[ "$rc" = 2 ] && ok "self-update from the mise copy refused (use mise upgrade)" || fail "self-update from mise copy exited $rc"
	u_out=$(hearthctl uninstall --purge --json 2>&1) && ok "uninstall again" || fail "uninstall after mise: $u_out"
else
	echo "  (mise not available on the host; skipped)"
fi

printf '\n\033[32mE2E PASSED: %d checks\033[0m\n' "$PASS"

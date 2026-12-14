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
as_alice() { su - alice -c "export HEARTHCTL_CLOUDFLARE_API_BASE=$FW/cf/client/v4 HEARTHCTL_UPDATE_API_BASE=$FW/gh HEARTHCTL_RELEASE_BASE=$FW/releases/download; $*"; }
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print($1)"; }
health_version() { curl -s --unix-socket "$SOCK" http://x/v1/health | json 'd["version"]'; }
cf_record() { curl -s "$FW/_ctl/cf/records" | json "[r['content'] for r in d if r['name']=='home.example.com' and r['type']=='A'][0]"; }
daemon_pid() { systemctl show -p MainPID --value hearthctl; }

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
EOF
done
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
as_alice "printf e2e-token | hearthctl auth cloudflare --token-stdin --json" | json 'd["via"]' | grep -x daemon >/dev/null && ok "token stored via daemon (verified against fake CF)" || fail "auth via daemon"
[ "$(stat -c '%U %a' /var/lib/hearthctl/credentials/cloudflare-token)" = "hearthctl 600" ] && ok "token file hearthctl 0600" || fail "token file perms"
as_alice "printf bad | hearthctl auth cloudflare --token-stdin --json" >/dev/null 2>&1 && fail "invalid token accepted" || ok "invalid token refused"

# alice edits the group-writable config directly (sources -> fakeworld IP echo).
as_alice "cat > /etc/hearthctl/config.yaml" <<EOF
apiVersion: hearthctl/v1
daemon:
  logLevel: debug
controllers:
  selfupdate:
    enabled: true
    spec:
      interval: 24h
      auto: true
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

log "self-healing"
pid=$(daemon_pid)
kill -9 "$pid"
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
wait_for 90 "updater finished its stability window (result: success)" bash -c "! systemctl is-active -q hearthctl-update.service && python3 -c 'import json;assert json.load(open(\"/var/lib/hearthctl-update/result.json\"))[\"success\"]'"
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
grep -x v1.0.4 /var/lib/hearthctl-update/bad-versions >/dev/null && ok "v1.0.4 recorded in bad-versions (auto-update will skip it)" || fail "bad-versions: $(cat /var/lib/hearthctl-update/bad-versions 2>&1)"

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

#!/usr/bin/env bash
# End-to-end test: a disposable Debian container running real systemd plays the
# role of the Raspberry Pi. Everything external (GitHub releases API, release
# downloads, Cloudflare API, public-IP echo services) is served by the hermetic
# `fakeworld` server on the container's loopback, so the test never touches the
# real Cloudflare account or GitHub.
#
# Releases are built and signed with a throwaway ed25519 key compiled into the
# test binaries; the real release key is never used.
#
# Usage: test/e2e/run.sh            (KEEP=1 keeps the container for debugging)
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
cd "$ROOT"
GO=${GO:-$(command -v go || echo /usr/local/go/bin/go)}
IMAGE=hearthctl-e2e-host
NAME=hearthctl-e2e
W=$(mktemp -d)
trap '[ "${KEEP:-0}" = 1 ] || docker rm -f "$NAME" >/dev/null 2>&1; rm -rf "$W"' EXIT

log() { printf '\n\033[1m== %s\033[0m\n' "$*"; }

log "test signing key"
PUB=$("$GO" run ./scripts/sign -genkey -out "$W/test.key")
KEY=$(cat "$W/test.key")
# testhooks.enabled=1 makes the binaries honour the hidden HEARTHCTL_*_BASE and
# HEARTHCTL_UPDATE_STABILITY overrides (release builds ignore them).
LD="-X github.com/cristiansteib/hearthctl/internal/update.publicKeyB64=$PUB -X github.com/cristiansteib/hearthctl/internal/testhooks.enabled=1"

release() { # release <version> [extra ldflags] -> $W/releases/<version>/ (signed with the test key)
	make -s release VERSION="$1" EXTRA_LDFLAGS="$LD ${2:-}" >/dev/null
	HEARTHCTL_SIGNING_KEY=$KEY "$GO" run ./scripts/sign -key-env HEARTHCTL_SIGNING_KEY dist/checksums.txt
	mkdir -p "$W/releases/$1" && cp dist/* "$W/releases/$1/"
}

log "build releases v1.0.0, v1.0.1 (good), v1.0.2 (tampered archive), v1.0.3 (wrong signing key), v1.0.4 (daemon crashes)"
release v1.0.0
release v1.0.1
release v1.0.2
printf 'x' >>"$W/releases/v1.0.2/hearthctl_1.0.2_linux_amd64.tar.gz" # breaks sha256
release v1.0.3
"$GO" run ./scripts/sign -genkey -out "$W/other.key" >/dev/null
HEARTHCTL_SIGNING_KEY=$(cat "$W/other.key") "$GO" run ./scripts/sign -key-env HEARTHCTL_SIGNING_KEY "$W/releases/v1.0.3/checksums.txt"
release v1.0.4 "-X github.com/cristiansteib/hearthctl/internal/cli.e2eCrashDaemon=1" # valid signature, but its daemon dies on start
rm -rf dist

log "build fakeworld + test copy of install.sh (test public key)"
CGO_ENABLED=0 "$GO" build -o "$W/fakeworld" ./test/e2e/fakeworld
sed "s|^HEARTHCTL_PUBKEY_B64=.*|HEARTHCTL_PUBKEY_B64=\"$PUB\"|" scripts/install.sh >"$W/install.sh"
cp test/e2e/scenario.sh "$W/"
# mise front-end test uses the host's mise binary when available (skipped otherwise).
if command -v mise >/dev/null; then cp "$(readlink -f "$(command -v mise)")" "$W/mise"; fi
chmod -R a+rX "$W"

log "boot systemd container"
docker build -q -t "$IMAGE" test/e2e >/dev/null
docker rm -f "$NAME" >/dev/null 2>&1 || true
docker run -d --name "$NAME" --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock \
	-v "$W:/e2e:ro" "$IMAGE" >/dev/null
for _ in $(seq 1 30); do
	s=$(docker exec "$NAME" systemctl is-system-running 2>/dev/null || true)
	case "$s" in running | degraded) break ;; esac
	sleep 1
done
echo "systemd: $s"
# Docker leaves / with private mount propagation; systemd on a real host boots with
# it shared. systemd mounts each service's $CREDENTIALS_DIRECTORY (LoadCredential*=)
# from a helper namespace, which only reaches the service when propagation is shared.
docker exec "$NAME" mount --make-rshared /

docker exec "$NAME" bash /e2e/scenario.sh

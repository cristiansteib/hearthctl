#!/bin/sh
# hearthctl installer: a thin front-end for `hearthctl install`.
#
# It downloads the release archive for this architecture, verifies the sha256
# checksum and the ed25519 signature of checksums.txt, extracts the binary to a
# temporary directory and runs `hearthctl install` from there. All real setup
# (user, directories, units) is done by that command, not by this script.
#
# Usage: install.sh [--version vX.Y.Z] [--admin USER]... [--no-start]
#        install.sh --uninstall [--purge]
#
#   --version V    install release tag V instead of the latest
#   --admin USER   add USER to the hearthctl group (repeatable; default $SUDO_USER)
#   --no-start     lay down files and units but do not enable/start the services
#   --uninstall    run `hearthctl uninstall` from the installed binary
#   --purge        with --uninstall: also remove config, credentials, state, user
#
# Environment (for tests and mirrors):
#   HEARTHCTL_RELEASE_BASE  download base (default: GitHub releases/download)
#   HEARTHCTL_API_BASE      API base for resolving the latest tag (default: https://api.github.com)
#
# Must run as root (e.g. `curl -fsSL <url> | sudo sh`). POSIX sh.
set -eu

REPO="cristiansteib/hearthctl"

# Release signing public key: the raw 32-byte ed25519 key, base64 encoded.
# Keep in sync with publicKeyB64 in internal/update/pubkey.go.
HEARTHCTL_PUBKEY_B64="5rv20NORJGR9unm81pVjBpvulfFASPzc8riT6DKRFJU="

RELEASE_BASE="${HEARTHCTL_RELEASE_BASE:-https://github.com/$REPO/releases/download}"
API_BASE="${HEARTHCTL_API_BASE:-${HEARTHCTL_UPDATE_API_BASE:-https://api.github.com}}"
INSTALLED_BIN="${HEARTHCTL_INSTALLED_BIN:-/usr/local/bin/hearthctl}"

usage() {
	cat <<'EOF'
Usage: install.sh [--version vX.Y.Z] [--admin USER]... [--no-start]
       install.sh --uninstall [--purge]

  --version vX.Y.Z   install this release tag (default: latest)
  --admin USER       add USER to the hearthctl group so they can use hearthctl
                     without sudo (repeatable; default: $SUDO_USER)
  --no-start         write files and units, but do not enable or start services
  --uninstall        remove the service, units and binary (needs the installed binary)
  --purge            with --uninstall: also remove config, credentials, state and the user
EOF
}

die() {
	echo "install.sh: $*" >&2
	exit 1
}

warn() {
	echo "install.sh: warning: $*" >&2
}

have() {
	command -v "$1" >/dev/null 2>&1
}

# fetch URL DEST
fetch() {
	if have curl; then
		curl -fsSL --proto '=https,http' --retry 2 -o "$2" "$1" || return 1
	elif have wget; then
		wget -q -O "$2" "$1" || return 1
	else
		die "need curl or wget to download the release"
	fi
}

detect_arch() {
	case "$(uname -m)" in
		x86_64 | amd64) echo amd64 ;;
		aarch64 | arm64) echo arm64 ;;
		armv7l | armv7) echo armv7 ;;
		armv6l | armv6) echo armv6 ;;
		*) die "unsupported architecture: $(uname -m)" ;;
	esac
}

# latest_tag: print the tag of the latest release via the GitHub API.
latest_tag() {
	body="$TMP/latest.json"
	fetch "$API_BASE/repos/$REPO/releases/latest" "$body" || die "cannot query the latest release (try --version vX.Y.Z)"
	tag="$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$body" | head -n 1)"
	[ -n "$tag" ] || die "no tag_name in the latest release response (try --version vX.Y.Z)"
	echo "$tag"
}

sha256_of() {
	if have sha256sum; then
		sha256sum "$1" | awk '{ print $1 }'
	elif have shasum; then
		shasum -a 256 "$1" | awk '{ print $1 }'
	else
		die "need sha256sum or shasum to verify the download"
	fi
}

# verify_signature DIR: check DIR/checksums.txt against DIR/checksums.txt.sig
# with the embedded ed25519 public key. Hard failure on a bad signature; a
# warning (checksum-only) when this openssl cannot verify ed25519.
verify_signature() {
	dir="$1"
	if ! have openssl || ! openssl pkeyutl -help 2>&1 | grep -q rawin; then
		warn "openssl with ed25519 support (>= 1.1.1) not found; skipping signature check (sha256 only)"
		return 0
	fi
	# SubjectPublicKeyInfo DER for ed25519 = fixed 12-byte prefix + raw key.
	{
		printf '%s\n' '-----BEGIN PUBLIC KEY-----'
		{
			printf '\060\052\060\005\006\003\053\145\160\003\041\000'
			printf '%s' "$HEARTHCTL_PUBKEY_B64" | openssl base64 -d -A
		} | openssl base64
		printf '%s\n' '-----END PUBLIC KEY-----'
	} >"$dir/pub.pem"
	openssl base64 -d -A -in "$dir/checksums.txt.sig" -out "$dir/checksums.txt.sig.bin" 2>/dev/null ||
		die "checksums.txt.sig is not valid base64"
	if ! openssl pkeyutl -verify -pubin -inkey "$dir/pub.pem" -rawin \
		-in "$dir/checksums.txt" -sigfile "$dir/checksums.txt.sig.bin" >/dev/null 2>&1; then
		die "signature verification FAILED: checksums.txt is not signed by the hearthctl release key; refusing to install"
	fi
	echo "Signature OK"
}

VERSION=""
ADMINS=""
NO_START=0
UNINSTALL=0
PURGE=0

while [ $# -gt 0 ]; do
	case "$1" in
		--version)
			[ $# -ge 2 ] || die "--version needs a value"
			VERSION="$2"
			shift 2
			;;
		--version=*)
			VERSION="${1#--version=}"
			shift
			;;
		--admin)
			[ $# -ge 2 ] || die "--admin needs a user name"
			ADMINS="$ADMINS $2"
			shift 2
			;;
		--admin=*)
			ADMINS="$ADMINS ${1#--admin=}"
			shift
			;;
		--no-start)
			NO_START=1
			shift
			;;
		--uninstall)
			UNINSTALL=1
			shift
			;;
		--purge)
			PURGE=1
			shift
			;;
		-h | --help)
			usage
			exit 0
			;;
		*)
			usage >&2
			die "unknown argument: $1"
			;;
	esac
done

# Admin names end up in a word-split list, so keep them to safe characters.
for a in $ADMINS; do
	case "$a" in
		*[!a-zA-Z0-9._-]* | -*) die "invalid --admin user name: $a" ;;
	esac
done
[ "$PURGE" -eq 0 ] || [ "$UNINSTALL" -eq 1 ] || die "--purge only makes sense with --uninstall"
if [ "$UNINSTALL" -eq 1 ] && { [ -n "$VERSION" ] || [ -n "$ADMINS" ] || [ "$NO_START" -eq 1 ]; }; then
	die "--uninstall cannot be combined with --version, --admin or --no-start"
fi

[ "$(uname -s)" = "Linux" ] || die "only Linux is supported"
if [ "${HEARTHCTL_SKIP_ROOT_CHECK:-0}" != 1 ] && [ "$(id -u)" -ne 0 ]; then
	die "must run as root, e.g. curl -fsSL https://raw.githubusercontent.com/$REPO/main/scripts/install.sh | sudo sh"
fi

if [ "$UNINSTALL" -eq 1 ]; then
	[ -x "$INSTALLED_BIN" ] || die "$INSTALLED_BIN not found: nothing to uninstall (or remove the files by hand)"
	if [ "$PURGE" -eq 1 ]; then
		exec "$INSTALLED_BIN" uninstall --purge
	fi
	exec "$INSTALLED_BIN" uninstall
fi

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

ARCH="$(detect_arch)"
if [ -z "$VERSION" ]; then
	VERSION="$(latest_tag)"
fi
case "$VERSION" in
	v[0-9]*) ;;
	[0-9]*) VERSION="v$VERSION" ;;
	*) die "invalid version: $VERSION (want vX.Y.Z)" ;;
esac
ASSET="hearthctl_${VERSION#v}_linux_${ARCH}.tar.gz"
BASE="$RELEASE_BASE/$VERSION"

echo "Downloading hearthctl $VERSION ($ARCH)"
fetch "$BASE/checksums.txt" "$TMP/checksums.txt" || die "cannot download $BASE/checksums.txt"
fetch "$BASE/checksums.txt.sig" "$TMP/checksums.txt.sig" || die "cannot download $BASE/checksums.txt.sig"
fetch "$BASE/$ASSET" "$TMP/$ASSET" || die "cannot download $BASE/$ASSET"

verify_signature "$TMP"

# checksums.txt lines are "<hex>  <name>" (or "<hex> *<name>").
EXPECTED="$(awk -v f="$ASSET" '{ n = $2; sub(/^\*/, "", n); if (n == f) print $1 }' "$TMP/checksums.txt")"
COUNT="$(printf '%s\n' "$EXPECTED" | awk 'NF' | wc -l | tr -d ' ')"
[ "$COUNT" -eq 1 ] || die "expected exactly one checksum for $ASSET in checksums.txt, found $COUNT"
ACTUAL="$(sha256_of "$TMP/$ASSET")"
[ "$ACTUAL" = "$EXPECTED" ] || die "checksum mismatch for $ASSET (expected $EXPECTED, got $ACTUAL); refusing to install"
echo "Checksum OK"

mkdir "$TMP/x"
if ! tar -xzf "$TMP/$ASSET" -C "$TMP/x" hearthctl 2>/dev/null; then
	tar -xzf "$TMP/$ASSET" -C "$TMP/x" ./hearthctl 2>/dev/null || die "$ASSET does not contain a hearthctl binary"
fi
chmod 0755 "$TMP/x/hearthctl"

# Pass the options through. Not exec'd, so the temporary directory is removed.
set --
for a in $ADMINS; do
	set -- "$@" --admin "$a"
done
[ "$NO_START" -eq 0 ] || set -- "$@" --no-start

rc=0
"$TMP/x/hearthctl" install "$@" </dev/null || rc=$?
exit "$rc"

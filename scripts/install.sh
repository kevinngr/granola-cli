#!/bin/sh
# Installs the granola CLI from a GitHub release:
#
#   curl -fsSL https://raw.githubusercontent.com/kevinngr/granola-cli/main/scripts/install.sh | sh
#
# It downloads the binary for this machine, checks it against the release's
# checksums, and puts it in ~/.local/bin.
#
#   GRANOLA_VERSION   release tag to install, e.g. v0.1.0 (default: latest)
#   GRANOLA_BIN_DIR   where to put the binary (default: ~/.local/bin)
#   GRANOLA_DIST_DIR  install from a local directory of release files instead
#                     of downloading (used to test a build before releasing)
#   GRANOLA_AUTO_SYNC on or off: answers the auto sync question, so it is not
#                     asked (see the end of this script)
set -eu

REPO="kevinngr/granola-cli"
BIN_DIR="${GRANOLA_BIN_DIR:-$HOME/.local/bin}"
VERSION="${GRANOLA_VERSION:-}"

fail() {
	echo "install: $*" >&2
	exit 1
}

case "${GRANOLA_AUTO_SYNC:-}" in
"" | on | off) ;;
*) fail "GRANOLA_AUTO_SYNC is on or off, not \"$GRANOLA_AUTO_SYNC\"." ;;
esac

case "$(uname -s)" in
Darwin) os=darwin ;;
Linux) os=linux ;;
*) fail "unsupported system $(uname -s). On Windows use scripts/install.ps1." ;;
esac
case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
arm64 | aarch64) arch=arm64 ;;
*) fail "unsupported processor $(uname -m)." ;;
esac
asset="granola-$os-$arch"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

download_with_curl() {
	command -v curl >/dev/null 2>&1 || return 1
	if [ -n "$VERSION" ]; then
		base="https://github.com/$REPO/releases/download/$VERSION"
	else
		base="https://github.com/$REPO/releases/latest/download"
	fi
	for file in "$asset" checksums.txt; do
		curl -fsL "$base/$file" -o "$tmp/$file" || return 1
	done
}

# The GitHub CLI is the fallback: it also reaches a fork or mirror that is
# not public, with the account it is signed in to.
download_with_gh() {
	command -v gh >/dev/null 2>&1 && gh auth status --hostname github.com >/dev/null 2>&1 || return 1
	# With no tag, gh downloads from the latest release.
	# shellcheck disable=SC2086
	gh release download $VERSION --repo "$REPO" --pattern "$asset" --pattern checksums.txt --dir "$tmp" --clobber >/dev/null 2>&1
}

if [ -n "${GRANOLA_DIST_DIR:-}" ]; then
	cp "$GRANOLA_DIST_DIR/$asset" "$GRANOLA_DIST_DIR/checksums.txt" "$tmp/" ||
		fail "$GRANOLA_DIST_DIR does not contain $asset and checksums.txt."
elif download_with_curl; then
	:
elif download_with_gh; then
	:
else
	fail "could not download $asset and checksums.txt. Check your connection, and that the release exists: https://github.com/$REPO/releases"
fi

# Verify the binary against the release checksums before installing it.
expected="$(awk -v name="$asset" '$2 == name || $2 == "*" name { print $1 }' "$tmp/checksums.txt")"
[ -n "$expected" ] || fail "checksums.txt has no entry for $asset."
if command -v sha256sum >/dev/null 2>&1; then
	actual="$(sha256sum "$tmp/$asset" | awk '{ print $1 }')"
elif command -v shasum >/dev/null 2>&1; then
	actual="$(shasum -a 256 "$tmp/$asset" | awk '{ print $1 }')"
else
	fail "need sha256sum or shasum to verify the download."
fi
[ "$expected" = "$actual" ] || fail "checksum mismatch for $asset: the download is corrupt or was tampered with."

mkdir -p "$BIN_DIR"
chmod +x "$tmp/$asset"
# Stage inside the target directory, under a name of this run's own, so a
# running granola is replaced in one step and two installs cannot collide.
staged="$(mktemp "$BIN_DIR/.granola.XXXXXX")" || fail "cannot write to $BIN_DIR."
trap 'rm -rf "$tmp" "$staged"' EXIT
mv "$tmp/$asset" "$staged"
mv "$staged" "$BIN_DIR/granola"

echo "Installed $("$BIN_DIR/granola" version) to $BIN_DIR/granola"
case ":$PATH:" in
*":$BIN_DIR:"*) ;;
*) echo "Add it to your PATH: export PATH=\"$BIN_DIR:\$PATH\"" ;;
esac

# granola setup stores the answer to one question: whether to turn on auto
# sync, which makes granola meetings and granola search check Granola for new
# meetings before they answer. It asks only a person at a terminal, and only
# until they have answered once. Under `curl | sh` stdin is a pipe that holds
# this script, so the terminal is opened by name, and only when the output
# goes to one too. Any other stdin that is not a terminal, such as /dev/null,
# means nobody is there to answer, and setup does not ask. GRANOLA_AUTO_SYNC
# answers in the person's place. A release from before auto sync has no setup
# command.
if "$BIN_DIR/granola" commands 2>/dev/null | grep -q '"setup"'; then
	if [ -t 0 ]; then
		"$BIN_DIR/granola" setup
	elif [ -p /dev/stdin ] && [ -t 1 ] && (exec </dev/tty) 2>/dev/null; then
		"$BIN_DIR/granola" setup </dev/tty
	else
		"$BIN_DIR/granola" setup </dev/null
	fi
elif [ -n "${GRANOLA_AUTO_SYNC:-}" ]; then
	echo "This release has no auto sync, so GRANOLA_AUTO_SYNC was ignored."
fi
echo "Next: granola auth login"

#!/usr/bin/env bash
# Checks a plugin's packages before they are published: publishes them, and a keyring, with publish.sh and a key made
# for the check, to a repository of their own, and installs the plugin from it in each suite of
# plugins/<plugin>/deb/suites (test.sh):
#
#   deb/check.sh <plugin> <deb-dir> [<my>]
#
# With <my>, the my command of the version of mycroblog/my that buf.gen.yaml pins, test.sh runs the contract tests
# through the unit too. The containers run the host's architecture: the packages of the others are published, not
# installed.
set -euo pipefail

if [ $# -lt 2 ] || [ $# -gt 3 ]; then
	echo "usage: $0 <plugin> <deb-dir> [<my>]" >&2
	exit 2
fi
plugin=$1 debs=$2 my=${3:-}
root=$(cd "$(dirname "$0")/.." && pwd)

tmp=$(mktemp -d)
trap 'gpgconf --homedir "$tmp/gnupg" --kill all 2> /dev/null || true; rm -rf "$tmp"' EXIT
export GNUPGHOME="$tmp/gnupg"
mkdir -m 0700 "$GNUPGHOME"
# Made an hour ago: sqv (trixie) rejects a signature made in the second its key was, which it may see bound after it.
gpg --batch --quiet --faked-system-time "$(date -u -d '1 hour ago' +%Y%m%dT%H%M%S)" --passphrase '' \
	--quick-gen-key "mycroblog plugins (check)" ed25519 sign never
unset APT_SIGNING_KEY_PASSPHRASE
gpg --batch --armor --export > "$tmp/keys.asc"
export APT_PUBLIC_KEYS_FILE="$tmp/keys.asc"

mkdir "$tmp/debs"
cp "$debs"/*.deb "$tmp/debs/"
"$root/deb/keyring.sh" "$tmp/debs" "$tmp/keys.asc" > /dev/null
"$root/deb/publish.sh" "$plugin" "$tmp/debs" "$tmp/repo"
while read -r suite; do
	echo "=== $plugin in $suite"
	"$root/deb/test.sh" "$tmp/repo" "$suite" "$plugin" ${my:+"$my"}
done < <(grep -v '^#' "$root/plugins/$plugin/deb/suites")

#!/usr/bin/env bash
# Builds mycroblog-archive-keyring, the package of the keys of the apt repository (deb/keyring/nfpm.yaml):
#
#   deb/keyring.sh <out-dir> [<keys>]
#
# <keys> is the ASCII armor of the public keys, deb/keyring/mycroblog-archive-keyring.asc by default (deb/check.sh
# gives the key of its check). The times of the files are those of the last commit of deb/keyring: the package of a
# version is the same file whichever release publishes it.
set -euo pipefail

if [ $# -lt 1 ] || [ $# -gt 2 ]; then
	echo "usage: $0 <out-dir> [<keys>]" >&2
	exit 2
fi
root=$(cd "$(dirname "$0")/.." && pwd)
out=$1 keys=${2:-$root/deb/keyring/mycroblog-archive-keyring.asc}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
GOWORK=off go build -C "$root/tools" -o "$tmp/nfpm" github.com/goreleaser/nfpm/v2/cmd/nfpm

mkdir -p "$out" "$tmp/tree"
out=$(cd "$out" && pwd)
cp "$keys" "$tmp/tree/keyring.asc"
cp "$root/LICENSE" "$tmp/tree/"
SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH:-$(git -C "$root" log -1 --format=%ct -- deb/keyring)}"
# Uncommitted, the keyring has no commit yet: the last one's time will do.
export SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH:-$(git -C "$root" log -1 --format=%ct)}"
cd "$tmp/tree"
DEB_MAINTAINER="$("$root/deb/maintainer.sh")" \
	"$tmp/nfpm" package --packager deb --config "$root/deb/keyring/nfpm.yaml" --target "$out"

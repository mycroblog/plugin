#!/usr/bin/env bash
# Builds mycroblog-archive-keyring, the package of the keys of the apt repository (deb/keyring/nfpm.yaml):
#
#   deb/keyring.sh <out-dir> [<keys>]
#
# <keys> is the ASCII armor of the public keys, deb/keyring/mycroblog-archive-keyring.asc by default (deb/check.sh
# gives the key of its check). The times of the files are the date of the version, YYYY.M.D[.N]: the package of a
# version is the same file whichever release publishes it, as the repository requires. (Not the time of a commit: a
# release checks out one commit, of which git then says that it made every file.)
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
version=$(awk '$1 == "version:" { print $2 }' "$root/deb/keyring/nfpm.yaml")
if ! [[ $version =~ ^([0-9]{4})\.([0-9]{1,2})\.([0-9]{1,2})(\.[0-9]+)?$ ]]; then
	echo "$0: the version of deb/keyring/nfpm.yaml, $version, is not YYYY.M.D[.N]" >&2
	exit 1
fi
SOURCE_DATE_EPOCH=$(date -u -d "${BASH_REMATCH[1]}-${BASH_REMATCH[2]}-${BASH_REMATCH[3]}" +%s)
export SOURCE_DATE_EPOCH
cd "$tmp/tree"
DEB_MAINTAINER="$("$root/deb/maintainer.sh")" \
	"$tmp/nfpm" package --packager deb --config "$root/deb/keyring/nfpm.yaml" --target "$out"

#!/usr/bin/env bash
# Builds the Debian package of a plugin, from its binary, with nfpm (tools/go.mod) and plugins/<plugin>/deb/nfpm.yaml:
#
#   deb/build.sh <plugin> <version> <arch> <binary> <out-dir> [<suite>]
#
# <version> is the plugin's (0.3.0, 0.4.0-rc.1: nfpm writes 0.4.0~rc.1, which sorts before 0.4.0). <arch> is Debian's
# (amd64, arm64). A package for one suite only, as one linked against that suite's libraries, names it: its revision is
# then 1~<suite>, so that the packages of the suites have files of their own in the repository's pool.
set -euo pipefail

if [ $# -lt 5 ] || [ $# -gt 6 ]; then
	echo "usage: $0 <plugin> <version> <arch> <binary> <out-dir> [<suite>]" >&2
	exit 2
fi
plugin=$1 version=$2 arch=$3 binary=$4 out=$5 suite=${6:-}

root=$(cd "$(dirname "$0")/.." && pwd)
config="plugins/$plugin/deb/nfpm.yaml"
if [ ! -f "$root/$config" ]; then
	echo "$plugin has no $config" >&2
	exit 1
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
GOWORK=off go build -C "$root/tools" -o "$tmp/nfpm" github.com/goreleaser/nfpm/v2/cmd/nfpm

# nfpm does not expand variables in the paths of contents: the config names the binary bin/<plugin>, in a directory
# that has it beside the repository's files.
mkdir -p "$out" "$tmp/tree/bin"
out=$(cd "$out" && pwd)
cp "$binary" "$tmp/tree/bin/$plugin"
cp "$root/LICENSE" "$tmp/tree/"
ln -s "$root/plugins" "$root/deb" "$tmp/tree/"
# The time of the commit, for the times of the files: the same commit builds the same package.
export SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH:-$(git -C "$root" log -1 --format=%ct)}"
cd "$tmp/tree"
ARCH=$arch VERSION=$version \
	DEB_RELEASE="1${suite:+~$suite}" \
	DEB_MAINTAINER="$("$root/deb/maintainer.sh")" \
	"$tmp/nfpm" package --packager deb --config "$config" --target "$out"

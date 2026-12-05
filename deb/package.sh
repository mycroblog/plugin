#!/usr/bin/env bash
# Builds the Debian packages of a release of a plugin, for the host's architecture:
#
#   deb/package.sh <plugin> <version> <image> <out-dir>
#
# A plugin that links a library of its suite (plugins/<plugin>/deb/Dockerfile) has a package for each suite of its
# deb/suites, of a binary built there after the integration tests pass there. Any other has one, of the binary of
# <image>, its runtime image, for all its suites: the package runs the binary the image runs.
set -euo pipefail

if [ $# -ne 4 ]; then
	echo "usage: $0 <plugin> <version> <image> <out-dir>" >&2
	exit 2
fi
plugin=$1 version=$2 image=$3 out=$4
root=$(cd "$(dirname "$0")/.." && pwd)
arch=$(dpkg --print-architecture)

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

if [ -f "$root/plugins/$plugin/deb/Dockerfile" ]; then
	while read -r suite; do
		base=$(awk -v s="$suite" '$1 == s { print $2 }' "$root/deb/suites")
		echo "--- $plugin for $suite ($base)"
		docker build --quiet -f "$root/plugins/$plugin/deb/Dockerfile" --build-arg BASE="$base" \
			--output "type=local,dest=$tmp/$suite" "$root"
		"$root/deb/build.sh" "$plugin" "$version" "$arch" "$tmp/$suite/$plugin" "$out" "$suite"
	done < <(grep -v '^#' "$root/plugins/$plugin/deb/suites")
else
	container=$(docker create "$image")
	docker cp "$container:/usr/local/bin/$plugin" "$tmp/$plugin"
	docker rm "$container" > /dev/null
	"$root/deb/build.sh" "$plugin" "$version" "$arch" "$tmp/$plugin" "$out"
fi

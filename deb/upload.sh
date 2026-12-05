#!/usr/bin/env bash
# Publishes a plugin's packages to the apt repository, in the bucket of R2 that https://plugins.mycroblog.dev serves:
#
#   deb/upload.sh <plugin> <deb-dir>
#
# <deb-dir> has the packages of the release, and the keyring's (publish.sh). It downloads what the repository publishes
# of every suite, adds the packages to it (publish.sh), and uploads the result in publish.sh's order. Each suite's InRelease is written only if it is still the one downloaded (an
# If-Match of its ETag; If-None-Match for a new suite): a publish of another plugin in between, which the tags of one
# release pull request start together, makes this one start again from the download, so that neither drops the other's
# packages. Publishing a release again adds nothing and changes no package.
#
# BUCKET names the bucket; the AWS CLI's variables (AWS_ENDPOINT_URL, AWS_ACCESS_KEY_ID, ...) reach it. GNUPGHOME and
# APT_SIGNING_KEY_PASSPHRASE are publish.sh's.
set -euo pipefail

if [ $# -ne 2 ]; then
	echo "usage: $0 <plugin> <deb-dir>" >&2
	exit 2
fi
plugin=$1 debs=$2
root=$(cd "$(dirname "$0")/.." && pwd)
: "${BUCKET:?BUCKET names the bucket of the repository}"
prefix=apt
archs=(amd64 arm64)
immutable="public, max-age=31536000, immutable"
mapfile -t suites < <(awk '!/^#/ { print $1 }' "$root/deb/suites")

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# The ETag of the object at key into the variable named by $2, or "" if there is none; fails on another error.
etag_of() {
	local out
	if out=$(aws s3api head-object --bucket "$BUCKET" --key "$1" --query ETag --output text 2> "$tmp/err"); then
		printf -v "$2" '%s' "$out"
	elif grep -qE '\((404|NoSuchKey)\)|Not Found' "$tmp/err"; then
		printf -v "$2" ''
	else
		cat "$tmp/err" >&2
		return 1
	fi
}

for attempt in 1 2 3 4 5; do
	echo "--- attempt $attempt"
	repo="$tmp/repo-$attempt"
	declare -A etags=()

	# What the repository publishes of each suite: its InRelease, at an ETag, and the Packages files it names, by hash,
	# which a later publish never changes.
	for s in "${suites[@]}"; do
		dist="$repo/dists/$s"
		etag_of "$prefix/dists/$s/InRelease" etag
		etags[$s]=$etag
		[ -n "$etag" ] || continue
		mkdir -p "$dist"
		# Should it have changed since the HEAD, the If-Match of the upload fails, and the publish starts again.
		aws s3api get-object --bucket "$BUCKET" --key "$prefix/dists/$s/InRelease" "$dist/InRelease" > /dev/null
		for a in "${archs[@]}"; do
			sha=$(awk -v f="main/binary-$a/Packages" '/^[^ ]/ { in_sha = $1 == "SHA256:" } in_sha && $3 == f { print $1 }' "$dist/InRelease")
			[ -n "$sha" ] || continue # publish.sh fails on it
			mkdir -p "$dist/main/binary-$a"
			aws s3 cp --only-show-errors "s3://$BUCKET/$prefix/dists/$s/main/binary-$a/by-hash/SHA256/$sha" "$dist/main/binary-$a/Packages"
		done
	done

	"$root/deb/publish.sh" "$plugin" "$debs" "$repo"

	# 1. The packages, and the Packages files by hash: neither ever changes once written.
	aws s3 cp --only-show-errors --recursive "$repo/pool" "s3://$BUCKET/$prefix/pool" \
		--cache-control "$immutable" --content-type application/vnd.debian.binary-package
	aws s3 cp --only-show-errors --recursive "$repo/dists" "s3://$BUCKET/$prefix/dists" \
		--cache-control "$immutable" --exclude '*' --include '*/by-hash/*'

	# 2. Each InRelease, if it is still the one downloaded.
	conflict=
	declare -A written=()
	for s in "${suites[@]}"; do
		if [ -n "${etags[$s]}" ]; then cond=(--if-match "${etags[$s]}"); else cond=(--if-none-match '*'); fi
		if written[$s]=$(aws s3api put-object --bucket "$BUCKET" --key "$prefix/dists/$s/InRelease" \
			--body "$repo/dists/$s/InRelease" --cache-control no-cache --content-type text/plain "${cond[@]}" \
			--query ETag --output text 2> "$tmp/err"); then
			continue
		else
			if grep -qE 'PreconditionFailed|\(412\)|ConditionalRequestConflict|\(409\)' "$tmp/err"; then
				echo "$s changed since the download: another publish"
				conflict=1
				break
			fi
			cat "$tmp/err" >&2
			exit 1
		fi
	done
	# A suite written before the conflict has the packages already: the next attempt adds nothing to it.
	if [ -n "$conflict" ]; then
		sleep $((RANDOM % 20 + 5))
		continue
	fi

	# 3. What the clients that read no InRelease, or no by-hash/, ask for; unless a later publish wrote InRelease since,
	# whose files these would replace.
	for s in "${suites[@]}"; do
		etag_of "$prefix/dists/$s/InRelease" etag
		if [ "$etag" != "${written[$s]}" ]; then
			echo "$s changed since the upload: its later publish writes these"
			continue
		fi
		aws s3 cp --only-show-errors --recursive "$repo/dists/$s" "s3://$BUCKET/$prefix/dists/$s" --cache-control no-cache \
			--exclude '*' --include Release --include Release.gpg --include 'main/binary-*/Packages*' --exclude '*/by-hash/*'
	done
	aws s3 cp --only-show-errors "$repo/mycroblog-archive-keyring.asc" "s3://$BUCKET/$prefix/mycroblog-archive-keyring.asc" \
		--cache-control "public, max-age=3600" --content-type application/pgp-keys
	# The page of https://plugins.mycroblog.dev/, which a rule of Cloudflare serves for /.
	aws s3 cp --only-show-errors "$root/deb/site/index.html" "s3://$BUCKET/index.html" \
		--cache-control "public, max-age=300" --content-type "text/html; charset=utf-8"
	echo "published ${suites[*]}"
	exit 0
done
echo "$0: the repository kept changing; run the job again" >&2
exit 1

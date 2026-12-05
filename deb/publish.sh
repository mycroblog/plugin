#!/usr/bin/env bash
# Adds packages to the apt repository, and signs it:
#
#   deb/publish.sh <plugin> <deb-dir> <repo-dir>
#
# <deb-dir> has the packages of a release of the plugin, and mycroblog-archive-keyring (deb/keyring.sh), which every
# release publishes again: once its version is in the repository, the same file adds nothing.
#
# The repository keeps no state but itself: <repo-dir> starts with what the repository publishes of each suite of
# deb/suites, dists/<suite>/InRelease and dists/<suite>/main/binary-<arch>/Packages (none, for a new suite), and
# publish.sh adds a stanza for each package to the Packages files. It first checks that they are those the signed
# InRelease names: a Packages file it did not get whole would drop the packages of the other plugins. After it,
# <repo-dir> has what to upload (deb/upload.sh), in this order:
#
#   1. pool/, with the packages added (only those: the others are already published), and the Packages files under
#      by-hash/SHA256/, which a client that reads a new InRelease asks for, whatever the order or the cache of the rest.
#      Release lists SHA256 alone: apt asks by-hash/ for the strongest hash it lists, and falls back on the names,
#      which a publish writes last;
#   2. dists/<suite>/InRelease of each suite, which is the publish: a client trusts what it names;
#   3. dists/<suite>/{Release,Release.gpg} and the Packages files by their names, for the clients that ask for those;
#
# and mycroblog-archive-keyring.asc, the keys a host fetches before it has the package of them. Every version stays in
# the repository: a plugin speaks the protocol of one version of mycroblog/my, so a host may pin an older one.
#
# A package of the plugin whose revision names a suite (1~trixie: see build.sh) goes to that suite; any other, to each
# suite of plugins/<plugin>/deb/suites; the keyring, to every suite. A package already in a suite, the same file, is
# left as it is, so that publishing a release again changes nothing; another file of the same package, version and
# architecture fails: a published version never changes.
#
# GNUPGHOME has the signing key, alone; APT_SIGNING_KEY_PASSPHRASE, if it has one. The keys the repository is and was
# signed with, which the InRelease files it starts from are checked with, and which must have the signing key, are
# deb/keyring/mycroblog-archive-keyring.asc, or the file APT_PUBLIC_KEYS_FILE names (deb/check.sh's).
set -euo pipefail

if [ $# -ne 3 ]; then
	echo "usage: $0 <plugin> <deb-dir> <repo-dir>" >&2
	exit 2
fi
plugin=$1 debs=$2 repo=$3
root=$(cd "$(dirname "$0")/.." && pwd)
keys=${APT_PUBLIC_KEYS_FILE:-$root/deb/keyring/mycroblog-archive-keyring.asc}
keyring=mycroblog-archive-keyring
archs=(amd64 arm64)

fail() {
	echo "$0: $*" >&2
	exit 1
}

mapfile -t all < <(awk '!/^#/ { print $1 }' "$root/deb/suites")
mapfile -t suites < <(grep -v '^#' "$root/plugins/$plugin/deb/suites")
[ ${#suites[@]} -gt 0 ] || fail "plugins/$plugin/deb/suites lists no suite"
for s in "${suites[@]}"; do
	[[ " ${all[*]} " == *" $s "* ]] || fail "plugins/$plugin/deb/suites: $s is not a suite of deb/suites"
done

shopt -s nullglob
files=("$debs"/*.deb)
[ ${#files[@]} -gt 0 ] || fail "no package in $debs"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# The public keys, in a keyring of their own; the signing key must be one of them, or no client would trust it.
mkdir -m 0700 "$tmp/public"
public=(gpg --batch --quiet --homedir "$tmp/public")
"${public[@]}" --import "$keys" 2> /dev/null || fail "$keys has no key"
signing=$(gpg --batch --list-secret-keys --with-colons | awk -F: '$1 == "fpr" { print $10; exit }')
[ -n "$signing" ] || fail "GNUPGHOME has no signing key"
"${public[@]}" --list-keys "$signing" > /dev/null 2>&1 || fail "the signing key $signing is not in $keys"

# The stanzas to add, per suite and architecture, and the files they name, in $tmp/new: nothing of <repo-dir> changes
# before every check passed.
mkdir -p "$tmp/new" "$tmp/stanzas" "$tmp/packages"
for deb in "${files[@]}"; do
	name=$(dpkg-deb -f "$deb" Package) version=$(dpkg-deb -f "$deb" Version) arch=$(dpkg-deb -f "$deb" Architecture)
	revision=${version##*-}
	case $name in
	"$plugin")
		case $revision in
		*~*)
			to=("${revision#*~}")
			[[ " ${suites[*]} " == *" ${to[0]} "* ]] || fail "$deb is for ${to[0]}, which plugins/$plugin/deb/suites does not list"
			;;
		*) to=("${suites[@]}") ;;
		esac
		;;
	"$keyring") to=("${all[@]}") ;;
	*) fail "$deb is a package of $name, not of $plugin or $keyring" ;;
	esac
	case $arch in
	all) on=("${archs[@]}") ;;
	*)
		[[ " ${archs[*]} " == *" $arch "* ]] || fail "$deb is for $arch, which the repository does not serve"
		on=("$arch")
		;;
	esac
	file="pool/main/${name:0:1}/$name/${name}_${version/*:/}_$arch.deb"
	mkdir -p "$tmp/new/$(dirname "$file")"
	cp "$deb" "$tmp/new/$file"
	stanza=$(cd "$tmp/new" && apt-ftparchive packages "$file")
	for s in "${to[@]}"; do
		for a in "${on[@]}"; do
			printf '%s\n\n' "$stanza" >> "$tmp/stanzas/$s-$a"
		done
	done
done

# Each stanza of a Packages file once, by package, version, and architecture.
merge() {
	awk -v RS= -v ORS='\n\n' '
		{
			pkg = ver = arch = sha = ""
			n = split($0, lines, "\n")
			for (i = 1; i <= n; i++) {
				if (lines[i] ~ /^Package: /) pkg = substr(lines[i], 10)
				else if (lines[i] ~ /^Version: /) ver = substr(lines[i], 10)
				else if (lines[i] ~ /^Architecture: /) arch = substr(lines[i], 15)
				else if (lines[i] ~ /^SHA256: /) sha = substr(lines[i], 9)
			}
			key = pkg " " ver " " arch
			if (key in seen) {
				if (seen[key] != sha) {
					printf "%s is published already, as another file\n", key > "/dev/stderr"
					failed = 1
				}
				next
			}
			seen[key] = sha
			print
		}
		END { exit failed }
	' "$@"
}

# The Packages files are those the repository publishes, or the suite is new.
for s in "${all[@]}"; do
	dist="$repo/dists/$s"
	if [ ! -f "$dist/InRelease" ]; then
		for a in "${archs[@]}"; do
			[ ! -e "$dist/main/binary-$a/Packages" ] || fail "$dist has Packages files but no InRelease"
		done
		continue
	fi
	"${public[@]}" --output "$tmp/Release-$s" --decrypt "$dist/InRelease" 2> /dev/null ||
		fail "$dist/InRelease is not signed with a key of $keys"
	for a in "${archs[@]}"; do
		want=$(awk -v f="main/binary-$a/Packages" '/^[^ ]/ { in_sha = $1 == "SHA256:" } in_sha && $3 == f { print $1 }' "$tmp/Release-$s")
		[ -n "$want" ] || fail "$dist/InRelease names no main/binary-$a/Packages"
		[ -f "$dist/main/binary-$a/Packages" ] || fail "$dist/main/binary-$a/Packages is missing"
		got=$(sha256sum "$dist/main/binary-$a/Packages" | cut -d' ' -f1)
		[ "$got" = "$want" ] || fail "$dist/main/binary-$a/Packages is not the one $dist/InRelease names"
	done
done

# The new Packages files.
for s in "${all[@]}"; do
	for a in "${archs[@]}"; do
		published="$repo/dists/$s/main/binary-$a/Packages"
		[ -f "$published" ] || published=/dev/null
		if [ -f "$tmp/stanzas/$s-$a" ]; then
			merge "$published" "$tmp/stanzas/$s-$a" > "$tmp/packages/$s-$a" || fail "$s $a: a package is published already"
		else
			cp "$published" "$tmp/packages/$s-$a"
		fi
	done
done

# Every check passed: the packages, and the indexes.
mkdir -p "$repo/pool"
cp -r "$tmp/new/pool/." "$repo/pool/"

sign=(gpg --batch --yes --armor --digest-algo SHA512 --local-user "$signing")
if [ -n "${APT_SIGNING_KEY_PASSPHRASE:-}" ]; then
	sign+=(--pinentry-mode loopback --passphrase-fd 0)
fi

for s in "${all[@]}"; do
	dist="$repo/dists/$s"
	for a in "${archs[@]}"; do
		dir="$dist/main/binary-$a"
		mkdir -p "$dir"
		cp "$tmp/packages/$s-$a" "$dir/Packages"
		gzip -9 -n -c "$dir/Packages" > "$dir/Packages.gz"
		xz -9 -c "$dir/Packages" > "$dir/Packages.xz"
		mkdir -p "$dir/by-hash/SHA256"
		for f in Packages Packages.gz Packages.xz; do
			cp "$dir/$f" "$dir/by-hash/SHA256/$(sha256sum "$dir/$f" | cut -d' ' -f1)"
		done
	done

	rm -f "$dist/Release" "$dist/InRelease" "$dist/Release.gpg"
	description=$(awk -v s="$s" '$1 == s { $1 = $2 = ""; sub(/^ +/, ""); print }' "$root/deb/suites")
	(cd "$dist" && apt-ftparchive \
		-o APT::FTPArchive::Release::Origin=mycroblog \
		-o APT::FTPArchive::Release::Label="mycroblog plugins" \
		-o APT::FTPArchive::Release::Suite="$s" \
		-o APT::FTPArchive::Release::Codename="$s" \
		-o APT::FTPArchive::Release::Architectures="${archs[*]}" \
		-o APT::FTPArchive::Release::Components=main \
		-o APT::FTPArchive::Release::Description="The plugins of mycroblog/my, for $description" \
		-o APT::FTPArchive::Release::Acquire-By-Hash=yes \
		-o APT::FTPArchive::Release::MD5=false \
		-o APT::FTPArchive::Release::SHA1=false \
		-o APT::FTPArchive::Release::SHA512=false \
		release .) > "$tmp/Release"
	mv "$tmp/Release" "$dist/Release"
	"${sign[@]}" --clearsign --output "$dist/InRelease" "$dist/Release" <<< "${APT_SIGNING_KEY_PASSPHRASE:-}"
	"${sign[@]}" --detach-sign --output "$dist/Release.gpg" "$dist/Release" <<< "${APT_SIGNING_KEY_PASSPHRASE:-}"
done
"${public[@]}" --armor --export > "$repo/$keyring.asc"

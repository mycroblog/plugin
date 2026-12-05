#!/usr/bin/env bash
# Installs a plugin from an apt repository that deb/publish.sh made, in a container of a suite that boots systemd, as
# a host installs it, and runs it with its unit:
#
#   deb/test.sh <repo-dir> <suite> <plugin> [<my>]
#
# It checks that apt trusts the repository with the keys a host fetches first, finds the package's dependencies in the
# suite, and installs the keyring, which takes the keys over; that the unit verifies, starts, makes its socket for the
# group, and answers the probe kind; with <my>, the my command of the version of mycroblog/my that buf.gen.yaml pins,
# that the contract tests of the kinds of plugin.yaml pass on that socket, but its known failures, so that the
# hardening of the unit spares what the plugin and its commands do; and that a purge stops and removes it all but the
# user. The container is privileged, for systemd.
set -euo pipefail

if [ $# -lt 3 ] || [ $# -gt 4 ]; then
	echo "usage: $0 <repo-dir> <suite> <plugin> [<my>]" >&2
	exit 2
fi
repo=$(cd "$1" && pwd) suite=$2 pkg=$3 my=${4:-}
root=$(cd "$(dirname "$0")/.." && pwd)
image=$(awk -v s="$suite" '$1 == s { print $2 }' "$root/deb/suites")
if [ -z "$image" ]; then
	echo "$suite is not a suite of deb/suites" >&2
	exit 1
fi
# The kinds of plugin.yaml, and the cases it lists as known failures.
kinds=$(awk '/^[a-z_]+:/ { in_kinds = $1 == "kinds:" } in_kinds && $1 == "-" { print $2 }' "$root/plugins/$pkg/plugin.yaml")
known=$(awk '$1 == "-" && $2 == "case:" { print $3 } $1 == "case:" { print $2 }' "$root/plugins/$pkg/plugin.yaml" | tr -d '"')

tag="mycroblog-deb-test:$suite"
docker build -q -t "$tag" - > /dev/null <<EOF
FROM $image
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv curl \
	ca-certificates && rm -rf /var/lib/apt/lists/*
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
EOF

mounts=(-v "$repo:/srv/apt:ro")
if [ -n "$my" ]; then
	mounts+=(-v "$(cd "$(dirname "$my")" && pwd)/$(basename "$my"):/usr/local/bin/my:ro")
fi
name="deb-test-$pkg-$suite-$$"
docker run -d --name "$name" --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock --tmpfs /tmp \
	"${mounts[@]}" "$tag" > /dev/null
trap 'docker rm -f "$name" > /dev/null' EXIT
# systemd must be up before the test: its boot empties /tmp (tmpfiles.d), which apt-key of noble verifies in. Until
# its bus is there, `systemctl is-system-running --wait` fails at once, so wait for the state itself; degraded is up
# too, as a container lacks some of a host's units.
state=
for _ in $(seq 240); do
	state=$(docker exec "$name" systemctl is-system-running 2> /dev/null || true)
	case $state in running | degraded) break ;; esac
	sleep 0.5
done
case $state in
running | degraded) ;;
*)
	echo "systemd did not start in the container: ${state:-no bus}" >&2
	docker logs "$name" >&2
	exit 1
	;;
esac

docker exec -i -e SUITE="$suite" -e pkg="$pkg" -e KINDS="$kinds" -e KNOWN="$known" -e MY="${my:+1}" "$name" bash -s <<'SCRIPT'
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
keys=/usr/share/keyrings/mycroblog-archive-keyring.asc

step() { echo "--- $*"; }

step "install $pkg from the repository, for $SUITE, as the README tells a host to"
cp /srv/apt/mycroblog-archive-keyring.asc "$keys"
echo "deb [signed-by=$keys] file:/srv/apt $SUITE main" > /etc/apt/sources.list.d/mycroblog.list
apt-get update -qq
apt-get install -y -qq "$pkg" > /dev/null
dpkg-query -W "$pkg" mycroblog-archive-keyring

step "the keyring has the keys, and apt still trusts the repository with them"
dpkg -S "$keys"
apt-get update -qq

step "the user and the configuration"
id "$pkg"
[ "$(stat -c '%U:%G %a' "/etc/default/$pkg")" = "root:root 600" ] || { stat "/etc/default/$pkg"; exit 1; }
systemd-analyze verify "/usr/lib/systemd/system/$pkg.service"
[ "$(systemctl is-active "$pkg")" = inactive ] || { echo "$pkg runs before it is enabled"; exit 1; }

step "the unit starts, and the plugin answers the probe on its socket"
systemctl enable --now "$pkg" 2> /dev/null
socket=/run/$pkg/plugin.sock
for _ in $(seq 100); do [ -S "$socket" ] && break; sleep 0.1; done
systemctl is-active "$pkg" > /dev/null || { journalctl -u "$pkg" --no-pager; exit 1; }
[ "$(stat -c '%U:%G %a' "$socket")" = "$pkg:$pkg 660" ] || { stat "$socket"; exit 1; }
res=$(curl -fsS --http2-prior-knowledge --unix-socket "$socket" -H 'Content-Type: application/json' \
	-d '{"number": 42}' http://localhost/my.plugin.probe.v1.ProbeService/Echo)
echo "$res"
grep -q '"OUTCOME_OK"' <<< "$res"

if [ -n "$MY" ]; then
	for kind in $KINDS; do
		step "the contract of $kind, through the unit"
		out=$(my plugin test --kind "$kind" "unix://$socket" 2>&1) || true
		echo "$out" | grep -E '^(PASS|FAIL|SKIP) '
		failed=$(echo "$out" | awk -v k="$kind" '$1 == "FAIL" { sub(/:.*/, "", $2); print k "/" $2 }' | grep -vxF -f <(echo "$KNOWN") || true)
		[ -z "$failed" ] || { echo "fails: $failed"; journalctl -u "$pkg" --no-pager | tail -30; exit 1; }
		echo "$out" | grep -qE '^PASS ' || { echo "$out"; exit 1; }
	done
fi
systemctl is-active "$pkg" > /dev/null || { journalctl -u "$pkg" --no-pager; exit 1; }

step "a purge stops the plugin and removes it, and its configuration"
apt-get purge -y -qq "$pkg" > /dev/null
[ "$(systemctl is-active "$pkg")" != active ]
[ ! -e "/usr/bin/$pkg" ] && [ ! -e "/etc/default/$pkg" ] && [ ! -e "/usr/lib/systemd/system/$pkg.service" ]
[ -z "$(find /etc/systemd/system -name "$pkg.service")" ]
echo ok
SCRIPT

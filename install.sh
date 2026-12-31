#!/bin/sh
# Installs or updates the server without Docker, as a systemd service.
# For Debian 13 or newer (also DietPi): sudo sh install.sh
set -eu

MEDIAMTX_VERSION=1.23.0
NAME=polytron-webstreamer
DATA=/var/lib/$NAME
LIB=/usr/local/lib/$NAME

fail() { echo "install.sh: $*" >&2; exit 1; }
step() { echo "== $*"; }
# Puts a complete file in place at once: a power cut leaves the old or the new one.
put() { install -m "$1" "$2" "$3.new" && sync "$3.new" && mv -f "$3.new" "$3" && sync "$(dirname "$3")"; }

[ "$(id -u)" = 0 ] || fail "run it as root: sudo sh install.sh"
command -v apt-get >/dev/null || fail "this needs Debian or a system based on it; use Docker instead"
[ -d /run/systemd/system ] || fail "this needs systemd; use Docker instead"
cd "$(dirname "$0")"

# SHA-256 of the release files, from checksums.sha256 of the MediaMTX release.
case "$(dpkg --print-architecture)" in
amd64) arch=amd64 sum=cd82c51ba450f2a495a54e3a2780c63cfe06fc2686ef453171b71759f1c30bbc ;;
arm64) arch=arm64 sum=012019f4a4b63f3b6a0fded157ec849b0731e16a650e074ce0111f6769dbb8ef ;;
armhf) arch=armv7 sum=99cae568e3ea2002e3d08b46d0bba3a055007643ad32eab8d91e4d1c697b4e2b ;;
*) fail "no MediaMTX for $(dpkg --print-architecture)" ;;
esac

# Another copy, for example the one in Docker, would hold the ports.
if ! systemctl is-active --quiet $NAME && ss -Hltn 'sport = :8080' | grep -q .; then
	fail "port 8080 is in use; if the server runs in Docker, stop it first: docker compose down"
fi

available() { apt-cache policy "$1" | grep -q 'Candidate: [0-9]'; }

step "Packages"
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
packages="ca-certificates curl ffmpeg linuxptp"
# Only for building. Those that were not here before are removed again at the
# end, so nothing that is not needed stays; KEEP_BUILD_TOOLS=yes keeps them.
tools="golang-go git make gcc g++ cmake nasm libssl-dev"
case "$(cat /sys/class/drm/renderD128/device/vendor 2>/dev/null || true)" in
0x8086)
	# Many Intel chips can only encode with the driver from Debian's "non-free" section.
	if available intel-media-va-driver-non-free; then
		packages="$packages intel-media-va-driver-non-free"
	else
		packages="$packages intel-media-va-driver"
		echo "Intel graphics: add the section non-free to the apt sources and run this again if the server finds no hardware encoder."
	fi ;;
0x1002) packages="$packages mesa-va-drivers" ;;
esac
# shellcheck disable=SC2086 # one word per package
apt-get install -y -qq --no-install-recommends $packages >/dev/null

tmp=$(mktemp -d)
# On the disk, because /tmp may be small memory. Go would keep it for ever elsewhere.
export GOCACHE="$(mktemp -d -p /var/tmp)"
installed() { dpkg-query -W -f '${db:Status-Abbrev} ${Package}\n' | sed -n 's/^ii *//p' | sort; }
installed >"$tmp/before"
finish() {
	code=$?
	trap - EXIT
	installed >"$tmp/after"
	added=$(comm -13 "$tmp/before" "$tmp/after")
	if [ -n "$added" ] && [ "${KEEP_BUILD_TOOLS:-no}" != yes ]; then
		step "Removing the build tools again"
		# shellcheck disable=SC2086 # one word per package
		apt-get purge -y -qq $added >/dev/null || echo "They could not be removed; the server works all the same."
		apt-get clean
	fi
	rm -rf "$tmp" "$GOCACHE"
	exit $code
}
trap finish EXIT
trap 'exit 1' INT TERM HUP
# shellcheck disable=SC2086
apt-get install -y -qq --no-install-recommends $tools >/dev/null

if [ "$(/usr/local/bin/mediamtx --version 2>/dev/null || true)" != "v$MEDIAMTX_VERSION" ]; then
	step "MediaMTX $MEDIAMTX_VERSION"
	curl -fsSL -o "$tmp/mediamtx.tar.gz" \
		"https://github.com/bluenviron/mediamtx/releases/download/v$MEDIAMTX_VERSION/mediamtx_v${MEDIAMTX_VERSION}_linux_$arch.tar.gz"
	echo "$sum  $tmp/mediamtx.tar.gz" | sha256sum -c --quiet || fail "the MediaMTX download is damaged"
	tar xzf "$tmp/mediamtx.tar.gz" -C "$tmp" mediamtx
	put 755 "$tmp/mediamtx" /usr/local/bin/mediamtx
fi

step "Building the server"
CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="-s -w" -o "$tmp/$NAME" . ||
	fail "the build failed; it needs Go 1.24 or newer, this is $(go version)"

# The NDI helper belongs to the server and is built again with it, when the NDI SDK is here.
if [ -x /usr/local/bin/ndi-bridge ]; then
	sdk=${NDI_SDK:-}
	for d in "$HOME/NDI SDK for Linux" "$HOME/ndi-sdk/NDI SDK for Linux"; do
		if [ -z "$sdk" ] && [ -f "$d/include/Processing.NDI.Lib.h" ]; then sdk=$d; fi
	done
	if [ -n "$sdk" ] && command -v gcc >/dev/null; then
		step "NDI helper"
		cp -r tools/ndi-bridge "$tmp/ndi"
		make -s -C "$tmp/ndi" -B ndi-bridge NDI_SDK="$sdk"
		put 755 "$tmp/ndi/ndi-bridge" /usr/local/bin/ndi-bridge
	else
		echo "NDI: the helper stays as it is. To build it again: NDI_SDK=\"/path/to/NDI SDK for Linux\" sh install.sh"
	fi
fi

# The helpers for TR-10 and OMT, with their libraries: a few minutes, so only when something changed.
stamp=$(sh tools/helpers.sh --stamp)
if [ "$(cat $LIB/helpers 2>/dev/null || true)" != "$stamp" ] || [ ! -x /usr/local/bin/tr10-bridge ] || [ ! -x /usr/local/bin/omt-bridge ]; then
	step "Helpers for TR-10 and OMT (this can take some minutes)"
	if sh tools/helpers.sh "$tmp/helpers"; then
		put 755 "$tmp/helpers/tr10-bridge" /usr/local/bin/tr10-bridge
		put 755 "$tmp/helpers/omt-bridge" /usr/local/bin/omt-bridge
		install -d -m 755 $LIB
		echo "$stamp" >$LIB/helpers
	else
		echo "TR-10 and OMT: the helpers could not be built, the server runs without the new ones."
	fi
fi

step "Service"
id polytron >/dev/null 2>&1 ||
	useradd --system --user-group --home-dir $DATA --shell /usr/sbin/nologin polytron
for group in render video; do
	if getent group $group >/dev/null; then usermod -aG $group polytron; fi
done
install -d -m 750 $DATA
chown -R polytron:polytron $DATA
put 755 "$tmp/$NAME" /usr/local/bin/$NAME
put 644 tools/$NAME.service /etc/systemd/system/$NAME.service
# Limits for the system's log, which holds the server's log too.
log=/etc/systemd/journald.conf.d/$NAME.conf
if ! cmp -s tools/journald.conf $log; then
	install -D -m 644 tools/journald.conf $log
	systemctl restart systemd-journald
fi
if ! cmp -s tools/sysctl.conf /etc/sysctl.d/80-$NAME.conf; then
	install -m 644 tools/sysctl.conf /etc/sysctl.d/80-$NAME.conf
	sysctl -q -p /etc/sysctl.d/80-$NAME.conf || true # not allowed in some containers
fi
# The clock of the network for TR-10: a service of its own, which only listens until there is one.
install -D -m 755 tools/ptp/ptp.sh $LIB/ptp.sh
install -m 644 tools/ptp/polytron-ptp.service /etc/systemd/system/polytron-ptp.service
if ! cmp -s tools/ptp/60-polytron-ptp.rules /etc/udev/rules.d/60-polytron-ptp.rules; then
	install -D -m 644 tools/ptp/60-polytron-ptp.rules /etc/udev/rules.d/60-polytron-ptp.rules
	udevadm control --reload 2>/dev/null && udevadm trigger --subsystem-match=ptp 2>/dev/null || true
fi
systemctl daemon-reload
systemctl enable --quiet polytron-ptp
systemctl restart polytron-ptp || echo "PTP: the service polytron-ptp does not start; TR-10 then uses this machine's own clock."
systemctl enable --quiet $NAME
# This waits until the server says that it is ready, after the start-up test of the graphics chip.
systemctl restart $NAME || fail "the server does not start; see: journalctl -u $NAME"
journalctl -u $NAME -o cat --no-pager _SYSTEMD_INVOCATION_ID="$(systemctl show -P InvocationID $NAME)" |
	grep -E 'hardware encoders|GPU chain' || true
if curl -s -m 10 -o /dev/null http://127.0.0.1:8080/; then
	echo "Ready: http://$(hostname -I | cut -d' ' -f1):8080"
else
	echo "Ready, at the address of your own start options."
fi

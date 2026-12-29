#!/bin/sh
# Builds the helpers for TR-10 (tr10-bridge) and OMT (omt-bridge):
#   sh tools/helpers.sh DIR       puts both programs into DIR
#   sh tools/helpers.sh --stamp   tells what they are made of, to skip a build
# Needs git, make, cmake, nasm, a C and a C++ compiler, and for encrypted
# streams the headers of OpenSSL (without them it builds without). The two libraries come
# from GitHub at fixed commits, which Git itself checks.
#   JXS=no                        builds without JPEG XS (patents, see README)
set -eu
SVT_URL=https://github.com/OpenVisualCloud/SVT-JPEG-XS
SVT_COMMIT=0ac6742972e095c71a27a3ba382ab86f10e0c00a # BSD-2-Clause-Patent
VMX_URL=https://github.com/openmediatransport/libvmx
VMX_COMMIT=31724bb96530325a989bc157c8e07538d6f1c4db # MIT

here=$(cd "$(dirname "$0")" && pwd)
arch=$(uname -m)
jxs=${JXS:-yes}
[ "$arch" = x86_64 ] || jxs=no # the library's fast code is for x86 only

if [ "${1:-}" = --stamp ]; then
	cat "$here/helpers.sh" "$here"/tr10-bridge/*.[ch] "$here"/tr10-bridge/Makefile "$here"/omt-bridge/*.c "$here"/omt-bridge/Makefile |
		sha256sum | cut -d' ' -f1 | sed "s/\$/ $arch jxs=$jxs/"
	exit
fi
out=${1:?usage: sh tools/helpers.sh DIR}
mkdir -p "$out"
out=$(cd "$out" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
jobs=$(getconf _NPROCESSORS_ONLN)

fetch() { # url commit directory
	git init -q "$3"
	git -C "$3" fetch -q --depth 1 "$1" "$2"
	git -C "$3" -c advice.detachedHead=false checkout -q FETCH_HEAD
	[ "$(git -C "$3" rev-parse HEAD)" = "$2" ]
}
quiet() { # shows what a program says only when it fails
	"$@" >"$work/log" 2>&1 || { tail -30 "$work/log" >&2; return 1; }
}

cp -r "$here/tr10-bridge" "$here/omt-bridge" "$work/"
set --
if [ "$jxs" = yes ]; then
	fetch $SVT_URL $SVT_COMMIT "$work/svt"
	quiet cmake -S "$work/svt" -B "$work/svt/b" -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF -DBUILD_TESTING=OFF -DBUILD_APPS=OFF
	quiet cmake --build "$work/svt/b" -j "$jobs"
	set -- "SVT=$work/svt"
fi
if echo '#include <openssl/evp.h>' | cc -E - >/dev/null 2>&1; then
	set -- "$@" "PEP=-DHAVE_PEP -lcrypto"
else
	echo "tr10-bridge: without encryption, the headers of OpenSSL are missing" >&2
fi
quiet make -C "$work/tr10-bridge" -B "$@"
quiet make -C "$work/tr10-bridge" test "$@"
fetch $VMX_URL $VMX_COMMIT "$work/vmx"
quiet make -C "$work/omt-bridge" -B -j "$jobs" "VMX=$work/vmx"
cp "$work/tr10-bridge/tr10-bridge" "$work/omt-bridge/omt-bridge" "$out/"

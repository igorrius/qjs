#!/usr/bin/env bash
# Builds qjs.wasm from the QuickJS-NG submodule and the C glue in qjswasm/.
#
# The toolchain is pinned and checked by SHA-256, and the build is
# reproducible: the same sources give the same bytes on any machine and in
# any directory, so CI can check that the committed qjs.wasm is exactly
# what these sources build.
#
# Usage: scripts/build-wasm.sh [output]   (default: qjs.wasm)
# Needs: bash, curl, tar, cmake, make. Linux x86_64.
set -euo pipefail

WASI_SDK_VERSION=35
WASI_SDK_SHA256=92848e3c1e3ba924d88489232ab916af7e7ff143ae9dd5f0e437ee0ba4e88d72
BINARYEN_VERSION=133
BINARYEN_SHA256=2dc9c7813f5375db93d96ead4b78222fcc3e2677bbb832297af4797782a37489

root="$(cd -- "$(dirname -- "$0")/.." && pwd -P)"
out="$(realpath -m "${1:-$root/qjs.wasm}")"
tools="${QJS_TOOLS_DIR:-$root/.tools}"

fetch() { # url sha256 dir
	local url=$1 sum=$2 dir=$3
	[ -d "$dir" ] && return
	mkdir -p "$tools"
	local tgz="$tools/$(basename "$url")"
	curl -fsSL -o "$tgz" "$url"
	echo "$sum  $tgz" | sha256sum -c --quiet -
	mkdir -p "$dir.tmp"
	tar -xzf "$tgz" -C "$dir.tmp" --strip-components=1
	mv "$dir.tmp" "$dir"
	rm -f "$tgz"
}

wasi="$tools/wasi-sdk-$WASI_SDK_VERSION"
binaryen="$tools/binaryen-$BINARYEN_VERSION"
fetch "https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-$WASI_SDK_VERSION/wasi-sdk-$WASI_SDK_VERSION.0-x86_64-linux.tar.gz" "$WASI_SDK_SHA256" "$wasi"
fetch "https://github.com/WebAssembly/binaryen/releases/download/version_$BINARYEN_VERSION/binaryen-version_$BINARYEN_VERSION-x86_64-linux.tar.gz" "$BINARYEN_SHA256" "$binaryen"

src="$root/qjswasm/quickjs"
[ -f "$src/quickjs.c" ] || { echo "QuickJS-NG sources missing: git submodule update --init" >&2; exit 1; }

build="$(mktemp -d)"
trap 'rm -rf "$build"' EXIT

cmake -S "$src" -B "$build" \
	-DQJS_BUILD_LIBC=ON \
	-DQJS_BUILD_CLI_WITH_MIMALLOC=OFF \
	-DCMAKE_TOOLCHAIN_FILE="$wasi/share/cmake/wasi-sdk-p1.cmake" \
	-DWASI_SDK_PREFIX="$wasi" \
	-DCMAKE_PROJECT_INCLUDE="$root/qjswasm/qjswasm.cmake" >/dev/null
make -C "$build" qjswasm -j"$(nproc)" >/dev/null
"$binaryen/bin/wasm-opt" -O3 "$build/qjswasm" -o "$out"

echo "built $out ($(git -C "$src" describe --tags 2>/dev/null || echo unknown QuickJS-NG)) sha256 $(sha256sum "$out" | cut -d' ' -f1)"

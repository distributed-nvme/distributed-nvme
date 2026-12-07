#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Builds dnv_mirror, dnv_tgt and the unit tests with a moderate -j, and says
# where the outputs are.
#
#   scripts/build.sh [-j N] [--unit-run] [--no-mirror] [--release] [--clean]
#                    [-- make args...]
#
#   -j N         parallel jobs (default: $JOBS or 8; the machine is shared)
#   --unit-run   also run the unit tests
#   --no-mirror  link dnv_tgt without the module (WITH_MIRROR=0)
#   --release    DEBUG=0 SAN=0 (needs a release SPDK: pass SPDK_DIR=...)
#   --clean      make clean first
# Environment: SPDK_DIR, DEBUG, SAN, BUILD_DIR are passed to make.

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
jobs="${JOBS:-8}"
unit_run=0
clean=0
make_args=()

usage() {
	sed -n '5,18p' "$0" | sed 's/^# \{0,1\}//'
}

while [ $# -gt 0 ]; do
	case "$1" in
	-j)
		[ $# -ge 2 ] || { usage; exit 2; }
		jobs="$2"
		shift 2
		;;
	-j*)
		jobs="${1#-j}"
		shift
		;;
	--unit-run)
		unit_run=1
		shift
		;;
	--no-mirror)
		make_args+=("WITH_MIRROR=0")
		shift
		;;
	--release)
		make_args+=("DEBUG=0" "SAN=0")
		shift
		;;
	--clean)
		clean=1
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	--)
		shift
		make_args+=("$@")
		break
		;;
	*)
		make_args+=("$1")
		shift
		;;
	esac
done

case "$jobs" in
'' | *[!0-9]*)
	echo "bad job count: $jobs" >&2
	exit 2
	;;
esac
if [ "$jobs" -gt 16 ]; then
	echo "note: limiting -j$jobs to -j16 (shared machine)" >&2
	jobs=16
fi

for v in SPDK_DIR DEBUG SAN BUILD_DIR WERROR; do
	if [ -n "${!v:-}" ]; then
		make_args+=("$v=${!v}")
	fi
done

cd "$root"
if [ "$clean" = 1 ]; then
	make clean "${make_args[@]}"
fi
make -j"$jobs" all "${make_args[@]}"
if [ "$unit_run" = 1 ]; then
	make unit-run "${make_args[@]}"
fi

build_dir="${BUILD_DIR:-$root/build}"
echo
echo "outputs:"
[ -f "$build_dir/lib/libdnv_mirror.a" ] && echo "  module      $build_dir/lib/libdnv_mirror.a"
[ -f "$build_dir/bin/dnv_tgt" ] && echo "  app         $build_dir/bin/dnv_tgt"
shopt -s nullglob
uts=("$build_dir"/unit/*_ut)
if [ ${#uts[@]} -gt 0 ]; then
	echo "  unit tests  $build_dir/unit/ (${#uts[@]}: $(basename -a "${uts[@]}" | tr '\n' ' '))"
else
	echo "  unit tests  none (test/unit/*_ut.c)"
fi

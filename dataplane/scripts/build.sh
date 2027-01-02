#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Builds everything "make" builds (the fork's libraries, dnv_mirror and the other modules, both
# dnv_tgt builds, SPDK's programs linked with the fork, the unit tests) with a moderate -j, and
# says where the outputs are.
#
#   scripts/build.sh [-j N | --jobs N] [--unit-run] [--check] [--no-mirror] [--release] [--clean]
#                    [-- make args...]
#
#   -j N, --jobs N  parallel jobs (default: $JOBS or 8; the machine may be shared)
#   --unit-run   also run the unit tests (make unit-run)
#   --check      also run the static checks (make check)
#   --no-mirror  link dnv_tgt without the module (WITH_MIRROR=0)
#   --release    VARIANT=release: spdk-26.09-rel and build-rel (scripts/bootstrap.sh --release)
#   --clean      make clean first
# Environment: SPDK_DIR, BUILD_DIR, VARIANT, DEBUG, SAN, WERROR are passed to make (a relative
# SPDK_DIR or BUILD_DIR is taken from the current directory).

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
jobs="${JOBS:-8}"
unit_run=0
check=0
clean=0
variant="${VARIANT:-}"
make_args=()

usage() {
	sed -n '5,/^[^#]/{/^#/p}' "$0" | sed 's/^# \{0,1\}//'
}

while [ $# -gt 0 ]; do
	case "$1" in
	-j | --jobs)
		[ $# -ge 2 ] || { usage; exit 2; }
		jobs="$2"
		shift 2
		;;
	--jobs=*)
		jobs="${1#--jobs=}"
		shift
		;;
	-j*)
		jobs="${1#-j}"
		shift
		;;
	--unit-run)
		unit_run=1
		shift
		;;
	--check)
		check=1
		shift
		;;
	--no-mirror)
		make_args+=("WITH_MIRROR=0")
		shift
		;;
	--release)
		variant=release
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

# VARIANT only when asked for: with SPDK_DIR alone, make takes the variant from that tree.
[ -z "$variant" ] || make_args+=("VARIANT=$variant")
# make runs in this folder: relative SPDK_DIR and BUILD_DIR are made absolute here first.
for v in SPDK_DIR DEBUG SAN BUILD_DIR WERROR; do
	if [ -n "${!v:-}" ]; then
		val=${!v}
		case "$v" in SPDK_DIR | BUILD_DIR) val=$(realpath -m -- "$val") ;; esac
		make_args+=("$v=$val")
	fi
done
build_dir_env= spdk_dir_env=
[ -z "${BUILD_DIR:-}" ] || build_dir_env=$(realpath -m -- "$BUILD_DIR")
[ -z "${SPDK_DIR:-}" ] || spdk_dir_env=$(realpath -m -- "$SPDK_DIR")

cd "$root"
if [ "$clean" = 1 ]; then
	make clean "${make_args[@]}"
fi
make -j"$jobs" all "${make_args[@]}"
if [ "$unit_run" = 1 ]; then
	make -j"$jobs" unit-run "${make_args[@]}"
fi
if [ "$check" = 1 ]; then
	make -j"$jobs" check "${make_args[@]}"
fi

if [ -n "$build_dir_env" ]; then
	build_dir=$build_dir_env
elif [ "$variant" = release ] || { [ -z "$variant" ] && [ -n "$spdk_dir_env" ] &&
	grep -q '^CONFIG_DEBUG?=n' "$spdk_dir_env/mk/config.mk" 2> /dev/null; }; then
	# (with SPDK_DIR alone, make takes BUILD_DIR from the tree's variant)
	build_dir=$root/build-rel
else
	build_dir=$root/build
fi
rel() { case "$1" in "$root"/*) echo "${1#"$root"/}" ;; *) echo "$1" ;; esac; }
b=$(rel "$build_dir")
echo
echo "outputs in $b:"
[ -d "$build_dir/forklib" ] && echo "  fork        $b/forklib/ ($(cd "$build_dir/forklib" && echo libspdk_*.a))"
[ -f "$build_dir/lib/libdnv_mirror.a" ] && echo "  module      $b/lib/libdnv_mirror.a"
[ -f "$build_dir/bin/dnv_tgt" ] && echo "  app         $b/bin/dnv_tgt"
shopt -s nullglob
progs=("$build_dir"/spdk/*/)
if [ ${#progs[@]} -gt 0 ]; then
	echo "  SPDK        $b/spdk/<name>/<name> ($(basename -a "${progs[@]}" | tr '\n' ' '))"
fi
futs=("$build_dir"/fork-unit/*/)
if [ ${#futs[@]} -gt 0 ]; then
	echo "  fork tests  $b/fork-unit/<name>/<name> ($(basename -a "${futs[@]}" | tr '\n' ' '))"
fi
uts=("$build_dir"/unit/*_ut)
if [ ${#uts[@]} -gt 0 ]; then
	echo "  unit tests  $b/unit/ (${#uts[@]}: $(basename -a "${uts[@]}" | tr '\n' ' '))"
else
	echo "  unit tests  none (mirror/test/unit/*_ut.c)"
fi

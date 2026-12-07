#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Clone upstream SPDK v26.09 (with submodules) next to this script's folder and build it in place.
#
#   scripts/bootstrap.sh [--release | --release-only] [--jobs N] [--arch ARCH]
#
#   (default)       spdk-26.09/      debug + ASan + UBSan; used by `make` and the unit tests
#   --release       also spdk-26.09-rel/   release (no debug, no sanitizers); `make VARIANT=release`
#   --release-only  only spdk-26.09-rel/
#   --jobs N        parallel make jobs (default: $JOBS from local.env or the environment, else the
#                   CPU count, at most 16; use fewer on a machine with little memory, e.g. --jobs 4)
#   --arch ARCH     SPDK --target-arch (default x86-64-v3: AVX2, so that binaries also run on a test
#                   VM on another machine)
#
# The SPDK trees are never modified after this script built them: everything of ours is compiled
# into build/ or build-rel/. A second run with the same flags does nothing. A built SPDK tree cannot
# be moved (its pkg-config files hold absolute paths): clone the repository where it will stay.
# It only uses its own clones: an existing spdk-26.09/ that it did not make is refused (to use such
# a tree, pass SPDK_DIR=<tree> to make). Needs network access to github.com. Never starts an SPDK
# program.
set -euo pipefail

# The physical path: a symbolic link must not hide where the trees are built.
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
TAG=v26.09
COMMIT=0bbb7fe4dccfb31e8d446da8822360704949d1e9
URL=https://github.com/spdk/spdk.git

# One configure flag set for both trees (the union of the two prototypes' sets).
COMMON_FLAGS=(
	--without-vhost --without-virtio --without-crypto --without-fsdev --without-nvme-cuse
	--without-xnvme --without-rdma --without-iscsi-initiator --without-ocf --without-uring
	--without-vfio-user --without-usdt --without-avahi --without-golang --without-sma --without-idxd
	--without-fc --without-daos --without-rbd --without-ublk --without-isal-crypto --without-vmd
	--disable-unit-tests
)
DEBUG_FLAGS=(--enable-debug --enable-asan --enable-ubsan)

if [ -f "$ROOT/local.env" ]; then
	# shellcheck disable=SC1091
	JOBS_FROM_ENV=$(. "$ROOT/local.env" > /dev/null 2>&1; echo "${JOBS:-}")
else
	JOBS_FROM_ENV=
fi
ncpu=$(nproc 2> /dev/null || echo 4)
[ "$ncpu" -le 16 ] 2> /dev/null || ncpu=16
jobs=${JOBS:-${JOBS_FROM_ENV:-$ncpu}}
arch=x86-64-v3
want_debug=1
want_release=0

usage() { sed -n '5,/^[^#]/{/^#/p}' "$0" | sed 's/^# \{0,1\}//'; }

while [ $# -gt 0 ]; do
	case "$1" in
	--release) want_release=1 ;;
	--release-only) want_release=1; want_debug=0 ;;
	--jobs) jobs=${2:?--jobs needs a number}; shift ;;
	--jobs=*) jobs=${1#--jobs=} ;;
	--arch) arch=${2:?--arch needs a value}; shift ;;
	--arch=*) arch=${1#--arch=} ;;
	-h | --help) usage; exit 0 ;;
	*) echo "bootstrap.sh: unknown argument $1" >&2; usage >&2; exit 2 ;;
	esac
	shift
done

say() { echo "bootstrap: $*"; }
die() { echo "bootstrap: ERROR: $*" >&2; exit 1; }

case "$ROOT" in
*[[:space:]]*) die "the folder path contains a blank ($ROOT); SPDK cannot be built there. Clone the repository to a path without blanks." ;;
esac

# Not on a Windows (or removable-disk) file system: builds there are slow and lose file modes.
fs_type() {
	findmnt -n -o FSTYPE -T "$1" 2> /dev/null && return
	stat -f -c %T "$1" 2> /dev/null && return
	echo unknown
}
fstype=$(fs_type "$ROOT")
case "$fstype" in
9p | v9fs | drvfs | ntfs | ntfs3 | vfat | msdos | exfat | fuseblk)
	die "this folder ($ROOT) is on a $fstype file system. Builds there are slow and lose file modes; clone the repository inside the Linux file system (for example your home directory)." ;;
esac
if grep -qi microsoft /proc/version 2> /dev/null; then
	case "$ROOT" in
	/mnt/[a-zA-Z]/*) die "this folder ($ROOT) is on a Windows drive. Builds there are slow and lose file modes; clone the repository inside the Linux file system (for example your home directory)." ;;
	esac
fi
case "$jobs" in '' | *[!0-9]*) die "--jobs must be a number" ;; esac

machine=$(uname -m)
[ "$machine" = x86_64 ] || die "this build host is $machine; spdk_prototype is built on x86-64 hosts only."
if [ "$arch" = x86-64-v3 ]; then
	# What x86-64-v3 needs (the same list as the test VM's preflight).
	cpu_flags=" $(grep -m1 '^flags' /proc/cpuinfo | cut -d: -f2) "
	missing=()
	for f in avx2 bmi1 bmi2 fma f16c movbe abm; do
		case "$cpu_flags" in *" $f "*) ;; *) missing+=("$f") ;; esac
	done
	if [ ${#missing[@]} -gt 0 ]; then
		die "this CPU lacks ${missing[*]}, which the default target x86-64-v3 needs (the unit tests run on this host). Pass --arch <arch> (for example --arch x86-64-v2), and make sure the test VM's CPU supports it too."
	fi
fi

for t in git make gcc python3; do
	command -v "$t" > /dev/null || die "$t is missing; run scripts/install-deps.sh"
done

# clone_tree <dir>: a fresh, verified clone of v26.09 with submodules. A second tree is copied from
# a first one that is still unconfigured, otherwise cloned again (no git worktree: worktrees with
# submodules are awkward to remove).
clone_tree() {
	local dir=$1 other src=
	if [ -L "$ROOT/$dir" ]; then
		die "$dir is a symbolic link; bootstrap.sh configures and builds only its own clones. To use another SPDK tree, pass SPDK_DIR=<tree> to make instead."
	fi
	if [ -e "$ROOT/$dir/.git" ]; then
		[ -e "$ROOT/$dir/.dnv-clone-complete" ] ||
			die "$dir was not made by bootstrap.sh (no $dir/.dnv-clone-complete), so it is not configured or built here. To use it, pass SPDK_DIR=$dir to make instead; or remove it and run again."
		check_commit "$dir"
		return
	fi
	[ ! -e "$ROOT/$dir" ] || die "$dir exists but is not a git clone; remove it first"
	for other in spdk-26.09 spdk-26.09-rel; do
		if [ "$other" != "$dir" ] && [ -e "$ROOT/$other/.git" ] && [ -e "$ROOT/$other/.dnv-clone-complete" ] &&
			[ ! -e "$ROOT/$other/mk/config.mk" ] && [ ! -d "$ROOT/$other/build" ]; then
			src=$other
		fi
	done
	rm -rf "$ROOT/$dir.tmp"
	if [ -n "$src" ]; then
		say "copying the unconfigured clone $src to $dir"
		cp -a "$ROOT/$src" "$ROOT/$dir.tmp"
	else
		say "cloning SPDK $TAG into $dir (with submodules)"
		git -c advice.detachedHead=false clone --quiet --branch "$TAG" --depth 1 "$URL" "$ROOT/$dir.tmp"
		if ! git -C "$ROOT/$dir.tmp" submodule update --quiet --init --recursive --depth 1; then
			# The server did not hand out a recorded submodule commit by its id. The shallow
			# submodule clones cannot recover (each follows one branch, which need not hold the
			# commit): start again, with the full history of the submodules.
			say "shallow submodule fetch failed; cloning again with the full submodule history"
			rm -rf "$ROOT/$dir.tmp"
			git -c advice.detachedHead=false clone --quiet --branch "$TAG" --depth 1 "$URL" "$ROOT/$dir.tmp"
			git -C "$ROOT/$dir.tmp" submodule update --quiet --init --recursive
		fi
		touch "$ROOT/$dir.tmp/.dnv-clone-complete"
	fi
	mv "$ROOT/$dir.tmp" "$ROOT/$dir"
	check_commit "$dir"
}

check_commit() {
	local head st
	head=$(git -C "$ROOT/$1" rev-parse HEAD)
	[ "$head" = "$COMMIT" ] || die "$1 is at $head, not SPDK $TAG ($COMMIT)"
	# Captured first: with pipefail, "git ... | grep -q" fails when git gets SIGPIPE after grep's
	# first match, and that would hide the match.
	st=$(git -C "$ROOT/$1" submodule status --recursive)
	if grep -q '^[-+U]' <<< "$st"; then
		die "$1: a submodule is missing or not at the recorded commit (git -C $1 submodule status)"
	fi
}

# build_tree <dir> <flags...>: configure and make, once. The stamp holds the flags.
build_tree() {
	local dir=$1
	shift
	local flags="$*"
	local stamp="$ROOT/$dir/.dnv-bootstrap-stamp"
	if [ -f "$stamp" ]; then
		if [ "$(cat "$stamp")" = "$flags" ] && [ -f "$ROOT/$dir/build/lib/pkgconfig/spdk_event.pc" ]; then
			say "$dir is already built with the same flags; nothing to do"
			return
		fi
		die "$dir was built with other flags ($(cat "$stamp")). Remove $dir and run again."
	fi
	# A tree that someone else configured is never reconfigured (bootstrap's own configure
	# leaves .dnv-configure.log, so a run after a failed build goes on).
	if [ -f "$ROOT/$dir/mk/config.mk" ] && [ ! -f "$ROOT/$dir/.dnv-configure.log" ]; then
		die "$dir was configured, but not by bootstrap.sh; it is not reconfigured here. Pass SPDK_DIR=$dir to make instead, or remove it and run again."
	fi
	say "configuring $dir: $flags"
	(cd "$ROOT/$dir" && ./configure "$@") > "$ROOT/$dir/.dnv-configure.log" 2>&1 ||
		{ tail -30 "$ROOT/$dir/.dnv-configure.log"; die "configure failed in $dir (log: $dir/.dnv-configure.log)"; }
	local hint=
	[ "$jobs" -le 4 ] || hint="; with little memory use --jobs 4"
	say "building $dir with -j$jobs (this takes a while; log: $dir/.dnv-build.log$hint)"
	(cd "$ROOT/$dir" && make -j"$jobs") > "$ROOT/$dir/.dnv-build.log" 2>&1 ||
		{ tail -40 "$ROOT/$dir/.dnv-build.log"; die "make failed in $dir (log: $dir/.dnv-build.log)"; }
	[ -f "$ROOT/$dir/build/lib/pkgconfig/spdk_event.pc" ] || die "$dir: build finished but spdk_event.pc is missing"
	echo "$flags" > "$stamp"
	say "$dir built"
}

# Clone every tree first, so that the second is copied from a still-unconfigured first.
[ "$want_debug" = 1 ] && clone_tree spdk-26.09
[ "$want_release" = 1 ] && clone_tree spdk-26.09-rel
[ "$want_debug" = 1 ] && build_tree spdk-26.09 "${COMMON_FLAGS[@]}" "--target-arch=$arch" "${DEBUG_FLAGS[@]}"
[ "$want_release" = 1 ] && build_tree spdk-26.09-rel "${COMMON_FLAGS[@]}" "--target-arch=$arch"
say "done"
[ "$want_debug" = 1 ] && say "debug tree:   $(basename "$ROOT")/spdk-26.09   (make)"
[ "$want_release" = 1 ] && say "release tree: $(basename "$ROOT")/spdk-26.09-rel   (make VARIANT=release)"
exit 0

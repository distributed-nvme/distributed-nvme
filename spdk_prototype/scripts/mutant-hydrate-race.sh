#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# The mutant hydrate_race (a hydrate that races a host write): build blob_ut against a scratch
# copy of the fork in which bs_hydrate_blob_next() does not look at a cluster again after its step
# waited, and run the unit test that must catch it, blob_esnap_hydrate_races_write. Run by hand on
# the build host (it builds and runs a CUnit program; no SPDK program is started).
#
#   scripts/mutant-hydrate-race.sh [SPDK_DIR]          (or: make SPDK_DIR=... mutant-hydrate-race)
#
# SPDK_DIR: the debug SPDK tree to build against (default: $SPDK_DIR, else spdk-26.09 here).
# The copy, its build and the logs go to build/mutant-hydrate-race/ (ignored by git; the copy is
# made equal to the fork again on every run, the build is incremental). The fork's own sources are not touched and take no switch: the mutation is a patch
# applied to the copy. It is the step that inflate takes and hydrate does not (the comment above
# bs_hydrate_blob_next()): ctx->cluster advanced before the step, so a step queued behind another
# allocation on the channel (re-executed as a read of length 0, which allocates nothing), or behind
# a freeze, leaves its cluster unmapped, and the hydrate goes on with the next one.
#
# Prints the result of each configuration of the test, then "mutant hydrate_race: CAUGHT" or
# "MISSED". Exit status: 0 CAUGHT (the test failed in at least one configuration), 1 MISSED (it
# passed in all), 2 the copy, the patch, the build or the run could not be done.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
spdk_dir=${1:-${SPDK_DIR:-$root/spdk-26.09}}
fork=$root/blobstore/spdk
work=$root/build/mutant-hydrate-race
test_name=blob_esnap_hydrate_races_write

die() {
	echo "mutant hydrate_race: ERROR: $*" >&2
	exit 2
}

[ -f "$fork/lib/blob/blobstore.c" ] || die "no fork at $fork"
[ -d "$spdk_dir" ] || die "no SPDK tree at $spdk_dir"

# the copy of the fork, made equal to it again (nothing is deleted but what the fork does not hold)
mkdir -p "$work/logs" "$work/spdk"
rsync -a -c --delete "$fork/" "$work/spdk/" || die "cannot copy $fork to $work/spdk"

# the mutation: advance the cursor before the step, as inflate does
cat > "$work/mutation.patch" << 'PATCH'
--- a/lib/blob/blobstore.c
+++ b/lib/blob/blobstore.c
@@ -8494,6 +8494,8 @@ bs_hydrate_blob_next(void *cb_arg, int bserrno)
 	}

 	offset = ctx->cluster * bs_io_units_per_cluster(blob);
+	/* MUTANT hydrate_race: advance before the step, as inflate does */
+	ctx->cluster++;

 	/* Use a dummy 0B read as a context for cluster copy */
 	cpl.type = SPDK_BS_CPL_TYPE_BLOB_BASIC;
PATCH
if ! patch --no-backup-if-mismatch -p1 -d "$work/spdk" < "$work/mutation.patch" > "$work/logs/patch.log" 2>&1; then
	cat "$work/logs/patch.log" >&2
	die "the patch does not apply to the fork's lib/blob/blobstore.c (bs_hydrate_blob_next() changed?)"
fi
cat "$work/logs/patch.log"
grep -q 'MUTANT hydrate_race' "$work/spdk/lib/blob/blobstore.c" || die "the patch changed nothing"

# blob_ut against the copy: the fork's own build rules, with FORK and BUILD_DIR pointing here
echo "mutant hydrate_race: building blob_ut against $work/spdk (log: $work/logs/build.log)"
if ! env -u MAKEFLAGS -u MFLAGS -u MAKELEVEL make -C "$root" --no-print-directory \
	SPDK_DIR="$spdk_dir" FORK="$work/spdk" BUILD_DIR="$work/build" UT=blob_ut fork-unit \
	> "$work/logs/build.log" 2>&1; then
	tail -n 30 "$work/logs/build.log" >&2
	die "the build of blob_ut failed"
fi
ut=$work/build/fork-unit/blob_ut/blob_ut
[ -x "$ut" ] || die "no $ut after the build"
grep -qF "$work/spdk/lib/blob/blobstore.c" "$work/build/fork-unit/blob_ut/"*.d ||
	die "blob_ut was not compiled from the copy (no dependency on $work/spdk/lib/blob/blobstore.c)"

# the test in every configuration that registers it
suites=$("$ut" -l | awk -v t="$test_name" '/^[^ ].*:$/ { s = substr($0, 1, length($0) - 1) } $1 == t { print s }')
[ -n "$suites" ] || die "$test_name is not registered in blob_ut"
caught=0
n=0
for s in $suites; do
	n=$((n + 1))
	if "$ut" -s "$s" -t "$test_name" > "$work/logs/$s.log" 2>&1; then
		echo "  $s: passed"
	else
		rc=$?
		caught=$((caught + 1))
		asserts=$(grep -cE 'blob_ut\.c:[0-9]+ ' "$work/logs/$s.log" || true)
		echo "  $s: FAILED (exit $rc, $asserts failed asserts; log $work/logs/$s.log)"
	fi
done
if ((caught > 0)); then
	echo "mutant hydrate_race: CAUGHT ($test_name failed in $caught of $n configurations)"
	exit 0
fi
echo "mutant hydrate_race: MISSED ($test_name passed in all $n configurations)"
exit 1

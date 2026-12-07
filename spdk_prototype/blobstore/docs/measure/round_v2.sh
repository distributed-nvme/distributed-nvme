#!/usr/bin/env bash
# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
#  SPDX-License-Identifier: BSD-3-Clause
#
# One round of the corrected M2/M3 measurements (v2, after the review of the first runs).
# Usage (tree root, root; through vm/run.sh C): test/lvol/dnv/measure/round_v2.sh m3|m2 K
#   m3 K  micro + the 4 bdevperf kinds, -t 15 per cell, settle before every cell; the size order is
#         rotated by round: K=1 1,4,16 MiB; K=2 16,4,1; K=3 4,16,1 (so no size always runs first or
#         right after the 4 GiB prefill).
#   m2 K  the 8 sparse configurations plus the 4 preallocated (-pre) controls. Native (falloc)
#         configurations use M2_N=2048 first writes (cheap, and the effect is small); emulated ones
#         M2_N=512 (the effect is large; 4 MiB x 2048 would write 16 GiB of zeros). In odd rounds
#         each off/on pair runs off first, in even rounds on first.
# Label: VM-only, emulated devices, prototype.

set -uo pipefail
testdir=$(readlink -f "$(dirname "$0")")
what=${1:?m2|m3}
K=${2:?round}

case $what in
	m3)
		case $K in
			1) sizes="1048576 4194304 16777216" ;;
			2) sizes="16777216 4194304 1048576" ;;
			*) sizes="4194304 16777216 1048576" ;;
		esac
		M3_SIZES=$sizes "$testdir/m3_wz.sh" 15 micro local-falloc tcp-falloc local-nofalloc tcp-nofalloc
		;;
	m2)
		pairs() { # pairs SUFFIX: zoa0/zoa1 for c1 and c4, order by round parity
			local c
			for c in 1 4; do
				if ((K % 2 == 1)); then
					echo "zoa0-c$c-$1 zoa1-c$c-$1"
				else
					echo "zoa1-c$c-$1 zoa0-c$c-$1"
				fi
			done
		}
		# shellcheck disable=SC2046
		M2_TAG=r$K-falloc M2_N=2048 M2_FILL_MIB=2048 "$testdir/m2_first_write.sh" $(pairs falloc)
		# shellcheck disable=SC2046
		M2_TAG=r$K-nofalloc M2_N=512 M2_FILL_MIB=2048 "$testdir/m2_first_write.sh" $(pairs nofalloc)
		# shellcheck disable=SC2046
		M2_TAG=r$K-pre M2_N=2048 M2_FILL_MIB=0 "$testdir/m2_first_write.sh" $(pairs falloc-pre)
		;;
	*)
		echo "usage: $0 m2|m3 K" >&2
		exit 2
		;;
esac

#!/usr/bin/env bash
# Carried 2026-12-06 with the old test summaries (labels: docs/HISTORY.md): paths rewritten mechanically, nothing else changed.
# run.sh <bin-name rvx|rvs> <results dir> [tests...]
cd spdk-dnv-rv/test/unit/lib/blob || exit 2
b=$1; R=$2; shift 2
for s in blob_bs_nocopy_noextent blob_bs_nocopy_extent blob_bs_nocopy_extent_16k_phys blob_bs_copy_noextent blob_bs_copy_extent; do
  for t in "$@"; do
    timeout 60 ./$b.c/${b}_ut -s $s -t $t > "$R/$b-$s-$t.log" 2>&1; rc=$?
    res=$(grep -E '^\s+asserts' "$R/$b-$s-$t.log" | awk '{print $5" failed asserts"}')
    asan=$(grep -m1 -oE 'AddressSanitizer: [a-z-]+|Assertion .* failed|LeakSanitizer' "$R/$b-$s-$t.log")
    echo "$b $s $t rc=$rc ${res:-no-summary} $asan"
  done
done

#!/usr/bin/env bash
# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
# desktop-side chain of the v2 rounds; each is one run.sh call (lock released between them)
cd blobstore/docs/measure || exit 1
export M2M3_DIR=docs/evidence/blobstore/20261206-0752-m2m3
for k in 1 2 3; do
	for w in m3 m2; do
		echo "$(date -Is) start $w r$k"
		./run_measure.sh m2m3v2-$w-r$k test/lvol/dnv/measure/round_v2.sh $w $k | tail -1
	done
done
echo "$(date -Is) chain done"

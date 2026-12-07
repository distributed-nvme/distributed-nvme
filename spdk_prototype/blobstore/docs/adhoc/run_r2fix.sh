#!/usr/bin/env bash
# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
# VM checks for the P14 review-2 fix at bed4732ab (debug tree B).
set -uo pipefail
source "$(dirname "$0")/../env.sh"
C=${1:?commit}; TAG=${2:?tag}
cd "$PROTO/vm"
TESTS_FROM=$C DNV_ENV="ROUNDS=5" ./verify_commit.sh "$C" B "$TAG" || echo "verify_commit rc=$?"
echo "=== red F10_QUIESCED_ABANDON=0"
DNV_ENV="F10_QUIESCED_ABANDON=0" ./run_all.sh B "$TAG-red-f10q" load_unload_rpc | grep -E "DNV-RESULT|##"
echo "=== adhoc create wait"
cp adhoc/adhoc_create_wait.sh "$SPDK_B/test/lvol/dnv/"
rsync -a -e "ssh -o BatchMode=yes" adhoc/adhoc_create_wait.sh "$VM:$SPDK_B/test/lvol/dnv/"
DNV_ENV="DNV_X=1" ./run_all.sh B "$TAG-adhoc" adhoc_create_wait | grep -E "DNV-RESULT|##"
echo "=== stock regression"
./stock_regress.sh B "$TAG"

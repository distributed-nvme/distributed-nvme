#!/usr/bin/env bash
# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
# Usage: sync_measure.sh. Copy the measurement scripts (this directory) into the release tree
# SPDK_C/test/lvol/dnv/measure/ on the desktop and in the VM (same pattern as ../sync_tests.sh).
# The desktop copy is made first, so a later deploy.sh C (rsync --delete from the desktop tree)
# keeps the scripts in the VM. No lock: it only adds files in a directory no other test uses.
set -euo pipefail
source "$(dirname "$0")/../env.sh"
SRC=$(readlink -f "$(dirname "$0")")
D=$SPDK_C/test/lvol/dnv/measure
mkdir -p "$D"
rsync -a --delete --exclude __pycache__ --exclude sync_measure.sh --exclude summarize.py --exclude summarize_v2.py \
	--exclude run_measure.sh --exclude run_v2_chain.sh "$SRC/" "$D/"
$SSH "mkdir -p $D"
rsync -a --delete -e "ssh -o BatchMode=yes" "$D/" "$VM:$D/"
echo "synced to $D (desktop and VM)"

#!/usr/bin/env bash
# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
# Usage: run_measure.sh <name> <command...>
# run.sh C <name> <command...>, retried while the VM is busy (exit 75). The run directory that
# run.sh creates is moved into $M2M3_DIR/runs/ if M2M3_DIR is set. Prints the final run directory.
set -uo pipefail
source "$(dirname "$0")/../env.sh"
NAME=${1:?name}
shift
export DNV_LOCK_WAIT=${DNV_LOCK_WAIT:-3000}
while :; do
	out=$("$PROTO/vm/run.sh" C "$NAME" "$@" 2>&1)
	rc=$?
	dir=$(echo "$out" | tail -1)
	[ $rc -ne 75 ] && break
	for d in "$PROTO"/results/*-C-"$NAME"; do
		[ -f "$d/out.log" ] && [ "$(wc -l < "$d/out.log")" -eq 1 ] && grep -q '^VM-BUSY' "$d/out.log" && rm -rf "$d"
	done
	sleep 5
done
if [ -n "${M2M3_DIR:-}" ] && [ -d "$dir" ]; then
	mkdir -p "$M2M3_DIR/runs"
	mv "$dir" "$M2M3_DIR/runs/"
	dir=$M2M3_DIR/runs/$(basename "$dir")
fi
echo "rc=$rc dir=$dir"
exit $rc

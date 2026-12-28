#!/usr/bin/env bash
#
# run_lane.sh — the conformance suite of dnv_tgt on the lane: the scripts of
# integtest/tgtconform against a real DN-role and CN-role dnv_tgt, first of
# the product build, then of the test build.
#
#   integtest/tgtconform/run_lane.sh [--no-stage] <ssh destination>
#
# It builds the driver (CGO_ENABLED=0, so it runs on the lane as it is),
# stages both builds of dnv_tgt (make -C dataplane stage; --no-stage uses the
# stage as it is), deploys the stage and checks the lane
# (dataplane/scripts/vm-run.sh --stage build/stage-dnv preflight), takes the
# lane, reserves its hugepage pool (the marker's count, and at least what the
# two processes' -s sizes take), and copies the driver, the scripts and the
# role configs there. For each build it starts a DN-role and a CN-role
# dnv_tgt as root, each as the unit dnv-tgt@.service starts it (--json its role
# config, its own -r socket, the core mask and memory size of its
# deploy/dnv/dnv-tgt-<role>.env, which do not overlap), runs the driver as
# root against both sockets, and stops them. At the end, also when interrupted,
# everything it started stops, the pool goes back to 0 pages and the lane is
# checked for residue (integtest/lanelib.sh). The driver's output and the
# dnv_tgt logs land in integtest/bin/lane/.
#
# Exit status: the driver's (1 when a script differs, 2 on wrong use); 1 also
# when a dnv_tgt did not stop cleanly (a hang, an exit status other than 0) or
# reported a sanitizer finding, or when residue is left; 2 when this script is
# called wrongly; 75 when the lane stays in use by another run for
# DNV_LOCK_WAIT seconds.
set -euo pipefail

LANE_PROG=run_lane.sh
LANE_SUITE=tgtconform
# shellcheck source=../lanelib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../lanelib.sh"

usage() {
	awk 'NR >= 3 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0" >&2
	exit 2
}

no_stage=0
while (($#)); do
	case "$1" in
	--no-stage) no_stage=1 ;;
	-h | --help) usage ;;
	-*) usage ;;
	*) break ;;
	esac
	shift
done
(($# == 1)) || usage
((no_stage)) && export LANE_NO_STAGE=1

lane_init "$1"

lane_role_env dn
dn_mask=$LANE_MASK dn_mem=$LANE_MEM
lane_role_env cn
cn_mask=$LANE_MASK cn_mem=$LANE_MEM

lane_say "build the driver"
(cd "$LANE_ROOT" && CGO_ENABLED=0 go build -o "$LANE_LOCAL/tgtconform" ./integtest/tgtconform) ||
	lane_die "the driver does not build"

lane_stage
lane_deploy
lane_lock
lane_check_stage
# 2 MiB pages: both processes run at once.
lane_hugepages_reserve 4096 $(((dn_mem + cn_mem + 1) / 2))
lane_prepare
lane_copy "$LANE_DIR" "$LANE_LOCAL/tgtconform"
lane_copy "$LANE_DIR/scripts" "$LANE_ROOT"/integtest/tgtconform/scripts/*.json

status=0
for build in product test; do
	lane_tgt_start "dn-$build" "$build" dn "$dn_mask" "$dn_mem"
	lane_tgt_start "cn-$build" "$build" cn "$cn_mask" "$cn_mem"
	rc=0
	lane_sudo_cmd "$LANE_DIR/tgtconform" -build "$build" \
		-dn "$(lane_tgt_sock "dn-$build")" -cn "$(lane_tgt_sock "cn-$build")" \
		-scripts "$LANE_DIR/scripts" -work "$LANE_DIR/work-$build" -v
	lane_wait_logged "$LANE_LOCAL/tgtconform-$build.log" "${LANE_CMD[@]}" || rc=$?
	for name in "cn-$build" "dn-$build"; do
		if ! lane_tgt_stop "$name"; then
			((rc != 0)) || rc=1
		fi
	done
	lane_say "the $build build: exit $rc"
	((status != 0)) || status=$rc
done
exit "$status"

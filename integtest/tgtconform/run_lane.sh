#!/usr/bin/env bash
#
# run_lane.sh — the conformance suite of dnv_tgt on the lane: the scripts of
# integtest/tgtconform against a real DN-role and CN-role dnv_tgt, first of
# the product build, then of the test build.
#
#   integtest/tgtconform/run_lane.sh [--no-stage] [--cleanup-only] <ssh destination>
#
# The lane's name may come before or after the flags. --cleanup-only runs no
# script: it takes the lane, removes what an earlier run left (its processes,
# which run from below the lane's folder, its run folders, SPDK's files of
# processes gone), gives the hugepage pool back and checks the residue
# (integtest/lanelib.sh, lane_cleanup_only), and exits 0 when the lane is
# clean of it.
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
# root against both sockets, and stops them. A script's restart step ends a
# process and starts it again through restart_lane.sh, which the driver runs
# as its -restart-cmd with the build's restart-<build>.env (what the two
# starts were given) and copies of lanelib.sh's start and wait scripts; the
# restarted process keeps its name and files, so that its stop judges the
# last instance. A build whose scripts fail names "the <build> build's
# scripts" as its failing stage and the driver's FAILED line as the reason,
# in the failure report integtest/runner.sh reads (lanelib.sh,
# lane_fail_report); a build whose scripts pass but whose dnv_tgt does not
# stop cleanly names "the <build> build's processes"; the first build that
# fails is the one named. A failure that ends the run (a build, the deploy, a
# dnv_tgt that does not start) or a signal names the step it came in,
# "setup", "the <build> build's start", "... scripts" or "... processes",
# with its error as the reason, unless a build failed before it. The deploy
# and the release leave the kernel's NVMe
# controllers alone (LANE_KEEP_KERNEL_HOST=1): the suite connects none. At
# the end, also when interrupted,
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
# The deploy's clean steps and the release leave the kernel's NVMe
# controllers alone, which the lane's kernel shares with the build host.
LANE_KEEP_KERNEL_HOST=1
# shellcheck source=../lanelib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../lanelib.sh"

usage() {
	awk 'NR >= 3 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0" >&2
	exit 2
}

no_stage=0 cleanup_only=0 words=()
while (($#)); do
	case "$1" in
	--no-stage) no_stage=1 ;;
	--cleanup-only) cleanup_only=1 ;;
	-h | --help) usage ;;
	-*) usage ;;
	*) words+=("$1") ;;
	esac
	shift
done
((${#words[@]} == 1)) || usage
((no_stage)) && export LANE_NO_STAGE=1

lane_init "${words[0]}"
if ((cleanup_only)); then
	# shellcheck disable=SC2119 # no address: the suite connects no kernel controller
	lane_cleanup_only
	exit 0
fi
# The step the run is in, which a failure that ends it names (lanelib.sh).
LANE_STAGE_NOW=setup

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
# The restart helper starts a process as lane_tgt_start does, with these.
printf '%s\n' "$LANE_START_SCRIPT" > "$LANE_LOCAL/start.sh"
printf '%s\n' "$LANE_WAIT_SCRIPT" > "$LANE_LOCAL/wait.sh"
lane_copy "$LANE_DIR" "$LANE_LOCAL/tgtconform" "$LANE_LOCAL/start.sh" "$LANE_LOCAL/wait.sh" \
	"$LANE_ROOT/integtest/tgtconform/restart_lane.sh"
lane_copy "$LANE_DIR/scripts" "$LANE_ROOT"/integtest/tgtconform/scripts/*.json

status=0
for build in product test; do
	LANE_STAGE_NOW="the $build build's start"
	lane_tgt_start "dn-$build" "$build" dn "$dn_mask" "$dn_mem"
	lane_tgt_start "cn-$build" "$build" cn "$cn_mask" "$cn_mem"
	# What the two starts were given, for the restart helper.
	{
		for role in dn cn; do
			name=$role-$build pre=${role^^}_
			mask=${role}_mask mem=${role}_mem
			printf '%s=%q\n' "${pre}STAGE" "$LANE_VM_STAGE" "${pre}BIN" "${LANE_TGT_BIN[$name]}" \
				"${pre}DIR" "${LANE_TGT_DIR[$name]:-$LANE_DIR}" "${pre}NAME" "${LANE_TGT_STEM[$name]:-$name}" \
				"${pre}CFG" "$LANE_DIR/dnv-tgt-$role.json" "${pre}MASK" "${!mask}" "${pre}MEM" "${!mem}"
		done
	} > "$LANE_LOCAL/restart-$build.env"
	lane_copy "$LANE_DIR" "$LANE_LOCAL/restart-$build.env"
	LANE_STAGE_NOW="the $build build's scripts"
	rc=0
	lane_sudo_cmd "$LANE_DIR/tgtconform" -build "$build" \
		-dn "$(lane_tgt_sock "dn-$build")" -cn "$(lane_tgt_sock "cn-$build")" \
		-scripts "$LANE_DIR/scripts" -work "$LANE_DIR/work-$build" -v \
		-restart-cmd "bash $LANE_DIR/restart_lane.sh $LANE_DIR/restart-$build.env"
	lane_wait_logged "$LANE_LOCAL/tgtconform-$build.log" "${LANE_CMD[@]}" || rc=$?
	driver_rc=$rc
	LANE_STAGE_NOW="the $build build's processes"
	for name in "cn-$build" "dn-$build"; do
		if ! lane_tgt_stop "$name"; then
			((rc != 0)) || rc=1
		fi
	done
	lane_say "the $build build: exit $rc"
	if ((rc != 0 && status == 0)); then
		if ((driver_rc != 0)); then
			why=$(grep -a '^FAILED ' "$LANE_LOCAL/tgtconform-$build.log" | tail -n 1) || why=
			lane_fail_report "the $build build's scripts" - \
				"${why:-the driver exits $driver_rc with no FAILED line} (tgtconform-$build.log)"
		else
			lane_fail_report "the $build build's processes" - \
				"a dnv_tgt of the $build build did not stop cleanly (above)"
		fi
	fi
	((status != 0)) || status=$rc
done
exit "$status"

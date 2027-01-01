#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Run a test suite on the test VM: lock the build host, check the VM's marker, lock the VM, deploy
# the stage, clean, preflight, run, collect the logs, clean again. Runs on the build host; SPDK runs
# only on the VM (local.env names it).
# Nothing at all is done on a machine without the test-VM marker /etc/dnv-test-vm (vm-setup.sh).
#
#   scripts/vm-run.sh [OPTIONS] SUITE [ARG...]
#
# Suites (stage kind in brackets; scripts/stage.sh assembles the stages):
#   f-<name>             one F-suite script, ./test/lvol/dnv/<name>.sh, e.g. f-smoke   [dnv; spdk, stock]
#   fsuite               the 20 F-suite scripts, one run (and one clean) each           [dnv; spdk]
#   stock-baseline       12 of the F-suite scripts (PHASE1 below) on stock SPDK programs,
#                        compared case by case with the expected 14 FAIL / 9 PASS       [stock]
#   spdk-lvol            test/lvol/lvol.sh (expected: exit 0, 70 END TEST lines)        [spdk]
#   spdk-blobstore-grow  test/blobstore/blobstore_grow/blobstore_grow.sh                [spdk]
#   spdk-max-growable    test/blobstore/blobstore_grow/max_growable.sh                  [spdk]
#   spdk-nvmf-lvs-grow   NET_TYPE=virt test/nvmf/target/nvmf_lvs_grow.sh --transport=tcp
#                        (expected: exit 0, 2 END TEST lines)                           [spdk]
#   spdk-all             the four, one run each                                         [spdk]
#   mirror [ARG...]      the mirror harness, run_all.sh ARG..., e.g. --repeat 2, or
#                        --module-only --module-args "--only 1", or
#                        --nvmf-only --nvmf-args "--only primary_crash"                 [dnv]
#   mutants [ARG...]     the harness's run_mutants.py ARG...                            [dnv]
#   speed [ARG...]       the harness's test_speed.py ARG..., e.g. --reps 3 (on a
#                        release stage: a debug build measures the sanitizers)          [dnv]
#   measure-unclean [ARG...]
#                        perf/unclean_load.py ARG..., e.g. -- --quick: unclean-load time of
#                        an lvol store against its metadata size; numbers, no pass bar
#                        (on a release stage, as speed)                                 [dnv]
#   concat, gate, stripe, blk4k [ARG...]  a module's lane tests, <m>/test/lane/test_<m>.py ARG...,
#                        e.g. --repeat 2 or --only NAME[,NAME...]                       [dnv]
#   lab [ARG...]         the lab's flows, the lab's tests/run_lab.py ARG...             [dnv]
#                        (with --slices N above 1, as --slices=N or --slices N, the cases of
#                        LAB_ONE_SLICE below are left out: a run without --only gets --only
#                        of the others, one that names them is refused)
#   lab-<flow> [ARG...]  one lab flow: run_lab.py --only <flow> ARG...                  [dnv]
#   campaign [ARG...]    the consistency campaign, the lab's campaign/run_campaign.py   [dnv]
#   perf [ARG...]        the performance kit, perf/run_perf.py ARG..., e.g. -- --layout FILE
#                        --matrix lane: one case per configuration of the matrix, numbers
#                        and no pass bar (on a release stage: --variant release); --matrix
#                        is required here (it picks the recorded cases)                 [dnv]
#                        These print "DNV-RESULT <suite>.<case> PASS|FAIL" once per case
#                        (python/dnv_lane.py); LANE_CASES below holds the recorded cases
#   preflight            check the VM; with --stage also deploy it and check that every
#                        binary of the stage finds its libraries there
#   clean                kill SPDK processes and remove their files on the VM (no stage)
#   run -- CMD [ARG...]  any command from the stage root, through the same wrapper (diagnosis)
# The blobstore suites (f-*, fsuite, stock-baseline, spdk-*) run on DNV_TEST_VM, the mirror
# suites and measure-unclean (it runs on the mirror harness) on DNV_TEST_VM_MIRROR (else
# DNV_TEST_VM), the lane suites on the VM of LANE_ROLE below (with the preflight class of LANE_CLASS).
#
# Options:
#   --stage DIR          the stage; default build/stage-<kind> (build-rel/ with --variant release)
#   --variant V          debug (default) or release: which default stage
#   --as NAME            the stage's name on the VM and in the results (default: from the stage)
#   --vm blobstore|mirror  the VM for preflight, clean and run (default blobstore)
#   --class C            for preflight: the class checked, blobstore, mirror, fullstack or perf
#                        (default: the role of --vm)
#   --rounds N           ROUNDS for snapshot_md0_race (default: the script's 10; scripts/regression.sh
#                        gives 1)
#   --env NAME=VALUE     an extra variable for the tests (repeatable), e.g. --env DNV_KEEP=1
#   --timeout S          per-script timeout in seconds; default 1800 for an F-suite script
#                        (snapshot_md0_race: from ROUNDS), 3600 for an SPDK suite and for
#                        measure-unclean, none for the mirror harness and run
#   --lock-wait S        wait at most S seconds for a busy VM (default DNV_LOCK_WAIT, else 600)
#   --copy-missing-libs  when the preflight finds a library the VM lacks, copy the build host's
#                        file into the deployed stage (dnv/extra-lib) and check again
#   --no-deploy          use the stage as it is on the VM already (it must match the stage
#                        here: the same DNV_SOURCE and dnv/MANIFEST.tsv, as after a deploy)
#   --keep-vm-run        keep the run directory on the VM (default: removed once collected)
#   --keep-kernel-hosts  the clean steps leave the kernel's NVMe hosts connected (clean.sh
#                        --keep-kernel-hosts: no nvme disconnect-all), for a caller that owns
#                        only some of the VM's kernel controllers (integtest/lanelib.sh's lane mode)
#   --dry-run            print the commands (ssh, rsync), run nothing
#
# On the VM: DNV_VM_DIR/stages/<name>/ (the stage, deployed with rsync --delete as root),
# DNV_VM_DIR/runs/<run>/ (output_dir, harness results, blobstore logs), DNV_VM_DIR/vm.lock.
# Results on this host: DNV_RESULTS_DIR (default results/) /<time>-<vm label>-<stage>-<suite>/:
#   session.log   what this script did (deploy, clean, preflight)
#   out.log       the run's output; vm/ the VM's run directory (dnvtest-logs/, output/, harness/)
#                 (suites of several scripts: one sub-directory per script)
#   summary.txt   the stage's source line (as checked on the VM); all DNV-RESULT lines and the
#                 expected cases, END TEST counts, or the harness's summary; whether every run's
#                 logs were collected; sanitizer reports found in the logs; the verdict
#   After a run whose verdict is PASS the disk images (*.img) the suites left in the collected
#   run directory are deleted (a lane run's can be gigabytes); a failed run keeps them.
# Lock files: DNV_RESULTS_DIR/.locks/. One suite at a time per VM: a flock here and one on the VM.
# Exit status: 0 the suite passed, 1 it failed (or could not run), 2 wrong use, 75 the VM stayed
# busy for --lock-wait seconds.
set -euo pipefail

DNV_PROG=vm-run.sh
# shellcheck source=lib/common.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

usage() { awk 'NR >= 5 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0"; }
usage_die() {
	printf '%s: %s (scripts/vm-run.sh --help)\n' "$DNV_PROG" "$*" >&2
	exit 2
}

FSUITE=(smoke bsinspect_selftest zero_on_alloc alloc_window snapshot_md0_race failing_base_teardown
	growth_reserve no_space_status md_exhaustion failed_load_clean_flag hotremove_during_load
	load_unload_rpc options_config recovery_validation md_size used_clusters allocated_clusters
	esnap_hydrate_detach super_fields create_cut_short)
# The stock baseline's scripts: the F-suite scripts whose cases reproduce defects of stock SPDK
# that the fork fixes, with their control cases (smoke and bsinspect_selftest are controls only).
# stock-baseline runs them as they are in this folder on the stock stage's stock SPDK programs; the
# other F-suite scripts test RPCs and options that only the fork has.
PHASE1=(smoke bsinspect_selftest zero_on_alloc alloc_window snapshot_md0_race failing_base_teardown
	growth_reserve no_space_status md_exhaustion failed_load_clean_flag hotremove_during_load
	recovery_validation)

# The F-suite's 67 cases, all PASS on the fork: 37 in the first 14 scripts of FSUITE, 18 for md_size
# and the used and allocated clusters, 6 for hydrate and detach, 4 for the super block's layout, 2
# for a store create cut short.
declare -A FSUITE_CASES=(
	[alloc_window]="alloc_window"
	[allocated_clusters]="own ancestors esnap unmap refusals degraded"
	[bsinspect_selftest]="offline clean_image dirty_image corrupt"
	[create_cut_short]="no_super_blob no_uuid"
	[esnap_hydrate_detach]="hydrate_range hydrate_again host_writes detach_holes refusals crash"
	[failed_load_clean_flag]="clean_flag sanity_reload"
	[failing_base_teardown]="resize_dirty takeover_dirty"
	[growth_reserve]="grow_past_one_page reported_max"
	[hotremove_during_load]="hotremove_during_load"
	[load_unload_rpc]="unload load refusals abandon abandon_quiesced force_recover failing_base auto_examine"
	[md_exhaustion]="acked_writes_durable md_counters"
	[md_size]="layout report_default refused placement reload grow"
	[no_space_status]="dd_errno nvme_status readback"
	[options_config]="saved replayed old_bytes examine_load refused_with_store"
	[recovery_validation]="sanity bad_chain_page"
	[smoke]="smoke"
	[snapshot_md0_race]="md0_race"
	[super_fields]="cluster_size_zero mask_len_wrap md_range_wrap sanity"
	[used_clusters]="basic in_flight free_paths dirty_load many_ranges refusals"
	[zero_on_alloc]="old_bytes wz_noop wz_allocated"
)
# The stock baseline's expected outcomes (PHASE1 on stock SPDK v26.09): 14 FAIL, 9 PASS. On stock
# code a FAIL is the expected outcome: those 14 cases detect the defects the fork fixes; the 9 that
# pass are controls. stock-baseline passes when every outcome is the one listed here.
declare -A STOCK_EXPECTED=(
	[alloc_window.alloc_window]=FAIL [failed_load_clean_flag.clean_flag]=FAIL
	[failing_base_teardown.resize_dirty]=FAIL [failing_base_teardown.takeover_dirty]=FAIL
	[growth_reserve.grow_past_one_page]=FAIL [growth_reserve.reported_max]=FAIL
	[hotremove_during_load.hotremove_during_load]=FAIL [md_exhaustion.acked_writes_durable]=FAIL
	[no_space_status.dd_errno]=FAIL [no_space_status.nvme_status]=FAIL
	[recovery_validation.bad_chain_page]=FAIL [snapshot_md0_race.md0_race]=FAIL
	[zero_on_alloc.old_bytes]=FAIL [zero_on_alloc.wz_noop]=FAIL
	[bsinspect_selftest.clean_image]=PASS [bsinspect_selftest.corrupt]=PASS
	[bsinspect_selftest.dirty_image]=PASS [bsinspect_selftest.offline]=PASS
	[failed_load_clean_flag.sanity_reload]=PASS [no_space_status.readback]=PASS
	[recovery_validation.sanity]=PASS [smoke.smoke]=PASS [zero_on_alloc.wz_allocated]=PASS
)
# SPDK's suites: command, expected number of END TEST lines
declare -A SPDK_CMD=(
	[spdk-lvol]="./test/lvol/lvol.sh"
	[spdk-blobstore-grow]="./test/blobstore/blobstore_grow/blobstore_grow.sh"
	[spdk-max-growable]="./test/blobstore/blobstore_grow/max_growable.sh"
	[spdk-nvmf-lvs-grow]="./test/nvmf/target/nvmf_lvs_grow.sh --transport=tcp"
)
declare -A SPDK_ENV=([spdk-nvmf-lvs-grow]="NET_TYPE=virt")
declare -A SPDK_END_TESTS=([spdk-lvol]=70 [spdk-blobstore-grow]=0 [spdk-max-growable]=0 [spdk-nvmf-lvs-grow]=2)
SPDK_ALL=(spdk-lvol spdk-blobstore-grow spdk-max-growable spdk-nvmf-lvs-grow)
# A sanitizer report, or a failed assert() as glibc prints it ("Assertion `blob != NULL' failed."):
# both fail a run (mirror/test/harness/spdk_proc.py: SANITIZER_MARKERS and ASSERT_RE).
SANITIZER_RE="ERROR: AddressSanitizer|ERROR: LeakSanitizer|AddressSanitizer:DEADLYSIGNAL|SUMMARY: (AddressSanitizer|UndefinedBehaviorSanitizer|LeakSanitizer)|runtime error:|Assertion [\`'].*' failed"
# The lane suites of the other bdev modules, the lab and the campaign (python/dnv_lane.py runs
# them): the script in the stage, the VM role (blobstore: DNV_TEST_VM; mirror: DNV_TEST_VM_MIRROR),
# the preflight class (fullstack: the kernel NVMe/TCP host, and room for the lab's processes) and
# the recorded cases. A suite prints "DNV-RESULT <suite>.<case> PASS|FAIL" once per case at its
# end and passes when exactly its recorded cases (narrowed by --only) report PASS; an empty list
# fails. A suite's cases are recorded in the commit that adds it (its module's DESIGN.md or the
# lab's README names them); a changed list needs a reason in its commit.
declare -A LANE_SCRIPT=(
	[concat]=dnv/concat/test/lane/test_concat.py
	[gate]=dnv/gate/test/lane/test_gate.py
	[stripe]=dnv/stripe/test/lane/test_stripe.py
	[blk4k]=dnv/blk4k/test/lane/test_blk4k.py
	[lab]=dnv/lab/tests/run_lab.py
	[campaign]=dnv/lab/campaign/run_campaign.py
)
declare -A LANE_ROLE=([concat]=mirror [gate]=blobstore [stripe]=mirror [blk4k]=blobstore [lab]=blobstore [campaign]=blobstore)
declare -A LANE_CLASS=([concat]=mirror [gate]=fullstack [stripe]=mirror [blk4k]=fullstack [lab]=fullstack [campaign]=fullstack)
# concat: concat/design/DESIGN.md section 11, in its order; gate: gate/design/DESIGN.md section 13,
# in its order (16 in-process cases, then the 4 cases with the kernel NVMe/TCP host); stripe:
# stripe/design/DESIGN.md section 13.1, in its order (8 cases of stripes, then 3 of member views).
# blk4k: blk4k/design/DESIGN.md section 11, in its order (class fullstack: its last two cases,
# lab_dn_role and kit_stale_store, run lab worlds with the adapter under the DNs' stores).
# lab: the 65 flows of lab/dnvlab/flows_go.py's LAB_FLOWS, in the order of lab/tests/run_lab.py:
# those of lab/dnvlab/flows.py (M4_FLOWS), then lab/dnvlab/flows_m5.py (M5_FLOWS),
# lab/dnvlab/flows_m6.py (M6_FLOWS), lab/dnvlab/flows_m7.py (M7_FLOWS), lab/dnvlab/flows_m8.py
# (M8_FLOWS, one flow), lab/dnvlab/flows_m10.py (M10_FLOWS), lab/dnvlab/flows_m11.py (M11_FLOWS)
# and lab/dnvlab/flows_go.py (GO_FLOWS, the cases of the agents' restarts, replies, handover and
# creation rules and of the faults under them), each case run on dnv's Go agents by the lab's
# scripted worker; lab-<case> runs one. Every lab run runs every part of every
# case: lab.takeover's world has one loopback address per process (part d needs them); the worlds
# of the flows_m6.py cases have dn4 or not, each its own (flows_m6.M6_WORLD); lab.stripe_no_space's
# pool has four slices whatever --slices says.
declare -A LANE_CASES=(
	[concat]="layout md_on_member0 grow_under_load member_error_status write_zeroes_unmap member_removed refusals"
	[gate]="no_base attach_refused shared_base drain_stuck replay_order deadline_resume deadline_fail modes lease_loss hold_on_error no_space no_space_hold queue_limit resume_geometry reset shutdown_held host_suspend_resume host_suspend_swap host_hold_on_error host_reset"
	[stripe]="layout refusals unmap_whole_ranges write_zeroes nvme_status member_removed delete_claimed reset view_read_only view_clone view_source_removed"
	[blk4k]="pattern_io unmap_end lacking_types error_status mirror_on_adapter delete_under_io base_removed refusals lab_dn_role kit_stale_store"
	[lab]="dn_role pool_create_delete volume_create_delete host_io growth data_bitmap discard no_space status converge_idempotent auto_grow converge_sweep standby planned_handover takeover deposed_primary host_acl host_cut park read_only teardown_ladder md_leg_fail_readd data_leg_fail_readd leg_deadline md_leg_replace data_leg_replace leg_repair leg_repair_restart scrub md_forced_start data_forced_start snapshot snapshot_diverge snapshot_torn snapshot_delete_order stripe_no_space transfer clone clone_takeover clone_force_delete clone_source clone_snapshot live_migration single_path agent_restart data_plane_restart reply_codes hold_flip_handover non_destructive_create shared_dn_process store_full dn_disk_error dn_side_held attach_silent_dn group_cut_long metadata_damage volume_lost handover_waits_served release_unserved forced_start_once clone_agent_restart dn_partition crafted_store_image gate_hold_resumed shared_volume"
	[campaign]="primary_kill all_kill primary_stop snapshot_kill merge_kill clone_kill md_error dn_kill dn_cut delete_kill replace_kill growth_kill leg_error"
)
# The lab cases that run at one slice only (lab/dnvlab/flows_go.py ONE_SLICE_FLOWS, 35: the leg
# operations of flows_m6.py; transfer, clone_source, clone_snapshot and live_migration of
# flows_m10.py; single_path of flows_m11.py; every case of flows_go.py but shared_volume; the 30
# others, the cases of flows.py, flows_m5.py and flows_m7.py, stripe_no_space, clone,
# clone_takeover and clone_force_delete of flows_m10.py, and shared_volume of flows_go.py, also
# run at four slices):
# a lab run with --slices above 1 expects the cases of LANE_CASES[lab] but these (run_lab.py
# fails them at once at several slices), runs those others when no --only is given, and is
# refused when its --only names one of these.
LAB_ONE_SLICE="md_leg_fail_readd data_leg_fail_readd leg_deadline md_leg_replace data_leg_replace leg_repair leg_repair_restart scrub md_forced_start data_forced_start transfer clone_source clone_snapshot live_migration single_path agent_restart data_plane_restart reply_codes hold_flip_handover non_destructive_create shared_dn_process store_full dn_disk_error dn_side_held attach_silent_dn group_cut_long metadata_damage volume_lost handover_waits_served release_unserved forced_start_once clone_agent_restart dn_partition crafted_store_image gate_hold_resumed"

# The performance kit (perf/README.md): the cases are the configurations of its matrices
# (perf/dnvperf/matrix.py, in its order; perf/tests/unit/test_matrix.py checks these lists against
# it), one list per matrix; the run's --matrix picks the list (the perf suite needs one), --only
# narrows it; LANE_CASES[perf] is the lane matrix's. Preflight class perf: fullstack plus fio, and
# what the run's --layout asks for (the kernel stack's tools and modules, PCIe or block-device
# disks).
LANE_SCRIPT[perf]=dnv/perf/run_perf.py LANE_ROLE[perf]=blobstore LANE_CLASS[perf]=perf
declare -A PERF_CASES=(
	[lane]="raw stock stock_forklvol dnv_base dnv_zoa_off dnv_legs1 dnv_legs3 dnv_nogate dnv_slices4 dnv_md_inline dnv_cluster4m dnv_floor kernel kernel_slices4 x_cores_stock x_cores_dnv x_failover x_resync x_unclean"
	[smoke]="raw stock dnv_base kernel"
	[aws-full]="raw stock stock_forklvol dnv_base dnv_zoa_off dnv_legs1 dnv_legs3 dnv_nogate dnv_slices4 dnv_md_inline dnv_cluster4m dnv_floor kernel kernel_slices4 x_cores_stock x_cores_dnv x_failover x_resync x_unclean"
	[aws-reduced]="raw stock stock_forklvol dnv_base dnv_zoa_off dnv_legs1 dnv_legs3 dnv_nogate dnv_slices4 dnv_md_inline dnv_cluster4m dnv_floor kernel kernel_slices4 x_cores_stock x_cores_dnv x_failover x_resync x_unclean"
	[failover]="x_failover x_unclean x_stale_read"
)
LANE_CASES[perf]=${PERF_CASES[lane]}

# --- options ------------------------------------------------------------------------------------------
stage=
variant=debug
as=
vm_role=
class_opt=
rounds=
user_env=()
tmo_opt=
lock_wait=
copy_libs=0
deploy=1
keep_vm_run=0
clean_args=()
while (($#)); do
	case "$1" in
	--stage) stage=${2:?--stage needs a directory}; shift ;;
	--variant) variant=${2:?--variant needs debug or release}; shift ;;
	--as) as=${2:?--as needs a name}; shift ;;
	--vm) vm_role=${2:?--vm needs blobstore or mirror}; shift ;;
	--class) class_opt=${2:?--class needs blobstore, mirror, fullstack or perf}; shift ;;
	--rounds) rounds=${2:?--rounds needs a number}; shift ;;
	--env)
		[[ ${2:-} =~ ^[A-Za-z_][A-Za-z0-9_]*= ]] || usage_die "--env wants NAME=VALUE"
		user_env+=("$2")
		shift
		;;
	--timeout) tmo_opt=${2:?--timeout needs seconds}; shift ;;
	--lock-wait) lock_wait=${2:?--lock-wait needs seconds}; shift ;;
	--copy-missing-libs) copy_libs=1 ;;
	--no-deploy) deploy=0 ;;
	--keep-vm-run) keep_vm_run=1 ;;
	--keep-kernel-hosts) clean_args=(--keep-kernel-hosts) ;;
	--dry-run) export DNV_DRY_RUN=1 ;;
	-h | --help) usage; exit 0 ;;
	--) shift; break ;;
	-*) usage_die "unknown option '$1'" ;;
	*) break ;;
	esac
	shift
done
(($#)) || usage_die "no suite given"
suite=$1
shift
pass_args=("$@")
[[ ${1:-} == -- ]] && pass_args=("${@:2}")
DRY=${DNV_DRY_RUN:-0}

case "$variant" in debug | release) ;; *) usage_die "--variant must be debug or release" ;; esac
[[ -z $vm_role || $vm_role == blobstore || $vm_role == mirror ]] || usage_die "--vm must be blobstore or mirror"
[[ -z $class_opt || $class_opt =~ ^(blobstore|mirror|fullstack|perf)$ ]] || usage_die "--class must be blobstore, mirror, fullstack or perf"
[[ -z $rounds || $rounds =~ ^[1-9][0-9]*$ ]] || usage_die "--rounds must be a positive number"
[[ -z $tmo_opt || $tmo_opt =~ ^[0-9]+$ ]] || usage_die "--timeout must be a number of seconds"
[[ -z $as || $as =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || usage_die "--as: letters, digits and '._-' only"
[[ -n $rounds ]] && user_env+=("ROUNDS=$rounds")

dnv_load_env
lock_wait=${lock_wait:-$DNV_LOCK_WAIT}
[[ $lock_wait =~ ^[0-9]+$ ]] || usage_die "the lock wait must be a number of seconds"

# --- the suite: VM role, stage kinds, steps ---------------------------------------------------------
# A step is one run on the VM: STEP_NAME, STEP_CMD (quoted for the remote shell), STEP_TMO,
# STEP_LOGS (1: the F-suite's /var/lib/dnvtest/logs), STEP_ENV (extra NAME=VALUE, blank-separated)
STEP_NAME=() STEP_CMD=() STEP_TMO=() STEP_LOGS=() STEP_ENV=()
add_step() {
	STEP_NAME+=("$1") STEP_CMD+=("$2") STEP_TMO+=("$3") STEP_LOGS+=("$4") STEP_ENV+=("${5:-}")
}
env_value() { # env_value NAME DEFAULT: the value user_env gives NAME, else DEFAULT
	local e v=$2
	for e in "${user_env[@]}"; do [[ $e == "$1"=* ]] && v=${e#*=}; done
	printf '%s\n' "$v"
}
fsuite_tmo() {
	if [[ -n $tmo_opt ]]; then
		echo "$tmo_opt"
	elif [[ $1 == snapshot_md0_race ]]; then
		local r t
		r=$(env_value ROUNDS 10) t=$(env_value RUNTIME 20)
		[[ $r =~ ^[0-9]+$ && $t =~ ^[0-9]+$ ]] || { echo 7200; return; }
		# the test's own bound (F3_TIMEOUT default) plus ten minutes
		echo $((r * (t + 240) + 60 + 600))
	else
		echo 1800
	fi
}
add_fsuite_step() { add_step "$1" "$(q "./test/lvol/dnv/$1.sh")" "$(fsuite_tmo "$1")" 1; }

# lane_opt NAME ARG...: the value of the last option NAME among ARG (NAME VALUE or NAME=VALUE),
# or nothing
lane_opt() {
	local name=$1 v= prev= a
	shift
	for a in "$@"; do
		[[ $prev == "$name" ]] && v=$a
		[[ $a == "$name"=* ]] && v=${a#"$name"=}
		prev=$a
	done
	printf '%s' "$v"
}
# lane_sliced LANE ARG...: true if LANE is the lab and ARG has --slices above 1 (or a --slices
# that is no number, which lane_sliced_args refuses)
lane_sliced() {
	local lane=$1 n
	shift
	[[ $lane == lab ]] || return 1
	n=$(lane_opt --slices "$@")
	[[ -n $n ]] || return 1
	[[ $n =~ ^[0-9]+$ ]] || return 0
	((10#$n > 1))
}
# lane_expect LANE ARG...: the recorded cases of LANE as "<lane>.<case>" lines, narrowed by the
# last --only NAME[,NAME...] among ARG; a lab run at several slices (lane_sliced) leaves out the
# cases of LAB_ONE_SLICE
lane_expect() {
	local lane=$1 only c sliced=0
	shift
	only=$(lane_opt --only "$@")
	lane_sliced "$lane" "$@" && sliced=1
	for c in ${LANE_CASES[$lane]}; do
		((sliced)) && [[ " $LAB_ONE_SLICE " == *" $c "* ]] && continue
		if [[ -z $only || ",$only," == *",$c,"* ]]; then printf '%s.%s\n' "$lane" "$c"; fi
	done
	return 0
}
# lane_sliced_args: a lab run at several slices (lane_sliced): refused (usage_die) if the --only
# of lane_args names a case of LAB_ONE_SLICE or --slices is not a number; without --only,
# lane_args gets "--only <every case of LANE_CASES[lab] but LAB_ONE_SLICE's>" in front
lane_sliced_args() {
	local n only c keep=
	n=$(lane_opt --slices "${lane_args[@]}")
	[[ $n =~ ^[0-9]+$ ]] || usage_die "lab: --slices wants a number (got '$n')"
	only=$(lane_opt --only "${lane_args[@]}")
	if [[ -n $only ]]; then
		for c in ${only//,/ }; do
			[[ " $LAB_ONE_SLICE " != *" $c "* ]] ||
				usage_die "lab.$c runs at one slice only (LAB_ONE_SLICE); not with --slices $n"
		done
		return 0
	fi
	for c in ${LANE_CASES[lab]}; do
		[[ " $LAB_ONE_SLICE " == *" $c "* ]] || keep+=${keep:+,}$c
	done
	lane_args=(--only "$keep" "${lane_args[@]}")
}
LANE_EXPECT=
lane=
# perf: the run's --layout FILE (its last one), handed to the preflight
PERF_LAYOUT=

need_stage=1
case "$suite" in
f-*)
	script=${suite#f-}
	[[ $script =~ ^[A-Za-z0-9_]+$ ]] || usage_die "bad F-suite script name '$script'"
	role=blobstore kinds="dnv spdk stock" default_kind=dnv class=blobstore summary=fsuite
	add_fsuite_step "$script"
	;;
fsuite)
	role=blobstore kinds="dnv spdk" default_kind=dnv class=blobstore summary=fsuite
	for s in "${FSUITE[@]}"; do add_fsuite_step "$s"; done
	;;
stock-baseline)
	role=blobstore kinds="stock" default_kind=stock class=blobstore summary=fsuite
	for s in "${PHASE1[@]}"; do add_fsuite_step "$s"; done
	;;
spdk-all | spdk-lvol | spdk-blobstore-grow | spdk-max-growable | spdk-nvmf-lvs-grow)
	role=blobstore kinds="spdk" default_kind=spdk class=blobstore summary=spdk
	list=("$suite")
	[[ $suite == spdk-all ]] && list=("${SPDK_ALL[@]}")
	for s in "${list[@]}"; do
		read -r -a c <<< "${SPDK_CMD[$s]}"
		add_step "$s" "$(q "${c[@]}")" "${tmo_opt:-3600}" 0 "${SPDK_ENV[$s]:-}"
	done
	;;
mirror)
	role=mirror kinds="dnv" default_kind=dnv class=mirror summary=harness
	add_step mirror "$(q bash dnv/mirror/test/harness/run_all.sh "${pass_args[@]}")" "${tmo_opt:-0}" 0
	;;
mutants)
	role=mirror kinds="dnv" default_kind=dnv class=mirror summary=harness
	add_step mutants "$(q python3 -B dnv/mirror/test/harness/run_mutants.py "${pass_args[@]}")" "${tmo_opt:-0}" 0
	;;
speed)
	role=mirror kinds="dnv" default_kind=dnv class=mirror summary=harness
	add_step speed "$(q python3 -B dnv/mirror/test/harness/test_speed.py "${pass_args[@]}")" "${tmo_opt:-0}" 0
	;;
measure-unclean)
	# the harness's conventions and its image folder /var/tmp/dnvtest (the mirror preflight checks
	# its free space); the 3600 s timeout is a backstop, the script bounds each RPC itself
	role=mirror kinds="dnv" default_kind=dnv class=mirror summary=harness
	add_step measure-unclean "$(q python3 -B dnv/perf/unclean_load.py "${pass_args[@]}")" "${tmo_opt:-3600}" 0
	;;
concat | gate | stripe | blk4k | lab | lab-* | campaign | perf)
	lane=${suite%%-*}
	lane_args=("${pass_args[@]}")
	if [[ $suite == lab-* ]]; then
		flow=${suite#lab-}
		[[ " ${LANE_CASES[lab]} " == *" $flow "* ]] || usage_die "unknown lab flow '$flow' (recorded: ${LANE_CASES[lab]:-none})"
		lane_args=(--only "$flow" "${lane_args[@]}")
	fi
	if lane_sliced "$lane" "${lane_args[@]}"; then
		lane_sliced_args
	fi
	role=${LANE_ROLE[$lane]} kinds="dnv" default_kind=dnv class=${LANE_CLASS[$lane]} summary=cases
	add_step "$suite" "$(q python3 -B "${LANE_SCRIPT[$lane]}" "${lane_args[@]}")" "${tmo_opt:-0}" 0
	if [[ $suite == perf ]]; then
		# the matrix picks the recorded cases (the kit's own default, the layout's, is not read here)
		perf_matrix=
		prev=
		for a in "${lane_args[@]}"; do
			[[ $prev == --matrix ]] && perf_matrix=$a
			[[ $a == --matrix=* ]] && perf_matrix=${a#--matrix=}
			prev=$a
		done
		[[ -n $perf_matrix ]] || usage_die "perf needs --matrix (${!PERF_CASES[*]}) after --: it picks the recorded cases"
		[[ -n ${PERF_CASES[$perf_matrix]+x} ]] || usage_die "unknown perf matrix '$perf_matrix' (${!PERF_CASES[*]})"
		LANE_CASES[perf]=${PERF_CASES[$perf_matrix]}
	fi
	LANE_EXPECT=$(lane_expect "$lane" "${lane_args[@]}")
	if [[ $suite == perf ]]; then
		prev=
		for a in "${lane_args[@]}"; do
			[[ $prev == --layout ]] && PERF_LAYOUT=$a
			[[ $a == --layout=* ]] && PERF_LAYOUT=${a#--layout=}
			prev=$a
		done
	fi
	;;
preflight)
	role=${vm_role:-blobstore} kinds="dnv spdk stock" default_kind= class=${class_opt:-$role} summary=none
	[[ -n $stage ]] || need_stage=0
	;;
clean)
	role=${vm_role:-blobstore} kinds= default_kind= class=$role summary=none need_stage=0
	[[ -z $stage ]] || usage_die "clean needs no stage"
	;;
run)
	role=${vm_role:-blobstore} kinds="dnv spdk stock" default_kind=dnv class=$role summary=run
	((${#pass_args[@]})) || usage_die "run needs a command: vm-run.sh run -- CMD [ARG...]"
	add_step run "$(q "${pass_args[@]}")" "${tmo_opt:-0}" 0
	;;
*) usage_die "unknown suite '$suite'" ;;
esac
case "$suite" in
mirror | mutants | speed | measure-unclean | run | concat | gate | stripe | blk4k | lab | lab-* | campaign | perf) ;;
*) ((${#pass_args[@]} == 0)) || usage_die "suite '$suite' takes no arguments (got: ${pass_args[*]})" ;;
esac
[[ -z $vm_role || $suite == preflight || $suite == clean || $suite == run ]] ||
	usage_die "--vm applies to preflight, clean and run; '$suite' runs on the $role VM"
[[ -z $class_opt || $suite == preflight ]] || usage_die "--class applies to preflight only"

# --- the stage --------------------------------------------------------------------------------------
stage_name=
stage_kind=
if ((need_stage)); then
	if [[ -z $stage ]]; then
		bd=build
		[[ $variant == release ]] && bd=build-rel
		stage=$DNV_ROOT/$bd/stage-$default_kind
	fi
	[[ -d $stage ]] || die "no stage at $stage: build it with 'make stage' (scripts/stage.sh)"
	stage=$(cd "$stage" && pwd -P)
	[[ -f $stage/dnv/stage.env && -f $stage/DNV_SOURCE && -f $stage/dnv/MANIFEST.tsv ]] ||
		die "$stage is not a stage (no dnv/stage.env, DNV_SOURCE or dnv/MANIFEST.tsv)"
	stage_name=${as:-$(dnv_stage_get "$stage" DNV_STAGE_NAME)}
	stage_kind=$(dnv_stage_get "$stage" DNV_STAGE_KIND)
	stage_variant=$(dnv_stage_get "$stage" DNV_STAGE_VARIANT)
	[[ $stage_name =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || die "bad stage name '$stage_name'"
	[[ " $kinds " == *" $stage_kind "* ]] ||
		usage_die "suite '$suite' needs a stage of kind ${kinds// / or }; $stage is a $stage_kind stage"
	case "$suite" in
	f-*) [[ -f $stage/test/lvol/dnv/$script.sh ]] || usage_die "the stage has no test/lvol/dnv/$script.sh" ;;
	mutants) [[ $(dnv_stage_get "$stage" DNV_STAGE_MUTANTS) != 0 ]] || die "the stage has no mutants (make mutants, then make stage)" ;;
	speed) [[ $stage_variant == release ]] || warn "speed on a $stage_variant stage: the recorded numbers are from a release build" ;;
	measure-unclean) [[ $stage_variant == release ]] || warn "measure-unclean on a $stage_variant stage: the sanitizers inflate the CPU part; compare runs of one variant only" ;;
	concat | gate | stripe | blk4k | lab | lab-* | campaign | perf)
		[[ -f $stage/${LANE_SCRIPT[$lane]} ]] || usage_die "the stage has no ${LANE_SCRIPT[$lane]} (scripts/stage-files.txt lists a suite's folder from its milestone on)" ;;
	esac
	if [[ $suite == perf && $stage_variant != release ]]; then
		warn "perf on a $stage_variant stage: the sanitizers inflate every number; measure on a release stage (--variant release)"
	fi
	if [[ $(dnv_stage_get "$stage" DNV_STAGE_DNV_TGT) == stock ]]; then
		warn "this stage's dnv_tgt has the stock lvol stack (WITH_FORK=0): a diagnosis configuration, not a gate"
	fi
fi

addr=$(dnv_vm_addr "$role")
label=$role-vm
vm_stage=
[[ -n $stage_name ]] && vm_stage=$DNV_VM_DIR/stages/$stage_name

# --- logging, locks ---------------------------------------------------------------------------------
RES=
log() {
	say "$*"
	if [[ -n $RES && $DRY != 1 ]]; then printf '%s %s\n' "$(date +%T)" "$*" >> "$RES/session.log"; fi
	return 0
}
tee_session() { # copy stdin to stdout and the session log
	if [[ -n $RES && $DRY != 1 ]]; then tee -a "$RES/session.log"; else cat; fi
}

HOST_LOCK_FD=
lock_host() {
	local dir=$DNV_RESULTS_DIR/.locks key
	key=$(dnv_vm_key "$addr")
	if [[ $DRY == 1 ]]; then
		dnv_show flock -w "$lock_wait" "$dir/$key.lock"
		return 0
	fi
	mkdir -p "$dir"
	exec {HOST_LOCK_FD}> "$dir/$key.lock"
	if ! flock -w "$lock_wait" "$HOST_LOCK_FD"; then
		say "VM-BUSY: the $label is in use by another run of this build host (holder: $(cat "$dir/$key.holder" 2> /dev/null)); retry later"
		exit 75
	fi
	printf '%s stage %s, pid %s, since %s\n' "$suite" "${stage_name:--}" "$$" "$(date -Is)" > "$dir/$key.holder"
}

# The marker /etc/dnv-test-vm (scripts/vm-setup.sh writes it) is what tells a test VM apart. It is
# checked before anything is done on the VM (no directory, lock, deploy or clean without it).
check_marker() {
	local rc=0
	vm_ssh "$addr" 'test -e /etc/dnv-test-vm' || rc=$?
	((rc == 0)) && return 0
	((rc != 255)) || die "cannot reach the $label over ssh (key-based login in batch mode; the address in local.env)"
	die "the $label has no marker /etc/dnv-test-vm, so it is not a dnv test VM; nothing was done there. Prepare it with scripts/vm-setup.sh, or check its address in local.env (DNV_TEST_VM, DNV_TEST_VM_MIRROR)"
}

# The VM's lock: an ssh session that holds flock on DNV_VM_DIR/vm.lock until its stdin closes
# (release_vm_lock, or this script's end; a broken connection releases it too). The session ignores
# INT, TERM and HUP (ssh keeps signals it finds ignored), so that a Ctrl-C or a TERM to the process
# group cannot release the VM before on_exit has stopped and cleaned the run; and it does not keep
# this host's lock file open.
VMLOCK_FD=
VMLOCK_PID=
VMLOCK_HELD=0
VMLOCK_STATUS=
lock_vm() {
	local cmd deadline text
	cmd="sudo mkdir -p $(q "$DNV_VM_DIR") && { sudo flock -w $lock_wait $(q "$DNV_VM_DIR/vm.lock") sh -c 'echo dnv-vm-locked; exec cat > /dev/null' || echo dnv-vm-busy; }"
	if [[ $DRY == 1 ]]; then
		printf '+ ssh %s %s   (held until the end)\n' "$addr" "$cmd"
		return 0
	fi
	VMLOCK_STATUS=$DNV_RESULTS_DIR/.locks/$(dnv_vm_key "$addr").vm.$$
	: > "$VMLOCK_STATUS"
	exec {VMLOCK_FD}> >(
		trap '' INT TERM HUP
		exec ssh "${DNV_SSH[@]}" "$addr" "$cmd" > "$VMLOCK_STATUS" 2>&1 {HOST_LOCK_FD}>&-
	)
	VMLOCK_PID=$!
	deadline=$((SECONDS + lock_wait + 120))
	while :; do
		if grep -qx dnv-vm-locked "$VMLOCK_STATUS"; then
			VMLOCK_HELD=1
			rm -f "$VMLOCK_STATUS"
			VMLOCK_STATUS=
			return 0
		fi
		grep -qx dnv-vm-busy "$VMLOCK_STATUS" && break
		kill -0 "$VMLOCK_PID" 2> /dev/null || break
		((SECONDS < deadline)) || break
		sleep 0.3
	done
	text=$(cat "$VMLOCK_STATUS")
	release_vm_lock
	if [[ $text == *dnv-vm-busy* ]]; then
		say "VM-BUSY: the $label's lock ($DNV_VM_DIR/vm.lock) is held by another build host; retry later"
		exit 75
	fi
	die "cannot lock the $label over ssh: ${text:-no answer}"
}
release_vm_lock() {
	[[ -n $VMLOCK_FD ]] || return 0
	exec {VMLOCK_FD}>&-
	VMLOCK_FD=
	# not acquired (yet): the VM side may wait in flock for up to lock_wait seconds and would not
	# notice the end of its input before; end the session here (KILL: it ignores TERM)
	((VMLOCK_HELD)) || kill -KILL "$VMLOCK_PID" 2> /dev/null || true
	# the ssh session ends once the VM has seen the end of its input (bash >= 5.1 can wait for it)
	wait "$VMLOCK_PID" 2> /dev/null || true
	VMLOCK_PID=
	VMLOCK_HELD=0
	if [[ -n $VMLOCK_STATUS ]]; then
		rm -f "$VMLOCK_STATUS"
		VMLOCK_STATUS=
	fi
}

# --- VM steps ---------------------------------------------------------------------------------------
vm_clean() {
	local rc=0
	if [[ -n $vm_stage && $DEPLOYED == 1 ]]; then
		vm_ssh "$addr" "sudo bash $(q "$vm_stage/dnv/scripts/vm/clean.sh") --vm-dir $(q "$DNV_VM_DIR")${clean_args[*]:+ ${clean_args[*]}}" 2>&1 | tee_session || rc=$?
	else
		vm_script "$addr" "$DNV_ROOT/scripts/vm/clean.sh" --vm-dir "$DNV_VM_DIR" "${clean_args[@]}" 2>&1 | tee_session || rc=$?
	fi
	return $rc
}

DEPLOYED=0
# The stage's DNV_SOURCE line and the SHA-256 of its dnv/MANIFEST.tsv, read once, just before the
# deploy; the copy on the VM must match both (check_vm_stage). out.log and summary.txt name this
# source, not what the local stage holds later (a 'make stage' may replace it during a run).
STAGE_SOURCE=
STAGE_SUM=
manifest_sum() { sha256sum < "$1/dnv/MANIFEST.tsv" | cut -c1-64; }
deploy_stage() {
	STAGE_SOURCE=$(cat "$stage/DNV_SOURCE")
	STAGE_SUM=$(manifest_sum "$stage")
	if ((!deploy)); then
		log "using the stage already on the VM ($vm_stage)"
	else
		log "deploying $stage_name to the $label ($vm_stage)"
		vm_ssh "$addr" "sudo mkdir -p $(q "$DNV_VM_DIR/stages" "$DNV_VM_DIR/runs")"
		dnv_rsync -aH --delete --no-owner --no-group "$stage/" "$addr:$vm_stage/" 2>&1 | tee_session ||
			die "deploying the stage failed (rsync; is rsync installed on the VM? scripts/vm-setup.sh)"
		[[ $DRY == 1 || $(manifest_sum "$stage") == "$STAGE_SUM" ]] ||
			die "the stage $stage changed while it was being deployed (a 'make stage' at the same time?); run again"
	fi
	check_vm_stage
	DEPLOYED=1
}
# check_vm_stage: the stage on the VM must be the one read above (same DNV_SOURCE, same manifest)
check_vm_stage() {
	local cmd out vm_sum vm_src
	cmd="sudo sha256sum $(q "$vm_stage/dnv/MANIFEST.tsv") && sudo cat $(q "$vm_stage/DNV_SOURCE")"
	if [[ $DRY == 1 ]]; then
		vm_ssh "$addr" "$cmd"
		return 0
	fi
	out=$(vm_ssh "$addr" "$cmd") || die "the stage $stage_name is not on the $label ($vm_stage: no dnv/MANIFEST.tsv or DNV_SOURCE); deploy it (without --no-deploy)"
	vm_sum=$(head -n 1 <<< "$out" | cut -c1-64)
	vm_src=$(tail -n +2 <<< "$out")
	if [[ $vm_sum != "$STAGE_SUM" || $vm_src != "$STAGE_SOURCE" ]]; then
		log "on the $label: $vm_src (manifest sha256 $vm_sum)"
		log "here:         $STAGE_SOURCE (manifest sha256 $STAGE_SUM)"
		die "the stage $stage_name on the $label differs from $stage (above); deploy it (without --no-deploy), or name another with --as"
	fi
	log "the stage on the $label is $stage: $vm_src (manifest sha256 $vm_sum)"
}

PREFLIGHT_OUT=
run_preflight() {
	local rc=0
	local more=
	# perf: the layout the run names, as the run sees it (relative to the stage on the VM)
	[[ $class == perf && -n $PERF_LAYOUT ]] && more=" --layout $(q "$PERF_LAYOUT")"
	if [[ -n $vm_stage ]]; then
		PREFLIGHT_OUT=$(vm_ssh "$addr" "sudo bash $(q "$vm_stage/dnv/scripts/vm/preflight.sh") --class $class --vm-dir $(q "$DNV_VM_DIR") --stage $(q "$vm_stage")$more" 2>&1) || rc=$?
	else
		PREFLIGHT_OUT=$(vm_script "$addr" "$DNV_ROOT/scripts/vm/preflight.sh" --class "$class" --vm-dir "$DNV_VM_DIR" 2>&1) || rc=$?
	fi
	printf '%s\n' "$PREFLIGHT_OUT" | tee_session
	return $rc
}

# copy_missing_libs: the libraries the preflight reported missing, from this build host into the
# deployed stage's dnv/extra-lib (the run wrapper puts that directory on LD_LIBRARY_PATH)
copy_missing_libs() {
	local -A want=()
	local tag soname file path dir
	while read -r _ tag soname file; do
		[[ $tag == MISSING-LIB ]] && want[$soname]=$file
	done <<< "$PREFLIGHT_OUT"
	((${#want[@]})) || return 1
	dir=$RES/extra-lib
	mkdir -p "$dir"
	for soname in "${!want[@]}"; do
		path=$(ldd "$stage/${want[$soname]}" 2> /dev/null | awk -v l="$soname" '$1 == l && $2 == "=>" { print $3 }')
		[[ $path == /* && -f $path ]] || { log "the build host does not resolve $soname either"; return 1; }
		cp -L "$path" "$dir/$soname"
		log "copying $soname ($path) to the VM's dnv/extra-lib"
	done
	dnv_rsync -a --no-owner --no-group "$dir/" "$addr:$vm_stage/dnv/extra-lib/" 2>&1 | tee_session
}

# run_step INDEX OUTDIR: one run through the stage's wrapper; sets STEP_RC, STEP_SECS and
# STEP_COLL (1: the VM's run directory was collected into OUTDIR/vm)
STEP_RC=0
STEP_SECS=0
STEP_COLL=0
run_step() {
	local i=$1 out=$2 vm_run remote e t0
	vm_run=$DNV_VM_DIR/runs/$TS-$suite
	((${#STEP_NAME[@]} == 1)) || vm_run=$vm_run-${STEP_NAME[i]}
	remote="sudo bash $(q "$vm_stage/dnv/scripts/vm/run.sh") --run-dir $(q "$vm_run") --timeout ${STEP_TMO[i]}"
	((STEP_LOGS[i])) && remote+=" --dnvtest-logs"
	for e in ${STEP_ENV[i]} "${user_env[@]}"; do remote+=" --env $(q "$e")"; done
	remote+=" -- ${STEP_CMD[i]}"
	log "run ${STEP_NAME[i]}: ${STEP_CMD[i]} (timeout ${STEP_TMO[i]}s, 0 = none)"
	t0=$(date +%s)
	if [[ $DRY == 1 ]]; then
		vm_ssh "$addr" "$remote"
		dnv_rsync -a "$addr:$vm_run/" "$out/vm/"
		((keep_vm_run)) || vm_ssh "$addr" "sudo rm -rf $(q "$vm_run")"
		STEP_RC=0 STEP_SECS=0 STEP_COLL=1
		return 0
	fi
	mkdir -p "$out"
	printf '== %s %s on the %s, stage %s: %s\n' "$(date -Is)" "${STEP_NAME[i]}" "$label" "$stage_name" "$STAGE_SOURCE" > "$out/out.log"
	# ssh in the background, writing out.log itself (tail shows it here), so that an interrupt
	# reaches this script at once and on_exit can stop the run on the VM. It inherits both locks on
	# purpose: should this script be killed outright, the run goes on and keeps the VM locked.
	CUR_VM_RUN=$vm_run CUR_OUT=$out
	ssh -n "${DNV_SSH[@]}" "$addr" "$remote" >> "$out/out.log" 2>&1 &
	RUN_SSH_PID=$!
	tail -n +2 -s 0.5 -f --pid="$RUN_SSH_PID" "$out/out.log" &
	RUN_TAIL_PID=$!
	STEP_RC=0
	wait "$RUN_SSH_PID" || STEP_RC=$?
	RUN_SSH_PID=
	wait "$RUN_TAIL_PID" || true
	RUN_TAIL_PID=
	CUR_VM_RUN= CUR_OUT=
	STEP_SECS=$(($(date +%s) - t0))
	printf '== exit %s after %s s\n' "$STEP_RC" "$STEP_SECS" >> "$out/out.log"
	STEP_COLL=0
	if dnv_rsync -a "$addr:$vm_run/" "$out/vm/" 2>&1 | tee_session; then
		STEP_COLL=1
		((keep_vm_run)) || vm_ssh "$addr" "sudo rm -rf $(q "$vm_run")" || true
	else
		log "collecting $vm_run from the VM failed; it stays there (the run counts as failed: its logs were not checked)"
	fi
	log "${STEP_NAME[i]}: exit $STEP_RC after $STEP_SECS s"
}

# --- summary ----------------------------------------------------------------------------------------
# results_of FILE: "case status" for every DNV-RESULT line (the last line of a case wins)
results_of() { awk '$1 == "DNV-RESULT" { print $2, $3 }' "$1" 2> /dev/null; }

VERDICT=0
summarize() {
	local s=$RES/summary.txt i out n
	{
		echo "# suite $suite on the $label, stage $stage_name ($(date -Is))"
		echo "# source: $STAGE_SOURCE"
		echo "# stage manifest sha256: $STAGE_SUM (the stage on the VM matched it before the run)"
		((${#user_env[@]})) && echo "# env: ${user_env[*]}"
	} > "$s"
	local -A got=()
	local -a order=()
	local bad=0 c st exp line
	local -a failed_steps=()
	for i in "${!STEP_NAME[@]}"; do
		out=${STEP_DIR[i]}
		case "$summary" in
		cases)
			echo "## ${STEP_NAME[i]} exit=${STEP_RCS[i]} seconds=${STEP_SECONDS[i]}" >> "$s"
			if ! grep -h '^DNV-RESULT ' "$out/out.log" >> "$s" 2> /dev/null; then echo "(no DNV-RESULT lines)" >> "$s"; fi
			while read -r c st; do
				[[ -n ${got[$c]+x} ]] || order+=("$c")
				got[$c]=$st
			done < <(results_of "$out/out.log")
			if [[ ${STEP_RCS[i]} != 0 ]]; then
				bad=1
				failed_steps+=("${STEP_NAME[i]}(exit ${STEP_RCS[i]})")
			fi
			local tf
			while IFS= read -r -d '' tf; do
				echo "### ${tf#"$out"/}" >> "$s"
				cat "$tf" >> "$s"
			done < <(find "$out/vm/harness" -name summary.txt -print0 2> /dev/null | sort -z)
			;;
		fsuite)
			echo "## ${STEP_NAME[i]} exit=${STEP_RCS[i]} seconds=${STEP_SECONDS[i]}" >> "$s"
			if ! grep -h '^DNV-RESULT ' "$out/out.log" >> "$s" 2> /dev/null; then echo "(no DNV-RESULT lines)" >> "$s"; fi
			while read -r c st; do
				[[ -n ${got[$c]+x} ]] || order+=("$c")
				got[$c]=$st
			done < <(results_of "$out/out.log")
			if [[ ${STEP_RCS[i]} != 0 ]] && [[ $stage_kind != stock || ${STEP_RCS[i]} != 1 ]]; then
				bad=1
				failed_steps+=("${STEP_NAME[i]}(exit ${STEP_RCS[i]})")
			fi
			;;
		spdk)
			n=$(grep -c 'END TEST' "$out/out.log" 2> /dev/null || true)
			exp=${SPDK_END_TESTS[${STEP_NAME[i]}]}
			echo "## ${STEP_NAME[i]} exit=${STEP_RCS[i]} end_tests=$n (recorded $exp) seconds=${STEP_SECONDS[i]}" >> "$s"
			[[ ${STEP_RCS[i]} == 0 && $n == "$exp" ]] || bad=1
			;;
		harness | run)
			echo "## ${STEP_NAME[i]} exit=${STEP_RCS[i]} seconds=${STEP_SECONDS[i]}" >> "$s"
			[[ ${STEP_RCS[i]} == 0 ]] || bad=1
			local f found=0
			while IFS= read -r -d '' f; do
				echo "### ${f#"$out"/}" >> "$s"
				cat "$f" >> "$s"
				found=1
			done < <(find "$out/vm/harness" -name summary.txt -print0 2> /dev/null | sort -z)
			if ((found)); then
				:
			elif grep -q '^mutant  *verdict' "$out/out.log" 2> /dev/null; then
				# run_mutants.py: its closing report (table, per-mutant details, counts)
				echo "### the mutants report of out.log" >> "$s"
				awk '/^mutant  *verdict/ { buf = ""; on = 1 } on { buf = buf $0 "\n" } END { printf "%s", buf }' \
					"$out/out.log" >> "$s"
			elif grep -q '^SPEED ' "$out/out.log" 2> /dev/null; then
				# test_speed.py: every SPEED line (status and summary numbers per item)
				echo "### SPEED lines of out.log" >> "$s"
				grep '^SPEED ' "$out/out.log" >> "$s" || true
				{ grep -E '^results: ' "$out/out.log" || true; } | tail -n 1 >> "$s"
			elif grep -q '^UNCLEAN' "$out/out.log" 2> /dev/null; then
				# perf/unclean_load.py stopped before it wrote its summary.txt: its lines so far
				echo "### UNCLEAN lines of out.log" >> "$s"
				grep -E '^(UNCLEAN|DNV-RESULT )' "$out/out.log" >> "$s" || true
				{ grep -E '^results: ' "$out/out.log" || true; } | tail -n 1 >> "$s"
			else
				echo "### last 40 lines of out.log" >> "$s"
				tail -n 40 "$out/out.log" >> "$s"
			fi
			;;
		esac
	done

	# expected cases of the F-suite (fork: every case PASS; stock: STOCK_EXPECTED) and of a lane
	# suite (LANE_CASES, narrowed by --only: every case PASS)
	if [[ $summary == fsuite || $summary == cases ]]; then
		local -a expected=()
		local -A want=()
		for i in "${!STEP_NAME[@]}"; do
			if [[ $summary == cases ]]; then
				for c in $LANE_EXPECT; do want[$c]=PASS; done
			elif [[ $stage_kind == stock ]]; then
				for c in "${!STOCK_EXPECTED[@]}"; do [[ $c == "${STEP_NAME[i]}".* ]] && want[$c]=${STOCK_EXPECTED[$c]}; done
			else
				for c in ${FSUITE_CASES[${STEP_NAME[i]}]:-}; do want[${STEP_NAME[i]}.$c]=PASS; done
			fi
		done
		((${#want[@]} == 0)) || mapfile -t expected < <(printf '%s\n' "${!want[@]}" | LC_ALL=C sort)
		local match=0 mism=0 missing=0 extra=0 npass=0 nfail=0 ninc=0
		for c in "${order[@]}"; do
			case "${got[$c]}" in PASS) npass=$((npass + 1)) ;; FAIL) nfail=$((nfail + 1)) ;; *) ninc=$((ninc + 1)) ;; esac
		done
		{
			echo "# cases: ${#order[@]} reported (PASS $npass, FAIL $nfail, other $ninc); ${#expected[@]} expected"
			for c in "${expected[@]}"; do
				if [[ -z ${got[$c]+x} ]]; then
					echo "#   MISSING   $c (expected ${want[$c]})"
					missing=$((missing + 1))
				elif [[ ${got[$c]} == "${want[$c]}" ]]; then
					match=$((match + 1))
				else
					echo "#   DIFFERS   $c: ${got[$c]}, expected ${want[$c]}"
					mism=$((mism + 1))
				fi
			done
			for c in "${order[@]}"; do
				[[ -n ${want[$c]+x} ]] || {
					echo "#   UNEXPECTED $c ${got[$c]}"
					extra=$((extra + 1))
				}
			done
			echo "# expected outcome: $match of ${#expected[@]} as expected ($mism differ, $missing missing, $extra unexpected)"
			if ((${#failed_steps[@]})); then
				echo "# scripts that did not finish as expected: ${failed_steps[*]}"
			else
				echo "# scripts: ${#STEP_NAME[@]} run, each finished as expected"
			fi
		} >> "$s"
		((match == ${#expected[@]} && mism == 0 && missing == 0 && extra == 0)) || bad=1
		((${#expected[@]})) || bad=1
	fi

	# logs that the scan below cannot see fail the run: a step whose run directory was not collected,
	# an F-suite step without the targets' logs (every F-suite script writes them; dnvtest-logs/)
	local -a uncollected=()
	for i in "${!STEP_NAME[@]}"; do
		if [[ ${STEP_COLLECTED[i]} != 1 ]]; then
			uncollected+=("${STEP_NAME[i]}: collecting the VM's run directory failed (it stays on the VM)")
		elif ((STEP_LOGS[i])) && [[ ! -d ${STEP_DIR[i]}/vm/dnvtest-logs ]]; then
			uncollected+=("${STEP_NAME[i]}: no dnvtest-logs/ in the collected run directory")
		fi
	done
	{
		echo "# logs collected from the VM: $((${#STEP_NAME[@]} - ${#uncollected[@]})) of ${#STEP_NAME[@]} step(s)"
		for line in "${uncollected[@]}"; do echo "#   NOT COLLECTED (so not scanned for sanitizer reports) ${line}"; done
	} >> "$s"
	((${#uncollected[@]} == 0)) || bad=1

	# sanitizer reports anywhere in the collected logs. -a: a NUL byte must not hide a log (grep -I
	# would skip the whole file); binary files are left out by name instead (the sanitizer runtimes
	# hold the report texts as literals)
	local -a scan=(-r -a -E -e "$SANITIZER_RE" --exclude=summary.txt --exclude=session.log
		--exclude-dir=extra-lib --exclude='*.so' --exclude='*.so.[0-9]*' --exclude='*.tar.gz' --exclude='*.tgz'
		--exclude=core --exclude='core.[0-9]*' --exclude='*.core' --exclude='*.img' --exclude='*.bin' -- "$RES")
	local -a hits=()
	mapfile -t hits < <(LC_ALL=C grep -n "${scan[@]}" 2> /dev/null | head -n 20 | tr -d '\000' | cut -c1-400)
	local nsan
	nsan=$( (LC_ALL=C grep -h "${scan[@]}" 2> /dev/null || true) | wc -l)
	{
		echo "# sanitizer report lines in the logs: $nsan"
		for line in "${hits[@]}"; do echo "#   ${line#"$RES"/}"; done
	} >> "$s"
	if ((nsan > 0)); then
		case "$suite" in
		stock-baseline | mutants) echo "# (reported only: stock code and mutants may trip the sanitizers)" >> "$s" ;;
		*) bad=1 ;;
		esac
	fi
	if ((bad)); then echo "# VERDICT: FAIL" >> "$s"; else echo "# VERDICT: PASS" >> "$s"; fi
	VERDICT=$bad
	cat "$s"
}

# --- go ---------------------------------------------------------------------------------------------
IN_RUN=0
CUR_VM_RUN=
CUR_OUT=
RUN_SSH_PID=
RUN_TAIL_PID=
on_exit() {
	local rc=$?
	trap - INT TERM
	if [[ -n $RUN_SSH_PID ]]; then kill "$RUN_SSH_PID" 2> /dev/null; fi
	if [[ -n $RUN_TAIL_PID ]]; then kill "$RUN_TAIL_PID" 2> /dev/null; fi
	if [[ -n $CUR_VM_RUN ]]; then
		# stop the wrapper on the VM (it passes the TERM on to the test's process group) and wait
		# until it is gone: the test's own cleanup (its EXIT trap, under timeout -k 60) and the
		# wrapper's copy of the logs come first; only then collect, clean and unlock
		log "interrupted: stopping the run on the VM (waiting up to 75 s for its cleanup)"
		if vm_ssh "$addr" "f=$(q "$CUR_VM_RUN/wrapper.pid"); if [ -f \$f ]; then p=\$(cat \$f); sudo kill -TERM \$p 2> /dev/null; i=0; while [ \$i -lt 75 ] && [ -d /proc/\$p ]; do sleep 1; i=\$((i + 1)); done; [ -d /proc/\$p ] && echo dnv-run-still-running; fi" 2> /dev/null |
			grep -q dnv-run-still-running; then
			log "interrupted: the run on the VM was still running after 75 s; collecting and cleaning anyway"
		fi
		# keep what the run wrote so far
		if [[ -n $CUR_OUT ]] && dnv_rsync -a "$addr:$CUR_VM_RUN/" "$CUR_OUT/vm/" > /dev/null 2>&1; then
			((keep_vm_run)) || vm_ssh "$addr" "sudo rm -rf $(q "$CUR_VM_RUN")" > /dev/null 2>&1 || true
			log "interrupted: the run's files so far are in $CUR_OUT/vm"
		fi
		echo "== interrupted" >> "$CUR_OUT/out.log" 2> /dev/null || true
	fi
	if ((IN_RUN)); then
		IN_RUN=0
		log "interrupted: cleaning the VM"
		vm_clean > /dev/null 2>&1 || true
	fi
	release_vm_lock
	exit $rc
}
trap on_exit EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

lock_host
check_marker
lock_vm
TS=$(date +%Y%m%d-%H%M%S)
RES=$DNV_RESULTS_DIR/$TS-$label-${stage_name:+$stage_name-}$suite
if [[ $DRY == 1 ]]; then
	say "dry run: results would go to $RES"
else
	mkdir -p "$RES"
fi
log "suite $suite on the $label${stage_name:+, stage $stage_name ($stage)}; results in $RES"

case "$suite" in
clean)
	rc=0
	vm_clean || rc=$?
	exit $rc
	;;
esac

IN_RUN=1
if [[ -n $vm_stage ]]; then deploy_stage; fi
vm_clean || die "the clean step failed on the $label (output above)"
if [[ $DRY != 1 ]]; then
	if ! run_preflight; then
		if ((copy_libs)) && copy_missing_libs && run_preflight; then
			log "preflight passes with the copied libraries"
		else
			IN_RUN=0
			[[ $suite == preflight ]] && exit 1
			die "the $label does not qualify for the $class suites (preflight above); nothing was run"
		fi
	fi
else
	run_preflight || true
fi
if [[ $suite == preflight ]]; then
	IN_RUN=0
	log "preflight passed"
	exit 0
fi

STEP_DIR=() STEP_RCS=() STEP_SECONDS=() STEP_COLLECTED=()
for i in "${!STEP_NAME[@]}"; do
	if ((${#STEP_NAME[@]} > 1)); then
		STEP_DIR[i]=$RES/${STEP_NAME[i]}
		((i == 0)) || vm_clean > /dev/null || log "clean before ${STEP_NAME[i]} reported a problem"
	else
		STEP_DIR[i]=$RES
	fi
	run_step "$i" "${STEP_DIR[i]}"
	STEP_RCS[i]=$STEP_RC STEP_SECONDS[i]=$STEP_SECS STEP_COLLECTED[i]=$STEP_COLL
done
vm_clean || log "the clean step after the run reported a problem (output above)"
IN_RUN=0

if [[ $DRY == 1 ]]; then
	say "dry run: nothing ran"
	exit 0
fi
summarize
if ((VERDICT)); then
	log "suite $suite: FAIL (summary: $RES/summary.txt)"
	exit 1
fi
# A passing run's disk images are not kept: the logs say what ran (a failed run keeps them)
mapfile -d '' imgs < <(find "$RES" -type f -name '*.img' -print0 2> /dev/null || true)
if ((${#imgs[@]} > 0)); then
	img_bytes=$(du -cb "${imgs[@]}" 2> /dev/null | tail -n 1 | cut -f 1) || img_bytes=
	# a failed delete costs disk only: the verdict and the exit status stay the run's
	rm -f -- "${imgs[@]}" || log "could not delete every disk image of this passing run"
	log "deleted ${#imgs[@]} disk image(s) (${img_bytes:-?} bytes) from the results of this passing run"
fi
log "suite $suite: PASS (summary: $RES/summary.txt)"
exit 0

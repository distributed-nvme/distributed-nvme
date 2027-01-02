#!/usr/bin/env bash
#
# lanelib.sh — the Go side's lane harness: what a Go-driven suite needs to run
# dnv_tgt on the lane, the test machine SPDK runs on (never this build host).
# Sourced, not run, by integtest/tgtconform/run_lane.sh and the other suites
# that start dnv_tgt there.
#
# It stands on the data plane's own scripts and shares their files: the
# lane's address, DNV_VM_DIR, DNV_RESULTS_DIR, DNV_SSH_OPTS and
# DNV_LOCK_WAIT come from the environment or the ignored dataplane/local.env
# (dataplane/scripts/lib/common.sh, dnv_load_env); the locks are the ones
# dataplane/scripts/vm-run.sh takes, so that a suite of this harness and a
# data-plane suite never use the lane at once; nothing runs on a machine
# without the test-machine marker /etc/dnv-test-vm. No tracked file names a
# machine: the lane is the argument of lane_init, else DNV_TEST_VM.
#
# A suite calls, in this order:
#   lane_init [DEST]      read the settings; DEST (an ssh destination) wins
#                         over DNV_TEST_VM, and the data plane's scripts see it;
#                         installs the exit handler (lane_on_exit)
#   lane_stage            make -C dataplane stage: both builds of dnv_tgt into
#                         the dnv stage of the variant LANE_STAGE_VARIANT
#                         (LANE_NO_STAGE=1 uses the stage as it is)
#   lane_deploy           dataplane/scripts/vm-run.sh --stage build/stage-dnv
#                         preflight: the stage to the lane, and the lane checked;
#                         exit 75 when the lane stays in use by another run
#   lane_lock             the build host's lock and the lane's, held until the
#                         suite exits; exit 75 when the lane stays in use
#   lane_check_stage      the stage on the lane is the one deployed
#   lane_hugepages_reserve [COUNT [NEED]]
#                         the 2 MiB pool: the marker's count (else COUNT, else
#                         4096), and at least NEED pages, after a sync, dropped
#                         caches and compaction, up to 6 tries
#   lane_prepare          the run's folder on the lane, LANE_DIR
#                         ($DNV_VM_DIR/go/<suite>-<run>), with the role configs
#                         deploy/dnv/dnv-tgt-dn.json and dnv-tgt-cn.json and the
#                         SPDK host's config dnv-tgt-host.json (LANE_HOST_CONFIG)
# and then, as it needs:
#   lane_tgt_start NAME BUILD ROLE MASK MEM [ARG...]
#                         a dnv_tgt as root: the BUILD's binary (test or
#                         product), --json the ROLE's config (dn, cn or host),
#                         its own -r socket LANE_DIR/NAME.sock, the core mask
#                         MASK (disjoint from every other dnv_tgt's), -s MEM
#                         MiB, --no-pci unless an ARG is given (PCI
#                         addresses), then ARG; it returns once
#                         framework_wait_init answers on the socket
#   lane_tgt_register NAME BIN DIR STEM
#                         a dnv_tgt another script started (lanesuite.sh), its
#                         files DIR/STEM.pid, .rc, .log and .sock, for
#                         lane_tgt_sock, lane_tgt_stop and the release
#   lane_tgt_forget NAME  a dnv_tgt that no longer runs (killed on purpose):
#                         the release does not stop it
#   lane_tgt_sock NAME    the socket of a started dnv_tgt
#   lane_tgt_stop NAME    SIGTERM, SIGKILL after 60 s; fails on a hang, on an
#                         exit status other than 0 (a supervisor beside each
#                         dnv_tgt records it), or on a sanitizer report in its
#                         log
#   lane_role_env ROLE    LANE_MASK and LANE_MEM from deploy/dnv/dnv-tgt-ROLE.env
#   lane_run CMD...       a command on the lane as the ssh user; lane_sudo as root
#   lane_sudo_cmd CMD...  LANE_CMD, the ssh command line of lane_sudo CMD
#   lane_wait_logged FILE CMD...
#                         a long command (LANE_CMD) in the background, its
#                         output into FILE and shown as it comes, so that a
#                         signal's trap runs at once rather than when it ends
#   lane_copy DEST SRC... files to DEST on the lane (rsync, as root)
#   lane_fetch_logs       the run folder's logs, at any depth, into LANE_LOCAL
#   lane_residue_check    no SPDK process left, 0 hugepages
#   lane_need_jq          jq on this machine for the suite's own use: the
#                         gojq of integtest/bin when there is none
#   lane_fail_report STAGE TRACE REASON...
#                         the failure report integtest/runner.sh reads, and
#                         LANE_FAIL_STAGE
#   lane_fail_now REASON...
#                         that report at the stage the suite is in,
#                         LANE_STAGE_NOW, unless it keeps none or a report
#                         came before in this shell
#   lane_cleanup_only [ADDR PORT...]
#                         a suite's --cleanup-only, in place of everything
#                         after lane_init: the lane taken, what an earlier run
#                         of the suite left removed (LANE_SWEEP_SCRIPT, then
#                         LANE_CLEAN_SCRIPT)
# The exit handler, also on INT, TERM and HUP, ends the long command it waits
# for, stops every dnv_tgt started, kills what is left below DNV_VM_DIR and
# removes SPDK's files (the stage's dnv/scripts/vm/clean.sh, or with
# LANE_KEEP_KERNEL_HOST=1 the harness's own clean, LANE_CLEAN_SCRIPT, which
# leaves the kernel's NVMe controllers alone), gives the hugepage pool back
# (0 pages), fetches the logs, checks the residue, releases the locks, and
# prints the folder of the logs on a line of its own, LANE_LOGS=<folder>,
# which integtest/runner.sh reads. Before that line a failed run prints
# "exit <status>; failing stage '<stage>'", the stage line the runner reads,
# for LANE_FAIL_STAGE, else for the stage the suite is in, LANE_STAGE_NOW (no
# line when both are empty). The failure report the stage line goes with
# (lane_fail_report) comes from the suite, and from the harness at
# LANE_STAGE_NOW on a lane_die, a signal or a lane in use (exit 75), unless a
# report came before in this shell, so that the first failure stays the one
# named; a run whose steps passed but whose release finds residue reports the
# stage "the release". A run that deployed but never took the lane (its preflight or its lock
# failed, or a signal came first) still gives back the pool the preflight's
# clean step raised: it takes the lane for that, waiting up to
# LANE_RELEASE_LOCK_WAIT seconds, and leaves the pool to the run that holds the
# lane otherwise, as a run that found the lane in use (exit 75) does. A suite's
# exit status becomes 1 when that release finds residue.
#
# Settings a suite may change before lane_init:
#   LANE_PROG             the name in messages (the suite's)
#   LANE_SUITE            the name of the suite's folder of logs under
#                         integtest/bin/lane/ (LANE_PROG without .sh)
#   LANE_STAGE_VARIANT    the variant lane_stage builds: debug (the default:
#                         make -C dataplane stage) or release (make -C
#                         dataplane VARIANT=release stage, whose product build
#                         is the dnv_tgt a release carries)
#   LANE_STAGE_REL        the stage, relative to dataplane/ (build/stage-dnv;
#                         build-rel/stage-dnv with LANE_STAGE_VARIANT=release)
#   LANE_TEST_TGT_REL     the test build in a stage (build/bin/dnv_tgt)
#   LANE_PRODUCT_TGT_REL  the product build in a stage
#                         (dnv/build/product/bin/dnv_tgt)
#   LANE_TGT_STOP_S       seconds a dnv_tgt gets after SIGTERM (60, as the unit's
#                         TimeoutStopSec)
#   LANE_RELEASE_LOCK_WAIT
#                         seconds the exit handler waits for the lane when it
#                         gives back the pool of a run that never took it (15)
#   LANE_KEEP_KERNEL_HOST 1: the deploy runs vm-run.sh --keep-kernel-hosts,
#                         whose clean steps leave the kernel's NVMe controllers
#                         connected, and the release cleans with
#                         LANE_CLEAN_SCRIPT, which never runs nvme
#                         disconnect-all (the lane's kernel is the build
#                         host's too) and needs no deployed stage; 0 (the
#                         default): the deploy as it is, and the release with
#                         the stage's clean.sh
#
# Set by a suite as it goes, once this file is sourced:
#   LANE_STAGE_NOW        the stage the suite is in, which the harness's own
#                         failure reports and the exit handler name (empty,
#                         the default: the suite keeps none, and the harness
#                         reports nothing for it)
#   LANE_TRACE_NOW        that stage's trace id (- when empty)

LANE_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
LANE_DATAPLANE=$LANE_ROOT/dataplane
LANE_PROG=${LANE_PROG:-lanelib}
LANE_STAGE_VARIANT=${LANE_STAGE_VARIANT:-debug}
case $LANE_STAGE_VARIANT in
debug) LANE_STAGE_REL=${LANE_STAGE_REL:-build/stage-dnv} ;;
release) LANE_STAGE_REL=${LANE_STAGE_REL:-build-rel/stage-dnv} ;;
*)
	printf '%s: ERROR: LANE_STAGE_VARIANT is %s, want debug or release\n' "$LANE_PROG" "$LANE_STAGE_VARIANT" >&2
	exit 2
	;;
esac
LANE_TEST_TGT_REL=${LANE_TEST_TGT_REL:-build/bin/dnv_tgt}
LANE_PRODUCT_TGT_REL=${LANE_PRODUCT_TGT_REL:-dnv/build/product/bin/dnv_tgt}
LANE_TGT_STOP_S=${LANE_TGT_STOP_S:-60}
LANE_RELEASE_LOCK_WAIT=${LANE_RELEASE_LOCK_WAIT:-15}
LANE_KEEP_KERNEL_HOST=${LANE_KEEP_KERNEL_HOST:-0}
# The sanitizer and assert lines that fail a dnv_tgt's run (as vm-run.sh's
# SANITIZER_RE).
LANE_SANITIZER_RE="ERROR: AddressSanitizer|ERROR: LeakSanitizer|AddressSanitizer:DEADLYSIGNAL|SUMMARY: (AddressSanitizer|UndefinedBehaviorSanitizer|LeakSanitizer)|runtime error:|Assertion [\`'].*' failed"

LANE=
LANE_DIR=
LANE_LOCAL=
LANE_VM_STAGE=
LANE_STAGE=
LANE_STAGE_SUM=
LANE_TGTS=()
# LANE_TGT_BIN is the binary of each dnv_tgt started, by name; LANE_TGT_DIR
# and LANE_TGT_STEM the folder and the base name of its files (LANE_DIR and
# the name unless lane_tgt_register says otherwise).
declare -gA LANE_TGT_BIN=() LANE_TGT_DIR=() LANE_TGT_STEM=()
LANE_RELEASED=0
# LANE_HELD is 1 while this harness holds the lane's lock: only then does its
# release stop and clean anything on the lane.
LANE_HELD=0
# LANE_DEPLOYED is 1 once lane_deploy has started vm-run.sh, whose preflight
# raises the hugepage pool; LANE_BUSY is 1 once this run found the lane in use
# by another, which then owns the pool.
LANE_DEPLOYED=0
LANE_BUSY=0
# LANE_BG_PID and LANE_BG_TAIL are the long command lane_wait waits for and
# the tail that shows its output: the exit handler ends them.
LANE_BG_PID=
LANE_BG_TAIL=
LANE_CMD=()
# LANE_FAIL_STAGE is the stage a failed run failed at, once lane_fail_report
# named it in this shell (a report printed in a command substitution sets it
# in that subshell alone): the exit handler names it again on the runner's
# stage line, and names LANE_STAGE_NOW when it is empty. LANE_STAGE_NOW and
# LANE_TRACE_NOW are the stage the suite is in and its trace id (the header).
LANE_FAIL_STAGE=
LANE_STAGE_NOW=
LANE_TRACE_NOW=

# lane_die REASON...: the error line, the failure report at the stage the
# suite is in (lane_fail_now), exit 1.
lane_die() {
	printf '%s: ERROR: %s\n' "$LANE_PROG" "$*" >&2
	lane_fail_now "$*"
	exit 1
}
lane_say() { printf '%s: %s\n' "$LANE_PROG" "$*"; }

# lane_fail_report STAGE TRACE REASON...: the failure report of a failed
# stage, as integtest/runner.sh reads it (failure_of), on stderr from the
# line's first column: "FAILED at stage '<STAGE>' (trace_id <TRACE>)", and
# on the next line, after two blanks, the reason. LANE_FAIL_STAGE becomes
# STAGE, which the exit handler names on the runner's stage line, in the
# shell that calls it alone. It does not exit.
lane_fail_report() {
	LANE_FAIL_STAGE=$1
	printf "\nFAILED at stage '%s' (trace_id %s)\n  %s\n" "$1" "$2" "${*:3}" >&2
}

# lane_fail_now REASON...: the failure report at the stage the suite is in,
# LANE_STAGE_NOW with its trace LANE_TRACE_NOW (else -), for a failure the
# harness sees: nothing when the suite keeps no stage, or when a report came
# before in this shell, so that the first failure stays the one named (the
# exit handler's stage line names that one).
lane_fail_now() {
	[[ -n $LANE_STAGE_NOW && -z $LANE_FAIL_STAGE ]] || return 0
	lane_fail_report "$LANE_STAGE_NOW" "${LANE_TRACE_NOW:--}" "$*"
}

# lane_signalled SIG STATUS: the trap of the signal SIG: the failure report
# at the stage the suite is in (lane_fail_now), then exit STATUS, which runs
# the exit handler.
lane_signalled() {
	lane_fail_now "interrupted by SIG$1"
	exit "$2"
}

# lane_init [DEST]: the settings of dataplane/local.env and the environment;
# DEST, when given, is the lane.
lane_init() {
	[[ -f $LANE_DATAPLANE/scripts/lib/common.sh ]] || lane_die "no dataplane/scripts/lib/common.sh"
	DNV_PROG=$LANE_PROG
	# shellcheck source=../dataplane/scripts/lib/common.sh
	. "$LANE_DATAPLANE/scripts/lib/common.sh"
	if [[ -n ${1:-} ]]; then
		export DNV_TEST_VM=$1
	fi
	dnv_load_env
	LANE=${DNV_TEST_VM:-}
	[[ -n $LANE ]] || lane_die "no lane: give an ssh destination, or set DNV_TEST_VM (dataplane/local.env)"
	[[ $LANE != -* && $LANE != *[[:space:]]* ]] || lane_die "'$LANE' is no ssh destination"
	export DNV_TEST_VM=$LANE
	LANE_STAGE=$LANE_DATAPLANE/$LANE_STAGE_REL
	local run suite=${LANE_SUITE:-${LANE_PROG%.sh}}
	[[ $suite =~ ^[A-Za-z0-9][A-Za-z0-9_-]*$ ]] || lane_die "the suite's name '$suite' is not a plain word"
	run=$(date +%Y%m%d-%H%M%S)-$$
	# The suite's name leads the run folder's, so that a later run of the
	# suite finds what an earlier one left (lanesuite.sh's sweep).
	LANE_DIR=$DNV_VM_DIR/go/$suite-$run
	LANE_LOCAL=$LANE_ROOT/integtest/bin/lane/$suite-$run
	mkdir -p "$LANE_LOCAL"
	trap lane_on_exit EXIT
	trap 'lane_signalled INT 130' INT
	trap 'lane_signalled TERM 143' TERM
	trap 'lane_signalled HUP 129' HUP
}

# lane_need_jq: jq on this machine for the suite's own use, after lane_init:
# nothing when one is on the PATH; else the gojq of integtest/bin, built
# there when it is missing (the drop-in the other suites build), linked as
# LANE_LOCAL/bin/jq, whose folder goes first on the PATH; a build that fails
# ends the run.
lane_need_jq() {
	command -v jq > /dev/null 2>&1 && return 0
	local bin=$LANE_ROOT/integtest/bin
	if [[ ! -x $bin/gojq ]]; then
		lane_say "no jq on this machine: build the gojq drop-in into integtest/bin"
		GOBIN=$bin GOFLAGS=-mod=mod go install github.com/itchyny/gojq/cmd/gojq@v0.12.17 >&2 ||
			lane_die "no jq on this machine, and building gojq failed"
	fi
	if ! mkdir -p "$LANE_LOCAL/bin" || ! ln -sf "$bin/gojq" "$LANE_LOCAL/bin/jq"; then
		lane_die "cannot link $bin/gojq as $LANE_LOCAL/bin/jq"
	fi
	export PATH=$LANE_LOCAL/bin:$PATH
	lane_say "jq: $bin/gojq (no jq on this machine)"
}

# lane_q ARG...: the arguments quoted for the lane's shell.
lane_q() { q "$@"; }

# lane_run CMD...: a command on the lane as the ssh user.
lane_run() { ssh -n "${DNV_SSH[@]}" "$LANE" "$(lane_q "$@")"; }

# lane_sudo CMD...: a command on the lane as root.
lane_sudo() { ssh -n "${DNV_SSH[@]}" "$LANE" "sudo $(lane_q "$@")"; }

# lane_sudo_cmd CMD...: LANE_CMD, the ssh command line of lane_sudo CMD.
lane_sudo_cmd() { LANE_CMD=(ssh -n "${DNV_SSH[@]}" "$LANE" "sudo $(lane_q "$@")"); }

# lane_root_cmd TEXT [ARG...]: LANE_CMD, the ssh command line that runs the
# bash script TEXT on the lane as root; the script travels in the command
# line, as common.sh's vm_script sends a file.
lane_root_cmd() {
	local text=$1 b64
	shift
	b64=$(printf '%s\n' "$text" | base64 -w0)
	LANE_CMD=(ssh -n "${DNV_SSH[@]}" "$LANE" "sudo bash -c \"\$(printf %s $b64 | base64 -d)\" lanelib $(lane_q "$@")")
}

# lane_root_script TEXT [ARG...]: a bash script on the lane as root.
lane_root_script() {
	lane_root_cmd "$@"
	"${LANE_CMD[@]}"
}

# lane_wait CMD...: a program in the background, waited for: bash runs a
# trap only once the foreground command ends, and a wait ends at the signal,
# so a TERM or HUP to this script alone is handled at once; the exit handler
# then ends the program (lane_bg_end). Its exit status.
lane_wait() {
	local rc=0
	"$@" &
	LANE_BG_PID=$!
	wait "$LANE_BG_PID" || rc=$?
	LANE_BG_PID=
	return "$rc"
}

# lane_wait_logged FILE CMD...: lane_wait, CMD's output written to FILE and
# shown as it comes.
lane_wait_logged() {
	local log=$1 rc=0
	shift
	: > "$log"
	"$@" > "$log" 2>&1 &
	LANE_BG_PID=$!
	tail -n +1 -f --pid="$LANE_BG_PID" "$log" &
	LANE_BG_TAIL=$!
	wait "$LANE_BG_PID" || rc=$?
	LANE_BG_PID=
	wait "$LANE_BG_TAIL" 2> /dev/null || true
	LANE_BG_TAIL=
	return "$rc"
}

# lane_bg_end: the long command lane_wait waits for, and its tail, ended.
lane_bg_end() {
	local pid
	for pid in $LANE_BG_PID $LANE_BG_TAIL; do
		kill -TERM "$pid" 2> /dev/null || true
		wait "$pid" 2> /dev/null || true
	done
	LANE_BG_PID=
	LANE_BG_TAIL=
}

# lane_copy DEST SRC...: files to DEST on the lane, owned by root.
lane_copy() {
	local dest=$1
	shift
	dnv_rsync -a --no-owner --no-group "$@" "$LANE:$dest/" > /dev/null
}

# lane_stage: both builds of dnv_tgt into the dnv stage of the variant
# LANE_STAGE_VARIANT.
lane_stage() {
	if [[ ${LANE_NO_STAGE:-0} == 1 ]]; then
		lane_say "LANE_NO_STAGE=1: the stage $LANE_STAGE as it is"
	elif [[ $LANE_STAGE_VARIANT == release ]]; then
		lane_say "make -C dataplane VARIANT=release stage"
		make -C "$LANE_DATAPLANE" VARIANT=release stage || lane_die "make -C dataplane VARIANT=release stage failed"
	else
		lane_say "make -C dataplane stage"
		make -C "$LANE_DATAPLANE" stage || lane_die "make -C dataplane stage failed"
	fi
	local f
	for f in "$LANE_TEST_TGT_REL" "$LANE_PRODUCT_TGT_REL"; do
		[[ -f $LANE_STAGE/$f ]] || lane_die "the stage has no $f ($LANE_STAGE)"
	done
}

# lane_deploy: the stage to the lane and its preflight, by the data plane's
# own script; it takes and gives back both locks itself. vm-run.sh runs in
# the foreground: a signal's trap here runs once vm-run.sh has stopped,
# cleaned and given back the lane, so that the exit handler can take the lane
# and give back the pool vm-run.sh's clean step raised.
lane_deploy() {
	local rc=0 name
	# The pool first, as regression.sh does: the preflight wants the marker's
	# count free, and on a lane that shares its kernel with the build host only
	# the pool script's retries (page cache dropped, memory compacted) get it.
	# The preflight judges what the reservation reached.
	lane_root_script "$LANE_POOL_SCRIPT" reserve 4096 0 || true
	# With LANE_KEEP_KERNEL_HOST=1 (the lane mode) the clean steps of the
	# deploy leave the kernel's NVMe controllers connected: the lane's kernel
	# is the build host's too, and a suite disconnects only its own.
	local keep=()
	((LANE_KEEP_KERNEL_HOST == 1)) && keep=(--keep-kernel-hosts)
	lane_say "dataplane/scripts/vm-run.sh --stage $LANE_STAGE_REL${keep[*]:+ ${keep[*]}} preflight"
	LANE_DEPLOYED=1
	(cd "$LANE_DATAPLANE" && scripts/vm-run.sh --stage "$LANE_STAGE_REL" "${keep[@]}" preflight) || rc=$?
	if ((rc == 75)); then
		LANE_BUSY=1
		lane_say "the lane stayed in use by another run for $DNV_LOCK_WAIT s (vm-run.sh, above)"
		lane_fail_now "the lane stayed in use by another run for $DNV_LOCK_WAIT s"
		exit 75
	fi
	((rc == 0)) || lane_die "the deploy or the preflight failed (above)"
	name=$(dnv_stage_get "$LANE_STAGE" DNV_STAGE_NAME) || lane_die "the stage has no DNV_STAGE_NAME"
	LANE_VM_STAGE=$DNV_VM_DIR/stages/$name
	LANE_STAGE_SUM=$(sha256sum < "$LANE_STAGE/dnv/MANIFEST.tsv" | cut -c1-64)
}

# The locks: the build host's, a flock on DNV_RESULTS_DIR/.locks/<key>.lock,
# and the lane's, an ssh session that holds a flock on DNV_VM_DIR/vm.lock
# until its input closes, both as vm-run.sh takes them.
LANE_HOST_LOCK_FD=
LANE_VMLOCK_FD=
LANE_VMLOCK_PID=
LANE_VMLOCK_STATUS=

# lane_take_locks WAIT: both locks, the marker checked first, each waited
# for up to WAIT seconds. Exit status 0 when both are held; 75 when another
# run holds one; 1 when the lane cannot be locked. On a status other than 0
# no lock is held, and LANE_LOCK_ERR says why.
lane_take_locks() {
	local secs=$1 dir=$DNV_RESULTS_DIR/.locks key rc=0 cmd deadline
	LANE_LOCK_ERR=
	key=$(dnv_vm_key "$LANE")
	mkdir -p "$dir"
	exec {LANE_HOST_LOCK_FD}> "$dir/$key.lock"
	if ! flock -w "$secs" "$LANE_HOST_LOCK_FD"; then
		LANE_LOCK_ERR="the lane is in use by another run of this build host (holder: $(cat "$dir/$key.holder" 2> /dev/null))"
		lane_unlock
		return 75
	fi
	printf '%s, pid %s, since %s\n' "$LANE_PROG" "$$" "$(date -Is)" > "$dir/$key.holder"
	ssh -n "${DNV_SSH[@]}" "$LANE" 'test -e /etc/dnv-test-vm' || rc=$?
	if ((rc != 0)); then
		LANE_LOCK_ERR="the lane has no marker /etc/dnv-test-vm (or no ssh); nothing was done there"
		lane_unlock
		return 1
	fi
	cmd="sudo mkdir -p $(lane_q "$DNV_VM_DIR") && { sudo flock -w $secs $(lane_q "$DNV_VM_DIR/vm.lock") sh -c 'echo dnv-vm-locked; exec cat > /dev/null' || echo dnv-vm-busy; }"
	LANE_VMLOCK_STATUS=$dir/$key.go.$$
	: > "$LANE_VMLOCK_STATUS"
	exec {LANE_VMLOCK_FD}> >(
		trap '' INT TERM HUP
		exec ssh "${DNV_SSH[@]}" "$LANE" "$cmd" > "$LANE_VMLOCK_STATUS" 2>&1 {LANE_HOST_LOCK_FD}>&-
	)
	LANE_VMLOCK_PID=$!
	deadline=$((SECONDS + secs + 120))
	while ! grep -qx dnv-vm-locked "$LANE_VMLOCK_STATUS"; do
		if grep -qx dnv-vm-busy "$LANE_VMLOCK_STATUS"; then
			LANE_LOCK_ERR="the lane's lock ($DNV_VM_DIR/vm.lock) is held by another build host"
			lane_unlock
			return 75
		fi
		if ! kill -0 "$LANE_VMLOCK_PID" 2> /dev/null; then
			LANE_LOCK_ERR="cannot lock the lane: $(cat "$LANE_VMLOCK_STATUS")"
			lane_unlock
			return 1
		fi
		if ((SECONDS >= deadline)); then
			LANE_LOCK_ERR="the lane's lock did not come within $secs s"
			lane_unlock
			return 1
		fi
		sleep 0.3
	done
	rm -f "$LANE_VMLOCK_STATUS"
	LANE_VMLOCK_STATUS=
	LANE_HELD=1
}

# lane_lock: both locks, held until the suite exits, waited for up to
# DNV_LOCK_WAIT seconds; exit 75 when another run keeps the lane.
lane_lock() {
	local rc=0
	lane_take_locks "$DNV_LOCK_WAIT" || rc=$?
	case $rc in
	0) ;;
	75)
		LANE_BUSY=1
		lane_say "$LANE_LOCK_ERR"
		lane_fail_now "$LANE_LOCK_ERR"
		exit 75
		;;
	*) lane_die "$LANE_LOCK_ERR" ;;
	esac
}

# lane_unlock: both locks back; the lane's session ends once it sees its
# input close.
lane_unlock() {
	if [[ -n $LANE_VMLOCK_FD ]]; then
		exec {LANE_VMLOCK_FD}>&-
		LANE_VMLOCK_FD=
		if [[ -n $LANE_VMLOCK_STATUS ]]; then
			kill -KILL "$LANE_VMLOCK_PID" 2> /dev/null || true
			rm -f "$LANE_VMLOCK_STATUS"
			LANE_VMLOCK_STATUS=
		fi
		wait "$LANE_VMLOCK_PID" 2> /dev/null || true
		LANE_VMLOCK_PID=
		LANE_HELD=0
	fi
	if [[ -n $LANE_HOST_LOCK_FD ]]; then
		exec {LANE_HOST_LOCK_FD}>&-
		LANE_HOST_LOCK_FD=
	fi
}

# lane_check_stage: the stage on the lane is the one lane_deploy sent (the
# deploy released the locks, and another run may have deployed since).
lane_check_stage() {
	local sum
	sum=$(lane_sudo sha256sum "$LANE_VM_STAGE/dnv/MANIFEST.tsv" | cut -c1-64) ||
		lane_die "no stage at $LANE_VM_STAGE on the lane"
	[[ $sum == "$LANE_STAGE_SUM" ]] ||
		lane_die "the stage on the lane ($LANE_VM_STAGE) is no longer the one deployed; run again"
}

# The hugepage pool, run as root on the lane, under the lane's lock this
# harness holds: reserve FALLBACK NEED (the marker's count, else FALLBACK,
# and at least NEED), or release.
LANE_POOL_SCRIPT=$(
	cat << 'EOF'
set -u
export PATH=$PATH:/usr/sbin:/sbin
mode=$1 fallback=${2:-4096} need=${3:-0}
MARKER=/etc/dnv-test-vm
HP=/sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages
[[ -e $MARKER ]] || { echo "no marker $MARKER: nothing done"; exit 1; }
[[ -w $HP ]] || { echo "no 2 MiB hugepage pool ($HP)"; exit 1; }
if [[ $mode == release ]]; then
	echo 0 > "$HP"
	echo "hugepages: $(cat "$HP") x 2 MiB left"
	exit 0
fi
want=$(sed -n 's/^hugepages=//p' "$MARKER" | head -n 1)
[[ $want =~ ^[0-9]+$ ]] || want=$fallback
if ((need > want)); then
	echo "hugepages: the dnv_tgt processes of the run take $need x 2 MiB, more than the $want of the marker (or the default): $need wanted"
	want=$need
fi
cur=$(cat "$HP")
if ((cur >= want)); then
	echo "hugepages: $cur x 2 MiB reserved (want $want)"
	exit 0
fi
for ((try = 1; try <= 6; try++)); do
	sync
	echo 3 > /proc/sys/vm/drop_caches
	[[ -w /proc/sys/vm/compact_memory ]] && echo 1 > /proc/sys/vm/compact_memory
	echo "$want" > "$HP"
	got=$(cat "$HP")
	if ((got >= want)); then
		echo "hugepages: $cur -> $got x 2 MiB (want $want; try $try)"
		exit 0
	fi
	echo "hugepages: $got of $want after try $try"
	((try < 6)) || break
	echo 0 > "$HP"
	sleep 3
done
if ((got < cur)); then echo "$cur" > "$HP"; fi
echo "hugepages: could not reserve $want; $(cat "$HP") x 2 MiB reserved"
exit 1
EOF
)

# lane_hugepages_reserve [COUNT [NEED]]: the pool, as regression.sh
# reserves it, and at least NEED pages (what the -s sizes of the run's
# dnv_tgt processes take together).
lane_hugepages_reserve() {
	lane_root_script "$LANE_POOL_SCRIPT" reserve "${1:-4096}" "${2:-0}" ||
		lane_die "the hugepage pool could not be reserved (above)"
}

# lane_hugepages_release: the pool back to 0 pages.
lane_hugepages_release() { lane_root_script "$LANE_POOL_SCRIPT" release; }

# lane_role_env ROLE: LANE_MASK and LANE_MEM, the core mask and the memory
# size the unit gives the ROLE's dnv_tgt (deploy/dnv/dnv-tgt-ROLE.env).
lane_role_env() {
	local f=$LANE_ROOT/deploy/dnv/dnv-tgt-$1.env
	[[ -f $f ]] || lane_die "no $f"
	read -r LANE_MASK LANE_MEM < <(
		# shellcheck disable=SC1090
		. "$f" && printf '%s %s\n' "$DNV_TGT_CPUMASK" "$DNV_TGT_MEM_MB"
	)
	[[ $LANE_MASK =~ ^0x[0-9a-fA-F]+$ && $LANE_MEM =~ ^[0-9]+$ ]] ||
		lane_die "$f: DNV_TGT_CPUMASK '$LANE_MASK', DNV_TGT_MEM_MB '$LANE_MEM'"
}

# The start-up config of an SPDK host process (a dnv_tgt that plays a host
# with bdev_nvme, as the lab's host process does): auto-examine off, socket
# zero copy off, and a path error retried on another path (bdev_retry_count
# 3), every error completion counted by its status.
LANE_HOST_CONFIG='{"subsystems": [
 {"subsystem": "sock", "config": [
  {"method": "sock_impl_set_options", "params": {"impl_name": "posix",
   "enable_zerocopy_send_server": false, "enable_zerocopy_send_client": false}}]},
 {"subsystem": "bdev", "config": [
  {"method": "bdev_set_options", "params": {"bdev_auto_examine": false}},
  {"method": "bdev_nvme_set_options", "params": {"bdev_retry_count": 3, "nvme_error_stat": true}}]}
]}'

# lane_prepare: the run's folder on the lane and the role configs in it: the
# dn and cn roles' as deploy/dnv/ holds them, the host's LANE_HOST_CONFIG.
lane_prepare() {
	lane_sudo mkdir -p "$LANE_DIR" || lane_die "cannot make $LANE_DIR on the lane"
	printf '%s\n' "$LANE_HOST_CONFIG" > "$LANE_LOCAL/dnv-tgt-host.json"
	lane_copy "$LANE_DIR" "$LANE_ROOT/deploy/dnv/dnv-tgt-dn.json" "$LANE_ROOT/deploy/dnv/dnv-tgt-cn.json" \
		"$LANE_LOCAL/dnv-tgt-host.json" ||
		lane_die "cannot copy the role configs to the lane"
}

# Start a dnv_tgt on the lane, as root, in a session of its own: stage BIN
# DIR NAME CONFIG MASK MEM [ARG...]. A supervisor, a bash whose executable
# the clean step leaves, starts it, writes its pid into DIR/NAME.pid, waits
# for it and writes its exit status into DIR/NAME.rc. It prints the pid. The
# sanitizer runtimes of a debug stage come from the stage's build/lib (and
# dnv/extra-lib), as the stage's run wrapper sets them.
LANE_START_SCRIPT=$(
	cat << 'EOF'
set -u
stage=$1 bin=$2 dir=$3 name=$4 cfg=$5 mask=$6 mem=$7
shift 7
[[ -e /etc/dnv-test-vm ]] || { echo "no marker /etc/dnv-test-vm" >&2; exit 1; }
[[ -x $bin ]] || { echo "no $bin" >&2; exit 1; }
sock=$dir/$name.sock
[[ ! -e $sock ]] || { echo "$sock exists" >&2; exit 1; }
lib=$stage/build/lib
[[ -d $stage/dnv/extra-lib ]] && lib=$lib:$stage/dnv/extra-lib
pci=(--no-pci)
(($#)) && pci=()
cd "$dir" || exit 1
rm -f "$name.pid" "$name.rc"
printf '==== %s: %s --json %s -r %s -m %s -s %s %s\n' "$(date -Is)" "$bin" "$cfg" "$sock" "$mask" "$mem" "${pci[*]} $*" >> "$name.log"
# shellcheck disable=SC2016 # the supervisor's own script
setsid bash -c 'cd "$1" || exit 1
name=$2
shift 2
"$@" >> "$name.log" 2>&1 < /dev/null &
echo $! > "$name.pid"
wait $!
echo $? > "$name.rc"' lanelib-supervisor "$dir" "$name" \
	env LD_LIBRARY_PATH="$lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}" \
	ASAN_OPTIONS=abort_on_error=1:detect_leaks=1 UBSAN_OPTIONS=halt_on_error=1:print_stacktrace=1 \
	"$bin" --json "$cfg" -r "$sock" -m "$mask" -s "$mem" "${pci[@]}" "$@" >> "$name.log" 2>&1 < /dev/null &
end=$((SECONDS + 10))
while [[ ! -s $name.pid ]] && ((SECONDS < end)); do sleep 0.1; done
[[ -s $name.pid ]] || { echo "$name: no pid within 10 s" >&2; exit 1; }
cat "$name.pid"
EOF
)

# Wait until a dnv_tgt's start-up is over: framework_wait_init answers on
# its socket (the --json loader applies the config through that socket, so
# the socket comes before the framework runs). dir name timeout_s.
LANE_WAIT_SCRIPT=$(
	cat << 'EOF'
set -u
dir=$1 name=$2 tmo=$3
pid=$(cat "$dir/$name.pid") || exit 1
end=$((SECONDS + tmo))
while ((SECONDS < end)); do
	if [[ ! -d /proc/$pid ]]; then
		sleep 1
		echo "$name exited during start-up (exit status $(cat "$dir/$name.rc" 2> /dev/null || echo unknown)); its log ends:" >&2
		tail -n 30 "$dir/$name.log" >&2
		exit 1
	fi
	if [[ -S $dir/$name.sock ]] && python3 - "$dir/$name.sock" << 'PY'
import json, socket, sys
s = socket.socket(socket.AF_UNIX)
s.settimeout(30)
s.connect(sys.argv[1])
s.sendall(json.dumps({"jsonrpc": "2.0", "id": 1, "method": "framework_wait_init"}).encode())
buf = b""
while True:
    try:
        ans = json.loads(buf.decode())
        break
    except ValueError:
        chunk = s.recv(65536)
        if not chunk:
            sys.exit(1)
        buf += chunk
sys.exit(0 if ans.get("result") is True else 1)
PY
	then
		exit 0
	fi
	sleep 0.5
done
echo "$name did not answer framework_wait_init within $tmo s; its log ends:" >&2
tail -n 30 "$dir/$name.log" >&2
exit 1
EOF
)

# lane_tgt_start NAME BUILD ROLE MASK MEM [ARG...]: a dnv_tgt of BUILD (test
# or product) with ROLE's (dn, cn or host) start-up config, at
# LANE_DIR/NAME.sock.
lane_tgt_start() {
	local name=$1 build=$2 role=$3 mask=$4 mem=$5 bin
	shift 5
	case "$build" in
	test) bin=$LANE_VM_STAGE/$LANE_TEST_TGT_REL ;;
	product) bin=$LANE_VM_STAGE/$LANE_PRODUCT_TGT_REL ;;
	*) lane_die "lane_tgt_start $name: build '$build', want test or product" ;;
	esac
	[[ $role == dn || $role == cn || $role == host ]] ||
		lane_die "lane_tgt_start $name: role '$role', want dn, cn or host"
	[[ $name =~ ^[A-Za-z0-9_-]+$ ]] || lane_die "lane_tgt_start: name '$name'"
	lane_say "start $name: the $build build, role $role, -m $mask -s $mem $*"
	lane_tgt_register "$name" "$bin" "$LANE_DIR" "$name"
	lane_root_script "$LANE_START_SCRIPT" "$LANE_VM_STAGE" "$bin" "$LANE_DIR" "$name" \
		"$LANE_DIR/dnv-tgt-$role.json" "$mask" "$mem" "$@" > /dev/null ||
		lane_die "cannot start $name"
	lane_root_cmd "$LANE_WAIT_SCRIPT" "$LANE_DIR" "$name" 90
	lane_wait "${LANE_CMD[@]}" || lane_die "$name did not start"
}

# lane_tgt_register NAME BIN DIR STEM: a dnv_tgt that runs BIN, its pid,
# exit status, log and socket the files DIR/STEM.pid, .rc, .log and .sock
# (as LANE_START_SCRIPT's supervisor writes them), known by NAME to
# lane_tgt_sock, lane_tgt_stop and the release, once however often it is
# registered.
lane_tgt_register() {
	local name=$1 n
	[[ $name =~ ^[A-Za-z0-9_-]+$ ]] || lane_die "lane_tgt_register: name '$name'"
	LANE_TGT_BIN[$name]=$2
	LANE_TGT_DIR[$name]=$3
	LANE_TGT_STEM[$name]=$4
	for n in "${LANE_TGTS[@]}"; do
		[[ $n != "$name" ]] || return 0
	done
	LANE_TGTS+=("$name")
}

# lane_tgt_forget NAME: a dnv_tgt the release no longer stops (it was killed
# on purpose and not started again); lane_tgt_sock still names its socket.
lane_tgt_forget() {
	local i
	for i in "${!LANE_TGTS[@]}"; do
		[[ ${LANE_TGTS[i]} == "$1" ]] && unset 'LANE_TGTS[i]'
	done
	LANE_TGTS=("${LANE_TGTS[@]}")
}

# lane_tgt_sock NAME: the socket of a dnv_tgt lane_tgt_start started or
# lane_tgt_register registered.
lane_tgt_sock() { printf '%s\n' "${LANE_TGT_DIR[$1]:-$LANE_DIR}/${LANE_TGT_STEM[$1]:-$1}.sock"; }

# Stop a dnv_tgt: SIGTERM, SIGKILL after the timeout, then at most 30 s
# more; then its exit status, which its supervisor recorded, and its log's
# sanitizer reports. dir name timeout_s re bin. A pid that no longer runs bin
# (the process ended, and the pid may have been used again) is not
# signalled. Exit status 0 for a clean exit, 1 otherwise; it says which.
LANE_STOP_SCRIPT=$(
	cat << 'EOF'
set -u
dir=$1 name=$2 tmo=$3 re=$4 bin=$5
pid=$(cat "$dir/$name.pid" 2> /dev/null) || { echo "$name: no pid file"; exit 1; }
[[ $pid =~ ^[0-9]+$ ]] || { echo "$name: the pid file holds '$pid'"; exit 1; }
real=$(readlink -f "$bin")
ours() {
	local exe
	exe=$(readlink "/proc/$pid/exe" 2> /dev/null) || return 1
	exe=${exe% (deleted)}
	[[ $exe == "$real" || $exe == "$bin" ]]
}
bad=0
if ours; then
	kill -TERM "$pid"
	end=$((SECONDS + tmo))
	while ours && ((SECONDS < end)); do sleep 0.2; done
	if ours; then
		echo "$name: still running $tmo s after SIGTERM: SIGKILL"
		kill -KILL "$pid"
		bad=1
		end=$((SECONDS + 30))
		while ours && ((SECONDS < end)); do sleep 0.2; done
		ours && echo "$name: still there 30 s after SIGKILL; left to the clean step"
	fi
else
	echo "$name: had exited before the stop"
	bad=1
fi
end=$((SECONDS + 10))
while [[ ! -s $dir/$name.rc ]] && ((SECONDS < end)); do sleep 0.2; done
status=$(cat "$dir/$name.rc" 2> /dev/null)
if [[ -z $status ]]; then
	echo "$name: no exit status recorded"
	bad=1
elif [[ $status != 0 ]]; then
	echo "$name: exit status $status"
	bad=1
fi
hits=$(grep -E -n -a -e "$re" "$dir/$name.log" | head -n 20)
if [[ -n $hits ]]; then
	printf '%s\n' "$hits"
	echo "$name: sanitizer or assert lines in its log (above)"
	bad=1
fi
rm -f "$dir/$name.pid"
((bad == 0)) && echo "$name: stopped, exit status 0"
exit $bad
EOF
)

# lane_tgt_stop NAME: stop a dnv_tgt lane_tgt_start started or
# lane_tgt_register registered.
lane_tgt_stop() {
	local name=$1 rc=0
	lane_root_cmd "$LANE_STOP_SCRIPT" "${LANE_TGT_DIR[$name]:-$LANE_DIR}" "${LANE_TGT_STEM[$name]:-$name}" \
		"$LANE_TGT_STOP_S" "$LANE_SANITIZER_RE" "${LANE_TGT_BIN[$name]:-}"
	lane_wait "${LANE_CMD[@]}" || rc=$?
	lane_tgt_forget "$name"
	return "$rc"
}

# lane_fetch_logs: the run folder's logs, at any depth, into LANE_LOCAL.
lane_fetch_logs() {
	[[ -n $LANE_DIR ]] || return 0
	dnv_rsync -a -m --include='*/' --include='*.log' --exclude='*' "$LANE:$LANE_DIR/" "$LANE_LOCAL/" \
		> /dev/null 2>&1 || lane_say "could not fetch the logs of $LANE_DIR"
}

# What is left on the lane: a process whose executable lies below
# DNV_VM_DIR, or any dnv_tgt; a 2 MiB hugepage. vm_dir. Exit status 1 when
# anything is left.
LANE_RESIDUE_SCRIPT=$(
	cat << 'EOF'
set -u
vm_dir=$1
left=0
for p in /proc/[0-9]*; do
	exe=$(readlink "$p/exe" 2> /dev/null) || continue
	case "$exe" in
	"$vm_dir"/* | */dnv_tgt | */dnv_tgt\ *)
		echo "residue: process ${p#/proc/} ($exe)"
		left=1
		;;
	esac
done
hp=$(cat /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages)
if ((hp != 0)); then
	echo "residue: $hp hugepages of 2 MiB"
	left=1
fi
((left == 0)) && echo "residue: none (no SPDK process, 0 hugepages)"
exit $left
EOF
)

# lane_residue_check: no SPDK process and 0 hugepages on the lane.
lane_residue_check() { lane_root_script "$LANE_RESIDUE_SCRIPT" "$DNV_VM_DIR"; }

# The release's clean with LANE_KEEP_KERNEL_HOST=1, run as root under the
# lane's lock: every process whose executable lies below vm_dir killed (as
# the stage's clean.sh does), then SPDK's files of every process that no
# longer runs: its hugepage, shared memory and DPDK runtime files, and the
# core locks once no process of an SPDK build runs at all. It never runs
# nvme disconnect-all, unloads no module, and needs no stage. vm_dir.
LANE_CLEAN_SCRIPT=$(
	cat << 'EOF'
set -u
export PATH=$PATH:/usr/sbin:/sbin
vm_dir=${1%/}
[[ -e /etc/dnv-test-vm ]] || { echo "clean: no marker /etc/dnv-test-vm: nothing done"; exit 1; }
[[ $vm_dir =~ ^/[A-Za-z0-9._/-]+$ && $vm_dir != *..* && $vm_dir == /*/* ]] ||
	{ echo "clean: '$vm_dir' is no run directory"; exit 2; }
pids_below() {
	local p exe
	for p in /proc/[0-9]*; do
		exe=$(readlink "$p/exe" 2> /dev/null) || continue
		exe=${exe% (deleted)}
		[[ $exe == "$vm_dir"/* ]] && printf '%s ' "${p#/proc/}"
	done
}
rc=0
killed=$(pids_below)
if [[ -n $killed ]]; then
	echo "clean: killing the processes running from $vm_dir: $killed"
	# shellcheck disable=SC2086 # a list of pids
	kill -9 $killed 2> /dev/null
	for _ in $(seq 50); do
		[[ -z $(pids_below) ]] && break
		sleep 0.1
	done
	left=$(pids_below)
	[[ -z $left ]] || { echo "clean: still running after kill -9: $left"; rc=1; }
fi
gone() { [[ ! -d /proc/$1 ]]; }
for f in /dev/hugepages/spdk_pid*map_* /dev/shm/spdk_pid* /var/run/dpdk/spdk_pid*; do
	[[ -e $f ]] || continue
	pid=${f##*spdk_pid}
	pid=${pid%%[!0-9]*}
	[[ -n $pid ]] && gone "$pid" && rm -rf "$f"
done
for f in /dev/shm/*_trace.pid*; do
	[[ -e $f ]] || continue
	pid=${f##*_trace.pid}
	pid=${pid%%[!0-9]*}
	[[ -n $pid ]] && gone "$pid" && rm -f "$f"
done
spdk=0
for p in /proc/[0-9]*; do
	exe=$(readlink "$p/exe" 2> /dev/null) || continue
	case "$exe" in */dnv_tgt | */dnv_tgt\ * | */spdk_tgt | */nvmf_tgt | */bdevperf) spdk=1 ;; esac
done
((spdk)) || rm -f /var/tmp/spdk_cpu_lock_* 2> /dev/null
echo "clean: done"
exit $rc
EOF
)

# lane_release: every dnv_tgt started stopped, the lane cleaned and its pool
# given back, the logs fetched, the residue checked; once, and only while the
# lane's lock is held, so that a run that never got the lane leaves another
# run's processes alone (lane_release_unheld gives back the pool of such a
# run). Exit status 1 when residue is left.
lane_release() {
	((LANE_RELEASED == 0)) || return 0
	if ((LANE_HELD == 0)); then
		lane_release_unheld
		return
	fi
	LANE_RELEASED=1
	local name rc=0
	for name in "${LANE_TGTS[@]}"; do
		lane_tgt_stop "$name" || true
	done
	if ((LANE_KEEP_KERNEL_HOST == 1)); then
		lane_root_script "$LANE_CLEAN_SCRIPT" "$DNV_VM_DIR" > /dev/null ||
			lane_say "the lane's clean step reported a problem"
	elif [[ -n $LANE_VM_STAGE ]]; then
		lane_sudo bash "$LANE_VM_STAGE/dnv/scripts/vm/clean.sh" --vm-dir "$DNV_VM_DIR" > /dev/null ||
			lane_say "the lane's clean step reported a problem"
	fi
	lane_hugepages_release || lane_say "the hugepage pool was not given back"
	lane_fetch_logs
	[[ -n $LANE_DIR ]] && lane_sudo rm -rf "$LANE_DIR"
	lane_residue_check || rc=1
	return "$rc"
}

# lane_release_unheld: the pool of a run that deployed but never took the
# lane (the preflight's clean step raised it, and vm-run.sh leaves it so):
# the lane taken for a moment, the pool given back, the residue checked. A
# run that found the lane in use, or finds it so now, leaves the pool to the
# run that holds the lane. Exit status 1 when residue is left or the lane
# cannot be reached.
lane_release_unheld() {
	((LANE_DEPLOYED == 1 && LANE_BUSY == 0)) || return 0
	LANE_RELEASED=1
	local rc=0
	lane_take_locks "$LANE_RELEASE_LOCK_WAIT" || rc=$?
	if ((rc == 75)); then
		lane_say "the hugepage pool is left to the run that holds the lane ($LANE_LOCK_ERR)"
		return 0
	elif ((rc != 0)); then
		lane_say "the hugepage pool may be left raised: $LANE_LOCK_ERR"
		return 1
	fi
	lane_hugepages_release || lane_say "the hugepage pool was not given back"
	lane_residue_check || rc=1
	lane_unlock
	return "$rc"
}

# What an earlier run of a suite left, run as root under the lane's lock this
# harness holds: every process whose environment holds the suite's mark,
# DNV_LANE_SUITE=<suite>, killed (SIGKILL); with an address and ports, every
# kernel NVMe/TCP controller whose address names that traddr and one of
# those trsvcid disconnected (nvme disconnect -d), up to 15 s for them to
# go; every loop device over a file of a run folder of the suite detached;
# every run folder of the suite, <vm_dir>/go/<suite>-<run>, removed. It kills
# no other process, never runs nvme disconnect-all and unloads no module.
# suite vm_dir [addr port...]. Exit status 1 when something stays.
LANE_SWEEP_SCRIPT=$(
	cat << 'EOF'
set -u
export PATH=$PATH:/usr/sbin:/sbin LC_ALL=C
suite=${1:-} vm_dir=${2:-}
vm_dir=${vm_dir%/}
(($# >= 2)) && shift 2
addr=${1:-}
(($#)) && shift
[[ -e /etc/dnv-test-vm ]] || { echo "sweep: no marker /etc/dnv-test-vm: nothing done"; exit 1; }
[[ $suite =~ ^[A-Za-z0-9][A-Za-z0-9_-]*$ ]] || { echo "sweep: '$suite' is no suite's name"; exit 2; }
[[ $vm_dir =~ ^/[A-Za-z0-9._/-]+$ && $vm_dir != *..* && $vm_dir == /*/* ]] ||
	{ echo "sweep: '$vm_dir' is no run directory"; exit 2; }
[[ -z $addr || $# -gt 0 ]] || { echo "sweep: the address $addr with no port"; exit 2; }
rc=0
# marked: the pids of the suite's processes, but this script's.
marked() {
	local p pid
	for p in /proc/[0-9]*; do
		pid=${p#/proc/}
		((pid == $$ || pid == BASHPID)) && continue
		grep -qzxF -e "DNV_LANE_SUITE=$suite" "$p/environ" 2> /dev/null && printf '%s ' "$pid"
	done
}
pids=$(marked)
if [[ -n $pids ]]; then
	echo "sweep: killing the processes of $suite: $pids"
	# shellcheck disable=SC2086 # a list of pids
	kill -9 $pids 2> /dev/null
fi
# ctrls PORT...: the kernel's NVMe/TCP controllers at addr on one of the
# ports.
ctrls() {
	local c a p
	for c in /sys/class/nvme/nvme*; do
		[[ -r $c/address && $(cat "$c/transport" 2> /dev/null) == tcp ]] || continue
		a=$(cat "$c/address" 2> /dev/null) || continue
		a=,${a//[[:space:]]/},
		[[ $a == *",traddr=$addr,"* ]] || continue
		for p; do
			[[ $a == *",trsvcid=$p,"* ]] && { printf '%s ' "${c##*/}"; break; }
		done
	done
}
if [[ -n $addr ]]; then
	names=$(ctrls "$@")
	if [[ -n $names ]] && ! command -v nvme > /dev/null; then
		echo "sweep: no nvme-cli to disconnect $names"
		rc=1
	elif [[ -n $names ]]; then
		for n in $names; do
			nvme disconnect -d "$n" > /dev/null 2>&1 && echo "sweep: disconnected $n"
		done
		for _ in $(seq 75); do
			[[ -z $(ctrls "$@") ]] && break
			sleep 0.2
		done
		left=$(ctrls "$@")
		[[ -z $left ]] || { echo "sweep: still connected after 15 s: $left"; rc=1; }
	fi
fi
# The processes killed are gone once their IO through those controllers
# ended, which the disconnect ends when a controller waits for its target.
if [[ -n $pids ]]; then
	for _ in $(seq 100); do
		[[ -z $(marked) ]] && break
		sleep 0.1
	done
	left=$(marked)
	[[ -z $left ]] || { echo "sweep: still running 10 s after kill -9: $left"; rc=1; }
fi
# ours DIR: DIR is a run folder of the suite, <vm_dir>/go/<suite>-<run>.
ours() {
	local rest=${1#"$vm_dir/go/"}
	[[ $rest != "$1" && $rest =~ ^$suite-[0-9]{8}-[0-9]{6}-[0-9]+$ ]]
}
for b in /sys/block/loop*/loop/backing_file; do
	[[ -r $b ]] || continue
	f=$(cat "$b" 2> /dev/null) || continue
	f=${f% (deleted)}
	d=${f%/*}
	while [[ $d == "$vm_dir"/go/*/* ]]; do d=${d%/*}; done
	ours "$d" || continue
	dev=${b#/sys/block/}
	dev=/dev/${dev%%/*}
	if losetup -d "$dev" 2> /dev/null; then
		echo "sweep: detached $dev ($f)"
	else
		echo "sweep: $dev ($f) is not detached"
		rc=1
	fi
done
for d in "$vm_dir"/go/"$suite"-*/; do
	d=${d%/}
	if [[ ! -d $d ]] || ! ours "$d"; then
		continue
	fi
	if rm -rf "$d"; then
		echo "sweep: removed $d"
	else
		echo "sweep: $d is not removed"
		rc=1
	fi
done
echo "sweep: done"
exit $rc
EOF
)

# lane_cleanup_only [ADDR PORT...]: a suite's --cleanup-only, called after
# lane_init in place of the rest of the suite: the lane taken, waited for as
# any run waits for it (a run whose bash was killed holds the lane only
# through the calls it left running, each of which ends by itself); the logs
# of the suite's run folders on the lane fetched into LANE_LOCAL/stale/; the
# sweep (LANE_SWEEP_SCRIPT) of the suite's processes, of the kernel
# controllers at ADDR on one of the PORTs, of its loop devices and of its run
# folders, with the suite's name LANE_SUITE (else LANE_PROG without .sh);
# then LANE_CLEAN_SCRIPT, which kills what runs from below DNV_VM_DIR and
# removes SPDK's files of the processes gone. No stage, no deploy, no build.
# The exit handler's release then gives the pool back and checks the
# residue; the suite exits after it, and its exit status is the cleanup's. A
# failure names the stage "cleanup-only".
lane_cleanup_only() {
	local suite=${LANE_SUITE:-${LANE_PROG%.sh}} dirs
	LANE_STAGE_NOW=cleanup-only LANE_TRACE_NOW=-
	lane_lock
	# No run folder of this run on the lane: the release fetches nothing and
	# removes nothing of its own.
	LANE_DIR=
	dirs=$(lane_sudo find "$DNV_VM_DIR/go" -mindepth 1 -maxdepth 1 -type d -name "$suite-*" 2> /dev/null) || dirs=
	if [[ -n $dirs ]]; then
		lane_say "the logs of the suite's run folders on the lane into $LANE_LOCAL/stale/"
		mkdir -p "$LANE_LOCAL/stale"
		dnv_rsync -a -m --include="/$suite-*/" --exclude='/*' --include='*/' --include='*.log' --exclude='*' \
			"$LANE:$DNV_VM_DIR/go/" "$LANE_LOCAL/stale/" > /dev/null 2>&1 ||
			lane_say "could not fetch every log of $DNV_VM_DIR/go/$suite-*"
	fi
	lane_root_script "$LANE_SWEEP_SCRIPT" "$suite" "$DNV_VM_DIR" "$@" ||
		lane_die "what an earlier run of $suite left does not go (above)"
	lane_root_script "$LANE_CLEAN_SCRIPT" "$DNV_VM_DIR" ||
		lane_die "the lane's clean step failed (above)"
	lane_say "cleanup-only: done"
}

# lane_on_exit: the exit handler lane_init installs.
lane_on_exit() {
	local rc=$?
	trap - EXIT INT TERM HUP
	trap '' INT TERM HUP
	lane_bg_end
	# A failure that no report in this shell named (one reported in a command
	# substitution, an unchecked command) is named by the stage the suite is
	# in.
	if ((rc != 0)) && [[ -z $LANE_FAIL_STAGE ]]; then
		LANE_FAIL_STAGE=$LANE_STAGE_NOW
	fi
	if ! lane_release && ((rc == 0)); then
		lane_fail_report "the release" - "the lane is not clean after a run whose steps passed (above)"
		rc=1
	fi
	lane_unlock
	lane_say "logs in $LANE_LOCAL"
	if ((rc != 0)) && [[ -n $LANE_FAIL_STAGE ]]; then
		lane_say "exit $rc; failing stage '$LANE_FAIL_STAGE'"
	fi
	printf 'LANE_LOGS=%s\n' "$LANE_LOCAL"
	exit "$rc"
}

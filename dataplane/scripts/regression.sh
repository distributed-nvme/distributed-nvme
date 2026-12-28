#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Run the regression: scripts/vm-run.sh suites one after the other on the test VM(s) of local.env,
# each to its end whatever the one before did, with one result line per suite. Runs on the build
# host; SPDK runs only on the VM.
#
#   scripts/regression.sh [--log FILE] [--release-hugepages] [SUITE_STRING...]
#   scripts/regression.sh --list
#
# A SUITE_STRING is the arguments of one vm-run.sh call in one word, split on blanks (so no blank
# and no quote inside one vm-run.sh argument), e.g. "--rounds 1 fsuite" or "mirror --repeat 1".
# A suite string that starts with an option holds a blank, so it is not taken for an option of this
# script; "--" ends the options too. vm-run.sh runs from this folder: a relative path in a suite
# string (--stage build/stage-dnv) is this folder's.
#
# Without a suite string the canonical list runs: the debug dnv stage's preflight, the F-suite one
# round, SPDK's four suites, the mirror harness, the mutants, the lane suites of concat, gate,
# stripe and blk4k, the lab at one and at four slices, the campaign, the stock baseline, then the
# release dnv stage's preflight and the performance kit's lane matrix, its blk4k layout's raw,
# stock and dnv_base cases and its failover matrix. The lab, the campaign, blk4k's lab cases and
# the kit's dnv stacks run dnv's Go agents (the stage's dnv-agent-test) beside each dnv_tgt, the
# lab's scripted worker driving them. --list prints its suite strings.
#
# Options:
#   --log FILE           the log: vm-run.sh's output of every suite, and the lines below (default
#                        DNV_RESULTS_DIR/regression-<time>.log)
#   --release-hugepages  at the end, also when the script stops early (INT, TERM, HUP or an
#                        error), give each test VM's 2 MiB hugepage pool back (nr_hugepages 0) and delete the nftables table "ip filter" when its
#                        chains hold no rule (SPDK's NVMe-oF test scripts leave it behind): for a
#                        test VM that shares its kernel with the build host (the WSL2 lane,
#                        README.md section 10)
#   --list               print the canonical list, one suite string per line; run nothing
#   -h, --help           this text
#
# Before the first suite, on each test VM (DNV_TEST_VM, and DNV_TEST_VM_MIRROR when it is another
# one): if the 2 MiB pool is below the count of the VM's marker /etc/dnv-test-vm (hugepages=; when
# it records none, scripts/vm-setup.sh's count: 4096, or 2048 on a mirror-only VM), sync, drop the
# page cache, compact memory and set the pool, up to 6 tries: on a VM that shares its kernel with
# the build host the pool may not fill right after a build. A reservation that falls short is
# reported and the suites run anyway (vm-run.sh's preflight judges). The reservation and the
# release run as root on the VM under its lock DNV_VM_DIR/vm.lock (the one vm-run.sh holds for a
# run, waiting up to DNV_LOCK_WAIT seconds), and do nothing on a machine without the marker.
#
# On stdout and in the log, per suite:
#   SUITE [<suite string>] exit=<vm-run.sh's status> seconds=<s> results=[<folders>] verdict=<v>
# results: the folders the run added to DNV_RESULTS_DIR; verdict: the "# VERDICT:" word of their
# summary.txt, PASS or FAIL ("-" for none, e.g. preflight). A suite fails when vm-run.sh exits
# other than 0 (1 failed, 2 wrong use, 75 the VM stayed busy). At the end:
#   TOTAL suites=<n> failed=<n> seconds=<s>
#
# Exit status: 0 every suite passed, 1 a suite failed (or the setup failed), 2 wrong use, 129, 130
# or 143 interrupted (HUP, INT or TERM: the running vm-run.sh gets TERM and stops its run on the VM
# first; the interrupted suite gets a SUITE line with verdict=interrupted, then a TOTAL line).
set -euo pipefail

DNV_PROG=regression.sh
# shellcheck source=lib/common.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

usage() { awk 'NR >= 5 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0"; }
usage_die() {
	printf '%s: %s (scripts/regression.sh --help)\n' "$DNV_PROG" "$*" >&2
	exit 2
}

# The canonical list: one vm-run.sh argument string per line, in the order they run
# (lab/tests/unit/test_regression.py checks each suite it names against scripts/vm-run.sh).
CANONICAL=(
	"--stage build/stage-dnv preflight"
	"--rounds 1 fsuite"
	"spdk-all"
	"mirror --repeat 1"
	"mutants --repeat 2 --timeout 300"
	"concat --repeat 1"
	"gate --repeat 1"
	"stripe --repeat 1"
	"blk4k --repeat 1"
	"--timeout 7800 lab"
	"--timeout 4800 lab --slices=4"
	"--timeout 2400 campaign"
	"stock-baseline"
	"--stage build-rel/stage-dnv preflight"
	"--timeout 2400 --variant release perf -- --layout perf/layouts/lane.json --matrix lane"
	"--timeout 1200 --variant release perf -- --layout perf/layouts/lane-blk4k.json --matrix lane --only raw,stock,dnv_base"
	"--timeout 1200 --variant release perf -- --layout perf/layouts/lane.json --matrix failover"
)

# --- options ------------------------------------------------------------------------------------------
log=
release=0
list=0
while (($#)); do
	case "$1" in
	--log)
		if (($# < 2)) || [[ -z $2 ]]; then usage_die "--log needs a file"; fi
		log=$2
		shift
		;;
	--release-hugepages) release=1 ;;
	--list) list=1 ;;
	-h | --help) usage; exit 0 ;;
	--) shift; break ;;
	-*[[:space:]]*) break ;;
	-*) usage_die "unknown option '$1'" ;;
	*) break ;;
	esac
	shift
done
if ((list)); then
	(($# == 0)) || usage_die "--list runs nothing: no suite string with it"
	printf '%s\n' "${CANONICAL[@]}"
	exit 0
fi
specs=("$@")
((${#specs[@]})) || specs=("${CANONICAL[@]}")
for spec in "${specs[@]}"; do
	read -r -a words <<< "$spec"
	((${#words[@]})) || usage_die "an empty suite string"
	case $spec in
	--log | --release-hugepages | --list | -h | --help)
		usage_die "'$spec' after a suite string: this script's options come before the suite strings"
		;;
	esac
	[[ $spec != *[\"\']* ]] || usage_die "suite string '$spec': a suite string is split on blanks, quotes are not read"
done

# --- the test VMs, the log ----------------------------------------------------------------------------
[[ -z $log || $log == /* ]] || log=$PWD/$log
dnv_load_env
[[ $DNV_LOCK_WAIT =~ ^[0-9]+$ ]] || usage_die "DNV_LOCK_WAIT must be a number of seconds"
cd "$DNV_ROOT"
VM_RUN=$DNV_ROOT/scripts/vm-run.sh
# each test VM once: its ssh destination, its label, the hugepage count to fall back on
VM_ADDR=("$(dnv_vm_addr blobstore)")
VM_LABEL=(blobstore-vm)
VM_HUGE=(4096)
mi=$(dnv_vm_addr mirror)
if [[ $mi == "${VM_ADDR[0]}" ]]; then
	VM_LABEL[0]=blobstore+mirror-vm
else
	VM_ADDR+=("$mi") VM_LABEL+=(mirror-vm) VM_HUGE+=(2048)
fi
log=${log:-$DNV_RESULTS_DIR/regression-$(date +%Y%m%d-%H%M%S).log}
mkdir -p "$(dirname "$log")"
: >> "$log" || die "cannot write the log $log"

# out LINE: LINE in the log, then on stdout (a write error there, e.g. a closed terminal, does not
# stop the run); note TEXT: the same, as a message of this script
out() {
	printf '%s\n' "$*" >> "$log"
	printf '%s\n' "$*" 2> /dev/null || true
}
note() { out "$DNV_PROG: $*"; }

# --- the hugepage pool on the VM ----------------------------------------------------------------------
# Run as root on the VM: reserve|release FALLBACK VM_DIR LOCK_WAIT. Exit status 0 done, 1 not done
# (no marker, no 2 MiB pool, the pool fell short), 75 the VM's lock stayed busy.
VM_POOL=$(
	cat << 'EOF'
set -u
export PATH=$PATH:/usr/sbin:/sbin
mode=$1 fallback=$2 vm_dir=$3 lock_wait=$4
MARKER=/etc/dnv-test-vm
HP=/sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages
if [[ ! -e $MARKER ]]; then
	echo "no marker $MARKER: not a dnv test VM; nothing done"
	exit 1
fi
[[ -w $HP ]] || { echo "this kernel has no 2 MiB hugepage pool ($HP); nothing done"; exit 1; }
mkdir -p "$vm_dir" && exec 9> "$vm_dir/vm.lock" || exit 1
flock -w "$lock_wait" 9 || { echo "$vm_dir/vm.lock stayed busy for $lock_wait s (another run); nothing done"; exit 75; }
if [[ $mode == release ]]; then
	echo 0 > "$HP"
	echo "hugepages: $(cat "$HP") x 2 MiB left"
	if command -v nft > /dev/null && nft list table ip filter > /dev/null 2>&1; then
		# every line that is not the table's or a chain's frame or a base chain's type line with
		# policy accept counts as a rule: such a table is someone else's and stays
		n=$(nft list table ip filter | awk '
			/^[[:space:]]*$/ { next }
			/^[[:space:]]*(table ip filter|chain [^[:space:]]+)[[:space:]]*\{[[:space:]]*$/ { next }
			/^[[:space:]]*type [a-z]+ hook [a-z]+ .*policy accept;[[:space:]]*$/ { next }
			/^[[:space:]]*\}[[:space:]]*$/ { next }
			{ n++ }
			END { print n + 0 }')
		if [[ $n == 0 ]]; then
			nft delete table ip filter && echo "nftables: deleted the table ip filter (no rule in it)"
		else
			echo "nftables: the table ip filter holds $n other line(s): kept"
		fi
	fi
	exit 0
fi
want=$(sed -n 's/^hugepages=//p' "$MARKER" | head -n 1)
[[ $want =~ ^[0-9]+$ ]] || want=$fallback
cur=$(cat "$HP")
if ((cur >= want)); then
	echo "hugepages: $cur x 2 MiB reserved (want $want)"
	exit 0
fi
tries=6
for ((try = 1; try <= tries; try++)); do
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
	((try < tries)) || break
	# give the partial pool back: compaction cannot move reserved pages, the next try starts free
	echo 0 > "$HP"
	sleep 3
done
# never leave the pool smaller than it was found
if ((got < cur)); then
	echo "$cur" > "$HP"
	got=$(cat "$HP")
fi
echo "hugepages: could not reserve $want; $got x 2 MiB reserved"
exit 1
EOF
)

# vm_pool ADDR reserve|release FALLBACK: VM_POOL on the VM as root, sent in the ssh command line as
# scripts/lib/common.sh's vm_script sends a file
vm_pool() {
	local addr=$1 b64
	shift
	b64=$(printf '%s\n' "$VM_POOL" | base64 -w0)
	ssh -n "${DNV_SSH[@]}" "$addr" \
		"sudo bash -c \"\$(printf %s $b64 | base64 -d)\" vm-pool $(q "$@" "$DNV_VM_DIR" "$DNV_LOCK_WAIT")"
}
# pool_all reserve|release: vm_pool on every test VM; a failure is reported, not fatal
pool_all() {
	local i rc text ln
	for i in "${!VM_ADDR[@]}"; do
		rc=0
		text=$(vm_pool "${VM_ADDR[i]}" "$1" "${VM_HUGE[i]}" 2>&1) || rc=$?
		if [[ -n $text ]]; then
			while IFS= read -r ln; do out "${VM_LABEL[i]}: $ln"; done <<< "$text"
		fi
		((rc == 0)) || note "WARNING: ${VM_LABEL[i]}: the hugepage $1 step did not complete (exit $rc; above)"
	done
	return 0
}

# --- the suites ---------------------------------------------------------------------------------------
# result_dirs: the folders of DNV_RESULTS_DIR (vm-run.sh adds one per run), sorted
result_dirs() {
	[[ -d $DNV_RESULTS_DIR ]] || return 0
	find "$DNV_RESULTS_DIR" -mindepth 1 -maxdepth 1 -type d ! -name '.*' -printf '%f\n' | LC_ALL=C sort || true
}

T0=$SECONDS
CHILD=
SPEC=
RELEASED=0
# release_pool: with --release-hugepages, give the pool back, once
release_pool() {
	((release && !RELEASED)) || return 0
	RELEASED=1
	pool_all release
}
# on_signal STATUS: stop the running vm-run.sh (TERM: it stops its run on the VM, collects and
# cleans, then unlocks), write its SUITE line and the TOTAL line, give the pool back with
# --release-hugepages, exit STATUS
on_signal() {
	trap '' INT TERM HUP
	if [[ -n $CHILD ]]; then
		note "interrupted: stopping scripts/vm-run.sh (it stops its run on the VM and cleans first)"
		kill -TERM "$CHILD" 2> /dev/null || true
		wait "$CHILD" 2> /dev/null || true
	fi
	if [[ -n $SPEC ]]; then
		mapfile -t new < <(LC_ALL=C comm -13 <(printf '%s\n' "$before") <(result_dirs) | sed '/^$/d')
		out "SUITE [$SPEC] exit=interrupted seconds=$((SECONDS - t)) results=[${new[*]}] verdict=interrupted"
	fi
	out "TOTAL suites=${#specs[@]} failed=$((${failed:-0} + 1)) seconds=$((SECONDS - T0)) interrupted"
	release_pool
	exit "$1"
}
trap 'on_signal 130' INT
trap 'on_signal 143' TERM
trap 'on_signal 129' HUP

note "$(date -Is): ${#specs[@]} suite(s); results in $DNV_RESULTS_DIR; log $log"
for f in build*/stage-*/DNV_SOURCE; do
	if [[ -f $f ]]; then note "stage ${f%/DNV_SOURCE}: $(head -n 1 "$f")"; fi
done
pool_all reserve
# an early exit (an error under set -e) gives the pool back too
trap 'release_pool' EXIT

failed=0
for spec in "${specs[@]}"; do
	read -r -a words <<< "$spec"
	before=$(result_dirs)
	t=$SECONDS
	SPEC=$spec
	printf '\n## %s scripts/vm-run.sh %s\n' "$(date -Is)" "$spec" >> "$log"
	# in the background, so that a signal reaches on_signal at once (bash runs a trap only after
	# the foreground command); a background command ignores INT, so on_signal sends TERM
	rc=0
	"$VM_RUN" "${words[@]}" < /dev/null >> "$log" 2>&1 &
	CHILD=$!
	wait "$CHILD" || rc=$?
	CHILD=
	SPEC=
	secs=$((SECONDS - t))
	mapfile -t new < <(LC_ALL=C comm -13 <(printf '%s\n' "$before") <(result_dirs) | sed '/^$/d')
	verdict=
	for d in "${new[@]}"; do
		v=
		f=$DNV_RESULTS_DIR/$d/summary.txt
		if [[ -f $f ]]; then v=$(sed -n 's/^# VERDICT: *//p' "$f" | tail -n 1) || v=; fi
		verdict+=${verdict:+,}${v:--}
	done
	out "SUITE [$spec] exit=$rc seconds=$secs results=[${new[*]}] verdict=${verdict:--}"
	((rc == 0)) || failed=$((failed + 1))
done

trap - INT TERM HUP
release_pool
out "TOTAL suites=${#specs[@]} failed=$failed seconds=$((SECONDS - T0))"
((failed == 0)) || exit 1
exit 0

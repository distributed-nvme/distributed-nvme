#!/usr/bin/env bash
#
# lanesuite.sh — the lane mode of the system suites: every role of a suite
# (the control plane, each controller node, each disk node "machine", each
# host) is a set of processes on the one lane, which every role flag of the
# suite names as its ssh destination. Sourced, not run, by a suite in lane
# mode; it stands on integtest/lanelib.sh (staging, the locks, the hugepage
# pool, the release and its residue check), which it sources.
#
# A role has, apart from the ssh destination:
#   - an address of its own on the loopback, 127.0.0.x (LS_ADDR), which its
#     processes bind and the records name: the destination's name need not
#     resolve on the lane;
#   - ports of its own on that address (the suite's, or ls_port's block);
#   - a work folder, LANE_DIR/<role> (ls_dir), holding its processes' logs,
#     pid files, disks and stores;
#   - a process group: the role's launcher, a bash started with setsid, starts
#     every process of the role, so that they share its process group and a
#     signal to the group reaches the whole "machine" at once;
#   - for a node, one dnv_tgt of its kind (a disk node's, a controller node's,
#     or an SPDK host's), with a core mask disjoint from every other
#     dnv_tgt's of the suite (LS_MASK) and its own -s size (LS_MEM).
# Every process a suite starts carries DNV_LANE_SUITE=<suite> in its
# environment; the sweep and the residue checks find the suite's processes by
# it, and never touch another.
#
# The roles and their defaults (a suite may change an entry before it uses
# the role):
#   role    address      dnv_tgt core mask  -s MiB   ports (ls_port)
#   cp0     127.0.0.10   -                  -        31000-31099
#   cn0     127.0.0.11   0x1                1024     31100-31199
#   cn1     127.0.0.12   0x4                1024     31200-31299
#   cn2     127.0.0.13   0x10               1024     31300-31399
#   dn0     127.0.0.21   0x20               768      31400-31499
#   dn1     127.0.0.22   0x40               768      31500-31599
#   dn2     127.0.0.23   0x8                768      31600-31699
#   dn3     127.0.0.24   0x2                768      31700-31799
#   host0   127.0.0.31   -                  -        31800-31899
#   host1   127.0.0.32   0x80               768      31900-31999
# The masks of cn0-cn2, dn0, dn1 and host1 leave cores 1 and 3 to the
# agents, the control plane, the kernel host and the tools (every reactor
# busy-polls its core); dn2 and dn3 take those two cores. The kind of a role
# is its name without the number: cp, cn, dn or host. host0 is the lane's
# kernel NVMe/TCP host; host1 an SPDK host process (a test-build dnv_tgt with
# the host's start-up config: bdev_retry_count 3).
#
# A suite in lane mode calls, in this order:
#   ls_init DEST          lanelib's lane_init with DEST, the lane; the exit
#                         handler ls_on_exit
#   ls_build_go NAME PKG [TAGS]
#                         a Go program built for the lane (CGO_ENABLED=0), to
#                         LS_BIN/NAME there; ls_add_file PATH [NAME] any other
#                         file
#   ls_setup [--tgts "ROLE..."] [--no-deploy]
#                         the stage, the deploy (vm-run.sh
#                         --keep-kernel-hosts; ls_setup fails when a kernel
#                         NVMe controller that is not the suite's went
#                         during it), the lane's lock, the run
#                         folder with the role configs, the files and the
#                         lane-side helper, the sweep of what an earlier run
#                         of the suite left, the hugepage pool (at least the
#                         -s sizes of the dnv_tgt the roles ROLE run
#                         together)
# then, as it needs (each returns non-zero with its reason on stderr; call it
# as `ls_x ... || die "..."`; what the run holds is kept on the lane, so any
# of them may run inside a $(...)):
#   roles and processes:
#     ls_addr ROLE, ls_port ROLE N, ls_dir ROLE, ls_mkdir ROLE SUB [--user]
#     ls_role_up ROLE     the role's folder and launcher; ls_roles the roles
#     ls_start ROLE NAME [--user] [--env K=V]... [--cwd DIR] [--restart]
#              -- CMD...  CMD in the role's process group, as root or with
#                         --user as the ssh user, its output into
#                         ls_dir/NAME.log; prints its pid
#     ls_pid, ls_alive, ls_signal, ls_stop, ls_kill, ls_restart, ls_log
#                         ROLE NAME ...
#     ls_wait_listen ROLE PORT [SECS]
#   dnv_tgt (one per role, process tgt):
#     ls_tgt_start ROLE [--build test|product] [--config dn|cn|host]
#                  [--mask M] [--mem MIB] [-- ARG...]
#     ls_tgt_sock, ls_tgt_stop, ls_tgt_kill, ls_tgt_restart ROLE
#     ls_tgt_info ROLE KEY  mask, mem, cfg, bin, or pid while it runs
#     ls_tgts_stop        every dnv_tgt that runs, checked (exit 0, no
#                         sanitizer or failed-assert line)
#     ls_rpc ROLE METHOD [PARAMS]
#   agents and nodes:
#     ls_dn_agent_start ROLE I --grpc-port P --tr-port Q [--bin B]
#                       [--disk PATH | --disk-gib G] [-- ARG...]
#     ls_cn_agent_start ROLE --grpc-port P --tr-port Q [--bin B]
#                       [--capacity BYTES] [-- ARG...]
#     ls_dn_machine_start ROLE N ..., ls_cn_machine_start ROLE ...
#     ls_node_check ROLE [I]       the node check (dnv-agent check) of the role
#     ls_node_kill ROLE   kill -9 of the role's process group: a machine reset
#     ls_node_freeze ROLE, ls_node_thaw ROLE
#                         SIGSTOP and SIGCONT of the group (thaw: dnv_tgt first)
#     ls_node_down ROLE [--wipe]   an orderly stop of the whole role
#     ls_node_restart ROLE         the launcher, dnv_tgt and the agents again
#   hosts:
#     ls_host_nqn HOST [IDENT], ls_host_id NQN
#     ls_kh_connect HOST TRADDR TRSVCID SUBNQN [--hostnqn NQN] [-- ARG...]
#     ls_kh_ours [SUBNQN], ls_kh_disconnect [SUBNQN]
#     ls_spdk_attach ROLE NAME TRADDR TRSVCID SUBNQN [--hostnqn NQN]
#                    [--params JSON]
#     ls_spdk_discovery ROLE NAME TRADDR TRSVCID [--hostnqn NQN] [--params JSON]
#     ls_spdk_detach ROLE NAME
#   faults by packet, in the suite's own nftables table (inet dnvlane_<suite>):
#     ls_nft_cut_listener TAG ADDR PORT, ls_nft_cut_pair TAG SRC DST PORT,
#     ls_nft_cut_node TAG ADDR, ls_nft_cut_from TAG SRC ADDR:PORT...,
#     ls_nft_rule TAG RULE..., ls_nft_undo TAG, ls_nft_restore, ls_nft_list
#     ls_nft_hits TAG     the packets each counting rule of TAG dropped
#   checks:
#     ls_tgt_listing ROLE, ls_tgt_residue ROLE [ALLOW_RE]
#     ls_proc_list, ls_proc_residue [ALLOW_RE]
#     ls_crash_scan       the sanitizer and failed-assert lines of every
#                         dnv_tgt log, the Go crash lines of every other log
#     ls_now, ls_pause WHAT FROM TO
#   ls_cleanup_only DEST  a suite's --cleanup-only in lane mode
#
# The exit handler, also on INT, TERM and HUP: the suite's hook first
# (LS_EXIT_HOOK, called with the exit status: its diagnostics), then the
# teardown: every program but dnv_tgt stopped (SIGTERM, SIGKILL after
# LS_STOP_S), the kernel host's controllers of the suite disconnected, every
# dnv_tgt that runs stopped and checked, every process of the suite left
# killed, the suite's nftables table deleted, the suite's residue checked;
# then lanelib's release (its clean leaves the kernel's controllers alone:
# LANE_KEEP_KERNEL_HOST=1), which gives the hugepage pool back, fetches every
# log of the run folder into LANE_LOCAL and prints LANE_LOGS=<folder>. A
# teardown that finds something left, or a dnv_tgt that stops badly, makes
# the exit status 1. A suite that installs its own EXIT trap instead ends it
# with `(exit "$rc"); ls_on_exit`.
#
# Never from a suite: nvme disconnect-all, an unload of nvme_tcp or any other
# module, tc on the loopback (it is the build host's too), a pkill by
# pattern. A suite reaches only its own processes (by pid file and start
# time, or by the suite's mark), its own kernel controllers (by the host NQNs
# of ls_host_nqn), its own nftables table and its own run folder.
#
# Settings: those of lanelib.sh (LANE_PROG, LANE_SUITE, ..., set before it
# is sourced), and these, set before or after it is sourced (each is read
# when a function runs):
#   LS_EXIT_HOOK          a function the exit handler calls first
#   LS_AGENT_BIN          the agent's file in LS_BIN (dnv-agent-test)
#   LS_DISK_GIB           a disk node agent's image file, GiB (4)
#   LS_STOP_S             seconds a program gets after SIGTERM (30)
#   LS_START_S            seconds a start waits for the pid (10)

LANE_KEEP_KERNEL_HOST=1
# shellcheck source=lanelib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lanelib.sh"

LS_EXIT_HOOK=${LS_EXIT_HOOK:-}
LS_AGENT_BIN=${LS_AGENT_BIN:-dnv-agent-test}
LS_DISK_GIB=${LS_DISK_GIB:-4}
LS_STOP_S=${LS_STOP_S:-30}
LS_START_S=${LS_START_S:-10}
# The first part of every host NQN ls_host_nqn makes: the kernel controllers
# of a suite are those whose host NQN starts with it and the suite's name.
LS_NQN_BASE=nqn.2026-12.io.dnv-lane

declare -gA LS_ADDR=(
	[cp0]=127.0.0.10
	[cn0]=127.0.0.11 [cn1]=127.0.0.12 [cn2]=127.0.0.13
	[dn0]=127.0.0.21 [dn1]=127.0.0.22 [dn2]=127.0.0.23 [dn3]=127.0.0.24
	[host0]=127.0.0.31 [host1]=127.0.0.32
)
declare -gA LS_MASK=(
	[cn0]=0x1 [cn1]=0x4 [cn2]=0x10
	[dn0]=0x20 [dn1]=0x40 [dn2]=0x8 [dn3]=0x2
	[host1]=0x80
)
declare -gA LS_MEM=(
	[cn0]=1024 [cn1]=1024 [cn2]=1024
	[dn0]=768 [dn1]=768 [dn2]=768 [dn3]=768
	[host1]=768
)
declare -gA LS_PORT_BASE=(
	[cp0]=31000 [cn0]=31100 [cn1]=31200 [cn2]=31300
	[dn0]=31400 [dn1]=31500 [dn2]=31600 [dn3]=31700
	[host0]=31800 [host1]=31900
)

# State.
LS_SUITE=
LS_RUN=
LS_TABLE=
LS_NQN_PREFIX=
LS_HELPER=
LS_BIN=
LS_USER=
LS_ON_LANE=0
LS_FILES=()
# The mask of each role's dnv_tgt, for ls_tgt_start's overlap check. What
# the run holds otherwise (each start's request, the restart order, each
# dnv_tgt's settings) is kept on the lane, in the role's folder, so that a
# function called in a $(...) loses nothing.
declare -gA LS_TGT_MASK=()

ls_err() { printf '%s: %s\n' "$LANE_PROG" "$*" >&2; }

# ---------------------------------------------------------------------------
# The lane side: the helper, run as root in the run folder
# ---------------------------------------------------------------------------

LS_HELPER_TEXT=$(
	cat << 'EOF'
# lanesuite_lane.sh — integtest/lanesuite.sh's commands on the lane, run as
# root: bash lanesuite_lane.sh <command> <arg>...
set -u
export PATH=$PATH:/usr/sbin:/sbin LC_ALL=C
MARKER=/etc/dnv-test-vm
[[ -e $MARKER ]] || { echo "no marker $MARKER: nothing done" >&2; exit 1; }
cmd=${1:-}
(($#)) && shift

# stat_field PID N: field N (from 3 on) of the process's stat line, read
# after the command's closing parenthesis.
stat_field() {
	local s f
	s=$(cat "/proc/$1/stat" 2> /dev/null) || return 1
	s=${s##*) }
	read -r -a f <<< "$s"
	[[ -n ${f[$2 - 3]:-} ]] || return 1
	printf '%s\n' "${f[$2 - 3]}"
}

# starttime PID: when the process started (clock ticks since boot), which
# tells it from a later process of the same pid; nothing for a zombie.
starttime() {
	local st
	st=$(stat_field "$1" 3) || return 1
	[[ $st != Z && $st != X ]] || return 1
	stat_field "$1" 22
}

# ours DIR NAME: the pid of process NAME of the role folder DIR, while the
# process its pid file and its start file name runs.
ours() {
	local pid st
	pid=$(cat "$1/$2.pid" 2> /dev/null) || return 1
	[[ $pid =~ ^[0-9]+$ ]] || return 1
	st=$(cat "$1/$2.start" 2> /dev/null) || return 1
	[[ -n $st && $(starttime "$pid") == "$st" ]] || return 1
	printf '%s\n' "$pid"
}

# leader DIR: the pid of the role's launcher, which is its process group's
# id, while it runs.
leader() {
	local pg st
	pg=$(cat "$1/role.pgid" 2> /dev/null) || return 1
	[[ $pg =~ ^[0-9]+$ ]] || return 1
	st=$(cat "$1/role.start" 2> /dev/null) || return 1
	[[ -n $st && $(starttime "$pg") == "$st" ]] || return 1
	printf '%s\n' "$pg"
}

# env_has PID WORD...: the process's environment holds every WORD.
env_has() {
	local p=$1 w
	shift
	[[ -r /proc/$p/environ ]] || return 1
	for w; do
		grep -qzxF -e "$w" "/proc/$p/environ" 2> /dev/null || return 1
	done
}

# tagged WORD...: the pids of the processes whose environment holds every
# WORD (the suite's mark), but this helper's.
tagged() {
	local p pid
	for p in /proc/[0-9]*; do
		pid=${p#/proc/}
		((pid == $$ || pid == BASHPID)) && continue
		env_has "$pid" "$@" && printf '%s\n' "$pid"
	done
	return 0
}

# members DIR PGID: the pids of the role's processes: those of the group
# PGID, and those that carry the role's folder in their environment.
members() {
	local dir=$1 pg=$2 p pid
	for p in /proc/[0-9]*; do
		pid=${p#/proc/}
		((pid == $$ || pid == BASHPID)) && continue
		if [[ -n $pg && $(stat_field "$pid" 5) == "$pg" ]] ||
			env_has "$pid" "DNV_LANE_DIR=$dir"; then
			starttime "$pid" > /dev/null && printf '%s\n' "$pid"
		fi
	done
	return 0
}

# describe PID...: one line per process: its pid, the name it was started
# under, its role folder and its executable.
describe() {
	local pid name dir exe
	for pid; do
		name=$(tr '\0' '\n' < "/proc/$pid/environ" 2> /dev/null | sed -n 's/^DNV_LANE_NAME=//p')
		dir=$(tr '\0' '\n' < "/proc/$pid/environ" 2> /dev/null | sed -n 's/^DNV_LANE_DIR=//p')
		exe=$(readlink "/proc/$pid/exe" 2> /dev/null) || exe=?
		printf '%s %s %s %s\n' "$pid" "${dir##*/}/${name:--}" "$dir" "$exe"
	done
}

# kill_all SIG PID...: SIG to each, then up to 10 s for them to end; prints
# what is left.
kill_all() {
	local sig=$1 pid end left
	shift
	(($#)) || return 0
	kill -s "$sig" "$@" 2> /dev/null
	end=$((SECONDS + 10))
	while :; do
		left=()
		for pid; do starttime "$pid" > /dev/null && left+=("$pid"); done
		((${#left[@]} == 0 || SECONDS >= end)) && break
		sleep 0.1
	done
	((${#left[@]} == 0)) || { describe "${left[@]}"; return 1; }
}

# tgt_files DIR STEM PID: what SPDK leaves of a dnv_tgt that was killed: its
# socket, and its hugepage, shared memory and DPDK runtime files.
tgt_files() {
	rm -f "$1/$2.sock" "$1/$2.sock.lock"
	[[ $3 =~ ^[0-9]+$ ]] || return 0
	rm -rf /dev/hugepages/spdk_pid"$3"map_* /dev/shm/spdk_pid"$3"* /dev/shm/*_trace.pid"$3" \
		/var/run/dpdk/spdk_pid"$3"
}

# role_serve DIR: the role's launcher, a session and process group of its
# own: it starts each request it reads from DIR/ctl.fifo in the background,
# beside a supervisor that records its pid and its exit status.
role_serve() {
	local dir=$1 line
	cd "$dir" || exit 1
	exec 3<> "$dir/ctl.fifo" || exit 1
	[[ $(stat_field $$ 5) == "$$" ]] || { echo "the launcher $$ leads no process group"; exit 1; }
	starttime $$ > role.start.tmp && mv role.start.tmp role.start
	echo $$ > role.pgid.tmp && mv role.pgid.tmp role.pgid
	echo "$(date -Is) launcher $$ of $dir"
	while IFS= read -r -u 3 line; do
		[[ -n $line ]] || continue
		launch "$dir" "$line" &
	done
}

# launch DIR REQUEST: one start, in a supervisor of its own (a child of the
# launcher, in its process group). The request is the base64 of NUL-ended
# fields: name, user (root or a login), log, folder, the count of the
# environment words, those words, the command.
launch() {
	local dir=$1 f=() name user log cwd nenv pid rc=0 gid
	exec 3<&-
	mapfile -d '' -t f < <(printf '%s' "$2" | base64 -d 2> /dev/null)
	if ((${#f[@]} < 6)) || [[ ! ${f[4]} =~ ^[0-9]+$ ]]; then
		echo "$(date -Is) a request that does not decode"
		return 0
	fi
	name=${f[0]} user=${f[1]} log=${f[2]} cwd=${f[3]} nenv=${f[4]}
	local envs=("${f[@]:5:nenv}") argv=("${f[@]:5+nenv}")
	((${#argv[@]})) || { echo "$(date -Is) $name: no command"; return 0; }
	rm -f "$dir/$name.rc"
	printf '==== %s: %s\n' "$(date -Is)" "${argv[*]}" >> "$log"
	if [[ $user == root ]]; then
		(cd "$cwd" && exec env DNV_LANE_NAME="$name" "${envs[@]}" "${argv[@]}") \
			>> "$log" 2>&1 < /dev/null &
	else
		gid=$(id -g "$user") || gid=
		(cd "$cwd" && exec setpriv --reuid="$user" --regid="$gid" --init-groups --reset-env \
			env DNV_LANE_SUITE="$DNV_LANE_SUITE" DNV_LANE_RUN="$DNV_LANE_RUN" \
			DNV_LANE_DIR="$DNV_LANE_DIR" DNV_LANE_NAME="$name" "${envs[@]}" "${argv[@]}") \
			>> "$log" 2>&1 < /dev/null &
	fi
	pid=$!
	echo "$pid" > "$dir/$name.pid.tmp" && mv "$dir/$name.pid.tmp" "$dir/$name.pid"
	wait "$pid" || rc=$?
	echo "$rc" > "$dir/$name.rc"
	printf '==== %s: exit status %s\n' "$(date -Is)" "$rc" >> "$log"
}

# role_up DIR SUITE RUN: the role's folder and its launcher, started unless
# it runs; prints its pid, the role's process group.
role_up() {
	local dir=$1 suite=$2 run=$3 pg end
	mkdir -p "$dir" && chmod 755 "$dir" || return 1
	if pg=$(leader "$dir"); then
		echo "$pg"
		return 0
	fi
	rm -f "$dir/ctl.fifo" "$dir/role.pgid" "$dir/role.start"
	mkfifo -m 600 "$dir/ctl.fifo" || return 1
	setsid env DNV_LANE_SUITE="$suite" DNV_LANE_RUN="$run" DNV_LANE_DIR="$dir" \
		bash "$0" role_serve "$dir" >> "$dir/role.log" 2>&1 < /dev/null &
	end=$((SECONDS + 10))
	until pg=$(leader "$dir"); do
		if ((SECONDS >= end)); then
			echo "the launcher of $dir did not start; role.log ends:" >&2
			tail -n 20 "$dir/role.log" >&2
			return 1
		fi
		sleep 0.05
	done
	echo "$pg"
}

# do_start DIR NAME REQUEST SECS: one start through the role's launcher,
# its request kept in DIR/NAME.req for a start again; prints the pid.
do_start() {
	local dir=$1 name=$2 req=$3 secs=$4 f=() log pid st end
	mapfile -d '' -t f < <(printf '%s' "$req" | base64 -d 2> /dev/null)
	((${#f[@]} >= 6)) && [[ ${f[0]} == "$name" ]] || { echo "$name: a request that does not decode" >&2; return 1; }
	log=${f[2]}
	if pid=$(ours "$dir" "$name"); then
		echo "$name runs already (pid $pid)" >&2
		return 1
	fi
	rm -f "$dir/$name.pid" "$dir/$name.start" "$dir/$name.rc"
	printf '%s\n' "$req" > "$dir/$name.req"
	exec 4> "$dir/ctl.lock"
	flock -w 30 4 || { echo "the launcher's lock of $dir" >&2; return 1; }
	# shellcheck disable=SC2016 # the inner shell's own script
	timeout 10 bash -c 'printf "%s\n" "$1" > "$2"' lanesuite "$req" "$dir/ctl.fifo" ||
		{ echo "cannot reach the launcher of $dir" >&2; return 1; }
	exec 4>&-
	end=$((SECONDS + secs))
	until [[ -s $dir/$name.pid ]]; do
		((SECONDS < end)) || { echo "$name: no pid within $secs s" >&2; return 1; }
		sleep 0.05
	done
	pid=$(cat "$dir/$name.pid")
	if ! st=$(starttime "$pid"); then
		sleep 0.5
		echo "$name exited at once (exit status $(cat "$dir/$name.rc" 2> /dev/null || echo unknown)); $log ends:" >&2
		tail -n 20 "$log" >&2
		return 1
	fi
	echo "$st" > "$dir/$name.start"
	echo "$pid"
}

case $cmd in
role_serve) # DIR
	role_serve "$1"
	;;
role_up) # DIR SUITE RUN
	role_up "$@"
	;;
roles) # ROOT: the roles of the run folder ROOT, those with a launcher's log
	for d in "$1"/*/; do
		[[ -e $d/role.log ]] && basename "$d"
	done
	exit 0
	;;
role_kill) # DIR: kill -9 of the role's group and of every process of the role; prints the time
	dir=$1
	pg=$(leader "$dir") || pg=
	at=$EPOCHREALTIME
	[[ -n $pg ]] && kill -KILL -- "-$pg" 2> /dev/null
	mapfile -t pids < <(members "$dir" "$pg")
	kill_all KILL "${pids[@]}" >&2 || { echo "processes of $dir survive kill -9" >&2; exit 1; }
	for t in "$dir"/*.tgt; do
		[[ -e $t ]] || continue
		stem=${t##*/}
		stem=${stem%.tgt}
		tgt_files "$dir" "$stem" "$(cat "$dir/$stem.pid" 2> /dev/null)"
	done
	rm -f "$dir/role.pgid" "$dir/role.start" "$dir/ctl.fifo"
	echo "$at"
	;;
role_signal) # DIR SIG: SIG to the role's process group
	pg=$(leader "$1") || { echo "the launcher of $1 does not run" >&2; exit 1; }
	kill -s "$2" -- "-$pg"
	;;
role_cont) # DIR [STEM]: SIGCONT to the dnv_tgt STEM first, then to the group
	if [[ -n ${2:-} ]] && pid=$(ours "$1" "$2"); then kill -s CONT "$pid"; fi
	pg=$(leader "$1") || { echo "the launcher of $1 does not run" >&2; exit 1; }
	kill -s CONT -- "-$pg"
	;;
role_wipe) # DIR: the role's folder emptied; refused while a process of the role runs
	dir=$1
	pg=$(leader "$dir") || pg=
	mapfile -t pids < <(members "$dir" "$pg")
	((${#pids[@]} == 0)) || { echo "processes of $dir run: $(describe "${pids[@]}")" >&2; exit 1; }
	rm -rf "${dir:?}"/* && echo "wiped $dir"
	;;
start) # DIR SUITE RUN NAME REQUEST SECS [restart]: a start through the role's launcher (started
	# first unless it runs); with "restart", NAME joins the role's restart list; prints the pid
	dir=$1 suite=$2 run=$3 name=$4 req=$5 secs=$6
	role_up "$dir" "$suite" "$run" > /dev/null || exit 1
	do_start "$dir" "$name" "$req" "$secs" || exit 1
	if [[ ${7:-} == restart ]] && ! grep -qxF -e "$name" "$dir/restart.list" 2> /dev/null; then
		echo "$name" >> "$dir/restart.list"
	fi
	;;
restart) # DIR SUITE RUN NAME SECS: NAME started again by its last request; prints the pid
	dir=$1 suite=$2 run=$3 name=$4 secs=$5
	req=$(cat "$dir/$name.req" 2> /dev/null) || { echo "$name was never started in $dir" >&2; exit 1; }
	role_up "$dir" "$suite" "$run" > /dev/null || exit 1
	do_start "$dir" "$name" "$req" "$secs"
	;;
restart_list) # DIR: the names a node's restart starts again, in order
	cat "$1/restart.list" 2> /dev/null
	exit 0
	;;
alive) # DIR NAME: exit 0 and the pid while it runs
	ours "$1" "$2"
	;;
signal) # DIR NAME SIG
	pid=$(ours "$1" "$2") || { echo "$2 does not run" >&2; exit 1; }
	kill -s "$3" "$pid" && echo "$pid"
	;;
stop) # DIR NAME SIG SECS: SIG, then up to SECS for the end
	dir=$1 name=$2 sig=$3 secs=$4
	pid=$(ours "$dir" "$name") || { echo "$name: not running"; exit 0; }
	kill -s "$sig" "$pid"
	end=$((SECONDS + secs))
	while ours "$dir" "$name" > /dev/null && ((SECONDS < end)); do sleep 0.1; done
	if ours "$dir" "$name" > /dev/null; then
		echo "$name: still running $secs s after SIG$sig" >&2
		exit 1
	fi
	end=$((SECONDS + 2))
	while [[ ! -s $dir/$name.rc ]] && ((SECONDS < end)); do sleep 0.1; done
	echo "$name: stopped (exit status $(cat "$dir/$name.rc" 2> /dev/null || echo unknown))"
	;;
stop_all) # DIR SKIP SECS: every process of the role's pid files but SKIP (a dnv_tgt):
	# SIGTERM to all, SIGKILL to those left after SECS
	dir=$1 skip=$2 secs=$3
	pids=()
	for f in "$dir"/*.pid; do
		[[ -e $f ]] || continue
		name=${f##*/}
		name=${name%.pid}
		[[ $name == "$skip" ]] && continue
		pid=$(ours "$dir" "$name") && pids+=("$pid")
	done
	((${#pids[@]})) || exit 0
	kill -s TERM "${pids[@]}" 2> /dev/null
	end=$((SECONDS + secs))
	while ((SECONDS < end)); do
		left=()
		for pid in "${pids[@]}"; do starttime "$pid" > /dev/null && left+=("$pid"); done
		((${#left[@]})) || exit 0
		sleep 0.2
	done
	echo "SIGKILL after $secs s: $(describe "${left[@]}")" >&2
	kill_all KILL "${left[@]}" >&2
	;;
tgt_prep) # DIR STEM [MASK MEM CFG BIN]: before a dnv_tgt's start: what one that no longer runs
	# left removed; DIR/STEM.tgt, which marks a dnv_tgt's files, holds its settings (kept as
	# they are when none is given)
	dir=$1 stem=$2
	if pid=$(ours "$dir" "$stem"); then
		echo "$stem runs already (pid $pid)" >&2
		exit 1
	fi
	tgt_files "$dir" "$stem" "$(cat "$dir/$stem.pid" 2> /dev/null)"
	rm -f "$dir/$stem.pid" "$dir/$stem.start" "$dir/$stem.rc"
	if (($# >= 6)); then
		printf 'mask=%s\nmem=%s\ncfg=%s\nbin=%s\n' "$3" "$4" "$5" "$6" > "$dir/$stem.tgt"
	fi
	[[ -s $dir/$stem.tgt ]] || { echo "$dir/$stem.tgt holds no settings" >&2; exit 1; }
	;;
tgt_info) # DIR STEM: a dnv_tgt's settings (mask, mem, cfg, bin) and, while it runs, pid=
	[[ -s $1/$2.tgt ]] || { echo "no dnv_tgt $2 in $1" >&2; exit 1; }
	cat "$1/$2.tgt"
	pid=$(ours "$1" "$2") && echo "pid=$pid"
	exit 0
	;;
tgt_kill) # DIR STEM: kill -9 of a dnv_tgt alone (a crash); prints the time of the kill
	dir=$1 stem=$2
	pid=$(ours "$dir" "$stem") || { echo "$stem of $dir does not run" >&2; exit 1; }
	at=$EPOCHREALTIME
	kill_all KILL "$pid" >&2 || exit 1
	end=$((SECONDS + 10))
	while [[ ! -s $dir/$stem.rc ]] && ((SECONDS < end)); do sleep 0.1; done
	tgt_files "$dir" "$stem" "$pid"
	echo "$at"
	;;
sweep) # SUITE: kill -9 of every process of every run of the suite
	mapfile -t pids < <(tagged "DNV_LANE_SUITE=$1")
	((${#pids[@]})) || exit 0
	describe "${pids[@]}" | sed 's/^/swept: /'
	kill_all KILL "${pids[@]}" || exit 1
	;;
procs) # SUITE: the suite's processes, one line each: pid, role/name, folder, executable
	mapfile -t pids < <(tagged "DNV_LANE_SUITE=$1")
	((${#pids[@]})) || exit 0
	describe "${pids[@]}"
	;;
stale) # VM_DIR SUITE CUR: earlier run folders of the suite: their logs moved below CUR/stale/, the folders removed
	vm_dir=$1 suite=$2 cur=$3
	for d in "$vm_dir"/go/"$suite"-*/; do
		d=${d%/}
		[[ -d $d && $d != "$cur" ]] || continue
		[[ ${d##*/} =~ ^$suite-[0-9]{8}-[0-9]{6}-[0-9]+$ ]] || continue
		to=$cur/stale/${d##*/}
		mkdir -p "$to"
		(cd "$d" && find . -name '*.log' -type f -print0 | xargs -0 -r cp --parents -t "$to") 2> /dev/null
		rm -rf "$d" && echo "stale: $d removed (its logs in $to)"
	done
	;;
mkdir) # PATH OWNER: a folder owned by OWNER (root or a login)
	mkdir -p "$1" && chown "$2:$(id -g "$2")" "$1"
	;;
mkimg) # PATH BYTES: a sparse image file, unless one is there
	[[ -e $1 ]] || truncate -s "$2" "$1"
	;;
now) # this machine's time, in seconds since the epoch
	echo "$EPOCHREALTIME"
	;;
listen) # ADDR PORT SECS: until a socket listens on ADDR:PORT
	addr=$1 port=$2 end=$((SECONDS + $3))
	while :; do
		while read -r _ _ _ local _; do
			case $local in
			"$addr:$port" | "0.0.0.0:$port" | "*:$port" | "[::]:$port") exit 0 ;;
			esac
		done < <(ss -Hltn "sport = :$port" 2> /dev/null)
		((SECONDS < end)) || { echo "nothing listens on $addr:$port after $3 s" >&2; exit 1; }
		sleep 0.2
	done
	;;
rpc) # SOCK METHOD [PARAMS]: one JSON-RPC call; its result as one line of JSON
	python3 - "$@" << 'PY'
import json, socket, sys
sock, method = sys.argv[1], sys.argv[2]
req = {"jsonrpc": "2.0", "id": 1, "method": method}
if len(sys.argv) > 3 and sys.argv[3]:
    req["params"] = json.loads(sys.argv[3])
s = socket.socket(socket.AF_UNIX)
s.settimeout(600)
try:
    s.connect(sock)
except OSError as e:
    sys.exit("%s: %s: %s" % (method, sock, e))
s.sendall(json.dumps(req).encode())
dec = json.JSONDecoder()
buf = b""
while True:
    chunk = s.recv(1 << 16)
    if not chunk:
        sys.exit("%s: the connection closed before an answer" % method)
    buf += chunk
    try:
        ans, _ = dec.raw_decode(buf.decode().lstrip())
        break
    except ValueError:
        continue
if "error" in ans:
    sys.exit("%s: %s" % (method, json.dumps(ans["error"])))
print(json.dumps(ans.get("result"), separators=(",", ":")))
PY
	;;
listing) # SOCK [ALLOW_RE]: what the dnv_tgt holds, as one line of JSON: bdevs, stores,
	# subsystems (the discovery subsystem left out), bdev_nvme controllers; with ALLOW_RE, the
	# objects whose name it does not find (re.search), "<kind>: <name>" each, and exit status 1
	# when any (2 when the listing fails)
	python3 - "$@" << 'PY'
import json, re, socket, sys
s = socket.socket(socket.AF_UNIX)
s.settimeout(120)
try:
    s.connect(sys.argv[1])
except OSError as e:
    print(e)
    sys.exit(2)
dec = json.JSONDecoder()
def call(n, method):
    s.sendall(json.dumps({"jsonrpc": "2.0", "id": n, "method": method}).encode())
    buf = b""
    while True:
        chunk = s.recv(1 << 16)
        if not chunk:
            print("%s: the connection closed before an answer" % method)
            sys.exit(2)
        buf += chunk
        try:
            ans, _ = dec.raw_decode(buf.decode().lstrip())
            break
        except ValueError:
            continue
    if "error" in ans:
        print("%s: %s" % (method, json.dumps(ans["error"])))
        sys.exit(2)
    return ans.get("result") or []
out = {
    "bdevs": sorted(b["name"] for b in call(1, "bdev_get_bdevs")),
    "lvstores": sorted(l["name"] for l in call(2, "bdev_lvol_get_lvstores")),
    "subsystems": sorted(x["nqn"] for x in call(3, "nvmf_get_subsystems")
                         if x.get("subtype") != "Discovery"),
    "controllers": sorted(c["name"] for c in call(4, "bdev_nvme_get_controllers")),
}
if len(sys.argv) < 3:
    print(json.dumps(out, separators=(",", ":")))
    sys.exit(0)
allow = sys.argv[2]
left = ["%s: %s" % (k, n) for k in out for n in out[k] if not (allow and re.search(allow, n))]
for line in left:
    print(line)
sys.exit(1 if left else 0)
PY
	;;
nft) # TABLE add TAG RULE... | cut TAG SRC ADDR:PORT... | del TAG | hits TAG | drop | list:
	# the suite's own table, inet TABLE, one chain on the input hook (on the loopback every
	# packet passes it once)
	command -v nft > /dev/null || { echo "no nft on the lane" >&2; exit 1; }
	table=$1 op=$2
	shift 2
	# table_up: the table and its chain, unless they are there.
	table_up() {
		nft list table inet "$table" > /dev/null 2>&1 && return 0
		nft add table inet "$table" &&
			nft add chain inet "$table" input '{ type filter hook input priority -10 ; policy accept ; }'
	}
	case $op in
	add)
		tag=$1
		shift
		table_up || exit 1
		nft add rule inet "$table" input "$@" comment "\"$tag\""
		;;
	cut) # TAG SRC ADDR:PORT...: two counting rules in one transaction, SRC cut from each
		# listener at one instant (to it, and back from it) and from nothing else
		tag=$1 src=$2
		shift 2
		set1="" sep=""
		for tr in "$@"; do
			set1="$set1$sep${tr%:*} . ${tr##*:}"
			sep=", "
		done
		[[ -n $set1 ]] || { echo "nft cut: no listener" >&2; exit 2; }
		table_up || exit 1
		{
			printf 'add rule inet %s input ip saddr %s ip daddr . tcp dport { %s } counter drop comment "%s"\n' \
				"$table" "$src" "$set1" "$tag"
			printf 'add rule inet %s input ip daddr %s ip saddr . tcp sport { %s } counter drop comment "%s"\n' \
				"$table" "$src" "$set1" "$tag"
		} | nft -f -
		;;
	hits) # TAG: the packets of each counting rule of TAG, one number a line, in the
		# chain's order; nothing when the table or the tag's rules are not there
		nft list table inet "$table" > /dev/null 2>&1 || exit 0
		re=${1//./\\.}
		nft list chain inet "$table" input |
			sed -n "s/.* counter packets \\([0-9]*\\) bytes [0-9]* .*comment \"$re\"\$/\\1/p"
		;;
	del)
		nft list table inet "$table" > /dev/null 2>&1 || exit 0
		re=${1//./\\.}
		nft -a list chain inet "$table" input | sed -n "s/.* comment \"$re\" # handle \\([0-9]*\\)\$/\\1/p" |
			while read -r h; do nft delete rule inet "$table" input handle "$h" || exit 1; done
		;;
	drop)
		nft list table inet "$table" > /dev/null 2>&1 || exit 0
		nft delete table inet "$table"
		;;
	list)
		nft list table inet "$table" 2> /dev/null
		exit 0
		;;
	*) echo "nft: unknown operation $op" >&2; exit 2 ;;
	esac
	;;
kh_ours) # PREFIX [SUBNQN]: the kernel's NVMe/TCP controllers whose host NQN starts with
	# PREFIX (of subsystem SUBNQN alone when given), one line each: name, state,
	# subsystem NQN, address, host NQN
	prefix=$1 nqn=${2:-}
	for c in /sys/class/nvme/nvme*; do
		[[ -r $c/hostnqn && $(cat "$c/transport" 2> /dev/null) == tcp ]] || continue
		h=$(cat "$c/hostnqn" 2> /dev/null)
		[[ $h == "$prefix"* ]] || continue
		s=$(cat "$c/subsysnqn" 2> /dev/null)
		[[ -z $nqn || $s == "$nqn" ]] || continue
		printf '%s %s %s %s %s\n' "${c##*/}" "$(cat "$c/state" 2> /dev/null)" "$s" \
			"$(cat "$c/address" 2> /dev/null | tr -d ' ')" "$h"
	done
	exit 0
	;;
kh_disconnect) # PREFIX [SUBNQN]: nvme disconnect of each controller kh_ours lists
	prefix=$1 nqn=${2:-}
	list() { bash "$0" kh_ours "$prefix" "$nqn"; }
	while read -r name _; do
		nvme disconnect -d "$name" > /dev/null 2>&1 && echo "disconnected $name"
	done < <(list)
	end=$((SECONDS + 20))
	while left=$(list) && [[ -n $left ]] && ((SECONDS < end)); do sleep 0.2; done
	[[ -z $left ]] || { echo "still connected: $left" >&2; exit 1; }
	;;
kh_connect) # SRC TRADDR TRSVCID SUBNQN HOSTNQN HOSTID [ARG...]: a kernel controller from address SRC
	command -v nvme > /dev/null || { echo "no nvme-cli on the lane" >&2; exit 1; }
	src=$1 a=$2 s=$3 n=$4 h=$5 i=$6
	shift 6
	# Loaded when it is not; never unloaded (the module is the build host's too).
	modprobe nvme-tcp 2> /dev/null
	nvme connect -t tcp -a "$a" -s "$s" -n "$n" --hostnqn "$h" --hostid "$i" --host-traddr "$src" "$@"
	;;
node_etc) # DIR KIND: the node check's settings folder DIR/etc of a role, from its dnv_tgt's
	dir=$1 kind=$2
	mask=$(sed -n 's/^mask=//p' "$dir/tgt.tgt" 2> /dev/null)
	mem=$(sed -n 's/^mem=//p' "$dir/tgt.tgt" 2> /dev/null)
	cfg=$(sed -n 's/^cfg=//p' "$dir/tgt.tgt" 2> /dev/null)
	[[ -n $mask && -n $mem && -f $cfg ]] || { echo "$dir holds no dnv_tgt's settings" >&2; exit 1; }
	mkdir -p "$dir/etc" || exit 1
	printf 'DNV_TGT_CPUMASK="%s"\nDNV_TGT_MEM_MB="%s"\nDNV_TGT_PCI="--no-pci"\n' "$mask" "$mem" \
		> "$dir/etc/dnv-tgt-$kind.env"
	cp "$cfg" "$dir/etc/dnv-tgt-$kind.json" || exit 1
	printf 'DNV_HUGEPAGES="%s"\nDNV_PCIE_DRIVES=""\n' \
		"$(cat /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages)" > "$dir/etc/node.env"
	;;
crash_scan) # ROOT TGT_RE GO_RE: the lines of the roles' logs that tell of a crash
	root=$1 tre=$2 gre=$3 hits=0
	for f in "$root"/*/*.log; do
		[[ -e $f ]] || continue
		d=${f%/*}
		stem=${f##*/}
		stem=${stem%.log}
		if [[ -e $d/$stem.tgt ]]; then re=$tre; else re=$gre; fi
		out=$(grep -E -n -a -e "$re" "$f" | head -n 20)
		[[ -n $out ]] || continue
		hits=1
		sed "s|^|${d##*/}/${f##*/}:|" <<< "$out"
	done
	exit $hits
	;;
residue) # SUITE PREFIX TABLE: what the suite left: its processes, its kernel
	# controllers, its nftables table
	left=0
	mapfile -t pids < <(tagged "DNV_LANE_SUITE=$1")
	if ((${#pids[@]})); then
		describe "${pids[@]}" | sed 's/^/residue: process /'
		left=1
	fi
	out=$(bash "$0" kh_ours "$2")
	[[ -z $out ]] || { sed 's/^/residue: kernel controller /' <<< "$out"; left=1; }
	if command -v nft > /dev/null && nft list table inet "$3" > /dev/null 2>&1; then
		echo "residue: the nftables table inet $3"
		left=1
	fi
	((left)) || echo "residue: none of the suite's (no process, no kernel controller, no table)"
	exit $left
	;;
*)
	echo "unknown command '$cmd'" >&2
	exit 2
	;;
esac
EOF
)

# ls_helper CMD ARG...: a command of the lane-side helper, as root.
ls_helper() { lane_sudo bash "$LS_HELPER" "$@"; }

# ---------------------------------------------------------------------------
# Setup
# ---------------------------------------------------------------------------

# ls_init DEST: the lane, DEST, an ssh destination (every role flag of the
# suite names it); lanelib's settings; the exit handler.
ls_init() {
	lane_init "$1"
	LS_SUITE=${LANE_SUITE:-${LANE_PROG%.sh}}
	LS_RUN=${LANE_DIR##*/}
	LS_TABLE=dnvlane_${LS_SUITE//[!A-Za-z0-9]/_}
	LS_NQN_PREFIX=$LS_NQN_BASE:$LS_SUITE:
	LS_HELPER=$LANE_DIR/lanesuite_lane.sh
	LS_BIN=$LANE_DIR/bin
	mkdir -p "$LANE_LOCAL/bin"
	printf '%s\n' "$LS_HELPER_TEXT" > "$LANE_LOCAL/lanesuite_lane.sh"
	trap ls_on_exit EXIT
}

# ls_build_go NAME PKG [TAGS]: the Go program PKG (./cmd/dnv-agent, ...)
# built static for the lane with the build tags TAGS, to LS_BIN/NAME there.
ls_build_go() {
	local name=$1 pkg=$2 tags=${3:-}
	lane_say "build $name ($pkg${tags:+, tags $tags})"
	(cd "$LANE_ROOT" && CGO_ENABLED=0 go build ${tags:+-tags "$tags"} -o "$LANE_LOCAL/bin/$name" "$pkg") ||
		{ ls_err "$name does not build"; return 1; }
	LS_FILES+=("$LANE_LOCAL/bin/$name")
}

# ls_add_file PATH [NAME]: a file of this machine to LS_BIN/NAME on the lane.
ls_add_file() {
	local name=${2:-${1##*/}}
	[[ -f $1 ]] || { ls_err "no file $1"; return 1; }
	if [[ $1 != "$LANE_LOCAL/bin/$name" ]]; then
		cp -p "$1" "$LANE_LOCAL/bin/$name" || return 1
	fi
	LS_FILES+=("$LANE_LOCAL/bin/$name")
}

# ls_setup [--tgts "ROLE..."] [--no-deploy]: the lane taken and prepared
# (the order of the header). The pool is at least the sum of the -s sizes of
# the dnv_tgt of the roles ROLE, which the suite runs together. With
# --no-deploy, for a suite that brings its own dnv_tgt (the tutorial's
# release archive), no stage is made or deployed, and ls_tgt_start cannot
# run.
ls_setup() {
	local tgts="" r mib=0 deploy=1 before after gone
	while (($#)); do
		case $1 in
		--tgts) tgts=$2; shift 2 ;;
		--no-deploy) deploy=0; shift ;;
		*) lane_die "ls_setup: '$1'" ;;
		esac
	done
	for r in $tgts; do
		[[ -n ${LS_MEM[$r]:-} ]] || lane_die "ls_setup: no -s size for role $r (LS_MEM)"
		mib=$((mib + LS_MEM[$r]))
	done
	if ((deploy)); then
		lane_stage
		before=$(ls_foreign_ctrls) || lane_die "cannot read the lane's kernel NVMe controllers"
		lane_deploy
		after=$(ls_foreign_ctrls) || lane_die "cannot read the lane's kernel NVMe controllers"
		gone=$(LC_ALL=C comm -23 <(printf '%s\n' "$before" | sed '/^$/d' | LC_ALL=C sort) \
			<(printf '%s\n' "$after" | sed '/^$/d' | LC_ALL=C sort))
		[[ -z $gone ]] || lane_die "the deploy took down kernel NVMe controllers that are" \
			"not $LS_SUITE's (vm-run.sh --keep-kernel-hosts is not honoured?): $gone"
		lane_lock
		lane_check_stage
	else
		lane_lock
	fi
	lane_prepare
	lane_sudo mkdir -p "$LS_BIN" || lane_die "cannot make $LS_BIN on the lane"
	lane_copy "$LANE_DIR" "$LANE_LOCAL/lanesuite_lane.sh" || lane_die "cannot copy the helper to the lane"
	if ((${#LS_FILES[@]})); then
		lane_copy "$LS_BIN" "${LS_FILES[@]}" || lane_die "cannot copy the programs to the lane"
	fi
	LS_ON_LANE=1
	LS_USER=$(lane_run id -un) || lane_die "cannot read the ssh user's name on the lane"
	ls_sweep || lane_die "what an earlier run of $LS_SUITE left does not go (above)"
	lane_hugepages_reserve 4096 $(((mib + 1) / 2))
}

# LS_FOREIGN_CTRLS lists the lane's kernel NVMe controllers that are not the
# suite's (a host NQN outside the prefix $1), one sorted line each: name,
# subsystem NQN, address. Read-only, a one-shot script (ls_setup reads it
# before the helper is on the lane).
# shellcheck disable=SC2016 # the lane's own script
LS_FOREIGN_CTRLS='for c in /sys/class/nvme/nvme*; do
	[ -r "$c/hostnqn" ] || continue
	h=$(cat "$c/hostnqn" 2>/dev/null)
	case "$h" in "$1"*) continue ;; esac
	printf "%s %s %s\n" "${c##*/}" "$(cat "$c/subsysnqn" 2>/dev/null)" \
		"$(tr -d " \n" 2>/dev/null < "$c/address")"
done | LC_ALL=C sort'

# ls_foreign_ctrls: the lane's kernel NVMe controllers that are not the
# suite's (LS_FOREIGN_CTRLS). ls_setup holds the deploy to them: the deploy
# leaves every one of them connected (lanelib.sh, lane_deploy).
ls_foreign_ctrls() { lane_root_script "$LS_FOREIGN_CTRLS" "$LS_NQN_PREFIX"; }

# ls_sweep: what an earlier run of the suite left: its processes (by the
# suite's mark), its kernel controllers, its nftables table, its run folders
# (their logs moved into this run's, under stale/), and SPDK's files of
# processes that no longer run.
ls_sweep() {
	local rc=0
	ls_helper sweep "$LS_SUITE" || rc=1
	ls_helper kh_disconnect "$LS_NQN_PREFIX" || rc=1
	ls_helper nft "$LS_TABLE" drop || rc=1
	ls_helper stale "$DNV_VM_DIR" "$LS_SUITE" "$LANE_DIR" || rc=1
	lane_root_script "$LANE_CLEAN_SCRIPT" "$DNV_VM_DIR" > /dev/null || rc=1
	return "$rc"
}

# ls_cleanup_only DEST: a suite's --cleanup-only in lane mode: the lane
# taken, the sweep; the exit handler's release then gives the pool back (0
# pages) and checks the residue. No stage, no deploy. The suite exits after
# it, and its exit status is the cleanup's.
ls_cleanup_only() {
	ls_init "$1"
	lane_lock
	lane_sudo mkdir -p "$LANE_DIR" || lane_die "cannot make $LANE_DIR on the lane"
	lane_copy "$LANE_DIR" "$LANE_LOCAL/lanesuite_lane.sh" || lane_die "cannot copy the helper to the lane"
	LS_ON_LANE=1
	ls_sweep || lane_die "what an earlier run of $LS_SUITE left does not go (above)"
	lane_say "cleanup-only: the suite's processes, kernel controllers, table and run folders are gone"
}

# ---------------------------------------------------------------------------
# Roles and processes
# ---------------------------------------------------------------------------

# ls_kind ROLE: cp, cn, dn or host.
ls_kind() {
	case $1 in
	cp[0-9]*) echo cp ;;
	cn[0-9]*) echo cn ;;
	dn[0-9]*) echo dn ;;
	host[0-9]*) echo host ;;
	*) ls_err "'$1' is no role (cp0, cn0, dn0, host0, ...)"; return 1 ;;
	esac
}

# ls_addr ROLE: the role's address.
ls_addr() {
	[[ -n ${LS_ADDR[$1]:-} ]] || { ls_err "no address for role $1 (LS_ADDR)"; return 1; }
	printf '%s\n' "${LS_ADDR[$1]}"
}

# ls_port ROLE N: port N of the role's block of a hundred.
# shellcheck disable=SC2015 # the failure of either test is the error
ls_port() {
	[[ -n ${LS_PORT_BASE[$1]:-} && $2 =~ ^[0-9]+$ ]] && (($2 < 100)) ||
		{ ls_err "ls_port $1 $2: no such port"; return 1; }
	printf '%s\n' $((LS_PORT_BASE[$1] + $2))
}

# ls_dir ROLE: the role's work folder on the lane.
ls_dir() { printf '%s\n' "$LANE_DIR/$1"; }

# ls_role_up ROLE: the role's folder and launcher, started unless it runs
# (ls_start does it too).
ls_role_up() {
	ls_kind "$1" > /dev/null || return 1
	ls_helper role_up "$(ls_dir "$1")" "$LS_SUITE" "$LS_RUN" > /dev/null ||
		{ ls_err "the launcher of $1 does not start"; return 1; }
}

# ls_roles: the roles of the run, those whose launcher ever started.
ls_roles() { ls_helper roles "$LANE_DIR"; }

# ls_mkdir ROLE SUB [--user]: the folder ls_dir/SUB, root's or the ssh user's.
ls_mkdir() {
	local owner=root
	[[ ${3:-} == --user ]] && owner=$LS_USER
	ls_helper mkdir "$(ls_dir "$1")/$2" "$owner"
}

# ls_start ROLE NAME [--user] [--env K=V]... [--cwd DIR] [--restart] -- CMD...:
# CMD started by the role's launcher (started first unless it runs), in the
# role's process group, as root or with --user as the ssh user (with that
# user's login environment), with the K=V words in its environment, in DIR
# (the role's folder), its output appended to ls_dir/NAME.log; with
# --restart, ls_node_restart starts it again. It prints the pid. NAME is
# unique in the role; a NAME that runs is refused. The request stays on the
# lane (ls_dir/NAME.req), so every function here may run in a $(...).
ls_start() {
	local role=$1 name=$2 user=root cwd="" envs=() dir req flag=""
	shift 2
	while (($#)); do
		case $1 in
		--user) user=$LS_USER; shift ;;
		--env) envs+=("$2"); shift 2 ;;
		--cwd) cwd=$2; shift 2 ;;
		--restart) flag=restart; shift ;;
		--) shift; break ;;
		*) lane_die "ls_start $role $name: '$1' (want --user, --env K=V, --cwd DIR, --restart, then -- and the command)" ;;
		esac
	done
	(($#)) || lane_die "ls_start $role $name: no command"
	[[ $name =~ ^[A-Za-z0-9][A-Za-z0-9_.-]*$ ]] || lane_die "ls_start $role: name '$name'"
	[[ $user == root || -n $user ]] || lane_die "ls_start $role $name: --user before ls_setup"
	ls_kind "$role" > /dev/null || return 1
	dir=$(ls_dir "$role")
	req=$(printf '%s\0' "$name" "$user" "$dir/$name.log" "${cwd:-$dir}" "${#envs[@]}" "${envs[@]}" "$@" |
		base64 -w0)
	ls_helper start "$dir" "$LS_SUITE" "$LS_RUN" "$name" "$req" "$LS_START_S" $flag ||
		{ ls_err "$role/$name did not start"; return 1; }
}

# ls_restart ROLE NAME: process NAME started again as ls_start started it
# last (it must have ended); prints the pid.
ls_restart() {
	ls_helper restart "$(ls_dir "$1")" "$LS_SUITE" "$LS_RUN" "$2" "$LS_START_S" ||
		{ ls_err "$1/$2 did not start again"; return 1; }
}

# ls_pid ROLE NAME (also ls_alive): the pid of process NAME while it runs,
# else exit status 1.
ls_pid() { ls_helper alive "$(ls_dir "$1")" "$2"; }
ls_alive() { ls_pid "$@" > /dev/null; }

# ls_signal ROLE NAME SIG: SIG (STOP, CONT, TERM, KILL, ...) to process NAME.
ls_signal() { ls_helper signal "$(ls_dir "$1")" "$2" "$3" > /dev/null; }

# ls_stop ROLE NAME [SIG [SECS]]: SIG (TERM) to process NAME and up to SECS
# (LS_STOP_S) for its end; exit status 1 when it is still there. A process
# that does not run is stopped.
ls_stop() { ls_helper stop "$(ls_dir "$1")" "$2" "${3:-TERM}" "${4:-$LS_STOP_S}"; }

# ls_kill ROLE NAME: SIGKILL of process NAME, waited for.
ls_kill() { ls_stop "$1" "$2" KILL 10; }

# ls_log ROLE NAME: the log of process NAME on the lane.
ls_log() { printf '%s\n' "$(ls_dir "$1")/$2.log"; }

# ls_wait_listen ROLE PORT [SECS]: until a socket listens on the role's
# address and PORT (60 s).
ls_wait_listen() { ls_helper listen "${LS_ADDR[$1]}" "$2" "${3:-60}"; }

# ---------------------------------------------------------------------------
# dnv_tgt
# ---------------------------------------------------------------------------

# ls_tgt_start ROLE [--build test|product] [--config dn|cn|host] [--mask M]
# [--mem MIB] [-- ARG...]: the role's dnv_tgt (one per role, process tgt),
# in the role's process group: the stage's test (default) or product build,
# --json the start-up config of the role's kind (a control-plane role has
# none: give --config), -r ls_dir/tgt.sock, -m the role's mask (LS_MASK),
# which must not overlap the mask of another dnv_tgt that runs (SPDK's core
# locks refuse it too), -s the role's size (LS_MEM), --no-pci,
# --huge-unlink (a killed process leaves no hugepage file), then ARG; it
# returns once framework_wait_init answers. The sanitizer runtimes come
# from the stage, as lanelib's own start sets them.
ls_tgt_start() {
	local role=$1 build=test cfg="" mask="" mem="" extra=() bin dir r lib
	shift
	while (($#)); do
		case $1 in
		--build) build=$2; shift 2 ;;
		--config) cfg=$2; shift 2 ;;
		--mask) mask=$2; shift 2 ;;
		--mem) mem=$2; shift 2 ;;
		--) shift; extra=("$@"); break ;;
		*) lane_die "ls_tgt_start $role: '$1'" ;;
		esac
	done
	if [[ -z $cfg ]]; then
		cfg=$(ls_kind "$role") || return 1
		[[ $cfg != cp ]] || lane_die "ls_tgt_start $role: a control-plane role needs --config"
	fi
	[[ $cfg == dn || $cfg == cn || $cfg == host ]] || lane_die "ls_tgt_start $role: config '$cfg'"
	mask=${mask:-${LS_MASK[$role]:-}}
	mem=${mem:-${LS_MEM[$role]:-}}
	[[ $mask =~ ^0x[0-9a-fA-F]+$ && $mem =~ ^[0-9]+$ ]] ||
		lane_die "ls_tgt_start $role: mask '$mask', -s '$mem' (LS_MASK, LS_MEM)"
	case $build in
	test) bin=$LANE_VM_STAGE/$LANE_TEST_TGT_REL ;;
	product) bin=$LANE_VM_STAGE/$LANE_PRODUCT_TGT_REL ;;
	*) lane_die "ls_tgt_start $role: build '$build', want test or product" ;;
	esac
	[[ -n $LANE_VM_STAGE ]] || lane_die "ls_tgt_start $role: no stage was deployed (ls_setup --no-deploy)"
	for r in "${!LS_TGT_MASK[@]}"; do
		[[ $r != "$role" ]] || continue
		if ((LS_TGT_MASK[$r] & mask)) && ls_alive "$r" tgt; then
			ls_err "ls_tgt_start $role: the mask $mask overlaps that of $r's dnv_tgt, ${LS_TGT_MASK[$r]}"
			return 1
		fi
	done
	dir=$(ls_dir "$role")
	ls_role_up "$role" || return 1
	ls_helper tgt_prep "$dir" tgt "$mask" "$mem" "$LANE_DIR/dnv-tgt-$cfg.json" "$bin" ||
		{ ls_err "$role's dnv_tgt cannot start"; return 1; }
	LS_TGT_MASK[$role]=$mask
	lib=$LANE_VM_STAGE/build/lib:$LANE_VM_STAGE/dnv/extra-lib
	lane_say "start $role's dnv_tgt: the $build build, config $cfg, -m $mask -s $mem ${extra[*]}"
	ls_start "$role" tgt --env "LD_LIBRARY_PATH=$lib" \
		--env ASAN_OPTIONS=abort_on_error=1:detect_leaks=1 \
		--env UBSAN_OPTIONS=halt_on_error=1:print_stacktrace=1 \
		-- "$bin" --json "$LANE_DIR/dnv-tgt-$cfg.json" -r "$dir/tgt.sock" -m "$mask" -s "$mem" \
		--no-pci --huge-unlink "${extra[@]}" > /dev/null || return 1
	lane_tgt_register "$role" "$bin" "$dir" tgt
	ls_tgt_wait "$role"
}

# ls_tgt_wait ROLE: until the role's dnv_tgt answers framework_wait_init.
ls_tgt_wait() {
	lane_root_cmd "$LANE_WAIT_SCRIPT" "$(ls_dir "$1")" tgt 90
	lane_wait "${LANE_CMD[@]}" || { ls_err "$1's dnv_tgt did not start"; return 1; }
}

# ls_tgt_info ROLE KEY: a setting of the role's dnv_tgt as it last started
# (mask, mem, cfg, bin), or its pid while it runs (pid).
ls_tgt_info() {
	local out
	out=$(ls_helper tgt_info "$(ls_dir "$1")" tgt) || return 1
	sed -n "s/^$2=//p" <<< "$out" | grep . || return 1
}

# ls_tgt_sock ROLE: the socket of the role's dnv_tgt.
ls_tgt_sock() { printf '%s\n' "$(ls_dir "$1")/tgt.sock"; }

# ls_tgt_stop ROLE: SIGTERM, then the exit status 0 and a log with no
# sanitizer or failed-assert line (lanelib's lane_tgt_stop); 1 otherwise,
# and 1 for a dnv_tgt that does not run.
ls_tgt_stop() {
	local bin
	bin=$(ls_tgt_info "$1" bin) || { ls_err "$1 has no dnv_tgt"; return 1; }
	lane_tgt_register "$1" "$bin" "$(ls_dir "$1")" tgt
	lane_tgt_stop "$1"
}

# ls_tgts_stop: every dnv_tgt of the run that runs, stopped as ls_tgt_stop
# does; exit status 1 when one stopped badly.
ls_tgts_stop() {
	local r rc=0 roles
	roles=$(ls_roles) || return 1
	for r in $roles; do
		ls_tgt_info "$r" pid > /dev/null 2>&1 || continue
		ls_tgt_stop "$r" || { ls_err "$r's dnv_tgt did not stop cleanly (above)"; rc=1; }
	done
	return "$rc"
}

# ls_tgt_kill ROLE: kill -9 of the role's dnv_tgt alone (its data plane
# crashes; its agents go on), SPDK's files of it removed; prints the time of
# the kill (the lane's clock, seconds since the epoch).
ls_tgt_kill() {
	ls_helper tgt_kill "$(ls_dir "$1")" tgt || { ls_err "$1's dnv_tgt: no kill"; return 1; }
	lane_tgt_forget "$1"
}

# ls_tgt_restart ROLE: the role's dnv_tgt started again as it last started,
# after a kill or a stop.
ls_tgt_restart() {
	local role=$1 dir bin
	dir=$(ls_dir "$role")
	bin=$(ls_tgt_info "$role" bin) || { ls_err "$role has no dnv_tgt to start again"; return 1; }
	ls_role_up "$role" || return 1
	ls_helper tgt_prep "$dir" tgt || { ls_err "$role's dnv_tgt cannot start"; return 1; }
	ls_restart "$role" tgt > /dev/null || return 1
	lane_tgt_register "$role" "$bin" "$dir" tgt
	ls_tgt_wait "$role"
}

# ls_rpc ROLE METHOD [PARAMS]: one JSON-RPC call to the role's dnv_tgt; its
# result as one line of JSON, or exit status 1 with the error on stderr.
ls_rpc() {
	local role=$1
	shift
	ls_helper rpc "$(ls_tgt_sock "$role")" "$@"
}

# ---------------------------------------------------------------------------
# Agents and nodes
# ---------------------------------------------------------------------------

# ls_dn_agent_start ROLE I --grpc-port P --tr-port Q [--bin B] [--disk PATH
# | --disk-gib G] [-- ARG...]: disk node agent I (process agentI) of the
# role, beside its dnv_tgt: its disk an image file ls_dir/diskI.img of G GiB
# (LS_DISK_GIB; made sparse unless there) or PATH, kind aio; its gRPC
# endpoint and its NVMe/TCP listener on the role's address; its local store
# ls_dir/store-agentI; the agent LS_BIN/B (LS_AGENT_BIN); then ARG. The
# node's restart starts it again. Prints the pid.
ls_dn_agent_start() {
	local role=$1 i=$2 gport="" tport="" bin=$LS_AGENT_BIN disk="" gib=$LS_DISK_GIB dir addr extra=()
	shift 2
	while (($#)); do
		case $1 in
		--grpc-port) gport=$2; shift 2 ;;
		--tr-port) tport=$2; shift 2 ;;
		--bin) bin=$2; shift 2 ;;
		--disk) disk=$2; shift 2 ;;
		--disk-gib) gib=$2; shift 2 ;;
		--) shift; extra=("$@"); break ;;
		*) lane_die "ls_dn_agent_start $role $i: '$1'" ;;
		esac
	done
	[[ $i =~ ^[0-9]+$ && $gport =~ ^[0-9]+$ && $tport =~ ^[0-9]+$ ]] ||
		lane_die "ls_dn_agent_start $role: agent '$i', --grpc-port '$gport', --tr-port '$tport'"
	dir=$(ls_dir "$role")
	addr=$(ls_addr "$role") || return 1
	ls_role_up "$role" || return 1
	if [[ -z $disk ]]; then
		disk=$dir/disk$i.img
		ls_helper mkimg "$disk" $((gib << 30)) || { ls_err "no image file $disk"; return 1; }
	fi
	ls_helper mkdir "$dir/store-agent$i" root || return 1
	ls_start "$role" "agent$i" --restart -- "$LS_BIN/$bin" dn --disk "$disk" --disk-kind aio \
		--tgt-socket "$dir/tgt.sock" --grpc-network tcp --grpc-address "$addr:$gport" \
		--tr-type tcp --adr-fam ipv4 --tr-addr "$addr" --tr-svc-id "$tport" \
		--local-store "$dir/store-agent$i" "${extra[@]}"
}

# ls_cn_agent_start ROLE --grpc-port P --tr-port Q [--bin B] [--capacity
# BYTES] [-- ARG...]: the controller node agent (process agent) of the role,
# beside its dnv_tgt, as ls_dn_agent_start, with --capacity BYTES (0) and the
# role's address as its leg source address (--leg-src-addr), so that its leg
# and clone-source connections leave from that address and a drop by the
# address reaches them; an ARG --leg-src-addr, given after it, wins.
ls_cn_agent_start() {
	local role=$1 gport="" tport="" bin=$LS_AGENT_BIN cap=0 dir addr extra=()
	shift
	while (($#)); do
		case $1 in
		--grpc-port) gport=$2; shift 2 ;;
		--tr-port) tport=$2; shift 2 ;;
		--bin) bin=$2; shift 2 ;;
		--capacity) cap=$2; shift 2 ;;
		--) shift; extra=("$@"); break ;;
		*) lane_die "ls_cn_agent_start $role: '$1'" ;;
		esac
	done
	[[ $gport =~ ^[0-9]+$ && $tport =~ ^[0-9]+$ ]] ||
		lane_die "ls_cn_agent_start $role: --grpc-port '$gport', --tr-port '$tport'"
	dir=$(ls_dir "$role")
	addr=$(ls_addr "$role") || return 1
	ls_role_up "$role" || return 1
	ls_helper mkdir "$dir/store-agent" root || return 1
	ls_start "$role" agent --restart -- "$LS_BIN/$bin" cn --capacity "$cap" \
		--tgt-socket "$dir/tgt.sock" --grpc-network tcp --grpc-address "$addr:$gport" \
		--tr-type tcp --adr-fam ipv4 --tr-addr "$addr" --tr-svc-id "$tport" \
		--local-store "$dir/store-agent" --leg-src-addr "$addr" "${extra[@]}"
}

# ls_dn_machine_start ROLE N --grpc-port P0 --tr-port Q0 [--build B]
# [--mask M] [--mem MIB] [--bin B] [--disk-gib G]: a disk node machine: its
# dnv_tgt, then N agents, agent I on ports P0+I and Q0+I.
ls_dn_machine_start() {
	local role=$1 n=$2 p0="" q0="" tgt=() agent=() i
	shift 2
	while (($#)); do
		case $1 in
		--grpc-port) p0=$2; shift 2 ;;
		--tr-port) q0=$2; shift 2 ;;
		--build | --mask | --mem) tgt+=("$1" "$2"); shift 2 ;;
		--bin | --disk-gib) agent+=("$1" "$2"); shift 2 ;;
		*) lane_die "ls_dn_machine_start $role: '$1'" ;;
		esac
	done
	[[ $n =~ ^[1-9][0-9]*$ && $p0 =~ ^[0-9]+$ && $q0 =~ ^[0-9]+$ ]] ||
		lane_die "ls_dn_machine_start $role: N '$n', --grpc-port '$p0', --tr-port '$q0'"
	ls_tgt_start "$role" --config dn "${tgt[@]}" || return 1
	for ((i = 0; i < n; i++)); do
		ls_dn_agent_start "$role" "$i" --grpc-port $((p0 + i)) --tr-port $((q0 + i)) "${agent[@]}" \
			> /dev/null || return 1
	done
}

# ls_cn_machine_start ROLE --grpc-port P --tr-port Q [--build B] [--mask M]
# [--mem MIB] [--bin B] [--capacity BYTES]: a controller node machine: its
# dnv_tgt, then its agent.
ls_cn_machine_start() {
	local role=$1 tgt=() agent=()
	shift
	while (($#)); do
		case $1 in
		--build | --mask | --mem) tgt+=("$1" "$2"); shift 2 ;;
		--grpc-port | --tr-port | --bin | --capacity) agent+=("$1" "$2"); shift 2 ;;
		*) lane_die "ls_cn_machine_start $role: '$1'" ;;
		esac
	done
	ls_tgt_start "$role" --config cn "${tgt[@]}" || return 1
	ls_cn_agent_start "$role" "${agent[@]}" > /dev/null
}

# ls_node_check ROLE [I]: the node check of the role's kind (dnv-agent check
# dn or cn, LS_BIN/LS_AGENT_BIN, as root) against its dnv_tgt, with a
# settings folder ls_dir/etc that holds the mask, the size and the start-up
# config the dnv_tgt runs with, and the pool's count as it is; of a disk
# node, with agent I's (0) image file; of a controller node, with the role's
# address as its leg source address, as ls_cn_agent_start starts its agent.
# Prints the report (JSON); the check's exit status.
ls_node_check() {
	local role=$1 i=${2:-0} kind dir bin addr args=()
	kind=$(ls_kind "$role") || return 1
	[[ $kind == dn || $kind == cn ]] || { ls_err "ls_node_check $role: no node check of a $kind"; return 1; }
	dir=$(ls_dir "$role")
	bin=$(ls_tgt_info "$role" bin) || { ls_err "ls_node_check $role: no dnv_tgt"; return 1; }
	ls_helper node_etc "$dir" "$kind" || return 1
	if [[ $kind == dn ]]; then
		args=(--disk "$dir/disk$i.img" --disk-kind aio)
	else
		addr=$(ls_addr "$role") || return 1
		args=(--leg-src-addr "$addr")
	fi
	lane_sudo "$LS_BIN/$LS_AGENT_BIN" check "$kind" --tgt-socket "$dir/tgt.sock" \
		--tgt-binary "$bin" --etc-dir "$dir/etc" --output json "${args[@]}"
}

# ls_node_kill ROLE: kill -9 of every process of the role at once, its
# launcher's whole process group (a machine reset); SPDK's files of its
# dnv_tgt removed; prints the time of the kill (the lane's clock).
ls_node_kill() {
	ls_helper role_kill "$(ls_dir "$1")" || { ls_err "$1: the kill failed"; return 1; }
	lane_tgt_forget "$1"
}

# ls_node_freeze ROLE, ls_node_thaw ROLE: SIGSTOP of every process of the
# role (a hung machine: it answers nothing and keeps its sockets open), and
# SIGCONT, dnv_tgt first.
ls_node_freeze() { ls_helper role_signal "$(ls_dir "$1")" STOP; }
ls_node_thaw() { ls_helper role_cont "$(ls_dir "$1")" tgt; }

# ls_node_down ROLE [--wipe]: an orderly stop of the role: every program but
# its dnv_tgt (SIGTERM, SIGKILL after LS_STOP_S), then its dnv_tgt
# (ls_tgt_stop, checked), then its launcher; with --wipe its folder emptied
# (disks, stores, logs, requests: a new machine). Exit status 1 when the
# dnv_tgt did not stop cleanly.
ls_node_down() {
	local role=$1 rc=0 dir
	dir=$(ls_dir "$role")
	ls_helper stop_all "$dir" tgt "$LS_STOP_S" || rc=1
	if ls_tgt_info "$role" pid > /dev/null 2>&1; then
		ls_tgt_stop "$role" || rc=1
	fi
	ls_helper role_kill "$dir" > /dev/null || rc=1
	if [[ ${2:-} == --wipe ]]; then
		ls_helper role_wipe "$dir" > /dev/null || rc=1
	fi
	return "$rc"
}

# ls_node_restart ROLE: the role started again after ls_node_kill or
# ls_node_down: its launcher, its dnv_tgt as last started, then the
# processes started with --restart (the agents), as last started, in their
# order. The role's other processes are the suite's to start again
# (ls_restart).
ls_node_restart() {
	local role=$1 a list
	ls_role_up "$role" || return 1
	if ls_tgt_info "$role" bin > /dev/null 2>&1; then
		ls_tgt_restart "$role" || return 1
	fi
	list=$(ls_helper restart_list "$(ls_dir "$role")") || return 1
	for a in $list; do
		ls_restart "$role" "$a" > /dev/null || return 1
	done
}

# ---------------------------------------------------------------------------
# Hosts
# ---------------------------------------------------------------------------

# ls_host_nqn HOST [IDENT]: the host NQN of host role HOST (and of its
# identity IDENT): the kernel's controllers of the suite are those of these
# NQNs alone.
ls_host_nqn() {
	[[ $1 =~ ^[A-Za-z0-9_-]+$ && ${2:-x} =~ ^[A-Za-z0-9_-]+$ ]] ||
		{ ls_err "ls_host_nqn: '$*'"; return 1; }
	printf '%s%s%s\n' "$LS_NQN_PREFIX" "$1" "${2:+.$2}"
}

# ls_host_id NQN: the host id that goes with a host NQN (a UUID made from the
# NQN's sha256, version 4 and variant bits set), the same on every call.
ls_host_id() {
	local h
	h=$(printf '%s' "$1" | sha256sum | cut -c1-32)
	printf '%s-%s-4%s-%x%s-%s\n' "${h:0:8}" "${h:8:4}" "${h:13:3}" \
		$(((16#${h:16:1} & 3) | 8)) "${h:17:3}" "${h:20:12}"
}

# ls_kh_connect HOST TRADDR TRSVCID SUBNQN [--hostnqn NQN] [-- ARG...]: a
# kernel NVMe/TCP controller of host role HOST (host0), from the role's
# address (--host-traddr), with the host NQN of the role (ls_host_nqn HOST)
# or NQN, one of the suite's, its host id ls_host_id, then the nvme connect
# options ARG.
ls_kh_connect() {
	local host=$1 a=$2 s=$3 n=$4 h="" extra=() src
	shift 4
	while (($#)); do
		case $1 in
		--hostnqn) h=$2; shift 2 ;;
		--) shift; extra=("$@"); break ;;
		*) lane_die "ls_kh_connect: '$1'" ;;
		esac
	done
	[[ -n $h ]] || h=$(ls_host_nqn "$host") || return 1
	[[ $h == "$LS_NQN_PREFIX"* ]] || { ls_err "ls_kh_connect: $h is no host NQN of the suite"; return 1; }
	src=$(ls_addr "$host") || return 1
	ls_helper kh_connect "$src" "$a" "$s" "$n" "$h" "$(ls_host_id "$h")" "${extra[@]}"
}

# ls_kh_ours [SUBNQN]: the kernel's controllers of the suite (one line each:
# name, state, subsystem NQN, address, host NQN).
ls_kh_ours() { ls_helper kh_ours "$LS_NQN_PREFIX" "${1:-}"; }

# ls_kh_disconnect [SUBNQN]: each of them disconnected, waited for.
ls_kh_disconnect() { ls_helper kh_disconnect "$LS_NQN_PREFIX" "${1:-}"; }

# ls_json [K V]... [-- JSON...]: one line of JSON: an object of the string
# fields K, V, then each JSON object's fields over them (python3: this
# machine needs no jq).
ls_json() {
	python3 -c '
import json, sys
a = sys.argv[1:]
o = {}
while a and a[0] != "--":
    if len(a) < 2:
        sys.exit("ls_json: a key without a value")
    o[a[0]] = a[1]
    a = a[2:]
for x in a[1:]:
    o.update(json.loads(x))
print(json.dumps(o, separators=(",", ":")))' "$@"
}

# ls_spdk_params NAME TRADDR TRSVCID HOSTNQN JSON: the JSON-RPC params of an
# SPDK host's controller: name, TCP over IPv4, the address and port, the
# host NQN, then JSON's fields over them.
ls_spdk_params() {
	ls_json name "$1" trtype TCP adrfam IPv4 traddr "$2" trsvcid "$3" hostnqn "$4" -- "$5"
}

# ls_spdk_attach ROLE NAME TRADDR TRSVCID SUBNQN [--hostnqn NQN] [--params
# JSON]: bdev_nvme_attach_controller on the role's SPDK host (host1): from
# the role's address (hostaddr), as one path of a multipath bdev (multipath
# "multipath"), with the role's host NQN or NQN; JSON's fields over these.
# Prints the bdevs it made (JSON).
ls_spdk_attach() {
	local role=$1 name=$2 a=$3 s=$4 n=$5 h="" x='{}' p src
	shift 5
	while (($#)); do
		case $1 in
		--hostnqn) h=$2; shift 2 ;;
		--params) x=$2; shift 2 ;;
		*) lane_die "ls_spdk_attach: '$1'" ;;
		esac
	done
	[[ -n $h ]] || h=$(ls_host_nqn "$role") || return 1
	src=$(ls_addr "$role") || return 1
	p=$(ls_spdk_params "$name" "$a" "$s" "$h" \
		"$(ls_json subnqn "$n" hostaddr "$src" multipath multipath -- "$x")") || return 1
	ls_rpc "$role" bdev_nvme_attach_controller "$p"
}

# ls_spdk_discovery ROLE NAME TRADDR TRSVCID [--hostnqn NQN] [--params JSON]:
# bdev_nvme_start_discovery on the role's SPDK host, with its host NQN or
# NQN (the call takes no source address).
ls_spdk_discovery() {
	local role=$1 name=$2 a=$3 s=$4 h="" x='{}' p
	shift 4
	while (($#)); do
		case $1 in
		--hostnqn) h=$2; shift 2 ;;
		--params) x=$2; shift 2 ;;
		*) lane_die "ls_spdk_discovery: '$1'" ;;
		esac
	done
	[[ -n $h ]] || h=$(ls_host_nqn "$role") || return 1
	p=$(ls_spdk_params "$name" "$a" "$s" "$h" "$x") || return 1
	ls_rpc "$role" bdev_nvme_start_discovery "$p"
}

# ls_spdk_detach ROLE NAME: bdev_nvme_detach_controller of every path of
# controller NAME.
ls_spdk_detach() { ls_rpc "$1" bdev_nvme_detach_controller "$(ls_json name "$2")"; }

# ---------------------------------------------------------------------------
# Faults by packet: the suite's own table
# ---------------------------------------------------------------------------

# ls_ipv4 ADDR, ls_portnum PORT, ls_tag TAG: the argument checks of the
# rules (the failure of either test is the error).
# shellcheck disable=SC2015
ls_ipv4() {
	[[ $1 =~ ^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$ ]] &&
		((BASH_REMATCH[1] < 256 && BASH_REMATCH[2] < 256 && BASH_REMATCH[3] < 256 && BASH_REMATCH[4] < 256)) ||
		lane_die "'$1' is no IPv4 address"
}
# shellcheck disable=SC2015
ls_portnum() { [[ $1 =~ ^[0-9]+$ ]] && (($1 > 0 && $1 < 65536)) || lane_die "'$1' is no port"; }
ls_tag() { [[ $1 =~ ^[A-Za-z0-9_.:-]+$ ]] || lane_die "'$1' is no tag (letters, digits, _ . : -)"; }

# ls_nft_rule TAG RULE...: one rule, the words RULE, in the input chain of
# the suite's table, under TAG (ls_nft_undo TAG takes it out).
ls_nft_rule() {
	local tag=$1
	shift
	ls_tag "$tag"
	lane_say "nft $LS_TABLE: $* ($tag)"
	ls_helper nft "$LS_TABLE" add "$tag" "$@"
}

# ls_nft_cut_listener TAG ADDR PORT: every packet to and from the listener at
# ADDR:PORT dropped, in both directions: it is cut from every peer.
ls_nft_cut_listener() {
	ls_ipv4 "$2"
	ls_portnum "$3"
	ls_nft_rule "$1" ip daddr "$2" tcp dport "$3" drop &&
		ls_nft_rule "$1" ip saddr "$2" tcp sport "$3" drop
}

# ls_nft_cut_pair TAG SRC DST PORT: the packets between the address SRC and
# the listener at DST:PORT dropped, both ways: SRC cut from that listener
# alone. Only a connection made from SRC is cut: a controller node's leg and
# clone-source connections leave from its role's address (ls_cn_agent_start),
# as the kernel host's (--host-traddr) and an SPDK host's attached ones
# (hostaddr) do; the control plane's dials and an SPDK host's discovery come
# from 127.0.0.1.
ls_nft_cut_pair() {
	ls_ipv4 "$2"
	ls_ipv4 "$3"
	ls_portnum "$4"
	ls_nft_rule "$1" ip saddr "$2" ip daddr "$3" tcp dport "$4" drop &&
		ls_nft_rule "$1" ip saddr "$3" ip daddr "$2" tcp sport "$4" drop
}

# ls_nft_cut_node TAG ADDR: every packet between ADDR and any other address
# dropped: what reaches the role's listeners, and what it sends from its
# address (ls_nft_cut_pair says which connections carry it).
ls_nft_cut_node() {
	ls_ipv4 "$2"
	ls_nft_rule "$1" ip saddr "$2" ip daddr != "$2" drop &&
		ls_nft_rule "$1" ip daddr "$2" ip saddr != "$2" drop
}

# ls_nft_cut_from TAG SRC ADDR:PORT...: every packet from the address SRC to
# each listener ADDR:PORT, and every packet from each such listener to SRC,
# dropped by two rules that go in in one nftables transaction: SRC is cut
# from those listeners at one instant and from nothing else (ls_nft_cut_pair
# says which connections leave from SRC). Both rules count (ls_nft_hits).
ls_nft_cut_from() {
	local tag=$1 src=$2 tr
	shift 2
	ls_tag "$tag"
	ls_ipv4 "$src"
	(($#)) || lane_die "ls_nft_cut_from $tag $src: no listener"
	for tr in "$@"; do
		[[ $tr == *:* ]] || lane_die "'$tr' is no ADDR:PORT"
		ls_ipv4 "${tr%:*}"
		ls_portnum "${tr##*:}"
	done
	lane_say "nft $LS_TABLE: $src cut from $* ($tag)"
	ls_helper nft "$LS_TABLE" cut "$tag" "$src" "$@"
}

# ls_nft_hits TAG: the packets each counting rule of TAG dropped, one number
# a line, in the rules' order (ls_nft_cut_from's two: from SRC, then to it);
# nothing when the tag has no such rule or the table is not there.
ls_nft_hits() {
	ls_tag "$1"
	ls_helper nft "$LS_TABLE" hits "$1"
}

# ls_nft_undo TAG: the rules of TAG taken out.
ls_nft_undo() {
	ls_tag "$1"
	ls_helper nft "$LS_TABLE" del "$1"
}

# ls_nft_restore: the suite's table deleted (every rule gone).
ls_nft_restore() { ls_helper nft "$LS_TABLE" drop; }

# ls_nft_list: the suite's table as nft lists it (nothing when there is none).
ls_nft_list() { ls_helper nft "$LS_TABLE" list; }

# ---------------------------------------------------------------------------
# Checks
# ---------------------------------------------------------------------------

# ls_tgt_listing ROLE: what the role's dnv_tgt holds, one line of JSON:
# {bdevs, lvstores, subsystems (no discovery subsystem), controllers}, names
# sorted.
ls_tgt_listing() { ls_helper listing "$(ls_tgt_sock "$1")"; }

# ls_tgt_residue ROLE [ALLOW_RE]: the role's dnv_tgt holds no object, but
# those whose name the Python regular expression ALLOW_RE finds (re.search);
# prints the others on stderr ("ROLE residue: <kind>: <name>"), exit status
# 1 then.
ls_tgt_residue() {
	local role=$1 left rc=0
	left=$(ls_helper listing "$(ls_tgt_sock "$role")" "${2:-}") || rc=$?
	((rc != 2)) || { ls_err "$role's dnv_tgt cannot be listed: $left"; return 1; }
	[[ -n $left ]] || return 0
	# shellcheck disable=SC2001 # a prefix on every line
	sed "s/^/$role residue: /" <<< "$left" >&2
	return 1
}

# ls_proc_list: the suite's processes on the lane, one line each: pid,
# role/name (role/- for a launcher or a supervisor), role folder, executable.
ls_proc_list() { ls_helper procs "$LS_SUITE"; }

# ls_proc_residue [ALLOW_RE]: no process of the suite runs but launchers,
# supervisors, and those whose role/name matches the awk regular expression
# ALLOW_RE (default: the dnv_tgt of each role, role/tgt); prints the others
# on stderr, exit status 1 then.
ls_proc_residue() {
	local allow=${1:-'^[a-z]+[0-9]+/tgt$'} out left
	out=$(ls_proc_list) || return 1
	left=$(awk -v re="$allow" '$2 !~ /\/-$/ && $2 !~ re' <<< "$out")
	[[ -z $left ]] && return 0
	# shellcheck disable=SC2001 # a prefix on every line
	sed 's/^/process residue: /' <<< "$left" >&2
	return 1
}

# ls_crash_scan: every dnv_tgt log of the run for sanitizer and failed-assert
# lines (LANE_SANITIZER_RE), every other log of the roles for Go's crash
# lines; prints the hits (role/log:line:text), exit status 1 when any.
ls_crash_scan() {
	ls_helper crash_scan "$LANE_DIR" "$LANE_SANITIZER_RE" '^(panic: |fatal error: )'
}

# ls_now: the lane's clock, seconds since the epoch.
ls_now() { ls_helper now; }

# ls_pause WHAT FROM TO: the line a case logs for a measured pause, pause_s
# from FROM to TO (seconds, ls_now's clock), two decimals.
ls_pause() {
	awk -v w="$1" -v a="$2" -v b="$3" 'BEGIN { printf "pause_s=%.2f (%s)\n", b - a, w }'
}

# ---------------------------------------------------------------------------
# The exit handler
# ---------------------------------------------------------------------------

# ls_teardown: what the suite started on the lane, read from the lane, in the
# order that leaves the kernel host nothing to wait for (the header); exit
# status 1 when a dnv_tgt stopped badly or something of the suite is left.
ls_teardown() {
	local r rc=0 roles
	roles=$(ls_roles) || roles=""
	for r in $roles; do
		ls_helper stop_all "$(ls_dir "$r")" tgt "$LS_STOP_S" || true
	done
	ls_helper kh_disconnect "$LS_NQN_PREFIX" || rc=1
	ls_tgts_stop || rc=1
	# Every dnv_tgt is stopped or gone: the release has none left to stop.
	LANE_TGTS=()
	ls_helper sweep "$LS_SUITE" || rc=1
	ls_helper kh_disconnect "$LS_NQN_PREFIX" || rc=1
	ls_helper nft "$LS_TABLE" drop || rc=1
	ls_helper residue "$LS_SUITE" "$LS_NQN_PREFIX" "$LS_TABLE" || rc=1
	return "$rc"
}

# ls_on_exit: the exit handler ls_init installs (the header).
ls_on_exit() {
	local rc=$?
	set +e
	trap - EXIT
	trap '' INT TERM HUP
	if [[ -n $LS_EXIT_HOOK ]] && declare -F "$LS_EXIT_HOOK" > /dev/null; then
		"$LS_EXIT_HOOK" "$rc"
	fi
	lane_bg_end
	if ((LS_ON_LANE && LANE_HELD)); then
		if ! ls_teardown; then
			lane_say "the teardown found something left or a dnv_tgt that stopped badly (above)"
			((rc != 0)) || rc=1
		fi
	fi
	(exit "$rc")
	lane_on_exit
}

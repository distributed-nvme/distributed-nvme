#!/usr/bin/env bash
#
# runner.sh — runs the integration suites one after another from one
# configuration file (layout.md, Directory tree).
#
#   bash integtest/runner.sh [--conf <file>] [--out <dir>] \
#     [--cp <guest>]… [--cn <guest>]… [--dn <guest>]… [--host <guest>]…
#   bash integtest/runner.sh [--conf <file>] [--out <dir>] --lane <guest>
#
# <file> is integtest/runner-lane.conf unless given; its header gives the
# format, one run per line: a name, the suite's script, the suite's
# arguments. <dir> is a new directory under integtest/bin/runs unless given,
# and must be new or empty. Each run's output goes to <dir>/<nn>-<name>.log; after a failure,
# the logs copied off each of its guests to <dir>/<nn>-<name>.remote/<host>.tgz
# and the output of its cleanup-only run to <dir>/<nn>-<name>.cleanup.log; and
# the summary to <dir>/summary.txt as well as to stdout. Follow a run with
# `tail -f` on the log its start line names.
#
# The guests come from the command line: one flag gives one guest, and a flag
# is given as often as its role has guests. A guest is an ssh destination, a
# user@host word or a host alone (a name of the ssh configuration). The file
# names them by role and position, {cp0} for the guest of the first --cp,
# {cn0} and {cn1} for those of the first and the second --cn, and so on for
# --dn and --host, and the runner puts each guest in where its name stands in
# a run's arguments when it reads the file. A flag whose value is no guest is
# a usage error; a name the command line gave no guest for, or any other
# brace in an argument, is a configuration error. A guest that no run names
# is not used, and a user@host word the file writes out is passed on as it
# is. The summary names the guests given.
#
# The lane: every role flag may name the same guest, and --lane <guest> does
# so for every name the file uses, of any role and position (it takes no
# role flag beside it). integtest/runner-lane.conf runs the suites so, those
# of the lane mode (cdc, e2e, csi, tutorial; integtest/lanesuite.sh) with
# every role a set of processes on the one machine, on a loopback address of
# its own. A run's guests being one machine, the runner checks that machine
# once every run is over, by a read-only look as root: no dnv_tgt, no
# process that carries a suite's mark (DNV_LANE_SUITE), no 2 MiB hugepage,
# no nftables table of a suite (inet dnvlane_*), no kernel NVMe controller
# of a suite's or an agent smoke's host NQN (nqn.2026-12.io.dnv-lane:,
# nqn.2026-12.io.dnv-smoke:) or of a subsystem whose NQN dnv mints
# (nqn.2024-01.io.dnv:, common.NqnPrefix: a leg subsystem, which the dn
# smoke's kernel host connects to and no suite's end leaves connected), no
# k3s; and, against a baseline the runner reads before the first run, the
# kernel settings a k3s changes as they were, and no link, iptables chain,
# nftables table, process or network namespace of k3s or of podman's own
# networks that was not there.
# The check's lines go into the summary, and a check that finds something,
# or cannot look, fails the runner's exit status. It runs when --lane is
# given, or when the command line gave more than one guest and all of them
# are one, and not after an interrupt.
#
# Each suite stops at its first failure, as it does when run by hand. After
# every failed run, a usage error included, the runner keeps its output,
# copies the logs the suite left on its guests, runs the same suite with the
# same arguments and --cleanup-only, so that the next run finds the guests
# clean, and goes on. Nothing runs in parallel: the suites share guests.
#
# The copy comes first because the cleanup-only run deletes those logs, which
# the suite's failure report points at (a suite of the lane's harness fetches
# them itself, below). From each guest that a word among the run's
# arguments names, alone or as the value of a --<flag>=, once per host, a
# user@host word or a guest the command line gave, it takes the *.log files
# at any depth under the work directory the suite's first WORK=/ line names,
# over ssh as the suites call it and under timeout. A suite of the lane's
# harness fetches its logs itself and prints the folder that holds them, on
# a line LANE_LOGS=<folder> (integtest/lanelib.sh): for such a run the
# runner copies nothing and names that folder. It is best effort: its result
# shows in the output and the summary, and changes neither the run's result,
# nor the runner's exit status, nor what runs after it.
#
# The runner names the commit its own tree is on and the tree's state when it
# starts, and the summary names both as read at the start and at the end: every
# suite builds the programs from the working tree when it starts. The state is
# clean when git status lists nothing, untracked files included whatever git's
# configuration says, and dirty when it lists anything. Each of the two is
# unknown when its git call fails, as both do in a copy of the tree without
# .git, so a failed git status never reads as clean. git looks for the
# repository in the runner's own tree alone, so such a copy reads unknown also
# where it sits inside another work tree, and never names that tree's commit.
#
# Exit status: 0 when every run passed, 1 when any failed, 2 on a usage or
# configuration error (before anything runs), and the signal's status when
# interrupted. An interrupted runner starts no further copy, no cleanup-only
# run and no later run, and stops once the running suite or copy has ended:
# Ctrl-C, or a signal to the runner's process group, reaches that suite or
# copy too, while a signal to the runner's process alone waits for it to end.
# The run that was going keeps the result its suite ended with, and the
# summary names the signal. A reader of the runner's output that goes away
# first, as tee does on a Ctrl-C, changes none of this: the runner ignores
# SIGPIPE, so its writes to that reader fail and it goes on, while each suite
# starts with SIGPIPE as the runner found it.
#
# Edit nothing in the tree while the runner runs. bash reads a script by byte
# offset as it goes, so a change of length in the running suite can end its
# run with a syntax error at an unrelated line, once its main returns and bash
# reads on from the old offset; and each suite builds the programs from the
# working tree when it starts, so a later run tests whatever the tree holds
# then.
#
# A run's result is the suite's exit status alone, and a PASS line in its
# output is no proof of a pass, as a signal can still come once it is
# printed. Every suite keeps one contract on signals (e2e_integtest.md,
# E2E6): a run that SIGTERM, SIGINT or SIGHUP stops before its exit handler
# exits non-zero and logs no PASS; the handler's removals are best effort,
# as a signal while they run, a dead terminal or tee or a full disk can end
# them early; after a stopped or failed run, run the suite's --cleanup-only.
# The runner runs that after every failed run, and not after an interrupt of
# its own (Exit status, above).

set -uo pipefail

# CDPATH is emptied for the cd: the usage runs this file by a relative path,
# whose directory cd would otherwise look up in CDPATH, printing where it went.
REPO_ROOT=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
CONF="$REPO_ROOT/integtest/runner-lane.conf"
OUT=""

# The guests the command line gave, by the name a configuration file has for
# each: cp0, cn0, cn1 and so on, a role and the guest's position among the
# role's flags. A guest is a user@host word (GUEST_RE) or a host alone
# (HOST_RE): add_guest takes no other, and copy_logs finds a run's guests by
# them. LANE is the guest --lane gave, which every name stands for.
declare -A GUEST=()
declare -A GUEST_CNT=() # how many guests each role has
GUEST_RE='^[A-Za-z0-9._][A-Za-z0-9._-]*@[A-Za-z0-9._:-]+$'
HOST_RE='^[A-Za-z0-9][A-Za-z0-9._-]*$'
LANE=""
ARG="" # put_guests' result

# copy_logs reaches a guest with the ssh options the suites use, ends one
# guest's copy after COPY_SECS seconds, and kills it ten seconds after that if
# it is still there.
COPY_SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=accept-new
	-o ConnectTimeout=15 -o ServerAliveInterval=15)
COPY_SECS=120

# One entry per run, in the configuration file's order.
RUN_NAME=()
RUN_SCRIPT=()
RUN_ARGS=() # the suite's arguments, joined by single spaces
RUN_RC=()
RUN_SECS=()
RUN_STAGE=()
RUN_TRACE=()
RUN_REASON=()
RUN_COPY=()     # copy_logs' account of the guests' logs; empty unless it got past its stop check
RUN_CLEAN_RC=() # the cleanup-only run's exit status, or "interrupted"; empty when none ran
LANE_CHECK=""   # the lane check's lines; empty when it did not run
LANE_CHECK_RC="" # its exit status
STOP_SIG=""     # the signal that interrupted the runner, empty while none has
STOP_RC=""      # its exit status, 128 plus the signal's number
SUMMARY=""
TREE_START=""   # tree_state as read at the start
LINE_NO=""      # the file line the run being read starts on, for read_conf's refusals

usage() {
	cat >&2 <<EOF
usage: bash integtest/runner.sh [--conf <file>] [--out <dir>]
           [--cp <guest>]… [--cn <guest>]… [--dn <guest>]… [--host <guest>]…
       bash integtest/runner.sh [--conf <file>] [--out <dir>] --lane <guest>

A guest is an ssh destination: user@host, or a host alone. A flag gives one
guest and may be repeated. The configuration file names the guests by role
in the order given: {cp0}, {cn0}, {cn1}, {dn0}, {host0}, … --lane gives one
guest that every name stands for (integtest/runner-lane.conf), and no role
flag goes with it.
EOF
	exit 2
}

# conf_error refuses the configuration before anything runs.
conf_error() {
	echo "runner: $CONF: ${LINE_NO:+line $LINE_NO: }$*" >&2
	exit 2
}

# is_guest says whether a word is a guest: a user@host word, or a host alone.
# Neither holds a blank or a brace, so a guest can stand for its name in any
# argument.
is_guest() { [[ $1 =~ $GUEST_RE || $1 =~ $HOST_RE ]]; }

# given_guest says whether a word is a guest the command line gave.
given_guest() { # <word>
	local g
	[ -n "$1" ] || return 1
	[ "$1" != "$LANE" ] || return 0
	for g in "${GUEST[@]}"; do
		[ "$g" != "$1" ] || return 0
	done
	return 1
}

# add_guest takes the guest one role flag gave.
add_guest() { # <role> <guest>
	local n=${GUEST_CNT[$1]:-0}
	is_guest "$2" || {
		echo "runner: --$1 $2: not an ssh destination (user@host, or a host)" >&2
		usage
	}
	GUEST[$1$n]=$2
	GUEST_CNT[$1]=$((n + 1))
}

parse_args() {
	while [ $# -gt 0 ]; do
		case "$1" in
		--conf)
			[ $# -ge 2 ] || usage
			CONF=$2
			shift 2
			;;
		--out)
			[ $# -ge 2 ] || usage
			OUT=$2
			shift 2
			;;
		--cp | --cn | --dn | --host)
			[ $# -ge 2 ] || usage
			add_guest "${1#--}" "$2"
			shift 2
			;;
		--lane)
			[ $# -ge 2 ] && [ -z "$LANE" ] || usage
			is_guest "$2" || {
				echo "runner: --lane $2: not an ssh destination (user@host, or a host)" >&2
				usage
			}
			LANE=$2
			shift 2
			;;
		-h | --help | *) usage ;;
		esac
	done
	if [ -n "$LANE" ] && [ "${#GUEST[@]}" -gt 0 ]; then
		echo "runner: --lane takes no --cp, --cn, --dn or --host beside it" >&2
		usage
	fi
	[ -n "$OUT" ] || OUT="$REPO_ROOT/integtest/bin/runs/$(date -u +%Y%m%dT%H%M%SZ)"
}

# read_conf reads the whole file before the first run starts, so an edit made
# while the runner works changes nothing, and refuses what cannot be run,
# naming the file line the refused run starts on. A line goes on on the next
# one when it ends with an odd number of backslashes, the last of them dropped:
# the others pair up, each pair one escaped backslash. A comment line, one
# whose first character other than a blank is #, is skipped wherever it is
# and adds nothing to a run: inside a run that goes on, the run goes on past
# it when the comment line itself ends with an odd number of backslashes, and
# ends there when it does not; outside one, its backslashes mean nothing, so
# it never takes in the line after it.
read_conf() {
	[ -f "$CONF" ] || conf_error "no such file"
	local line text="" more=0 file_line=0 trail comment_re='^[[:blank:]]*#'
	while IFS= read -r line || [ -n "$line" ]; do
		file_line=$((file_line + 1))
		trail=${line##*[!\\]}
		if [[ $line =~ $comment_re ]]; then
			if [ "$more" -eq 1 ] && [ $((${#trail} % 2)) -eq 0 ]; then
				more=0
				read_run "$text"
			fi
			continue
		fi
		[ "$more" -eq 1 ] || { text=""; LINE_NO=$file_line; }
		if [ $((${#trail} % 2)) -eq 1 ]; then
			text+=${line%\\}
			more=1
			continue
		fi
		text+=$line
		more=0
		read_run "$text"
	done <"$CONF"
	[ "$more" -eq 0 ] || read_run "$text"
	LINE_NO=""
	[ "${#RUN_NAME[@]}" -ge 1 ] || conf_error "lists no run"
}

# read_run takes one run's text, its continued lines joined, and adds the run.
# read without -r is deliberate: a backslash keeps the character after it, so
# that a pair of backslashes is one, as read_conf's continuation rule has it,
# and an escaped blank stays in its word. Only the script's path may hold a
# blank: the arguments are kept joined by single spaces (RUN_ARGS) and split
# at every blank again when the suite starts, so an argument that holds one
# is refused rather than handed to the suite as two, past the refusal of
# --cleanup-only and --wipe, which looks at the words as read. Before both
# refusals each argument's guest names are replaced (put_guests), so the run
# is kept, shown and run again for its cleanup with the guests themselves.
read_run() { # <text>
	local words name script arg i
	# shellcheck disable=SC2162
	read -a words <<<"$1"
	[ "${#words[@]}" -gt 0 ] || return 0
	[ "${#words[@]}" -ge 2 ] || conf_error "run '${words[0]}' names no suite script"
	name=${words[0]}
	script=${words[1]}
	case $name in
	*[!A-Za-z0-9_.-]*) conf_error "run name '$name' is not a plain word" ;;
	esac
	for i in "${!RUN_NAME[@]}"; do
		[ "${RUN_NAME[$i]}" != "$name" ] || conf_error "run name '$name' appears twice"
	done
	case $script in
	/*) ;;
	*) script="$REPO_ROOT/$script" ;;
	esac
	[ -f "$script" ] || conf_error "run '$name': no such script $script"
	for i in "${!words[@]}"; do
		[ "$i" -ge 2 ] || continue
		put_guests "$name" "${words[$i]}"
		words[i]=$ARG
	done
	for arg in "${words[@]:2}"; do
		case $arg in
		--cleanup-only | --wipe) conf_error "run '$name': $arg runs no case" ;;
		*[[:blank:]]*) conf_error "run '$name': the argument '$arg' holds a blank" ;;
		esac
	done
	RUN_NAME+=("$name")
	RUN_SCRIPT+=("$script")
	RUN_ARGS+=("${words[*]:2}")
}

# put_guests replaces each guest name in one argument of a run, {cp0}, {cn1}
# and the like, by the guest the command line gave under it, wherever in the
# argument the name stands, and leaves the result in ARG. It refuses a name
# the command line gave no guest for, and any brace that is no part of such
# a name: a brace is a guest name's and nothing else's, so a misspelt name
# never reaches a suite as an argument.
put_guests() { # <run name> <argument>
	local run=$1 rest=$2 out="" role n
	local name_re='^([^{}]*)\{(cp|cn|dn|host)(0|[1-9][0-9]{0,3})\}(.*)$'
	while [[ $rest =~ $name_re ]]; do
		out+=${BASH_REMATCH[1]}
		role=${BASH_REMATCH[2]}
		n=${BASH_REMATCH[3]}
		rest=${BASH_REMATCH[4]}
		if [ -n "$LANE" ]; then
			out+=$LANE
			continue
		fi
		[ "$n" -lt "${GUEST_CNT[$role]:-0}" ] ||
			conf_error "run '$run': {$role$n} names a guest the command line does not give: --$role was given ${GUEST_CNT[$role]:-0} times"
		out+=${GUEST[$role$n]}
	done
	case $rest in
	*[{}]*) conf_error "run '$run': the argument '$2' holds a brace that names no guest" ;;
	esac
	ARG=$out$rest
}

# guests_given prints the summary's account of the guests the command line
# gave, each under the name a configuration file has for it, one line for
# each role that has any.
guests_given() {
	local role i line head="    guests:"
	if [ -n "$LANE" ]; then
		echo "$head lane=$LANE (every role)"
		return
	fi
	for role in cp cn dn host; do
		line=""
		for ((i = 0; i < ${GUEST_CNT[$role]:-0}; i++)); do
			line+=" $role$i=${GUEST[$role$i]}"
		done
		[ -n "$line" ] || continue
		echo "$head$line"
		head="           "
	done
	[ "$head" != "    guests:" ] || echo "$head none given"
}

ts() { date -u +%H:%M:%S; }

fmt_secs() { printf '%dm%02ds' $(($1 / 60)) $(($1 % 60)); }

log_of() { printf '%s/%02d-%s.log' "$OUT" $(($1 + 1)) "${RUN_NAME[$1]}"; }

# run_suite runs a suite's script with SIGPIPE as the runner found it, not
# ignored as main makes it for the runner itself.
run_suite() { # <script> <arg>…
	(
		trap - PIPE
		exec bash "$@"
	)
}

# tree_state names the commit the runner's tree is on and the tree's state.
# Each git call's exit status is checked: a failed one reads as unknown, so a
# failed git status never reads as clean. --no-optional-locks keeps git status
# from taking the index lock to refresh the index, so a git command run beside
# the runner never finds that lock held by the runner. --untracked-files=normal
# lists an untracked file even where git's configuration hides untracked files
# from git status: go builds an untracked file of a package as it builds a
# tracked one. Each call reads the runner's own tree and nothing else:
# GIT_CEILING_DIRECTORIES, set to the tree's parent as a physical path, since
# git compares it with the physical directory it searches from, stops git from
# looking for a repository above the tree, and a GIT_DIR or GIT_WORK_TREE the
# runner was started with is dropped.
tree_state() {
	local ceiling commit state changes
	if ! ceiling=$(CDPATH='' cd -P -- "$REPO_ROOT/.." 2>/dev/null && pwd -P); then
		echo "commit unknown, tree unknown"
		return
	fi
	commit=$(env -u GIT_DIR -u GIT_WORK_TREE GIT_CEILING_DIRECTORIES="$ceiling" \
		git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null) || commit=unknown
	if changes=$(env -u GIT_DIR -u GIT_WORK_TREE GIT_CEILING_DIRECTORIES="$ceiling" \
		git -C "$REPO_ROOT" --no-optional-locks status --porcelain \
		--untracked-files=normal 2>/dev/null); then
		if [ -z "$changes" ]; then state=clean; else state=dirty; fi
	else
		state=unknown
	fi
	echo "commit $commit, tree $state"
}

# failure_of reads a failed run's log. The stage is the one the last
# "; failing stage '<stage>'" line names, which a suite's on_exit prints after
# its diagnostics when the suite fails, and which other lines can follow. The
# trace id and the reason come from the last "FAILED at stage" line before the
# diagnostics banner, and its next line: a die inside the diagnostics comes
# after the banner and is not the failure's. Among the failures that print no
# stage line, and so leave the trace id and the reason unread, are a usage
# error, an end cleanup that did not finish (named from a LAB NOT CLEAN
# line, which no suite prints), and a run whose exit handler never ran or
# ended early, as the contract above allows. A signal that stops a run
# before its handler ends it through the failure branch with no die, so
# where the handler gets that far its stage line comes with no FAILED line,
# and the trace id and the reason stay unread too; but a suite of the lane's
# harness that names its stage (LANE_STAGE_NOW) prints a FAILED line for the
# signal (lanelib.sh, lane_signalled).
failure_of() { # <run index> <rc>
	local i=$1 rc=$2 log stage last
	log=$(log_of "$i")
	stage=$(grep -a -E "; failing stage '.*'\$" "$log" | tail -n 1 |
		sed -E "s/.*; failing stage '(.*)'\$/\\1/")
	last=$(awk '/^########## diagnostics/ { exit }
		/^FAILED at stage / { f = $0; r = ""; if ((getline r) <= 0) r = "" }
		END { print f; print r }' "$log")
	local fline=${last%%$'\n'*} reason=${last#*$'\n'}
	local fstage="" trace=""
	if [ -n "$fline" ]; then
		fstage=$(sed -E "s/^FAILED at stage '(.*)' \\(trace_id [^)]*\\)\$/\\1/" <<<"$fline")
		trace=$(sed -E "s/^FAILED at stage '.*' \\(trace_id ([^)]*)\\)\$/\\1/" <<<"$fline")
	fi
	if [ -z "$stage" ]; then
		if [ "$rc" -ge 128 ]; then
			stage="(interrupted by signal $((rc - 128)))"
		elif grep -a -q '^LAB NOT CLEAN' "$log"; then
			stage="(the end cleanup did not finish)"
		elif [ "$rc" -eq 2 ]; then
			stage="(usage error: the suite ran nothing)"
		else
			stage="(no failing stage in the output)"
		fi
		trace="" reason=""
	elif [ "$fstage" != "$stage" ]; then
		# The suite left by an unchecked command or by a signal, not by die:
		# no line names this stage's trace id.
		trace="" reason=""
	fi
	RUN_STAGE[i]=$stage
	RUN_TRACE[i]=$trace
	RUN_REASON[i]=$(sed -E 's/^ +//' <<<"$reason" | cut -c1-200)
}

# run_one runs one suite and records its result. It starts nothing once the
# runner has been interrupted, and the run then reads as not run.
run_one() { # <run index>
	local i=$1 log start rc=0 args
	log=$(log_of "$i")
	read -r -a args <<<"${RUN_ARGS[$i]}"
	[ -z "$STOP_RC" ] || return 0
	echo "$(ts) start $((i + 1))/${#RUN_NAME[@]} ${RUN_NAME[$i]}: bash ${RUN_SCRIPT[$i]} ${RUN_ARGS[$i]}"
	echo "         output: $log"
	start=$SECONDS
	run_suite "${RUN_SCRIPT[$i]}" "${args[@]}" </dev/null >"$log" 2>&1 || rc=$?
	RUN_RC[i]=$rc
	RUN_SECS[i]=$((SECONDS - start))
	RUN_CLEAN_RC[i]=""
	if [ "$rc" -eq 0 ]; then
		echo "$(ts) end   ${RUN_NAME[$i]}: PASS in $(fmt_secs "${RUN_SECS[$i]}")"
		return 0
	fi
	failure_of "$i" "$rc"
	echo "$(ts) end   ${RUN_NAME[$i]}: FAIL (exit $rc) in $(fmt_secs "${RUN_SECS[$i]}") at stage ${RUN_STAGE[$i]}"
	return 1
}

# copy_logs copies a failed run's logs off its guests, unless the runner has
# been interrupted: each guest's logs go into <nn>-<name>.remote/<host>.tgz,
# and what ssh, find and tar print on stderr into <host>.err. A copy runs
# under timeout in the runner's process group, so that a signal to the group
# reaches it as it reaches a suite. tar exits 1 when a file changed while it
# read it, as a log that a process the failed suite left running goes on
# writing does, and the archive then holds every log; a work directory that
# cd cannot enter can exit 1 too, but writes nothing. So a copy is done on 0,
# or on 1 with an archive that is not empty, and an empty archive is removed.
# copy_logs records what it did in RUN_COPY and changes no other result.
copy_logs() { # <run index>
	local i=$1 line work args word host seen=" " guests=() dir tgz err rc why see
	local copied=0 missed="" fetched
	[ -z "$STOP_RC" ] || return 0
	fetched=$(grep -a '^LANE_LOGS=/' "$(log_of "$i")" 2>/dev/null | tail -n 1) || fetched=""
	if [ -n "$fetched" ]; then
		RUN_COPY[i]="fetched by the suite into ${fetched#LANE_LOGS=}"
		echo "$(ts) logs  ${RUN_NAME[$i]}: ${RUN_COPY[$i]}"
		return 0
	fi
	line=$(grep -a -m 1 '^WORK=/' "${RUN_SCRIPT[$i]}" 2>/dev/null) || line=""
	work=${line#WORK=}
	work=${work%%[[:space:]]*}
	read -r -a args <<<"${RUN_ARGS[$i]}"
	for word in "${args[@]}"; do
		# A guest is a user@host word or a guest the command line gave, given
		# alone or as the value of a --<flag>=, which the e2e suite takes for
		# every flag.
		word=${word#--*=}
		[[ $word =~ $GUEST_RE ]] || given_guest "$word" || continue
		host=${word#*@}
		case $seen in *" $host "*) continue ;; esac
		seen+="$host "
		guests+=("$word")
	done
	dir=${OUT}/$(printf '%02d' $((i + 1)))-${RUN_NAME[$i]}.remote
	# The work directory goes into the remote command as it is written, so
	# it must be a plain absolute path.
	if [ -z "$line" ]; then
		RUN_COPY[i]="none: the suite has no WORK=/ line"
	elif [[ $work == *[!A-Za-z0-9._/-]* ]]; then
		RUN_COPY[i]="none: the suite's first WORK=/ line names no plain path"
	elif [ "${#guests[@]}" -eq 0 ]; then
		RUN_COPY[i]="none: no guest among the run's arguments"
	elif ! mkdir -p "$dir"; then
		RUN_COPY[i]="none: $dir cannot be made"
	fi
	if [ -n "${RUN_COPY[$i]:-}" ]; then
		echo "$(ts) logs  ${RUN_NAME[$i]}: ${RUN_COPY[$i]}"
		return 0
	fi
	for word in "${guests[@]}"; do
		[ -z "$STOP_RC" ] || break
		host=${word#*@}
		tgz=$dir/$host.tgz
		err=$dir/$host.err
		rc=0
		timeout --foreground -k 10 "$COPY_SECS" ssh "${COPY_SSH_OPTS[@]}" "$word" \
			"cd $work && find . -type f -name '*.log' -print0 | tar --null -T - -czf -" \
			</dev/null >"$tgz" 2>"$err" || rc=$?
		[ -s "$err" ] || rm -f "$err"
		if [ "$rc" -eq 0 ] || { [ "$rc" -eq 1 ] && [ -s "$tgz" ]; }; then
			copied=$((copied + 1))
			echo "$(ts) logs  ${RUN_NAME[$i]}: $word: copied to $tgz"
			continue
		fi
		[ -s "$tgz" ] || rm -f "$tgz"
		see=""
		[ ! -e "$err" ] || see=", see $err"
		if [ -n "$STOP_RC" ] && [ "$rc" -ge 128 ]; then
			why=interrupted
			echo "$(ts) logs  ${RUN_NAME[$i]}: $word: interrupted (exit $rc)$see"
		else
			why="exit $rc"
			echo "$(ts) logs  ${RUN_NAME[$i]}: $word: FAILED (exit $rc)$see"
		fi
		missed+="${missed:+, }$host ($why)"
	done
	RUN_COPY[i]="$copied of ${#guests[@]} copied to ${dir##*/}${missed:+; not copied: $missed}"
	return 0
}

# cleanup_one runs a failed run's cleanup-only run, unless the runner has been
# interrupted. A cleanup-only run that ends with a signal's status, 128 or
# more, after the runner was interrupted reads as interrupted, not as failed.
cleanup_one() { # <run index>
	local i=$1 log rc=0 args
	log=${OUT}/$(printf '%02d' $((i + 1)))-${RUN_NAME[$i]}.cleanup.log
	read -r -a args <<<"${RUN_ARGS[$i]}"
	[ -z "$STOP_RC" ] || return 0
	echo "$(ts) clean ${RUN_NAME[$i]}: bash ${RUN_SCRIPT[$i]} ${RUN_ARGS[$i]} --cleanup-only"
	run_suite "${RUN_SCRIPT[$i]}" "${args[@]}" --cleanup-only </dev/null >"$log" 2>&1 || rc=$?
	RUN_CLEAN_RC[i]=$rc
	if [ -n "$STOP_RC" ] && [ "$rc" -ge 128 ]; then
		RUN_CLEAN_RC[i]=interrupted
	fi
	case ${RUN_CLEAN_RC[$i]} in
	0) echo "$(ts) clean ${RUN_NAME[$i]}: done" ;;
	interrupted) echo "$(ts) clean ${RUN_NAME[$i]}: interrupted (exit $rc), see $log" ;;
	*) echo "$(ts) clean ${RUN_NAME[$i]}: FAILED (exit $rc), see $log" ;;
	esac
}

# LANE_STATE_FN is lane_state, run as root on the lane: read-only, it prints
# what a run of k3s or podman can leave on the lane that a suite must put
# back, one line each: "sysctl <key> <value>" for each kernel setting a k3s
# changes when it starts ("absent" for a key the kernel does not have), and
# "left <what>" for each link, iptables chain, nftables table, process and
# network namespace of k3s or of podman's own networks. The runner reads it
# once before the first run, as the lane's baseline, and the lane check
# compares it after the last.
LANE_STATE_FN=$(
	cat <<'EOF'
lane_state() {
	local k v t p exe f
	for k in kernel.panic kernel.panic_on_oops vm.overcommit_memory vm.panic_on_oom \
		kernel.keys.root_maxkeys kernel.keys.root_maxbytes net.ipv4.ip_forward \
		net.ipv4.conf.all.route_localnet net.bridge.bridge-nf-call-iptables \
		net.bridge.bridge-nf-call-ip6tables net.netfilter.nf_conntrack_max \
		net.netfilter.nf_conntrack_tcp_timeout_established \
		net.netfilter.nf_conntrack_tcp_timeout_close_wait; do
		v=$(sysctl -n "$k" 2>/dev/null) || v=absent
		echo "sysctl $k ${v:-absent}"
	done
	ip -o link show 2>/dev/null | awk -F': ' '{ print $2 }' | sed 's/@.*//' |
		grep -E '^(cni0|flannel\.1|flannel-v6\.1|flannel-wg|flannel-wg-v6|kube-ipvs0|podman[0-9]+)$' |
		sed 's/^/left the link /'
	for t in iptables-save ip6tables-save; do
		command -v "$t" >/dev/null || continue
		"$t" 2>/dev/null | grep -E '^:(KUBE-|CNI-|FLANNEL|NETAVARK)' | awk '{ print $1 }' |
			sed "s/^:/left the $t chain /"
	done
	if command -v nft >/dev/null; then
		nft list tables 2>/dev/null |
			awk '$3 ~ /^(kube-proxy|flannel|netavark)/ { print "left the nftables table", $2, $3 }'
	fi
	for p in /proc/[0-9]*; do
		exe=$(readlink "$p/exe" 2>/dev/null) || continue
		case $exe in */rancher/k3s/*) echo "left a process of k3s's data folder: ${exe% (deleted)}" ;; esac
	done
	for f in /run/netns/cni-*; do [ -e "$f" ] && echo "left the network namespace $f"; done
	return 0
}
EOF
)

# The lane check's script, run as root on the lane: read-only, it prints one
# line for each thing a suite left, or "clean", and exits 1 when it found
# anything. Its argument is the base64 of the lane's baseline (lane_state
# before the first run), empty when it could not be read: a kernel setting
# that differs from the baseline, and a leftover of k3s or podman the
# baseline does not hold, are things a suite left.
LANE_CHECK_SCRIPT=$(
	printf '%s\n' "$LANE_STATE_FN"
	cat <<'EOF'
set -u
export PATH=$PATH:/usr/sbin:/sbin
left=0
say() { echo "$*"; left=1; }
base=$(printf '%s' "${1:-}" | base64 -d 2>/dev/null) || base=""
if [ -z "$base" ]; then
	say "the lane's baseline was not read before the first run: its kernel settings and leftovers of k3s and podman are not checked"
else
	now=$(lane_state)
	while read -r _ k v; do
		[ -n "$k" ] && [ "$v" != absent ] || continue
		cur=$(printf '%s\n' "$now" | awk -v k="$k" '$1 == "sysctl" && $2 == k { print $3 }')
		[ "$cur" = "$v" ] || say "the kernel setting $k is ${cur:-unread}, $v before the first run"
	done < <(printf '%s\n' "$base" | grep '^sysctl ')
	while read -r line; do
		[ -n "$line" ] || continue
		printf '%s\n' "$base" | grep -qxF -e "$line" || say "$line"
	done < <(printf '%s\n' "$now" | grep '^left ')
fi
for p in /proc/[0-9]*; do
	pid=${p#/proc/}
	exe=$(readlink "$p/exe" 2>/dev/null) || continue
	case $exe in */dnv_tgt | */dnv_tgt\ *) say "a dnv_tgt runs: pid $pid ($exe)" ;; esac
	if tr '\0' '\n' <"$p/environ" 2>/dev/null | grep -q '^DNV_LANE_SUITE='; then
		say "a suite's process runs: pid $pid ($exe, $(tr '\0' '\n' <"$p/environ" | grep '^DNV_LANE_SUITE='))"
	fi
done
hp=$(cat /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages 2>/dev/null) || hp=unread
[ "$hp" = 0 ] || say "2 MiB hugepages: $hp"
if command -v nft >/dev/null; then
	for t in $(nft list tables 2>/dev/null | awk '$2 == "inet" && $3 ~ /^dnvlane_/ { print $3 }'); do
		say "the nftables table inet $t"
	done
fi
for c in /sys/class/nvme/nvme*; do
	h=$(cat "$c/hostnqn" 2>/dev/null) || continue
	s=$(cat "$c/subsysnqn" 2>/dev/null) || s=""
	case $h in
	nqn.2026-12.io.dnv-lane:* | nqn.2026-12.io.dnv-smoke:*)
		say "a kernel NVMe controller of a suite: ${c##*/} ($h)"
		continue
		;;
	esac
	case $s in nqn.2024-01.io.dnv:*) say "a kernel NVMe controller of a dnv subsystem: ${c##*/} ($s, host $h)" ;; esac
done
if [ -e /usr/local/bin/k3s ] || pgrep -x k3s-server >/dev/null 2>&1; then
	say "k3s is installed or runs"
fi
[ "$left" = 1 ] || echo clean
exit "$left"
EOF
)

# lane_target names the one machine of a lane run: the --lane guest, or the
# guest every role flag gave when there were several flags and they all gave
# one; nothing otherwise.
lane_target() {
	local g one=""
	if [ -n "$LANE" ]; then
		echo "$LANE"
		return
	fi
	[ "${#GUEST[@]}" -ge 2 ] || return 0
	for g in "${GUEST[@]}"; do
		[ -z "$one" ] || [ "$one" = "$g" ] || return 0
		one=$g
	done
	echo "$one"
}

# lane_baseline reads the lane's baseline (lane_state) before the first run
# into LANE_BASE, the base64 of its lines; empty when it could not be read,
# which the lane check reports.
LANE_BASE=""
lane_baseline() { # <guest>
	local b64 out
	b64=$(printf '%s\n%s\n' "$LANE_STATE_FN" lane_state | base64 -w0)
	if out=$(timeout --foreground -k 10 "$COPY_SECS" ssh "${COPY_SSH_OPTS[@]}" "$1" \
		"sudo -n bash -c \"\$(printf %s $b64 | base64 -d)\"" </dev/null 2>/dev/null) &&
		[ -n "$out" ]; then
		LANE_BASE=$(printf '%s\n' "$out" | base64 -w0)
		echo "$(ts) lane  $1: baseline read ($(grep -c '^sysctl ' <<<"$out") kernel settings, $(grep -c '^left ' <<<"$out") leftovers already there)"
	else
		echo "$(ts) lane  $1: the baseline could not be read; the lane check will say so"
	fi
}

# lane_check looks at the lane once every run is over (the header) and keeps
# its lines and its exit status, 2 when it could not look.
lane_check() { # <guest>
	local b64 rc=0 out
	b64=$(printf '%s\n' "$LANE_CHECK_SCRIPT" | base64 -w0)
	out=$(timeout --foreground -k 10 "$COPY_SECS" ssh "${COPY_SSH_OPTS[@]}" "$1" \
		"sudo -n bash -c \"\$(printf %s $b64 | base64 -d)\" lanecheck '$LANE_BASE'" </dev/null 2>&1) || rc=$?
	case $rc in
	0 | 1) ;;
	*)
		out="the check could not run (exit $rc): $(tail -n 3 <<<"$out" | tr '\n' ' ')"
		rc=2
		;;
	esac
	LANE_CHECK=$out
	LANE_CHECK_RC=$rc
	echo "$(ts) lane  $1: $(head -n 1 <<<"$out")${out:+$([ "$(wc -l <<<"$out")" -le 1 ] || echo " (and more: see the summary)")}"
}

# summary reads the tree again, writes the summary file, then prints it. The
# counts are taken in this shell: a `| tee` would run the loop in a subshell
# and lose them.
summary() {
	local i failed=0 ran=0 line tree_end
	tree_end=$(tree_state)
	{
		echo ""
		echo "=== runner summary: $CONF"
		echo "    output: $OUT"
		guests_given
		echo "    start: $TREE_START"
		echo "    end:   $tree_end"
		for i in "${!RUN_NAME[@]}"; do
			if [ -z "${RUN_RC[$i]:-}" ]; then
				printf '%2d %-10s %s\n' $((i + 1)) "${RUN_NAME[$i]}" "NOT RUN"
				continue
			fi
			ran=$((ran + 1))
			if [ "${RUN_RC[$i]}" -eq 0 ]; then
				printf '%2d %-10s PASS %9s\n' $((i + 1)) "${RUN_NAME[$i]}" "$(fmt_secs "${RUN_SECS[$i]}")"
				continue
			fi
			failed=$((failed + 1))
			line=$(printf '%2d %-10s FAIL %9s  exit %s  stage %s' $((i + 1)) "${RUN_NAME[$i]}" \
				"$(fmt_secs "${RUN_SECS[$i]}")" "${RUN_RC[$i]}" "${RUN_STAGE[$i]}")
			[ -z "${RUN_TRACE[$i]}" ] || line="$line (trace_id ${RUN_TRACE[$i]})"
			echo "$line"
			[ -z "${RUN_REASON[$i]}" ] || echo "              ${RUN_REASON[$i]}"
			echo "              guest logs: ${RUN_COPY[$i]:-not copied}"
			case ${RUN_CLEAN_RC[$i]:-} in
			"") echo "              no cleanup-only run" ;;
			0) echo "              cleanup-only run: done" ;;
			interrupted) echo "              cleanup-only run: interrupted" ;;
			*) echo "              cleanup-only run: FAILED (exit ${RUN_CLEAN_RC[$i]})" ;;
			esac
		done
		echo "=== $((ran - failed)) of ${#RUN_NAME[@]} runs passed, $failed failed, $((${#RUN_NAME[@]} - ran)) not run"
		if [ -n "$LANE_CHECK_RC" ]; then
			case $LANE_CHECK_RC in
			0) echo "=== the lane after the runs: clean" ;;
			*) echo "=== the lane after the runs: NOT CLEAN" ;;
			esac
			# shellcheck disable=SC2001 # a prefix on every line
			[ "$LANE_CHECK_RC" = 0 ] || sed 's/^/    /' <<<"$LANE_CHECK"
		fi
		[ -z "$STOP_SIG" ] ||
			echo "=== interrupted by $STOP_SIG: no cleanup-only run and no later run started after it"
	} >"$SUMMARY"
	cat "$SUMMARY"
	[ "$failed" -eq 0 ] && [ "$ran" -eq "${#RUN_NAME[@]}" ] &&
		{ [ -z "$LANE_CHECK_RC" ] || [ "$LANE_CHECK_RC" = 0 ]; }
}

# on_signal records that the runner was interrupted, the first signal only.
# bash runs it once the command in the foreground, most often a suite, has
# ended, before the command's status is read, and gives that status back when
# it returns, so a run keeps its suite's own result; main then starts nothing
# more, prints the summary and exits with the signal's status.
# shellcheck disable=SC2329 # the traps' handler
on_signal() { # <signal name> <status>
	[ -z "$STOP_RC" ] || return 0
	STOP_SIG=$1
	STOP_RC=$2
	echo "$(ts) runner: $1 received; starting no cleanup-only run and no later run"
}

main() {
	parse_args "$@"
	read_conf
	[ ! -e "$OUT" ] || [ -z "$(ls -A "$OUT" 2>/dev/null)" ] ||
		{ echo "runner: $OUT exists and is not empty" >&2; exit 2; }
	mkdir -p "$OUT" || exit 2
	SUMMARY="$OUT/summary.txt"
	TREE_START=$(tree_state)
	trap 'on_signal INT 130' INT
	trap 'on_signal TERM 143' TERM
	trap 'on_signal HUP 129' HUP
	# A reader of the runner's output can go away before the runner is done,
	# as tee does on a Ctrl-C, and bash itself writes a notice to stderr when
	# it reaps a suite that TERM or HUP killed. With SIGPIPE ignored, such a
	# write fails instead of killing the runner before it has written the
	# summary.
	trap '' PIPE
	echo "$(ts) runner: ${#RUN_NAME[@]} runs from $CONF, output in $OUT"
	echo "$(ts) runner: $TREE_START"
	local i any_failed=0 lane
	lane=$(lane_target)
	[ -z "$lane" ] || lane_baseline "$lane"
	for i in "${!RUN_NAME[@]}"; do
		[ -z "$STOP_RC" ] || break
		if ! run_one "$i"; then
			any_failed=1
			copy_logs "$i"
			cleanup_one "$i"
		fi
	done
	if [ -n "$lane" ] && [ -z "$STOP_RC" ]; then
		lane_check "$lane"
	fi
	summary || any_failed=1
	[ -z "$STOP_RC" ] || exit "$STOP_RC"
	exit "$any_failed"
}

main "$@"

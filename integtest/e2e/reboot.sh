#!/usr/bin/env bash
#
# reboot.sh — the end-to-end suite's reboot case, an opt-in case
# (e2e_integtest.md): its state, its steps and the functions only this case
# calls. Sourced, never run, by integtest/e2e_test.sh, after lib.sh, setup.sh,
# smoke.sh, ops.sh, copy.sh, react.sh, cutoff.sh, many.sh and upgrade.sh; the
# rules of the suite, its constants and its state are in that driver's header,
# which also lists the parts and what each holds.

# ---------------------------------------------------------------------------
# Case: reboot — the primary's controller node restarts its agent, and then
# its whole data plane (e2e_integtest.md, The cases, reboot), an opt-in case
# ---------------------------------------------------------------------------
#
# A controller node's agent restarts alone while the node's dnv_tgt serves:
# first stopped in order and started again, then killed and started again.
# Each start finds the instance of dnv_tgt its local store saved (dnagent.md
# SH33): its record says no data plane restarted, its stamps say so too, and
# no failover comes. Then the node's machine is reset: every process of the
# node, dnv_tgt and the agent, is killed at once and started again (the lane
# has no reboot: a kill of the role's process group stands in for it). The
# agent starts against a new instance of dnv_tgt and reports its data plane
# restarted; the worker applies no start hold to it (dnv-worker.md HL8), so
# the primary fails over at its threshold, not after the start hold, to the
# standby, which builds the pool's stack while host0 waits for its path to
# turn optimized. The node is back before the threshold ends, so its down
# time alone would have failed nothing over. Last, once the pool has
# settled, the agent of the restarted node restarts alone again: it saved
# the new instance after its first complete converge, and reports no
# restart.

REBOOT_CN=-1
# What reboot_started read of the agent's start records after a mark of its
# log: whether it saw its data plane restarted, when it served, when its
# startup pass ended (seconds since the epoch) and how long that took.
REBOOT_SEEN=""
REBOOT_SERVING_T=""
REBOOT_STARTED_T=""
REBOOT_STARTUP_MS=""

# reboot_role prints the lane role of controller node <v>.
reboot_role() { # <v>
	printf 'cn%s\n' "$1"
}

# epoch_of prints an RFC 3339 time of a log record as seconds since the
# epoch, with its fraction.
epoch_of() { # <time>
	date -d "$1" +%s.%N 2>/dev/null
}

# reboot_started is true once the agent of cn<v> has logged `agent started`
# after line <mark> of its log; it keeps in REBOOT_SEEN, REBOOT_SERVING_T,
# REBOOT_STARTED_T and REBOOT_STARTUP_MS what the last start after the mark
# logged: whether its look at dnv_tgt found the data plane restarted, when
# it served, when its startup pass ended and how long that took. The lane
# keeps a killed process's log whole, so a mark taken before a kill holds.
reboot_started() { # <v> <mark>
	local recs msg t val
	recs=$(cases_c_log_after "$(ls_log "$(reboot_role "$1")" agent)" "$2" \
		'"msg":"agent data plane seen"' '"msg":"agent serving"' \
		'"msg":"agent started"' |
		"$JQ" -R -r 'fromjson? // empty |
			"\(.msg | gsub(" "; "_")) \(.time) \(if .msg == "agent data plane seen" then .restarted
				elif .msg == "agent started" then .startup_ms else "-" end)"') ||
		return 1
	REBOOT_SEEN="" REBOOT_SERVING_T="" REBOOT_STARTED_T="" REBOOT_STARTUP_MS=""
	while read -r msg t val; do
		case "$msg" in
		agent_data_plane_seen)
			# The first record of a start (SeeInstance) comes after
			# "agent serving", inside the startup pass that ends with
			# "agent started"; a later one while it runs can only say
			# restarted.
			if [ -z "$REBOOT_SERVING_T" ] || [ -n "$REBOOT_STARTED_T" ]; then
				REBOOT_SERVING_T="" REBOOT_STARTED_T="" REBOOT_STARTUP_MS=""
			fi
			REBOOT_SEEN=$val
			;;
		agent_serving) REBOOT_SERVING_T=$(epoch_of "$t") ;;
		agent_started)
			REBOOT_STARTED_T=$(epoch_of "$t")
			REBOOT_STARTUP_MS=$val
			;;
		esac
	done <<<"$recs"
	[ -n "$REBOOT_STARTED_T" ] && [ -n "$REBOOT_SERVING_T" ] && [ -n "$REBOOT_SEEN" ]
}

# reboot_stamp_restarted prints what the stamp of the controller node's
# answer to `cn inspect` says of its data plane (ObsStamp.data_plane_restarted:
# true or false).
reboot_stamp_restarted() { # <cn addr_port>
	ctl_ok cn inspect --addr "$1"
	jq_of "$CTL_OUT" '.obs_stamp.data_plane_restarted'
}

# reboot_worker_mark prints the line count of the worker's log.
reboot_worker_mark() {
	cases_c_log_mark "$(worker_log)"
}

# reboot_worker_recs prints the worker's records after line <mark> of its
# log that the jq filter <select> keeps, one `<epoch> <kind or error>` line
# each.
reboot_worker_recs() { # <mark> <jq select>
	cases_c_log_after "$(worker_log)" "$1" '"msg":"' |
		"$JQ" -R -r "fromjson? // empty | select($2)
			| \"\(.time) \(.kind // .error // \"-\")\"" |
		while read -r t k; do
			printf '%s %s\n' "$(epoch_of "$t")" "$k"
		done
}

# reboot_reactions prints the count of the worker's `reaction applied`
# records of kind <kind> after line <mark> of its log.
reboot_reactions() { # <mark> <kind>
	local recs
	recs=$(reboot_worker_recs "$1" ".msg == \"reaction applied\" and .kind == \"$2\"") ||
		die "cannot read the worker's log on the lane"
	printf '%s\n' "$recs" | grep -c . || true
}

# reboot_no_reaction waits out the primary threshold and a few passes after a
# start of the agent of cn$REBOOT_CN whose data plane kept serving, and
# asserts that the worker applied no failover and no cntlr replacement since
# <mark>, and that cntlr <id> is still the primary on that node; the reboot
# set's cntlr threshold is far longer than the case, so no wait for it could
# show more.
reboot_no_reaction() { # <worker mark> <cntlr id> <what>
	local settle=$((THR_PRIMARY + 3 * DEFAULT_HC_INTERVAL + VOTE_INTERVAL))
	log "  waiting ${settle}s: thr_primary ${THR_PRIMARY}s, plus three passes" \
		"and a vote interval"
	sleep "$settle"
	assert_eq "$(reboot_reactions "$1" failover)" 0 \
		"failovers the worker applied after $3 (AR5)"
	assert_eq "$(reboot_reactions "$1" replace_cntlr)" 0 \
		"cntlr replacements the worker applied after $3 (AR7)"
	sp_refresh
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$2" "the primary after $3"
	assert_eq "$PRIMARY_CN" "$REBOOT_CN" "and it is still on cn$REBOOT_CN"
}

# reboot_agent_restart restarts the agent of cn$REBOOT_CN alone, its dnv_tgt
# serving: SIGTERM, or SIGKILL with <sig> KILL, and a start with the same
# command line; then the agent's records and stamp say no data plane
# restarted, and no failover comes.
reboot_agent_restart() { # <TERM|KILL> <what>
	local sig=$1 what=$2 role mark wmark id out
	sp_refresh
	sp_read_roles
	id=$PRIMARY_CNTLR_ID
	assert_eq "$PRIMARY_CN" "$REBOOT_CN" "the primary is on cn$REBOOT_CN"
	role=$(reboot_role "$REBOOT_CN")
	mark=$(cases_c_log_mark "$(ls_log "$role" agent)")
	wmark=$(reboot_worker_mark)
	ls_alive "$role" tgt || die "$role's dnv_tgt does not run before the agent's restart"
	ls_stop "$role" agent "$sig" || die "$role's agent did not end on SIG$sig"
	out=$(ls_restart "$role" agent) || die "$role's agent did not start again"
	log "  $role: the agent ended on SIG$sig and runs again, pid $out; dnv_tgt" \
		"pid $(ls_tgt_info "$role" pid || echo none)"
	wait_until "$((DEFAULT_START_HOLD + WAIT_REACT))" \
		"$role's agent to serve and end its startup pass" \
		reboot_started "$REBOOT_CN" "$mark"
	log "  $role: data plane restarted=$REBOOT_SEEN, startup pass" \
		"${REBOOT_STARTUP_MS} ms"
	if [ "$REBOOT_STARTUP_MS" -lt $((2 * DEFAULT_HC_INTERVAL * 1000)) ]; then
		log "  the pass ended within two cn intervals: no round needed the" \
			"worker's start hold, so this restart shows no failover and not the hold"
	fi
	assert_eq "$REBOOT_SEEN" false \
		"the agent's record of its data plane at $what (agent data plane seen)"
	assert_eq "$(reboot_stamp_restarted "$PRIMARY_ADDR")" false \
		"the stamp of cn$REBOOT_CN's answer after $what (data_plane_restarted)"
	reboot_no_reaction "$wmark" "$id" "$what"
}

# --- step 1: the agent stopped in order and started again -------------------
reboot_stop_start() {
	stage 01 "the primary's cn agent stops in order and starts again, its dnv_tgt serving: no data plane restart, no failover"
	sp_refresh
	sp_read_roles
	REBOOT_CN=$PRIMARY_CN
	log "  primary cntlr $PRIMARY_CNTLR_ID is on cn$REBOOT_CN"
	reboot_agent_restart TERM "the agent's stop and start"
}

# --- step 2: the agent killed and started again -----------------------------
reboot_kill_start() {
	stage 02 "the primary's cn agent is killed and starts again, its dnv_tgt serving: no data plane restart, no failover"
	reboot_agent_restart KILL "the agent's kill and start"
}

# --- step 3: the node's processes killed together, and started again -------
#
# The machine reset, in the form the lane gives it: every process of the node,
# its dnv_tgt and its agent, killed at once (the role's process group), then
# dnv_tgt and the agent started again as they last started. The agent finds
# a new instance and reports its data plane restarted: in its record, and in
# the stamp of every answer, which the worker reads as a node that holds
# nothing of what it served (HL8): no start hold, the primary fails over at
# its threshold. The node serves again before the threshold ends, so the
# missed rounds of its down time alone would have failed nothing over; the
# failover comes before the start hold would have ended, counted from the
# agent's start. One second of slack covers the readings.
reboot_reset() {
	stage 03 "the primary's node is reset: dnv_tgt and the agent killed together and started again; the agent reports its data plane restarted, and the primary fails over at its threshold, not after the start hold"
	local role wmark mark id old_standby t_kill t_up t_fo t_rb t_ana n out moved deadline slack=1
	sp_refresh
	sp_read_roles
	id=$PRIMARY_CNTLR_ID
	old_standby=$STANDBY_CNTLR_ID
	assert_eq "$PRIMARY_CN" "$REBOOT_CN" "the primary is on cn$REBOOT_CN"
	role=$(reboot_role "$REBOOT_CN")
	mark=$(cases_c_log_mark "$(ls_log "$role" agent)")
	wmark=$(reboot_worker_mark)
	t_kill=$(ls_node_kill "$role") || die "$role: the kill of its processes failed"
	case "$t_kill" in
	'' | *[!0-9.]*) die "$role: the kill's time reads '$t_kill'" ;;
	esac
	log "  $role: every process killed at $t_kill (dnv_tgt and the agent)"
	ls_node_restart "$role" || die "$role: its dnv_tgt and agent did not start again"
	t_up=$(ls_now)
	log "  $role: dnv_tgt and the agent run again, $(ls_pause "the node's down time" "$t_kill" "$t_up")"
	# The agent's start runs to its end first, whatever the worker does
	# meanwhile; then a failover still due has the threshold and a few
	# passes to land.
	wait_until "$((DEFAULT_START_HOLD + WAIT_REACT))" \
		"$role's agent, started again, to serve and end its startup pass" \
		reboot_started "$REBOOT_CN" "$mark"
	assert_eq "$REBOOT_SEEN" true \
		"the agent's record of its data plane after the node's reset (agent data plane seen)"
	moved=0
	deadline=$((SECONDS + THR_PRIMARY + 3 * DEFAULT_HC_INTERVAL + VOTE_INTERVAL + WAIT_REACT))
	while :; do
		if ctl_try sp get &&
			[ "$(jq_of "$CTL_OUT" '[.sp_conf.cntlr_id_list, .cntlr_list] | transpose
				| map(select(.[1].primary)) | .[0][0] // ""')" = "$old_standby" ]; then
			moved=1
			break
		fi
		[ "$SECONDS" -lt "$deadline" ] || break
		sleep 1
	done
	out=$(reboot_worker_recs "$wmark" '.msg == "reaction applied" and .kind == "failover"') ||
		die "cannot read the worker's log on the lane"
	t_fo=$(printf '%s\n' "$out" | sed -n '1s/ .*//p')
	out=$(reboot_worker_recs "$wmark" \
		'.msg == "check round failed" and .error == "agent starting after a data plane restart"') ||
		die "cannot read the worker's log on the lane"
	t_rb=$(printf '%s\n' "$out" | sed -n '1s/ .*//p')
	n=$(printf '%s\n' "$out" | grep -c . || true)
	log "  measured, in seconds after the kill: the agent served at" \
		"$(awk -v a="$t_kill" -v b="$REBOOT_SERVING_T" 'BEGIN { printf "%.1f", b - a }')," \
		"ended its startup pass at" \
		"$(awk -v a="$t_kill" -v b="$REBOOT_STARTED_T" 'BEGIN { printf "%.1f", b - a }')" \
		"(${REBOOT_STARTUP_MS} ms); the worker's first round that found it" \
		"starting after a data plane restart came at" \
		"$([ -n "$t_rb" ] && awk -v a="$t_kill" -v b="$t_rb" 'BEGIN { printf "%.1f", b - a }' || echo none)" \
		"($n such rounds), and it failed the primary over at" \
		"$([ -n "$t_fo" ] && awk -v a="$t_kill" -v b="$t_fo" 'BEGIN { printf "%.1f", b - a }' || echo none);" \
		"thr_primary ${THR_PRIMARY}s, start hold ${DEFAULT_START_HOLD}s"
	{ [ "$moved" = 1 ] && [ -n "$t_fo" ]; } ||
		die "no failover came to the standby $old_standby after the node's reset:" \
			"the worker held the primary of an agent whose data plane restarted" \
			"(dnv-worker.md HL8)"
	log "  $(ls_pause "the failover after cn$REBOOT_CN's reset, from the kill to the worker's record" "$t_kill" "$t_fo")"
	# The node served again before the threshold ended: its missed rounds
	# alone would have failed nothing over.
	awk -v s="$REBOOT_SERVING_T" -v k="$t_kill" -v t="$THR_PRIMARY" \
		'BEGIN { exit !(s < k + t) }' ||
		die "the agent served again only after the primary threshold: the" \
			"node's down time alone may have failed the primary over, so this" \
			"run shows nothing of the data plane restart's report"
	awk -v f="$t_fo" -v k="$t_kill" -v t="$THR_PRIMARY" -v s="$slack" \
		'BEGIN { exit !(f + s >= k + t) }' ||
		die "the failover came before the primary threshold after the kill"
	awk -v f="$t_fo" -v s="$REBOOT_SERVING_T" -v h="$DEFAULT_START_HOLD" \
		'BEGIN { exit !(f < s + h) }' ||
		die "the failover came after the start hold, counted from the agent's" \
			"start: the worker held the primary of an agent whose data plane" \
			"restarted"
	assert_eq "$(reboot_stamp_restarted "$PRIMARY_ADDR")" true \
		"the stamp of cn$REBOOT_CN's answer after the node's reset (data_plane_restarted)"
	sp_refresh
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$old_standby" \
		"the elected primary is the cntlr that was the standby (AR5)"
	# The new primary builds the pool's stack, as after any failover, and
	# host0 reads its data through the path it held to it.
	STACK_ROWS_LAST=""
	wait_until "$WAIT_BUILD" \
		"the new primary cntlr $PRIMARY_CNTLR_ID on cn$PRIMARY_CN to build the pool's stack and serve its term" \
		typed_stack_ready "$PRIMARY_CNTLR_ID"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1" optimized
	t_ana=$(ls_now)
	log "  $(ls_pause "host0's path to the new primary optimized, from the kill" "$t_kill" "$t_ana")"
	wait_dev 0 "$UUID1"
	check_sha0 "through the new primary, after the old primary's node was reset"
	wait_all_listed "$WAIT_BUILD" \
		"both cntlrs of $SP to be in its discovery records again, cn$REBOOT_CN's as the standby"
}

# --- step 4: the restarted node's agent restarts alone again ----------------
#
# The agent saved the new instance once its first complete converge after
# the reset ended (dnagent.md SH33): a restart of the agent alone now finds
# the instance it saved.
reboot_again() {
	stage 04 "the restarted node's agent restarts alone again: it saved the new instance, and reports no data plane restart"
	local role mark wmark out addr
	role=$(reboot_role "$REBOOT_CN")
	sp_refresh
	sp_read_roles
	assert_eq "$STANDBY_CN" "$REBOOT_CN" "the standby is on the restarted node"
	addr=$STANDBY_ADDR
	mark=$(cases_c_log_mark "$(ls_log "$role" agent)")
	wmark=$(reboot_worker_mark)
	ls_stop "$role" agent TERM || die "$role's agent did not end on SIGTERM"
	out=$(ls_restart "$role" agent) || die "$role's agent did not start again"
	log "  $role: the agent runs again, pid $out"
	wait_until "$((DEFAULT_START_HOLD + WAIT_REACT))" \
		"$role's agent to serve and end its startup pass" \
		reboot_started "$REBOOT_CN" "$mark"
	assert_eq "$REBOOT_SEEN" false \
		"the agent's record of its data plane at its restart after the node's reset"
	assert_eq "$(reboot_stamp_restarted "$addr")" false \
		"the stamp of cn$REBOOT_CN's answer after the agent's restart"
	local settle=$((THR_PRIMARY + 3 * DEFAULT_HC_INTERVAL + VOTE_INTERVAL))
	log "  waiting ${settle}s: thr_primary ${THR_PRIMARY}s, plus three passes" \
		"and a vote interval"
	sleep "$settle"
	assert_eq "$(reboot_reactions "$wmark" failover)" 0 \
		"failovers the worker applied after the standby's agent restarted (AR5)"
	assert_eq "$(reboot_reactions "$wmark" replace_cntlr)" 0 \
		"cntlr replacements the worker applied after the standby's agent restarted (AR7)"
	wait_all_listed "$WAIT_PROVISION" \
		"both cntlrs of $SP to be in its discovery records after the restart"
}

case_reboot() {
	CASE=reboot
	reboot_stop_start
	reboot_kill_start
	reboot_reset
	reboot_again
	case_finish
}

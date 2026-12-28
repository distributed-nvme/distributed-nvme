#!/usr/bin/env bash
#
# smoke.sh — the end-to-end suite's smoke case (e2e_integtest.md): its state,
# its steps and the functions only this case calls. Sourced, never run, by
# integtest/e2e_test.sh, after lib.sh and setup.sh; the rules of the suite,
# its constants and its state are in that driver's header, which also lists
# the parts and what each holds.

# ---------------------------------------------------------------------------
# The ending every case shares (e2e_integtest.md, The cases; E2E5)
# (the rest of this section is in integtest/e2e/setup.sh)
# ---------------------------------------------------------------------------

# --- the default log level (e2e_integtest.md, The cases, smoke) -------------
#
# Every dnv daemon runs at --log-level debug, and every record carries its
# level, so one idle window shows what the default level, info, would keep
# without a run at it (log.md R6, R9): on the primary's cn agent the records
# of a check round's messages, of a dnv_tgt read ("tgt rpc" of a read method,
# answered) and of an os read or command, and on the worker those of a
# round's messages and of an etcd read, are all at DEBUG, so at info an idle
# round logs none of them. A mutating dnv_tgt call is at Info, and an idle
# primary makes none.

# smoke_log_lines <role> <process> <from line>: the process's log after a line,
# read on the lane.
smoke_log_lines() {
	lane_sudo tail -n "+$(($3 + 1))" "$(ls_log "$1" "$2")" ||
		die "cannot read the log of $1's $2"
}

smoke_log_mark() { # <role> <process>
	local n
	n=$(lane_sudo wc -l "$(ls_log "$1" "$2")" | awk '{print $1}') ||
		die "cannot count the lines of $1's $2 log"
	case "$n" in
	'' | *[!0-9]*) die "$1's $2 log line count read '$n'" ;;
	esac
	printf '%s' "$n"
}

# levels_above_debug <lines> <regex> — "<count> <msg> <level>" for each
# record of <lines> above DEBUG whose msg matches <regex>; `fromjson?` drops
# a line torn by a write still in progress.
levels_above_debug() {
	printf '%s\n' "$1" | "$JQ" -R -r --arg re "$2" '
	    fromjson? // empty | objects
	    | select(.level != "DEBUG" and (.msg | test($re)))
	    | .msg + " " + .level + (if .method then " " + .method else "" end)' | sort | uniq -c
}

# debug_count <lines> <msg> — how many records of <lines> named <msg> are at
# DEBUG.
debug_count() {
	printf '%s\n' "$1" | "$JQ" -R -r --arg m "$2" '
	    fromjson? // empty | objects
	    | select(.level == "DEBUG" and .msg == $m) | .msg' | grep -c . || true
}

# smoke_drop_store_test <lines> — <lines> without the records of the agent's
# store test (log.md, The store test): every record whose trace id is that of
# a record naming the local store's probe file, a cn's `probe-cn-` file
# (agent.StoreKindCnProbe), by its path or an argument. The test writes that
# file and removes it with `rm -f` every common.DnStoreTestInterval whether
# the node is idle or not; both are writes, at Info by R9, and neither is a
# round message, a read or a command of a round. A window may hold the
# removal alone, which names the file too.
smoke_drop_store_test() {
	printf '%s\n' "$1" | "$JQ" -R -s -c '
	    [split("\n")[] | fromjson? // empty | objects] as $r
	    | [$r[] | select(([.path?, (.args? // [])[]?]
	                      | map(strings | test("/probe-cn-[^/]*$")) | any))
	           | .trace_id | strings] as $t
	    | $r[] | select((.trace_id // "") as $id | any($t[]; . == $id) | not)'
}

case_smoke_log_levels() {
	stage 02 "the default log level: an idle window logs no round message, read or command above debug on the primary's cn agent and the worker"
	local window=10 role cn_mark w_mark cn_all cn_lines w_lines bad bytes kept n_all n_left
	role=$(ca_cn_role "$PRIMARY_ADDR")
	cn_mark=$(smoke_log_mark "$role" agent)
	w_mark=$(smoke_log_mark cp0 worker)
	# Five check intervals of every object at the default interval
	# (common.DefaultHealthCheckInterval).
	sleep "$window"
	cn_all=$(smoke_log_lines "$role" agent "$cn_mark")
	w_lines=$(smoke_log_lines cp0 worker "$w_mark")
	cn_lines=$(smoke_drop_store_test "$cn_all")
	n_all=$(printf '%s\n' "$cn_all" | grep -c . || true)
	n_left=$(printf '%s\n' "$cn_lines" | grep -c . || true)
	log "  cn$PRIMARY_CN: $((n_all - n_left)) of $n_all records are the store test's, left out of the judged window"

	bad=$(levels_above_debug "$cn_lines" \
		'^(grpc server (recv|send)|tgt rpc|os read |os command$|os dial$)')
	[ -z "$bad" ] || die "cn$PRIMARY_CN's agent logged above debug in an idle window:"$'\n'"$bad"
	[ "$(debug_count "$cn_lines" "grpc server recv")" -gt 0 ] ||
		die "cn$PRIMARY_CN logged no round message at debug in ${window}s"
	[ "$(debug_count "$cn_lines" "tgt rpc")" -gt 0 ] ||
		die "cn$PRIMARY_CN logged no dnv_tgt read at debug in ${window}s"
	bad=$(levels_above_debug "$w_lines" \
		'^(grpc client (send|recv)|etcd (get|range|watch event))$')
	[ -z "$bad" ] || die "the worker logged above debug in an idle window:"$'\n'"$bad"
	[ "$(debug_count "$w_lines" "grpc client send")" -gt 0 ] ||
		die "the worker logged no round message at debug in ${window}s"

	# What the default level would keep of the window, logged, not asserted.
	bytes=$(printf '%s\n' "$cn_all" | wc -c)
	kept=$({ grep -vF '"level":"DEBUG"' <<< "$cn_all" || true; } | wc -c)
	log "  cn$PRIMARY_CN: ${window}s idle, $bytes bytes at debug, $kept above debug"
	bytes=$(printf '%s\n' "$w_lines" | wc -c)
	kept=$({ grep -vF '"level":"DEBUG"' <<< "$w_lines" || true; } | wc -c)
	log "  the worker: ${window}s idle, $bytes bytes at debug, $kept above debug"
}

# ---------------------------------------------------------------------------
# Case: smoke (e2e_integtest.md, The cases, smoke)
# ---------------------------------------------------------------------------
#
# "setup 1-12, then teardown … then the residue assertions." Setup has
# already run when this is called — main builds the pool before the case
# loop — so smoke adds no operation of its own. It holds the pair of
# statements the other cases each assume: the pool this run builds comes up
# whole, and deleting it gives every extent back and leaves nothing behind
# in any node's dnv_tgt (the ending's residue reads their RPC listings).
#
# Its counts are absolute: the pool is built with the quiet thresholds, so
# no reaction can fire during or after its build, and a side count other
# than GRP_CNT x LEGS or any repair means one did — a finding about the
# lane, not a shape to accommodate. It runs first, so a lane that cannot
# build the shape fails after one build.
case_smoke() {
	CASE=smoke
	stage 01 "smoke: the pool setup built is the subject; this case tears it down"
	sp_refresh
	sp_read_roles
	assert_field "$SP_JSON" '.sp_conf.sp_id' "$SP_ID" \
		"\`sp get\` still answers for the pool setup created"
	assert_field "$SP_JSON" '.slice_list | length' "$SLICE_CNT" "slices"
	assert_field "$SP_JSON" "[$CA_SIDES] | length" "$((GRP_CNT * LEGS))" \
		"sides (nothing has grown the pool, and the quiet thresholds let nothing react)"
	assert_field "$SP_JSON" '.sp_conf.repair_name_list | length' 0 \
		"repairs (the quiet thresholds mean AR8 cannot have created one)"
	assert_field "$SP_JSON" '.sp_conf.migr_name_list | length' 0 "migrations"
	assert_field "$SP_JSON" '.sp_conf.sp_level' SP_LEVEL_READWRITE "sp_level"
	check_sha0 "before the teardown"
	case_smoke_log_levels
	case_finish
}

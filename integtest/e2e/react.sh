#!/usr/bin/env bash
#
# react.sh — the end-to-end suite's react case, of the automatic reactions
# (e2e_integtest.md): its state, its steps and the functions only this case
# calls, and the lane forms of the faults and readings it shares with the
# cutoff case (the rc_ functions); the cutoff case also runs the fsync writer
# of step 13 (the react_fsync_ functions). Sourced, never run, by
# integtest/e2e_test.sh, after lib.sh, setup.sh, smoke.sh, ops.sh and
# copy.sh; the rules of the suite, its constants and its state are in that
# driver's header, which also lists the parts and what each holds.

# ---------------------------------------------------------------------------
# The lane forms of the react and cutoff cases (integtest/lanesuite.sh)
# ---------------------------------------------------------------------------
#
# Every node of the suite is a role of the lane: --cn guest v is the role
# cn<v>, its dnv_tgt the process `tgt` and its agent the process `agent`;
# --dn guest v is the role dn<v>, its one DN-role dnv_tgt the process `tgt`
# and its disk node k the agent process `agent<k>` (ls_dn_machine_start).
# The readings below come from each dnv_tgt's own RPCs (ls_rpc) and from the
# agents' logs on the lane: an agent logs every mutating call it sends its
# dnv_tgt as a `tgt rpc` record with the method and its params, which is
# what a case asserts the agent did.

# rc_cn_role and rc_dn_role print the lane role of a --cn or --dn guest.
rc_cn_role() { printf 'cn%s\n' "$1"; }
rc_dn_role() { printf 'dn%s\n' "$1"; }

# rc_proc_state prints the state letter /proc shows for process <name> of
# lane role <role>, or `gone` when it does not run.
rc_proc_state() { # <role> <name>
	local pid st
	pid=$(ls_pid "$1" "$2" 2>/dev/null) || {
		echo gone
		return 0
	}
	st=$(lane_run awk '{ print $3 }' "/proc/$pid/stat" 2>/dev/null) || st=gone
	echo "${st:-gone}"
}

# rc_log_mark prints the line count of process <name>'s log in lane role
# <role>, the mark after which rc_tgt_rpcs reads.
rc_log_mark() { # <role> <name>
	local n
	n=$(lane_sudo sh -c 'wc -l < "$1"' sh "$(ls_log "$1" "$2")") ||
		die "cannot count the lines of $1's $2 log on the lane"
	case "$n" in
	'' | *[!0-9]*) die "the line count of $1's $2 log reads '$n'" ;;
	esac
	echo "$n"
}

# rc_tgt_rpcs prints the `tgt rpc` records of agent <name> of role <role>
# after line <mark> of its log, one compact JSON object {method, params,
# error} per line, in log order: every call the agent sent its dnv_tgt, with
# its parameters (the reads too, as the suite's agents log at Debug). Given
# methods, only those. `fromjson?` drops a line torn by a write in progress.
rc_tgt_rpcs() { # <role> <name> <mark> [method…]
	local role=$1 name=$2 mark=$3 lines
	shift 3
	lines=$(lane_sudo sh -c 'tail -n +"$2" "$1" | grep -F "\"msg\":\"tgt rpc\"" || [ $? -eq 1 ]' \
		sh "$(ls_log "$role" "$name")" "$((mark + 1))") ||
		die "cannot read the tgt rpc records of $role's $name log on the lane"
	[ -n "$lines" ] || return 0
	printf '%s\n' "$lines" | "$JQ" -c -R --arg m "$*" \
		'fromjson? // empty
		 | select(($m == "") or (.method as $x | ($m | split(" ") | index($x)) != null))
		 | {method, params, error}'
}

# rc_sp_hex and rc_c_hex are the pool's and the cluster's ids as SPDK object
# names carry them (%016x, dataplane.md DP21).
rc_sp_hex() { hex16 "$SP_ID"; }
rc_c_hex() { hex16 "$CLUSTER_ID"; }

# rc_volumes_ready is true once cntlr <id>'s report holds <n> volumes, each
# with every slice's lvol row OK and, for a pool of several slices, its
# stripe row OK: the volume a namespace's gate takes as its base, which `td
# list`'s created (the slice lvols) does not cover.
rc_volumes_ready() { # <cntlr id> <n>
	local n
	ctl_try cntlr inspect --id "$1" || return 1
	n=$(jq_of "$CTL_OUT" '[(.cntlr_info.td_id_to_volume // {})[]
		| select(([(.slice_id_to_lvol // {})[] | .status] | length) > 0
		         and all((.slice_id_to_lvol // {})[]; .status == "RES_STATUS_OK")
		         and ((.stripe_info == null) or (.stripe_info.status == "RES_STATUS_OK")))]
		| length')
	[ "$n" = "$2" ]
}

# rc_term_served is true once cntlr <id> reports term_served <term>: its
# term file names the term served (after the lease wait or its skip) and its
# listener is optimized for every attached namespace (cnagent.md CN50).
rc_term_served() { # <cntlr id> <term>
	local got
	ctl_try cntlr inspect --id "$1" || return 1
	got=$(jq_of "$CTL_OUT" '.cntlr_info.term_served // "0"')
	if [ "cntlr $1 term_served $got" != "$CNTLR_FIELD_LAST" ]; then
		CNTLR_FIELD_LAST="cntlr $1 term_served $got"
		log "  $CNTLR_FIELD_LAST (want $2)"
	fi
	[ "$got" = "$2" ]
}

# rc_pool_mirrors prints, as one JSON array, the pool's mirrors on the
# dnv_tgt of role <role> (dnv_mirror_get; a mirror's name carries
# `-ca-<sp>-`, dataplane.md DP21).
rc_pool_mirrors() { # <role>
	local out
	out=$(ls_rpc "$1" dnv_mirror_get 2>/dev/null) || return 1
	printf '%s' "$out" | "$JQ" -c --arg m "-ca-$(rc_sp_hex)-" \
		'[(if type == "array" then .[] else . end) | select(.name | contains($m))]'
}

# rc_not_serving is true once no mirror of the pool on role <role>'s dnv_tgt
# serves: each is frozen, or its lease is no longer held (a deposed
# primary's mirrors freeze within a lease of its last leg contact).
rc_not_serving() { # <role>
	local m n
	m=$(rc_pool_mirrors "$1") || return 1
	n=$(printf '%s' "$m" | "$JQ" -r \
		'[.[] | select(.state != "frozen" and (.lease.held // false))] | length')
	[ "$n" = 0 ]
}

# rc_cn_pool_stack_gone is true once role <role>'s dnv_tgt holds no mirror,
# no concat and no slice store of the pool: what a standby holds after a
# deposed primary's teardown (gates with no base and the listener, nothing
# else).
rc_cn_pool_stack_gone() { # <role>
	local m l
	m=$(rc_pool_mirrors "$1") || return 1
	[ "$(printf '%s' "$m" | "$JQ" -r 'length')" = 0 ] || return 1
	l=$(ls_tgt_listing "$1" 2>/dev/null) || return 1
	[ "$(printf '%s' "$l" | "$JQ" -r --arg s "dnv-$(rc_c_hex)-$(rc_sp_hex)-" \
		--arg c "-c1-$(rc_sp_hex)-" \
		'[(.lvstores // [])[] | select(startswith($s))]
		 + [(.bdevs // [])[] | select(contains($c))] | length')" = 0 ]
}

# rc_fence_admits is true once every leg subsystem of the pool on every disk
# node machine's dnv_tgt (nqn.…:5:<c>:<sp>:<leg>) admits exactly one host,
# the host NQN of cntlr <cntlr id> at <term> (nqn.…:6:<c>:<sp>:<cntlr>:<term>,
# dataplane.md DP21): the DN fence of that term confirmed on every side the
# machines export (architecture.md, Failover, sides), read from the DNs' own
# nvmf_get_subsystems. It logs the reading when it changes, in RC_FENCE_LAST.
RC_FENCE_LAST=""
rc_fence_admits() { # <term> <cntlr id>
	local want leg v out lines="" sig bad total
	want=":6:$(rc_c_hex):$(rc_sp_hex):$(hex16 "$2"):$(hex16 "$1")"
	leg=":5:$(rc_c_hex):$(rc_sp_hex):"
	for v in "${!DN[@]}"; do
		out=$(ls_rpc "$(rc_dn_role "$v")" nvmf_get_subsystems 2>/dev/null) || return 1
		lines+=$(printf '%s' "$out" | "$JQ" -r --arg l "$leg" --arg w "$want" \
			'.[] | select(.nqn | contains($l))
			 | [(.hosts // [])[] | .nqn] as $h
			 | "\(.nqn | split(":") | last) \(if ($h | length) == 1 and ($h[0] | endswith($w))
			     then "ok" else ($h | map(split(":") | .[-2:] | join("@")) | join(",") | if . == "" then "none" else . end) end)"')$'\n'
	done
	total=$(printf '%s' "$lines" | grep -c . || true)
	bad=$(printf '%s' "$lines" | grep -v ' ok$' | grep -c . || true)
	sig="leg subsystems of $SP on the disk nodes: $total, $bad not admitting cntlr $2 at term $1 alone"
	if [ "$sig" != "$RC_FENCE_LAST" ]; then
		RC_FENCE_LAST=$sig
		log "  $sig"
	fi
	[ "${total:-0}" -ge 1 ] && [ "${bad:-1}" = 0 ]
}

# rx_side_tr prints the NVMe/TCP address and port, "<tr_addr> <tr_svc_id>",
# of the disk node agent <addr_port>, from its record (the listener its leg
# subsystems are exported on, its own port: dnagent.md DN31).
rx_side_tr() { # <dn addr_port>
	local tr
	ctl_ok dn get --addr "$1"
	tr=$(jq_of "$CTL_OUT" '.dn_conf.nvme_tr_conf | "\(.tr_addr) \(.tr_svc_id)"')
	case "$tr" in
	*' '[0-9]*) echo "$tr" ;;
	*) die "disk node $1's record names the transport '$tr'" ;;
	esac
}

# rx_dn_tag names the nft rule set that cuts disk node <addr_port>.
rx_dn_tag() { printf 'rx-%s\n' "${1//[!A-Za-z0-9]/-}"; }

# rx_dn_down takes disk node <addr_port> down on both planes, which is what a
# dead disk node looks like: its agent killed (SIGKILL, so the worker's
# rounds to it fail at once), and its NVMe/TCP listener cut from every peer
# in the suite's own nft table, as the DN's dnv_tgt, which the machine's
# other disk nodes share, keeps its leg subsystems exported. A standby holds
# no leg connection, so the cut is a cut between the primary and that disk
# node alone.
rx_dn_down() { # <dn addr_port>
	local v k tr
	v=$(dn_vm_of_addr "$1")
	k=$(dn_inst_of_addr "$1")
	case "$v:$k" in
	*none*) die "disk node $1 names no --dn guest and instance" ;;
	esac
	tr=$(rx_side_tr "$1")
	ls_kill "$(rc_dn_role "$v")" "agent$k" >/dev/null ||
		die "dn$v: the kill of agent$k ($1) failed"
	ls_nft_cut_listener "$(rx_dn_tag "$1")" "${tr% *}" "${tr#* }" >/dev/null ||
		die "dn$v: cutting agent$k's listener ${tr/ /:} failed"
	log "  disk node $1 (dn$v agent$k) down: agent killed, listener ${tr/ /:} cut"
}

# rx_dn_silence cuts disk node <addr_port>'s listener alone: the agent
# answers its rounds, the data path is gone.
rx_dn_silence() { # <dn addr_port>
	local tr
	tr=$(rx_side_tr "$1")
	ls_nft_cut_listener "$(rx_dn_tag "$1")" "${tr% *}" "${tr#* }" >/dev/null ||
		die "cutting the listener ${tr/ /:} of disk node $1 failed"
	log "  disk node $1 silent: listener ${tr/ /:} cut"
}

# rx_dn_up undoes rx_dn_down (or rx_dn_silence): the cut taken off, the agent
# started again with its last request when it does not run, and the node's
# report read back.
rx_dn_up() { # <dn addr_port>
	local v k role
	v=$(dn_vm_of_addr "$1")
	k=$(dn_inst_of_addr "$1")
	role=$(rc_dn_role "$v")
	ls_nft_undo "$(rx_dn_tag "$1")" >/dev/null ||
		die "taking the cut of disk node $1 off failed"
	if ! ls_alive "$role" "agent$k" 2>/dev/null; then
		ls_restart "$role" "agent$k" >/dev/null ||
			die "dn$v: starting agent$k ($1) again failed"
	fi
	wait_until "$WAIT_PROVISION" "disk node $1 to report its node state again" \
		rx_dn_ready "$1"
	log "  disk node $1 (dn$v agent$k) back"
}

# rx_dn_ready is true once disk node <addr_port>'s agent reports its disk,
# its store and its listener OK.
rx_dn_ready() { # <dn addr_port>
	ctl_try dn inspect --addr "$1" || return 1
	[ "$(jq_of "$CTL_OUT" '[.dn_info.disk_info.status, .dn_info.lvstore_info.status,
		.dn_info.listener_info.status] | all(. == "RES_STATUS_OK")')" = true ]
}

# rx_leg_subsys_gone is true once no disk node machine's dnv_tgt exports the
# leg subsystem of leg <leg id> (nqn.…:5:<c>:<sp>:<leg>): the side of a leg
# the pool no longer names is removed by its agent.
rx_leg_subsys_gone() { # <leg id>
	local v out n want
	want=":5:$(rc_c_hex):$(rc_sp_hex):$(hex16 "$1")"
	for v in "${!DN[@]}"; do
		out=$(ls_rpc "$(rc_dn_role "$v")" nvmf_get_subsystems 2>/dev/null) || return 1
		n=$(printf '%s' "$out" | "$JQ" -r --arg w "$want" \
			'[.[] | select(.nqn | endswith($w))] | length')
		[ "$n" = 0 ] || return 1
	done
}

# rx_cn_empty is true once role <role>'s dnv_tgt holds nothing at all
# (ls_tgt_residue: no bdev, store, subsystem or controller): a controller
# node that carries no cntlr.
rx_cn_empty() { # <role>
	ls_tgt_residue "$1" 2>/dev/null
}

# rx_grp_mirror prints the typed mirror of group <grp id> in cntlr <id>'s
# report (InspectCntlr's grp_id_to_mirror_info), {} when it has none.
rx_grp_mirror() { # <cntlr id> <grp id>
	ctl_try cntlr inspect --id "$1" || return 1
	jq_of "$CTL_OUT" ".cntlr_info.grp_id_to_mirror_info[\"$2\"] // {}"
}

# rx_grp_whole is true once group <grp id>'s mirror on cntlr <id> runs with
# every slot healthy and no fill, as many slots as the group has legs.
RX_GRP_LAST=""
rx_grp_whole() { # <cntlr id> <grp id> <legs>
	local m sig
	m=$(rx_grp_mirror "$1" "$2") || return 1
	sig=$(printf '%s' "$m" | "$JQ" -r '"\(.state // "MIRROR_STATE_NONE") slots: \([(.slot_list // [])[] | "\(.leg_id)=\(.state)\(if .fill then " fill \(.fill.done)/\(.fill.total)" else "" end)"] | join(", "))"')
	if [ "$sig" != "$RX_GRP_LAST" ]; then
		RX_GRP_LAST=$sig
		log "  group $2 on cntlr $1: $sig"
	fi
	[ "$(printf '%s' "$m" | "$JQ" -r --argjson n "$3" \
		'.state == "MIRROR_STATE_RUNNING"
		 and ((.slot_list // []) | length) == $n
		 and all((.slot_list // [])[]; .state == "MIRROR_SLOT_STATE_HEALTHY" and .fill == null)')" = true ]
}

# rx_slot_state prints the state of leg <leg id>'s slot in group <grp id>'s
# mirror on cntlr <id>, NONE when the mirror holds no slot of it.
rx_slot_state() { # <cntlr id> <grp id> <leg id>
	local m
	m=$(rx_grp_mirror "$1" "$2") || return 1
	printf '%s' "$m" | "$JQ" -r --arg l "$3" \
		'[(.slot_list // [])[] | select(.leg_id == $l) | .state] | first // "NONE"'
}

# rx_slot_is is the polling form of rx_slot_state, against one or more
# states separated by |.
rx_slot_is() { # <cntlr id> <grp id> <leg id> <state|state…>
	local st
	st=$(rx_slot_state "$1" "$2" "$3") || return 1
	if [ "leg $3 slot $st" != "$RX_GRP_LAST" ]; then
		RX_GRP_LAST="leg $3 slot $st"
		log "  group $2 on cntlr $1: $RX_GRP_LAST"
	fi
	case "|$4|" in
	*"|$st|"*) return 0 ;;
	esac
	return 1
}

# rx_store_read fills RX_STORE_STATUS, RX_STORE_USED and RX_STORE_TOTAL from
# slice <slice id>'s store on cntlr <id>: its row's status and its typed
# fields, data clusters in use (total less free) and in all, the numbers
# AR6 compares (dnv-worker.md AR6). Fatal on a read it cannot make.
RX_STORE_STATUS=""
RX_STORE_USED=0
RX_STORE_TOTAL=0
rx_store_read() { # <cntlr id> <slice id>
	ctl_ok cntlr inspect --id "$1"
	rx_store_parse "$1" "$2" ||
		die "cntlr $1 slice $2: the store's typed fields read" \
			"'$RX_STORE_USED/$RX_STORE_TOTAL' (status $RX_STORE_STATUS)"
	log "  slice $2's store on cntlr $1: $RX_STORE_STATUS," \
		"$RX_STORE_USED of $RX_STORE_TOTAL data clusters in use"
}

# rx_store_parse reads the same out of the InspectCntlr reply in $CTL_OUT;
# false when the fields are not numbers.
rx_store_parse() { # <cntlr id> <slice id>
	local free
	RX_STORE_STATUS=$(jq_of "$CTL_OUT" \
		".cntlr_info.slice_id_to_store[\"$2\"].status // \"absent\"")
	RX_STORE_TOTAL=$(jq_of "$CTL_OUT" \
		".cntlr_info.slice_id_to_store_info[\"$2\"].total_data_clusters // \"\"")
	free=$(jq_of "$CTL_OUT" \
		".cntlr_info.slice_id_to_store_info[\"$2\"].free_clusters // \"\"")
	case "$RX_STORE_TOTAL$free" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$RX_STORE_TOTAL" -gt 0 ] || return 1
	RX_STORE_USED=$((RX_STORE_TOTAL - free))
}

# rx_rpcs_name_leg is true when the records <recs> (rc_tgt_rpcs) hold a
# mirror call that puts leg <leg id>'s controller bdev into a mirror: an add
# or a replace with wipe (the leg step, cnagent.md CN43), naming the bdev
# dnv-<c>-<cn>-c9-<sp>-<leg>n1.
rx_rpcs_name_leg() { # <recs> <leg id>
	local b n
	b="-c9-$(rc_sp_hex)-$(hex16 "$2")n1"
	n=$(printf '%s\n' "$1" | "$JQ" -s -r --arg b "$b" \
		'[.[] | select((.method == "dnv_mirror_add_leg" and (.params.bdev // "" | endswith($b)))
		              or (.method == "dnv_mirror_replace_leg" and (.params.new // "" | endswith($b))))
		      | select(.params.wipe == true and .error == null)] | length')
	[ "${n:-0}" -ge 1 ]
}

assert_between() {
	{ [ "$1" -ge "$2" ] && [ "$1" -le "$3" ]; } ||
		die "$4: got $1, want $2..$3"
}

# ---------------------------------------------------------------------------
# Polling (wait_until (dnvctl_test.sh))
# (the rest of this section is in integtest/e2e/lib.sh)
# ---------------------------------------------------------------------------

# poll_for is wait_until for a measuring step: it answers whether <cmd…> came
# true within <secs> and dies on nothing, as the outcome is what the step
# records.
poll_for() { # <secs> <cmd…>
	local deadline=$((SECONDS + $1)) saved=$QUIET
	shift
	QUIET=1
	while :; do
		if "$@"; then
			QUIET=$saved
			return 0
		fi
		if [ "$SECONDS" -ge "$deadline" ]; then
			QUIET=$saved
			return 1
		fi
		sleep 0.5
	done
}

# ---------------------------------------------------------------------------
# The write cache a path reads (e2e_integtest.md, The cases, react)
# (the rest of this section is in integtest/e2e/lib.sh)
# ---------------------------------------------------------------------------

# host_wcache_ok: host <h>'s path to <traddr> for the namespace <uuid> reads
# the write cache its target reports now.
host_wcache_ok() { # <h> <nqn> <traddr> <uuid>
	local ctrl
	ctrl=$(host_ctrl "$1" "$2" "$3")
	WCACHE_LAST="$ctrl: $(wcache_of ssh_host_ok "$1" "$ctrl" "$4")"
	case "$WCACHE_LAST" in
	*": write back/write back" | *": write through/write through") return 0 ;;
	esac
	return 1
}

# ---------------------------------------------------------------------------
# Discovery through the cdc (setup step 10; E2E10)
# (the rest of this section is in integtest/e2e/lib.sh)
# ---------------------------------------------------------------------------

# host_disc_is_listed is host_disc_is with its expectation rebuilt on EVERY
# poll, from a fresh `sp get` and the listing rule over that reply, sorted as
# disc_records sorts. It is for the one wait whose cntlr set can still change
# under it: react's reconnect after its failover, which AR7's replacement may
# join at any poll, where an expectation built once would go stale for good.
host_disc_is_listed() { # <h> <subsystem nqn>
	if ! ctl_try sp get; then
		return 1
	fi
	DISC_WANT=$(jq_of "$CTL_OUT" \
		"[.sp_conf.cntlr_id_list, .cntlr_list] | transpose
		 | map(select((.[1].disabled | not)
		              and (.[1].primary or .[1].err_epoch == \"0\"))
		       | \"$2|\(.[1].nvme_tr_conf.tr_addr)|\(.[1].nvme_tr_conf.tr_svc_id)\")
		 | sort | .[]")
	host_disc_is "$1"
}

# ---------------------------------------------------------------------------
# Case: react — the four automatic reactions, AR5 to AR8, a forced start
# (AR13), a group whose last healthy leg dies in the middle of a repair's
# copy, an operator's take-over of a group's repair from the worker
# (architecture.md, Repairs), a leg replace whose copy loses a disk node
# (AR8), the loss of the primary's machine, twice, under host writes, and
# measured cuts of a whole group (e2e_integtest.md, The cases, react)
# ---------------------------------------------------------------------------
#
# The worker's reactions, each triggered by a real fault and each asserted from
# the record the reaction actually writes. One pass per SP per cntlr_interval
# (health_check_conf.cntlr_interval, which every cluster of this suite stores
# as common.DefaultHealthCheckInterval) and AT MOST ONE ACTION PER PASS
# (the header comment of worker/reaction.go), so every wait below is
# "threshold + a few passes" and never a sleep; every bound is an
# "eventually" bound, and the measured pauses are logged (pause_s).
#
# ===========================================================================
# WHAT EACH REACTION NEEDS TO BE TRIGGERED AT ALL
# ===========================================================================
#
#  AR6 (auto-grow). tryGrow reads the PRIMARY's typed store fields of each
#  slice: data clusters in use (total less free) at or above
#  low_water_mark_pct of the store's data clusters appends a data group, up
#  to max_data_groups, unless the slice's data groups already hold what the
#  pool's volumes can use in it (the covered rule; dnv-worker.md AR6). So the
#  case computes how many 1 MiB chunks it has to write from the store's own
#  used and total counts: enough to run 4 clusters past the store's end, so
#  that the writer outruns the grow, and the writes past the end wait in the
#  namespace's gate (its hold on no-space) until the grow lands.
#
#  AR5 (primary failover). tryFailover fires once the primary's err_epoch is
#  primary_unhealthy seconds old, and only once this worker has itself judged
#  the primary unhealthy on two of its rounds in a row (dnv-worker.md AR10),
#  which a killed or stopped agent's missed rounds give it. A killed agent
#  leaves its node's dnv_tgt serving: what stops the old primary's IO is the
#  fence the failover sends the disk nodes (every leg subsystem then admits
#  the new primary's host of the new term alone) and the mirror's lease,
#  which runs out within a lease of the last leg contact and freezes every
#  mirror of the pool there (architecture.md, Failover; dataplane.md DP23).
#
#  AR7 (cntlr replacement). replaceTarget takes a cntlr unhealthy for
#  cntlr_unhealthy that is not the primary, or is the primary of an SP with no
#  failover candidate. With a healthy standby present, AR7 refuses to touch
#  the primary until AR5 has moved the role away, so this case asserts AR5 by
#  THE PRIMARY FLAG MOVING and only then AR7, which removes the old id from
#  cntlr_id_list and puts its replacement on the CN that carried none (the
#  third CN of the lane's topology).
#
#  AR8 (leg repair). Both of its triggers need the leg's health epoch, which
#  comes from the PRIMARY's mirror: a leg the mirror fails (its IO past the
#  leg deadline, or no contact within a lease). A disk node's agent killed
#  alone is not enough: the node's dnv_tgt, which the machine's other disk
#  nodes share, keeps the leg subsystem exported and the mirror's IO keeps
#  succeeding. So the case kills the agent AND cuts that disk node's own
#  NVMe/TCP listener in the suite's nft table (rx_dn_down), which is what a
#  dead disk node looks like from both planes.
#
# ===========================================================================
# THIS CASE'S OWN BUILD MAY HAVE REACTED BEFORE THE CASE STARTS
# ===========================================================================
# react is the one case whose sp carries the REACTING threshold set
# (e2e_integtest.md, Topology and parameters, Event thresholds). A build
# under this set can record a failover, or a repair of the worker's, inside
# setup. So every assertion below is written against a SNAPSHOT of the shape
# the case actually starts from (react_snapshot, and the per-step `before`
# readings each step takes for itself), never against a count that assumes a
# pristine build.
# ---------------------------------------------------------------------------

# --- the objects this case creates ------------------------------------------
#
# a0 is the name for the AR6 target and is a bare jq identifier like every
# other td name here (`td list` is keyed by td_name).
TD_REACT=a0
REACT_TD_ID=""
REACT_TD_SIZE=""

# The namespace that carries it: ns idx 2 of $SS0, with an id of its own.
REACT_NS2_ID=""

# host0's two reference patterns: REACT_PAT, one MiB written at every strided
# offset of the AR6 trigger; REACT_PAT2, $BASELINE_MIB MiB, the fresh write AR5
# makes through the NEW primary.
REACT_PAT=""
REACT_PAT_SHA=""
REACT_PAT2=""
REACT_PAT2_SHA=""

# --- what the steps hand each other -----------------------------------------

# The AR6 target: slice 0, its id, and the numbers the trigger is computed from.
REACT_SLICE0_ID=""
REACT_LWM=""
REACT_CHUNKS=0
REACT_STRIDE_MIB=0

# AR5: the primary as it was BEFORE the kill.
REACT_OLD_PRIMARY_ID=""
REACT_OLD_PRIMARY_ADDR=""
REACT_OLD_PRIMARY_TRADDR=""
REACT_OLD_PRIMARY_TRSVCID=""
REACT_OLD_PRIMARY_SLOT=""
REACT_OLD_PRIMARY_CN=-1
REACT_OLD_STANDBY_ID=""
# The CN(s) that carried no cntlr when the kill happened, where AR7's
# replacement must land, as a ,-delimited string with leading and trailing
# commas.
REACT_IDLE_CN=-1
REACT_IDLE_ADDRS=""
# The cntlr AR5 elected in step 3, and its term (its primary_revision).
REACT_NEW_PRIMARY_ID=""
REACT_TERM=""

# AR7: the cntlr that replaced the dead one.
REACT_REPL_POS=-1
REACT_REPL_ID=""
REACT_REPL_ADDR=""
REACT_REPL_TRADDR=""

# Step 2b's restarted agent: its CN and the agent log's line count before.
REACT_RESTART_CN=-1
REACT_RESTART_MARK=0
REACT_RESTART_MS=""

# Steps 12 and 13, the loss of a machine: the --cn guest whose whole role is
# killed at once.
REACT_PL_CN=-1

# The writers' volumes of steps 12 and 13 (and of the cutoff case's stage
# 11, which takes the fsync writer's): a thin device and a namespace of $SS0
# each, at an index of 1 to common.MaxNsCntPerSs (architecture.md,
# Subsystems, namespaces: CreateNamespace).
TD_SWRITE=s0
SWRITE_IDX=4
UUID_SWRITE=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c06
TD_FSYNC=s1
FSYNC_IDX=3
UUID_FSYNC=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c07
FSYNC_TD_ID=""
FSYNC_NS_ID=""
# Step 13's writer, suite choices: FSYNC_JOBS jobs of FSYNC_WRITES writes
# each at FSYNC_IOPS a job, every write in a store cluster of its own, and the
# kill only once every job has completed FSYNC_PRE writes, so that each job
# has writes on both sides of it. The judge sorts the writes by the span the
# kill falls in (the lane clock read before the kill and the kill's own
# instant, host0's clock too, as host0 is the lane), and a job between two
# writes at the kill meets it in its next one, which waits longer than
# FSYNC_STALL_MS, as the failover takes seconds; the group cut, which has no
# such span, takes its job's first wait over FSYNC_STALL_MS for the cut. A
# run of the react case alone may set FSYNC_WRITER, fsync for each write
# followed by an fsync or dsync for each write sent with O_DSYNC and no fsync
# (--fsync-writer).
FSYNC_JOBS=4
FSYNC_WRITES=8
FSYNC_IOPS=2
FSYNC_PRE=2
FSYNC_STALL_MS=2000
FSYNC_WRITER=fsync
FSYNC_STRIDE=0
FSYNC_OUT=""
# The judge's verdict line (react_fsync_judge: its writes, classes and
# longest wait), which the cutoff case's cut from the disk nodes, a run of
# this writer at a rate of its own, reads further.
FSYNC_JUDGE=""
# The lane-clock span of the kill (react_fsync_start, react_power_loss).
FSYNC_SPAN_LO=""
FSYNC_SPAN_HI=""

# AR8: the leg this case kills, the repair the worker creates for it and the
# new leg that repair puts in its place; REACT_REP_MARK is the worker log's
# line count before the kill.
REACT_GRP_ID=""
REACT_LEG_ID=""
REACT_LEG_POS=-1
REACT_SIDE_ID=""
REACT_SIDE_ADDR=""
REACT_REP_NAME=""
REACT_REP_MARK=0
REACT_NEW_LEG=""
REACT_NEW_SIDE=""
REACT_NEW_ADDR=""

# Step 6: the group's legs before the kills, a jq array literal, and the
# worker log's line count then; the driver-clock instant the watch past the
# thresholds ends. No step sets REACT_DEAD_ADDRS: step 6 keeps the two disk
# nodes it kills in locals.
REACT_DEAD_LEGS=""
REACT_DEAD_MARK=0
REACT_DEAD_UNTIL=0
REACT_DEAD_ADDRS=""
# How many worker passes step 6 keeps watching its group past the
# thresholds, and step 9 its group past the worker's first hold record: each
# pass is one more chance for AR8 to create a repair it must not. A count of
# this suite's choosing.
REACT_DEAD_PASSES=3

# The forced start of step 7: the leg that holds the group's data through
# the step's faults (A) and the leg whose disk node dies (B), and their disk
# nodes. No step sets or reads REACT_FS_NEW.
REACT_FS_DATA=""
REACT_FS_DATA_ADDR=""
REACT_FS_BAD=""
REACT_FS_BAD_ADDR=""
REACT_FS_NEW=""
# The forced start's mark: its revision, and the primary's agent log line
# count right before the call.
REACT_FS_MARK_REV=""
REACT_FS_CN_MARK=0

# The react case's pool's fill rate (sp create --fill-rate-mib-s: setup.sh's
# sp_shape), the cap of every fill of its mirrors, which the controller node
# holds across every converge: a few regions a second, so that a copy of a
# group's data lasts long enough for a fault to meet it in flight (react 07b
# and 10, rx_fill_in_flight).
REACT_FILL_RATE=2

# The addr_ports react_steer disabled and the free disk nodes it left (its
# header).
REACT_STEERED=""
REACT_STEER_OUT=""
REACT_STEER_FREE=""

# Step 9's take-over: the operator's repair, a bare word like copy's, outside
# the reserved prefix (architecture.md, Common validation); the tags of the
# cuts (ls_nft_cut_listener) of the listeners that hold the worker's repair
# at CREATED; the worker log mark after which the step counts the worker's
# holds.
REACT_OIC_REP=o0
REACT_OIC_HELD=""
REACT_OIC_MARK=0
REACT_OIC_UNTIL=0
REACT_OIC_LEGS=""

# Step 10's leg replace: the migration's name, the leg it moves and its new
# leg, and the disk node that goes silent.
REACT_MC_MIGR=m0
REACT_MC_LEG=""
REACT_MC_NEW=""
REACT_MC_SILENT=""

# Step 14's cuts: the scratch thin device and namespace its loop writes, the
# loop's range, and the durations; 1 s and 3 s are asserted (a cut shorter
# than the leg deadline fails no leg; a cut shorter than the lease fails the
# pool over at most once, as TCP's retransmission backoff can carry it past
# the lease), the others are measured. Each cut's writer to new blocks, a
# suite choice: one job of GCUT_WRITES writes at GCUT_IOPS a second, every
# write in a store cluster no write mapped before, behind the loop's range in
# a region of the cut's own, with no fsync.
TD_GCUT=g0
GCUT_TD_ID=""
GCUT_NS_ID=""
GCUT_RANGE_MIB=1
GCUT_SECS="1 3 8 20 60"
GCUT_WRITES=8
GCUT_IOPS=1
GCUT_PAT=""
GCUT_PAT_SHA=""

# The last readings of the polls, logged when they change.
REACT_CHUNK_LAST=""
REACT_POOL_LAST=""
REACT_ROLE_LAST=""
REACT_REP_LAST=""
REACT_NO_REP_LAST=""
REACT_NO_REP_UNTIL=0
# The readings react_new_primary_ready (lib.sh) logs, and those of
# react_mc_path_is (lib.sh), which no step calls.
REACT_SETTLE_LAST=""
REACT_MC_LAST=""

# --- the shape this case starts from (see the header) -----------------------
REACT_BASE_REPAIR_TOTAL=0
REACT_BASE_GRP_TOTAL=0
REACT_BASE_LEG_TOTAL=0
REACT_BASE_PRIMARY_ID=""
REACT_BASE_SLICE0_DATA=0
REACT_GRP1=""

# The longest AR6 trigger write, in 1 MiB chunks, bounding the write's length
# and its watchdog.
REACT_MAX_CHUNKS=128

# --- host IO of the AR6 trigger and the read-backs ----------------------------

# react_chunk_write runs under ssh_host_watched, for host_write_range's reason,
# on a budget of WAIT_HOST plus a second per chunk: every chunk is its own
# fsync'd write, and there may be up to REACT_MAX_CHUNKS of them.
react_chunk_write() { # <h> <src> <dst> <cnt> <strideMiB> <startMiB>
	local h=$1 src=$2 dst=$3 cnt=$4 stride=$5 start=$6 cmd
	cmd="for ((k = 0; k < $cnt; k++)); do"
	cmd="$cmd dd if=$src of=$dst bs=1M count=1"
	cmd="$cmd seek=\$(($start + k * $stride))"
	cmd="$cmd conv=fsync status=none || exit 1;"
	cmd="$cmd done; sync"
	ssh_host_watched "$h" "$cmd" "$((WAIT_HOST + cnt))" ||
		die "host$h: writing $cnt x 1 MiB to $dst at ${start}+k*${stride} MiB failed"
}

# react_chunk_sha digests the CONCATENATION of the same chunks. A stride of 0
# reads the first MiB <cnt> times, which is how the reference digest of "one
# pattern written at <cnt> offsets" is computed from the pattern file itself.
#
# A dd that fails inside the loop leaves the pipeline's digest short, so the
# comparison fails; it cannot report success on a partial read. It runs under
# host_sha_range's watchdog, for host_sha_range's reason.
react_chunk_sha() { # <h> <path> <cnt> <strideMiB> <startMiB>
	local h=$1 path=$2 cnt=$3 stride=$4 start=$5 cmd
	cmd="for ((k = 0; k < $cnt; k++)); do"
	cmd="$cmd dd if=$path bs=1M count=1"
	cmd="$cmd skip=\$(($start + k * $stride)) status=none;"
	cmd="$cmd done | sha256sum | cut -d' ' -f1"
	ssh_host_watched "$h" "$cmd"
}

# The predicate + bounded wait, because every data check in this suite is a WAIT:
# a mutator returns as soon as the gateway has written etcd, and an automatic
# reaction is observed even later. An abandoned read is a die, as in
# host_sha_is.
react_chunks_are() { # <h> <path> <cnt> <strideMiB> <startMiB> <want>
	local rc=0
	host_drop_caches "$1" >/dev/null || rc=$?
	host_watch_verdict "$rc" "$1" "the cache drop before reading $2" ||
		return 1
	REACT_CHUNK_LAST=$(react_chunk_sha "$1" "$2" "$3" "$4" "$5") || rc=$?
	host_watch_verdict "$rc" "$1" \
		"the read of $3 x 1 MiB of $2 at ${5}+k*${4} MiB" || return 1
	[ "$REACT_CHUNK_LAST" = "$6" ]
}

react_wait_chunks() { # <h> <path> <cnt> <stride> <start> <want> <secs> <label>
	REACT_CHUNK_LAST=""
	wait_until "$7" "$8" react_chunks_are "$1" "$2" "$3" "$4" "$5" "$6"
	log "  host$1: $3 x 1 MiB from ${5} MiB of $2, stride $4 MiB," \
		"digest $REACT_CHUNK_LAST"
}

# worker_grp_reaction_cnt counts the worker's records after line <mark>
# (worker_log_mark) whose msg is <msg>, `reaction applied` or `reaction
# skipped` (dnv-worker.md, Log records), whose kind or reason, as <field>
# names, reads <value>, and whose grp_id is <grp id>; given a <leg id>, whose
# leg_id is that one too. AR8's records name their target by grp_id and leg_id
# as bare numbers, the fields the worker's code gives them (dnv-worker.md,
# Log records). The guest keeps the
# lines after the mark that carry the msg as a fixed string, with awk, whose
# status tells an unreadable log from an empty answer, and the driver parses
# what is left, as worker_demotion_unsynced_cnt does; `fromjson?` drops a
# line torn by a write still in progress. Fatal on a log it cannot read, as
# worker_failover_cnt is. A msg or a value holding a quote or a backslash is
# refused, as worker_msg_cnt refuses one: the log escapes them, and the
# quoting below could not carry them.
worker_grp_reaction_cnt() { # <mark> <msg> <kind|reason> <value> <grp id> [<leg id>]
	local lines n sel
	case "$2$4" in
	*[\'\"\\]*) die "worker_grp_reaction_cnt cannot match '$2' with '$4'" ;;
	esac
	case "$3" in
	kind | reason) ;;
	*) die "worker_grp_reaction_cnt matches a kind or a reason, not '$3'" ;;
	esac
	case "$1:$5:${6:-0}" in
	*[!0-9:]* | :* | *::*)
		die "worker_grp_reaction_cnt takes decimal numbers, not" \
			"mark '$1', grp '$5', leg '${6:-}'"
		;;
	esac
	lines=$(ssh_cp "awk -v m=$1 -v p='\"msg\":\"$2\"' 'NR > m && index(\$0, p)' \
		$(worker_log)") ||
		die "cannot read the '$2' records in $(worker_log) on $CP_IP"
	if [ -z "$lines" ]; then
		echo 0
		return 0
	fi
	sel=".$3 == \"$4\" and .grp_id == $5"
	[ -z "${6:-}" ] || sel="$sel and .leg_id == $6"
	n=$(printf '%s\n' "$lines" | "$JQ" -R -r \
		"fromjson? // empty | select($sel) | .grp_id" | grep -c . || true)
	echo "${n:-0}"
}

# worker_grp_records prints the worker's records after line <mark>
# (worker_log_mark) whose msg is <msg> and whose grp_id is <grp id>, one
# compact JSON object per line in log order, for a record that carries no
# kind or reason to count by, as `forced start cleared` does not, and for a
# caller that reads an attribute of the record, as the refusal text a
# `repair stage skipped` record carries (dnv-worker.md, Log records); no
# step calls it. It reads the log as worker_grp_reaction_cnt does and
# refuses what that one refuses.
worker_grp_records() { # <mark> <msg> <grp id>
	local lines
	case "$2" in
	'' | *[\'\"\\]*) die "worker_grp_records cannot match the msg '$2'" ;;
	esac
	case "$1:$3" in
	*[!0-9:]* | :* | *:)
		die "worker_grp_records takes decimal numbers, not mark '$1'," \
			"grp '$3'"
		;;
	esac
	lines=$(ssh_cp "awk -v m=$1 -v p='\"msg\":\"$2\"' 'NR > m && index(\$0, p)' \
		$(worker_log)") ||
		die "cannot read the '$2' records in $(worker_log) on $CP_IP"
	[ -n "$lines" ] || return 0
	printf '%s\n' "$lines" | "$JQ" -R -c --argjson g "$3" \
		'fromjson? // empty | select(.grp_id == $g)' ||
		die "worker_grp_records: jq failed on the '$2' records of" \
			"$(worker_log)"
}

# react_cntlr_replaced is AR7's: the dead cntlr's id is gone from
# cntlr_id_list (ReplaceCntlr (model/ops.go) deletes the old key and appends
# a NEW id) and the SP still holds its full cntlr count, the
# swap being one STM.
react_cntlr_replaced() { # <old cntlr id>
	local gone n
	if ! ctl_try sp get; then
		return 1
	fi
	gone=$(jq_of "$CTL_OUT" \
		"[.sp_conf.cntlr_id_list[] | select(. == \"$1\")] | length")
	n=$(jq_of "$CTL_OUT" '.cntlr_list | length')
	case "$gone$n" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$gone" = 0 ] && [ "$n" = "$CNTLR_CNT" ]
}

# react_cn_has_no_cntlr reads the NODE record, not the sp:
# releaseCn (model/ops.go) takes the (sp_id, cntlr_id) pointer out of the CN's
# cntlr_ptr_list and gives the footprint back, so an empty list is the CN's own
# answer that it no longer hosts a controller of any sp.
react_cn_has_no_cntlr() { # <cn addr_port>
	local n
	if ! ctl_try cn get --addr "$1"; then
		return 1
	fi
	n=$(jq_of "$CTL_OUT" '.cn_conf.cntlr_ptr_list | length')
	case "$n" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$n" = 0 ]
}

# worker_rep_started prints the rep_name of every repair of group <grp id>
# the worker moved to STARTED after line <mark> of its log (worker_log_mark),
# one line per record, in log order, so a caller counts records and not
# names: its `repair stage moved` records with stage REP_STAGE_STARTED
# (dnv-worker.md AR11, Log records), which name the repair by rep_name,
# rep_id and grp_id, the ids as bare numbers. The guest keeps
# the lines after the mark that carry the msg as a fixed string, with awk,
# whose status tells an unreadable log from an empty answer, and the driver
# parses what is left; `fromjson?` drops a line torn by a write still in
# progress. Fatal on a log it cannot read, as worker_failover_cnt is.
worker_rep_started() { # <mark> <grp id>
	local lines
	case "$1:$2" in
	*[!0-9:]* | :* | *:)
		die "worker_rep_started takes decimal numbers, not mark '$1'," \
			"grp '$2'"
		;;
	esac
	lines=$(ssh_cp "awk -v m=$1 -v p='\"msg\":\"repair stage moved\"' \
		'NR > m && index(\$0, p)' $(worker_log)") ||
		die "cannot read the 'repair stage moved' records in" \
			"$(worker_log) on $CP_IP"
	[ -n "$lines" ] || return 0
	printf '%s\n' "$lines" | "$JQ" -R -s -r --argjson g "$2" '
		split("\n")[] | fromjson? // empty
		| select(.stage == "REP_STAGE_STARTED" and .grp_id == $g)
		| .rep_name' ||
		die "worker_rep_started: jq failed on the 'repair stage moved'" \
			"records of $(worker_log)"
}

# react_rep_name_ok dies unless <rep name> is a name the worker gives a
# repair of slice 0's first data group: common.RepNameReservedPrefix, then
# the pool id and the group id, each as hex16 renders it and each followed by
# an underscore, as common.WorkerRepName writes them (architecture.md, Common
# validation). The time of the create, which WorkerRepName writes last, is
# logged and never asserted.
react_rep_name_ok() { # <rep name>
	local want
	want="__internal__$(hex16 "$SP_ID")_$(hex16 "$REACT_GRP_ID")_"
	case "$1" in
	"$want"*) ;;
	*)
		die "the repair of group $REACT_GRP_ID is named '$1', which does" \
			"not start with '$want': the worker names its repairs with the" \
			"reserved prefix, the pool id and the group id (architecture.md," \
			"Common validation)"
		;;
	esac
	log "  the worker's repair of group $REACT_GRP_ID is $1, made at" \
		"${1#"$want"} (hex unix seconds, not asserted)"
}

# react_wait_no_repair is the first act of react steps 5 to 10, ahead of
# their readings and of their pick of legs: it waits until the pool holds no
# repair at all, sp_conf.repair_name_list empty in `sp get`, logs every
# repair it sees meanwhile, and dies naming the ones still there after
# $WAIT_PROVISION. Two things need it. `sp get` leaves out the side of a
# repair's new leg, which the primary attaches and whose record is the
# repair's until its finish, so the disk-node rule (react_leg_alone) cannot
# see whether such a leg sits on a disk node the step kills. And step 6's
# watch dies on any repair of its group and on any move of the group's leg
# list, which a repair's finish makes. This case's build may leave a
# repair of the worker's open (see the section header), and this wait lets
# it end.
react_wait_no_repair() {
	REACT_NO_REP_LAST=""
	REACT_NO_REP_UNTIL=$((SECONDS + WAIT_PROVISION))
	wait_until "$((WAIT_PROVISION + WAIT_SHORT))" \
		"$SP to hold no repair (sp_conf.repair_name_list empty)" \
		react_no_repair
}

# react_no_repair is react_wait_no_repair's predicate: true once `sp get`
# lists no repair of the pool. The repairs it reads are logged as they
# change; past REACT_NO_REP_UNTIL it dies naming them.
react_no_repair() {
	local names
	if ! ctl_try sp get; then
		return 1
	fi
	names=$(jq_of "$CTL_OUT" '(.sp_conf.repair_name_list // []) | join(",")')
	if [ "$names" != "$REACT_NO_REP_LAST" ]; then
		if [ -n "$names" ]; then
			log "  $SP holds repair(s) $names; the step waits until it holds none"
		elif [ -n "$REACT_NO_REP_LAST" ]; then
			log "  $SP holds no repair any more"
		fi
		REACT_NO_REP_LAST=$names
	fi
	[ -n "$names" ] || return 0
	[ "$SECONDS" -lt "$REACT_NO_REP_UNTIL" ] ||
		die "$SP still holds repair(s) $names after ${WAIT_PROVISION}s." \
			"The step's disk-node rule (react_leg_alone) cannot see a" \
			"repair's new leg, which \`sp get\` leaves out, and a repair's" \
			"stage moves and finish bump the revision step 6 holds"
	return 1
}

# react_steer disables every enabled disk node whose record holds a side, a
# repair's or a migration's new side included, so that the fresh leg the
# worker's next repair (or the operator's next migration) takes lands on a
# disk node that carries no other side, as a later death of that leg's disk
# node needs (react_leg_alone), and as step 9's cut needs, which cuts the
# listener of every disk node the fresh leg can land on and must cut none
# that carries a side. react_unsteer follows once the step's leg exists.
# A disabled disk node only leaves allocation, and its sides keep serving
# (architecture.md, Disk nodes, UpdateDiskNodeDisabled). It adds to
# REACT_STEERED, so a second call before react_unsteer takes in the disk node
# of the side the first repair took, and leaves alone a disk node someone
# else disabled. It dies when no enabled disk node without a side is left,
# and sets REACT_STEER_OUT to the count of those on a machine outside <group
# vms>, a comma list of the group's machines. It sets REACT_STEER_FREE to the
# NVMe/TCP address and port, <tr_addr>:<tr_svc_id>, of every enabled disk
# node it left without a side, from its record's nvme_tr_conf: the listener
# a controller node connects to for a side there.
react_steer() { # <group vms>
	local v k a n trp free=0 out=0
	REACT_STEER_FREE=""
	for ((v = 0; v < DN_VM_CNT; v++)); do
		for ((k = 0; k < DNS_PER_VM; k++)); do
			a=$(dn_addr "$v" "$k")
			ctl_ok dn get --addr "$a"
			[ "$(jq_of "$CTL_OUT" '.dn_conf.disabled')" != true ] || continue
			n=$(jq_of "$CTL_OUT" '.dn_conf.side_ptr_list | length')
			if [ "$n" = 0 ]; then
				free=$((free + 1))
				trp=$(jq_of "$CTL_OUT" \
					'.dn_conf.nvme_tr_conf | "\(.tr_addr):\(.tr_svc_id)"')
				REACT_STEER_FREE="$REACT_STEER_FREE${REACT_STEER_FREE:+,}$trp"
				case ",$1," in
				*",${a%:*},"*) ;;
				*) out=$((out + 1)) ;;
				esac
				continue
			fi
			ctl_ok dn set-disabled --addr "$a" --disabled
			REACT_STEERED="$REACT_STEERED $a"
		done
	done
	[ "$free" -gt 0 ] ||
		die "every enabled disk node holds a side, so the worker's repair" \
			"would put its fresh leg, or a migration its destination, beside" \
			"another side"
	REACT_STEER_OUT=$out
	log "  disabled the disk nodes that hold a side:$REACT_STEERED;" \
		"$free enabled disk node(s) hold none, $out of them on a guest" \
		"outside the group's ($1)"
}

# react_unsteer enables again the disk nodes react_steer disabled.
react_unsteer() {
	local a
	for a in $REACT_STEERED; do
		ctl_ok dn set-disabled --addr "$a" --disabled=false
	done
	REACT_STEERED=""
}

# --- step 2: its waits fail fast when the primary role moves --------------
#
# react_grow_roles_hold is the check the three grow waits of stage 02 run
# first, on every poll: AR6's append (rx_grow_progress), the new sides'
# provisioning (sp_sides_provisioned) and the grown store (rx_store_grew).
# The read-back waits on host0 after them are not guarded. The stage reads the
# primary ONCE, at its start: rx_store_grew waits on that controller's store,
# and rx_grow_progress reads its store row for the progress it logs. A
# failover in the middle of the grow would leave the store wait watching a
# controller that is being demoted: a standby holds no store at all.
#
# AND IT DIES RATHER THAN FOLLOWING THE ROLE, where setup's waits follow it. A
# failover of a healthy primary during a grow is itself a fault this stage
# exposes: should the primary's report of the unbuilt group outlast the set's
# primary_unhealthy, AR5 fails the settled primary over, and following the
# new primary would turn that into a silent pass. So the roles are re-read
# the way primary_stack_ready reads them, and a move stops the run at once,
# naming both controllers and the worker's own record of the failover. A
# reply with no primary, with two, or with unequal lists is polled through.
REACT_GROW_PRIMARY=""

react_grow_roles_hold() {
	local n ids prim
	if ! ctl_try sp get; then
		return 1
	fi
	n=$(jq_of "$CTL_OUT" '.cntlr_list | length')
	ids=$(jq_of "$CTL_OUT" '.sp_conf.cntlr_id_list | length')
	case "$n$ids" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$n" = "$ids" ] || return 1
	prim=$(jq_of "$CTL_OUT" \
		'[.sp_conf.cntlr_id_list, [.cntlr_list[].primary]]
		 | transpose | map(select(.[1] == true) | .[0]) | join(",")')
	case "$prim" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$prim" = "$REACT_GROW_PRIMARY" ] && return 0
	log "!!! the primary role MOVED while stage 02 was waiting:" \
		"cntlr $REACT_GROW_PRIMARY -> cntlr $prim."
	die "AR5 fired during the grow: the primary moved from cntlr" \
		"$REACT_GROW_PRIMARY to cntlr $prim while stage 02 was waiting on" \
		"cntlr $REACT_GROW_PRIMARY. A failover of a healthy primary during a" \
		"grow is the fault this stage exists to expose, so the run stops" \
		"here instead of following the role. The worker's record of it, on" \
		"$CP_IP: jq -c 'select(.msg == \"reaction applied\" and" \
		".kind == \"failover\")' $(worker_log)"
}

# react_grow_polls is one stage-02 predicate behind that check.
react_grow_polls() { # <predicate> <args…>
	react_grow_roles_hold || return 1
	"$@"
}


# worker_msg_cnt_after counts the worker's records after line <mark>
# (worker_log_mark) whose msg is <msg>, matched whole and as a fixed string.
# Fatal on a log it cannot read, as worker_msg_cnt is.
worker_msg_cnt_after() { # <mark> <msg>
	local n
	case "$2" in
	'' | *[\'\"\\]*) die "worker_msg_cnt_after cannot match the msg '$2'" ;;
	esac
	n=$(ssh_cp "tail -n +$(($1 + 1)) $(worker_log) |
		grep -cF '\"msg\":\"$2\"' || [ \$? -eq 1 ]") ||
		die "cannot count the '$2' records in $(worker_log) on $CP_IP"
	case "$n" in
	'' | *[!0-9]*) die "the worker log's '$2' count read '$n'" ;;
	esac
	echo "$n"
}

# rx_grow_progress is AR6's wait: true once slice 0 has <want> data groups;
# meanwhile it logs the count and the primary's store reading as they move.
rx_grow_progress() { # <cntlr id> <slice id> <want data grps>
	local n sig
	ctl_try sp get || return 1
	n=$(jq_of "$CTL_OUT" '.slice_list[0].data_grp_list | length')
	case "$n" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$n" -lt "$3" ] || return 0
	if ctl_try cntlr inspect --id "$1" && rx_store_parse "$1" "$2"; then
		sig="$n data group(s), store $RX_STORE_STATUS, $RX_STORE_USED/$RX_STORE_TOTAL clusters"
		if [ "$sig" != "$REACT_POOL_LAST" ]; then
			REACT_POOL_LAST=$sig
			log "  slice $2: $sig"
		fi
	fi
	return 1
}

# rx_store_grew is true once slice <slice id>'s store on cntlr <id> reads OK
# with more data clusters than <old total>.
rx_store_grew() { # <cntlr id> <slice id> <old total>
	local sig
	ctl_try cntlr inspect --id "$1" || return 1
	rx_store_parse "$1" "$2" || return 1
	sig="store $RX_STORE_STATUS, $RX_STORE_USED/$RX_STORE_TOTAL clusters (want a total above $3)"
	if [ "$sig" != "$REACT_POOL_LAST" ]; then
		REACT_POOL_LAST=$sig
		log "  slice $2 on cntlr $1: $sig"
	fi
	[ "$RX_STORE_STATUS" = RES_STATUS_OK ] && [ "$RX_STORE_TOTAL" -gt "$3" ]
}

# --- step 0: the shape this case starts from --------------------------------
react_snapshot() {
	stage 00 "the shape this case starts from (its build ran under the ${THR_SET} thresholds)"
	sp_refresh
	sp_read_roles
	sp_totals
	REACT_BASE_REPAIR_TOTAL=$SP_REPAIR_TOTAL
	REACT_BASE_GRP_TOTAL=$SP_GRP_TOTAL
	REACT_BASE_LEG_TOTAL=$SP_LEG_TOTAL
	REACT_BASE_PRIMARY_ID=$PRIMARY_CNTLR_ID
	REACT_BASE_SLICE0_DATA=$(sp_field '.slice_list[0].data_grp_list | length')
	case "$REACT_BASE_SLICE0_DATA" in
	'' | *[!0-9]* | 0)
		die "slice 0 reports '$REACT_BASE_SLICE0_DATA' data groups;" \
			"every slice is created with exactly one" \
			"(planSpGroups (gateway/storagepool.go))"
		;;
	esac
	log "  $SP starts this case with $REACT_BASE_GRP_TOTAL groups," \
		"$REACT_BASE_LEG_TOTAL legs and $REACT_BASE_REPAIR_TOTAL repair(s);" \
		"slice 0 has $REACT_BASE_SLICE0_DATA data group(s); the primary is" \
		"cntlr $REACT_BASE_PRIMARY_ID on cn$PRIMARY_CN"
	if [ "$REACT_BASE_REPAIR_TOTAL" != 0 ] ||
		[ "$REACT_BASE_LEG_TOTAL" != "$((GRP_CNT * LEGS))" ] ||
		[ "$REACT_BASE_SLICE0_DATA" != 1 ]; then
		log "!!! that is NOT the fresh-sp shape ($((GRP_CNT * LEGS)) legs," \
			"no repair, 1 data group in slice 0): a reaction fired during" \
			"this case's own build, which the reacting threshold set" \
			"allows. Every assertion below is written against the numbers" \
			"above."
	fi
}

# --- step 1 -----------------------------------------------------------------
#
# Setup, plus `td create --name a0 --size $((96*TD_UNIT))` and `ns create …
# --idx 2 --td a0 --uuid $UUID2` on host0, plus the geometry facts the next
# step's arithmetic rests on — every one of them read back from the sp and
# asserted, not assumed.
react_target() {
	REACT_TD_SIZE=$((96 * TD_UNIT))
	stage 01 "td create $TD_REACT ($((REACT_TD_SIZE / 1048576)) MiB, the AR6 target) and ns idx 2 for host0"
	local unit cluster slicemib msg need held

	sp_refresh
	sp_read_roles
	sp_totals

	# "Slice 0" means slice_idx 0, and that is what the strided writes reach:
	# the stripe's member i is slice i's lvol, in slice_idx order.
	assert_field "$SP_JSON" '.slice_list[0].slice_idx' 0 \
		"slice_list[0] is slice_idx 0 — the member every strided write lands in"
	REACT_SLICE0_ID=$(sp_field '.sp_conf.slice_id_list[0]')
	case "$REACT_SLICE0_ID" in
	'' | *[!0-9]* | 0)
		die "sp_conf.slice_id_list[0] is '$REACT_SLICE0_ID', not a decimal id"
		;;
	esac
	assert_field "$SP_JSON" '.slice_list[0].data_grp_list | length' \
		"$REACT_BASE_SLICE0_DATA" \
		"slice 0's data-group count is still the one react_snapshot recorded"
	REACT_GRP_ID=$(sp_field "$COPY_GRP0.grp_id")
	case "$REACT_GRP_ID" in
	'' | *[!0-9]* | 0) die "slice 0's first data group has grp_id '$REACT_GRP_ID'" ;;
	esac

	# With the stripe unit and the store's cluster both 1 MiB, one strided
	# 1 MiB write is exactly one new cluster of slice 0's store, the unit
	# AR6's used and total counts are in.
	unit=$(sp_field '.sp_conf.bdev_conf.stripe_conf.unit')
	cluster=$(sp_field '.sp_conf.bdev_conf.store_conf.cluster_size')
	assert_eq "$unit" "$REACT_STRIPE_SIZE" \
		"the react case's strided writes are written for a 1 MiB stripe unit"
	assert_eq "$cluster" 1048576 \
		"the pool's store cluster (one strided write must be one new cluster)"
	REACT_STRIDE_MIB=$((SLICE_CNT * unit / 1048576))
	assert_eq "$REACT_STRIDE_MIB" "$SLICE_CNT" \
		"the stride in MiB: slice_cnt x unit, which is $((SLICE_CNT * unit)) bytes"

	REACT_LWM=$(sp_field '.sp_conf.bdev_conf.store_conf.low_water_mark_pct')
	case "$REACT_LWM" in
	'' | *[!0-9]*) die "low_water_mark_pct reads '$REACT_LWM'" ;;
	esac
	msg="store_conf.low_water_mark_pct: the gateway fills a 0, and anything"
	msg="$msg above 100 switches AR6 off (dnv-worker.md AR6)"
	assert_between "$REACT_LWM" 1 100 "$msg"

	slicemib=$((REACT_TD_SIZE / SLICE_CNT / 1048576))
	assert_ge "$slicemib" 1 \
		"$TD_REACT's per-slice lvol must hold at least one 1 MiB chunk"

	# The covered rule (dnv-worker.md AR6): a data grow is skipped once slice
	# 0's data groups hold what the pool's volumes can use in that slice
	# (model.DataCovered: each volume's per-slice size rounded up to whole
	# clusters, against the data groups' data_size).
	need=$((((REACT_TD_SIZE / SLICE_CNT + cluster - 1) / cluster +
		(TD0_SIZE / SLICE_CNT + cluster - 1) / cluster) * cluster))
	held=$(sp_field '[.slice_list[0].data_grp_list[].data_size | tonumber] | add')
	case "$held" in
	'' | *[!0-9]*) die "slice 0's data groups' data_size reads '$held'" ;;
	esac
	assert_ge "$need" "$((held + 1))" \
		"the bytes $TD_REACT and t0 need in slice 0 must exceed the $held its data groups hold, or AR6's covered rule stops the grow step 02 waits for"
	assert_le "$need" "$((2 * held))" \
		"one more data group covers what $TD_REACT and t0 need in slice 0, so AR6 grows slice 0 once"

	ctl_ok td create --name "$TD_REACT" --size "$REACT_TD_SIZE"
	REACT_TD_ID=$(jq_of "$CTL_OUT" '.td_id')
	case "$REACT_TD_ID" in
	'' | *[!0-9]* | 0) die "td create returned td_id '$REACT_TD_ID'" ;;
	esac
	wait_until "$WAIT_PROVISION" "$TD_REACT to report created" \
		td_created "$TD_REACT"
	assert_field "$CTL_OUT" '.name_to_td | length' 2 \
		"the sp holds $TD0 and $TD_REACT"
	assert_field "$CTL_OUT" ".name_to_td.$TD_REACT.size" "$REACT_TD_SIZE" \
		"$TD_REACT's stored size (uint64, a JSON string)"
	wait_until "$WAIT_PROVISION" \
		"the primary cntlr $PRIMARY_CNTLR_ID to build the volumes of both thin devices" \
		rc_volumes_ready "$PRIMARY_CNTLR_ID" 2

	ctl_ok ns create --nqn "$SS0" --idx 2 --td "$TD_REACT" --uuid "$UUID2"
	REACT_NS2_ID=$(jq_of "$CTL_OUT" '.ns_id')
	case "$REACT_NS2_ID" in
	'' | *[!0-9]* | 0) die "ns create returned ns_id '$REACT_NS2_ID'" ;;
	esac
	# `ns create` returning says the gateway committed the record, not that
	# the primary's agent has made the namespace and its gate.
	wait_ns_exported "$PRIMARY_CNTLR_ID" \
		"$SS0 ns 2 ($TD_REACT) on cn$PRIMARY_CN" "$SS0_ID" "$REACT_NS2_ID"
	# ANA first, device second (the rule in host_dev_present's comment).
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID2" optimized
	wait_dev 0 "$UUID2"
	log "  host0 sees $(host_dev "$UUID2") for $TD_REACT; slice 0's lvol of" \
		"it is $slicemib MiB, and one strided 1 MiB write every" \
		"$REACT_STRIDE_MIB MiB of the device lands in it"
}

# --- step 2 -----------------------------------------------------------------
#
# AR6. host0 writes 1 MiB chunks strided so that every one lands in slice 0,
# each a new cluster of slice 0's store on the primary, past the low water
# mark and 4 clusters past the store's end: the writer outruns the grow, and
# its writes past the end wait in the namespace's gate (the hold on no-space)
# while the worker appends one data group to slice 0 (dnv-worker.md AR6), its
# sides are provisioned, and the primary appends the new mirror to slice 0's
# concat and grows the store over it, which its agent's own calls show; the
# gate then resumes them, and no write fails.
react_grow() {
	stage 02 "AR6: fill slice 0's store past low_water_mark_pct = $REACT_LWM"
	local dev before_grps before_data total0 msg ext0 slicemib role mark recs gate gst

	dev=$(host_dev "$UUID2")
	slicemib=$((REACT_TD_SIZE / SLICE_CNT / 1048576))
	sp_refresh
	sp_read_roles
	sp_totals
	REACT_GROW_PRIMARY=$PRIMARY_CNTLR_ID
	role=$(rc_cn_role "$PRIMARY_CN")
	before_grps=$SP_GRP_TOTAL
	before_data=$(sp_field '.slice_list[0].data_grp_list | length')
	case "$before_data" in
	'' | *[!0-9]* | 0) die "slice 0 reports '$before_data' data groups before the AR6 write" ;;
	esac
	REACT_GRP1=".slice_list[0].data_grp_list[$before_data]"

	rx_store_read "$PRIMARY_CNTLR_ID" "$REACT_SLICE0_ID"
	assert_eq "$RX_STORE_STATUS" RES_STATUS_OK \
		"slice 0's store on the primary: AR6 reads only an OK store row (dnv-worker.md AR6)"
	total0=$RX_STORE_TOTAL
	REACT_CHUNKS=$((total0 - RX_STORE_USED + 4))
	[ "$REACT_CHUNKS" -ge 1 ] || REACT_CHUNKS=1
	assert_le "$REACT_CHUNKS" "$slicemib" \
		"the $REACT_CHUNKS chunk(s) that run past the store's end must fit in $TD_REACT's $slicemib MiB slice-0 lvol"
	assert_le "$REACT_CHUNKS" "$REACT_MAX_CHUNKS" \
		"running past the store's end would take $REACT_CHUNKS strided 1 MiB writes; REACT_MAX_CHUNKS bounds the write"
	log "  slice 0's store holds $RX_STORE_USED of $total0 data clusters;" \
		"$REACT_CHUNKS x 1 MiB at every ${REACT_STRIDE_MIB} MiB of $dev crosses" \
		"${REACT_LWM}% (AR6 needs used x 100 >= $REACT_LWM x total) and runs 4" \
		"clusters past the store's end, where the writes wait in the gate for the grow"

	REACT_PAT="$WORK/pattern-react"
	host_make_pattern 0 "$REACT_PAT" 1
	REACT_PAT_SHA=$(react_chunk_sha 0 "$REACT_PAT" "$REACT_CHUNKS" 0 0) ||
		die "host0: digesting the strided reference failed"
	assert_eq "${#REACT_PAT_SHA}" 64 "the strided reference digest is 64 hex digits"

	mark=$(rc_log_mark "$role" agent)
	react_chunk_write 0 "$REACT_PAT" "$dev" "$REACT_CHUNKS" \
		"$REACT_STRIDE_MIB" 0

	REACT_POOL_LAST=""
	wait_until "$WAIT_REACT" \
		"AR6 to append one more data group to slice 0 (the worker reads the primary's store once per pass)" \
		react_grow_polls \
		rx_grow_progress "$PRIMARY_CNTLR_ID" "$REACT_SLICE0_ID" "$((before_data + 1))"
	sp_refresh
	assert_field "$SP_JSON" '.slice_list[0].data_grp_list | length' \
		"$((before_data + 1))" "slice 0 gained exactly one data group"
	assert_field "$SP_JSON" "$COPY_GRP0.grp_id" "$REACT_GRP_ID" \
		"the grow APPENDED: data_grp_list[0] is still the group setup created"
	ext0=$(sp_field "$COPY_GRP0.ext_cnt")
	assert_field "$SP_JSON" "$REACT_GRP1.ext_cnt" "$ext0" \
		"a data grow appends the slice's FIRST data group's ext_cnt (GrowExtCnt (model/ops.go))"
	assert_field "$SP_JSON" "$REACT_GRP1.leg_list | length" "$LEGS" \
		"the new group has $LEGS leg(s)"
	assert_field "$SP_JSON" "$REACT_GRP1.rep_name" "" "and no repair"
	assert_jq "$SP_JSON" \
		"[$REACT_GRP1.leg_list[] | select((.side_list | length) != 1)] | length == 0" \
		"every leg of the new group has exactly one side"
	assert_jq "$SP_JSON" \
		"([$REACT_GRP1.leg_list[] | .side_list[] | .addr_port] | unique | length) == $LEGS" \
		"the new group's $LEGS side(s) are on $LEGS DISTINCT disk nodes"
	assert_jq "$SP_JSON" \
		"([$REACT_GRP1.leg_list[] | .side_list[] | $SP_SIDE_VM] | unique | length) == $LEGS" \
		"and on $LEGS different disk node machines (one candidate per location per scan)"
	react_note_grp_dns "$REACT_GRP1"

	SIDES_LEFT=-1
	wait_until "$WAIT_PROVISION" \
		"the $LEGS new side(s) of the grown group to be provisioned" \
		react_grow_polls sp_sides_provisioned
	SP_JSON=$CTL_OUT
	sp_totals
	assert_eq "$SP_GRP_TOTAL" "$((before_grps + 1))" \
		"AR6 added exactly one group to the sp"

	REACT_POOL_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the primary's slice-0 store to report more than $total0 data clusters" \
		react_grow_polls \
		rx_store_grew "$PRIMARY_CNTLR_ID" "$REACT_SLICE0_ID" "$total0"
	rx_store_read "$PRIMARY_CNTLR_ID" "$REACT_SLICE0_ID"
	assert_ge "$RX_STORE_USED" "$((total0 + 1))" \
		"the grown store holds more clusters in use than the old store had: the writes past its end landed"
	# The writes past the store's end waited in the namespace's gate: a hold
	# on no-space, which the agent resumed once the store had room.
	gate=$(ca_gate_name "$(ca_cn_id "$PRIMARY_ADDR")" "$REACT_NS2_ID")
	gst=$(ca_rpc "$role" dnv_gate_get "{\"name\":\"$gate\"}")
	assert_ge "$(jq_of "$gst" '.[0].counters.holds_no_space')" 1 \
		"the gate of $TD_REACT's namespace held a write that met the store's end (counters.holds_no_space)"
	assert_field "$gst" '.[0].state' active "the gate of $TD_REACT's namespace is active again"
	assert_field "$gst" '.[0].mode.mode' pass "and passes IO"
	assert_eq "$(rc_tgt_rpcs "$role" agent "$mark" dnv_gate_resume | "$JQ" -s -r --arg g "$gate" \
		'[.[] | select(.params.name == $g)] | length > 0')" true \
		"the primary's agent resumed the gate (its dnv_gate_resume)"
	log "  the gate of $TD_REACT's namespace: holds_no_space" \
		"$(jq_of "$gst" '.[0].counters.holds_no_space'), failed_deadline" \
		"$(jq_of "$gst" '.[0].counters.failed_deadline') (a measure)"
	# What the primary's agent did for it: the new mirror appended to slice
	# 0's concat, and the store grown over it.
	recs=$(rc_tgt_rpcs "$role" agent "$mark" dnv_concat_append bdev_lvol_grow_lvstore)
	assert_eq "$(printf '%s\n' "$recs" | "$JQ" -s -r --arg c "-c1-$(rc_sp_hex)-$(hex16 "$REACT_SLICE0_ID")" \
		'[.[] | select(.method == "dnv_concat_append" and .error == null
		              and (.params.name // "" | endswith($c)))] | length > 0')" true \
		"the primary's agent appended the new mirror to slice 0's concat (its dnv_concat_append)"
	assert_eq "$(printf '%s\n' "$recs" | "$JQ" -s -r \
		'[.[] | select(.method == "bdev_lvol_grow_lvstore" and .error == null)] | length > 0')" true \
		"and grew the store over it (its bdev_lvol_grow_lvstore)"

	react_wait_chunks 0 "$dev" "$REACT_CHUNKS" "$REACT_STRIDE_MIB" 0 \
		"$REACT_PAT_SHA" "$WAIT_HOST" \
		"host0 to read every strided chunk of $TD_REACT back after the grow"
	check_sha0 "after AR6 grew slice 0"
}

# react_note_grp_dns logs the disk nodes of the group at jq path <group>.
react_note_grp_dns() { # <jq group fragment>
	local addrs addr v k
	addrs=$(sp_field "[$1.leg_list[] | .side_list[] | .addr_port] | .[]")
	for addr in $addrs; do
		v=$(dn_vm_of_addr "$addr")
		k=$(dn_inst_of_addr "$addr")
		if [ "$v" = none ] || [ "$k" = none ]; then
			die "a side's addr_port '$addr' names no --dn guest and instance"
		fi
		log "  side on dn$v agent$k ($addr)"
	done
}

# --- step 2b ----------------------------------------------------------------
#
# A planned restart of the primary's cn agent, its node's dnv_tgt serving
# throughout: the agent stops on SIGTERM, host0 reads its data while no agent
# runs (an agent restart never touches IO), the agent starts again on its
# local store, finds the stack of its served term in the same dnv_tgt
# instance and adopts it, building and tearing nothing down, which its own
# calls show, and reports no data-plane restart. No failover and no
# replacement follow.
react_restart_started() {
	local lines
	lines=$(lane_sudo sh -c 'tail -n +"$2" "$1" | grep -F -e "\"msg\":\"agent serving\"" -e "\"msg\":\"agent started\"" || [ $? -eq 1 ]' \
		sh "$(ls_log "$(rc_cn_role "$REACT_RESTART_CN")" agent)" \
		"$((REACT_RESTART_MARK + 1))") || return 1
	REACT_RESTART_MS=$(printf '%s\n' "$lines" | "$JQ" -R -r -s \
		'[split("\n")[] | fromjson? // empty | .msg] as $m
		 | ($m | index("agent serving")) as $s
		 | ($m | index("agent started")) as $t
		 | if $s != null and $t != null and $s < $t then "ok" else "" end') ||
		return 1
	[ "$REACT_RESTART_MS" = ok ] || return 1
	REACT_RESTART_MS=$(printf '%s\n' "$lines" | "$JQ" -R -r \
		'fromjson? // empty | select(.msg == "agent started") | .startup_ms' |
		tail -n 1)
	case "$REACT_RESTART_MS" in
	'' | *[!0-9]*) return 1 ;;
	esac
	return 0
}

react_restart() {
	stage 02b "a planned restart of the primary's cn agent, dnv_tgt serving throughout: no failover follows"
	local wmark id hold settle starting started role inst0 inst1 recs n

	sp_refresh
	sp_read_roles
	id=$PRIMARY_CNTLR_ID
	REACT_RESTART_CN=$PRIMARY_CN
	role=$(rc_cn_role "$REACT_RESTART_CN")
	inst0=$(ls_rpc "$role" dnv_tgt_get_info | "$JQ" -r '.instance') ||
		die "cn$REACT_RESTART_CN: dnv_tgt_get_info failed"
	REACT_RESTART_MARK=$(rc_log_mark "$role" agent)
	wmark=$(worker_log_mark)
	log "  primary cntlr $id is on cn$REACT_RESTART_CN (dnv_tgt instance" \
		"$inst0); host0 keeps its paths"

	ls_stop "$role" agent TERM >/dev/null ||
		die "cn$REACT_RESTART_CN's agent did not stop on SIGTERM"
	assert_eq "$(rc_proc_state "$role" agent)" gone \
		"cn$REACT_RESTART_CN's agent after its stop"
	ls_alive "$role" tgt ||
		die "cn$REACT_RESTART_CN's dnv_tgt stopped with its agent"
	check_sha0 "through the primary while its agent does not run"
	ls_restart "$role" agent >/dev/null ||
		die "cn$REACT_RESTART_CN: starting its agent again failed"

	hold=$DEFAULT_START_HOLD
	wait_until "$((hold + WAIT_REACT))" \
		"cn$REACT_RESTART_CN's restarted agent to serve and then end its startup pass" \
		react_restart_started
	log "  cn$REACT_RESTART_CN: startup pass ${REACT_RESTART_MS} ms" \
		"(start hold ${hold}s)"
	[ "$REACT_RESTART_MS" -lt $((hold * 1000)) ] ||
		die "cn$REACT_RESTART_CN's startup pass took ${REACT_RESTART_MS} ms," \
			"past the ${hold}s start hold (dnv-worker.md HL8)"

	settle=$THR_PRIMARY
	[ "$THR_CNTLR" -le "$settle" ] || settle=$THR_CNTLR
	settle=$((settle + 3 * DEFAULT_HC_INTERVAL + VOTE_INTERVAL))
	log "  waiting ${settle}s: the larger of thr_primary ${THR_PRIMARY}s and" \
		"thr_cntlr ${THR_CNTLR}s, plus three passes and a vote interval"
	sleep "$settle"

	assert_eq "$(worker_reaction_kind_cnt "$wmark" failover)" 0 \
		"failovers the worker applied after the restart (AR5)"
	assert_eq "$(worker_reaction_kind_cnt "$wmark" replace_cntlr)" 0 \
		"cntlr replacements the worker applied after the restart (AR7)"
	sp_refresh
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$id" \
		"the primary after the restart is the cntlr that was primary"
	assert_eq "$PRIMARY_CN" "$REACT_RESTART_CN" \
		"and it is still on the CN whose agent restarted"
	inst1=$(ls_rpc "$role" dnv_tgt_get_info | "$JQ" -r '.instance') ||
		die "cn$REACT_RESTART_CN: dnv_tgt_get_info failed"
	assert_eq "$inst1" "$inst0" "cn$REACT_RESTART_CN's dnv_tgt instance across the agent's restart"
	ctl_ok cntlr inspect --id "$id"
	assert_field "$CTL_OUT" '.obs_stamp.data_plane_restarted // false' false \
		"the restarted agent reports no data-plane restart (ObsStamp.data_plane_restarted)"
	# It adopted the stack: no mirror made, started, stopped or deleted, no
	# store made, loaded or unloaded, no subsystem deleted.
	recs=$(rc_tgt_rpcs "$role" agent "$REACT_RESTART_MARK" dnv_mirror_create \
		dnv_mirror_start dnv_mirror_stop dnv_mirror_delete dnv_mirror_freeze \
		bdev_lvol_create_lvstore bdev_lvol_load_lvstore bdev_lvol_unload_lvstore \
		nvmf_delete_subsystem)
	n=$(printf '%s\n' "$recs" | grep -c . || true)
	[ "$n" = 0 ] || {
		printf '%s\n' "$recs" >&2
		die "the restarted agent rebuilt or tore down $n object(s) of a stack" \
			"its dnv_tgt kept serving (the calls above)"
	}
	starting=$(worker_msg_cnt_after "$wmark" "agent starting")
	started=$(worker_msg_cnt_after "$wmark" "agent started")
	log "  the worker logged $starting 'agent starting' and $started" \
		"'agent started' record(s) since the restart"
	if [ "$REACT_RESTART_MS" -ge $((2 * DEFAULT_HC_INTERVAL * 1000)) ]; then
		assert_ge "$starting" 1 \
			"the worker's 'agent starting' records over a pass of two cn intervals or more (HL8)"
	else
		log "  the pass ended within two cn intervals: no round needed the" \
			"hold, so this run tested only a short restart"
	fi
	check_sha0 "after the primary's cn agent restarted"
}

# --- step 3 -----------------------------------------------------------------
#
# AR5. Everything about the reaction is asserted against what the primary was
# BEFORE the kill, and the assertion is the FLAG, not a count. The kill is
# SIGKILL of the primary's cn agent alone: its dnv_tgt keeps serving until
# the sides fence it and its lease runs out, both of which the step reads
# from the dnv_tgts themselves. That dnv_tgt keeps its listener optimized, as
# no agent is left to change it, so host0 drops its paths to $SS0 before the
# kill and reconnects through the cdc once the new primary serves: a real
# node failure would have taken the path down by itself.
react_failover() {
	stage 03 "AR5: kill the primary's cn agent; its dnv_tgt serves until the fence and the lease; the standby is elected"
	local dev2 msg idle hits role l_kill l_served

	sp_refresh
	sp_read_roles
	sp_totals
	REACT_OLD_PRIMARY_ID=$PRIMARY_CNTLR_ID
	REACT_OLD_PRIMARY_ADDR=$PRIMARY_ADDR
	REACT_OLD_PRIMARY_TRADDR=$PRIMARY_TRADDR
	REACT_OLD_PRIMARY_TRSVCID=$PRIMARY_TRSVCID
	REACT_OLD_PRIMARY_CN=$PRIMARY_CN
	REACT_OLD_STANDBY_ID=$STANDBY_CNTLR_ID
	REACT_OLD_PRIMARY_SLOT=$(sp_field ".cntlr_list[$PRIMARY_POS].cntlid_slot")
	REACT_IDLE_CN=$IDLE_CN
	REACT_IDLE_ADDRS=","
	for idle in "${IDLE_CN_LIST[@]:-}"; do
		[ -n "$idle" ] || continue
		REACT_IDLE_ADDRS="$REACT_IDLE_ADDRS$(cn_addr "$idle"),"
	done
	case "$REACT_OLD_PRIMARY_SLOT" in
	'' | *[!0-9]*) die "the primary's cntlid_slot reads '$REACT_OLD_PRIMARY_SLOT'" ;;
	esac
	[ "$REACT_IDLE_CN" -ge 0 ] ||
		die "every --cn guest carries a cntlr of $SP, so AR7 would have no" \
			"controller node to replace the dead cntlr on. The suite wants" \
			"cntlr_cnt $CNTLR_CNT and at least three --cn guests"
	role=$(rc_cn_role "$REACT_OLD_PRIMARY_CN")
	log "  primary cntlr $REACT_OLD_PRIMARY_ID is on cn$REACT_OLD_PRIMARY_CN" \
		"($REACT_OLD_PRIMARY_ADDR), cntlid_slot $REACT_OLD_PRIMARY_SLOT;" \
		"the standby is $REACT_OLD_STANDBY_ID on cn$STANDBY_CN;" \
		"carrying no cntlr:${REACT_IDLE_ADDRS//,/ }"

	helper_host 0 disconnect_prefix "$SS0" >/dev/null ||
		die "host0: the disconnect_prefix verb could not be run for $SS0"
	wait_until "$WAIT_HOST" \
		"host0 to drop its path to cn$REACT_OLD_PRIMARY_CN ($REACT_OLD_PRIMARY_TRADDR)" \
		host_path_gone 0 "$SS0" "$REACT_OLD_PRIMARY_TRADDR"
	wait_until "$WAIT_HOST" \
		"host0 to drop its path to the standby cn$STANDBY_CN ($STANDBY_TRADDR)" \
		host_path_gone 0 "$SS0" "$STANDBY_TRADDR"

	l_kill=$(ls_now) || die "the lane's clock could not be read"
	ls_kill "$role" agent >/dev/null ||
		die "cn$REACT_OLD_PRIMARY_CN: the SIGKILL of its agent failed"
	assert_eq "$(rc_proc_state "$role" agent)" gone \
		"cn$REACT_OLD_PRIMARY_CN's agent after the kill"
	ls_alive "$role" tgt ||
		die "cn$REACT_OLD_PRIMARY_CN's dnv_tgt went with its agent"

	REACT_ROLE_LAST=""
	wait_until "$WAIT_REACT" \
		"AR5 to move the primary role off cntlr $REACT_OLD_PRIMARY_ID (primary_unhealthy ${THR_PRIMARY}s after its err_epoch, then the next pass)" \
		react_primary_moved "$REACT_OLD_PRIMARY_ID"
	SP_JSON=$CTL_OUT
	sp_read_roles
	assert_eq "$CNTLR_CNT" 2 \
		"this step is written for a cntlr_cnt of 2 (one standby to elect)"
	assert_eq "$PRIMARY_CNTLR_ID" "$REACT_OLD_STANDBY_ID" \
		"the elected primary is the cntlr that was the standby"
	assert_ne "$PRIMARY_ADDR" "$REACT_OLD_PRIMARY_ADDR" \
		"and it is not on the CN whose agent was killed"
	REACT_NEW_PRIMARY_ID=$PRIMARY_CNTLR_ID
	REACT_TERM=$(cntlr_field_of "$SP_JSON" "$REACT_NEW_PRIMARY_ID" primary_revision)
	case "$REACT_TERM" in
	'' | *[!0-9]* | 0) die "the new primary's primary_revision reads '$REACT_TERM'" ;;
	esac
	if [ "$(jq_of "$SP_JSON" \
		"[.sp_conf.cntlr_id_list[] | select(. == \"$REACT_OLD_PRIMARY_ID\")] | length")" = 1 ]; then
		assert_jq "$SP_JSON" \
			"[.cntlr_list[] | select(.addr_port == \"$REACT_OLD_PRIMARY_ADDR\" and (.primary | not))] | length == 1" \
			"the dead cntlr $REACT_OLD_PRIMARY_ID is still in cntlr_id_list, as a NON-primary now"
	else
		log "  NOTE: AR7 had already replaced cntlr $REACT_OLD_PRIMARY_ID by" \
			"the time this poll read the sp; step 04 asserts the replacement"
	fi
	assert_field "$SP_JSON" '.cntlr_list | length' "$CNTLR_CNT" \
		"AR5 changed no cntlr count — it moved a flag"

	# The fence, then the lease: the killed agent's dnv_tgt reaches no leg.
	RC_FENCE_LAST=""
	wait_until "$WAIT_PROVISION" \
		"every leg subsystem of $SP to admit cntlr $REACT_NEW_PRIMARY_ID's host of term $REACT_TERM alone" \
		rc_fence_admits "$REACT_TERM" "$REACT_NEW_PRIMARY_ID"
	wait_until "$WAIT_SHORT" \
		"every mirror of $SP on cn$REACT_OLD_PRIMARY_CN's dnv_tgt to stop serving (frozen, or its lease lost)" \
		rc_not_serving "$role"
	ls_alive "$role" tgt ||
		die "cn$REACT_OLD_PRIMARY_CN's dnv_tgt stopped running"

	sp_totals
	stack_wait_reset
	msg="the new primary cntlr $PRIMARY_CNTLR_ID on cn$PRIMARY_CN to build"
	msg="$msg $SLICE_CNT slices, $SP_GRP_TOTAL groups and"
	msg="$msg $((SP_LEG_TOTAL + SP_REPAIR_TOTAL)) legs"
	wait_until "$WAIT_BUILD" "$msg" \
		react_new_primary_ready "$REACT_NEW_PRIMARY_ID"
	wait_until "$WAIT_PROVISION" \
		"the new primary to build the volumes of $TD0 and $TD_REACT" \
		rc_volumes_ready "$PRIMARY_CNTLR_ID" 2
	ops_level_want READWRITE
	LEVEL_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the new primary to report the cn role's READWRITE shape, subsystem and namespace rows included" \
		cntlr_level_ready "$PRIMARY_CNTLR_ID"
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the new primary to serve term $REACT_TERM" \
		rc_term_served "$PRIMARY_CNTLR_ID" "$REACT_TERM"
	l_served=$(ls_now) || die "the lane's clock could not be read"
	log "  $(ls_pause "react: the primary's agent killed to the new primary serving" "$l_kill" "$l_served")"

	sp_refresh
	sp_read_roles
	if [ "$PRIMARY_CNTLR_ID" != "$REACT_NEW_PRIMARY_ID" ]; then
		die "AR5 fired again before host0 reconnected: cntlr" \
			"$REACT_NEW_PRIMARY_ID was elected and rebuilt, cntlr" \
			"$PRIMARY_CNTLR_ID holds the role now"
	fi
	DISC_LAST=""
	wait_until "$WAIT_HOST" \
		"the cdc to serve $SS0 to host0 as the listing rule lists it, without the dead cn$REACT_OLD_PRIMARY_CN" \
		host_disc_is_listed 0 "$SS0"
	hits=$(printf '%s\n' "$DISC_LAST" |
		grep -cF -- "|$REACT_OLD_PRIMARY_TRADDR|" || true)
	assert_eq "$hits" 0 \
		"the dead CN's transport is out of host0's discovery log (the failover took it out)"
	hits=$(printf '%s\n' "$DISC_LAST" | grep -cF -- "|$PRIMARY_TRADDR|" || true)
	assert_eq "$hits" 1 "and the new primary's transport is in it"
	host_connect_all 0 "$SS0"
	connect_added_ctrl 0 "$SS0" "$PRIMARY_TRADDR"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1" optimized
	wait_dev 0 "$UUID1"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID2" optimized
	wait_dev 0 "$UUID2"
	wait_wcache "$WAIT_HOST" \
		"host0's path to the new primary to read the write cache its target reports (none)" \
		host_wcache_ok 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1"
	assert_eq "$(host_path_state 0 "$SS0" "$REACT_OLD_PRIMARY_TRADDR")" none \
		"host0 holds NO path to the dead cn$REACT_OLD_PRIMARY_CN"
	check_sha0 "after AR5 elected cntlr $PRIMARY_CNTLR_ID on cn$PRIMARY_CN"

	dev2=$(host_dev "$UUID2")
	REACT_PAT2="$WORK/pattern-react2"
	host_make_pattern 0 "$REACT_PAT2" "$BASELINE_MIB"
	REACT_PAT2_SHA=$(host_sha_range 0 "$REACT_PAT2" "$BASELINE_MIB") ||
		die "host0: digesting the post-failover pattern failed"
	assert_eq "${#REACT_PAT2_SHA}" 64 \
		"the post-failover reference digest is 64 hex digits"
	assert_ne "$REACT_PAT2_SHA" "$SHA0" \
		"it differs from SHA0 (both are /dev/urandom)"
	host_write_range 0 "$REACT_PAT2" "$dev2" "$BASELINE_MIB" 1
	react_wait_chunks 0 "$dev2" "$BASELINE_MIB" 1 1 "$REACT_PAT2_SHA" \
		"$WAIT_HOST" \
		"host0 to read back the $BASELINE_MIB MiB it wrote through the new primary"
}

# rx_standby_ready is true once cntlr <id> reports the standby shape a
# replacement holds: its report answered, no leg, no
# mirror, no concat and no store, and every namespace's gate with no base.
rx_standby_ready() { # <cntlr id>
	ctl_try cntlr inspect --id "$1" || return 1
	[ "$(jq_of "$CTL_OUT" '(.cntlr_info | type) == "object"
		and ((.cntlr_info.leg_id_to_leg // {}) | length) == 0
		and ((.cntlr_info.grp_id_to_mirror // {}) | length) == 0
		and ((.cntlr_info.slice_id_to_concat // {}) | length) == 0
		and ((.cntlr_info.slice_id_to_store // {}) | length) == 0
		and ((.cntlr_info.ns_id_to_gate_info // {}) | length) > 0
		and all((.cntlr_info.ns_id_to_gate_info // {})[]; .state == "GATE_STATE_NO_BASE")')" = true ]
}

# --- step 4 -----------------------------------------------------------------
#
# AR7 replaces the dead cntlr on the third CN, the one that carried none; the
# replacement is a standby (no leg, no mirror, gates with no base).
# host0 connects to it through the cdc. Then the dead
# agent's CN gets its agent back: the agent finds in its dnv_tgt the stack of
# a cntlr its CN no longer carries, and its sweep removes all of it
# (cnagent.md CN21; dataplane.md DP22, attribution), which the CN's dnv_tgt
# listing shows.
react_replace() {
	stage 04 "AR7: the dead cntlr is replaced on the CN that carried none; the dead agent's CN comes back empty"
	local i cnt=0 idx=-1 hits role

	role=$(rc_cn_role "$REACT_OLD_PRIMARY_CN")
	assert_eq "$(rc_proc_state "$role" agent)" gone \
		"cn$REACT_OLD_PRIMARY_CN's agent is still dead: AR7 acts on the cntlr AR5 demoted"

	wait_until "$WAIT_REACT" \
		"AR7 to replace cntlr $REACT_OLD_PRIMARY_ID (${THR_CNTLR}s after its err_epoch, and only after AR5 demoted it)" \
		react_cntlr_replaced "$REACT_OLD_PRIMARY_ID"
	SP_JSON=$CTL_OUT
	sp_read_roles
	if [ "$PRIMARY_CNTLR_ID" != "$REACT_NEW_PRIMARY_ID" ]; then
		die "AR5 fired again between step 3 and step 4: cntlr" \
			"$REACT_NEW_PRIMARY_ID was the primary this case elected, cntlr" \
			"$PRIMARY_CNTLR_ID holds the role now; this step resolves the" \
			"replacement by elimination from the primary"
	fi
	for i in "${!CNTLR_ADDRS[@]}"; do
		if [ "${CNTLR_ADDRS[$i]}" = "$PRIMARY_ADDR" ] ||
			[ "${CNTLR_ADDRS[$i]}" = "$REACT_OLD_PRIMARY_ADDR" ]; then
			continue
		fi
		cnt=$((cnt + 1))
		idx=$i
	done
	assert_eq "$cnt" 1 \
		"exactly one cntlr of $SP is neither the new primary's nor on the dead cn$REACT_OLD_PRIMARY_CN"
	REACT_REPL_POS=$idx
	REACT_REPL_ID=${CNTLR_IDS[$idx]}
	REACT_REPL_ADDR=${CNTLR_ADDRS[$idx]}
	REACT_REPL_TRADDR=${CNTLR_TRADDRS[$idx]}
	case "$REACT_IDLE_ADDRS" in
	*",$REACT_REPL_ADDR,"*) ;;
	*)
		die "the replacement cntlr $REACT_REPL_ID landed on $REACT_REPL_ADDR," \
			"which carried a cntlr of $SP when the kill happened. The CNs" \
			"that carried none were ${REACT_IDLE_ADDRS//,/ }"
		;;
	esac
	assert_ne "$REACT_REPL_ID" "$REACT_OLD_PRIMARY_ID" \
		"ReplaceCntlr deletes the old key and mints a NEW cntlr_id"
	assert_field "$SP_JSON" ".cntlr_list[$idx].cntlid_slot" \
		"$REACT_OLD_PRIMARY_SLOT" \
		"the replacement inherits the dead cntlr's cntlid_slot"
	assert_field "$SP_JSON" ".cntlr_list[$idx].primary" false \
		"a replacement carries the old cntlr's role, a standby's after AR5"
	assert_field "$SP_JSON" ".cntlr_list[$idx].disabled" false \
		"and it is enabled from birth, which puts its CN in the discovery records"
	log "  cntlr $REACT_OLD_PRIMARY_ID on cn$REACT_OLD_PRIMARY_CN was replaced" \
		"by cntlr $REACT_REPL_ID on cn$(cn_vm_of_addr "$REACT_REPL_ADDR")" \
		"($REACT_REPL_ADDR)"
	wait_until "$WAIT_BUILD" \
		"the replacement cntlr $REACT_REPL_ID to report the standby shape (no leg, no mirror, gates with no base)" \
		rx_standby_ready "$REACT_REPL_ID"

	wait_all_listed "$WAIT_PROVISION" \
		"the new primary and the replacement to be in $SP's discovery records"
	disc_want_of_sp "$SS0"
	DISC_LAST=""
	wait_until "$WAIT_HOST" \
		"the cdc to serve $SS0 over the new primary and the replacement" \
		host_disc_is 0
	hits=$(printf '%s\n' "$DISC_LAST" | grep -cF -- "|$REACT_OLD_PRIMARY_TRADDR|" || true)
	assert_eq "$hits" 0 "the dead CN's transport is out of host0's discovery log"
	hits=$(printf '%s\n' "$DISC_LAST" | grep -cF -- "|$REACT_REPL_TRADDR|" || true)
	assert_ne "$hits" 0 "and the replacement's transport is in it"
	wait_ns_exported_all "$SS0" "$SS0_ID" "$NS1_ID"
	host_connect_all 0 "$SS0"
	connect_added_ctrl 0 "$SS0" "$REACT_REPL_TRADDR"
	wait_until "$WAIT_HOST" \
		"host0's path to the replacement cntlr $REACT_REPL_ID ($REACT_REPL_TRADDR) to go live" \
		host_path_live 0 "$SS0" "$REACT_REPL_TRADDR"
	host_wait_ana 0 "$SS0" "$REACT_REPL_TRADDR" "$UUID1" inaccessible
	assert_eq "$(host_path_state 0 "$SS0" "$PRIMARY_TRADDR")" live \
		"host0's path to the primary is still live"

	ls_restart "$role" agent >/dev/null ||
		die "cn$REACT_OLD_PRIMARY_CN: starting its agent again failed"
	wait_until "$WAIT_PROVISION" \
		"cn$REACT_OLD_PRIMARY_CN to report its node state again" \
		cn_node_ready "$REACT_OLD_PRIMARY_CN"
	wait_until "$WAIT_PROVISION" \
		"cn$REACT_OLD_PRIMARY_CN's record to show an empty cntlr_ptr_list" \
		react_cn_has_no_cntlr "$REACT_OLD_PRIMARY_ADDR"
	wait_until "$WAIT_PROVISION" \
		"cn$REACT_OLD_PRIMARY_CN's dnv_tgt to hold nothing: its agent swept the stack of the term it no longer holds" \
		rx_cn_empty "$role"
	check_sha0 "after AR7 replaced the dead cntlr and its CN came back empty"
}

# rx_rep_open is true once slice 0's first data group names a repair, which
# it leaves in REACT_REP_NAME, or no longer holds leg <leg id> at position
# <pos> (a repair the poll did not see finished in between).
rx_rep_open() { # <position> <leg id>
	local rep id sig
	ctl_try sp get || return 1
	rep=$(jq_of "$CTL_OUT" "$COPY_GRP0.rep_name")
	id=$(jq_of "$CTL_OUT" "$COPY_GRP0.leg_list[$1].leg_id")
	sig="group $REACT_GRP_ID: repair '$rep', position $1 holds leg $id"
	if [ "$sig" != "$REACT_REP_LAST" ]; then
		REACT_REP_LAST=$sig
		log "  $sig"
	fi
	if [ -n "$rep" ]; then
		REACT_REP_NAME=$rep
		return 0
	fi
	[ "$id" != "$2" ]
}

# rx_rep_done is true once slice 0's first data group names no repair and
# position <pos> holds a leg other than <leg id>: the repair finished, its
# new leg in the bad leg's place (a finished repair frees the bad leg's
# side). It dies when the repair went away and the bad leg stayed.
rx_rep_done() { # <position> <leg id>
	local rep id sig
	ctl_try sp get || return 1
	rep=$(jq_of "$CTL_OUT" "$COPY_GRP0.rep_name")
	id=$(jq_of "$CTL_OUT" "$COPY_GRP0.leg_list[$1].leg_id")
	if [ -z "$rep" ]; then
		[ "$id" != "$2" ] && return 0
		die "repair '$REACT_REP_NAME' of group $REACT_GRP_ID went away and" \
			"leg $2 is still at position $1: the repair was aborted and" \
			"cancelled, which nothing here leads to"
	fi
	if ctl_try repair get --name "$rep"; then
		sig="repair $rep $(jq_of "$CTL_OUT" '.repair.rep_stage'), new leg"
		sig="$sig $(jq_of "$CTL_OUT" '.repair.new_leg_list[0].leg_id'), its side"
		sig="$sig provisioned $(jq_of "$CTL_OUT" '.repair.new_leg_list[0].side_list[0].provisioned')"
	else
		sig="repair $rep unread: ${CTL_ERR:-dnvctl exit code $CTL_RC}"
	fi
	if [ "$sig" != "$REACT_REP_LAST" ]; then
		REACT_REP_LAST=$sig
		log "  $sig"
	fi
	return 1
}

# rx_rep_read reads the worker's repair REACT_REP_NAME: one bad leg <leg id>,
# one fresh new leg with one side, into REACT_NEW_LEG, REACT_NEW_SIDE and
# REACT_NEW_ADDR. A repair finished before the read leaves them empty.
rx_rep_read() { # <leg id>
	REACT_NEW_LEG=""
	REACT_NEW_SIDE=""
	REACT_NEW_ADDR=""
	if ! ctl_try repair get --name "$REACT_REP_NAME"; then
		case "$CTL_ERR" in
		*NOT_FOUND*)
			log "  repair $REACT_REP_NAME was finished before it could be read"
			return 0
			;;
		esac
		die "repair get --name $REACT_REP_NAME failed: ${CTL_ERR:-dnvctl exit code $CTL_RC}"
	fi
	assert_field "$CTL_OUT" '.repair.grp_id' "$REACT_GRP_ID" \
		"the worker's repair names group $REACT_GRP_ID"
	assert_field "$CTL_OUT" '.repair.bad_leg_id_list | join(",")' "$1" \
		"its one bad leg is leg $1"
	assert_field "$CTL_OUT" '.repair.new_leg_list | length' 1 \
		"it carries one new leg"
	assert_field "$CTL_OUT" '.repair.new_leg_list[0].side_list | length' 1 \
		"the new leg has exactly one side"
	REACT_NEW_LEG=$(jq_of "$CTL_OUT" '.repair.new_leg_list[0].leg_id')
	REACT_NEW_SIDE=$(jq_of "$CTL_OUT" '.repair.new_leg_list[0].side_list[0].side_id')
	REACT_NEW_ADDR=$(jq_of "$CTL_OUT" '.repair.new_leg_list[0].side_list[0].addr_port')
	case "$REACT_NEW_LEG:$REACT_NEW_SIDE" in
	*[!0-9:]* | :* | *: | 0:* | *:0)
		die "the worker's repair carries new leg '$REACT_NEW_LEG' with side '$REACT_NEW_SIDE'"
		;;
	esac
	log "  repair $REACT_REP_NAME reads $(jq_of "$CTL_OUT" '.repair.rep_stage'):" \
		"bad leg $1, new leg $REACT_NEW_LEG with side $REACT_NEW_SIDE on $REACT_NEW_ADDR"
}

# rx_start_refused <cntlr id> <grp id> <min applied revision>: the cntlr has
# applied the revision and its row of the group's mirror reads the mirror's
# refusal of its start (RX_START_LAST: the row's details).
RX_START_LAST=""
rx_start_refused() {
	local rev
	ca_inspect "$1" || return 1
	rev=$(jq_of "$CTL_OUT" '.applied_revision // "0"')
	case "$rev" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$rev" -ge "$3" ] || return 1
	RX_START_LAST=$(jq_of "$CTL_OUT" "(.cntlr_info.grp_id_to_mirror // {})[\"$2\"] // {} |
		\"\(.status // \"none\") \(.details // \"\")\"")
	case "$RX_START_LAST" in
	*"start refused"*) return 0 ;;
	esac
	return 1
}

# rx_leg_out <grp id> <leg id>: the primary's mirror of the group runs and
# holds the leg in no slot or in one that is out.
rx_leg_out() {
	ca_inspect "$PRIMARY_CNTLR_ID" || return 1
	[ "$(jq_of "$CTL_OUT" "(.cntlr_info.grp_id_to_mirror_info // {})[\"$1\"] // {} |
		.state == \"MIRROR_STATE_RUNNING\" and
		([(.slot_list // [])[] | select(.leg_id == \"$2\")] |
		(length == 0 or all(.state == \"MIRROR_SLOT_STATE_OUT\")))")" = true ]
}

# rx_pick_alone picks the first leg of slice 0's first data group whose one
# side is the only side of the pool on its disk node (react_leg_alone), into
# REACT_LEG_POS, REACT_LEG_ID, REACT_SIDE_ID and REACT_SIDE_ADDR; with a leg
# id to skip, another one. Dies when none is.
rx_pick_alone() { # [<leg id to skip>]
	local n i id
	n=$(sp_field "$COPY_GRP0.leg_list | length")
	case "$n" in
	'' | *[!0-9]*) die "slice 0's data group has leg_list length '$n'" ;;
	esac
	REACT_LEG_POS=-1
	for ((i = 0; i < n; i++)); do
		id=$(sp_field "$COPY_GRP0.leg_list[$i].leg_id")
		[ "$id" != "${1:-}" ] || continue
		react_leg_alone "$i" || continue
		REACT_LEG_POS=$i
		REACT_LEG_ID=$id
		REACT_SIDE_ID=$(sp_field "$COPY_GRP0.leg_list[$i].side_list[0].side_id")
		REACT_SIDE_ADDR=$(sp_field "$COPY_GRP0.leg_list[$i].side_list[0].addr_port")
		return 0
	done
	die "no leg of slice 0's first data group has a single side on a disk" \
		"node that carries exactly one side of $SP: a second side there" \
		"would give AR8 two legs to repair"
}

# rx_leg_repaired runs AR8's repair of leg REACT_LEG_ID (at REACT_LEG_POS) to
# its end, its disk node down: the worker's repair seen, read and finished,
# its new leg in the bad leg's place, the primary's own calls putting the new
# leg's controller into the mirror with wipe, the group whole on the primary.
rx_leg_repaired() { # <label>
	local started cnt want role
	REACT_REP_NAME=""
	REACT_REP_LAST=""
	wait_until "$WAIT_REACT" \
		"AR8 to create a repair of group $REACT_GRP_ID for leg $REACT_LEG_ID (side_unhealthy ${THR_SIDE}s or leg_unhealthy ${THR_LEG}s from the leg's health epoch)" \
		rx_rep_open "$REACT_LEG_POS" "$REACT_LEG_ID"
	react_unsteer
	if [ -n "$REACT_REP_NAME" ]; then
		react_rep_name_ok "$REACT_REP_NAME"
		rx_rep_read "$REACT_LEG_ID"
	fi
	REACT_REP_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the worker to move repair ${REACT_REP_NAME:-of group $REACT_GRP_ID} to STARTED and finish it: the new leg's side provisioned, the primary's mirror copies onto it, leg $REACT_LEG_ID leaves the group" \
		rx_rep_done "$REACT_LEG_POS" "$REACT_LEG_ID"
	started=$(worker_rep_started "$REACT_REP_MARK" "$REACT_GRP_ID")
	if [ -z "$REACT_REP_NAME" ]; then
		REACT_REP_NAME=${started%%$'\n'*}
		[ -n "$REACT_REP_NAME" ] ||
			die "leg $REACT_LEG_ID left the group, but the worker's log holds" \
				"no repair of group $REACT_GRP_ID moved to STARTED since $1"
		react_rep_name_ok "$REACT_REP_NAME"
	fi
	cnt=$(printf '%s\n' "$started" | grep -cxF -- "$REACT_REP_NAME" || true)
	assert_eq "$cnt" 1 \
		"the worker's repair stage moved records of $REACT_REP_NAME to STARTED since $1 (dnv-worker.md AR11)"
	sp_refresh
	sp_read_roles
	assert_field "$SP_JSON" "$COPY_GRP0.leg_list | length" "$LEGS" \
		"the group still has $LEGS leg(s)"
	want=$(sp_field "$COPY_GRP0.leg_list[$REACT_LEG_POS].leg_id")
	assert_ne "$want" "$REACT_LEG_ID" "the leg in the bad leg's position is a different leg"
	if [ -n "$REACT_NEW_LEG" ]; then
		assert_eq "$want" "$REACT_NEW_LEG" "and it is the repair's new leg"
	fi
	REACT_NEW_LEG=$want
	REACT_NEW_ADDR=$(sp_field "$COPY_GRP0.leg_list[$REACT_LEG_POS].side_list[0].addr_port")
	assert_ne "$REACT_NEW_ADDR" "$REACT_SIDE_ADDR" \
		"the new leg's side is not on the dead disk node"
	role=$(rc_cn_role "$PRIMARY_CN")
	rx_rpcs_name_leg "$(rc_tgt_rpcs "$role" agent 0 \
		dnv_mirror_add_leg dnv_mirror_replace_leg)" "$REACT_NEW_LEG" ||
		die "the primary's agent on cn$PRIMARY_CN logged no add or replace" \
			"with wipe of leg $REACT_NEW_LEG's controller"
	RX_GRP_LAST=""
	wait_until "$WAIT_PROVISION" \
		"group $REACT_GRP_ID's mirror on the primary to hold its $LEGS legs healthy" \
		rx_grp_whole "$PRIMARY_CNTLR_ID" "$REACT_GRP_ID" "$LEGS"
}

# --- step 5 -----------------------------------------------------------------
#
# AR8. One disk node of slice 0's first data group dies on both planes
# (rx_dn_down); the primary's mirror fails its leg, the worker repairs it
# with a fresh leg steered onto a disk node that carries no side
# (react_steer), the primary's mirror copies onto it, and the repair is
# finished: the bad leg leaves the group and its side is freed. The dead disk
# node comes back at the end, and its agent removes the side of the leg the
# pool no longer names, which the DN's dnv_tgt listing shows. No failover:
# a dead leg must not fail the primary over.
react_leg_repair() {
	if [ "$LEGS" -lt 2 ]; then
		log ""
		log "=== react step 05 (AR8 leg repair) SKIPPED: --legs $LEGS. A" \
			"group of one leg has no copy to repair from, so AR8 only logs it" \
			"(dnv-worker.md AR8) and an operator moves the data."
		return 0
	fi
	stage 05 "AR8: a disk node dies and the worker repairs its leg with a fresh leg"
	local before_vms before_primary before_failovers tag

	react_wait_no_repair
	sp_refresh
	sp_read_roles
	sp_totals
	before_primary=$PRIMARY_CNTLR_ID
	before_failovers=$(worker_failover_cnt)
	assert_eq "$(sp_field "$COPY_GRP0.grp_id")" "$REACT_GRP_ID" \
		"slice 0's first data group is still the one step 01 recorded"
	assert_field "$SP_JSON" "$COPY_GRP0.rep_name" "" \
		"group $REACT_GRP_ID has no repair before the kill"
	rx_pick_alone
	before_vms=$(sp_field \
		"$COPY_GRP0 | [.leg_list[] | .side_list[] | $SP_SIDE_VM] | unique | join(\",\")")
	REACT_REP_MARK=$(worker_log_mark)
	tag="dnv-e2e-react-repair-mark-$(hex16 "$CLUSTER_ID")"
	host_kmsg_mark 0 "$tag"
	log "  killing disk node $REACT_SIDE_ADDR, which carries side" \
		"$REACT_SIDE_ID of leg $REACT_LEG_ID (position $REACT_LEG_POS of" \
		"group $REACT_GRP_ID)"
	react_steer "$before_vms"
	rx_dn_down "$REACT_SIDE_ADDR"
	rx_leg_repaired "the kill"
	check_sha0 "after AR8 repaired leg $REACT_LEG_ID"
	host_kmsg_clean 0 "$tag" "across the repair of leg $REACT_LEG_ID"

	rx_dn_up "$REACT_SIDE_ADDR"
	wait_until "$WAIT_PROVISION" \
		"the returned disk node to remove the leg subsystem of leg $REACT_LEG_ID, which the pool no longer names" \
		rx_leg_subsys_gone "$REACT_LEG_ID"
	sp_refresh
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$before_primary" \
		"the primary after AR8 is the one the stage started with (a dead leg must not fail the primary over)"
	assert_eq "$(worker_failover_cnt)" "$before_failovers" \
		"the worker's applied failovers across the stage"
}

# react_dead_watch is step 6's watch, every poll: slice 0's first data group
# keeps the leg_list it had before the kills and names no repair. It dies
# the moment either moved: no leg of the group is reachable, so AR8 may
# create no repair of it (dnv-worker.md AR8). True once the watch has run to
# REACT_DEAD_UNTIL.
react_dead_watch() {
	local legs rep
	ctl_try sp get || return 1
	legs=$(jq_of "$CTL_OUT" "[$COPY_GRP0.leg_list[].leg_id] | tojson")
	rep=$(jq_of "$CTL_OUT" "$COPY_GRP0.rep_name")
	[ "$legs" = "$REACT_DEAD_LEGS" ] ||
		die "group $REACT_GRP_ID's legs moved from $REACT_DEAD_LEGS to $legs" \
			"while both its disk nodes were down"
	[ -z "$rep" ] ||
		die "the worker created repair '$rep' of group $REACT_GRP_ID while" \
			"both its disk nodes were down: no leg is there to copy from"
	[ "$SECONDS" -ge "$REACT_DEAD_UNTIL" ]
}

# --- step 6 -----------------------------------------------------------------
#
# AR8 on a group with no live leg. Both disk nodes of slice 0's first data
# group die, back to back (rx_dn_down: each agent killed, each listener
# cut). The primary's mirror of the group loses its last leg, and with it
# the pool's lease, which freezes every mirror of the pool there
# (dataplane.md DP23, the lease); the primary is deposed and the worker may
# fail the pool over, which this step counts and logs and does not forbid.
# What it asserts is AR8's rule: no repair of the group is created while no
# leg of it is reachable, for REACT_DEAD_PASSES passes past the side and leg
# thresholds.
# Then the disk node that died last comes back; the pool's primary starts
# the group's mirror from its leg, and the worker repairs the other leg with
# a fresh leg, steered off the group's machines' sides, which the primary's
# mirror copies whole. The disk node that died first comes back last, and
# its agent removes the side the pool no longer names. host0 reads its data
# once the pool serves again.
react_dead_grp() {
	if [ "$LEGS" -lt 2 ]; then
		log ""
		log "=== react step 06 (AR8 on a group with no live leg) SKIPPED:" \
			"--legs $LEGS: a group of one leg has no second leg to come back"
		return 0
	fi
	stage 06 "AR8: both disk nodes of a group die, and no repair is created until one returns"
	local a b la fos before_vms thr l_down l_back tag

	react_wait_no_repair
	sp_refresh
	sp_read_roles
	sp_totals
	assert_eq "$(sp_field "$COPY_GRP0.grp_id")" "$REACT_GRP_ID" \
		"slice 0's first data group is still the one step 01 recorded"
	REACT_DEAD_LEGS=$(sp_field "[$COPY_GRP0.leg_list[].leg_id] | tojson")
	rx_pick_alone
	a=$REACT_SIDE_ADDR
	la=$REACT_LEG_ID
	rx_pick_alone "$REACT_LEG_ID"
	b=$REACT_SIDE_ADDR
	fos=$(worker_failover_cnt)
	REACT_DEAD_MARK=$(worker_log_mark)
	tag="dnv-e2e-react-dead-mark-$(hex16 "$CLUSTER_ID")"
	host_kmsg_mark 0 "$tag"
	log "  group $REACT_GRP_ID's legs $REACT_DEAD_LEGS; killing disk node $a," \
		"then $b"
	l_down=$(ls_now) || die "the lane's clock could not be read"
	rx_dn_down "$a"
	# The first leg leaves the mirror before the second dies: the mirror
	# excludes a failed leg by a superblock on the legs left (its lease probe
	# finds it), so the leg that dies last names itself the one to start
	# from; both gone at once leave no leg the mirror may start from alone
	# (a forced start's case, step 07).
	wait_until "$WAIT_HOST" \
		"the primary's mirror of group $REACT_GRP_ID to hold leg $la out before $b dies" \
		rx_leg_out "$REACT_GRP_ID" "$la"
	rx_dn_down "$b"

	thr=$THR_SIDE
	[ "$THR_LEG" -le "$thr" ] || thr=$THR_LEG
	REACT_DEAD_UNTIL=$((SECONDS + thr + REACT_DEAD_PASSES * DEFAULT_HC_INTERVAL))
	wait_until "$((thr + REACT_DEAD_PASSES * DEFAULT_HC_INTERVAL + WAIT_SHORT))" \
		"the watch of group $REACT_GRP_ID to run ${REACT_DEAD_PASSES} passes past the larger of side_unhealthy ${THR_SIDE}s and leg_unhealthy ${THR_LEG}s with no repair" \
		react_dead_watch
	log "  no repair of group $REACT_GRP_ID while both its disk nodes were" \
		"down; the worker applied $(($(worker_failover_cnt) - fos))" \
		"failover(s) meanwhile (the pool's lease went with the group's last leg)"

	# The one that died last comes back; then AR8 repairs the other leg.
	sp_refresh
	sp_read_roles
	before_vms=$(sp_field \
		"$COPY_GRP0 | [.leg_list[] | .side_list[] | $SP_SIDE_VM] | unique | join(\",\")")
	REACT_REP_MARK=$(worker_log_mark)
	REACT_SIDE_ADDR=$a
	REACT_LEG_ID=$(sp_field "[$COPY_GRP0.leg_list[] | select(.side_list[0].addr_port == \"$a\") | .leg_id] | first")
	REACT_LEG_POS=$(sp_field "[$COPY_GRP0.leg_list[].leg_id] | index(\"$REACT_LEG_ID\")")
	react_steer "$before_vms"
	rx_dn_up "$b"
	l_back=$(ls_now) || die "the lane's clock could not be read"
	sp_refresh
	sp_read_roles
	rx_leg_repaired "disk node $b came back"
	log "  $(ls_pause "react: group $REACT_GRP_ID with no live leg, to its first disk node back" "$l_down" "$l_back")"
	check_sha0 "after the group with no live leg was repaired"
	host_kmsg_clean 0 "$tag" "across the group with no live leg"
	rx_dn_up "$a"
	wait_until "$WAIT_PROVISION" \
		"the disk node that died first to remove the leg subsystem of leg $REACT_LEG_ID" \
		rx_leg_subsys_gone "$REACT_LEG_ID"
}

# rx_fill_in_flight dies unless group <grp id>'s mirror on role <role>'s
# dnv_tgt still fills a leg (state filling, fill.done below fill.total) at
# the pool's own rate, REACT_FILL_RATE MiB/s (the react case's pool is
# created with it: setup.sh's sp_shape), so that the stage's fault meets the
# copy in flight. A fill that ended first would make the stage another one
# (react 07b: a group whose last leg dies beside a whole new leg; react 10:
# a replace that never met the fault), so it fails here, naming the fill,
# rather than in a later wait. It logs the fill's progress.
rx_fill_in_flight() { # <role> <grp id> <what>
	local m g rate prog
	m=$(rc_pool_mirrors "$1") || die "$1: dnv_mirror_get failed $3"
	g="-$(hex16 "$2")"
	rate=$(printf '%s' "$m" | "$JQ" -r --arg g "$g" \
		'[.[] | select(.name | endswith($g)) | .rate_mib_s] | first // "none"')
	prog=$(printf '%s' "$m" | "$JQ" -r --arg g "$g" \
		'[.[] | select(.name | endswith($g)) | .legs[] | select(.state == "filling")
		 | "slot \(.slot) \(.fill.done // 0)/\(.fill.total // 0)"] | join(", ")')
	log "  group $2's mirror on $1 $3: rate ${rate} MiB/s, filling: ${prog:-none}"
	[ "$rate" = "$REACT_FILL_RATE" ] ||
		die "group $2's mirror on $1 fills at rate '$rate' $3, not the pool's" \
			"$REACT_FILL_RATE MiB/s (sp create --fill-rate-mib-s)"
	printf '%s' "$m" | "$JQ" -e --arg g "$g" \
		'[.[] | select(.name | endswith($g)) | .legs[]
		  | select(.state == "filling" and (.fill.done // 0) < (.fill.total // 0))]
		 | length > 0' >/dev/null ||
		die "the fill of group $2's new leg on $1 is no longer in flight $3" \
			"(filling: ${prog:-none}): the stage's fault would not meet it"
}

# rx_mark_of prints the forced-start mark slice 0's first data group shows in
# `sp get` <json>, "<leg id>@<revision>", or "none".
rx_mark_of() { # <json>
	jq_of "$1" "$COPY_GRP0.forced_start | if . == null then \"none\" else \"\(.leg_id)@\(.revision)\" end"
}

# rx_mark_gone is true once the worker has cleared the forced start's mark
# (dnv-worker.md AR13).
rx_mark_gone() {
	ctl_try sp get || return 1
	[ "$(rx_mark_of "$CTL_OUT")" = none ]
}

# rx_fs_settled is step 7's last wait: true once group <grp id>'s mirror on
# the primary holds its legs healthy. A leg the lineage rule holds (the
# primary's held_leg_list) gets the operator's confirmation of its wipe on
# the way (ConfirmLegWipe, with the forced start's term and generation the
# report gives), after which the agent removes the leg and adds it with
# wipe (the leg step, cnagent.md CN43).
REACT_FS_CONFIRMED=""
rx_fs_settled() { # <grp id>
	local held leg term gen
	sp_read_roles_quiet || return 1
	ctl_try cntlr inspect --id "$PRIMARY_CNTLR_ID" || return 1
	held=$(jq_of "$CTL_OUT" "[(.cntlr_info.held_leg_list // [])[]
		| select(.grp_id == \"$1\") | \"\(.leg_id) \(.forced_term) \(.forced_generation)\"] | first // empty")
	if [ -n "$held" ]; then
		read -r leg term gen <<<"$held"
		case " $REACT_FS_CONFIRMED " in
		*" $leg@$term@$gen "*) ;;
		*)
			log "  the lineage rule holds leg $leg (forced term $term," \
				"generation $gen): the operator confirms its wipe"
			ctl_ok group confirm-wipe --grp "$1" --leg "$leg" \
				--forced-term "$term" --forced-generation "$gen"
			REACT_FS_CONFIRMED="$REACT_FS_CONFIRMED $leg@$term@$gen"
			;;
		esac
		return 1
	fi
	rx_grp_whole "$PRIMARY_CNTLR_ID" "$1" "$LEGS"
}

# sp_read_roles_quiet is sp_refresh's read for a poll: false on a refused
# read, the roles read otherwise.
sp_read_roles_quiet() {
	ctl_try sp get || return 1
	SP_JSON=$CTL_OUT
	sp_read_roles
}

# rx_mirror_down is true once group <grp id>'s mirror on the primary of role
# <role> does not run: gone, frozen, or its lease no longer held.
rx_mirror_down() { # <role> <grp id>
	local m
	m=$(rc_pool_mirrors "$1") || return 1
	[ "$(printf '%s' "$m" | "$JQ" -r --arg g "-$(hex16 "$2")" \
		'[.[] | select((.name | endswith($g)) and .state == "running"
		              and (.lease.held // false))] | length')" = 0 ]
}

# --- step 7 -----------------------------------------------------------------
#
# A FORCED START FROM THE LEG THAT HOLDS THE DATA (architecture.md, Repairs,
# ForceStartGroup; Repair, Forced start), on slice 0's first data group,
# which holds the first stripe of $TD0 and of $TD_REACT, so host0's reads go
# through it.
#
# THE FAULT. The level goes to NO_MIRROR, where the mirrors stop in order,
# their legs attached, reactions stop (dnv-worker.md AR3) and hosts wait;
# each leg's superblock then names both legs healthy. One leg's disk node (B)
# dies. Back at NO_STORE, where the mirrors are built and reactions still
# stop, the primary starts the group's mirror from the other leg (A) and the
# mirror refuses: its newest superblock calls B healthy, and B is missing.
# A primary that lost the pool's lease instead (a group's last leg dying
# under a running mirror) is deposed and holds no leg, and at these levels
# no reaction gives it a new term: the gateway could read no superblock
# there, so the forced start is met where the product's operator meets it,
# a primary that holds the legs and cannot start the mirror.
#
# THE CALL. While the mirror runs the forced start is refused, and so is a
# forced start from B, whose superblock the primary cannot read. The
# operator names A (dnvctl group force-start); the gateway's dry run reads A
# and gives the primary a new term with the forced start's mark; the
# primary's agent records the attempt and starts the mirror from A with
# force, which its own call shows (dnv_mirror_start with force), and the
# mirror reports forced at that term. The primary reports the forced start
# at the mark's revision (grp_id_to_forced_term); from that report the
# worker clears the mark and keeps the term as the group's forced_term, the
# floor of its later ordinary starts, which the failovers of steps 12 and 13
# start under (AR13). B's
# disk node comes back; B, written by another lineage now, is removed and
# added with wipe, after the operator confirms its wipe if the lineage rule
# holds it (ConfirmLegWipe), and filled from A. The level goes back to
# READWRITE and the group ends whole. host0 reads its data unchanged. The
# same primary throughout, and no failover across the step.
react_fs_data_leg() {
	if [ "$LEGS" -lt 2 ]; then
		log ""
		log "=== react step 07 (a forced start from the data leg) SKIPPED:" \
			"--legs $LEGS: a group of one leg has no other leg to start its mirror from"
		return 0
	fi
	stage 07 "a forced start: the mirrors stopped in order, one leg's disk node dies, the mirror will not start without it, the operator names the other leg, and the mirror starts from it alone"
	local before_primary before_failovers role rec n term tag rev

	react_wait_no_repair
	sp_refresh
	sp_read_roles
	sp_totals
	before_primary=$PRIMARY_CNTLR_ID
	before_failovers=$(worker_failover_cnt)
	role=$(rc_cn_role "$PRIMARY_CN")
	assert_eq "$(sp_field "$COPY_GRP0.grp_id")" "$REACT_GRP_ID" \
		"slice 0's first data group is still the one step 01 recorded"
	assert_field "$SP_JSON" "$COPY_GRP0.forced_start" null \
		"group $REACT_GRP_ID carries no forced-start mark before the step"
	rx_pick_alone
	REACT_FS_BAD=$REACT_LEG_ID
	REACT_FS_BAD_ADDR=$REACT_SIDE_ADDR
	rx_pick_alone "$REACT_FS_BAD"
	REACT_FS_DATA=$REACT_LEG_ID
	REACT_FS_DATA_ADDR=$REACT_SIDE_ADDR
	log "  group $REACT_GRP_ID: leg $REACT_FS_DATA ($REACT_FS_DATA_ADDR) holds" \
		"the data through the step; leg $REACT_FS_BAD ($REACT_FS_BAD_ADDR) dies"
	ctl_fail FAILED_PRECONDITION group force-start \
		--grp "$REACT_GRP_ID" --leg "$REACT_FS_DATA"
	sp_refresh
	assert_field "$SP_JSON" "$COPY_GRP0.forced_start" null \
		"the refused forced start left no mark"
	tag="dnv-e2e-react-fs-mark-$(hex16 "$CLUSTER_ID")"
	host_kmsg_mark 0 "$tag"

	ops_set_level NO_MIRROR
	rx_dn_down "$REACT_FS_BAD_ADDR"
	log ""
	log "  --- sp_level NO_STORE"
	ctl_ok sp set-level --level NO_STORE
	sp_refresh
	rev=$(sp_field '.sp_rev.revision')
	RX_START_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the primary to apply revision $rev and be refused group $REACT_GRP_ID's start without leg $REACT_FS_BAD" \
		rx_start_refused "$PRIMARY_CNTLR_ID" "$REACT_GRP_ID" "$rev"
	log "  group $REACT_GRP_ID on the primary: $RX_START_LAST"

	REACT_FS_MARK_REV=""
	REACT_FS_CN_MARK=$(rc_log_mark "$role" agent)
	ctl_fail FAILED_PRECONDITION group force-start \
		--grp "$REACT_GRP_ID" --leg "$REACT_FS_BAD"
	log "  the forced start from leg $REACT_FS_BAD, whose disk node is down, was refused: $CTL_ERR"
	ctl_ok group force-start --grp "$REACT_GRP_ID" --leg "$REACT_FS_DATA"
	sp_refresh
	rec=$(rx_mark_of "$SP_JSON")
	case "$rec" in
	"$REACT_FS_DATA@"*) REACT_FS_MARK_REV=${rec#*@} ;;
	*) die "group $REACT_GRP_ID shows the forced-start mark '$rec', want leg $REACT_FS_DATA's" ;;
	esac
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$before_primary" \
		"the forced start re-promotes the same primary under a new term"
	term=$(cntlr_field_of "$SP_JSON" "$PRIMARY_CNTLR_ID" primary_revision)
	log "  the forced start's mark is at revision $REACT_FS_MARK_REV; the pool's term is $term"

	wait_until "$WAIT_PROVISION" \
		"the primary's agent to start group $REACT_GRP_ID's mirror with force" \
		rx_forced_logged "$role" "$REACT_FS_CN_MARK" "$REACT_GRP_ID"
	wait_until "$WAIT_PROVISION" \
		"group $REACT_GRP_ID's mirror to run forced at term $term on the primary" \
		rx_mirror_forced "$PRIMARY_CNTLR_ID" "$REACT_GRP_ID" "$term"
	wait_until "$WAIT_PROVISION" \
		"the worker to clear the forced start's mark (dnv-worker.md AR13)" \
		rx_mark_gone
	ctl_ok cntlr inspect --id "$PRIMARY_CNTLR_ID"
	assert_field "$CTL_OUT" ".cntlr_info.grp_id_to_forced_term[\"$REACT_GRP_ID\"]" \
		"$REACT_FS_MARK_REV" \
		"the primary reports its forced start of group $REACT_GRP_ID at the mark's revision"
	sp_refresh
	assert_field "$SP_JSON" "$COPY_GRP0.forced_term" "$REACT_FS_MARK_REV" \
		"group $REACT_GRP_ID keeps the forced start's term, the floor of its later starts"

	rx_dn_up "$REACT_FS_BAD_ADDR"
	REACT_FS_CONFIRMED=""
	RX_GRP_LAST=""
	wait_until "$WAIT_BUILD" \
		"group $REACT_GRP_ID to end whole on the primary, every leg the lineage rule holds confirmed" \
		rx_fs_settled "$REACT_GRP_ID"
	ops_set_level READWRITE
	react_wait_no_repair
	check_sha0 "after the forced start from leg $REACT_FS_DATA, the leg that held the data"
	react_wait_chunks 0 "$(host_dev "$UUID2")" "$BASELINE_MIB" 1 1 \
		"$REACT_PAT2_SHA" "$WAIT_HOST" \
		"host0 to read back step 3's pattern over ns 2 after the forced start"
	host_kmsg_clean 0 "$tag" "across the forced start"
	sp_refresh
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$before_primary" \
		"the primary after the step is the one it started with"
	n=$(worker_failover_cnt)
	assert_eq "$n" "$before_failovers" "the worker's applied failovers across the step"
}

# rx_forced_logged is true once the agent of role <role> logged, after line
# <mark>, a dnv_mirror_start with force of group <grp id>'s mirror that
# succeeded; a forced start's dry run (dry_run, which the gateway's planning
# read asks of the primary) is no start.
rx_forced_logged() { # <role> <mark> <grp id>
	local recs
	recs=$(rc_tgt_rpcs "$1" agent "$2" dnv_mirror_start)
	[ "$(printf '%s\n' "$recs" | "$JQ" -s -r --arg g "-ca-$(rc_sp_hex)-$(hex16 "$3")" \
		'[.[] | select((.params.name // "" | endswith($g)) and .params.force == true
		              and (.params.dry_run // false) == false
		              and .error == null)] | length > 0')" = true ]
}

# rx_mirror_forced is true once group <grp id>'s mirror on cntlr <id> runs,
# started with force, at term <term> (its typed status).
rx_mirror_forced() { # <cntlr id> <grp id> <term>
	local m
	m=$(rx_grp_mirror "$1" "$2") || return 1
	[ "$(printf '%s' "$m" | "$JQ" -r --arg t "$3" \
		'.state == "MIRROR_STATE_RUNNING" and .forced == true and (.term // "") == $t')" = true ]
}

# rx_df_failed_over is true once group <grp id>'s mirror on role <role>'s
# dnv_tgt, the old primary's, does not run (rx_mirror_down) and the pool's
# term, its primary's primary_revision, is past <term>. It reads the roles
# anew (sp_read_roles_quiet), logs the primary and its term as they change,
# and leaves the pool's revision of that read in RX_DF_REV.
RX_DF_REV=""
RX_DF_LAST=""
rx_df_failed_over() { # <role> <grp id> <term>
	local t sig
	rx_mirror_down "$1" "$2" || return 1
	sp_read_roles_quiet || return 1
	t=$(cntlr_field_of "$SP_JSON" "$PRIMARY_CNTLR_ID" primary_revision)
	case "$t" in
	'' | *[!0-9]*) return 1 ;;
	esac
	sig="the pool's primary is cntlr $PRIMARY_CNTLR_ID on cn$PRIMARY_CN at term $t"
	if [ "$sig" != "$RX_DF_LAST" ]; then
		RX_DF_LAST=$sig
		log "  $sig"
	fi
	[ "$t" -gt "$3" ] || return 1
	RX_DF_REV=$(sp_field '.sp_rev.revision')
}

# rx_df_refused is rx_start_refused on the pool's primary as `sp get` names
# it at each poll: the role can move while the group cannot start.
rx_df_refused() { # <grp id> <min applied revision>
	sp_read_roles_quiet || return 1
	rx_start_refused "$PRIMARY_CNTLR_ID" "$1" "$2"
}

# rx_df_started is true once the pool's primary, as `sp get` names it at each
# poll, runs group <grp id>'s mirror from an ordinary start: running, not
# forced (its typed status). It logs the mirror as it changes.
rx_df_started() { # <grp id>
	local m sig
	sp_read_roles_quiet || return 1
	m=$(rx_grp_mirror "$PRIMARY_CNTLR_ID" "$1") || return 1
	sig="group $1 on cntlr $PRIMARY_CNTLR_ID: $(printf '%s' "$m" | "$JQ" -r \
		'"\(.state // "MIRROR_STATE_NONE"), forced \(.forced // false), term \(.term // "none")"')"
	if [ "$sig" != "$RX_DF_LAST" ]; then
		RX_DF_LAST=$sig
		log "  $sig"
	fi
	[ "$(printf '%s' "$m" | "$JQ" -r \
		'.state == "MIRROR_STATE_RUNNING" and (.forced // false) == false')" = true ]
}

# rx_df_served is true once the pool's primary, as `sp get` names it at each
# poll, serves its term (rc_term_served).
rx_df_served() {
	local t
	sp_read_roles_quiet || return 1
	t=$(cntlr_field_of "$SP_JSON" "$PRIMARY_CNTLR_ID" primary_revision)
	rc_term_served "$PRIMARY_CNTLR_ID" "$t"
}

# --- step 7b ----------------------------------------------------------------
#
# THE DOUBLE FAULT UNDER THE WORKER AND THE GATEWAY (architecture.md, Repair;
# e2e_integtest.md, The cases), on slice 0's first data group at the
# read-write level, where every reaction runs: the leg that keeps the group's
# data dies in the middle of a repair's copy. The leg that dies first (B)
# and the leg that keeps the data (A) are picked as step 7 picks its two
# (rx_pick_alone). The witness is the first MiB of ns 2 ($TD_REACT): that
# stripe lies in this group, it holds REACT_PAT since step 2, and no snapshot
# shares it, so a write over it stays there.
#
# THE FAULTS. B's disk node dies (rx_dn_down), and host0 writes a pattern of
# the step's own, P2, over the witness and reads it back, so that A alone
# holds it; no write loop runs in the step. The worker repairs B with a
# fresh leg (C), steered onto a disk node that carries no side as step 5
# steers its repair; once the primary's mirror fills C and the repair reads
# STARTED, A's disk node dies with the fill in flight. The group's last
# healthy leg is gone, and with it the pool's lease: the group's mirror goes
# down on the old primary and the pool fails over. The primary of the new
# term attaches C alone, which holds no record of the group, and the start of
# the group's mirror is refused. A primary that does not serve its term
# within the react set's cntlr threshold is judged unhealthy and the role can
# move again (dnv-worker.md HL10), so every wait from the failover on reads
# the primary anew. The failovers are logged and not counted against the
# step.
#
# THE GUARD. With no mark written, the gateway refuses a forced start from
# A, whose superblock the primary cannot read, and one from B by name, the
# bad leg of a STARTED repair (architecture.md, Repairs, ForceStartGroup);
# the dry run of a start from C (`group inspect --leg`) is logged, not
# judged.
#
# THE RETURN. A's disk node comes back: the group's mirror starts from A by
# itself, from an ordinary start, not forced, the primary serves, host0
# reads P2, which A alone held, and the group still carries no mark. B's
# disk node comes back, the repair ends with C in B's place, the group is
# whole, B's subsystem is removed, and REACT_PAT goes back over the witness,
# which step 10 reads.
#
# A forced start with an override where A never comes back is the lab's
# (lab.data_forced_start, part b): it loses writes by the operator's choice,
# and its end state, a returned leg the mirror compares over or holds, is
# the lineage rule's.
react_fs_double_fault() {
	if [ "$LEGS" -lt 2 ]; then
		log ""
		log "=== react step 07b (the double fault under the worker) SKIPPED:" \
			"--legs $LEGS: a group of one leg has no other leg to die first"
		return 0
	fi
	if [ "$LEGS" -gt 2 ]; then
		log ""
		log "=== react step 07b (the double fault under the worker) SKIPPED:" \
			"--legs $LEGS: the group's other legs stay healthy when the leg" \
			"that keeps the data dies, so the group never waits"
		return 0
	fi
	stage 07b "the double fault under the worker: one leg's disk node dies, the worker repairs its leg, the leg that keeps the data dies in the copy, the pool fails over and the group waits, the gateway refuses the forced starts, and the group starts from the data leg by itself once it is back"
	local a a_addr b b_addr b_pos c role0 term0 fos dev st p2 p2sha before_vms tag

	react_wait_no_repair
	sp_refresh
	sp_read_roles
	fos=$(worker_failover_cnt)
	assert_eq "$(sp_field "$COPY_GRP0.grp_id")" "$REACT_GRP_ID" \
		"slice 0's first data group is still the one step 01 recorded"
	assert_field "$SP_JSON" "$COPY_GRP0.forced_start" null \
		"group $REACT_GRP_ID carries no forced-start mark before the step"
	rx_pick_alone
	b=$REACT_LEG_ID
	b_addr=$REACT_SIDE_ADDR
	b_pos=$REACT_LEG_POS
	rx_pick_alone "$b"
	a=$REACT_LEG_ID
	a_addr=$REACT_SIDE_ADDR
	log "  group $REACT_GRP_ID: leg $a ($a_addr) keeps the data; leg $b" \
		"($b_addr, position $b_pos) dies first"
	dev=$(host_dev "$UUID2")
	st=$(react_chunk_sha 0 "$REACT_PAT" 1 0 0) ||
		die "host0: digesting one chunk of the strided reference failed"
	react_wait_chunks 0 "$dev" 1 1 0 "$st" "$WAIT_HOST" \
		"host0 to read the first MiB of ns 2, the step's witness, as REACT_PAT"
	tag="dnv-e2e-react-dfault-mark-$(hex16 "$CLUSTER_ID")"
	host_kmsg_mark 0 "$tag"

	# B dies, and P2 lands on A alone.
	before_vms=$(sp_field \
		"$COPY_GRP0 | [.leg_list[] | .side_list[] | $SP_SIDE_VM] | unique | join(\",\")")
	react_steer "$before_vms"
	rx_dn_down "$b_addr"
	wait_until "$WAIT_HOST" \
		"the primary's mirror of group $REACT_GRP_ID to hold leg $b out" \
		rx_leg_out "$REACT_GRP_ID" "$b"
	p2="$WORK/pattern-dfault"
	host_make_pattern 0 "$p2" 1
	p2sha=$(host_sha_range 0 "$p2" 1) ||
		die "host0: digesting the step's pattern P2 failed"
	host_write_range 0 "$p2" "$dev" 1 0
	host_wait_sha 0 "$dev" 1 "$p2sha" "$WAIT_HOST" \
		"host0 to read P2 back over the witness, from leg $a alone"

	# The worker's repair of B, and its copy onto the fresh leg C.
	REACT_REP_NAME=""
	REACT_REP_LAST=""
	wait_until "$WAIT_REACT" \
		"AR8 to create a repair of group $REACT_GRP_ID for leg $b (side_unhealthy ${THR_SIDE}s or leg_unhealthy ${THR_LEG}s from the leg's health epoch)" \
		rx_rep_open "$b_pos" "$b"
	react_unsteer
	[ -n "$REACT_REP_NAME" ] ||
		die "leg $b left group $REACT_GRP_ID before its repair could be" \
			"read: the copy the step's second fault must meet is over"
	react_rep_name_ok "$REACT_REP_NAME"
	rx_rep_read "$b"
	c=$REACT_NEW_LEG
	[ -n "$c" ] ||
		die "repair $REACT_REP_NAME was finished before it could be read:" \
			"the copy the step's second fault must meet is over"
	RX_GRP_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the primary's mirror to fill leg $c, the new leg of repair $REACT_REP_NAME" \
		rx_slot_is "$PRIMARY_CNTLR_ID" "$REACT_GRP_ID" "$c" \
		MIRROR_SLOT_STATE_FILLING
	wait_until "$WAIT_PROVISION" \
		"the worker to move repair $REACT_REP_NAME to STARTED, the stage at which the gateway refuses a forced start from its bad leg" \
		rx_rep_stage_is "$REACT_REP_NAME" REP_STAGE_STARTED
	sp_refresh
	sp_read_roles
	role0=$(rc_cn_role "$PRIMARY_CN")
	term0=$(cntlr_field_of "$SP_JSON" "$PRIMARY_CNTLR_ID" primary_revision)
	case "$term0" in
	'' | *[!0-9]* | 0) die "the primary cntlr $PRIMARY_CNTLR_ID reads primary_revision '$term0'" ;;
	esac

	# A dies in the copy: the group's last healthy leg.
	rx_fill_in_flight "$role0" "$REACT_GRP_ID" "before leg $a's disk node dies"
	rx_dn_down "$a_addr"
	log "  the primary cntlr $PRIMARY_CNTLR_ID on cn$PRIMARY_CN served term" \
		"$term0 when leg $a's disk node died"
	RX_DF_LAST=""
	wait_until "$WAIT_REACT" \
		"group $REACT_GRP_ID's mirror to go down on $role0, the old primary, and the pool to fail over past term $term0" \
		rx_df_failed_over "$role0" "$REACT_GRP_ID" "$term0"
	log "  the worker applied $(($(worker_failover_cnt) - fos)) failover(s)" \
		"since the step began"
	RX_START_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the primary of the new term to be refused group $REACT_GRP_ID's start: the one leg it attaches, leg $c, holds no record of the group" \
		rx_df_refused "$REACT_GRP_ID" "$RX_DF_REV"
	log "  group $REACT_GRP_ID on cntlr $PRIMARY_CNTLR_ID: $RX_START_LAST"

	# The gateway's guard, with no mark written.
	ctl_fail FAILED_PRECONDITION group force-start \
		--grp "$REACT_GRP_ID" --leg "$a"
	log "  the forced start from leg $a, whose disk node is down, was refused: $CTL_ERR"
	ctl_fail_grep FAILED_PRECONDITION "leg $b is the bad leg of the repair" \
		group force-start --grp "$REACT_GRP_ID" --leg "$b"
	log "  the forced start from leg $b, the bad leg of a STARTED repair, was refused: $CTL_ERR"
	sp_refresh
	assert_eq "$(rx_mark_of "$SP_JSON")" none \
		"the refused forced starts left group $REACT_GRP_ID no mark"
	if ctl_try group inspect --grp "$REACT_GRP_ID" --leg "$c"; then
		log "  the dry run of a forced start from leg $c (not judged):" \
			"$(jq_of "$CTL_OUT" 'tojson')"
	else
		log "  the dry run of a forced start from leg $c (not judged) was" \
			"refused: ${CTL_ERR:-dnvctl exit code $CTL_RC}"
	fi

	# A comes back, and the group starts from it by itself.
	rx_dn_up "$a_addr"
	RX_DF_LAST=""
	wait_until "$WAIT_BUILD" \
		"group $REACT_GRP_ID's mirror to run on the pool's primary from an ordinary start, not forced, once leg $a is back" \
		rx_df_started "$REACT_GRP_ID"
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" "the pool's primary to serve its term" \
		rx_df_served
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID2" optimized
	host_wait_sha 0 "$dev" 1 "$p2sha" "$WAIT_HOST" \
		"host0 to read P2, which leg $a alone held, back over the witness"
	sp_refresh
	assert_eq "$(rx_mark_of "$SP_JSON")" none \
		"group $REACT_GRP_ID carries no forced-start mark: its mirror started by itself"

	# B comes back, the repair ends, and the witness gets REACT_PAT again.
	rx_dn_up "$b_addr"
	react_wait_no_repair
	sp_refresh
	sp_read_roles
	assert_jq "$SP_JSON" \
		"[$COPY_GRP0.leg_list[].leg_id | select(. == \"$b\")] | length == 0" \
		"leg $b, the repair's bad leg, left group $REACT_GRP_ID"
	assert_field "$SP_JSON" "$COPY_GRP0.leg_list[$b_pos].leg_id" "$c" \
		"leg $c, the repair's new leg, took leg $b's place"
	RX_GRP_LAST=""
	wait_until "$WAIT_PROVISION" \
		"group $REACT_GRP_ID's mirror on the primary to hold its $LEGS legs healthy" \
		rx_grp_whole "$PRIMARY_CNTLR_ID" "$REACT_GRP_ID" "$LEGS"
	wait_until "$WAIT_PROVISION" \
		"the returned disk node of leg $b to remove its leg subsystem" \
		rx_leg_subsys_gone "$b"
	check_sha0 "after the double fault"
	host_write_range 0 "$REACT_PAT" "$dev" 1 0
	react_wait_chunks 0 "$dev" 1 1 0 "$st" "$WAIT_HOST" \
		"host0 to read REACT_PAT back over the witness, which step 10 reads"
	host_kmsg_clean 0 "$tag" "across the double fault"
	log "  the worker applied $(($(worker_failover_cnt) - fos)) failover(s)" \
		"across the step"
}

# rx_oic_held is true once the worker's repair of slice 0's first data group
# stays CREATED with its new leg's side provisioned: the primary cannot
# attach the new leg, whose disk node's listener is cut, so it never holds a
# slot and the repair never starts. It leaves the repair's name in
# REACT_REP_NAME.
rx_oic_held() {
	local rep st prov
	ctl_try sp get || return 1
	rep=$(jq_of "$CTL_OUT" "$COPY_GRP0.rep_name")
	[ -n "$rep" ] || return 1
	REACT_REP_NAME=$rep
	ctl_try repair get --name "$rep" || return 1
	st=$(jq_of "$CTL_OUT" '.repair.rep_stage')
	prov=$(jq_of "$CTL_OUT" '.repair.new_leg_list[0].side_list[0].provisioned')
	if [ "repair $rep $st provisioned $prov" != "$REACT_REP_LAST" ]; then
		REACT_REP_LAST="repair $rep $st provisioned $prov"
		log "  $REACT_REP_LAST"
	fi
	case "$st" in
	REP_STAGE_STARTED)
		die "the worker's repair $rep started: its new leg reached the primary" \
			"through a cut listener"
		;;
	esac
	[ "$prov" = true ]
}

# rx_rep_stage_is is true once repair <name> reads stage <stage>, or is gone
# when <stage> is GONE.
rx_rep_stage_is() { # <name> <stage>
	if ! ctl_try repair get --name "$1"; then
		case "$CTL_ERR" in
		*NOT_FOUND*) [ "$2" = GONE ] ;;
		*) return 1 ;;
		esac
		return
	fi
	[ "$(jq_of "$CTL_OUT" '.repair.rep_stage')" = "$2" ]
}

# rx_oic_watch is step 9's watch past the hold: the group keeps its legs and
# names no repair while its flag stands. True once it has run to
# REACT_OIC_UNTIL.
rx_oic_watch() {
	local legs rep flag
	ctl_try sp get || return 1
	legs=$(jq_of "$CTL_OUT" "[$COPY_GRP0.leg_list[].leg_id] | tojson")
	rep=$(jq_of "$CTL_OUT" "$COPY_GRP0.rep_name")
	flag=$(jq_of "$CTL_OUT" "$COPY_GRP0.operator_in_charge // false")
	[ "$legs" = "$REACT_OIC_LEGS" ] ||
		die "group $REACT_GRP_ID's legs moved from $REACT_OIC_LEGS to $legs under its flag"
	[ -z "$rep" ] ||
		die "the worker created repair '$rep' of group $REACT_GRP_ID while its operator_in_charge flag stands"
	[ "$flag" = true ] || die "group $REACT_GRP_ID's operator_in_charge flag went away"
	[ "$SECONDS" -ge "$REACT_OIC_UNTIL" ]
}

# rx_rep_whole is true once the primary's verdict on repair <rep id> reads
# whole (CntlrInfo.rep_id_to_repair_info) in a report of the pool's revision
# or later (rep_report_current), the one the gateway's finish takes.
rx_rep_whole() { # <rep id>
	rep_report_current "$PRIMARY_CNTLR_ID" || return 1
	[ "$(jq_of "$CTL_OUT" ".cntlr_info.rep_id_to_repair_info[\"$1\"].whole // false")" = true ]
}

# --- step 9 -----------------------------------------------------------------
#
# AN OPERATOR TAKES THE GROUP'S REPAIR OVER FROM THE WORKER (architecture.md,
# Repairs), on slice 0's first data group. The pool stays at READWRITE.
#
# THE HOLD AT CREATED. One leg's disk node dies on both planes, as in step 5,
# and the worker creates its repair with a fresh leg steered onto a side-less
# disk node (react_steer). Before the kill the listener of every disk node
# the fresh leg can land on (the enabled side-less ones the steer leaves) is
# cut in the suite's nft table: those disk nodes and their agents answer, so
# the worker places the leg on one and its side is provisioned, but the
# primary cannot attach the leg, never puts it in the mirror, and the repair
# stays CREATED. A standby holds no leg, so the cut reaches the primary
# alone.
#
# THE TAKE-OVER. The group's flag is set; the operator aborts the worker's
# repair, which reads ABORTED once the primary confirms the abort, and
# cancels it (the worker may cancel it first: then the cancel meets
# NOT_FOUND). The cuts come off. For REACT_DEAD_PASSES passes the group keeps
# its legs and no repair while the worker logs `reaction skipped` for the
# bad leg with reason grp_operator_in_charge (dnv-worker.md AR8).
#
# THE OPERATOR'S REPAIR of the bad leg takes a fresh leg, starts once the
# primary reports the new leg holding a slot, is finished once the primary
# reports it whole in a report of the pool's revision, which the gateway's
# finish needs (rep_report_current), the bad leg's side freed; the flag is
# cleared. host0 reads its data under the flag and after. No failover across
# the step.
react_take_over() {
	if [ "$LEGS" -lt 2 ]; then
		log ""
		log "=== react step 09 (an operator's take-over of a repair) SKIPPED:" \
			"--legs $LEGS: a group of one leg has no copy to repair from"
		return 0
	fi
	stage 09 "an operator takes a group's repair over from the worker: the flag set, the worker's repair held CREATED, aborted and cancelled, no repair of the worker's while the flag stands, the operator's own repair finished, the flag cleared"
	local before_primary before_failovers before_vms tr i tags="" wrep repid n tag

	react_wait_no_repair
	sp_refresh
	sp_read_roles
	sp_totals
	before_primary=$PRIMARY_CNTLR_ID
	before_failovers=$(worker_failover_cnt)
	ops_level_want READWRITE
	assert_eq "$(sp_field "$COPY_GRP0.grp_id")" "$REACT_GRP_ID" \
		"slice 0's first data group is still the one step 01 recorded"
	rx_pick_alone
	before_vms=$(sp_field \
		"$COPY_GRP0 | [.leg_list[] | .side_list[] | $SP_SIDE_VM] | unique | join(\",\")")
	tag="dnv-e2e-react-oic-mark-$(hex16 "$CLUSTER_ID")"
	host_kmsg_mark 0 "$tag"
	react_steer "$before_vms"
	i=0
	for tr in ${REACT_STEER_FREE//,/ }; do
		ls_nft_cut_listener "rx-oic-$i" "${tr%:*}" "${tr##*:}" >/dev/null ||
			die "cutting the listener $tr of a free disk node failed"
		tags="$tags rx-oic-$i"
		i=$((i + 1))
	done
	REACT_OIC_HELD=$tags
	log "  the listeners of the free disk node(s) ${REACT_STEER_FREE//,/ } are cut"
	REACT_REP_MARK=$(worker_log_mark)
	rx_dn_down "$REACT_SIDE_ADDR"
	REACT_REP_NAME=""
	REACT_REP_LAST=""
	wait_until "$((WAIT_REACT + WAIT_PROVISION))" \
		"the worker's repair of leg $REACT_LEG_ID to be held CREATED with its new side provisioned" \
		rx_oic_held
	react_unsteer
	wrep=$REACT_REP_NAME
	react_rep_name_ok "$wrep"

	ctl_ok group set-operator-in-charge --grp "$REACT_GRP_ID" --operator-in-charge
	sp_refresh
	assert_field "$SP_JSON" "$COPY_GRP0.operator_in_charge" true \
		"group $REACT_GRP_ID's operator_in_charge flag is set"
	if ctl_try repair abort --name "$wrep"; then
		log "  the operator asked the primary to abort $wrep"
	else
		log "  the operator's abort of $wrep answered ${CTL_ERR:-dnvctl exit code $CTL_RC}"
	fi
	wait_until "$WAIT_PROVISION" "the worker's repair $wrep to read ABORTED or be gone" \
		rx_rep_stage_or_gone "$wrep"
	if ! ctl_try repair cancel --name "$wrep"; then
		case "$CTL_ERR" in
		*NOT_FOUND*) log "  the worker cancelled its aborted repair $wrep first" ;;
		*) die "repair cancel --name $wrep failed: ${CTL_ERR:-dnvctl exit code $CTL_RC}" ;;
		esac
	fi
	wait_until "$WAIT_PROVISION" "repair $wrep to be gone" rx_rep_stage_is "$wrep" GONE
	for tr in $REACT_OIC_HELD; do
		ls_nft_undo "$tr" >/dev/null || die "taking the cut $tr off failed"
	done
	REACT_OIC_HELD=""

	# The worker holds its create while the flag stands.
	sp_refresh
	REACT_OIC_LEGS=$(sp_field "[$COPY_GRP0.leg_list[].leg_id] | tojson")
	REACT_OIC_MARK=$(worker_log_mark)
	REACT_OIC_UNTIL=$((SECONDS + REACT_DEAD_PASSES * DEFAULT_HC_INTERVAL))
	wait_until "$((REACT_DEAD_PASSES * DEFAULT_HC_INTERVAL + WAIT_SHORT))" \
		"the worker to hold its create of a repair of group $REACT_GRP_ID for ${REACT_DEAD_PASSES} passes" \
		rx_oic_watch
	n=$(worker_grp_reaction_cnt "$REACT_OIC_MARK" "reaction skipped" reason \
		grp_operator_in_charge "$REACT_GRP_ID" "$REACT_LEG_ID")
	assert_ge "$n" 1 \
		"the worker's 'reaction skipped' records for leg $REACT_LEG_ID with reason grp_operator_in_charge"
	check_sha0 "under the flag, with group $REACT_GRP_ID on its one live leg"

	# The operator's own repair.
	ctl_ok repair create --name "$REACT_OIC_REP" --grp "$REACT_GRP_ID" \
		--bad-legs "$REACT_LEG_ID"
	wait_until "$WAIT_PROVISION" "the operator's repair $REACT_OIC_REP to start" \
		rx_rep_stage_is "$REACT_OIC_REP" REP_STAGE_STARTED
	repid=$(jq_of "$CTL_OUT" '.repair.rep_id')
	wait_until "$WAIT_BUILD" \
		"the primary to report the operator's repair $REACT_OIC_REP whole at the pool's revision" \
		rx_rep_whole "$repid"
	wait_until "$WAIT_PROVISION" "the gateway to take the finish of $REACT_OIC_REP" \
		rep_finish_try "$REACT_OIC_REP"
	wait_until "$WAIT_PROVISION" "repair $REACT_OIC_REP to be gone" \
		rx_rep_stage_is "$REACT_OIC_REP" GONE
	ctl_ok group set-operator-in-charge --grp "$REACT_GRP_ID" --operator-in-charge=false
	sp_refresh
	assert_field "$SP_JSON" "$COPY_GRP0.operator_in_charge // false" false \
		"group $REACT_GRP_ID's operator_in_charge flag is cleared"
	assert_jq "$SP_JSON" \
		"[$COPY_GRP0.leg_list[].leg_id | select(. == \"$REACT_LEG_ID\")] | length == 0" \
		"the bad leg $REACT_LEG_ID left the group"
	RX_GRP_LAST=""
	wait_until "$WAIT_PROVISION" \
		"group $REACT_GRP_ID's mirror on the primary to hold its $LEGS legs healthy" \
		rx_grp_whole "$PRIMARY_CNTLR_ID" "$REACT_GRP_ID" "$LEGS"
	check_sha0 "after the operator's repair of leg $REACT_LEG_ID"
	host_kmsg_clean 0 "$tag" "across the take-over"
	rx_dn_up "$REACT_SIDE_ADDR"
	wait_until "$WAIT_PROVISION" \
		"the returned disk node to remove the leg subsystem of leg $REACT_LEG_ID" \
		rx_leg_subsys_gone "$REACT_LEG_ID"
	sp_refresh
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$before_primary" \
		"the primary after the step is the one it started with"
	assert_eq "$(worker_failover_cnt)" "$before_failovers" \
		"the worker's applied failovers across the step"
}

# rx_rep_stage_or_gone is true once repair <name> reads ABORTED or is gone.
rx_rep_stage_or_gone() { # <name>
	rx_rep_stage_is "$1" REP_STAGE_ABORTED || rx_rep_stage_is "$1" GONE
}

# rx_migr_state prints migration <name>'s state, GONE when it is not found.
rx_migr_state() { # <name>
	if ! ctl_try migr get --name "$1"; then
		case "$CTL_ERR" in
		*NOT_FOUND*) echo GONE ;;
		*) return 1 ;;
		esac
		return 0
	fi
	jq_of "$CTL_OUT" '.migr.state // "MIGR_STATE_COPYING"'
}

# rx_migr_is is the polling form, against one or more states separated by |.
rx_migr_is() { # <name> <state|state…>
	local st
	st=$(rx_migr_state "$1") || return 1
	if [ "migration $1 $st" != "$REACT_REP_LAST" ]; then
		REACT_REP_LAST="migration $1 $st"
		log "  $REACT_REP_LAST"
	fi
	case "|$2|" in
	*"|$st|"*) return 0 ;;
	esac
	return 1
}

# --- step 10 ----------------------------------------------------------------
#
# A LEG REPLACE WHOSE COPY LOSES A DISK NODE (architecture.md, Migration; a
# leg moves by the mirror's replace through the primary),
# on slice 0's first data group, under host0's write loop over the first MiB
# of ns 2 ($TD_REACT, which REACT_PAT fills there). The operator moves leg L
# to a side-less disk node; once the primary's mirror fills the new leg,
# slowed, the disk node of the group's other leg M goes silent (its listener
# cut, its agent answering). The primary's mirror fails M (no IO within the
# leg deadline, or no contact within a lease) while host0's writes go on, the
# fill goes on from L, the replace ends with the new leg healthy and L out of
# the mirror (the migration WHOLE), the migration is finished, by the
# operator or by the worker first, and the worker repairs M with a fresh
# leg. host0's loop records no failed write, and reads its range back. No
# failover across the step.
react_migr_cut() {
	if [ "$LEGS" -lt 2 ]; then
		log ""
		log "=== react step 10 (a leg replace that loses a disk node) SKIPPED:" \
			"--legs $LEGS: a group of one leg has no second copy"
		return 0
	fi
	stage 10 "a leg replace whose copy loses a disk node: the primary's mirror fails the silent leg while host0's writes go on, the replace completes, the migration is finished and the worker repairs the leg"
	local before_primary before_failovers role before_vms mside maddr ok st out

	react_wait_no_repair
	sp_refresh
	sp_read_roles
	sp_totals
	before_primary=$PRIMARY_CNTLR_ID
	before_failovers=$(worker_failover_cnt)
	role=$(rc_cn_role "$PRIMARY_CN")
	rx_pick_alone
	REACT_MC_LEG=$REACT_LEG_ID
	mside=$REACT_SIDE_ID
	rx_pick_alone "$REACT_MC_LEG"
	REACT_MC_SILENT=$REACT_SIDE_ADDR
	maddr=$REACT_SIDE_ADDR

	CUT_KMSG_TAG="dnv-e2e-react-migr-mark-$(hex16 "$CLUSTER_ID")"
	host_kmsg_mark 0 "$CUT_KMSG_TAG"
	helper_host 0 wloop_start "$UUID2" "$REACT_PAT" 256 \
		"$((WAIT_REACT + 4 * WAIT_PROVISION + WAIT_BUILD + 4 * WAIT_HOST))" >&2 ||
		die "host0: starting the write loop failed (its message is above)"
	wait_until "$WAIT_HOST" "host0's write loop to finish $CUT_WARMUP writes" \
		cut_loop_ok_reaches "$CUT_WARMUP" "while warming up"

	before_vms=$(sp_field \
		"$COPY_GRP0 | [.leg_list[] | .side_list[] | $SP_SIDE_VM] | unique | join(\",\")")
	react_steer "$before_vms"
	ctl_ok migr create --name "$REACT_MC_MIGR" --src-side "$mside"
	react_unsteer
	ctl_ok migr get --name "$REACT_MC_MIGR"
	REACT_MC_NEW=$(jq_of "$CTL_OUT" '.migr.new_leg.leg_id')
	case "$REACT_MC_NEW" in
	'' | *[!0-9]* | 0) die "migration $REACT_MC_MIGR carries new leg '$REACT_MC_NEW'" ;;
	esac
	log "  migration $REACT_MC_MIGR moves leg $REACT_MC_LEG to new leg" \
		"$REACT_MC_NEW on $(jq_of "$CTL_OUT" '.migr.new_leg.side_list[0].addr_port');" \
		"leg $(sp_field "[$COPY_GRP0.leg_list[] | select(.side_list[0].addr_port == \"$maddr\") | .leg_id] | first") on $maddr goes silent"
	RX_GRP_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the primary's mirror to fill the new leg $REACT_MC_NEW" \
		rx_slot_is "$PRIMARY_CNTLR_ID" "$REACT_GRP_ID" "$REACT_MC_NEW" \
		MIRROR_SLOT_STATE_FILLING
	rx_fill_in_flight "$role" "$REACT_GRP_ID" "before the silence"
	cut_loop_check "before the silence"
	ok=$CUT_OK

	REACT_REP_MARK=$(worker_log_mark)
	rx_dn_silence "$maddr"
	REACT_LEG_ID=$(sp_field "[$COPY_GRP0.leg_list[] | select(.side_list[0].addr_port == \"$maddr\") | .leg_id] | first")
	REACT_LEG_POS=$(sp_field "[$COPY_GRP0.leg_list[].leg_id] | index(\"$REACT_LEG_ID\")")
	REACT_SIDE_ADDR=$maddr
	RX_GRP_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the primary's mirror to fail leg $REACT_LEG_ID of the silent disk node" \
		rx_slot_is "$PRIMARY_CNTLR_ID" "$REACT_GRP_ID" "$REACT_LEG_ID" \
		"MIRROR_SLOT_STATE_FAILING|MIRROR_SLOT_STATE_OUT|MIRROR_SLOT_STATE_REMOVED|NONE"
	wait_until "$WAIT_HOST" \
		"host0's write loop to finish $CUT_WARMUP writes after the mirror failed the silent leg" \
		cut_loop_ok_reaches "$((ok + CUT_WARMUP))" "after the leg failed"

	REACT_REP_LAST=""
	wait_until "$WAIT_BUILD" \
		"the replace to complete: migration $REACT_MC_MIGR WHOLE, or ended by the worker" \
		rx_migr_is "$REACT_MC_MIGR" "MIGR_STATE_WHOLE|GONE"
	st=$(rx_migr_state "$REACT_MC_MIGR")
	if [ "$st" = MIGR_STATE_WHOLE ]; then
		# The worker finishes a WHOLE migration of a group with a bad leg
		# itself (AR8), from the primary's report alone; the gateway's
		# finish refuses once the primary's agent answers a code other than
		# 0, as it does after the silent leg's attach failed. Either one
		# may come first: the wait below for the migration to be gone
		# covers the worker's finish.
		if ! ctl_migr_finish "$REACT_MC_MIGR"; then
			case "$CTL_ERR" in
			*NOT_FOUND*) log "  the worker finished migration $REACT_MC_MIGR first" ;;
			*"the finish is not proven safe"*"answers code"*)
				log "  the gateway refuses the finish while the primary's agent" \
					"answers a code other than 0; the worker finishes migration" \
					"$REACT_MC_MIGR"
				;;
			*) die "migr finish --name $REACT_MC_MIGR failed: ${CTL_ERR:-dnvctl exit code $CTL_RC}" ;;
			esac
		fi
	fi
	wait_until "$WAIT_PROVISION" "migration $REACT_MC_MIGR to be gone" \
		rx_migr_is "$REACT_MC_MIGR" GONE
	sp_refresh
	assert_jq "$SP_JSON" \
		"[$COPY_GRP0.leg_list[].leg_id | select(. == \"$REACT_MC_LEG\")] | length == 0" \
		"the moved leg $REACT_MC_LEG left the group"
	cut_loop_check "after the replace"

	# AR8 repairs the silent leg.
	sp_read_roles
	rx_leg_repaired "the silence"
	cut_loop_check "after the repair of the silent leg"
	out=$(helper_host 0 wloop_stop) || die "host0: the wloop_stop verb failed"
	assert_eq "$out" "wloop=stopped" \
		"host0's write loop stopped at its stop file, every write finished"
	cut_wloop_read || die "host0: the write loop's last summary could not be read"
	[ "$CUT_FAIL" = 0 ] || cut_loop_verdict "at its end"
	log "  $(ls_pause "react: host0's longest write across the replace and the silence" 0 \
		"$(awk -v m="$CUT_MAX_MS" 'BEGIN { printf "%.3f", m / 1000 }')")"
	cut_kmsg_clean "at the loop's end"
	st=$(react_chunk_sha 0 "$REACT_PAT" 1 0 0) ||
		die "host0: digesting one chunk of the strided reference failed"
	react_wait_chunks 0 "$(host_dev "$UUID2")" 1 1 0 "$st" \
		"$WAIT_HOST" "host0 to read the loop's range back as REACT_PAT"
	rx_dn_up "$maddr"
	wait_until "$WAIT_PROVISION" \
		"the silent disk node to remove the leg subsystem of leg $REACT_LEG_ID" \
		rx_leg_subsys_gone "$REACT_LEG_ID"
	wait_until "$WAIT_PROVISION" \
		"the moved leg $REACT_MC_LEG's subsystem to be removed" \
		rx_leg_subsys_gone "$REACT_MC_LEG"
	check_sha0 "after the leg replace and the repair of the silent leg"
	sp_refresh
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$before_primary" \
		"the primary after the step is the one it started with"
	assert_eq "$(worker_failover_cnt)" "$before_failovers" \
		"the worker's applied failovers across the step"
}

# --- step 11 ----------------------------------------------------------------
react_drop_target() {
	stage 11 "delete ns idx 2 and $TD_REACT, leaving $SS0 ns 1 and $TD0"
	ctl_ok ns delete --nqn "$SS0" --idx 2
	assert_field "$CTL_OUT" '.ns_id' "$REACT_NS2_ID" \
		"DeleteNamespaceReply.ns_id"
	wait_dev_gone 0 "$UUID2"
	ctl_ok td delete --name "$TD_REACT"
	assert_field "$CTL_OUT" '.td_id' "$REACT_TD_ID" \
		"DeleteThinDeviceReply.td_id"
	ctl_ok td list
	assert_field "$CTL_OUT" '.name_to_td | length' 1 \
		"only $TD0 is left for the teardown"
	assert_jq "$CTL_OUT" ".name_to_td | has(\"$TD0\")" "and it is $TD0"
	check_sha0 "after the react case deleted its own namespace and thin device"
}

# react_fsync_volume makes step 13's writer's volume: every write of the
# writer in a store cluster of its own, the stride the store's cluster, which
# step 1 (and the cutoff case's stage 11, before it calls this) asserted is
# the stripe unit.
react_fsync_volume() {
	local cluster bytes
	cluster=$(sp_field '.sp_conf.bdev_conf.store_conf.cluster_size')
	case "$cluster" in
	'' | *[!0-9]*) die "sp get reports the store cluster '$cluster'" ;;
	esac
	FSYNC_STRIDE=$cluster
	bytes=$((FSYNC_JOBS * FSYNC_WRITES * FSYNC_STRIDE))
	bytes=$(((bytes + TD_UNIT - 1) / TD_UNIT * TD_UNIT))
	ctl_ok td create --name "$TD_FSYNC" --size "$bytes"
	FSYNC_TD_ID=$(jq_of "$CTL_OUT" '.td_id')
	case "$FSYNC_TD_ID" in
	'' | *[!0-9]* | 0) die "td create returned td_id '$FSYNC_TD_ID'" ;;
	esac
	wait_until "$WAIT_PROVISION" "$TD_FSYNC to report created" td_created "$TD_FSYNC"
	ctl_ok ns create --nqn "$SS0" --idx "$FSYNC_IDX" --td "$TD_FSYNC" \
		--uuid "$UUID_FSYNC"
	FSYNC_NS_ID=$(jq_of "$CTL_OUT" '.ns_id')
	case "$FSYNC_NS_ID" in
	'' | *[!0-9]* | 0) die "ns create returned ns_id '$FSYNC_NS_ID'" ;;
	esac
	wait_ns_exported "$PRIMARY_CNTLR_ID" "$SS0 ns $FSYNC_IDX on cn$PRIMARY_CN" \
		"$SS0_ID" "$FSYNC_NS_ID"
	wait_ns_exported "$STANDBY_CNTLR_ID" "$SS0 ns $FSYNC_IDX on cn$STANDBY_CN" \
		"$SS0_ID" "$FSYNC_NS_ID"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID_FSYNC" optimized
	host_wait_ana 0 "$SS0" "$STANDBY_TRADDR" "$UUID_FSYNC" inaccessible
	wait_dev 0 "$UUID_FSYNC"
}

react_fsync_done() {
	local out
	out=$(helper_host 0 fsync_progress 2>/dev/null) || return 1
	case "$out" in
	*running=no*) die "host0's fsync writer stopped before the kill: $out" ;;
	esac
	[ "$(swrite_stat_field "$out" done)" -ge "$FSYNC_PRE" ]
}

# react_fsync_start starts host0's fsync writer and waits until every job has
# FSYNC_PRE writes done.
react_fsync_start() {
	local out mode=1
	[ "$FSYNC_WRITER" = fsync ] || mode=$FSYNC_WRITER
	out=$(helper_host 0 fsync_start "$UUID_FSYNC" "$FSYNC_JOBS" \
		"$FSYNC_WRITES" "$FSYNC_STRIDE" "$FSYNC_IOPS" "$mode") ||
		die "host0: the fsync writer did not start: $out"
	log "  host0's fsync writer runs: $out, $FSYNC_JOBS jobs of" \
		"$FSYNC_WRITES writes at $FSYNC_IOPS a second, $FSYNC_STRIDE bytes apart," \
		"the $FSYNC_WRITER writer"
	wait_until "$WAIT_HOST" \
		"every job of host0's fsync writer to complete $FSYNC_PRE writes before the kill" \
		react_fsync_done
}

react_fsync_ended() {
	local out
	out=$(helper_host 0 fsync_progress 2>/dev/null) || return 1
	FSYNC_OUT=$out
	case "$out" in
	*running=no*) return 0 ;;
	esac
	return 1
}

# react_fsync_judge reads every block of the writer back (fsync_judge, over
# the kill's span on the lane clock, which is host0's): every write whose
# fsync completed, or that came after the new primary served, must read
# back (lab.takeover a asserts it).
react_fsync_judge() {
	local out first rc f n h
	wait_until "$WAIT_PROVISION" "host0's fsync writer to end its writes" \
		react_fsync_ended
	rc=$(swrite_stat_field "$FSYNC_OUT" rc)
	if [ "$rc" != 0 ]; then
		log "  host0's fsync writer ended with status $rc, an error the host" \
			"was told (fsync_judge's line for its block names it)"
	fi
	out=$(ssh_host_watched 0 \
		"bash $HELPER fsync_judge $UUID_FSYNC $FSYNC_STALL_MS $FSYNC_SPAN_LO $FSYNC_SPAN_HI" \
		"$WAIT_STAMP") ||
		host_watch_verdict $? 0 "the read-back of the fsync writer's blocks" \
			"$WAIT_STAMP" ||
		die "host0: the fsync_judge verb failed: $out"
	printf '%s\n' "$out" | sed 's/^/  fsync: /'
	first=$(printf '%s\n' "$out" | head -n 1)
	FSYNC_JUDGE=$first
	case "$first" in
	fsync=judged*rule=span*) ;;
	*) die "host0: the fsync writer's judge printed '$first'" ;;
	esac
	assert_eq "$(swrite_stat_field "$first" stalled_jobs)" "$FSYNC_JOBS" \
		"jobs of the fsync writer whose writes met the kill"
	if [ "$rc" = 0 ]; then
		assert_eq "$(swrite_stat_field "$first" writes)" \
			"$((FSYNC_JOBS * FSYNC_WRITES))" \
			"writes the fsync writer logged, with no error"
	fi
	for f in before inflight_write inflight_fsync after; do
		n=$(swrite_stat_field "$first" "$f")
		h=${n#*/}
		n=${n%/*}
		assert_eq "$h" "$n" \
			"fsync writer's $f writes that read back held (every acknowledged write reads back; an fsync in flight at the kill was acknowledged only after the new primary served it)"
	done
	assert_eq "$(swrite_stat_field "$first" other)" 0 \
		"fsync writer's blocks that read neither held nor zeros"
}

react_fsync_remove() {
	helper_host 0 fsync_kill >/dev/null || die "host0: the fsync_kill verb failed"
	ctl_ok ns delete --nqn "$SS0" --idx "$FSYNC_IDX"
	assert_field "$CTL_OUT" '.ns_id' "$FSYNC_NS_ID" "DeleteNamespaceReply.ns_id"
	wait_dev_gone 0 "$UUID_FSYNC"
	ctl_ok td delete --name "$TD_FSYNC"
	assert_field "$CTL_OUT" '.td_id' "$FSYNC_TD_ID" "DeleteThinDeviceReply.td_id"
}

# rx_cn_restarted is true once cn<v>'s agent reports its node with a
# dnv_tgt instance other than <old instance>: the agent of a machine that
# came back reads a new data plane.
rx_cn_restarted() { # <v> <old instance>
	local inst
	ctl_try cn inspect --addr "$(cn_addr "$1")" || return 1
	inst=$(jq_of "$CTL_OUT" '.cn_info.data_plane.instance // ""')
	[ -n "$inst" ] && [ "$inst" != "$2" ] &&
		[ "$(jq_of "$CTL_OUT" '.obs_stamp.data_plane_restarted // false')" = true ]
}

# --- step 12 and step 13 ----------------------------------------------------
#
# THE LOSS OF A MACHINE (e2e_integtest.md, The cases, react). The lane has no
# machine to reset: the primary's controller node is every process of its
# role, killed at once (ls_node_kill: SIGKILL of the role's process group,
# its dnv_tgt and its agent together), which leaves nothing of the old
# primary serving, as a power loss leaves a machine. host0 keeps every path
# it holds through the failover: its path to the killed node retries, and
# its head queues IO on the standby's path until the new primary serves. The
# step reads host0's data through the new primary, drops the dead path once
# the cdc's log no longer names the node, waits for AR7's replacement on the
# CN that carries none, connects to it through the cdc, and at its end brings
# the node back: its dnv_tgt and its agent start again (a new dnv_tgt
# instance, so the agent reports the data plane restarted), and the agent,
# which holds no cntlr any more, leaves its dnv_tgt empty.
#
# Step 12 runs host0's stamped writer across the kill; step 13 host0's
# writer to new blocks, each with an fsync (or O_DSYNC), whose every
# acknowledged write must read back.
react_power_loss() { # <stage nn> <swrite|fsync>
	local nn=$1 mode=$2
	case "$mode" in
	swrite) stage "$nn" "the primary's machine is lost under host0's stamped writes (every process of its node killed at once): failover, replacement, host0's reads, and the machine back with no cntlr" ;;
	fsync) stage "$nn" "the primary's machine is lost under host0's writes to new blocks, each with an fsync: every acknowledged write reads back" ;;
	*) die "react_power_loss: unknown writer '$mode'" ;;
	esac
	local wmark tag old_id old_addr old_traddr old_slot old_standby idle idle_addrs
	local ctrl_dead i cnt=0 idx=-1 repl_id repl_addr repl_traddr hits st role inst
	local l_kill l_served term

	sp_refresh
	sp_read_roles
	assert_eq "$CNTLR_CNT" 2 \
		"this step is written for a cntlr_cnt of 2 (one standby to elect)"
	old_id=$PRIMARY_CNTLR_ID
	old_addr=$PRIMARY_ADDR
	old_traddr=$PRIMARY_TRADDR
	old_standby=$STANDBY_CNTLR_ID
	old_slot=$(sp_field ".cntlr_list[$PRIMARY_POS].cntlid_slot")
	REACT_PL_CN=$PRIMARY_CN
	role=$(rc_cn_role "$REACT_PL_CN")
	idle_addrs=","
	for idle in "${IDLE_CN_LIST[@]:-}"; do
		[ -n "$idle" ] || continue
		idle_addrs="$idle_addrs$(cn_addr "$idle"),"
	done
	[ "$IDLE_CN" -ge 0 ] ||
		die "every --cn guest carries a cntlr of $SP, so AR7 would have no" \
			"controller node to replace the lost primary on"
	inst=$(ls_rpc "$role" dnv_tgt_get_info | "$JQ" -r '.instance') ||
		die "cn$REACT_PL_CN: dnv_tgt_get_info failed"
	log "  primary cntlr $old_id is on cn$REACT_PL_CN ($old_addr)," \
		"cntlid_slot $old_slot, dnv_tgt instance $inst; the standby is" \
		"$old_standby on cn$STANDBY_CN; carrying no cntlr:${idle_addrs//,/ }"
	assert_eq "$(host_path_state 0 "$SS0" "$old_traddr")" live \
		"host0's path to the primary on cn$REACT_PL_CN before the kill"
	assert_eq "$(host_path_state 0 "$SS0" "$STANDBY_TRADDR")" live \
		"host0's path to the standby on cn$STANDBY_CN before the kill"
	ctrl_dead=$(host_ctrl 0 "$SS0" "$old_traddr")
	case "$ctrl_dead" in
	'' | none | unread)
		die "host0's path to the primary on cn$REACT_PL_CN ($old_traddr)" \
			"resolved to no nvme controller ('$ctrl_dead') right after it read live"
		;;
	esac

	case "$mode" in
	swrite) host_swrite_volume "$TD_SWRITE" "$SWRITE_IDX" "$UUID_SWRITE" ;;
	fsync) react_fsync_volume ;;
	esac

	wmark=$(worker_log_mark)
	tag="dnv-e2e-react-power-mark-$nn-$(hex16 "$CLUSTER_ID")"
	host_kmsg_mark 0 "$tag"
	case "$mode" in
	swrite) host_swrite_start "$UUID_SWRITE" "across the loss of the primary's machine" ;;
	fsync) react_fsync_start ;;
	esac
	FSYNC_SPAN_LO=$(ls_now) || die "the lane's clock could not be read"
	l_kill=$(ls_node_kill "$role") ||
		die "cn$REACT_PL_CN: the kill of every process of its node failed"
	FSYNC_SPAN_HI=$l_kill
	log "  every process of cn$REACT_PL_CN killed at $l_kill (lane clock)"
	ls_alive "$role" tgt 2>/dev/null &&
		die "cn$REACT_PL_CN's dnv_tgt still runs after its node's kill"

	REACT_ROLE_LAST=""
	wait_until "$WAIT_REACT" \
		"AR5 to move the primary role off cntlr $old_id, whose machine is lost (primary_unhealthy ${THR_PRIMARY}s after its err_epoch)" \
		react_primary_moved "$old_id"
	SP_JSON=$CTL_OUT
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$old_standby" \
		"the elected primary is the cntlr that was the standby (AR5)"
	assert_ne "$PRIMARY_ADDR" "$old_addr" "and it is not on the lost cn$REACT_PL_CN"
	REACT_NEW_PRIMARY_ID=$PRIMARY_CNTLR_ID
	term=$(cntlr_field_of "$SP_JSON" "$PRIMARY_CNTLR_ID" primary_revision)

	sp_totals
	stack_wait_reset
	wait_until "$WAIT_BUILD" \
		"the new primary cntlr $PRIMARY_CNTLR_ID on cn$PRIMARY_CN to build $SLICE_CNT slices, $SP_GRP_TOTAL groups and $((SP_LEG_TOTAL + SP_REPAIR_TOTAL)) legs" \
		react_new_primary_ready "$REACT_NEW_PRIMARY_ID"
	wait_until "$WAIT_PROVISION" \
		"the new primary to build the volumes of $TD0 and of the step's writer's volume" \
		rc_volumes_ready "$PRIMARY_CNTLR_ID" 2
	ops_level_want READWRITE
	LEVEL_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the new primary to report the cn role's READWRITE shape, subsystem and namespace rows included" \
		cntlr_level_ready "$PRIMARY_CNTLR_ID"
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" "the new primary to serve term $term" \
		rc_term_served "$PRIMARY_CNTLR_ID" "$term"
	l_served=$(ls_now) || die "the lane's clock could not be read"
	log "  $(ls_pause "react: the primary's machine lost to the new primary serving" "$l_kill" "$l_served")"

	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1" optimized
	wait_dev 0 "$UUID1"
	wait_wcache "$WAIT_HOST" \
		"host0's path to the new primary on cn$PRIMARY_CN to read the write cache its target reports (none)" \
		host_wcache_ok 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1"
	st=$(host_path_state 0 "$SS0" "$old_traddr")
	assert_ne "$st" unread \
		"host0's listing of its paths answered (one that did not reads 'unread')"
	assert_ne "$st" live "host0's path to the lost cn$REACT_PL_CN is not live"
	check_sha0 "through the new primary, after the primary's machine was lost"
	if [ "$mode" = fsync ]; then
		react_fsync_judge
	fi

	# host0 drops its path to the lost node once the cdc's log no longer names
	# it, and before the replacement's connect: the replacement keeps the
	# lost cntlr's cntlid slot, and a host holding a controller of the slot's
	# first id refuses a second one of that id.
	DISC_LAST=""
	wait_until "$WAIT_HOST" \
		"the cdc to serve $SS0 to host0 as the listing rule lists it, without the lost cn$REACT_PL_CN" \
		host_disc_is_listed 0 "$SS0"
	hits=$(printf '%s\n' "$DISC_LAST" | grep -cF -- "|$old_traddr|" || true)
	assert_eq "$hits" 0 \
		"the lost CN's transport is out of host0's discovery log (the failover took it out)"
	ssh_host_ok 0 "timeout 30 nvme disconnect -d $ctrl_dead >/dev/null 2>&1 || true"
	wait_until "$WAIT_HOST" "host0 to stop holding a path to the lost cn$REACT_PL_CN" \
		host_path_is_none 0 "$SS0" "$old_traddr"

	wait_until "$WAIT_REACT" \
		"AR7 to replace cntlr $old_id (${THR_CNTLR}s after its err_epoch, and only after AR5 demoted it)" \
		react_cntlr_replaced "$old_id"
	SP_JSON=$CTL_OUT
	sp_read_roles
	if [ "$PRIMARY_CNTLR_ID" != "$REACT_NEW_PRIMARY_ID" ]; then
		die "AR5 fired again after the loss: cntlr $REACT_NEW_PRIMARY_ID was" \
			"elected and rebuilt, cntlr $PRIMARY_CNTLR_ID holds the role now"
	fi
	for i in "${!CNTLR_ADDRS[@]}"; do
		if [ "${CNTLR_ADDRS[$i]}" = "$PRIMARY_ADDR" ] ||
			[ "${CNTLR_ADDRS[$i]}" = "$old_addr" ]; then
			continue
		fi
		cnt=$((cnt + 1))
		idx=$i
	done
	assert_eq "$cnt" 1 \
		"exactly one cntlr of $SP is neither the new primary's nor on the lost cn$REACT_PL_CN"
	repl_id=${CNTLR_IDS[$idx]}
	repl_addr=${CNTLR_ADDRS[$idx]}
	repl_traddr=${CNTLR_TRADDRS[$idx]}
	case "$idle_addrs" in
	*",$repl_addr,"*) ;;
	*)
		die "the replacement cntlr $repl_id landed on $repl_addr, which" \
			"carried a cntlr of $SP when the machine was lost. The CNs" \
			"that carried none were ${idle_addrs//,/ }"
		;;
	esac
	assert_field "$SP_JSON" ".cntlr_list[$idx].cntlid_slot" "$old_slot" \
		"the replacement inherits the lost cntlr's cntlid_slot"
	assert_field "$SP_JSON" ".cntlr_list[$idx].primary" false \
		"the replacement is a standby"
	log "  cntlr $old_id on cn$REACT_PL_CN was replaced by cntlr $repl_id" \
		"on cn$(cn_vm_of_addr "$repl_addr") ($repl_addr)"
	wait_until "$WAIT_BUILD" \
		"the replacement cntlr $repl_id to report the standby shape" \
		rx_standby_ready "$repl_id"

	wait_all_listed "$WAIT_PROVISION" \
		"the new primary and the replacement to be in $SP's discovery records"
	disc_want_of_sp "$SS0"
	DISC_LAST=""
	wait_until "$WAIT_HOST" \
		"the cdc to serve $SS0 over the new primary and the replacement" \
		host_disc_is 0
	hits=$(printf '%s\n' "$DISC_LAST" | grep -cF -- "|$old_traddr|" || true)
	assert_eq "$hits" 0 "the lost CN's transport is out of host0's discovery log"
	hits=$(printf '%s\n' "$DISC_LAST" | grep -cF -- "|$repl_traddr|" || true)
	assert_ne "$hits" 0 "and the replacement's transport is in it"
	wait_ns_exported_all "$SS0" "$SS0_ID" "$NS1_ID"
	host_connect_all 0 "$SS0"
	connect_added_ctrl 0 "$SS0" "$repl_traddr"
	wait_until "$WAIT_HOST" \
		"host0's path to the replacement cntlr $repl_id ($repl_traddr) to go live" \
		host_path_live 0 "$SS0" "$repl_traddr"
	host_wait_ana 0 "$SS0" "$repl_traddr" "$UUID1" inaccessible
	assert_eq "$(host_path_state 0 "$SS0" "$PRIMARY_TRADDR")" live \
		"host0's path to the new primary is still live"
	check_sha0 "after AR7 replaced the cntlr of the lost machine"
	case "$mode" in
	swrite)
		host_swrite_alive "after the failover and the replacement"
		host_swrite_finish "$UUID_SWRITE" "across the loss of the primary's machine"
		host_swrite_remove "$TD_SWRITE" "$SWRITE_IDX" "$UUID_SWRITE"
		host_kmsg_clean 0 "$tag" "across the loss of the primary's machine"
		;;
	fsync)
		react_fsync_remove
		;;
	esac

	assert_eq "$(worker_reaction_kind_cnt "$wmark" failover)" 1 \
		"failovers the worker applied after the loss (AR5)"
	assert_eq "$(worker_reaction_kind_cnt "$wmark" replace_cntlr)" 1 \
		"cntlr replacements the worker applied after the loss (AR7)"

	# The machine back: its dnv_tgt, then its agent from its store, which
	# reads a new dnv_tgt instance and must converge to no cntlr of the pool.
	ls_node_restart "$role" >/dev/null ||
		die "cn$REACT_PL_CN: starting its node's processes again failed"
	if ! ls_alive "$role" agent 2>/dev/null; then
		ls_restart "$role" agent >/dev/null ||
			die "cn$REACT_PL_CN: starting its agent again failed"
	fi
	wait_until "$WAIT_PROVISION" "cn$REACT_PL_CN to report its node state again" \
		cn_node_ready "$REACT_PL_CN"
	wait_until "$WAIT_PROVISION" \
		"cn$REACT_PL_CN's agent to report a new dnv_tgt instance and the data plane restarted" \
		rx_cn_restarted "$REACT_PL_CN" "$inst"
	wait_until "$WAIT_PROVISION" \
		"cn$REACT_PL_CN's record to show an empty cntlr_ptr_list" \
		react_cn_has_no_cntlr "$old_addr"
	wait_until "$WAIT_PROVISION" \
		"cn$REACT_PL_CN's dnv_tgt to hold nothing after its agent's start from its store" \
		rx_cn_empty "$role"
	check_sha0 "after the lost machine came back with no cntlr"
}

# rx_gcut_trs prints the NVMe/TCP address and port of every disk node that
# holds a leg of slice 0's data groups, one "<tr_addr>:<tr_svc_id>" a line.
rx_gcut_trs() {
	sp_field '[.slice_list[0].data_grp_list[].leg_list[].side_list[]
		| "\(.nvme_tr_conf.tr_addr):\(.nvme_tr_conf.tr_svc_id)"] | unique | .[]'
}

# rx_gcut_whole is true once every data group of slice 0 holds its legs
# healthy in the primary's mirror and the pool holds no repair.
rx_gcut_whole() {
	local g
	sp_read_roles_quiet || return 1
	[ -z "$(jq_of "$SP_JSON" '(.sp_conf.repair_name_list // []) | join(",")')" ] || return 1
	for g in $(jq_of "$SP_JSON" '.slice_list[0].data_grp_list[].grp_id'); do
		rx_grp_whole "$PRIMARY_CNTLR_ID" "$g" "$LEGS" || return 1
	done
}

# rx_gcut_no_failure is true when no slot of slice 0's data groups on cntlr
# <id> reads a failure.
rx_gcut_no_failure() { # <cntlr id>
	ctl_try cntlr inspect --id "$1" || return 1
	[ "$(jq_of "$CTL_OUT" '[(.cntlr_info.grp_id_to_mirror_info // {})[]
		| (.slot_list // [])[] | select(.failure != null)] | length')" = 0 ]
}

# RX_GCUT_SCRIPT, run as root on the lane: `<table> <tag> <secs> <addr:port>...`
# drops every packet to and from each listener in one nftables transaction
# (the suite's table, its input chain: lanesuite.sh's nft), sleeps, and takes
# the rules out, so that every listener is cut for the seconds alone and not
# for an ssh call's time more per rule (a 1 s cut must stay below the leg
# deadline with the TCP retransmission that ends it); prints the cut's
# measured length, "cut_s=<s>".
RX_GCUT_SCRIPT=$(
	cat <<'EOF'
t=$1 g=$2 d=$3
shift 3
set1="" sep=""
for tr in "$@"; do
	set1="$set1$sep${tr%:*} . ${tr##*:}"
	sep=", "
done
nft list table inet "$t" >/dev/null 2>&1 || {
	nft add table inet "$t" &&
		nft add chain inet "$t" input '{ type filter hook input priority -10 ; policy accept ; }'
} || exit 1
t0=$(date +%s.%N)
nft -f - <<NFT || exit 1
add rule inet $t input ip daddr . tcp dport { $set1 } drop comment "$g"
add rule inet $t input ip saddr . tcp sport { $set1 } drop comment "$g"
NFT
sleep "$d"
nft -a list chain inet "$t" input | sed -n "s/.* comment \"$g\" # handle \([0-9]*\)\$/\1/p" |
	while read -r h; do nft delete rule inet "$t" input handle "$h" || exit 1; done || exit 1
t1=$(date +%s.%N)
awk -v a="$t0" -v b="$t1" 'BEGIN { printf "cut_s=%.3f\n", b - a }'
EOF
)

# rx_gcut_timed <secs> <tag> <addr:port>...: RX_GCUT_SCRIPT on the lane.
rx_gcut_timed() {
	local d=$1 tag=$2
	shift 2
	ls_tag "$tag"
	lane_root_script "$RX_GCUT_SCRIPT" "$LS_TABLE" "$tag" "$d" "$@"
}

# rx_gcut_room is true once slice 0's store on the primary reports at least
# <clusters> free data clusters (rx_store_parse), the room the step's writes
# take in slice 0; it logs the store's counts as they change.
RX_GCUT_ROOM_LAST=""
rx_gcut_room() { # <clusters>
	local sig
	ctl_try cntlr inspect --id "$PRIMARY_CNTLR_ID" || return 1
	rx_store_parse "$PRIMARY_CNTLR_ID" "$REACT_SLICE0_ID" || return 1
	sig="slice $REACT_SLICE0_ID's store on cntlr $PRIMARY_CNTLR_ID: $RX_STORE_STATUS, $((RX_STORE_TOTAL - RX_STORE_USED)) of $RX_STORE_TOTAL data clusters free"
	if [ "$sig" != "$RX_GCUT_ROOM_LAST" ]; then
		RX_GCUT_ROOM_LAST=$sig
		log "  $sig"
	fi
	[ "$((RX_STORE_TOTAL - RX_STORE_USED))" -ge "$1" ]
}

# rx_gcut_writer_start starts host0's writer to new blocks for the <secs> s
# cut, over ns 2: one job of GCUT_WRITES writes at GCUT_IOPS a second,
# <stride> bytes apart from byte <offset> on, with no fsync (fsync_start
# with <fsync> 0), and waits until it has FSYNC_PRE writes done, so that the
# cut meets it with writes on both sides (react_fsync_done).
rx_gcut_writer_start() { # <secs> <offset> <stride>
	local out
	out=$(helper_host 0 fsync_start "$UUID2" 1 "$GCUT_WRITES" "$3" \
		"$GCUT_IOPS" 0 "$2") ||
		die "host0: the writer to new blocks did not start for the ${1}s cut: $out"
	log "  host0's writer to new blocks runs through the ${1}s cut: $out," \
		"$GCUT_WRITES writes at $GCUT_IOPS a second, $3 bytes apart from" \
		"byte $2, no fsync"
	wait_until "$WAIT_HOST" \
		"host0's writer to new blocks to complete $FSYNC_PRE writes before the ${1}s cut" \
		react_fsync_done
}

# rx_gcut_writer_judge waits until the writer of the <secs> s cut has ended,
# reads every block it logged back (fsync_judge, with no span: the job's
# first wait over FSYNC_STALL_MS is the cut's stall) and asserts that no
# write failed, that every block it was told done reads back held, before
# the stall, at it and after it (a cut that stalled no write leaves every
# write before), and that no block reads other bytes; each assertion names
# the cut's measured length <cut_s>. It leaves the jobs that met the cut in
# RX_GCUT_STALLED, and ends the writer (fsync_kill).
RX_GCUT_STALLED=""
rx_gcut_writer_judge() { # <secs> <cut_s>
	local out first rc f n h
	FSYNC_OUT=""
	wait_until "$WAIT_PROVISION" \
		"host0's writer to new blocks to end its writes after the ${1}s cut" \
		react_fsync_ended
	rc=$(swrite_stat_field "$FSYNC_OUT" rc)
	out=$(ssh_host_watched 0 \
		"bash $HELPER fsync_judge $UUID2 $FSYNC_STALL_MS" "$WAIT_STAMP") ||
		host_watch_verdict $? 0 \
			"the read-back of the writer's blocks of the ${1}s cut" \
			"$WAIT_STAMP" ||
		die "host0: the fsync_judge verb failed after the ${1}s cut: $out"
	printf '%s\n' "$out" | sed 's/^/  the writer to new blocks: /' >&2
	first=$(printf '%s\n' "$out" | head -n 1)
	case "$first" in
	fsync=judged*rule=stall*) ;;
	*) die "host0: the judge of the writer of the ${1}s cut printed '$first'" ;;
	esac
	assert_eq "$rc" 0 \
		"the exit status of host0's writer to new blocks through the ${1}s cut (cut_s=$2): no write failed"
	assert_eq "$(swrite_stat_field "$first" writes)" "$GCUT_WRITES" \
		"writes the writer of the ${1}s cut logged (cut_s=$2)"
	n=$(swrite_stat_field "$first" failed)
	assert_eq "${n%/*}" 0 \
		"failed writes of the writer of the ${1}s cut (cut_s=$2)"
	assert_eq "$(swrite_stat_field "$first" other)" 0 \
		"blocks of the writer of the ${1}s cut (cut_s=$2) that read neither held nor zeros"
	for f in before inflight_write after; do
		n=$(swrite_stat_field "$first" "$f")
		h=${n#*/}
		n=${n%/*}
		assert_eq "$h" "$n" \
			"the writer's $f writes of the ${1}s cut (cut_s=$2) that read back held: every block it was told done reads back"
	done
	RX_GCUT_STALLED=$(swrite_stat_field "$first" stalled_jobs)
	helper_host 0 fsync_kill >/dev/null || die "host0: the fsync_kill verb failed"
}

# rx_gcut_gate reads the scratch namespace's gate <gate> on role <role>'s
# dnv_tgt into RX_GCUT_GATE (dnv_gate_get) and dies unless it is that gate
# with a failed_deadline counter.
RX_GCUT_GATE=""
rx_gcut_gate() { # <role> <gate>
	local n
	RX_GCUT_GATE=$(ca_rpc "$1" dnv_gate_get "{\"name\":\"$2\"}")
	assert_field "$RX_GCUT_GATE" '.[0].name' "$2" \
		"$1's dnv_gate_get answers the scratch namespace's gate"
	n=$(jq_of "$RX_GCUT_GATE" '.[0].counters.failed_deadline')
	case "$n" in
	'' | *[!0-9]*) die "the gate $2 on $1 reads counters.failed_deadline '$n'" ;;
	esac
	log "  the gate $2 on $1: state $(jq_of "$RX_GCUT_GATE" '.[0].state')," \
		"mode $(jq_of "$RX_GCUT_GATE" '.[0].mode.mode') by" \
		"$(jq_of "$RX_GCUT_GATE" '.[0].mode.by'), holds" \
		"$(jq_of "$RX_GCUT_GATE" '.[0].counters.holds'), failed_deadline $n"
}

# --- step 14 ----------------------------------------------------------------
#
# CUTS OF A WHOLE GROUP (e2e_integtest.md, The cases, react). Every leg of
# slice 0's data groups is cut from the primary — the listener of every disk
# node that holds one, in the suite's nft table — under host0's write loop
# over a scratch volume, for 1, 3, 8, 20 and 60 seconds in turn, the pool
# whole again before each. The loop goes over a pre-written MiB, the step's
# measure of host0's longest write. Through each cut host0 also runs its
# writer to new blocks with no fsync, in a region of the cut's own behind
# the loop's range, every write in a store cluster no write mapped before,
# so that the cut meets the store's allocations and the metadata writes
# that commit them; the cut starts once the writer has FSYNC_PRE writes
# done. After each cut no write of the writer has failed, and every block
# it was told done reads back (fsync_judge by the stall the cut made). A 1 s
# cut is shorter than the leg deadline and a lease: it fails no leg, moves
# no role and makes no repair, which the step asserts. A 3 s cut is shorter
# than a lease, but TCP's retransmission backoff can carry the first leg IO
# after it past the lease (dataplane.md, Known limits), so the step asserts
# at most one failover and no repair; where no failover came, that the
# scratch namespace's gate on the primary is active in mode pass with no IO
# failed at a hold's deadline since before the cut (the agent's gate watch
# ended a hold on error before its deadline, cnagent.md CN65); and at one
# slice, where every write of the writer lands in slice 0, that the writer's
# job met the cut, as a cut that missed the legs' packets stalls nothing.
# The longer cuts are measured: what the primary's mirrors, the worker and
# host0 do is logged (legs failed and re-added, the lease lost and a
# failover, repairs, the pause host0 saw). After every cut no write of
# host0's loop fails and the pool ends whole.
react_group_cut() {
	stage 14 "every leg of slice 0's data groups cut from the primary under host0's writes, ${GCUT_SECS// /, } seconds in turn: what host0, the mirrors, the pool and the worker do"
	local dev trs d fo0 rp0 wmark l_cut l_whole ok out
	local cluster cuts bytes i cut_s fos role gate fd0

	sp_refresh
	sp_read_roles
	cluster=$(sp_field '.sp_conf.bdev_conf.store_conf.cluster_size')
	case "$cluster" in
	'' | *[!0-9]* | 0) die "sp get reports the store cluster '$cluster'" ;;
	esac
	cuts=0
	for d in $GCUT_SECS; do
		cuts=$((cuts + 1))
	done
	bytes=$((GCUT_RANGE_MIB * 1048576 + cuts * GCUT_WRITES * cluster))
	bytes=$(((bytes + TD_UNIT - 1) / TD_UNIT * TD_UNIT))
	ctl_ok td create --name "$TD_GCUT" --size "$bytes"
	GCUT_TD_ID=$(jq_of "$CTL_OUT" '.td_id')
	case "$GCUT_TD_ID" in
	'' | *[!0-9]* | 0) die "td create returned td_id '$GCUT_TD_ID'" ;;
	esac
	wait_until "$WAIT_PROVISION" "$TD_GCUT to report created" td_created "$TD_GCUT"
	wait_until "$WAIT_PROVISION" \
		"the primary to build the volumes of $TD0 and $TD_GCUT" \
		rc_volumes_ready "$PRIMARY_CNTLR_ID" 2
	RX_GCUT_ROOM_LAST=""
	wait_until "$WAIT_PROVISION" \
		"slice 0's store on the primary to have room for $TD_GCUT's share of slice 0, $(((bytes / SLICE_CNT + cluster - 1) / cluster)) cluster(s): the loop's range and $cuts cuts of $GCUT_WRITES new clusters, over $SLICE_CNT slice(s)" \
		rx_gcut_room "$(((bytes / SLICE_CNT + cluster - 1) / cluster))"
	ctl_ok ns create --nqn "$SS0" --idx 2 --td "$TD_GCUT" --uuid "$UUID2"
	GCUT_NS_ID=$(jq_of "$CTL_OUT" '.ns_id')
	case "$GCUT_NS_ID" in
	'' | *[!0-9]* | 0) die "ns create returned ns_id '$GCUT_NS_ID'" ;;
	esac
	wait_ns_exported_all "$SS0" "$SS0_ID" "$GCUT_NS_ID"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID2" optimized
	wait_dev 0 "$UUID2"
	dev=$(host_dev "$UUID2")
	GCUT_PAT="$WORK/pattern-gcut"
	host_make_pattern 0 "$GCUT_PAT" "$GCUT_RANGE_MIB"
	GCUT_PAT_SHA=$(host_sha_range 0 "$GCUT_PAT" "$GCUT_RANGE_MIB") ||
		die "host0: digesting the cut loop's pattern failed"
	host_write_range 0 "$GCUT_PAT" "$dev" "$GCUT_RANGE_MIB" 0
	host_wait_sha 0 "$dev" "$GCUT_RANGE_MIB" "$GCUT_PAT_SHA" "$WAIT_HOST" \
		"host0 to read the cut loop's range back"
	CUT_KMSG_TAG="dnv-e2e-react-gcut-mark-$(hex16 "$CLUSTER_ID")"
	host_kmsg_mark 0 "$CUT_KMSG_TAG"
	helper_host 0 wloop_start "$UUID2" "$GCUT_PAT" "$((GCUT_RANGE_MIB * 256))" \
		"$((5 * (WAIT_BUILD + 60) + WAIT_BUILD))" >&2 ||
		die "host0: starting the write loop failed (its message is above)"
	wait_until "$WAIT_HOST" "host0's write loop to finish $CUT_WARMUP writes" \
		cut_loop_ok_reaches "$CUT_WARMUP" "while warming up"

	i=0
	for d in $GCUT_SECS; do
		RX_GRP_LAST=""
		wait_until "$WAIT_BUILD" \
			"every data group of slice 0 whole on the primary, and no repair, before the ${d}s cut" \
			rx_gcut_whole
		trs=$(rx_gcut_trs)
		fo0=$(worker_failover_cnt)
		wmark=$(worker_log_mark)
		rp0=$(worker_msg_cnt_after "$wmark" "repair stage moved")
		if [ "$d" = 3 ]; then
			role=$(rc_cn_role "$PRIMARY_CN")
			gate=$(ca_gate_name "$(ca_cn_id "$PRIMARY_ADDR")" "$GCUT_NS_ID")
			rx_gcut_gate "$role" "$gate"
			fd0=$(jq_of "$RX_GCUT_GATE" '.[0].counters.failed_deadline')
		fi
		rx_gcut_writer_start "$d" \
			"$((GCUT_RANGE_MIB * 1048576 + i * GCUT_WRITES * cluster))" "$cluster"
		# The loop's count, read after the writer has started and as close
		# to the cut as that allows: the wait after the cut asks for
		# CUT_WARMUP writes more than this count.
		cut_loop_check "before the ${d}s cut"
		ok=$CUT_OK
		l_cut=$(ls_now) || die "the lane's clock could not be read"
		# shellcheck disable=SC2086 # the listeners, one word each
		out=$(rx_gcut_timed "$d" rx-gcut $trs) ||
			die "the ${d}s cut of the listeners ${trs//$'\n'/ } failed: $out"
		log "  every leg of slice 0's data groups was cut for ${d}s (${trs//$'\n'/ }): $out"
		cut_s=$(swrite_stat_field "$out" cut_s)
		if [ "$d" = 1 ]; then
			sp_read_roles_quiet || die "the pool could not be read after the 1 s cut"
			rx_gcut_no_failure "$PRIMARY_CNTLR_ID" ||
				die "a cut of 1 s, shorter than the leg deadline and the lease," \
					"failed a leg of the primary's mirrors"
		fi
		RX_GRP_LAST=""
		wait_until "$WAIT_BUILD" \
			"every data group of slice 0 whole on the primary, and no repair, after the ${d}s cut" \
			rx_gcut_whole
		l_whole=$(ls_now) || die "the lane's clock could not be read"
		wait_until "$WAIT_HOST" \
			"host0's write loop to finish $CUT_WARMUP more writes after the ${d}s cut" \
			cut_loop_ok_reaches "$((ok + CUT_WARMUP))" "after the ${d}s cut"
		cut_loop_check "after the ${d}s cut"
		log "  $(ls_pause "react: a ${d}s cut of slice 0's data group legs to the groups whole again" "$l_cut" "$l_whole")"
		log "  the ${d}s cut: failovers $(($(worker_failover_cnt) - fo0)), repair" \
			"stage moves $(($(worker_msg_cnt_after "$wmark" "repair stage moved") - rp0))," \
			"host0's longest write so far ${CUT_MAX_MS} ms"
		if [ "$d" = 1 ]; then
			assert_eq "$(worker_failover_cnt)" "$fo0" "failovers across the 1 s cut"
			assert_eq "$(worker_msg_cnt_after "$wmark" "repair stage moved")" "$rp0" \
				"repairs across the 1 s cut"
		fi
		rx_gcut_writer_judge "$d" "$cut_s"
		if [ "$d" = 3 ]; then
			fos=$(($(worker_failover_cnt) - fo0))
			assert_between "$fos" 0 1 \
				"failovers across the 3 s cut (cut_s=$cut_s): TCP's retransmission backoff may carry it past the lease once"
			assert_eq "$(worker_msg_cnt_after "$wmark" "repair stage moved")" "$rp0" \
				"repairs across the 3 s cut (cut_s=$cut_s), far below side_unhealthy ${THR_SIDE}s and leg_unhealthy ${THR_LEG}s"
			if [ "$fos" = 0 ]; then
				rx_gcut_gate "$role" "$gate"
				assert_field "$RX_GCUT_GATE" '.[0].state' active \
					"the scratch namespace's gate on the primary after the 3 s cut (cut_s=$cut_s), with no failover"
				assert_field "$RX_GCUT_GATE" '.[0].mode.mode' pass \
					"and it passes IO after the 3 s cut (cut_s=$cut_s), a hold on error ended by the agent's gate watch"
				assert_field "$RX_GCUT_GATE" '.[0].counters.failed_deadline' "$fd0" \
					"IO the gate failed at a hold's deadline across the 3 s cut (cut_s=$cut_s): none"
			else
				log "  the 3 s cut (cut_s=$cut_s) failed the pool over once:" \
					"the old primary's gate is not read"
			fi
			if [ "$SLICE_CNT" = 1 ]; then
				assert_eq "$RX_GCUT_STALLED" 1 \
					"jobs of the writer to new blocks that met the 3 s cut (cut_s=$cut_s), every write of it in slice 0: a cut that missed the legs' packets stalls nothing"
			fi
		fi
		i=$((i + 1))
	done

	out=$(helper_host 0 wloop_stop) || die "host0: the wloop_stop verb failed"
	assert_eq "$out" "wloop=stopped" \
		"host0's write loop stopped at its stop file, every write finished"
	cut_wloop_read || die "host0: the write loop's last summary could not be read"
	[ "$CUT_FAIL" = 0 ] || cut_loop_verdict "at its end"
	log "  $(ls_pause "react: host0's longest write across the group cuts" 0 \
		"$(awk -v m="$CUT_MAX_MS" 'BEGIN { printf "%.3f", m / 1000 }')")"
	cut_kmsg_clean "at the loop's end"
	host_wait_sha 0 "$dev" "$GCUT_RANGE_MIB" "$GCUT_PAT_SHA" "$WAIT_HOST" \
		"host0 to read the cut loop's range back as the pattern"
	ctl_ok ns delete --nqn "$SS0" --idx 2
	assert_field "$CTL_OUT" '.ns_id' "$GCUT_NS_ID" "DeleteNamespaceReply.ns_id"
	wait_dev_gone 0 "$UUID2"
	ctl_ok td delete --name "$TD_GCUT"
	assert_field "$CTL_OUT" '.td_id' "$GCUT_TD_ID" "DeleteThinDeviceReply.td_id"
	check_sha0 "after the group cuts"
}

case_react() {
	CASE=react
	react_snapshot
	react_target
	react_grow
	react_restart
	react_failover
	react_replace
	react_leg_repair
	react_dead_grp
	react_fs_data_leg
	react_fs_double_fault
	react_take_over
	react_migr_cut
	react_drop_target
	react_power_loss 12 swrite
	react_power_loss 13 fsync
	react_group_cut
	case_finish
}

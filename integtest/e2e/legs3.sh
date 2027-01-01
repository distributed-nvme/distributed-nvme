#!/usr/bin/env bash
#
# legs3.sh — the end-to-end suite's legs3 case, an opt-in case
# (e2e_integtest.md): its state, its steps and the functions only this case
# calls. Sourced, never run, by integtest/e2e_test.sh, after lib.sh, setup.sh,
# smoke.sh, ops.sh, copy.sh, react.sh, cutoff.sh, many.sh, upgrade.sh,
# reboot.sh and soak.sh; the rules of the suite, its constants and its state
# are in that driver's header, which also lists the parts and what each
# holds. It reads the pool and the worker's repairs with react.sh's readers
# (rx_dn_down, rx_rep_open, rx_rep_read, rx_grp_whole, rx_dn_up and their
# globals REACT_GRP_ID, REACT_REP_NAME and REACT_REP_LAST).

# ---------------------------------------------------------------------------
# Case: legs3 — a group of three legs loses two of them, and the worker
# repairs both in turn from the one left (e2e_integtest.md, The cases, legs3),
# an opt-in case
# ---------------------------------------------------------------------------
#
# The run gives mirrors of three legs (--legs 3), four disk-node machines and
# one slice (--slice-cnt 1), so slice 0's first data group has its three legs on three machines and the
# fourth machine is free for a new leg. Two of the group's disk nodes die on
# both planes, back to back (rx_dn_down), the one of the smaller leg id
# first, which makes its leg due first. The worker repairs that leg with a
# fresh leg copied from the leg left, while the other dead leg waits on the
# group's repair, as a group has one repair at a time; the copy has a source,
# so the repair is never called off for the second dead leg (dnv-worker.md
# AR8, The drive step). Once the first repair is finished, the worker
# repairs the second leg the same way. The worker's log since the case's
# mark holds no try-to-abort, no record with the trigger other_leg_unhealthy,
# two creates and two finishes of the group, and no failover. The group ends
# whole with three legs, host0 reads its data back through unchanged paths,
# and the two disk nodes come back and remove the sides the pool no longer
# names. The case builds under the reacting thresholds (sp_thresholds).

# The case's group and the legs it names: the group's id, the leg it keeps,
# and the two it loses, the smaller leg id first, with their positions in
# the group's leg_list and their sides' disk nodes.
LEGS3_GRP_ID=""
LEGS3_KEEP_ID=""
LEGS3_LOST_IDS=()
LEGS3_LOST_POS=()
LEGS3_LOST_ADDRS=()
# The worker log's line count at the case's mark (worker_log_mark), the
# applied failovers then (worker_failover_cnt), the primary then, and the
# kernel-log marker of host0.
LEGS3_MARK=0
LEGS3_FAILOVERS=0
LEGS3_PRIMARY=""
LEGS3_KMSG_TAG=""

# legs3_rep_done is true once position <pos> of slice 0's first data group
# holds a leg other than <leg id>: the repair of that leg is finished, its
# new leg in the bad leg's place. A second repair the worker creates for
# the group's other dead leg right after the finish does not hold it back.
# It dies when the group names no repair while <leg id> still sits at
# <pos>: the worker's repair of the leg was aborted and cancelled, which no
# fault of the case leads to, as the group keeps a healthy leg to copy from.
legs3_rep_done() { # <position> <leg id>
	local rep id sig
	ctl_try sp get || return 1
	rep=$(jq_of "$CTL_OUT" "$COPY_GRP0.rep_name")
	id=$(jq_of "$CTL_OUT" "$COPY_GRP0.leg_list[$1].leg_id")
	[ "$id" != "$2" ] && return 0
	[ -n "$rep" ] ||
		die "repair '$REACT_REP_NAME' of group $LEGS3_GRP_ID went away and" \
			"leg $2 is still at position $1: the worker aborted and cancelled" \
			"the repair, though leg $LEGS3_KEEP_ID is left to copy from"
	if ctl_try repair get --name "$rep"; then
		sig="repair $rep $(jq_of "$CTL_OUT" '.repair.rep_stage'), bad leg"
		sig="$sig $(jq_of "$CTL_OUT" '.repair.bad_leg_id_list | join(",")'), new leg"
		sig="$sig $(jq_of "$CTL_OUT" '.repair.new_leg_list[0].leg_id')"
	else
		sig="repair $rep unread: ${CTL_ERR:-dnvctl exit code $CTL_RC}"
	fi
	if [ "$sig" != "$REACT_REP_LAST" ]; then
		REACT_REP_LAST=$sig
		log "  $sig"
	fi
	return 1
}

# legs3_trigger_cnt counts the worker's records after line <mark>
# (worker_log_mark) that carry the trigger <trigger>, whatever their msg.
# Fatal on a log it cannot read, as worker_msg_cnt_after is.
legs3_trigger_cnt() { # <mark> <trigger>
	local n
	case "$2" in
	'' | *[!a-z_]*) die "legs3_trigger_cnt cannot match the trigger '$2'" ;;
	esac
	n=$(ssh_cp "tail -n +$(($1 + 1)) $(worker_log) |
		grep -cF '\"trigger\":\"$2\"' || [ \$? -eq 1 ]") ||
		die "cannot count the '$2' records in $(worker_log) on $CP_IP"
	case "$n" in
	'' | *[!0-9]*) die "the worker log's '$2' count read '$n'" ;;
	esac
	echo "$n"
}

# --- step 1: the group of three legs, and the legs it loses ----------------
legs3_shape() {
	stage 01 "slice 0's first data group: three legs on three machines; the leg it keeps and the two it loses"
	local n vms i id ids sorted
	[ "$LEGS" = 3 ] ||
		die "the legs3 case needs mirrors of three legs (--legs 3), not $LEGS"
	[ "$DN_VM_CNT" = 4 ] ||
		die "the legs3 case needs four disk-node machines (four --dn), not" \
			"$DN_VM_CNT: three for the group's legs and one for a new leg"
	[ "$SLICE_CNT" = 1 ] ||
		die "the legs3 case runs at one slice (--slice-cnt 1), not" \
			"$SLICE_CNT: each lost leg's side must be alone on its disk node"
	react_wait_no_repair
	sp_refresh
	sp_read_roles
	LEGS3_GRP_ID=$(sp_field "$COPY_GRP0.grp_id")
	REACT_GRP_ID=$LEGS3_GRP_ID
	n=$(sp_field "$COPY_GRP0.leg_list | length")
	assert_eq "$n" 3 "the legs of group $LEGS3_GRP_ID"
	vms=$(sp_field \
		"[$COPY_GRP0.leg_list[] | .side_list[] | $SP_SIDE_VM] | unique | length")
	assert_eq "$vms" 3 "the machines group $LEGS3_GRP_ID's legs sit on"
	for ((i = 0; i < 3; i++)); do
		react_leg_alone "$i" ||
			die "leg $(sp_field "$COPY_GRP0.leg_list[$i].leg_id") of group" \
				"$LEGS3_GRP_ID has not one side alone on its disk node: a" \
				"second side there would give the worker another leg to repair"
	done
	# The group keeps its leg at position 0 and loses the other two.
	LEGS3_KEEP_ID=$(sp_field "$COPY_GRP0.leg_list[0].leg_id")
	ids=""
	for ((i = 1; i < 3; i++)); do
		ids="$ids $(sp_field "$COPY_GRP0.leg_list[$i].leg_id"):$i"
	done
	sorted=$(printf '%s\n' $ids | sort -t: -k1,1n)
	LEGS3_LOST_IDS=()
	LEGS3_LOST_POS=()
	LEGS3_LOST_ADDRS=()
	for id in $sorted; do
		LEGS3_LOST_IDS+=("${id%%:*}")
		LEGS3_LOST_POS+=("${id#*:}")
		LEGS3_LOST_ADDRS+=("$(sp_field \
			"$COPY_GRP0.leg_list[${id#*:}].side_list[0].addr_port")")
	done
	LEGS3_PRIMARY=$PRIMARY_CNTLR_ID
	LEGS3_FAILOVERS=$(worker_failover_cnt)
	LEGS3_MARK=$(worker_log_mark)
	LEGS3_KMSG_TAG="dnv-e2e-legs3-mark-$(hex16 "$CLUSTER_ID")"
	host_kmsg_mark 0 "$LEGS3_KMSG_TAG"
	log "  group $LEGS3_GRP_ID keeps leg $LEGS3_KEEP_ID and loses leg" \
		"${LEGS3_LOST_IDS[0]} (position ${LEGS3_LOST_POS[0]}, on" \
		"${LEGS3_LOST_ADDRS[0]}), then leg ${LEGS3_LOST_IDS[1]} (position" \
		"${LEGS3_LOST_POS[1]}, on ${LEGS3_LOST_ADDRS[1]}); the primary is" \
		"cntlr $LEGS3_PRIMARY; the worker's log mark is line $LEGS3_MARK"
	check_sha0 "before the case's faults"
}

# --- step 2: two disk nodes of the group die --------------------------------
legs3_down() {
	stage 02 "two disk nodes of group $LEGS3_GRP_ID die, the smaller leg id's first"
	rx_dn_down "${LEGS3_LOST_ADDRS[0]}"
	# The mirror holds the first leg out before the second dies, so the
	# first leg's health epochs are older and it is due first.
	wait_until "$WAIT_HOST" \
		"the primary's mirror of group $LEGS3_GRP_ID to hold leg ${LEGS3_LOST_IDS[0]} out" \
		rx_leg_out "$LEGS3_GRP_ID" "${LEGS3_LOST_IDS[0]}"
	rx_dn_down "${LEGS3_LOST_ADDRS[1]}"
}

# legs3_repaired runs the worker's repair of the lost leg <k> (0 or 1) to its
# finish: its create seen and read, the bad leg it names the one asked, and
# the leg gone from its position.
legs3_repaired() { # <k>
	local id=${LEGS3_LOST_IDS[$1]} pos=${LEGS3_LOST_POS[$1]}
	REACT_REP_NAME=""
	REACT_REP_LAST=""
	wait_until "$((THR_LEG + WAIT_REACT))" \
		"the worker to create a repair of group $LEGS3_GRP_ID for leg $id (side_unhealthy ${THR_SIDE}s or leg_unhealthy ${THR_LEG}s from the leg's health epoch)" \
		rx_rep_open "$pos" "$id"
	if [ -n "$REACT_REP_NAME" ]; then
		react_rep_name_ok "$REACT_REP_NAME"
		rx_rep_read "$id"
	fi
	REACT_REP_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the worker to move repair ${REACT_REP_NAME:-of leg $id} to STARTED and finish it: the new leg's side provisioned, the primary's mirror copies onto it from leg $LEGS3_KEEP_ID, leg $id leaves the group" \
		legs3_rep_done "$pos" "$id"
	log "  leg $id of group $LEGS3_GRP_ID repaired"
}

# --- step 3: the two repairs, in turn ---------------------------------------
legs3_repairs() {
	stage 03 "the worker repairs leg ${LEGS3_LOST_IDS[0]}, then leg ${LEGS3_LOST_IDS[1]}, from leg $LEGS3_KEEP_ID"
	legs3_repaired 0
	legs3_repaired 1
}

# --- step 4: the worker's records since the mark ----------------------------
legs3_records() {
	stage 04 "the worker's records since the mark: no try-to-abort, two creates, two stage moves to STARTED and two finishes, no failover"
	local started
	assert_eq "$(worker_grp_reaction_cnt "$LEGS3_MARK" "reaction applied" \
		kind repair_abort "$LEGS3_GRP_ID")" 0 \
		"the worker's try-to-aborts of a repair of group $LEGS3_GRP_ID (dnv-worker.md AR8)"
	assert_eq "$(legs3_trigger_cnt "$LEGS3_MARK" other_leg_unhealthy)" 0 \
		"the worker's records with the trigger other_leg_unhealthy"
	assert_eq "$(worker_grp_reaction_cnt "$LEGS3_MARK" "reaction applied" \
		kind repair_create "$LEGS3_GRP_ID")" 2 \
		"the worker's repairs created for group $LEGS3_GRP_ID"
	assert_eq "$(worker_grp_reaction_cnt "$LEGS3_MARK" "reaction applied" \
		kind repair_finish "$LEGS3_GRP_ID")" 2 \
		"the worker's repairs of group $LEGS3_GRP_ID finished"
	assert_eq "$(worker_grp_reaction_cnt "$LEGS3_MARK" "reaction applied" \
		kind repair_cancel "$LEGS3_GRP_ID")" 0 \
		"the worker's repairs of group $LEGS3_GRP_ID cancelled"
	started=$(worker_rep_started "$LEGS3_MARK" "$LEGS3_GRP_ID")
	assert_eq "$(printf '%s\n' "$started" | grep -c . || true)" 2 \
		"the worker's repair stage moved records to STARTED of group $LEGS3_GRP_ID (dnv-worker.md AR11)"
	assert_eq "$(worker_failover_cnt)" "$LEGS3_FAILOVERS" \
		"the worker's applied failovers across the case (a dead leg must not fail the primary over)"
}

# --- step 5: the group whole, the data and the paths unchanged --------------
legs3_whole() {
	stage 05 "group $LEGS3_GRP_ID whole with three legs; host0 reads its data through unchanged paths"
	local legs
	sp_refresh
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$LEGS3_PRIMARY" \
		"the primary after the repairs is the one the case started with"
	assert_field "$SP_JSON" "$COPY_GRP0.leg_list | length" 3 \
		"the legs of group $LEGS3_GRP_ID after the repairs"
	legs=$(sp_field "[$COPY_GRP0.leg_list[].leg_id] | join(\",\")")
	case ",$legs," in
	*",$LEGS3_KEEP_ID,"*) ;;
	*) die "group $LEGS3_GRP_ID holds legs $legs, without leg $LEGS3_KEEP_ID" ;;
	esac
	case ",$legs," in
	*",${LEGS3_LOST_IDS[0]},"* | *",${LEGS3_LOST_IDS[1]},"*)
		die "group $LEGS3_GRP_ID still holds a lost leg: $legs"
		;;
	esac
	RX_GRP_LAST=""
	wait_until "$WAIT_PROVISION" \
		"group $LEGS3_GRP_ID's mirror on the primary to hold its three legs healthy" \
		rx_grp_whole "$PRIMARY_CNTLR_ID" "$LEGS3_GRP_ID" 3
	check_sha0 "after both repairs of group $LEGS3_GRP_ID"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1" optimized
	host_wait_ana 0 "$SS0" "$STANDBY_TRADDR" "$UUID1" inaccessible
	host_kmsg_clean 0 "$LEGS3_KMSG_TAG" "across the repairs of group $LEGS3_GRP_ID"
}

# --- step 6: the two disk nodes come back -----------------------------------
legs3_back() {
	stage 06 "the two disk nodes come back and remove the sides the pool no longer names"
	local k
	for k in 0 1; do
		rx_dn_up "${LEGS3_LOST_ADDRS[$k]}"
	done
	for k in 0 1; do
		wait_until "$WAIT_PROVISION" \
			"the returned disk node to remove the leg subsystem of leg ${LEGS3_LOST_IDS[$k]}, which the pool no longer names" \
			rx_leg_subsys_gone "${LEGS3_LOST_IDS[$k]}"
	done
}

case_legs3() {
	CASE=legs3
	legs3_shape
	legs3_down
	legs3_repairs
	legs3_records
	legs3_whole
	legs3_back
	case_finish
}

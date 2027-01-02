#!/usr/bin/env bash
#
# copy.sh — the end-to-end suite's copy case, of transfer, clone, migration
# and repair (e2e_integtest.md): its state, its steps and the functions only
# this case calls. Sourced, never run, by integtest/e2e_test.sh, after lib.sh,
# setup.sh, smoke.sh and ops.sh (whose ca_ helpers it uses); the rules of the
# suite, its constants and its state are in that driver's header, which also
# lists the parts and what each holds.

# ---------------------------------------------------------------------------
# Case: copy — transfer, clone, migration and repair
# ---------------------------------------------------------------------------
#
# The four RPC groups that move bytes, each judged by the typed rows of the
# pool's primary, the RPC listings of the nodes' dnv_tgt processes, the
# agents' logged mutating RPCs, and data read back: host0 (the kernel host)
# reads setup's digest SHA0, host1 (the SPDK host) writes blocks under seeds
# with a journal and checks them with dnvtest_verify, which names every block
# lost, older than written, or garbage.
#
# A leg moves, or replaces a bad one, by the mirror's replace on the primary:
# the new leg fills from the mirror while the group serves, at the pool's
# fill rate, COPY_FILL_RATE_MIB_S, which the copy case's pool is created with
# (setup_create_sp) so that every copy lasts seconds per region and a fault
# lands in its middle; the CN agent gives it to every mirror
# (dnv_mirror_create, dnv_mirror_start, dnv_mirror_set_options rate_mib_s).

XFER0=x0
CLONE0=k0
TD_CLONE=c0
CLONE_IDX=2
MIGR0=m0
MIGR1=m1
MIGR2=m2
MIGR3=m3
COPY_REP=r0

# The fill rate of the copy case's pool, MiB/s: one 8 MiB region in 8 s.
COPY_FILL_RATE_MIB_S=1

# The clone of stage 02: one cluster per hydrate call, this far apart, so
# that the copy is seen running.
COPY_HYD_PAUSE_MS=500

# host1's controllers: to SS0, to the transfer x0, to the second pool's SS_SRC.
H1_COPY=h1cp
H1_XFER=h1x0
H1_SRC=h1src

# The stamp volume (stages 04 to 04b): COPY_MSTAMP_UNITS td units, every block
# written by host1, so that slice 0's data group holds regions to copy.
TD_MSTAMP=c2
MSTAMP_IDX=3
UUID_MSTAMP=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c05
COPY_MSTAMP_UNITS=12
MSTAMP_BDEV=""
MSTAMP_BLOCKS=0

# The writer volume (stages 04c to 07): host1's verified load runs on it.
# A namespace index is 1 to common.MaxNsCntPerSs (architecture.md,
# Subsystems, namespaces: CreateNamespace): SS0 holds ns 1, the stamp
# volume's and this one at once.
TD_SW=c4
SW_IDX=4
UUID_SW=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c06
COPY_SW_UNITS=4
SW_BDEV=""
SW_BLOCKS=0

# The second pool of stage 07, the clone's source, its volume TD_SRC_MIB MiB:
# TD_SRC_MIB_BASE, or more where the case's pool has more slices than that
# many MiB hold whole clusters of its stores for each (copy_src_build).
SP_SRC=sp1
SS_SRC="$NQN_IT:ss1"
TD_SRC=t0
XFER1=x1
UUID3=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c03
TD_SRC_MIB_BASE=16
TD_SRC_MIB=$TD_SRC_MIB_BASE
CLONE1=k1
TD_CLONE1=c1
# Index 3, the stamp volume's, which stage 04c deleted.
CLONE1_IDX=3
UUID_CLONE1=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c07
COPY_HYD_SLOW_PAUSE_MS=6000
# Stage 08's three clones of the same source, each into a volume of its
# own: one host1 wrote (refused), one a TD_UNIT larger than the source
# (refused), and one deleted with force in the middle of its copy. Index 2,
# stage 02's clone's, which stage 03 deleted, and index 3 again, which stage
# 07's clone left.
CLONE_WRITTEN=k2
TD_WRITTEN=c5
WRITTEN_IDX=2
UUID_WRITTEN=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c08
CLONE_LARGER=k3
TD_LARGER=c6
CLONE_FORCED=k4
TD_FORCED=c8
FORCED_IDX=3
UUID_FORCED=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c0a
SRC_SP_ID=""
COPY_SRC_BUILT=0
# The seed of host1's stamp of the whole source (copy_src_build), and the
# NQN of the source's transfer (stage 07): stage 08 clones the same source.
COPY_SRC_SEED=""
XFER1_NQN=""

# Seeds of host1's writes: each stamp above every earlier one.
COPY_SEED=5000000

# State the stages pass on.
XFER0_ID=""
XNQN=""
XUUID=""
CLONE0_ID=""
COPY_SHA_A=""
COPY_SHA_B=""
COPY_GID=""
COPY_MOVED_LEG=""
COPY_LAST=""
COPY_ALONE_TAGS=()

# The state of shared helpers other parts call (the helpers are in
# integtest/e2e/lib.sh): slice 0's first data group, which the react and
# legs3 cases' leg steps read too; COPY_BM_RECS to SRC_STACK_LAST, the
# readings of lib.sh helpers no part calls (copy_bm_records, grp_md_clean,
# copy_primary_cn_id, src_cntlr_ready, copy_rep_leg_epoch, copy_rep_copying,
# copy_ret_side_healthy); the stamped writer's shape and readings (the react
# case runs the writer); the bound of a host's stamp.
COPY_GRP0='.slice_list[0].data_grp_list[0]'
COPY_BM_RECS=""
COPY_REP_LAST=""
COPY_REP_STAY_NAME=""
MD_STATE_LAST=""
PRIMARY_CN_ID=""
SRC_STACK_LAST=""
SWRITE_UNITS=16
SWRITE_PASS_SECS=16
SWRITE_STOP_WAIT=300
SWRITE_BYTES=0
SWRITE_TD_ID=""
SWRITE_NS_ID=""
SWRITE_OUT=""
SWRITE_RUNNING=0
WAIT_STAMP=300

# copy_seed: COPY_SEED moved past every seed used so far (never in a $(…),
# which would lose the move).
copy_seed() { COPY_SEED=$((COPY_SEED + 1000000)); }

# copy_xfer_uuid <xfer id>: the uuid of a transfer's namespace,
# common.XferNsIdentity: 16 bytes of sha256("dnv-xfer-ns:{cluster}:{sp}:{xfer}"),
# each id %016x, rendered 8-4-4-4-12.
copy_xfer_uuid() {
	local h
	require_cluster_id
	h=$(printf 'dnv-xfer-ns:%s:%s:%s' "$(hex16 "$CLUSTER_ID")" "$(hex16 "${2:-$SP_ID}")" \
		"$(hex16 "$1")" | sha256sum | cut -c1-32)
	printf '%s-%s-%s-%s-%s' "${h:0:8}" "${h:8:4}" "${h:12:4}" "${h:16:4}" "${h:20:12}"
}

# copy_pool_whole <term>: on the primary, every group of the pool has its
# mirror running whole at the term; COPY_LAST names the first that does not.
copy_pool_whole() {
	local doc g
	ctl_try sp get || return 1
	doc=$CTL_OUT
	ca_inspect "$PRIMARY_CNTLR_ID" || return 1
	for g in $(jq_of "$doc" "[$CA_GRPS | .grp_id] | .[]"); do
		if ! ca_mirror_whole "$CTL_OUT" "$g" "$1"; then
			COPY_LAST="group $g: $(jq_of "$CTL_OUT" "(.cntlr_info.grp_id_to_mirror_info // {})[\"$g\"] // {} | {state, term, slot_list} | tojson")"
			return 1
		fi
	done
}

copy_wait_whole() { # <what>
	local term
	sp_refresh
	sp_read_roles
	term=$(ca_pool_term)
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" "every mirror of $SP whole at term $term on the primary — $1" \
		copy_pool_whole "$term"
}

# copy_volume <td> <ns idx> <uuid> <units>: a volume of the case's own,
# exported as a namespace of SS0 and seen by host1 through H1_COPY as the
# bdev ${H1_COPY}n<ns idx>.
copy_volume() {
	local nsid
	ctl_ok td create --name "$1" --size "$(($4 * TD_UNIT))"
	wait_until "$WAIT_PROVISION" "$1 to report created" td_created "$1"
	ctl_ok ns create --nqn "$SS0" --idx "$2" --td "$1" --uuid "$3"
	nsid=$(jq_of "$CTL_OUT" '.ns_id')
	wait_ns_exported "$PRIMARY_CNTLR_ID" "$SS0 ns $2 on cn$PRIMARY_CN" "$SS0_ID" "$nsid"
	ca_h1_bdev_wait "${H1_COPY}n$2"
	assert_eq "$(ca_h1_blocks "${H1_COPY}n$2")" "$(($4 * TD_UNIT / 4096))" \
		"host1 sees $1 whole"
}

copy_volume_delete() { # <td> <ns idx> <uuid>
	ls_rpc host1 dnvtest_close "{\"bdev\":\"${H1_COPY}n$2\"}" > /dev/null || true
	ctl_ok ns delete --nqn "$SS0" --idx "$2"
	wait_until "$WAIT_HOST" "host1 to drop ${H1_COPY}n$2" ca_h1_bdev_gone "${H1_COPY}n$2"
	wait_dev_gone 0 "$3"
	ctl_ok td delete --name "$1"
}

# --- the leg a stage moves or replaces --------------------------------------

# copy_leg_field <leg id> <filter on the leg>: a field of the leg in SP_JSON,
# in its group's leg list or in a migration's or repair's record.
copy_leg_field() {
	sp_field "[$CA_LEGS | select(.leg_id == \"$1\") | $2] | .[0] // \"\""
}

# copy_primary_ids: the pool's roles read again, and COPY_PROLE, COPY_PCNID
# the lane role and the cn_id of the primary's controller node.
COPY_PROLE=""
COPY_PCNID=""
copy_primary_ids() {
	sp_refresh
	sp_read_roles
	COPY_PROLE=$(ca_cn_role "$PRIMARY_ADDR")
	COPY_PCNID=$(ca_cn_id "$PRIMARY_ADDR")
}

# copy_fill <grp id> <leg id>: "<state> <mode> <done> <total>" of the leg's
# slot in the group's mirror, read from the primary's dnv_tgt at once
# (dnv_mirror_get, COPY_PROLE); "none" when the mirror holds no slot of it.
copy_fill() {
	local out
	out=$(ls_rpc "$COPY_PROLE" dnv_mirror_get \
		"{\"name\":\"$(ca_mirror_name "$COPY_PCNID" "$1")\"}") || {
		printf 'unread'
		return 0
	}
	jq_of "$out" "[.[0].legs[]? | select(.bdev == \"$(ca_leg_bdev "$COPY_PCNID" "$2")\")] | .[0] //
		null | if . == null then \"none\" else
		\"\\(.state) \\(.fill.mode // \"-\") \\(.fill.done // 0) \\(.fill.total // 0)\" end"
}

# copy_filling <grp id> <leg id>: the leg fills with regions left to copy.
copy_filling() {
	local f
	f=$(copy_fill "$1" "$2")
	COPY_LAST=$f
	# shellcheck disable=SC2086 # the reading's four words
	set -- $f
	[ "${1:-}" = filling ] && [ "${4:-0}" -gt 0 ] && [ "${3:-0}" -lt "${4:-0}" ]
}

# copy_rate <grp id>: the rate the primary's dnv_tgt holds for the group's
# mirror, MiB/s.
copy_rate() {
	local out
	out=$(ca_rpc "$COPY_PROLE" dnv_mirror_get "{\"name\":\"$(ca_mirror_name "$COPY_PCNID" "$1")\"}")
	jq_of "$out" '.[0].rate_mib_s // "none"'
}

# copy_migr_state <name>: the migration's state, "gone" once `migr get`
# answers NOT_FOUND, "unread" when it fails otherwise.
copy_migr_state() {
	if ctl_try migr get --name "$1"; then
		jq_of "$CTL_OUT" '.migr.state // "MIGR_STATE_COPYING"'
	elif ca_not_found; then
		printf 'gone'
	else
		printf 'unread'
	fi
}

copy_migr_is() { # <name> <state>
	COPY_LAST=$(copy_migr_state "$1")
	[ "$COPY_LAST" = "$2" ]
}

# copy_side_freed <dn addr_port> <side id>: the side is out of its disk
# node's record and its lvol out of the node's dnv_tgt.
copy_side_freed() {
	local out
	ctl_try dn get --addr "$1" || return 1
	[ "$(jq_of "$CTL_OUT" "[.dn_conf.side_ptr_list[]? | select(.side_id == \"$2\")] | length")" = 0 ] ||
		return 1
	out=$(ls_rpc "$(ca_dn_role "$1")" bdev_lvol_get_lvols) || return 1
	[ "$(jq_of "$out" "[.[] | select(.name == \"d4-$(hex16 "$SP_ID")-$(hex16 "$2")\")] | length")" = 0 ]
}

# copy_dn_ready <dn addr_port>: the disk node agent answers with its base
# rows OK, and counts the free extents its record holds.
copy_dn_ready() {
	local free
	ctl_try dn inspect --addr "$1" || return 1
	[ "$(jq_of "$CTL_OUT" '[.dn_info.disk_info.status, .dn_info.listener_info.status,
		.dn_info.lvstore_info.status, .dn_info.local_store_info.status] |
		all(. == "RES_STATUS_OK")')" = true ] || return 1
	free=$(jq_of "$CTL_OUT" '.dn_info.disk_counts.free_ext_cnt // "none"')
	ctl_try dn get --addr "$1" || return 1
	[ "$(jq_of "$CTL_OUT" '.dn_conf.free_ext_cnt')" = "$free" ]
}

# copy_machine_ready <dn role>: every disk node agent of the machine ready.
copy_machine_ready() {
	local v k
	v=${1#dn}
	for ((k = 0; k < DNS_PER_VM; k++)); do
		copy_dn_ready "$(dn_addr "$v" "$k")" || return 1
	done
}

# --- the new leg alone (lab.md_leg_replace (c), data_leg_replace (f)) -------
#
# Every other leg of the group is failed on the primary (dnv_mirror_fail_leg)
# and kept out by a cut of its disk node agent's listener in the suite's
# nftables table, so the group's mirror reads and writes the one leg; a read
# that must come from that leg is made then; the cut ends and the agent adds
# the legs back (catch-up).

copy_alone_is() { # <grp id> <leg id>
	ca_inspect "$PRIMARY_CNTLR_ID" || return 1
	[ "$(jq_of "$CTL_OUT" "(.cntlr_info.grp_id_to_mirror_info // {})[\"$1\"] // {} |
		([.slot_list[]? | select(.state == \"MIRROR_SLOT_STATE_HEALTHY\") | .leg_id] == [\"$2\"])")" = true ]
}

copy_alone_begin() { # <grp id> <leg id>
	local gid=$1 keep=$2 l addr port mname
	copy_primary_ids
	mname=$(ca_mirror_name "$COPY_PCNID" "$gid")
	COPY_ALONE_TAGS=()
	for l in $(sp_field "[$CA_GRPS | select(.grp_id == \"$gid\") | .leg_list[] |
		select(.leg_id != \"$keep\") | .leg_id] | .[]"); do
		addr=$(copy_leg_field "$l" '.side_list[0].nvme_tr_conf.tr_addr')
		port=$(copy_leg_field "$l" '.side_list[0].nvme_tr_conf.tr_svc_id')
		ls_nft_cut_listener "copy-alone-$l" "$addr" "$port" ||
			die "cannot cut leg $l's listener $addr:$port"
		COPY_ALONE_TAGS+=("copy-alone-$l")
		ca_rpc "$COPY_PROLE" dnv_mirror_fail_leg \
			"{\"name\":\"$mname\",\"leg\":\"$(ca_leg_bdev "$COPY_PCNID" "$l")\"}" > /dev/null
		log "  leg $l of group $gid failed on the primary, its listener $addr:$port cut"
	done
	wait_until "$WAIT_HOST" "group $gid's mirror on the primary to hold leg $keep alone healthy" \
		copy_alone_is "$gid" "$keep"
}

copy_alone_end() { # <what>
	local tag
	for tag in "${COPY_ALONE_TAGS[@]}"; do
		ls_nft_undo "$tag" || die "cannot undo the cut $tag"
	done
	COPY_ALONE_TAGS=()
	copy_wait_whole "the failed legs added back after $1"
}

# ---------------------------------------------------------------------------
# Stage 01 — a transfer (lab.transfer)
# ---------------------------------------------------------------------------
#
# xfer create --auto-suspend parks the origin namespace (its gate failed and
# drained, the host's path inaccessible) and exports the volume under the
# transfer's own NQN and namespace identity, read-only, to the hosts it
# admits: host1 alone. host1 reads the origin through it under that
# identity, setup's digest whole, and is refused a write.

copy_xfer_exported() { # <cntlr id> <xfer id> [<sp>]
	ca_inspect "$1" "${3:-$SP}" || return 1
	ca_rows_are "$CTL_OUT" "{a: .cntlr_info.xfer_id_to_subsystem[\"$2\"], b: .cntlr_info.xfer_id_to_namespace[\"$2\"],
		c: .cntlr_info.xfer_id_to_gate[\"$2\"]}" OK
}

copy_transfer() {
	stage 01 "xfer create --auto-suspend: the origin parked, the transfer exported under its own identity, read-only, to host1 alone, which reads $TD0 through it"
	local role out sha r
	sp_refresh
	sp_read_roles
	ctl_ok xfer create --name "$XFER0" --ori-nqn "$SS0" --ori-idx 1 \
		--hosts "${HOST_NQN[1]}" --auto-suspend
	XFER0_ID=$(jq_of "$CTL_OUT" '.xfer_id')
	case "$XFER0_ID" in
	'' | *[!0-9]* | 0) die "xfer create returned xfer_id '$XFER0_ID'" ;;
	esac
	ctl_ok xfer get --name "$XFER0"
	assert_jq "$CTL_OUT" ".xfer.allowed_hosts == [\"${HOST_NQN[1]}\"] and .xfer.auto_suspend and
		.xfer.ori_nqn == \"$SS0\" and .xfer.ori_ns_idx == 1" \
		"the transfer stores host1 alone, auto_suspend, the origin $SS0 ns 1"
	XNQN=$(ca_xfer_nqn "$XFER0_ID")
	XUUID=$(copy_xfer_uuid "$XFER0_ID")
	assert_ne "$XUUID" "$UUID1" "the transfer's namespace uuid is not the origin's"

	wait_until "$WAIT_PROVISION" "the origin's gate to be parked and drained on the primary" \
		ops_gate_parked true
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1" inaccessible
	wait_until "$WAIT_PROVISION" "the primary to export $XFER0 (its subsystem, namespace and gate rows OK)" \
		copy_xfer_exported "$PRIMARY_CNTLR_ID" "$XFER0_ID"
	assert_field "$CTL_OUT" ".cntlr_info.xfer_id_to_gate_info[\"$XFER0_ID\"].mode" GATE_MODE_FAIL_WRITES \
		"the transfer's gate fails writes: the export is read-only"
	role=$(ca_cn_role "$PRIMARY_ADDR")
	out=$(ca_rpc "$role" nvmf_get_subsystems)
	assert_jq "$out" "[.[] | select(.nqn == \"$XNQN\")] | length == 1" \
		"the primary's dnv_tgt holds the transfer's subsystem $XNQN"
	assert_jq "$out" "[.[] | select(.nqn == \"$XNQN\")] | .[0] | (.allow_any_host == false) and
		any(.hosts[]?; .nqn == \"${HOST_NQN[1]}\") and (all(.hosts[]?; .nqn != \"${HOST_NQN[0]}\")) and
		((.namespaces // []) | length == 1) and ((.namespaces[0].uuid | ascii_downcase) == \"$XUUID\")" \
		"$XNQN admits host1 and not host0, its one namespace under the transfer's uuid $XUUID"

	ls_spdk_attach host1 "$H1_XFER" "$PRIMARY_TRADDR" "$PRIMARY_TRSVCID" "$XNQN" > /dev/null ||
		die "host1 cannot attach $XNQN at $PRIMARY_TRADDR:$PRIMARY_TRSVCID"
	ca_h1_bdev_wait "${H1_XFER}n1"
	assert_eq "$(ca_h1_blocks "${H1_XFER}n1")" "$((TD0_SIZE / 4096))" "host1 sees the origin whole"
	sha=$(ca_h1_sha "${H1_XFER}n1" "$BASELINE_MIB")
	assert_eq "$sha" "$SHA0" "host1 reads setup's data through the transfer"
	copy_seed
	r=$(ca_rpc host1 dnvtest_io "{\"bdev\":\"${H1_XFER}n1\",\"op\":\"write\",\"offset_blocks\":0,\"num_blocks\":1,\"seed\":$COPY_SEED}")
	assert_jq "$r" '.status == "failed"' "host1's write through the transfer is refused"

	# Stage 02's reference: the origin's first MiB, and its MiB from the
	# third on, which host1's write to the clone leaves alone.
	[ "$BASELINE_MIB" -ge 3 ] || die "the copy case needs BASELINE_MIB of 3 or more"
	COPY_SHA_A=$(ca_h1_sha "${H1_XFER}n1" 1)
	COPY_SHA_B=$(ca_h1_sha "${H1_XFER}n1" "$((BASELINE_MIB - 2))" 2)
}

# ---------------------------------------------------------------------------
# Stage 02 — a clone (lab.clone)
# ---------------------------------------------------------------------------
#
# A clone into a fresh volume of the same pool, from the transfer: served at
# once (host1 reads the origin's data through the clone's namespace while it
# hydrates), filled in the background over the origin's has-data clusters
# (the origin's has-data bitmap, read per slice while it is parked, appended
# as the clone's chunks), host1's write during the copy kept, the holes zeros
# and left unallocated; once the primary reports the clone detached the
# worker latches it and drains it with no operator's delete.

COPY_CLONE_LAST=""
copy_clone_detached() { # <clone name> <clone id>
	if ! ctl_try clone get --name "$1"; then
		ca_not_found && return 0
		return 1
	fi
	ca_inspect "$PRIMARY_CNTLR_ID" || return 1
	COPY_CLONE_LAST=$(jq_of "$CTL_OUT" "(.cntlr_info.clone_id_to_clone_info // {})[\"$2\"] // {} | tojson")
	[ "$(jq_of "$COPY_CLONE_LAST" '.detached // false')" = true ]
}

copy_clone_gone() { # <clone name> [<sp>]
	! ctl_try clone get --sp "${2:-$SP}" --name "$1" &&
		ca_not_found
}

copy_clone_info() { # <clone id>
	ca_inspect "$PRIMARY_CNTLR_ID" || return 1
	COPY_CLONE_LAST=$(jq_of "$CTL_OUT" "(.cntlr_info.clone_id_to_clone_info // {})[\"$1\"] // {} | tojson")
	[ "$(jq_of "$COPY_CLONE_LAST" '.total // "0"')" != 0 ]
}

# copy_bm_read <slice> is the predicate of a wait on the origin's has-data
# bitmap of slice <slice> (CTL_OUT its reply): the gateway answers it once the
# primary has applied the pool's revision, its proof of the park
# (architecture.md, Bitmap reads); a refusal that says the primary has not
# applied it yet is waited out, as $TD_CLONE's create moved the revision and
# the primary's converge of a wide pool takes seconds; any other refusal
# fails the stage.
copy_bm_read() { # <slice>
	ctl_try td get-bm --name "$TD0" --slice-idx "$1" --start 0 --cnt 0 && return 0
	case "$CTL_ERR" in
	*"FAILED_PRECONDITION: "*"the primary has not applied the park yet"*) return 1 ;;
	esac
	die "td get-bm of $TD0 slice $1 refused (exit $CTL_RC): $CTL_ERR"
}

copy_clone() {
	stage 02 "clone create into $TD_CLONE from the transfer: served at once, hydrated over the origin's has-data clusters, host1's write kept, detached and drained by the worker"
	local unit cl i hex bytes per k bit has=0 seed w_mark nsid sha role lv alloc

	ctl_ok td create --name "$TD_CLONE" --size "$TD0_SIZE"
	wait_until "$WAIT_PROVISION" "$TD_CLONE to report created" td_created "$TD_CLONE"
	sp_refresh
	unit=$(sp_field '.sp_conf.bdev_conf.stripe_conf.unit')
	cl=$(sp_field '.sp_conf.bdev_conf.store_conf.cluster_size')

	# The origin's has-data bitmap of each slice: answered while its one
	# namespace is parked (the transfer's auto_suspend).
	per=$((TD0_SIZE / SLICE_CNT / cl))
	declare -a bms=()
	for ((i = 0; i < SLICE_CNT; i++)); do
		wait_until "$WAIT_PROVISION" "the primary to prove $TD0 parked and its slice $i bitmap read" \
			copy_bm_read "$i"
		hex=$(jq_of "$CTL_OUT" '.bitmap_hex')
		bytes=$(jq_of "$CTL_OUT" '.byte_cnt')
		assert_eq "${#hex}" "$((bytes * 2))" "slice $i's bitmap is two hex digits per byte"
		bms[i]=$hex
		for ((k = 0; k < per; k++)); do
			bit=$(((16#${hex:$((k / 8 * 2)):2} >> (k % 8)) & 1))
			[ "$bit" = 1 ] || has=$((has + 1))
		done
	done
	log "  the origin holds data in $has of its $((per * SLICE_CNT)) clusters"

	w_mark=$(ca_log_mark cp0 worker)
	ctl_ok clone create --name "$CLONE0" --dst-td "$TD_CLONE" --src-nqn "$XNQN" --src-idx 1 \
		--src-slices "$SLICE_CNT" --src-stripe "$unit" --src-cluster "$cl" \
		--hydrate-batch 1 --hydrate-pause-ms "$COPY_HYD_PAUSE_MS"
	CLONE0_ID=$(jq_of "$CTL_OUT" '.clone_id')
	case "$CLONE0_ID" in
	'' | *[!0-9]* | 0) die "clone create returned clone_id '$CLONE0_ID'" ;;
	esac
	# The appends follow at once; a clone already whole and latched refuses
	# them, which is logged and ends the appends.
	for ((i = 0; i < SLICE_CNT; i++)); do
		if ! ctl_try clone append-bm --name "$CLONE0" --src-slice-idx "$i" --bm-idx 0 \
			--bm-hex "${bms[$i]}" --src-start-cluster 0; then
			copy_clone_gone "$CLONE0" ||
				die "clone append-bm of slice $i was refused while the clone stands: $CTL_ERR"
			log "  the clone was whole and drained before slice $i's chunk: the appends end"
			break
		fi
	done

	ctl_ok ns create --nqn "$SS0" --idx "$CLONE_IDX" --td "$TD_CLONE" --uuid "$UUID2"
	nsid=$(jq_of "$CTL_OUT" '.ns_id')
	wait_ns_exported "$PRIMARY_CNTLR_ID" "$SS0 ns $CLONE_IDX on cn$PRIMARY_CN" "$SS0_ID" "$nsid"
	ca_h1_attach "$H1_COPY" "$SS0"
	ca_h1_bdev_wait "${H1_COPY}n$CLONE_IDX"

	# Served at once: the origin's first MiB through the clone, then host1's
	# write of the second MiB, during the copy where it still runs.
	if copy_clone_info "$CLONE0_ID"; then
		log "  the clone while host1 reads it: $COPY_CLONE_LAST"
	fi
	sha=$(ca_h1_sha "${H1_COPY}n$CLONE_IDX" 1)
	assert_eq "$sha" "$COPY_SHA_A" "host1 reads the origin's first MiB through the clone"
	copy_seed
	seed=$COPY_SEED
	ca_h1_stamp "${H1_COPY}n$CLONE_IDX" 256 256 "$seed" clone
	if copy_clone_info "$CLONE0_ID"; then
		log "  the clone after host1's write: $COPY_CLONE_LAST"
	fi

	wait_until "$WAIT_PROVISION" "the primary to report the clone $CLONE0 detached, or the worker to drain it" \
		copy_clone_detached "$CLONE0" "$CLONE0_ID"
	[ -z "$COPY_CLONE_LAST" ] || log "  the clone's last reading: $COPY_CLONE_LAST"
	wait_until "$WAIT_PROVISION" "the worker to latch and drain the clone $CLONE0" copy_clone_gone "$CLONE0"
	assert_ge "$(ca_log_find cp0 worker "$w_mark" '"msg":"clone latched"' | grep -c . || true)" 1 \
		"the worker's log holds the clone's latch"

	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID2" optimized
	wait_dev 0 "$UUID2"
	host_io_sizes_check 0 "$UUID2" 1 "the clone's ns $CLONE_IDX of $SS0"

	# What hydration left in the clone's lvols, logged.
	role=$(ca_cn_role "$PRIMARY_ADDR")
	lv=$(ca_rpc "$role" bdev_lvol_get_lvols)
	alloc=$(jq_of "$lv" "[.[] | select(.name == \"c3-$(hex16 "$(ops_td_id "$TD_CLONE")")\") |
		.num_allocated_clusters // 0] | add // 0")
	log "  the clone's lvols hold $alloc allocated clusters; the origin held data in $has," \
		"host1 wrote 1 MiB (a chunk that reached the primary after its cluster's copy skips nothing)"
}

# ---------------------------------------------------------------------------
# Stage 03 — the transfer's end
# ---------------------------------------------------------------------------
#
# xfer delete --force takes the export away and serves the origin again;
# with no source left, the clone's volume holds what hydration copied and
# what host1 wrote, read through host0 and host1.

copy_xfer_gone() {
	local out
	out=$(ls_tgt_listing "$(ca_cn_role "$PRIMARY_ADDR")") || return 1
	[ "$(jq_of "$out" "[.subsystems[] | select(. == \"$XNQN\")] | length")" = 0 ]
}

copy_xfer_delete() {
	stage 03 "xfer delete --force: the origin served again, the transfer gone from the primary; host0 and host1 read both namespaces"
	local dev2 sha
	ca_h1_detach "$H1_XFER"
	ctl_ok xfer delete --name "$XFER0" --force
	ctl_fail NOT_FOUND xfer get --name "$XFER0"
	wait_until "$WAIT_PROVISION" "the origin's gate to serve again on the primary" ops_gate_parked false
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1" optimized
	wait_until "$WAIT_PROVISION" "the primary's dnv_tgt to drop the transfer's subsystem $XNQN" copy_xfer_gone
	check_sha0 "after the transfer was deleted"

	dev2=$(host_dev "$UUID2")
	host_drop_caches 0 || die "host0: dropping caches failed"
	sha=$(host_sha_range 0 "$dev2" 1) || die "host0's read of the clone failed"
	assert_eq "$sha" "$COPY_SHA_A" "host0 reads the origin's first MiB from the clone, no source left"
	sha=$(host_sha_range 0 "$dev2" "$((BASELINE_MIB - 2))" 2) || die "host0's read of the clone failed"
	assert_eq "$sha" "$COPY_SHA_B" "host0 reads the origin's MiB from the third on from the clone"
	ca_h1_verify "${H1_COPY}n$CLONE_IDX" 256 256 clone "host1's write during the copy is kept"
	if [ "$((TD0_SIZE / 1048576))" -gt "$BASELINE_MIB" ]; then
		ca_h1_jadd hole "A $((BASELINE_MIB * 256)) $(((TD0_SIZE / 1048576 - BASELINE_MIB) * 256))"
		ca_h1_verify "${H1_COPY}n$CLONE_IDX" "$((BASELINE_MIB * 256))" \
			"$(((TD0_SIZE / 1048576 - BASELINE_MIB) * 256))" hole "the clone's holes read zeros"
	fi
	copy_volume_delete "$TD_CLONE" "$CLONE_IDX" "$UUID2"
}

# ---------------------------------------------------------------------------
# Stage 04 — migrations (lab.md_leg_replace (a), (c), data_leg_replace (f))
# ---------------------------------------------------------------------------
#
# A migration moves slice 0's data group's first leg to another disk node:
# a new leg, which the primary's mirror takes in the old leg's place by its
# replace (dnv_mirror_replace_leg), filling at the pool's rate; a finish is
# refused until the copy is whole, then frees the old side. The stamp host1
# wrote before it reads back from the new leg alone. A second migration is
# cancelled while its leg fills: the primary fails the filling leg and takes
# it out (dnv_mirror_fail_leg, dnv_mirror_remove_leg), the group keeps its
# legs and the stamp reads back.

copy_mstamp_create() {
	local seed
	copy_volume "$TD_MSTAMP" "$MSTAMP_IDX" "$UUID_MSTAMP" "$COPY_MSTAMP_UNITS"
	MSTAMP_BDEV=${H1_COPY}n$MSTAMP_IDX
	MSTAMP_BLOCKS=$((COPY_MSTAMP_UNITS * TD_UNIT / 4096))
	copy_seed
	seed=$COPY_SEED
	ca_h1_stamp "$MSTAMP_BDEV" 0 "$MSTAMP_BLOCKS" "$seed" mstamp
	ca_h1_verify "$MSTAMP_BDEV" 0 "$MSTAMP_BLOCKS" mstamp "the stamp before the migration"
}

# copy_migrate <name> <leg id>: `migr create` of the leg's side; sets
# COPY_NEW_LEG, COPY_NEW_SIDE, COPY_NEW_ADDR, COPY_SRC_SIDE, COPY_SRC_ADDR.
COPY_NEW_LEG=""
COPY_NEW_SIDE=""
COPY_NEW_ADDR=""
COPY_SRC_SIDE=""
COPY_SRC_ADDR=""
copy_migrate() {
	local name=$1 leg=$2 doc
	sp_refresh
	COPY_SRC_SIDE=$(copy_leg_field "$leg" '.side_list[0].side_id')
	COPY_SRC_ADDR=$(copy_leg_field "$leg" '.side_list[0].addr_port')
	case "$COPY_SRC_SIDE" in
	'' | *[!0-9]*) die "leg $leg carries side '$COPY_SRC_SIDE'" ;;
	esac
	ctl_ok migr create --name "$name" --src-side "$COPY_SRC_SIDE"
	COPY_NEW_LEG=$(jq_of "$CTL_OUT" '.new_leg_id')
	case "$COPY_NEW_LEG" in
	'' | *[!0-9]* | 0) die "migr create returned new_leg_id '$COPY_NEW_LEG'" ;;
	esac
	ctl_ok migr get --name "$name"
	doc=$CTL_OUT
	assert_field "$doc" '.migr.src_side_id' "$COPY_SRC_SIDE" "the migration moves side $COPY_SRC_SIDE"
	assert_field "$doc" '.migr.new_leg.leg_id' "$COPY_NEW_LEG" "the migration's new leg"
	COPY_NEW_SIDE=$(jq_of "$doc" '.migr.dst_side_id')
	COPY_NEW_ADDR=$(jq_of "$doc" '.migr.new_leg.side_list[0].addr_port')
	assert_ne "$COPY_NEW_ADDR" "$COPY_SRC_ADDR" "the new side is on another disk node"
	assert_jq "$SP_JSON" "[$CA_GRPS | select(.grp_id == \"$COPY_GID\") | .leg_list[].side_list[].addr_port |
		select(. == \"$COPY_NEW_ADDR\")] | length == 0" \
		"the new side is on a disk node outside the group"
	log "  $name: leg $leg's side $COPY_SRC_SIDE on $COPY_SRC_ADDR to new leg $COPY_NEW_LEG," \
		"side $COPY_NEW_SIDE on $COPY_NEW_ADDR"
}

copy_migration() {
	stage 04 "migr create under the pool's fill rate: the primary replaces the leg, finish refused until whole, then frees the old side; the stamp read from the new leg alone; a second migration cancelled while its leg fills"
	local role cnid mark leg stay term t0 t1 n nf nr mname rate

	copy_primary_ids
	role=$COPY_PROLE
	cnid=$COPY_PCNID
	term=$(ca_pool_term)
	assert_field "$SP_JSON" '.sp_conf.bdev_conf.fill_rate_mib_s' "$COPY_FILL_RATE_MIB_S" \
		"the copy case's pool carries the fill rate"
	COPY_GID=$(sp_field '.slice_list[0].data_grp_list[0].grp_id')
	mname=$(ca_mirror_name "$cnid" "$COPY_GID")
	rate=$(copy_rate "$COPY_GID")
	assert_eq "$rate" "$COPY_FILL_RATE_MIB_S" "the primary's dnv_tgt holds the pool's fill rate for $mname"
	copy_mstamp_create

	# The first migration.
	leg=$(sp_field '.slice_list[0].data_grp_list[0].leg_list[0].leg_id')
	mark=$(ca_log_mark "$role" agent)
	t0=$(ls_now)
	copy_migrate "$MIGR0" "$leg"
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" "the primary's mirror to fill the new leg $COPY_NEW_LEG with regions left" \
		copy_filling "$COPY_GID" "$COPY_NEW_LEG"
	log "  new leg $COPY_NEW_LEG: $COPY_LAST (state mode done total)"
	assert_eq "$(copy_migr_state "$MIGR0")" MIGR_STATE_COPYING "the migration copies"
	ctl_fail_grep FAILED_PRECONDITION "is not whole yet" migr finish --name "$MIGR0"
	n=$(ca_rpc_count "$role" agent "$mark" dnv_mirror_replace_leg \
		"(.params.name == \"$mname\" and .params.new == \"$(ca_leg_bdev "$cnid" "$COPY_NEW_LEG")\")")
	assert_ge "$n" 1 "the primary's agent replaced the leg by the new one (dnv_mirror_replace_leg)"
	assert_jq "$(ca_rpc_calls "$role" agent "$mark" dnv_mirror_replace_leg | tail -n 1)" \
		"(.params.old | length) > 0" "the replace names the old leg"
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" "$MIGR0 to be whole" copy_migr_is "$MIGR0" MIGR_STATE_WHOLE
	t1=$(ls_now)
	log "  copy_s=$(awk -v a="$t0" -v b="$t1" 'BEGIN { printf "%.2f", b - a }') ($MIGR0 from its create to whole)"
	ctl_migr_finish "$MIGR0" ||
		die "migr finish --name $MIGR0 failed: ${CTL_ERR:-dnvctl exit code $CTL_RC}"
	wait_until "$WAIT_PROVISION" "$MIGR0 to be gone" copy_migr_is "$MIGR0" gone
	sp_refresh
	assert_jq "$SP_JSON" "[$CA_GRPS | select(.grp_id == \"$COPY_GID\") | .leg_list[].leg_id] |
		(index(\"$COPY_NEW_LEG\") != null) and (index(\"$leg\") == null)" \
		"the new leg took the old leg's place in group $COPY_GID"
	assert_eq "$(copy_leg_field "$COPY_NEW_LEG" '.side_list[0].addr_port')" "$COPY_NEW_ADDR" \
		"the moved leg's side is on $COPY_NEW_ADDR"
	wait_until "$WAIT_PROVISION" "the old side $COPY_SRC_SIDE to be freed on $COPY_SRC_ADDR" \
		copy_side_freed "$COPY_SRC_ADDR" "$COPY_SRC_SIDE"
	copy_wait_whole "the first migration"
	assert_eq "$(ca_pool_term)" "$term" "the migration moved no primary"
	COPY_MOVED_LEG=$COPY_NEW_LEG
	check_sha0 "after the first migration"

	if [ "$LEGS" -ge 2 ]; then
		copy_alone_begin "$COPY_GID" "$COPY_MOVED_LEG"
		ca_h1_verify "$MSTAMP_BDEV" 0 "$MSTAMP_BLOCKS" mstamp "the stamp read from the moved leg alone"
		check_sha0 "with group $COPY_GID served by the moved leg alone"
		copy_alone_end "the read from the moved leg alone"
	fi

	# The second migration, cancelled while its leg fills.
	sp_refresh
	stay=$(sp_field "[$CA_GRPS | select(.grp_id == \"$COPY_GID\") | .leg_list[] | .leg_id] | .[-1]")
	mark=$(ca_log_mark "$role" agent)
	copy_migrate "$MIGR1" "$stay"
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" "the primary's mirror to fill $MIGR1's new leg $COPY_NEW_LEG with regions left" \
		copy_filling "$COPY_GID" "$COPY_NEW_LEG"
	log "  new leg $COPY_NEW_LEG: $COPY_LAST (state mode done total)"
	copy_seed
	ca_h1_stamp "$MSTAMP_BDEV" 0 256 "$COPY_SEED" mstamp
	ctl_ok migr cancel --name "$MIGR1"
	wait_until "$WAIT_PROVISION" "$MIGR1 to be aborted (the filling leg out of the mirror) or gone" \
		copy_migr_aborted "$MIGR1"
	if [ "$COPY_LAST" = MIGR_STATE_ABORTED ]; then
		ctl_fail_grep FAILED_PRECONDITION "is aborted" migr finish --name "$MIGR1"
		ctl_ok migr cancel --name "$MIGR1"
	fi
	wait_until "$WAIT_PROVISION" "$MIGR1 to be gone" copy_migr_is "$MIGR1" gone
	nf=$(ca_rpc_count "$role" agent "$mark" dnv_mirror_fail_leg "(.params.name == \"$mname\")")
	nr=$(ca_rpc_count "$role" agent "$mark" dnv_mirror_remove_leg "(.params.name == \"$mname\")")
	log "  after the cancel: $nf fail and $nr remove call(s) on $mname"
	assert_ge "$nf" 1 "the primary's agent failed the filling leg (cancel = fail the filling leg)"
	sp_refresh
	assert_jq "$SP_JSON" "[$CA_GRPS | select(.grp_id == \"$COPY_GID\") | .leg_list[].leg_id] |
		(index(\"$stay\") != null) and (index(\"$COPY_NEW_LEG\") == null)" \
		"the cancelled migration left group $COPY_GID its legs"
	wait_until "$WAIT_PROVISION" "$MIGR1's new side $COPY_NEW_SIDE to be freed on $COPY_NEW_ADDR" \
		copy_side_freed "$COPY_NEW_ADDR" "$COPY_NEW_SIDE"
	copy_wait_whole "the cancelled migration"
	ca_h1_verify "$MSTAMP_BDEV" 0 "$MSTAMP_BLOCKS" mstamp "the stamps after the cancel"
	check_sha0 "after a cancelled migration"
}

copy_migr_aborted() { # <name>
	COPY_LAST=$(copy_migr_state "$1")
	[ "$COPY_LAST" = MIGR_STATE_ABORTED ] || [ "$COPY_LAST" = gone ]
}

# ---------------------------------------------------------------------------
# Stage 04b — the destination machine killed in the middle of the copy
# (a machine's reset is a kill -9 of its dnv_tgt and agents on the lane,
# lab.data_leg_replace (b))
# ---------------------------------------------------------------------------
#
# A third migration of the moved leg; while its new leg fills, the whole
# disk-node machine of the new side is killed — every agent of it and its
# dnv_tgt, so every leg it carries with it — and started again: the group
# serves from its other leg meanwhile; the machine stays down until the
# primary's mirror holds the new leg out of its copy (as the lab holds it
# until its slot is gone): the copy's write to it waits on the leg's
# controller, which bdev_nvme gives up after ctrlr_loss_timeout_sec, and a
# machine back sooner may see the copy just go on after the reconnect. Once
# the machine is back its legs come back, the new leg is taken into the
# mirror again (a replace, or an add when the old leg is out too, or a
# re-add), the copy ends and the migration finishes; the stamp written
# before the kill reads back from the moved leg alone.

# copy_steer_off <grp id> <leg id>: every enabled disk node of the machines
# that hold the group's other legs disabled (a scheduling flag: what they
# serve is untouched), so that the allocator puts the leg's migration's new
# side on another machine and a kill of that machine leaves the group its
# other legs (a disk-node machine is shared: E2E4). COPY_STEERED names the
# disk nodes it disabled, which copy_steer_back enables again.
COPY_STEERED=""
COPY_STEER_VMS=""
copy_steer_off() {
	local addr v k a
	COPY_STEER_VMS=""
	for addr in $(sp_field "[$CA_GRPS | select(.grp_id == \"$1\") | .leg_list[] |
		select(.leg_id != \"$2\") | .side_list[0].addr_port] | .[]"); do
		v=$(dn_vm_of_addr "$addr")
		[ "$v" != none ] || die "the group's leg side $addr is on no --dn machine"
		case " $COPY_STEER_VMS " in *" $v "*) continue ;; esac
		COPY_STEER_VMS="$COPY_STEER_VMS $v"
		for ((k = 0; k < DNS_PER_VM; k++)); do
			a=$(dn_addr "$v" "$k")
			ctl_ok dn get --addr "$a"
			[ "$(jq_of "$CTL_OUT" '.dn_conf.disabled')" != true ] || continue
			ctl_ok dn set-disabled --addr "$a" --disabled
			COPY_STEERED="$COPY_STEERED $a"
		done
	done
	log "  disabled for the migration's placement, the disk nodes of machine(s)$COPY_STEER_VMS:$COPY_STEERED"
}

copy_steer_back() {
	local a
	for a in $COPY_STEERED; do
		ctl_ok dn set-disabled --addr "$a" --disabled=false
	done
	COPY_STEERED=""
}

# copy_leg_left <grp id> <leg id>: the primary's mirror holds the leg in no
# slot, or in one that neither fills nor is healthy.
copy_leg_left() {
	local f
	f=$(copy_fill "$1" "$2")
	COPY_LAST=$f
	case $f in
	none | out* | failing* | removed*) return 0 ;;
	esac
	return 1
}

copy_migr_crash() {
	stage 04b "a disk-node machine killed (kill -9 of its dnv_tgt and agents) during a migration's copy onto it: the replace again, the copy to its end, the stamp read from the moved leg alone"
	local role cnid mark dnrole t0 t1 t2 n nr na seed bdev
	if [ "$LEGS" -lt 2 ]; then
		log "  one leg per group: a machine's death takes its legs' slices with it; the stage needs two legs"
		return 0
	fi
	copy_primary_ids
	role=$COPY_PROLE
	cnid=$COPY_PCNID
	copy_seed
	seed=$COPY_SEED
	ca_h1_stamp "$MSTAMP_BDEV" 0 "$MSTAMP_BLOCKS" "$seed" mstamp
	mark=$(ca_log_mark "$role" agent)
	copy_steer_off "$COPY_GID" "$COPY_MOVED_LEG"
	copy_migrate "$MIGR2" "$COPY_MOVED_LEG"
	copy_steer_back
	case " $COPY_STEER_VMS " in
	*" $(dn_vm_of_addr "$COPY_NEW_ADDR") "*)
		die "$MIGR2's new side $COPY_NEW_ADDR is on a machine of the group's other legs"
		;;
	esac
	dnrole=$(ca_dn_role "$COPY_NEW_ADDR")
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" "the primary's mirror to fill $MIGR2's new leg $COPY_NEW_LEG with regions left" \
		copy_filling "$COPY_GID" "$COPY_NEW_LEG"
	log "  new leg $COPY_NEW_LEG before the kill: $COPY_LAST (state mode done total)"
	t0=$(ls_node_kill "$dnrole") || die "the kill of $dnrole failed"
	log "  $dnrole killed (its dnv_tgt and every agent of it) at $t0"
	sleep 3
	check_sha0 "with $dnrole dead, every group served by its other leg"
	ca_h1_verify "$MSTAMP_BDEV" 0 "$MSTAMP_BLOCKS" mstamp "the stamp with $dnrole dead"
	t1=$(ls_now)
	ca_pause "$dnrole dead under host reads" "$t0" "$t1"
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" "the primary's mirror to hold $MIGR2's new leg $COPY_NEW_LEG out while $dnrole is dead" \
		copy_leg_left "$COPY_GID" "$COPY_NEW_LEG"
	log "  new leg $COPY_NEW_LEG with $dnrole dead: $COPY_LAST"
	ca_pause "$dnrole's kill to the new leg out of its copy" "$t0" "$(ls_now)"
	ls_node_restart "$dnrole" || die "$dnrole did not start again"
	wait_until "$WAIT_PROVISION" "every disk node agent of $dnrole to be ready again" \
		copy_machine_ready "$dnrole"
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" "$MIGR2 to be whole after $dnrole's return" \
		copy_migr_is "$MIGR2" MIGR_STATE_WHOLE
	t2=$(ls_now)
	ca_pause "$dnrole's kill to $MIGR2 whole" "$t0" "$t2"
	bdev=$(ca_leg_bdev "$cnid" "$COPY_NEW_LEG")
	n=$(ca_rpc_count "$role" agent "$mark" dnv_mirror_replace_leg "(.params.new == \"$bdev\")")
	nr=$(ca_rpc_count "$role" agent "$mark" dnv_mirror_readd_leg "(.params.bdev == \"$bdev\")")
	na=$(ca_rpc_count "$role" agent "$mark" dnv_mirror_add_leg "(.params.bdev == \"$bdev\")")
	log "  the agent's calls on leg $COPY_NEW_LEG since the create: $n replace, $na add, $nr re-add"
	assert_ge "$((n + na + nr))" 2 "the new leg was taken into the mirror again once $dnrole was back"
	ctl_migr_finish "$MIGR2" ||
		die "migr finish --name $MIGR2 failed: ${CTL_ERR:-dnvctl exit code $CTL_RC}"
	wait_until "$WAIT_PROVISION" "$MIGR2 to be gone" copy_migr_is "$MIGR2" gone
	wait_until "$WAIT_PROVISION" "the old side $COPY_SRC_SIDE to be freed on $COPY_SRC_ADDR" \
		copy_side_freed "$COPY_SRC_ADDR" "$COPY_SRC_SIDE"
	copy_wait_whole "$dnrole's return"
	COPY_MOVED_LEG=$COPY_NEW_LEG
	copy_alone_begin "$COPY_GID" "$COPY_MOVED_LEG"
	ca_h1_verify "$MSTAMP_BDEV" 0 "$MSTAMP_BLOCKS" mstamp "the stamp written before the kill, from the moved leg alone"
	copy_alone_end "the read from the moved leg alone"
	check_sha0 "after the migration that outlived its destination's kill"
}

# ---------------------------------------------------------------------------
# Stage 04c — the moved leg's machine killed under writes (a machine's reset
# is a kill -9 of its processes on the lane, lab.data_leg_fail_readd (a))
# ---------------------------------------------------------------------------
#
# host1's verified writer runs on a volume of its own; the disk-node machine
# of the moved leg is killed and started again within seconds; the mirrors
# fail its legs at the first IO error and the writes go on to the other legs;
# once it is back every leg of it is added back (catch-up). The writer loses
# no write and fails none, and every acknowledged write reads back from the
# moved leg alone: an acknowledged write is durable.

copy_sw_create() {
	copy_volume "$TD_SW" "$SW_IDX" "$UUID_SW" "$COPY_SW_UNITS"
	SW_BDEV=${H1_COPY}n$SW_IDX
	SW_BLOCKS=$((COPY_SW_UNITS * TD_UNIT / 4096))
	ca_h1_jadd sw "A 0 $SW_BLOCKS"
}

copy_sw_start() {
	copy_seed
	ca_h1_load_start "$1" "$SW_BDEV" 0 "$SW_BLOCKS" sw "$COPY_SEED"
}

copy_sw_end() { # <name> <what>
	ca_h1_load_stop "$1" "$2"
	ca_h1_verify "$SW_BDEV" 0 "$SW_BLOCKS" sw "$2"
}

copy_migr_crash_unflushed() {
	stage 04c "the moved leg's disk-node machine killed and back within seconds under host1's writer: its legs caught up, no write lost, every acknowledged write read from the moved leg alone"
	local role mark dnrole addr t0 t1 t2 n
	copy_volume_delete "$TD_MSTAMP" "$MSTAMP_IDX" "$UUID_MSTAMP"
	copy_sw_create
	if [ "$LEGS" -lt 2 ]; then
		log "  one leg per group: a machine's death takes its legs' slices with it; the stage needs two legs"
		return 0
	fi
	copy_primary_ids
	role=$COPY_PROLE
	addr=$(copy_leg_field "$COPY_MOVED_LEG" '.side_list[0].addr_port')
	dnrole=$(ca_dn_role "$addr")
	mark=$(ca_log_mark "$role" agent)
	copy_sw_start copy-unflushed
	sleep 3
	t0=$(ls_node_kill "$dnrole") || die "the kill of $dnrole failed"
	log "  $dnrole killed under the writer at $t0"
	sleep 3
	ca_h1_load_ok copy-unflushed || die "host1's writer met a failure with $dnrole dead"
	ls_node_restart "$dnrole" || die "$dnrole did not start again"
	t1=$(ls_now)
	ca_pause "$dnrole dead under the writer" "$t0" "$t1"
	wait_until "$WAIT_PROVISION" "every disk node agent of $dnrole to be ready again" \
		copy_machine_ready "$dnrole"
	copy_wait_whole "$dnrole's return under the writer"
	t2=$(ls_now)
	ca_pause "$dnrole's kill to every mirror whole" "$t0" "$t2"
	n=$(ca_rpc_count "$role" agent "$mark" dnv_mirror_readd_leg)
	log "  the agent's re-adds since the kill: $n"
	assert_ge "$n" 1 "the primary's agent added $dnrole's legs back (dnv_mirror_readd_leg)"
	copy_sw_end copy-unflushed "the writer across $dnrole's kill"
	copy_alone_begin "$COPY_GID" "$COPY_MOVED_LEG"
	ca_h1_verify "$SW_BDEV" 0 "$SW_BLOCKS" sw "every acknowledged write, from the moved leg alone"
	copy_alone_end "the read from the moved leg alone"
	check_sha0 "after the moved leg's machine was killed under writes"
}

# ---------------------------------------------------------------------------
# Stage 04d — a disk-node machine away past the controller-loss give-up
# ---------------------------------------------------------------------------
#
# The moved leg's disk-node machine is killed and kept away until the
# primary's bdev_nvme has given up every controller of its legs (its
# ctrlr_loss_timeout_sec, 30 s); while it stays away the primary's agent asks
# for nothing (its read's dial of the machine's listener fails), and once it
# is back the agent's read names its legs (cnagent.md CN10, CN63), the worker
# sends the same request again, and the converge attaches every leg again and
# re-adds it: the pool's revision does not move, no repair and no failover
# follow, and host1's writer loses nothing.

# copy_ctrls_gone <v> <traddr>: controller node v's dnv_tgt answers its
# controller listing and lists no controller with a path to traddr.
copy_ctrls_gone() {
	local j n
	j=$(cn_leg_ctrls "$1" 2>/dev/null) || return 1
	n=$(printf '%s' "$j" | "$JQ" -r --arg a "$2" \
		'[.[]? | .ctrlrs[]? | select(.trid.traddr == $a)] | length')
	COPY_LAST="$n controllers with a path to $2"
	[ "$n" = 0 ]
}

# copy_leg_row <cntlr id> <leg id>: "<status> <details>" of the leg's row in
# the cntlr's latest report.
copy_leg_row() {
	ca_inspect "$1" || return 1
	jq_of "$CTL_OUT" "(.cntlr_info.leg_id_to_leg // {})[\"$2\"] // {} |
		\"\\(.status // \"none\") \\(.details // \"\")\""
}

copy_dn_away() {
	stage 04d "a disk-node machine away for more than 30 s comes back: its legs are attached again and re-added, with no other change of the pool"
	local role mark dnrole addr traddr rev legs fo t0 t1 t2 n nr row reps
	if [ "$LEGS" -lt 2 ]; then
		log "  one leg per group: a machine's death takes its legs' slices with it; the stage needs two legs"
		return 0
	fi
	copy_primary_ids
	role=$COPY_PROLE
	addr=$(copy_leg_field "$COPY_MOVED_LEG" '.side_list[0].addr_port')
	traddr=$(copy_leg_field "$COPY_MOVED_LEG" '.side_list[0].nvme_tr_conf.tr_addr')
	dnrole=$(ca_dn_role "$addr")
	rev=$(sp_field '.sp_rev.revision')
	legs=$(sp_field "[$CA_LEGS | select(.side_list[0].nvme_tr_conf.tr_addr == \"$traddr\") | .leg_id] | length")
	fo=$(worker_failover_cnt)
	log "  $dnrole ($traddr) holds $legs legs of $SP; the pool at revision $rev"
	copy_sw_start copy-dn-away
	sleep 3
	t0=$(ls_node_kill "$dnrole") || die "the kill of $dnrole failed"
	log "  $dnrole killed under the writer at $t0"
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" "the primary's dnv_tgt to give up every controller of $dnrole's legs" \
		copy_ctrls_gone "${role#cn}" "$traddr"
	t1=$(ls_now)
	ca_pause "$dnrole's kill to the primary's controllers of it given up" "$t0" "$t1"
	mark=$(ca_log_mark "$role" agent)
	sleep $((3 * DEFAULT_HC_INTERVAL))
	n=$(ca_rpc_calls "$role" agent "$mark" bdev_nvme_attach_controller | grep -c . || true)
	assert_eq "${n:-0}" 0 "the primary's agent attached nothing while $dnrole is away"
	row=$(copy_leg_row "$PRIMARY_CNTLR_ID" "$COPY_MOVED_LEG") ||
		die "cannot read the primary's report"
	log "  the moved leg $COPY_MOVED_LEG's row while $dnrole is away: $row"
	case $row in
	"RES_STATUS_MISSING "*"does not answer"*) ;;
	*) die "the moved leg's row while $dnrole is away: $row, want RES_STATUS_MISSING that says its disk node does not answer" ;;
	esac
	ca_h1_load_ok copy-dn-away || die "host1's writer met a failure with $dnrole away"
	ls_node_restart "$dnrole" || die "$dnrole did not start again"
	wait_until "$WAIT_PROVISION" "every disk node agent of $dnrole to be ready again" \
		copy_machine_ready "$dnrole"
	copy_wait_whole "$dnrole's return after the controllers were given up"
	t2=$(ls_now)
	ca_pause "$dnrole's kill to every mirror whole" "$t0" "$t2"
	n=$(ca_rpc_count "$role" agent "$mark" bdev_nvme_attach_controller)
	nr=$(ca_rpc_count "$role" agent "$mark" dnv_mirror_readd_leg)
	log "  the agent's calls since the controllers were given up: $n attaches, $nr re-adds"
	assert_ge "$n" "$legs" "the primary's agent attached each of $dnrole's legs again"
	assert_ge "$nr" 1 "the primary's agent re-added $dnrole's legs (dnv_mirror_readd_leg)"
	sp_refresh
	assert_eq "$(sp_field '.sp_rev.revision')" "$rev" "the pool's revision across $dnrole's absence"
	ctl_ok repair list
	reps=$(jq_of "$CTL_OUT" '(.name_to_repair // {}) | length')
	assert_eq "$reps" 0 "the repairs of $SP after $dnrole's absence"
	assert_eq "$(worker_failover_cnt)" "$fo" "the worker's failovers across $dnrole's absence"
	copy_sw_end copy-dn-away "the writer across $dnrole's absence"
	copy_alone_begin "$COPY_GID" "$COPY_MOVED_LEG"
	ca_h1_verify "$SW_BDEV" 0 "$SW_BLOCKS" sw "every acknowledged write, from the moved leg alone"
	copy_alone_end "the read from the moved leg alone"
	check_sha0 "after the moved leg's machine came back from past the controller-loss give-up"
}

# ---------------------------------------------------------------------------
# Stage 04e — a role change between a migration's whole copy and its finish
# (lab.leg_repair_restart)
# ---------------------------------------------------------------------------
#
# A fourth migration of the moved leg copies whole and is not finished: the
# mirror replaced the old leg, whose own superblock copy marks it removed,
# while the pool's record still names it a leg of the group. The primary's
# dnv_tgt alone is killed and started again and its cntlr disabled, so that
# the worker fails the pool over to another cntlr (dnv-worker.md AR5). The
# new primary's start is given every attached leg of the group, the old one
# too: the mirror refuses that one by name as removed (ENOENT), and the agent
# starts again without it (cnagent.md CN12), so the group serves at the new
# term and the migration stays whole until its finish, which runs over the
# new primary's running mirror. host1's blocks read back through the new
# primary; the old cntlr, enabled again, takes the standby's shape. With one
# leg a group the same holds: the new leg alone starts.

# copy_h1_reads <bdev>: host1 reads the bdev's first block (host1_io): a path
# of it serves IO.
copy_h1_reads() {
	local out
	out=$(host1_io "$1" read 0 1 2>/dev/null) || return 1
	[ "$(jq_of "$out" '.status')" = success ]
}

# copy_runs_without <cntlr id> <grp id> <new leg> <old leg>: the group's
# mirror on the cntlr runs with the new leg healthy and no slot of the old.
copy_runs_without() {
	ca_inspect "$1" || return 1
	COPY_LAST=$(jq_of "$CTL_OUT" "(.cntlr_info.grp_id_to_mirror_info // {})[\"$2\"] // {} |
		\"\\(.state // \"none\") \\([.slot_list[]? | \"\\(.leg_id)=\\(.state)\"] | join(\" \"))\"")
	[ "$(jq_of "$CTL_OUT" "(.cntlr_info.grp_id_to_mirror_info // {})[\"$2\"] // {} |
		.state == \"MIRROR_STATE_RUNNING\" and
		([.slot_list[]? | select(.leg_id == \"$3\" and .state == \"MIRROR_SLOT_STATE_HEALTHY\")] | length) == 1 and
		([.slot_list[]? | select(.leg_id == \"$4\")] | length) == 0")" = true ]
}

copy_migr_takeover() {
	stage 04e "a migration whole and not finished when the primary's dnv_tgt dies and its cntlr is disabled: the new primary's start refuses the old leg as removed and starts without it, the finish runs over its mirror"
	local role old oldleg i r mname nrole ncnid starts n
	local -A marks=()
	copy_primary_ids
	role=$COPY_PROLE
	old=$PRIMARY_CNTLR_ID
	ca_h1_verify "$SW_BDEV" 0 "$SW_BLOCKS" sw "before $MIGR3, no writer running"
	oldleg=$COPY_MOVED_LEG
	copy_migrate "$MIGR3" "$oldleg"
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" "$MIGR3 to be whole" copy_migr_is "$MIGR3" MIGR_STATE_WHOLE
	log "  $MIGR3 is whole: leg $oldleg replaced by $COPY_NEW_LEG; not finished"
	for ((i = 0; i < ${#CNTLR_IDS[@]}; i++)); do
		[ "${CNTLR_IDS[$i]}" != "$old" ] || continue
		r=$(ca_cn_role "${CNTLR_ADDRS[$i]}")
		marks[$r]=$(ca_log_mark "$r" agent)
	done
	ls_tgt_kill "$role" > /dev/null || die "the kill of $role's dnv_tgt failed"
	log "  $role's dnv_tgt killed (its agents go on)"
	ls_tgt_restart "$role" || die "$role's dnv_tgt did not start again"
	ctl_ok cntlr set-enabled --id "$old" --enabled=false
	wait_until "$WAIT_PROVISION" "another cntlr of $SP to be its primary and serve its term" \
		copy_new_primary "$old"
	# shellcheck disable=SC2086 # the reading's three words
	set -- $COPY_NEWP
	nrole=$(ca_cn_role "$3")
	ncnid=$(ca_cn_id "$3")
	[ -n "${marks[$nrole]:-}" ] || die "the new primary on $nrole carried no cntlr of $SP before the kill"
	log "  the new primary: cntlr $1 at term $2 on $nrole"
	mname=$(ca_mirror_name "$ncnid" "$COPY_GID")
	starts=$(ca_rpc_calls "$nrole" agent "${marks[$nrole]}" dnv_mirror_start \
		"(.params.name == \"$mname\") and ((.params.dry_run // false) == false)" |
		"$JQ" -s -c .)
	log "  the new primary's starts of $mname: $(printf '%s' "$starts" | "$JQ" -c \
		'[.[] | {legs: (.params.legs | length), error: (.error // null)}]')"
	assert_jq "$starts" '[to_entries[] | select(.value.error // "" | tostring
		| contains("leg was removed from the array")) | .key] as $r
		| ($r | length) > 0
		and ([to_entries[] | select(.key > $r[0] and .value.error == null)] | length) > 0' \
		"the new primary's start of $mname refused the old leg as removed, then a start without it answered"
	n=$(ca_rpc_count "$nrole" agent "${marks[$nrole]}" dnv_mirror_start \
		"(.params.name == \"$mname\") and ((.params.dry_run // false) == false)")
	assert_ge "$n" 1 "a start of $mname on the new primary answered"
	COPY_LAST=""
	wait_until "$WAIT_HOST" "group $COPY_GID's mirror on the new primary to run with leg $COPY_NEW_LEG healthy and no slot of leg $oldleg" \
		copy_runs_without "$1" "$COPY_GID" "$COPY_NEW_LEG" "$oldleg"
	log "  group $COPY_GID on the new primary: $COPY_LAST"
	assert_eq "$(copy_migr_state "$MIGR3")" MIGR_STATE_WHOLE "$MIGR3 across the role change"
	wait_until "$WAIT_HOST" "host1 to read ${SW_BDEV} through the new primary" copy_h1_reads "$SW_BDEV"
	ca_h1_verify "$SW_BDEV" 0 "$SW_BLOCKS" sw "the same blocks through the new primary"
	ctl_migr_finish "$MIGR3" ||
		die "migr finish --name $MIGR3 failed: ${CTL_ERR:-dnvctl exit code $CTL_RC}"
	wait_until "$WAIT_PROVISION" "$MIGR3 to be gone" copy_migr_is "$MIGR3" gone
	wait_until "$WAIT_PROVISION" "the old side $COPY_SRC_SIDE to be freed on $COPY_SRC_ADDR" \
		copy_side_freed "$COPY_SRC_ADDR" "$COPY_SRC_SIDE"
	copy_wait_whole "the role change before $MIGR3's finish"
	check_sha0 "after a role change between a migration's whole copy and its finish"
	ctl_ok cntlr set-enabled --id "$old" --enabled=true
	wait_all_listed "$WAIT_PROVISION" "every cntlr of $SP to be in its discovery records again"
	wait_until "$WAIT_PROVISION" "the old primary $old to report the standby's shape" \
		ops_standby_ready "$old" "$NS1_ID"
	COPY_MOVED_LEG=$COPY_NEW_LEG
	sp_refresh
	sp_read_roles
}

# ---------------------------------------------------------------------------
# Stage 05 — an operator's repair (lab.leg_repair)
# ---------------------------------------------------------------------------
#
# A disk node dies under slice 0's data group: its agent killed and the
# listener of every leg subsystem it exports removed from its machine's
# dnv_tgt. Once the primary has failed the leg and the worker has set its
# health epoch, `repair create` places a new leg outside the group's disk
# nodes; it reaches STARTED, a cancel is refused at STARTED and a finish while
# the primary's report of the pool's revision does not show the replace whole
# (the gateway refuses an older report on its revision first, so the case
# waits for a current one: rep_report_current); once whole the finish puts
# the new leg in the bad leg's place and frees the bad side. host1's writer
# runs across it and loses
# nothing; no failover happens; the dead agent's return removes the side no
# record names and its counts agree with its record.

copy_leg_out() { # <leg id> <grp id>
	local s
	ca_inspect "$PRIMARY_CNTLR_ID" || return 1
	s=$(jq_of "$CTL_OUT" "[(.cntlr_info.grp_id_to_mirror_info // {})[\"$2\"].slot_list[]? |
		select(.leg_id == \"$1\") | .state] | .[0] // \"none\"")
	COPY_LAST="slot $s"
	[ "$s" != MIRROR_SLOT_STATE_HEALTHY ] || return 1
	ctl_try sp get || return 1
	[ "$(jq_of "$CTL_OUT" "[$CA_LEGS | select(.leg_id == \"$1\") | .err_epoch] | .[0] // \"0\"")" != 0 ]
}

copy_rep_stage_is() { # <rep name> <REP_STAGE_*>
	ctl_try repair get --name "$1" || return 1
	COPY_LAST=$(jq_of "$CTL_OUT" '.repair.rep_stage // "REP_STAGE_CREATED"')
	[ "$COPY_LAST" = "$2" ]
}

# copy_rep_whole <rep id>: the primary's report, of the pool's revision or
# later (rep_report_current), shows the repair's replace whole.
copy_rep_whole() { # <rep id>
	if ! rep_report_current "$PRIMARY_CNTLR_ID"; then
		COPY_LAST=$REP_REPORT_LAST
		return 1
	fi
	COPY_LAST=$(jq_of "$CTL_OUT" "(.cntlr_info.rep_id_to_repair_info // {})[\"$1\"] // {} | tojson")
	[ "$(jq_of "$COPY_LAST" '.whole // false')" = true ]
}

# copy_finish_refused <rep name> <rep id> is the early finish of step 5, for a
# wait: true once the gateway refuses the finish because the primary's report,
# of the pool's revision or later, does not show the replace whole, the
# refusal's shape checked as ctl_fail_grep checks it; true with COPY_EARLY
# whole, the finish not tried, once such a report shows the replace whole,
# which leaves nothing to refuse; false, to be tried again, while the report
# is older than the pool or the gateway refuses on its revision
# (rep_report_current says why).
COPY_EARLY=""
copy_finish_refused() { # <rep name> <rep id>
	local want="does not show the replace whole" hit
	COPY_EARLY=""
	if ! rep_report_current "$PRIMARY_CNTLR_ID"; then
		COPY_LAST=$REP_REPORT_LAST
		return 1
	fi
	if [ "$(jq_of "$CTL_OUT" "(.cntlr_info.rep_id_to_repair_info // {})[\"$2\"].whole // false")" = true ]; then
		COPY_EARLY=whole
		return 0
	fi
	ctl_exec repair finish --name "$1"
	case "$CTL_ERR" in
	"dnvctl: FAILED_PRECONDITION: "*"the primary's report is of revision"*"below the pool's"*)
		COPY_LAST=$CTL_ERR
		return 1
		;;
	esac
	assert_eq "$CTL_RC" "1" "exit code of: dnvctl repair finish --name $1"
	assert_eq "$CTL_OUT" "" "stdout of a failure must be empty"
	assert_eq "$(printf '%s\n' "$CTL_ERR" | grep -c . || true)" "1" \
		"stderr of a failure must be exactly one line"
	hit=$(printf '%s\n' "$CTL_ERR" |
		grep -c "^dnvctl: FAILED_PRECONDITION: .* (trace_id $TRACE)\$" || true)
	assert_ne "$hit" "0" \
		"stderr must be 'dnvctl: FAILED_PRECONDITION: … (trace_id $TRACE)', got '$CTL_ERR'"
	hit=$(printf '%s\n' "$CTL_ERR" | grep -cF -- "$want" || true)
	assert_ne "$hit" "0" "the failure message must contain '$want', got '$CTL_ERR'"
}

copy_rep_gone() { # <rep name>
	! ctl_try repair get --name "$1" && ca_not_found
}

copy_repair() {
	stage 05 "a disk node dies under slice 0's data group: repair create, STARTED, cancel and an early finish refused, finish once whole; no write lost, no failover"
	local role cnid mark term bad badside badaddr dnrole proc legs q a p rep newleg out mname t0 t1
	if [ "$LEGS" -lt 2 ]; then
		log "  one leg per group: a repair has no other leg to copy from (CreateRepair refuses it)"
		return 0
	fi
	copy_primary_ids
	role=$COPY_PROLE
	cnid=$COPY_PCNID
	term=$(ca_pool_term)
	mname=$(ca_mirror_name "$cnid" "$COPY_GID")
	bad=$(sp_field '.slice_list[0].data_grp_list[0].leg_list[0].leg_id')
	badside=$(copy_leg_field "$bad" '.side_list[0].side_id')
	badaddr=$(copy_leg_field "$bad" '.side_list[0].addr_port')
	a=$(copy_leg_field "$bad" '.side_list[0].nvme_tr_conf.tr_addr')
	p=$(copy_leg_field "$bad" '.side_list[0].nvme_tr_conf.tr_svc_id')
	dnrole=$(ca_dn_role "$badaddr")
	proc=$(ca_dn_agent "$badaddr")
	# Every leg subsystem the dying agent exports: the legs whose side is on it.
	legs=$(sp_field "[$CA_LEGS | select(.side_list[0].addr_port == \"$badaddr\") | .leg_id] | join(\" \")")
	log "  the bad leg $bad, side $badside on $badaddr ($dnrole $proc), listener $a:$p;" \
		"legs exported there: $legs"

	copy_sw_start copy-repair
	mark=$(ca_log_mark "$role" agent)
	t0=$(ls_now)
	ls_kill "$dnrole" "$proc" || die "the kill of $dnrole's $proc failed"
	for q in $legs; do
		ca_rpc "$dnrole" nvmf_subsystem_remove_listener "$(ls_json nqn "$(ca_leg_nqn "$q")" -- \
			"{\"listen_address\":{\"trtype\":\"TCP\",\"adrfam\":\"IPv4\",\"traddr\":\"$a\",\"trsvcid\":\"$p\"}}")" \
			> /dev/null
	done
	log "  $dnrole's $proc killed and its listeners removed"
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" "the primary to fail leg $bad and the worker to set its health epoch" \
		copy_leg_out "$bad" "$COPY_GID"
	check_sha0 "with leg $bad dead"

	ctl_ok repair create --name "$COPY_REP" --grp "$COPY_GID" --bad-legs "$bad"
	rep=$(jq_of "$CTL_OUT" '.rep_id')
	newleg=$(jq_of "$CTL_OUT" '.new_leg_id')
	case "$rep$newleg" in
	'' | *[!0-9]*) die "repair create returned rep_id '$rep', new_leg_id '$newleg'" ;;
	esac
	ctl_ok repair get --name "$COPY_REP"
	out=$CTL_OUT
	assert_jq "$out" ".repair.bad_leg_id_list == [\"$bad\"]" "the repair's bad leg is $bad"
	assert_jq "$out" ".repair.new_leg_list[0].leg_id == \"$newleg\" and
		.repair.new_leg_list[0].side_list[0].addr_port != \"$badaddr\"" \
		"the repair's new leg $newleg is on another disk node"
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" "$COPY_REP to reach REP_STAGE_STARTED" \
		copy_rep_stage_is "$COPY_REP" REP_STAGE_STARTED
	ctl_fail_grep FAILED_PRECONDITION REP_STAGE_STARTED repair cancel --name "$COPY_REP"
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the gateway to refuse $COPY_REP's finish on a report of the pool's revision that does not show the replace whole" \
		copy_finish_refused "$COPY_REP" "$rep"
	if [ "$COPY_EARLY" = whole ]; then
		log "  the primary's first report of the pool's revision shows $COPY_REP whole: no early finish to refuse"
	fi
	check_sha0 "while the new leg fills"
	COPY_LAST=""
	wait_until "$WAIT_PROVISION" "the primary to report $COPY_REP's replace whole at the pool's revision" \
		copy_rep_whole "$rep"
	wait_until "$WAIT_PROVISION" "the gateway to take $COPY_REP's finish" \
		rep_finish_try "$COPY_REP"
	wait_until "$WAIT_PROVISION" "$COPY_REP to be gone" copy_rep_gone "$COPY_REP"
	t1=$(ls_now)
	log "  copy_s=$(awk -v a="$t0" -v b="$t1" 'BEGIN { printf "%.2f", b - a }') (the disk node's death to the repair's finish)"
	log "  the agent's leg calls on $mname: replace $(ca_rpc_count "$role" agent "$mark" dnv_mirror_replace_leg \
		"(.params.name == \"$mname\")"), remove $(ca_rpc_count "$role" agent "$mark" dnv_mirror_remove_leg \
		"(.params.name == \"$mname\")"), add $(ca_rpc_count "$role" agent "$mark" dnv_mirror_add_leg \
		"(.params.name == \"$mname\")")"
	assert_ge "$(($(ca_rpc_count "$role" agent "$mark" dnv_mirror_replace_leg \
		"(.params.name == \"$mname\" and .params.new == \"$(ca_leg_bdev "$cnid" "$newleg")\")") + $(ca_rpc_count \
		"$role" agent "$mark" dnv_mirror_add_leg \
		"(.params.name == \"$mname\" and .params.bdev == \"$(ca_leg_bdev "$cnid" "$newleg")\")")))" 1 \
		"the primary's agent took the new leg into the mirror"
	sp_refresh
	assert_jq "$SP_JSON" "[$CA_GRPS | select(.grp_id == \"$COPY_GID\") | .leg_list[].leg_id] |
		(index(\"$newleg\") != null) and (index(\"$bad\") == null)" \
		"the new leg took the bad leg's place in group $COPY_GID"
	assert_field "$SP_JSON" '.sp_conf.repair_name_list | length' 0 "the pool holds no repair"
	assert_eq "$(ca_pool_term)" "$term" "no failover during the repair"
	ctl_ok dn get --addr "$badaddr"
	assert_jq "$CTL_OUT" "[.dn_conf.side_ptr_list[]? | select(.side_id == \"$badside\")] | length == 0" \
		"the bad side $badside left its disk node's record"
	copy_sw_end copy-repair "the writer across the repair"

	ls_restart "$dnrole" "$proc" > /dev/null || die "$dnrole's $proc did not start again"
	wait_until "$WAIT_PROVISION" "$dnrole's $proc to be ready, its counts agreeing with its record" \
		copy_dn_ready "$badaddr"
	wait_until "$WAIT_PROVISION" "$dnrole's $proc to remove the side no record names" \
		copy_side_freed "$badaddr" "$badside"
	copy_wait_whole "the dead disk node's return"
	check_sha0 "after the repair"
}

# ---------------------------------------------------------------------------
# Stage 07 — a clone's copy across handovers (lab.clone_takeover,
# clone_source (b))
# ---------------------------------------------------------------------------
#
# A second clone, its source a volume of a second pool whose primary is on
# the controller node with no cntlr of the case's pool and whose standby is
# on the case's primary's node, exported through a transfer; the destination
# a fresh volume of the case's pool under a namespace that exists, parked,
# before the clone and serves once the primary has started the copy
# (auto_resume), its lvols reading the source. The copy is slowed by its
# hydrate pause. Once a quarter is copied the case's primary is
# disabled: a planned handover moves the role, the new primary goes on from
# the clusters already copied, the clone not degraded, and host1's writer
# loses nothing. With clusters left, the source pool's primary is disabled:
# the copy goes on through the source's new primary. Both old primaries are
# enabled again as standbys; the clone ends detached and the worker drains
# it; the destination reads the source's blocks. The source pool and its
# transfer stay for stage 08.

copy_src_ready() { # <cntlr id> <term>
	ca_inspect "$1" "$SP_SRC" || return 1
	[ "$(jq_of "$CTL_OUT" '.cntlr_info.term_served')" = "$2" ] &&
		ca_rows_are "$CTL_OUT" .cntlr_info.ss_id_to_subsystem OK &&
		ca_rows_are "$CTL_OUT" .cntlr_info.ns_id_to_namespace OK
}

copy_src_sp() { ctl_ok sp get --sp "$SP_SRC"; }

copy_src_primary() { # → "<cntlr id> <term> <addr_port>" of the second pool's primary
	copy_src_sp
	# shellcheck disable=SC2016 # jq's own variable
	jq_of "$CTL_OUT" '[range(0; .cntlr_list | length) as $i | select(.cntlr_list[$i].primary) |
		"\(.sp_conf.cntlr_id_list[$i]) \(.cntlr_list[$i].primary_revision) \(.cntlr_list[$i].addr_port)"] | .[0] // "none"'
}

copy_src_build() {
	local idleaddr paddr out c1 term srcss srcns sides seed whole
	# The clones of stages 07 and 08 copy this volume into volumes of the
	# case's pool of its size, the primary refusing a source of another size
	# (architecture.md, Clones, the precondition of CreateClone), and make
	# each slice's lvol of such a volume a clone of the source's share of
	# that slice, whose size must be whole clusters of the slice's store, as
	# an lvol's external parent must be: the source a whole number of
	# SLICE_CNT clusters, so 32 MiB at 32 slices of 1 MiB clusters, and a
	# whole number of TD_UNIT, which stage 07 asserts.
	whole=$((SLICE_CNT * STORE_CLUSTER))
	[ "$whole" -gt 0 ] || die "the store cluster ($STORE_CLUSTER) is not read yet"
	TD_SRC_MIB=$(((((TD_SRC_MIB_BASE << 20) + whole - 1) / whole * whole) >> 20))
	sp_refresh
	sp_read_roles
	[ "$IDLE_CN" -ge 0 ] || die "the second pool needs a controller node with no cntlr of $SP"
	idleaddr=$(cn_addr "$IDLE_CN")
	paddr=$PRIMARY_ADDR
	# shellcheck disable=SC2086 # the thresholds' words
	ctl_timeout 120 ctl_ok sp create --sp "$SP_SRC" --cntlr-cnt 1 --slice-cnt 1 \
		--init-ext-cnt "$INIT_EXT_CNT" --slots 0,1 --legs "$LEGS" --cn-white "$idleaddr" $THR
	SRC_SP_ID=$(jq_of "$CTL_OUT" '.sp_id')
	COPY_SRC_BUILT=1
	ctl_ok cntlr create --sp "$SP_SRC" --slot 1 --cn-white "$paddr"
	copy_src_sp
	out=$CTL_OUT
	assert_jq "$out" "[.cntlr_list[] | select(.primary)] | length == 1 and .[0].addr_port == \"$idleaddr\"" \
		"$SP_SRC's primary is on cn$IDLE_CN, which holds no cntlr of $SP"
	assert_jq "$out" "[.cntlr_list[] | select(.primary | not) | .addr_port] == [\"$paddr\"]" \
		"$SP_SRC's standby is on the case's primary's node"
	sides=$(jq_of "$out" "[$CA_SIDES] | length")
	# shellcheck disable=SC2046 # the reading's three words
	set -- $(copy_src_primary)
	c1=$1
	term=$2
	wait_until "$WAIT_PROVISION" "$SP_SRC's $sides sides to be provisioned" copy_src_sides_ready
	ctl_ok td create --sp "$SP_SRC" --name "$TD_SRC" --size "$((TD_SRC_MIB << 20))"
	wait_until "$WAIT_PROVISION" "$SP_SRC/$TD_SRC to report created" copy_src_td_created
	ctl_ok ss create --sp "$SP_SRC" --nqn "$SS_SRC"
	srcss=$(jq_of "$CTL_OUT" '.ss_id')
	ctl_ok ss set-hosts --sp "$SP_SRC" --nqn "$SS_SRC" --hosts "${HOST_NQN[1]}"
	ctl_ok ns create --sp "$SP_SRC" --nqn "$SS_SRC" --idx 1 --td "$TD_SRC" --uuid "$UUID3"
	srcns=$(jq_of "$CTL_OUT" '.ns_id')
	wait_until "$WAIT_BUILD" "$SP_SRC's primary $c1 to serve its term $term and export $SS_SRC" \
		copy_src_ready "$c1" "$term"
	wait_ns_exported "$c1" "$SS_SRC ns 1 on cn$IDLE_CN" "$srcss" "$srcns" "$SP_SRC"
	ca_h1_attach "$H1_SRC" "$SS_SRC" "$SP_SRC"
	ca_h1_bdev_wait "${H1_SRC}n1"
	copy_seed
	seed=$COPY_SEED
	COPY_SRC_SEED=$seed
	ca_h1_stamp "${H1_SRC}n1" 0 "$((TD_SRC_MIB * 256))" "$seed" src
	ca_h1_verify "${H1_SRC}n1" 0 "$((TD_SRC_MIB * 256))" src "the second pool's source"
	ca_h1_detach "$H1_SRC"
	log "  $SP_SRC: primary $c1 on $idleaddr, a standby on $paddr; $TD_SRC holds $TD_SRC_MIB MiB of host1's blocks"
}

copy_src_sides_ready() {
	ctl_try sp get --sp "$SP_SRC" || return 1
	[ "$(jq_of "$CTL_OUT" "[$CA_SIDES | select(.provisioned != true)] | length")" = 0 ]
}

copy_src_td_created() {
	ctl_try td list --sp "$SP_SRC" || return 1
	[ "$(jq_of "$CTL_OUT" ".name_to_td.$TD_SRC.created")" = true ]
}

# copy_src_teardown: the source pool deleted, after stage 08 has deleted its
# transfer once no clone record named it.
copy_src_teardown() {
	[ "$COPY_SRC_BUILT" = 1 ] || return 0
	ctl_ok ns delete --sp "$SP_SRC" --nqn "$SS_SRC" --idx 1
	ctl_ok ss delete --sp "$SP_SRC" --nqn "$SS_SRC"
	ctl_ok td delete --sp "$SP_SRC" --name "$TD_SRC"
	ctl_ok sp delete --sp "$SP_SRC"
	wait_until "$WAIT_DELETE" "$SP_SRC to drain away" copy_src_gone
	COPY_SRC_BUILT=0
}

copy_src_gone() {
	! ctl_try sp get --sp "$SP_SRC" && ca_not_found
}

# copy_hyd <clone id> <cntlr id>: the clone's typed reading on the cntlr,
# COPY_HYD "<hydrated> <total> <detached> <degraded>".
COPY_HYD=""
copy_hyd() {
	ca_inspect "$2" || return 1
	COPY_HYD=$(jq_of "$CTL_OUT" "(.cntlr_info.clone_id_to_clone_info // {})[\"$1\"] // {} |
		\"\\(.hydrated // \"0\") \\(.total // \"0\") \\(.detached // false) \\(.degraded // false)\"")
	# shellcheck disable=SC2086 # the reading's four words
	set -- $COPY_HYD
	[ "$2" != 0 ]
}

copy_hyd_at_least() { # <clone id> <cntlr id> <hydrated>
	copy_hyd "$1" "$2" || return 1
	# shellcheck disable=SC2086 # the reading's four words
	set -- $COPY_HYD "$3"
	[ "$1" -ge "$5" ]
}

copy_hyd_quarter() { # <clone id> <cntlr id>
	copy_hyd "$1" "$2" || return 1
	# shellcheck disable=SC2086 # the reading's four words
	set -- $COPY_HYD
	[ "$((4 * $1))" -ge "$2" ] && [ "$1" -lt "$2" ]
}

# copy_new_primary <old cntlr id> [<sp>]: another cntlr of the pool is the
# primary and serves its term; COPY_NEWP "<cntlr id> <term> <addr_port>".
COPY_NEWP=""
copy_new_primary() {
	local old=$1 sp=${2:-$SP} p id term
	ctl_try sp get --sp "$sp" || return 1
	# shellcheck disable=SC2016 # jq's own variable
	p=$(jq_of "$CTL_OUT" '[range(0; .cntlr_list | length) as $i | select(.cntlr_list[$i].primary) |
		"\(.sp_conf.cntlr_id_list[$i]) \(.cntlr_list[$i].primary_revision) \(.cntlr_list[$i].addr_port)"] | .[0] // "none"')
	read -r id term _ <<< "$p"
	[ "$id" != none ] && [ "$id" != "$old" ] || return 1
	ca_inspect "$id" "$sp" || return 1
	[ "$(jq_of "$CTL_OUT" '.cntlr_info.term_served')" = "$term" ] || return 1
	COPY_NEWP=$p
}

copy_failover() {
	stage 07 "a clone's copy, slowed, survives a planned handover of its primary in its middle, then one of its source pool"
	local xid unit cl dst nsid t0 t1 h0 total old old_src w_mark k1
	copy_src_build
	# shellcheck disable=SC2046 # the reading's three words
	set -- $(copy_src_primary)
	old_src=$1
	ctl_ok xfer create --sp "$SP_SRC" --name "$XFER1" --ori-nqn "$SS_SRC" --ori-idx 1 \
		--hosts "${HOST_NQN[1]}"
	xid=$(jq_of "$CTL_OUT" '.xfer_id')
	XFER1_NQN=$(ca_xfer_nqn "$xid" "$SRC_SP_ID")
	wait_until "$WAIT_PROVISION" "$SP_SRC's primary to export $XFER1" \
		copy_xfer_exported "$old_src" "$xid" "$SP_SRC"
	copy_src_sp
	unit=$(jq_of "$CTL_OUT" '.sp_conf.bdev_conf.stripe_conf.unit')
	cl=$(jq_of "$CTL_OUT" '.sp_conf.bdev_conf.store_conf.cluster_size')

	sp_refresh
	sp_read_roles
	# The destination in whole TD_UNIT, the source in whole clusters of the
	# case's pool's slices (copy_src_build): the two must be one size, as
	# CreateClone's precondition asks, or the primary refuses the clone.
	dst=$((((TD_SRC_MIB << 20) + TD_UNIT - 1) / TD_UNIT * TD_UNIT))
	assert_eq "$dst" "$((TD_SRC_MIB << 20))" \
		"the clone's destination, in whole TD_UNIT ($TD_UNIT), is its source's size"
	ctl_ok td create --name "$TD_CLONE1" --size "$dst"
	wait_until "$WAIT_PROVISION" "$TD_CLONE1 to report created" td_created "$TD_CLONE1"
	ctl_ok ns create --nqn "$SS0" --idx "$CLONE1_IDX" --td "$TD_CLONE1" --uuid "$UUID_CLONE1" --suspended
	nsid=$(jq_of "$CTL_OUT" '.ns_id')

	w_mark=$(ca_log_mark cp0 worker)
	t0=$(ls_now)
	ctl_ok clone create --name "$CLONE1" --dst-td "$TD_CLONE1" --src-nqn "$XFER1_NQN" --src-idx 1 \
		--src-slices 1 --src-stripe "$unit" --src-cluster "$cl" \
		--hydrate-batch 1 --hydrate-pause-ms "$COPY_HYD_SLOW_PAUSE_MS" --auto-resume
	k1=$(jq_of "$CTL_OUT" '.clone_id')
	ctl_ok clone get --name "$CLONE1"
	assert_jq "$CTL_OUT" ".clone.auto_resume and .clone.src_nqn == \"$XFER1_NQN\"" \
		"the clone stores its source and auto_resume"
	wait_ns_exported "$PRIMARY_CNTLR_ID" "$SS0 ns $CLONE1_IDX on cn$PRIMARY_CN" "$SS0_ID" "$nsid"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID_CLONE1" optimized
	t1=$(ls_now)
	log "  the host's wait at the clone's creation: $(awk -v a="$t0" -v b="$t1" 'BEGIN { printf "%.2f", b - a }')s" \
		"from the create, through the primary's start of the copy, to host0 reading the destination optimized"
	wait_dev 0 "$UUID_CLONE1"
	host_io_sizes_check 0 "$UUID_CLONE1" 1 "the copying clone's ns $CLONE1_IDX of $SS0"

	# The handover of the clone's primary, a quarter in.
	wait_until "$WAIT_PROVISION" "the clone to have a quarter of its clusters copied" \
		copy_hyd_quarter "$k1" "$PRIMARY_CNTLR_ID"
	# shellcheck disable=SC2086 # the reading's four words
	set -- $COPY_HYD
	h0=$1
	total=$2
	log "  the clone on the old primary before the handover: $COPY_HYD (hydrated total detached degraded)"
	copy_sw_start copy-failover
	old=$PRIMARY_CNTLR_ID
	t0=$(ls_now)
	ctl_ok cntlr set-enabled --id "$old" --enabled=false
	wait_until "$WAIT_PROVISION" "another cntlr of $SP to be its primary and serve its term" \
		copy_new_primary "$old"
	t1=$(ls_now)
	ca_pause "the planned handover of $SP's primary under the clone" "$t0" "$t1"
	sp_refresh
	sp_read_roles
	wait_until "$WAIT_PROVISION" "the new primary $PRIMARY_CNTLR_ID to report the clone" \
		copy_hyd "$k1" "$PRIMARY_CNTLR_ID"
	# shellcheck disable=SC2086 # the reading's four words
	set -- $COPY_HYD
	log "  the clone on the new primary: $COPY_HYD"
	assert_ge "$1" "$h0" "the new primary goes on from the clusters copied before the handover"
	assert_eq "$2" "$total" "the new primary counts the same clusters to copy"
	assert_eq "$4" false "the clone is not degraded on the new primary"
	if [ "$1" -lt "$2" ]; then
		# The source pool's handover, with clusters left.
		h0=$1
		t0=$(ls_now)
		ctl_ok cntlr set-enabled --sp "$SP_SRC" --id "$old_src" --enabled=false
		wait_until "$WAIT_PROVISION" "another cntlr of $SP_SRC to be its primary and serve its term" \
			copy_new_primary "$old_src" "$SP_SRC"
		t1=$(ls_now)
		ca_pause "the planned handover of the source pool $SP_SRC under the clone" "$t0" "$t1"
		wait_until "$WAIT_PROVISION" "the copy to go on past $h0 clusters through the source's new primary" \
			copy_hyd_at_least "$k1" "$PRIMARY_CNTLR_ID" "$((h0 + 1))"
		log "  the clone after the source's handover: $COPY_HYD"
	else
		log "  the copy was whole before the source pool's handover: it is not run"
	fi
	ctl_ok cntlr set-enabled --id "$old" --enabled=true
	ctl_ok cntlr set-enabled --sp "$SP_SRC" --id "$old_src" --enabled=true

	wait_until "$WAIT_PROVISION" "the primary to report $CLONE1 detached, or the worker to drain it" \
		copy_clone_detached "$CLONE1" "$k1"
	if ctl_try clone delete --name "$CLONE1"; then
		log "  the unforced delete of the detached clone was accepted"
	else
		ca_not_found ||
			die "the unforced delete of the detached clone was refused: $CTL_ERR"
	fi
	wait_until "$WAIT_PROVISION" "the clone $CLONE1 to be drained" copy_clone_gone "$CLONE1"
	copy_sw_end copy-failover "the writer across the two handovers"
	ca_h1_bdev_wait "${H1_COPY}n$CLONE1_IDX"
	ca_h1_verify "${H1_COPY}n$CLONE1_IDX" 0 "$((TD_SRC_MIB * 256))" src \
		"the clone holds the source's blocks"
	log "  the worker's latches since the clone: $(ca_log_find cp0 worker "$w_mark" '"msg":"clone latched"' | grep -c . || true)"

	sp_refresh
	sp_read_roles
	assert_field "$SP_JSON" '.cntlr_list | length' "$CNTLR_CNT" "both cntlrs of $SP are listed again"
	assert_jq "$SP_JSON" '[.cntlr_list[] | select(.disabled)] | length == 0' "no cntlr of $SP is disabled"
	wait_all_listed "$WAIT_PROVISION" "both cntlrs of $SP to be in its discovery records again"
	wait_until "$WAIT_PROVISION" "the old primary $old to report the standby's shape" \
		ops_standby_ready "$old" "$NS1_ID"
	check_sha0 "after the clone's copy across two handovers"

	ls_rpc host1 dnvtest_close "{\"bdev\":\"${H1_COPY}n$CLONE1_IDX\"}" > /dev/null || true
	ctl_ok ns delete --nqn "$SS0" --idx "$CLONE1_IDX"
	wait_until "$WAIT_HOST" "host1 to drop ${H1_COPY}n$CLONE1_IDX" ca_h1_bdev_gone "${H1_COPY}n$CLONE1_IDX"
	wait_dev_gone 0 "$UUID_CLONE1"
	ctl_ok td delete --name "$TD_CLONE1"
	wait_until "$WAIT_PROVISION" "the controller nodes to drop their connections to the clone's source" \
		copy_src_unlinked
}

# copy_src_unlinked: no controller node holds a clone-source controller of
# the case's pool (kind c7) once the clone is gone.
copy_src_unlinked() {
	local v out
	for v in "${!CN[@]}"; do
		out=$(ls_tgt_listing "cn$v") || return 1
		[ "$(jq_of "$out" "[.controllers[] | select(test(\"-c7-$(hex16 "$SP_ID")-\"))] | length")" = 0 ] ||
			return 1
	done
}

# ---------------------------------------------------------------------------
# Stage 08 — clones the primary refuses, and a clone deleted with force
# (lab.clone_force_delete)
# ---------------------------------------------------------------------------
#
# Three more clones of stage 07's source, through its transfer, each into a
# volume of the case's pool of its own. A clone into a volume host1 wrote is
# refused: its source row an error that says the destination holds data,
# nothing copied, no role moved, the volume serving what it holds; a delete
# without force is refused, the forced one takes the clone away, and the
# volume keeps its blocks. A clone into a volume one TD_UNIT larger than the
# source is refused the same way for the two sizes, the volume built with no
# parent. A third clone, slowed by its hydrate pause, is deleted with force a
# quarter into its copy: the transfer's delete is refused while the clone's
# record names it; the primary detaches the volume from the source, with no
# final check, under the suspend of its gate, before the worker drains the
# record (the order of the agent's timeline event clone_detached and the
# worker's `clone drained` record); the volume keeps the clusters copied and
# reads zeros in the others, serves writes, and, with the transfer gone,
# reads the same through a new primary after a planned handover, which
# attaches no source.

# copy_clone_create <clone name> <td>: `clone create` of the source pool's
# volume into <td> through its transfer, one cluster per hydrate call
# COPY_HYD_SLOW_PAUSE_MS apart; COPY_CLONE_ID the clone's id.
COPY_CLONE_ID=""
copy_clone_create() {
	local unit cl
	copy_src_sp
	unit=$(jq_of "$CTL_OUT" '.sp_conf.bdev_conf.stripe_conf.unit')
	cl=$(jq_of "$CTL_OUT" '.sp_conf.bdev_conf.store_conf.cluster_size')
	ctl_ok clone create --name "$1" --dst-td "$2" --src-nqn "$XFER1_NQN" --src-idx 1 \
		--src-slices 1 --src-stripe "$unit" --src-cluster "$cl" \
		--hydrate-batch 1 --hydrate-pause-ms "$COPY_HYD_SLOW_PAUSE_MS"
	COPY_CLONE_ID=$(jq_of "$CTL_OUT" '.clone_id')
	case "$COPY_CLONE_ID" in
	'' | *[!0-9]* | 0) die "clone create of $1 returned clone_id '$COPY_CLONE_ID'" ;;
	esac
}

# copy_clone_refused <clone id> <text>: the primary's source row of the
# clone reads ERROR with RES_REASON_CLONE_REFUSED and details that begin
# with <text> (cnagent.md CN14, CN18); COPY_CLONE_LAST the row.
copy_clone_refused() {
	ca_inspect "$PRIMARY_CNTLR_ID" || return 1
	COPY_CLONE_LAST=$(jq_of "$CTL_OUT" "(.cntlr_info.clone_id_to_source // {})[\"$1\"] // {} | tojson")
	[ "$(jq_of "$COPY_CLONE_LAST" ".status == \"RES_STATUS_ERROR\" and
		.reason == \"RES_REASON_CLONE_REFUSED\" and ((.details // \"\") | startswith(\"$2\"))")" = true ]
}

# copy_clone_not_started <clone name> <clone id>: the primary's typed
# reading of a refused clone shows it neither parented nor detached with
# nothing copied, and its record is neither parented nor deleting.
copy_clone_not_started() {
	ca_inspect "$PRIMARY_CNTLR_ID" || die "the primary $PRIMARY_CNTLR_ID cannot be inspected"
	assert_jq "$CTL_OUT" "(.cntlr_info.clone_id_to_clone_info // {})[\"$2\"] // {} |
		((.parented // false) | not) and ((.detached // false) | not) and
		((.hydrated // \"0\") | tostring) == \"0\"" \
		"the primary reads $1 neither parented nor detached, nothing copied"
	ctl_ok clone get --name "$1"
	assert_jq "$CTL_OUT" '((.clone.parented // false) | not) and ((.clone.deleting // false) | not)' \
		"the record of $1 is neither parented nor deleting"
}

# copy_clone_force_delete <clone name>: `clone delete --force`, the
# primary's detach of the volume and the worker's drain of the record, then
# no controller node left holding a connection to the source.
copy_clone_force_delete() {
	ctl_ok clone delete --name "$1" --force
	wait_until "$WAIT_PROVISION" "the primary to detach $1's volume and the worker to drain $1" \
		copy_clone_gone "$1"
	wait_until "$WAIT_PROVISION" "the controller nodes to drop their connections to the clone's source" \
		copy_src_unlinked
}

# copy_vol_aliases <td id>: the volume's lvol in each slice's store of the
# case's pool, <store>/c3-<td>, one per line in slice-index order (SP_JSON).
copy_vol_aliases() {
	local i sid
	for ((i = 0; i < SLICE_CNT; i++)); do
		sid=$(sp_field ".sp_conf.slice_id_list[$i]")
		printf '%s/c3-%s\n' "$(slice_store_name "$SP_ID" "$sid")" "$(hex16 "$1")"
	done
}

# copy_vol_lvols_plain <role> <td id>: the role's dnv_tgt lists the volume's
# lvol of every slice, none an esnap clone and none degraded; COPY_LAST what
# it lists of them.
copy_vol_lvols_plain() {
	local out want
	out=$(ls_rpc "$1" bdev_lvol_get_lvols) || return 1
	want=$(copy_vol_aliases "$2" | "$JQ" -R . | "$JQ" -s -c .)
	COPY_LAST=$(jq_of "$out" "[.[] | select(.alias as \$a | any(${want}[]; . == \$a)) |
		{alias, is_esnap_clone, is_degraded, num_allocated_clusters}] | tojson")
	[ "$(jq_of "$COPY_LAST" "length == $SLICE_CNT and
		all(.[]; (.is_esnap_clone | not) and (.is_degraded | not))")" = true ]
}

# copy_fdel_journal <role> <td id> <seed>: the journal fdel of the volume a
# forced delete detached, from the clusters each slice's lvol holds
# (bdev_lvol_get_allocated_clusters on the role's dnv_tgt): the bytes of a
# held cluster are the source's, stamped under <seed> (an "I" and a "W"
# line, as the stamp writes them), the others zeros (an "A" line). Cluster
# k of slice index i's lvol holds the lvol's bytes [k*C, (k+1)*C), and the
# lvol's byte b is the volume's byte (u*n + i)*U + b%U, u = b/U (n slices,
# stripe unit U, store cluster C; the identity at one slice). COPY_FDEL_HELD
# and COPY_FDEL_FREE count the clusters held and not held,
# COPY_FDEL_FREE_LBA is the first block of a cluster not held and
# COPY_FDEL_PIECE the blocks of a piece of it in one stripe unit.
COPY_FDEL_HELD=0
COPY_FDEL_FREE=0
COPY_FDEL_FREE_LBA=""
COPY_FDEL_PIECE=0
copy_fdel_journal() {
	local role=$1 tdid=$2 seed=$3 n=$SLICE_CNT unit cl piece size i alias out f
	local q x v off s u b k state run_state="" run_lba=0 run_cnt=0 blocks
	local -a held=()
	sp_refresh
	unit=$(sp_field '.sp_conf.bdev_conf.stripe_conf.unit')
	cl=""
	i=0
	COPY_FDEL_HELD=0
	COPY_FDEL_FREE=0
	COPY_FDEL_FREE_LBA=""
	COPY_FDEL_LINES=""
	while IFS= read -r alias; do
		out=$(ca_rpc "$role" bdev_lvol_get_allocated_clusters "{\"name\":\"$alias\"}")
		assert_jq "$out" '.external_snapshot == null and (.is_degraded | not) and (.more | not)' \
			"$alias reads no source, is not degraded and lists its clusters in one page"
		[ -n "$cl" ] || cl=$(jq_of "$out" '.cluster_size')
		# The clusters of the lvol, one character each: 1 held, 0 not.
		# shellcheck disable=SC2016 # jq's own variables
		f=$(jq_of "$out" '. as $o | [range(0; $o.num_clusters) | . as $k |
			if any($o.ranges[]; .[0] <= $k and $k < .[0] + .[1]) then "1" else "0" end] | join("")')
		log "  $alias: clusters held $f"
		held[i]=$f
		s=${f//0/}
		COPY_FDEL_HELD=$((COPY_FDEL_HELD + ${#s}))
		COPY_FDEL_FREE=$((COPY_FDEL_FREE + ${#f} - ${#s}))
		i=$((i + 1))
	done < <(copy_vol_aliases "$tdid")
	assert_eq "$i" "$n" "an lvol of the volume per slice"
	case "$unit:$cl" in
	*[!0-9:]* | :* | *: | 0:* | *:0) die "the pool's stripe unit '$unit' or store cluster '$cl' is not a size" ;;
	esac
	# A piece is a stripe unit's part of one cluster: both are powers of two.
	piece=$((unit < cl ? unit : cl))
	COPY_FDEL_PIECE=$((piece / 4096))
	size=$((TD_SRC_MIB << 20))
	for ((q = 0; q < size / piece; q++)); do
		x=$((q * piece))
		v=$((x / unit))
		off=$((x % unit))
		i=$((v % n))
		u=$((v / n))
		b=$((u * unit + off))
		k=$((b / cl))
		state=${held[i]:k:1}
		[ -n "$state" ] || die "the lvol of slice $i lists no cluster $k"
		if [ "$state" = 0 ] && [ -z "$COPY_FDEL_FREE_LBA" ]; then
			COPY_FDEL_FREE_LBA=$((x / 4096))
		fi
		if [ "$state" = "$run_state" ]; then
			run_cnt=$((run_cnt + piece / 4096))
			continue
		fi
		copy_fdel_run "$run_state" "$run_lba" "$run_cnt" "$seed"
		run_state=$state
		run_lba=$((x / 4096))
		run_cnt=$((piece / 4096))
	done
	copy_fdel_run "$run_state" "$run_lba" "$run_cnt" "$seed"
	blocks=$((size / 4096))
	log "  the volume's journal fdel: $COPY_FDEL_HELD clusters held, $COPY_FDEL_FREE not, over $blocks blocks"
	# The lines in one call: one ssh per line would cost seconds per piece.
	ca_h1_jadd fdel "${COPY_FDEL_LINES%$'\n'}"
}

# copy_fdel_run <state> <lba> <blocks> <seed>: a run of pieces of one state
# appended to COPY_FDEL_LINES, each line ending in a newline; nothing for an
# empty run.
COPY_FDEL_LINES=""
copy_fdel_run() {
	[ "$3" -gt 0 ] || return 0
	if [ "$1" = 1 ]; then
		COPY_FDEL_LINES+="I $2 $3 $4"$'\n'"W $2 $3 $4"$'\n'
	else
		COPY_FDEL_LINES+="A $2 $3"$'\n'
	fi
}

# copy_rec_epoch <one log record>: its `time` as epoch seconds with the
# fraction (LOG_EPOCH_JQ), so that the records of two processes of the lane
# are put in order.
copy_rec_epoch() {
	local t
	t=$(jq_of "$1" "$LOG_EPOCH_JQ .time | epoch") || die "a log record's time cannot be read: $1"
	case "$t" in
	'' | *[!0-9.e+]*) die "a log record's time reads '$t': $1" ;;
	esac
	printf '%s' "$t"
}

copy_force_delete() {
	stage 08 "clones into a written volume and into one of another size refused; a clone deleted with force a quarter in, detached by the primary before the worker drains it, its volume keeping what was copied"
	local blocks units k tdid nsid role a_mark w_mark det drn t_det t_drn alias n old t0 t1 out gate xid
	# The premise: stage 07's source, its seed and its transfer, exported by
	# the source pool's primary, and no connection to it left.
	[ -n "$XFER1_NQN" ] && [ -n "$COPY_SRC_SEED" ] ||
		die "stage 08 clones stage 07's source: its transfer's NQN or its seed is unknown"
	ctl_ok xfer get --sp "$SP_SRC" --name "$XFER1"
	xid=$(jq_of "$CTL_OUT" '.xfer.xfer_id')
	assert_eq "$(ca_xfer_nqn "$xid" "$SRC_SP_ID")" "$XFER1_NQN" "the source's transfer $XFER1 stands"
	# shellcheck disable=SC2046 # the reading's three words
	set -- $(copy_src_primary)
	wait_until "$WAIT_PROVISION" "$SP_SRC's primary $1 to export $XFER1" \
		copy_xfer_exported "$1" "$xid" "$SP_SRC"
	sp_refresh
	sp_read_roles
	blocks=$((TD_SRC_MIB * 256))
	units=$(((TD_SRC_MIB << 20) / TD_UNIT))
	old=$PRIMARY_CNTLR_ID
	wait_until "$WAIT_PROVISION" "no controller node to hold a connection to the clone's source" \
		copy_src_unlinked

	# A clone into a volume that holds data: host1's 256 blocks under a new
	# seed, zeros elsewhere.
	copy_volume "$TD_WRITTEN" "$WRITTEN_IDX" "$UUID_WRITTEN" "$units"
	ca_h1_jadd fdat "A 0 $blocks"
	copy_seed
	ca_h1_stamp "${H1_COPY}n$WRITTEN_IDX" 0 256 "$COPY_SEED" fdat
	copy_clone_create "$CLONE_WRITTEN" "$TD_WRITTEN"
	k=$COPY_CLONE_ID
	wait_until "$WAIT_PROVISION" "the primary to refuse $CLONE_WRITTEN: its destination holds data" \
		copy_clone_refused "$k" "destination holds data"
	log "  the refusal: $COPY_CLONE_LAST"
	copy_clone_not_started "$CLONE_WRITTEN" "$k"
	ca_h1_verify "${H1_COPY}n$WRITTEN_IDX" 0 "$blocks" fdat \
		"the refused clone's volume holds host1's blocks and zeros elsewhere"
	ctl_fail_grep FAILED_PRECONDITION "has not finished hydrating" clone delete --name "$CLONE_WRITTEN"
	copy_clone_force_delete "$CLONE_WRITTEN"
	ca_h1_verify "${H1_COPY}n$WRITTEN_IDX" 0 "$blocks" fdat \
		"the volume keeps host1's blocks after its refused clone's forced delete"
	sp_refresh
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$old" "the refused clone moved no role"
	copy_volume_delete "$TD_WRITTEN" "$WRITTEN_IDX" "$UUID_WRITTEN"

	# A clone into a volume one TD_UNIT larger than its source: refused, the
	# volume built as one with no clone.
	ctl_ok td create --name "$TD_LARGER" --size "$(((TD_SRC_MIB << 20) + TD_UNIT))"
	copy_clone_create "$CLONE_LARGER" "$TD_LARGER"
	k=$COPY_CLONE_ID
	wait_until "$WAIT_PROVISION" "the primary to refuse $CLONE_LARGER: its source's size differs" \
		copy_clone_refused "$k" "source size differs"
	log "  the refusal: $COPY_CLONE_LAST"
	wait_until "$WAIT_PROVISION" "$TD_LARGER to report created" td_created "$TD_LARGER"
	copy_clone_not_started "$CLONE_LARGER" "$k"
	tdid=$(ops_td_id "$TD_LARGER")
	role=$(ca_cn_role "$PRIMARY_ADDR")
	wait_until "$WAIT_PROVISION" "the primary to list $TD_LARGER's lvols, none an esnap clone" \
		copy_vol_lvols_plain "$role" "$tdid"
	log "  $TD_LARGER's lvols: $COPY_LAST"
	out=$(ls_tgt_listing "$role") || die "$role's dnv_tgt cannot be listed"
	assert_jq "$out" "[.bdevs[] | select(test(\"-cd-$(hex16 "$SP_ID")-\"))] | length == 0" \
		"the primary makes no member view of the refused clone's source"
	copy_clone_force_delete "$CLONE_LARGER"
	ctl_ok td delete --name "$TD_LARGER"

	# A clone deleted with force a quarter into its slowed copy.
	ctl_ok td create --name "$TD_FORCED" --size "$((TD_SRC_MIB << 20))"
	wait_until "$WAIT_PROVISION" "$TD_FORCED to report created" td_created "$TD_FORCED"
	tdid=$(ops_td_id "$TD_FORCED")
	ctl_ok ns create --nqn "$SS0" --idx "$FORCED_IDX" --td "$TD_FORCED" --uuid "$UUID_FORCED"
	nsid=$(jq_of "$CTL_OUT" '.ns_id')
	wait_ns_exported "$PRIMARY_CNTLR_ID" "$SS0 ns $FORCED_IDX on cn$PRIMARY_CN" "$SS0_ID" "$nsid"
	copy_clone_create "$CLONE_FORCED" "$TD_FORCED"
	k=$COPY_CLONE_ID
	wait_until "$WAIT_PROVISION" "the clone $CLONE_FORCED to have a quarter of its clusters copied" \
		copy_hyd_quarter "$k" "$PRIMARY_CNTLR_ID"
	log "  the clone before its forced delete: $COPY_HYD (hydrated total detached degraded)"

	copy_primary_ids
	role=$COPY_PROLE
	gate=$(ca_gate_name "$COPY_PCNID" "$nsid")
	a_mark=$(ca_log_mark "$role" agent)
	w_mark=$(ca_log_mark cp0 worker)
	ctl_fail_grep FAILED_PRECONDITION "which is not detached" \
		xfer delete --sp "$SP_SRC" --name "$XFER1" --force
	copy_clone_force_delete "$CLONE_FORCED"
	log "  the worker's waits for the detach: $(ca_log_find cp0 worker "$w_mark" \
		'"msg":"clone drain waits"' "\"clone_name\":\"$CLONE_FORCED\"" | grep -c . || true)"

	# The primary detached the volume, then the worker drained the record.
	det=$(ca_log_find "$role" agent "$a_mark" '"msg":"cn timeline"' '"event":"clone_detached"' \
		"\"sp_id\":\"$(hex16 "$SP_ID")\"" "\"td\":\"$(hex16 "$tdid")\"" '"forced":true')
	[ -n "$det" ] || die "the primary's agent logged no forced clone_detached of $TD_FORCED"
	drn=$(ca_log_find cp0 worker "$w_mark" '"msg":"clone drained"' "\"sp_id\":$SP_ID," \
		"\"clone_name\":\"$CLONE_FORCED\"")
	[ -n "$drn" ] || die "the worker logged no \`clone drained\` of $CLONE_FORCED"
	t_det=$(copy_rec_epoch "$(printf '%s\n' "$det" | head -n 1)")
	t_drn=$(copy_rec_epoch "$(printf '%s\n' "$drn" | tail -n 1)")
	[ -n "$t_det" ] && [ -n "$t_drn" ] ||
		die "the times of the forced detach ('$t_det') and of the drain's end ('$t_drn') cannot be read"
	log "  the forced detach at $t_det, the drain's end at $t_drn"
	awk -v a="$t_det" -v b="$t_drn" 'BEGIN { exit !(b + 0 > a + 0) }' ||
		die "the worker drained $CLONE_FORCED ($t_drn) before the primary detached its volume ($t_det)"
	n=0
	while IFS= read -r alias; do
		[ "$(ca_rpc_count "$role" agent "$a_mark" bdev_lvol_detach_parent_bdev \
			"(.params.name == \"$alias\") and ((.params.parent // \"\") != \"\")")" -ge 1 ] ||
			die "the primary's agent detached no parent of $alias"
		n=$((n + 1))
	done < <(copy_vol_aliases "$tdid")
	assert_eq "$n" "$SLICE_CNT" "a detach of every slice's lvol"
	assert_ge "$(ca_rpc_count "$role" agent "$a_mark" dnv_gate_suspend \
		"(.params.name == \"$gate\") and (.params.action == \"resume\")")" 1 \
		"the primary suspended the volume's gate $gate around the detach"
	copy_vol_lvols_plain "$role" "$tdid" ||
		die "the primary lists $TD_FORCED's lvols as esnap clones or degraded: $COPY_LAST"
	out=$(ls_tgt_listing "$role") || die "$role's dnv_tgt cannot be listed"
	assert_jq "$out" "[.bdevs[] | select(test(\"-cd-$(hex16 "$SP_ID")-\"))] | length == 0" \
		"no member view of the clone's source is left on the primary"

	# What the volume holds: the clusters copied read the source, the
	# others zeros; it serves a write into a cluster not copied.
	copy_fdel_journal "$role" "$tdid" "$COPY_SRC_SEED"
	assert_ge "$COPY_FDEL_HELD" 1 "the forced delete kept clusters the copy reached"
	assert_ge "$COPY_FDEL_FREE" 1 "the forced delete left clusters the copy did not reach"
	ca_h1_bdev_wait "${H1_COPY}n$FORCED_IDX"
	ca_h1_verify "${H1_COPY}n$FORCED_IDX" 0 "$blocks" fdel \
		"the volume reads the source where the copy reached and zeros elsewhere"
	copy_seed
	ca_h1_stamp "${H1_COPY}n$FORCED_IDX" "$COPY_FDEL_FREE_LBA" "$COPY_FDEL_PIECE" "$COPY_SEED" fdel
	ca_h1_verify "${H1_COPY}n$FORCED_IDX" 0 "$blocks" fdel \
		"the volume serves a write into a cluster the copy did not reach"

	# The transfer's delete, no clone record naming it any more.
	ctl_ok xfer delete --sp "$SP_SRC" --name "$XFER1" --force

	# A planned handover: the new primary opens the lvols with no source.
	sp_refresh
	sp_read_roles
	old=$PRIMARY_CNTLR_ID
	t0=$(ls_now)
	ctl_ok cntlr set-enabled --id "$old" --enabled=false
	wait_until "$WAIT_PROVISION" "another cntlr of $SP to be its primary and serve its term" \
		copy_new_primary "$old"
	t1=$(ls_now)
	ca_pause "the planned handover of $SP's primary after the forced delete" "$t0" "$t1"
	sp_refresh
	sp_read_roles
	role=$(ca_cn_role "$PRIMARY_ADDR")
	wait_until "$WAIT_PROVISION" "the new primary to list $TD_FORCED's lvols, none an esnap clone or degraded" \
		copy_vol_lvols_plain "$role" "$tdid"
	out=$(ls_tgt_listing "$role") || die "$role's dnv_tgt cannot be listed"
	assert_jq "$out" "[.controllers[] | select(test(\"-c7-$(hex16 "$SP_ID")-\"))] | length == 0" \
		"the new primary attaches no clone source"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID_FORCED" optimized
	ca_h1_verify "${H1_COPY}n$FORCED_IDX" 0 "$blocks" fdel \
		"the volume reads the same through the new primary"
	ctl_ok cntlr set-enabled --id "$old" --enabled=true
	sp_refresh
	sp_read_roles
	assert_field "$SP_JSON" '.cntlr_list | length' "$CNTLR_CNT" "both cntlrs of $SP are listed again"
	assert_jq "$SP_JSON" '[.cntlr_list[] | select(.disabled)] | length == 0' "no cntlr of $SP is disabled"
	wait_all_listed "$WAIT_PROVISION" "both cntlrs of $SP to be in its discovery records again"
	wait_until "$WAIT_PROVISION" "the old primary $old to report the standby's shape" \
		ops_standby_ready "$old" "$NS1_ID"
	check_sha0 "after the forced delete of a clone and a handover"
	copy_volume_delete "$TD_FORCED" "$FORCED_IDX" "$UUID_FORCED"
	copy_src_teardown

	# The case's own volumes and host1's controller go before the ending.
	copy_volume_delete "$TD_SW" "$SW_IDX" "$UUID_SW"
	ca_h1_detach "$H1_COPY"
	ctl_ok td list
	assert_jq "$CTL_OUT" ".name_to_td | keys == [\"$TD0\"]" "only $TD0 is left for the ending"
}

case_copy() {
	CASE=copy
	copy_transfer
	copy_clone
	copy_xfer_delete
	copy_migration
	copy_migr_crash
	copy_migr_crash_unflushed
	copy_dn_away
	copy_migr_takeover
	copy_repair
	copy_failover
	copy_force_delete
	case_finish
}

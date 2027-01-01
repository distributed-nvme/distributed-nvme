#!/usr/bin/env bash
#
# upgrade.sh — the end-to-end suite's upgrade case, an opt-in case
# (e2e_integtest.md): its state, its steps and the functions only this case
# calls. Sourced, never run, by integtest/e2e_test.sh, after lib.sh, setup.sh,
# smoke.sh, ops.sh, copy.sh, react.sh, cutoff.sh and many.sh; the rules of the
# suite, its constants and its state are in that driver's header, which also
# lists the parts and what each holds.

# ---------------------------------------------------------------------------
# The upgrade case (e2e_integtest.md, The cases, upgrade), an opt-in case
# ---------------------------------------------------------------------------
#
# An etcd backup and its restore, in the order of architecture.md, etcd
# backup and restore, in setup's cluster: pools made around the backup, the
# control plane stopped and etcd restored, the id step, the restore check of
# every controller node (CheckControllerNodeRestore, over what each agent
# holds), each agent's local store set aside and emptied, the control plane
# back, each restored pool's primary taken down at the worker's first
# request, as its agent holds no term file for it, the role moved to the
# standby by a disable, and what the restore did to each pool. Every pool
# is one slice, two cntlrs and the run's legs; its thresholds are the
# case's set (sp_thresholds), so that no worker reaction comes between the
# steps but the takeovers the disables ask for.
#
# The pools: UP_SP_A is made before the backup and nothing touches it after;
# UP_SP_C is made before the backup and grows after it; UP_SP_B is made after
# the backup with two thin devices, host1 writing into the first through the
# restore until the stores are cleared; UP_SP_D is made after the restore.

UP_SP_A=upa
UP_SP_B=upb
UP_SP_C=upc
UP_SP_D=upd
UP_UUID_A=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c21
UP_UUID_B=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c22
# Each thin device's size, the pattern host0 writes into UP_SP_A's, and the
# range host1's writer writes into UP_SP_B's at UP_FW_IOPS writes a second
# (a delay bdev of a second divided by that over its namespace's bdev, one
# write in flight).
UP_TD_MIB=64
UP_PAT_MIB=16
UP_FW_MIB=48
UP_FW_IOPS=16
# The writes host1's writer completes before the control plane stops.
UP_FW_FIRST=32
# Filled by the case: host0's digest of UP_SP_A, the backup's etcd
# revision, the sp id of UP_SP_B, the per-pool ids UP_SP_C's grow minted,
# the sides made after the backup ("<dn v> <sp hex16> <side hex16> <leg
# hex16>" each), the pools' sp ids, and etcd's settings, read from its
# command line.
UP_SHA_A=""
UP_BACKUP_REV=""
UP_B_SP_ID=""
UP_C_GROW_IDS=()
UP_POST_SIDES=()
declare -A UP_SP_ID=()
UP_ETCD_DATA=""
UP_ETCD_NAME=""
UP_ETCD_PEER=""
UP_ETCD_CLIENT=""
UP_BACKUP_DIR=""
# host1's writer on UP_SP_B: its controller, when attached by hand, its
# namespace's bdev, the delay bdev over it, its load and journal.
UP_H1_CTRLR=upb
UP_H1_BDEV=""
UP_H1_DLY=updly
UP_H1_LOAD=upw
UP_H1_JNL=""

# dec_gt <a> <b>: decimal id <a> is above <b>, compared as strings, as an id
# can pass the shell's signed range.
dec_gt() {
	[ "${#1}" -gt "${#2}" ] || { [ "${#1}" -eq "${#2}" ] && [[ "$1" > "$2" ]]; }
}

# up_dec <value> <what>: dies unless <value> is a decimal id above zero.
up_dec() {
	case "$1" in
	'' | *[!0-9]* | 0) die "$2 reads '$1', not a decimal id" ;;
	esac
}

# up_in runs <cmd…> on pool <sp>, as many_in does on a pool's index.
up_in() { # <sp> <cmd…>
	local SP=$1
	shift
	"$@"
}

# up_flag <argv> <flag> prints the value of --<flag> in <argv>, a command
# line one word a line, given as `--flag value` or `--flag=value`.
up_flag() { # <argv> <flag>
	printf '%s\n' "$1" | awk -v f="--$2" '
		p { print; exit } $0 == f { p = 1 } index($0, f "=") == 1 { print substr($0, length(f) + 2); exit }'
}

# up_etcd_conf reads etcd's settings from the command line it runs with:
# its data directory, name, peer URL and client URL.
up_etcd_conf() {
	local argv
	argv=$(cases_c cmdline "$(ls_dir cp0)" etcd) || die "cp: reading etcd's command line failed"
	UP_ETCD_DATA=$(up_flag "$argv" data-dir)
	UP_ETCD_NAME=$(up_flag "$argv" name)
	UP_ETCD_PEER=$(up_flag "$argv" initial-advertise-peer-urls)
	UP_ETCD_CLIENT=$(up_flag "$argv" advertise-client-urls)
	[ -n "$UP_ETCD_CLIENT" ] || UP_ETCD_CLIENT=$(up_flag "$argv" listen-client-urls)
	{ [ -n "$UP_ETCD_DATA" ] && [ -n "$UP_ETCD_NAME" ] && [ -n "$UP_ETCD_PEER" ] &&
		[ -n "$UP_ETCD_CLIENT" ]; } ||
		die "cp: etcd's command line lacks its data directory, name, peer or client URL: $(printf '%s' "$argv" | tr '\n' ' ')"
	UP_ETCD_CLIENT=${UP_ETCD_CLIENT%%,*}
	UP_ETCD_PEER=${UP_ETCD_PEER%%,*}
	log "  etcd: --name $UP_ETCD_NAME --data-dir $UP_ETCD_DATA, peer $UP_ETCD_PEER, client $UP_ETCD_CLIENT"
}

# up_etcd_tools puts the pinned release's etcdctl and etcdutl beside etcd in
# LS_BIN on the lane, unless they are there.
up_etcd_tools() {
	local f
	for f in etcdctl etcdutl; do
		if ! lane_sudo test -x "$LS_BIN/$f"; then
			[ -x "$ETCD_CACHE_DIR/$ETCD_DIST/$f" ] ||
				die "the pinned etcd release in $ETCD_CACHE_DIR/$ETCD_DIST has no $f"
			lane_copy "$LS_BIN" "$ETCD_CACHE_DIR/$ETCD_DIST/$f" ||
				die "cannot copy $f to $LS_BIN on the lane"
		fi
	done
}

# up_snapshot_save <file>: etcdctl snapshot save of the running etcd into
# <file> on the lane.
up_snapshot_save() { # <file>
	lane_sudo "$LS_BIN/etcdctl" --endpoints "$UP_ETCD_CLIENT" snapshot save "$1" >&2 ||
		die "etcdctl snapshot save $1 failed"
}

# up_pool_build <sp> creates <sp> (one slice, CNTLR_CNT cntlrs, the run's
# legs, the case's thresholds), waits for its sides and its primary's stack,
# and leaves SP_JSON and the roles of sp_read_roles on it.
up_pool_build() { # <sp>
	# $THR unquoted: it splits into its flags.
	# shellcheck disable=SC2086
	up_in "$1" ctl_timeout 120 ctl_ok sp create --cntlr-cnt "$CNTLR_CNT" --slice-cnt 1 \
		--init-ext-cnt "$INIT_EXT_CNT" --slots "$SLOTS" --legs "$LEGS" $THR
	UP_SP_ID[$1]=$(jq_of "$CTL_OUT" '.sp_id')
	up_dec "${UP_SP_ID[$1]}" "sp create --sp $1's sp_id"
	SIDES_LEFT=-1
	up_in "$1" wait_until "$WAIT_PROVISION" "$1's sides to be provisioned" \
		sp_sides_provisioned
	up_in "$1" sp_refresh
	up_in "$1" sp_read_roles
	STACK_ROWS_LAST=""
	up_in "$1" wait_until "$WAIT_PROVISION" \
		"$1's primary cntlr $PRIMARY_CNTLR_ID to build its mirrors, concat and store" \
		typed_stack_ready "$PRIMARY_CNTLR_ID"
	CNTLR_FIELD_LAST=""
	up_in "$1" wait_until "$WAIT_PROVISION" \
		"$1's primary cntlr $PRIMARY_CNTLR_ID to be settled" \
		cntlr_field_is "$PRIMARY_CNTLR_ID" settling false
}

# up_host_disc_has <h> <record>: host <h>'s discovery log through the cdc
# holds the subsystem record <record>, "<subnqn>|<traddr>|<trsvcid>" as
# disc_records renders it. A host of the case may be on several pools'
# lists, so the log is not compared whole, as setup's is.
up_host_disc_has() { # <h> <record>
	local json
	json=$(host_disc "$1")
	[ -n "$json" ] || return 1
	DISC_LAST=$(disc_records "$json") || return 1
	[ "$(printf '%s\n' "$DISC_LAST" | grep -cxF -- "$2" || true)" -ge 1 ]
}

# up_h1_optimized is the predicate of the wait on host1's path of the
# namespace <uuid> of <nqn> through <traddr>: optimized, on a live
# controller.
up_h1_optimized() { # <nqn> <uuid> <traddr>
	local out
	out=$(cases_c paths "${HOST_NQN[0]}" "$1" "$(h1_sock)") || return 1
	[ "$(printf '%s\n' "$out" | awk -v n="$1" -v u="$2" -v a="$3" \
		'$1 == "P" && $2 == 1 && $3 == n && $4 == u && $5 == a && $7 == "optimized" && $8 == "live"' |
		grep -c . || true)" -ge 1 ]
}

# up_pool_export <sp> <td> <uuid> <h> makes a thin device of UP_TD_MIB MiB in
# <sp>, the pool up_pool_build just made, and exports it to host <h> alone:
# host0 connects through the cdc, host1 through its discovery service at
# the cdc, or by hand through each cntlr's listener. The namespace's NGUID
# is its uuid's 16 bytes: an SPDK host gives a namespace's bdev the NGUID
# as its uuid where it has one (nvme_disk_create, SPDK's
# module/bdev/nvme/bdev_nvme.c), and the gateway would mint a random one,
# so host1 finds its bdev by the uuid only so.
up_pool_export() { # <sp> <td> <uuid> <h>
	local sp=$1 nqn="$NQN_IT:$1" ss ns
	up_in "$sp" ctl_ok td create --name "$2" --size "$((UP_TD_MIB << 20))"
	up_in "$sp" wait_until "$WAIT_PROVISION" "$sp/$2 to report created" td_created "$2"
	up_in "$sp" ctl_ok ss create --nqn "$nqn" --hosts "${HOST_NQN[$4]}"
	ss=$(jq_of "$CTL_OUT" '.ss_id')
	up_dec "$ss" "ss create $nqn's ss_id"
	up_in "$sp" ctl_ok ns create --nqn "$nqn" --idx 1 --td "$2" --uuid "$3" \
		--nguid "${3//-/}"
	ns=$(jq_of "$CTL_OUT" '.ns_id')
	up_dec "$ns" "ns create $nqn's ns_id"
	up_in "$sp" sp_refresh
	up_in "$sp" sp_read_roles
	up_in "$sp" wait_ns_exported_all "$nqn" "$ss" "$ns"
	if [ "$4" = 0 ]; then
		wait_until "$WAIT_HOST" "the cdc to serve $nqn to host0 through the primary" \
			up_host_disc_has 0 "$nqn|$PRIMARY_TRADDR|$PRIMARY_TRSVCID"
		host_connect_all 0 "$nqn"
		host_wait_ana 0 "$nqn" "$PRIMARY_TRADDR" "$3" optimized
		wait_dev 0 "$3"
	else
		up_in "$sp" h1_attach_pool "$UP_H1_CTRLR" "$nqn"
		wait_until "$WAIT_HOST" "host1 to hold a bdev of $nqn's namespace" \
			h1_has_bdevs "$3"
		wait_until "$WAIT_HOST" "host1's path of $nqn through the primary to be optimized" \
			up_h1_optimized "$nqn" "$3" "$PRIMARY_TRADDR"
	fi
}

# up_sig <sp>: what a reaction would change in <sp>'s record — each cntlr's
# id with its primary and disabled flags, and the sorted side ids.
up_sig() { # <sp>
	up_in "$1" ctl_ok sp get
	jq_of "$CTL_OUT" "([.sp_conf.cntlr_id_list, .cntlr_list] | transpose
		| map(\"\(.[0]):\(.[1].primary):\(.[1].disabled)\") | join(\",\"))
		+ \" sides \" + ([$SP_SIDE_PATH | .side_id] | sort | join(\",\"))"
}

# up_rev_of prints <sp>'s record revision (sp_rev.revision).
up_rev_of() { # <sp>
	up_in "$1" ctl_ok sp get
	jq_of "$CTL_OUT" '.sp_rev.revision'
}

# up_settled is the predicate of the wait before the backup: the records of
# the pools <sp…> keep their revisions over three check intervals and a vote
# interval, so that the worker's own writes after a build (the settled flag,
# the groups' created flags, the legs' mirror slots, the scrub schedule) are
# all in the backup.
up_settled() { # <sp…>
	local sp before="" after=""
	for sp in "$@"; do before="$before $(up_rev_of "$sp")"; done
	sleep $((3 * DEFAULT_HC_INTERVAL + VOTE_INTERVAL))
	for sp in "$@"; do after="$after $(up_rev_of "$sp")"; done
	log "  revisions of $*:$before, then$after"
	[ "$before" = "$after" ]
}

# up_sides_of <sp> [grp id] adds to UP_POST_SIDES one "<dn v> <sp hex16>
# <side hex16> <leg hex16>" entry per side of <sp>, or of its group <grp id>.
up_sides_of() { # <sp> [grp id]
	local sel='.' sp line v side leg addr
	[ -z "${2:-}" ] || sel="select(.grp_id == \"$2\")"
	up_in "$1" ctl_ok sp get
	sp=$(hex16 "$(jq_of "$CTL_OUT" '.sp_conf.sp_id')") || die "$1 has no sp id"
	while read -r addr side leg; do
		[ -n "$addr" ] || continue
		v=$(dn_vm_of_addr "$addr")
		[ "$v" != none ] || die "a side of $1 is on $addr, no disk node machine of the run"
		side=$(hex16 "$side") || die "a side of $1 has no side id"
		leg=$(hex16 "$leg") || die "a leg of $1 has no leg id"
		UP_POST_SIDES+=("$v $sp $side $leg")
	done < <(jq_of "$CTL_OUT" ".slice_list[] | (.meta_grp_list[], .data_grp_list[])
		| $sel | .leg_list[] | .leg_id as \$l | .side_list[]
		| \"\(.addr_port) \(.side_id) \(\$l)\"")
}

# up_h0_sha_is is the predicate of a wait on host0's read of the first
# <mib> MiB of the namespace <uuid>: its digest is <want>. The read runs
# under the driver's watchdog: a namespace whose paths all wait holds it.
UP_SHA_LAST=""
up_h0_sha_is() { # <uuid> <mib> <want>
	UP_SHA_LAST=$(cases_c_watched "$WAIT_HOST" dev_sha "$1" "$2" 2>/dev/null) || return 1
	[ "$UP_SHA_LAST" = "$3" ]
}

# up_h0_check_a <when>: host0 reads UP_SP_A's pattern back.
up_h0_check_a() { # <when>
	UP_SHA_LAST=""
	wait_until "$WAIT_HOST" "host0 to read $UP_SP_A's pattern back $1" \
		up_h0_sha_is "$UP_UUID_A" "$UP_PAT_MIB" "$UP_SHA_A"
	log "  host0 read $UP_SP_A's pattern back $1: $UP_SHA_LAST"
}

# up_agents_started <mark file> is the predicate of the wait on the agents'
# start: every agent whose log line count up_agent_marks wrote into the
# array logged `agent started` after it.
declare -A UP_MARK=()
up_agent_logs() {
	local v k
	for v in "${!DN[@]}"; do
		for ((k = 0; k < DNS_PER_VM; k++)); do
			printf '%s\n' "dn$v agent$k"
		done
	done
	for v in "${!CN[@]}"; do
		printf '%s\n' "cn$v agent"
	done
}
up_agent_marks() {
	local role name
	UP_MARK=()
	while read -r role name; do
		UP_MARK[$role/$name]=$(cases_c_log_mark "$(ls_log "$role" "$name")")
	done < <(up_agent_logs)
}
up_agents_started() {
	local role name n
	while read -r role name; do
		n=$(cases_c_log_after "$(ls_log "$role" "$name")" "${UP_MARK[$role/$name]}" \
			'"msg":"agent started"' 2>/dev/null | grep -c . || true)
		[ "${n:-0}" -ge 1 ] || return 1
	done < <(up_agent_logs)
}

# up_store_of <role> <name>: the local store folder agent <name> of <role>
# runs with (its --local-store).
up_store_of() { # <role> <name>
	cases_c cmdline "$(ls_dir "$1")" "$2" | awk '
		p { print; exit } $0 == "--local-store" { p = 1 }
		index($0, "--local-store=") == 1 { print substr($0, 15); exit }'
}

# up_restore_rows: the rows of every controller node's restore check, one
# JSON array, in UP_ROWS.
UP_ROWS=""
up_restore_rows() {
	local v rows="[]"
	for v in "${!CN[@]}"; do
		ctl_timeout 120 ctl_ok cn check-restore --addr "$(cn_addr "$v")"
		log "  cn$v: held_cn_list $(jq_of "$CTL_OUT" '.held_cn_list | tostring')," \
			"restored_revision $(jq_of "$CTL_OUT" '.restored_revision')"
		rows=$(printf '%s\n%s' "$rows" "$CTL_OUT" | "$JQ" -s -c \
			'.[0] + [.[1].pool_list[]? ]') || die "joining the restore rows failed"
	done
	UP_ROWS=$rows
}

# up_row <sp id> <jq>: <jq> of the row of pool <sp id> with the highest held
# revision.
up_row() { # <sp id> <jq>
	jq_of "$UP_ROWS" "[.[] | select(.sp_id == \"$1\")]
		| sort_by(.held_revision // \"0\" | tonumber) | last | $2"
}

# up_verdict <sp>: the verdict of <sp>'s row with the highest held revision.
up_verdict() { # <sp>
	up_row "${UP_SP_ID[$1]}" '.verdict // "none"'
}

# up_side_gone <v> <sp hex16> <side hex16> <leg hex16>: dn<v>'s dnv_tgt holds
# no lvol of the side and no subsystem of its leg.
up_side_gone() { # <v> <sp hex16> <side hex16> <leg hex16>
	local out
	out=$(role_rpcs "dn$1" "bdev_lvol_get_lvols null" "nvmf_get_subsystems null") ||
		return 1
	[ "$(printf '%s\n' "$out" | "$JQ" -s -r --arg l "d4-$2-$3" \
		--arg n "$NQN_PREFIX:5:$(hex16 "$CLUSTER_ID"):$2:$4" \
		'[(.[0].result // [])[] | select(.name == $l)] + [(.[1].result // [])[] | select(.nqn == $n)]
		 | length')" = 0 ]
}

# up_dn_counts <v> <k>: the disk node's agent holds its record's revision,
# and its store counts the free extents its record counts.
up_dn_counts() { # <v> <k>
	local addr rec ins
	addr=$(dn_addr "$1" "$2")
	ctl_try dn get --addr "$addr" || return 1
	rec=$CTL_OUT
	ctl_try dn inspect --addr "$addr" || return 1
	ins=$CTL_OUT
	[ "$(jq_of "$ins" '.applied_revision')" = "$(jq_of "$rec" '.dn_rev.revision')" ] &&
		[ "$(jq_of "$ins" '.dn_info.disk_counts.free_ext_cnt // "none"')" = \
			"$(jq_of "$rec" '.dn_conf.free_ext_cnt')" ]
}

# up_c_broken: the new primary of UP_SP_C, which took the role after the
# takedown (stage 09b), finds no valid store on its slice's concat: it makes
# the concat over the <n> groups of the restored record, and the store the
# grow after the backup grew over the grown group's mirror is larger than
# that concat, so its load is refused (cnagent.md CN13): the concat row
# reads OK with <n> members, and the store row RES_STATUS_ERROR with
# RES_REASON_STORE_LOAD_FAILED.
UP_C_LAST=""
up_c_broken() { # <cntlr id> <n>
	local rows
	up_in "$UP_SP_C" ctl_try cntlr inspect --id "$1" || return 1
	rows=$(jq_of "$CTL_OUT" '[(.cntlr_info.slice_id_to_concat // {})[],
		(.cntlr_info.slice_id_to_store // {})[]]
		| map("\(.status) \(.reason // "") \(.details // "")") | join(" | ")')
	if [ "$rows" != "$UP_C_LAST" ]; then
		UP_C_LAST=$rows
		log "  $UP_SP_C's concat and store rows: $rows"
	fi
	# shellcheck disable=SC2016 # jq's own variables
	printf '%s' "$CTL_OUT" | "$JQ" -e --arg n "$2" '
		[(.cntlr_info.slice_id_to_concat // {})[]] as $c
		| [(.cntlr_info.slice_id_to_store // {})[]] as $s
		| ($c | length) == 1 and $c[0].status == "RES_STATUS_OK"
		  and (($c[0].details // "") | endswith(", \($n) members"))
		  and ($s | length) == 1 and $s[0].status == "RES_STATUS_ERROR"
		  and $s[0].reason == "RES_REASON_STORE_LOAD_FAILED"
		  and (($s[0].details // "") | startswith("no valid store"))' >/dev/null
}

# --- the restored primaries ----------------------------------------------------
#
# An agent started on an emptied local store holds no term file. At the
# worker's first request it takes the stack of each primary on its node as
# built under another term and tears it down by the deposed teardown, which
# loses the lease of the pool's term on that node (cnagent.md CN35, CN57,
# Known limits): every restored pool loses its primary, which then reports
# each group's mirror with the lease lost and builds nothing. Under the
# case's quiet primary threshold the worker moves the role only after the
# case's waits, so the case disables the primary of each pool it reads
# again, and the worker hands the role to the standby under a new term
# (dnv-worker.md AR5).

# UP_WORKER_T is when the worker started (stage 09), in seconds since the
# epoch; UP_NEWP is up_new_primary's reading of a pool's new primary:
# "<cntlr id> <term> <addr_port>".
UP_WORKER_T=""
UP_NEWP=""

# up_deposed is the predicate of the wait on the takedown of pool SP's
# primary <cntlr id> at the term <term>: each group of the pool's record has
# a mirror row on it that reads RES_STATUS_ERROR with RES_REASON_LEASE_LOST
# and names that term deposed (cnagent.md CN34), and the cntlr names no
# other group so.
UP_DEP_LAST=""
up_deposed() { # <cntlr id> <term>
	local want got
	ctl_try sp get || return 1
	want=$(jq_of "$CTL_OUT" '[.slice_list[] | (.meta_grp_list + .data_grp_list)[]
		| .grp_id] | sort | join(",")')
	ctl_try cntlr inspect --id "$1" || return 1
	# shellcheck disable=SC2016 # jq's own variable
	got=$(printf '%s' "$CTL_OUT" | "$JQ" -r --arg t "$2" '
		(.cntlr_info.grp_id_to_mirror // {}) | to_entries
		| map(select(.value.status == "RES_STATUS_ERROR"
			and .value.reason == "RES_REASON_LEASE_LOST"
			and ((.value.details // "")
			     | startswith("deposed: the lease of term \($t) is lost")))
		| .key) | sort | join(",")') || return 1
	if [ "$got" != "$UP_DEP_LAST" ]; then
		UP_DEP_LAST=$got
		log "  $SP's primary $1: the groups whose mirror row reads the lease" \
			"of term $2 lost: ${got:-none} (want $want)"
	fi
	[ -n "$want" ] && [ "$got" = "$want" ]
}

# up_old_stack_cnt <v> <sp id> <cntlr id> prints how many records the agent
# of cn<v> logged, after the mark stage 08 took, of the deposed teardown of
# the cntlr's stack for its missing term file (cnagent.md CN35).
up_old_stack_cnt() { # <v> <sp id> <cntlr id>
	local sp cntlr recs
	sp=$(hex16 "$2") || die "sp id '$2' is not a decimal id"
	cntlr=$(hex16 "$3") || die "cntlr id '$3' is not a decimal id"
	recs=$(cases_c_log_after "$(ls_log "cn$1" agent)" "${UP_MARK[cn$1/agent]}" \
		'"msg":"cn old stack: deposed teardown"') ||
		die "cannot read the log of cn$1's agent on the lane"
	# shellcheck disable=SC2016 # jq's own variable
	printf '%s\n' "$recs" | "$JQ" -R -r --arg k "-$sp-$cntlr" 'fromjson? // empty
		| select(((.cntlr // "") | endswith($k))
			and ((.why // "") | contains("no term file")))
		| .why' | grep -c . || true
}

# up_new_primary is the predicate of the wait on the move of pool SP's role
# off <old>: another cntlr is the primary, at a term above <term>, and with
# <served> "served" it serves that term (term_served); the reading stays in
# UP_NEWP.
up_new_primary() { # <old> <term> <served|any>
	local p id term
	ctl_try sp get || return 1
	# shellcheck disable=SC2016 # jq's own variable
	p=$(jq_of "$CTL_OUT" '[range(0; .cntlr_list | length) as $i | select(.cntlr_list[$i].primary)
		| "\(.sp_conf.cntlr_id_list[$i]) \(.cntlr_list[$i].primary_revision) \(.cntlr_list[$i].addr_port)"]
		| .[0] // "none"')
	read -r id term _ <<<"$p"
	case "$term" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$id" != none ] && [ "$id" != "$1" ] && dec_gt "$term" "$2" || return 1
	if [ "$3" = served ]; then
		ctl_try cntlr inspect --id "$id" || return 1
		[ "$(jq_of "$CTL_OUT" '.cntlr_info.term_served // "0"')" = "$term" ] || return 1
	fi
	UP_NEWP=$p
}

# up_takedown: stage 09b. The primary of setup's pool, UP_SP_A and UP_SP_C
# is taken down, for its missing term file; then the primaries of UP_SP_A
# and UP_SP_C, which the case reads again, are disabled, and each pool's
# role moves to its standby under a new term: UP_SP_A's new primary serves
# it, UP_SP_C's cannot (stage 11).
up_takedown() {
	local sp id term v served what t
	local -A old=() oldterm=()
	stage 09b "each restored pool's primary, its term file gone with its agent's local files, is taken down at the worker's first request; disabled, it hands the role to its standby under a new term"
	for sp in "$SP" "$UP_SP_A" "$UP_SP_C"; do
		up_in "$sp" sp_refresh
		up_in "$sp" sp_read_roles
		id=$PRIMARY_CNTLR_ID
		v=$PRIMARY_CN
		term=$(sp_field ".cntlr_list[$PRIMARY_POS].primary_revision")
		up_dec "$term" "$sp's primary $id's primary_revision"
		old[$sp]=$id
		oldterm[$sp]=$term
		UP_DEP_LAST=""
		up_in "$sp" wait_until "$WAIT_PROVISION" \
			"$sp's primary $id on cn$v to report every group's mirror with the lease of term $term lost" \
			up_deposed "$id" "$term"
		assert_ge "$(up_old_stack_cnt "$v" "$(sp_field '.sp_conf.sp_id')" "$id")" 1 \
			"cn$v's agent's records of the deposed teardown of cntlr $id's stack for its missing term file"
		log "  $sp: its primary $id on cn$v took its stack down at term $term," \
			"seen $(($(date +%s) - UP_WORKER_T))s after the worker started"
	done
	for sp in "$UP_SP_A" "$UP_SP_C"; do
		up_in "$sp" ctl_ok cntlr set-enabled --id "${old[$sp]}" --enabled=false
		served=served what=" and serve it"
		[ "$sp" != "$UP_SP_C" ] || served=any what=""
		UP_NEWP=""
		up_in "$sp" wait_until "$WAIT_PROVISION" \
			"another cntlr of $sp to take the role at a term above ${oldterm[$sp]}$what" \
			up_new_primary "${old[$sp]}" "${oldterm[$sp]}" "$served"
		t=$(($(date +%s) - UP_WORKER_T))
		log "  $sp: the role moved to cntlr ${UP_NEWP%% *} (term, addr: ${UP_NEWP#* })," \
			"${t}s after the worker started; without the disable it waits for" \
			"the pool's primary threshold, ${THR_PRIMARY}s"
	done
}

# --- before the backup ---------------------------------------------------------
up_before() {
	local out
	stage 01 "pool $UP_SP_A, its thin device exported to host0, a pattern written"
	cases_c_lane_up
	up_etcd_tools
	up_etcd_conf
	up_pool_build "$UP_SP_A"
	up_pool_export "$UP_SP_A" t0 "$UP_UUID_A" 0
	out="$(ls_dir host0)/pattern-$UP_SP_A"
	UP_SHA_A=$(cases_c pattern "$out" "$UP_PAT_MIB") || die "host0: making the pattern failed"
	assert_eq "${#UP_SHA_A}" 64 "host0's pattern digest is 64 hex digits"
	cases_c_watched "$WAIT_HOST" dev_write "$out" "$UP_UUID_A" "$UP_PAT_MIB" ||
		die "host0: writing the pattern into $UP_SP_A failed"
	up_h0_check_a "after its write"

	stage 02 "pool $UP_SP_C"
	up_pool_build "$UP_SP_C"

	stage 03 "the etcd backup: etcdctl snapshot save, once the pools' records keep their revisions"
	wait_until "$WAIT_PROVISION" "the records of $SP, $UP_SP_A and $UP_SP_C to keep their revisions" \
		up_settled "$SP" "$UP_SP_A" "$UP_SP_C"
	UP_BACKUP_DIR="$(ls_dir cp0)/backup"
	lane_sudo mkdir -p "$UP_BACKUP_DIR" || die "cannot make $UP_BACKUP_DIR on the lane"
	up_snapshot_save "$UP_BACKUP_DIR/etcd.db"
	out=$(lane_sudo "$LS_BIN/etcdutl" snapshot status "$UP_BACKUP_DIR/etcd.db" -w json) ||
		die "etcdutl snapshot status failed"
	UP_BACKUP_REV=$(jq_of "$out" '.revision')
	up_dec "$UP_BACKUP_REV" "the backup's etcd revision"
	log "  backup at etcd revision $UP_BACKUP_REV: $out"
}

# --- after the backup ----------------------------------------------------------
up_after() {
	local out us=$((1000000 / UP_FW_IOPS))
	stage 04 "after the backup: pool $UP_SP_B with two thin devices, host1 writing into the first; a data grow of $UP_SP_C"
	up_pool_build "$UP_SP_B"
	UP_B_SP_ID=$(jq_of "$SP_JSON" '.sp_conf.sp_id')
	up_dec "$UP_B_SP_ID" "$UP_SP_B's sp_id"
	up_pool_export "$UP_SP_B" t0 "$UP_UUID_B" 1
	UP_H1_BDEV=${H1_BDEV[$UP_UUID_B]}
	UP_H1_JNL="$(ls_dir host1)/up-b.jnl"
	h1_delay_create "$UP_H1_DLY" "$UP_H1_BDEV" "$us"
	h1_load_start "$UP_H1_LOAD" "$UP_H1_DLY" 0 "$((UP_FW_MIB * 256))" 0 "$UP_H1_JNL"
	UP_H1_W=-1
	wait_until "$WAIT_HOST" "host1's writer to complete $UP_FW_FIRST writes into $UP_SP_B" \
		up_h1_wrote "$UP_FW_FIRST"
	up_in "$UP_SP_B" ctl_ok td create --name t1 --size "$((UP_TD_MIB << 20))"
	up_in "$UP_SP_B" wait_until "$WAIT_PROVISION" "$UP_SP_B/t1 to report created" \
		td_created t1
	UP_POST_SIDES=()
	up_sides_of "$UP_SP_B"
	assert_eq "${#UP_POST_SIDES[@]}" "$((2 * LEGS))" \
		"the sides read of $UP_SP_B, a metadata and a data group of $LEGS leg(s) each"
	up_in "$UP_SP_C" sp_refresh
	up_in "$UP_SP_C" sp_read_roles
	up_in "$UP_SP_C" ctl_ok sp grow-slice --slice "$(sp_field '.sp_conf.slice_id_list[0]')" \
		--ext "$INIT_EXT_CNT"
	out=$(jq_of "$CTL_OUT" '.grp_id')
	up_dec "$out" "the grow's grp_id"
	SIDES_LEFT=-1
	up_in "$UP_SP_C" wait_until "$WAIT_PROVISION" "$UP_SP_C's new sides to be provisioned" \
		sp_sides_provisioned
	STACK_ROWS_LAST=""
	up_in "$UP_SP_C" wait_until "$WAIT_PROVISION" \
		"$UP_SP_C's primary to carry 3 groups and $((3 * LEGS)) legs" \
		typed_stack_ready "$PRIMARY_CNTLR_ID"
	up_in "$UP_SP_C" sp_refresh
	mapfile -t UP_C_GROW_IDS < <(jq_of "$SP_JSON" ".slice_list[0].data_grp_list[]
		| select(.grp_id == \"$out\") | .grp_id, (.leg_list[] | .leg_id,
		  (.side_list[] | .side_id))")
	assert_eq "${#UP_C_GROW_IDS[@]}" "$((1 + LEGS * 2))" \
		"the grow minted a group, $LEGS leg(s) and $LEGS side(s)"
	up_sides_of "$UP_SP_C" "${UP_C_GROW_IDS[0]}"
	assert_eq "${#UP_POST_SIDES[@]}" "$((3 * LEGS))" \
		"the sides read of $UP_SP_B and of $UP_SP_C's grow, $LEGS more"
	log "  made after the backup: $UP_SP_B (sp_id $UP_B_SP_ID) and the ids" \
		"${UP_C_GROW_IDS[*]} of $UP_SP_C's grow; their sides:" \
		"$(printf '[%s] ' "${UP_POST_SIDES[@]}")"
}

# up_h1_wrote is the predicate of the waits on host1's writer: it runs, and
# has completed <n> writes, more than at the last call when <n> is +1.
UP_H1_W=-1
up_h1_wrote() { # <n | +1>
	local out w
	out=$(h1_loads "$UP_H1_LOAD") || return 1
	case "$out" in
	*" state=running "*) ;;
	*) die "host1's writer stopped: $out" ;;
	esac
	w=$(printf '%s\n' "$out" | sed -n 's/.* writes=\([0-9]*\).*/\1/p')
	if [ "$1" = +1 ]; then
		[ "$UP_H1_W" -ge 0 ] || { UP_H1_W=$w; return 1; }
		[ "$w" -gt "$UP_H1_W" ]
	else
		[ "${w:-0}" -ge "$1" ]
	fi
}

# --- the restore ---------------------------------------------------------------
up_restore() {
	local v k out line id max role name dir sp

	stage 05 "restore: the worker, the cdc, the gateway and etcd stop; etcd restored into its data directory, the old one moved aside, and started; the gateway, while host1 writes on"
	stop_proc "$LANE_DEST" worker || die "the worker did not stop"
	stop_proc "$LANE_DEST" cdc || die "the cdc did not stop"
	stop_proc "$LANE_DEST" gateway || die "the gateway did not stop"
	stop_proc "$LANE_DEST" etcd || die "etcd did not stop"
	cases_c etcd_restore "$LS_BIN/etcdutl" "$UP_BACKUP_DIR/etcd.db" "$UP_ETCD_DATA" \
		"$UP_ETCD_NAME" "$UP_ETCD_PEER" >&2 || die "etcdutl snapshot restore failed"
	start_etcd
	wait_until "$WAIT_SHORT" "etcd to listen on $ETCD_CLIENT_PORT" \
		cp_port_up "$ETCD_CLIENT_PORT"
	start_gateway
	wait_until "$WAIT_SHORT" "the gateway to listen on $GW_PORT" \
		cp_port_up "$GW_PORT"
	# Step 2 of the procedure: before the id step no call but the list of
	# clusters (and of workers), so the gateway's answer is read through it.
	wait_until "$WAIT_CP_READY" "the gateway to answer cluster list" \
		ctl_try cluster list
	UP_H1_W=-1
	wait_until "$WAIT_HOST" "host1's writer to go on writing while etcd is restored" \
		up_h1_wrote +1

	stage 06 "the id step, then the restore check on every controller node"
	ctl_ok cluster advance-ids --name "$CLUSTER"
	log "  advance-ids: $CTL_OUT"
	ctl_ok sp list
	assert_jq "$CTL_OUT" "[.sp_name[]?] | sort == ([\"$SP\", \"$UP_SP_A\", \"$UP_SP_C\"] | sort)" \
		"the restored state holds $SP, $UP_SP_A and $UP_SP_C, and not $UP_SP_B"
	up_restore_rows
	log "  rows: $UP_ROWS"
	# A, which no call touched after the backup and whose record kept its
	# revision before it, reads the same: what its cntlrs were told does
	# not change. setup's pool likewise.
	assert_eq "$(up_verdict "$UP_SP_A")" RESTORE_VERDICT_SAME \
		"$UP_SP_A, untouched since the backup, reads the same"
	assert_eq "$(up_row "${UP_SP_ID[$UP_SP_A]}" '(.held_revision | tonumber) - (.restored_revision | tonumber)')" 0 \
		"$UP_SP_A's highest held revision against its restored one"
	assert_eq "$(jq_of "$UP_ROWS" "[.[] | select(.sp_id == \"${UP_SP_ID[$UP_SP_A]}\")
		| (.lost_td_list // [])[], (.returning_td_list // [])[]] | length")" 0 \
		"$UP_SP_A's rows list no lost and no returning thin device"
	assert_eq "$(up_row "$SP_ID" '.verdict // "none"')" RESTORE_VERDICT_SAME \
		"setup's pool $SP, untouched since the backup, reads the same"
	assert_eq "$(up_verdict "$UP_SP_B")" RESTORE_VERDICT_NEW \
		"$UP_SP_B, made after the backup, reads new"
	assert_eq "$(up_row "$UP_B_SP_ID" '(.lost_td_list // []) | length')" 2 \
		"$UP_SP_B's row lists its two thin devices lost"
	assert_eq "$(up_verdict "$UP_SP_C")" RESTORE_VERDICT_MAY_BREAK \
		"$UP_SP_C, grown after the backup, reads may break"
	log "  $UP_SP_C may break: $(up_row "${UP_SP_ID[$UP_SP_C]}" '(.break_reason_list // []) | join("; ")')"

	stage 07 "while no worker runs and before any store is cleared, host1 stops its writer and reads its range of $UP_SP_B back, and host0 reads $UP_SP_A's pattern"
	out=$(h1_load_stop "$UP_H1_LOAD")
	log "  host1: $out"
	assert_eq "$(printf '%s\n' "$out" | sed -n 's/.* wfail=\([0-9]*\).*/\1/p')" 0 \
		"host1's writes into $UP_SP_B that failed while the control plane stopped and etcd was restored"
	h1_verify "$UP_H1_DLY" 0 "$((UP_FW_MIB * 256))" "$UP_H1_JNL" "$UP_SP_B's range"
	up_h0_check_a "with no worker running"
	h1_delay_delete "$UP_H1_DLY"
	h1_detach "$UP_H1_CTRLR"

	stage 08 "every agent stops, its local store is set aside and emptied, and it starts"
	up_agent_marks
	while read -r role name; do
		dir=$(up_store_of "$role" "$name")
		[ -n "$dir" ] || die "$role's $name runs with no --local-store"
		ls_stop "$role" "$name" || die "$role's $name did not end on SIGTERM"
		out=$(cases_c store_aside "$dir") || die "$role's $name: store_aside of $dir failed"
		log "  $role $name: $out"
	done < <(up_agent_logs)
	while read -r role name; do
		ls_restart "$role" "$name" >/dev/null || die "$role's $name did not start again"
	done < <(up_agent_logs)
	wait_until "$WAIT_PROVISION" "every agent to log 'agent started'" up_agents_started

	stage 09 "the worker and the cdc start; a new backup"
	start_cdc
	wait_until "$WAIT_SHORT" "the cdc to listen on $CDC_PORT" cp_port_up "$CDC_PORT"
	start_worker
	UP_WORKER_T=$(date +%s)
	up_snapshot_save "$UP_BACKUP_DIR/etcd-after-restore.db"

	up_takedown

	stage 10 "a new pool's id lies above the pool made after the backup, a new thin device's above every id of the grow after it"
	up_pool_build "$UP_SP_D"
	id=${UP_SP_ID[$UP_SP_D]}
	dec_gt "$id" "$UP_B_SP_ID" ||
		die "$UP_SP_D's sp_id $id is not above $UP_SP_B's $UP_B_SP_ID"
	log "  $UP_SP_D's sp_id $id is above $UP_SP_B's $UP_B_SP_ID, and its" \
		"sides came up provisioned"
	up_in "$UP_SP_C" ctl_ok td create --name t9 --size "$((UP_TD_MIB << 20))"
	id=$(jq_of "$CTL_OUT" '.td_id')
	up_dec "$id" "$UP_SP_C's new td_id"
	for max in "${UP_C_GROW_IDS[@]}"; do
		dec_gt "$id" "$max" ||
			die "$UP_SP_C's new td_id $id is not above $max, an id of its grow"
	done
	log "  $UP_SP_C's new td_id $id is above every id of its grow:" \
		"${UP_C_GROW_IDS[*]}"

	stage 11 "$UP_SP_C breaks: its new primary finds no valid store on the concat of its restored groups"
	up_in "$UP_SP_C" sp_refresh
	up_in "$UP_SP_C" sp_read_roles
	k=$(sp_field '[.slice_list[0] | (.meta_grp_list + .data_grp_list)[]] | length')
	assert_eq "$k" 2 \
		"the groups of $UP_SP_C's restored record, its metadata group and its first data group, not the grown one"
	UP_C_LAST=""
	wait_until "$WAIT_PROVISION" \
		"$UP_SP_C's new primary $PRIMARY_CNTLR_ID to make its concat over $k groups and refuse the store on it" \
		up_c_broken "$PRIMARY_CNTLR_ID" "$k"

	stage 12 "the disk nodes free the sides made after the backup; their counts agree with their records"
	for line in "${UP_POST_SIDES[@]}"; do
		read -r v sp id max <<<"$line"
		wait_until "$WAIT_PROVISION" "dn$v to free side $id of sp $sp (leg $max)" \
			up_side_gone "$v" "$sp" "$id" "$max"
	done
	for v in "${!DN[@]}"; do
		for ((k = 0; k < DNS_PER_VM; k++)); do
			wait_until "$WAIT_PROVISION" \
				"dn$v agent $k to hold its record's revision and free count" \
				up_dn_counts "$v" "$k"
		done
	done
	log "  ${#UP_POST_SIDES[@]} sides made after the backup are gone"

	stage 13 "$UP_SP_A holds its data, read through its new primary"
	up_in "$UP_SP_A" sp_refresh
	up_in "$UP_SP_A" sp_read_roles
	out="$NQN_IT:$UP_SP_A"
	wait_until "$WAIT_HOST" "the cdc to serve $out to host0 through the new primary" \
		up_host_disc_has 0 "$out|$PRIMARY_TRADDR|$PRIMARY_TRSVCID"
	host_ctrl_is_present 0 "$out" "$PRIMARY_TRADDR" || host_connect_all 0 "$out"
	host_wait_ana 0 "$out" "$PRIMARY_TRADDR" "$UP_UUID_A" optimized
	up_h0_check_a "after the restore"
}

case_upgrade() {
	CASE=upgrade
	[ "$SETUP_DONE" -eq 1 ] || setup
	CASE=upgrade
	up_before
	up_after
	up_restore
	# The case leaves out the ending every other case shares (case_finish),
	# not its space caps: the pools stay for the run's end, which takes
	# every process of the lane down with them, and the caps hold over what
	# they and the case's files allocate.
	many_back_to_setup
	case_space_guard
}

#!/usr/bin/env bash
#
# soak.sh — the end-to-end suite's long run, the soak case, an opt-in case
# (e2e_integtest.md): its state, its steps and the functions only this case
# calls. Sourced, never run, by integtest/e2e_test.sh, after lib.sh, setup.sh,
# smoke.sh, ops.sh, copy.sh, react.sh, cutoff.sh, many.sh, upgrade.sh and
# reboot.sh; the rules of the suite, its constants and its state are in that
# driver's header, which also lists the parts and what each holds.

# ---------------------------------------------------------------------------
# The long run (e2e_integtest.md, The cases, soak), an opt-in case
# ---------------------------------------------------------------------------
#
# Hours at the shipped thresholds: two pools whose creates name no threshold,
# so they store none and run the defaults, as a CSI pool does, under a worker
# on its shipped vote timers and an etcd that compacts its history as a
# deployment's does (start_worker, start_etcd). setup's one-slice pool and a
# wide pool of SOAK_WIDE_SLICES slices of one-leg mirrors take a steady
# write from both hosts, and a cycle repeats on them: a grow, a snapshot made
# and deleted, a migration of a leg of setup's pool, a cntlr disabled and
# enabled, a thin device exported and deleted, then one slow fault, each
# fault in turn, with the outcome e2e_integtest.md states for it. A sampler
# reads every program's memory, open files and threads, every dnv_tgt's
# among them, and etcd's size every SOAK_SAMPLE_SECS. The pools reuse the
# many-pools case's arrays and helpers: setup's pool is index 0, the wide
# pool index 1.
#
# The slow faults on the lane: the suite's nftables rules (a loss on the legs'
# packets, a rate on one leg's) and stop/continue cycles of the cn agent of
# setup's pool's primary (its answers held back below the check round's
# timeout and beyond it, and its share of the CPU cut to a tenth). The lane
# has no tc: its loopback is the build host's too.

# --soak-hours, a decimal number of hours; SOAK_HOURS_DEFAULT when absent
# (parse_args). The lane runs one to two hours.
SOAK_HOURS_DEFAULT=2
SOAK_HOURS=""
# Derived (soak_snapshot): the run's length (parse_args), the cycle's, at
# most SOAK_CYCLE_MAX and short enough that every fault comes once in the
# run, the fault's, at most SOAK_FAULT_MAX and a third of a cycle, each
# writer's range per host and pool, which outlasts two cycles at SOAK_IOPS.
SOAK_SECS=0
SOAK_CYCLE_SECS=0
SOAK_CYCLE_CNT=0
SOAK_FAULT_SECS=0
SOAK_RANGE=0
SOAK_CYCLE_MAX=1200
SOAK_FAULT_MAX=240
SOAK_SAMPLE_SECS=300
SOAK_IOPS=1
SOAK_WIDE=sw
SOAK_WIDE_SLICES=8
SOAK_TD=$MANY_TD
SOAK_TD_SIZE=$((24 << 20))
SOAK_UUID_BASE=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7e
SOAK_VOL_UUID=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7f0000

# The slow faults, in turn, and their levels: the answers of one controller
# node's agent held back below the check round's timeout (the object kind's
# interval, common.DefaultHealthCheckInterval; dnv-worker.md RW8) and beyond
# it, by stopping the agent SOAK_DELAY_LOW_MS, or SOAK_DELAY_HIGH_MS, of every
# period; a loss of SOAK_LOSS_PCT percent of the packets to every disk node's
# listener, which carries the legs; the agent's share of the CPU cut to a
# tenth (stopped SOAK_CPU_STOP_MS of every SOAK_CPU_PERIOD_MS); and a rate
# on what a disk node sends from one side's listener.
SOAK_FAULTS=(delay_low delay_high loss cpu throttle)
SOAK_DELAY_LOW_MS=500
SOAK_DELAY_LOW_PERIOD_MS=1000
SOAK_DELAY_HIGH_MS=3000
SOAK_DELAY_HIGH_PERIOD_MS=3200
SOAK_LOSS_PCT=1
SOAK_CPU_STOP_MS=900
SOAK_CPU_PERIOD_MS=1000
SOAK_THROTTLE_RATE="1 mbytes/second"

# The sampler's bound: every program it reads stays up, and from the sample
# at the end of the first hour, or of the first sixth of a run shorter than
# six hours, to the last, no program's memory or open files grow by more
# than SOAK_GROW_PCT percent beyond a slack for small counts, and etcd's
# database file stays under SOAK_ETCD_CEIL.
SOAK_GROW_PCT=50
SOAK_RSS_SLACK_KIB=16384
SOAK_FD_SLACK=16
SOAK_ETCD_CEIL=$((256 << 20))

SOAK_SLICES=()
SOAK_SAMPLES=()
SOAK_T_START=0
SOAK_NEXT_SAMPLE=0
SOAK_CYCLES=0
SOAK_FAULT_LOG=()
SOAK_ETCD_DB=""
SOAK_PROCS=()

# soak_in is many_in with SLICE_CNT, too, the pool's own slice count while
# <cmd…> runs.
soak_in() { # <i> <cmd…>
	local SP=${MANY_NAME[$1]} SLICE_CNT=${SOAK_SLICES[$1]}
	shift
	"$@"
}

# --- step 0: setup's pool, at the shipped thresholds -------------------------
soak_snapshot() {
	stage 00 "setup's pool $SP at the shipped thresholds: none stored, the defaults run"
	local dd v k
	cases_c_lane_up
	sp_refresh
	assert_field "$SP_JSON" '.sp_conf.event_threshold.primary_unhealthy // 0' 0 \
		"setup's pool stores no primary threshold"
	sp_read_roles
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_BUILD" \
		"the primary cntlr $PRIMARY_CNTLR_ID of $SP to be settled" \
		cntlr_field_is "$PRIMARY_CNTLR_ID" settling false
	wait_all_listed "$WAIT_PROVISION" \
		"both cntlrs of $SP to be in its discovery records"
	# The run's shape: a whole number of cycles, at least one per fault.
	SOAK_CYCLE_SECS=$((SOAK_SECS / ${#SOAK_FAULTS[@]}))
	[ "$SOAK_CYCLE_SECS" -le "$SOAK_CYCLE_MAX" ] || SOAK_CYCLE_SECS=$SOAK_CYCLE_MAX
	SOAK_CYCLE_CNT=$((SOAK_SECS / SOAK_CYCLE_SECS))
	SOAK_FAULT_SECS=$((SOAK_CYCLE_SECS / 3))
	[ "$SOAK_FAULT_SECS" -le "$SOAK_FAULT_MAX" ] || SOAK_FAULT_SECS=$SOAK_FAULT_MAX
	SOAK_RANGE=$((SOAK_IOPS * SOAK_CYCLE_SECS * 2 * 4096))
	[ $((2 * SOAK_RANGE)) -le "$SOAK_TD_SIZE" ] ||
		die "the long run's writers want $((2 * SOAK_RANGE)) bytes of each" \
			"pool's thin device, which holds $SOAK_TD_SIZE"
	MANY_POOL_CNT=2
	MANY_NAME=("$SP" "$SOAK_WIDE")
	MANY_SPID=("$SP_ID" "")
	MANY_SS=("$SS0" "$NQN_IT:mss1")
	MANY_SSID=("$SS0_ID" "")
	MANY_NSIDX=(2 1)
	MANY_NSID=("" "")
	MANY_UUID=("$SOAK_UUID_BASE$(printf '%04x' 0)" "$SOAK_UUID_BASE$(printf '%04x' 1)")
	MANY_H1_BDEV=()
	MANY_H1_DLY=()
	MANY_H1_LOAD=()
	MANY_H1_JNL=()
	MANY_H1_WF_BASE=()
	MANY_GEN=0
	MANY_DIR=$(ls_dir host0)/many
	SOAK_SLICES=(1 "$SOAK_WIDE_SLICES")
	SOAK_SAMPLES=()
	SOAK_FAULT_LOG=()
	SOAK_MWIN=()
	SOAK_ERRS_MEASURED=0
	SOAK_H1_ALLOWED=0
	# What the sampler reads: every program of the control plane and of the
	# nodes, by its role's pid file, and etcd's database file.
	SOAK_PROCS=("cp/etcd=$(ls_dir cp0)/etcd" "cp/gateway=$(ls_dir cp0)/gateway"
		"cp/worker=$(ls_dir cp0)/worker" "cp/cdc=$(ls_dir cp0)/cdc"
		"host1/tgt=$(ls_dir host1)/tgt")
	for v in "${!CN[@]}"; do
		SOAK_PROCS+=("cn$v/agent=$(ls_dir "cn$v")/agent" "cn$v/tgt=$(ls_dir "cn$v")/tgt")
	done
	for v in "${!DN[@]}"; do
		SOAK_PROCS+=("dn$v/tgt=$(ls_dir "dn$v")/tgt")
		for ((k = 0; k < DNS_PER_VM; k++)); do
			SOAK_PROCS+=("dn$v/agent$k=$(ls_dir "dn$v")/agent$k")
		done
	done
	dd=$(cases_c cmdline "$(ls_dir cp0)" etcd | awk '
		p { print; exit } $0 == "--data-dir" { p = 1 } /^--data-dir=/ { sub(/^--data-dir=/, ""); print; exit }')
	[ -n "$dd" ] || die "cp: etcd's command line names no --data-dir"
	SOAK_ETCD_DB=$dd/member/snap/db
	log "  $SOAK_HOURS h: $SOAK_CYCLE_CNT cycles of ${SOAK_CYCLE_SECS}s, each fault" \
		"${SOAK_FAULT_SECS}s, a sample every ${SOAK_SAMPLE_SECS}s; the shipped" \
		"primary threshold resolves to ${DEFAULT_PRIMARY_UNHEALTHY}s"
}

# --- step 1: the wide pool, and each pool's writer namespace -----------------
soak_pools() {
	stage 01 "sp create $SOAK_WIDE: $SOAK_WIDE_SLICES slices of one-leg mirrors, no threshold; a thin device and a namespace on each pool"
	local i id
	many_in 1 ctl_timeout 180 ctl_ok sp create \
		--cntlr-cnt "$CNTLR_CNT" --slice-cnt "$SOAK_WIDE_SLICES" \
		--init-ext-cnt "$INIT_EXT_CNT" --slots "$SLOTS" --legs 1
	id=$(jq_of "$CTL_OUT" '.sp_id')
	case "$id" in
	'' | *[!0-9]*) die "sp create of $SOAK_WIDE returned sp_id '$id'" ;;
	esac
	MANY_SPID[1]=$id
	many_in 1 ctl_ok ss create --nqn "${MANY_SS[1]}"
	MANY_SSID[1]=$(jq_of "$CTL_OUT" '.ss_id')
	many_in 1 ctl_ok ss set-hosts --nqn "${MANY_SS[1]}" \
		--hosts "${HOST_NQN[0]},${HOST_NQN[1]}"
	for i in 0 1; do
		many_in "$i" ctl_ok td create --name "$SOAK_TD" --size "$SOAK_TD_SIZE"
		# The NGUID is the uuid's 16 bytes, so that host1's bdev of the
		# namespace carries its uuid (many.sh, the comment of MANY_UUID_BASE).
		many_in "$i" ctl_ok ns create --nqn "${MANY_SS[$i]}" \
			--idx "${MANY_NSIDX[$i]}" --td "$SOAK_TD" --uuid "${MANY_UUID[$i]}" \
			--nguid "${MANY_UUID[$i]//-/}"
		id=$(jq_of "$CTL_OUT" '.ns_id')
		case "$id" in
		'' | *[!0-9]*) die "ns create on ${MANY_SS[$i]} returned ns_id '$id'" ;;
		esac
		MANY_NSID[i]=$id
	done
	for i in 0 1; do
		SIDES_LEFT=-1
		soak_in "$i" wait_until "$WAIT_BUILD" \
			"every side of ${MANY_NAME[$i]} to be provisioned" sp_sides_provisioned
		soak_in "$i" wait_until "$WAIT_BUILD" \
			"$SOAK_TD of ${MANY_NAME[$i]} to report created" td_created "$SOAK_TD"
		many_read_roles "$i"
		CNTLR_FIELD_LAST=""
		soak_in "$i" wait_until "$WAIT_BUILD" \
			"the primary cntlr ${MANY_PRIM[$i]} of ${MANY_NAME[$i]} to be settled" \
			cntlr_field_is "${MANY_PRIM[$i]}" settling false
		soak_in "$i" wait_all_listed "$WAIT_PROVISION" \
			"both cntlrs of ${MANY_NAME[$i]} to be in its discovery records"
		soak_in "$i" wait_ns_exported_all "${MANY_SS[$i]}" "${MANY_SSID[$i]}" \
			"${MANY_NSID[$i]}"
		many_read_roles "$i"
	done
	assert_field "$(soak_in 1 sp_refresh; printf '%s' "$SP_JSON")" \
		'.sp_conf.event_threshold.primary_unhealthy // 0' 0 \
		"$SOAK_WIDE stores no primary threshold"
	many_back_to_setup
}

# --- step 2 (many_connect, stage 03): both hosts reach both pools ------------

# --- the sampler -------------------------------------------------------------
#
# soak_sample reads every program the suite started on the lane: its
# resident memory, its open files and its threads (the helper's
# proc_sample), and etcd's database file, and appends one `t=<seconds into
# the run> <role> <program> rss_kib=<n> fds=<n> threads=<n>` row per
# program, and `etcd_db=<bytes>` for etcd, to SOAK_SAMPLES.
soak_sample() {
	local t=$((SECONDS - SOAK_T_START)) out line
	out=$(cases_c proc_sample "${SOAK_PROCS[@]}") || die "the sampler's read failed"
	while read -r line; do
		[ -n "$line" ] || continue
		SOAK_SAMPLES+=("t=$t ${line%%/*} ${line#*/}")
	done < <(printf '%s\n' "$out")
	out=$(lane_sudo stat -c %s "$SOAK_ETCD_DB") ||
		die "cp: reading etcd's database size failed"
	SOAK_SAMPLES+=("t=$t cp etcd_db=$out")
	log "  sample at ${t}s: etcd db $out bytes;" \
		"$(printf '%s\n' "${SOAK_SAMPLES[@]}" | awk -v t="t=$t" '
			$1 == t && $3 ~ /^(worker|gateway|cdc|etcd|agent|tgt)$/ {
				printf "%s/%s %s %s; ", $2, $3, $4, $5 }')"
	SOAK_NEXT_SAMPLE=$((SECONDS + SOAK_SAMPLE_SECS))
}

# soak_tick is the predicate of every wait the run spends on its clock: true
# once SECONDS reaches <until>; until then it samples when a sample is due and
# reads the writers every 30 s, dying on a writer that stopped; their failed
# writes are judged when a generation stops (soak_gen_errs).
SOAK_NEXT_READ=0
soak_tick() { # <until>
	if [ "$SECONDS" -ge "$SOAK_NEXT_SAMPLE" ]; then
		soak_sample
	fi
	if [ "$SECONDS" -ge "$SOAK_NEXT_READ" ]; then
		many_jobs_wrote 0 || die "the writers could not be read"
		SOAK_NEXT_READ=$((SECONDS + 30))
	fi
	[ "$SECONDS" -ge "$1" ]
}

SOAK_MEASURED=0
# The windows of the CPU cut, `<epoch from> <epoch to>` each, from the cut on
# to both pools settled after it is off: the only time the run lets a write
# fail; host1's failed writes in them (its loads count them, by no time)
# go to SOAK_H1_ALLOWED, from a reading at each end of the window.
SOAK_MWIN=()
SOAK_ERRS_MEASURED=0
SOAK_H1_ALLOWED=0

# soak_h1_wfail_sum prints the failed writes host1's loads of the running
# generation count now, summed.
soak_h1_wfail_sum() {
	h1_loads_field wfail "${MANY_H1_LOAD[@]}" |
		awk '$2 != "gone" { s += $2 } END { print s + 0 }'
}

# soak_gen_errs reads the stopped generation's failed writes: host0's from
# its writers' latency logs, and dies on one sent outside every window of
# SOAK_MWIN, while those inside count in SOAK_ERRS_MEASURED; host1's from its
# loads' counts (MANY_H1_END against the counts before this generation),
# and dies when they are more than the CPU cut's windows of the generation
# took (SOAK_H1_ALLOWED).
SOAK_H1_GEN_BASE=0
soak_gen_errs() {
	local out w o p j sent n t0 t1 in tot
	out=$(cases_c fio_jobs "$MANY_DIR" "$(ls_dir host0)" mfio all) || die "host0: reading the writers failed"
	while read -r w o p j; do
		case "$w" in err=*) ;; *) continue ;; esac
		# Sent about j write intervals after the completion before it.
		sent=$((p + ${j:-1} * 1000 / SOAK_IOPS))
		in=0
		for n in "${!SOAK_MWIN[@]}"; do
			read -r t0 t1 <<<"${SOAK_MWIN[$n]}"
			if [ "$sent" -ge "$(many_ms "$t0")" ] && [ "$sent" -le "$(many_ms "$t1")" ]; then
				in=1
			fi
		done
		if [ "$in" = 1 ]; then
			SOAK_ERRS_MEASURED=$((SOAK_ERRS_MEASURED + 1))
		else
			die "host0 job ${w#err=} (pool ${MANY_NAME[${w#err=}]}): the write at $o," \
				"sent about $sent ms, failed outside the" \
				"CPU cut the run measures (e2e_integtest.md, The cases, soak)"
		fi
	done < <(printf '%s\n' "$out")
	tot=$(printf '%s' "$MANY_H1_END" | awk '{ s += $2 } END { print s + 0 }')
	tot=$((tot - SOAK_H1_GEN_BASE))
	SOAK_H1_GEN_BASE=$((SOAK_H1_GEN_BASE + tot))
	[ "$tot" -le "$SOAK_H1_ALLOWED" ] ||
		die "host1: $((tot - SOAK_H1_ALLOWED)) write(s) of its loads failed" \
			"outside the CPU cut the run measures (e2e_integtest.md, The cases, soak)"
	SOAK_ERRS_MEASURED=$((SOAK_ERRS_MEASURED + tot))
	SOAK_H1_ALLOWED=0
}

# soak_wait_clock spends the run's time until SECONDS reaches <until>.
soak_wait_clock() { # <until> <what>
	wait_until "$(($1 - SECONDS + 60))" "$2" soak_tick "$1"
}

# --- the writers, one generation a cycle --------------------------------------
#
# Each cycle starts a new generation of the writers, after the last
# generation stopped and read back: host0's under a fio seed of its own, so
# that a block the last generation saw written must hold its write, which its
# seed tells from an older generation's; host1's under a seed base above
# every seed before it, its journal kept, so its verify replays every
# generation.
soak_writers() { # <cycle>
	local c=$1
	if [ "$c" -gt 0 ]; then
		many_writers_stop
		soak_gen_errs
		many_verify_writes "$c" "$SOAK_RANGE"
	fi
	many_writers_start "$c" "$SOAK_RANGE" "$SOAK_IOPS"
	many_wios_mark
	wait_until "$WAIT_HOST" "every writer job on both hosts to complete a write" \
		many_jobs_wrote 1
}

# soak_reactions prints the worker's `reaction applied` records since
# <epoch>, one `<kind> <sp_id> <epoch>` line each.
soak_reactions() { # <epoch>
	local lines
	lines=$(many_worker_recs '"msg":"reaction applied"') ||
		die "cannot read the reaction records in the worker's log"
	[ -n "$lines" ] || return 0
	printf '%s\n' "$lines" | "$JQ" -R -r "$LOG_EPOCH_JQ"'
		fromjson? // empty | (.time | epoch) as $t | select($t >= '"$1"')
		| "\(.kind) \(.sp_id) \($t)"'
}

# soak_settled is the predicate of the wait after every operation but the
# snapshot and after every fault: both pools list both cntlrs, no err_epoch
# left, and both hosts see each pool optimized through its primary and
# inaccessible through its standby on live controllers. It reads the roles
# again as it goes.
soak_settled() {
	local i
	for i in "${!MANY_NAME[@]}"; do
		soak_in "$i" sp_all_listed || return 1
		# One primary, or the roles cannot be read yet: a failover between
		# its two transactions shows none (sp_read_roles' header).
		[ "$(jq_of "$CTL_OUT" '[.cntlr_list[] | select(.primary)] | length')" = 1 ] ||
			return 1
		SP_JSON=$CTL_OUT
		soak_in "$i" sp_read_roles
		MANY_PRIM[i]=$PRIMARY_CNTLR_ID
		MANY_PRIM_CN[i]=$PRIMARY_CN
		MANY_PRIM_ADDR[i]=$PRIMARY_TRADDR
		MANY_STBY[i]=$STANDBY_CNTLR_ID
		MANY_STBY_CN[i]=$STANDBY_CN
		MANY_STBY_ADDR[i]=$STANDBY_TRADDR
	done
	many_paths_ok 0 || return 1
	many_paths_ok 1
}

soak_wait_settled() { # <what>
	MANY_PATHS_LAST=""
	LISTED_LAST=""
	wait_until "$WAIT_BUILD" "$1" soak_settled
}

# --- the cycle's operations ---------------------------------------------------
#
# Each but the snapshot must end with both pools settled (soak_settled), and
# none may make the worker react: every one is the operator's own act
# (soak_ops).
soak_grow() { # <cycle>
	local k=$(($1 % SOAK_WIDE_SLICES)) id
	# `--slice` takes the slice's id, sp_conf.slice_id_list's k-th, not its
	# index.
	soak_in 1 sp_refresh
	id=$(jq_of "$SP_JSON" ".sp_conf.slice_id_list[$k]")
	case "$id" in
	'' | *[!0-9]*) die "$SOAK_WIDE's slice $k has slice_id '$id'" ;;
	esac
	soak_in 1 ctl_ok sp grow-slice --slice "$id" --ext "$INIT_EXT_CNT"
	SIDES_LEFT=-1
	soak_in 1 wait_until "$WAIT_PROVISION" \
		"the grown group's side of $SOAK_WIDE slice $k to be provisioned" \
		sp_sides_provisioned
	SP_JSON=$CTL_OUT
	soak_in 1 sp_read_roles
	STACK_ROWS_LAST=""
	soak_in 1 wait_until "$WAIT_PROVISION" \
		"the primary cntlr $PRIMARY_CNTLR_ID of $SOAK_WIDE to carry every group of its record" \
		typed_stack_ready "$PRIMARY_CNTLR_ID"
	log "  grew $SOAK_WIDE slice $k by a data group"
}

soak_snapshot_op() { # <cycle>
	local name="sn$1"
	many_in 0 ctl_ok td create --name "$name" --ori "$SOAK_TD" --size 0
	many_in 0 wait_until "$WAIT_PROVISION" "the snapshot $name to report created" \
		td_created "$name"
	many_in 0 ctl_ok td delete --name "$name"
	many_in 0 wait_until "$WAIT_PROVISION" "the snapshot $name to be gone" \
		soak_td_gone "$name"
}

soak_td_gone() { # <td name>
	ctl_try td list || return 1
	[ "$(jq_of "$CTL_OUT" ".name_to_td | has(\"$1\")")" = false ]
}

# soak_migr_whole is the predicate of the wait on a migration's copy: the
# primary's mirror holds the new leg healthy and the old leg has left it
# (MIGR_STATE_WHOLE).
SOAK_MIGR_LAST=""
soak_migr_whole() { # <name>
	local st
	ctl_try migr get --name "$1" || return 1
	st=$(jq_of "$CTL_OUT" '.migr.state')
	if [ "$st" != "$SOAK_MIGR_LAST" ]; then
		SOAK_MIGR_LAST=$st
		log "  migration $1: $st"
	fi
	[ "$st" = MIGR_STATE_WHOLE ]
}

# soak_migration moves the side of one leg of setup's pool's data group, the
# legs in turn, to a disk node the allocator picks: the primary's mirror
# replaces the old leg by the new one and copies it, and the migration ends
# once the copy is whole (architecture.md, Migrations).
soak_migration() { # <cycle>
	local name="mg$1" leg=$(($1 % LEGS)) side dst
	many_in 0 sp_refresh
	side=$(jq_of "$SP_JSON" ".slice_list[0].data_grp_list[0].leg_list[$leg].side_list[0].side_id")
	case "$side" in
	'' | *[!0-9]*) die "setup's pool's data leg $leg has side_id '$side'" ;;
	esac
	many_in 0 ctl_ok migr create --name "$name" --src-side "$side"
	many_in 0 ctl_ok migr get --name "$name"
	dst=$(jq_of "$CTL_OUT" '.migr.dst_side_id')
	SOAK_MIGR_LAST=""
	many_in 0 wait_until "$WAIT_PROVISION" \
		"migration $name's copy onto side $dst to be whole" \
		soak_migr_whole "$name"
	many_in 0 ctl_migr_finish "$name" ||
		die "migr finish --name $name failed: ${CTL_ERR:-dnvctl exit code $CTL_RC}"
	many_in 0 sp_refresh
	assert_field "$SP_JSON" \
		".slice_list[0].data_grp_list[0].leg_list | map(.side_list[0].side_id) | index(\"$dst\") != null" \
		true "the migration's destination side $dst is a leg's side of the group"
	assert_field "$SP_JSON" \
		".slice_list[0].data_grp_list[0].leg_list | map(.side_list[0].side_id) | index(\"$side\") == null" \
		true "and the moved side $side is no leg's side any more"
	many_in 0 sp_read_roles
	STACK_ROWS_LAST=""
	many_in 0 wait_until "$WAIT_PROVISION" \
		"the primary cntlr $PRIMARY_CNTLR_ID of ${MANY_NAME[0]} to carry the moved leg" \
		typed_stack_ready "$PRIMARY_CNTLR_ID"
	log "  migrated side $side of data leg $leg to side $dst"
}

# soak_disable disables setup's pool's standby and enables it again. A
# disable takes the cntlr out of the discovery records at once
# (architecture.md, Cntlrs, UpdateCntlrEnabled), while its node keeps the
# standby shape, the pool's subsystem exported and its namespaces
# inaccessible, so the hosts keep their paths to it. Enabled again, it is
# listed again, and host0's connect through the cdc finds both of the
# pool's paths held.
soak_disable() {
	local s=${MANY_STBY[0]}
	many_in 0 ctl_ok cntlr set-enabled --id "$s" --enabled=false
	CNTLR_FIELD_LAST=""
	many_in 0 wait_until "$WAIT_PROVISION" "cntlr $s to read disabled" \
		cntlr_field_is "$s" disabled true
	many_in 0 ctl_ok cntlr set-enabled --id "$s"
	CNTLR_FIELD_LAST=""
	many_in 0 wait_until "$WAIT_PROVISION" "cntlr $s to read enabled" \
		cntlr_field_is "$s" disabled false
	many_in 0 wait_all_listed "$WAIT_BUILD" \
		"both cntlrs of ${MANY_NAME[0]} to be listed again"
	many_in 0 wait_ns_exported_all "${MANY_SS[0]}" "${MANY_SSID[0]}" "${MANY_NSID[0]}"
	DISC_LAST=""
	wait_until "$WAIT_HOST" "the cdc to serve host0 both pools' records" \
		many_disc_cnt 0
	host_connect_all 0 "${MANY_SS[0]}"
	log "  disabled and enabled cntlr $s"
}

# soak_h1_vol_is is the predicate of the waits on host1's bdev of the
# namespace the cycle exports: <present|absent>.
soak_h1_vol_is() { # <present|absent>
	local b
	b=$(h1_bdev_of "$SOAK_VOL_UUID") || return 1
	if [ "$1" = present ]; then [ -n "$b" ]; else [ -z "$b" ]; fi
}

# soak_volume exports a new thin device of setup's pool to both hosts as its
# namespace 3 and deletes it again; the namespace's NGUID is its uuid's 16
# bytes, as soak_pools gives its namespaces, so that host1 finds its bdev by
# the uuid.
soak_volume() { # <cycle>
	local name="vo$1" id
	many_in 0 ctl_ok td create --name "$name" --size "$((4 * TD_UNIT))"
	many_in 0 wait_until "$WAIT_PROVISION" "$name to report created" td_created "$name"
	many_in 0 ctl_ok ns create --nqn "${MANY_SS[0]}" --idx 3 --td "$name" \
		--uuid "$SOAK_VOL_UUID" --nguid "${SOAK_VOL_UUID//-/}"
	id=$(jq_of "$CTL_OUT" '.ns_id')
	many_in 0 sp_refresh
	many_in 0 sp_read_roles
	many_in 0 wait_ns_exported_all "${MANY_SS[0]}" "${MANY_SSID[0]}" "$id"
	wait_dev 0 "$SOAK_VOL_UUID"
	wait_until "$WAIT_HOST" "host1 to hold a bdev of the namespace $SOAK_VOL_UUID" \
		soak_h1_vol_is present
	many_in 0 ctl_ok ns delete --nqn "${MANY_SS[0]}" --idx 3
	wait_dev_gone 0 "$SOAK_VOL_UUID"
	wait_until "$WAIT_HOST" "host1 to lose its bdev of the namespace $SOAK_VOL_UUID" \
		soak_h1_vol_is absent
	many_in 0 ctl_ok td delete --name "$name"
	many_in 0 wait_until "$WAIT_PROVISION" "$name to be gone" soak_td_gone "$name"
}

# soak_ops runs cycle <c>'s operations and holds them to no reaction at all.
soak_ops() { # <cycle>
	local c=$1 t0 recs
	t0=$(ls_now)
	soak_grow "$c"
	soak_wait_settled "both pools settled after the grow"
	soak_snapshot_op "$c"
	if [ "$LEGS" -ge 2 ]; then
		soak_migration "$c"
		soak_wait_settled "both pools settled after the migration"
	fi
	soak_disable
	soak_wait_settled "both pools settled after the standby's disable and enable"
	soak_volume "$c"
	soak_wait_settled "both pools settled after the namespace's create and delete"
	recs=$(soak_reactions "$t0")
	[ -z "$recs" ] ||
		die "cycle $c: the worker reacted during the operator's operations, which" \
			"make no fault: $recs"
	log "  cycle $c: grow, snapshot, migration, disable and enable, namespace:" \
		"no reaction"
}

# --- the slow faults ----------------------------------------------------------
#
# soak_fault puts cycle <c>'s fault on, holds it SOAK_FAULT_SECS while the
# run's clock runs (soak_tick), takes it off, waits for both pools to settle
# and holds the worker's records of the window to the fault's stated
# outcome (e2e_integtest.md, The cases, soak). The agent's faults go on the
# controller node of setup's pool's primary, the throttle on the disk node of
# its data group's first leg, the loss on every disk node's listeners (a leg
# connection carries no controller node's address on the lane: the suite's
# rules can tell the legs from each other only by the disk node's port).
# The CPU cut's outcome is measured, not bounded.

# soak_duty_on <v> <stop ms> <period ms>: the stop/continue cycle of cn<v>'s
# agent, a process of that node (the helper's duty).
soak_duty_on() { # <v> <stop ms> <period ms>
	local role=cn$1
	ls_start "$role" duty -- bash "$CASES_C_HELPER" duty "$(ls_dir "$role")" agent "$2" "$3" \
		>/dev/null || die "$role: the agent's stop/continue cycle did not start"
	echo "slowed: agent of $role stopped $2 ms of every $3 ms"
}

# soak_duty_off <v>: the cycle ended, the agent continued.
soak_duty_off() { # <v>
	local role=cn$1
	ls_stop "$role" duty TERM 15 || die "$role: the agent's stop/continue cycle did not end"
	ls_signal "$role" agent CONT || die "$role: continuing its agent failed"
}

soak_fault() { # <cycle> <kind>
	local c=$1 kind=$2 v out t_on recs want i addr svc dv rest a0 a1 n
	soak_wait_settled "both pools settled before the $kind fault"
	v=${MANY_PRIM_CN[0]}
	want=""
	for i in "${!MANY_NAME[@]}"; do
		[ "${MANY_PRIM_CN[$i]}" != "$v" ] || want="$want ${MANY_SPID[$i]}"
	done
	SOAK_MEASURED=0
	case "$kind" in
	delay_low)
		out=$(soak_duty_on "$v" "$SOAK_DELAY_LOW_MS" "$SOAK_DELAY_LOW_PERIOD_MS")
		;;
	delay_high)
		out=$(soak_duty_on "$v" "$SOAK_DELAY_HIGH_MS" "$SOAK_DELAY_HIGH_PERIOD_MS")
		;;
	cpu)
		SOAK_MEASURED=1
		a0=$(soak_h1_wfail_sum)
		out=$(soak_duty_on "$v" "$SOAK_CPU_STOP_MS" "$SOAK_CPU_PERIOD_MS")
		;;
	loss)
		for dv in "${!DN[@]}"; do
			ls_nft_rule "soak-loss" ip daddr "${DN_IP[$dv]}" tcp dport \
				"$DN_TRSVCID_BASE-$((DN_TRSVCID_BASE + DNS_PER_VM - 1))" \
				numgen random mod 100 lt "$SOAK_LOSS_PCT" drop ||
				die "dn$dv: the loss rule did not go in"
		done
		out="slowed: $SOAK_LOSS_PCT% of the packets to every disk node's listener dropped"
		;;
	throttle)
		many_in 0 sp_refresh
		addr=$(jq_of "$SP_JSON" '.slice_list[0].data_grp_list[0].leg_list[0].side_list[0].nvme_tr_conf.tr_addr')
		svc=$(jq_of "$SP_JSON" '.slice_list[0].data_grp_list[0].leg_list[0].side_list[0].nvme_tr_conf.tr_svc_id')
		# shellcheck disable=SC2086 # the rate is three words of nft
		ls_nft_rule "soak-throttle" ip saddr "$addr" tcp sport "$svc" \
			limit rate over $SOAK_THROTTLE_RATE drop ||
			die "the throttle of $addr:$svc did not go in"
		out="throttled: what $addr:$svc sends, over $SOAK_THROTTLE_RATE dropped"
		;;
	*) die "soak_fault: no fault '$kind'" ;;
	esac
	t_on=$(ls_now)
	log "  cycle $c: the $kind fault on ($out), setup's pool's primary on cn$v"
	soak_wait_clock $((SECONDS + SOAK_FAULT_SECS)) "the $kind fault's ${SOAK_FAULT_SECS}s"
	case "$kind" in
	delay_low | delay_high | cpu)
		soak_duty_off "$v"
		;;
	loss) ls_nft_undo "soak-loss" || die "taking the loss off failed" ;;
	throttle) ls_nft_undo "soak-throttle" || die "taking the throttle off failed" ;;
	esac
	soak_wait_settled "both pools settled after the $kind fault"
	if [ "$SOAK_MEASURED" -eq 1 ]; then
		SOAK_MWIN+=("$t_on $(ls_now)")
		a1=$(soak_h1_wfail_sum)
		SOAK_H1_ALLOWED=$((SOAK_H1_ALLOWED + a1 - a0))
	fi
	SOAK_MEASURED=0
	recs=$(soak_reactions "$t_on")
	SOAK_FAULT_LOG+=("cycle=$c fault=$kind cn=$v reactions=[$(printf '%s\n' "$recs" | awk 'NF { printf "%s:%s+%.1fs ", $1, $2, $3 - t0 }' t0="$t_on")]")
	case "$kind" in
	delay_high)
		# One failover of each pool whose primary the slowed node held, and
		# no other reaction.
		rest=$(soak_judge_failovers "$want" "$recs")
		[ -z "$rest" ] ||
			die "cycle $c: the agent's answers held back beyond the round timeout" \
				"on cn$v want one failover of each pool whose primary it held" \
				"($want), got: $rest"
		n=$(printf '%s\n' "$recs" | awk '$1 == "failover" { if (!f || $3 < f) f = $3 } END { print f + 0 }')
		[ "$n" = 0 ] || log "  $(ls_pause "the first failover after the agent's answers were held back" "$t_on" "$n")"
		;;
	cpu)
		log "  cycle $c: under the CPU cut the worker reacted:" \
			"${recs:-not at all}"
		;;
	*)
		[ -z "$recs" ] ||
			die "cycle $c: the $kind fault wants no reaction, got: $recs"
		;;
	esac
	log "  cycle $c: the $kind fault off; ${SOAK_FAULT_LOG[-1]}"
}

# soak_judge_failovers prints how the reaction records <recs> (soak_reactions)
# differ from one failover of each pool of <want>, its sp ids, and no other
# reaction; the ids compare as strings, as in many_cut_rows.
soak_judge_failovers() { # <want> <recs>
	printf '%s\n' "$2" | awk -v want="$1" '
		BEGIN { n = split(want, w, " "); for (j = 1; j <= n; j++) need[w[j]] = 0 }
		NF {
			if ($1 == "failover" && (($2 "") in need)) need[$2 ""]++
			else printf "unexpected %s of %s; ", $1, $2
		}
		END { for (k in need) if (need[k] != 1) printf "%d failover(s) of %s; ", need[k], k }'
}

# --- step 4: the run -----------------------------------------------------------
soak_run() {
	stage 04 "the run: $SOAK_HOURS hours of cycles, a fault in each, the writers and the sampler throughout"
	local c=0 t_cycle
	SOAK_T_START=$SECONDS
	SOAK_NEXT_READ=0
	SOAK_H1_GEN_BASE=0
	soak_sample
	while [ "$c" -lt "$SOAK_CYCLE_CNT" ]; do
		t_cycle=$SECONDS
		log ""
		log "--- soak cycle $c at $((SECONDS - SOAK_T_START))s of $SOAK_SECS:" \
			"the ${SOAK_FAULTS[$((c % ${#SOAK_FAULTS[@]}))]} fault"
		soak_writers "$c"
		soak_ops "$c"
		soak_fault "$c" "${SOAK_FAULTS[$((c % ${#SOAK_FAULTS[@]}))]}"
		soak_wait_clock $((t_cycle + SOAK_CYCLE_SECS)) "the end of cycle $c"
		c=$((c + 1))
	done
	SOAK_CYCLES=$c
	soak_sample
}

# --- step 5: the verdict --------------------------------------------------------
soak_verdict() {
	stage 05 "the last writers read back; the sampler's bound; what each fault did"
	local bad row
	many_writers_stop
	soak_faults_ran
	soak_gen_errs
	many_verify_writes "$SOAK_CYCLES" "$SOAK_RANGE"
	log "  failed writes under the CPU cut: $SOAK_ERRS_MEASURED"
	for row in "${SOAK_FAULT_LOG[@]}"; do
		log "  $row"
	done
	bad=$(soak_bounds)
	[ -z "$bad" ] || die "the sampler's bound (e2e_integtest.md, The cases, soak): $bad"
	log "  $SOAK_CYCLES cycles in $((SECONDS - SOAK_T_START))s, every fault as stated," \
		"every generation read back, the sampler within its bound"
}

# soak_faults_ran dies unless every fault of SOAK_FAULTS has a row in
# SOAK_FAULT_LOG, the rows soak_fault writes once a fault's window is judged:
# the run is a whole number of cycles, at least one per fault, so each comes.
soak_faults_ran() {
	local k rows missing=""
	rows=$(printf '%s\n' "${SOAK_FAULT_LOG[@]}")
	for k in "${SOAK_FAULTS[@]}"; do
		[ "$(grep -c -F " fault=$k " <<<"$rows")" -gt 0 ] || missing="$missing $k"
	done
	[ -z "$missing" ] ||
		die "faults that never came in the run's $SOAK_CYCLES cycle(s):$missing" \
			"(e2e_integtest.md, The cases, soak: every fault comes at least once)"
}

# soak_bounds logs, per program, its first sample, its sample at the end of
# the first hour or of the first sixth of a run shorter than six hours, and
# its last, and prints each bound the samples break: a program whose pid
# file named no live process at a sample (proc_sample's `gone`), memory or
# open files grown by more than SOAK_GROW_PCT percent and the slack from
# that sample to the last, or etcd's database file over SOAK_ETCD_CEIL at
# any sample.
soak_bounds() {
	local bt=$((SOAK_SECS / 6))
	[ "$bt" -le 3600 ] || bt=3600
	printf '%s\n' "${SOAK_SAMPLES[@]}" | awk -v bt="$bt" -v pct="$SOAK_GROW_PCT" \
		-v rs="$SOAK_RSS_SLACK_KIB" -v fs="$SOAK_FD_SLACK" -v ceil="$SOAK_ETCD_CEIL" '
		function v(f) { sub(/^[a-z_]+=/, "", f); return f + 0 }
		{
			t = substr($1, 3) + 0
			if ($3 ~ /^etcd_db=/) { db = v($3); if (db > maxdb) maxdb = db; lastdb = db; next }
			k = $2 "/" $3
			if ($4 == "gone") { gone[k] = 1; next }
			if (!(k in first)) { first[k] = $4 " " $5 " " $6 }
			if (!(k in base) && t >= bt) { base[k] = 1; br[k] = v($4); bf[k] = v($5) }
			lr[k] = v($4); lf[k] = v($5); last[k] = $4 " " $5 " " $6
		}
		END {
			for (k in first) {
				printf "  sample %s: first %s; at %ds %s; last %s\n", k, first[k], bt,
					(k in base) ? sprintf("rss_kib=%d fds=%d", br[k], bf[k]) : "-", last[k] > "/dev/stderr"
				if (!(k in base)) continue
				if (lr[k] > br[k] * (100 + pct) / 100 + rs) printf "%s memory %d KiB from %d KiB; ", k, lr[k], br[k]
				if (lf[k] > bf[k] * (100 + pct) / 100 + fs) printf "%s open files %d from %d; ", k, lf[k], bf[k]
			}
			for (k in gone) printf "%s went away; ", k
			printf "  etcd database file: largest %d bytes, last %d (ceiling %d)\n", maxdb, lastdb, ceil > "/dev/stderr"
			if (maxdb > ceil) printf "etcd database file %d bytes over %d; ", maxdb, ceil
		}'
}

case_soak() {
	CASE=soak
	soak_snapshot
	soak_pools
	many_connect
	soak_run
	soak_verdict
	many_teardown
	case_finish
}

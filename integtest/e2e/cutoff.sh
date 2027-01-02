#!/usr/bin/env bash
#
# cutoff.sh — the end-to-end suite's cutoff case, of a primary cut off from
# the control plane (e2e_integtest.md): its state, its steps and the functions
# only this case calls. Sourced, never run, by integtest/e2e_test.sh, after
# lib.sh, setup.sh, smoke.sh, ops.sh, copy.sh and react.sh; the rules of the
# suite, its constants and its state are in that driver's header, which also
# lists the parts and what each holds. It uses the lane forms react.sh
# defines (the rc_ functions: roles, the agents' RPC logs, the typed volume
# rows, the DN fence and the mirrors' lease read from each dnv_tgt), and
# react's writer to new clusters with an fsync for each write (the
# react_fsync_ functions), which stage 11 runs at a rate of its own.

# ---------------------------------------------------------------------------
# The nodes (e2e_integtest.md, Topology and parameters)
# (the rest of this section is in integtest/e2e/setup.sh)
# ---------------------------------------------------------------------------

# cn_sig sends STOP or CONT to the cn agent of a controller node, the process
# `agent` of its lane role (ls_signal: by its pid file and start time), and
# prints the `state=<letter>` /proc then shows for it, `state=gone` when it
# no longer runs: what the cutoff case needs, an agent that stops answering
# while the node's dnv_tgt, which it does not stop, goes on serving.
cn_sig() { # <v> <STOP|CONT>
	local role
	role=$(rc_cn_role "$1")
	ls_signal "$role" agent "$2" || return 1
	printf 'state=%s\n' "$(rc_proc_state "$role" agent)"
}

# ---------------------------------------------------------------------------
# Predicates
# (the rest of this section is in integtest/e2e/lib.sh)
# ---------------------------------------------------------------------------

# worker_last_failover prints the cntlr ids of the LAST failover record of the
# worker's log, the one worker_failover_cnt counts in, as "<old_cntlr_id>
# <new_cntlr_id>", or nothing when there is none.
# The record is slog JSON with the ids as bare numbers, parsed on the driver;
# `fromjson?` drops a line torn by a write still in progress.
worker_last_failover() {
	local line
	line=$(ssh_cp "grep '\"msg\":\"reaction applied\".*\"kind\":\"failover\"' \
		$(worker_log) | tail -n 1") ||
		die "cannot read the failover records in $(worker_log) on $CP_IP"
	[ -n "$line" ] || return 0
	printf '%s\n' "$line" | "$JQ" -R -r \
		'fromjson? // empty | "\(.old_cntlr_id) \(.new_cntlr_id)"'
}

# ---------------------------------------------------------------------------
# Case: cutoff — a primary cut off from the control plane, as a host that
# follows the discovery log sees it (e2e_integtest.md, The cases, cutoff)
# ---------------------------------------------------------------------------
#
# The case stops the primary's cn agent with SIGSTOP and keeps it stopped until
# the failover has been watched to its end. A stopped agent answers no health
# round, but the node's dnv_tgt, a process of its own, goes on serving: its
# gates keep host0's writes flowing into the stores and mirrors, and the
# mirrors keep writing every leg. That is a CN cut off from the control plane
# and not from its hosts and disks — the shape the worker's demotion hold
# exists for — and, unlike the react case's kill, host0 is NOT disconnected by
# hand first: what takes its path away is the cdc and nvme-stas, which is the
# subject.
#
# WHAT IT PROVES, in the order a host meets it:
#
#  * The failover lands after the stop. The cutoff set's primary threshold is
#    two check rounds, and AR5 fires only once this worker has itself judged
#    the primary unhealthy on two of its rounds in a row (dnv-worker.md AR10).
#    The time is measured and logged, never a gate (an "eventually" bound).
#  * The failover's own transaction takes the old primary out of the discovery
#    records: it is then a standby whose err_epoch is set, which the listing
#    rule does not list (architecture.md [D18]). Read through host1, the SPDK
#    host process, by its own discovery of the cdc (bdev_nvme_start_discovery),
#    started for the reading and stopped after it, so that it never holds a
#    controller of the pool while another stage needs host1's paths.
#  * host0's stacd drops its path to the old primary, while the fan-out holds
#    the sides for the demotion the stopped agent never acknowledges
#    (dnv-worker.md RW22). The worker's `sp demotion unsynced` record naming
#    that cntlr is the proof that the hold ran its whole wait.
#  * The fence round is the disk nodes' confirmations (dnv-worker.md RW24):
#    every leg subsystem of the pool, on every disk node's dnv_tgt, admits the
#    new primary's host NQN of the new term and no other host, so the stopped
#    agent's dnv_tgt reaches no leg; within a lease of that, every mirror of
#    the pool on the old primary's dnv_tgt stops serving (frozen, or its lease
#    no longer held), read from that dnv_tgt.
#  * Not one write fails. Writes go on finishing between the stop and the
#    failover, as the stopped agent's dnv_tgt serves on until the fence and the
#    lease; that growth is asserted, or a loop stalled before the cut would
#    pass every zero-failure check with nothing measured. host0's path to the
#    standby stays live, inaccessible until the new primary serves, so the head
#    queues IO rather than failing it. The loop's records and the kernel log
#    after a marker are the two witnesses; the longest write is the pause
#    host0 saw (pause_s).
#  * The writes run again once the new primary has built its stack and its
#    namespaces turn optimized on host0.
#  * After SIGCONT the old primary tears its stack down as a deposed primary
#    (freeze, abandon unloads, deletes: it writes nothing to a leg and sets no
#    listener optimized, read from its own RPC log) and holds the standby
#    shape; its err_epoch clears (dnv-worker.md HL2), its address returns to
#    the records, and host0's stacd reconnects it as an inaccessible path. The
#    worker applied one failover in all.
#  * With the loop still writing, etcd alone is stopped until the worker has
#    fenced itself, and started again on its data (architecture.md, Running
#    without the control plane): a read is refused meanwhile, the loop writes
#    on and the cdc serves what it held; the worker rejoins under the seed its
#    fence minted, the stored state reads as it did, host0 keeps its
#    controllers, no write fails, and a new thin device becomes created before
#    the case deletes it.
#  * The second cut (stage 10): host1 holds one path, to the primary, and a
#    write of its own is in flight when the fence falls; it neither completes
#    nor fails while the old primary is deposed, and completes, with its data,
#    once host1 has a path to the new primary (a host with a single path to a
#    deposed primary waits until it has a path to the new primary).
#  * The cut from the disk nodes (stage 11, on a pool of at most
#    REACT_SLICE_CAP slices; a wider run logs that it leaves the stage out):
#    the primary's controller node is cut from the NVMe/TCP listener of every
#    disk node, both ways, at one instant, while the worker reaches every
#    agent, the hosts reach both controller nodes and the standby reaches the
#    disk nodes. Its leg controllers carry its own address as their source,
#    which is what the rules match, and the rules count what they drop. The
#    worker applies one failover, to the standby: every leg subsystem admits
#    the new primary's host NQN of the new term alone, the old primary's
#    mirrors stop serving, and the new primary builds its stack and serves
#    the term, its legs attached from its own address with the pool's leg
#    deadline as their Connect bound, all while the cut stands. host0's
#    writer to new clusters, each write followed by an fsync, fails no write:
#    every write whose fsync completed and every write in flight at the cut
#    reads back, writes begun after the cut complete, and the kernel log
#    holds no failed IO. With the cut off, the old primary has torn down as a
#    deposed primary (no orderly stop of a mirror, every unload abandoning,
#    no listener set optimized), holds the standby shape and its err_epoch
#    clears. The pauses are logged, never judged.
#  * The election by reach (stage 12, on a pool of at most REACT_SLICE_CAP
#    slices): a third cntlr, T, joins on the idle controller node; the
#    standby with the smaller id, S, is cut from one disk node machine. S's
#    check reads list that machine's legs unreached while its err_epoch stays
#    zero, the status read lists S with a row of kind STATUS_KIND_STANDBY,
#    and the worker logs that it passes S over. The primary's node is killed:
#    the worker applies one failover, to T, which builds its stack and serves
#    its term. With the cut off S's list empties and its row goes; the old
#    primary's node returns as a standby; T hands its role over and is
#    deleted, so the pool ends on its two cntlrs.
#
# THE HOST-SIDE EXCEPTIONS. host0 runs nvme-stas, inside this case alone,
# where E2E10 wants it not running or starting: stafd and stacd as processes
# of host0's role under host0's identity (its host NQN and host id, from a
# sys.conf of the role's own), on the cdc suite's settings against this run's
# cdc, nvme-cli's autoconnector still masked (rule 6), the lane's own stas
# files and units untouched (setup.sh, stas_start). host0's
# suite-made paths are dropped before stas starts, so stacd is the only
# connector, and stacd's paths are dropped and the suite's own made again
# before the ending, so case_teardown finds host0 as setup leaves it. The
# write loop writes outside the driver-side watchdog, as its writes are meant
# to queue through the stall, so it runs detached and reports through files
# (rule 5, E2E7).
#
# FROM THE STOP TO THE RESUME the driver issues no host0 device IO, not even a
# cache drop, whose `sync` would wait on the stalled head (rule 5); everything
# it reads there is sysfs, the loop's files and the kernel log. Stage 11 keeps
# the same rule from its cut to the new primary's namespaces turning
# optimized on host0: its writer runs detached, and its read-back and the
# digest read come after.

# --- the objects this case creates ------------------------------------------
#
# w0 is the scratch thin device under the loop's namespace, a bare jq
# identifier like every td name here (t0/s0/t1/c0/a0 are the other cases').
# Its namespace is ns idx 2 of $SS0, with $UUID2, as copy's and react's are;
# its id gets a global of its own, as REACT_NS2_ID does: the waits on the
# namespace and the delete's reply name it by id.
# Stage 11 makes react's fsync writer's volume, TD_FSYNC under ns idx
# FSYNC_IDX of $SS0 with $UUID_FSYNC (react_fsync_volume), and deletes both.
TD_CUT=w0
CUT_TD_ID=""
CUT_TD_SIZE=""
CUT_NS2_ID=""

# The loop's range: CUT_RANGE_MIB MiB at offset 0 of ns 2, pre-filled with
# CUT_PAT, whose digest is CUT_PAT_SHA, and rewritten 4 KiB slot by slot.
CUT_RANGE_MIB=1
CUT_SLOTS=$((CUT_RANGE_MIB * 256))
CUT_PAT=""
CUT_PAT_SHA=""

# Writes the loop must finish before the cut, and again after the resume,
# before either counts as running.
CUT_WARMUP=20

# The driver's own polling slack: each poll is an ssh plus wait_until's half
# second.
CUT_SLACK=15

# The outage stage's two waits on the worker (architecture.md, Running
# without the control plane). With etcd stopped every heartbeat put waits out
# its whole etcd budget. The self-fence comes from the end of such a put
# (dnv-worker.md VW8 (a)), or from the worker's own observer (VW8 (d)),
# whichever is first: its own key goes dead one dead threshold, two vote
# intervals, after the last echo, which is at most one interval old at the
# stop, and the commit of that one leave grace later takes the fence exit;
# the wait is sized for the second. The rejoin waits for the etcd client's own reconnect once etcd listens
# again, which the client's connect backoff can hold back for several seconds
# (WAIT_SHORT), then one grace window from the new seed's first put (VW7).
# CUT_SLACK covers the driver's polling in both.
CUT_FENCE_WAIT=$((3 * VOTE_INTERVAL + VOTE_LEAVE_GRACE + CUT_SLACK))
CUT_REJOIN_WAIT=$((WAIT_SHORT + VOTE_GRACE + CUT_SLACK))

# The loop's self-stop, in seconds: the bounds of every wait from its start in
# stage 03 to its stop in stage 08, summed, and one WAIT_BUILD more for the
# time the polls and the readings between the waits take themselves. The sum
# is the new primary's build and the old primary's teardown (WAIT_BUILD each);
# the listed checks before the cut and before the outage, the new primary's
# volume and level rows, the old primary's err_epoch, the outage's still
# reading and its thin device's created flip, the fence's confirmations
# (WAIT_PROVISION each); the failover (WAIT_REACT); its record, etcd's exit,
# etcd listening again and the old primary's lease (WAIT_SHORT each); the
# read refused while etcd is down (CTL_TIMEOUT_DEFAULT); the self-fence
# (CUT_FENCE_WAIT); the rejoin and the gateway's answer (CUT_REJOIN_WAIT
# each); and twenty-one host waits (WAIT_HOST: thirteen polls, seven ANA
# waits, one read-back). So it outlives a passing run however slow its waits,
# and still ends a failed one. A wait added between those two stages adds its
# bound here.
CUT_LOOP_MAX=$((2 * WAIT_BUILD + 8 * WAIT_PROVISION + WAIT_REACT +
	4 * WAIT_SHORT + CTL_TIMEOUT_DEFAULT + CUT_FENCE_WAIT +
	2 * CUT_REJOIN_WAIT + 21 * WAIT_HOST + WAIT_BUILD))

# o0 is the thin device the outage stage creates once etcd is back, the
# worker's created flip being the proof that it drives the pool again, and
# deletes at once; CUT_OUT_TD_ID is its id.
TD_OUTAGE=o0
CUT_OUT_TD_ID=""

# The lane process etcd runs as (the cp role's `etcd`, which setup starts):
# the outage stage signals it by its pid file and starts it again with its
# last request, on its data.
CUT_ETCD_PROC=etcd

# The outage stage's readings of the stored state (cut_reading): the last
# one taken, the one before it, and the one the stage compares against.
CUT_READ=""
CUT_READ_LAST=""
CUT_READ_BEFORE=""

# The kernel-log marker the loop's witness counts from, minted per run.
CUT_KMSG_TAG=""

# The lane's own stas files as stage 02 found them (stas_conf_sum).
CUT_STAS_SUM=""

# host1's discovery of the cdc, the name of its bdev_nvme discovery service
# while one of the stages reads host1's view (cut_h1_view).
CUT_H1_DISC=cutdisc

# --- the single-path writer (stage 10) --------------------------------------
#
# f0 is the thin device host1's writer writes, a bare jq identifier as the
# others are; its namespace is ns idx 1 of FENCE_SS with $FENCE_UUID, a
# fixed v4 uuid no other case's namespace carries. host1's controller of it is
# FENCE_CTRLR, one path to the primary, then a second path, under the same
# name (multipath), to the new primary.
TD_FENCE=f0
FENCE_TD_ID=""
FENCE_NS3_ID=""
# The writer's subsystem of its own, which admits host1 alone: a path of
# host1 to $SS0 (setup's) on the same listener would make the duplicate-host
# policy (restrict_per_listener) refuse a second controller of host1 there,
# and a second controller of one namespace would carry a bdev UUID alias
# host1 already holds.
FENCE_SS="$NQN_IT:fence"
FENCE_SS_ID=""
FENCE_UUID=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c04
FENCE_CTRLR=fence
FENCE_BDEV=""
# The bdev_nvme options of host1's paths: a lost connection is retried for
# ever, once a second; the host process's start-up config gives it
# bdev_retry_count 3.
FENCE_PATH_OPTS='{"ctrlr_loss_timeout_sec":-1,"reconnect_delay_sec":1}'

# The writer: one 4 KiB write in flight at a time (dnvtest_io, async, polled),
# block after block from LBA 0, FENCE_IOPS a second, block k with the seed
# FENCE_SEED_BASE + k. FENCE_WARMUP writes must finish before the stop. A
# write still in flight FENCE_PENDING_S seconds after it was sent is the one
# the fence fell on; the writer sends no other. The volume holds
# FENCE_RANGE_MIB MiB, more blocks than the writer can send in its bound.
FENCE_RANGE_MIB=16
FENCE_IOPS=25
FENCE_WARMUP=16
FENCE_PENDING_S=3
FENCE_SEED_BASE=1000
# The block of the write the fence fell on, its seed, its dnvtest IO id, and
# the lane-clock instant it was sent; the result of the last poll of it.
FENCE_K=0
FENCE_SEED=0
FENCE_IO_ID=""
FENCE_T_SENT=""
FENCE_IO_RES=""

# The old primary's id, cn and transport in stage 10, and the new one's.
FENCE_OLD_ID=""
FENCE_OLD_CN=""
FENCE_OLD_TRADDR=""
FENCE_OLD_TRSVCID=""
FENCE_NEW_ID=""
FENCE_NEW_TRADDR=""
FENCE_NEW_TRSVCID=""

# --- the cut from the disk nodes (stage 11) ---------------------------------
#
# The primary the stage cuts from the disk nodes and the standby that must
# take the role, each with its --cn guest and its host-facing address, and
# the new term; read once at the stage's start, as stage 00's are.
DNCUT_OLD_ID=""
DNCUT_OLD_CN=-1
DNCUT_OLD_TRADDR=""
DNCUT_NEW_ID=""
DNCUT_NEW_CN=-1
DNCUT_NEW_TRADDR=""
DNCUT_TERM=""
# The stage's rate of react's fsync writer, a job's writes a second (react's
# FSYNC_IOPS while the stage runs): a job then lasts as many seconds as it
# has writes when nothing stalls it, so every job still writes when the cut
# lands. The writer's volume and t0 stay within what one data group of each
# slice holds, so the pool's auto-grow does not run during the cut.
DNCUT_IOPS=1
# The last reading of the stage's two rules (dncut_hits): the packets each
# dropped, "<from the old primary's address> <to it>".
DNCUT_HITS=""

# The cluster's cntlr_interval, read at stage 00.
CUT_CI=0

# The primary the case stops and the standby AR5 must elect, read once at stage
# 00 and never recomputed: every assertion of the cut is about these two.
CUT_OLD_ID=""
CUT_OLD_TRADDR=""
CUT_OLD_TRSVCID=""
CUT_OLD_CN=-1
CUT_NEW_ID=""
CUT_NEW_TRADDR=""
CUT_NEW_TRSVCID=""
CUT_NEW_CN=-1

# The worker's records before the cut: failovers applied, and demotion holds
# that ended by their timer naming the primary.
CUT_FO_BEFORE=0
CUT_DEMOTE_BEFORE=0

# Driver-clock instants ($SECONDS) of the stop, of the failover seen, of
# host0's path to the old primary seen gone, and of the new primary's
# namespaces seen optimized on host0; and the lane-clock instant of the stop
# (ls_now), from which the pauses are logged.
CUT_T_STOP=0
CUT_T_FO=0
CUT_T_DROP=0
CUT_T_ANA=0
CUT_L_STOP=""

# The new term of the case's first failover (the new primary's
# primary_revision), at which the sides fence the stopped primary.
CUT_TERM=""

# The old primary's agent log line count right before its SIGCONT, after
# which stage 06 reads the calls of its deposed teardown.
CUT_CONT_MARK=0

# The loop's last summary (cut_wloop_read): writes finished and failed, the
# longest single write and how long ago the last one finished, in ms, and
# whether the loop process is there. CUT_WLOOP_OUT is the verb's whole answer,
# failed records included, for a failure message.
CUT_OK=0
CUT_FAIL=0
CUT_MAX_MS=0
CUT_IDLE_MS=0
CUT_RUNNING=""
CUT_WLOOP_OUT=""

# --- predicates and readers -------------------------------------------------

# cntlr_field_is is the polling form, on a fresh `sp get` per poll, whose
# reply stays in $CTL_OUT. It logs the reading when it changes, under the
# discipline of ANA_LAST: a wait_until label is expanded once, at the call.
CNTLR_FIELD_LAST=""

# host_dc_live is true once host <h> holds a LIVE discovery controller to this
# run's cdc: in this case, stafd's persistent one.
host_dc_live() { # <h>
	local out n
	out=$(helper_host "$1" ctrls_of nqn.2014-08.org.nvmexpress.discovery) ||
		return 1
	n=$(printf '%s\n' "$out" | grep -F 'state=live' |
		grep -cF "traddr=$CP_IP,trsvcid=$CDC_PORT" || true)
	[ "${n:-0}" -ge 1 ]
}

# cut_h1_view_start starts host1's discovery of this run's cdc, with host1's
# host NQN: the discovery service reads the cdc's log and attaches a path of
# every record it lists for host1 (the cdc lists a subsystem to the hosts it
# admits, cdc.md DS4), and follows the log's changes. cut_h1_disc_is reads
# what it attached; cut_h1_view_stop stops it, which detaches every path it
# made, and waits until host1 holds no path of $SS0: a path of host1 left on
# a CN's listener would make restrict_per_listener refuse host1's own
# connect of stage 10.
cut_h1_view_start() {
	ls_spdk_discovery host1 "$CUT_H1_DISC" "$CP_IP" "$CDC_PORT" >/dev/null ||
		die "host1: bdev_nvme_start_discovery of the cdc at $CP_IP:$CDC_PORT failed"
}

cut_h1_view_stop() {
	ls_rpc host1 bdev_nvme_stop_discovery "$(ls_json name "$CUT_H1_DISC")" \
		>/dev/null || die "host1: bdev_nvme_stop_discovery $CUT_H1_DISC failed"
	DISC_LAST=""
	wait_until "$WAIT_HOST" "host1's discovery to let go of every path of $SS0" \
		cut_h1_paths_are ""
}

# cut_h1_paths prints host1's paths of subsystem <nqn> ($SS0 by default),
# one "<subnqn>|<traddr>|<trsvcid>" line each, sorted: the shape of DISC_WANT
# (disc_want_of_sp).
cut_h1_paths() { # [<nqn>]
	local out
	out=$(ls_rpc host1 bdev_nvme_get_controllers 2>/dev/null) || return 1
	printf '%s' "$out" | "$JQ" -r --arg n "${1:-$SS0}" \
		'[.[] | .ctrlrs[]? | .trid | select(.subnqn == $n)
		  | "\(.subnqn)|\(.traddr)|\(.trsvcid)"] | unique | .[]' |
		LC_ALL=C sort
}

# cut_h1_paths_are is the polling form: true once host1's paths of
# subsystem <nqn> ($SS0 by default) are <want>, logged when the reading
# changes.
cut_h1_paths_are() { # <want> [<nqn>]
	local got
	got=$(cut_h1_paths "${2:-}") || return 1
	if [ "$got" != "$DISC_LAST" ]; then
		DISC_LAST=$got
		got=${got:-none}
		log "  host1's paths of ${2:-$SS0}: ${got//$'\n'/ }"
		got=$DISC_LAST
	fi
	[ "$got" = "$1" ]
}

# cut_h1_disc_is is host1's view of the cdc: true once the paths host1's
# discovery attached are DISC_WANT's records.
cut_h1_disc_is() {
	cut_h1_paths_are "$DISC_WANT"
}

# cut_h1_kdisc is the true-or-false reading of host1's view when host1
# already holds paths of $SS0 (setup's): its own discovery service would be
# refused a second controller on a listener host1 holds (the duplicate-host
# policy restrict_per_listener), so the view is read instead by a one-shot
# discovery of the cdc under host1's identity from the lane's kernel host
# (nvme discover, which connects to nothing but the discovery controller),
# in DISC_WANT's shape.
cut_h1_kdisc() {
	local nqn out got
	nqn=$(ls_host_nqn host1) || return 1
	out=$(lane_sudo timeout 30 nvme discover -t tcp -a "$CP_IP" -s "$CDC_PORT" \
		--hostnqn "$nqn" --hostid "$(ls_host_id "$nqn")" -o json 2>/dev/null) || return 1
	got=$(printf '%s' "$out" | "$JQ" -r --arg n "$SS0" \
		'[(.records // [])[] | select(.subnqn == $n)
		  | "\(.subnqn)|\(.traddr)|\(.trsvcid)"] | unique | .[]' | LC_ALL=C sort)
	if [ "$got" != "$DISC_LAST" ]; then
		DISC_LAST=$got
		log "  the cdc's records of $SS0 for host1: ${got//$'\n'/ }"
	fi
	[ "$got" = "$DISC_WANT" ]
}

# cut_h1_view reads host1's view once: host1's own discovery started, the
# wait for DISC_WANT, the discovery stopped; when host1 already holds paths
# of $SS0, the one-shot reading under its identity (cut_h1_kdisc).
cut_h1_view() { # <label>
	local held
	held=$(cut_h1_paths) || die "host1: bdev_nvme_get_controllers failed"
	DISC_LAST=""
	if [ -n "$held" ]; then
		wait_until "$WAIT_HOST" "$1" cut_h1_kdisc
		return 0
	fi
	cut_h1_view_start
	wait_until "$WAIT_HOST" "$1" cut_h1_disc_is
	cut_h1_view_stop
}

# cut_loop_verdict is what every reading of the running loop asserts: no
# write failed, and the loop is still there. A failed write is THE finding
# this case exists for, so it stops the run at once, from inside a poll as
# well (wait_until runs its predicate in this shell), printing the failed
# records and dd's stderr.
cut_loop_verdict() { # <when>
	if [ "$CUT_FAIL" != 0 ]; then
		printf '%s\n' "$CUT_WLOOP_OUT" >&2
		die "host0's write loop recorded $CUT_FAIL FAILED write(s) $1." \
			"The records above carry each one's slot, its start and end in" \
			"microseconds and dd's status; the kernel's side is in host0's" \
			"dmesg below the marker '$CUT_KMSG_TAG'. A host following the" \
			"discovery log must see this failover as a pause"
	fi
	[ "$CUT_RUNNING" = yes ] ||
		die "host0's write loop is not running $1 (its last summary:" \
			"${CUT_WLOOP_OUT%%$'\n'*}); its run.err and log tail are in" \
			"host0's diagnostics below"
}

# cut_loop_ok_reaches is the polling form: true once the loop has finished
# <n> writes, with the verdict above on every reading.
cut_loop_ok_reaches() { # <n> <when>
	cut_wloop_read || return 1
	cut_loop_verdict "$2"
	[ "$CUT_OK" -ge "$1" ]
}

# cut_loop_check is one reading and its verdict, for the assertions between the
# waits.
cut_loop_check() { # <when>
	cut_wloop_read || die "host0: the write loop's summary could not be read $1"
	cut_loop_verdict "$1"
	log "  host0's write loop $1: $CUT_OK write(s) done, none failed," \
		"the longest ${CUT_MAX_MS} ms, the last ${CUT_IDLE_MS} ms ago"
}

# cut_kmsg_clean is the kernel-log witness on host0 after this case's marker
# (host_kmsg_clean).
cut_kmsg_clean() { # <when>
	host_kmsg_clean 0 "$CUT_KMSG_TAG" "$1"
}

# cut_new_primary_ready is the rebuild wait of stages 05, 10, 11 and 12:
# primary_stack_ready, which follows the role, stopped the moment the role
# leaves the cntlr AR5 elected, and then the worker's own word that it
# settled — the settling read react_new_primary_ready makes, for that
# function's reasons.
cut_new_primary_ready() { # <the cntlr AR5 elected>
	local rc=0
	primary_stack_ready || rc=1
	if [ -n "$PRIMARY_WAIT_ID" ] && [ "$PRIMARY_WAIT_ID" != "$1" ]; then
		die "the primary role left cntlr $1 while it built the stack, for" \
			"cntlr $PRIMARY_WAIT_ID. With the old primary deposed (its agent" \
			"stopped, or its node cut from the disk nodes) no other cntlr has" \
			"the zero err_epoch failoverEligible (worker/reaction.go) asks of" \
			"a candidate, so this second failover is one this case cannot" \
			"explain"
	fi
	[ "$rc" = 0 ] || return 1
	cntlr_field_is "$1" settling false
}

# cut_term_of prints the primary_revision of cntlr <id> in the `sp get` reply
# <json>: the pool's term while that cntlr is the primary (architecture.md,
# Failover, new_primary step 1).
cut_term_of() { # <json> <cntlr id>
	cntlr_field_of "$1" "$2" primary_revision
}

# --- step 0: the pool the case cuts off -------------------------------------
#
# Three things must hold before the stop means anything. The primary must be
# SETTLED: a settling primary is held to cntlr_unhealthy, which this set makes
# long, and would not fail over inside any bound (dnv-worker.md AR5, HL2); the
# first primary is created settling and settles once its stack is built. Both
# cntlrs must be in the discovery records, the standby above all, as stacd
# connects only what the log lists and the standby's path is what keeps
# host0's IO queued through the stall. And the cluster's cntlr_interval must
# be the one read_constants sized the set by.
cut_snapshot() {
	stage 00 "the pool the cut is about: a settled primary, both cntlrs listed"
	local ci settled

	assert_eq "$CNTLR_CNT" 2 \
		"this case is written for a cntlr_cnt of 2 (one standby to elect)"
	ctl_ok cluster get --name "$CLUSTER"
	ci=$(jq_of "$CTL_OUT" '.cluster_conf.health_check_conf.cntlr_interval')
	case "$ci" in
	'' | *[!0-9]* | 0) die "the cluster's cntlr_interval reads '$ci'" ;;
	esac
	assert_eq "$ci" "$DEFAULT_HC_INTERVAL" \
		"the cluster's cntlr_interval: created without one, it stores common.DefaultHealthCheckInterval"
	CUT_CI=$ci

	sp_refresh
	sp_read_roles
	settled=$PRIMARY_CNTLR_ID
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the primary cntlr $settled to be settled (the worker saw it clean as primary with its stack built)" \
		cntlr_field_is "$settled" settling false
	# The listed wait reads the roles once more, from its winning poll, and
	# nothing may have moved since the settled one, or the cut below would be
	# about another cntlr.
	wait_all_listed "$WAIT_PROVISION" \
		"both cntlrs of $SP to be in its discovery records (a zero err_epoch on the standby)"
	assert_eq "$PRIMARY_CNTLR_ID" "$settled" \
		"the primary is still the cntlr that settled"
	assert_eq "$(cntlr_field_of "$SP_JSON" "$PRIMARY_CNTLR_ID" settling)" false \
		"the primary is still settled"

	CUT_OLD_ID=$PRIMARY_CNTLR_ID
	CUT_OLD_TRADDR=$PRIMARY_TRADDR
	CUT_OLD_TRSVCID=$PRIMARY_TRSVCID
	CUT_OLD_CN=$PRIMARY_CN
	CUT_LOG_MARK=$(worker_log_mark)
	CUT_NEW_ID=$STANDBY_CNTLR_ID
	CUT_NEW_TRADDR=$STANDBY_TRADDR
	CUT_NEW_TRSVCID=$STANDBY_TRSVCID
	CUT_NEW_CN=$STANDBY_CN
	log "  the cut stops cntlr $CUT_OLD_ID's agent on cn$CUT_OLD_CN" \
		"($CUT_OLD_TRADDR); AR5 must elect cntlr $CUT_NEW_ID on" \
		"cn$CUT_NEW_CN ($CUT_NEW_TRADDR); cntlr_interval ${CUT_CI}s," \
		"primary_unhealthy ${THR_PRIMARY}s, the demotion hold" \
		"${DEMOTION_HOLD_TIMEOUT}s"
}

# --- step 1: the loop's namespace -------------------------------------------
#
# A scratch namespace and not ns 1: at one slice t0 is exactly the baseline
# setup wrote, so ns 1 has no room the loop could rewrite without touching
# SHA0's bytes. BOTH cntlrs must export it, as stacd connects both transports
# in step 2 and the standby's path is the one that carries the stall.
cut_target() {
	stage 01 "td create $TD_CUT and ns idx 2 for the write loop, pre-filled"
	local dev

	sp_refresh
	sp_read_roles
	CUT_TD_SIZE=$((4 * TD_UNIT))
	assert_ge "$CUT_TD_SIZE" "$((CUT_RANGE_MIB * 1048576))" \
		"$TD_CUT holds the loop's $CUT_RANGE_MIB MiB range"
	ctl_ok td create --name "$TD_CUT" --size "$CUT_TD_SIZE"
	CUT_TD_ID=$(jq_of "$CTL_OUT" '.td_id')
	case "$CUT_TD_ID" in
	'' | *[!0-9]* | 0) die "td create returned td_id '$CUT_TD_ID'" ;;
	esac
	wait_until "$WAIT_PROVISION" "$TD_CUT to report created" \
		td_created "$TD_CUT"
	assert_field "$CTL_OUT" '.name_to_td | length' 2 \
		"the sp holds $TD0 and $TD_CUT"
	# `created` covers the slice lvols; the volume a namespace's gate takes as
	# its base is the whole volume row, as rc_volumes_ready's comment says.
	wait_until "$WAIT_PROVISION" \
		"the primary cntlr $PRIMARY_CNTLR_ID to build the volumes of both thin devices" \
		rc_volumes_ready "$PRIMARY_CNTLR_ID" 2

	ctl_ok ns create --nqn "$SS0" --idx 2 --td "$TD_CUT" --uuid "$UUID2"
	CUT_NS2_ID=$(jq_of "$CTL_OUT" '.ns_id')
	case "$CUT_NS2_ID" in
	'' | *[!0-9]* | 0) die "ns create returned ns_id '$CUT_NS2_ID'" ;;
	esac
	wait_ns_exported_all "$SS0" "$SS0_ID" "$CUT_NS2_ID"
	# host0 still holds setup's two paths, and the kernel adds the namespace
	# on the AEN: ANA first, device second (host_dev_present's comment).
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID2" optimized
	wait_dev 0 "$UUID2"

	dev=$(host_dev "$UUID2")
	CUT_PAT="$WORK/pattern-cut"
	host_make_pattern 0 "$CUT_PAT" "$CUT_RANGE_MIB"
	CUT_PAT_SHA=$(host_sha_range 0 "$CUT_PAT" "$CUT_RANGE_MIB") ||
		die "host0: digesting the loop's pattern failed"
	assert_eq "${#CUT_PAT_SHA}" 64 "the loop's pattern digest is 64 hex digits"
	host_write_range 0 "$CUT_PAT" "$dev" "$CUT_RANGE_MIB" 0
	host_wait_sha 0 "$dev" "$CUT_RANGE_MIB" "$CUT_PAT_SHA" "$WAIT_HOST" \
		"host0 to read the pre-filled range of $dev back"
}

# --- step 2: host0 handed to nvme-stas --------------------------------------
#
# host0 lets go of setup's paths first, so stacd makes every path it holds:
# it only disconnects what it made itself (disconnect-scope
# only-stas-connections), and a path it adopted rather than made is a
# question this case does not need to ask. host_path_gone is the right demand
# for an explicit disconnect (host_path_gone's header). The discovery
# controller sweep is for a stray one: setup's connect-all leaves none.
cut_stas_up() {
	stage 02 "host0 handed to nvme-stas, pointed at this run's cdc"
	local out cnt dev

	out=$(helper_host 0 mask) || die "host0: the mask verb failed"
	assert_eq "$out" masked \
		"host0: the autoconnector stays masked under nvme-stas (rule 6)"
	helper_host 0 disconnect_prefix "$SS0" >/dev/null ||
		die "host0: the disconnect_prefix verb could not be run for $SS0"
	wait_until "$WAIT_HOST" "host0 to drop setup's path to $PRIMARY_TRADDR" \
		host_path_gone 0 "$SS0" "$PRIMARY_TRADDR"
	wait_until "$WAIT_HOST" "host0 to drop setup's path to $STANDBY_TRADDR" \
		host_path_gone 0 "$SS0" "$STANDBY_TRADDR"
	helper_host 0 disconnect_discovery "$CP_IP" >/dev/null ||
		die "host0: the disconnect_discovery verb failed"

	CUT_STAS_SUM=$(helper_host 0 stas_conf_sum) ||
		die "host0: the stas_conf_sum verb failed"
	log "  the lane's own stas files: $CUT_STAS_SUM"
	out=$(helper_host 0 stas_start "$CP_IP" "$CDC_PORT") ||
		die "host0: starting nvme-stas failed (its message is above): $out"
	assert_eq "$(printf '%s\n' "$out" | tail -n 1)" \
		"stas=started hostnqn=${HOST_NQN[0]}" \
		"host0: the stas_start verb's last word (nvme-stas under host0's identity)"

	wait_until "$WAIT_HOST" \
		"host0's stafd to hold a live discovery controller to $CP_IP:$CDC_PORT" \
		host_dc_live 0
	wait_until "$WAIT_HOST" \
		"host0's stacd to connect the primary's transport $PRIMARY_TRADDR" \
		host_path_live 0 "$SS0" "$PRIMARY_TRADDR"
	wait_until "$WAIT_HOST" \
		"host0's stacd to connect the standby's transport $STANDBY_TRADDR" \
		host_path_live 0 "$SS0" "$STANDBY_TRADDR"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1" optimized
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID2" optimized
	host_wait_ana 0 "$SS0" "$STANDBY_TRADDR" "$UUID1" inaccessible
	host_wait_ana 0 "$SS0" "$STANDBY_TRADDR" "$UUID2" inaccessible
	wait_dev 0 "$UUID1"
	wait_dev 0 "$UUID2"
	out=$(helper_host 0 report_ctrls "$SS0") ||
		die "host0: the report_ctrls verb failed"
	cnt=$(printf '%s\n' "$out" | sed -n 's/^ctrl_cnt=//p' | tail -n 1)
	assert_eq "$cnt" 2 \
		"host0 holds exactly the two controllers stacd made for $SS0"
	assert_eq "$(printf '%s\n' "$out" | grep '^ctrl=' |
		grep -cF " hostnqn=${HOST_NQN[0]}" || true)" 2 \
		"both controllers stacd made for $SS0 carry host0's host NQN"
	check_sha0 "through the paths nvme-stas made"
	dev=$(host_dev "$UUID2")
	host_wait_sha 0 "$dev" "$CUT_RANGE_MIB" "$CUT_PAT_SHA" "$WAIT_HOST" \
		"host0 to read the loop's pre-filled range through nvme-stas's paths"
}

# --- step 3: the write loop and the witness ---------------------------------
cut_loop_start() {
	stage 03 "a detached 4 KiB write loop on host0, and a kernel-log marker"
	local out

	CUT_KMSG_TAG="dnv-e2e-cutoff-mark-$(hex16 "$CLUSTER_ID")"
	host_kmsg_mark 0 "$CUT_KMSG_TAG"
	out=$(helper_host 0 wloop_start "$UUID2" "$CUT_PAT" "$CUT_SLOTS" \
		"$CUT_LOOP_MAX") ||
		die "host0: starting the write loop failed (its message is above)"
	printf '%s\n' "$out" >&2
	wait_until "$WAIT_HOST" \
		"host0's write loop to finish $CUT_WARMUP writes to $(host_dev "$UUID2")" \
		cut_loop_ok_reaches "$CUT_WARMUP" "while warming up"
	cut_loop_check "before the cut"
}

# --- step 4: the cut --------------------------------------------------------
cut_stop_primary() {
	stage 04 "SIGSTOP the primary's cn agent: dnv_tgt serves on, failover, withdrawal, path drop, the sides' fence, the old primary's lease"
	local out ids ok_stop role t_fence

	# Stage 00's two conditions once more, right before the stop: the standby
	# still listed, so it is still a failover candidate, and host0 still
	# holding stacd's path to it, the path that is to carry the stall. A
	# standby that turned unhealthy in between leaves the records and host0's
	# stacd drops its path, and a failover arriving before stacd had
	# reconnected it would leave host0 with no path at all.
	wait_all_listed "$WAIT_PROVISION" \
		"both cntlrs of $SP to be in its discovery records before the stop"
	assert_eq "$PRIMARY_CNTLR_ID" "$CUT_OLD_ID" \
		"the primary is still the cntlr stage 00 recorded"
	wait_until "$WAIT_HOST" \
		"host0 to hold a live path to the standby ($CUT_NEW_TRADDR) before the stop" \
		host_path_live 0 "$SS0" "$CUT_NEW_TRADDR"
	CUT_FO_BEFORE=$(worker_failover_cnt)
	CUT_DEMOTE_BEFORE=$(worker_demotion_unsynced_cnt "$CUT_OLD_ID")
	role=$(rc_cn_role "$CUT_OLD_CN")

	CUT_L_STOP=$(ls_now) || die "the lane's clock could not be read"
	out=$(cn_sig "$CUT_OLD_CN" STOP) || die "cn$CUT_OLD_CN: SIGSTOP of its agent failed"
	assert_eq "$out" "state=T" \
		"cn$CUT_OLD_CN's agent after SIGSTOP (/proc shows it stopped)"
	CUT_T_STOP=$SECONDS
	ls_alive "$role" tgt ||
		die "cn$CUT_OLD_CN's dnv_tgt is not running right after its agent's stop"
	# The positive control of every zero-failure check below: until the
	# failover, and the fence after its hold, the stopped agent's dnv_tgt goes
	# on serving host0's writes, so the loop's count must grow between this
	# reading and the one when the failover is seen. A loop already stalled
	# at the stop would pass those checks with nothing measured.
	cut_loop_check "right after the stop"
	ok_stop=$CUT_OK

	REACT_ROLE_LAST=""
	wait_until "$WAIT_REACT" \
		"AR5 to move the primary role off the stopped cntlr $CUT_OLD_ID (primary_unhealthy ${THR_PRIMARY}s after its err_epoch, then the next pass)" \
		react_primary_moved "$CUT_OLD_ID"
	CUT_T_FO=$SECONDS
	SP_JSON=$CTL_OUT
	# Read at once, before the new primary can serve anything: its plan waits
	# out the demotion hold, the fence and the lease. A write that had queued
	# before the stop could otherwise finish through it and count.
	cut_loop_check "when the failover was seen"
	assert_ge "$CUT_OK" "$((ok_stop + 1))" \
		"host0's finished writes when the failover was seen, against $ok_stop right after the stop (none in between means the loop stalled before the cut, so no zero-failure check below would measure it)"
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$CUT_NEW_ID" \
		"AR5 elected the standby, the only candidate"
	assert_eq "$(cntlr_field_of "$SP_JSON" "$CUT_OLD_ID" primary)" false \
		"the stopped cntlr $CUT_OLD_ID is a standby"
	assert_ne "$(cntlr_field_of "$SP_JSON" "$CUT_OLD_ID" err_epoch)" 0 \
		"the stopped cntlr $CUT_OLD_ID's err_epoch is set"
	CUT_TERM=$(cut_term_of "$SP_JSON" "$CUT_NEW_ID")
	case "$CUT_TERM" in
	'' | *[!0-9]* | 0) die "the new primary's primary_revision reads '$CUT_TERM'" ;;
	esac
	log "  the failover was seen $((CUT_T_FO - CUT_T_STOP))s after the stop" \
		"(primary_unhealthy ${THR_PRIMARY}s, cntlr_interval ${CUT_CI}s);" \
		"the new term is $CUT_TERM"
	# The record follows the commit the poll above saw by a moment, so it is
	# waited for, briefly, before the count is asserted.
	wait_until "$WAIT_SHORT" "the worker to log the failover it applied" \
		cut_failover_logged
	assert_eq "$(worker_failover_cnt)" "$((CUT_FO_BEFORE + 1))" \
		"the worker applied exactly one failover"
	ids=$(worker_last_failover)
	assert_eq "$ids" "$CUT_OLD_ID $CUT_NEW_ID" \
		"the worker's last failover record's old_cntlr_id and new_cntlr_id"

	# The cdc withdrew the old primary, read through host1 (the header).
	DISC_WANT="$SS0|$CUT_NEW_TRADDR|$CUT_NEW_TRSVCID"
	cut_h1_view \
		"the cdc to list only the new primary's transport for $SS0 (host1's view)"

	# host0's stacd dropped its path to the old primary, while its path to
	# the new primary — the path that queues host0's IO through the stall —
	# stays live. `gone` and not `not live`: the old primary's dnv_tgt still
	# answers, so only stacd's disconnect can take the path away, and that
	# deletes the controller.
	wait_until "$WAIT_HOST" \
		"host0's stacd to drop its path to the old primary ($CUT_OLD_TRADDR) with its path to the new primary ($CUT_NEW_TRADDR) live" \
		cut_old_path_dropped
	CUT_T_DROP=$SECONDS
	log "  host0 had no path to the old primary by" \
		"$((CUT_T_DROP - CUT_T_FO))s after the failover was seen, as these" \
		"polls measure it; the demotion hold keeps the sides back" \
		"${DEMOTION_HOLD_TIMEOUT}s"

	wait_until "$WAIT_HOST" \
		"the worker to record the demotion hold ending by its timer, naming the stopped cntlr $CUT_OLD_ID (dnv-worker.md RW22)" \
		cut_demotion_recorded

	# The fence round is the disk nodes' confirmations: every leg of the pool
	# admits the new primary's host of the new term alone. Then the stopped
	# agent's dnv_tgt reaches no leg, and its mirrors stop serving within a
	# lease (the lease's expiry, read from that dnv_tgt).
	RC_FENCE_LAST=""
	wait_until "$WAIT_PROVISION" \
		"every leg subsystem of $SP on the disk nodes to admit cntlr $CUT_NEW_ID's host of term $CUT_TERM alone" \
		rc_fence_admits "$CUT_TERM" "$CUT_NEW_ID"
	t_fence=$SECONDS
	wait_until "$WAIT_SHORT" \
		"every mirror of $SP on cn$CUT_OLD_CN's dnv_tgt to stop serving (frozen, or its lease lost)" \
		rc_not_serving "$role"
	log "  the sides confirmed the fence $((t_fence - CUT_T_FO))s after the" \
		"failover was seen; the stopped primary's mirrors stopped serving" \
		"$((SECONDS - t_fence))s after that"
	ls_alive "$role" tgt ||
		die "cn$CUT_OLD_CN's dnv_tgt stopped running under its stopped agent"
	cut_loop_check "after the old primary's path went and the sides fenced it"
	cut_kmsg_clean "after the old primary's path went"
}

# cut_old_path_dropped is true when one reading of host0's paths shows the old
# primary's gone and the new primary's live. A listing taken while stacd
# deletes the controller can read as no path at all, which alone would pass
# for "gone"; it cannot show the new path live. A listing that did not answer
# fails the poll (node_subsys_json).
cut_old_path_dropped() {
	local j
	j=$(host_subsys_json 0) || return 1
	[ "$(path_field "$j" "$SS0" "$CUT_OLD_TRADDR" "" State)" = none ] &&
		[ "$(path_field "$j" "$SS0" "$CUT_NEW_TRADDR" "" State)" = live ]
}

# cut_failover_logged is true once the worker's log holds a failover record
# more than before the cut.
cut_failover_logged() {
	[ "$(worker_failover_cnt)" -gt "$CUT_FO_BEFORE" ]
}

# cut_demotion_recorded is true once the worker's log holds one more `sp
# demotion unsynced` record naming the stopped cntlr than before the cut.
cut_demotion_recorded() {
	[ "$(worker_demotion_unsynced_cnt "$CUT_OLD_ID")" -gt "$CUT_DEMOTE_BEFORE" ]
}

# --- step 5: the new primary and the resume ---------------------------------
cut_resume() {
	stage 05 "the new primary builds the stack, and host0's writes run again"
	local stalled l_run

	cut_wloop_read || die "host0: the write loop's summary could not be read"
	cut_loop_verdict "while the new primary builds"
	stalled=$CUT_OK

	sp_refresh
	sp_read_roles
	sp_totals
	stack_wait_reset
	# WAIT_BUILD: a whole stack from nothing, on a node that held no leg (a
	# standby attaches its legs only once the takeover makes it the primary).
	wait_until "$WAIT_BUILD" \
		"the new primary cntlr $CUT_NEW_ID on cn$CUT_NEW_CN to build $SLICE_CNT slices, $SP_GRP_TOTAL groups and $((SP_LEG_TOTAL + SP_REPAIR_TOTAL)) legs and settle" \
		cut_new_primary_ready "$CUT_NEW_ID"
	wait_until "$WAIT_PROVISION" \
		"the new primary to build the volumes of $TD0 and $TD_CUT" \
		rc_volumes_ready "$CUT_NEW_ID" 2
	ops_level_want READWRITE
	LEVEL_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the new primary to report the cn role's READWRITE shape, subsystem and namespace rows included" \
		cntlr_level_ready "$CUT_NEW_ID"
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the new primary to serve term $CUT_TERM (its term_served)" \
		rc_term_served "$CUT_NEW_ID" "$CUT_TERM"

	host_wait_ana 0 "$SS0" "$CUT_NEW_TRADDR" "$UUID2" optimized
	host_wait_ana 0 "$SS0" "$CUT_NEW_TRADDR" "$UUID1" optimized
	CUT_T_ANA=$SECONDS
	wait_until "$WAIT_HOST" \
		"host0's write loop to run again once the new primary serves it ($CUT_WARMUP more writes than the $stalled done before the stall)" \
		cut_loop_ok_reaches "$((stalled + CUT_WARMUP))" "after the resume"
	l_run=$(ls_now) || die "the lane's clock could not be read"
	log "  host0's writes ran again $((SECONDS - CUT_T_ANA))s after its" \
		"namespaces turned optimized on the new primary"
	log "  $(ls_pause "cutoff: host0's longest write across the agent's stop" 0 \
		"$(awk -v m="$CUT_MAX_MS" 'BEGIN { printf "%.3f", m / 1000 }')")"
	log "  $(ls_pause "cutoff: the primary's agent stopped to host0's writes running again" \
		"$CUT_L_STOP" "$l_run")"
	cut_loop_check "after the resume"
	cut_kmsg_clean "after the resume"
	# Safe again: the head is served, so neither the cache drop's `sync` nor
	# the read can queue.
	check_sha0 "after the new primary took over from the stopped one"
}

# --- step 6: the old primary continued --------------------------------------
cut_cont_primary() {
	stage 06 "SIGCONT: the old primary tears down as a deposed primary, holds the standby shape and returns"
	local out want role recs n

	role=$(rc_cn_role "$CUT_OLD_CN")
	CUT_CONT_MARK=$(rc_log_mark "$role" agent)
	out=$(cn_sig "$CUT_OLD_CN" CONT) || die "cn$CUT_OLD_CN: SIGCONT of its agent failed"
	case "$out" in
	state=T | state=gone | state=)
		die "cn$CUT_OLD_CN's agent after SIGCONT reads '$out'; it must run again"
		;;
	state=*) ;;
	*) die "cn$CUT_OLD_CN: cn_sig answered '$out'" ;;
	esac

	# Its dnv_tgt still holds the stack of the term it served; the agent's own
	# fence watch, or the standby request of the new term, tears it down as
	# a deposed primary's. WAIT_BUILD, as for any teardown of a whole stack.
	sp_refresh
	sp_read_roles
	sp_totals
	stack_wait_reset
	wait_until "$WAIT_BUILD" \
		"the old primary cntlr $CUT_OLD_ID to tear its stack down and hold the standby shape" \
		standby_shape_ready
	assert_eq "$STANDBY_WAIT_ID" "$CUT_OLD_ID" \
		"the standby that shape belongs to is the old primary"
	setup_assert_standby "$CTL_OUT"
	wait_until "$WAIT_PROVISION" \
		"cn$CUT_OLD_CN's dnv_tgt to hold no mirror, concat or store of $SP" \
		rc_cn_pool_stack_gone "$role"

	# The deposed teardown wrote nothing to a leg and served nothing: no
	# orderly stop of a mirror, every store unloaded with abandon, and no
	# listener set optimized, in the calls the agent logged since its CONT.
	recs=$(rc_tgt_rpcs "$role" agent "$CUT_CONT_MARK" dnv_mirror_stop \
		bdev_lvol_unload_lvstore nvmf_subsystem_listener_set_ana_state)
	n=$(printf '%s\n' "$recs" | "$JQ" -s -r \
		'[.[] | select(.method == "dnv_mirror_stop")] | length')
	assert_eq "$n" 0 \
		"orderly stops of a mirror (dnv_mirror_stop) in the old primary's teardown (a deposed primary writes no leg)"
	n=$(printf '%s\n' "$recs" | "$JQ" -s -r \
		'[.[] | select(.method == "bdev_lvol_unload_lvstore"
		              and (.params.abandon != true))] | length')
	assert_eq "$n" 0 \
		"store unloads without abandon in the old primary's teardown"
	n=$(printf '%s\n' "$recs" | "$JQ" -s -r \
		'[.[] | select(.method == "nvmf_subsystem_listener_set_ana_state"
		              and .params.ana_state == "optimized")] | length')
	assert_eq "$n" 0 \
		"listeners the deposed primary set optimized"

	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the old primary's err_epoch to clear (a clean reply at the revision the worker drives, dnv-worker.md HL2)" \
		cntlr_field_is "$CUT_OLD_ID" err_epoch 0
	SP_JSON=$CTL_OUT
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$CUT_NEW_ID" \
		"the new primary keeps the role while the old one returns"

	# Its address is back in the records (host1's view), and host0's stacd
	# reconnects it as a standby's path.
	want=$(printf '%s\n%s\n' \
		"$SS0|$CUT_OLD_TRADDR|$CUT_OLD_TRSVCID" \
		"$SS0|$CUT_NEW_TRADDR|$CUT_NEW_TRSVCID" | LC_ALL=C sort)
	disc_want_of_sp "$SS0"
	assert_eq "$DISC_WANT" "$want" \
		"the listing rule lists both cntlrs again (architecture.md [D18])"
	cut_h1_view \
		"the cdc to list the old primary's transport again for $SS0 (host1's view)"
	wait_until "$WAIT_HOST" \
		"host0's stacd to reconnect the old primary's transport $CUT_OLD_TRADDR" \
		host_path_live 0 "$SS0" "$CUT_OLD_TRADDR"
	host_wait_ana 0 "$SS0" "$CUT_OLD_TRADDR" "$UUID1" inaccessible
	host_wait_ana 0 "$SS0" "$CUT_OLD_TRADDR" "$UUID2" inaccessible
	assert_eq "$(host_path_state 0 "$SS0" "$CUT_NEW_TRADDR")" live \
		"host0's path to the new primary is still live"
	host_wait_ana 0 "$SS0" "$CUT_NEW_TRADDR" "$UUID2" optimized
	assert_eq "$(worker_failover_cnt)" "$((CUT_FO_BEFORE + 1))" \
		"still one failover: the old primary's return moved no role"
	cut_loop_check "after the old primary returned as a standby"
	cut_kmsg_clean "after the old primary returned as a standby"
}

# worker_fenced_since is true once the worker's log holds more self-fences
# than <n>: its `worker fenced` records (dnv-worker.md, Log records), as
# worker_msg_cnt counts them.
worker_fenced_since() { # <n>
	[ "$(worker_msg_cnt "worker fenced")" -gt "$1" ]
}

# worker_last_fence prints the LAST fence record as "<reason> <old_seed>
# <new_seed>", or nothing when there is none; `fromjson?` drops a line torn
# by a write still in progress.
worker_last_fence() {
	local line
	line=$(ssh_cp "grep -F '\"msg\":\"worker fenced\"' \
		$(worker_log) | tail -n 1") ||
		die "cannot read the fence records in $(worker_log) on $CP_IP"
	[ -n "$line" ] || return 0
	printf '%s\n' "$line" | "$JQ" -R -r \
		'fromjson? // empty | "\(.reason) \(.old_seed) \(.new_seed)"'
}

# worker_seed prints the seed of the worker's running incarnation: the seed of
# its last `worker registered` record, which an incarnation logs at the first
# successful put of each of its roles (dnv-worker.md VW2).
worker_seed() {
	local line
	line=$(ssh_cp "grep -F '\"msg\":\"worker registered\"' \
		$(worker_log) | tail -n 1") ||
		die "cannot read the registration records in $(worker_log) on $CP_IP"
	printf '%s\n' "$line" | "$JQ" -R -r 'fromjson? // empty | .seed'
}

# worker_rejoined is true once the log holds, for every role the worker
# carries (WORKER_ROLES), a registration of <seed>, its commit as a member and
# a shard it owns (dnv-worker.md VW2, VW6, VW9): the incarnation a self-fence
# minted is effective again and drives (VW7). Fatal on a log it cannot read.
worker_rejoined() { # <seed>
	local lines got
	lines=$(ssh_cp "grep -F '\"seed\":\"$1\"' \
		$(worker_log) || [ \$? -eq 1 ]") ||
		die "cannot read the records of seed $1 in $(worker_log) on $CP_IP"
	got=$(printf '%s\n' "$lines" | "$JQ" -R -s -r --arg roles "$WORKER_ROLES" '
		[split("\n")[] | fromjson? // empty] as $r
		| [$roles | split(" ")[] as $role
		   | ([$r[] | select(.role == $role and .msg == "worker registered")]
		      | length > 0)
		     and ([$r[] | select(.role == $role and .state == "member"
		                         and .msg == "membership committed")]
		          | length > 0)
		     and ([$r[] | select(.role == $role and .msg == "shard owned")]
		          | length > 0)]
		| all')
	[ "$got" = true ]
}

# cut_rejoined is the outage stage's rejoin poll: worker_rejoined of the seed
# the worker's last fence minted, which it leaves in CUT_REJOIN_SEED. <first>
# is the seed the stage's first fence minted, <n> the fence count before the
# stop, <secs> how long etcd stayed away after the first fence was seen. The
# incarnation the first fence minted starts while etcd is away and can fence
# once more before its etcd client has reconnected (architecture.md, Running
# without the control plane): such a second fence must name a stalled
# heartbeat or watch (dnv-worker.md VW8) and the seed the first one minted,
# and the poll then waits for the seed it minted. A third fence is fatal at
# once, naming the record and <secs>.
cut_rejoined() { # <first> <n> <secs>
	local fence reason old new
	CUT_REJOIN_SEED=$1
	if worker_fenced_since "$(($2 + 2))"; then
		fence=$(worker_last_fence)
		die "the worker fenced itself a third time while the stage waited" \
			"for it to rejoin (last fence, as reason, old seed and new seed:" \
			"'$fence'); etcd was started again $3s after the first fence" \
			"was seen, and the design allows one more fence only" \
			"(architecture.md, Running without the control plane)"
	fi
	if worker_fenced_since "$(($2 + 1))"; then
		fence=$(worker_last_fence)
		# A record still being written reads as nothing: poll again.
		[ -n "$fence" ] || return 1
		read -r reason old new <<<"$fence"
		case "$reason" in
		heartbeat_stalled | watch_stalled) ;;
		*)
			die "the worker's second self-fence names reason '$reason'," \
				"not a stalled heartbeat or watch (dnv-worker.md VW8):" \
				"'$fence'"
			;;
		esac
		[ "$old" = "$1" ] ||
			die "the worker's second self-fence names old seed '$old', not" \
				"the seed '$1' the first fence minted: '$fence'"
		case "$new" in
		'' | "$1") die "the worker's second self-fence names no new seed: '$fence'" ;;
		esac
		CUT_REJOIN_SEED=$new
	fi
	worker_rejoined "$CUT_REJOIN_SEED"
}

# cut_reading reads into CUT_READ, through dnvctl and one "<what> <reply>" line
# per read, what the outage must leave as it was: the cluster with its globals,
# the pool with its cntlrs, groups, legs and sides and their health epochs, its
# thin devices and subsystems, every controller node, and every disk node that
# holds a side of the pool. dnvctl re-encodes each reply with its keys sorted
# (emit (ctl/root.go)), so equal records read as equal strings. It answers
# false on any refused read, which a poll takes as one more poll.
cut_reading() {
	local sp addrs addr v
	CUT_READ=""
	ctl_try cluster get --name "$CLUSTER" || return 1
	CUT_READ+="cluster $CTL_OUT"$'\n'
	ctl_try sp get || return 1
	sp=$CTL_OUT
	CUT_READ+="sp $sp"$'\n'
	ctl_try td list || return 1
	CUT_READ+="td $CTL_OUT"$'\n'
	ctl_try ss list || return 1
	CUT_READ+="ss $CTL_OUT"$'\n'
	for v in "${!CN[@]}"; do
		ctl_try cn get --addr "$(cn_addr "$v")" || return 1
		CUT_READ+="cn$v $CTL_OUT"$'\n'
	done
	addrs=$(jq_of "$sp" "[$SP_SIDE_PATH | .addr_port] | unique | .[]")
	[ -n "$addrs" ] || return 1
	for addr in $addrs; do
		ctl_try dn get --addr "$addr" || return 1
		CUT_READ+="dn $addr $CTL_OUT"$'\n'
	done
}

# cut_reading_diff prints, for every read whose reply moved, its reply before
# the outage and after it.
cut_reading_diff() {
	awk 'function key(l,  f) { split(l, f, " "); return f[1] == "dn" ? f[1] " " f[2] : f[1] }
		NR == FNR { before[key($0)] = $0; next }
		{ k = key($0); if (before[k] != $0) { print "before: " before[k]; print "after:  " $0 } }' \
		<(printf '%s\n' "$CUT_READ_BEFORE") <(printf '%s\n' "$CUT_READ") >&2
}

# cut_reading_still is the polling form: true once a reading equals the one
# before it, so the state the stage compares against is not still moving.
cut_reading_still() {
	cut_reading || return 1
	if [ "$CUT_READ" = "$CUT_READ_LAST" ]; then
		return 0
	fi
	CUT_READ_LAST=$CUT_READ
	return 1
}

# cut_etcd_gone is true once the cp role's etcd process has ended.
cut_etcd_gone() {
	! ls_alive cp0 "$CUT_ETCD_PROC" 2>/dev/null
}

# --- step 7: etcd taken away under the loop ---------------------------------
#
# architecture.md, Running without the control plane. etcd alone is stopped,
# by its pid file, while host0's loop writes through stacd's two paths, and
# started again on its data (its last start request) once the worker has
# fenced itself; the gateway, the worker and the cdc run through it. The
# stage sees the gateway and the worker without etcd and then back, and the
# cdc only while etcd is down: no discovery record moves across the outage,
# so no read after it can tell a cdc that reads etcd again from one that does
# not. The stage sits in the one case whose host IO runs across stages, once
# its failover is over and before stage 08 stops the loop, whose read-back
# then covers the outage's writes too; a case of its own would rebuild the
# pool first. Every wait is on a record or a reading, never on a time.
cut_etcd_outage() {
	stage 07 "etcd stopped under the loop: the worker fences itself and rejoins, nothing moves"
	local ctrls seed fence fence_before reason old new ok_fence t_stop t_up
	local t_fence down fences

	# The state the outage must leave alone, read once it holds still.
	wait_all_listed "$WAIT_PROVISION" \
		"both cntlrs of $SP to be in its discovery records before etcd stops"
	assert_eq "$PRIMARY_CNTLR_ID" "$CUT_NEW_ID" \
		"the primary is still the cntlr the failover elected"
	disc_want_of_sp "$SS0"
	CUT_READ_LAST=""
	wait_until "$WAIT_PROVISION" \
		"two readings of the stored state in a row to agree before etcd stops" \
		cut_reading_still
	CUT_READ_BEFORE=$CUT_READ
	ctrls=$(helper_host 0 report_ctrls "$SS0") ||
		die "host0: the report_ctrls verb failed"
	seed=$(worker_seed)
	[ -n "$seed" ] || die "the worker log names no registered seed before etcd stops"
	fence_before=$(worker_msg_cnt "worker fenced")
	cut_loop_check "before etcd stops"

	# The stop. The refused read waits out the gateway's whole etcd budget,
	# which CTL_TIMEOUT outlasts, so the code is the gateway's own (gateway.md
	# GW7); etcd, whose graceful stop waits for its open watch streams, exits
	# meanwhile.
	ls_signal cp0 "$CUT_ETCD_PROC" TERM ||
		die "cp0: signalling etcd by its pid file failed"
	t_stop=$SECONDS
	ctl_fail ABORTED cluster get --name "$CLUSTER"
	wait_until "$WAIT_SHORT" "etcd on cp0 to exit" cut_etcd_gone

	# The self-fence, of the incarnation that ran before the stop.
	wait_until "$CUT_FENCE_WAIT" \
		"the worker to log its self-fence with etcd down (dnv-worker.md VW8)" \
		worker_fenced_since "$fence_before"
	t_fence=$SECONDS
	fence=$(worker_last_fence)
	read -r reason old new <<<"$fence"
	# fenceHeartbeatStalled (worker/vote.go): the reason VW8 (a), and the
	# fence exit of VW8 (d), give a heartbeat that stopped reaching etcd.
	assert_eq "$reason" heartbeat_stalled "the self-fence's reason"
	assert_eq "$old" "$seed" \
		"the self-fence names the incarnation that ran before etcd stopped"
	case "$new" in
	'' | "$seed") die "the self-fence names no new seed: '$fence'" ;;
	esac
	log "  the worker fenced itself $((SECONDS - t_stop))s after etcd was" \
		"signalled, as these polls see it"

	# The data plane without the control plane: the loop writes on after the
	# fence, and the cdc serves the records it held (cdc.md DS10), read
	# through host1.
	cut_loop_check "when the self-fence was seen"
	ok_fence=$CUT_OK
	wait_until "$WAIT_HOST" \
		"host0's write loop to finish $CUT_WARMUP more writes with etcd down" \
		cut_loop_ok_reaches "$((ok_fence + CUT_WARMUP))" "with etcd down"
	cut_kmsg_clean "with etcd down"
	cut_h1_view \
		"the cdc to serve the records of $SS0 it held, with etcd down (host1's view)"

	# etcd back on its data, as soon as the checks above are done, then the
	# rejoin. The incarnation the fence minted starts while etcd is away, so
	# it can fence once more before it reaches etcd (cut_rejoined), the more
	# likely the longer etcd stays away after the first fence: the time is
	# logged, the rejoin wait leaves room for that one more fence, and the
	# rejoin is that of the seed the last fence minted.
	down=$((SECONDS - t_fence))
	log "  etcd starts again ${down}s after the self-fence was seen"
	ls_restart cp0 "$CUT_ETCD_PROC" >/dev/null ||
		die "cp0: starting etcd again on its data failed"
	ls_wait_listen cp0 "$ETCD_CLIENT_PORT" "$WAIT_SHORT" ||
		die "etcd does not listen on $(ls_addr cp0):$ETCD_CLIENT_PORT again within ${WAIT_SHORT}s"
	t_up=$SECONDS
	wait_until "$((CUT_FENCE_WAIT + CUT_REJOIN_WAIT))" \
		"the worker to rejoin, under seed $new or the seed of the one more fence it may take, in every role (dnv-worker.md VW7)" \
		cut_rejoined "$new" "$fence_before" "$down"
	if [ "$CUT_REJOIN_SEED" != "$new" ]; then
		log "  the incarnation the fence minted fenced itself once more;" \
			"the worker rejoined under seed $CUT_REJOIN_SEED"
	fi
	log "  the worker drives again $((SECONDS - t_up))s after etcd listened"
	wait_until "$CUT_REJOIN_WAIT" "the gateway to answer again" \
		ctl_try cluster get --name "$CLUSTER"

	# Nothing moved.
	cut_reading ||
		die "the stored state could not be read once the gateway answered again"
	if [ "$CUT_READ" != "$CUT_READ_BEFORE" ]; then
		cut_reading_diff
		die "the stored state reads otherwise after etcd's return (the lines" \
			"that differ are above): an outage writes no record"
	fi
	assert_eq "$(helper_host 0 report_ctrls "$SS0")" "$ctrls" \
		"host0 holds the controllers of $SS0 it held before etcd stopped"
	host_wait_ana 0 "$SS0" "$CUT_NEW_TRADDR" "$UUID2" optimized
	host_wait_ana 0 "$SS0" "$CUT_OLD_TRADDR" "$UUID2" inaccessible
	cut_loop_check "after etcd returned"
	cut_kmsg_clean "after etcd returned"

	# The worker drives the pool again: a new thin device becomes created,
	# which only its created flip does (dnv-worker.md RW19).
	ctl_ok td create --name "$TD_OUTAGE" --size "$((4 * TD_UNIT))"
	CUT_OUT_TD_ID=$(jq_of "$CTL_OUT" '.td_id')
	case "$CUT_OUT_TD_ID" in
	'' | *[!0-9]* | 0) die "td create returned td_id '$CUT_OUT_TD_ID'" ;;
	esac
	wait_until "$WAIT_PROVISION" "$TD_OUTAGE to report created" \
		td_created "$TD_OUTAGE"
	ctl_ok td delete --name "$TD_OUTAGE"
	assert_field "$CTL_OUT" '.td_id' "$CUT_OUT_TD_ID" "DeleteThinDeviceReply.td_id"
	ctl_ok td list
	assert_field "$CTL_OUT" '.name_to_td | length' 2 \
		"only $TD0 and $TD_CUT are left"

	# One fence, and the one more the rejoin wait took, if it took one: a
	# fence after the rejoin is none the design allows.
	fences=1
	[ "$CUT_REJOIN_SEED" = "$new" ] || fences=2
	assert_eq "$(worker_msg_cnt "worker fenced")" "$((fence_before + fences))" \
		"the worker's self-fences across the outage"
	assert_eq "$(worker_failover_cnt)" "$((CUT_FO_BEFORE + 1))" \
		"still one failover: the outage moved no role"
}

# --- step 8: nvme-stas stopped, host0 handed back ---------------------------
#
# stacd and stafd both keep their kernel connections when they stop, so the
# paths stacd made and the discovery controller stafd held are dropped by
# hand, and host0 connects through the cdc as setup does.
cut_stas_down() {
	stage 08 "the loop and nvme-stas stopped, host0 handed back to the suite"
	local out dev

	out=$(helper_host 0 wloop_stop) || die "host0: the wloop_stop verb failed"
	assert_eq "$out" "wloop=stopped" \
		"host0's write loop stopped at its stop file, every write finished"
	cut_wloop_read || die "host0: the write loop's last summary could not be read"
	if [ "$CUT_FAIL" != 0 ]; then
		cut_loop_verdict "at its end"
	fi
	assert_eq "$CUT_RUNNING" no "the write loop process is gone"
	log "  host0's write loop ended after $CUT_OK write(s), none failed;" \
		"the longest took ${CUT_MAX_MS} ms"
	cut_kmsg_clean "at the loop's end"
	dev=$(host_dev "$UUID2")
	host_wait_sha 0 "$dev" "$CUT_RANGE_MIB" "$CUT_PAT_SHA" "$WAIT_HOST" \
		"host0 to read the loop's range back as the pattern (no write landed zeros or elsewhere)"

	out=$(helper_host 0 stas_restore) || die "host0: the stas_restore verb failed"
	assert_eq "$out" "stas=restored" \
		"host0: nvme-stas stopped and the autoconnect rule override put back"
	out=$(helper_host 0 stas_procs) || die "host0: the stas_procs verb failed"
	assert_eq "$out" "stas_procs=" "host0's nvme-stas processes are gone"
	out=$(helper_host 0 stas_state) || die "host0: the stas_state verb failed"
	assert_eq "$out" "stafd=inactive stacd=inactive" \
		"the lane's own nvme-stas units stayed stopped"
	out=$(helper_host 0 stas_conf_sum) || die "host0: the stas_conf_sum verb failed"
	assert_eq "$out" "$CUT_STAS_SUM" \
		"the lane's own stas files are byte for byte what stage 02 found"

	helper_host 0 disconnect_prefix "$SS0" >/dev/null ||
		die "host0: the disconnect_prefix verb could not be run for $SS0"
	helper_host 0 disconnect_discovery "$CP_IP" >/dev/null ||
		die "host0: the disconnect_discovery verb failed"
	wait_until "$WAIT_HOST" "host0 to drop stacd's path to $CUT_NEW_TRADDR" \
		host_path_gone 0 "$SS0" "$CUT_NEW_TRADDR"
	wait_until "$WAIT_HOST" "host0 to drop stacd's path to $CUT_OLD_TRADDR" \
		host_path_gone 0 "$SS0" "$CUT_OLD_TRADDR"
	out=$(helper_host 0 ctrls_of nqn.2014-08.org.nvmexpress.discovery) ||
		die "host0: the ctrls_of verb failed"
	assert_eq "$(printf '%s\n' "$out" |
		grep -cF "traddr=$CP_IP,trsvcid=$CDC_PORT" || true)" 0 \
		"host0 holds no discovery controller to the cdc once stafd's is disconnected"

	wait_all_listed "$WAIT_PROVISION" \
		"both cntlrs of $SP to be in its discovery records"
	disc_want_of_sp "$SS0"
	DISC_LAST=""
	wait_until "$WAIT_HOST" \
		"the cdc to serve $SS0 to host0 over both cntlr transports" \
		host_disc_is 0
	wait_ns_exported_all "$SS0" "$SS0_ID" "$NS1_ID"
	wait_ns_exported_all "$SS0" "$SS0_ID" "$CUT_NS2_ID"
	host_connect_all 0 "$SS0"
	connect_added_ctrl 0 "$SS0" "$PRIMARY_TRADDR"
	connect_added_ctrl 0 "$SS0" "$STANDBY_TRADDR"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1" optimized
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID2" optimized
	host_wait_ana 0 "$SS0" "$STANDBY_TRADDR" "$UUID1" inaccessible
	host_wait_ana 0 "$SS0" "$STANDBY_TRADDR" "$UUID2" inaccessible
	wait_dev 0 "$UUID1"
	wait_dev 0 "$UUID2"
	check_sha0 "after host0 was handed back to the suite's own paths"
	assert_eq "$(worker_failover_cnt)" "$((CUT_FO_BEFORE + 1))" \
		"the worker applied one failover in the whole case"
}

# --- step 9 -----------------------------------------------------------------
cut_drop_target() {
	stage 09 "delete ns idx 2 and $TD_CUT, leaving $SS0 ns 1 and $TD0"
	ctl_ok ns delete --nqn "$SS0" --idx 2
	assert_field "$CTL_OUT" '.ns_id' "$CUT_NS2_ID" "DeleteNamespaceReply.ns_id"
	# A real removal, so the head disk goes (host_dev_present's comment says
	# why that is the one direction wait_dev_gone means anything).
	wait_dev_gone 0 "$UUID2"
	ctl_ok td delete --name "$TD_CUT"
	assert_field "$CTL_OUT" '.td_id' "$CUT_TD_ID" "DeleteThinDeviceReply.td_id"
	ctl_ok td list
	assert_field "$CTL_OUT" '.name_to_td | length' 1 \
		"only $TD0 is left for the teardown"
	assert_jq "$CTL_OUT" ".name_to_td | has(\"$TD0\")" "and it is $TD0"
	check_sha0 "after the cutoff case deleted its own namespace and thin device"
}

# --- step 10: a single-path write on host1 while the fence falls -----------
#
# The cut of stage 04 is taken again, with a write of host1's in flight on the
# old primary's path when the sides fence it (architecture.md, Failover).
# host1, the SPDK host process, holds one path of FENCE_SS, a subsystem of
# its own, to the primary, under its controller FENCE_CTRLR, and writes the volume f0 through it, one 4 KiB
# write in flight at a time, block after block, each a pattern block of its
# own seed (dnvtest_io). The primary's cn agent is stopped, so its dnv_tgt
# serves host1 until the sides fence its legs and its lease runs out. The
# write in flight then neither completes nor fails while the old primary is
# deposed: its gate answers ANA Inaccessible, a path status, which the host
# retries. Once the new primary serves its term, host1 is given a second
# path, to it, under the same controller name (multipath), the old
# primary's agent runs again (its listener reads optimized until its
# deposed teardown sets it inaccessible), and the write completes on the
# new path. Every block before it reads its own seed, that block reads
# its seed too (the write completed, so its data must be there), and the
# blocks after it read zeros, as host1 sent nothing past it.
cut_fence_writer() {
	stage 10 "a single-path write of host1 through the primary while the fence falls: it waits, then completes on the new primary"
	local size out ids role k t_end bound l_done res

	sp_refresh
	sp_read_roles
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the primary cntlr $PRIMARY_CNTLR_ID to be settled before the second cut" \
		cntlr_field_is "$PRIMARY_CNTLR_ID" settling false
	wait_all_listed "$WAIT_PROVISION" \
		"both cntlrs of $SP to be in its discovery records before the second cut"
	FENCE_OLD_ID=$PRIMARY_CNTLR_ID
	FENCE_OLD_CN=$PRIMARY_CN
	FENCE_OLD_TRADDR=$PRIMARY_TRADDR
	FENCE_OLD_TRSVCID=$PRIMARY_TRSVCID
	FENCE_NEW_ID=$STANDBY_CNTLR_ID
	FENCE_NEW_TRADDR=$STANDBY_TRADDR
	FENCE_NEW_TRSVCID=$STANDBY_TRSVCID
	role=$(rc_cn_role "$FENCE_OLD_CN")
	# The writer's own bound: the failover, the demotion hold, the fence
	# round, a lease and the polling, each at its "eventually" bound.
	bound=$((WAIT_REACT + DEMOTION_HOLD_TIMEOUT + FENCE_ROUND_INTERVALS * CUT_CI +
		WAIT_SHORT + CUT_SLACK))
	assert_ge "$((FENCE_RANGE_MIB * 256))" "$((FENCE_WARMUP + bound * FENCE_IOPS))" \
		"f0's blocks outlast the writer's bound at FENCE_IOPS writes a second"

	size=$(((FENCE_RANGE_MIB * 1048576 + TD_UNIT - 1) / TD_UNIT * TD_UNIT))
	ctl_ok td create --name "$TD_FENCE" --size "$size"
	FENCE_TD_ID=$(jq_of "$CTL_OUT" '.td_id')
	case "$FENCE_TD_ID" in
	'' | *[!0-9]* | 0) die "td create returned td_id '$FENCE_TD_ID'" ;;
	esac
	wait_until "$WAIT_PROVISION" "$TD_FENCE to report created" \
		td_created "$TD_FENCE"
	wait_until "$WAIT_PROVISION" \
		"the primary cntlr $FENCE_OLD_ID to build the volumes of both thin devices" \
		rc_volumes_ready "$FENCE_OLD_ID" 2
	ctl_ok ss create --nqn "$FENCE_SS" --hosts "$(ls_host_nqn host1)"
	FENCE_SS_ID=$(jq_of "$CTL_OUT" '.ss_id')
	case "$FENCE_SS_ID" in
	'' | *[!0-9]* | 0) die "ss create returned ss_id '$FENCE_SS_ID'" ;;
	esac
	ctl_ok ns create --nqn "$FENCE_SS" --idx 1 --td "$TD_FENCE" --uuid "$FENCE_UUID"
	FENCE_NS3_ID=$(jq_of "$CTL_OUT" '.ns_id')
	case "$FENCE_NS3_ID" in
	'' | *[!0-9]* | 0) die "ns create returned ns_id '$FENCE_NS3_ID'" ;;
	esac
	wait_ns_exported_all "$FENCE_SS" "$FENCE_SS_ID" "$FENCE_NS3_ID"

	# host1 holds the primary's path alone: the old primary's is the path
	# the fence must take away, and with no other path nothing can carry a
	# write around it.
	ls_spdk_attach host1 "$FENCE_CTRLR" "$FENCE_OLD_TRADDR" "$FENCE_OLD_TRSVCID" \
		"$FENCE_SS" --params "$FENCE_PATH_OPTS" >/dev/null ||
		die "host1: attaching its path to the primary $FENCE_OLD_TRADDR:$FENCE_OLD_TRSVCID failed"
	FENCE_BDEV=""
	CUT_H1_BDEVS=""
	wait_until "$WAIT_HOST" \
		"host1 to hold a bdev of f0's namespace (uuid $FENCE_UUID)" \
		cut_h1_bdev_found_or_log
	log "  host1's bdev of f0 is $FENCE_BDEV, one path, to $FENCE_OLD_TRADDR"

	for ((k = 0; k < FENCE_WARMUP; k++)); do
		cut_h1_write_sync "$k" ||
			die "host1's write of block $k before the stop did not succeed: $FENCE_IO_RES"
	done

	CUT_FO_BEFORE=$(worker_failover_cnt)
	out=$(cn_sig "$FENCE_OLD_CN" STOP) ||
		die "cn$FENCE_OLD_CN: SIGSTOP of its agent failed"
	assert_eq "$out" "state=T" \
		"cn$FENCE_OLD_CN's agent after SIGSTOP (/proc shows it stopped)"
	CUT_T_STOP=$SECONDS

	# The writer: a write at a time until one is still in flight
	# FENCE_PENDING_S after it was sent. A write that fails is the finding
	# (the host must wait, not fail); a writer that never meets the fence
	# within its bound fails the stage: it cannot pass by missing it.
	k=$FENCE_WARMUP
	t_end=$((SECONDS + bound))
	while :; do
		[ "$SECONDS" -lt "$t_end" ] ||
			die "host1's writes all completed for ${bound}s after the stop:" \
				"the fence fell on no write ($((k - FENCE_WARMUP)) writes" \
				"after the stop)"
		cut_h1_write_send "$k"
		if cut_h1_write_wait "$FENCE_PENDING_S"; then
			case "$(jq_of "$FENCE_IO_RES" '.status')" in
			success) ;;
			*) die "host1's write of block $k failed while the fence fell" \
				"(a single-path host must wait, not fail): $FENCE_IO_RES" ;;
			esac
			k=$((k + 1))
			sleep "$(awk -v r="$FENCE_IOPS" 'BEGIN { printf "%.3f", 1 / r }')"
			continue
		fi
		break
	done
	FENCE_K=$k
	log "  host1's write of block $FENCE_K (seed $FENCE_SEED) is in flight" \
		"$((SECONDS - CUT_T_STOP))s after the stop, the $((FENCE_K - FENCE_WARMUP))" \
		"writes after the stop before it done"

	REACT_ROLE_LAST=""
	wait_until "$WAIT_REACT" \
		"AR5 to move the primary role off the stopped cntlr $FENCE_OLD_ID" \
		react_primary_moved "$FENCE_OLD_ID"
	CUT_T_FO=$SECONDS
	SP_JSON=$CTL_OUT
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$FENCE_NEW_ID" \
		"AR5 elected the standby, the only candidate"
	CUT_TERM=$(cut_term_of "$SP_JSON" "$FENCE_NEW_ID")
	case "$CUT_TERM" in
	'' | *[!0-9]* | 0) die "the new primary's primary_revision reads '$CUT_TERM'" ;;
	esac
	wait_until "$WAIT_SHORT" "the worker to log the failover it applied" \
		cut_failover_logged
	assert_eq "$(worker_failover_cnt)" "$((CUT_FO_BEFORE + 1))" \
		"the worker applied exactly one failover for the second cut"
	ids=$(worker_last_failover)
	assert_eq "$ids" "$FENCE_OLD_ID $FENCE_NEW_ID" \
		"the worker's last failover record's old_cntlr_id and new_cntlr_id"
	RC_FENCE_LAST=""
	wait_until "$WAIT_PROVISION" \
		"every leg subsystem of $SP to admit cntlr $FENCE_NEW_ID's host of term $CUT_TERM alone" \
		rc_fence_admits "$CUT_TERM" "$FENCE_NEW_ID"
	wait_until "$WAIT_SHORT" \
		"every mirror of $SP on cn$FENCE_OLD_CN's dnv_tgt to stop serving" \
		rc_not_serving "$role"
	cut_h1_write_poll ||
		die "host1's write of block $FENCE_K ended while the old primary is" \
			"deposed and host1 has no path to the new primary: $FENCE_IO_RES"

	# The new primary serves the new term; only then is host1 given a path to
	# it, and the write must complete there.
	sp_totals
	stack_wait_reset
	wait_until "$WAIT_BUILD" \
		"the new primary cntlr $FENCE_NEW_ID to build its stack and settle" \
		cut_new_primary_ready "$FENCE_NEW_ID"
	wait_until "$WAIT_PROVISION" \
		"the new primary to serve term $CUT_TERM (its term_served)" \
		rc_term_served "$FENCE_NEW_ID" "$CUT_TERM"
	cut_h1_write_poll ||
		die "host1's write of block $FENCE_K ended before host1 had a path to" \
			"the new primary: $FENCE_IO_RES"
	ls_spdk_attach host1 "$FENCE_CTRLR" "$FENCE_NEW_TRADDR" "$FENCE_NEW_TRSVCID" \
		"$FENCE_SS" --params "$FENCE_PATH_OPTS" >/dev/null ||
		die "host1: attaching its second path, to the new primary $FENCE_NEW_TRADDR:$FENCE_NEW_TRSVCID, failed"
	# The stopped agent's listener still reads optimized in its ANA log, so
	# host1 may keep choosing that path for the write: the old primary's
	# agent runs again, and its teardown as a deposed primary sets its
	# listener inaccessible. The write must then complete on the new path.
	out=$(cn_sig "$FENCE_OLD_CN" CONT) ||
		die "cn$FENCE_OLD_CN: SIGCONT of its agent failed"
	case "$out" in
	state=T | state=gone | state=)
		die "cn$FENCE_OLD_CN's agent after SIGCONT reads '$out'; it must run again"
		;;
	state=*) ;;
	*) die "cn$FENCE_OLD_CN: cn_sig answered '$out'" ;;
	esac
	wait_until "$WAIT_PROVISION" \
		"host1's write of block $FENCE_K to complete once host1 has a path to the new primary" \
		cut_h1_write_ended
	res=$FENCE_IO_RES
	assert_eq "$(jq_of "$res" '.status')" success \
		"host1's write of block $FENCE_K, held across the fence, completes on the new primary ($res)"
	l_done=$(ls_now) || die "the lane's clock could not be read"
	log "  $(ls_pause "cutoff: host1's single-path write, sent to completed on the new primary" \
		"$FENCE_T_SENT" "$l_done")"

	cut_h1_verify "$((FENCE_K + 1))"
	ls_rpc host1 dnvtest_close "$(ls_json bdev "$FENCE_BDEV")" >/dev/null ||
		die "host1: dnvtest_close of $FENCE_BDEV failed"
	ls_spdk_detach host1 "$FENCE_CTRLR" >/dev/null ||
		die "host1: detaching its controller $FENCE_CTRLR failed"
	DISC_LAST=""
	wait_until "$WAIT_HOST" "host1 to hold no path of $FENCE_SS" \
		cut_h1_paths_are "" "$FENCE_SS"

	sp_refresh
	sp_read_roles
	wait_until "$WAIT_PROVISION" \
		"the new primary to build the volumes of $TD0 and $TD_FENCE" \
		rc_volumes_ready "$FENCE_NEW_ID" 2
	sp_totals
	stack_wait_reset
	wait_until "$WAIT_BUILD" \
		"the old primary cntlr $FENCE_OLD_ID to tear its stack down and hold the standby shape" \
		standby_shape_ready
	assert_eq "$STANDBY_WAIT_ID" "$FENCE_OLD_ID" \
		"the standby that shape belongs to is the old primary"
	wait_until "$WAIT_PROVISION" \
		"cn$FENCE_OLD_CN's dnv_tgt to hold no mirror, concat or store of $SP" \
		rc_cn_pool_stack_gone "$role"
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the old primary's err_epoch to clear" \
		cntlr_field_is "$FENCE_OLD_ID" err_epoch 0

	# host0 kept its two plain paths through both cuts; the new primary's is
	# the optimized one now.
	host_wait_ana 0 "$SS0" "$FENCE_NEW_TRADDR" "$UUID1" optimized
	host_wait_ana 0 "$SS0" "$FENCE_OLD_TRADDR" "$UUID1" inaccessible
	check_sha0 "after the second cut, through the new primary"

	ctl_ok ns delete --nqn "$FENCE_SS" --idx 1
	assert_field "$CTL_OUT" '.ns_id' "$FENCE_NS3_ID" "DeleteNamespaceReply.ns_id"
	ctl_ok ss delete --nqn "$FENCE_SS"
	ctl_ok td delete --name "$TD_FENCE"
	assert_field "$CTL_OUT" '.td_id' "$FENCE_TD_ID" "DeleteThinDeviceReply.td_id"
	ctl_ok td list
	assert_field "$CTL_OUT" '.name_to_td | length' 1 \
		"only $TD0 is left for the teardown"
	assert_eq "$(worker_failover_cnt)" "$((CUT_FO_BEFORE + 1))" \
		"one failover for the second cut, and no other"
}

# cut_h1_bdev_found is true once host1 holds the bdev of f0's namespace, which
# it leaves in FENCE_BDEV: <ctrlr>n1 over FENCE_SS, as SPDK's host names a
# namespace's bdev <ctrlr>n<nsid>; its uuid is no match, since the host gives
# the bdev the namespace's NGUID as its uuid where it has one
# (module/bdev/nvme/bdev_nvme.c nbdev_create), not the namespace's UUID.
cut_h1_bdev_found() {
	local out
	out=$(ls_rpc host1 bdev_get_bdevs 2>/dev/null) || return 1
	CUT_H1_BDEVS=$(printf '%s' "$out" | "$JQ" -c '[.[] | {name, uuid}]' 2>/dev/null)
	FENCE_BDEV=$(printf '%s' "$out" | "$JQ" -r --arg n "${FENCE_CTRLR}n1" --arg s "$FENCE_SS" \
		'[.[] | select(.name == $n and
		      any(.driver_specific.nvme[]?; .trid.subnqn == $s and (.ns_data.id // 1) == 1))
		  | .name] | first // empty')
	[ -n "$FENCE_BDEV" ]
}

# cut_h1_bdev_found_or_log is the wait's predicate: cut_h1_bdev_found, and
# host1's bdevs logged when they change (CUT_H1_BDEVS: name and uuid each).
CUT_H1_BDEVS_LOGGED=""
cut_h1_bdev_found_or_log() {
	cut_h1_bdev_found && return 0
	if [ "$CUT_H1_BDEVS" != "$CUT_H1_BDEVS_LOGGED" ]; then
		CUT_H1_BDEVS_LOGGED=$CUT_H1_BDEVS
		log "  host1's bdevs: ${CUT_H1_BDEVS:-unread}"
	fi
	return 1
}

# cut_h1_write_send sends host1's write of block <k> with seed FENCE_SEED_BASE
# + k, async: FENCE_IO_ID is its id, FENCE_T_SENT the lane-clock instant.
cut_h1_write_send() { # <k>
	local out
	FENCE_K=$1
	FENCE_SEED=$((FENCE_SEED_BASE + $1))
	FENCE_IO_RES=""
	FENCE_T_SENT=$(ls_now) || die "the lane's clock could not be read"
	out=$(ls_rpc host1 dnvtest_io "$(ls_json bdev "$FENCE_BDEV" op write -- \
		"{\"offset_blocks\":$1,\"num_blocks\":1,\"seed\":$FENCE_SEED,\"async\":true,\"timeout_ms\":0}")") ||
		die "host1: sending the write of block $1 failed"
	FENCE_IO_ID=$(jq_of "$out" '.id')
	case "$FENCE_IO_ID" in
	'' | null | *[!0-9]*) die "host1: dnvtest_io answered '$out', no IO id" ;;
	esac
}

# cut_h1_write_poll reads the write's status once: false once it has ended,
# its result in FENCE_IO_RES (dnvtest_io_status gives a finished result once,
# so it is kept); true while it is in flight.
cut_h1_write_poll() {
	local out
	[ -z "$FENCE_IO_RES" ] || return 1
	out=$(ls_rpc host1 dnvtest_io_status "{\"id\":$FENCE_IO_ID}") ||
		die "host1: dnvtest_io_status of IO $FENCE_IO_ID failed"
	if [ "$(jq_of "$out" '.done')" = true ]; then
		FENCE_IO_RES=$out
		return 1
	fi
	return 0
}

# cut_h1_write_ended is the polling form of the write's end.
cut_h1_write_ended() {
	if [ -n "$FENCE_IO_RES" ]; then
		return 0
	fi
	! cut_h1_write_poll
}

# cut_h1_write_wait is true once the write has ended within <secs>.
cut_h1_write_wait() { # <secs>
	local t=$((SECONDS + $1))
	while [ "$SECONDS" -le "$t" ]; do
		cut_h1_write_ended && return 0
		sleep 0.2
	done
	return 1
}

# cut_h1_write_sync is one write of block <k> waited for: true when it
# succeeded within WAIT_SHORT.
cut_h1_write_sync() { # <k>
	cut_h1_write_send "$1"
	cut_h1_write_wait "$WAIT_SHORT" || return 1
	[ "$(jq_of "$FENCE_IO_RES" '.status')" = success ]
}

# cut_h1_verify reads f0's first <n> blocks and the 16 after them through
# host1 (dnvtest_io reads of at most 1024 blocks): block k reads seed
# FENCE_SEED_BASE + k, and every block after the last write reads zeros.
cut_h1_verify() { # <n>
	local off cnt out bad total=$(($1 + 16))
	for ((off = 0; off < total; off += cnt)); do
		cnt=$((total - off))
		[ "$cnt" -le 1024 ] || cnt=1024
		out=$(ls_rpc host1 dnvtest_io "$(ls_json bdev "$FENCE_BDEV" op read -- \
			"{\"offset_blocks\":$off,\"num_blocks\":$cnt}")") ||
			die "host1: reading f0's blocks $off+$cnt failed"
		[ "$(jq_of "$out" '.status')" = success ] ||
			die "host1: the read of f0's blocks $off+$cnt answered $out"
		bad=$(printf '%s' "$out" | "$JQ" -r --argjson n "$1" \
			--argjson base "$FENCE_SEED_BASE" \
			'[.runs[] as [$s, $c, $v] | range($s; $s + $c) as $l
			  | select($v != (if $l < $n then $base + $l else 0 end))
			  | "block \($l) reads \($v)"] | .[:8] | join(", ")')
		[ -z "$bad" ] ||
			die "host1 through the new primary: $bad (want seed" \
				"$FENCE_SEED_BASE + k for every block below $1, zeros after)"
	done
	log "  host1 reads back all $1 blocks it wrote, the held write's among" \
		"them, and zeros after them"
}

# --- step 11: the primary cut from the disk nodes alone ---------------------
#
# A primary that loses its disk nodes while the standby still reaches them
# (architecture.md, Failover). The primary's controller node is cut from the
# NVMe/TCP listener of every disk node, both ways, by two rules of the
# suite's table that go in at one instant (ls_nft_cut_from) and match the
# node's address, which its leg controllers carry as their source
# (ls_cn_agent_start); the rules drop packets, so the cut node sees silence
# and no refusal. Nothing else is cut: the worker reaches every agent, the
# old primary's among them, the hosts reach both controller nodes, and the
# standby reaches the disk nodes. The worker must fail the pool over to the
# standby while the cut stands, the disk nodes must admit the new term's
# host alone, and the new primary must build its stack and serve its term
# through them; host0's writer to new clusters, each write followed by an
# fsync, runs across the cut and loses nothing. The old primary's agent stays
# reachable, so the worker's demotion hold may end by its report or by its
# timer, which the stage does not judge; its teardown runs during the cut,
# against leg peers that do not answer, and may end only once the cut is
# off, so the stage waits for its standby shape after that, with the
# stack's wait. A failed stage leaves its rules to the suite's table, which
# the exit path deletes. Each write of the writer must map a new cluster,
# which a pool's stripe unit allows only at its store cluster, as at most
# REACT_SLICE_CAP slices: a wider run leaves the stage out.

# dncut_hits reads into DNCUT_HITS the packets each of the stage's two rules
# dropped, "<from the old primary's address> <to it>" (ls_nft_hits, in the
# rules' order); false when the listing did not answer or does not show both
# rules.
dncut_hits() {
	local out a b
	out=$(ls_nft_hits dncut 2>/dev/null) || return 1
	a=$(printf '%s\n' "$out" | sed -n 1p)
	b=$(printf '%s\n' "$out" | sed -n 2p)
	case "$a" in
	'' | *[!0-9]*) return 1 ;;
	esac
	case "$b" in
	'' | *[!0-9]*) return 1 ;;
	esac
	DNCUT_HITS="$a $b"
}

# dncut_rules_hit is true once the rule that drops the old primary's packets
# to the disk nodes' listeners has dropped one: the cut meets traffic.
dncut_rules_hit() {
	dncut_hits || return 1
	[ "${DNCUT_HITS%% *}" -gt 0 ]
}

# dncut_both_hit is true once both rules have dropped a packet: the old
# primary's to the listeners, and the disk nodes' back to it.
dncut_both_hit() {
	dncut_hits || return 1
	[ "${DNCUT_HITS%% *}" -gt 0 ] && [ "${DNCUT_HITS##* }" -gt 0 ]
}

# dncut_legs_of prints "<n> <m> <sources>" of controller node <v>'s dnv_tgt
# (bdev_nvme_get_controllers): its leg controllers of the pool, the names
# that hold -c9-<the pool's id>- (cn_leg_name); how many of them carry the
# node's address, CN_IP, as the source of every path (host.addr); and the
# source addresses its paths carry ("none" for a path that names none). It
# fails when the listing does not answer, so that no count rests on a read
# that failed.
dncut_legs_of() { # <v>
	local out
	out=$(cn_leg_ctrls "$1" 2>/dev/null) || return 1
	printf '%s' "$out" | "$JQ" -r --arg c "-c9-$(rc_sp_hex)-" --arg a "${CN_IP[$1]}" '
		[.[]? | select(.name | contains($c))] as $l
		| ([$l[] | .ctrlrs[]? | (.host.addr // "") | if . == "" then "none" else . end]
		   | unique | join(",")) as $seen
		| [$l[] | select(((.ctrlrs // []) | length) > 0
		                 and all(.ctrlrs[]; .host.addr == $a))] as $from
		| "\($l | length) \($from | length) \(if $seen == "" then "none" else $seen end)"'
}

cut_from_dns() {
	stage 11 "the primary cut from the disk nodes alone, the standby not: a takeover during the cut, no write lost, the old primary deposed"
	local settled old_role new_role old_ip new_ip listeners v k unit store_cl
	local deadline got n m seen iops mark_old mark_new tag ids recs bad
	local rc after max_ms l_fo l_served

	if [ "$SLICE_CNT" -gt "$REACT_SLICE_CAP" ]; then
		log "  the cut from the disk nodes is left out at $SLICE_CNT slices:" \
			"it runs on a pool of at most REACT_SLICE_CAP ($REACT_SLICE_CAP)" \
			"slices, whose stripe unit is its store cluster, so that each" \
			"write of its writer maps a new cluster"
		return 0
	fi

	# The pool the cut is about, as stage 10 reads it: a settled primary and
	# both cntlrs listed, the standby a failover candidate.
	sp_refresh
	sp_read_roles
	settled=$PRIMARY_CNTLR_ID
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the primary cntlr $settled to be settled before the cut from the disk nodes" \
		cntlr_field_is "$settled" settling false
	wait_all_listed "$WAIT_PROVISION" \
		"both cntlrs of $SP to be in its discovery records before the cut from the disk nodes"
	assert_eq "$PRIMARY_CNTLR_ID" "$settled" \
		"the primary is still the cntlr that settled"
	sp_totals
	DNCUT_OLD_ID=$PRIMARY_CNTLR_ID
	DNCUT_OLD_CN=$PRIMARY_CN
	DNCUT_OLD_TRADDR=$PRIMARY_TRADDR
	DNCUT_NEW_ID=$STANDBY_CNTLR_ID
	DNCUT_NEW_CN=$STANDBY_CN
	DNCUT_NEW_TRADDR=$STANDBY_TRADDR
	old_role=$(rc_cn_role "$DNCUT_OLD_CN")
	new_role=$(rc_cn_role "$DNCUT_NEW_CN")
	old_ip=${CN_IP[$DNCUT_OLD_CN]}
	new_ip=${CN_IP[$DNCUT_NEW_CN]}
	# Each write of the writer lands a store cluster after the one before,
	# a new cluster only while the stripe unit is the store's cluster (react
	# step 1's reason).
	unit=$(sp_field '.sp_conf.bdev_conf.stripe_conf.unit')
	store_cl=$(sp_field '.sp_conf.bdev_conf.store_conf.cluster_size')
	assert_eq "$unit" "$store_cl" \
		"the pool's stripe unit against its store cluster (each write of the stage's writer must map a new cluster)"
	deadline=$(sp_field '.sp_conf.bdev_conf.lease_conf.deadline_ms')
	assert_eq "$deadline" "$DEFAULT_DEADLINE_MS" \
		"the pool's leg deadline, common.DefaultDeadlineMs (the Connect bound of its leg attaches)"
	log "  the cut is about primary cntlr $DNCUT_OLD_ID on cn$DNCUT_OLD_CN" \
		"($old_ip); the standby cntlr $DNCUT_NEW_ID on cn$DNCUT_NEW_CN" \
		"($new_ip) still reaches the disk nodes and must take the role"

	# Every leg controller of the pool on the primary's dnv_tgt leaves from
	# the node's address, which is what the rules match.
	got=$(dncut_legs_of "$DNCUT_OLD_CN") ||
		die "cn$DNCUT_OLD_CN: bdev_nvme_get_controllers did not answer before the cut"
	read -r n m seen <<<"$got"
	if [ "$n" != "$SP_LEG_TOTAL" ] || [ "$m" != "$n" ]; then
		die "cn$DNCUT_OLD_CN's dnv_tgt lists $n leg controller(s) of $SP, $m" \
			"of them from $old_ip on every path (the sources its paths carry:" \
			"$seen); want $SP_LEG_TOTAL, every one from $old_ip: a cut of" \
			"$old_ip from the disk nodes would match nothing of those legs"
	fi
	log "  cn$DNCUT_OLD_CN's $n leg controller(s) of $SP leave from $old_ip"

	# The writer, at the stage's own rate, and the marks.
	iops=$FSYNC_IOPS
	FSYNC_IOPS=$DNCUT_IOPS
	react_fsync_volume
	CUT_FO_BEFORE=$(worker_failover_cnt)
	mark_old=$(rc_log_mark "$old_role" agent)
	mark_new=$(rc_log_mark "$new_role" agent)
	tag="dnv-e2e-cutoff-dncut-mark-$(hex16 "$CLUSTER_ID")"
	host_kmsg_mark 0 "$tag"
	react_fsync_start
	FSYNC_SPAN_LO=$(ls_now) || die "the lane's clock could not be read"

	# The cut: the old primary's address from every disk node's listener, in
	# one transaction.
	listeners=()
	for v in "${!DN[@]}"; do
		for ((k = 0; k < DNS_PER_VM; k++)); do
			listeners+=("${DN_IP[$v]}:$(dn_trsvcid "$k")")
		done
	done
	ls_nft_cut_from dncut "$old_ip" "${listeners[@]}" >/dev/null ||
		die "cutting $old_ip from the disk nodes' listeners failed: ${listeners[*]}"
	FSYNC_SPAN_HI=$(ls_now) || die "the lane's clock could not be read"
	log "  cn$DNCUT_OLD_CN ($old_ip) cut from ${#listeners[@]} disk node" \
		"listener(s) at $FSYNC_SPAN_HI (lane clock)"
	DNCUT_HITS=""
	wait_until "$WAIT_SHORT" \
		"the rule that drops cn$DNCUT_OLD_CN's packets to the disk nodes' listeners to drop one (a cut that matches nothing proves nothing)" \
		dncut_rules_hit

	# One failover, to the standby.
	REACT_ROLE_LAST=""
	wait_until "$WAIT_REACT" \
		"AR5 to move the primary role off cntlr $DNCUT_OLD_ID, cut from its disk nodes (primary_unhealthy ${THR_PRIMARY}s after its err_epoch, then the next pass)" \
		react_primary_moved "$DNCUT_OLD_ID"
	l_fo=$(ls_now) || die "the lane's clock could not be read"
	SP_JSON=$CTL_OUT
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$DNCUT_NEW_ID" \
		"AR5 elected the standby, the only candidate, which reaches the disk nodes"
	DNCUT_TERM=$(cut_term_of "$SP_JSON" "$DNCUT_NEW_ID")
	case "$DNCUT_TERM" in
	'' | *[!0-9]* | 0) die "the new primary's primary_revision reads '$DNCUT_TERM'" ;;
	esac
	wait_until "$WAIT_SHORT" "the worker to log the failover it applied" \
		cut_failover_logged
	assert_eq "$(worker_failover_cnt)" "$((CUT_FO_BEFORE + 1))" \
		"the worker applied exactly one failover for the cut from the disk nodes"
	ids=$(worker_last_failover)
	assert_eq "$ids" "$DNCUT_OLD_ID $DNCUT_NEW_ID" \
		"the worker's last failover record's old_cntlr_id and new_cntlr_id"
	log "  the failover was seen; the new term is $DNCUT_TERM"

	# While the cut stands: the fence of the new term on every leg, the old
	# primary's mirrors serving no more, both rules met, and the new primary's
	# stack built and serving through the disk nodes it reaches.
	RC_FENCE_LAST=""
	wait_until "$WAIT_PROVISION" \
		"every leg subsystem of $SP on the disk nodes to admit cntlr $DNCUT_NEW_ID's host of term $DNCUT_TERM alone" \
		rc_fence_admits "$DNCUT_TERM" "$DNCUT_NEW_ID"
	wait_until "$WAIT_SHORT" \
		"every mirror of $SP on cn$DNCUT_OLD_CN's dnv_tgt to stop serving (frozen, or its lease lost)" \
		rc_not_serving "$old_role"
	wait_until "$WAIT_SHORT" \
		"both rules of the cut to drop a packet: cn$DNCUT_OLD_CN's to the disk nodes' listeners, and theirs back to it" \
		dncut_both_hit
	log "  the cut dropped ${DNCUT_HITS%% *} packet(s) from $old_ip to the" \
		"listeners and ${DNCUT_HITS##* } back to it"
	sp_refresh
	sp_read_roles
	sp_totals
	stack_wait_reset
	# WAIT_BUILD: a whole stack from nothing, on a node that held no leg.
	wait_until "$WAIT_BUILD" \
		"the new primary cntlr $DNCUT_NEW_ID on cn$DNCUT_NEW_CN to build $SLICE_CNT slices, $SP_GRP_TOTAL groups and $((SP_LEG_TOTAL + SP_REPAIR_TOTAL)) legs and settle, the cut standing" \
		cut_new_primary_ready "$DNCUT_NEW_ID"
	wait_until "$WAIT_PROVISION" \
		"the new primary to build the volumes of $TD0 and $TD_FSYNC" \
		rc_volumes_ready "$DNCUT_NEW_ID" 2
	ops_level_want READWRITE
	LEVEL_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the new primary to report the cn role's READWRITE shape, subsystem and namespace rows included" \
		cntlr_level_ready "$DNCUT_NEW_ID"
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the new primary to serve term $DNCUT_TERM (its term_served), the cut standing" \
		rc_term_served "$DNCUT_NEW_ID" "$DNCUT_TERM"
	l_served=$(ls_now) || die "the lane's clock could not be read"
	got=$(dncut_legs_of "$DNCUT_NEW_CN") ||
		die "cn$DNCUT_NEW_CN: bdev_nvme_get_controllers did not answer"
	read -r n m seen <<<"$got"
	if [ "$n" != "$SP_LEG_TOTAL" ] || [ "$m" != "$n" ]; then
		die "the new primary's dnv_tgt on cn$DNCUT_NEW_CN lists $n leg" \
			"controller(s) of $SP, $m of them from $new_ip on every path (the" \
			"sources its paths carry: $seen); want $SP_LEG_TOTAL, every one" \
			"from its own address $new_ip"
	fi
	recs=$(rc_tgt_rpcs "$new_role" agent "$mark_new" bdev_nvme_attach_controller)
	n=$(printf '%s\n' "$recs" | "$JQ" -s -r 'length')
	assert_ge "$n" "$SP_LEG_TOTAL" \
		"the new primary's bdev_nvme_attach_controller calls since the stage's mark (one for each leg at least)"
	bad=$(printf '%s\n' "$recs" | "$JQ" -s -r --arg a "$new_ip" \
		--argjson t "$((DEFAULT_DEADLINE_MS * 1000))" \
		'[.[] | select(.params.hostaddr != $a or .params.fabrics_connect_timeout_us != $t)
		  | "\(.params.name): hostaddr \(.params.hostaddr // "none"), fabrics_connect_timeout_us \(.params.fabrics_connect_timeout_us // "none")"]
		 | .[:4] | join("; ")')
	[ -z "$bad" ] ||
		die "attaches of the new primary that carry no source address $new_ip" \
			"or no Connect bound of the pool's leg deadline" \
			"($((DEFAULT_DEADLINE_MS * 1000)) us): $bad"
	log "  the new primary's $SP_LEG_TOTAL leg controller(s) leave from" \
		"$new_ip; its $n attach(es) carry hostaddr $new_ip and" \
		"fabrics_connect_timeout_us $((DEFAULT_DEADLINE_MS * 1000))"
	host_wait_ana 0 "$SS0" "$DNCUT_NEW_TRADDR" "$UUID1" optimized
	host_wait_ana 0 "$SS0" "$DNCUT_NEW_TRADDR" "$UUID_FSYNC" optimized
	log "  $(ls_pause "cutoff: the cut from the disk nodes to the failover seen" \
		"$FSYNC_SPAN_HI" "$l_fo")"
	log "  $(ls_pause "cutoff: the cut from the disk nodes to the new primary serving its term" \
		"$FSYNC_SPAN_HI" "$l_served")"

	# host0's writer: no failed write, every acknowledged write and every
	# write in flight at the cut read back, writes after the cut completed.
	react_fsync_judge
	rc=$(swrite_stat_field "$FSYNC_OUT" rc)
	assert_eq "$rc" 0 \
		"host0's fsync writer's exit status across the cut (a failed write or fsync stops its job with 1)"
	after=$(swrite_stat_field "$FSYNC_JUDGE" after)
	after=${after%/*}
	case "$after" in
	'' | *[!0-9]*) die "the fsync writer's judge reads after='$after': $FSYNC_JUDGE" ;;
	esac
	assert_ge "$after" 1 \
		"writes of host0's fsync writer begun after the cut, each completed (and read back)"
	max_ms=$(swrite_stat_field "$FSYNC_JUDGE" max_ms)
	case "$max_ms" in
	'' | *[!0-9]*) die "the fsync writer's judge reads max_ms='$max_ms': $FSYNC_JUDGE" ;;
	esac
	assert_ge "$max_ms" "$DEFAULT_LEASE_MS" \
		"host0's longest write or fsync across the cut, in ms (a job that met the cut waits out the failover, at least a lease; a write that missed it waits none)"
	log "  $(ls_pause "cutoff: host0's longest write or fsync across the cut from the disk nodes" \
		0 "$(awk -v m="$max_ms" 'BEGIN { printf "%.3f", m / 1000 }')")"
	host_kmsg_clean 0 "$tag" "across the cut from the disk nodes"
	check_sha0 "after the takeover from the primary cut from its disk nodes"

	# The cut off, then the old primary as a deposed primary.
	dncut_hits || DNCUT_HITS="unread unread"
	log "  the cut dropped ${DNCUT_HITS%% *} packet(s) from $old_ip and" \
		"${DNCUT_HITS##* } to it in all"
	ls_nft_undo dncut >/dev/null || die "taking the cut from the disk nodes off failed"
	sp_refresh
	sp_read_roles
	sp_totals
	stack_wait_reset
	# WAIT_BUILD: its teardown ran against leg peers that did not answer.
	wait_until "$WAIT_BUILD" \
		"the old primary cntlr $DNCUT_OLD_ID to tear its stack down and hold the standby shape" \
		standby_shape_ready
	assert_eq "$STANDBY_WAIT_ID" "$DNCUT_OLD_ID" \
		"the standby that shape belongs to is the old primary"
	setup_assert_standby "$CTL_OUT"
	wait_until "$WAIT_PROVISION" \
		"cn$DNCUT_OLD_CN's dnv_tgt to hold no mirror, concat or store of $SP" \
		rc_cn_pool_stack_gone "$old_role"
	# The deposed teardown wrote nothing to a leg and served nothing, in the
	# calls the agent logged since the stage's mark: no orderly stop of a
	# mirror, every store unloaded with abandon and at least one so (the
	# teardown is in the records read), no listener set optimized.
	recs=$(rc_tgt_rpcs "$old_role" agent "$mark_old" dnv_mirror_stop \
		bdev_lvol_unload_lvstore nvmf_subsystem_listener_set_ana_state)
	n=$(printf '%s\n' "$recs" | "$JQ" -s -r \
		'[.[] | select(.method == "dnv_mirror_stop")] | length')
	assert_eq "$n" 0 \
		"orderly stops of a mirror (dnv_mirror_stop) in the old primary's teardown (a deposed primary writes no leg)"
	n=$(printf '%s\n' "$recs" | "$JQ" -s -r \
		'[.[] | select(.method == "bdev_lvol_unload_lvstore"
		              and (.params.abandon != true))] | length')
	assert_eq "$n" 0 \
		"store unloads without abandon in the old primary's teardown"
	n=$(printf '%s\n' "$recs" | "$JQ" -s -r \
		'[.[] | select(.method == "bdev_lvol_unload_lvstore"
		              and .params.abandon == true)] | length')
	assert_ge "$n" 1 \
		"store unloads with abandon in the old primary's teardown (the teardown is in the records read)"
	n=$(printf '%s\n' "$recs" | "$JQ" -s -r \
		'[.[] | select(.method == "nvmf_subsystem_listener_set_ana_state"
		              and .params.ana_state == "optimized")] | length')
	assert_eq "$n" 0 \
		"listeners the deposed primary set optimized"
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the old primary's err_epoch to clear (a clean reply at the revision the worker drives, dnv-worker.md HL2)" \
		cntlr_field_is "$DNCUT_OLD_ID" err_epoch 0
	SP_JSON=$CTL_OUT
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$DNCUT_NEW_ID" \
		"the new primary keeps the role while the old one returns"
	host_wait_ana 0 "$SS0" "$DNCUT_OLD_TRADDR" "$UUID1" inaccessible
	host_wait_ana 0 "$SS0" "$DNCUT_OLD_TRADDR" "$UUID_FSYNC" inaccessible

	react_fsync_remove
	FSYNC_IOPS=$iops
	ctl_ok td list
	assert_field "$CTL_OUT" '.name_to_td | length' 1 \
		"only $TD0 is left for the teardown"
	assert_jq "$CTL_OUT" ".name_to_td | has(\"$TD0\")" "and it is $TD0"
	assert_eq "$(worker_failover_cnt)" "$((CUT_FO_BEFORE + 1))" \
		"one failover for the cut from the disk nodes, and no other"
}

# --- the election by reach --------------------------------------------------
#
# A standby's check read dials the NVMe/TCP listener of every leg of its
# request (cnagent.md CN60) and lists the legs it does not reach; the worker
# passes over a standby that reaches no leg of a group, or fewer legs than
# another candidate, while another stands (dnv-worker.md AR5). The stage cuts
# the standby with the smallest id, S, from one disk node machine, kills the
# primary's node, and the election takes the third cntlr, T.

# REACH_STATUS_LAST is the last standby-row reading reach_status_names
# logged.
REACH_STATUS_LAST=""

# reach_unreached prints cntlr <id>'s unreached_leg_id_list, ascending, one
# id a word, from its `cntlr inspect` reply; 1 when the read failed.
reach_unreached() { # <cntlr id>
	ca_inspect "$1" || return 1
	jq_of "$CTL_OUT" \
		'[(.cntlr_info.unreached_leg_id_list // [])[] | tonumber] | sort | map(tostring) | join(" ")'
}

# reach_lists is true once cntlr <id>'s unreached legs read <want> (ids
# ascending, one a word; "" for none).
reach_lists() { # <cntlr id> <want>
	local got
	got=$(reach_unreached "$1") || return 1
	if [ "cntlr $1 unreached [$got]" != "$CNTLR_FIELD_LAST" ]; then
		CNTLR_FIELD_LAST="cntlr $1 unreached [$got]"
		log "  $CNTLR_FIELD_LAST (want [$2])"
	fi
	[ "$got" = "$2" ]
}

# reach_status_rows prints the cntlr ids of the status read's rows of kind
# STATUS_KIND_STANDBY of $SP, ascending, one a word; 1 when the read failed.
reach_status_rows() {
	ctl_try cluster get-status --json || return 1
	# shellcheck disable=SC2016 # jq's own variable
	printf '%s' "$CTL_OUT" | "$JQ" -r --arg sp "$SP" \
		'[(.row_list // [])[] | select(.sp_name == $sp and .kind == "STATUS_KIND_STANDBY") | .cntlr_id | tonumber] | unique | map(tostring) | join(" ")'
}

# reach_status_names is true once the status read's standby rows of $SP name
# exactly <want> ("" for none).
reach_status_names() { # <want>
	local got
	got=$(reach_status_rows) || return 1
	if [ "[$got]" != "$REACH_STATUS_LAST" ]; then
		REACH_STATUS_LAST="[$got]"
		log "  $SP's standby rows of the status read name cntlr(s) [$got] (want [$1])"
	fi
	[ "$got" = "$1" ]
}

# reach_logged is true once the worker's log, after line <mark>, holds a
# record <msg> that names cntlr <id>, by its cntlr_id or among its
# cntlr_ids.
reach_logged() { # <mark> <msg> <cntlr id>
	local lines
	lines=$(ssh_cp "tail -n +$(($1 + 1)) $(worker_log) |
		grep -F '\"msg\":\"$2\"' || [ \$? -eq 1 ]") || return 1
	[ -n "$lines" ] || return 1
	[ "$(printf '%s\n' "$lines" | "$JQ" -R -r --argjson id "$3" \
		'fromjson? // empty | select(.cntlr_id == $id or ([.cntlr_ids[]?] | index($id) != null)) | 1' |
		grep -c . || true)" -ge 1 ]
}

cut_standby_reach() {
	stage 12 "the standby with the smallest id is cut from a disk node; the primary dies; the election passes it over and the pool serves from the other standby"
	local idle idleaddr p s t s_cn p_cn p_role v k listeners legs_v wmark
	local legs_per_grp tag pos traddr_t ctrl_t term_t fo_before ids hits

	if [ "$SLICE_CNT" -gt "$REACT_SLICE_CAP" ]; then
		log "  the election by reach is left out at $SLICE_CNT slices: it" \
			"runs on a pool of at most REACT_SLICE_CAP ($REACT_SLICE_CAP)" \
			"slices"
		return 0
	fi

	# 1. A third cntlr on the idle controller node, as the ops case adds one.
	sp_refresh
	sp_read_roles
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" \
		"the primary cntlr $PRIMARY_CNTLR_ID to be settled before the election by reach" \
		cntlr_field_is "$PRIMARY_CNTLR_ID" settling false
	wait_all_listed "$WAIT_PROVISION" \
		"both cntlrs of $SP to be in its discovery records before the third"
	[ "$IDLE_CN" -ge 0 ] ||
		die "the third cntlr needs a controller node with no cntlr of $SP: the lane runs three"
	idle=$IDLE_CN
	idleaddr=$(cn_addr "$idle")
	ctl_ok sp set-cntlid-slots --slots 0,1,2
	ctl_ok cntlr create --slot 2 --cn-white "$idleaddr"
	t=$(jq_of "$CTL_OUT" '.cntlr_id')
	case "$t" in
	'' | *[!0-9]* | 0) die "cntlr create returned cntlr_id '$t'" ;;
	esac
	sp_refresh
	sp_read_roles
	assert_field "$SP_JSON" '.cntlr_list | length' "$((CNTLR_CNT + 1))" \
		"the pool has a third cntlr"
	p=$PRIMARY_CNTLR_ID
	s=""
	for k in "${!CNTLR_IDS[@]}"; do
		[ "${CNTLR_IDS[$k]}" != "$p" ] && [ "${CNTLR_IDS[$k]}" != "$t" ] &&
			s=${CNTLR_IDS[$k]}
	done
	[ -n "$s" ] || die "no original standby of $SP beside the primary $p and the new cntlr $t"
	[ "$s" -lt "$t" ] || die "the original standby $s has no smaller id than the new cntlr $t"
	pos=-1
	for k in "${!CNTLR_IDS[@]}"; do
		[ "${CNTLR_IDS[$k]}" = "$t" ] && pos=$k
	done
	traddr_t=${CNTLR_TRADDRS[$pos]}
	s_cn=""
	for k in "${!CNTLR_IDS[@]}"; do
		[ "${CNTLR_IDS[$k]}" = "$s" ] && s_cn=$(cn_vm_of_addr "${CNTLR_ADDRS[$k]}")
	done
	p_cn=$PRIMARY_CN
	p_role=$(rc_cn_role "$p_cn")
	wait_until "$WAIT_BUILD" \
		"the third cntlr $t on cn$idle to report the standby's shape" \
		ops_standby_ready "$t" "$NS1_ID"
	wait_all_listed "$WAIT_PROVISION" \
		"all $((CNTLR_CNT + 1)) cntlrs of $SP to be in its discovery records"
	disc_want_of_sp "$SS0"
	DISC_LAST=""
	wait_until "$WAIT_HOST" \
		"the cdc to advertise all $((CNTLR_CNT + 1)) cntlr transports of $SS0 to host0" \
		host_disc_is 0
	wait_ns_exported_all "$SS0" "$SS0_ID" "$NS1_ID"
	host_connect_all 0 "$SS0"
	connect_added_ctrl 0 "$SS0" "$traddr_t"
	wait_until "$WAIT_HOST" "host0's path to the third cntlr ($traddr_t) to go live" \
		host_path_live 0 "$SS0" "$traddr_t"
	ctrl_t=$(host_ctrl 0 "$SS0" "$traddr_t")
	log "  P is the primary cntlr $p on cn$p_cn, S the standby $s on cn$s_cn," \
		"T the new cntlr $t on cn$idle"

	# 2. The marks.
	fo_before=$(worker_failover_cnt)
	CUT_FO_BEFORE=$fo_before
	wmark=$(worker_log_mark)
	tag="dnv-e2e-cutoff-reach-mark-$(hex16 "$CLUSTER_ID")"
	host_kmsg_mark 0 "$tag"

	# 3. The cut: S's address from every listener of one disk node machine
	# that holds a leg of the pool.
	v=""
	for k in "${!DN[@]}"; do
		legs_v=$(sp_field "[$SP_LEG_PATH | select(.side_list[0].nvme_tr_conf.tr_addr == \"${DN_IP[$k]}\") | .leg_id | tonumber] | sort | map(tostring) | join(\" \")")
		if [ -n "$legs_v" ]; then
			v=$k
			break
		fi
	done
	[ -n "$v" ] || die "no disk node machine holds a leg of $SP"
	legs_per_grp=$(sp_field "[$SP_GRP_PATH | .leg_list | length] | max")
	listeners=()
	for ((k = 0; k < DNS_PER_VM; k++)); do
		listeners+=("${DN_IP[$v]}:$(dn_trsvcid "$k")")
	done
	ls_nft_cut_from "reach-dn$v" "${CN_IP[$s_cn]}" "${listeners[@]}" >/dev/null ||
		die "cutting cn$s_cn from dn machine $v's listeners failed: ${listeners[*]}"
	log "  cn$s_cn (${CN_IP[$s_cn]}) cut from ${#listeners[@]} listener(s) of" \
		"dn machine $v, which holds leg(s) $legs_v of $SP"
	wait_until "$WAIT_SHORT" \
		"the rule that drops cn$s_cn's packets to dn machine $v to drop one (S's dials meet it)" \
		reach_rule_hit "reach-dn$v"

	# 4. S read as reaching too little, by the status read and the worker.
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_REACT" \
		"cntlr $s to list the legs of dn machine $v unreached" \
		reach_lists "$s" "$legs_v"
	REACH_STATUS_LAST=""
	wait_until "$WAIT_REACT" \
		"a status row of kind STATUS_KIND_STANDBY to name cntlr $s" \
		reach_status_names "$s"
	if [ "$legs_per_grp" -le 1 ]; then
		wait_until "$WAIT_REACT" \
			"the worker's 'standby reaches no leg' record to name cntlr $s" \
			reach_logged "$wmark" "standby reaches no leg" "$s"
	else
		wait_until "$WAIT_REACT" \
			"the worker's 'standby passed over for unreached legs' record to name cntlr $s" \
			reach_logged "$wmark" "standby passed over for unreached legs" "$s"
	fi
	sp_refresh
	assert_eq "$(cntlr_field_of "$SP_JSON" "$s" err_epoch)" 0 \
		"S's err_epoch: no health rule reads what it reaches"

	# 5. The primary's node dies.
	ls_node_kill "$p_role" >/dev/null ||
		die "cn$p_cn: the kill of every process of its node failed"
	log "  every process of cn$p_cn, P's node, killed"

	# 6. The role moves to T, not S.
	REACT_ROLE_LAST=""
	wait_until "$WAIT_REACT" \
		"AR5 to move the primary role off cntlr $p, whose node is dead" \
		react_primary_moved "$p"
	SP_JSON=$CTL_OUT
	sp_read_roles
	assert_eq "$PRIMARY_CNTLR_ID" "$t" \
		"AR5 elected T, the standby that reaches every leg, and passed S over"
	wait_until "$WAIT_SHORT" "the worker to log the failover it applied" \
		cut_failover_logged
	assert_eq "$(worker_failover_cnt)" "$((fo_before + 1))" \
		"the worker applied exactly one failover for the dead primary"
	ids=$(worker_last_failover)
	assert_eq "$ids" "$p $t" \
		"the worker's last failover record's old_cntlr_id and new_cntlr_id"
	term_t=$(cut_term_of "$SP_JSON" "$t")
	sp_totals
	stack_wait_reset
	wait_until "$WAIT_BUILD" \
		"the new primary cntlr $t to build its stack and settle, S still cut" \
		cut_new_primary_ready "$t"
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" "the new primary to serve term $term_t" \
		rc_term_served "$t" "$term_t"
	host_wait_ana 0 "$SS0" "$traddr_t" "$UUID1" optimized
	check_sha0 "after the election passed the cut standby over"
	host_kmsg_clean 0 "$tag" "across the election by reach"

	# 7. The cut off: S reaches its legs again.
	hits=$(ls_nft_hits "reach-dn$v" | tr '\n' ' ')
	log "  the cut of cn$s_cn dropped ${hits:-no} packet(s) (from it, to it)"
	ls_nft_undo "reach-dn$v" >/dev/null || die "taking the cut of cn$s_cn off failed"
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_REACT" "cntlr $s to list no unreached leg" \
		reach_lists "$s" ""
	REACH_STATUS_LAST=""
	wait_until "$WAIT_REACT" "the status read to hold no STATUS_KIND_STANDBY row" \
		reach_status_names ""
	if [ "$legs_per_grp" -le 1 ]; then
		wait_until "$WAIT_REACT" \
			"the worker's 'standby reaches its legs again' record to name cntlr $s" \
			reach_logged "$wmark" "standby reaches its legs again" "$s"
	fi

	# 8. P's node back: a standby with no health epoch.
	ls_node_restart "$p_role" >/dev/null ||
		die "cn$p_cn: starting its node's processes again failed"
	if ! ls_alive "$p_role" agent 2>/dev/null; then
		ls_restart "$p_role" agent >/dev/null ||
			die "cn$p_cn: starting its agent again failed"
	fi
	wait_until "$WAIT_BUILD" "cntlr $p to hold the standby shape" \
		ops_standby_ready "$p" "$NS1_ID"
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" "cntlr $p's err_epoch to clear" \
		cntlr_field_is "$p" err_epoch 0

	# 9. Back to two cntlrs: T's planned handover to the smallest healthy
	# standby, then T deleted and host0's path to it cleaned up.
	ctl_ok cntlr set-enabled --id "$t" --enabled=false
	wait_until "$WAIT_PROVISION" "another cntlr of $SP to be its primary and serve its term" \
		copy_new_primary "$t"
	sp_refresh
	sp_read_roles
	log "  the handover gave the role to cntlr $PRIMARY_CNTLR_ID"
	# The gateway deletes no cntlr whose handover has not ended: its phase
	# moves on once the worker reads the new primary's term served and the
	# FLIP's report of T (dnv-worker.md RW22).
	CNTLR_FIELD_LAST=""
	wait_until "$WAIT_PROVISION" \
		"cntlr $t's handover to end (release_phase RELEASE_PHASE_NONE)" \
		cntlr_field_is "$t" release_phase RELEASE_PHASE_NONE
	ctl_ok cntlr delete --id "$t"
	sp_refresh
	sp_read_roles
	assert_field "$SP_JSON" '.cntlr_list | length' "$CNTLR_CNT" \
		"the pool is back to its $CNTLR_CNT cntlrs"
	host_wait_path_not_live 0 "$SS0" "$traddr_t" "$ctrl_t" \
		"cntlr $t is gone and cn$idle's agent removes the subsystem that carried this path" \
		"$WAIT_PROVISION"
	ssh_host_ok 0 "timeout 30 nvme disconnect -d $ctrl_t >/dev/null 2>&1 || true"
	wait_until "$WAIT_HOST" "host0 to stop holding a path for the deleted cntlr $t" \
		host_path_is_none 0 "$SS0" "$traddr_t"
	check_sha0 "after the third cntlr handed its role over and was deleted"
}

# reach_rule_hit is true once the first counting rule of <tag> (packets from
# the cut address to the listeners) dropped one.
reach_rule_hit() { # <tag>
	local n
	n=$(ls_nft_hits "$1" | head -n 1)
	case "$n" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$n" -gt 0 ]
}

case_cutoff() {
	CASE=cutoff
	cut_snapshot
	cut_target
	cut_stas_up
	cut_loop_start
	cut_stop_primary
	cut_resume
	cut_cont_primary
	cut_etcd_outage
	cut_stas_down
	cut_drop_target
	cut_fence_writer
	cut_from_dns
	cut_standby_reach
	cut_fence_rounds
	case_finish
}

# --- the fence rounds of the case's failovers -------------------------------
#
# Each failover of the case's pool, and each planned handover, runs the
# worker's fence round over every side of the pool at once (dnv-worker.md
# RW24): it ends once every side the round waits for has shown its fence
# confirmed at the round's term and host, or by its bound of
# FENCE_ROUND_INTERVALS cntlr_intervals. The worker's `sp fence round ended`
# records of the pool since stage 00 must name one term per failover or
# handover the worker applied since then, a term of its own each (a term may
# have one more round: the coordinator's own first fan-out runs one, RW24, as
# after the worker's rejoin of stage 07), and each must name no side not
# confirmed (side_cnt 0) and no side the round did not wait for as its
# latest check round got no answer (unanswered_cnt 0): every disk node of
# this case answers. Stage 11's round, when the stage runs, removes a host
# whose connections the cut silenced, and is held to the same, as are stage
# 12's failover and handover.
cut_fence_rounds() {
	stage 13 "the fence rounds of the case's failovers and handovers ended by the disk nodes' confirmations"
	local lines n=0 side unans wait term terms="" max=0 fos

	lines=$(ssh_cp "tail -n +$((CUT_LOG_MARK + 1)) $(worker_log) |
		grep -F '\"msg\":\"sp fence round ended\"' || [ \$? -eq 1 ]") ||
		die "cannot read the fence round records in $(worker_log) on $CP_IP"
	lines=$(printf '%s\n' "$lines" | "$JQ" -R -r --argjson sp "$SP_ID" \
		'fromjson? // empty | select(.sp_id == $sp) |
		"\(.side_cnt) \(.unanswered_cnt // 0) \(.wait_ms) \(.term // 0)"') ||
		die "cannot parse the fence round records"
	while read -r side unans wait term; do
		[ -n "$side" ] || continue
		n=$((n + 1))
		[ "$side" = 0 ] || die "a fence round of $SP at term $term ended by" \
			"its bound after ${wait} ms with $side side(s) not shown fenced" \
			"($unans not waited for)"
		[ "$unans" = 0 ] || die "a fence round of $SP did not wait for" \
			"$unans side(s) whose check round got no answer, though every" \
			"disk node of the case answers"
		case "$term" in
		'' | 0 | *[!0-9]*) die "a fence round of $SP names the term '$term'" ;;
		esac
		[ "$wait" -le "$max" ] || max=$wait
		case " $terms " in
		*" $term "*)
			# The coordinator's own first fan-out runs a round of the term
			# it finds (dnv-worker.md RW24), as the worker's does after its
			# rejoin of stage 07.
			log "  a fence round at term $term ended after ${wait} ms, again:" \
				"a coordinator's first fan-out"
			continue
			;;
		esac
		terms="$terms $term"
		log "  a fence round at term $term ended after ${wait} ms"
	done <<<"$lines"
	fos=$(ssh_cp "tail -n +$((CUT_LOG_MARK + 1)) $(worker_log) |
		grep -cE '\"msg\":\"reaction applied\".*\"kind\":\"(failover|handover)\"' ||
		[ \$? -eq 1 ]") ||
		die "cannot count the failovers and handovers in $(worker_log) on $CP_IP"
	case "$fos" in
	'' | *[!0-9]*) die "the worker log's failover and handover count since stage 00 read '$fos'" ;;
	esac
	[ "$fos" -ge 1 ] || die "no failover of the worker since stage 00"
	# shellcheck disable=SC2086 # the terms, one word each
	set -- $terms
	assert_eq "$#" "$fos" \
		"the terms of 'sp fence round ended' records of $SP since stage 00, one per failover or handover"
	log "  $n fence round(s) of $SP over $# term(s), the longest ${max} ms, every" \
		"one by the disk nodes' confirmations"
}

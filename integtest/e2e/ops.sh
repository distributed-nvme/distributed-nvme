#!/usr/bin/env bash
#
# ops.sh — the end-to-end suite's ops case (e2e_integtest.md): its state, its
# steps and the functions only this case calls, and the lane helpers the ops
# and copy cases share (prefixed ca_). Sourced, never run, by
# integtest/e2e_test.sh, after lib.sh, setup.sh and smoke.sh; the rules of the
# suite, its constants and its state are in that driver's header, which also
# lists the parts and what each holds.

# ---------------------------------------------------------------------------
# The lane helpers of the ops and copy cases
# ---------------------------------------------------------------------------
#
# The pool's objects are read from the gateway's typed rows (cntlr inspect,
# sp inspect-side, dn inspect, cn inspect) and from the RPC listings of the
# nodes' dnv_tgt processes (integtest/lanesuite.sh, ls_rpc); what an agent did
# is read from its log, where every mutating JSON-RPC call is one record
# "tgt rpc" with its method and params (agent/tgt/client.go). host1 is an SPDK
# host process (a test-build dnv_tgt): it attaches the pool's subsystems with
# bdev_nvme and reads, writes and checks blocks through the dnvtest RPCs
# (dataplane/app/dnv_tgt/dnvtest.h): a block written with a seed carries its
# LBA, its seed and a checksum, and a journal of what was written lets
# dnvtest_verify name every block that is lost, older than written, or
# garbage.

# The jq paths of every group, leg and side of a `sp get` reply.
CA_GRPS='.slice_list[] | (.meta_grp_list[], .data_grp_list[])'
CA_LEGS="$CA_GRPS | .leg_list[]"
CA_SIDES="$CA_LEGS | .side_list[]"

# The kinds and the prefix of the names the agents give the SPDK objects
# (common/name_fmt.go, common/constants.go DnvPrefix).
CA_DNV_PREFIX=dnv

# The lane role of a controller node or a disk node by its gRPC address, and
# the process of a disk node's agent: controller node v is the role cn<v>,
# disk node machine v the role dn<v> with its agent k the process agent<k>
# (integtest/e2e/lib.sh).
ca_cn_role() { # <cn addr_port>
	local v
	v=$(cn_vm_of_addr "$1")
	[ "$v" != none ] || die "no controller node of the run has the address $1"
	printf 'cn%s' "$v"
}

ca_dn_role() { # <dn addr_port>
	local v
	v=$(dn_vm_of_addr "$1")
	[ "$v" != none ] || die "no disk node of the run has the address $1"
	printf 'dn%s' "$v"
}

ca_dn_agent() { # <dn addr_port>
	local k
	k=$(dn_inst_of_addr "$1")
	[ "$k" != none ] || die "no disk node agent of the run has the address $1"
	printf 'agent%s' "$k"
}

# ca_cn_id <cn addr_port>: the controller node's cn_id (decimal).
ca_cn_id() {
	local id
	ctl_ok cn get --addr "$1"
	id=$(jq_of "$CTL_OUT" '.cn_conf.cn_id')
	case "$id" in
	'' | *[!0-9]* | 0) die "cn get --addr $1 answered cn_id '$id'" ;;
	esac
	printf '%s' "$id"
}

# ca_obj <node id> <kind> <id…>: an SPDK object name of the agents,
# dnv-{cluster}-{node}-{kind}-{ids}, every id %016x (NameFmt.objName).
ca_obj() {
	local node=$1 kind=$2 out
	shift 2
	require_cluster_id
	out="$CA_DNV_PREFIX-$(hex16 "$CLUSTER_ID")-$(hex16 "$node")-$kind"
	while [ "$#" -gt 0 ]; do
		out="$out-$(hex16 "$1")"
		shift
	done
	printf '%s' "$out"
}

ca_mirror_name() { ca_obj "$1" ca "$SP_ID" "$2"; } # <cn id> <grp id>
ca_gate_name() { ca_obj "$1" c6 "$SP_ID" "$2"; }   # <cn id> <ns id>
ca_leg_bdev() { printf '%sn1' "$(ca_obj "$1" c9 "$SP_ID" "$2")"; } # <cn id> <leg id>

# ca_nqn <kind> <id…>: a dnv NQN, {NqnPrefix}:{kind}:{ids} (NameFmt.nqn).
ca_nqn() {
	local kind=$1 out
	shift
	require_cluster_id
	out="$NQN_PREFIX:$kind:$(hex16 "$CLUSTER_ID")"
	while [ "$#" -gt 0 ]; do
		out="$out:$(hex16 "$1")"
		shift
	done
	printf '%s' "$out"
}

ca_leg_nqn() { ca_nqn 5 "${2:-$SP_ID}" "$1"; }                # <leg id> [sp id]
ca_host_nqn() { ca_nqn 6 "${3:-$SP_ID}" "$1" "$2"; }          # <cntlr id> <term> [sp id]
ca_xfer_nqn() { ca_nqn 4 "${2:-$SP_ID}" "$1"; }               # <xfer id> [sp id]

# ca_pool_term [<sp get reply>]: the pool's term, its primary's
# primary_revision (Cntlr.primary_revision), never 0 for a primary.
ca_pool_term() {
	local t
	t=$(jq_of "${1:-$SP_JSON}" '[.cntlr_list[] | select(.primary) | .primary_revision] | .[0] // "0"')
	case "$t" in
	'' | *[!0-9]* | 0) die "the pool's primary carries primary_revision '$t'" ;;
	esac
	printf '%s' "$t"
}

# ca_not_found: the last dnvctl call failed NOT_FOUND.
ca_not_found() {
	[ "$CTL_RC" != 0 ] &&
		[ "$(printf '%s\n' "$CTL_ERR" | grep -c '^dnvctl: NOT_FOUND: ' || true)" != 0 ]
}

# ca_rpc <role> <method> [<params json>]: one JSON-RPC call to the role's
# dnv_tgt, its result on stdout; dies on an error answer.
ca_rpc() {
	local out
	out=$(ls_rpc "$@") || die "$1's dnv_tgt refused $2 ${3:-}"
	printf '%s' "$out"
}

# --- the agents' logs -------------------------------------------------------

# CA_LOG_SCRIPT, run as root on the lane: `mark FILE` prints the file's line
# count; `find FILE MARK FIXED…` the lines after line MARK holding every one
# of the fixed strings.
CA_LOG_SCRIPT=$(
	cat << 'EOF'
op=$1 f=$2
[ -r "$f" ] || { echo "no log $f" >&2; exit 2; }
case $op in
mark) wc -l < "$f" ;;
find)
	m=$3
	shift 3
	tmp=$(mktemp)
	trap 'rm -f "$tmp" "$tmp.n"' EXIT
	tail -n "+$((m + 1))" "$f" > "$tmp"
	for p in "$@"; do
		grep -F -- "$p" "$tmp" > "$tmp.n" || true
		mv "$tmp.n" "$tmp"
	done
	cat "$tmp"
	;;
*) echo "unknown op $op" >&2; exit 2 ;;
esac
EOF
)

# ca_log_mark <role> <process>: the number of lines the process's log holds.
ca_log_mark() {
	local n
	n=$(lane_root_script "$CA_LOG_SCRIPT" mark "$(ls_log "$1" "$2")") ||
		die "cannot read the log of $1's $2"
	case "$n" in
	'' | *[!0-9]*) die "the log of $1's $2 counts '$n' lines" ;;
	esac
	printf '%s' "$n"
}

# ca_log_find <role> <process> <mark> <fixed…>: its lines after <mark> that
# hold every fixed string.
ca_log_find() {
	local role=$1 proc=$2
	shift 2
	lane_root_script "$CA_LOG_SCRIPT" find "$(ls_log "$role" "$proc")" "$@" ||
		die "cannot read the log of $role's $proc"
}

# ca_rpc_calls <role> <process> <mark> <method> [<jq condition>]: the agent's
# mutating calls of <method> after <mark> (its "tgt rpc" records), one JSON
# record per line, those whose record meets the condition (on .params) alone.
ca_rpc_calls() {
	local lines
	lines=$(ca_log_find "$1" "$2" "$3" '"msg":"tgt rpc"' "\"method\":\"$4\"")
	[ -n "$lines" ] || return 0
	printf '%s\n' "$lines" | "$JQ" -R -c "fromjson? // empty | objects
		| select(.msg == \"tgt rpc\" and .method == \"$4\") | select(${5:-true})"
}

# ca_rpc_count: how many ca_rpc_calls answers, the failed calls (an "error"
# attribute) left out unless the condition asks for them.
ca_rpc_count() { # <role> <process> <mark> <method> [<jq condition>]
	local n
	n=$(ca_rpc_calls "$1" "$2" "$3" "$4" "(.error == null) and (${5:-true})" | grep -c . || true)
	printf '%s' "${n:-0}"
}

# --- the typed rows of a cntlr ----------------------------------------------

# ca_inspect <cntlr id> [<sp>]: `cntlr inspect`, the reply in CTL_OUT; 1 when
# it failed or carried no CntlrInfo.
ca_inspect() {
	local sp=${2:-$SP}
	ctl_try cntlr inspect --sp "$sp" --id "$1" || return 1
	[ "$(jq_of "$CTL_OUT" '.cntlr_info | type')" = object ]
}

# ca_rows_are <json> <map path> <OK|SUPPRESSED|EMPTY>: every row of the map is
# RES_STATUS_OK (and there is one at least); or no row is OK and each is
# RES_STATUS_MISSING with RES_REASON_SP_LEVEL (a layer the level does not
# keep); or the map holds nothing.
ca_rows_are() {
	local doc=$1 path=$2 want=$3 f
	case "$want" in
	OK) f="[($path) // {} | .[] | .status] | (length > 0 and all(. == \"RES_STATUS_OK\"))" ;;
	SUPPRESSED)
		f="[($path) // {} | .[]] | all(.status == \"RES_STATUS_MISSING\" and .reason == \"RES_REASON_SP_LEVEL\")"
		;;
	EMPTY) f="[($path) // {} | .[]] | length == 0" ;;
	*) die "ca_rows_are: '$want'" ;;
	esac
	[ "$(jq_of "$doc" "$f")" = true ]
}

# ca_mirror_whole <json> <grp id> <term>: the group's mirror runs at the
# term, its lease held, every slot healthy and none filling.
ca_mirror_whole() {
	[ "$(jq_of "$1" "(.cntlr_info.grp_id_to_mirror_info // {})[\"$2\"] // {} |
		.state == \"MIRROR_STATE_RUNNING\" and .term == \"$3\" and
		(.lease.held // false) and ((.slot_list // []) | length > 0) and
		all(.slot_list[]; .state == \"MIRROR_SLOT_STATE_HEALTHY\" and .fill == null)")" = true ]
}

# ca_slot_of <json> <grp id> <leg id>: the slot of the leg in the group's
# mirror, as one line of JSON, or null.
ca_slot_of() {
	jq_of "$1" "(.cntlr_info.grp_id_to_mirror_info // {})[\"$2\"] // {} |
		[(.slot_list // [])[] | select(.leg_id == \"$3\")] | .[0] // null | tojson"
}

# --- host1, the SPDK host process -------------------------------------------

# CA_PY_SCRIPT, run as root on the lane: a JSON-RPC client of a dnv_tgt's
# socket for the reads and writes of many blocks in one ssh:
#   sha SOCK BDEV OFFSET NUM       sha256 of the blocks, read with
#                                  dnvtest_read_raw 16 at a time
#   stamp SOCK BDEV LBA NUM SEED JOURNAL
#                                  the blocks written with dnvtest_io under
#                                  the seed, up to 1024 a call, each call's
#                                  "I" line before it and "W" line after it
#                                  appended to JOURNAL (dnvtest.h, Journal)
#   jadd JOURNAL LINE              one line appended to JOURNAL
CA_PY_SCRIPT=$(
	cat << 'EOF'
exec python3 - "$@" << 'PY'
import base64, hashlib, json, os, socket, sys

mode = sys.argv[1]
if mode == "jadd":
    with open(sys.argv[2], "a") as j:
        j.write(sys.argv[3] + "\n")
    sys.exit(0)
s = socket.socket(socket.AF_UNIX)
s.settimeout(900)
try:
    s.connect(sys.argv[2])
except OSError as e:
    sys.exit("%s: %s" % (sys.argv[2], e))
dec = json.JSONDecoder()
seq = [0]

def call(method, params=None):
    seq[0] += 1
    req = {"jsonrpc": "2.0", "id": seq[0], "method": method}
    if params is not None:
        req["params"] = params
    s.sendall(json.dumps(req).encode())
    buf = b""
    while True:
        chunk = s.recv(1 << 20)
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
    return ans.get("result")

if mode == "sha":
    bdev, off, num = sys.argv[3], int(sys.argv[4]), int(sys.argv[5])
    h = hashlib.sha256()
    lba = off
    while lba < off + num:
        n = min(16, off + num - lba)
        r = call("dnvtest_read_raw", {"bdev": bdev, "offset_blocks": lba, "num_blocks": n})
        if r.get("status") != "success":
            sys.exit("dnvtest_read_raw %s at %d: %s" % (bdev, lba, json.dumps(r)))
        h.update(base64.b64decode(r["data"]))
        lba += n
    print(h.hexdigest())
elif mode == "stamp":
    bdev, lba0, num, seed, jpath = (sys.argv[3], int(sys.argv[4]), int(sys.argv[5]),
                                    int(sys.argv[6]), sys.argv[7])
    fd = os.open(jpath, os.O_WRONLY | os.O_APPEND | os.O_CREAT, 0o644)
    lba = lba0
    while lba < lba0 + num:
        n = min(1024, lba0 + num - lba)
        os.write(fd, ("I %d %d %d\n" % (lba, n, seed)).encode())
        r = call("dnvtest_io", {"bdev": bdev, "op": "write", "offset_blocks": lba,
                                "num_blocks": n, "seed": seed})
        if r.get("status") != "success":
            os.write(fd, ("F %d %d %d\n" % (lba, n, seed)).encode())
            sys.exit("dnvtest_io write %s at %d: %s" % (bdev, lba, json.dumps(r)))
        os.write(fd, ("W %d %d %d\n" % (lba, n, seed)).encode())
        lba += n
    os.close(fd)
    print("stamped %d" % num)
else:
    sys.exit("unknown mode %s" % mode)
PY
EOF
)

# ca_h1_journal <name>: the path of a journal of host1's writes, in host1's
# folder on the lane, one per case and name.
ca_h1_journal() { printf '%s/%s-%s.journal' "$(ls_dir host1)" "$CASE" "$1"; }

# ca_h1_attach <controller name> <subsystem nqn> [<sp>]: host1 attaches
# every enabled cntlr of the pool as one path of a multipath controller, as
# a host of the pool's namespaces does (a path to the primary optimized, to a
# standby inaccessible); a lost path reconnects every second, without end.
# The namespace idx N of the subsystem is the bdev <name>n<N>.
ca_h1_attach() {
	local name=$1 nqn=$2 sp=${3:-$SP} doc n i a s
	ctl_ok sp get --sp "$sp"
	doc=$CTL_OUT
	n=$(jq_of "$doc" '.cntlr_list | length')
	for ((i = 0; i < n; i++)); do
		[ "$(jq_of "$doc" ".cntlr_list[$i].disabled")" = false ] || continue
		a=$(jq_of "$doc" ".cntlr_list[$i].nvme_tr_conf.tr_addr")
		s=$(jq_of "$doc" ".cntlr_list[$i].nvme_tr_conf.tr_svc_id")
		ls_spdk_attach host1 "$name" "$a" "$s" "$nqn" \
			--params '{"ctrlr_loss_timeout_sec":-1,"reconnect_delay_sec":1}' > /dev/null ||
			die "host1 cannot attach $nqn at $a:$s as $name"
		log "  host1: $name attached to $nqn at $a:$s"
	done
}

# ca_h1_detach <controller name>: dnvtest's descriptors of the controller's
# bdevs closed, then every path of it detached.
ca_h1_detach() {
	local out b
	out=$(ca_rpc host1 bdev_get_bdevs)
	for b in $(jq_of "$out" "[.[].name | select(startswith(\"$1n\"))] | .[]"); do
		ls_rpc host1 dnvtest_close "{\"bdev\":\"$b\"}" > /dev/null || true
	done
	ls_spdk_detach host1 "$1" > /dev/null || die "host1 cannot detach $1"
	log "  host1: $1 detached"
}

ca_h1_bdev_is() { ls_rpc host1 bdev_get_bdevs "{\"name\":\"$1\"}" > /dev/null 2>&1; }

ca_h1_bdev_wait() { # <bdev> [secs]
	wait_until "${2:-$WAIT_HOST}" "host1 to list the bdev $1" ca_h1_bdev_is "$1"
}

ca_h1_bdev_gone() { ! ca_h1_bdev_is "$1"; }

# ca_h1_blocks <bdev>: the bdev's block count; dies unless its blocks are
# 4096 bytes, as every volume's are.
ca_h1_blocks() {
	local out
	out=$(ca_rpc host1 bdev_get_bdevs "{\"name\":\"$1\"}")
	assert_field "$out" '.[0].block_size' 4096 "host1's $1 has 4096-byte blocks"
	jq_of "$out" '.[0].num_blocks'
}

# ca_h1_sha <bdev> <MiB> [<skip MiB>]: the sha256 of the MiB read through
# host1, the digest host0's sha256sum gives of the same bytes.
ca_h1_sha() {
	local out
	out=$(lane_root_script "$CA_PY_SCRIPT" sha "$(ls_tgt_sock host1)" "$1" \
		"$((${3:-0} * 256))" "$(($2 * 256))") || die "host1 cannot read $2 MiB of $1"
	case "$out" in
	*[!0-9a-f]* | '') die "host1's digest of $1 reads '$out'" ;;
	esac
	assert_eq "${#out}" 64 "host1's digest of $1 is 64 hex digits"
	printf '%s' "$out"
}

# ca_h1_stamp <bdev> <lba> <blocks> <seed> <journal name>: host1 writes the
# blocks under the seed, journaled.
ca_h1_stamp() {
	lane_root_script "$CA_PY_SCRIPT" stamp "$(ls_tgt_sock host1)" "$1" "$2" "$3" "$4" \
		"$(ca_h1_journal "$5")" > /dev/null ||
		die "host1's write of $3 blocks at $2 of $1 under seed $4 failed"
}

# ca_h1_jadd <journal name> <line>: a line of the journal (an "A <lba>
# <count>" line says the blocks held zeros before any journaled write).
ca_h1_jadd() {
	lane_root_script "$CA_PY_SCRIPT" jadd "$(ca_h1_journal "$1")" "$2" ||
		die "cannot append to host1's journal $1"
}

# ca_h1_verify <bdev> <lba> <blocks> <journal name> <what>: every block of
# the range reads what the journal says was written last, zeros where it
# says zeros: nothing lost, back in time, garbage or unexpected.
ca_h1_verify() {
	local out p
	p=$(ls_json bdev "$1" journal "$(ca_h1_journal "$4")" -- \
		"{\"offset_blocks\":$2,\"num_blocks\":$3}")
	out=$(ca_rpc host1 dnvtest_verify "$p")
	log "  host1 verify $1 [$2, +$3) against $4: $(jq_of "$out" \
		'{status, checked, ok, lost, back_in_time, garbage, unexpected, read_failures} | tojson')"
	assert_jq "$out" '.status == "success" and .lost == 0 and .back_in_time == 0 and
		.garbage == 0 and .unexpected == 0 and .read_failures == 0 and .unreadable == 0 and
		.journal_violations == 0 and .checked > 0' \
		"host1 reads back what the journal $4 says of $1 ($5)"
}

# ca_h1_load_start <name> <bdev> <lba> <blocks> <journal name> <seed base>:
# a verified random load through host1, a write in two IOs, one IO at a time
# per block, every read checked as it lands, journaled.
ca_h1_load_start() {
	local p
	p=$(ls_json name "$1" bdev "$2" journal "$(ca_h1_journal "$5")" -- \
		"{\"offset_blocks\":$3,\"num_blocks\":$4,\"qd\":8,\"write_pct\":50,\"seed_base\":$6,\"append\":true}")
	ca_rpc host1 dnvtest_load_start "$p" > /dev/null
	log "  host1: load $1 on $2 [$3, +$4), seeds from $6"
}

# ca_h1_load_ok <name>: the load runs and has met no failure.
ca_h1_load_ok() {
	local out
	out=$(ls_rpc host1 dnvtest_load_status "{\"name\":\"$1\"}") || return 1
	[ "$(jq_of "$out" '.write_failures + .read_failures + .submit_failures + .violations')" = 0 ]
}

# ca_h1_load_stop <name> <what>: the load stopped; it lost nothing and no IO
# failed. CA_LOAD_LAST holds its stats.
CA_LOAD_LAST=""
ca_h1_load_stop() {
	CA_LOAD_LAST=$(ca_rpc host1 dnvtest_load_stop "{\"name\":\"$1\",\"timeout_ms\":120000}")
	log "  host1 load $1: $(jq_of "$CA_LOAD_LAST" \
		'{ios, writes, reads, write_failures, read_failures, submit_failures, violations, stuck} | tojson')"
	assert_jq "$CA_LOAD_LAST" '(.stuck // false) == false and .write_failures == 0 and
		.read_failures == 0 and .submit_failures == 0 and .violations == 0 and .writes > 0' \
		"host1's load $1 ran with no failed IO and no violation ($2)"
}

# ca_pause <what> <from> <to>: the measured pause, logged as pause_s, never
# asserted: every bound on a duration is an "eventually" bound.
ca_pause() { log "  $(ls_pause "$1" "$2" "$3")"; }

# ---------------------------------------------------------------------------
# The state of shared helpers other parts call
# (the helpers are in integtest/e2e/lib.sh)
# ---------------------------------------------------------------------------
#
# The shape target's totals and the stack waits' scratch (sp_totals,
# primary_stack_ready, standby_shape_ready), and the level helpers' wanted
# rows and last reading (ops_level_want, cntlr_level_ready): the cases that
# call those helpers read these.
SP_GRP_TOTAL=0
SP_LEG_TOTAL=0
SP_REPAIR_TOTAL=0
SP_RETIRED_TOTAL=0
SP_SIDE_TOTAL=0
PRIMARY_WAIT_ID=""
STANDBY_SHAPE_LAST=""
STANDBY_WAIT_ID=""
LEVEL_WANT=()
LEVEL_LAST=""

# ---------------------------------------------------------------------------
# Host IO
# (the rest of this section is in integtest/e2e/lib.sh)
# ---------------------------------------------------------------------------

# host_write_probe is host_write_range for a write whose status the caller
# judges: it echoes "rc=<dd's status>" and succeeds whatever dd did. It runs
# with no watchdog, so it is only for a device whose writes do not wait: the
# read-only level's gate fails them with a status at once (fail_writes,
# 0/0x06), and step 7 writes through a namespace that serves.
host_write_probe() { # <h> <src> <dst> <countMiB> [seekMiB]
	ssh_host "$1" \
		"dd if=$2 of=$3 bs=1M count=$4 seek=${5:-0} conv=fsync status=none; echo rc=\$?"
}

# ---------------------------------------------------------------------------
# Case: ops (e2e_integtest.md, The cases, ops) — the ten steps of case_ops
# ---------------------------------------------------------------------------
#
# Every pool-scoped mutator and reader dnvctl has, against the real gateway,
# on the pool setup built; host0's data is re-read after each marked step,
# and the digest must still be SHA0. host1 runs a verified load on a volume
# of the case's own (TD_LOAD) where a step is judged under IO.
SNAP0=s0
TD1=t1
TD_LOAD=t2
LOAD_IDX=4
UUID_LOAD=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c04
LOAD_NS_ID=""
H1_OPS=h1ops
H1_LOAD_BDEV=""
OPS_SEED=1000

# ops_load_volume: TD_LOAD, four td units, exported as namespace LOAD_IDX of
# SS0 and attached by host1.
ops_load_volume() {
	ctl_ok td create --name "$TD_LOAD" --size "$((4 * TD_UNIT))"
	wait_until "$WAIT_PROVISION" "$TD_LOAD to report created" td_created "$TD_LOAD"
	ctl_ok ns create --nqn "$SS0" --idx "$LOAD_IDX" --td "$TD_LOAD" --uuid "$UUID_LOAD"
	LOAD_NS_ID=$(jq_of "$CTL_OUT" '.ns_id')
	wait_ns_exported "$PRIMARY_CNTLR_ID" "$SS0 ns $LOAD_IDX on cn$PRIMARY_CN" "$SS0_ID" "$LOAD_NS_ID"
	ca_h1_attach "$H1_OPS" "$SS0"
	H1_LOAD_BDEV=${H1_OPS}n$LOAD_IDX
	ca_h1_bdev_wait "$H1_LOAD_BDEV"
	assert_eq "$(ca_h1_blocks "$H1_LOAD_BDEV")" "$((4 * TD_UNIT / 4096))" \
		"host1 sees $TD_LOAD whole, in 4096-byte blocks"
	ca_h1_jadd load "A 0 $((4 * TD_UNIT / 4096))"
}

# ops_load <name> / ops_load_end <name> <what>: host1's load over the whole
# of TD_LOAD, its seeds above every earlier load's.
ops_load() {
	OPS_SEED=$((OPS_SEED + 1000000))
	ca_h1_load_start "$1" "$H1_LOAD_BDEV" 0 "$((4 * TD_UNIT / 4096))" load "$OPS_SEED"
}

ops_load_end() {
	ca_h1_load_stop "$1" "$2"
	ca_h1_verify "$H1_LOAD_BDEV" 0 "$((4 * TD_UNIT / 4096))" load "$2"
}

# --- step 1 -----------------------------------------------------------------

ops_reads() {
	stage 01 "sp get, sp list, sp find-names"
	sp_refresh
	sp_read_roles
	assert_field "$SP_JSON" '.sp_name' "$SP" "\`sp get\` sp_name"
	assert_field "$SP_JSON" '.sp_conf.sp_id' "$SP_ID" \
		"\`sp get\` sp_conf.sp_id vs the CreateStoragePool reply"

	ctl_ok sp list
	assert_jq "$CTL_OUT" "[.sp_name[]? | select(. == \"$SP\")] | length == 1" \
		"\`sp list\` names $SP exactly once"

	# FindStoragePoolNames answers a map keyed by the uint64 sp_id, which
	# protojson renders as a quoted decimal string (CT4).
	ctl_ok sp find-names --ids "$SP_ID"
	assert_field "$CTL_OUT" ".sp_id_to_name[\"$SP_ID\"]" "$SP" \
		"\`sp find-names --ids $SP_ID\` maps the id back to its name"
	assert_field "$CTL_OUT" '.sp_id_to_name | length' 1 \
		"find-names answered exactly the one id it was asked about"
}

# --- step 2 -----------------------------------------------------------------
#
# A data grow (lab.growth): GrowSlice appends a data group of the slice's
# first data group's ext_cnt (--ext is only the signal), placed on LEGS
# different disk-node machines; its sides provisioned, the primary creates
# its mirror with no first sync (a new group holds no data), appends it to
# the slice's concat and grows the slice's store, under host1's load.

# ops_grow_done <grp id> <slice id> <clusters before> <term>: the sides of
# the pool provisioned, the group created in the record, and on the primary
# its mirror whole at the term and the slice's store grown past <clusters
# before>, its concat OK.
ops_grow_done() {
	local doc
	ctl_try sp get || return 1
	doc=$CTL_OUT
	[ "$(jq_of "$doc" "[$CA_SIDES | select(.provisioned != true)] | length")" = 0 ] || return 1
	[ "$(jq_of "$doc" "[$CA_GRPS | select(.grp_id == \"$1\") | .created] | .[0] // false")" = true ] ||
		return 1
	ca_inspect "$PRIMARY_CNTLR_ID" || return 1
	ca_mirror_whole "$CTL_OUT" "$1" "$4" || return 1
	[ "$(jq_of "$CTL_OUT" "(.cntlr_info.slice_id_to_concat // {})[\"$2\"].status // \"\"")" = RES_STATUS_OK ] ||
		return 1
	[ "$(jq_of "$CTL_OUT" "(.cntlr_info.slice_id_to_store_info // {})[\"$2\"].total_data_clusters // \"0\" | tonumber")" -gt "$3" ]
}

ops_grow() {
	stage 02 "sp grow-slice: a data group appended, its mirror made with no first sync, the slice's store grown, under host1's load"
	local didx=0 dslice grp before term c0 c1
	if [ "$SLICE_CNT" -gt 1 ]; then didx=1; fi
	sp_refresh
	sp_read_roles
	ops_load_volume
	term=$(ca_pool_term)
	before=$(sp_field "[$CA_GRPS] | length")
	dslice=$(sp_field ".sp_conf.slice_id_list[$didx]")
	case "$dslice" in
	'' | *[!0-9]*) die "slice_id_list carried the id '$dslice'" ;;
	esac
	ca_inspect "$PRIMARY_CNTLR_ID" || die "cntlr inspect of the primary failed"
	c0=$(jq_of "$CTL_OUT" "(.cntlr_info.slice_id_to_store_info // {})[\"$dslice\"].total_data_clusters // \"0\"")
	case "$c0" in
	'' | *[!0-9]* | 0) die "the primary reports slice $didx's store with '$c0' data clusters" ;;
	esac

	ops_load ops-grow
	ctl_ok sp grow-slice --slice "$dslice" --ext "$INIT_EXT_CNT"
	assert_field "$CTL_OUT" '.slice_id' "$dslice" "GrowSliceReply.slice_id"
	grp=$(jq_of "$CTL_OUT" '.grp_id')
	case "$grp" in
	'' | *[!0-9]* | 0) die "the data grow returned grp_id '$grp'" ;;
	esac

	sp_refresh
	assert_field "$SP_JSON" ".slice_list[$didx].data_grp_list | length" 2 \
		"slice $didx now has two data groups"
	assert_field "$SP_JSON" ".slice_list[$didx].data_grp_list[1].grp_id" "$grp" \
		"the grown group is the slice's second data group"
	assert_field "$SP_JSON" ".slice_list[$didx].data_grp_list[1].ext_cnt" "$INIT_EXT_CNT" \
		"the data grow appended the slice's first data group's ext_cnt"
	assert_jq "$SP_JSON" ".slice_list[$didx].data_grp_list[1].grow_epoch != \"0\"" \
		"the grown group carries its grow time"
	assert_field "$SP_JSON" "[$CA_GRPS] | length" "$((before + 1))" "one grow added one group"
	assert_jq "$SP_JSON" \
		"[$CA_GRPS | select((.leg_list | length) != $LEGS)] | length == 0" \
		"every group, the grown one too, has $LEGS leg(s)"
	assert_jq "$SP_JSON" \
		"[$CA_GRPS | select(([.leg_list[].side_list[].addr_port | split(\":\")[0]] | unique | length) != $LEGS)] | length == 0" \
		"the $LEGS leg(s) of every group are on $LEGS different disk-node machines"

	wait_until "$WAIT_PROVISION" \
		"the grown group $grp provisioned, created, its mirror whole on the primary and slice $didx's store grown past $c0 clusters" \
		ops_grow_done "$grp" "$dslice" "$c0" "$term"
	c1=$(jq_of "$CTL_OUT" "(.cntlr_info.slice_id_to_store_info // {})[\"$dslice\"].total_data_clusters")
	log "  slice $didx's store: $c0 data clusters before the grow, $c1 after"
	assert_jq "$CTL_OUT" "(.cntlr_info.grp_id_to_mirror_info[\"$grp\"].resync.active // false) == false" \
		"the grown group's mirror runs no first sync"
	assert_eq "$(ca_pool_term)" "$term" "the grow moved no primary"
	ops_load_end ops-grow "a data grow under the load"
	check_sha0 "after a data grow"
}

# --- step 3 -----------------------------------------------------------------
#
# The cntlid slots: grown, and refused wherever a cntlr's slot would go; a
# third cntlr, on the third controller node, in the new slot. Its NVMe-oF
# subsystem takes the slot's cntlid range, 10000 + 5000 x slot to + 4999,
# read from its dnv_tgt's listing; a standby holds the subsystem, its
# namespace and a gate with no base, and nothing else: it attaches legs only
# when it is promoted.

# ops_cntlid_range <cn addr_port> <nqn>: "<min> <max>" of the subsystem in
# the node's dnv_tgt listing.
ops_cntlid_range() {
	local out
	out=$(ca_rpc "$(ca_cn_role "$1")" nvmf_get_subsystems)
	jq_of "$out" "[.[] | select(.nqn == \"$2\")] | .[0] // {} | \"\\(.min_cntlid // \"none\") \\(.max_cntlid // \"none\")\""
}

ops_check_cntlid() { # <cn addr_port> <slot> <what>
	assert_eq "$(ops_cntlid_range "$1" "$SS0")" "$((10000 + 5000 * $2)) $((14999 + 5000 * $2))" \
		"$3's subsystem $SS0 takes slot $2's cntlid range"
}

# ops_standby_ready <cntlr id> <ns id>: the cntlr reports the standby's
# shape: subsystem, namespace and gate OK, the gate with no base; no leg,
# mirror, concat, store or volume; nothing left of a stack.
ops_standby_ready() {
	ca_inspect "$1" || return 1
	local d=$CTL_OUT
	ca_rows_are "$d" .cntlr_info.ss_id_to_subsystem OK &&
		ca_rows_are "$d" .cntlr_info.ns_id_to_namespace OK &&
		ca_rows_are "$d" .cntlr_info.ns_id_to_gate OK &&
		[ "$(jq_of "$d" "(.cntlr_info.ns_id_to_gate_info // {})[\"$2\"].state // \"\"")" = GATE_STATE_NO_BASE ] &&
		ca_rows_are "$d" .cntlr_info.leg_id_to_leg EMPTY &&
		ca_rows_are "$d" .cntlr_info.grp_id_to_mirror EMPTY &&
		ca_rows_are "$d" .cntlr_info.slice_id_to_concat EMPTY &&
		ca_rows_are "$d" .cntlr_info.slice_id_to_store EMPTY &&
		[ "$(jq_of "$d" '.cntlr_info.stack_left // false')" = false ]
}

# HOST_PATH_LAST / HOST_PATH_SEEN: the last state host_path_not_live read,
# for the diagnostics, and whether it has read one.
HOST_PATH_LAST=""
HOST_PATH_SEEN=0

# host_path_not_live: host <h> sends no IO down this path: any state but
# `live` (`connecting` once the target stops listening, or no controller).
# An empty or unread reading keeps it waiting.
host_path_not_live() { # <h> <nqn> <traddr>
	local s
	s=$(host_path_state "$1" "$2" "$3")
	if [ "$HOST_PATH_SEEN" = 0 ] || [ "$s" != "$HOST_PATH_LAST" ]; then
		HOST_PATH_LAST=$s
		HOST_PATH_SEEN=1
		log "  host$1's path to $3 for $2: state '$s'"
	fi
	[ -n "$s" ] && [ "$s" != live ] && [ "$s" != unread ]
}

# host_wait_path_not_live bounds that wait; <witness> is the controller the
# same three arguments resolved to while the path was live, so arguments that
# name no path cannot pass it.
host_wait_path_not_live() { # <h> <nqn> <traddr> <witness ctrl> <what> [secs]
	HOST_PATH_LAST=""
	HOST_PATH_SEEN=0
	case "$4" in
	'' | none | unread) die "host$1: no witness controller for the path to $3 of $2" ;;
	esac
	wait_until "${6:-$WAIT_HOST}" \
		"host$1 to stop using its path to $3 for IO (controller $4) — $5" \
		host_path_not_live "$1" "$2" "$3"
	HOST_PATH_LAST=""
	HOST_PATH_SEEN=0
}

ops_slots() {
	stage 03 "sp set-cntlid-slots, then a third cntlr in the new slot on the third controller node"
	local idle idleaddr c3 traddr3 ctrl3 pos i listing

	assert_eq "$SLOTS" "0,1" "this step is written for the fixed --slots 0,1"
	sp_refresh
	sp_read_roles
	ops_check_cntlid "$PRIMARY_ADDR" "$(sp_field "[.cntlr_list[] | select(.primary)] | .[0].cntlid_slot")" \
		"the primary"
	ops_check_cntlid "$STANDBY_ADDR" "$(sp_field "[.cntlr_list[] | select(.primary | not)] | .[0].cntlid_slot")" \
		"the standby"

	ctl_ok sp set-cntlid-slots --slots 0,1,2
	sp_refresh
	assert_jq "$SP_JSON" '.sp_conf.cntlid_slot_list == [0, 1, 2]' \
		"cntlid_slot_list is the new list (uint32s, so bare numbers)"
	ctl_fail_grep INVALID_ARGUMENT "cntlid_slot_list drops slot 0, which cntlr" \
		sp set-cntlid-slots --slots 1,2
	ctl_fail_grep INVALID_ARGUMENT "cntlid_slot_list drops slot 1, which cntlr" \
		sp set-cntlid-slots --slots 0,2
	sp_refresh
	assert_jq "$SP_JSON" '.sp_conf.cntlid_slot_list == [0, 1, 2]' \
		"a refused set-cntlid-slots changed nothing"

	[ "$IDLE_CN" -ge 0 ] ||
		die "the third cntlr needs a controller node with no cntlr of $SP: the lane runs three"
	idle=$IDLE_CN
	idleaddr=$(cn_addr "$idle")

	ctl_ok cntlr create --slot 2 --cn-white "$idleaddr"
	c3=$(jq_of "$CTL_OUT" '.cntlr_id')
	case "$c3" in
	'' | *[!0-9]* | 0) die "cntlr create returned cntlr_id '$c3'" ;;
	esac
	sp_refresh
	sp_read_roles
	assert_field "$SP_JSON" '.cntlr_list | length' "$((CNTLR_CNT + 1))" \
		"the pool now has one more cntlr"
	assert_jq "$SP_JSON" \
		"[.cntlr_list[] | select(.addr_port == \"$idleaddr\" and .cntlid_slot == 2 and
		  (.primary | not) and (.disabled | not) and .primary_revision == \"0\")] | length == 1" \
		"the third cntlr took cntlid_slot 2 on cn$idle, an enabled standby with no term"
	pos=-1
	for i in "${!CNTLR_ADDRS[@]}"; do
		[ "${CNTLR_ADDRS[$i]}" = "$idleaddr" ] && pos=$i
	done
	assert_ne "$pos" -1 "the new cntlr's position in cntlr_list"
	traddr3=${CNTLR_TRADDRS[$pos]}

	wait_until "$WAIT_BUILD" \
		"the third cntlr $c3 on cn$idle to report the standby's shape (subsystem, namespace, a gate with no base, nothing else)" \
		ops_standby_ready "$c3" "$NS1_ID"
	ops_check_cntlid "$idleaddr" 2 "the third cntlr"
	listing=$(ls_tgt_listing "$(ca_cn_role "$idleaddr")") || die "cn$idle's listing"
	assert_jq "$listing" '(.lvstores | length) == 0 and (.controllers | length) == 0' \
		"cn$idle's dnv_tgt holds no store and no leg controller for a standby"

	# host0 reaches the new path through the cdc, as for the others.
	wait_all_listed "$WAIT_PROVISION" \
		"all $((CNTLR_CNT + 1)) cntlrs of $SP to be in its discovery records"
	disc_want_of_sp "$SS0"
	DISC_LAST=""
	wait_until "$WAIT_HOST" \
		"the cdc to advertise all $((CNTLR_CNT + 1)) cntlr transports of $SS0 to host0" \
		host_disc_is 0
	wait_ns_exported_all "$SS0" "$SS0_ID" "$NS1_ID"
	host_connect_all 0 "$SS0"
	connect_added_ctrl 0 "$SS0" "$traddr3"
	wait_until "$WAIT_HOST" "host0's third path, to cn$idle ($traddr3), to go live" \
		host_path_live 0 "$SS0" "$traddr3"
	ctrl3=$(host_ctrl 0 "$SS0" "$traddr3")
	case "$ctrl3" in
	'' | none | unread) die "host0's live path to $traddr3 for $SS0 resolved to controller '$ctrl3'" ;;
	esac
	assert_eq "$(host_path_state 0 "$SS0" "$PRIMARY_TRADDR")" live \
		"host0's path to the primary is still live"
	host_wait_ana 0 "$SS0" "$traddr3" "$UUID1" inaccessible

	ctl_fail_grep FAILED_PRECONDITION "is enabled; disable it first" cntlr delete --id "$c3"
	ctl_ok cntlr set-enabled --id "$c3" --enabled=false
	sp_refresh
	sp_read_roles
	assert_jq "$SP_JSON" \
		"[.cntlr_list[] | select(.addr_port == \"$idleaddr\" and .disabled)] | length == 1" \
		"the third cntlr is disabled"
	wait_all_listed "$WAIT_PROVISION" "the two enabled cntlrs of $SP to be in its discovery records"
	disc_want_of_sp "$SS0"
	DISC_LAST=""
	wait_until "$WAIT_HOST" "the cdc to drop the disabled cntlr's transport from $SS0's log" \
		host_disc_is 0

	ctl_ok cntlr delete --id "$c3"
	assert_field "$CTL_OUT" '.cntlr_id' "$c3" "DeleteCntlrReply.cntlr_id"
	sp_refresh
	sp_read_roles
	assert_field "$SP_JSON" '.cntlr_list | length' "$CNTLR_CNT" \
		"the pool is back to its $CNTLR_CNT cntlrs"
	host_wait_path_not_live 0 "$SS0" "$traddr3" "$ctrl3" \
		"cntlr $c3 is gone and cn$idle's agent removes the subsystem that carried this path" \
		"$WAIT_PROVISION"
	assert_eq "$(host_path_state 0 "$SS0" "$PRIMARY_TRADDR")" live \
		"host0 still holds its path to the primary after the delete"
	wait_until "$WAIT_PROVISION" "cn$idle's dnv_tgt to list no subsystem of $SP" \
		ops_cn_without_ss "$idleaddr"
	check_sha0 "after a third cntlr was created, disabled and deleted"

	# The controller left `connecting` holds the namespace's head on host0
	# until ctrl_loss_tmo; it is the suite's own (host_ctrl reads host0's
	# controllers alone), so it goes by its device name.
	ssh_host_ok 0 "timeout 30 nvme disconnect -d $ctrl3 >/dev/null 2>&1 || true"
	wait_until "$WAIT_HOST" "host0 to stop holding a path for the deleted cntlr $c3" \
		host_path_is_none 0 "$SS0" "$traddr3"
}

ops_cn_without_ss() { # <cn addr_port>
	local out
	out=$(ls_tgt_listing "$(ca_cn_role "$1")") || return 1
	[ "$(jq_of "$out" "[.subsystems[] | select(. == \"$SS0\")] | length")" = 0 ]
}

# --- step 4 -----------------------------------------------------------------
#
# The "ask the agent, not etcd" reads, each a different agent's typed rows,
# each held to the dnv_tgt listing of its node: a side's lvol, export and
# fence on its disk node; that disk node's disk, store, listener and local
# store; the primary's controller node; and the primary cntlr's whole stack.

# ops_check_side <side jq path>: the side's rows, and its lvol and leg
# subsystem in its disk node's listing.
ops_check_side() {
	local path=$1 sid saddr sv leg ext term host role out lvol trsvc
	sid=$(sp_field "$path.side_list[0].side_id")
	saddr=$(sp_field "$path.side_list[0].addr_port")
	leg=$(sp_field "$path.leg_id")
	ext=$(sp_field "($CA_GRPS | select(any(.leg_list[]; .leg_id == \"$leg\")) | .ext_cnt)")
	trsvc=$(sp_field "$path.side_list[0].nvme_tr_conf.tr_svc_id")
	case "$sid$leg$ext" in
	'' | *[!0-9]*) die "sp get carried side '$sid', leg '$leg', ext_cnt '$ext'" ;;
	esac
	term=$(ca_pool_term)
	host=$(ca_host_nqn "$PRIMARY_CNTLR_ID" "$term")

	ctl_ok sp inspect-side --id "$sid"
	sv=$CTL_OUT
	assert_field "$sv" '.side_info.side_info.status' RES_STATUS_OK "side $sid's lvol on $saddr"
	assert_field "$sv" '.side_info.export_info.status' RES_STATUS_OK "side $sid's export on $saddr"
	assert_field "$sv" '.side_info.ready' true "side $sid is ready"
	assert_field "$sv" '.side_info.fence.term' "$term" "side $sid's fence holds the pool's term"
	assert_field "$sv" '.side_info.fence.host_nqn' "$host" \
		"side $sid's fence admits the primary's host NQN of the term"
	assert_field "$sv" '.side_info.fence.confirmed' true "side $sid's fence is confirmed"
	assert_ge "$(jq_of "$sv" '.applied_revision')" 1 \
		"the disk node agent has applied a SyncupSide revision"

	role=$(ca_dn_role "$saddr")
	out=$(ca_rpc "$role" bdev_lvol_get_lvols)
	lvol="d4-$(hex16 "$SP_ID")-$(hex16 "$sid")"
	assert_jq "$out" "[.[] | select(.name == \"$lvol\" and (.is_thin_provisioned | not))] | length == 1" \
		"$role's dnv_tgt holds side $sid as the thick lvol $lvol"
	out=$(ca_rpc "$role" nvmf_get_subsystems)
	assert_jq "$out" "[.[] | select(.nqn == \"$(ca_leg_nqn "$leg")\")] | .[0] // {} |
		(.allow_any_host == false) and ([.hosts[]?.nqn] == [\"$host\"]) and
		((.namespaces // []) | length == 1) and
		any(.listen_addresses[]?; .trsvcid == \"$trsvc\")" \
		"leg $leg's subsystem on $role admits the fenced host alone, with one namespace, on its agent's port $trsvc"
	log "  side $sid (leg $leg, $ext extent(s)) on $saddr: lvol $lvol, fenced at term $term"
	OPS_SIDE_ADDR=$saddr
}
OPS_SIDE_ADDR=""

ops_inspect() {
	stage 04 "sp inspect-side, dn inspect, cn inspect, cntlr inspect, each against the node's dnv_tgt listing"
	local d term v free ncn cnid listing s n
	sp_refresh
	sp_read_roles
	term=$(ca_pool_term)

	ops_check_side '.slice_list[0].meta_grp_list[0].leg_list[0]'
	ops_check_side '.slice_list[0].data_grp_list[0].leg_list[0]'

	ctl_ok dn inspect --addr "$OPS_SIDE_ADDR"
	d=$CTL_OUT
	for v in disk_info listener_info local_store_info lvstore_info; do
		assert_field "$d" ".dn_info.$v.status" RES_STATUS_OK "$OPS_SIDE_ADDR's $v"
	done
	assert_field "$d" '.dn_info.lvstore.cluster_size' "$EXTENT_SIZE" \
		"the disk node's store's cluster is the cluster's extent"
	assert_field "$d" '.dn_info.data_plane.api_version' 2 "the disk node's dnv_tgt speaks api_version 2"
	free=$(jq_of "$d" '.dn_info.disk_counts.free_ext_cnt')
	ctl_ok dn get --addr "$OPS_SIDE_ADDR"
	assert_field "$CTL_OUT" '.dn_conf.free_ext_cnt' "$free" \
		"the disk node's agent counts the free extents its record holds"
	assert_field "$CTL_OUT" '.dn_conf.formatted' true "the disk node is formatted in its record"

	ctl_ok cn inspect --addr "$PRIMARY_ADDR"
	for v in listener_info local_store_info; do
		assert_field "$CTL_OUT" ".cn_info.$v.status" RES_STATUS_OK "cn$PRIMARY_CN's $v"
	done
	assert_field "$CTL_OUT" '.cn_info.data_plane.api_version' 2 "the controller node's dnv_tgt speaks api_version 2"

	ca_inspect "$PRIMARY_CNTLR_ID" || die "cntlr inspect of the primary failed"
	d=$CTL_OUT
	assert_field "$d" '.cntlr_info.term_served' "$term" "the primary serves the pool's term"
	for v in ss_id_to_subsystem ns_id_to_namespace ns_id_to_gate leg_id_to_leg \
		grp_id_to_mirror slice_id_to_concat slice_id_to_store; do
		ca_rows_are "$d" ".cntlr_info.$v" OK || die "the primary's $v rows are not all RES_STATUS_OK: $d"
	done
	ca_rows_are "$d" '[.cntlr_info.td_id_to_volume[]?.slice_id_to_lvol[]?]' OK ||
		die "the primary's volume lvol rows are not all RES_STATUS_OK: $d"
	assert_field "$d" '.cntlr_info.leg_id_to_leg | length' "$(sp_field "[$CA_LEGS] | length")" \
		"the primary holds a leg controller for every leg"
	assert_field "$d" '.cntlr_info.grp_id_to_mirror_info | length' "$(sp_field "[$CA_GRPS] | length")" \
		"the primary holds a mirror for every group"
	for n in $(sp_field "[$CA_GRPS | .grp_id] | .[]"); do
		ca_mirror_whole "$d" "$n" "$term" ||
			die "group $n's mirror is not running whole at term $term on the primary: $(ca_slot_of "$d" "$n" 0)"
		assert_field "$d" "[.cntlr_info.grp_id_to_mirror_info[\"$n\"].slot_list[]] | length" "$LEGS" \
			"group $n's mirror holds $LEGS slot(s)"
	done
	assert_jq "$d" "all(.cntlr_info.slice_id_to_store_info[]; .cluster_size == \"$(sp_field '.sp_conf.bdev_conf.store_conf.cluster_size')\")" \
		"every slice store has the pool's cluster size"
	assert_jq "$d" "(.cntlr_info.ns_id_to_gate_info[\"$NS1_ID\"] | .mode == \"GATE_MODE_PASS\" and .state == \"GATE_STATE_ACTIVE\")" \
		"the namespace's gate passes IO on the primary"

	cnid=$(ca_cn_id "$PRIMARY_ADDR")
	listing=$(ls_tgt_listing "$(ca_cn_role "$PRIMARY_ADDR")") || die "the primary's listing"
	for s in $(sp_field '.sp_conf.slice_id_list[]'); do
		assert_jq "$listing" "any(.lvstores[]; . == \"$CA_DNV_PREFIX-$(hex16 "$CLUSTER_ID")-$(hex16 "$SP_ID")-$(hex16 "$s")\")" \
			"the primary's dnv_tgt holds slice $s's store"
	done
	ncn=$(jq_of "$listing" "[.controllers[] | select(startswith(\"$(ca_obj "$cnid" c9 "$SP_ID")\"))] | length")
	assert_eq "$ncn" "$(sp_field "[$CA_LEGS] | length")" \
		"the primary's dnv_tgt holds one bdev_nvme controller per leg"

	ca_inspect "$STANDBY_CNTLR_ID" || die "cntlr inspect of the standby failed"
	ops_standby_ready "$STANDBY_CNTLR_ID" "$NS1_ID" ||
		die "the standby does not report the standby's shape: $CTL_OUT"
	listing=$(ls_tgt_listing "$(ca_cn_role "$STANDBY_ADDR")") || die "the standby's listing"
	assert_jq "$listing" '(.lvstores | length) == 0 and (.controllers | length) == 0' \
		"the standby's dnv_tgt holds no store and no leg controller"
}

# --- step 5 -----------------------------------------------------------------
#
# The level ladder. READONLY by the gate (lab.read_only):
# reads served, writes, unmaps and Write Zeroes failed with a status, the
# data unchanged. NO_STORE under IO is a pause (lab.teardown_ladder (a),
# single_path (b)): a hold at NO_STORE, where every
# gate has no base, fails IO with ANA Inaccessible and the listener reads
# inaccessible, so that hosts wait. host0, a Linux host, waits through it: its
# write loop rewrites setup's own bytes of SS0's namespace, one synchronous
# write at a time, and none fails; the write in flight waits out the hold
# (single_path (b)). host1, the SPDK host, runs its load through it: bdev_nvme
# waits while a path may become usable and stops once every path has read
# ANA Inaccessible for the target's ANA transition time (ANATT, 10 s,
# spdk-26.09/lib/nvmf/ctrlr.c ANA_TRANSITION_TIME_IN_SEC; bdev_nvme.c
# any_io_path_may_become_available), failing the IOs that wait then with that
# status, where a Linux host waits on (it applies ANATT to the ANA change
# state only). A hold is longer than that (the rung itself takes seconds), so
# host1's load may fail IO, and only so (lab.teardown_ladder (a) holds as long
# and takes the same rule: dataplane/lab/dnvlab/hostcheck.py anatt_explains):
# none before ANATT less a slack after the level was set, every error
# completion of the hold ANA Inaccessible, none once the pool is back, and the
# journal verifies (nothing lost, nothing back in time). A sampler on the lane
# reads the load's counts four times a second through the hold. Then the
# whole ladder down to DISABLE and back
# (lab.teardown_ladder (b)), each rung awaited on the primary's
# applied_revision and holding exactly the layers its level keeps
# (agent/cnagent/levels.go layersOf), the rest reported MISSING with
# RES_REASON_SP_LEVEL; a standby holds the subsystem and namespaces of its
# level alone.
OPS_HOLD_S=10
OPS_ANATT_S=10
OPS_ANATT_SLACK_S=1.5
# How long after the pool is back (the READWRITE rung) host1 may still fail
# an IO that waited: the host learns the path's state by an ANA change event
# and its log page read, and retries a waiting IO once a second.
OPS_BACK_S=2
# The sampler: host1's load counts by dnvtest_load_status, "<time> <write
# failures> <read failures> <submit failures>" a line (the time is the lane's
# clock, ls_now's), until its stop file appears or its bound passes.
OPS_H1_SAMPLER_PY='
import json, os, socket, sys, time
sock, name, stop, secs = sys.argv[1], sys.argv[2], sys.argv[3], float(sys.argv[4])
end = time.time() + secs
i = 0
while time.time() < end and not os.path.exists(stop):
    i += 1
    try:
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(5)
        s.connect(sock)
        s.sendall(json.dumps({"jsonrpc": "2.0", "id": i, "method": "dnvtest_load_status",
                              "params": {"name": name}}).encode())
        buf, r = b"", None
        while r is None:
            d = s.recv(65536)
            if not d:
                break
            buf += d
            try:
                r = json.loads(buf.decode())
            except ValueError:
                pass
        s.close()
        st = (r or {}).get("result") or {}
        print("%.6f %d %d %d" % (time.time(), st.get("write_failures", 0),
                                 st.get("read_failures", 0), st.get("submit_failures", 0)),
              flush=True)
    except OSError as e:
        print("%.6f err %s" % (time.time(), e), flush=True)
    time.sleep(0.25)
'

# ops_layers <level>: the row maps of the primary that the level keeps OK,
# then those it suppresses, "keep|drop".
ops_layers() {
	local host='ss_id_to_subsystem ns_id_to_namespace ns_id_to_gate'
	local stack='slice_id_to_concat slice_id_to_store'
	case "$1" in
	READWRITE | READONLY | NO_CLONE) printf '%s leg_id_to_leg grp_id_to_mirror %s|' "$host" "$stack" ;;
	NO_STORE) printf '%s leg_id_to_leg grp_id_to_mirror|%s' "$host" "$stack" ;;
	NO_MIRROR | NO_MIGRATION) printf '%s leg_id_to_leg|grp_id_to_mirror %s' "$host" "$stack" ;;
	NO_SIDE) printf '%s|leg_id_to_leg grp_id_to_mirror %s' "$host" "$stack" ;;
	DISABLE) printf '|%s leg_id_to_leg grp_id_to_mirror %s' "$host" "$stack" ;;
	*) die "ops_layers: '$1'" ;;
	esac
}

# ops_rung_ready <level> <min applied revision>: the primary has applied the
# level's revision and reports its layers; the standby its host side.
OPS_RUNG_LAST=""
ops_rung_ready() {
	local lvl=$1 rev=$2 d m keep drop mode
	ca_inspect "$PRIMARY_CNTLR_ID" || return 1
	d=$CTL_OUT
	[ "$(jq_of "$d" '.applied_revision | tonumber')" -ge "$rev" ] || return 1
	keep=$(ops_layers "$lvl")
	drop=${keep#*|}
	keep=${keep%%|*}
	for m in $keep; do
		ca_rows_are "$d" ".cntlr_info.$m" OK || { OPS_RUNG_LAST="$m not OK"; return 1; }
	done
	for m in $drop; do
		ca_rows_are "$d" ".cntlr_info.$m" SUPPRESSED || { OPS_RUNG_LAST="$m not suppressed"; return 1; }
	done
	case "$lvl" in
	READWRITE) mode=GATE_MODE_PASS ;;
	READONLY | NO_CLONE) mode=GATE_MODE_FAIL_WRITES ;;
	*) mode="" ;;
	esac
	if [ -n "$mode" ]; then
		[ "$(jq_of "$d" "(.cntlr_info.ns_id_to_gate_info // {})[\"$NS1_ID\"].mode // \"\"")" = "$mode" ] ||
			{ OPS_RUNG_LAST="the gate's mode is not $mode"; return 1; }
		ca_rows_are "$d" '[.cntlr_info.td_id_to_volume[]?.slice_id_to_lvol[]?]' OK ||
			{ OPS_RUNG_LAST="volume rows not OK"; return 1; }
	elif [ "$lvl" != DISABLE ]; then
		[ "$(jq_of "$d" "(.cntlr_info.ns_id_to_gate_info // {})[\"$NS1_ID\"].state // \"\"")" = GATE_STATE_NO_BASE ] ||
			{ OPS_RUNG_LAST="the gate has a base"; return 1; }
		ca_rows_are "$d" '[.cntlr_info.td_id_to_volume[]?.slice_id_to_lvol[]?]' SUPPRESSED ||
			{ OPS_RUNG_LAST="volume rows not suppressed"; return 1; }
	fi
	ca_inspect "$STANDBY_CNTLR_ID" || return 1
	d=$CTL_OUT
	[ "$(jq_of "$d" '.applied_revision | tonumber')" -ge "$rev" ] || return 1
	if [ "$lvl" = DISABLE ]; then
		ca_rows_are "$d" .cntlr_info.ss_id_to_subsystem SUPPRESSED || return 1
	else
		ca_rows_are "$d" .cntlr_info.ss_id_to_subsystem OK || return 1
	fi
	ca_rows_are "$d" .cntlr_info.grp_id_to_mirror EMPTY && ca_rows_are "$d" .cntlr_info.leg_id_to_leg EMPTY
}

# ops_level <level>: `sp set-level`, then the rung awaited.
ops_level() {
	local rev
	ctl_ok sp set-level --level "$1"
	sp_refresh
	assert_field "$SP_JSON" '.sp_conf.sp_level' "SP_LEVEL_$1" "the stored sp_level"
	rev=$(sp_field '.sp_rev.revision')
	OPS_RUNG_LAST=""
	wait_until "$WAIT_BUILD" "the pool's cntlrs to apply SP_LEVEL_$1 (revision $rev)" \
		ops_rung_ready "$1" "$rev"
	log "  SP_LEVEL_$1 applied at revision $rev"
}

# ops_side_exports <want>: the disk nodes export the pool's sides (yes), or
# list no leg subsystem of the pool (no), by every disk node's listing.
ops_side_exports() {
	local want=$1 r out n
	n=0
	for r in $(sp_field "[$CA_SIDES | .addr_port] | unique | .[]"); do
		out=$(ls_rpc "$(ca_dn_role "$r")" nvmf_get_subsystems) || return 1
		n=$((n + $(jq_of "$out" "[.[] | select(.nqn | startswith(\"$(ca_nqn 5 "$SP_ID")\"))] | length")))
	done
	if [ "$want" = yes ]; then
		[ "$n" -gt 0 ]
	else
		[ "$n" = 0 ]
	fi
}

# host0's write loop of the hold: the first MiB of setup's pattern, 4 KiB a
# write, into the same blocks of SS0's namespace, which hold it (SHA0).
OPS_WLOOP_SLOTS=256

# ops_wloop_judge <wloop_stat line> <t0> <t1>: no write of host0's loop
# failed, and one waited out the hold (its longest write at least the hold
# after the rung): a Linux host waits at a level that releases the gates.
ops_wloop_judge() {
	local line=$1 ok fail max
	ok=$(sed -n 's/^ok=\([0-9]*\) .*/\1/p' <<< "$line" | head -n 1)
	fail=$(sed -n 's/^ok=[0-9]* fail=\([0-9]*\) .*/\1/p' <<< "$line" | head -n 1)
	max=$(sed -n 's/.* max_write_ms=\([0-9]*\) .*/\1/p' <<< "$line" | head -n 1)
	[ -n "$ok" ] && [ -n "$fail" ] && [ -n "$max" ] || die "host0: the write loop's summary reads '$line'"
	[ "$fail" = 0 ] || die "host0's write loop failed $fail write(s) at SP_LEVEL_NO_STORE, where a Linux host waits: $line"
	[ "$ok" -gt 0 ] || die "host0's write loop completed no write: $line"
	[ "$max" -ge "$((OPS_HOLD_S * 1000))" ] ||
		die "host0's longest write took ${max} ms, less than the hold's ${OPS_HOLD_S}s: no write waited out the hold"
	log "  $(ls_pause "host0's longest write, through the hold" 0 "$(awk -v m="$max" 'BEGIN { printf "%.3f", m / 1000 }')")"
	log "  (the hold from the level set to the pool back: $(awk -v a="$2" -v b="$3" 'BEGIN { printf "%.2f", b - a }')s)"
}

# ops_h1_codes: host1's error completions of its load's bdev by status
# (bdev_get_iostat's nvme_error, which the host's nvme_error_stat keeps), as
# one JSON object {status: count}; it fails when the bdev's entry or its
# nvme_error object cannot be read. Called inside $(...), where a die ends
# the subshell alone: its caller dies on the failure.
ops_h1_codes() {
	local out codes
	out=$(ls_rpc host1 bdev_get_iostat "{\"names\":[\"$H1_LOAD_BDEV\"]}") || return 1
	codes=$(jq_of "$out" "[.bdevs[]? | select(.name == \"$H1_LOAD_BDEV\")][0]
		| (.driver_specific // {}).nvme_error // empty | .status_code // {} | tojson") || return 1
	[ -n "$codes" ] || return 1
	printf '%s' "$codes"
}

# ops_h1_sampler_start <load> / ops_h1_sampler_stop: the sampler of host1's
# load (OPS_H1_SAMPLER_PY), a process of host1's role; the stop prints its
# sample lines.
ops_h1_sampler_start() {
	local stop
	stop="$(ls_dir host1)/h1samp.stop"
	lane_sudo rm -f "$stop" || die "host1: the sampler's stop file could not be cleared"
	ls_start host1 h1samp -- python3 -c "$OPS_H1_SAMPLER_PY" "$(ls_tgt_sock host1)" "$1" \
		"$stop" 300 > /dev/null || die "host1: the load sampler did not start"
}

ops_h1_sampler_stop() {
	local i
	lane_sudo touch "$(ls_dir host1)/h1samp.stop" || die "host1: the sampler's stop file"
	for ((i = 0; i < 20; i++)); do
		ls_alive host1 h1samp || break
		sleep 0.5
	done
	ls_alive host1 h1samp && { ls_kill host1 h1samp || die "host1: the sampler would not stop"; }
	lane_sudo cat "$(ls_log host1 h1samp)" | grep -E '^[0-9]+\.[0-9]+ [0-9]+ [0-9]+ [0-9]+$' || true
}

# ops_h1_hold_judge <samples> <t0> <t1> <codes before> <codes after>: host1's
# load through the hold failed no IO, or failed only as the SPDK host's ANA
# transition timeout makes it (the step's comment); prints the failures.
ops_h1_hold_judge() {
	local samples=$1 t0=$2 t1=$3 c0=$4 c1=$5 n failures first at_back submit tail delta
	read -r n failures first at_back submit tail < <(printf '%s\n' "$samples" |
		awk -v t0="$t0" -v t1="$t1" -v back="$OPS_BACK_S" '
		NF == 4 {
			n++; f = $2 + $3
			if ($4 > sf) sf = $4
			if (f > 0 && first == "") first = $1 - t0
			if ($1 <= t1 + back) at_back = f
			last = f; tl = $1 - t1
		}
		END { printf "%d %d %s %d %d %s\n", n, last, (first == "" ? "-" : first), at_back, sf, tl }')
	[ "${n:-0}" -gt 0 ] || die "host1: the load sampler read nothing through the hold"
	awk -v a="$tail" -v b="$OPS_BACK_S" 'BEGIN { exit !(a >= b) }' ||
		die "host1: the load sampler stopped ${tail}s after the pool was back, before ${OPS_BACK_S}s"
	[ "$submit" = 0 ] || die "host1's load failed $submit submission(s) in the hold"
	delta=$("$JQ" -n -c --argjson a "$c0" --argjson b "$c1" \
		'$b | to_entries | map(select(.value > ($a[.key] // 0)) | {(.key): (.value - ($a[.key] // 0))}) | add // {}')
	if [ "$failures" = 0 ]; then
		log "  host1's load failed no IO through the hold ($n samples; error completions $delta)"
		printf '0'
		return 0
	fi
	awk -v f="$first" -v a="$OPS_ANATT_S" -v s="$OPS_ANATT_SLACK_S" 'BEGIN { exit !(f >= a - s) }' ||
		die "host1's load failed IO ${first}s after the level was set, before the SPDK host's ANATT (${OPS_ANATT_S}s): no wait"
	[ "$failures" = "$at_back" ] ||
		die "host1's load failed $((failures - at_back)) IO(s) more than ${OPS_BACK_S}s after the pool was back"
	# The IOs the SPDK host fails at its ANATT carry no NVMe status: they
	# waited for a path the controller's ANA change had made inaccessible.
	# An IO the gate failed before that change reached the host completes
	# with ANA Inaccessible, and any other status is a failure of another
	# kind. So the hold's error completions are ANA Inaccessible or none.
	assert_jq "$delta" 'keys | all(test("inaccessible"))' \
		"host1's error completions in the hold are ANA Inaccessible alone ($delta)"
	log "  host1's load failed $failures IO(s), from ${first}s after the level was set, every error completion ANA Inaccessible ($delta, none when the ANA change reached the host before an IO the gate failed): the SPDK host's ANA transition timeout ($n samples)"
	printf '%s' "$failures"
}

# ops_h1_hold_end <load> <failures judged>: the load stopped with exactly the
# failures the hold's judge took, no violation, no submission failure, and its
# journal verified.
ops_h1_hold_end() {
	local out
	out=$(ca_rpc host1 dnvtest_load_stop "{\"name\":\"$1\",\"timeout_ms\":120000}")
	log "  host1 load $1: $(jq_of "$out" \
		'{ios, writes, reads, write_failures, read_failures, submit_failures, violations, stuck} | tojson')"
	assert_jq "$out" "(.stuck // false) == false and .submit_failures == 0 and .violations == 0 and
		.writes > 0 and (.write_failures + .read_failures) == $2" \
		"host1's load $1 failed no IO but the $2 the hold's judge took, and saw no violation"
	ca_h1_verify "$H1_LOAD_BDEV" 0 "$((4 * TD_UNIT / 4096))" load "a hold at SP_LEVEL_NO_STORE"
}

ops_levels() {
	stage 05 "sp set-level: read-only by the gate, a hold at NO_STORE under IO, the whole ladder down to DISABLE and back"
	local dev got out lvl a t0 t1 r p op codes0 codes1 samples h1_failed
	dev=$(host_dev "$UUID1")
	sp_refresh
	sp_read_roles

	# READONLY: reads served, writes failed by the gate, the media unchanged.
	ops_level READONLY
	host_drop_caches 0 || die "host0: dropping caches at SP_LEVEL_READONLY failed"
	got=$(host_sha_range 0 "$dev" "$BASELINE_MIB") || die "host0's read at SP_LEVEL_READONLY failed"
	assert_eq "$got" "$SHA0" "host0 still reads its data at SP_LEVEL_READONLY"
	out=$(host_write_probe 0 /dev/zero "$dev" 1 0) || die "host0: the write probe failed to run"
	case "$out" in
	*rc=0*) log "  dd reported its write at SP_LEVEL_READONLY done; the media check decides" ;;
	*) log "  host0's write at SP_LEVEL_READONLY failed, as the gate fails it ($out)" ;;
	esac
	host_drop_caches 0 || die "host0: dropping caches after the refused write failed"
	got=$(host_sha_range 0 "$dev" "$BASELINE_MIB") || die "host0's read after the refused write failed"
	assert_eq "$got" "$SHA0" "the refused write changed nothing on the media"
	for op in write write_zeroes unmap; do
		p="{\"bdev\":\"$H1_LOAD_BDEV\",\"op\":\"$op\",\"offset_blocks\":0,\"num_blocks\":8,\"seed\":$((OPS_SEED + 7))}"
		r=$(ca_rpc host1 dnvtest_io "$p")
		assert_jq "$r" '.status == "failed"' "host1's $op at SP_LEVEL_READONLY fails"
		log "  host1's $op at SP_LEVEL_READONLY: $(jq_of "$r" '{status, nvme_sct, nvme_sc} | tojson')"
	done
	r=$(ca_rpc host1 dnvtest_io "{\"bdev\":\"$H1_LOAD_BDEV\",\"op\":\"read\",\"offset_blocks\":0,\"num_blocks\":8}")
	assert_jq "$r" '.status == "success"' "host1's read at SP_LEVEL_READONLY succeeds"
	ca_h1_verify "$H1_LOAD_BDEV" 0 "$((4 * TD_UNIT / 4096))" load "after the refused writes"
	ops_level READWRITE

	# NO_STORE under IO: a pause. host0's write loop and host1's load through
	# the hold (the step's comment).
	ops_load ops-hold
	out=$(helper_host 0 wloop_start "$UUID1" "$PATTERN0" "$OPS_WLOOP_SLOTS" 300) ||
		die "host0: the write loop did not start"
	log "  host0: $out"
	codes0=$(ops_h1_codes) || die "host1: the error completions of $H1_LOAD_BDEV (bdev_get_iostat's nvme_error) could not be read"
	ops_h1_sampler_start ops-hold
	sleep 2
	t0=$(ls_now)
	ops_level NO_STORE
	sleep "$OPS_HOLD_S"
	ops_level READWRITE
	t1=$(ls_now)
	ca_pause "SP_LEVEL_NO_STORE for ${OPS_HOLD_S}s after its rung, under host0's writes and host1's load" "$t0" "$t1"
	sleep "$((OPS_BACK_S + 2))"
	samples=$(ops_h1_sampler_stop)
	codes1=$(ops_h1_codes) || die "host1: the error completions of $H1_LOAD_BDEV (bdev_get_iostat's nvme_error) could not be read"
	out=$(helper_host 0 wloop_stop) || die "host0: the wloop_stop verb failed"
	assert_eq "$out" "wloop=stopped" "host0's write loop stopped by its stop file"
	out=$(helper_host 0 wloop_stat) || die "host0: the write loop's summary could not be read"
	log "  host0 write loop: $out"
	ops_wloop_judge "$out" "$t0" "$t1"
	h1_failed=$(ops_h1_hold_judge "$samples" "$t0" "$t1" "$codes0" "$codes1")
	ops_h1_hold_end ops-hold "$h1_failed"
	check_sha0 "after a hold at SP_LEVEL_NO_STORE"

	# The whole ladder; host1 leaves before DISABLE takes the subsystem.
	for lvl in READONLY NO_CLONE NO_STORE NO_MIRROR NO_MIGRATION; do
		ops_level "$lvl"
	done
	ops_level NO_SIDE
	wait_until "$WAIT_PROVISION" "the disk nodes to export no side of $SP at SP_LEVEL_NO_SIDE" \
		ops_side_exports no
	ca_h1_detach "$H1_OPS"
	ops_level DISABLE
	for lvl in NO_SIDE NO_MIGRATION; do
		ops_level "$lvl"
	done
	wait_until "$WAIT_PROVISION" "the disk nodes to export the sides of $SP again" ops_side_exports yes
	for lvl in NO_MIRROR NO_STORE NO_CLONE READONLY READWRITE; do
		ops_level "$lvl"
	done

	# Back at READWRITE: host0's controllers went connecting when DISABLE took
	# the subsystem; they come back live, or the connect makes new ones.
	wait_all_listed "$WAIT_BUILD" "both cntlrs of $SP to be in its discovery records after the ladder"
	disc_want_of_sp "$SS0"
	DISC_LAST=""
	wait_until "$WAIT_HOST" "the cdc to serve $SS0 to host0 after the ladder" host_disc_is 0
	wait_ns_exported_all "$SS0" "$SS0_ID" "$NS1_ID" "$WAIT_BUILD"
	host_connect_all 0 "$SS0"
	for a in "$PRIMARY_TRADDR" "$STANDBY_TRADDR"; do
		wait_until "$WAIT_HOST" "host0's path to $a for $SS0 to be live again after the ladder" \
			host_path_live 0 "$SS0" "$a"
	done
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1" optimized
	wait_dev 0 "$UUID1"
	ca_h1_attach "$H1_OPS" "$SS0"
	ca_h1_bdev_wait "$H1_LOAD_BDEV"
	ca_h1_verify "$H1_LOAD_BDEV" 0 "$((4 * TD_UNIT / 4096))" load "after the whole ladder"
	check_sha0 "after the whole sp_level ladder down to DISABLE and back"
}

# --- step 6 -----------------------------------------------------------------
#
# A snapshot and the has-data bitmap read (F4: the volume's allocated
# clusters per slice, mapped through the stripe): refused for a volume a
# served namespace exports, answered for the snapshot, which no namespace
# exports: a bit is set where the slice's lvol holds no data. Setup's pattern,
# BASELINE_MIB at offset 0, gave slice 0's lvol its first clusters; the rest of
# the slice's clusters hold none.
ops_snapshot() {
	stage 06 "td create --ori (a snapshot), td get-bm of its slice 0, a second td"
	local snapid t0id hex bytes unit cl units0 written total k bit

	ctl_ok td create --name "$SNAP0" --ori "$TD0" --size 0
	snapid=$(jq_of "$CTL_OUT" '.td_id')
	case "$snapid" in
	'' | *[!0-9]* | 0) die "td create --ori returned td_id '$snapid'" ;;
	esac
	wait_until "$WAIT_PROVISION" "$SNAP0 to report created" td_created "$SNAP0"
	t0id=$(jq_of "$CTL_OUT" ".name_to_td.$TD0.td_id")
	assert_field "$CTL_OUT" ".name_to_td.$SNAP0.size" "$TD0_SIZE" "a snapshot takes its origin's size"
	assert_field "$CTL_OUT" ".name_to_td.$SNAP0.origin_td_id" "$t0id" "$SNAP0's origin is $TD0"

	ctl_fail FAILED_PRECONDITION td get-bm --name "$TD0" --slice-idx 0 --start 0 --cnt 0
	ctl_ok td get-bm --name "$SNAP0" --slice-idx 0 --start 0 --cnt 0
	assert_jq "$CTL_OUT" '(.byte_cnt | type) == "number"' "byte_cnt renders as a bare number"
	bytes=$(jq_of "$CTL_OUT" '.byte_cnt')
	hex=$(jq_of "$CTL_OUT" '.bitmap_hex')
	assert_eq "${#hex}" "$((bytes * 2))" "bitmap_hex is two hex digits per byte"

	# Which clusters of slice 0's lvol setup's pattern wrote: stripe unit u
	# k of the volume lies in slice k mod SLICE_CNT, at unit k / SLICE_CNT of
	# that slice's lvol.
	sp_refresh
	unit=$(sp_field '.sp_conf.bdev_conf.stripe_conf.unit')
	cl=$(sp_field '.sp_conf.bdev_conf.store_conf.cluster_size')
	case "$unit$cl" in
	'' | *[!0-9]*) die "sp get carried stripe unit '$unit', cluster size '$cl'" ;;
	esac
	units0=$(((BASELINE_MIB * 1048576 / unit + SLICE_CNT - 1) / SLICE_CNT))
	written=$(((units0 * unit + cl - 1) / cl))
	total=$((TD0_SIZE / SLICE_CNT / cl))
	assert_ge "$((bytes * 8))" "$total" "the bitmap covers slice 0's $total clusters"
	for ((k = 0; k < total; k++)); do
		bit=$(((16#${hex:$((k / 8 * 2)):2} >> (k % 8)) & 1))
		if [ "$k" -lt "$written" ]; then
			assert_eq "$bit" 0 "cluster $k of slice 0 of $SNAP0 holds setup's pattern (bit clear)"
		else
			assert_eq "$bit" 1 "cluster $k of slice 0 of $SNAP0 holds no data (bit set)"
		fi
	done
	log "  $SNAP0's slice 0: $written of $total clusters hold data"

	ctl_ok td create --name "$TD1" --size "$TD0_SIZE"
	wait_until "$WAIT_PROVISION" "$TD1 to report created" td_created "$TD1"
	assert_field "$CTL_OUT" ".name_to_td | has(\"$SNAP0\") and has(\"$TD1\") and has(\"$TD0\")" true \
		"the pool holds $TD0, its snapshot $SNAP0 and $TD1"
	check_sha0 "after a snapshot of $TD0 and a second thin device"
}

# --- step 7 -----------------------------------------------------------------
#
# The two namespace mutators on the gate: a park (ns set-suspended) fails
# and drains the gate's IO and sets the namespace's listener inaccessible,
# the host keeping its device; a repoint (ns set-dev) suspends the gate and
# resumes it onto another volume's base (gate.host_suspend_swap), the host
# reading the new volume through the same namespace. No host IO while the
# namespace is parked.

ops_gate_parked() { # <true|false>
	ca_inspect "$PRIMARY_CNTLR_ID" || return 1
	[ "$(jq_of "$CTL_OUT" "(.cntlr_info.ns_id_to_gate_info // {})[\"$NS1_ID\"].parked_drained // false")" = "$1" ]
}

# ops_base_is_td <role> <base> <td id>: the bdev <base> on the role's
# dnv_tgt is the volume's base (agent/cnagent/volumes.go volBase): at one
# slice its lvol, named by its UUID, whose own name in its store is c3-<td
# id> (bdev_lvol_get_lvols); over several slices its stripe, whose name
# carries the volume's id.
ops_base_is_td() {
	local id out
	id=$(hex16 "$3")
	[ -n "$2" ] || return 1
	case $2 in *"$id"*) return 0 ;; esac
	out=$(ls_rpc "$1" bdev_lvol_get_lvols) || return 1
	[ "$(jq_of "$out" "[.[]? | select(.uuid == \"$2\" or .name == \"$2\" or .alias == \"$2\")
		| select(.name == \"c3-$id\")] | length")" -ge 1 ]
}

# ops_repointed <td id> <mark>: the primary's agent resumed the gate onto
# the volume's base (ops_base_is_td) after the mark.
ops_repointed() {
	local role base
	role=$(ca_cn_role "$PRIMARY_ADDR")
	while IFS= read -r base; do
		ops_base_is_td "$role" "$base" "$1" && return 0
	done < <(ca_rpc_calls "$role" agent "$2" dnv_gate_resume "(.error == null)" |
		"$JQ" -r '.params.base // empty')
	return 1
}

ops_td_id() { # <td name>
	ctl_ok td list
	jq_of "$CTL_OUT" ".name_to_td.$1.td_id"
}

ops_namespace() {
	stage 07 "ns set-suspended (a park), then ns set-dev to a new volume, to the snapshot and back"
	local dev zero mark role gate cnid out td1_id

	dev=$(host_dev "$UUID1")
	ctl_ok ns set-suspended --nqn "$SS0" --idx 1 --suspended
	assert_field "$CTL_OUT" '.ns_id' "$NS1_ID" "UpdateNamespaceSuspendedReply.ns_id"
	wait_until "$WAIT_PROVISION" "the primary's gate of $SS0 ns 1 to be parked and drained" \
		ops_gate_parked true
	assert_field "$CTL_OUT" ".cntlr_info.ns_id_to_gate[\"$NS1_ID\"].reason" RES_REASON_PARKED \
		"the namespace's gate row names the park"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1" inaccessible
	host_dev_present 0 "$UUID1" ||
		die "host0 lost $dev while the namespace was parked: a park keeps the namespace"
	ctl_ok ns set-suspended --nqn "$SS0" --idx 1 --suspended=false
	wait_until "$WAIT_PROVISION" "the primary's gate of $SS0 ns 1 to serve again" ops_gate_parked false
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID1" optimized
	check_sha0 "after a park and its end"

	zero=$(host_sha_range 0 /dev/zero "$BASELINE_MIB") || die "host0: digesting /dev/zero failed"
	assert_ne "$zero" "$SHA0" "the all-zero digest differs from SHA0"
	role=$(ca_cn_role "$PRIMARY_ADDR")
	mark=$(ca_log_mark "$role" agent)
	ctl_ok ns set-dev --nqn "$SS0" --idx 1 --td "$TD1"
	host_wait_sha 0 "$dev" "$BASELINE_MIB" "$zero" "$WAIT_HOST" \
		"host0 to read $TD1's zeros through the same namespace"
	td1_id=$(ops_td_id "$TD1")
	wait_until "$WAIT_PROVISION" "the primary's agent to resume the gate onto $TD1's base" \
		ops_repointed "$td1_id" "$mark"
	assert_ge "$(ca_rpc_count "$role" agent "$mark" dnv_gate_suspend)" 1 \
		"the repoint suspended the gate before its resume"
	cnid=$(ca_cn_id "$PRIMARY_ADDR")
	gate=$(ca_gate_name "$cnid" "$NS1_ID")
	out=$(ca_rpc "$role" dnv_gate_get "{\"name\":\"$gate\"}")
	ops_base_is_td "$role" "$(jq_of "$out" '(if type == "array" then .[0] else . end).base.name // empty')" "$td1_id" ||
		die "the primary's gate $gate has no base of $TD1: $(jq_of "$out" '(if type == "array" then .[0] else . end).base | tojson')"

	ctl_ok ns set-dev --nqn "$SS0" --idx 1 --td "$SNAP0"
	host_wait_sha 0 "$dev" "$BASELINE_MIB" "$SHA0" "$WAIT_HOST" \
		"host0 to read $SNAP0's data, setup's pattern, through the same namespace"
	assert_eq "$(host_write_probe 0 /dev/zero "$dev" 1)" rc=0 \
		"host0's write of 1 MiB of zeros through the namespace on $SNAP0"
	zero=$(host_sha_range 0 /dev/zero 1) || die "host0: digesting /dev/zero failed"
	host_drop_caches 0 || die "host0: dropping caches failed"
	host_wait_sha 0 "$dev" 1 "$zero" "$WAIT_HOST" "host0 to read back its zeros from $SNAP0"
	ctl_ok ns set-dev --nqn "$SS0" --idx 1 --td "$TD0"
	check_sha0 "after the namespace was repointed back at $TD0, which the write to $SNAP0 did not reach"
}

# --- step 8 -----------------------------------------------------------------
#
# `disabled` on a node is a scheduling flag: the allocator no longer sees it,
# the node's agent and what it serves are untouched. A grow white-listed to
# one disk node agent on each of LEGS disk-node machines, one of them
# disabled, finds LEGS - 1 candidates in distinct locations and is refused;
# the same for a cntlr on a disabled controller node.
OPS_FREE=()
ops_pick_dns() {
	local used v k addr best hit
	used=$(sp_field "[$CA_SIDES | .addr_port] | .[]")
	OPS_FREE=()
	for v in "${!DN[@]}"; do
		best=""
		for ((k = 0; k < DNS_PER_VM; k++)); do
			addr=$(dn_addr "$v" "$k")
			hit=$(printf '%s\n' "$used" | grep -cxF -- "$addr" || true)
			if [ "$hit" = 0 ]; then
				best=$addr
				break
			fi
			[ -n "$best" ] || best=$addr
		done
		OPS_FREE+=("$best")
	done
}

ops_disabled() {
	stage 08 "dn set-disabled and cn set-disabled, each proven by a refusal"
	local victim white gslice idle idleaddr before_grps before_cntlrs

	sp_refresh
	sp_read_roles
	before_grps=$(sp_field "[$CA_GRPS] | length")
	before_cntlrs=$(sp_field '.cntlr_list | length')
	ops_pick_dns
	[ "${#OPS_FREE[@]}" -ge "$LEGS" ] ||
		die "step 8 needs $LEGS disk-node machines, the run has ${#OPS_FREE[@]}"
	victim=${OPS_FREE[0]}
	white=$(
		IFS=,
		printf '%s' "${OPS_FREE[*]:0:$LEGS}"
	)
	log "  disabling $victim; white list for the grow: $white"
	gslice=$(sp_field ".sp_conf.slice_id_list[$((SLICE_CNT > 2 ? 2 : SLICE_CNT - 1))]")

	ctl_ok dn set-disabled --addr "$victim" --disabled
	ctl_ok dn get --addr "$victim"
	assert_field "$CTL_OUT" '.dn_conf.disabled' true "$victim is stored disabled"
	ctl_fail_grep RESOURCE_EXHAUSTED "disk nodes with" \
		sp grow-slice --slice "$gslice" --ext "$INIT_EXT_CNT" --dn-white "$white"
	ctl_ok dn set-disabled --addr "$victim" --disabled=false
	ctl_ok dn get --addr "$victim"
	assert_field "$CTL_OUT" '.dn_conf.disabled' false "$victim is stored enabled again"

	[ "$IDLE_CN" -ge 0 ] || die "step 8 needs a controller node with no cntlr of $SP"
	idle=$IDLE_CN
	idleaddr=$(cn_addr "$idle")
	ctl_ok cn set-disabled --addr "$idleaddr" --disabled
	ctl_ok cn get --addr "$idleaddr"
	assert_field "$CTL_OUT" '.cn_conf.disabled' true "cn$idle is stored disabled"
	ctl_fail_grep RESOURCE_EXHAUSTED "no controller node" \
		cntlr create --slot 2 --cn-white "$idleaddr"
	ctl_ok cn set-disabled --addr "$idleaddr" --disabled=false
	ctl_ok cn get --addr "$idleaddr"
	assert_field "$CTL_OUT" '.cn_conf.disabled' false "cn$idle is stored enabled again"

	sp_refresh
	assert_eq "$(sp_field "[$CA_GRPS] | length")" "$before_grps" "the refused grow-slice added no group"
	assert_field "$SP_JSON" '.cntlr_list | length' "$before_cntlrs" \
		"the refused cntlr create added no controller"
}

# --- step 9 -----------------------------------------------------------------

ops_delete_tds() {
	stage 09 "td delete $SNAP0, $TD1 and $TD_LOAD, leaving only $TD0 for the teardown"
	ca_h1_detach "$H1_OPS"
	ctl_ok ns delete --nqn "$SS0" --idx "$LOAD_IDX"
	assert_field "$CTL_OUT" '.ns_id' "$LOAD_NS_ID" "DeleteNamespaceReply.ns_id"
	wait_dev_gone 0 "$UUID_LOAD"
	ctl_ok td delete --name "$SNAP0"
	ctl_ok td delete --name "$TD1"
	ctl_ok td delete --name "$TD_LOAD"
	ctl_ok td list
	assert_field "$CTL_OUT" '.name_to_td | length' 1 "only $TD0 is left for the teardown"
	assert_jq "$CTL_OUT" ".name_to_td | has(\"$TD0\")" "and it is $TD0"
	check_sha0 "after the three extra thin devices were deleted"
}

# --- step 10 ----------------------------------------------------------------
#
# A host's fstrim (lab.discard): host0 makes an ext4 file system on a volume
# of its own, writes OPS_TRIM_FILES files of OPS_TRIM_MIB MiB, removes them
# and runs fstrim; the pool's used bytes, read from `sp inspect` after each
# step from an observation made after it, grow by the files and then drop: a
# discard frees a slice store's cluster where it covers the cluster whole on
# its slice, asserted where the stripe unit is at least the cluster and
# logged where it is below. Then the files again, a snapshot of the volume,
# the files removed and fstrim: a discard on a volume with a snapshot below
# it frees no cluster.
TD_TRIM=s3
TD_TRIM_SNAP=s4
# A namespace index is 1 to common.MaxNsCntPerSs (architecture.md,
# Subsystems, namespaces: CreateNamespace); SS0 holds ns 1 alone here.
TRIM_IDX=2
UUID_TRIM=2b6f0cc9-04d2-4f1a-9c3e-1d0a5e7b8c09
OPS_TRIM_UNITS=64
OPS_TRIM_FILES=3
OPS_TRIM_MIB=4

# ops_trim <verb> [args…]: one of host0's file-system verbs (its helper's
# trim_mkfs, trim_fill, trim_unfill, trim_umount), bounded by the watchdog.
ops_trim() {
	local out
	out=$(ssh_host_watched 0 "bash $HELPER $*" "$WAIT_STAMP") ||
		host_watch_verdict $? 0 "the file system's $1" "$WAIT_STAMP" ||
		die "host0: the $1 verb failed: $out"
	printf '%s' "$out"
}

# ops_used_read reads `sp inspect` once. It is true when the primary's report
# reads every slice; the pool's data bytes in use are then in OPS_USED and
# the reply in CTL_OUT.
OPS_USED=""
ops_used_read() {
	ctl_try sp inspect || return 1
	[ "$(jq_of "$CTL_OUT" '[.space.slice_list[] | select(.read)] | length')" = "$SLICE_CNT" ] || return 1
	OPS_USED=$(jq_of "$CTL_OUT" '.space.used_data_bytes | tonumber')
	case "$OPS_USED" in
	'' | *[!0-9]*) return 1 ;;
	esac
}

# ops_used_fresh <label> puts into OPS_USED a reading of the pool's data bytes
# in use that was made after the caller's last step, and logs it with each
# slice's share in MiB.
#
# `sp inspect` answers from the primary's latest observation, which the cn
# agent reads about once per check round (cntlr_interval, which every cluster
# of the suite stores as common.DefaultHealthCheckInterval), and not at all
# while a converge of the cntlr runs, so a reading taken right after a step
# can still show the pool before it. The stamp the reply carries tells them
# apart, as freshRule (integtest/cnagentctl/fresh.go) does: an observation's
# obs_time is when its reading ended, one read or converge of a cntlr runs at
# a time, and a converge takes its locks only once a read has ended
# (dnagent.md SH28 to SH30). So the first observation newer than the one the
# first reply carries may have begun before the step, and one newer than that
# was made after it. The helper takes the first reply that carries the second
# new observation since its first reply, while no converge of the cntlr runs
# (converge_start unset); a reply of another primary or of a restarted agent
# starts the count again. It costs about two rounds. A discard or a write that
# has returned to the host is counted in the store already: a cluster is taken
# before its write goes down, and a discard that frees a cluster completes
# after the free.
OPS_FRESH_WHO=""
OPS_FRESH_SEEN=""
OPS_FRESH_NEW=0
ops_used_fresh() { # <label>
	OPS_FRESH_WHO=""
	OPS_FRESH_SEEN=""
	OPS_FRESH_NEW=0
	wait_until "$WAIT_PROVISION" \
		"sp inspect to read every slice from an observation made after the step ($1)" \
		ops_used_fresh_try
	log "  pool data in use $1: $OPS_USED bytes (observation of" \
		"$(jq_of "$CTL_OUT" '.obs_stamp.obs_time'); MiB a slice:" \
		"$(jq_of "$CTL_OUT" '[.space.slice_list[] | (.used_data_bytes // "0" | tonumber) / 1048576 | floor] | join(",")'))"
}
ops_used_fresh_try() {
	local who t
	ops_used_read || return 1
	who=$(jq_of "$CTL_OUT" '"\(.primary_cntlr_id) \(.obs_stamp.agent_start_time)"')
	t=$(jq_of "$CTL_OUT" '.obs_stamp.obs_time // ""')
	if [ "$who" != "$OPS_FRESH_WHO" ]; then
		OPS_FRESH_WHO=$who
		OPS_FRESH_SEEN=$t
		OPS_FRESH_NEW=0
		return 1
	fi
	if [ -n "$t" ] && [ "$t" != "$OPS_FRESH_SEEN" ]; then
		OPS_FRESH_SEEN=$t
		OPS_FRESH_NEW=$((OPS_FRESH_NEW + 1))
	fi
	[ "$OPS_FRESH_NEW" -ge 2 ] &&
		[ -z "$(jq_of "$CTL_OUT" '.obs_stamp.converge_start // ""')" ]
}

ops_fstrim() {
	stage 10 "fstrim on ext4 frees the files' clusters, and frees none with a snapshot below the volume"
	local bytes tdid nsid out used0 usedm used1 used2 usedr used3 used4 files cl unit
	sp_refresh
	sp_read_roles
	cl=$(sp_field '.sp_conf.bdev_conf.store_conf.cluster_size')
	unit=$(sp_field '.sp_conf.bdev_conf.stripe_conf.unit')
	case "$cl$unit" in
	'' | *[!0-9]*) die "sp get carried cluster size '$cl', stripe unit '$unit'" ;;
	esac
	bytes=$((OPS_TRIM_UNITS * TD_UNIT))
	files=$((OPS_TRIM_FILES * OPS_TRIM_MIB * 1048576))
	ctl_ok td create --name "$TD_TRIM" --size "$bytes"
	tdid=$(jq_of "$CTL_OUT" '.td_id')
	wait_until "$WAIT_PROVISION" "$TD_TRIM to report created" td_created "$TD_TRIM"
	ctl_ok ns create --nqn "$SS0" --idx "$TRIM_IDX" --td "$TD_TRIM" --uuid "$UUID_TRIM"
	nsid=$(jq_of "$CTL_OUT" '.ns_id')
	wait_ns_exported "$PRIMARY_CNTLR_ID" "$SS0 ns $TRIM_IDX on cn$PRIMARY_CN" "$SS0_ID" "$nsid"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$UUID_TRIM" optimized
	wait_dev 0 "$UUID_TRIM"

	# Every reading below is a fresh one (ops_used_fresh), and every bound is
	# asserted on it. A thin volume takes no cluster before its first write,
	# and the files' bytes are random, so after each fill the pool holds at
	# least the files' bytes over used0, whatever the layout: each cluster
	# maps as many bytes of the volume as it holds.
	ops_used_fresh "before the file system"
	used0=$OPS_USED
	out=$(ops_trim trim_mkfs "$UUID_TRIM")
	case "$out" in
	trim=mounted*) ;;
	*) die "host0: ext4 was not made and mounted on $TD_TRIM: $out" ;;
	esac
	ops_used_fresh "with the file system"
	usedm=$OPS_USED
	assert_ge "$usedm" "$used0" "mkfs, with no discard, freed no cluster"
	out=$(ops_trim trim_fill "$OPS_TRIM_FILES" "$OPS_TRIM_MIB")
	assert_eq "$out" "trim=filled bytes=$files" "host0: the files written and synced"
	ops_used_fresh "with the files"
	used1=$OPS_USED
	assert_ge "$used1" "$usedm" "the files' writes freed no cluster"
	assert_ge "$used1" "$((used0 + files))" \
		"the pool's data in use with the files: the files' $files bytes over the $used0 before the file system"
	out=$(ops_trim trim_unfill)
	case "$out" in
	trim=trimmed*) ;;
	*) die "host0: fstrim did not run: $out" ;;
	esac
	log "  host0: the files removed, $out"
	ops_used_fresh "after fstrim"
	used2=$OPS_USED
	# Where the stripe unit is at least the cluster, a file's extent holds
	# its clusters whole on their slices but at its two ends, so fstrim frees
	# them all but those. Where it is below, a cluster of a slice maps units
	# spread over slice_cnt x cluster bytes of the volume, and fstrim frees
	# only the clusters whose units all lie in one free extent of the file
	# system: how many depends on where ext4 put the files, so the drop is
	# logged, and only bounded by what the pool held with the files.
	if [ "$unit" -ge "$cl" ]; then
		assert_le "$used2" "$((used1 - files + 2 * OPS_TRIM_FILES * cl))" \
			"fstrim freed the files' clusters, all but two a file"
	else
		assert_le "$used2" "$used1" "fstrim took no cluster"
		log "  the stripe unit ($unit) is below the cluster ($cl): the drop is logged, not asserted"
	fi
	log "  pool data in use: $used0 before the file system, $usedm with it," \
		"$used1 with the files, $used2 after fstrim: $((used1 - used2)) bytes freed of the files' $files"

	# The same with a snapshot below the volume, whose discard frees nothing.
	# The files again take clusters and free none: no fewer than after
	# fstrim, at least their bytes over used0, and, where the stripe unit is
	# at least the cluster, the clusters the first fstrim freed, all but two a
	# file. Where it is below, they may land in clusters that fstrim left,
	# which only the first two bounds cover.
	out=$(ops_trim trim_fill "$OPS_TRIM_FILES" "$OPS_TRIM_MIB")
	assert_eq "$out" "trim=filled bytes=$files" "host0: the files written again"
	ops_used_fresh "with the files again"
	usedr=$OPS_USED
	assert_ge "$usedr" "$used2" "the files written again freed no cluster"
	assert_ge "$usedr" "$((used0 + files))" \
		"the pool's data in use with the files again: the files' $files bytes over the $used0 before the file system"
	if [ "$unit" -ge "$cl" ]; then
		assert_ge "$usedr" "$((used2 + files - 2 * OPS_TRIM_FILES * cl))" \
			"the files written again took the clusters fstrim freed, all but two a file"
	fi
	ctl_ok td create --name "$TD_TRIM_SNAP" --ori "$TD_TRIM" --size 0
	wait_until "$WAIT_PROVISION" "$TD_TRIM_SNAP to report created" td_created "$TD_TRIM_SNAP"
	ops_used_fresh "with $TD_TRIM_SNAP below $TD_TRIM"
	used3=$OPS_USED
	out=$(ops_trim trim_unfill)
	case "$out" in
	trim=trimmed*) ;;
	*) die "host0: fstrim did not run over the snapshot: $out" ;;
	esac
	log "  host0: the files removed over the snapshot, $out"
	ops_used_fresh "after fstrim over $TD_TRIM_SNAP"
	used4=$OPS_USED
	assert_ge "$used4" "$used3" \
		"a discard on a volume with a snapshot below it freed no cluster ($used3 bytes in use before, $used4 after)"
	log "  with $TD_TRIM_SNAP below $TD_TRIM: $usedr bytes in use with the files again," \
		"$used3 with the snapshot, $used4 after fstrim"

	out=$(ops_trim trim_umount)
	assert_eq "$out" trim=unmounted "host0: the file system unmounted"
	ctl_ok td delete --name "$TD_TRIM_SNAP"
	ctl_ok ns delete --nqn "$SS0" --idx "$TRIM_IDX"
	assert_field "$CTL_OUT" '.ns_id' "$nsid" "DeleteNamespaceReply.ns_id"
	wait_dev_gone 0 "$UUID_TRIM"
	ctl_ok td delete --name "$TD_TRIM"
	assert_field "$CTL_OUT" '.td_id' "$tdid" "DeleteThinDeviceReply.td_id"
	check_sha0 "after the fstrim step"
}

case_ops() {
	CASE=ops
	ops_reads
	ops_grow
	ops_slots
	ops_inspect
	ops_levels
	ops_snapshot
	ops_namespace
	ops_disabled
	ops_delete_tds
	ops_fstrim
	case_finish
}

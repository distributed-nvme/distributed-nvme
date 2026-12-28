#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F17: hydrate a range of an esnap clone, and detach it from its external snapshot:
# bdev_lvol_hydrate (spdk_lvol_hydrate_range()) and bdev_lvol_detach_parent_bdev
# (spdk_lvol_detach_external_parent()). F17 is its number in the F-suite.
#
# bdev_lvol_hydrate {name, start_cluster, num_clusters} answers, once the whole range is done,
# {cluster_size, start_cluster, num_clusters, unallocated_clusters}: the clusters of the range the
# lvol still does not map, 0 for an esnap clone. bdev_lvol_detach_parent_bdev {name, parent}
# answers true; parent, a guard, must equal the clone's external snapshot id (the source bdev's
# UUID); a thin lvol without a parent answers true with or without it. Errors are the negative
# errno as the JSON-RPC code. The clusters an lvol maps come from bdev_lvol_get_allocated_clusters
# (all pages) and num_allocated_clusters of bdev_lvol_get_lvols; contents are read through the
# kernel host (O_DIRECT, the whole lvol) and compared with what they must be.
#
# The source of the first cases is an NVMe-oF namespace: DN1 exports a 256 MiB file
# (F17_SRC) whose clusters D1 = 0-2,5,9-11,20,33,63 and D2 = 64-255 hold random data and whose
# others are zeros; the CN attaches it (bdev DN1n1, UUID U1). The CN's store lvs17 is on a 4 GiB
# aio file, 1 MiB clusters, --clear-method none; c1 = bdev_lvol_clone_bdev U1 lvs17 c1 (256
# clusters). To make a hydrate last long enough to act during it, reads of the source are limited
# with bdev_set_qos_limit (F17_QOS_MBPS, MB/s), on the CN's source bdev, or for host_writes on
# DN1's own bdev dn1_base (see f17_dn1_qos). Cases, in order (PASS = the fork's behavior):
#   hydrate_range  c1 is an esnap clone of U1 mapping nothing; bdev_lvol_hydrate of each run of
#                  D1 ([0,3], [5,1], [9,3], [20,1], [33,1], [63,1]). PASS: each answer is
#                  {1048576, the range, unallocated_clusters 0}; c1 then maps exactly D1 (10 =
#                  num_allocated_clusters), external_snapshot U1, still an esnap clone; c1 reads
#                  as the source, byte for byte.
#   hydrate_again  the same runs again, and [9,2]. PASS: each answers unallocated_clusters 0; the
#                  mapped set, num_allocated_clusters and the store's free_clusters do not change.
#   host_writes    QoS on dn1_base (DN1); bdev_lvol_hydrate of [64,192] in the background; once
#                  num_allocated_clusters has grown (the hydrate runs; not seen before its answer:
#                  INCONCLUSIVE), host writes of 4 KiB random patterns, one at a time, while the
#                  hydrate runs: two into zero clusters 40 and 41, the others spread over D2 from
#                  its end down (where the hydrate has not been yet), until the hydrate has
#                  answered; QoS off. PASS: the hydrate answers {1048576, 64, 192, 0}; at least one
#                  write was acknowledged during the hydrate (none: INCONCLUSIVE), every write
#                  succeeded; c1 maps D1, D2 and the clusters written (40, and 41 if it was); c1
#                  reads as the source with the writes applied.
#   detach_holes   the host disconnected (no I/O in flight); DN1n1 claimed; detach with
#                  --parent U1. PASS: true; c1 is no longer an esnap clone, external_snapshot null;
#                  the mapped set and num_allocated_clusters unchanged; c1 reads as before (its
#                  holes, zeros in the source, read zeros) and the reads allocate nothing; the
#                  detach again with --parent U1 and without parent answers true (the lean of a
#                  retried detach); DN1n1 no longer claimed; bdev_nvme_detach_controller DN1
#                  answers within 60 s and DN1n1 is gone; bdev_lvol_unload_lvstore and
#                  bdev_lvol_load_lvstore: every lvol opens, c1 is not degraded, not an esnap clone,
#                  has its bdev, the same mapped set, and reads as before.
#   refusals       CN malloc sources with fixed UUIDs (64 MiB each): S3 for clones c3 and c4, S5
#                  (reads limited by QoS) for c5, S6 for c6; thin lvol t1, thick k (16 MiB), thin
#                  t2 with snapshot t2s and its clone t2c. PASS, with codes: hydrate of t1 and of
#                  k -22 (no parent); of c4 with 0 clusters, [60,10] and [64,1] -22; of an lvol
#                  that does not exist -19; of c3 after bdev_lvol_set_read_only -1 (-EPERM); detach
#                  of c4 with a wrong --parent -22 and c4 still an esnap clone; detach of t2c and of
#                  k -22; detach of a missing lvol -19; during a hydrate of c5 (all 64 clusters,
#                  in the background), bdev_lvol_unload_lvstore lvs17, a second hydrate and a
#                  detach of c5 -16 (-EBUSY), bdev_lvol_delete c5 refused with EBUSY's text (SPDK's
#                  own RPC answers -32603), and then the hydrate answers 0 (it ending first:
#                  INCONCLUSIVE); then unload, bdev_malloc_delete S6, load: c6 is
#                  degraded with no bdev (else INCONCLUSIVE), and hydrate and detach of c6, by
#                  UUID and by alias, -19.
#   crash          its own source: DN2 exports a 256 MiB file of random data (F17_SRC2), the CN
#                  attaches it (DN2n1, U2); its own store lvs17k on a 1 GiB aio file; k1 = an esnap
#                  clone of U2; host writes into k1's clusters 3, 17, 100, 101, 200, 255; QoS on
#                  DN2n1; bdev_lvol_hydrate of [0,256] in the background; once k1 maps more than
#                  the written clusters, kill -9 of the CN (the hydrate having answered first:
#                  INCONCLUSIVE); restart, attach DN2 (before the load, so that k1 finds its
#                  source), bdev_lvol_load_lvstore (a dirty load). PASS: every lvol opens, k1 is not
#                  degraded and is still an esnap clone of U2, it maps fewer than 256 clusters
#                  (all 256: INCONCLUSIVE, the kill came too late); the hydrate of [0,256] again
#                  answers unallocated_clusters 0, k1 maps all 256, and it reads as the source with
#                  the writes applied.
# A case whose setup does not reach the state it tests is INCONCLUSIVE.
#
# Knobs: F17_QOS_MBPS (default 32) for the slow hydrates.
#
# Stock v26.09 has neither RPC: every case FAILs without running.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

export LC_ALL=C

dnv_init esnap_hydrate_detach

F17_LVS=lvs17
F17_BASE=b17
F17_IMG=$DNV_DIR/b17.img
F17_CS=1048576
F17_NC=256
F17_SRC=$DNV_DIR/src1.img
F17_SRC2=$DNV_DIR/src2.img
F17_OUT=$DNV_DIR/f17_rpc.out
F17_QOS_MBPS=${F17_QOS_MBPS:-32}
# the source's clusters that hold data, and the runs of D1 as start:count
F17_D1="0-2,5,9-11,20,33,63"
F17_D1_RUNS="0:3 5:1 9:3 20:1 33:1 63:1"
F17_D2="64-255"
F17_U1=
# the expected content of c1: the source with the host writes applied
F17_EXP=$DNV_DIR/c1.expected
# clusters c1 maps after host_writes
F17_SET_ALL=
# results of f17_get and f17_compare
F17_SET=
F17_CNT=
F17_EXT=
F17_CMP=

# Set arithmetic (no SPDK): "summary FILE..." (the pages of bdev_lvol_get_allocated_clusters) ->
# set=a-b,c count=N ext=... valid=0|1; "norm SET" -> the set in canonical form.
read -r -d '' F17_PY << 'EOF' || true
import json
import sys


def parse_set(s):
    r = set()
    for p in s.split(","):
        if p and p != "-":
            a, _, b = p.partition("-")
            r.update(range(int(a), int(b or a) + 1))
    return r


def fmt(x):
    runs = []
    for v in sorted(x):
        if runs and v == runs[-1][1] + 1:
            runs[-1][1] = v
        else:
            runs.append([v, v])
    return ",".join("%d" % a if a == b else "%d-%d" % (a, b) for a, b in runs)


def summary(paths):
    bits = set()
    valid = True
    ext = "absent"
    for i, path in enumerate(paths):
        with open(path) as f:
            p = json.load(f)
        if i == 0:
            e = p.get("external_snapshot", "absent")
            ext = "null" if e is None else str(e)
        for r in p.get("ranges", []):
            if not (isinstance(r, list) and len(r) == 2 and all(isinstance(v, int) for v in r)):
                valid = False
                continue
            bits.update(range(r[0], r[0] + r[1]))
    print("set=%s" % fmt(bits))
    print("count=%d" % len(bits))
    print("ext=%s" % ext)
    print("valid=%d" % valid)


if __name__ == "__main__":
    cmd = sys.argv[1]
    if cmd == "summary":
        summary(sys.argv[2:])
    elif cmd == "norm":
        print(fmt(parse_set(sys.argv[2])))
    else:
        sys.exit("unknown command %s" % cmd)
EOF

# ---------------------------------------------------------------------------
# local helpers (prefix f17_)

f17_py() { python3 -I -c "$F17_PY" "$@"; }

# f17_rpc <method> ...: a CN RPC that may fail (rpc.py timeout 120 s); output in $F17_OUT, echoed;
# returns its status
f17_rpc() {
	local rc=0
	if cn_rpc_t 120 "$@" > "$F17_OUT" 2>&1; then
		rc=0
	else
		rc=$?
	fi
	echo "f17: rpc $* -> rc=$rc"
	sed 's/^/f17:   | /' "$F17_OUT"
	return $rc
}

# f17_dn1_qos <MB/s>: reads of DN1's own bdev dn1_base limited (0: no limit); returns the status.
# Not on the CN's DN1n1 when host writes must get through during a hydrate: SPDK's bdev QoS
# queues an IO on its own channel and, at each timeslice, hands the shared quota out channel by
# channel in thread-id order. On the CN the hydrate reads DN1n1 from the app thread, the lowest
# id, and its next 1 MiB read is always queued when the quota comes back; a host write to an
# unmapped cluster reads its 1 MiB copy from a poll group's thread, and would wait until the
# hydrate ends. DN1 runs on one core: the CN's reads of its namespace share one channel there,
# served in the order they arrive.
f17_dn1_qos() {
	local rc=0
	dn_rpc 1 bdev_set_qos_limit dn1_base --r-mbytes-per-sec "$1" > "$F17_OUT" 2>&1 || rc=$?
	echo "f17: rpc (DN1) bdev_set_qos_limit dn1_base --r-mbytes-per-sec $1 -> rc=$rc"
	sed 's/^/f17:   | /' "$F17_OUT"
	return $rc
}

# f17_code [FILE]: the JSON-RPC error code in FILE (default: the last f17_rpc), or "none"
f17_code() {
	local c
	c=$(grep -oE '"code": -?[0-9]+' "${1:-$F17_OUT}" | head -n 1 | awk '{ print $2 }') || true
	echo "${c:-none}"
}

# f17_json <jq filter> [FILE]: jq on the last f17_rpc output (or FILE); ERR if it is not JSON
f17_json() { jq -r "$1" "${2:-$F17_OUT}" 2> /dev/null || echo ERR; }

# f17_refused WHAT CODE <method> ...: the RPC must fail with CODE; else appends to the caller's why
f17_refused() {
	local what=$1 want=$2 rc=0 c
	shift 2
	f17_rpc "$@" || rc=$?
	c=$(f17_code)
	if ((rc == 0)) || [[ $c != "$want" ]]; then
		why+="$what:rc=$rc,code=$c(want:$want) "
	fi
	return 0
}

# f17_refused_text WHAT TEXT <method> ...: the RPC must fail with TEXT in its answer (for SPDK's
# own RPCs, which answer -32603 or -32602 with the errno's text); else appends to the caller's why
f17_refused_text() {
	local what=$1 want=$2 rc=0
	shift 2
	f17_rpc "$@" || rc=$?
	if ((rc == 0)) || ! grep -q -- "$want" "$F17_OUT"; then
		why+="$what:rc=$rc,code=$(f17_code)(want:$want) "
	fi
	return 0
}

# f17_get NAME: every page of bdev_lvol_get_allocated_clusters NAME into F17_SET (canonical
# "a-b,c"), F17_CNT, F17_EXT (external_snapshot or "null"); F17_SET=ERR and status 1 on failure
f17_get() {
	local dir=$DNV_DIR/f17_get start=0 n=0 more next pf s
	rm -rf "$dir"
	mkdir -p "$dir"
	while :; do
		printf -v pf '%s/page.%05d.json' "$dir" "$n"
		if ! cn_rpc_t 60 bdev_lvol_get_allocated_clusters "$1" --start-cluster "$start" > "$pf" 2>&1; then
			sed 's/^/f17:   | /' "$pf"
			F17_SET=ERR F17_CNT=-1 F17_EXT=ERR
			return 1
		fi
		more=$(jq -r '.more' "$pf" 2> /dev/null) || more=ERR
		next=$(jq -r '.next_cluster' "$pf" 2> /dev/null) || next=ERR
		n=$((n + 1))
		[[ $more == true ]] || break
		if [[ ! $next =~ ^[0-9]+$ ]] || ((next <= start || n >= 1000)); then
			F17_SET=ERR F17_CNT=-1 F17_EXT=ERR
			return 1
		fi
		start=$next
	done
	s=$(f17_py summary "$dir"/page.*.json 2>&1) || s="valid=0"
	F17_SET=$(sed -n 's/^set=//p' <<< "$s")
	F17_CNT=$(sed -n 's/^count=//p' <<< "$s")
	F17_EXT=$(sed -n 's/^ext=//p' <<< "$s")
	if [[ $(sed -n 's/^valid=//p' <<< "$s") != 1 ]]; then
		F17_SET=ERR
	fi
	echo "f17: $1 maps {$F17_SET} ($F17_CNT clusters), external_snapshot $F17_EXT"
	return 0
}

# f17_lvol NAME FIELD [LVS]: a field of NAME (an alias lvs/x) in bdev_lvol_get_lvols, or ERR
f17_lvol() {
	local out v
	out=$(cn_rpc bdev_lvol_get_lvols -l "${3:-$F17_LVS}" 2> /dev/null) || {
		echo ERR
		return 0
	}
	v=$(jq -r --arg a "$1" --arg f "$2" 'map(select(.alias == $a)) | .[0][$f] | if . == null then "ERR" else tostring end' \
		<<< "$out" 2> /dev/null) || v=ERR
	echo "${v:-ERR}"
}

# f17_bdev_field NAME FIELD: a field of bdev NAME in bdev_get_bdevs, or ERR (no such bdev)
f17_bdev_field() {
	local out v
	out=$(cn_rpc bdev_get_bdevs -b "$1" 2> /dev/null) || {
		echo ERR
		return 0
	}
	v=$(jq -r --arg f "$2" '.[0][$f] | if . == null then "ERR" else tostring end' <<< "$out" 2> /dev/null) || v=ERR
	echo "${v:-ERR}"
}

# f17_hydrate NAME START COUNT: bdev_lvol_hydrate; appends to the caller's why unless it answers
# {F17_CS, START, COUNT, 0}
f17_hydrate() {
	local name=$1 start=$2 count=$3 got
	if ! f17_rpc bdev_lvol_hydrate "$name" "$start" "$count"; then
		why+="hydrate[$start,$count]:code=$(f17_code) "
		return 0
	fi
	got=$(f17_json '[.cluster_size, .start_cluster, .num_clusters, .unallocated_clusters] | map(tostring) | join(",")')
	if [[ $got != "$F17_CS,$start,$count,0" ]]; then
		why+="hydrate[$start,$count]:answer=$got(want:$F17_CS,$start,$count,0) "
	fi
	return 0
}

# f17_mksrc FILE RUNS...: a 256 MiB sparse file whose clusters in RUNS (start:count) hold random
# data, the others zeros
f17_mksrc() {
	local f=$1 r
	shift
	rm -f "$f"
	truncate -s $((F17_NC * F17_CS)) "$f"
	for r in "$@"; do
		dd if=/dev/urandom of="$f" bs="$F17_CS" seek="${r%%:*}" count="${r#*:}" iflag=fullblock \
			conv=notrunc status=none
	done
}

# f17_apply FILE PATFILE BYTE_OFFSET: put a 4 KiB pattern into FILE (the expected content)
f17_apply() {
	dd if="$2" of="$1" bs=4096 seek=$(($3 / 4096)) count=1 conv=notrunc status=none
}

# f17_compare LVOL EXPECTED: export LVOL, read it whole (O_DIRECT) and compare with EXPECTED;
# unexport. F17_CMP is "equal", "differ:<first differing cluster>" or "ERR:<why>".
f17_compare() {
	local lvol=$1 exp=$2 out
	F17_CMP=ERR:export
	dnv_export "$lvol"
	if ! dnv_host_connect; then
		dnv_unexport
		F17_CMP=ERR:connect
		return 0
	fi
	if out=$(cmp <(dd if="$DNV_DEV" bs="$F17_CS" iflag=direct status=none) "$exp" 2>&1); then
		F17_CMP=equal
	elif [[ $out =~ differ:\ (byte|char)\ ([0-9]+) ]]; then
		F17_CMP=differ:cluster$(((BASH_REMATCH[2] - 1) / F17_CS))
	else
		F17_CMP="ERR:${out//[[:space:]]/_}"
	fi
	dnv_unexport
	echo "f17: $lvol read against $(basename "$exp"): $F17_CMP"
	return 0
}

# f17_wait_alloc NAME LVS ABOVE PID: wait until NAME's num_allocated_clusters exceeds ABOVE while
# PID runs; prints the count seen; fails if PID ended first or after 120 s
f17_wait_alloc() {
	local name=$1 lvs=$2 above=$3 pid=$4 n i
	for ((i = 0; i < 1200; i++)); do
		kill -0 "$pid" &> /dev/null || return 1
		n=$(f17_lvol "$name" num_allocated_clusters "$lvs")
		if [[ $n =~ ^[0-9]+$ ]] && ((n > above)); then
			echo "$n"
			return 0
		fi
		sleep 0.05
	done
	return 1
}

# ---------------------------------------------------------------------------
# setup: DN1 with the source, the CN, store lvs17, clone c1

f17_setup() {
	# shellcheck disable=SC2086
	f17_mksrc "$F17_SRC" $F17_D1_RUNS 64:192
	cp "$F17_SRC" "$F17_EXP"
	dnv_start_dn 1 "aiofile:$F17_SRC"
	dnv_start_cn
	dnv_cn_attach 1
	F17_U1=$(f17_bdev_field DN1n1 uuid)
	F17_U1=${F17_U1,,}
	echo "f17: source DN1n1, uuid $F17_U1"
	dnv_cn_aio "$F17_BASE" 4G "$F17_IMG"
	cn_rpc bdev_lvol_create_lvstore "$F17_BASE" "$F17_LVS" -c "$F17_CS" --clear-method none
	if [[ $F17_U1 != ERR ]]; then
		f17_rpc bdev_lvol_clone_bdev "$F17_U1" "$F17_LVS" c1 || true
	fi
}

# ---------------------------------------------------------------------------
# case hydrate_range

f17_hydrate_range() {
	local why="" r flag nalloc

	flag=$(f17_lvol "$F17_LVS/c1" is_esnap_clone)
	if [[ $F17_U1 == ERR || $flag != true ]] || ! f17_get "$F17_LVS/c1" || [[ -n $F17_SET ]]; then
		dnv_result hydrate_range INCONCLUSIVE "no esnap clone c1 of the source mapping nothing (uuid $F17_U1, is_esnap_clone $flag, maps {$F17_SET})"
		return 0
	fi
	# shellcheck disable=SC2086
	for r in $F17_D1_RUNS; do
		f17_hydrate "$F17_LVS/c1" "${r%%:*}" "${r#*:}"
	done
	f17_get "$F17_LVS/c1" || true
	nalloc=$(f17_lvol "$F17_LVS/c1" num_allocated_clusters)
	flag=$(f17_lvol "$F17_LVS/c1" is_esnap_clone)
	[[ $F17_SET == "$F17_D1" ]] || why+="c1:maps={$F17_SET}(want:{$F17_D1}) "
	[[ $nalloc == 10 ]] || why+="c1:num_allocated_clusters=$nalloc(want:10) "
	[[ ${F17_EXT,,} == "$F17_U1" ]] || why+="c1:external_snapshot=$F17_EXT(want:$F17_U1) "
	[[ $flag == true ]] || why+="c1:is_esnap_clone=$flag "
	f17_compare "$F17_LVS/c1" "$F17_EXP"
	[[ $F17_CMP == equal ]] || why+="c1:content=$F17_CMP "

	if [[ -z $why ]]; then
		dnv_result hydrate_range PASS "runs $F17_D1_RUNS each answered unallocated 0; c1 maps {$F17_D1} (10), still an esnap clone of $F17_U1, reads as the source"
	else
		dnv_result hydrate_range FAIL "$why"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case hydrate_again

f17_hydrate_again() {
	local why="" r free0 free1 nalloc0 nalloc1 set0

	if ! f17_get "$F17_LVS/c1" || [[ $F17_SET != "$F17_D1" ]]; then
		dnv_result hydrate_again INCONCLUSIVE "c1 does not map {$F17_D1} after hydrate_range ({$F17_SET})"
		return 0
	fi
	set0=$F17_SET
	free0=$(dnv_lvs_field "$F17_LVS" free_clusters) || free0=ERR
	nalloc0=$(f17_lvol "$F17_LVS/c1" num_allocated_clusters)
	# shellcheck disable=SC2086
	for r in $F17_D1_RUNS 9:2; do
		f17_hydrate "$F17_LVS/c1" "${r%%:*}" "${r#*:}"
	done
	f17_get "$F17_LVS/c1" || true
	free1=$(dnv_lvs_field "$F17_LVS" free_clusters) || free1=ERR
	nalloc1=$(f17_lvol "$F17_LVS/c1" num_allocated_clusters)
	[[ $F17_SET == "$set0" ]] || why+="c1:maps={$F17_SET}(was:{$set0}) "
	[[ $nalloc1 == "$nalloc0" ]] || why+="c1:num_allocated_clusters=$nalloc1(was:$nalloc0) "
	[[ $free1 == "$free0" && $free0 != ERR ]] || why+="free_clusters=$free1(was:$free0) "

	if [[ -z $why ]]; then
		dnv_result hydrate_again PASS "the runs again and [9,2]: unallocated 0, c1 still maps {$set0} ($nalloc1), free_clusters $free1 unchanged"
	else
		dnv_result hydrate_again FAIL "$why"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case host_writes

f17_host_writes() {
	local why="" hpid hout=$DNV_DIR/f17_hydrate_bg.out seen hrc=0 got i c off pat wfail=0 during=0 n
	local -a wcl=()

	if ! f17_get "$F17_LVS/c1" || [[ $F17_SET != "$F17_D1" ]]; then
		dnv_result host_writes INCONCLUSIVE "c1 does not map {$F17_D1} before the case ({$F17_SET})"
		return 0
	fi
	dnv_export "$F17_LVS/c1"
	if ! dnv_host_connect; then
		dnv_unexport
		dnv_result host_writes INCONCLUSIVE "host connect to c1 failed"
		return 0
	fi
	if ! f17_dn1_qos "$F17_QOS_MBPS"; then
		dnv_unexport
		dnv_result host_writes INCONCLUSIVE "bdev_set_qos_limit on dn1_base (DN1) failed"
		return 0
	fi

	cn_rpc_t 600 bdev_lvol_hydrate "$F17_LVS/c1" 64 192 > "$hout" 2>&1 &
	hpid=$!
	if ! seen=$(f17_wait_alloc "$F17_LVS/c1" "$F17_LVS" 10 "$hpid"); then
		wait "$hpid" || true
		sed 's/^/f17:   | /' "$hout"
		f17_dn1_qos 0 || true
		dnv_unexport
		dnv_result host_writes INCONCLUSIVE "the hydrate was not seen running before it answered (lower F17_QOS_MBPS)"
		return 0
	fi
	echo "f17: the hydrate runs: c1 maps $seen clusters"

	# writes while the hydrate runs: zero clusters 40 and 41, then D2 from its end down
	for ((i = 0; i < 400; i++)); do
		if ((i == 0)); then
			c=40
		elif ((i == 1)); then
			c=41
		else
			c=$((255 - ((i - 2) * 7) % 192))
		fi
		off=$((c * F17_CS + ((i * 37) % 256) * 4096))
		pat=$(dnv_mkpat "w$i")
		if dnv_write "$pat" "$off"; then
			f17_apply "$F17_EXP" "$pat" "$off"
		else
			wfail=$((wfail + 1))
			echo "f17: write $i at $off failed"
		fi
		wcl+=("$c")
		if kill -0 "$hpid" &> /dev/null; then
			during=$((during + 1))
		else
			break
		fi
	done
	wait "$hpid" || hrc=$?
	sed 's/^/f17:   | /' "$hout"
	f17_dn1_qos 0 || why+="qos-off-failed "
	dnv_unexport
	echo "f17: ${#wcl[@]} writes, $during of them acknowledged while the hydrate ran, $wfail failed"

	got=$(f17_json '[.cluster_size, .start_cluster, .num_clusters, .unallocated_clusters] | map(tostring) | join(",")' "$hout")
	if ((hrc != 0)) || [[ $got != "$F17_CS,64,192,0" ]]; then
		why+="hydrate[64,192]:rc=$hrc,code=$(f17_code "$hout"),answer=$got "
	fi
	((wfail == 0)) || why+="$wfail-writes-failed "
	# the loop ends once the hydrate has answered, maybe after one write: only the clusters of wcl
	# were written
	F17_SET_ALL=$(f17_py norm "$F17_D1,$F17_D2,$(IFS=,; echo "${wcl[*]}")")
	f17_get "$F17_LVS/c1" || true
	[[ $F17_SET == "$F17_SET_ALL" ]] || why+="c1:maps={$F17_SET}(want:{$F17_SET_ALL}) "
	n=$(f17_lvol "$F17_LVS/c1" num_allocated_clusters)
	[[ $n == "$F17_CNT" ]] || why+="c1:num_allocated_clusters=$n(maps:$F17_CNT) "
	f17_compare "$F17_LVS/c1" "$F17_EXP"
	[[ $F17_CMP == equal ]] || why+="c1:content=$F17_CMP "

	if [[ -n $why ]]; then
		dnv_result host_writes FAIL "$why"
	elif ((during == 0)); then
		dnv_result host_writes INCONCLUSIVE "no write was acknowledged while the hydrate ran (lower F17_QOS_MBPS); otherwise as expected"
	else
		dnv_result host_writes PASS "hydrate [64,192] answered unallocated 0 with ${#wcl[@]} host writes ($during acknowledged during it, QoS $F17_QOS_MBPS MB/s); c1 maps {$F17_SET_ALL} and reads as the source plus the writes"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case detach_holes

f17_detach_holes() {
	local why="" claimed flag nalloc set0 nalloc0 rc=0 found opened deg n t0 t1

	if [[ -z $F17_SET_ALL ]] || ! f17_get "$F17_LVS/c1" || [[ $F17_SET != "$F17_SET_ALL" ]]; then
		dnv_result detach_holes INCONCLUSIVE "c1 is not as host_writes left it ({$F17_SET}, want {$F17_SET_ALL})"
		return 0
	fi
	set0=$F17_SET
	nalloc0=$(f17_lvol "$F17_LVS/c1" num_allocated_clusters)
	claimed=$(f17_bdev_field DN1n1 claimed)
	[[ $claimed == true ]] || why+="DN1n1:claimed-before=$claimed "

	# no host I/O: the host is disconnected (f17_compare unexported c1)
	if ! f17_rpc bdev_lvol_detach_parent_bdev "$F17_LVS/c1" --parent "$F17_U1" || [[ $(f17_json '.') != true ]]; then
		dnv_result detach_holes FAIL "the detach failed: code $(f17_code); ${why}"
		return 0
	fi
	flag=$(f17_lvol "$F17_LVS/c1" is_esnap_clone)
	[[ $flag == false ]] || why+="c1:is_esnap_clone=$flag "
	[[ $(f17_lvol "$F17_LVS/c1" is_clone) == false ]] || why+="c1:is_clone "
	[[ $(f17_lvol "$F17_LVS/c1" is_thin_provisioned) == true ]] || why+="c1:not-thin "
	f17_get "$F17_LVS/c1" || true
	[[ $F17_SET == "$set0" ]] || why+="c1:maps={$F17_SET}(was:{$set0}) "
	[[ $F17_EXT == null ]] || why+="c1:external_snapshot=$F17_EXT "
	nalloc=$(f17_lvol "$F17_LVS/c1" num_allocated_clusters)
	[[ $nalloc == "$nalloc0" ]] || why+="c1:num_allocated_clusters=$nalloc(was:$nalloc0) "
	f17_compare "$F17_LVS/c1" "$F17_EXP"
	[[ $F17_CMP == equal ]] || why+="c1:content=$F17_CMP "
	f17_get "$F17_LVS/c1" || true
	[[ $F17_SET == "$set0" ]] || why+="c1:maps-after-read={$F17_SET} "

	# a retried detach: no id left to compare, answered true with and without the guard
	if ! f17_rpc bdev_lvol_detach_parent_bdev "$F17_LVS/c1" --parent "$F17_U1" || [[ $(f17_json '.') != true ]]; then
		why+="retry-with-parent:code=$(f17_code) "
	fi
	if ! f17_rpc bdev_lvol_detach_parent_bdev "$F17_LVS/c1" || [[ $(f17_json '.') != true ]]; then
		why+="retry-without-parent:code=$(f17_code) "
	fi

	# the source: released, and its delete does not hang
	claimed=$(f17_bdev_field DN1n1 claimed)
	[[ $claimed == false ]] || why+="DN1n1:claimed-after=$claimed "
	t0=$(date +%s)
	if ! timeout 90 "$rpc_py" -s "$CN_SOCK" -t 60 bdev_nvme_detach_controller DN1; then
		why+="bdev_nvme_detach_controller-DN1-failed-or-hung "
	fi
	t1=$(date +%s)
	if cn_rpc bdev_get_bdevs -b DN1n1 &> /dev/null; then
		why+="DN1n1-still-there "
	fi

	# reload: a thin lvol without a parent, not degraded
	if ! f17_rpc bdev_lvol_unload_lvstore -l "$F17_LVS" || [[ $(f17_json '.') != true ]]; then
		why+="unload:code=$(f17_code) "
	fi
	f17_rpc bdev_lvol_load_lvstore "$F17_BASE" || rc=$?
	found=$(f17_json '.lvols_found')
	opened=$(f17_json '.lvols_opened')
	((rc == 0)) && [[ $found == "$opened" ]] || why+="load:rc=$rc,found=$found,opened=$opened "
	deg=$(f17_lvol "$F17_LVS/c1" is_degraded)
	flag=$(f17_lvol "$F17_LVS/c1" is_esnap_clone)
	[[ $deg == false && $flag == false ]] || why+="c1-reloaded:is_degraded=$deg,is_esnap_clone=$flag "
	cn_rpc bdev_get_bdevs -b "$F17_LVS/c1" &> /dev/null || why+="c1-reloaded:no-bdev "
	f17_get "$F17_LVS/c1" || true
	[[ $F17_SET == "$set0" && $F17_EXT == null ]] || why+="c1-reloaded:maps={$F17_SET},external_snapshot=$F17_EXT "
	n=$(f17_lvol "$F17_LVS/c1" num_allocated_clusters)
	[[ $n == "$nalloc0" ]] || why+="c1-reloaded:num_allocated_clusters=$n(was:$nalloc0) "
	f17_compare "$F17_LVS/c1" "$F17_EXP"
	[[ $F17_CMP == equal ]] || why+="c1-reloaded:content=$F17_CMP "

	if [[ -z $why ]]; then
		dnv_result detach_holes PASS "detached with the guard: no parent, maps {$set0} ($nalloc0), holes read zeros and stay unmapped; retries answer true; DN1n1 released and detached in $((t1 - t0)) s; after unload and load c1 is a thin lvol without parent, not degraded, same data"
	else
		dnv_result detach_holes FAIL "$why"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case refusals

# f17_malloc NAME: a 64 MiB malloc bdev on the CN with a new UUID; prints the UUID
f17_malloc() {
	local u
	u=$(cat /proc/sys/kernel/random/uuid)
	cn_rpc bdev_malloc_create -b "$1" -u "$u" 64 4096 > /dev/null
	echo "$u"
}

f17_refusals() {
	local why="" u3 u5 u6 c6_uuid hpid hout=$DNV_DIR/f17_hydrate_c5.out hrc=0 got setup="" flag
	local busy="" deg found opened rc=0 n

	# setup
	u3=$(f17_malloc s3) || setup+="s3 "
	u5=$(f17_malloc s5) || setup+="s5 "
	u6=$(f17_malloc s6) || setup+="s6 "
	f17_rpc bdev_lvol_clone_bdev "$u3" "$F17_LVS" c3 || setup+="c3 "
	f17_rpc bdev_lvol_clone_bdev "$u3" "$F17_LVS" c4 || setup+="c4 "
	f17_rpc bdev_lvol_clone_bdev "$u5" "$F17_LVS" c5 || setup+="c5 "
	f17_rpc bdev_lvol_clone_bdev "$u6" "$F17_LVS" c6 || setup+="c6 "
	f17_rpc bdev_lvol_create -l "$F17_LVS" -t t1 64 || setup+="t1 "
	f17_rpc bdev_lvol_create -l "$F17_LVS" k 16 || setup+="k "
	f17_rpc bdev_lvol_create -l "$F17_LVS" -t t2 64 || setup+="t2 "
	f17_rpc bdev_lvol_snapshot "$F17_LVS/t2" t2s || setup+="t2s "
	f17_rpc bdev_lvol_clone "$F17_LVS/t2s" t2c || setup+="t2c "
	f17_rpc bdev_lvol_set_read_only "$F17_LVS/c3" || setup+="c3-read-only "
	if [[ -n $setup ]]; then
		dnv_result refusals INCONCLUSIVE "setup failed: $setup"
		return 0
	fi

	f17_refused hydrate-thin-no-parent -22 bdev_lvol_hydrate "$F17_LVS/t1" 0 1
	f17_refused hydrate-thick -22 bdev_lvol_hydrate "$F17_LVS/k" 0 1
	f17_refused hydrate-empty-range -22 bdev_lvol_hydrate "$F17_LVS/c4" 0 0
	f17_refused hydrate-past-end -22 bdev_lvol_hydrate "$F17_LVS/c4" 60 10
	f17_refused hydrate-at-end -22 bdev_lvol_hydrate "$F17_LVS/c4" 64 1
	f17_refused hydrate-missing-lvol -19 bdev_lvol_hydrate "$F17_LVS/no_such_lvol" 0 1
	f17_refused hydrate-read-only -1 bdev_lvol_hydrate "$F17_LVS/c3" 0 1
	f17_refused detach-guard-mismatch -22 bdev_lvol_detach_parent_bdev "$F17_LVS/c4" --parent "$u5"
	flag=$(f17_lvol "$F17_LVS/c4" is_esnap_clone)
	[[ $flag == true ]] || why+="c4-after-refused-detach:is_esnap_clone=$flag "
	f17_refused detach-snapshot-clone -22 bdev_lvol_detach_parent_bdev "$F17_LVS/t2c"
	f17_refused detach-thick -22 bdev_lvol_detach_parent_bdev "$F17_LVS/k"
	f17_refused detach-missing-lvol -19 bdev_lvol_detach_parent_bdev "$F17_LVS/no_such_lvol"

	# busy: during a slow hydrate of c5
	if f17_rpc bdev_set_qos_limit s5 --r-mbytes-per-sec 8; then
		cn_rpc_t 600 bdev_lvol_hydrate "$F17_LVS/c5" 0 64 > "$hout" 2>&1 &
		hpid=$!
		if f17_wait_alloc "$F17_LVS/c5" "$F17_LVS" 0 "$hpid" > /dev/null; then
			f17_refused_text busy-delete "Device or resource busy" bdev_lvol_delete "$F17_LVS/c5"
			f17_refused busy-unload -16 bdev_lvol_unload_lvstore -l "$F17_LVS"
			f17_refused busy-second-hydrate -16 bdev_lvol_hydrate "$F17_LVS/c5" 0 1
			f17_refused busy-detach -16 bdev_lvol_detach_parent_bdev "$F17_LVS/c5"
			kill -0 "$hpid" &> /dev/null || busy="the hydrate of c5 ended during the checks"
		else
			busy="the hydrate of c5 was not seen running"
		fi
		wait "$hpid" || hrc=$?
		sed 's/^/f17:   | /' "$hout"
		got=$(f17_json '.unallocated_clusters' "$hout")
		((hrc == 0)) && [[ $got == 0 ]] || why+="c5-hydrate:rc=$hrc,code=$(f17_code "$hout"),unallocated=$got "
		cn_rpc bdev_set_qos_limit s5 --r-mbytes-per-sec 0 || true
		cn_rpc bdev_get_bdevs -b "$F17_LVS/c5" &> /dev/null || why+="c5-bdev-gone "
	else
		busy="bdev_set_qos_limit on s5 failed"
	fi

	# degraded: unload, delete c6's source, load
	c6_uuid=$(f17_lvol "$F17_LVS/c6" uuid)
	if ! f17_rpc bdev_lvol_unload_lvstore -l "$F17_LVS" || [[ $(f17_json '.') != true ]]; then
		dnv_result refusals INCONCLUSIVE "the unload of $F17_LVS failed; before it: ${why:-no mismatch}${busy:+; $busy}"
		return 0
	fi
	f17_rpc bdev_malloc_delete s6 || rc=$?
	f17_rpc bdev_lvol_load_lvstore "$F17_BASE" || rc=$?
	found=$(f17_json '.lvols_found')
	opened=$(f17_json '.lvols_opened')
	deg=$(f17_lvol "$F17_LVS/c6" is_degraded)
	if ((rc != 0)) || [[ $found != "$opened" || $deg != true || $c6_uuid == ERR ]] ||
		cn_rpc bdev_get_bdevs -b "$F17_LVS/c6" &> /dev/null; then
		dnv_result refusals INCONCLUSIVE "c6 did not load degraded without a bdev (rc=$rc, found $found, opened $opened, is_degraded $deg); before it: ${why:-no mismatch}${busy:+; $busy}"
		return 0
	fi
	for n in "$c6_uuid" "$F17_LVS/c6"; do
		f17_refused "degraded-hydrate($n)" -19 bdev_lvol_hydrate "$n" 0 1
		f17_refused "degraded-detach($n)" -19 bdev_lvol_detach_parent_bdev "$n"
	done
	f17_refused "degraded-detach-guarded" -19 bdev_lvol_detach_parent_bdev "$F17_LVS/c6" --parent "$u6"

	if [[ -n $why ]]; then
		dnv_result refusals FAIL "$why${busy:+; $busy}"
	elif [[ -n $busy ]]; then
		dnv_result refusals INCONCLUSIVE "every refusal as expected, but the busy checks did not run: $busy"
	else
		dnv_result refusals PASS "-22 no parent, thick, empty and past-end ranges, wrong guard, snapshot clone, thick detach; -1 read-only; -19 missing and degraded (by uuid and alias); -16 delete, unload, hydrate and detach during a hydrate, which then answered 0"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case crash

f17_crash() {
	local why="" u2 img=$DNV_DIR/b17k.img exp=$DNV_DIR/k1.expected hpid hout=$DNV_DIR/f17_hydrate_k1.out
	local c off pat i seen nalloc deg flag found opened rc=0 ext n
	local lvs=lvs17k

	f17_mksrc "$F17_SRC2" 0:256
	cp "$F17_SRC2" "$exp"
	dnv_start_dn 2 "aiofile:$F17_SRC2"
	dnv_cn_attach 2
	u2=$(f17_bdev_field DN2n1 uuid)
	u2=${u2,,}
	dnv_cn_aio b17k 1G "$img"
	cn_rpc bdev_lvol_create_lvstore b17k "$lvs" -c "$F17_CS" --clear-method none
	if [[ $u2 == ERR ]] || ! f17_rpc bdev_lvol_clone_bdev "$u2" "$lvs" k1; then
		dnv_result crash INCONCLUSIVE "no esnap clone k1 of DN2n1 (uuid $u2)"
		return 0
	fi

	# host writes, then a slow hydrate, killed in its middle
	dnv_export "$lvs/k1"
	if ! dnv_host_connect; then
		dnv_unexport
		dnv_result crash INCONCLUSIVE "host connect to k1 failed"
		return 0
	fi
	i=0
	for c in 3 17 100 101 200 255; do
		off=$((c * F17_CS + (i * 53 % 256) * 4096))
		pat=$(dnv_mkpat "k1_$c")
		if ! dnv_write "$pat" "$off"; then
			dnv_unexport
			dnv_result crash INCONCLUSIVE "a host write to k1 failed"
			return 0
		fi
		f17_apply "$exp" "$pat" "$off"
		i=$((i + 1))
	done
	dnv_unexport
	if ! f17_rpc bdev_set_qos_limit DN2n1 --r-mbytes-per-sec "$F17_QOS_MBPS"; then
		dnv_result crash INCONCLUSIVE "bdev_set_qos_limit on DN2n1 failed"
		return 0
	fi
	cn_rpc_t 600 bdev_lvol_hydrate "$lvs/k1" 0 "$F17_NC" > "$hout" 2>&1 &
	hpid=$!
	if ! seen=$(f17_wait_alloc "$lvs/k1" "$lvs" 12 "$hpid"); then
		wait "$hpid" || true
		dnv_result crash INCONCLUSIVE "the hydrate of k1 was not seen running before it answered"
		return 0
	fi
	if ! kill -0 "$hpid" &> /dev/null; then
		dnv_result crash INCONCLUSIVE "the hydrate of k1 answered before the kill"
		return 0
	fi
	echo "f17: k1 maps $seen clusters: kill -9 of the CN"
	dnv_kill_cn
	wait "$hpid" || true
	sed 's/^/f17:   | /' "$hout"

	# restart: the source first, then the dirty load
	dnv_start_cn
	dnv_cn_attach 2
	dnv_cn_aio b17k - "$img"
	f17_rpc bdev_lvol_load_lvstore b17k || rc=$?
	found=$(f17_json '.lvols_found')
	opened=$(f17_json '.lvols_opened')
	deg=$(f17_lvol "$lvs/k1" is_degraded "$lvs")
	flag=$(f17_lvol "$lvs/k1" is_esnap_clone "$lvs")
	nalloc=$(f17_lvol "$lvs/k1" num_allocated_clusters "$lvs")
	if ((rc != 0)) || [[ $found != "$opened" || $found == ERR ]]; then
		dnv_result crash FAIL "the dirty load of $lvs failed: rc=$rc, found $found, opened $opened"
		return 0
	fi
	[[ $deg == false && $flag == true ]] || why+="k1-loaded:is_degraded=$deg,is_esnap_clone=$flag "
	if [[ ! $nalloc =~ ^[0-9]+$ ]]; then
		why+="k1-loaded:num_allocated_clusters=$nalloc "
	elif ((nalloc >= F17_NC)); then
		dnv_result crash INCONCLUSIVE "k1 maps all $nalloc clusters after the load: the kill came after the hydrate's last cluster; ${why}"
		return 0
	fi
	f17_get "$lvs/k1" || true
	ext=$F17_EXT
	[[ ${ext,,} == "$u2" ]] || why+="k1-loaded:external_snapshot=$ext(want:$u2) "

	# hydrate again, then the content
	f17_hydrate "$lvs/k1" 0 "$F17_NC"
	n=$(f17_lvol "$lvs/k1" num_allocated_clusters "$lvs")
	[[ $n == "$F17_NC" ]] || why+="k1:num_allocated_clusters=$n(want:$F17_NC) "
	f17_compare "$lvs/k1" "$exp"
	[[ $F17_CMP == equal ]] || why+="k1:content=$F17_CMP "

	if [[ -z $why ]]; then
		dnv_result crash PASS "killed with $seen of 256 clusters seen mapped; the dirty load opened k1 (an esnap clone of $u2, not degraded, $nalloc mapped); the hydrate again answered unallocated 0 and k1 reads as the source plus the writes"
	else
		dnv_result crash FAIL "$why"
	fi
	return 0
}

# ---------------------------------------------------------------------------

# f17_stock WHERE: every case FAIL, the RPCs missing from WHERE (rpc.py, or the running target)
f17_stock() {
	local c
	for c in hydrate_range hydrate_again host_writes detach_holes refusals crash; do
		dnv_result "$c" FAIL "bdev_lvol_hydrate or bdev_lvol_detach_parent_bdev not available in $1 (stock build, or the fork before these RPCs)"
	done
}

# The CLI first (no process needed), then the methods of the CN that f17_setup started.
if "$rpc_py" bdev_lvol_hydrate --help &> /dev/null && "$rpc_py" bdev_lvol_detach_parent_bdev --help &> /dev/null; then
	f17_setup
	if dnv_have_method bdev_lvol_hydrate && dnv_have_method bdev_lvol_detach_parent_bdev; then
		run_test "dnv_f17_hydrate_range" f17_hydrate_range
		run_test "dnv_f17_hydrate_again" f17_hydrate_again
		run_test "dnv_f17_host_writes" f17_host_writes
		run_test "dnv_f17_detach_holes" f17_detach_holes
		run_test "dnv_f17_refusals" f17_refusals
		run_test "dnv_f17_crash" f17_crash
	else
		f17_stock "the running CN"
	fi
else
	f17_stock "rpc.py"
fi
dnv_finish

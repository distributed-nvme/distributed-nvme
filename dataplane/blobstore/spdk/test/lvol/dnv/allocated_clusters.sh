#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F16: the clusters that hold an lvol's data, bdev_lvol_get_allocated_clusters
# (spdk_blob_get_allocated_clusters()). F16 is its number in the F-suite.
#
# bdev_lvol_get_allocated_clusters {name, start_cluster, max_ranges} (name: the alias lvs/lvol or
# the uuid) answers {uuid, alias, cluster_size, num_clusters, allocated_clusters,
# external_snapshot, is_degraded, ranges: [[first, count], ...], next_cluster, more}: the clusters
# of the lvol (lvol cluster indexes) that the lvol or one of its ancestor snapshots maps (a clone
# reads zeros past its parent's size, so an ancestor counts only below the sizes of the blobs in
# between); external_snapshot is the id of the external snapshot the chain ends in (for lvol
# stores the bdev's UUID), null if none. Long answers come in pages: the script reads every page
# and merges them. bdev_lvol_get_lvols reports num_allocated_clusters, the lvol's own clusters
# only, and is_esnap_clone.
#
# CN only: store lvs16 on a 4 GiB aio file in the CN process with --fallocate (an unmap of a whole
# cluster of a thin lvol without parent frees it), 1 MiB clusters, --clear-method none; lvols of
# 64 MiB; host IO through the kernel host, one lvol exported at a time. Cases, in order (PASS =
# patched behavior):
#   own        thin a: writes at clusters 0, 3, 4, 5, 63; thick t (16 MiB); a fresh thin e.
#              PASS: a [[0,1],[3,3],[63,1]], 5 clusters = its num_allocated_clusters, the same
#              when asked by uuid; a with --max-ranges 1 in 3 pages: [[0,1]] (next_cluster 1,
#              more true), [[3,3]] (6, true), [[63,1]] (64, false); t [[0,16]]; e [];
#              num_clusters 64, 16, 64; external_snapshot null for all.
#   ancestors  thin b: writes at 0, 3; snapshot b_s1; a write at 5; snapshot b_s2 (b is now a
#              clone of b_s2, b_s2 of b_s1); writes at 7 and 3 (copy on write); clone b_c of b_s1
#              and a write at 9 into it; then bdev_lvol_inflate b_c and bdev_lvol_decouple_parent b.
#              PASS: b {0,3,5,7}; b_s2 {0,3,5}; b_s1 {0,3}; b_c {0,3,9} before the inflate and all
#              64 after it; b unchanged by the decouple; each lvol's own num_allocated_clusters at
#              most its count.
#   esnap      a CN malloc bdev src16 (64 MiB, 4096-byte blocks, a fixed uuid U);
#              bdev_lvol_clone_bdev U lvs16 e1; the RPC; a host write to e1's cluster 2; the RPC;
#              snapshot e1s of e1; the RPC on e1 and e1s. PASS: e1 is_esnap_clone before the
#              snapshot; e1 first [] then [[2,1]], with external_snapshot U; after the snapshot
#              e1s [[2,1]] with U, and e1 the same (its ancestor holds cluster 2).
#   unmap      thin a2 (no parent): writes at clusters 1 and 2; blkdiscard of cluster 1 (it must
#              free it: a2's num_allocated_clusters 1, else INCONCLUSIVE). PASS: a2 [[2,1]].
#   refusals   an lvol that does not exist; the lvols of an unloaded store
#              (bdev_lvol_unload_lvstore, then the call by alias and by uuid, then
#              bdev_lvol_load_lvstore). PASS: -19 (-ENODEV) for all three; after the load every
#              lvol opens and a2 is still [[2,1]].
#   degraded   a CN malloc bdev src16d (a fixed uuid U2); bdev_lvol_clone_bdev U2 lvs16 dg; host
#              writes at dg's clusters 1, 4, 5, 9; the RPC; bdev_lvol_unload_lvstore,
#              bdev_malloc_delete src16d, bdev_lvol_load_lvstore: dg loads degraded (is_degraded
#              in bdev_lvol_get_lvols, no bdev by alias or uuid; else INCONCLUSIVE); the RPC by
#              dg's uuid and by lvs16/dg. PASS: before the unload [[1,1],[4,2],[9,1]] with
#              external_snapshot U2, is_degraded false; after the load both answers
#              is_degraded true, external_snapshot U2 and the same ranges. A mismatch found
#              before the unload makes the case FAIL also when the unload or the degraded load
#              then fails (those exits are otherwise INCONCLUSIVE).
# A case whose setup does not reach the state it tests is INCONCLUSIVE.
#
# Stock v26.09 has no such RPC: every case FAILs without running.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

export LC_ALL=C

dnv_init allocated_clusters

F16_LVS=lvs16
F16_BASE=b16
F16_IMG=$DNV_DIR/b16.img
F16_CS=1048576
F16_OUT=$DNV_DIR/f16_rpc.out
F16_A2_UUID=

# Range arithmetic on RPC answers (no SPDK): "page FILE" -> "more|last|bad NEXT_CLUSTER";
# "summary FILE..." (the pages of one answer) -> key=value lines (set as "a-b,c", count, runs,
# validity, external_snapshot); "diff A B" -> "<B minus A> <A minus B> <count> <count>".
read -r -d '' F16_PY << 'EOF' || true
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


def show(v):
    if v is None:
        return "null"
    if isinstance(v, bool):
        return "true" if v else "false"
    return str(v)


def page(path):
    try:
        with open(path) as f:
            p = json.load(f)
    except (OSError, ValueError):
        p = None
    if not isinstance(p, dict) or not isinstance(p.get("ranges"), list):
        print("bad -1")
        return
    nxt = p.get("next_cluster", -1)
    print("%s %d" % ("more" if p.get("more") is True else "last", nxt if isinstance(nxt, int) else -1))


def summary(paths):
    pages = []
    for path in paths:
        with open(path) as f:
            pages.append(json.load(f))
    first = pages[0]
    n = first.get("num_clusters", first.get("total_clusters"))
    ranges = [r for p in pages for r in p.get("ranges", [])]
    why = []
    if not isinstance(n, int) or isinstance(n, bool):
        why.append("no-num_clusters")
        n = None
    bits = set()
    prev_end = None
    for r in ranges:
        if not (isinstance(r, list) and len(r) == 2
                and all(isinstance(v, int) and not isinstance(v, bool) for v in r)):
            why.append("bad-range:%s" % json.dumps(r, separators=(",", ":")))
            continue
        s, c = r
        if c < 1 or s < 0 or (n is not None and s + c > n):
            why.append("range-outside:[%d,%d]" % (s, c))
        if prev_end is not None and s < prev_end:
            why.append("unsorted-or-overlapping-at:[%d,%d]" % (s, c))
        prev_end = s + c
        bits.update(range(max(s, 0), s + max(c, 0)))
    st = fmt(bits)
    print("set=%s" % st)
    print("count=%d" % len(bits))
    print("runs=%d" % (st.count(",") + 1 if st else 0))
    print("nranges=%d" % len(ranges))
    print("ranges=%s" % json.dumps(ranges, separators=(",", ":")))
    print("pages=%d" % len(pages))
    print("num_clusters=%s" % show(n))
    print("cluster_size=%s" % show(first.get("cluster_size")))
    for k in ("used_clusters", "allocated_clusters", "external_snapshot", "is_degraded"):
        print("%s=%s" % (k, show(first[k]) if k in first else "absent"))
    print("valid=%d" % (not why))
    print("why=%s" % (" ".join(why[:5]) or "-"))


def diff(a, b):
    sa, sb = parse_set(a), parse_set(b)
    print("%s %s %d %d" % (fmt(sb - sa) or "-", fmt(sa - sb) or "-", len(sb - sa), len(sa - sb)))


if __name__ == "__main__":
    cmd = sys.argv[1]
    if cmd == "page":
        page(sys.argv[2])
    elif cmd == "summary":
        summary(sys.argv[2:])
    elif cmd == "diff":
        diff(sys.argv[2], sys.argv[3])
    else:
        sys.exit("unknown command %s" % cmd)
EOF

# ---------------------------------------------------------------------------
# local helpers (prefix f16_)

f16_py() { python3 -I -c "$F16_PY" "$@"; }

# f16_rpc <method> ...: a CN RPC that may fail (rpc.py timeout 60 s); output in $F16_OUT, echoed;
# returns its status
f16_rpc() {
	local rc=0
	if cn_rpc_t 60 "$@" > "$F16_OUT" 2>&1; then
		rc=0
	else
		rc=$?
	fi
	echo "f16: rpc $* -> rc=$rc"
	sed 's/^/f16:   | /' "$F16_OUT"
	return $rc
}

# f16_code: the JSON-RPC error code of the last failed f16_rpc, or "none"
f16_code() {
	local c
	c=$(grep -oE '"code": -?[0-9]+' "$F16_OUT" | head -n 1 | awk '{ print $2 }') || true
	echo "${c:-none}"
}

# f16_json <jq filter>: jq on the last f16_rpc output; ERR if it is not JSON
f16_json() { jq -r "$1" "$F16_OUT" 2> /dev/null || echo ERR; }

# f16_fetch DIR NAME [ARGS...]: every page of bdev_lvol_get_allocated_clusters NAME [ARGS] (e.g.
# --max-ranges 1) into DIR/page.NNNNN.json; returns 1 if a call fails or a page is not an answer
# (its output is then in DIR/error)
f16_fetch() {
	local dir=$1 name=$2 start=0 n=0 kind next pf
	local -a pg
	shift 2
	rm -rf "$dir"
	mkdir -p "$dir"
	while :; do
		pg=()
		if ((start > 0)); then
			pg=(--start-cluster "$start")
		fi
		printf -v pf '%s/page.%05d.json' "$dir" "$n"
		if ! cn_rpc_t 60 bdev_lvol_get_allocated_clusters "$name" "$@" "${pg[@]}" > "$pf" 2>&1; then
			mv "$pf" "$dir/error"
			return 1
		fi
		read -r kind next <<< "$(f16_py page "$pf")"
		if [[ $kind != more && $kind != last ]]; then
			mv "$pf" "$dir/error"
			return 1
		fi
		n=$((n + 1))
		[[ $kind == more ]] || return 0
		if ((next <= start || n >= 10000)); then
			echo "f16: paging does not advance: next_cluster=$next after start_cluster=$start ($n pages)" > "$dir/error"
			return 1
		fi
		start=$next
	done
}

# f16_get NAME: fetch and summarize into F16_SET (lvol clusters as "a-b,c"), F16_RANGES (the
# ranges as answered, all pages), F16_CNT, F16_NC (num_clusters), F16_EXT (external_snapshot,
# "null", or "absent"), F16_AC (allocated_clusters), F16_DEG (is_degraded: true, false or
# "absent"), F16_VALID (1/0), F16_WHY. F16_SET=ERR and status 1 if the RPC failed.
f16_get() {
	local dir=$DNV_DIR/f16_get s
	if ! f16_fetch "$dir" "$1"; then
		F16_SET=ERR F16_RANGES=ERR F16_CNT=-1 F16_NC=-1 F16_EXT=ERR F16_AC=ERR F16_DEG=ERR F16_VALID=0
		F16_WHY=rpc-failed
		echo "f16: bdev_lvol_get_allocated_clusters $1 failed:"
		sed 's/^/f16:   | /' "$dir/error"
		return 1
	fi
	s=$(f16_py summary "$dir"/page.*.json 2>&1) || s="why=summary-failed:$s"
	F16_SET=$(sed -n 's/^set=//p' <<< "$s")
	F16_RANGES=$(sed -n 's/^ranges=//p' <<< "$s")
	F16_CNT=$(sed -n 's/^count=//p' <<< "$s")
	F16_NC=$(sed -n 's/^num_clusters=//p' <<< "$s")
	F16_EXT=$(sed -n 's/^external_snapshot=//p' <<< "$s")
	F16_AC=$(sed -n 's/^allocated_clusters=//p' <<< "$s")
	F16_DEG=$(sed -n 's/^is_degraded=//p' <<< "$s")
	F16_VALID=$(sed -n 's/^valid=//p' <<< "$s")
	F16_WHY=$(sed -n 's/^why=//p' <<< "$s")
	F16_VALID=${F16_VALID:-0} F16_CNT=${F16_CNT:--1}
	echo "f16: allocated clusters of $1: ranges=$F16_RANGES set=$F16_SET count=$F16_CNT" \
		"num_clusters=$F16_NC allocated_clusters=$F16_AC external_snapshot=$F16_EXT" \
		"is_degraded=$F16_DEG valid=$F16_VALID($F16_WHY)"
	return 0
}

# f16_lvol NAME FIELD: a field of NAME (alias lvs16/x) in bdev_lvol_get_lvols, or ERR
f16_lvol() {
	local out v
	out=$(cn_rpc bdev_lvol_get_lvols -l "$F16_LVS" 2> /dev/null) || {
		echo ERR
		return 0
	}
	v=$(jq -r --arg a "$1" --arg f "$2" 'map(select(.alias == $a)) | .[0][$f] | if . == null then "ERR" else tostring end' \
		<<< "$out" 2> /dev/null) || v=ERR
	echo "${v:-ERR}"
}

# f16_write LVOL CLUSTER...: export LVOL (lvs16/x), write a 4 KiB pattern at the start of each
# CLUSTER, unexport; F16_WFAIL is the number of writes that failed (all of them if the host could
# not connect)
f16_write() {
	local lvol=$1 j pat
	shift
	F16_WFAIL=0
	dnv_export "$lvol"
	if ! dnv_host_connect; then
		dnv_unexport
		F16_WFAIL=$#
		return 0
	fi
	for j in "$@"; do
		pat=$(dnv_mkpat "${lvol##*/}_$j")
		dnv_write "$pat" $((j * F16_CS)) || F16_WFAIL=$((F16_WFAIL + 1))
	done
	dnv_unexport
	return 0
}

# f16_expect NAME SET NC EXT: get NAME's allocated clusters; record a mismatch with SET, the
# lvol's cluster count NC and the external snapshot EXT ("null" or a uuid, compared without case)
# in the caller's why; checks that the ranges are valid and that allocated_clusters, when
# answered, equals the clusters the ranges hold
f16_expect() {
	local name=$1 want=$2 nc=$3 ext=$4
	if ! f16_get "$name"; then
		why+="$name:rpc-failed "
		return 0
	fi
	if [[ $F16_SET != "$want" ]]; then
		why+="$name:set=${F16_SET:-empty}(want:${want:-empty}) "
	fi
	if [[ $F16_NC != "$nc" ]]; then
		why+="$name:num_clusters=$F16_NC(want:$nc) "
	fi
	if [[ ${F16_EXT,,} != "${ext,,}" ]]; then
		why+="$name:external_snapshot=$F16_EXT(want:$ext) "
	fi
	if [[ $F16_VALID != 1 ]]; then
		why+="$name:ranges-invalid:$F16_WHY "
	fi
	if [[ $F16_AC != absent && $F16_AC != "$F16_CNT" ]]; then
		why+="$name:allocated_clusters=$F16_AC(ranges-hold:$F16_CNT) "
	fi
	return 0
}

# f16_own_le NAME: record in why if NAME's own num_allocated_clusters exceeds F16_CNT (the count
# of the last f16_get); appends "NAME:own/count" to the caller's owns
f16_own_le() {
	local own
	own=$(f16_lvol "$1" num_allocated_clusters)
	owns+="${1##*/}:$own/$F16_CNT "
	if [[ ! $own =~ ^[0-9]+$ ]] || ((own > F16_CNT)); then
		why+="$1:own=$own>count=$F16_CNT "
	fi
	return 0
}

# ---------------------------------------------------------------------------
# setup: CN, store lvs16

f16_setup() {
	dnv_start_cn
	dnv_cn_aio "$F16_BASE" 4G "$F16_IMG"
	cn_rpc bdev_lvol_create_lvstore "$F16_BASE" "$F16_LVS" -c "$F16_CS" --clear-method none
	cn_rpc bdev_lvol_get_lvstores -l "$F16_LVS"
}

# ---------------------------------------------------------------------------
# case own

f16_own() {
	local why="" a_uuid own set_alias paged
	local want_paged='[[[0,1]],1,true] [[[3,3]],6,true] [[[63,1]],64,false]'

	a_uuid=$(cn_rpc bdev_lvol_create -l "$F16_LVS" -t a 64)
	a_uuid=${a_uuid//\"/}
	cn_rpc bdev_lvol_create -l "$F16_LVS" t 16
	cn_rpc bdev_lvol_create -l "$F16_LVS" -t e 64
	f16_write "$F16_LVS/a" 0 3 4 5 63
	if ((F16_WFAIL != 0)); then
		dnv_result own INCONCLUSIVE "$F16_WFAIL host write(s) to a failed"
		return 0
	fi

	f16_expect "$F16_LVS/a" "0,3-5,63" 64 null
	set_alias=$F16_SET
	own=$(f16_lvol "$F16_LVS/a" num_allocated_clusters)
	if [[ $own != "$F16_CNT" || $F16_CNT != 5 ]]; then
		why+="a:count=$F16_CNT,num_allocated_clusters=$own(want:5) "
	fi
	if ! f16_get "$a_uuid"; then
		why+="a-by-uuid:rpc-failed "
	elif [[ $F16_SET != "$set_alias" ]]; then
		why+="a-by-uuid:set=$F16_SET "
	fi
	# paging: a's three ranges with --max-ranges 1, one range per page
	if ! f16_fetch "$DNV_DIR/f16_paged" "$F16_LVS/a" --max-ranges 1; then
		sed 's/^/f16:   | /' "$DNV_DIR/f16_paged/error"
		why+="a-paged:rpc-failed "
	else
		paged=$(jq -c '[.ranges, .next_cluster, .more]' "$DNV_DIR"/f16_paged/page.*.json 2> /dev/null | paste -sd ' ') ||
			paged=ERR
		echo "f16: a with --max-ranges 1, one line per page [ranges, next_cluster, more]: $paged"
		if [[ $paged != "$want_paged" ]]; then
			why+="a-paged:pages=${paged:-none}(want:$want_paged) "
		fi
	fi
	f16_expect "$F16_LVS/t" "0-15" 16 null
	f16_expect "$F16_LVS/e" "" 64 null

	if [[ -z $why ]]; then
		dnv_result own PASS "a=[[0,1],[3,3],[63,1]] (5 = num_allocated_clusters, same by uuid; with --max-ranges 1: $want_paged) t=[[0,16]] e=[] external_snapshot null"
	else
		dnv_result own FAIL "$why"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case ancestors

f16_ancestors() {
	local why="" owns="" wfail=0 st n

	cn_rpc bdev_lvol_create -l "$F16_LVS" -t b 64
	f16_write "$F16_LVS/b" 0 3
	wfail=$((wfail + F16_WFAIL))
	cn_rpc bdev_lvol_snapshot "$F16_LVS/b" b_s1
	f16_write "$F16_LVS/b" 5
	wfail=$((wfail + F16_WFAIL))
	cn_rpc bdev_lvol_snapshot "$F16_LVS/b" b_s2
	f16_write "$F16_LVS/b" 7 3
	wfail=$((wfail + F16_WFAIL))
	cn_rpc bdev_lvol_clone "$F16_LVS/b_s1" b_c
	f16_write "$F16_LVS/b_c" 9
	wfail=$((wfail + F16_WFAIL))
	if ((wfail != 0)); then
		dnv_result ancestors INCONCLUSIVE "$wfail host write(s) failed"
		return 0
	fi
	cn_rpc bdev_lvol_get_lvols -l "$F16_LVS" | jq -c '.[] | {alias, is_clone, is_snapshot, num_allocated_clusters}' || true

	for n in b:0,3,5,7 b_s2:0,3,5 b_s1:0,3 b_c:0,3,9; do
		f16_expect "$F16_LVS/${n%%:*}" "${n#*:}" 64 null
		f16_own_le "$F16_LVS/${n%%:*}"
	done

	# inflate b_c: it then owns all 64 clusters; decouple b from b_s2: its data does not change
	if ! f16_rpc bdev_lvol_inflate "$F16_LVS/b_c" || ! f16_rpc bdev_lvol_decouple_parent "$F16_LVS/b"; then
		dnv_result ancestors INCONCLUSIVE "bdev_lvol_inflate b_c or bdev_lvol_decouple_parent b failed; ${why}"
		return 0
	fi
	f16_expect "$F16_LVS/b_c" "0-63" 64 null
	f16_own_le "$F16_LVS/b_c"
	f16_expect "$F16_LVS/b" "0,3,5,7" 64 null
	f16_own_le "$F16_LVS/b"

	st=PASS
	[[ -z $why ]] || st=FAIL
	dnv_result ancestors "$st" "${why}b={0,3,5,7} b_s2={0,3,5} b_s1={0,3} b_c={0,3,9}, after inflate all 64, b unchanged by decouple; own/count: $owns"
	return 0
}

# ---------------------------------------------------------------------------
# case esnap

f16_esnap() {
	local why="" u flag

	u=$(cat /proc/sys/kernel/random/uuid)
	cn_rpc bdev_malloc_create -b src16 -u "$u" 64 4096
	if ! f16_rpc bdev_lvol_clone_bdev "$u" "$F16_LVS" e1; then
		dnv_result esnap INCONCLUSIVE "bdev_lvol_clone_bdev $u failed (code $(f16_code))"
		return 0
	fi
	flag=$(f16_lvol "$F16_LVS/e1" is_esnap_clone)
	if [[ $flag != true ]]; then
		why+="e1:is_esnap_clone=$flag "
	fi
	f16_expect "$F16_LVS/e1" "" 64 "$u"
	f16_write "$F16_LVS/e1" 2
	if ((F16_WFAIL != 0)); then
		dnv_result esnap INCONCLUSIVE "the host write to e1 failed; ${why}"
		return 0
	fi
	f16_expect "$F16_LVS/e1" "2" 64 "$u"
	cn_rpc bdev_lvol_snapshot "$F16_LVS/e1" e1s
	f16_expect "$F16_LVS/e1s" "2" 64 "$u"
	f16_expect "$F16_LVS/e1" "2" 64 "$u"

	if [[ -z $why ]]; then
		dnv_result esnap PASS "external snapshot $u: e1 [] then [[2,1]]; after the snapshot e1s and e1 [[2,1]], all with the uuid"
	else
		dnv_result esnap FAIL "$why(U=$u)"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case unmap

f16_unmap() {
	local why="" dc_rc=0 own

	F16_A2_UUID=$(cn_rpc bdev_lvol_create -l "$F16_LVS" -t a2 64)
	F16_A2_UUID=${F16_A2_UUID//\"/}
	dnv_export "$F16_LVS/a2"
	if ! dnv_host_connect; then
		dnv_unexport
		dnv_result unmap INCONCLUSIVE "host connect to a2 failed"
		return 0
	fi
	if ! dnv_write "$(dnv_mkpat a2_1)" "$F16_CS" || ! dnv_write "$(dnv_mkpat a2_2)" $((2 * F16_CS)); then
		dnv_unexport
		dnv_result unmap INCONCLUSIVE "a host write to a2 failed"
		return 0
	fi
	blkdiscard -o "$F16_CS" -l "$F16_CS" "$DNV_DEV" || dc_rc=$?
	dnv_unexport
	own=$(f16_lvol "$F16_LVS/a2" num_allocated_clusters)
	if ((dc_rc != 0)) || [[ $own != 1 ]]; then
		dnv_result unmap INCONCLUSIVE "blkdiscard rc=$dc_rc; a2's num_allocated_clusters=$own (want 1: the discard must free cluster 1)"
		return 0
	fi
	f16_expect "$F16_LVS/a2" "2" 64 null
	if [[ -z $why ]]; then
		dnv_result unmap PASS "a2=[[2,1]] after the discard of cluster 1"
	else
		dnv_result unmap FAIL "$why"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case refusals

f16_refusals() {
	local why="" rc=0 c ld_rc=0 found opened

	f16_rpc bdev_lvol_get_allocated_clusters "$F16_LVS/no_such_lvol" || rc=$?
	c=$(f16_code)
	if ((rc == 0)) || [[ $c != -19 ]]; then
		why+="missing-lvol:rc=$rc,code=$c(want:-19) "
	fi
	if ! f16_rpc bdev_lvol_unload_lvstore -l "$F16_LVS" || [[ $(f16_json '.') != true ]]; then
		dnv_result refusals INCONCLUSIVE "the unload of $F16_LVS failed; ${why}"
		return 0
	fi
	rc=0
	f16_rpc bdev_lvol_get_allocated_clusters "$F16_LVS/a2" || rc=$?
	c=$(f16_code)
	if ((rc == 0)) || [[ $c != -19 ]]; then
		why+="unloaded-by-alias:rc=$rc,code=$c(want:-19) "
	fi
	rc=0
	f16_rpc bdev_lvol_get_allocated_clusters "${F16_A2_UUID:-00000000-0000-0000-0000-000000000000}" || rc=$?
	c=$(f16_code)
	if ((rc == 0)) || [[ $c != -19 ]]; then
		why+="unloaded-by-uuid:rc=$rc,code=$c(want:-19) "
	fi
	f16_rpc bdev_lvol_load_lvstore "$F16_BASE" || ld_rc=$?
	found=$(f16_json '.lvols_found')
	opened=$(f16_json '.lvols_opened')
	if ((ld_rc != 0)) || [[ $found != "$opened" ]]; then
		why+="reload:rc=$ld_rc,found=$found,opened=$opened "
	elif [[ -n $F16_A2_UUID ]]; then
		f16_expect "$F16_LVS/a2" "2" 64 null
	fi
	if [[ -z $why ]]; then
		dnv_result refusals PASS "missing lvol, unloaded store by alias and by uuid: -19; after the load a2=[[2,1]]"
	else
		dnv_result refusals FAIL "$why"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case degraded

f16_degraded() {
	local why="" u d_uuid before deg n del_rc=0 ld_rc=0 found opened has_bdev="" setup

	u=$(cat /proc/sys/kernel/random/uuid)
	cn_rpc bdev_malloc_create -b src16d -u "$u" 64 4096
	if ! f16_rpc bdev_lvol_clone_bdev "$u" "$F16_LVS" dg; then
		dnv_result degraded INCONCLUSIVE "bdev_lvol_clone_bdev $u failed (code $(f16_code))"
		return 0
	fi
	d_uuid=$(f16_lvol "$F16_LVS/dg" uuid)
	f16_write "$F16_LVS/dg" 1 4 5 9
	if ((F16_WFAIL != 0)) || [[ $d_uuid == ERR ]]; then
		dnv_result degraded INCONCLUSIVE "$F16_WFAIL host write(s) to dg failed, or its uuid is not listed ($d_uuid)"
		return 0
	fi
	f16_expect "$F16_LVS/dg" "1,4-5,9" 64 "$u"
	before=$F16_RANGES
	if [[ $F16_DEG != false ]]; then
		why+="dg-before:is_degraded=$F16_DEG(want:false) "
	fi
	# a mismatch already found before the unload fails the case even if the setup below fails
	setup=INCONCLUSIVE
	if [[ -n $why ]]; then
		setup=FAIL
	fi

	# unload, delete the external snapshot's bdev, load: dg opens degraded, with no bdev
	if ! f16_rpc bdev_lvol_unload_lvstore -l "$F16_LVS" || [[ $(f16_json '.') != true ]]; then
		dnv_result degraded "$setup" "the unload of $F16_LVS failed; before it: ${why:-no mismatch}"
		return 0
	fi
	f16_rpc bdev_malloc_delete src16d || del_rc=$?
	f16_rpc bdev_lvol_load_lvstore "$F16_BASE" || ld_rc=$?
	found=$(f16_json '.lvols_found')
	opened=$(f16_json '.lvols_opened')
	deg=$(f16_lvol "$F16_LVS/dg" is_degraded)
	for n in "$F16_LVS/dg" "$d_uuid"; do
		if cn_rpc bdev_get_bdevs -b "$n" &> /dev/null; then
			has_bdev+="$n "
		fi
	done
	if ((del_rc != 0 || ld_rc != 0)) || [[ $found != "$opened" || $deg != true || -n $has_bdev ]]; then
		dnv_result degraded "$setup" "dg did not load degraded without a bdev: delete rc=$del_rc, load rc=$ld_rc (found $found, opened $opened), is_degraded=$deg, bdev by: ${has_bdev:-none}; before the unload: ${why:-no mismatch}"
		return 0
	fi

	# the RPC by uuid and by alias: the lvol has no bdev, only these names find it
	for n in "$d_uuid" "$F16_LVS/dg"; do
		f16_expect "$n" "1,4-5,9" 64 "$u"
		if [[ $F16_SET == ERR ]]; then
			continue
		fi
		if [[ $F16_DEG != true ]]; then
			why+="$n:is_degraded=$F16_DEG(want:true) "
		fi
		if [[ $F16_RANGES != "$before" ]]; then
			why+="$n:ranges=$F16_RANGES(want:$before) "
		fi
	done

	if [[ -z $why ]]; then
		dnv_result degraded PASS "external snapshot $u deleted: dg degraded, no bdev; by uuid and by alias is_degraded true, external_snapshot the uuid, ranges $before as before the unload"
	else
		dnv_result degraded FAIL "$why(U=$u)"
	fi
	return 0
}

# ---------------------------------------------------------------------------

# f16_stock WHERE: every case FAIL, the RPC missing from WHERE (rpc.py, or the running target)
f16_stock() {
	local c
	for c in own ancestors esnap unmap refusals degraded; do
		dnv_result "$c" FAIL "bdev_lvol_get_allocated_clusters not available in $1 (stock build, or the fork before this RPC)"
	done
}

# The CLI first (no process needed), then the methods of the CN that f16_setup started.
if "$rpc_py" bdev_lvol_get_allocated_clusters --help &> /dev/null; then
	f16_setup
	if dnv_have_method bdev_lvol_get_allocated_clusters; then
		run_test "dnv_f16_own" f16_own
		run_test "dnv_f16_ancestors" f16_ancestors
		run_test "dnv_f16_esnap" f16_esnap
		run_test "dnv_f16_unmap" f16_unmap
		run_test "dnv_f16_refusals" f16_refusals
		run_test "dnv_f16_degraded" f16_degraded
	else
		f16_stock "the running CN"
	fi
else
	f16_stock "rpc.py"
fi
dnv_finish

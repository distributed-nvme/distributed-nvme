#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F15: the clusters in use of an lvol store, bdev_lvol_get_lvstore_used_clusters
# (spdk_bs_get_used_clusters(); mirror/design/CONTRACTS.md section 1 item 1). F15 is its number in
# the F-suite.
#
# bdev_lvol_get_lvstore_used_clusters {uuid | lvs_name, start_cluster, max_ranges} answers
# {uuid, name, cluster_size, num_clusters, used_clusters, ranges: [[first, count], ...],
# next_cluster, more}: the store's in-memory set of clusters in use (its metadata region, every
# cluster a blob maps, and every cluster claimed by an allocation, or still held by a release,
# whose metadata is not on disk yet), copied at one instant under the lock that claims take, as
# cluster indexes on the base bdev (cluster i is bytes i * cluster_size of the bdev). Long answers
# come in pages: the script reads every page (start_cluster = next_cluster while more is true) and
# merges them.
#
# CN only: a 4 GiB aio file in the CN process with --fallocate (an unmap of a whole cluster of a
# thin lvol without parent frees the cluster), 1 MiB clusters, ratio 100: md_len 4096, md_start 4,
# so the metadata region is K = ceil(4100 / 256) = 17 clusters. The reference from disk is the
# used-cluster mask of the cleanly unloaded image (bsinspect used-md --list: used_cluster_list).
# Cases, in order (PASS = patched behavior):
#   basic       store lvs15; thick lvol c (4 MiB); thin lvols a (1 GiB) and b (64 MiB); host
#               writes at a's clusters 0, 1, 2, 10, 511, 512 and b's 0, one at a time, the set read
#               after each. Then the RPC by name and by uuid, bdev_lvol_get_lvstores, a clean
#               unload, bsinspect, bdev_lvol_load_lvstore, the RPC again. PASS: the fresh store's
#               set is exactly [0, K); c adds 4 clusters and each write exactly one; both answers
#               are equal; cluster_size 1048576; the ranges are sorted, disjoint and inside
#               num_clusters; the count is K + total_data_clusters - free_clusters = K + 4 + 7 (and
#               equals used_clusters); the set equals the on-disk mask and is the same after the
#               load.
#   in_flight   a second store lvs15d on a delay bdev over its own 1 GiB aio file (latencies 0 while
#               it is set up); thin lvol d exported; write latency F15_DELAY_US (avg and p99); a
#               host dd of 4 KiB into a never-written cluster of d in the background (with the
#               latency, its extent page write, metadata write and data write take that long each);
#               bdev_lvol_get_lvstores polled until free_clusters is one lower (the write has
#               claimed its cluster; not seen within F15_CLAIM_WAIT_MS: INCONCLUSIVE), then the
#               RPC, timed (rpc.py's start-up included); the dd waited for; free_clusters and
#               the RPC again; latencies 0; clean unload; bsinspect. The write must take exactly
#               one cluster, by bdev_lvol_get_lvstores (free_clusters one lower after the dd than
#               before it; else INCONCLUSIVE: the RPC under test does not decide that). PASS: the
#               final set is the set before plus exactly one cluster; the on-disk mask equals it;
#               the dd was still running when the first RPC answered (else INCONCLUSIVE, unless a
#               check before already failed); that RPC answered within 3 s and its set equals the
#               final set. (Without the in-memory claims the cluster is missing while its mapping
#               is being written.)
#   free_paths  on basic's store: delete b; blkdiscard of a's cluster 10 through the host;
#               snapshot s of a; clone k of s; a host write to k's cluster 20; delete k; the RPC
#               after each step. PASS: b's cluster leaves the set; a's cluster 10 (the store
#               cluster basic saw its write add) leaves it; the snapshot and the clone change
#               nothing; k's write adds one new cluster and deleting k removes exactly it; a's
#               other five clusters (s's after the snapshot) stay throughout; each count is
#               K + total_data_clusters - free_clusters.
#   dirty_load  the RPC; kill -9 the CN (idle, every write acknowledged); restart, bdev_aio_create,
#               bdev_lvol_load_lvstore (recovery runs, else INCONCLUSIVE); the RPC. PASS: the sets
#               before the kill and after the dirty load are equal.
#   many_ranges a store lvs15m on its own 4 GiB file; thin lvol m (2 GiB); fio writes 4 KiB at the
#               start of each of m's 2048 clusters in order (iodepth 1, so lvol cluster i is store
#               cluster K + i; writes alone give one run, as a claim takes the lowest free cluster);
#               blkdiscard of m's even clusters, one cluster each (1024 discards; they must free
#               1024 clusters, else INCONCLUSIVE); the RPC, timed; the RPC again in pages of
#               --max-ranges 100. PASS: at least 1024 ranges more than before m; the count matches
#               bdev_lvol_get_lvstores; the whole answer (every page) within 5 s; every page
#               parses; the paged answer takes more than one page, every page but the last holds
#               exactly 100 ranges, says more and has next_cluster at the end of its last range,
#               the last says no more with next_cluster at num_clusters, and its ranges, merged,
#               are those of the first answer; the first answer keeps the same rules of more
#               and next_cluster.
#   refusals    the RPC with a missing store name, with an unknown uuid, with no parameter. PASS:
#               -19 (-ENODEV) for the first two, -22 or the JSON-RPC invalid-params code -32602
#               for none; lvs15 is still listed.
# A case whose setup does not reach the state it tests is INCONCLUSIVE.
#
# Stock v26.09 has no such RPC: every case FAILs without running.
#
# Knobs: F15_DELAY_US (in_flight's write latency in microseconds, default 5000000);
# F15_CLAIM_WAIT_MS (how long in_flight waits for the write's claim, default 10000).

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

export LC_ALL=C

dnv_init used_clusters

F15_LVS=lvs15
F15_BASE=b15
F15_IMG=$DNV_DIR/b15.img
F15_CS=1048576
F15_K_EXPECTED=17 # ceil((md_start 4 + md_len 4096) / 256)
F15_DELAY_US=${F15_DELAY_US:-5000000}
F15_CLAIM_WAIT_MS=${F15_CLAIM_WAIT_MS:-10000}
F15_OUT=$DNV_DIR/f15_rpc.out
F15_UUID=
F15_K=
F15_BASIC_OK=0
declare -A F15_PHYS=() # basic: the store cluster(s) each step added, e.g. [a.10]=24, [c]=17-20

# Range arithmetic on RPC answers (no SPDK): "page FILE" -> "more|last|bad NEXT_CLUSTER";
# "summary FILE..." (the pages of one answer) -> key=value lines (set as "a-b,c", count, runs,
# validity); "pages MAX FILE..." (the pages of one answer, MAX its max_ranges or "-") -> "ok" or
# what breaks the paging rules; "diff A B" -> "<B minus A> <A minus B> <count> <count>" ("-" for
# an empty set).
read -r -d '' F15_PY << 'EOF' || true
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


def isint(v):
    return isinstance(v, int) and not isinstance(v, bool)


def pages(maxr, paths):
    # every page but the last: more true, exactly maxr ranges ("-": the count is not checked),
    # next_cluster the end of its last range; the last page: more false, next_cluster
    # num_clusters, at most maxr ranges, and not empty after a page that said more
    m = None if maxr == "-" else int(maxr)
    why = []
    for i, path in enumerate(paths):
        with open(path) as f:
            p = json.load(f)
        r = p.get("ranges")
        if not isinstance(r, list):
            why.append("page%d:no-ranges" % i)
            continue
        more, nxt, n = p.get("more"), p.get("next_cluster"), p.get("num_clusters")
        end = None
        if r and isinstance(r[-1], list) and len(r[-1]) == 2 and all(isint(v) for v in r[-1]):
            end = r[-1][0] + r[-1][1]
        if i < len(paths) - 1:
            if more is not True:
                why.append("page%d:more=%s(want:true)" % (i, show(more)))
            if m is not None and len(r) != m:
                why.append("page%d:%d-ranges(want:%d)" % (i, len(r), m))
            if not isint(nxt) or end is None or nxt != end:
                why.append("page%d:next_cluster=%s(want:end-of-last-range=%s)" % (i, show(nxt), show(end)))
        else:
            if more is not False:
                why.append("last-page%d:more=%s(want:false)" % (i, show(more)))
            if not isint(nxt) or not isint(n) or nxt != n:
                why.append("last-page%d:next_cluster=%s(want:num_clusters=%s)" % (i, show(nxt), show(n)))
            if m is not None and len(r) > m:
                why.append("last-page%d:%d-ranges(want:at-most-%d)" % (i, len(r), m))
            if i > 0 and not r:
                why.append("last-page%d:empty-after-more" % i)
    print(" ".join(why[:6]) if why else "ok")


if __name__ == "__main__":
    cmd = sys.argv[1]
    if cmd == "page":
        page(sys.argv[2])
    elif cmd == "summary":
        summary(sys.argv[2:])
    elif cmd == "pages":
        pages(sys.argv[2], sys.argv[3:])
    elif cmd == "diff":
        diff(sys.argv[2], sys.argv[3])
    else:
        sys.exit("unknown command %s" % cmd)
EOF

# ---------------------------------------------------------------------------
# local helpers (prefix f15_)

f15_py() { python3 -I -c "$F15_PY" "$@"; }

# f15_rpc <method> ...: a CN RPC that may fail (rpc.py timeout 60 s); output in $F15_OUT, echoed;
# returns its status
f15_rpc() {
	local rc=0
	if cn_rpc_t 60 "$@" > "$F15_OUT" 2>&1; then
		rc=0
	else
		rc=$?
	fi
	echo "f15: rpc $* -> rc=$rc"
	sed 's/^/f15:   | /' "$F15_OUT"
	return $rc
}

# f15_code: the JSON-RPC error code of the last failed f15_rpc, or "none"
f15_code() {
	local c
	c=$(grep -oE '"code": -?[0-9]+' "$F15_OUT" | head -n 1 | awk '{ print $2 }') || true
	echo "${c:-none}"
}

# f15_json <jq filter>: jq on the last f15_rpc output; ERR if it is not JSON
f15_json() { jq -r "$1" "$F15_OUT" 2> /dev/null || echo ERR; }

# f15_lvs LVS FIELD: a field of bdev_lvol_get_lvstores -l LVS, or ERR
f15_lvs() { dnv_lvs_field "$1" "$2" 2> /dev/null || echo ERR; }

# f15_fetch DIR ARGS...: every page of bdev_lvol_get_lvstore_used_clusters ARGS (e.g. -l lvs15)
# into DIR/page.NNNNN.json; returns 1 if a call fails or a page is not an answer (its output is
# then in DIR/error)
f15_fetch() {
	local dir=$1 start=0 n=0 kind next pf
	local -a pg
	shift
	rm -rf "$dir"
	mkdir -p "$dir"
	while :; do
		pg=()
		if ((start > 0)); then
			pg=(--start-cluster "$start")
		fi
		printf -v pf '%s/page.%05d.json' "$dir" "$n"
		if ! cn_rpc_t 60 bdev_lvol_get_lvstore_used_clusters "$@" "${pg[@]}" > "$pf" 2>&1; then
			mv "$pf" "$dir/error"
			return 1
		fi
		read -r kind next <<< "$(f15_py page "$pf")"
		if [[ $kind != more && $kind != last ]]; then
			mv "$pf" "$dir/error"
			return 1
		fi
		n=$((n + 1))
		[[ $kind == more ]] || return 0
		if ((next <= start || n >= 10000)); then
			echo "f15: paging does not advance: next_cluster=$next after start_cluster=$start ($n pages)" > "$dir/error"
			return 1
		fi
		start=$next
	done
}

# f15_parse DIR: the summary of the pages in DIR into F15_SET (clusters as "a-b,c"), F15_CNT,
# F15_RUNS, F15_NC (num_clusters), F15_CSZ, F15_UC (used_clusters), F15_VALID (1/0), F15_WHY,
# F15_PAGES
f15_parse() {
	local s
	s=$(f15_py summary "$1"/page.*.json 2>&1) || s="why=summary-failed:$s"
	F15_SET=$(sed -n 's/^set=//p' <<< "$s")
	F15_CNT=$(sed -n 's/^count=//p' <<< "$s")
	F15_RUNS=$(sed -n 's/^runs=//p' <<< "$s")
	F15_NC=$(sed -n 's/^num_clusters=//p' <<< "$s")
	F15_CSZ=$(sed -n 's/^cluster_size=//p' <<< "$s")
	F15_UC=$(sed -n 's/^used_clusters=//p' <<< "$s")
	F15_VALID=$(sed -n 's/^valid=//p' <<< "$s")
	F15_WHY=$(sed -n 's/^why=//p' <<< "$s")
	F15_PAGES=$(sed -n 's/^pages=//p' <<< "$s")
	F15_VALID=${F15_VALID:-0} F15_CNT=${F15_CNT:--1} F15_RUNS=${F15_RUNS:--1}
	if [[ ! $F15_NC =~ ^[0-9]+$ ]]; then
		F15_NC=-1
	fi
}

# f15_get ARGS...: fetch and parse (above); F15_SET=ERR and status 1 if the RPC failed
f15_get() {
	local dir=$DNV_DIR/f15_get
	if ! f15_fetch "$dir" "$@"; then
		F15_SET=ERR F15_CNT=-1 F15_RUNS=-1 F15_NC=-1 F15_VALID=0
		echo "f15: bdev_lvol_get_lvstore_used_clusters $* failed:"
		sed 's/^/f15:   | /' "$dir/error"
		return 1
	fi
	f15_parse "$dir"
	echo "f15: used clusters ($*): count=$F15_CNT runs=$F15_RUNS num_clusters=$F15_NC" \
		"cluster_size=$F15_CSZ used_clusters=$F15_UC pages=$F15_PAGES valid=$F15_VALID($F15_WHY)" \
		"set=$(f15_short "$F15_SET")"
	return 0
}

# f15_short SET: SET cut to 160 characters for the log
f15_short() {
	if ((${#1} > 160)); then
		echo "${1:0:160}...(${#1} chars)"
	else
		echo "$1"
	fi
}

# f15_diff A B: sets F15_ADD (B minus A), F15_DEL (A minus B), F15_NADD, F15_NDEL
f15_diff() {
	read -r F15_ADD F15_DEL F15_NADD F15_NDEL <<< "$(f15_py diff "$1" "$2")"
	F15_NADD=${F15_NADD:--1} F15_NDEL=${F15_NDEL:--1}
}

# f15_count_ok LVS K: true if F15_CNT = K + total_data_clusters - free_clusters of LVS (as reported
# by bdev_lvol_get_lvstores now); sets F15_CNT_WANT
f15_count_ok() {
	local tdc free
	tdc=$(f15_lvs "$1" total_data_clusters)
	free=$(f15_lvs "$1" free_clusters)
	if [[ ! $tdc =~ ^[0-9]+$ || ! $free =~ ^[0-9]+$ ]]; then
		F15_CNT_WANT=ERR
		return 1
	fi
	F15_CNT_WANT=$(($2 + tdc - free))
	((F15_CNT == F15_CNT_WANT))
}

# f15_disk_set IMG: the used-cluster mask of a cleanly unloaded image (bsinspect), or ERR
f15_disk_set() {
	local out
	if ! out=$(bsinspect used-md --img "$1" --list 2> "$DNV_DIR/bsi.err"); then
		sed 's/^/f15:   bsinspect stderr: /' "$DNV_DIR/bsi.err"
		echo ERR
		return 0
	fi
	if ! grep -q '^used_cluster_list=' <<< "$out"; then
		echo ERR
		return 0
	fi
	sed -n 's/^used_cluster_list=//p' <<< "$out"
}

# f15_nrec: lines "Performing recovery on blobstore" in the current CN log
f15_nrec() {
	local n
	n=$(grep -c 'Performing recovery on blobstore' "$DNV_CN_LOG") || n=0
	echo "$n"
}

# f15_write LVOL CLUSTER: a 4 KiB pattern at the start of CLUSTER of the exported lvol; dd's status
f15_write() {
	local pat
	pat=$(dnv_mkpat "$1_$2")
	dnv_write "$pat" $(($2 * F15_CS))
}

# f15_step WHAT: read lvs15's set into F15_SET and diff it with F15_PREV (F15_ADD/F15_DEL/...);
# then F15_PREV=F15_SET. Status 1 if the RPC failed.
f15_step() {
	local prev=$F15_PREV
	if ! f15_get -l "$F15_LVS"; then
		return 1
	fi
	f15_diff "$prev" "$F15_SET"
	echo "f15: [$1] added=$F15_ADD removed=$F15_DEL"
	F15_PREV=$F15_SET
	return 0
}

# f15_fp_check STEP: free_paths' checks after a step (the count; a's other clusters still in the
# set); adds to free_paths' locals why and cnt_bad, reads its a_rest
f15_fp_check() {
	if ! f15_count_ok "$F15_LVS" "$F15_K"; then
		cnt_bad+="$1:count=$F15_CNT(want:$F15_CNT_WANT) "
	fi
	f15_diff "$F15_SET" "$a_rest"
	if [[ $F15_ADD != - ]]; then
		why+="$1:a's-clusters-missing:$F15_ADD "
	fi
}

# ---------------------------------------------------------------------------
# case basic

f15_basic() {
	local why="" detail s0 j tdc free set_n set_u same disk after rc=0 ld_rc=0 wfail=0 sub

	dnv_cn_aio "$F15_BASE" 4G "$F15_IMG"
	if ! f15_rpc bdev_lvol_create_lvstore "$F15_BASE" "$F15_LVS" -c "$F15_CS" --clear-method none; then
		dnv_result basic INCONCLUSIVE "bdev_lvol_create_lvstore $F15_LVS failed (code $(f15_code))"
		return 0
	fi
	# rpc.py prints a string answer bare, not as JSON
	F15_UUID=$(tr -d '"[:space:]' < "$F15_OUT")
	tdc=$(f15_lvs "$F15_LVS" total_data_clusters)
	cn_rpc bdev_lvol_get_lvstores -l "$F15_LVS"

	# the fresh store: its metadata region only
	if ! f15_get -l "$F15_LVS"; then
		dnv_result basic FAIL "the RPC failed on a fresh store"
		return 0
	fi
	s0=$F15_SET
	F15_K=$((F15_NC - tdc))
	echo "f15: num_clusters=$F15_NC total_data_clusters=$tdc -> K=$F15_K (expected $F15_K_EXPECTED)"
	if ((F15_K != F15_K_EXPECTED)); then
		why+="K=$F15_K(want:$F15_K_EXPECTED) "
	fi
	if [[ $s0 != "0-$((F15_K - 1))" ]]; then
		why+="fresh-set=$s0(want:0-$((F15_K - 1))) "
	fi
	F15_PREV=$s0

	# thick c claims its 4 clusters at creation; thin a and b claim nothing
	cn_rpc bdev_lvol_create -l "$F15_LVS" c 4
	f15_step "thick c" || why+="rpc-failed-after-c "
	F15_PHYS[c]=$F15_ADD
	if ((F15_NADD != 4 || F15_NDEL != 0)); then
		why+="c:+$F15_ADD/-$F15_DEL(want:4-clusters) "
	fi
	cn_rpc bdev_lvol_create -l "$F15_LVS" -t a 1024
	cn_rpc bdev_lvol_create -l "$F15_LVS" -t b 64
	f15_step "thin a, b" || why+="rpc-failed-after-a,b "
	if ((F15_NADD != 0 || F15_NDEL != 0)); then
		why+="thin-creates:+$F15_ADD/-$F15_DEL "
	fi

	# one write at a time: each adds exactly one cluster
	dnv_export "$F15_LVS/a"
	if ! dnv_host_connect; then
		dnv_unexport
		dnv_result basic INCONCLUSIVE "host connect to $F15_LVS/a failed"
		return 0
	fi
	for j in 0 1 2 10 511 512; do
		f15_write a "$j" || wfail=$((wfail + 1))
		f15_step "a.$j" || why+="rpc-failed-after-a.$j "
		F15_PHYS[a.$j]=$F15_ADD
		if ((F15_NADD != 1 || F15_NDEL != 0)); then
			why+="a.$j:+$F15_ADD/-$F15_DEL "
		fi
	done
	dnv_unexport
	dnv_export "$F15_LVS/b"
	if ! dnv_host_connect; then
		dnv_unexport
		dnv_result basic INCONCLUSIVE "host connect to $F15_LVS/b failed"
		return 0
	fi
	f15_write b 0 || wfail=$((wfail + 1))
	f15_step "b.0" || why+="rpc-failed-after-b.0 "
	F15_PHYS[b.0]=$F15_ADD
	if ((F15_NADD != 1 || F15_NDEL != 0)); then
		why+="b.0:+$F15_ADD/-$F15_DEL "
	fi
	dnv_unexport
	if ((wfail != 0)); then
		dnv_result basic INCONCLUSIVE "$wfail host write(s) failed"
		return 0
	fi

	# by name and by uuid
	if ! f15_get -l "$F15_LVS"; then
		dnv_result basic FAIL "the RPC by name failed"
		return 0
	fi
	set_n=$F15_SET
	rm -rf "$DNV_DIR/f15_byname"
	cp -r "$DNV_DIR/f15_get" "$DNV_DIR/f15_byname"
	if ! f15_count_ok "$F15_LVS" "$F15_K"; then
		why+="count=$F15_CNT(want:K+tdc-free=$F15_CNT_WANT) "
	fi
	if ((F15_CNT != F15_K + 4 + 7)); then
		why+="count=$F15_CNT(want:K+11=$((F15_K + 11))) "
	fi
	if [[ $F15_UC != absent && $F15_UC != "$F15_CNT" ]]; then
		why+="used_clusters=$F15_UC(ranges-hold:$F15_CNT) "
	fi
	if [[ $F15_CSZ != "$F15_CS" ]]; then
		why+="cluster_size=$F15_CSZ "
	fi
	if [[ $F15_VALID != 1 ]]; then
		why+="ranges-invalid:$F15_WHY "
	fi
	f15_diff "$set_n" "0-$((F15_K - 1))"
	sub=$F15_ADD
	if [[ $sub != - ]]; then
		why+="md-region-missing:$sub "
	fi
	if ! f15_get -u "$F15_UUID"; then
		why+="rpc-by-uuid-failed "
	fi
	set_u=$F15_SET
	same=no
	if jq -S 'del(.more, .next_cluster)' "$DNV_DIR"/f15_byname/page.*.json > "$DNV_DIR/f15_byname.n" 2> /dev/null &&
		jq -S 'del(.more, .next_cluster)' "$DNV_DIR"/f15_get/page.*.json > "$DNV_DIR/f15_byuuid.n" 2> /dev/null &&
		cmp -s "$DNV_DIR/f15_byname.n" "$DNV_DIR/f15_byuuid.n"; then
		same=yes
	fi
	if [[ $same != yes || $set_u != "$set_n" ]]; then
		why+="by-uuid-differs(set:$(f15_short "$set_u")) "
	fi

	# the on-disk mask after a clean unload, then a clean load
	if ! f15_rpc bdev_lvol_unload_lvstore -l "$F15_LVS" || [[ $(f15_json '.') != true ]]; then
		rc=1
	fi
	disk=ERR
	if ((rc == 0)); then
		disk=$(f15_disk_set "$F15_IMG")
	fi
	f15_rpc bdev_lvol_load_lvstore "$F15_BASE" || ld_rc=$?
	after=ERR
	if ((ld_rc == 0)) && f15_get -l "$F15_LVS"; then
		after=$F15_SET
	fi
	echo "f15: on disk: $(f15_short "$disk"); after the load: $(f15_short "$after")"
	if ((rc != 0 || ld_rc != 0)); then
		dnv_result basic INCONCLUSIVE "clean unload (rc=$rc) or load (rc=$ld_rc) failed; ${why:-no mismatch before}"
		return 0
	fi
	if [[ $disk != "$set_n" ]]; then
		why+="on-disk-mask=$(f15_short "$disk") "
	fi
	if [[ $after != "$set_n" ]]; then
		why+="after-load=$(f15_short "$after") "
	fi

	detail="K=$F15_K set=$(f15_short "$set_n") count=$F15_CNT c=${F15_PHYS[c]} a.10=${F15_PHYS[a.10]} b.0=${F15_PHYS[b.0]}"
	if [[ -z $why ]]; then
		F15_BASIC_OK=1
		dnv_result basic PASS "$detail; by uuid equal; = on-disk mask; same after load"
	else
		dnv_result basic FAIL "$why; $detail"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case in_flight

f15_in_flight() {
	local img=$DNV_DIR/d15.img why="" before first final disk dd_pid dd_rc=0 running=no t0 t1 ms=-1
	local f_rc=0 c st=PASS detail free0 free=ERR free_end=ERR claim=no tc wait_ms=0

	dnv_cn_aio d15aio 1G "$img"
	cn_rpc bdev_delay_create -b d15aio -d d15 -r 0 -t 0 -w 0 -n 0
	if ! f15_rpc bdev_lvol_create_lvstore d15 lvs15d -c "$F15_CS" --clear-method none; then
		dnv_result in_flight INCONCLUSIVE "bdev_lvol_create_lvstore on the delay bdev failed (code $(f15_code))"
		return 0
	fi
	cn_rpc bdev_lvol_create -l lvs15d -t d 64
	dnv_export lvs15d/d
	if ! dnv_host_connect; then
		dnv_unexport
		dnv_result in_flight INCONCLUSIVE "host connect to lvs15d/d failed"
		return 0
	fi
	if ! f15_get -l lvs15d; then
		dnv_unexport
		dnv_result in_flight FAIL "the RPC failed before the write"
		return 0
	fi
	before=$F15_SET
	free0=$(f15_lvs lvs15d free_clusters)

	cn_rpc bdev_delay_update_latency d15 p99_write "$F15_DELAY_US"
	cn_rpc bdev_delay_update_latency d15 avg_write "$F15_DELAY_US"
	f15_write d 7 &
	dd_pid=$!
	# The write claims its cluster as it reaches the blobstore (free_clusters one lower), long
	# before the cluster's mapping is on disk: query once the claim is seen, not after a fixed time.
	tc=$(date +%s%N)
	while :; do
		free=$(f15_lvs lvs15d free_clusters)
		wait_ms=$((($(date +%s%N) - tc) / 1000000))
		if [[ $free0 =~ ^[0-9]+$ && $free =~ ^[0-9]+$ ]] && ((free < free0)); then
			claim=yes
			break
		fi
		if ((wait_ms >= F15_CLAIM_WAIT_MS)); then
			break
		fi
		sleep 0.1
	done
	echo "f15: free_clusters $free0 before the write, $free after ${wait_ms} ms: claim seen: $claim"
	first=SKIPPED
	if [[ $claim == yes ]]; then
		t0=$(date +%s%N)
		f15_fetch "$DNV_DIR/f15_first" -l lvs15d || f_rc=$?
		t1=$(date +%s%N)
		if kill -0 "$dd_pid" &> /dev/null; then
			running=yes
		fi
		ms=$(((t1 - t0) / 1000000))
		first=ERR
		if ((f_rc == 0)); then
			f15_parse "$DNV_DIR/f15_first"
			first=$F15_SET
		else
			sed 's/^/f15:   | /' "$DNV_DIR/f15_first/error"
		fi
		echo "f15: first RPC after ${ms} ms (rc=$f_rc), dd still running: $running; set=$first"
	fi
	wait "$dd_pid" || dd_rc=$?
	# whether the write took exactly one cluster, from bdev_lvol_get_lvstores, not from the RPC
	# under test
	free_end=$(f15_lvs lvs15d free_clusters)
	if f15_get -l lvs15d; then
		final=$F15_SET
	else
		final=ERR
	fi
	cn_rpc bdev_delay_update_latency d15 avg_write 0
	cn_rpc bdev_delay_update_latency d15 p99_write 0
	dnv_unexport
	disk=ERR
	if f15_rpc bdev_lvol_unload_lvstore -l lvs15d && [[ $(f15_json '.') == true ]]; then
		disk=$(f15_disk_set "$img")
	fi
	cn_rpc bdev_delay_delete d15 || true
	cn_rpc bdev_aio_delete d15aio || true

	f15_diff "$before" "$final"
	c=$F15_ADD
	detail="before=$before claim=$claim(free_clusters $free0->$free after ${wait_ms}ms, $free_end after the write) first=$first(after ${ms}ms, dd running: $running) final=$final dd_rc=$dd_rc on_disk=$disk new=$c"
	if [[ $final == ERR || $first == ERR ]]; then
		st=FAIL why+="an RPC failed "
	elif ((dd_rc != 0)); then
		st=INCONCLUSIVE why+="the write failed "
	elif [[ $claim != yes ]]; then
		st=INCONCLUSIVE why+="free_clusters did not drop within ${F15_CLAIM_WAIT_MS} ms of the write's start: no claim to query "
	elif [[ ! $free0 =~ ^[0-9]+$ || ! $free_end =~ ^[0-9]+$ ]] || ((free0 - free_end != 1)); then
		st=INCONCLUSIVE why+="the write did not take exactly one cluster (free_clusters $free0 before it, $free_end after it) "
	else
		# the write took one cluster: the RPC's final answer and the on-disk mask must add it
		if ((F15_NADD != 1 || F15_NDEL != 0)); then
			st=FAIL why+="the final answer is not the set before plus one cluster (+$F15_ADD/-$F15_DEL) "
		fi
		if [[ $disk != "$final" ]]; then
			st=FAIL why+="on-disk mask differs "
		fi
		if [[ $running != yes ]]; then
			if [[ $st == PASS ]]; then
				st=INCONCLUSIVE why+="the write had completed before the first RPC answered "
			fi
		else
			if [[ $first != "$final" ]]; then
				st=FAIL why+="the cluster claimed in flight is missing from the first answer "
			fi
			if ((ms >= 3000)); then
				st=FAIL why+="the first RPC took ${ms} ms (it must not wait for the allocation) "
			fi
		fi
	fi
	dnv_result in_flight "$st" "${why}$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case free_paths

f15_free_paths() {
	local why="" a_rest="" j dc_rc=0 x before_k cnt_bad="" step

	if ((F15_BASIC_OK != 1)) || ! dnv_lvs_exists "$F15_LVS"; then
		dnv_result free_paths INCONCLUSIVE "basic did not pass, or $F15_LVS is not loaded"
		return 0
	fi
	for j in 0 1 2 511 512; do
		a_rest+="${F15_PHYS[a.$j]},"
	done
	a_rest=${a_rest%,}
	if ! f15_get -l "$F15_LVS"; then
		dnv_result free_paths FAIL "the RPC failed"
		return 0
	fi
	F15_PREV=$F15_SET

	# 1. delete b: its one cluster leaves
	cn_rpc bdev_lvol_delete "$F15_LVS/b"
	f15_step "delete b" || why+="rpc-failed "
	if [[ $F15_DEL != "${F15_PHYS[b.0]}" || $F15_ADD != - ]]; then
		why+="delete-b:+$F15_ADD/-$F15_DEL(want:-${F15_PHYS[b.0]}) "
	fi
	f15_fp_check delete_b

	# 2. discard a's cluster 10 through the host: freed
	dnv_export "$F15_LVS/a"
	if dnv_host_connect; then
		blkdiscard -o $((10 * F15_CS)) -l "$F15_CS" "$DNV_DEV" || dc_rc=$?
	else
		dc_rc=connect
	fi
	dnv_unexport
	f15_step "discard a.10" || why+="rpc-failed "
	if [[ $dc_rc != 0 ]]; then
		dnv_result free_paths INCONCLUSIVE "blkdiscard of a's cluster 10 failed ($dc_rc); ${why}"
		return 0
	fi
	if [[ $F15_DEL != "${F15_PHYS[a.10]}" || $F15_ADD != - ]]; then
		why+="discard-a.10:+$F15_ADD/-$F15_DEL(want:-${F15_PHYS[a.10]}) "
	fi
	f15_fp_check discard_a10

	# 3, 4. snapshot s of a, clone k of s: nothing changes
	cn_rpc bdev_lvol_snapshot "$F15_LVS/a" s
	f15_step "snapshot s" || why+="rpc-failed "
	if [[ $F15_ADD != - || $F15_DEL != - ]]; then
		why+="snapshot:+$F15_ADD/-$F15_DEL "
	fi
	f15_fp_check snapshot
	cn_rpc bdev_lvol_clone "$F15_LVS/s" k
	f15_step "clone k" || why+="rpc-failed "
	if [[ $F15_ADD != - || $F15_DEL != - ]]; then
		why+="clone:+$F15_ADD/-$F15_DEL "
	fi
	f15_fp_check clone
	before_k=$F15_SET

	# 5. a write to k's cluster 20 (s does not hold it: a plain allocation)
	dnv_export "$F15_LVS/k"
	if ! dnv_host_connect || ! f15_write k 20; then
		dnv_unexport
		dnv_result free_paths INCONCLUSIVE "the write to k's cluster 20 failed; ${why}"
		return 0
	fi
	dnv_unexport
	f15_step "write k.20" || why+="rpc-failed "
	x=$F15_ADD
	if ((F15_NADD != 1 || F15_NDEL != 0)); then
		why+="write-k.20:+$F15_ADD/-$F15_DEL(want:one-cluster) "
	fi
	f15_fp_check write_k20

	# 6. delete k: exactly its cluster leaves
	cn_rpc bdev_lvol_delete "$F15_LVS/k"
	f15_step "delete k" || why+="rpc-failed "
	if [[ $F15_DEL != "$x" || $F15_ADD != - || $F15_SET != "$before_k" ]]; then
		why+="delete-k:+$F15_ADD/-$F15_DEL(want:-$x) "
	fi
	f15_fp_check delete_k

	why+=$cnt_bad
	step="b:-${F15_PHYS[b.0]} a.10:-${F15_PHYS[a.10]} k.20:+$x/-$x a's-other(s's):$a_rest"
	if [[ -z $why ]]; then
		dnv_result free_paths PASS "$step; every count = K + total_data_clusters - free_clusters"
	else
		dnv_result free_paths FAIL "$why; $step"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case dirty_load

f15_dirty_load() {
	local before after n0 n1 ld_rc=0

	if ! dnv_lvs_exists "$F15_LVS" || ! f15_get -l "$F15_LVS"; then
		dnv_result dirty_load INCONCLUSIVE "$F15_LVS is not loaded, or the RPC failed before the kill"
		return 0
	fi
	before=$F15_SET
	dnv_kill_cn
	dnv_start_cn
	dnv_cn_aio "$F15_BASE" - "$F15_IMG"
	n0=$(f15_nrec)
	f15_rpc bdev_lvol_load_lvstore "$F15_BASE" || ld_rc=$?
	n1=$(f15_nrec)
	if ((ld_rc != 0)); then
		dnv_result dirty_load INCONCLUSIVE "bdev_lvol_load_lvstore after kill -9 failed (code $(f15_code))"
		return 0
	fi
	if ((n1 <= n0)); then
		dnv_result dirty_load INCONCLUSIVE "the load after kill -9 ran no recovery (the store was clean)"
		return 0
	fi
	if f15_get -l "$F15_LVS"; then
		after=$F15_SET
	else
		after=ERR
	fi
	if [[ $after == "$before" ]]; then
		dnv_result dirty_load PASS "recovery ran; set before the kill = after the dirty load = $(f15_short "$before")"
	else
		dnv_result dirty_load FAIL "before the kill $(f15_short "$before"); after the dirty load $(f15_short "$after")"
	fi
	return 0
}

# ---------------------------------------------------------------------------
# case many_ranges

f15_many_ranges() {
	local img=$DNV_DIR/m15.img r0 r1 k tdc free0 free1 free2 fio_rc=0 dfail=0 j t0 t1 ms f_rc=0
	local st=PASS why="" detail fio_out=$DNV_DIR/f15_fio.out pdir=$DNV_DIR/f15_many_paged p_rc=0
	local npages=-1 nr=-1 lens="" same=no pchk=unchecked dchk=unchecked

	dnv_cn_aio m15 4G "$img"
	if ! f15_rpc bdev_lvol_create_lvstore m15 lvs15m -c "$F15_CS" --clear-method none; then
		dnv_result many_ranges INCONCLUSIVE "bdev_lvol_create_lvstore lvs15m failed (code $(f15_code))"
		return 0
	fi
	cn_rpc bdev_lvol_create -l lvs15m -t m 2048
	if ! f15_get -l lvs15m; then
		dnv_result many_ranges FAIL "the RPC failed on the fresh store"
		return 0
	fi
	r0=$F15_RUNS
	tdc=$(f15_lvs lvs15m total_data_clusters)
	free0=$(f15_lvs lvs15m free_clusters)

	dnv_export lvs15m/m
	if ! dnv_host_connect; then
		dnv_unexport
		dnv_result many_ranges INCONCLUSIVE "host connect to lvs15m/m failed"
		return 0
	fi
	# 4 KiB at the start of each of m's 2048 clusters, one at a time and in order
	fio --name=f15mr --filename="$DNV_DEV" --rw=write:1044480 --bs=4k --size=2G --number_ios=2048 \
		--iodepth=1 --ioengine=libaio --direct=1 > "$fio_out" 2>&1 || fio_rc=$?
	echo "f15: fio exit $fio_rc:"
	tail -n 12 "$fio_out" | sed 's/^/f15:   fio | /'
	free1=$(f15_lvs lvs15m free_clusters)
	# free m's even clusters: one hole after each odd one
	xtrace_disable
	for ((j = 0; j < 2048; j += 2)); do
		blkdiscard -o $((j * F15_CS)) -l "$F15_CS" "$DNV_DEV" 2>> "$DNV_DIR/f15_discard.err" || dfail=$((dfail + 1))
	done
	xtrace_restore
	dnv_unexport
	free2=$(f15_lvs lvs15m free_clusters)
	echo "f15: free_clusters: $free0 fresh, $free1 after the writes, $free2 after the discards ($dfail failed)"

	t0=$(date +%s%N)
	f15_fetch "$DNV_DIR/f15_many" -l lvs15m || f_rc=$?
	t1=$(date +%s%N)
	ms=$(((t1 - t0) / 1000000))
	if ((f_rc != 0)); then
		sed 's/^/f15:   | /' "$DNV_DIR/f15_many/error"
		dnv_result many_ranges FAIL "the RPC failed after the discards (or a page did not parse)"
		return 0
	fi
	# the same set in pages of 100 ranges (the store is idle: every page sees the same set)
	f15_fetch "$pdir" -l lvs15m --max-ranges 100 || p_rc=$?
	if ((p_rc == 0)); then
		npages=$(find "$pdir" -name 'page.*.json' | wc -l)
		lens=$(jq '.ranges | length' "$pdir"/page.*.json 2> /dev/null | paste -sd ' ')
		if jq -c '.ranges[]' "$DNV_DIR"/f15_many/page.*.json > "$DNV_DIR/f15_many.ranges" 2> /dev/null &&
			jq -c '.ranges[]' "$pdir"/page.*.json > "$pdir.ranges" 2> /dev/null &&
			cmp -s "$DNV_DIR/f15_many.ranges" "$pdir.ranges"; then
			same=yes
		fi
		nr=$(wc -l < "$DNV_DIR/f15_many.ranges" 2> /dev/null) || nr=-1
		# every page but the last holds 100 ranges and goes on at the end of its last range (a
		# range never spans two pages); the last ends at num_clusters with more false
		pchk=$(f15_py pages 100 "$pdir"/page.*.json 2>&1) || pchk="pages-failed:$pchk"
	else
		sed 's/^/f15:   | /' "$pdir/error"
	fi
	# the same rules on the first answer, at the default max_ranges (its count is not checked)
	dchk=$(f15_py pages - "$DNV_DIR"/f15_many/page.*.json 2>&1) || dchk="pages-failed:$dchk"
	echo "f15: with --max-ranges 100: rc=$p_rc, $npages page(s) of $lens range(s); the same ranges as the first answer: $same; paging: $pchk; the first answer's paging: $dchk"

	f15_parse "$DNV_DIR/f15_many"
	r1=$F15_RUNS
	k=$((F15_NC - tdc))
	echo "f15: $r1 runs after (before m: $r0), $F15_PAGES page(s), $F15_CNT clusters, in ${ms} ms"

	detail="runs:$r0->$r1 count=$F15_CNT pages=$F15_PAGES answer=${ms}ms free:$free0->$free1->$free2 paged-by-100:$npages-pages"
	if ((fio_rc != 0 || dfail != 0)); then
		st=INCONCLUSIVE why+="fio rc=$fio_rc, $dfail discard(s) failed "
	elif [[ ! $free0 =~ ^[0-9]+$ || ! $free1 =~ ^[0-9]+$ || ! $free2 =~ ^[0-9]+$ ]] ||
		((free0 - free1 != 2048 || free2 - free1 != 1024)); then
		st=INCONCLUSIVE why+="the writes or the discards did not allocate 2048 / free 1024 clusters "
	else
		if ((r1 - r0 < 1024)); then
			st=FAIL why+="only $((r1 - r0)) more ranges (want >= 1024) "
		fi
		if ! f15_count_ok lvs15m "$k"; then
			st=FAIL why+="count=$F15_CNT(want:$F15_CNT_WANT) "
		fi
		if [[ $F15_UC != absent && $F15_UC != "$F15_CNT" ]]; then
			st=FAIL why+="used_clusters=$F15_UC "
		fi
		if [[ $F15_VALID != 1 ]]; then
			st=FAIL why+="ranges-invalid:$F15_WHY "
		fi
		if ((ms >= 5000)); then
			st=FAIL why+="answer took ${ms} ms "
		fi
		if [[ $dchk != ok ]]; then
			st=FAIL why+="the first answer's paging: $dchk "
		fi
		if ((p_rc != 0)); then
			st=FAIL why+="the RPC with --max-ranges 100 failed (or a page did not parse) "
		elif ((npages < 2)) || [[ $same != yes || $pchk != ok ]]; then
			st=FAIL why+="with --max-ranges 100: $npages page(s) of ${lens:-?} range(s) for $nr ranges (want more than one page), same ranges: $same, paging: $pchk "
		fi
	fi
	dnv_result many_ranges "$st" "${why}$detail"
	return 0
}

# ---------------------------------------------------------------------------
# case refusals

f15_refusals() {
	local rc1=0 c1 rc2=0 c2 rc3=0 c3 still=no st=PASS

	f15_rpc bdev_lvol_get_lvstore_used_clusters -l no_such_lvs || rc1=$?
	c1=$(f15_code)
	f15_rpc bdev_lvol_get_lvstore_used_clusters -u "$(cat /proc/sys/kernel/random/uuid)" || rc2=$?
	c2=$(f15_code)
	f15_rpc bdev_lvol_get_lvstore_used_clusters || rc3=$?
	c3=$(f15_code)
	if dnv_lvs_exists "$F15_LVS"; then
		still=yes
	fi
	if ((rc1 == 0 || rc2 == 0 || rc3 == 0)) || [[ $c1 != -19 || $c2 != -19 ]] ||
		[[ $c3 != -22 && $c3 != -32602 ]] || [[ $still != yes ]]; then
		st=FAIL
	fi
	dnv_result refusals "$st" "missing name: rc=$rc1 code=$c1 (want -19); unknown uuid: rc=$rc2 code=$c2 (want -19); no parameter: rc=$rc3 code=$c3 (want -22 or -32602); $F15_LVS still listed: $still"
	return 0
}

# ---------------------------------------------------------------------------

# f15_stock WHERE: every case FAIL, the RPC missing from WHERE (rpc.py, or the running target)
f15_stock() {
	local c
	for c in basic in_flight free_paths dirty_load many_ranges refusals; do
		dnv_result "$c" FAIL "bdev_lvol_get_lvstore_used_clusters not available in $1 (stock build, or the fork before this RPC)"
	done
}

# The CLI first (no process needed), then the methods of the CN.
if "$rpc_py" bdev_lvol_get_lvstore_used_clusters --help &> /dev/null; then
	dnv_start_cn
	if dnv_have_method bdev_lvol_get_lvstore_used_clusters; then
		run_test "dnv_f15_basic" f15_basic
		run_test "dnv_f15_in_flight" f15_in_flight
		run_test "dnv_f15_free_paths" f15_free_paths
		run_test "dnv_f15_dirty_load" f15_dirty_load
		run_test "dnv_f15_many_ranges" f15_many_ranges
		run_test "dnv_f15_refusals" f15_refusals
	else
		f15_stock "the running CN"
	fi
else
	f15_stock "rpc.py"
fi
dnv_finish

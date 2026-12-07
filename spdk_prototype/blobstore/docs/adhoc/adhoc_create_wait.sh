#!/usr/bin/env bash
# Carried 2026-12-06 (historical, not ported): paths rewritten mechanically, nothing else changed; labels and old names: the note atop blobstore/docs/blobstore_prototype_result.md.
# Ad hoc VM check (not committed): with auto examine ON, a bdev_lvol_create_lvstore pipelined right
# behind the base's create (rpc.py --batch-mode) must behave as stock:
#  (a) blank malloc base: the create succeeds (707d89abe answered -16), log says it waited for the load;
#  (b) base holding a store (delay bdev over m1, slow reads): the create waits for examine's load,
#      then fails with "Operation not permitted"; the loaded store stays listed and its lvol intact.
testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"
dnv_init adhoc_create_wait

case_a() {
	local out rc=0 lvs waited
	out=$(printf 'bdev_malloc_create -b m0 64 512\nbdev_lvol_create_lvstore m0 lvs0\n' | "$rpc_py" -s "$CN_SOCK" --batch-mode 2>&1) || rc=$?
	lvs=$(cn_rpc bdev_lvol_get_lvstores 2> /dev/null | jq -r '.[] | select(.base_bdev=="m0") | .name') || lvs=ERR
	waited=0; if dnv_cn_log_has "lvs0 waits for it"; then waited=1; fi
	if [[ $rc == 0 && $lvs == lvs0 ]]; then
		dnv_result case_a PASS "rc=$rc listed=$lvs waited_log=$waited out=$(echo $out | tr '\n' ' ' | cut -c1-200)"
	else
		dnv_result case_a FAIL "rc=$rc listed=[$lvs] waited_log=$waited out=$(echo $out | tr '\n' ' ' | cut -c1-300)"
	fi
}

case_b() {
	local out rc=0 lvsA_base lvol waited perm
	cn_rpc bdev_malloc_create -b m1 64 512
	cn_rpc bdev_lvol_create_lvstore m1 lvsA
	cn_rpc bdev_lvol_create -l lvsA a 4
	cn_rpc bdev_lvol_unload_lvstore -l lvsA
	out=$(printf 'bdev_delay_create -b m1 -d d1 -r 200000 -t 200000 -w 200000 -n 200000\nbdev_lvol_create_lvstore d1 lvsB\n' | "$rpc_py" -s "$CN_SOCK" --batch-mode 2>&1) || rc=$?
	sleep 1
	cn_rpc bdev_wait_for_examine || true
	lvsA_base=$(cn_rpc bdev_lvol_get_lvstores 2> /dev/null | jq -r '.[] | select(.name=="lvsA") | .base_bdev') || lvsA_base=ERR
	lvol=$(cn_rpc bdev_get_bdevs -b lvsA/a 2> /dev/null | jq -r '.[0].aliases[0] // .[0].name') || lvol=
	waited=0; if dnv_cn_log_has "lvsB waits for it"; then waited=1; fi
	perm=0; if grep -qi "Operation not permitted" <<< "$out"; then perm=1; fi
	if [[ $perm == 1 && $lvsA_base == d1 && -n $lvol && $lvol != null ]]; then
		dnv_result case_b PASS "rc=$rc perm=$perm lvsA_on=$lvsA_base lvol=$lvol waited_log=$waited"
	else
		dnv_result case_b FAIL "rc=$rc perm=$perm lvsA_on=[$lvsA_base] lvol=[$lvol] waited_log=$waited out=$(echo $out | tr '\n' ' ' | cut -c1-300)"
	fi
}

# (c) a create sent while the load opens lvols (store listed, base claimed) fails at once as stock (code -1),
# without waiting. Timing-dependent: INCONCLUSIVE if the opens finish before the create is sent.
case_c() {
	local out rc=0 i nl=0 listed=0 waited code t0 t1 n_after
	cn_rpc bdev_malloc_create -b m2 64 512
	cn_rpc bdev_lvol_create_lvstore m2 lvsC
	for i in 1 2 3 4 5 6 7 8; do cn_rpc bdev_lvol_create -l lvsC -t "c$i" 4 > /dev/null; done
	cn_rpc bdev_lvol_unload_lvstore -l lvsC
	cn_rpc bdev_delay_create -b m2 -d d2 -r 1000000 -t 1000000 -w 1000000 -n 1000000
	for i in $(seq 1 600); do
		if cn_rpc bdev_lvol_get_lvstores -l lvsC &> /dev/null; then listed=1; break; fi
		sleep 0.05
	done
	nl=$(cn_rpc bdev_get_bdevs 2> /dev/null | jq '[.[] | select(.aliases[0] // "" | startswith("lvsC/"))] | length') || nl=ERR
	t0=$(date +%s.%N)
	out=$(cn_rpc bdev_lvol_create_lvstore d2 lvsD 2>&1) || rc=$?
	t1=$(date +%s.%N)
	code=$(grep -oE '"code": -?[0-9]+' <<< "$out" | head -n 1 | awk '{ print $2 }') || code=
	waited=0; if dnv_cn_log_has "lvsD waits for it"; then waited=1; fi
	sleep 12
	n_after=$(cn_rpc bdev_get_bdevs 2> /dev/null | jq '[.[] | select(.aliases[0] // "" | startswith("lvsC/"))] | length') || n_after=ERR
	local detail="listed=$listed lvols_at_send=$nl rc=$rc code=$code waited_log=$waited answer_s=$(awk -v a="$t0" -v b="$t1" 'BEGIN { printf "%.3f", b - a }') lvols_after=$n_after"
	if [[ $listed != 1 || $nl == ERR || $nl -ge 8 ]]; then
		dnv_result case_c INCONCLUSIVE "$detail (opens not caught in flight)"
	elif [[ $rc != 0 && $code == -1 && $waited == 0 && $n_after == 8 ]]; then
		dnv_result case_c PASS "$detail"
	else
		dnv_result case_c FAIL "$detail out=$(echo $out | tr '\n' ' ' | cut -c1-300)"
	fi
}

DNV_CN_AUTO_EXAMINE=1 dnv_start_cn
case_a
case_b
case_c
dnv_finish

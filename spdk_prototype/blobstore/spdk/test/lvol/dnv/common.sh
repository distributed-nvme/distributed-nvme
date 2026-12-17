#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# Shared helpers for the dnv functional tests in test/lvol/dnv/.
#
# Topology (one VM): a CN process holds the lvol store under test and exports lvols over
# NVMe/TCP to the kernel initiator; up to three DN processes each export one base namespace
# over NVMe/TCP loopback. Every process starts with --wait-for-rpc and auto-examine off.
#
# A test script does:
#   testdir=$(readlink -f "$(dirname "$0")")
#   rootdir=$(readlink -f "$testdir/../../..")
#   source "$rootdir/test/common/autotest_common.sh"
#   source "$testdir/common.sh"
#   dnv_init <test-name>
#   ... cases, each ending in dnv_result <case> PASS|FAIL|INCONCLUSIVE "detail" ...
#   dnv_finish
#
# Run as root from the tree root, e.g. sudo -E ./test/lvol/dnv/smoke.sh

rpc_py="$rootdir/scripts/rpc.py"
SPDK_TGT="$rootdir/build/bin/spdk_tgt"

DNV_WORK=${DNV_WORK:-/var/lib/dnvtest}
DNV_LOGROOT=${DNV_LOGROOT:-$DNV_WORK/logs}

CN_SOCK=/var/tmp/cn.sock
CN_MASK=${CN_MASK:-0xF}
CN_MEM=${CN_MEM:-2048}
CN_NQN=nqn.2016-06.io.spdk:cn
CN_PORT=4420
DN_MEM=${DN_MEM:-1024}

DNV_FAILS=0
DNV_FINISHED=0
DNV_CN_PID=
DNV_CN_LOG=
DNV_CN_STARTS=0
declare -ga DNV_DN_PID=()

# ---------------------------------------------------------------------------
# setup / teardown / results

dnv_init() {
	DNV_TEST=${1:?test name}
	DNV_DIR=$DNV_WORK/$DNV_TEST
	DNV_LOGDIR=$DNV_LOGROOT/$DNV_TEST
	rm -rf "$DNV_DIR"
	mkdir -p "$DNV_DIR" "$DNV_LOGDIR"
	trap 'dnv_exit_trap' EXIT
	modprobe nvme-tcp 2> /dev/null || true
	echo "dnv: test $DNV_TEST, work dir $DNV_DIR, logs $DNV_LOGDIR, tree $(cat "$rootdir/DNV_SOURCE" 2> /dev/null || echo '?')"
}

# dnv_result <case> PASS|FAIL|INCONCLUSIVE "detail"
dnv_result() {
	local name=$1 status=$2
	shift 2
	echo "DNV-RESULT $DNV_TEST.$name $status $*"
	echo "DNV-RESULT $DNV_TEST.$name $status $*" >> "$DNV_LOGDIR/results.txt"
	if [[ $status != PASS ]]; then
		DNV_FAILS=$((DNV_FAILS + 1))
	fi
	return 0
}

dnv_finish() {
	DNV_FINISHED=1
	dnv_cleanup
	trap - EXIT
	echo "dnv: $DNV_TEST done, $DNV_FAILS case(s) not passing"
	if ((DNV_FAILS == 0)); then
		exit 0
	fi
	exit 1
}

dnv_exit_trap() {
	local rc=$?
	trap - ERR
	if ((DNV_FINISHED == 0)); then
		echo "DNV-RESULT $DNV_TEST.script FAIL aborted (exit $rc) before dnv_finish; see the backtrace above"
		DNV_FINISHED=1
		dnv_cleanup || true
		exit 1
	fi
}

# Kill every process this test started, disconnect the host, delete the work dir.
# Set DNV_KEEP=1 to keep the images (debugging).
dnv_cleanup() {
	set +e
	dnv_host_disconnect &> /dev/null || true
	if [[ -n $DNV_CN_PID ]]; then
		kill -9 "$DNV_CN_PID" &> /dev/null || true
		wait "$DNV_CN_PID" &> /dev/null || true
		DNV_CN_PID=
	fi
	local n
	for n in "${!DNV_DN_PID[@]}"; do
		kill -9 "${DNV_DN_PID[$n]}" &> /dev/null || true
		wait "${DNV_DN_PID[$n]}" &> /dev/null || true
	done
	DNV_DN_PID=()
	rm -f "$CN_SOCK" /var/tmp/dn[123].sock
	if [[ ${DNV_KEEP:-0} != 1 && -n ${DNV_DIR:-} ]]; then
		rm -rf "$DNV_DIR"
	fi
	set -e
	return 0
}

# ---------------------------------------------------------------------------
# RPC wrappers: every call names its target process

cn_rpc() { "$rpc_py" -s "$CN_SOCK" "$@"; }
dn_rpc() {
	local n=$1
	shift
	"$rpc_py" -s "/var/tmp/dn$n.sock" "$@"
}
dn1_rpc() { dn_rpc 1 "$@"; }
dn2_rpc() { dn_rpc 2 "$@"; }
dn3_rpc() { dn_rpc 3 "$@"; }

# cn_rpc_t <seconds> <method> ...: an RPC that may hang on stock code.
# rpc.py's own timeout fires first and the outer timeout is a backstop.
cn_rpc_t() {
	local t=$1
	shift
	timeout $((t + 30)) "$rpc_py" -s "$CN_SOCK" -t "$t" "$@"
}

# true if the CN (default) or the given socket lists the method
dnv_have_method() {
	local sock=${2:-$CN_SOCK} out
	out=$("$rpc_py" -s "$sock" rpc_get_methods) || return 1
	jq -e --arg m "$1" 'index($m) != null' <<< "$out" > /dev/null
}

# true if rpc.py METHOD --help offers --PARAM (works without a running process)
dnv_have_param() {
	"$rpc_py" "$1" --help 2>&1 | grep -q -- "--$2\b"
}

# ---------------------------------------------------------------------------
# processes

# dnv_start_dn N [aio:<size>|aiofile:<path>|malloc:<MB>]
# Starts DN N (core 3+N, socket /var/tmp/dnN.sock), creates its base bdev dnN_base and exports it
# as namespace 1 of nqn.2016-06.io.spdk:dnN on 127.0.0.1:(4420+N).
dnv_start_dn() {
	local n=$1 spec=${2:-aio:1G}
	local sock=/var/tmp/dn$n.sock mask log nqn=nqn.2016-06.io.spdk:dn$n img
	mask=$(printf '0x%x' $((0x10 << (n - 1))))
	log=$DNV_LOGDIR/dn$n.log
	"$SPDK_TGT" -m "$mask" -r "$sock" -s "$DN_MEM" --no-pci --wait-for-rpc &>> "$log" &
	DNV_DN_PID[n]=$!
	waitforlisten "${DNV_DN_PID[n]}" "$sock"
	dn_rpc "$n" bdev_set_options --no-auto-examine
	dn_rpc "$n" framework_start_init
	dn_rpc "$n" framework_wait_init
	case $spec in
		aio:*)
			img=$DNV_DIR/dn$n-base.img
			rm -f "$img"
			truncate -s "${spec#aio:}" "$img"
			dn_rpc "$n" bdev_aio_create "$img" "dn${n}_base" 4096 --fallocate
			;;
		aiofile:*)
			dn_rpc "$n" bdev_aio_create "${spec#aiofile:}" "dn${n}_base" 4096 --fallocate
			;;
		malloc:*)
			dn_rpc "$n" bdev_malloc_create -b "dn${n}_base" "${spec#malloc:}" 4096
			;;
		*)
			echo "dnv_start_dn: bad base spec $spec" >&2
			return 1
			;;
	esac
	dn_rpc "$n" nvmf_create_transport -t TCP
	dn_rpc "$n" nvmf_create_subsystem "$nqn" -a -s "DNVDN000000000$n"
	dn_rpc "$n" nvmf_subsystem_add_ns "$nqn" "dn${n}_base"
	dn_rpc "$n" nvmf_subsystem_add_listener "$nqn" -t tcp -a 127.0.0.1 -s $((4420 + n)) -f ipv4
}

dnv_dn_img() { echo "$DNV_DIR/dn$1-base.img"; }

# dnv_start_cn [extra spdk_tgt args]
# Starts the CN with --wait-for-rpc; turns auto-examine off unless DNV_CN_AUTO_EXAMINE=1; applies
# DNV_LVOL_OPTS through bdev_lvol_set_options if that method exists; then starts the framework.
dnv_start_cn() {
	DNV_CN_STARTS=$((DNV_CN_STARTS + 1))
	DNV_CN_LOG=$DNV_LOGDIR/cn.$DNV_CN_STARTS.log
	"$SPDK_TGT" -m "$CN_MASK" -r "$CN_SOCK" -s "$CN_MEM" --no-pci --wait-for-rpc "$@" &> "$DNV_CN_LOG" &
	DNV_CN_PID=$!
	waitforlisten "$DNV_CN_PID" "$CN_SOCK"
	if [[ ${DNV_CN_AUTO_EXAMINE:-0} != 1 ]]; then
		cn_rpc bdev_set_options --no-auto-examine
	fi
	if [[ -n ${DNV_LVOL_OPTS:-} ]]; then
		if dnv_have_method bdev_lvol_set_options; then
			# shellcheck disable=SC2086
			cn_rpc bdev_lvol_set_options $DNV_LVOL_OPTS
		else
			echo "dnv: bdev_lvol_set_options not available; DNV_LVOL_OPTS='$DNV_LVOL_OPTS' ignored (stock build)"
		fi
	fi
	cn_rpc framework_start_init
	cn_rpc framework_wait_init
	echo "dnv: CN started (pid $DNV_CN_PID, log $DNV_CN_LOG)"
}

# dnv_start_cn_config FILE: start the CN from a JSON config (no --wait-for-rpc)
dnv_start_cn_config() {
	DNV_CN_STARTS=$((DNV_CN_STARTS + 1))
	DNV_CN_LOG=$DNV_LOGDIR/cn.$DNV_CN_STARTS.log
	"$SPDK_TGT" -m "$CN_MASK" -r "$CN_SOCK" -s "$CN_MEM" --no-pci -c "$1" &> "$DNV_CN_LOG" &
	DNV_CN_PID=$!
	waitforlisten "$DNV_CN_PID" "$CN_SOCK"
	cn_rpc framework_wait_init
	echo "dnv: CN started from config $1 (pid $DNV_CN_PID, log $DNV_CN_LOG)"
}

# kill -9 the CN and wait for it; the host controller fails over its IO after ~1 s
dnv_kill_cn() {
	if [[ -n $DNV_CN_PID ]]; then
		kill -9 "$DNV_CN_PID" || true
		wait "$DNV_CN_PID" &> /dev/null || true
		DNV_CN_PID=
	fi
	rm -f "$CN_SOCK"
}

# graceful stop: SIGTERM, the app unloads every store cleanly
dnv_stop_cn() {
	if [[ -n $DNV_CN_PID ]]; then
		dnv_host_disconnect
		cn_rpc spdk_kill_instance SIGTERM || kill -TERM "$DNV_CN_PID" || true
		local i
		for ((i = 0; i < 300; i++)); do
			kill -0 "$DNV_CN_PID" &> /dev/null || break
			sleep 0.1
		done
		if kill -0 "$DNV_CN_PID" &> /dev/null; then
			echo "dnv: CN did not stop in 30 s; killing it" >&2
			kill -9 "$DNV_CN_PID" || true
		fi
		wait "$DNV_CN_PID" &> /dev/null || true
		DNV_CN_PID=
	fi
	rm -f "$CN_SOCK"
}

dnv_cn_alive() { [[ -n $DNV_CN_PID ]] && kill -0 "$DNV_CN_PID" &> /dev/null; }

# grep the current CN log
dnv_cn_log_has() { grep -q -- "$1" "$DNV_CN_LOG"; }

# ---------------------------------------------------------------------------
# bdevs and stores on the CN

# dnv_cn_attach N: attach DN N's namespace to the CN as bdev DN<N>n1
dnv_cn_attach() {
	local n=$1
	cn_rpc bdev_nvme_attach_controller -b "DN$n" -t tcp -a 127.0.0.1 -s $((4420 + n)) -f ipv4 \
		-n "nqn.2016-06.io.spdk:dn$n"
}

# dnv_cn_aio NAME SIZE [FILE]: an aio bdev in the CN process (sparse file, --fallocate)
# SIZE "-" keeps an existing file.
dnv_cn_aio() {
	local name=$1 size=$2 file=${3:-$DNV_DIR/$1.img}
	if [[ $size != - ]]; then
		rm -f "$file"
		truncate -s "$size" "$file"
	fi
	cn_rpc bdev_aio_create "$file" "$name" 4096 --fallocate
}

# dnv_examine BDEV: stock-style load (examine is async and reports nothing; wait for it)
dnv_examine() {
	cn_rpc bdev_examine -b "$1"
	cn_rpc bdev_wait_for_examine
}

# dnv_lvs_field LVS FIELD: one field of bdev_lvol_get_lvstores -l LVS.
# Fails (non-zero, no output) if the RPC fails, the store is missing or the field is null.
# (autotest_common.sh does not set pipefail, so the RPC output is captured first.)
dnv_lvs_field() {
	local out
	out=$(cn_rpc bdev_lvol_get_lvstores -l "$1") || return 1
	jq -er ".[0].$2" <<< "$out"
}

# true if the CN lists a store with this name
dnv_lvs_exists() {
	local out
	out=$(cn_rpc bdev_lvol_get_lvstores) || return 1
	jq -e --arg n "$1" 'map(select(.name == $n)) | length == 1' <<< "$out" > /dev/null
}

# number of stores the CN lists; fails if the RPC fails
dnv_lvs_count() {
	local out
	out=$(cn_rpc bdev_lvol_get_lvstores) || return 1
	jq -e length <<< "$out"
}

# ---------------------------------------------------------------------------
# export to the kernel host

# dnv_export BDEV: (re)create the CN subsystem with BDEV as namespace 1
dnv_export() {
	local bdev=$1
	if ! cn_rpc nvmf_get_transports | jq -e 'map(select(.trtype == "TCP")) | length > 0' > /dev/null; then
		cn_rpc nvmf_create_transport -t TCP
	fi
	if cn_rpc nvmf_get_subsystems | jq -e --arg q "$CN_NQN" 'map(select(.nqn == $q)) | length > 0' > /dev/null; then
		cn_rpc nvmf_delete_subsystem "$CN_NQN"
	fi
	cn_rpc nvmf_create_subsystem "$CN_NQN" -a -s DNV00000000000001
	cn_rpc nvmf_subsystem_add_ns "$CN_NQN" "$bdev"
	cn_rpc nvmf_subsystem_add_listener "$CN_NQN" -t tcp -a 127.0.0.1 -s $CN_PORT -f ipv4
}

# remove the CN subsystem (host must be disconnected first; dnv_unexport does it)
dnv_unexport() {
	dnv_host_disconnect
	if cn_rpc nvmf_get_subsystems | jq -e --arg q "$CN_NQN" 'map(select(.nqn == $q)) | length > 0' > /dev/null; then
		cn_rpc nvmf_delete_subsystem "$CN_NQN"
	fi
}

# dnv_host_dev [NQN]: print /dev/nvmeXnY of the connected subsystem's first namespace
dnv_host_dev() {
	local nqn=${1:-$CN_NQN} s d
	for s in /sys/class/nvme-subsystem/nvme-subsys* /sys/class/nvme/nvme*; do
		[[ -r $s/subsysnqn ]] && grep -qx "$nqn" "$s/subsysnqn" || continue
		for d in "$s"/nvme*n*; do
			[[ -e $d ]] || continue
			d=$(basename "$d")
			[[ -b /dev/$d ]] || continue
			echo "/dev/$d"
			return 0
		done
	done
	return 1
}

dnv_host_connect() {
	local nqn=${1:-$CN_NQN} port=${2:-$CN_PORT} i
	nvme connect -t tcp -a 127.0.0.1 -s "$port" -n "$nqn" --ctrl-loss-tmo=1 --reconnect-delay=1
	for ((i = 0; i < 100; i++)); do
		if DNV_DEV=$(dnv_host_dev "$nqn"); then
			echo "dnv: host connected, device $DNV_DEV"
			return 0
		fi
		sleep 0.1
	done
	echo "dnv: no block device for $nqn after connect" >&2
	return 1
}

dnv_host_disconnect() {
	local nqn=${1:-$CN_NQN}
	nvme disconnect -n "$nqn" &> /dev/null || true
	DNV_DEV=
}

# ---------------------------------------------------------------------------
# host IO (one 4 KiB command per dd)

# dnv_mkpat NAME: a random 4 KiB pattern file; prints its path
dnv_mkpat() {
	local f=$DNV_DIR/pat_$1
	head -c 4096 /dev/urandom > "$f"
	echo "$f"
}

# dnv_write PATFILE BYTE_OFFSET [DEV]: one 4 KiB direct write; returns dd's status
dnv_write() {
	local pat=$1 off=$2 dev=${3:-$DNV_DEV}
	dd if="$pat" of="$dev" bs=4096 count=1 seek=$((off / 4096)) oflag=direct conv=notrunc status=none
}

# dnv_read BYTE_OFFSET OUTFILE [LEN_BYTES] [DEV]: direct read of LEN (default 4096) bytes
dnv_read() {
	local off=$1 out=$2 len=${3:-4096} dev=${4:-$DNV_DEV}
	dd if="$dev" of="$out" bs=4096 count=$((len / 4096)) skip=$((off / 4096)) iflag=direct status=none
}

# dnv_check PATFILE BYTE_OFFSET [DEV]: true if the 4 KiB at OFFSET equals PATFILE
dnv_check() {
	local pat=$1 off=$2 dev=${3:-$DNV_DEV} got=$DNV_DIR/check.$$
	dnv_read "$off" "$got" 4096 "$dev" || return 1
	cmp -s "$pat" "$got"
	local rc=$?
	rm -f "$got"
	return $rc
}

# dnv_is_zero FILE: true if FILE holds only zero bytes
dnv_is_zero() { cmp -s -n "$(stat -c %s "$1")" "$1" /dev/zero; }

# ---------------------------------------------------------------------------
# on-disk inspection (store must be unloaded or its process killed first)

bsinspect() { python3 "$testdir/bsinspect.py" "$@"; }

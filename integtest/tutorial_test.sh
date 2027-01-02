#!/usr/bin/env bash
#
# tutorial_test.sh — the tutorial suite (tutorial_integtest.md) on the lane,
# the one test machine SPDK runs on: it builds the release archive, or takes
# one, unpacks it in the run folder on the lane, and runs the shell blocks of
# a tutorial there in the order the tutorial gives them, each checked by the
# HTML comment marker beside it; then it puts the lane back as it found it.
#
#   bash integtest/tutorial_test.sh [--lane] [--part all-in-one|csi]
#        [--archive FILE] [--dnv-tgt FILE] [--cleanup-only] <lane>
#
# <lane> is the lane's ssh destination, a host alone or user@host. The suite
# runs in lane mode alone; --lane, which the runner passes, is accepted and
# changes nothing. --part all-in-one (the default) runs
# doc/human/tutorial_all_in_one.md whole. --part csi runs
# doc/human/tutorial_csi.md (its own blocks install a single-node k3s on the
# lane and uninstall it at its end; the k3s binary and the sidecar images
# that the csi suite's cache holds are put in place first, so that neither is
# downloaded) after the prelude it asks for (the
# all-in-one tutorial from its start through "Cluster and nodes", with the CSI
# tutorial's gateway start in place of the all-in-one's) (tutorial_integtest.md,
# Topology). --archive takes a release archive instead of building one.
# Without it the suite builds one before it takes the lane, since the release
# target refuses a git worktree and needs a product dnv_tgt: a clone of HEAD
# (git clone --no-local) in TUTORIAL_CLONE_DIR, by default the folder
# tutorial-clone beside this tree, where `make release VERSION=v0.0.0-lane`
# runs with DNV_TGT the product dnv_tgt of --dnv-tgt, by default this tree's
# dataplane/build-rel/product/bin/dnv_tgt, which make dataplane-release links
# (the clone has no SPDK tree); the clone goes after the build. The archive
# holds HEAD's commit alone, without the tree's uncommitted changes, and make
# release refuses a dnv_tgt not linked from that commit with a clean tree:
# the suite links the default dnv_tgt again first when it does not carry
# HEAD's version and the tree has no change to tracked files.
# --cleanup-only puts the lane back after a run that failed or was stopped and
# runs no block.
#
# The markers (tutorial_integtest.md, The markers): an HTML comment that
# starts with "<!-- test" and ends on the line just before a block's opening
# fence binds to that block; each line inside it is one directive: wait
# SECS, timeout SECS, out TEXT, line TEXT, has TEXT, lacks TEXT, word TEXT,
# count N TEXT, same-first-word, save NAME, same NAME, skip REASON, omit
# TEXT, replaces TEXT, run. An out with no text wants an empty stdout. A
# marker that binds to no block, or a directive the suite does not know,
# fails the parse before anything runs. Before any block runs, the plan of
# the run checks every block it will run: each omit drops exactly one line,
# the CSI part's replaces takes the place of exactly one line of its prelude,
# and the CSI tutorial has one block with a replaces; the prelude's last
# section exists; every block of the CSI tutorial carries a marker; and the
# tutorials name the identities by which the cleanup finds what they leave.
#
# Every block runs as its own file under `bash -e` in the unpacked release
# folder on the lane, with stdin from /dev/null, as the ssh user, with the
# suite's mark (DNV_LANE_SUITE) in its environment; the tutorial's own sudo
# does the rest. Its stdout is what the directives read; its stdout and
# stderr both go to the transcript. After each block the crash scan reads
# every log of the release folder, the dnv_tgt logs for sanitizer and
# failed-assert lines as well, and in the CSI part the logs of the driver's
# pods, and keeps a copy of each log of the folder, which the lane's release
# fetches: the tutorials' teardowns remove their logs.
#
# The lane (lanesuite.sh, lanelib.sh): the suite takes the lane's lock, makes
# the run folder and sweeps what an earlier run of the suite left there; it
# brings its own dnv_tgt, the archive's product build, so it stages and
# deploys nothing, and it reserves no hugepages: they are the tutorial's own
# step. The tutorials' programs listen on 127.0.0.1 and the ports the
# tutorials name, not on a lane address of their own: a tutorial is a
# reader's one machine, and the suite runs it as written, alone on the lane
# under its lock; preflight refuses a port that is taken. On the kernel's
# NVMe host, shared with the build host, the tutorials' controllers are those
# of the all-in-one tutorial's host NQN, of the CSI driver's subsystems under
# the lane's own host NQN, and of the cdc at 127.0.0.1:8009; the suite
# disconnects only those, never all. A run starts only when the kernel holds
# no discovery controller at all, since the all-in-one tutorial's teardown
# disconnects by the discovery NQN. The save of the lane's state before the
# run lives beside the run folders, in $DNV_VM_DIR/tutorial-saved, so that a
# --cleanup-only can still put the lane back once a run folder is gone.

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
LANE_PROG=tutorial_test.sh
LANE_SUITE=tutorial
# shellcheck source=lanesuite.sh
. "$REPO_ROOT/integtest/lanesuite.sh"

AIO_DOC=$REPO_ROOT/doc/human/tutorial_all_in_one.md
CSI_DOC=$REPO_ROOT/doc/human/tutorial_csi.md
BLOCK_TIMEOUT=300
# The release the suite builds when --archive names none, and its product
# dnv_tgt.
RELEASE_VERSION=v0.0.0-lane
DNV_TGT_FILE=$REPO_ROOT/dataplane/build-rel/product/bin/dnv_tgt
DNV_TGT_GIVEN=0
CLONE_DIR=${TUTORIAL_CLONE_DIR:-$(dirname "$REPO_ROOT")/tutorial-clone}
# The tutorials' identities on the lane, by which the cleanup finds what
# they leave (the plan checks that the tutorials name them): the all-in-one
# tutorial's host NQN and subsystem, the CSI driver's subsystem prefix, the
# cdc's address, the folders of the two dnv_tgt sockets.
TUT_HOST_NQN=nqn.2014-08.org.nvmexpress:uuid:aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee
TUT_SUBNQN=nqn.2026-10.com.example:sp0-ss0
CSI_SUB_PREFIX=nqn.2024-01.io.dnv.csi:
DISC_NQN=nqn.2014-08.org.nvmexpress.discovery
CDC_ADDR=traddr=127.0.0.1,trsvcid=8009
TGT_RUN_DIRS=(/run/dnv-tgt-dn /run/dnv-tgt-cn)
# Every TCP port the all-in-one tutorial listens on, and those the CSI
# tutorial adds: 9809, the health port of the CSI driver's node plugin, which
# runs on its node's own network (deploy/node.yaml), and the ports a k3s
# server takes on every address of the lane, whose network is the build
# host's too.
PORTS=(2379 2380 29527 8009 29900 29901 29902 29903 29950 4301 4302 4303 4304 4420)
CSI_PORTS=(9809 6443 6444 10248 10249 10250 10256 10257 10258 10259)
# The tools among the packages the tutorials install with --no-upgrade (the
# libraries dnv_tgt runs with left out), logged at preflight.
AIO_PKGS=(nvme-cli nvme-stas python3)
CSI_PKGS=(podman)
# The mark of a k3s a suite installed on the lane, which the csi suite keeps
# too: the CSI part writes it before its blocks install k3s, and the cleanup
# runs k3s's uninstall script only under this suite's mark.
K3S_MARK=/etc/dnv-lane-k3s.owner
# The csi suite's cache on this machine (csi.md CSI1), from which the CSI
# part puts two files of the k3s its tutorial installs in place of two
# downloads, after the mark and before the blocks: the release's k3s binary
# (k3s-<version>/k3s), which the installer keeps instead of downloading it
# when its sha256 is the release's, and replaces when it is not; and the
# archives of the driver's sidecar images (csi-images/<image, / and : as
# _>.tar), which k3s imports from its images folder when it starts, so that
# the rollout pulls none. A file the cache lacks the tutorial's commands
# download, as a reader's do.
K3S_CACHE=$REPO_ROOT/integtest/bin/cache

PART=all-in-one
ARCHIVE=""
CLEANUP_ONLY=0
DEST=""
STAGE="(startup)"
SETUP_DONE=0
SAVE_DONE=0
LANE_UP=0
DIR=""
PARSE=""
RELEASE_TMP=""
CLONE_MADE=0
ETCD_BIN=""
TUT_HELPER=""
SAVED=""

log() { echo "$*" >&2 || :; }

stage() {
	STAGE=$1
	log ""
	log "=== $STAGE"
}

# fail prints the failure report the runner reads (layout.md, Directory
# tree) and exits. The tutorial's commands carry no trace id of the suite's,
# so it reads "-". The data plane's shared helpers, which lanelib sources,
# define a die of their own: the suite calls fail, and die only reaches it
# before them (fetch_etcd reports through it).
fail() {
	log ""
	log "FAILED at stage '$STAGE' (trace_id -)"
	log "  $*"
	exit 1
}
die() { fail "$@"; }

usage() {
	sed -n '9,10p' "${BASH_SOURCE[0]}" | sed 's/^# //' >&2
	exit 2
}

while [ $# -gt 0 ]; do
	case $1 in
	--lane) shift ;;
	--part)
		[ $# -ge 2 ] || usage
		case $2 in all-in-one | csi) PART=$2 ;; *) usage ;; esac
		shift 2
		;;
	--archive)
		[ $# -ge 2 ] || usage
		ARCHIVE=$2
		shift 2
		;;
	--dnv-tgt)
		[ $# -ge 2 ] || usage
		DNV_TGT_FILE=$2
		DNV_TGT_GIVEN=1
		shift 2
		;;
	--cleanup-only)
		CLEANUP_ONLY=1
		shift
		;;
	-*) usage ;;
	*)
		[ -z "$DEST" ] || usage
		DEST=$1
		shift
		;;
	esac
done
[ -n "$DEST" ] || usage
case $DEST in -* | *[[:space:]]*) usage ;; esac

# rsh runs a command line on the lane as the ssh user; helper runs a command
# of the suite's lane-side helper as root.
rsh() { ssh -n "${DNV_SSH[@]}" "$LANE" "$1"; }
helper() { lane_sudo bash "$TUT_HELPER" "$@"; }

# ---------------------------------------------------------------------------
# The lane-side helper
# ---------------------------------------------------------------------------

# helper_text prints the lane-side helper, shipped into the run folder once
# the lane is held. Every function runs as root, under the lane's lock this
# suite holds, and acts on the tutorials' processes (those whose program lies
# in a run folder of this suite), on their kernel NVMe controllers (by the
# identities of the header), on the two folders of the dnv_tgt sockets, and
# on what the save recorded; it reads, and never changes, anything else.
helper_text() {
	printf '%s=%q\n' SAVED "$SAVED" RUNPREFIX "$DNV_VM_DIR/go/$LS_SUITE-" \
		TUT_NQN "$TUT_HOST_NQN" DISC_NQN "$DISC_NQN" CDC_ADDR "$CDC_ADDR" \
		CSI_PREFIX "$CSI_SUB_PREFIX" K3S_MARK "$K3S_MARK" SUITE "$LS_SUITE" \
		TGT_RUN_DIRS "${TGT_RUN_DIRS[*]}"
	cat <<'HELPER_EOF'
set -uo pipefail
export PATH=$PATH:/usr/sbin:/sbin
[ -e /etc/dnv-test-vm ] || { echo "no marker /etc/dnv-test-vm: nothing done" >&2; exit 1; }
HP=/sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages
# The programs of the tutorials, by the file they run.
PROGS="dnv_tgt dnv-agent dnv-gateway dnv-worker dnv-cdc dnv-csi etcd"
# The folders a k3s and podman make, which the restore removes when the
# save found them absent, and the network links of a k3s.
DIRS="/var/lib/containers /etc/rancher /var/lib/rancher /var/lib/kubelet /var/log/pods /var/log/containers"
K3S_LINKS='^(cni0|flannel\.1|flannel-v6\.1|flannel-wg|flannel-wg-v6|kube-ipvs0)$'
K3S_BIN=/usr/local/bin/k3s
# The folder k3s imports image archives from when it starts.
K3S_IMAGES=/var/lib/rancher/k3s/agent/images
# The kubelet's folder, which k3s's uninstall script leaves bind-mounted on
# itself, with, when a raw block volume was still mapped, the bind mount of
# the volume's device and the loop device the kubelet holds it open with
# (csi_test.sh's KUBELET_DIR).
KUBELET_DIR=/var/lib/kubelet
# The tables iptables makes in nftables when a program first uses one of its
# tables, as k3s's kube-proxy, flannel and network policy controller do, and
# which k3s's uninstall script empties of their rules and leaves
# (csi_test.sh's K3S_IPT_TABLES), one "<family> <name>" per line.
IPT_TABLES="ip filter
ip nat
ip mangle
ip raw
ip security
ip6 filter
ip6 nat
ip6 mangle
ip6 raw
ip6 security"
IDENT="/etc/nvme/hostnqn /etc/nvme/hostid"
# The kernel settings a k3s changes when it starts and its uninstall script
# leaves (csi_test.sh's K3S_SYSCTLS): the kubelet's, kube-proxy's and
# flannel's, kernel-wide or in the network namespace the lane shares with
# the build host.
SYSCTLS="kernel.panic kernel.panic_on_oops vm.overcommit_memory vm.panic_on_oom
kernel.keys.root_maxkeys kernel.keys.root_maxbytes net.ipv4.ip_forward
net.ipv4.conf.all.route_localnet net.bridge.bridge-nf-call-iptables
net.bridge.bridge-nf-call-ip6tables net.netfilter.nf_conntrack_max
net.netfilter.nf_conntrack_tcp_timeout_established
net.netfilter.nf_conntrack_tcp_timeout_close_wait"

# exe_of PID prints the file the process runs, " (deleted)" taken off.
exe_of() {
	local exe
	exe=$(readlink "/proc/$1/exe" 2>/dev/null) || return 1
	printf '%s\n' "${exe% (deleted)}"
}

# procs_named prints "<pid> <file>" for every process that runs a program
# whose name is one of PROGS (the main thread of dnv_tgt calls itself
# reactor_0, so the file is read, not the name).
procs_named() {
	local p pid exe
	for p in /proc/[0-9]*; do
		pid=${p#/proc/}
		exe=$(exe_of "$pid") || continue
		case " $PROGS " in *" ${exe##*/} "*) echo "$pid $exe" ;; esac
	done
	return 0
}

# ours_pids NAMES: the pids of the processes that run a program of a run
# folder of this suite whose name is one of NAMES ("*" for any).
ours_pids() {
	local p pid exe
	for p in /proc/[0-9]*; do
		pid=${p#/proc/}
		exe=$(exe_of "$pid") || continue
		[[ $exe == "$RUNPREFIX"* ]] || continue
		[ "$1" = "*" ] || case " $1 " in *" ${exe##*/} "*) ;; *) continue ;; esac
		echo "$pid"
	done
	return 0
}

# ctrls prints "<name> <subsysnqn> <address> <hostnqn>" for every NVMe/TCP
# controller of the kernel; ours_ctrls those of the tutorials: the
# all-in-one tutorial's host NQN, the cdc's address, or a CSI driver's
# subsystem under the machine's own host NQN; disc_ctrls every discovery
# controller.
ctrls() {
	local c
	for c in /sys/class/nvme/nvme*; do
		[ "$(cat "$c/transport" 2>/dev/null)" = tcp ] || continue
		printf '%s %s %s %s\n' "${c##*/}" "$(cat "$c/subsysnqn" 2>/dev/null)" \
			"$(tr -d ' ' 2>/dev/null <"$c/address")" "$(cat "$c/hostnqn" 2>/dev/null)"
	done
	return 0
}
ours_ctrls() {
	local mine="" name s a h
	[ -s /etc/nvme/hostnqn ] && mine=$(cat /etc/nvme/hostnqn)
	while read -r name s a h; do
		if [ "$h" = "$TUT_NQN" ] || [[ $a == *"$CDC_ADDR"* ]] ||
			{ [[ $s == "$CSI_PREFIX"* ]] && [ -n "$mine" ] && [ "$h" = "$mine" ]; }; then
			echo "$name $s $a $h"
		fi
	done < <(ctrls)
}
disc_ctrls() { ctrls | awk -v d="$DISC_NQN" '$2 == d'; }

# state prints what a tutorial leaves that must not be there, one line
# each: a process of a tutorial's programs, a kernel controller of the
# tutorials, a folder of a dnv_tgt socket, and a hugepage file of SPDK.
state() {
	local d f
	procs_named | sed 's/^/process /'
	ours_ctrls | sed 's/^/NVMe controller /'
	for d in $TGT_RUN_DIRS; do [ ! -e "$d" ] || echo "folder $d"; done
	for f in /dev/hugepages/spdk_pid*; do [ ! -e "$f" ] || echo "hugepage file $f"; done
	return 0
}

# k3s_there prints what of a k3s the lane holds, one line each.
k3s_there() {
	local f
	for f in /usr/local/bin/k3s /usr/local/bin/k3s-uninstall.sh "$K3S_MARK"; do
		[ ! -e "$f" ] || echo "k3s: $f"
	done
	for f in /proc/[0-9]*; do
		case "$(exe_of "${f#/proc/}")" in */k3s) echo "k3s: process ${f#/proc/}" ;; esac
	done
	return 0
}

# preflight PORT...: what the lane must not hold before a run: state, a
# discovery controller of any host, a k3s, a listener on PORT, an earlier
# run's save.
preflight() {
	local p out
	state
	disc_ctrls | sed 's/^/discovery controller /'
	k3s_there
	for p; do
		out=$(ss -Hltn "sport = :$p" 2>&1) || { echo "unread: the listeners of port $p"; continue; }
		[ -z "$out" ] || echo "port $p is taken"
	done
	[ ! -e "$SAVED" ] || echo "the save of an earlier run, $SAVED"
	return 0
}

# The readings save keeps and restored compares, one function each. Each
# fails when its reading fails, and never prints a partial answer as a whole.
pkgs_now() {
	dpkg-query -W -f '${db:Status-Abbrev} ${Package}\n' | awk '$1 == "ii" { print $2 }' | LC_ALL=C sort
}
units_now() {
	local u st
	for u in nvmf-connect@.service nvmf-connect.target; do
		# is-enabled prints its answer and exits non-zero for masked, so
		# the answer is read alone.
		st=$(systemctl is-enabled "$u" 2>/dev/null) || true
		[ -n "$st" ] || return 1
		echo "$u $st"
	done
}
daemons_now() {
	local u out
	for u in stafd stacd; do
		out=$(systemctl show -p LoadState -p UnitFileState -p ActiveState "$u") || return 1
		awk -F= -v u="$u" '{ v[$1] = $2 }
			END {
				if (v["LoadState"] == "" || v["ActiveState"] == "") exit 1
				st = v["LoadState"] == "not-found" || v["UnitFileState"] == "" ? "absent" : v["UnitFileState"]
				print u, st, v["ActiveState"]
			}' <<<"$out" || return 1
	done
}
dirs_now() {
	local f
	for f in $DIRS; do [ ! -e "$f" ] || echo "$f"; done
}
links_now() {
	ip -o link show | awk -F': ' '{ print $2 }' | sed 's/@.*//' | grep -E "$K3S_LINKS" | LC_ALL=C sort
	[ "${PIPESTATUS[0]}" = 0 ]
}
# tables_now: each of IPT_TABLES that nftables holds, none on a machine
# without nft.
tables_now() {
	local all t
	command -v nft >/dev/null || return 0
	all=$(nft list tables) || return 1
	while IFS= read -r t; do
		! grep -qxF "table $t" <<<"$all" || echo "$t"
	done <<<"$IPT_TABLES"
}
# table_empty FAMILY NAME: the table's chains hold no rule; its listing
# has no line but the heads of the table and its chains, their type lines
# and the closing braces.
table_empty() {
	local out
	out=$(nft list table "$1" "$2" 2>/dev/null) || return 1
	! grep -vqE '^[[:space:]]*(table .*\{|chain .*\{|type .*;|\}|)$' <<<"$out"
}
# kubelet_loops: "<device> <backing file>" for each loop device backed by a
# file below KUBELET_DIR; kubelet_mounts: each mount at or below it, the
# deepest first.
kubelet_loops() {
	losetup -l -n -O NAME,BACK-FILE 2>/dev/null | awk -v d="$KUBELET_DIR/" 'index($2, d) == 1'
	return 0
}
kubelet_mounts() {
	awk -v d="$KUBELET_DIR" '$2 == d || index($2, d "/") == 1 { print $2 }' /proc/self/mounts | LC_ALL=C sort -r
}
idents_now() {
	local f
	for f in $IDENT; do [ ! -s "$f" ] || echo "$f"; done
}
hugepages_now() { cat "$HP"; }
# images_now: podman's named images, or "absent" with no podman.
images_now() {
	if command -v podman >/dev/null; then
		podman images --format '{{.Repository}}:{{.Tag}}' | grep -v '^<none>' | LC_ALL=C sort -u
		[ "${PIPESTATUS[0]}" = 0 ]
	else
		echo absent
	fi
}
# sysctls_now: the kernel settings a k3s changes when it starts and its
# uninstall leaves (SYSCTLS), "<key> <value>" each, "absent" for a key the
# kernel does not have.
sysctls_now() {
	local k v
	for k in $SYSCTLS; do
		v=$(sysctl -n "$k" 2>/dev/null) || v=absent
		echo "$k ${v:-absent}"
	done
}
READINGS="pkgs units daemons dirs links tables idents hugepages images sysctls"

# record_to writes <text> into <file> and reads it back, and leaves no file
# when either fails, so that a record exists only as it was meant.
record_to() { # <file> <text>
	printf '%s' "$2" >"$1.tmp" && mv -f "$1.tmp" "$1" &&
		printf '%s' "$2" | cmp -s - "$1" && return 0
	rm -f "$1.tmp" "$1"
	return 1
}

# list_to writes a reading into its file only when the reading succeeded.
list_to() { # <file> <reading>
	local out
	out=$("$2" 2>/dev/null) || {
		echo "saving ${1##*/} failed: $2 did not answer"
		return 1
	}
	record_to "$1" "${out:+$out$'\n'}" || {
		echo "saving ${1##*/} failed: its record did not read back"
		return 1
	}
}

# save PART RUN keeps what the tutorial changes and its teardown may not put
# back: nvme-stas's files and every reading above. It fails, naming it, when
# any of them cannot be kept, and then writes no "complete" record, which
# alone lets the cleanup stop nvme-stas and run the restore.
save() {
	local f bad=0
	mkdir -p "$SAVED/stas" || return 1
	record_to "$SAVED/part" "$1" && record_to "$SAVED/run" "$2" || bad=1
	if [ -d /etc/stas ]; then
		if cp -a /etc/stas/. "$SAVED/stas/" &&
			diff -r -q /etc/stas "$SAVED/stas" >/dev/null 2>&1 &&
			record_to "$SAVED/stas.present" yes; then :; else
			rm -f "$SAVED/stas.present"
			echo "saving /etc/stas failed"
			bad=1
		fi
	else
		record_to "$SAVED/stas.present" no || {
			echo "recording that /etc/stas is absent failed"
			bad=1
		}
	fi
	for f in $READINGS; do
		list_to "$SAVED/$f" "${f}_now" || bad=1
	done
	[ "$bad" = 0 ] || return 1
	# The records go to disk before the record that vouches for them.
	sync || {
		echo "writing the records to disk failed"
		return 1
	}
	if ! { record_to "$SAVED/complete" yes && sync; }; then
		echo "recording the save as complete failed"
		rm -f "$SAVED/complete"
		return 1
	fi
}

# saved_state prints complete, incomplete or none.
saved_state() {
	if [ -f "$SAVED/complete" ]; then
		echo complete
	elif [ -e "$SAVED" ]; then
		echo incomplete
	else
		echo none
	fi
}

# k3s_mark writes this suite's mark of the k3s its CSI part installs.
k3s_mark() { record_to "$K3S_MARK" "$SUITE"$'\n'; }

# k3s_seed DIR FILE...: the files of the cache the run brought into DIR, put
# where the CSI tutorial's k3s finds them, once the mark is written: k3s, the
# release's binary, as K3S_BIN; each *.tar, an image archive, into
# K3S_IMAGES. It prints one line for each.
k3s_seed() {
	local dir=$1 f
	shift
	for f; do
		case $f in
		k3s)
			install -m 0755 "$dir/$f" "$K3S_BIN" || return 1
			echo "  $K3S_BIN: the k3s release's binary from the cache"
			;;
		*.tar)
			{ mkdir -p "$K3S_IMAGES" && cp "$dir/$f" "$K3S_IMAGES/"; } || return 1
			echo "  $K3S_IMAGES/$f: an image archive from the cache"
			;;
		*) return 1 ;;
		esac
	done
}

# k3s_remove LOG: the k3s this suite's mark names, removed by its uninstall
# script (its output into LOG), and the mark; another's k3s is left alone.
k3s_remove() {
	local owner
	owner=$(cat "$K3S_MARK" 2>/dev/null) || owner=""
	if [ "$owner" != "$SUITE" ]; then
		echo "no k3s of $SUITE (mark: ${owner:-none})"
		return 0
	fi
	if [ -x /usr/local/bin/k3s-uninstall.sh ]; then
		/usr/local/bin/k3s-uninstall.sh >"$1" 2>&1 </dev/null || {
			echo "k3s-uninstall.sh failed; its output: $1"
			return 1
		}
	elif [ -e "$K3S_BIN" ]; then
		# The binary k3s_seed put in place, which no installer took up.
		rm -f "$K3S_BIN" || {
			echo "removing $K3S_BIN, which the run put in place, failed"
			return 1
		}
	fi
	[ ! -e /usr/local/bin/k3s ] || {
		echo "/usr/local/bin/k3s is still there after the uninstall"
		return 1
	}
	rm -f "$K3S_MARK" && echo "k3s of $SUITE removed"
}

# stop_class NAMES SECS: the tutorials' processes that run a program named
# in NAMES ("*" for any), SIGTERM, SIGKILL after SECS.
stop_class() {
	local pids
	pids=$(ours_pids "$1")
	[ -n "$pids" ] || return 0
	# shellcheck disable=SC2086 # a list of pids
	kill -TERM $pids 2>/dev/null
	for _ in $(seq "$2"); do
		[ -n "$(ours_pids "$1")" ] || return 0
		sleep 1
	done
	pids=$(ours_pids "$1")
	echo "SIGKILL after $2 s: ${pids//$'\n'/ }" >&2
	# shellcheck disable=SC2086 # a list of pids
	kill -KILL $pids 2>/dev/null
	sleep 1
}

# disconnect_ours: nvme disconnect of each controller of the tutorials, by
# its device; never another's.
disconnect_ours() {
	local name
	while read -r name _; do
		nvme disconnect -d "$name" >/dev/null 2>&1
	done < <(ours_ctrls)
	for _ in $(seq 20); do
		[ -n "$(ours_ctrls)" ] || return 0
		sleep 1
	done
}

# spdk_files: SPDK's files of every process that no longer runs: its
# hugepage, shared memory and DPDK runtime files.
spdk_files() {
	local f pid
	for f in /dev/hugepages/spdk_pid*map_* /dev/shm/spdk_pid* /var/run/dpdk/spdk_pid*; do
		[ -e "$f" ] || continue
		pid=${f##*spdk_pid}
		pid=${pid%%[!0-9]*}
		[ -n "$pid" ] && [ ! -d "/proc/$pid" ] && rm -rf "$f"
	done
	return 0
}

# wipe takes down what a run left and prints what stays: nvme-stas first,
# when a block ran (the save completed), so that it connects nothing again;
# the kernel's controllers of the tutorials, while their targets still
# answer; the programs, the worker first, so that no syncup rebuilds what
# the steps after take down, dnv_tgt last; the folders of the sockets once
# no dnv_tgt runs; SPDK's files of the processes gone; last the read of what
# stays.
wipe() {
	local p
	if [ -f "$SAVED/complete" ]; then
		for p in stacd stafd; do systemctl stop "$p" 2>/dev/null; done
	fi
	disconnect_ours
	stop_class dnv-worker 30
	stop_class dnv-agent 30
	stop_class "dnv-gateway dnv-cdc" 30
	stop_class etcd 30
	stop_class dnv_tgt 60
	stop_class "*" 10
	disconnect_ours
	if [ -z "$(procs_named | awk '$2 ~ /\/dnv_tgt$/')" ]; then
		for p in $TGT_RUN_DIRS; do rm -rf "$p"; done
	fi
	spdk_files
	state
}

# hp_total: the pool of 2 MiB hugepages with its surplus, the pages a file
# of a process gone still holds.
hp_total() { awk '/^HugePages_Total:/ { print $2 }' /proc/meminfo; }

# mask_of prints whether an answer of systemctl is-enabled is a mask.
mask_of() {
	case $1 in
	masked | masked-runtime) echo masked ;;
	*) echo "not masked" ;;
	esac
}

# units_diff prints, one line each, a connector unit whose mask differs from
# the save's record, and an "unread:" line for a unit whose state did not
# read.
units_diff() {
	local u st cur
	while read -r u st; do
		cur=$(systemctl is-enabled "$u" 2>/dev/null) || true
		if [ -z "$cur" ]; then
			echo "unread: the state of unit $u"
		elif [ "$(mask_of "$cur")" != "$(mask_of "$st")" ]; then
			echo "unit $u reads $cur, $(mask_of "$cur"); before the run $st, $(mask_of "$st")"
		fi
	done <"$SAVED/units"
}

# after PART prints what the tutorial's own teardown left that the tutorial
# says it removes, one line each, before the suite's cleanup touches the
# lane: every line of state, a hugepage pool other than before the run, a
# connector unit whose mask differs from before the run; for the all-in-one
# tutorial a file of /etc/stas that differs from before the run and an
# nvme-stas daemon that runs; for the CSI tutorial a k3s, and a named
# podman image the run added. A reading that fails prints a line. Empty
# means the teardown did what the tutorial says.
after() {
	local u st cur
	state
	cur=$(hp_total) || cur=unread
	[ "$cur" = "$(cat "$SAVED/hugepages" 2>/dev/null)" ] ||
		echo "hugepages: $cur reserved; before the run $(cat "$SAVED/hugepages" 2>/dev/null)"
	units_diff
	if [ "$1" = csi ]; then
		k3s_there | grep -v -F "$K3S_MARK"
		if command -v podman >/dev/null; then
			cur=$(images_now) || cur="unread"
			[ -z "$cur" ] || LC_ALL=C comm -13 "$SAVED/images" - <<<"$cur" | sed 's/^/podman image /'
		fi
		return 0
	fi
	case $(cat "$SAVED/stas.present" 2>/dev/null) in
	yes)
		diff -r -q "$SAVED/stas" /etc/stas >/dev/null 2>&1 ||
			echo "/etc/stas differs from before the run: $(diff -r -q "$SAVED/stas" /etc/stas 2>&1 | head -n 3 | tr '\n' ' ')"
		;;
	no) ;;
	*) echo "unread: whether /etc/stas was there before the run" ;;
	esac
	for u in stafd stacd; do
		st=$(systemctl show -p ActiveState --value "$u" 2>/dev/null) || st=""
		case $st in
		inactive | failed) ;;
		"") echo "unread: the state of $u" ;;
		*) echo "$u runs" ;;
		esac
	done
	return 0
}

# restore puts back what save kept: the connector units' masks, the
# packages the run added purged, nvme-stas's files, the folders the run left
# (the kubelet's with the loop devices and mounts that keep it busy), the
# k3s links and the empty tables of iptables the run left, podman's images
# the run added, the identity files the run wrote, the hugepage pool, the
# kernel settings k3s changed and nvme-stas's daemons; a step whose reading
# save could not keep changes nothing and is reported. Then it reads
# everything back (restored). It prints each step that failed and each
# difference, and then exits non-zero.
restore() {
	local f u st act new cur bad=0
	fail() {
		echo "$*"
		bad=1
	}
	if [ -f "$SAVED/units" ]; then
		while read -r u st; do
			case $st in
			masked) systemctl mask "$u" >/dev/null 2>&1 || fail "masking $u failed" ;;
			*) systemctl unmask "$u" >/dev/null 2>&1 || fail "unmasking $u failed" ;;
			esac
		done <"$SAVED/units"
	else
		fail "the units' masks were not saved: left as they are"
	fi
	if [ -f "$SAVED/images" ] && command -v podman >/dev/null; then
		if cur=$(images_now); then
			for f in $(LC_ALL=C comm -13 "$SAVED/images" - <<<"$cur"); do
				podman rmi -f "$f" >/dev/null 2>&1 || fail "removing podman's image $f failed"
			done
		else
			fail "listing podman's images failed: none removed"
		fi
	fi
	if [ -f "$SAVED/pkgs" ]; then
		if cur=$(pkgs_now); then
			new=$(LC_ALL=C comm -13 "$SAVED/pkgs" - <<<"$cur")
			if [ -n "$new" ]; then
				echo "purging the packages the run added: ${new//$'\n'/ }"
				# shellcheck disable=SC2086 # a list of packages
				DEBIAN_FRONTEND=noninteractive apt-get purge -y -q $new >/dev/null || fail "purge failed"
			fi
		else
			fail "listing the packages failed: none purged"
		fi
	else
		fail "the packages were not saved: none purged"
	fi
	# nvme-stas's files after the purge, which can take a package's files
	# away, and only by the save's record of them.
	case $(cat "$SAVED/stas.present" 2>/dev/null) in
	yes)
		{ mkdir -p /etc/stas && find /etc/stas -mindepth 1 -maxdepth 1 -exec rm -rf {} + &&
			cp -a "$SAVED/stas/." /etc/stas/; } || fail "putting /etc/stas back failed"
		;;
	no) rm -rf /etc/stas || fail "removing /etc/stas failed" ;;
	*) fail "nvme-stas's files were not saved: left as they are" ;;
	esac
	if [ -f "$SAVED/dirs" ]; then
		# The kubelet's folder the run made goes with what holds it busy:
		# the loop devices backed below it, then its mounts, deepest first.
		if [ -e "$KUBELET_DIR" ] && ! grep -qxF "$KUBELET_DIR" "$SAVED/dirs"; then
			while read -r f _; do
				[ -n "$f" ] || continue
				if losetup -d "$f"; then
					echo "detached the kubelet's loop device $f"
				else
					fail "detaching the kubelet's loop device $f failed"
				fi
			done < <(kubelet_loops)
			while read -r f; do
				[ -n "$f" ] || continue
				if umount "$f" 2>/dev/null || umount -l "$f"; then
					echo "detached the kubelet's mount $f"
				else
					fail "detaching the kubelet's mount $f failed"
				fi
			done < <(kubelet_mounts)
		fi
		for f in $DIRS; do
			[ -e "$f" ] && ! grep -qxF "$f" "$SAVED/dirs" && { rm -rf "$f" || fail "removing $f failed"; }
		done
	else
		fail "the folders were not saved: none removed"
	fi
	if [ -f "$SAVED/links" ]; then
		if cur=$(links_now); then
			for f in $(LC_ALL=C comm -13 "$SAVED/links" - <<<"$cur"); do
				ip link delete "$f" 2>/dev/null || fail "deleting the link $f failed"
			done
		else
			fail "listing the network links failed: none deleted"
		fi
	else
		fail "the network links were not saved: none deleted"
	fi
	# A table of iptables the run's k3s made goes when it holds no rule, as
	# dataplane/README.md's lane rules delete an empty `ip filter`; one that
	# holds a rule is someone else's, stays, and restored reports it.
	if [ -f "$SAVED/tables" ]; then
		if cur=$(tables_now); then
			while read -r f u; do
				[ -n "$u" ] || continue
				! grep -qxF "$f $u" "$SAVED/tables" || continue
				if ! table_empty "$f" "$u"; then
					continue
				elif nft delete table "$f" "$u"; then
					echo "deleted the empty nftables table $f $u, which the run's k3s made"
				else
					fail "deleting the nftables table $f $u failed"
				fi
			done <<<"$cur"
		else
			fail "listing the nftables tables failed: none deleted"
		fi
	else
		fail "the nftables tables were not saved: none deleted"
	fi
	if [ -f "$SAVED/idents" ]; then
		for f in $IDENT; do
			[ -s "$f" ] && ! grep -qxF "$f" "$SAVED/idents" && { rm -f "$f" || fail "removing $f failed"; }
		done
	else
		fail "the identity files were not saved: left as they are"
	fi
	if [ -f "$SAVED/hugepages" ]; then
		cat "$SAVED/hugepages" >"$HP" || fail "setting the hugepage pool back failed"
	else
		fail "the hugepage pool was not saved: left as it is"
	fi
	# The kernel settings the CSI part's k3s changed: each one the save read
	# set back where it differs; a key the kernel did not have then (a module
	# k3s loaded made it) stays, as the module does.
	if [ -f "$SAVED/sysctls" ]; then
		while read -r u st; do
			[ -n "$u" ] && [ "$st" != absent ] || continue
			[ "$(sysctl -n "$u" 2>/dev/null)" != "$st" ] || continue
			sysctl -q -w "$u=$st" >/dev/null 2>&1 || fail "setting $u back to $st failed"
		done <"$SAVED/sysctls"
	else
		fail "the kernel settings were not saved: left as they are"
	fi
	# stafd first, then stacd: stacd reads a stafd that is away as an empty
	# discovery log.
	if [ -f "$SAVED/daemons" ]; then
		while read -r u st act; do
			case $st in
			absent) continue ;;
			enabled) systemctl enable "$u" >/dev/null 2>&1 || fail "enabling $u failed" ;;
			*) systemctl disable "$u" >/dev/null 2>&1 || fail "disabling $u failed" ;;
			esac
			case $act in
			active) systemctl restart "$u" >/dev/null 2>&1 || fail "starting $u failed" ;;
			*) systemctl stop "$u" >/dev/null 2>&1 || fail "stopping $u failed" ;;
			esac
		done <"$SAVED/daemons"
	else
		fail "nvme-stas's daemons were not saved: left as they are"
	fi
	cur=$(restored)
	[ -z "$cur" ] || fail "$cur"
	return "$bad"
}

# restored prints, one line each, what is not as save kept it. Empty means
# the lane is back.
restored() {
	local f cur
	case $(cat "$SAVED/stas.present" 2>/dev/null) in
	yes) diff -r -q "$SAVED/stas" /etc/stas >/dev/null 2>&1 || echo "/etc/stas is not as before the run" ;;
	no) [ ! -e /etc/stas ] || echo "/etc/stas left" ;;
	*) echo "nvme-stas's files were not saved" ;;
	esac
	for f in $READINGS; do
		[ -f "$SAVED/$f" ] || continue
		[ "$f" != images ] || command -v podman >/dev/null || continue
		if [ "$f" = sysctls ]; then
			sysctls_diff
			continue
		fi
		if ! cur=$("${f}_now" 2>/dev/null); then
			echo "reading $f back failed"
		elif [ "$cur" != "$(cat "$SAVED/$f")" ]; then
			echo "$f not as before the run: $(LC_ALL=C diff <(echo "$cur") "$SAVED/$f" | grep '^[<>]' | head -n 3 | tr '\n' ' ')"
		fi
	done
	return 0
}

# sysctls_diff prints each kernel setting the save read whose value differs
# now; a key the kernel did not have then is not compared.
sysctls_diff() {
	local k v cur
	while read -r k v; do
		[ -n "$k" ] && [ "$v" != absent ] || continue
		cur=$(sysctl -n "$k" 2>/dev/null) || cur=absent
		[ "$cur" = "$v" ] || echo "the kernel setting $k is $cur, not $v as before the run"
	done <"$SAVED/sysctls"
	return 0
}

# drop_saved removes the save once the lane is back.
drop_saved() { rm -rf "$SAVED"; }

# scan DIR KEEP GO_RE TGT_RE prints, as <log>:<line>:<text>, every line of
# each *.log under DIR that GO_RE matches, the first line of the report Go's
# runtime writes when a program dies of a panic or a fatal error, and every
# line of each dnv_tgt log (tgt-*.log at DIR's top) that TGT_RE matches, a
# sanitizer's report or a failed assert; then it copies each log at DIR's
# top into KEEP. It fails when a log could not be read: a log that was not
# read is not a log without a crash. The lines it found are printed either
# way.
scan() {
	local dir=$1 keep=$2 gre=$3 tre=$4 f out rc bad=0
	out=$(grep -rnHaE --include='*.log' -e "$gre" "$dir")
	rc=$?
	[ "$rc" -le 1 ] || bad=1
	[ -z "$out" ] || printf '%s\n' "$out"
	for f in "$dir"/tgt-*.log; do
		[ -e "$f" ] || continue
		out=$(grep -nHaE -e "$tre" "$f")
		rc=$?
		[ "$rc" -le 1 ] || bad=1
		[ -z "$out" ] || printf '%s\n' "$out"
	done
	mkdir -p "$keep" && find "$dir" -maxdepth 1 -name '*.log' -type f -exec cp -p {} "$keep/" \; 2>/dev/null
	return "$bad"
}

# ns_up NAMESPACE: k3s answers and holds the Kubernetes namespace.
ns_up() { command -v k3s >/dev/null && k3s kubectl get namespace "$1" >/dev/null 2>&1; }

# pod_crash_lines reads the log of every container of one namespace's pods
# that has run, and that of its previous run as well when it restarted, and
# prints each line that matches a pattern as "crash <pod>/<container>:<line>:
# <text>", the container's name followed by " (previous)" for the previous
# run's. It also prints "restarts <pod>/<container> <count>" for each
# container that restarted, "skipped <pod>/<container>" for a log of a pod
# being deleted that could not be read, "gone <pod>" for a pod gone between
# the listing and its read, "nolog <pod>" for any other pod not being
# deleted of which no log was read, and last "read <logs> logs of
# <containers> containers in <pods> pods". Any other read that fails fails
# the verb.
pod_crash_lines() { # <namespace> <pattern>
	local ns=$1 pat=$2 list pod del rest c name n id prev f label out rc
	local logs=0 ctrs=0 pods=0 read_here gone
	list=$(k3s kubectl -n "$ns" get pods -o 'jsonpath={range .items[*]}{.metadata.name}{" del="}{.metadata.deletionTimestamp}{range .status.containerStatuses[*]}{" "}{.name}{"="}{.restartCount}{"="}{.containerID}{end}{"\n"}{end}') || {
		echo "pod_crash_lines: listing the pods of $ns did not answer" >&2
		return 1
	}
	f=$(mktemp) || return 1
	while read -r pod del rest; do
		[ -n "$pod" ] || continue
		del=${del#del=}
		pods=$((pods + 1))
		read_here=0 gone=0
		for c in $rest; do
			name=${c%%=*}
			c=${c#*=}
			n=${c%%=*}
			id=${c#*=}
			# A container that never ran has no log.
			[ -n "$id" ] || continue
			ctrs=$((ctrs + 1))
			[ "$n" = 0 ] || echo "restarts $pod/$name $n"
			for prev in "" --previous; do
				[ -z "$prev" ] || [ "$n" != 0 ] || continue
				label="$pod/$name${prev:+ (previous)}"
				# shellcheck disable=SC2086 # prev is empty or one word
				if ! k3s kubectl -n "$ns" logs "$pod" -c "$name" $prev >"$f" 2>"$f.err"; then
					if [ -n "$del" ]; then
						echo "skipped $label"
						continue
					fi
					if out=$(k3s kubectl -n "$ns" get pod "$pod" --ignore-not-found -o name) &&
						[ -z "$out" ]; then
						gone=1
						continue
					fi
					echo "pod_crash_lines: reading the log of $label failed: $(head -c 300 "$f.err")" >&2
					rm -f "$f" "$f.err"
					return 1
				fi
				logs=$((logs + 1))
				read_here=1
				out=$(grep -naE "$pat" "$f")
				rc=$?
				if [ "$rc" -gt 1 ]; then
					echo "pod_crash_lines: grep could not read the log of $label" >&2
					rm -f "$f" "$f.err"
					return 1
				fi
				[ -z "$out" ] || printf '%s\n' "$out" | sed "s|^|crash $label:|"
			done
		done
		[ "$gone" = 0 ] || echo "gone $pod"
		[ -n "$del" ] || [ "$read_here" = 1 ] || [ "$gone" = 1 ] || echo "nolog $pod"
	done <<<"$list"
	rm -f "$f" "$f.err"
	echo "read $logs logs of $ctrs containers in $pods pods"
	return 0
}

# diag prints, never failing, what the failure path shows of the lane: the
# kernel's NVMe controllers, the tutorials' processes, and k3s's pods.
diag() {
	echo "--- the kernel's NVMe/TCP controllers"
	ctrls
	echo "--- the tutorials' processes"
	procs_named
	if command -v k3s >/dev/null; then
		echo "--- k3s's pods"
		k3s kubectl get pods -A -o wide 2>&1 | head -n 40
	fi
	return 0
}

# pkgver PKG: the installed version of PKG, or "not installed".
pkgver() {
	local out
	out=$(dpkg-query -W -f '${db:Status-Abbrev} ${Version}\n' "$1" 2>/dev/null | awk '$1 == "ii" { print $NF }')
	echo "${out:-not installed}"
}

# tools NAME...: the tools the suite runs on the lane that are missing.
tools() {
	local t
	for t; do command -v "$t" >/dev/null || echo "$t"; done
	return 0
}

"$@"
HELPER_EOF
}

# ---------------------------------------------------------------------------
# The crash scan (tutorial_integtest.md, Purpose)
# ---------------------------------------------------------------------------

# PANIC_PAT matches the first line of the report Go's runtime writes to a
# program's stderr, which is its log in the tutorials, when the program dies
# of a panic or a fatal error. A JSON record starts with a brace, so a record
# that holds either word inside a field never matches.
PANIC_PAT='^(panic: |fatal error: )'

# PANIC_LOGS_READ is the most logs of the driver's containers one read of the
# CSI part found (panic_scan); the run fails if no read found one.
PANIC_LOGS_READ=0

# panic_lines prints the crash lines of the logs under <dir> on the lane and
# keeps a copy of each log of <dir> in <keep> (the helper's scan); it fails
# when a log could not be read, and prints the lines it found either way.
panic_lines() { # <dir> <keep>
	helper scan "$1" "$2" "$PANIC_PAT" "$LANE_SANITIZER_RE"
}

# panic_fmt prints hits, each on its own indented line after a line break,
# or nothing for none.
panic_fmt() { # <hits>
	[ -z "$1" ] || printf '\n    %s' "${1//$'\n'/$'\n'    }"
}

# panic_scan fails the run when a log of the release folder, or in the CSI
# part a log of a container of the driver's pods, its previous run's included
# (pod_crash_lines), holds a crash line, naming the log and the line; it
# logs how many container logs it read and the restart count of each
# container that restarted. run_doc calls it after each block, under the
# block's stage, since the tutorial's teardown removes the logs.
panic_scan() {
	local hits out line who count logs
	hits=$(panic_lines "$DIR" "$LANE_DIR/kept") ||
		fail "the crash scan could not read the logs under $DIR${hits:+; the lines it read:}$(panic_fmt "$hits")"
	if [ "$PART" = csi ] && helper ns_up dnv-csi; then
		out=$(helper pod_crash_lines dnv-csi "$PANIC_PAT") ||
			fail "the crash scan could not read the logs of the driver's containers"
		while IFS= read -r line; do
			case "$line" in
			"restarts "*)
				read -r _ who count <<<"$line"
				log "  container $who has restarted $count time(s) in its pod"
				;;
			"skipped "* | "gone "*) log "  ${line#* }: its pod is being deleted or gone, its log with it" ;;
			"crash "*) hits+=${hits:+$'\n'}${line#crash } ;;
			"read "*)
				log "  the crash scan read ${line#read }"
				read -r logs _ <<<"${line#read }"
				[ "$logs" -le "$PANIC_LOGS_READ" ] || PANIC_LOGS_READ=$logs
				;;
			esac
		done <<<"$out"
	fi
	[ -z "$hits" ] || fail "a program crashed; its log holds:$(panic_fmt "$hits")"
}

# panic_dump prints, on the failure path, every crash line the logs of the
# release folder hold, and in the CSI part the driver's containers', so that
# a crash that failed a block through another check is named. It never
# fails.
panic_dump() {
	local hits out=""
	hits=$(panic_lines "$DIR" "$LANE_DIR/kept" 2>/dev/null) ||
		hits+=$'\n'"(the logs under $DIR could not all be read)"
	if [ "$PART" = csi ] && helper ns_up dnv-csi 2>/dev/null; then
		out=$(helper pod_crash_lines dnv-csi "$PANIC_PAT" 2>&1) ||
			out+=$'\n'"(the read of the driver's containers did not answer)"
		out=$(printf '%s\n' "$out" | grep -v '^restarts \|^read \|^skipped \|^gone \|^nolog ' || true)
	fi
	log "--- crash lines in the logs under $DIR and of the driver's containers"
	log "${hits:-(none in the logs of the release folder)}"
	[ -z "$out" ] || log "$out"
	return 0
}

# panic_plant proves the scan at preflight, on sample logs in a scratch
# folder of the run folder: a Go record that holds both prefixes inside a
# field must not match, the two crash lines planted after it must, a dnv_tgt
# log's failed assert must, and nothing else may.
panic_plant() {
	local d=$LANE_DIR/plant tmp hits want
	lane_sudo mkdir -p "$d/sub" || fail "making the crash scan's scratch folder on the lane failed"
	tmp=$(mktemp -d) || fail "making a scratch folder on this machine failed"
	{
		printf '%s\n' \
			'{"level":"ERROR","msg":"os command failed","stderr":"panic: in a field\nfatal error: in a field"}' \
			'panic: planted by the preflight' 'goroutine 1 [running]:' \
			'fatal error: planted by the preflight' >"$tmp/plant.log" &&
			printf '%s\n' 'app.c: *NOTICE*: Total cores available: 1' \
				"dnv_tgt: planted.c:1: main: Assertion \`planted' failed." >"$tmp/tgt-plant.log" &&
			lane_copy "$d/sub" "$tmp/plant.log" &&
			lane_copy "$d" "$tmp/tgt-plant.log"
	} || {
		rm -rf "$tmp"
		fail "writing the crash scan's sample logs on the lane failed"
	}
	rm -rf "$tmp"
	hits=$(panic_lines "$d" "$d/keep") || hits="(the read failed) $hits"
	lane_sudo rm -rf "$d" || true
	want="$d/sub/plant.log:2:panic: planted by the preflight"
	want+=$'\n'"$d/sub/plant.log:4:fatal error: planted by the preflight"
	want+=$'\n'"$d/tgt-plant.log:2:dnv_tgt: planted.c:1: main: Assertion \`planted' failed."
	[ "$(sort <<<"$hits")" = "$(sort <<<"$want")" ] ||
		fail "the crash scan on its planted sample logs: got '$hits', want '$want'"
}

# ---------------------------------------------------------------------------
# The parse of a tutorial (tutorial_integtest.md, The markers)
# ---------------------------------------------------------------------------

# parse_doc writes the blocks of a tutorial into <dir>/<nnn>.sh, each with
# <nnn>.sec (its section heading) and, when a marker binds to it, <nnn>.mk
# (one directive per line). It fails on a marker that binds to no block, on
# an unknown directive and on a fence left open.
parse_doc() { # <doc> <dir>
	mkdir -p "$2"
	awk -v dir="$2" '
	function fail(m) { printf "%s:%d: %s\n", FILENAME, FNR, m > "/dev/stderr"; bad = 1; exit 1 }
	function add(d) {
		sub(/^[ \t]+/, "", d); sub(/[ \t]+$/, "", d)
		if (d == "") return
		w = d; sub(/[ \t].*/, "", w)
		if (w !~ /^(wait|timeout|out|line|has|lacks|word|count|same-first-word|save|same|skip|omit|replaces|run)$/)
			fail("unknown marker directive \"" w "\"")
		mk[++mkn] = d
	}
	fence { if ($0 ~ /^```[ \t]*$/) { fence = 0; close(f) } else print > f; next }
	inc {
		if (index($0, "-->")) { l = $0; sub(/-->.*/, "", l); add(l); inc = 0; mend = FNR }
		else add($0)
		next
	}
	/^<!-- test/ {
		if (mkn > 0) fail("a marker that binds to no block")
		l = $0; sub(/^<!-- test:?/, "", l)
		if (index(l, "-->")) { sub(/-->.*/, "", l); add(l); mend = FNR } else { add(l); inc = 1 }
		next
	}
	/^```/ {
		n++; f = sprintf("%s/%03d.sh", dir, n); printf "" > f
		print sec > sprintf("%s/%03d.sec", dir, n)
		if (mkn > 0) {
			if (mend != FNR - 1) fail("a marker that binds to no block")
			for (i = 1; i <= mkn; i++) print mk[i] > sprintf("%s/%03d.mk", dir, n)
			mkn = 0
		}
		fence = 1; next
	}
	/^## / { sec = substr($0, 4) }
	{ if (mkn > 0 && mend != FNR) fail("a marker that binds to no block") }
	END {
		if (bad) exit 1
		if (fence) fail("a block left open")
		if (inc) fail("a marker left open")
		if (mkn > 0) fail("a marker that binds to no block")
	}' "$1"
}

# directive prints the arguments of every directive <name> of block <b>.
directive() { # <block base> <name>
	[ -f "$1.mk" ] || return 0
	awk -v d="$2" '{ w = $0; sub(/[ \t].*/, "", w) } w == d { a = $0; sub(/^[^ \t]+[ \t]*/, "", a); print a }' "$1.mk"
}

# has_word says whether block <b> has a directive <name>, with or without
# words after it.
has_word() { # <block base> <name>
	[ -f "$1.mk" ] && awk -v d="$2" '{ w = $0; sub(/[ \t].*/, "", w) } w == d { f = 1 } END { exit !f }' "$1.mk"
}

# SAVED_WORDS holds what a save directive kept, by name.
declare -A SAVED_WORDS=()

# ---------------------------------------------------------------------------
# Running one block
# ---------------------------------------------------------------------------

# checks_hold reads one run's stdout against the block's out, line, has,
# lacks, word, count, same-first-word and same directives and prints the
# first one that fails.
checks_hold() { # <block base> <stdout file>
	local b=$1 o=$2 want t last n c
	if has_word "$b" out; then
		want=$(directive "$b" out)
		[ "$(cat "$o")" = "$want" ] || {
			echo "stdout is not the marker's out lines"
			return 1
		}
	fi
	while IFS= read -r t; do
		grep -qxF -- "$t" "$o" || {
			echo "stdout has no line \"$t\""
			return 1
		}
	done < <(directive "$b" line)
	while IFS= read -r t; do
		grep -qF -- "$t" "$o" || {
			echo "stdout has no \"$t\""
			return 1
		}
	done < <(directive "$b" has)
	while IFS= read -r t; do
		! grep -qF -- "$t" "$o" || {
			echo "stdout has \"$t\""
			return 1
		}
	done < <(directive "$b" lacks)
	while IFS= read -r t; do
		grep -qwF -- "$t" "$o" || {
			echo "stdout has no word \"$t\""
			return 1
		}
	done < <(directive "$b" word)
	while read -r n t; do
		c=$(grep -cF -- "$t" "$o" || true)
		[ "$c" = "$n" ] || {
			echo "stdout has $c lines with \"$t\", not $n"
			return 1
		}
	done < <(directive "$b" count)
	if has_word "$b" same-first-word; then
		[ "$(awk '{ print $1 }' "$o" | sort -u | wc -l)" = 1 ] && [ "$(wc -l <"$o")" -ge 2 ] || {
			echo "the lines of stdout do not start with one word"
			return 1
		}
	fi
	last=$(awk 'NF { w = $1 } END { print w }' "$o")
	while IFS= read -r t; do
		[ -n "${SAVED_WORDS[$t]:-}" ] || {
			echo "no block before saved \"$t\""
			return 1
		}
		[ "$last" = "${SAVED_WORDS[$t]}" ] || {
			echo "the last line starts with \"$last\", not with the saved $t \"${SAVED_WORDS[$t]}\""
			return 1
		}
	done < <(directive "$b" same)
	return 0
}

# block_text prints the block's text as it runs: without the lines an omit
# directive names, each a line that starts with the directive's text and
# the lines it continues to, and, in the CSI part's prelude, with the
# replacement of a replaces directive (REPL_FROM and REPL_FILE) in place of
# the command it names, the line that starts with REPL_FROM and the lines it
# continues to. Into [count file] it writes how many lines each omit took
# ("omit<TAB><n><TAB><text>") and how many the replacement took
# ("replaces<TAB><n>"). The texts reach awk through its environment, which
# it takes as they are, where -v would read their backslashes as escapes.
REPL_FROM=""
REPL_FILE=""
block_text() { # <block base> [count file]
	local b=$1
	OMITS=$(directive "$b" omit) FROM=$REPL_FROM REPL=$REPL_FILE CNT=${2:-/dev/null} awk '
	BEGIN {
		n = split(ENVIRON["OMITS"], o, "\n")
		from = ENVIRON["FROM"]; repl = ENVIRON["REPL"]; cnt = ENVIRON["CNT"]
	}
	skipping { if ($0 !~ /\\$/) skipping = 0; next }
	{
		for (i = 1; i <= n; i++) if (o[i] != "" && index($0, o[i]) == 1) {
			hit[i]++
			if ($0 ~ /\\$/) skipping = 1
			next
		}
		if (from != "" && index($0, from) == 1) {
			repls++
			while ((getline l < repl) > 0) print l
			close(repl)
			if ($0 ~ /\\$/) skipping = 1
			next
		}
		print
	}
	END {
		for (i = 1; i <= n; i++) if (o[i] != "") printf "omit\t%d\t%s\n", hit[i] + 0, o[i] > cnt
		printf "replaces\t%d\n", repls + 0 > cnt
	}' "$b.sh"
}

# block_plan checks one block the run will run, before any block runs:
# each omit of its marker takes exactly one line. It leaves in BLOCK_REPL how
# many lines the replacement took.
BLOCK_REPL=0
block_plan() { # <block base> <label>
	local b=$1 label=$2 cnt counts k n o
	cnt=$(mktemp)
	block_text "$b" "$cnt" >/dev/null
	counts=$(cat "$cnt")
	rm -f "$cnt"
	BLOCK_REPL=$(awk -F'\t' '$1 == "replaces" { print $2 }' <<<"$counts")
	while IFS=$'\t' read -r k n o; do
		[ "$k" = omit ] || continue
		[ "$n" = 1 ] || fail "[$label] the omit \"$o\" takes $n lines of the block, not one"
	done <<<"$counts"
}

run_block() { # <block base> <label>
	local b=$1 label=$2 wait t0 rc why first text b64 out err tmo t
	text=$(block_text "$b")
	first=$(head -n 1 <<<"$text")
	stage "$label: ${first:0:100}"
	while IFS= read -r t; do log "  | $t"; done <<<"$text"
	wait=$(directive "$b" wait | tail -n 1)
	tmo=$(directive "$b" timeout | tail -n 1)
	tmo=${tmo:-$BLOCK_TIMEOUT}
	b64=$(base64 -w0 <<<"$text")
	out=$(mktemp)
	err=$(mktemp)
	t0=$SECONDS
	while :; do
		rc=0
		rsh "cd $(q "$DIR") && printf %s $b64 | base64 -d > .tutorial-block &&
			env DNV_LANE_SUITE=$(q "$LS_SUITE") DNV_LANE_RUN=$(q "$LS_RUN") \
			timeout -k 10 $tmo bash -e .tutorial-block < /dev/null" >"$out" 2>"$err" || rc=$?
		why=""
		if [ "$rc" -ne 0 ]; then
			why="exit $rc"
		else
			why=$(checks_hold "$b" "$out") || true
		fi
		[ -n "$why" ] || break
		if [ -z "$wait" ] || [ $((SECONDS - t0)) -ge "$wait" ]; then
			sed 's/^/  > /' "$out" >&2
			sed 's/^/  ! /' "$err" >&2
			rm -f "$out" "$err"
			fail "[$label] $why${wait:+ after ${wait}s of runs}"
		fi
		sleep 1
	done
	sed 's/^/  > /' "$out" >&2
	sed 's/^/  ! /' "$err" >&2
	while IFS= read -r t; do
		SAVED_WORDS[$t]=$(awk 'NF { w = $1 } END { print w }' "$out")
	done < <(directive "$b" save)
	log "  ok in $((SECONDS - t0))s"
	rm -f "$out" "$err"
}

# run_doc walks the blocks of a parsed tutorial in order, from its first
# block through the last one of the section [last section] when one is
# named, which must exist: in mode plan it checks each block it would run
# (block_plan), and every block of the CSI tutorial for a marker; in mode
# run it runs them. A block with a skip directive is not run, and one with
# a replaces directive not in its own place (it ran inside the prelude).
PLAN_REPL=0
run_doc() { # <parse dir> <name> <plan|run> [last section]
	local pd=$1 name=$2 mode=$3 last=${4:-} b sec past=0
	for b in "$pd"/*.sh; do
		b=${b%.sh}
		sec=$(cat "$b.sec")
		if [ -n "$last" ]; then
			[ "$past" = 1 ] && [ "$sec" != "$last" ] && break
			[ "$sec" = "$last" ] && past=1
		fi
		if [ "$mode" = plan ] && [ "$name" = tutorial_csi.md ] && [ ! -f "$b.mk" ]; then
			fail "[$name, $sec] a block with no marker: a block of the CSI tutorial runs only when its marker lets it ($(head -n 1 "$b.sh"))"
		fi
		if has_word "$b" replaces; then
			[ "$mode" = plan ] ||
				log "--- [$name, $sec] ran in the prelude in place of the line that starts with \"$(directive "$b" replaces)\""
			continue
		fi
		if has_word "$b" skip; then
			[ "$mode" = plan ] || log "--- [$name, $sec] skipped: $(directive "$b" skip)"
			continue
		fi
		if [ "$mode" = plan ]; then
			block_plan "$b" "$name, $sec"
			PLAN_REPL=$((PLAN_REPL + BLOCK_REPL))
		else
			run_block "$b" "$name, $sec"
			panic_scan
		fi
	done
	[ -z "$last" ] || [ "$past" = 1 ] || fail "$name has no section \"$last\""
}

# csi_repl sets REPL_FROM and REPL_FILE from the CSI tutorial's block with a
# replaces directive.
csi_repl() {
	local b
	REPL_FROM="" REPL_FILE=""
	for b in "$PARSE"/csi/*.sh; do
		b=${b%.sh}
		REPL_FROM=$(directive "$b" replaces)
		[ -n "$REPL_FROM" ] && REPL_FILE=$b.sh && break
	done
	[ -n "$REPL_FROM" ] || fail "tutorial_csi.md has no block with a replaces directive"
}

# doc_names fails unless the tutorial names every text given: the
# identities by which the cleanup finds what the tutorial leaves.
doc_names() { # <doc> <text>...
	local doc=$1 t
	shift
	for t; do
		grep -qF -- "$t" "$doc" ||
			fail "${doc##*/} does not name \"$t\", by which the cleanup finds what it leaves"
	done
}

# plan checks every block the part will run before any runs (run_doc,
# mode plan): in the CSI part the replacement takes exactly one line of the
# prelude.
plan() {
	local t b
	stage "preflight: the plan of the run"
	doc_names "$AIO_DOC" "$TUT_HOST_NQN" "$TUT_SUBNQN" "--tr-addr 127.0.0.1 --tr-svc-id 8009" \
		"${TGT_RUN_DIRS[@]}"
	doc_names "$CSI_DOC" "$CSI_SUB_PREFIX" "/usr/local/bin/k3s-uninstall.sh"
	if [ "$PART" = all-in-one ]; then
		run_doc "$PARSE/aio" tutorial_all_in_one.md plan
	else
		t=0
		for b in "$PARSE"/csi/*.sh; do
			has_word "${b%.sh}" replaces && t=$((t + 1))
		done
		[ "$t" = 1 ] || fail "tutorial_csi.md has $t blocks with a replaces directive, not one"
		csi_repl
		PLAN_REPL=0
		run_doc "$PARSE/aio" tutorial_all_in_one.md plan "Cluster and nodes"
		[ "$PLAN_REPL" = 1 ] ||
			fail "the CSI tutorial's replaces \"$REPL_FROM\" takes $PLAN_REPL lines of the prelude, not one"
		REPL_FROM="" REPL_FILE=""
		run_doc "$PARSE/csi" tutorial_csi.md plan
	fi
	log "  every block the run will run passed the plan"
}

# ---------------------------------------------------------------------------
# The archive, the lane, preflight, setup, cleanup
# ---------------------------------------------------------------------------

# preflight_local checks this machine's tools and the tutorials' markers,
# and the archive when one is given.
preflight_local() {
	local t
	stage "preflight: this machine and the plan"
	for t in ssh rsync awk base64 tar git make go sha256sum mktemp curl flock realpath sort comm; do
		command -v "$t" >/dev/null || fail "this machine has no $t"
	done
	PARSE=$(mktemp -d)
	parse_doc "$AIO_DOC" "$PARSE/aio" || fail "the markers of tutorial_all_in_one.md do not parse"
	parse_doc "$CSI_DOC" "$PARSE/csi" || fail "the markers of tutorial_csi.md do not parse"
	log "  tutorial_all_in_one.md: $(find "$PARSE/aio" -name '*.sh' | wc -l) blocks;" \
		"tutorial_csi.md: $(find "$PARSE/csi" -name '*.sh' | wc -l) blocks"
	plan
}

# clone_drop removes the build's clone: the one this run made, or one an
# earlier run left, which carries the suite's mark in its git folder.
clone_drop() {
	[ -e "$CLONE_DIR" ] || return 0
	if [ "$CLONE_MADE" = 1 ] || [ -e "$CLONE_DIR/.git/dnv-tutorial-clone" ]; then
		rm -rf "$CLONE_DIR" || {
			log "WARNING: removing the clone $CLONE_DIR failed"
			return 1
		}
	fi
	CLONE_MADE=0
}

# tgt_current links the tree's product dnv_tgt again (make
# dataplane-release) when the file does not carry the version of HEAD, the
# version make release in the clone wants (scripts/check_release_tgt.sh),
# and the tree has no change to tracked files: a commit after the last link
# leaves the file stale. A tree with such changes would link a version with
# "-dirty", which no clone of HEAD carries, so there the file stays as it is
# and make release names what to do. A dnv_tgt --dnv-tgt names is never
# linked.
tgt_current() {
	local want
	[ "$DNV_TGT_GIVEN" = 0 ] || return 0
	want=$(git -C "$REPO_ROOT" describe --tags --always | head -n 1) ||
		fail "git describe of $REPO_ROOT failed"
	[ -n "$want" ] || fail "git describe of $REPO_ROOT printed nothing"
	# The version as dataplane/Makefile writes it into dnv_tgt.
	want=$(printf '%s' "$want" | tr -c 'A-Za-z0-9._+-' '_')
	if [ -f "$DNV_TGT_FILE" ] && grep -aqzxF -- "$want" "$DNV_TGT_FILE"; then
		log "  the product dnv_tgt carries HEAD's version $want"
		return 0
	fi
	if [ -n "$(git -C "$REPO_ROOT" status --porcelain --untracked-files=no)" ]; then
		log "  WARNING: the product dnv_tgt does not carry HEAD's version $want, and the tree has changes to tracked files: it is not linked again"
		return 0
	fi
	log "  make dataplane-release: the product dnv_tgt does not carry HEAD's version $want"
	make -C "$REPO_ROOT" dataplane-release >&2 ||
		fail "make dataplane-release failed (above): link the product dnv_tgt (after dataplane/scripts/bootstrap.sh --release-only), name one with --dnv-tgt, or give --archive"
}

# build_archive builds the release archive into a folder of the run's own on
# this machine (the release target refuses a git worktree, and the
# clone has no SPDK tree): a clone of HEAD, `make release` there with the
# fixed version and the tree's product dnv_tgt, linked again first when it is
# stale (tgt_current), the clone removed after.
build_archive() {
	local head tgt
	stage "setup: the release archive, built in a clone of HEAD"
	tgt_current
	[ -f "$DNV_TGT_FILE" ] ||
		fail "no product dnv_tgt at $DNV_TGT_FILE: link it with make dataplane-release (after dataplane/scripts/bootstrap.sh --release-only), name one with --dnv-tgt, or give --archive"
	tgt=$(realpath "$DNV_TGT_FILE") || fail "realpath $DNV_TGT_FILE failed"
	head=$(git -C "$REPO_ROOT" rev-parse HEAD) || fail "reading HEAD failed"
	if [ -n "$(git -C "$REPO_ROOT" status --porcelain --untracked-files=no)" ]; then
		log "  WARNING: the tree has changes to tracked files; the archive is built from HEAD ($head) alone, without them"
	fi
	if [ -e "$CLONE_DIR" ]; then
		[ -e "$CLONE_DIR/.git/dnv-tutorial-clone" ] ||
			fail "$CLONE_DIR exists and is no clone of this suite's: remove it, or set TUTORIAL_CLONE_DIR"
		log "  the clone an earlier run left at $CLONE_DIR goes first"
		clone_drop || fail "removing the earlier clone failed"
	fi
	CLONE_MADE=1
	git clone -q --no-local --no-checkout "$REPO_ROOT" "$CLONE_DIR" >&2 ||
		fail "git clone --no-local $REPO_ROOT $CLONE_DIR failed"
	touch "$CLONE_DIR/.git/dnv-tutorial-clone" || fail "marking the clone failed"
	git -C "$CLONE_DIR" checkout -q --detach "$head" >&2 || fail "checking out $head in the clone failed"
	RELEASE_TMP=$(mktemp -d)
	log "  make release VERSION=$RELEASE_VERSION DNV_TGT=$tgt (in $CLONE_DIR)"
	make -C "$CLONE_DIR" release VERSION="$RELEASE_VERSION" DNV_TGT="$tgt" RELEASE_OUT="$RELEASE_TMP" >&2 ||
		fail "make release failed in the clone (above)"
	clone_drop || fail "removing the clone failed"
	ARCHIVE=$RELEASE_TMP/dnv-$RELEASE_VERSION-linux-amd64.tar.gz
}

# archive_check reads the archive: its folder, the files the tutorials run
# from it, and THIRD_PARTY_NOTICES, the license notices of the code linked
# into dnv_tgt.
archive_check() {
	local list f
	[ -f "$ARCHIVE" ] || fail "no archive $ARCHIVE"
	list=$(tar -tzf "$ARCHIVE") || fail "listing $ARCHIVE failed"
	DIR_NAME=$(awk -F/ 'NR == 1 { print $1 }' <<<"$list")
	[ -n "$DIR_NAME" ] || fail "$ARCHIVE holds no folder"
	for f in dnv_tgt dnv-agent dnv-gateway dnv-worker dnv-cdc dnvctl dnv-csi \
		deploy/dnv/dnv-node-prep.sh deploy/dnv/dnv-tgt-dn.json deploy/dnv/dnv-tgt-cn.json \
		deploy/Dockerfile deploy/controller.yaml; do
		grep -qxF "$DIR_NAME/$f" <<<"$list" ||
			fail "$ARCHIVE holds no $DIR_NAME/$f: no release of the SPDK data plane"
	done
	grep -qxF "$DIR_NAME/THIRD_PARTY_NOTICES" <<<"$list" ||
		fail "$ARCHIVE holds no $DIR_NAME/THIRD_PARTY_NOTICES, the license notices of the code linked into dnv_tgt: made by a release recipe that does not copy them"
	log "  the archive $ARCHIVE: the folder $DIR_NAME"
}

# lane_up takes the lane (lanesuite.sh): lanelib's settings and exit
# handler, then this suite's handler in its place, the lane's lock, the run
# folder with lanesuite's helper and this suite's.
lane_up() {
	stage "the lane: its lock and the run folder"
	ls_init "$DEST"
	LANE_UP=1
	trap tut_on_exit EXIT
	SAVED=$DNV_VM_DIR/$LS_SUITE-saved
	lane_lock
	lane_sudo mkdir -p "$LANE_DIR" || fail "making $LANE_DIR on the lane failed"
	lane_copy "$LANE_DIR" "$LANE_LOCAL/lanesuite_lane.sh" || fail "copying lanesuite's helper to the lane failed"
	LS_ON_LANE=1
	LS_USER=$(lane_run id -un) || fail "reading the ssh user's name on the lane failed"
	helper_text >"$LANE_LOCAL/tutorial_lane.sh"
	lane_copy "$LANE_DIR" "$LANE_LOCAL/tutorial_lane.sh" || fail "copying the suite's helper to the lane failed"
	TUT_HELPER=$LANE_DIR/tutorial_lane.sh
	log "  the lane $LANE, the run folder $LANE_DIR, the save $SAVED"
}

preflight_lane() {
	local line pkg
	local ports=("${PORTS[@]}") pkgs=("${AIO_PKGS[@]}")
	stage "preflight: the lane $LANE holds none of the tutorials' state"
	ls_sweep || fail "what an earlier run of $LS_SUITE left does not go (above)"
	line=$(helper tools bash base64 timeout tar ss systemctl dpkg-query apt-get ip) ||
		fail "reading the lane's tools failed"
	[ -z "$line" ] || fail "the lane lacks: ${line//$'\n'/ }"
	panic_plant
	if [ "$PART" = csi ]; then
		ports+=("${CSI_PORTS[@]}")
		pkgs+=("${CSI_PKGS[@]}")
		line=$(helper tools curl) || fail "reading the lane's tools failed"
		[ -z "$line" ] || fail "the lane lacks: ${line//$'\n'/ }"
	fi
	line=$(helper preflight "${ports[@]}") || fail "reading the lane's state failed"
	[ -z "$line" ] || fail "the lane holds: ${line//$'\n'/ }; put it back with --cleanup-only, or remove what another left"
	for pkg in "${pkgs[@]}"; do
		log "  $pkg: $(helper pkgver "$pkg")"
	done
}

# k3s_seed puts on the lane what the cache (K3S_CACHE) holds of the k3s the
# CSI tutorial installs: the binary of the release its install command names
# and the archives of the sidecar images the driver's manifests name; it
# logs each file it put and each the cache lacks.
k3s_seed() {
	local ver r f files=()
	ver=$(grep -o 'INSTALL_K3S_VERSION=[^ ]*' "$CSI_DOC" | head -n 1)
	ver=${ver#*=}
	if [ -n "$ver" ] && [ -f "$K3S_CACHE/k3s-$ver/k3s" ]; then
		files+=("$K3S_CACHE/k3s-$ver/k3s")
	else
		log "  the cache holds no k3s binary of the release the tutorial names (${ver:-none}): the installer downloads it"
	fi
	while read -r r; do
		f=$K3S_CACHE/csi-images/$(printf '%s' "$r" | tr '/:' '__').tar
		if [ -f "$f" ]; then
			files+=("$f")
		else
			log "  the cache holds no archive of $r: k3s pulls it"
		fi
	done < <(awk '/image: registry.k8s.io/ { print $2 }' "$REPO_ROOT/deploy/controller.yaml" \
		"$REPO_ROOT/deploy/node.yaml" | sort -u)
	[ "${#files[@]}" -gt 0 ] || return 0
	lane_copy "$LANE_DIR" "${files[@]}" || fail "copying the cache's k3s files to the lane failed"
	helper k3s_seed "$LANE_DIR" "${files[@]##*/}" >&2 || fail "putting the cache's k3s files in place on the lane failed"
}

setup() {
	stage "setup: save the lane's state, unpack the archive, put etcd beside the programs"
	SAVE_DONE=1
	helper save "$PART" "$LANE_DIR" >&2 || fail "saving the lane's state failed"
	if [ "$PART" = csi ]; then
		helper k3s_mark || fail "writing the mark of the k3s the CSI part installs failed"
		k3s_seed
	fi
	lane_copy "$LANE_DIR" "$ARCHIVE" "$ETCD_BIN" || fail "copying the archive and etcd to the lane failed"
	ls_helper mkdir "$LANE_DIR/tut" "$LS_USER" || fail "making the folder of the release on the lane failed"
	DIR=$LANE_DIR/tut/$DIR_NAME
	rsh "tar -xzf $(q "$LANE_DIR/${ARCHIVE##*/}") -C $(q "$LANE_DIR/tut") && cp $(q "$LANE_DIR/etcd") $(q "$DIR/etcd")" ||
		fail "unpacking the archive on the lane failed"
	SETUP_DONE=1
	log "  the release folder: $DIR"
}

# cleanup puts the lane back: the k3s this suite's mark names removed, the
# tutorials' leftovers taken down (the helper's wipe), what setup saved
# restored and the save removed, but for a save whose restore failed, which
# stays for a --cleanup-only. It fails when any step of it failed or
# anything is left.
cleanup() {
	local bad=0 left out t
	stage "cleanup: put the lane back"
	if [ "$LANE_UP" != 1 ] || [ "$LANE_HELD" != 1 ]; then
		log "WARNING: the lane is not held: nothing done"
		return 1
	fi
	out=$(helper k3s_remove "$LANE_DIR/k3s-uninstall.log") || {
		log "WARNING: removing k3s failed: $out"
		bad=1
	}
	log "  $out"
	left=$(helper wipe) || left="the wipe failed"
	[ -z "$left" ] || {
		log "WARNING: left after the wipe: ${left//$'\n'/ }"
		bad=1
	}
	t=$(helper saved_state) || t=unread
	case $t in
	complete)
		if helper restore >&2; then
			helper drop_saved || bad=1
		else
			log "WARNING: restoring the lane's state failed (the steps above);" \
				"the save stays in $SAVED: run --cleanup-only to put the lane back"
			bad=1
		fi
		;;
	incomplete)
		log "  the save did not complete: no block ran, nothing to put back"
		helper drop_saved || bad=1
		;;
	none) ;;
	*)
		log "WARNING: reading what the save kept failed: nothing restored"
		bad=1
		;;
	esac
	clone_drop || bad=1
	return "$bad"
}

# lane_done ends the lane's part of a run that has no failure to report: the
# teardown of lanesuite (nothing of the suite's mark left, no kernel
# controller of its lane identities, no table) and lanelib's release (the
# pool given back, the logs fetched, the run folder removed, no SPDK process
# and no hugepage left), so that PASS is printed only once the lane is
# clean. The exit handler's own teardown then has nothing to do.
lane_done() {
	local rc=0
	ls_teardown || rc=1
	LS_ON_LANE=0
	lane_release || rc=1
	return "$rc"
}

# diagnostics prints, on the failure path, what the logs and the lane show:
# the crash lines, the tail of each log of the release folder, both dnv_tgt
# processes' listings and the helper's view of the lane. It never fails.
diagnostics() {
	local s
	log ""
	log "########## diagnostics (tutorial_integtest.md, Cleanup) ##########"
	panic_dump
	rsh "cd $(q "$DIR") 2>/dev/null && for f in *.log; do echo \"--- \$f\"; tail -n 30 \"\$f\"; done" >&2 || true
	for s in /run/dnv-tgt-dn/tgt.sock /run/dnv-tgt-cn/tgt.sock; do
		log "--- the listing of the dnv_tgt on $s"
		ls_helper listing "$s" >&2 2>&1 || true
	done
	helper diag >&2 || true
}

tut_on_exit() {
	local rc=$? failed=$STAGE
	set +e
	trap - EXIT
	trap '' INT TERM HUP PIPE
	printf '\n' >&2 2>/dev/null || exec >/dev/null 2>&1
	if [ "$CLEANUP_ONLY" = 1 ]; then
		if [ "$rc" = 0 ]; then
			if lane_done; then log "" && log "PASS"; else rc=1 && log "LANE NOT CLEAN"; fi
		fi
	elif [ "$rc" = 0 ]; then
		if cleanup && lane_done; then
			log ""
			log "PASS"
		else
			log "LANE NOT CLEAN"
			rc=1
		fi
	else
		[ "$SETUP_DONE" != 1 ] || diagnostics
		# A run that failed before it saved the lane's state has changed
		# nothing on the lane but its run folder, which lanelib's release
		# removes.
		if [ "$SAVE_DONE" = 1 ]; then
			cleanup || log "LANE NOT CLEAN"
			log ""
			log "the lane is put back; failing stage '$failed'"
		else
			clone_drop
			log ""
			log "the lane was not changed; failing stage '$failed'"
		fi
	fi
	[ -z "$PARSE" ] || rm -rf "$PARSE"
	[ -z "$RELEASE_TMP" ] || rm -rf "$RELEASE_TMP"
	if [ "$LANE_UP" = 1 ]; then
		(exit "$rc")
		ls_on_exit
	fi
	exit "$rc"
}

# teardown_read reads the lane after the tutorial's own teardown and before
# the suite's cleanup touches it (the helper's after): anything the
# teardown left that the tutorial says it removes fails the run.
teardown_read() {
	local left
	stage "the lane after the tutorial's teardown"
	left=$(helper after "$PART") || fail "reading the lane after the teardown failed"
	[ -z "$left" ] || fail "the tutorial's teardown left: ${left//$'\n'/ }"
	log "  nothing left that the tutorial's teardown removes"
}

trap tut_on_exit EXIT
# A SIGTERM, SIGINT or SIGHUP that stops the run before its exit handler
# makes it exit non-zero and never with a PASS (e2e_integtest.md, E2E6);
# lanelib's own traps, which ls_init sets, do the same.
trap 'exit 143' TERM
trap 'exit 130' INT
trap 'trap "" HUP; exit 129' HUP

if [ "$CLEANUP_ONLY" = 1 ]; then
	stage "cleanup-only"
	lane_up
	cleanup || fail "the lane is not clean"
	ls_sweep || fail "what an earlier run of $LS_SUITE left does not go (above)"
	exit 0
fi

DIR_NAME=""
preflight_local
if [ -n "$ARCHIVE" ]; then
	stage "setup: the archive $ARCHIVE"
else
	build_archive
fi
archive_check
# shellcheck source=fetch_etcd.sh
. "$REPO_ROOT/integtest/fetch_etcd.sh"
fetch_etcd >/dev/null
ETCD_BIN=$ETCD_CACHE_DIR/$ETCD_DIST/etcd

lane_up
preflight_lane
setup
if [ "$PART" = all-in-one ]; then
	run_doc "$PARSE/aio" tutorial_all_in_one.md run
else
	# The prelude: the all-in-one tutorial through "Cluster and nodes", the
	# gateway started by the CSI tutorial's command instead.
	csi_repl
	run_doc "$PARSE/aio" tutorial_all_in_one.md run "Cluster and nodes"
	REPL_FROM="" REPL_FILE=""
	run_doc "$PARSE/csi" tutorial_csi.md run
	# The driver ran in the CSI part, so a read that never found one of
	# its logs read nothing (panic_scan).
	[ "$PANIC_LOGS_READ" -ge 1 ] || {
		STAGE="the crash scan of the CSI part"
		fail "the crash scan read no log of the driver's containers in the whole run"
	}
fi
teardown_read

#!/usr/bin/env bash
# shellcheck disable=SC2016 # jq filters and the scripts run on the lane keep their own $ words
# csi_test.sh — the Kubernetes suite of csi.md (Integration test plan), on
# the lane, the one test machine that plays every role: a single-node k3s
# runs there for the run, the dnv control plane and nodes run beside it as
# processes, and the CSI driver is deployed from deploy/'s manifests, with
# the image podman builds on the lane from deploy/Dockerfile.
#
#   bash integtest/csi_test.sh --lane \
#     --cp L --cn L --cn L [--cn L] --dn L --dn L [--dn L ...] --host L [--host L]
#
#   optional: [--only <case>] [--csi-local] [--cleanup-only] [--no-stage]
#             [--slice-cnt N]
#
# L is the lane's ssh destination (a host of the ssh configuration, or
# user@host); every role flag names it, and it is never an address a
# process binds or a record names: each role has a loopback address of its
# own (integtest/lanesuite.sh). The suite uses the roles cp0, cn0, cn1, dn0,
# dn1 and host0; other role flags are accepted and unused. --slice-cnt is
# accepted and ignored, as a volume's pool has one slice. --no-stage deploys
# the data plane's stage as it is, without make -C dataplane stage.
#
# The two forms:
#   k3s (the default)  the cases on a single-node k3s, K3S_VERSION, which
#                      get.k3s.io's installer installs from the release's
#                      binary that integtest/bin/cache keeps, with traefik,
#                      servicelb and metrics-server off, installed at the
#                      run's start and removed with
#                      /usr/local/bin/k3s-uninstall.sh at its end, also when it
#                      fails; the build host must then still reach the lane by
#                      ssh, or the run fails. Cases, in order: volume failover
#                      restart detach unstage many fill sanity.
#   --csi-local        no Kubernetes: the two plugins run as processes on the
#                      lane, and the suite makes the calls Kubernetes would make
#                      through their sockets (its CSI caller, csicall), for a
#                      lane where k3s cannot run. Cases, in order: volume
#                      failover detach fill sanity; restart, unstage and many
#                      need the kubelet, and are not run in this form.
# Not run on the lane in either form: k8s (the floor of three Kubernetes
# machines; the run's import of the image and the driver's pods running from
# it stand for its one machine), policy (every dnv program binds a loopback
# address of the lane, which no pod's own network reaches, so a policy has
# nothing to close) and machine (the loss of the controller copy's machine
# needs a second Kubernetes node). On one node, a case's second pod runs on
# the node of the first, after the volume has been let go of: unstaged,
# its paths dropped and detached.
#
# The topology (integtest/lanesuite.sh's roles): cp0 runs etcd, the gateway,
# the worker and the cdc as the ssh user, and in the csi-local form the
# controller plugin; cn0 and cn1 are each a controller node machine, its
# CN-role dnv_tgt and its cn agent; dn0 and dn1 are each a disk node machine,
# its DN-role dnv_tgt and three dn agents on image files of their own, each
# agent a location of its own, so that a pool of three legs a group places;
# host0 is the lane's kernel NVMe/TCP host, the Kubernetes node, whose host
# NQN and host id (lanesuite.sh's ls_host_nqn) are files of the run that the
# node plugin reads as /etc/nvme, so that every kernel controller the driver
# makes is the suite's. The controller plugin's pod runs on the node's own
# network, as one copy: the gateway's loopback address is reached from there
# alone, and two copies would take one probe port.
#
# The lane is taken, staged and given back by integtest/lanesuite.sh and
# lanelib.sh. At the end, also on a failure or a signal, the run's k3s is
# removed and nvme-cli's autoconnect, which the run masks, unmasked; then
# every process of the suite is stopped, its kernel controllers disconnected,
# each dnv_tgt stopped and checked (exit status 0, no sanitizer or
# failed-assert line), the suite's nftables table deleted, the hugepage pool
# given back and the logs fetched into integtest/bin/lane/csi-<run>/
# (LANE_LOGS=...). A failing run prints its diagnostics first.
#
# Never from this suite: nvme disconnect-all, an unload of a module, tc on
# the loopback, a pkill by pattern, the removal of a k3s it did not install.
#
# Exit status: 0 when every case passed and the lane is left clean; 1 when a
# case failed or something was left; 2 on wrong use; 75 when the lane stays
# in use by another run.
#
# Spec: csi.md (Integration test plan); the lane: dataplane.md, The lane
# harness.

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
BIN_DIR=$REPO_ROOT/integtest/bin
DEPLOY_DIR=$REPO_ROOT/deploy
WORKERCTL_BIN=$BIN_DIR/workerctl
# csi-sanity, the upstream conformance test, built once into integtest/bin
# from its pinned module in a module of its own, so the tree's go.mod never
# carries it.
SANITY_BIN=$BIN_DIR/csi-sanity
SANITY_MODULE=github.com/kubernetes-csi/csi-test/v5
SANITY_VERSION=v5.6.0

# The pinned etcd release and its download come from the shared file.
# shellcheck source=fetch_etcd.sh
. "$REPO_ROOT/integtest/fetch_etcd.sh"

LANE_PROG=csi_test.sh
LANE_SUITE=csi
# shellcheck source=lanesuite.sh
. "$REPO_ROOT/integtest/lanesuite.sh"

# ---------------------------------------------------------------------------
# Constants (csi.md, Topology and parameters)
# ---------------------------------------------------------------------------

# The k3s release the suite installs, its installer, and the server's flags:
# the components no case uses off.
K3S_VERSION=v1.37.1+k3s1
K3S_INSTALL_URL=https://get.k3s.io
K3S_SERVER_FLAGS=(--disable traefik --disable servicelb --disable metrics-server)
K3S=/usr/local/bin/k3s
# The k3s binary of the release, as the installer would download it, and its
# sha256 as the release's sha256sum-amd64.txt gives it: fetched once into
# integtest/bin/cache and checked there (fetch_k3s), then shipped to the lane
# with the run's files, where the installer runs with
# INSTALL_K3S_SKIP_DOWNLOAD, so that a run does not wait on the release's
# download.
K3S_BIN_URL=https://github.com/k3s-io/k3s/releases/download/${K3S_VERSION//+/%2B}/k3s
K3S_BIN_SHA256=92b94582eb7b34a8cf532e6006842b9ed215a6783cf56a3dd6271fd35243b2c0
K3S_CACHE_BIN=$BIN_DIR/cache/k3s-$K3S_VERSION/k3s
# The ports a k3s server takes on every address of the lane, which shares its
# network with the build host: one already taken stops the run before the
# install.
K3S_PORTS=(6443 6444 10248 10249 10250 10256 10257 10258 10259)

# The driver as the manifests deploy it, its namespace, its image (read from
# the controller manifest, so the suite and the manifests agree) and the
# sidecar images the manifests name, which the deploy pulls first.
DRIVER_NAME=csi.dnv.io
DRIVER_NS=dnv-csi
TEST_NS=dnv-csi-test
IMAGE=$(awk '/image: dnv-csi:/ {print $2; exit}' "$DEPLOY_DIR/controller.yaml")
IMAGE_REF=docker.io/library/$IMAGE
SIDECARS=$(awk '/image: registry.k8s.io/ {print $2}' "$DEPLOY_DIR/controller.yaml" "$DEPLOY_DIR/node.yaml" |
	sort -u | tr '\n' ' ')
# The sidecar images once pulled: one archive each of the node's platform
# (k3s ctr images export), kept in integtest/bin/cache and imported into a
# later run's k3s instead of pulled again; an image the cache lacks is
# pulled, then exported and kept (image_file names its archive).
IMAGE_CACHE=$BIN_DIR/cache/csi-images
# The cases' storage classes: the suite's cluster, two cntlrs, and two legs
# a group, ext4 by default; the same with xfs; and one leg and three legs a
# group, which the many case mixes with the first.
SC_NAME=dnv-csi-it
SC_XFS=dnv-csi-it-xfs
SC_LEGS1=dnv-csi-it-legs1
SC_LEGS3=dnv-csi-it-legs3
# The node selector by which the restart case keeps the node plugin off the
# one node: a label no node carries.
AWAY_LABEL=dnv.io/csi-suite-away
# The driver's own prefix of every subsystem NQN it makes (csi/naming.go).
NQN_CSI=nqn.2024-01.io.dnv.csi:

# The roles (integtest/lanesuite.sh): their addresses, folders, process groups
# and dnv_tgt core masks and sizes are lanesuite.sh's.
CP_ROLE=cp0
CN_ROLES=(cn0 cn1)
DN_ROLES=(dn0 dn1)
HOST_ROLE=host0
# The dn agents of each disk node machine, and each one's image file, GiB:
# sparse, allocated as the pools write.
DN_AGENTS=3
DISK_GIB=8
CP_ADDR=${LS_ADDR[$CP_ROLE]}
# The control plane's ports, in cp0's block; a port of cp0's address no cdc
# listens on, which the failover case puts in the controller plugin's cdc
# list, so that every attach's publish context names a dead cdc, which the
# node plugin must not follow (csi.md CSI15).
ETCD_CLIENT_PORT=$(ls_port "$CP_ROLE" 0)
ETCD_PEER_PORT=$(ls_port "$CP_ROLE" 1)
GW_PORT=$(ls_port "$CP_ROLE" 2)
CDC_PORT=$(ls_port "$CP_ROLE" 3)
DEAD_CDC_PORT=$(ls_port "$CP_ROLE" 9)
# An agent's ports in its role's block: agent I's gRPC endpoint at slot
# GRPC_SLOT+I, its NVMe/TCP listener at slot TR_SLOT+I.
GRPC_SLOT=0
TR_SLOT=20

ETCD_NAME=dnv-csi-it
CLUSTER=csi
# 64 MiB extents, so that a small volume costs few.
EXTENT_SIZE=67108864
WORKER_ROLES=dn,cn,sp
VOTE_INTERVAL=2
VOTE_GRACE=6
# What a disk node's dnv_tgt holds between the cases: each agent's disk bdev,
# its blk4k adapter where it has one, and its store, dnv-<cluster>-<dn>-dk,
# -da and dnv-<cluster>-<dn>; a side lvol or a leg subsystem left is a
# volume's.
DN_KEEP_RE='^dnv-[0-9a-f]{16}-[0-9a-f]{16}(-dk|-da)?$'
# The suite's processes that run between the cases (ls_proc_residue).
PROC_KEEP_RE='^(cp0/(etcd|gateway|worker|cdc|ctl[0-9]+)|(cn|dn)[0-9]+/(tgt|agent[0-9]*)|host0/node[0-9]*)$'
# The hugepage pool once the lane is taken: the dnv_tgt processes' -s sizes
# and this margin, in 2 MiB pages, so that k3s and the image build have the
# rest of the machine's memory.
HP_MARGIN_PAGES=512

# Timeouts, in seconds. Every bound on a failover's or a detach's duration is
# an "eventually" bound; the pauses are measured and logged (pause_s).
POLL_S=2
WAIT_K3S_INSTALL=900
WAIT_K3S_UNINSTALL=600
WAIT_IMAGE=1800
WAIT_NODES=300
WAIT_SYSTEM=300
WAIT_SHORT=15
WAIT_DEVICE=60
WAIT_CP_READY=60
WAIT_AGENT=60
WAIT_PROVISION=300
WAIT_ROLLOUT=600 # the sidecar images are pulled at the run's start
WAIT_PVC=300
WAIT_CAPACITY=180 # the provisioner polls the capacity every minute
WAIT_POD=300
WAIT_DRAIN=300
WAIT_FAILOVER=300
WAIT_LEASE=120
# How long the node may keep its path to a failed-over primary once the
# primary has moved: the cdc's change notice starts the node plugin's pass at
# once (csi.md CSI15).
WAIT_PATH_DROP=120
# How long the node may take to hold a path to every cntlr of a volume once
# its pod runs: a cntlr that refused the stage's connect is connected by a
# later pass of the node plugin, whose retry doubles up to 30 s.
WAIT_PATHS_UP=120
# How long a node plugin that comes back after a failover it missed may take
# to drop the old primary's path: its first pass runs at its start, and its
# timer, which would otherwise find the change, is 30 s away (csi.md CSI15).
RESTART_DROP=20
# How long a detach may take once the worker goes on.
WAIT_DETACH=300
# How long the detach case keeps the worker stopped once the detach has
# taken the node off the list: longer than two calls of Kubernetes' attacher,
# whose deadline is 15 s, so that the detach is seen to wait through a
# repeat.
HOLD_CUT=40
# The csi-local form's detach call while the worker is stopped: its own
# deadline, which it must run into.
DETACH_CALL_S=20
# The unstage case: the kubelet bounds an unstage call at two minutes and
# tries again; once the cut goes, a path reconnects within the kernel's
# reconnect delay, and the kubelet's waits between tries reach about two
# minutes.
WAIT_UNSTAGE_HOLD=300
WAIT_UNSTAGE_END=300
# The unstage case's copy of the node's mounts ends by itself after this.
COPY_LIMIT=900
WAIT_NS_GONE=300
WAIT_HOST_CLEAN=180
# The fill case's volume (csi.md, The cases): 4 GiB, which keeps what the fill
# writes into the disk nodes' image files to 8 GiB through two legs, and the
# bound on its fio run, the write of the whole device and the read back.
FILL_SIZE=4Gi
FILL_BYTES=4294967296
WAIT_FILL=2400
# How long a grow of the fill's pool may take to land once a pass of the
# fill has met the store's end.
WAIT_GROW=300
SANITY_TIMEOUT=2400
# The free space the run needs on the lane's file system of the run folder,
# GiB, with the fill case and without it.
FREE_FILL_GIB=12
FREE_GIB=6
CTL_TIMEOUT=30
# A CSI call of the csi-local form: an attach or a detach waits up to two
# minutes for the primary (csi.md CSI10), a stage for the volume's device.
CALL_TIMEOUT=200

CASES_K8S=(volume failover restart detach unstage many fill sanity)
CASES_LOCAL=(volume failover detach fill sanity)
# The many case's claims: their classes and the legs a group each pool has.
MANY_CLASSES=("$SC_LEGS1" "$SC_NAME" "$SC_LEGS3" "$SC_NAME")
MANY_LEGS=(1 2 3 2)

# ---------------------------------------------------------------------------
# State
# ---------------------------------------------------------------------------

FORM=k8s
ONLY=""
CLEANUP_ONLY=0
SLICE_CNT=1
LANE_DEST=""
STAGE=startup
TRACE=-
CASE=-
JQ=""
CTL_RC=""
CTL_ERR=""
CTL_OUT=""
CALL_RC=""
CALL_OUT=""
WAIT_DETAIL=""
CAPACITY_SEEN=""
ETCD_MAX_TXN_OPS=""
ETCD_MAX_REQUEST_BYTES=""
CSI_HELPER=""
CSI_ON_LANE=0
# The run's own output, which the exit handler writes to whatever command
# the run ended in.
CSI_STDOUT=1
CSI_STDERR=2
K3S_TRIED=0
DRIVER_UP=0
NODE=""
HOST_NQN=""
NODE_ID_DIR=""
CTL_SOCK=""
NODE_SOCK=""
CTL_N=0
CTL_NAME=""
NODE_N=0
NODE_NAME=""
PROC_N=0
FIO_OUT=""
FIO_RC=""
FIO_LOG=""
WORKER_STOPPED=0
STOPPED_AGENTS=()
RUN_CASES=()
declare -A VOL_ID=() VOL_CTX=() VOL_CAP=() PUB_CTX=()

# ---------------------------------------------------------------------------
# Logging, assertions, failure handling (shapes from integtest/e2e/lib.sh)
# ---------------------------------------------------------------------------

log() { echo "$*" >&2; }

stage() { # <nn> <text>
	STAGE="$CASE: $2"
	TRACE="it-csi-$CASE-$1"
	log ""
	log "=== $CASE: $2   [trace_id $TRACE]"
}

# csi_die prints the lines the runner reads and ends the run. die calls it;
# lane_init sources the data plane's common.sh, whose own die would take the
# name, so main defines die again after ls_init (define_die).
csi_die() {
	log ""
	log "FAILED at stage '$STAGE' (trace_id $TRACE)"
	log "  $*"
	exit 1
}
define_die() { die() { csi_die "$@"; }; }
define_die

assert_eq() { [[ $1 == "$2" ]] || die "$3: got '$1', want '$2'"; }
assert_ge() {
	if ! [[ $1 =~ ^[0-9]+$ ]] || (($1 < $2)); then die "$3: got '$1', want >= $2"; fi
}

jq_of() { printf '%s' "$1" | "$JQ" -r "$2"; }

assert_field() { # <json> <filter> <want> <label>
	assert_eq "$(jq_of "$1" "$2")" "$3" "$4"
}

assert_parses() { # <json> <label>
	printf '%s' "$1" | "$JQ" -e . > /dev/null 2>&1 ||
		die "$2: stdout is not one parseable JSON document: '$1'"
}

# kv_of prints the value of KEY in KEY=VALUE lines.
kv_of() { printf '%s\n' "$1" | awk -F= -v k="$2" '$1 == k { sub(/^[^=]*=/, ""); print; exit }'; }

# wait_until polls a command until it succeeds; a command may set
# WAIT_DETAIL, which the timeout's message names.
wait_until() { # <secs> <label> <cmd…>
	local secs=$1 label=$2 end
	shift 2
	end=$((SECONDS + secs))
	WAIT_DETAIL=""
	until "$@"; do
		((SECONDS < end)) || die "timed out after ${secs}s waiting for: $label${WAIT_DETAIL:+ ($WAIT_DETAIL)}"
		sleep "$POLL_S"
	done
}

need_local() {
	local t
	for t; do
		command -v "$t" > /dev/null 2>&1 || die "missing on this machine: $t"
	done
}

resolve_jq() {
	if command -v jq > /dev/null 2>&1; then
		JQ=jq
		return
	fi
	JQ=$BIN_DIR/gojq
	[[ -x $JQ ]] || GOBIN=$BIN_DIR GOFLAGS=-mod=mod \
		go install github.com/itchyny/gojq/cmd/gojq@v0.12.17 >&2 ||
		die "missing: jq on this machine, and building gojq failed"
	log "  the JSON parser: $JQ (no system jq)"
}

# ---------------------------------------------------------------------------
# Arguments
# ---------------------------------------------------------------------------

usage() {
	awk 'NR >= 3 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0" >&2
	exit 2
}

usage_err() {
	log "$LANE_PROG: $*"
	log "(--help for the usage)"
	exit 2
}

parse_args() {
	local cp="" lane=0 n_cn=0 n_dn=0 n_host=0 c ok
	local -a dests=()
	while (($#)); do
		case $1 in
		--lane) lane=1; shift ;;
		--cp | --cn | --dn | --host | --only | --slice-cnt)
			(($# >= 2)) || usage_err "$1 needs a value"
			case $1 in
			--cp) cp=$2 ;;
			--cn) n_cn=$((n_cn + 1)); dests+=("--cn $2") ;;
			--dn) n_dn=$((n_dn + 1)); dests+=("--dn $2") ;;
			--host) n_host=$((n_host + 1)); dests+=("--host $2") ;;
			--only) ONLY=$2 ;;
			--slice-cnt)
				[[ $2 =~ ^[1-9][0-9]*$ ]] || usage_err "--slice-cnt: '$2' is no count"
				SLICE_CNT=$2
				;;
			esac
			shift 2
			;;
		--csi-local) FORM=local; shift ;;
		--cleanup-only) CLEANUP_ONLY=1; shift ;;
		--no-stage) export LANE_NO_STAGE=1; shift ;;
		-h | --help) usage ;;
		*) usage_err "unknown argument '$1'" ;;
		esac
	done
	((lane)) || usage_err "this build runs the suite on the lane alone: give --lane (integtest/runner-lane.conf)"
	[[ -n $cp ]] || usage_err "--cp is required"
	for c in "${dests[@]}"; do
		[[ ${c#* } == "$cp" ]] || usage_err "every role flag names the one lane: --cp names '$cp', ${c%% *} '${c#* }'"
	done
	((n_cn >= ${#CN_ROLES[@]})) || usage_err "at least ${#CN_ROLES[@]} --cn (the suite uses ${CN_ROLES[*]})"
	((n_dn >= ${#DN_ROLES[@]})) || usage_err "at least ${#DN_ROLES[@]} --dn (the suite uses ${DN_ROLES[*]})"
	((n_host >= 1)) || usage_err "at least one --host (the suite uses $HOST_ROLE)"
	[[ $cp != -* && $cp != *[[:space:]]* ]] || usage_err "'$cp' is no ssh destination"
	LANE_DEST=$cp
	if [[ -n $ONLY ]]; then
		ok=0
		if [[ $FORM == k8s ]]; then
			for c in "${CASES_K8S[@]}"; do [[ $c != "$ONLY" ]] || ok=1; done
			((ok)) || usage_err "--only $ONLY: the cases are ${CASES_K8S[*]}"
		else
			for c in "${CASES_LOCAL[@]}"; do [[ $c != "$ONLY" ]] || ok=1; done
			((ok)) || usage_err "--only $ONLY: the cases of the csi-local form are ${CASES_LOCAL[*]}"
		fi
	fi
}

# ---------------------------------------------------------------------------
# The lane side: the suite's helper, run as root in the run folder
# ---------------------------------------------------------------------------

CSI_LANE_TEXT=$(
	cat << 'CSI_LANE_EOF'
# shellcheck shell=bash
# csi_lane.sh — integtest/csi_test.sh's commands on the lane, run as root:
# bash csi_lane.sh <command> <arg>...
set -u
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C
[[ -e /etc/dnv-test-vm ]] || { echo "no marker /etc/dnv-test-vm: nothing done" >&2; exit 1; }
K3S=/usr/local/bin/k3s
# The mark of the k3s a suite installed, holding the suite's name: a k3s
# without it, or with another suite's, is never removed here.
K3S_MARK=/etc/dnv-lane-k3s.owner
# The mark of the suite that masked nvme-cli's autoconnect, which that suite
# alone unmasks; a mask without it was there before and stays.
AUTO_MARK=/etc/dnv-lane-autoconnect.owner
AUTO_UNITS=(nvmf-connect@.service nvmf-connect.target)
# The kernel settings a k3s changes when it starts and its uninstall leaves
# as they are: the kubelet's (protect-kernel-defaults is off in k3s), and
# kube-proxy's and flannel's, kernel-wide or in the network namespace the
# lane shares with the build host. k3s_install records them, beside the mark,
# before the installer runs; k3s_uninstall writes them back after the
# uninstall script. A key the kernel does not have reads "absent".
K3S_SYSCTLS=(kernel.panic kernel.panic_on_oops vm.overcommit_memory vm.panic_on_oom
	kernel.keys.root_maxkeys kernel.keys.root_maxbytes net.ipv4.ip_forward
	net.ipv4.conf.all.route_localnet net.bridge.bridge-nf-call-iptables
	net.bridge.bridge-nf-call-ip6tables net.netfilter.nf_conntrack_max
	net.netfilter.nf_conntrack_tcp_timeout_established
	net.netfilter.nf_conntrack_tcp_timeout_close_wait)
K3S_SYSCTL_REC=/etc/dnv-lane-k3s.sysctl
# The tables iptables makes in nftables when a program first uses one of its
# tables, as k3s's kube-proxy, flannel and network policy controller do, and
# which k3s's uninstall script empties of their rules and leaves:
# k3s_install records those already there, beside the mark, before the
# installer runs; k3s_uninstall deletes, of the others, each that holds no
# rule, as dataplane/README.md's lane rules delete an empty `ip filter`; one
# that holds a rule is someone else's and stays.
K3S_IPT_TABLES=("ip filter" "ip nat" "ip mangle" "ip raw" "ip security"
	"ip6 filter" "ip6 nat" "ip6 mangle" "ip6 raw" "ip6 security")
K3S_TABLE_REC=/etc/dnv-lane-k3s.tables
# What of the kubelet's k3s's uninstall script leaves: the loop device the
# kubelet holds a raw block volume's device open with, which keeps the
# volume's bind mount busy when the run ended with the volume mapped; the
# bind mount of KUBELET_DIR on itself that makes it a shared mount; and the
# folders K3S_DIRS a k3s makes. k3s_install records which of K3S_DIRS were
# there before the installer runs; k3s_uninstall detaches every loop device
# backed by a file below KUBELET_DIR, detaches every mount at or below it,
# deepest first, and removes each of K3S_DIRS the record does not name.
KUBELET_DIR=/var/lib/kubelet
K3S_DIRS=("$KUBELET_DIR" /var/lib/rancher /etc/rancher)
K3S_DIR_REC=/etc/dnv-lane-k3s.dirs
# The network links a k3s makes (flannel, its CNI bridge, kube-proxy's IPVS).
K3S_LINKS='^(cni0|flannel\.1|flannel-v6\.1|flannel-wg|flannel-wg-v6|kube-ipvs0)$'

# sysctls_now prints "<key> <value>" for each of K3S_SYSCTLS.
sysctls_now() {
	local k v
	for k in "${K3S_SYSCTLS[@]}"; do
		v=$(sysctl -n "$k" 2> /dev/null) || v=absent
		printf '%s %s\n' "$k" "${v:-absent}"
	done
}

# sysctls_put_back FILE writes each value of FILE's "<key> <value>" lines
# that differs from the kernel's now (an absent key is left), then reads them
# back; it prints what it set and fails, naming it, on one it could not set.
sysctls_put_back() {
	local k v cur bad=0 n=0
	while read -r k v; do
		[[ -n $k && $v != absent ]] || continue
		cur=$(sysctl -n "$k" 2> /dev/null) || cur=absent
		[[ $cur != "$v" ]] || continue
		if sysctl -q -w "$k=$v" > /dev/null 2>&1 && [[ $(sysctl -n "$k" 2> /dev/null) == "$v" ]]; then
			n=$((n + 1))
		else
			echo "the kernel setting $k could not be set back to $v (it is $cur)" >&2
			bad=1
		fi
	done < "$1"
	echo "kernel settings: $n put back"
	return "$bad"
}

# tables_now prints each of K3S_IPT_TABLES that nftables holds, one per
# line.
tables_now() {
	local all t
	all=$(nft list tables 2> /dev/null) || return 1
	for t in "${K3S_IPT_TABLES[@]}"; do
		if grep -qxF "table $t" <<< "$all"; then echo "$t"; fi
	done
	return 0
}

# table_empty FAMILY NAME answers whether the table's chains hold no rule:
# its listing has no line but the heads of the table and its chains, their
# type lines and the closing braces.
table_empty() {
	local out
	out=$(nft list table "$1" "$2" 2> /dev/null) || return 1
	! grep -vqE '^[[:space:]]*(table .*\{|chain .*\{|type .*;|\}|)$' <<< "$out"
}

# tables_put_back FILE deletes each of K3S_IPT_TABLES that nftables holds,
# that FILE does not name and that holds no rule; it prints what it deleted
# and what it kept.
tables_put_back() {
	local fam name n=0 kept=""
	while read -r fam name; do
		[[ -n $name ]] || continue
		! grep -qxF "$fam $name" "$1" || continue
		if table_empty "$fam" "$name"; then
			nft delete table "$fam" "$name" || { echo "deleting the nftables table $fam $name failed" >&2; return 1; }
			n=$((n + 1))
		else
			kept="$kept, $fam $name (it holds rules)"
		fi
	done < <(tables_now)
	echo "nftables tables of iptables: $n deleted${kept:+; kept$kept}"
}

# kubelet_loops prints "<device> <backing file>" for each loop device whose
# backing file lies below KUBELET_DIR.
kubelet_loops() {
	losetup -l -n -O NAME,BACK-FILE 2> /dev/null | awk -v d="$KUBELET_DIR/" 'index($2, d) == 1'
	return 0
}

# kubelet_mounts prints each mount point at or below KUBELET_DIR, the
# deepest first.
kubelet_mounts() {
	awk -v d="$KUBELET_DIR" '$2 == d || index($2, d "/") == 1 { print $2 }' /proc/self/mounts | sort -r
}

# kubelet_put_back FILE detaches the kubelet's loop devices and mounts, then
# removes each of K3S_DIRS that FILE does not name; with no FILE, whose
# folders' state before the install is then unknown, it removes none. It
# prints what it did.
kubelet_put_back() {
	local dev back m d loops=0 mounts=0 gone=""
	while read -r dev back; do
		[[ -n $dev ]] || continue
		losetup -d "$dev" || { echo "detaching the loop device $dev ($back) failed" >&2; return 1; }
		loops=$((loops + 1))
	done < <(kubelet_loops)
	while read -r m; do
		[[ -n $m ]] || continue
		umount "$m" 2> /dev/null || umount -l "$m" || { echo "detaching the mount $m failed" >&2; return 1; }
		mounts=$((mounts + 1))
	done < <(kubelet_mounts)
	for d in "${K3S_DIRS[@]}"; do
		[[ -e $d && -e $1 ]] || continue
		! grep -qxF "$d" "$1" || continue
		rm -rf "$d" || { echo "removing $d failed" >&2; return 1; }
		gone="$gone $d"
	done
	echo "the kubelet's leftovers: $loops loop devices and $mounts mounts detached; removed:${gone:- nothing}"
}

# podman_ids prints every image id of podman's store, intermediate ones
# included; podman_names its named images.
podman_ids() { podman images -a -q --no-trunc | sort -u; }
podman_names() {
	podman images --format '{{.Repository}}:{{.Tag}}' | grep -v '<none>' | sort -u
	[[ ${PIPESTATUS[0]} == 0 ]]
}

# podman_tidy IDS NAMES LOG: every image the store holds that is not in IDS
# (the ids before a build) removed, so that the store holds again what it
# held then; a layer with children goes in a later round, once they are
# gone, and the rounds end when one removes nothing. An unnamed layer left is
# noted in LOG; it fails when the named images differ from NAMES after it.
podman_tidy() {
	local before=$1 names=$2 log=$3 now new last=""
	while :; do
		now=$(podman_ids) || return 1
		new=$(comm -13 <(printf '%s\n' "$before" | sed '/^$/d') <(printf '%s\n' "$now" | sed '/^$/d'))
		[[ -n $new && $new != "$last" ]] || break
		last=$new
		# shellcheck disable=SC2086 # a list of ids
		podman rmi -f $new > /dev/null 2>&1
	done
	[[ -z $new ]] || echo "podman's store keeps images the build made: ${new//$'\n'/ }" >> "$log"
	now=$(podman_names) || return 1
	[[ $now == "$names" ]] || {
		echo "podman's named images are not as before the build:" \
			"$(diff <(echo "$names") <(echo "$now") | grep '^[<>]' | tr '\n' ' ')" >&2
		return 1
	}
}

cmd=${1:-}
(($#)) && shift

case $cmd in
tools) # TOOL...: those the lane lacks, one per line
	for t; do command -v "$t" > /dev/null || echo "$t"; done
	exit 0
	;;
packages) # PKG...: each installed (apt) unless it is
	miss=()
	for p; do dpkg -s "$p" > /dev/null 2>&1 || miss+=("$p"); done
	((${#miss[@]})) || { echo "present: $*"; exit 0; }
	export DEBIAN_FRONTEND=noninteractive
	apt-get install -y -q "${miss[@]}" > /dev/null 2>&1 ||
		{ apt-get update -q > /dev/null 2>&1 && apt-get install -y -q "${miss[@]}" > /dev/null; } ||
		{ echo "apt-get install ${miss[*]} failed" >&2; exit 1; }
	echo "installed: ${miss[*]}"
	;;
nvme_host) # the NVMe/TCP host module loaded unless it is (never unloaded: it is the build host's
	# too); the native multipath setting
	[[ -d /sys/module/nvme_tcp ]] || modprobe nvme-tcp || { echo "modprobe nvme-tcp failed" >&2; exit 1; }
	echo "multipath=$(cat /sys/module/nvme_core/parameters/multipath 2> /dev/null || echo unreadable)"
	;;
identity) # DIR NQN ID: the node's identity files, DIR/hostnqn and DIR/hostid
	mkdir -p "$1" && printf '%s\n' "$2" > "$1/hostnqn" && printf '%s\n' "$3" > "$1/hostid"
	;;
free_gib) # PATH: the free GiB of its file system
	df -B1G --output=avail "$1" | tail -n 1 | tr -d ' '
	;;
hp_trim) # PAGES: the 2 MiB pool down to PAGES when it holds more
	hp=/sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages
	cur=$(cat "$hp")
	if ((cur > $1)); then echo "$1" > "$hp" || exit 1; fi
	echo "$cur -> $(cat "$hp") x 2 MiB"
	;;
autoconnect) # mask|unmask SUITE: nvme-cli's autoconnect units, which act on a cdc's change notice
	# with the machine's own host NQN, masked for the run, and unmasked by the suite that masked them
	op=$1 suite=$2
	if [[ ! -d /run/systemd/system ]]; then
		echo "no systemd: no autoconnect unit runs"
		exit 0
	fi
	case $op in
	mask)
		if [[ ! -e $AUTO_MARK ]]; then
			all=1
			for u in "${AUTO_UNITS[@]}"; do
				[[ $(systemctl is-enabled "$u" 2> /dev/null) == masked ]] || all=0
			done
			((all)) && { echo "masked already"; exit 0; }
			printf '%s\n' "$suite" > "$AUTO_MARK" || exit 1
		fi
		for u in "${AUTO_UNITS[@]}"; do systemctl mask "$u" > /dev/null 2>&1; done
		for u in "${AUTO_UNITS[@]}"; do
			[[ $(systemctl is-enabled "$u" 2> /dev/null) == masked ]] || { echo "$u is not masked" >&2; exit 1; }
		done
		echo masked
		;;
	unmask)
		[[ -e $AUTO_MARK && $(cat "$AUTO_MARK" 2> /dev/null) == "$suite" ]] || { echo "left as it was"; exit 0; }
		for u in "${AUTO_UNITS[@]}"; do systemctl unmask "$u" > /dev/null 2>&1; done
		rm -f "$AUTO_MARK"
		echo unmasked
		;;
	*) echo "autoconnect: $op" >&2; exit 2 ;;
	esac
	;;
k3s_state) # version=, unit=, owner=
	ver=none
	if [[ -x $K3S ]]; then
		ver=$("$K3S" --version 2> /dev/null | awk 'NR == 1 {print $3}')
		[[ -n $ver ]] || ver=unreadable
	fi
	echo "version=$ver"
	echo "unit=$(systemctl is-active k3s 2> /dev/null)"
	echo "owner=$(cat "$K3S_MARK" 2> /dev/null || echo none)"
	exit 0
	;;
ports_busy) # PORT...: each port something listens on, on any address
	for p; do
		ss -Hltn "sport = :$p" 2> /dev/null | grep -q . && echo "$p"
	done
	exit 0
	;;
k3s_install) # DIR URL VERSION SUITE BIN FLAG...: the k3s server, the kernel settings it changes
	# and the tables of iptables already in nftables and k3s's folders already there recorded
	# (K3S_SYSCTL_REC, K3S_TABLE_REC, K3S_DIR_REC; a record already there is an earlier install's,
	# taken before its k3s, and stays) and its mark
	# written first, so that an install that fails half-way is still
	# the suite's to remove; BIN, the release's binary, is put in place first and the installer
	# downloads none
	dir=$1 url=$2 ver=$3 suite=$4 bin=$5
	shift 5
	curl -sfL --connect-timeout 30 "$url" -o "$dir/k3s-install.sh" ||
		{ echo "downloading $url failed" >&2; exit 1; }
	if [[ ! -e $K3S_SYSCTL_REC ]]; then
		if ! { sysctls_now > "$K3S_SYSCTL_REC.tmp" && mv -f "$K3S_SYSCTL_REC.tmp" "$K3S_SYSCTL_REC"; }; then
			echo "recording the kernel settings in $K3S_SYSCTL_REC failed" >&2
			exit 1
		fi
	fi
	if [[ ! -e $K3S_TABLE_REC ]]; then
		if ! { tables_now > "$K3S_TABLE_REC.tmp" && mv -f "$K3S_TABLE_REC.tmp" "$K3S_TABLE_REC"; }; then
			echo "recording the nftables tables in $K3S_TABLE_REC failed" >&2
			exit 1
		fi
	fi
	if [[ ! -e $K3S_DIR_REC ]]; then
		if ! { for d in "${K3S_DIRS[@]}"; do if [[ -e $d ]]; then echo "$d"; fi; done > "$K3S_DIR_REC.tmp" &&
			mv -f "$K3S_DIR_REC.tmp" "$K3S_DIR_REC"; }; then
			echo "recording k3s's folders in $K3S_DIR_REC failed" >&2
			exit 1
		fi
	fi
	printf '%s\n' "$suite" > "$K3S_MARK" || exit 1
	install -m 0755 "$bin" "$K3S" || { echo "putting $bin in place as $K3S failed" >&2; exit 1; }
	INSTALL_K3S_SKIP_DOWNLOAD=true INSTALL_K3S_VERSION=$ver sh "$dir/k3s-install.sh" server "$@" < /dev/null
	;;
k3s_uninstall) # SUITE LOG: the k3s SUITE installed, removed with its uninstall script
	suite=$1 log=$2
	owner=$(cat "$K3S_MARK" 2> /dev/null || true)
	if [[ $owner != "$suite" ]]; then
		if [[ -e $K3S || -e /usr/local/bin/k3s-uninstall.sh ]]; then
			echo "kept: the lane's k3s is not $suite's (mark: ${owner:-none})"
		else
			echo "no k3s"
		fi
		exit 0
	fi
	if [[ -x /usr/local/bin/k3s-uninstall.sh ]]; then
		/usr/local/bin/k3s-uninstall.sh > "$log" 2>&1 < /dev/null ||
			{ echo "k3s-uninstall.sh failed; its output: $log" >&2; exit 1; }
	fi
	[[ ! -e $K3S ]] || { echo "$K3S is still there after the uninstall" >&2; exit 1; }
	if [[ -e $K3S_SYSCTL_REC ]]; then
		sysctls_put_back "$K3S_SYSCTL_REC" || exit 1
		rm -f "$K3S_SYSCTL_REC"
	fi
	if [[ -e $K3S_TABLE_REC ]]; then
		tables_put_back "$K3S_TABLE_REC" || exit 1
		rm -f "$K3S_TABLE_REC"
	fi
	kubelet_put_back "$K3S_DIR_REC" || exit 1
	rm -f "$K3S_DIR_REC"
	rm -f "$K3S_MARK"
	echo uninstalled
	;;
k3s_residue) # what a k3s leaves when its uninstall missed it, one line each; nothing when clean:
	# its links, its iptables chains, its nftables tables, its processes (containerd and its shims
	# run from k3s's data folder), its CNI network namespaces, the kubelet's loop devices and mounts
	kubelet_loops | sed 's/^/loop device /'
	kubelet_mounts | sed 's/^/mount /'
	ip -o link show | awk -F': ' '{ print $2 }' | sed 's/@.*//' | grep -E "$K3S_LINKS" | sed 's/^/link /'
	for t in iptables-save ip6tables-save; do
		command -v "$t" > /dev/null || continue
		"$t" 2> /dev/null | grep -E '^:(KUBE-|CNI-|FLANNEL)|-j (KUBE-|CNI-|FLANNEL)' | head -n 5 |
			sed "s/^/$t: /"
	done
	if command -v nft > /dev/null; then
		nft list tables 2> /dev/null | awk '$3 ~ /^(kube-proxy|flannel)/ { print "nftables table", $2, $3 }'
	fi
	for p in /proc/[0-9]*; do
		exe=$(readlink "$p/exe" 2> /dev/null) || continue
		case $exe in
		*/rancher/k3s/* | */k3s | */k3s\ *) echo "process ${p#/proc/} ($exe)" ;;
		esac
	done
	for f in /run/netns/cni-*; do [[ -e $f ]] && echo "network namespace $f"; done
	exit 0
	;;
image) # CTX REF: the image REF built by podman from CTX/Dockerfile and CTX (its log CTX.build.log),
	# on the machine's own network (--network host: podman makes no bridge, firewall rules or
	# forwarding setting of its own on the lane), saved and imported into k3s's image store;
	# podman's store is then as the build found it: REF, the base image the build pulled and the
	# layers it left removed (podman_tidy), an image that was there before kept
	ctx=$1 ref=$2
	if ! { ids=$(podman_ids) && names=$(podman_names); }; then
		echo "listing podman's images failed" >&2
		exit 1
	fi
	if ! podman build --network host -t "$ref" -f "$ctx/Dockerfile" "$ctx" > "$ctx.build.log" 2>&1 < /dev/null; then
		tail -n 30 "$ctx.build.log" >&2
		podman_tidy "$ids" "$names" "$ctx.build.log"
		exit 1
	fi
	# --quiet: the copy's progress lines go to stderr, which the suite reads
	# as the command's answer.
	podman save --quiet --format docker-archive -o "$ctx.tar" "$ref" > /dev/null ||
		{ podman_tidy "$ids" "$names" "$ctx.build.log"; exit 1; }
	podman_tidy "$ids" "$names" "$ctx.build.log" || exit 1
	"$K3S" ctr images import "$ctx.tar" > /dev/null || { echo "k3s ctr images import failed" >&2; exit 1; }
	rm -f "$ctx.tar"
	"$K3S" ctr images ls -q | grep -qxF "$ref" || { echo "$ref is not in k3s's image store" >&2; exit 1; }
	echo imported
	;;
prepull) # DIR REF...: each image put into k3s's image store unless it is there: imported from
	# its archive DIR/<file> (the suite's cache; the file is the reference with / and : as _) when
	# the run brought one, else pulled and exported to DIR/<file> for the suite to keep; one line
	# each: "present|imported|pulled REF", "pulled REF unexported" when the export failed
	dir=$1
	shift
	for r; do
		f=$dir/$(printf '%s' "$r" | tr '/:' '__').tar
		if "$K3S" crictl inspecti "$r" > /dev/null 2>&1; then
			echo "present $r"
			continue
		fi
		if [[ -f $f ]] && "$K3S" ctr images import "$f" > /dev/null 2>&1 &&
			"$K3S" crictl inspecti "$r" > /dev/null 2>&1; then
			echo "imported $r"
			continue
		fi
		"$K3S" crictl pull "$r" > /dev/null || { echo "pulling $r failed" >&2; exit 1; }
		rm -f "$f"
		if "$K3S" ctr images export --platform linux/amd64 "$f.part" "$r" > /dev/null 2>&1 &&
			chmod 0644 "$f.part" && mv -f "$f.part" "$f"; then
			echo "pulled $r"
		else
			rm -f "$f.part"
			echo "pulled $r unexported"
		fi
	done
	;;
csi_signal) # POD SIG: SIG to the dnv-csi container's first process of the pod, whose pid crictl
	# reports and whose command line must be the plugin's; prints the pid
	cid=$("$K3S" crictl ps -q --label "io.kubernetes.pod.name=$1" \
		--label io.kubernetes.container.name=dnv-csi 2> /dev/null) || { echo "crictl ps did not answer" >&2; exit 1; }
	[[ $(grep -c . <<< "$cid") == 1 ]] || { echo "not one dnv-csi container of pod $1: '$cid'" >&2; exit 1; }
	pid=$("$K3S" crictl inspect --output go-template --template '{{.info.pid}}' "$cid" 2> /dev/null)
	[[ $pid =~ ^[1-9][0-9]*$ ]] || { echo "no pid for container $cid: '$pid'" >&2; exit 1; }
	c=$(tr '\0' ' ' < "/proc/$pid/cmdline" 2> /dev/null)
	[[ $c == */dnv-csi\ * ]] || { echo "pid $pid runs '$c', not the plugin" >&2; exit 1; }
	kill -s "$2" "$pid" && echo "$pid"
	;;
listen_addrs) # PORT: the addresses a socket listens on at PORT
	ss -Hltn "sport = :$1" 2> /dev/null | awk '{ a = $4; sub(/:[0-9]+$/, "", a); print a }' | sort -u
	exit 0
	;;
paths) # PREFIX HOSTNQN: the kernel's NVMe/TCP controllers of subsystems whose NQN starts with
	# PREFIX, made under HOSTNQN, one line each: traddr trsvcid state name ctrl_loss_tmo subnqn
	for c in /sys/class/nvme/nvme*; do
		[[ -r $c/subsysnqn && $(cat "$c/transport" 2> /dev/null) == tcp ]] || continue
		s=$(cat "$c/subsysnqn" 2> /dev/null)
		[[ $s == "$1"* ]] || continue
		[[ $(cat "$c/hostnqn" 2> /dev/null) == "$2" ]] || continue
		ta='?' ts='?'
		IFS=, read -r -a kv <<< "$(tr -d ' ' < "$c/address" 2> /dev/null)"
		for f in "${kv[@]}"; do
			case $f in
			traddr=*) ta=${f#traddr=} ;;
			trsvcid=*) ts=${f#trsvcid=} ;;
			esac
		done
		st=$(tr ' ' '_' < "$c/state" 2> /dev/null)
		lt=$(cat "$c/ctrl_loss_tmo" 2> /dev/null || echo unread)
		printf '%s %s %s %s %s %s\n' "$ta" "$ts" "${st:-unread}" "${c##*/}" "$lt" "$s"
	done
	exit 0
	;;
staging_mounts) # DRIVER: the mounts of the mount table at the kubelet's staging folder of the
	# driver's volumes, its globalmount folder of each
	grep -c " /var/lib/kubelet/plugins/kubernetes.io/csi/$1/[^ ]*/globalmount " /proc/self/mountinfo
	exit 0
	;;
dirty) # the machine's dirty page cache
	awk '/^Dirty:/ {print $2, $3}' /proc/meminfo
	;;
blockdev) # DEV: "<bytes> <logical block size>", nothing when it is no block device
	[[ -b $1 ]] || exit 0
	echo "$(blockdev --getsize64 "$1") $(blockdev --getss "$1")"
	;;
umount_below) # DIR: every mount below DIR detached (lazily, the deepest first): what a run that
	# failed left staged or published there
	awk -v d="$1/" 'index($2, d) == 1 { print $2 }' /proc/self/mounts | sort -r |
		while read -r m; do umount -l "$m" && echo "unmounted $m"; done
	exit 0
	;;
own_mntns) # PID: whether the process holds a mount namespace of its own
	a=$(readlink "/proc/$1/ns/mnt" 2> /dev/null) || { echo "no process $1" >&2; exit 1; }
	[[ $a != "$(readlink /proc/1/ns/mnt)" ]] && echo own || echo shared
	;;
k8s_logs) # NS DIR: the log of every container of the namespace's pods into DIR, <pod>.<container>.log,
	# and the previous run's, .previous.log, of a container that restarted
	ns=$1 dir=$2
	mkdir -p "$dir" || exit 1
	while read -r pod; do
		[[ -n $pod ]] || continue
		while read -r c rs; do
			[[ -n $c ]] || continue
			"$K3S" kubectl logs -n "$ns" "$pod" -c "$c" > "$dir/$pod.$c.log" 2>&1 < /dev/null
			if ((${rs:-0} > 0)); then
				"$K3S" kubectl logs -n "$ns" "$pod" -c "$c" --previous > "$dir/$pod.$c.previous.log" 2>&1 < /dev/null
			fi
		done < <("$K3S" kubectl get pod -n "$ns" "$pod" -o \
			jsonpath='{range .status.containerStatuses[*]}{.name} {.restartCount}{"\n"}{end}' 2> /dev/null < /dev/null)
	done < <("$K3S" kubectl get pods -n "$ns" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2> /dev/null < /dev/null)
	echo "the logs of $ns in $dir"
	;;
k8s_crash) # NS: the log of every container of the namespace's pods, and of its previous run when it
	# restarted, read: "crash <pod>/<container>:<line>" for each line Go's crash report starts with,
	# "restarts <pod>/<container> <count>" for a restarted container, "nolog <pod>/<container>" for a
	# log that does not read, last "read <n> logs"
	ns=$1 n=0
	while read -r pod; do
		[[ -n $pod ]] || continue
		while read -r c rs; do
			[[ -n $c ]] || continue
			for prev in "" --previous; do
				[[ -z $prev || ${rs:-0} -gt 0 ]] || continue
				if out=$("$K3S" kubectl logs -n "$ns" "$pod" -c "$c" ${prev:+"$prev"} 2> /dev/null < /dev/null); then
					n=$((n + 1))
					grep -anE '^(panic: |fatal error: )' <<< "$out" | head -n 5 |
						sed "s|^|crash $pod/$c${prev:+ (previous)}:|"
				else
					echo "nolog $pod/$c${prev:+ (previous)}"
				fi
			done
			((${rs:-0} == 0)) || echo "restarts $pod/$c $rs"
		done < <("$K3S" kubectl get pod -n "$ns" "$pod" -o \
			jsonpath='{range .status.containerStatuses[*]}{.name} {.restartCount}{"\n"}{end}' 2> /dev/null < /dev/null)
	done < <("$K3S" kubectl get pods -n "$ns" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2> /dev/null < /dev/null)
	echo "read $n logs"
	;;
*)
	echo "unknown command '$cmd'" >&2
	exit 2
	;;
esac
CSI_LANE_EOF
)

# ---------------------------------------------------------------------------
# The CSI caller of the csi-local form: Go, built in a module of its own from
# the tree's go.mod and go.sum, so that it needs nothing the tree does not
# ---------------------------------------------------------------------------

CSICALL_GO=$(
	cat << 'CSICALL_EOF'
// csicall makes one CSI call over a unix socket and prints the reply, for
// integtest/csi_test.sh's csi-local form, which calls the plugins with no
// Kubernetes:
//
//	csicall [-timeout SECS] SOCKET METHOD [REQUEST]
//
// REQUEST is the request in protobuf's JSON form. The reply prints as one
// line of JSON with the fields' proto names; a call the plugin refuses
// prints "<code>: <message>" and exits 3; wrong use exits 2, a socket that
// cannot be dialled 1.
package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type method struct {
	path string
	req  func() proto.Message
	rep  func() proto.Message
}

func m[Q, P any, PQ interface {
	*Q
	proto.Message
}, PP interface {
	*P
	proto.Message
}](path string) method {
	return method{
		path: path,
		req:  func() proto.Message { return PQ(new(Q)) },
		rep:  func() proto.Message { return PP(new(P)) },
	}
}

var methods = map[string]method{
	"GetPluginInfo": m[csi.GetPluginInfoRequest, csi.GetPluginInfoResponse](
		"/csi.v1.Identity/GetPluginInfo"),
	"CreateVolume": m[csi.CreateVolumeRequest, csi.CreateVolumeResponse](
		"/csi.v1.Controller/CreateVolume"),
	"DeleteVolume": m[csi.DeleteVolumeRequest, csi.DeleteVolumeResponse](
		"/csi.v1.Controller/DeleteVolume"),
	"ControllerPublishVolume": m[csi.ControllerPublishVolumeRequest, csi.ControllerPublishVolumeResponse](
		"/csi.v1.Controller/ControllerPublishVolume"),
	"ControllerUnpublishVolume": m[csi.ControllerUnpublishVolumeRequest, csi.ControllerUnpublishVolumeResponse](
		"/csi.v1.Controller/ControllerUnpublishVolume"),
	"GetCapacity": m[csi.GetCapacityRequest, csi.GetCapacityResponse](
		"/csi.v1.Controller/GetCapacity"),
	"NodeStageVolume": m[csi.NodeStageVolumeRequest, csi.NodeStageVolumeResponse](
		"/csi.v1.Node/NodeStageVolume"),
	"NodeUnstageVolume": m[csi.NodeUnstageVolumeRequest, csi.NodeUnstageVolumeResponse](
		"/csi.v1.Node/NodeUnstageVolume"),
	"NodePublishVolume": m[csi.NodePublishVolumeRequest, csi.NodePublishVolumeResponse](
		"/csi.v1.Node/NodePublishVolume"),
	"NodeUnpublishVolume": m[csi.NodeUnpublishVolumeRequest, csi.NodeUnpublishVolumeResponse](
		"/csi.v1.Node/NodeUnpublishVolume"),
	"NodeGetInfo": m[csi.NodeGetInfoRequest, csi.NodeGetInfoResponse](
		"/csi.v1.Node/NodeGetInfo"),
}

func fail(code int, format string, args ...any) {
	fmt.Fprintf(os.Stderr, "csicall: "+format+"\n", args...)
	os.Exit(code)
}

func main() {
	args := os.Args[1:]
	timeout := 120 * time.Second
	if len(args) >= 2 && args[0] == "-timeout" {
		secs, err := strconv.ParseFloat(args[1], 64)
		if err != nil || secs <= 0 {
			fail(2, "-timeout %q: want seconds above zero", args[1])
		}
		timeout = time.Duration(secs * float64(time.Second))
		args = args[2:]
	}
	if len(args) < 2 || len(args) > 3 {
		fail(2, "usage: csicall [-timeout SECS] SOCKET METHOD [REQUEST]")
	}
	mm, ok := methods[args[1]]
	if !ok {
		fail(2, "no method %q", args[1])
	}
	req := mm.req()
	if len(args) == 3 {
		if err := protojson.Unmarshal([]byte(args[2]), req); err != nil {
			fail(2, "the request of %s: %v", args[1], err)
		}
	}
	conn, err := grpc.NewClient("unix:"+args[0],
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		fail(1, "%s: %v", args[0], err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	rep := mm.rep()
	if err := conn.Invoke(ctx, mm.path, req, rep); err != nil {
		st := status.Convert(err)
		fmt.Printf("%s: %s\n", st.Code(), st.Message())
		cancel()
		os.Exit(3)
	}
	out, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(rep)
	if err != nil {
		fail(1, "the reply of %s: %v", args[1], err)
	}
	fmt.Println(string(out))
}
CSICALL_EOF
)

# ---------------------------------------------------------------------------
# Remote execution: the lane's helper, kubectl, dnvctl, the CSI caller
# ---------------------------------------------------------------------------

csi_helper() { lane_sudo bash "$CSI_HELPER" "$@"; }

# kc runs one kubectl command on the lane, as the k3s binary's subcommand;
# each argument is quoted on its own, so a jsonpath expression reaches
# kubectl as one word.
kc() { lane_sudo "$K3S" kubectl "$@"; }

# kc_apply applies a manifest read from this machine's stdin.
# shellcheck disable=SC2029 # K3S, this script's constant, is meant to expand here
kc_apply() { ssh "${DNV_SSH[@]}" "$LANE" "sudo $K3S kubectl apply -f -" > /dev/null; }

# kc_exec runs a command in the io container of a pod of the test namespace.
kc_exec() { # <pod> <cmd…>
	local pod=$1
	shift
	kc exec -n "$TEST_NS" "$pod" -c io -- "$@"
}

# ctl_exec runs one dnvctl command on the lane against the suite's gateway
# and cluster, under the stage's trace id: CTL_RC, CTL_ERR, CTL_OUT.
ctl_exec() {
	local errf=$LANE_LOCAL/dnvctl.err
	CTL_RC=0
	CTL_OUT=$(lane_run "$LS_BIN/dnvctl" --gateway-address "$CP_ADDR:$GW_PORT" --cluster "$CLUSTER" \
		--trace-id "$TRACE" --timeout "$CTL_TIMEOUT" "$@" 2> "$errf") || CTL_RC=$?
	CTL_ERR=$(cat "$errf")
	[[ $CTL_RC != 255 ]] || die "ssh to the lane failed while running: dnvctl $* ($CTL_ERR)"
}

ctl_ok() {
	ctl_exec "$@"
	assert_eq "$CTL_RC" 0 "the exit status of: dnvctl $* (stderr: $CTL_ERR)"
	assert_eq "$CTL_ERR" "" "the stderr of: dnvctl $*"
	assert_parses "$CTL_OUT" "dnvctl $*"
}

ctl_try() {
	ctl_exec "$@"
	[[ $CTL_RC == 0 ]]
}

ctl_create_try() {
	ctl_exec "$@"
	[[ $CTL_RC == 0 || $CTL_ERR == "dnvctl: ALREADY_EXISTS: "* ]]
}

# csi_call SOCK METHOD REQUEST [SECS]: one CSI call to a plugin's socket on
# the lane (the CSI caller, as root): CALL_RC 0 and the reply in CALL_OUT, or
# CALL_RC 3 and "<code>: <message>"; any other end fails the stage.
csi_call() {
	CALL_RC=0
	CALL_OUT=$(lane_sudo "$LS_BIN/csicall" -timeout "${4:-$CALL_TIMEOUT}" "$1" "$2" "$3" 2>&1) || CALL_RC=$?
	case $CALL_RC in
	0 | 3) ;;
	*) die "csicall $2 did not run (exit $CALL_RC): $CALL_OUT" ;;
	esac
}

call_ok() {
	csi_call "$@"
	[[ $CALL_RC == 0 ]] || die "$2 failed: $CALL_OUT"
}

# ---------------------------------------------------------------------------
# The builds (before the lane is taken: no build while it is held)
# ---------------------------------------------------------------------------

# read_constants reads common.EtcdMaxTxnOps and common.EtcdMaxRequestBytes
# from `workerctl constants`, never typed, as the other suites do.
read_constants() {
	local json
	json=$("$WORKERCTL_BIN" constants) ||
		die "\`workerctl constants\` failed: this suite reads common.EtcdMaxTxnOps" \
			"and common.EtcdMaxRequestBytes from it and must not guess them"
	ETCD_MAX_TXN_OPS=$(jq_of "$json" .EtcdMaxTxnOps)
	ETCD_MAX_REQUEST_BYTES=$(jq_of "$json" .EtcdMaxRequestBytes)
	[[ $ETCD_MAX_TXN_OPS =~ ^[0-9]+$ && $ETCD_MAX_REQUEST_BYTES =~ ^[0-9]+$ ]] ||
		die "workerctl constants answered $json"
	log "  etcd: --max-txn-ops $ETCD_MAX_TXN_OPS, --max-request-bytes $ETCD_MAX_REQUEST_BYTES"
}

sanity_build() {
	[[ -x $SANITY_BIN ]] && return 0
	local tmp
	tmp=$(mktemp -d) || die "mktemp -d failed"
	(cd "$tmp" && go mod init sanitybuild > /dev/null 2>&1 &&
		GOFLAGS=-mod=mod go get "$SANITY_MODULE@$SANITY_VERSION" >&2 &&
		CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOFLAGS=-mod=mod \
			go build -o "$SANITY_BIN" "$SANITY_MODULE/cmd/csi-sanity" >&2) ||
		{
			rm -rf "$tmp"
			die "building csi-sanity $SANITY_VERSION failed"
		}
	rm -rf "$tmp"
	log "  built $SANITY_BIN"
}

# csicall_build builds the CSI caller, static, into the run's bin folder.
csicall_build() {
	local tmp
	tmp=$(mktemp -d) || die "mktemp -d failed"
	printf '%s\n' "$CSICALL_GO" > "$tmp/main.go"
	sed '1s/^module .*/module csicall/' "$REPO_ROOT/go.mod" > "$tmp/go.mod"
	cp "$REPO_ROOT/go.sum" "$tmp/go.sum"
	(cd "$tmp" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOFLAGS=-mod=readonly \
		go build -o "$LANE_LOCAL/bin/csicall" . >&2) || {
		rm -rf "$tmp"
		die "building the CSI caller failed"
	}
	rm -rf "$tmp"
	ls_add_file "$LANE_LOCAL/bin/csicall" || die "the CSI caller is not there"
}

# image_file prints the name of an image's archive in IMAGE_CACHE: its
# reference with / and : as _, as the lane helper's prepull names it.
image_file() { printf '%s.tar\n' "${1//[\/:]/_}"; }

# add_cached ships a file of the cache to the lane as LS_BIN/NAME, linked
# into the run's local folder rather than copied where the file system lets
# it.
add_cached() { # <file> <name>
	ln -f "$1" "$LANE_LOCAL/bin/$2" 2> /dev/null || cp -p "$1" "$LANE_LOCAL/bin/$2" || die "copying $1 failed"
	ls_add_file "$LANE_LOCAL/bin/$2" || die "$2 is not there"
}

# fetch_k3s leaves the k3s binary of K3S_VERSION in the cache, checked
# against K3S_BIN_SHA256; a cached binary that matches is not downloaded
# again.
fetch_k3s() {
	local dir=${K3S_CACHE_BIN%/*} sum
	if [[ -f $K3S_CACHE_BIN ]] && [[ $(sha256sum "$K3S_CACHE_BIN" | cut -d' ' -f1) == "$K3S_BIN_SHA256" ]]; then
		log "  k3s $K3S_VERSION binary cached and verified"
		return 0
	fi
	mkdir -p "$dir" || die "creating the k3s cache $dir failed"
	log "  downloading $K3S_BIN_URL"
	curl -sfL --connect-timeout 30 --retry 3 -o "$K3S_CACHE_BIN.part" "$K3S_BIN_URL" ||
		{
			rm -f "$K3S_CACHE_BIN.part"
			die "downloading $K3S_BIN_URL failed"
		}
	sum=$(sha256sum "$K3S_CACHE_BIN.part" | cut -d' ' -f1)
	[[ $sum == "$K3S_BIN_SHA256" ]] || {
		rm -f "$K3S_CACHE_BIN.part"
		die "the k3s binary downloaded from $K3S_BIN_URL has sha256 $sum, not $K3S_BIN_SHA256"
	}
	{ chmod 0755 "$K3S_CACHE_BIN.part" && mv -f "$K3S_CACHE_BIN.part" "$K3S_CACHE_BIN"; } ||
		die "putting the k3s binary into $dir failed"
	log "  k3s $K3S_VERSION binary downloaded and verified"
}

# podman_dockerfile writes deploy/Dockerfile for podman: a base image named
# by a short name gets docker's own default registry and namespace, which a
# podman with no search registries does not supply; nothing else changes.
podman_dockerfile() {
	local f=$LANE_LOCAL/bin/Dockerfile.csi
	sed -E 's#^FROM[[:space:]]+([a-z0-9][a-z0-9._-]*(:[A-Za-z0-9._-]+)?)[[:space:]]*$#FROM docker.io/library/\1#' \
		"$DEPLOY_DIR/Dockerfile" > "$f" || die "writing $f failed"
	grep -qE '^FROM [^[:space:]]+/' "$f" || die "deploy/Dockerfile has no FROM line podman can resolve"
	ls_add_file "$f" || die "the Dockerfile is not there"
}

build_all() {
	CASE=setup
	stage 01 "the builds: the Go programs for the lane, the CSI caller, csi-sanity, the pinned etcd and k3s"
	local p
	need_local go curl tar sha256sum flock awk sed ssh rsync mktemp timeout
	resolve_jq
	(cd "$REPO_ROOT" && go build -o "$WORKERCTL_BIN" ./integtest/workerctl >&2) || die "building workerctl failed"
	read_constants
	fetch_etcd
	ls_add_file "$ETCD_CACHE_DIR/$ETCD_DIST/etcd" || die "no etcd after the fetch"
	ls_build_go dnv-agent-test ./cmd/dnv-agent dnvtest || die "the agents do not build"
	for p in dnv-gateway dnv-worker dnv-cdc dnvctl dnv-csi; do
		ls_build_go "$p" "./cmd/$p" || die "$p does not build"
	done
	csicall_build
	if case_runs sanity; then
		sanity_build
		ls_add_file "$SANITY_BIN" || die "csi-sanity is not there"
	fi
	if [[ $FORM == k8s ]]; then
		fetch_k3s
		add_cached "$K3S_CACHE_BIN" k3s
		for p in $SIDECARS; do
			[[ ! -f $IMAGE_CACHE/$(image_file "$p") ]] || add_cached "$IMAGE_CACHE/$(image_file "$p")" "$(image_file "$p")"
		done
		podman_dockerfile
	fi
}

case_runs() { # <case>
	local c
	for c in "${RUN_CASES[@]}"; do [[ $c != "$1" ]] || return 0; done
	return 1
}

# ---------------------------------------------------------------------------
# The lane: taken, its helper shipped, checked (csi.md, Preflight)
# ---------------------------------------------------------------------------

lane_up() {
	stage 02 "the lane: the data plane staged and deployed, the lane taken, the run folder, the hugepage pool"
	ls_setup --tgts "${CN_ROLES[*]} ${DN_ROLES[*]}"
	CSI_HELPER=$LANE_DIR/csi_lane.sh
	printf '%s\n' "$CSI_LANE_TEXT" > "$LANE_LOCAL/csi_lane.sh"
	lane_copy "$LANE_DIR" "$LANE_LOCAL/csi_lane.sh" || die "cannot copy the suite's helper to the lane"
	CSI_ON_LANE=1
	HOST_NQN=$(ls_host_nqn "$HOST_ROLE")
	NODE_ID_DIR=$(ls_dir "$HOST_ROLE")/nvme
	CTL_SOCK=$(ls_dir "$CP_ROLE")/csi/controller.sock
	NODE_SOCK=$(ls_dir "$HOST_ROLE")/csi/node.sock
	preflight_lane
}

preflight_lane() {
	stage 03 "the lane's tools, its NVMe/TCP host, the node's identity, its free space and pool, nvme-cli's autoconnect masked"
	local out free need pages=0 r mem
	local -a pkgs
	if [[ $FORM == k8s ]]; then
		pkgs=(podman)
	else
		# The node plugin runs on the lane itself: its tools are the lane's.
		pkgs=(nvme-cli util-linux e2fsprogs xfsprogs)
	fi
	out=$(csi_helper packages "${pkgs[@]}") || die "installing ${pkgs[*]} on the lane failed: $out"
	log "  packages: $out"
	out=$(csi_helper tools nvme fio unshare blockdev ss nft curl sha256sum) || die "reading the lane's tools failed"
	[[ -z $out ]] || die "the lane lacks: $(tr '\n' ' ' <<< "$out")"
	if [[ $FORM == local ]]; then
		lane_sudo test -f /usr/share/xfsprogs/mkfs/lts_6.1.conf ||
			die "the lane's xfsprogs has no profile of kernel 6.1 (csi.md CSI17), which the node plugin formats xfs with"
	fi
	out=$(csi_helper nvme_host) || die "the lane's NVMe/TCP host: $out"
	assert_eq "$(kv_of "$out" multipath)" Y "the lane's native NVMe multipath (nvme_core multipath)"
	csi_helper identity "$NODE_ID_DIR" "$HOST_NQN" "$(ls_host_id "$HOST_NQN")" ||
		die "writing the node's identity files into $NODE_ID_DIR failed"
	log "  the node's host NQN: $HOST_NQN"
	need=$FREE_GIB
	if case_runs fill; then need=$FREE_FILL_GIB; fi
	free=$(csi_helper free_gib "$LANE_DIR") || die "reading the lane's free space failed"
	if ! [[ $free =~ ^[0-9]+$ ]] || ((free < need)); then
		die "the lane's file system of $LANE_DIR has '$free' GiB free; the run needs $need"
	fi
	log "  free space: $free GiB (the run needs $need)"
	for r in "${CN_ROLES[@]}" "${DN_ROLES[@]}"; do
		mem=${LS_MEM[$r]}
		pages=$((pages + mem / 2))
	done
	out=$(csi_helper hp_trim $((pages + HP_MARGIN_PAGES))) || die "trimming the hugepage pool failed: $out"
	log "  hugepages: $out (the dnv_tgt processes' -s sizes and $HP_MARGIN_PAGES pages)"
	out=$(csi_helper autoconnect mask "$LS_SUITE") || die "masking nvme-cli's autoconnect failed: $out"
	log "  nvme-cli's autoconnect: $out"
}

# ---------------------------------------------------------------------------
# k3s: installed for the run, then the image and the sidecars
# ---------------------------------------------------------------------------

k3s_up() {
	stage 04 "k3s $K3S_VERSION: a single-node server on the lane, installed for this run"
	local out ver owner
	out=$(csi_helper k3s_state) || die "reading the lane's k3s state failed"
	ver=$(kv_of "$out" version)
	owner=$(kv_of "$out" owner)
	if [[ $ver != none || $owner != none ]]; then
		[[ $owner == "$LS_SUITE" ]] ||
			die "the lane runs k3s ($ver) that this suite did not install (mark: $owner); remove it" \
				"with /usr/local/bin/k3s-uninstall.sh once nothing uses it"
		log "  k3s ($ver) left by an earlier run of this suite: removed first"
		out=$(csi_helper k3s_uninstall "$LS_SUITE" "$LANE_DIR/k3s-uninstall-stale.log" 2>&1) ||
			die "removing the k3s an earlier run left failed: $out"
	fi
	out=$(csi_helper ports_busy "${K3S_PORTS[@]}") || die "reading the lane's ports failed"
	[[ -z $out ]] || die "ports a k3s server takes are in use on the lane: $(tr '\n' ' ' <<< "$out")"
	K3S_TRIED=1
	log "  installing k3s (up to ${WAIT_K3S_INSTALL}s): ${K3S_SERVER_FLAGS[*]}"
	lane_sudo_cmd bash "$CSI_HELPER" k3s_install "$LANE_DIR" "$K3S_INSTALL_URL" "$K3S_VERSION" "$LS_SUITE" \
		"$LS_BIN/k3s" "${K3S_SERVER_FLAGS[@]}"
	# --foreground keeps timeout in the suite's process group, so that a
	# signal to the runner's group reaches the ssh too.
	timeout --foreground "$WAIT_K3S_INSTALL" "${LANE_CMD[@]}" > "$LANE_LOCAL/k3s-install.log" 2>&1 ||
		die "installing k3s on the lane failed (its output: $LANE_LOCAL/k3s-install.log): " \
			"$(tail -n 5 "$LANE_LOCAL/k3s-install.log" | tr '\n' ' '); on a lane where k3s cannot run," \
			"the suite's --csi-local form runs the cases without Kubernetes"
	out=$(csi_helper k3s_state) || die "reading the lane's k3s state failed"
	assert_eq "$(kv_of "$out" version)" "$K3S_VERSION" "the installed k3s version"
	assert_eq "$(kv_of "$out" unit)" active "the k3s server unit"
	wait_until "$WAIT_NODES" "the node Ready at $K3S_VERSION" node_ready_one
	NODE=$(kc get nodes -o 'jsonpath={.items[0].metadata.name}') || die "reading the node's name failed"
	# k3s makes its own deployments from its manifests after its start.
	wait_until "$WAIT_SYSTEM" "the cluster's name service deployed" coredns_there
	kc -n kube-system rollout status deploy/coredns "--timeout=${WAIT_SYSTEM}s" > /dev/null ||
		die "the cluster's name service did not become available"
	log "  the node: $NODE"
}

coredns_there() { kc -n kube-system get deploy/coredns > /dev/null 2>&1; }

# node_ready_one answers whether the cluster has one node, Ready, at the pin.
node_ready_one() {
	local out
	out=$(kc get nodes -o \
		'jsonpath={range .items[*]}{.metadata.name} {.status.conditions[?(@.type=="Ready")].status} {.status.nodeInfo.kubeletVersion}{"\n"}{end}' \
		2> /dev/null) || return 1
	WAIT_DETAIL=$(tr '\n' ';' <<< "$out")
	[[ $(grep -c . <<< "$out") == 1 && $out == *" True $K3S_VERSION" ]]
}

image_up() {
	stage 05 "the driver's image built from deploy/Dockerfile by podman on the lane and imported into k3s; the sidecars imported from the cache or pulled"
	local ctx=$LANE_DIR/image/ctx out how r more f
	lane_sudo mkdir -p "$ctx" || die "making $ctx failed"
	lane_sudo cp "$LS_BIN/dnv-csi" "$ctx/dnv-csi" || die "copying dnv-csi into $ctx failed"
	lane_sudo cp "$LS_BIN/Dockerfile.csi" "$ctx/Dockerfile" || die "copying the Dockerfile into $ctx failed"
	lane_sudo_cmd bash "$CSI_HELPER" image "$ctx" "$IMAGE_REF"
	out=$(timeout --foreground "$WAIT_IMAGE" "${LANE_CMD[@]}" 2>&1) ||
		die "building or importing $IMAGE_REF failed (its build log: $ctx.build.log): $out"
	assert_eq "$out" imported "the import of $IMAGE_REF"
	# shellcheck disable=SC2086 # the sidecar images are separate words
	lane_sudo_cmd bash "$CSI_HELPER" prepull "$LS_BIN" $SIDECARS
	out=$(timeout --foreground "$WAIT_IMAGE" "${LANE_CMD[@]}" 2>&1) || die "pulling the sidecar images failed: $out"
	log "  $IMAGE_REF imported; sidecars: $(tr '\n' ';' <<< "$out")"
	# An image pulled now goes into the cache, for the next run.
	while read -r how r more; do
		[[ $how == pulled && -n $r && -z $more ]] || continue
		f=$(image_file "$r")
		if mkdir -p "$IMAGE_CACHE" && dnv_rsync -a "$LANE:$LS_BIN/$f" "$IMAGE_CACHE/$f.part" > /dev/null 2>&1 &&
			mv -f "$IMAGE_CACHE/$f.part" "$IMAGE_CACHE/$f"; then
			log "  $r kept in $IMAGE_CACHE"
		else
			rm -f "$IMAGE_CACHE/$f.part"
			log "  (keeping $r in $IMAGE_CACHE failed)"
		fi
	done <<< "$out"
}

# ---------------------------------------------------------------------------
# The dnv stack (csi.md, The suite's dnv stack)
# ---------------------------------------------------------------------------

dn_addr() { printf '%s:%s\n' "${LS_ADDR[$1]}" "$(ls_port "$1" $((GRPC_SLOT + $2)))"; }
cn_addr() { printf '%s:%s\n' "${LS_ADDR[$1]}" "$(ls_port "$1" "$GRPC_SLOT")"; }
cn_tr_port() { ls_port "$1" "$TR_SLOT"; }

gateway_serving() {
	ctl_exec cluster get --name "$CLUSTER"
	[[ $CTL_RC == 0 || $CTL_ERR == "dnvctl: NOT_FOUND: "* ]]
}

# dn_node_ready answers whether a disk node reports its disk, its listener,
# its store and its local store OK and is recorded formatted and healthy.
dn_node_ready() { # <addr_port>
	ctl_try dn inspect --addr "$1" || return 1
	WAIT_DETAIL=$(jq_of "$CTL_OUT" '[.dn_info // {} | to_entries[] |
		select(.value | type == "object" and has("status")) | "\(.key)=\(.value.status)"] | join(" ")')
	[[ $(jq_of "$CTL_OUT" '[.dn_info.disk_info.status, .dn_info.listener_info.status,
		.dn_info.lvstore_info.status, .dn_info.local_store_info.status] | all(. == "RES_STATUS_OK")') == true ]] ||
		return 1
	ctl_try dn get --addr "$1" || return 1
	[[ $(jq_of "$CTL_OUT" '(.dn_conf.formatted // false) and
		(((.dn_conf.err_epoch // 0) | tostring) == "0")') == true ]]
}

# cn_node_ready answers whether a controller node reports its listener and
# its local store OK and is recorded healthy.
cn_node_ready() { # <addr_port>
	ctl_try cn inspect --addr "$1" || return 1
	[[ $(jq_of "$CTL_OUT" '[.cn_info.listener_info.status, .cn_info.local_store_info.status] |
		all(. == "RES_STATUS_OK")') == true ]] || return 1
	ctl_try cn get --addr "$1" || return 1
	[[ $(jq_of "$CTL_OUT" '((.cn_conf.err_epoch // 0) | tostring) == "0"') == true ]]
}

# node_check ROLE [I] runs the node check of a node machine (dnv-agent
# check, as root, against its dnv_tgt, a disk node's with agent I's image
# file). The rows of the dnv_tgt itself, its binary, its process and its
# settings, must not fail; the lane's shared hugepage pool, its one set of
# cores and the role's lack of its peers' configs may make other rows warn
# or fail, which are logged.
node_check() { # <role> [<agent>]
	local out rc=0 want bad
	out=$(ls_node_check "$@" 2> "$LANE_LOCAL/nodecheck.err") || rc=$?
	((rc == 0 || rc == 1)) ||
		die "the node check of $1 did not run (exit $rc): $(tr '\n' ' ' < "$LANE_LOCAL/nodecheck.err")"
	printf '%s' "$out" | "$JQ" -e .results > /dev/null 2>&1 || die "the node check of $1 printed no report: $out"
	want='"dnv_tgt binary","dnv_tgt process","dnv_tgt settings"'
	jq_of "$out" '.results[] | select(.level != "ok") | "  node check \(.level): \(.name): \(.detail)"' >&2
	bad=$(jq_of "$out" "[$want] as \$w | [(.results[] | select(.name as \$n | \$w | index(\$n)) |
		select(.level == \"fail\") | \"\\(.name): \\(.detail)\"), ((\$w - [.results[].name])[] |
		\"\\(.): not reported\")] | join(\"; \")")
	[[ -z $bad ]] || die "the node check of $1${2:+ (agent $2)}: $bad"
	log "  the node check of $1${2:+ (agent $2)}: $(jq_of "$out" '"\(.failures) failed, \(.warnings) warned"'), the dnv_tgt's own rows ok"
}

dnv_up() {
	stage 06 "the control plane on $CP_ADDR: etcd, the gateway, the worker and the cdc"
	local r i addr
	ls_mkdir "$CP_ROLE" etcd --user || die "making etcd's folder failed"
	ls_start "$CP_ROLE" etcd --user -- "$LS_BIN/etcd" --name "$ETCD_NAME" --data-dir "$(ls_dir "$CP_ROLE")/etcd" \
		--listen-client-urls "http://$CP_ADDR:$ETCD_CLIENT_PORT" \
		--advertise-client-urls "http://$CP_ADDR:$ETCD_CLIENT_PORT" \
		--listen-peer-urls "http://$CP_ADDR:$ETCD_PEER_PORT" \
		--initial-advertise-peer-urls "http://$CP_ADDR:$ETCD_PEER_PORT" \
		--initial-cluster "$ETCD_NAME=http://$CP_ADDR:$ETCD_PEER_PORT" \
		"--max-txn-ops=$ETCD_MAX_TXN_OPS" "--max-request-bytes=$ETCD_MAX_REQUEST_BYTES" > /dev/null ||
		die "etcd did not start"
	ls_wait_listen "$CP_ROLE" "$ETCD_CLIENT_PORT" 60 || die "etcd does not listen on $CP_ADDR:$ETCD_CLIENT_PORT"
	ls_start "$CP_ROLE" gateway --user -- "$LS_BIN/dnv-gateway" --grpc-network tcp \
		--grpc-address "$CP_ADDR:$GW_PORT" --etcd-endpoints "$CP_ADDR:$ETCD_CLIENT_PORT" \
		--log-level debug > /dev/null || die "the gateway did not start"
	ls_wait_listen "$CP_ROLE" "$GW_PORT" 60 || die "the gateway does not listen on $CP_ADDR:$GW_PORT"
	ls_start "$CP_ROLE" worker --user -- "$LS_BIN/dnv-worker" --etcd-endpoints "$CP_ADDR:$ETCD_CLIENT_PORT" \
		--roles "$WORKER_ROLES" --vote-interval "$VOTE_INTERVAL" --vote-grace-time "$VOTE_GRACE" \
		--log-level debug > /dev/null || die "the worker did not start"
	ls_start "$CP_ROLE" cdc --user -- "$LS_BIN/dnv-cdc" --etcd-endpoints "$CP_ADDR:$ETCD_CLIENT_PORT" \
		--tr-type tcp --adr-fam ipv4 --tr-addr "$CP_ADDR" --tr-svc-id "$CDC_PORT" \
		--log-level debug > /dev/null || die "the cdc did not start"
	ls_wait_listen "$CP_ROLE" "$CDC_PORT" 60 || die "the cdc does not listen on $CP_ADDR:$CDC_PORT"
	wait_until "$WAIT_CP_READY" "the gateway to answer \`cluster get\`" gateway_serving

	stage 07 "the controller and disk node machines: each its dnv_tgt with its role's config, then its agents; their node checks"
	for r in "${CN_ROLES[@]}"; do
		ls_tgt_start "$r" || die "$r's dnv_tgt did not start"
		ls_cn_agent_start "$r" --grpc-port "$(ls_port "$r" "$GRPC_SLOT")" --tr-port "$(cn_tr_port "$r")" \
			-- --log-level debug > /dev/null || die "$r's cn agent did not start"
	done
	for r in "${DN_ROLES[@]}"; do
		ls_tgt_start "$r" || die "$r's dnv_tgt did not start"
		for ((i = 0; i < DN_AGENTS; i++)); do
			ls_dn_agent_start "$r" "$i" --grpc-port "$(ls_port "$r" $((GRPC_SLOT + i)))" \
				--tr-port "$(ls_port "$r" $((TR_SLOT + i)))" --disk-gib "$DISK_GIB" \
				-- --log-level debug > /dev/null || die "$r's dn agent $i did not start"
		done
	done
	for r in "${CN_ROLES[@]}"; do node_check "$r"; done
	for r in "${DN_ROLES[@]}"; do
		for ((i = 0; i < DN_AGENTS; i++)); do node_check "$r" "$i"; done
	done

	stage 08 "cluster $CLUSTER, its disk nodes (each a location of its own) and its controller nodes"
	ctl_ok cluster create --name "$CLUSTER" --extent-size "$EXTENT_SIZE"
	ctl_ok cluster get --name "$CLUSTER"
	assert_field "$CTL_OUT" '.cluster_conf.dn_bin_conf.extent_size | tostring' "$EXTENT_SIZE" "the stored extent size"
	for r in "${DN_ROLES[@]}"; do
		for ((i = 0; i < DN_AGENTS; i++)); do
			addr=$(dn_addr "$r" "$i")
			wait_until "$WAIT_AGENT" "dn create $addr to be accepted" \
				ctl_create_try dn create --addr "$addr" --tr-type tcp --adr-fam ipv4 \
				--tr-addr "${LS_ADDR[$r]}" --tr-svc-id "$(ls_port "$r" $((TR_SLOT + i)))" --location "$r-a$i"
		done
	done
	for r in "${CN_ROLES[@]}"; do
		addr=$(cn_addr "$r")
		wait_until "$WAIT_AGENT" "cn create $addr to be accepted" \
			ctl_create_try cn create --addr "$addr" --tr-type tcp --adr-fam ipv4 \
			--tr-addr "${LS_ADDR[$r]}" --tr-svc-id "$(cn_tr_port "$r")" --location "$r"
	done
	for r in "${DN_ROLES[@]}"; do
		for ((i = 0; i < DN_AGENTS; i++)); do
			addr=$(dn_addr "$r" "$i")
			wait_until "$WAIT_PROVISION" "the disk node $addr ($r agent $i) ready and formatted" dn_node_ready "$addr"
		done
	done
	for r in "${CN_ROLES[@]}"; do
		addr=$(cn_addr "$r")
		wait_until "$WAIT_PROVISION" "the controller node $addr ($r) ready" cn_node_ready "$addr"
	done
	log "  the dnv stack serves cluster $CLUSTER: ${#DN_ROLES[@]} disk node machines of $DN_AGENTS disks," \
		"${#CN_ROLES[@]} controller nodes"
}

# ---------------------------------------------------------------------------
# The driver's deployment (csi.md, Deployment)
# ---------------------------------------------------------------------------

# with_debug_log prints the plugin manifest on stdin with --log-level=debug
# added to the dnv-csi container's arguments, right after its subcommand, at
# that line's indent; it fails when the manifest has no such line.
with_debug_log() {
	awk '
	    { print }
	    !done && /^[[:space:]]*- (controller|node)$/ {
	        sub(/- .*/, "- --log-level=debug"); print; done = 1
	    }
	    END { exit done ? 0 : 1 }'
}

# controller_manifest prints controller.yaml for the lane: the plugins at
# debug; one copy, replaced by a new one only once the old one is gone, as
# two copies on the one node would take its one probe port; the pod on the
# node's own network, from which the gateway's loopback address is reached.
controller_manifest() {
	local m
	m=$(with_debug_log < "$DEPLOY_DIR/controller.yaml") ||
		die "controller.yaml has no dnv-csi subcommand line to add --log-level to"
	awk '
	    /^  replicas: [0-9]+$/ && !r { print "  replicas: 1"; print "  strategy:"; print "    type: Recreate"; r = 1; next }
	    /^      serviceAccountName: / && !h { print; print "      hostNetwork: true"; h = 1; next }
	    { print }
	    END { exit (r && h) ? 0 : 1 }' <<< "$m" ||
		die "controller.yaml has no replicas line or no pod serviceAccountName line to set the lane's shape at"
}

# node_manifest prints node.yaml for the lane: the plugin at debug, and the
# node's identity folder the run's own, so that every connection the plugin
# makes carries host0's host NQN.
node_manifest() {
	local m
	m=$(with_debug_log < "$DEPLOY_DIR/node.yaml") ||
		die "node.yaml has no dnv-csi subcommand line to add --log-level to"
	awk -v dir="$NODE_ID_DIR" '
	    /^            path: \/etc\/nvme$/ { sub(/\/etc\/nvme$/, dir); n++ }
	    { print }
	    END { exit n == 1 ? 0 : 1 }' <<< "$m" ||
		die "node.yaml has not one hostPath /etc/nvme to point at the run's identity folder"
}

storage_class() { # <name> <legs> [<fstype>]
	kc_apply << EOF || die "applying the storage class $1 failed"
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: $1
provisioner: $DRIVER_NAME
parameters:
  cluster: $CLUSTER
  legs: "$2"
  cntlrs: "2"
${3:+  csi.storage.k8s.io/fstype: $3}
reclaimPolicy: Delete
volumeBindingMode: Immediate
EOF
}

driver_up() {
	stage 09 "the driver deployed from the manifests: $DRIVER_NAME in $DRIVER_NS, its config map and the cases' storage classes"
	local f m out
	for f in namespace csidriver controller-serviceaccount node-serviceaccount \
		controller-clusterrole controller-clusterrolebinding controller-role controller-rolebinding; do
		kc_apply < "$DEPLOY_DIR/$f.yaml" || die "applying $f.yaml failed"
	done
	kc_apply << EOF || die "applying the config map failed"
apiVersion: v1
kind: ConfigMap
metadata:
  name: dnv-csi-config
  namespace: $DRIVER_NS
data:
  gatewayAddress: "$CP_ADDR:$GW_PORT"
  cdcAddresses: "$CP_ADDR:$CDC_PORT"
EOF
	m=$(controller_manifest)
	kc_apply <<< "$m" || die "applying controller.yaml failed"
	m=$(node_manifest)
	kc_apply <<< "$m" || die "applying node.yaml failed"
	storage_class "$SC_NAME" 2
	# xfs through the key Kubernetes reserves for a class's filesystem (csi.md
	# CSI12).
	storage_class "$SC_XFS" 2 xfs
	storage_class "$SC_LEGS1" 1
	storage_class "$SC_LEGS3" 3
	kc -n "$DRIVER_NS" rollout status deploy/dnv-csi-controller "--timeout=${WAIT_ROLLOUT}s" > /dev/null ||
		die "the controller plugin did not roll out"
	kc -n "$DRIVER_NS" rollout status ds/dnv-csi-node "--timeout=${WAIT_ROLLOUT}s" > /dev/null ||
		die "the node plugin did not roll out"
	kc_apply << EOF || die "creating the test namespace failed"
apiVersion: v1
kind: Namespace
metadata:
  name: $TEST_NS
EOF
	DRIVER_UP=1
	kc -n "$DRIVER_NS" get pods -o wide >&2 || true

	stage 10 "the driver's shape: the controller copy leads through both leases, the critical priorities, the node probe on the loopback alone"
	wait_until "$WAIT_LEASE" "both leases held by the controller copy" leases_held
	assert_eq "$(pods_priority app=dnv-csi-controller)" \
		"$(kc get priorityclass system-cluster-critical -o 'jsonpath={.value}')" "the controller copy's priority"
	assert_eq "$(pods_priority app=dnv-csi-node)" \
		"$(kc get priorityclass system-node-critical -o 'jsonpath={.value}')" "the node pod's priority"
	out=$(csi_helper listen_addrs 9809) || die "reading the node probe's addresses failed"
	assert_eq "$(tr '\n' ' ' <<< "$out")" "127.0.0.1 " "the addresses the node plugin's probe listens on"

	stage 11 "the controller plugin, its container's first process, takes SIGUSR1 and SIGUSR2"
	plugin_signals
}

# leases_held answers whether both sidecar leases name the controller copy
# that runs. A sidecar names itself by its host name, which on the node's
# own network is the node's.
leases_held() {
	local holders pods l p ok
	holders=$(lease_holders) || return 1
	pods=$(kc -n "$DRIVER_NS" get pods -l app=dnv-csi-controller \
		--field-selector status.phase=Running -o 'jsonpath={.items[*].metadata.name}') || return 1
	WAIT_DETAIL="holders $(tr '\n' ' ' <<< "$holders"), running copies ${pods:-none}, the node $NODE"
	[[ -n $pods && $(grep -c . <<< "$holders") == 2 ]] || return 1
	for l in $holders; do
		ok=0
		[[ ${l,,} != "${NODE,,}"* ]] || ok=1
		for p in $pods; do
			[[ $l != "$p"* ]] || ok=1
		done
		((ok)) || return 1
	done
}

# lease_holders prints the holder of each sidecar lease, the provisioner's
# and the attacher's.
lease_holders() {
	local l
	for l in csi-dnv-io external-attacher-leader-csi-dnv-io; do
		kc -n "$DRIVER_NS" get lease "$l" -o 'jsonpath={.spec.holderIdentity}{"\n"}' 2> /dev/null || return 1
	done
}

pods_priority() { # <label selector>
	kc -n "$DRIVER_NS" get pods -l "$1" -o 'jsonpath={range .items[*]}{.spec.priority}{"\n"}{end}' |
		sort -u | tr -d '\n'
}

ctl_pod() {
	kc -n "$DRIVER_NS" get pods -l app=dnv-csi-controller --field-selector status.phase=Running \
		-o 'jsonpath={.items[0].metadata.name}'
}

# level_changes prints the "log level changed" records of a plugin's log on
# stdin, one line each: the old level, the new one, the signal (log.md R13).
level_changes() {
	"$JQ" -Rr 'fromjson? | objects | select(.msg == "log level changed") | "\(.from) \(.log_level) \(.signal)"'
}

# plugin_signals sends SIGUSR1, then SIGUSR2, to the controller plugin, the
# first process of its container, from the node as root, as the operations
# doc's Kubernetes step does, and waits for the record of each: the plugin
# runs at debug, so both name debug, SIGUSR2 its start level.
plugin_signals() {
	local pod sig before n i want out
	pod=$(ctl_pod) || die "reading the controller plugin's pod failed"
	[[ -n $pod ]] || die "no running controller plugin pod"
	for sig in USR1 USR2; do
		before=$( (kc -n "$DRIVER_NS" logs "$pod" -c dnv-csi --tail=-1 2> /dev/null || true) | level_changes | wc -l)
		out=$(csi_helper csi_signal "$pod" "$sig" 2>&1) || die "SIG$sig to the controller plugin of $pod failed: $out"
		n=$before
		for ((i = 0; i < 20; i++)); do
			n=$( (kc -n "$DRIVER_NS" logs "$pod" -c dnv-csi --tail=-1 2> /dev/null || true) | level_changes | wc -l)
			((n > before)) && break
			sleep 1
		done
		((n > before)) || die "the controller plugin logged no level change after SIG$sig"
		want="debug debug user defined signal ${sig#USR}"
		assert_eq "$( (kc -n "$DRIVER_NS" logs "$pod" -c dnv-csi --tail=-1 2> /dev/null || true) |
			level_changes | tail -n 1)" "$want" "the controller plugin's level change on SIG$sig"
	done
}

ns_gone() { ! kc get namespace "$1" > /dev/null 2>&1; }

driver_pvs_gone() {
	local out
	out=$(kc get pv -o "jsonpath={.items[?(@.spec.csi.driver==\"$DRIVER_NAME\")].metadata.name}") || return 1
	WAIT_DETAIL=$out
	[[ -z $out ]]
}

# driver_down removes the test namespace, waits until no volume of the
# driver's is left, then removes the driver and its cluster-wide objects.
driver_down() {
	kc delete namespace "$TEST_NS" --ignore-not-found --wait=false > /dev/null ||
		die "deleting the namespace $TEST_NS failed"
	wait_until "$WAIT_NS_GONE" "the namespace $TEST_NS gone" ns_gone "$TEST_NS"
	wait_until "$WAIT_DRAIN" "no volume of the driver's left" driver_pvs_gone
	DRIVER_UP=0
	kc delete storageclass "$SC_NAME" "$SC_XFS" "$SC_LEGS1" "$SC_LEGS3" --ignore-not-found > /dev/null ||
		die "deleting the storage classes failed"
	kc delete namespace "$DRIVER_NS" --ignore-not-found --wait=false > /dev/null ||
		die "deleting the namespace $DRIVER_NS failed"
	wait_until "$WAIT_NS_GONE" "the namespace $DRIVER_NS gone" ns_gone "$DRIVER_NS"
	kc delete csidriver "$DRIVER_NAME" --ignore-not-found > /dev/null || die "deleting the CSIDriver failed"
	kc delete clusterrolebinding dnv-csi-controller --ignore-not-found > /dev/null ||
		die "deleting the cluster role binding failed"
	kc delete clusterrole dnv-csi-controller --ignore-not-found > /dev/null || die "deleting the cluster role failed"
}

save_driver_logs() {
	csi_helper k8s_logs "$DRIVER_NS" "$LANE_DIR/k8s" > /dev/null 2>&1 || log "  (the driver's container logs not saved)"
}

# ---------------------------------------------------------------------------
# The plugins as processes: the csi-local form, and the sanity case
# ---------------------------------------------------------------------------

# ctl_start starts a controller plugin process on cp0 with a cdc list; each
# start is a process of its own name, ctl<N>, on the one socket.
ctl_start() { # <cdc list>
	CTL_N=$((CTL_N + 1))
	CTL_NAME=ctl$CTL_N
	ls_mkdir "$CP_ROLE" csi || die "making the controller plugin's folder failed"
	lane_sudo rm -f "$CTL_SOCK" || die "removing $CTL_SOCK failed"
	ls_start "$CP_ROLE" "$CTL_NAME" -- "$LS_BIN/dnv-csi" controller --csi-address "$CTL_SOCK" \
		--gateway-address "$CP_ADDR:$GW_PORT" --cdc-addresses "$1" --log-level debug > /dev/null ||
		die "the controller plugin did not start"
	wait_until "$WAIT_SHORT" "the controller plugin's socket $CTL_SOCK" lane_sudo test -S "$CTL_SOCK"
}

ctl_stop() {
	[[ -n $CTL_NAME ]] || return 0
	ls_stop "$CP_ROLE" "$CTL_NAME" > /dev/null || die "the controller plugin did not stop"
	CTL_NAME=""
}

# node_start starts the node plugin process on host0, with host0's identity
# files and the suite's cdc as its list.
node_start() {
	NODE_N=$((NODE_N + 1))
	NODE_NAME=node$NODE_N
	ls_mkdir "$HOST_ROLE" csi || die "making the node plugin's folder failed"
	lane_sudo rm -f "$NODE_SOCK" || die "removing $NODE_SOCK failed"
	ls_start "$HOST_ROLE" "$NODE_NAME" -- "$LS_BIN/dnv-csi" node --csi-address "$NODE_SOCK" \
		--cdc-addresses "$CP_ADDR:$CDC_PORT" --hostnqn-file "$NODE_ID_DIR/hostnqn" \
		--hostid-file "$NODE_ID_DIR/hostid" --log-level debug > /dev/null ||
		die "the node plugin did not start"
	wait_until "$WAIT_SHORT" "the node plugin's socket $NODE_SOCK" lane_sudo test -S "$NODE_SOCK"
}

node_stop() {
	[[ -n $NODE_NAME ]] || return 0
	ls_stop "$HOST_ROLE" "$NODE_NAME" > /dev/null || die "the node plugin did not stop"
	NODE_NAME=""
}

local_up() {
	stage 09 "the plugins as processes: the controller plugin on cp0, the node plugin on host0 with host0's identity"
	local before n i want sig
	ctl_start "$CP_ADDR:$CDC_PORT"
	node_start
	call_ok "$NODE_SOCK" NodeGetInfo '{}'
	assert_field "$CALL_OUT" .node_id "$HOST_NQN" "the node plugin's node id"
	call_ok "$CTL_SOCK" GetPluginInfo '{}'
	assert_field "$CALL_OUT" .name "$DRIVER_NAME" "the controller plugin's name"

	stage 10 "the controller plugin takes SIGUSR1 and SIGUSR2"
	for sig in USR1 USR2; do
		before=$( (lane_sudo cat "$(ls_log "$CP_ROLE" "$CTL_NAME")" || true) | level_changes | wc -l)
		ls_signal "$CP_ROLE" "$CTL_NAME" "$sig" || die "SIG$sig to the controller plugin failed"
		n=$before
		for ((i = 0; i < 20; i++)); do
			n=$( (lane_sudo cat "$(ls_log "$CP_ROLE" "$CTL_NAME")" || true) | level_changes | wc -l)
			((n > before)) && break
			sleep 1
		done
		((n > before)) || die "the controller plugin logged no level change after SIG$sig"
		want="debug debug user defined signal ${sig#USR}"
		assert_eq "$( (lane_sudo cat "$(ls_log "$CP_ROLE" "$CTL_NAME")" || true) | level_changes | tail -n 1)" \
			"$want" "the controller plugin's level change on SIG$sig"
	done
}

# ---------------------------------------------------------------------------
# Reads of the dnv stack, the node and the dnv_tgt processes
# ---------------------------------------------------------------------------

no_pools() {
	ctl_try sp list || return 1
	WAIT_DETAIL=$(jq_of "$CTL_OUT" '(.sp_name // []) | join(" ")')
	[[ $(jq_of "$CTL_OUT" '(.sp_name // []) | length') == 0 ]]
}

# primary_of prints the addr_port of a pool's primary cntlr.
primary_of() { # <pool>
	ctl_try sp get --sp "$1" || return 1
	jq_of "$CTL_OUT" '(.cntlr_list // [])[] | select(.primary == true) | .addr_port'
}

primary_moved() { # <pool> <old addr_port>
	local now
	now=$(primary_of "$1") || return 1
	WAIT_DETAIL="primary ${now:-none}"
	[[ -n $now && $now != "$2" ]]
}

# role_of_addr prints the role whose address an addr_port names.
role_of_addr() { # <addr_port>
	local a=${1%:*} r
	for r in "${CN_ROLES[@]}" "${DN_ROLES[@]}"; do
		if [[ ${LS_ADDR[$r]} == "$a" ]]; then
			printf '%s\n' "$r"
			return 0
		fi
	done
	return 1
}

# pool_roles prints the role of each cntlr of a pool, the primary first.
pool_roles() { # <pool>
	local a
	ctl_try sp get --sp "$1" || return 1
	for a in $(jq_of "$CTL_OUT" '(.cntlr_list // []) | sort_by(.primary != true) | .[].addr_port'); do
		role_of_addr "$a" || return 1
	done
}

# pool_shape checks a pool's shape: one slice, two cntlrs, and LEGS legs in
# every group, its metadata group's and its first data group's among them.
pool_shape() { # <pool> <legs>
	ctl_ok sp get --sp "$1"
	assert_field "$CTL_OUT" '.sp_conf.slice_id_list | length' 1 "the slices of the pool $1"
	assert_field "$CTL_OUT" '.sp_conf.cntlr_id_list | length' 2 "the cntlrs of the pool $1"
	assert_field "$CTL_OUT" '.sp_conf.bdev_conf.redund_conf.redund_mirror.leg_cnt' "$2" "the legs a group of the pool $1"
	assert_field "$CTL_OUT" '.slice_list[0].meta_grp_list[0].leg_list | length' "$2" \
		"the legs of the metadata group of the pool $1"
	assert_field "$CTL_OUT" '.slice_list[0].data_grp_list[0].leg_list | length' "$2" \
		"the legs of the first data group of the pool $1"
}

# node_paths prints the node's paths of the driver's volumes, one line each:
# traddr trsvcid state name ctrl_loss_tmo subnqn.
node_paths() { csi_helper paths "$NQN_CSI" "$HOST_NQN"; }

# paths_of prints the node's paths of one subsystem, "traddr:trsvcid" each,
# sorted.
paths_of() { # <nqn>
	local out
	out=$(node_paths) || return 1
	awk -v n="$1" '$6 == n { print $1 ":" $2 }' <<< "$out" | sort
}

has_path_to() { # <role>
	local out
	out=$(node_paths) || return 1
	WAIT_DETAIL="paths: $(awk '{print $1 ":" $2 "/" $3}' <<< "$out" | tr '\n' ' ')"
	awk -v a="${LS_ADDR[$1]}" '$1 == a { f = 1 } END { exit !f }' <<< "$out"
}

no_path_to() { # <role>
	local out
	out=$(node_paths) || return 1
	WAIT_DETAIL="paths: $(awk '{print $1 ":" $2 "/" $3}' <<< "$out" | tr '\n' ' ')"
	! awk -v a="${LS_ADDR[$1]}" '$1 == a { f = 1 } END { exit !f }' <<< "$out"
}

no_path_of() { # <nqn>
	local out
	out=$(node_paths) || return 1
	WAIT_DETAIL="paths: $(awk -v n="$1" '$6 == n {print $1 ":" $2 "/" $3}' <<< "$out" | tr '\n' ' ')"
	! awk -v n="$1" '$6 == n { f = 1 } END { exit !f }' <<< "$out"
}

host_clean() {
	local out
	out=$(node_paths) || return 1
	WAIT_DETAIL=$(tr '\n' ';' <<< "$out")
	[[ -z $out ]]
}

# every_path_up answers whether the node's paths of a subsystem are those to
# every cntlr of its pool and no other.
every_path_up() { # <pool> <nqn>
	local roles want got r
	roles=$(pool_roles "$1") || return 1
	want=$(for r in $roles; do printf '%s\n' "${LS_ADDR[$r]}"; done | sort)
	got=$(node_paths) || return 1
	got=$(awk -v n="$2" '$6 == n { print $1 }' <<< "$got" | sort)
	WAIT_DETAIL="paths to $(tr '\n' ' ' <<< "$got"), cntlrs at $(tr '\n' ' ' <<< "$want")"
	[[ -n $want && $got == "$want" ]]
}

# loss_tmos prints the distinct controller-loss timeouts of the node's paths
# of a subsystem.
loss_tmos() { # <nqn>
	local out
	out=$(node_paths) || return 1
	awk -v n="$1" '$6 == n { print $5 }' <<< "$out" | sort -u | tr '\n' ' ' | sed 's/ $//'
}

# tgt_admits answers whether a role's dnv_tgt admits a host to a subsystem:
# 0 it does, 1 it does not or holds no such subsystem, 2 the listing did not
# answer, which never passes for "does not".
tgt_admits() { # <role> <nqn> <host nqn>
	local out
	out=$(ls_rpc "$1" nvmf_get_subsystems 2> /dev/null) || return 2
	printf '%s' "$out" | "$JQ" -e --arg n "$2" --arg h "$3" \
		'any(.[]; .nqn == $n and any(.hosts[]?; .nqn == $h))' > /dev/null || return 1
}

# tgt_ctrl_listed answers whether a role's dnv_tgt lists a controller of the
# node's host NQN on a subsystem: 0 it does, 1 it does not, 2 unread.
tgt_ctrl_listed() { # <role> <nqn>
	local out
	out=$(ls_rpc "$1" nvmf_subsystem_get_controllers "{\"nqn\":\"$2\"}" 2> /dev/null) || return 2
	printf '%s' "$out" | "$JQ" -e --arg h "$HOST_NQN" 'any(.[]; .hostnqn == $h)' > /dev/null || return 1
}

# off_list answers whether the gateway's record of a subsystem no longer
# names a host among its allowed hosts, as once a detach's write landed; a
# record that lacks the subsystem, or a read that fails, answers no.
off_list() { # <pool> <nqn> <host nqn>
	local out
	ctl_try ss list --sp "$1" || return 1
	out=$(jq_of "$CTL_OUT" ".nqn_to_subsystem[\"$2\"] | if . == null then \"MISSING\" else (.allowed_hosts // [])[] end") ||
		return 1
	[[ $out != MISSING ]] && ! grep -qxF "$3" <<< "$out"
}

# tgt_clean answers whether a role's dnv_tgt holds no object but those whose
# name the regular expression finds.
tgt_clean() { # <role> <allow re>
	local out rc=0
	out=$(ls_helper listing "$(ls_tgt_sock "$1")" "$2" 2>&1) || rc=$?
	WAIT_DETAIL="$1: $(tr '\n' ' ' <<< "$out")"
	((rc == 0))
}

# nothing_left is the ending every volume case shares: no pool in the
# cluster, no object of a volume in any dnv_tgt, no path of the driver's on
# the node, and no process of the suite but those that run between cases.
nothing_left() {
	local r
	wait_until "$WAIT_DRAIN" "every pool of the cluster drained" no_pools
	for r in "${CN_ROLES[@]}"; do
		wait_until "$WAIT_HOST_CLEAN" "$r's dnv_tgt to hold nothing" tgt_clean "$r" ""
	done
	for r in "${DN_ROLES[@]}"; do
		wait_until "$WAIT_HOST_CLEAN" "$r's dnv_tgt to hold its disks and stores alone" tgt_clean "$r" "$DN_KEEP_RE"
	done
	wait_until "$WAIT_HOST_CLEAN" "the node to hold no path of the driver's volumes" host_clean
	ls_proc_residue "$PROC_KEEP_RE" || die "a process of the case is left (above)"
}

worker_stop() {
	ls_signal "$CP_ROLE" worker STOP || die "SIGSTOP to the worker failed"
	WORKER_STOPPED=1
}

worker_cont() {
	ls_signal "$CP_ROLE" worker CONT || die "SIGCONT to the worker failed"
	WORKER_STOPPED=0
}

agent_stop() { # <role>
	ls_signal "$1" agent STOP || die "SIGSTOP to $1's cn agent failed"
	STOPPED_AGENTS+=("$1")
}

agent_cont() { # <role>
	local r keep=()
	ls_signal "$1" agent CONT || die "SIGCONT to $1's cn agent failed"
	for r in "${STOPPED_AGENTS[@]}"; do
		[[ $r == "$1" ]] || keep+=("$r")
	done
	STOPPED_AGENTS=("${keep[@]}")
}

# cut_cns drops, in the suite's own nftables table, every packet to each
# controller node's host-facing listener: the node is cut off from every
# controller node, and from nothing else.
cut_cns() { # <tag>
	local r
	for r in "${CN_ROLES[@]}"; do
		ls_nft_cut_listener "$1" "${LS_ADDR[$r]}" "$(cn_tr_port "$r")" || die "the cut of $r's listener failed"
	done
}

proc_done() { lane_sudo test -s "$(ls_dir "$1")/$2.rc"; }
proc_rc() { lane_sudo cat "$(ls_dir "$1")/$2.rc"; }

# wait_proc waits for a process of the suite to end, stopping it when it
# outlives the bound.
wait_proc() { # <role> <name> <secs> <label>
	local end=$((SECONDS + $3))
	until proc_done "$1" "$2"; do
		if ((SECONDS >= end)); then
			ls_stop "$1" "$2" TERM 10 > /dev/null 2>&1 || ls_kill "$1" "$2" > /dev/null 2>&1 || true
			die "$4 did not end within $3 s"
		fi
		sleep 10
	done
}

dev_ready() { # <device> <bytes>
	local out
	out=$(csi_helper blockdev "$1") || return 1
	WAIT_DETAIL="read '$out'"
	[[ ${out%% *} == "$2" ]]
}

# ---------------------------------------------------------------------------
# The crash scan (CSI21)
# ---------------------------------------------------------------------------

# panic_pods reads every log of the driver's containers, the previous run's
# of a container that restarted too, for Go's crash report; a restart alone
# fails nothing, as a sidecar that loses its lease exits by design (CSI19).
panic_pods() {
	local out
	out=$(csi_helper k8s_crash "$DRIVER_NS" 2>&1) || die "reading the driver's container logs failed: $out"
	log "  crash scan of the driver's containers: $(grep '^read ' <<< "$out" || echo 'no count')"
	grep -E '^(restarts|nolog) ' <<< "$out" | sed 's/^/  /' >&2 || true
	if grep -q '^crash ' <<< "$out"; then
		die "a driver container crashed: $(grep '^crash ' <<< "$out" | head -n 5 | tr '\n' ' ')"
	fi
}

# panic_scan reads every log of the run's processes: dnv_tgt's sanitizer and
# failed-assert lines, the Go programs' crash lines; then the driver's
# containers' while the driver is up.
panic_scan() {
	local out rc=0
	out=$(ls_crash_scan 2>&1) || rc=$?
	((rc == 0)) || die "a crash line in a log of the run: $(head -n 10 <<< "$out" | tr '\n' ' ')"
	if [[ $FORM == k8s ]] && ((DRIVER_UP)); then
		panic_pods
	fi
}

# ---------------------------------------------------------------------------
# Kubernetes helpers of the cases
# ---------------------------------------------------------------------------

pod_phase() { kc get pod -n "$TEST_NS" "$1" -o 'jsonpath={.status.phase}' 2> /dev/null; }
pod_running() { [[ $(pod_phase "$1") == Running ]]; }
pvc_bound() { [[ $(kc get pvc -n "$TEST_NS" "$1" -o 'jsonpath={.status.phase}' 2> /dev/null) == Bound ]]; }
pvc_volume() { kc get pvc -n "$TEST_NS" "$1" -o 'jsonpath={.spec.volumeName}'; }
pod_gone() { ! kc get pod -n "$TEST_NS" "$1" > /dev/null 2>&1; }
pvc_gone() { ! kc get pvc -n "$TEST_NS" "$1" > /dev/null 2>&1; }
pv_gone() { ! kc get pv "$1" > /dev/null 2>&1; }
# pv_attr prints an attribute of a volume's record, which must be there.
pv_attr() { # <pv> <attribute>
	local v
	v=$(kc get pv "$1" -o "jsonpath={.spec.csi.volumeAttributes.$2}") || die "reading the $2 of the volume $1 failed"
	[[ -n $v ]] || die "the record of the volume $1 has no $2"
	printf '%s\n' "$v"
}

# pod_marked answers whether a pod's step wrote its marker, done or failed.
pod_marked() { # <pod> <marker path>
	local m
	m=$(kc_exec "$1" sh -c "cat $2 2>/dev/null" 2> /dev/null) || return 1
	[[ -n $m ]]
}

# pod_settled answers once a pod runs or has ended, so a pod whose script
# fails stops the wait at once.
pod_settled() {
	case $(pod_phase "$1") in
	Running | Failed | Succeeded) return 0 ;;
	esac
	return 1
}

claim() { # <name> <size> <Filesystem|Block> [class]
	kc_apply << EOF || die "applying the claim $1 failed"
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $1
  namespace: $TEST_NS
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: ${4:-$SC_NAME}
  volumeMode: $3
  resources:
    requests:
      storage: $2
EOF
}

# io_pod applies a pod that runs a shell script over a claim mounted at
# /data (a filesystem claim) or given as /dev/dnv (a block claim); it runs
# the driver's image, which carries the tools.
io_pod() { # <pod> <claim> <Filesystem|Block> <script>
	local volume
	if [[ $3 == Block ]]; then
		volume="      volumeDevices:
        - name: vol
          devicePath: /dev/dnv"
	else
		volume="      volumeMounts:
        - name: vol
          mountPath: /data"
	fi
	kc_apply << EOF || die "applying the pod $1 failed"
apiVersion: v1
kind: Pod
metadata:
  name: $1
  namespace: $TEST_NS
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 2
  containers:
    - name: io
      image: $IMAGE
      imagePullPolicy: IfNotPresent
      command: ["sh", "-c"]
      args:
        - |
$(printf '%s\n' "$4" | sed 's/^/          /')
$volume
  volumes:
    - name: vol
      persistentVolumeClaim:
        claimName: $2
EOF
}

# run_pod applies a pod and waits for it to run and mark its step done.
run_pod() { # <pod> <claim> <mode> <script> [marker]
	io_pod "$1" "$2" "$3" "$4"
	wait_until "$WAIT_POD" "pod $1 to run" pod_settled "$1"
	if ! pod_running "$1"; then
		kc logs -n "$TEST_NS" "$1" --tail=20 >&2 || true
		die "pod $1 ended with phase $(pod_phase "$1") instead of running"
	fi
	wait_until "$WAIT_POD" "pod $1 to finish its step" pod_marked "$1" "${5:-/data/marker}"
	assert_eq "$(kc_exec "$1" cat "${5:-/data/marker}")" "done" "the step of pod $1"
}

delete_pod() { # <pod>
	kc delete pod -n "$TEST_NS" "$1" --ignore-not-found --wait=false > /dev/null || die "deleting pod $1 failed"
	wait_until "$WAIT_POD" "pod $1 gone" pod_gone "$1"
}

delete_claim() { # <claim>
	local pv
	pv=$(pvc_volume "$1") || pv=""
	kc delete pvc -n "$TEST_NS" "$1" --ignore-not-found --wait=false > /dev/null || die "deleting claim $1 failed"
	wait_until "$WAIT_PVC" "claim $1 gone" pvc_gone "$1"
	[[ -z $pv ]] || wait_until "$WAIT_PVC" "volume $pv gone" pv_gone "$pv"
}

bound_volume() { # <claim>: waits for the claim's binding and prints its volume
	local pv
	wait_until "$WAIT_PVC" "claim $1 Bound" pvc_bound "$1"
	pv=$(pvc_volume "$1") || die "reading the volume of claim $1 failed"
	[[ -n $pv ]] || die "the bound claim $1 names no volume"
	printf '%s\n' "$pv"
}

# va_on answers whether a VolumeAttachment of a volume to the node stands: 0
# it does, 1 it does not, 2 the listing did not answer, which never passes
# for "does not".
va_on() { # <pv>
	local out
	out=$(kc get volumeattachments \
		-o 'jsonpath={range .items[*]}{.spec.source.persistentVolumeName} {.spec.nodeName}{"\n"}{end}') ||
		return 2
	awk -v p="$1" -v n="$NODE" '$1 == p && $2 == n { f = 1 } END { exit !f }' <<< "$out"
}

# volume_released answers once the node has let go of a volume: no
# VolumeAttachment, no path. A case's next pod then stages it anew and
# reads it through the device, not through the first pod's page cache.
volume_released() { # <pv> <nqn>
	local rc=0
	va_on "$1" || rc=$?
	WAIT_DETAIL="attachment rc $rc"
	((rc == 1)) || return 1
	no_path_of "$2"
}

# The scripts the IO pods run. A pattern of a size in MiB is written with
# fsync and its digest kept; a check reads it again and compares; the marker
# says the step is done; then the pod sleeps until it is deleted.
write_fs_script() { # <MiB>
	cat << EOF
set -e
dd if=/dev/urandom of=/data/pattern bs=1M count=$1 conv=fsync status=none
sha256sum /data/pattern > /data/sha
sync
echo done > /data/marker
exec sleep 1000000
EOF
}

check_fs_script() {
	cat << 'EOF'
sha256sum -c /data/sha > /tmp/check 2>&1 || true
echo done > /tmp/marker
exec sleep 1000000
EOF
}

# write_block_script writes and reads back a block claim through its device,
# and keeps the logical block size the container reads.
write_block_script() { # <MiB>
	cat << EOF
set -e
blockdev --getss /dev/dnv > /tmp/lbs 2>&1 || echo unread > /tmp/lbs
dd if=/dev/urandom of=/tmp/pattern bs=1M count=$1 status=none
dd if=/tmp/pattern of=/dev/dnv bs=1M count=$1 conv=fsync status=none
want=\$(sha256sum < /tmp/pattern | cut -d' ' -f1)
got=\$(dd if=/dev/dnv bs=1M count=$1 status=none | sha256sum | cut -d' ' -f1)
if [ "\$want" = "\$got" ]; then echo done > /tmp/marker; else echo failed > /tmp/marker; fi
exec sleep 1000000
EOF
}

# write_past_start_script writes a raw block claim past its first MiB alone,
# at MiB 2 to 6, so its first MiB stays zero, as a new thin device's is.
write_past_start_script() {
	cat << 'EOF'
set -e
dd if=/dev/urandom of=/dev/dnv bs=1M seek=2 count=4 conv=fsync status=none
echo done > /tmp/marker
exec sleep 1000000
EOF
}

hold_script() {
	cat << 'EOF'
echo done > /data/marker
exec sleep 1000000
EOF
}

hold_block_script() {
	cat << 'EOF'
echo done > /tmp/marker
exec sleep 1000000
EOF
}

# pod_event_has answers whether an event of a pod holds a text: the
# kubelet's report of a node plugin's refusal.
pod_event_has() { # <pod> <text>
	kc get events -n "$TEST_NS" --field-selector "involvedObject.name=$1" \
		-o 'jsonpath={range .items[*]}{.message}{"\n"}{end}' 2> /dev/null | grep -qF "$2"
}

# hand_pv applies a persistent volume record written by hand over an
# existing dnv volume: a filesystem volume with no may-format mark in its
# attributes, as an operator might write over a volume used raw before
# (csi.md CSI17), bound ahead to a claim, and deleted with its volume when
# the claim goes.
hand_pv() { # <record name> <claim> <volume handle> <nqn> <uuid> <size>
	kc_apply << EOF || die "applying the volume record $1 failed"
apiVersion: v1
kind: PersistentVolume
metadata:
  name: $1
  annotations:
    pv.kubernetes.io/provisioned-by: $DRIVER_NAME
spec:
  capacity:
    storage: $6
  accessModes: [ReadWriteOnce]
  persistentVolumeReclaimPolicy: Delete
  storageClassName: $SC_NAME
  volumeMode: Filesystem
  claimRef:
    namespace: $TEST_NS
    name: $2
  csi:
    driver: $DRIVER_NAME
    volumeHandle: $3
    fsType: ext4
    volumeAttributes:
      nqn: $4
      uuid: $5
EOF
}

node_plugin_pod() {
	kc get pods -n "$DRIVER_NS" -l app=dnv-csi-node -o 'jsonpath={.items[*].metadata.name}' 2> /dev/null
}

node_plugin_gone() {
	local out
	out=$(node_plugin_pod) || return 1
	[[ -z $out ]]
}

node_plugin_ready() {
	[[ $(kc get pods -n "$DRIVER_NS" -l app=dnv-csi-node -o \
		'jsonpath={.items[*].status.containerStatuses[?(@.name=="dnv-csi")].ready}' 2> /dev/null) == true ]]
}

# plugin_away takes the node plugin off the node by a node selector no node
# matches; the node keeps its paths and mounts (CSI16). plugin_back gives it
# back.
plugin_away() {
	panic_pods
	kc -n "$DRIVER_NS" patch ds dnv-csi-node --type merge \
		-p "{\"spec\":{\"template\":{\"spec\":{\"nodeSelector\":{\"$AWAY_LABEL\":\"yes\"}}}}}" > /dev/null ||
		die "keeping the node plugin off the node failed"
	wait_until "$WAIT_POD" "the node plugin to leave the node" node_plugin_gone
}

plugin_back() {
	panic_pods
	kc -n "$DRIVER_NS" patch ds dnv-csi-node --type json \
		-p '[{"op":"remove","path":"/spec/template/spec/nodeSelector"}]' > /dev/null ||
		die "giving the node plugin back to the node failed"
	wait_until "$WAIT_POD" "the node plugin to run on the node" node_plugin_ready
}

# controller_cdcs sets the cdc list of the controller plugin alone: it
# patches the config map and restarts the controller plugin, which reads the
# map at its start. The node plugin keeps the list it started with, since a
# running pod's environment does not follow its config map.
controller_cdcs() { # <ip:port,…>
	kc -n "$DRIVER_NS" patch configmap dnv-csi-config --type merge \
		-p "{\"data\":{\"cdcAddresses\":\"$1\"}}" > /dev/null || die "patching the cdc list of the config map failed"
	panic_pods
	kc -n "$DRIVER_NS" rollout restart deploy/dnv-csi-controller > /dev/null || die "restarting the controller plugin failed"
	kc -n "$DRIVER_NS" rollout status deploy/dnv-csi-controller "--timeout=${WAIT_ROLLOUT}s" > /dev/null ||
		die "the controller plugin did not roll out"
	wait_until "$WAIT_LEASE" "both leases held by the controller copy" leases_held
}

# call_replies prints the replies of a driver pod's plugin to one CSI method
# of the last <secs> seconds: the time, the code, the duration and the error
# of each.
call_replies() { # <pod> <secs> <method>
	kc -n "$DRIVER_NS" logs "$1" -c dnv-csi "--since=${2}s" 2> /dev/null |
		"$JQ" -R -r --arg m "$3" 'fromjson? | objects | select(.msg == "csi reply" and
			(.method // "" | endswith($m))) | "\(.time) \(.code) \(.duration_ms) ms \(.error // "")"' 2> /dev/null |
		tail -n 16
}

# unstage_refused answers whether the node plugin has refused an unstage
# since t0 (SECONDS) because another unstage of the volume ran;
# unstage_held whether it has refused one because the volume's device is
# still held; unstage_done whether an unstage has answered OK.
unstage_refused() { call_replies "$1" $((SECONDS - $2 + 10)) NodeUnstageVolume | grep -q ' Aborted .*another unstage of volume'; }
unstage_held() { call_replies "$1" $((SECONDS - $2 + 10)) NodeUnstageVolume | grep -q ' FailedPrecondition .*is still held'; }
unstage_done() { call_replies "$1" $((SECONDS - $2 + 10)) NodeUnstageVolume | grep -q ' OK '; }

capacity_published() {
	local out
	out=$(kc get csistoragecapacities -A -o \
		"jsonpath={range .items[?(@.storageClassName==\"$SC_NAME\")]}{.capacity}{\"\n\"}{end}" 2> /dev/null) || return 1
	[[ -n $out ]] && ! grep -qxE '0|' <<< "$out"
}

# quantity_bytes prints the bytes of a Kubernetes quantity as the
# provisioner writes a capacity, a whole number of bytes with a binary
# suffix where the number divides by it ("18Gi"), and nothing for any other
# form.
quantity_bytes() { # <quantity>
	local q=$1 n mul=1
	case $q in
	*Ki) n=${q%Ki} mul=$((1 << 10)) ;;
	*Mi) n=${q%Mi} mul=$((1 << 20)) ;;
	*Gi) n=${q%Gi} mul=$((1 << 30)) ;;
	*Ti) n=${q%Ti} mul=$((1 << 40)) ;;
	*Pi) n=${q%Pi} mul=$((1 << 50)) ;;
	*) n=$q ;;
	esac
	[[ $n =~ ^[0-9]+$ ]] || return 0
	printf '%s\n' "$((n * mul))"
}

# capacity_is_the_gateways answers whether the capacity object of the
# suite's class holds the gateway's answer for the class's pool shape, two
# legs, two cntlrs and one slice: its placeable bytes (csi.md CSI11).
capacity_is_the_gateways() {
	local cap want
	ctl_exec cluster get-capacity --name "$CLUSTER" --leg-cnt 2 --cntlr-cnt 2 --slice-cnt 1
	[[ $CTL_RC == 0 ]] || return 1
	want=$(jq_of "$CTL_OUT" '.space.placeable_bytes // "" | tostring')
	cap=$(kc get csistoragecapacities -A -o \
		"jsonpath={range .items[?(@.storageClassName==\"$SC_NAME\")]}{.capacity}{end}" 2> /dev/null) || return 1
	CAPACITY_SEEN="$cap, the gateway's $want"
	WAIT_DETAIL=$CAPACITY_SEEN
	[[ -n $want && $(quantity_bytes "$cap") == "$want" ]]
}

# ---------------------------------------------------------------------------
# The cases on k3s (csi.md, The cases)
# ---------------------------------------------------------------------------

case_volume() {
	CASE=volume
	local pv nqn uuid out bytes lbs hpv handle hnqn huuid info xpv uid plugin bpv
	stage 01 "the class's capacity object holds the gateway's placeable bytes; a filesystem claim is a pool of one slice, two cntlrs and two legs on 4096-byte blocks; a pod writes a pattern"
	wait_until "$WAIT_CAPACITY" "the capacity object of the class $SC_NAME" capacity_published
	wait_until "$WAIT_CAPACITY" "the capacity object of $SC_NAME to hold the gateway's placeable bytes" \
		capacity_is_the_gateways
	log "  capacity object $CAPACITY_SEEN"
	claim v0 1Gi Filesystem
	pv=$(bound_volume v0)
	nqn=$(pv_attr "$pv" nqn)
	uuid=$(pv_attr "$pv" uuid)
	log "  claim v0 is volume $pv, subsystem $nqn"
	pool_shape "$pv" 2
	run_pod w0 v0 Filesystem "$(write_fs_script 64)"
	out=$(csi_helper blockdev "/dev/disk/by-id/nvme-uuid.$uuid") || die "reading the volume's device failed"
	read -r bytes lbs <<< "$out"
	assert_eq "${lbs:-}" 4096 "the logical block size of the volume's device"
	assert_eq "${bytes:-}" $((1 << 30)) "the bytes of the volume's device"

	stage 02 "the pod goes and the node lets go of the volume; a new pod reads the pattern back, every path reconnecting without end"
	delete_pod w0
	wait_until "$WAIT_DETACH" "the node to let go of $pv" volume_released "$pv" "$nqn"
	run_pod r1 v0 Filesystem "$(check_fs_script)" /tmp/marker
	assert_eq "$(kc_exec r1 cat /tmp/check)" "/data/pattern: OK" "the pattern read back"
	# The node plugin's paths reconnect without end (csi.md CSI14): the
	# kernel shows the controller-loss timeout of each as "off".
	assert_eq "$(loss_tmos "$nqn")" off "the controller-loss timeout of the node's paths to the volume"
	delete_pod r1

	stage 03 "a raw block claim of 4096-byte blocks, written and read through the device"
	claim b0 512Mi Block
	bpv=$(bound_volume b0)
	run_pod wb b0 Block "$(write_block_script 16)" /tmp/marker
	out=$(csi_helper blockdev "/dev/disk/by-id/nvme-uuid.$(pv_attr "$bpv" uuid)") || die "reading b0's device failed"
	assert_eq "${out#* }" 4096 "the logical block size of b0's device"
	log "  the pod reads a logical block size of $(kc_exec wb cat /tmp/lbs)"
	delete_pod wb

	# A raw block volume written past its first MiB alone, kept by its
	# reclaim policy Retain, and given to Kubernetes again as a filesystem
	# volume by a record written by hand with no may-format mark: the node
	# plugin refuses its stage, naming the mark (csi.md CSI17), and the pod
	# stays waiting.
	stage 04 "a volume record written by hand is not formatted"
	claim h0 512Mi Block
	hpv=$(bound_volume h0)
	run_pod wh h0 Block "$(write_past_start_script)" /tmp/marker
	delete_pod wh
	handle=$(kc get pv "$hpv" -o 'jsonpath={.spec.csi.volumeHandle}') || die "reading the handle of $hpv failed"
	hnqn=$(pv_attr "$hpv" nqn) || die "reading the nqn of $hpv failed"
	huuid=$(pv_attr "$hpv" uuid) || die "reading the uuid of $hpv failed"
	[[ -n $handle && -n $hnqn && -n $huuid ]] ||
		die "the record $hpv lacks its handle ($handle), nqn ($hnqn) or uuid ($huuid)"
	kc patch pv "$hpv" -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}' > /dev/null ||
		die "keeping the volume of $hpv failed"
	kc delete pvc -n "$TEST_NS" h0 --wait=false > /dev/null || die "deleting claim h0 failed"
	wait_until "$WAIT_PVC" "claim h0 gone" pvc_gone h0
	wait_until "$WAIT_DETACH" "the node to let go of $hpv" volume_released "$hpv" "$hnqn"
	kc delete pv "$hpv" --wait=false > /dev/null || die "deleting the record $hpv failed"
	wait_until "$WAIT_PVC" "the record $hpv gone" pv_gone "$hpv"
	hand_pv h1-by-hand h1 "$handle" "$hnqn" "$huuid" 512Mi
	# The claim names the record, so it binds to it and never to a new
	# volume the provisioner would make, which would carry the mark.
	kc_apply << EOF || die "applying the claim h1 failed"
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: h1
  namespace: $TEST_NS
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: $SC_NAME
  volumeMode: Filesystem
  volumeName: h1-by-hand
  resources:
    requests:
      storage: 512Mi
EOF
	assert_eq "$(bound_volume h1)" h1-by-hand "the record claim h1 binds to"
	io_pod rh h1 Filesystem "$(hold_script)"
	wait_until "$WAIT_POD" "the node plugin to refuse the stage of h1" pod_event_has rh "has no may-format=true"
	! pod_running rh || die "pod rh runs over a volume the driver did not make for a filesystem"
	delete_pod rh
	delete_claim h1

	# The node plugin formats xfs with the maker's profile of kernel 6.1
	# (csi.md CSI17), which turns off two features the image's maker turns
	# on by default: both off shows the profile was used. xfs_info needs the
	# mount's device node, which an ordinary pod's /dev lacks, so it runs in
	# the node plugin's container, which has the host's /dev and the
	# kubelet's pods folder.
	stage 05 "an xfs claim, formatted with the profile of kernel 6.1"
	claim x0 1Gi Filesystem "$SC_XFS"
	xpv=$(bound_volume x0)
	run_pod wx x0 Filesystem "$(hold_script)"
	uid=$(kc get pod -n "$TEST_NS" wx -o 'jsonpath={.metadata.uid}') || die "reading the uid of pod wx failed"
	plugin=$(node_plugin_pod) || die "reading the node plugin's pod failed"
	[[ -n $uid && -n $plugin ]] || die "pod wx has no uid ($uid) or the node no node plugin pod ($plugin)"
	info=$(kc -n "$DRIVER_NS" exec "$plugin" -c dnv-csi -- \
		xfs_info "/var/lib/kubelet/pods/$uid/volumes/kubernetes.io~csi/$xpv/mount" 2>&1) ||
		die "xfs_info of x0 in the node plugin failed: $info"
	printf '%s\n' "$info" | sed 's/^/  /' >&2
	grep -q 'nrext64=' <<< "$info" || die "xfs_info of x0 names no nrext64 feature: $info"
	grep -qw 'nrext64=0' <<< "$info" || die "the xfs volume x0 has nrext64 on: it was not formatted with the 6.1 profile"
	grep -qw 'rmapbt=0' <<< "$info" || die "the xfs volume x0 has rmapbt on: it was not formatted with the 6.1 profile"
	delete_pod wx

	stage 06 "every delete, and nothing left"
	delete_claim v0
	delete_claim b0
	delete_claim x0
	nothing_left
	log "=== $CASE: PASS"
}

# The failover case's writer: a pattern and its digest, then a loop of 1 MiB
# writes with fsync, counting the writes, the failures and the longest write
# in ms, until /data/stop.
failover_writer_script() {
	cat << 'EOF'
set -e
dd if=/dev/urandom of=/data/pattern bs=1M count=32 conv=fsync status=none
sha256sum /data/pattern > /data/sha
sync
echo done > /data/marker
i=0; fail=0; max=0
while [ ! -f /data/stop ]; do
  s=$(date +%s%N)
  if dd if=/dev/zero of=/data/w bs=1M count=1 conv=fsync status=none 2>/dev/null; then :; else fail=$((fail+1)); fi
  e=$(date +%s%N)
  d=$(( (e - s) / 1000000 ))
  [ "$d" -le "$max" ] || max=$d
  i=$((i+1))
  echo "$i $fail $max" > /data/stat.tmp
  mv /data/stat.tmp /data/stat
done
echo "$i $fail $max" > /data/stat
echo done > /data/stopped
exec sleep 1000000
EOF
}

# case_failover: a pod writes in a loop while the primary's cn agent is
# stopped; after the failover the writer has failed nothing, the node drops
# its path to the old primary, the stall is logged, and the pattern written
# before reads back (csi.md, The cases). The controller plugin's cdc list
# names a dead cdc for the case, so every attach's publish context does: the
# node plugin follows its own list alone (csi.md CSI15).
case_failover() {
	CASE=failover
	local pv nqn old role stat count fail max t0 t1
	stage 01 "a dead cdc in the controller plugin's list; a claim and a pod that writes a pattern, then writes in a loop"
	controller_cdcs "$CP_ADDR:$CDC_PORT,$CP_ADDR:$DEAD_CDC_PORT"
	claim f0 1Gi Filesystem
	pv=$(bound_volume f0)
	nqn=$(pv_attr "$pv" nqn)
	run_pod wf f0 Filesystem "$(failover_writer_script)"
	old=$(primary_of "$pv") || die "reading the primary of $pv failed"
	role=$(role_of_addr "$old") || die "the primary $old is no controller node of the suite"
	log "  the primary of $pv is $old ($role)"
	wait_until "$WAIT_PATHS_UP" "the node to hold a path to the primary on $role" has_path_to "$role"
	sleep 5

	stage 02 "the primary's cn agent stopped (SIGSTOP): the primary moves, the node drops its path to the old primary, the loop fails no write"
	agent_stop "$role"
	t0=$(ls_now) || die "reading the lane's clock failed"
	wait_until "$WAIT_FAILOVER" "the primary of $pv to move away from $old" primary_moved "$pv" "$old"
	t1=$(ls_now) || die "reading the lane's clock failed"
	log "  $(ls_pause "the primary's move after its agent stopped" "$t0" "$t1"); the primary: $(primary_of "$pv")"
	wait_until "$WAIT_PATH_DROP" "the node to drop its path to the old primary on $role" no_path_to "$role"
	# IO goes on against the new primary for a while before the loop stops.
	sleep 20
	kc_exec wf touch /data/stop > /dev/null || die "stopping the write loop failed"
	wait_until "$WAIT_POD" "the write loop to stop" pod_marked wf /data/stopped
	stat=$(kc_exec wf cat /data/stat) || die "reading the loop's counts failed"
	read -r count fail max <<< "$stat"
	log "  writes: $count, failed: $fail;" \
		"$(awk -v m="${max:-0}" 'BEGIN { printf "pause_s=%.2f (the longest write of the loop)", m / 1000 }')"
	assert_ge "${count:-0}" 1 "the writes of the loop"
	assert_eq "${fail:-}" 0 "the writes that failed through the failover"

	stage 03 "the pod goes and the node lets go of the volume; a new pod reads the pattern back through the new primary"
	delete_pod wf
	wait_until "$WAIT_DETACH" "the node to let go of $pv" volume_released "$pv" "$nqn"
	run_pod rf f0 Filesystem "$(check_fs_script)" /tmp/marker
	assert_eq "$(kc_exec rf cat /tmp/check)" "/data/pattern: OK" "the pattern read back after the failover"
	delete_pod rf

	stage 04 "the agent back; delete, the controller plugin's list back, and nothing left"
	agent_cont "$role"
	delete_claim f0
	controller_cdcs "$CP_ADDR:$CDC_PORT"
	nothing_left
	log "=== $CASE: PASS"
}

# case_restart: the node plugin is away while its volume's primary fails
# over, so it misses the cdc's change notice and the node keeps the old
# primary's path; when the plugin comes back, its first pass drops that path
# at once, well before the plugin's timer would (csi.md CSI15).
case_restart() {
	CASE=restart
	local pv old role
	stage 01 "a claim and a pod that holds it"
	claim s0 1Gi Filesystem
	pv=$(bound_volume s0)
	run_pod ws s0 Filesystem "$(hold_script)"
	old=$(primary_of "$pv") || die "reading the primary of $pv failed"
	role=$(role_of_addr "$old") || die "the primary $old is no controller node of the suite"
	log "  the primary of $pv is $old ($role)"
	wait_until "$WAIT_PATHS_UP" "the node to hold a path to the primary on $role" has_path_to "$role"

	stage 02 "the node plugin taken off the node; the node keeps its paths and the mount"
	plugin_away
	has_path_to "$role" || die "the node lost its path to the primary when its node plugin stopped"

	stage 03 "the primary's cn agent stopped (SIGSTOP); the node keeps the old path through the failover"
	agent_stop "$role"
	wait_until "$WAIT_FAILOVER" "the primary of $pv to move away from $old" primary_moved "$pv" "$old"
	log "  the primary moved to $(primary_of "$pv")"
	# The failover's own write takes the old primary out of the discovery
	# records; the cdc's notice of it reaches no plugin on the node.
	sleep 5
	has_path_to "$role" || die "the node dropped the old primary's path with no node plugin on it"

	stage 04 "the node plugin back: its first pass drops the old path"
	plugin_back
	wait_until "$RESTART_DROP" "the node to drop its path to the old primary on $role within ${RESTART_DROP}s of its node plugin's start" \
		no_path_to "$role"
	kc_exec ws sh -c 'echo after > /data/after && sync' > /dev/null ||
		die "the pod cannot write its volume through the new primary"
	kc -n "$DRIVER_NS" rollout status ds/dnv-csi-node "--timeout=${WAIT_ROLLOUT}s" > /dev/null ||
		die "the node plugin did not roll out"

	stage 05 "the agent back; delete, and nothing left"
	agent_cont "$role"
	delete_pod ws
	delete_claim s0
	nothing_left
	log "=== $CASE: PASS"
}

detach_writer_script() {
	cat << 'EOF'
set -e
dd if=/dev/urandom of=/data/pattern bs=1M count=8 conv=fsync status=none
sha256sum /data/pattern > /data/sha
sync
echo done > /tmp/marker
exec sleep 1000000
EOF
}

# The script of the claim's next pod: it checks the pattern the first pod
# wrote, then writes a pattern of its own and checks it.
detach_read_script() {
	cat << 'EOF'
set -e
sha256sum -c /data/sha > /tmp/check 2>&1 || true
dd if=/dev/urandom of=/data/after bs=1M count=16 conv=fsync status=none
sha256sum /data/after > /data/sha-after
sync
sha256sum -c /data/sha-after > /tmp/check-after 2>&1 || true
echo done > /tmp/marker
exec sleep 1000000
EOF
}

# case_detach: a detach ends only once the primary has cut the node, which it
# cannot while the worker is stopped (csi.md CSI10). A pod writes a pattern;
# the worker is stopped, so that no cn agent converges; the pod goes, the
# node lets go of the volume and Kubernetes detaches it: the detach takes the
# node off the subsystem's list and then waits, through calls of the attacher
# that run out of time, while the primary's dnv_tgt still admits the node and
# the VolumeAttachment stands. The worker goes on: the primary cuts the node,
# and only then the detach ends. The claim's next pod reads the pattern and
# writes its own.
case_detach() {
	CASE=detach
	local pv nqn old role pod t0 rc a out end now passes late toff tres tcut="" tva="" r sbend=""
	stage 01 "a claim and a pod that writes a pattern; the primary's dnv_tgt admits the node and lists its controller"
	claim d0 1Gi Filesystem
	pv=$(bound_volume d0)
	nqn=$(pv_attr "$pv" nqn)
	run_pod wd d0 Filesystem "$(detach_writer_script)" /tmp/marker
	old=$(primary_of "$pv") || die "reading the primary of $pv failed"
	role=$(role_of_addr "$old") || die "the primary $old is no controller node of the suite"
	log "  the primary of $pv is $old ($role), its subsystem $nqn"
	wait_until "$WAIT_PATHS_UP" "$role's dnv_tgt to list the node's controller of $nqn" tgt_ctrl_listed "$role" "$nqn"
	rc=0
	tgt_admits "$role" "$nqn" "$HOST_NQN" || rc=$?
	((rc == 0)) || die "$role's dnv_tgt does not admit the node to $nqn before the detach (rc $rc)"
	pod=$(ctl_pod) || die "reading the controller plugin's pod failed"

	stage 02 "the worker stopped; the pod goes: the node lets go, the detach takes the node off the list and waits while the primary still admits the node"
	worker_stop
	t0=$SECONDS
	delete_pod wd
	wait_until "$WAIT_UNSTAGE_END" "the node to drop every path of $nqn" no_path_of "$nqn"
	wait_until "$WAIT_DETACH" "the detach to take the node off the list of $nqn" off_list "$pv" "$nqn" "$HOST_NQN"
	toff=$((SECONDS - t0))
	log "  the node off the list of $nqn +${toff}s"
	# A pass proves the hold only when both reads answered; the hold lasts
	# HOLD_CUT seconds, and a pass of its last 5 s must read both standing.
	end=$((SECONDS + HOLD_CUT))
	passes=0
	late=0
	while ((SECONDS < end)); do
		now=$SECONDS
		rc=0
		va_on "$pv" || rc=$?
		((rc != 1)) || die "the detach of $pv ended while the worker is stopped, so before any cut"
		a=0
		tgt_admits "$role" "$nqn" "$HOST_NQN" || a=$?
		((a != 1)) || die "$role's dnv_tgt no longer admits the node while the worker is stopped"
		if ((rc == 0 && a == 0)); then
			passes=$((passes + 1))
			((now < end - 5)) || late=1
		fi
		sleep "$POLL_S"
	done
	((late)) || die "no pass of the hold's last 5 s read both the attachment and the primary's admission ($passes passes did)"
	log "  for ${HOLD_CUT}s with the node off the list, its VolumeAttachment stood and the primary admitted it ($passes passes read both)"
	# A call the attacher's own deadline ends replies Canceled, as the
	# attacher cancels it, or DeadlineExceeded.
	out=$(call_replies "$pod" $((SECONDS - t0 + 10)) ControllerUnpublishVolume) || true
	grep -qE ' (Canceled|DeadlineExceeded) ' <<< "$out" ||
		die "no detach call ran out of time while the worker was stopped; the detach replies: ${out:-none read}"

	stage 03 "the worker back: the primary cuts the node, and only then the detach ends"
	worker_cont
	tres=$((SECONDS - t0))
	# Each pass reads the attachment first and the primary's admission
	# second, so an attachment gone while the primary still admits the node
	# is a detach that ended before the cut.
	while :; do
		rc=0
		va_on "$pv" || rc=$?
		a=0
		tgt_admits "$role" "$nqn" "$HOST_NQN" || a=$?
		if ((a == 1)) && [[ -z $tcut ]]; then
			tcut=$((SECONDS - t0))
			log "  the primary cut the node +${tcut}s"
		fi
		if ((rc == 1)); then
			((a != 0)) || die "the detach of $pv ended while $role's dnv_tgt still admits the node"
			tva=$((SECONDS - t0))
			break
		fi
		((SECONDS - t0 < tres + WAIT_DETACH)) ||
			die "timed out after ${WAIT_DETACH}s waiting for the detach of $pv (attachment rc $rc, admission rc $a)"
		sleep 1
	done
	[[ -n $tcut ]] || tcut=$tva
	# The detach does not wait for the standby (CSI10): its admission at the
	# detach's end is logged.
	for r in $(pool_roles "$pv"); do
		[[ $r != "$role" ]] || continue
		a=0
		tgt_admits "$r" "$nqn" "$HOST_NQN" || a=$?
		sbend="$sbend; the standby $r admits the node: rc $a"
	done
	log "  the detach done, its VolumeAttachment gone +${tva}s${sbend}"
	out=$(call_replies "$pod" $((SECONDS - t0 + 10)) ControllerUnpublishVolume) || true
	log "  the controller plugin's detach replies:"
	printf '%s\n' "${out:-none read}" | sed 's/^/    /' >&2
	grep -q ' OK ' <<< "$(tail -n 1 <<< "$out")" || die "the last detach reply is not OK: $(tail -n 1 <<< "$out")"

	stage 04 "the claim's next pod reads the pattern, then writes and reads its own"
	run_pod rd d0 Filesystem "$(detach_read_script)" /tmp/marker
	assert_eq "$(kc_exec rd cat /tmp/check)" "/data/pattern: OK" "the first pod's pattern, read by the next"
	assert_eq "$(kc_exec rd cat /tmp/check-after)" "/data/after: OK" "the next pod's own pattern"
	log "  times after the worker stopped: the node off the list +${toff}s, the worker back +${tres}s," \
		"the primary's cut +${tcut}s, the detach done +${tva}s, the next pod running +$((SECONDS - t0))s or less"

	stage 05 "delete, and nothing left"
	delete_pod rd
	delete_claim d0
	nothing_left
	log "=== $CASE: PASS"
}

# The script of the unstage case's first pod: it writes 16 MiB of zeros
# with fsync, so the file's blocks are on the volume and its pages in the
# node's page cache; once the suite makes /tmp/go, after the node is cut off
# from every controller node, it writes 16 MiB of random data over them with
# no fsync, a write that needs no read and no new block, so that data is in
# the page cache alone; and it keeps the data's digest in the container.
unstage_writer_script() {
	cat << 'EOF'
set -e
dd if=/dev/zero of=/data/late bs=1M count=16 conv=fsync status=none
echo done > /tmp/marker
while [ ! -f /tmp/go ]; do sleep 0.2; done
dd if=/dev/urandom of=/data/late bs=1M count=16 conv=notrunc status=none
sha256sum /data/late > /tmp/late.sha
echo done > /tmp/written
exec sleep 1000000
EOF
}

unstage_check_script() {
	cat << 'EOF'
sha256sum /data/late > /tmp/check 2>&1 || true
echo done > /tmp/marker
exec sleep 1000000
EOF
}

# case_unstage: the node plugin lets go of a volume, dropping its paths, only
# once nothing holds its device, and one try at a time (csi.md CSI16). First,
# a pod writes 16 MiB over its file while the node is cut off from every
# controller node, so the data is in the page cache alone and the volume's
# IO waits. The pod goes: the kubelet's first unstage unmounts and waits to
# write the data until the kubelet's deadline ends the call; the kubelet's
# next tries are refused while the first runs, and the node keeps its
# paths. The cut goes, the unmount ends, a later try drops the paths, and the
# claim's next pod reads the data. Second, a process keeps a copy of the
# node's mounts in a mount namespace of its own while a second claim's pod
# goes: the unmount ends at once, but the kernel refuses the exclusive open,
# so each try answers that the device is still held and the paths stay,
# until the copy goes.
case_unstage() {
	CASE=unstage
	local pv nqn pv1 nqn1 before after plugin mounts out t0 dirty want got pid copy
	stage 01 "a claim and a pod that writes 16 MiB with fsync and waits"
	claim u0 1Gi Filesystem
	pv=$(bound_volume u0)
	nqn=$(pv_attr "$pv" nqn)
	run_pod wu u0 Filesystem "$(unstage_writer_script)" /tmp/marker
	t0=$SECONDS
	wait_until "$WAIT_PATHS_UP" "the node to hold a path to every cntlr of $pv" every_path_up "$pv" "$nqn"
	log "  the node held a path to every cntlr of $pv $((SECONDS - t0)) s after its pod ran"
	before=$(paths_of "$nqn") || die "reading the node's paths failed"
	[[ -n $before ]] || die "the node holds no path of $pv"
	log "  the node's paths of $pv: $(tr '\n' ' ' <<< "$before")"
	plugin=$(node_plugin_pod) || die "reading the node plugin's pod failed"
	[[ -n $plugin ]] || die "the node has no node plugin pod"
	mounts=$(csi_helper staging_mounts "$DRIVER_NAME") || die "reading the node's mount table failed"
	assert_eq "$mounts" 1 "the node's staging mounts of the driver's volumes"

	stage 02 "the node cut off from every controller node; then the pod writes 16 MiB over its file, with no fsync"
	cut_cns unstage-cut
	t0=$SECONDS
	kc_exec wu touch /tmp/go > /dev/null || die "starting the write of pod wu failed"
	wait_until "$WAIT_SHORT" "pod wu to write" pod_marked wu /tmp/written
	dirty=$(csi_helper dirty) || dirty=unread
	log "  the node's dirty page cache after the write: $dirty"
	want=$(kc_exec wu cat /tmp/late.sha) || die "reading the digest of pod wu's data failed"
	[[ -n $want ]] || die "pod wu kept no digest of its data"

	stage 03 "the pod goes; the first unstage waits in its unmount, the next tries are refused, and the node keeps its paths"
	delete_pod wu
	wait_until "$WAIT_UNSTAGE_HOLD" "the node plugin to refuse an unstage of $pv while another runs" \
		unstage_refused "$plugin" "$t0"
	out=$(call_replies "$plugin" $((SECONDS - t0 + 10)) NodeUnstageVolume) || true
	printf '%s\n' "$out" | sed 's/^/  unstage reply: /' >&2
	! grep -q ' OK ' <<< "$out" || die "an unstage of $pv answered OK while the node was cut off"
	after=$(paths_of "$nqn") || die "reading the node's paths failed"
	assert_eq "$after" "$before" "the node's paths of $pv while its unstage waits"
	# Logged only: the reason a second try that read the mount table alone
	# would drop the paths.
	mounts=$(csi_helper staging_mounts "$DRIVER_NAME") || mounts=unread
	log "  the node's staging mounts while the first unstage waits: $mounts; the cut held $((SECONDS - t0)) s"

	stage 04 "the cut goes; the unmount ends, a later unstage drops the paths, and the claim's next pod reads the data"
	ls_nft_undo unstage-cut || die "undoing the cut failed"
	t0=$SECONDS
	wait_until "$WAIT_UNSTAGE_END" "the node to drop every path of $pv" no_path_of "$nqn"
	log "  the node dropped its paths $((SECONDS - t0)) s after the cut went"
	wait_until "$WAIT_SHORT" "an unstage of $pv to answer OK" unstage_done "$plugin" "$t0"
	wait_until "$WAIT_DETACH" "the node to let go of $pv" volume_released "$pv" "$nqn"
	run_pod ru u0 Filesystem "$(unstage_check_script)" /tmp/marker
	got=$(kc_exec ru cat /tmp/check) || die "reading pod ru's digest failed"
	assert_eq "$got" "$want" "the data pod wu wrote while the node was cut off, read by the next pod"
	delete_pod ru
	delete_claim u0

	stage 05 "a second claim and a pod; a process keeps a copy of the node's mounts in a mount namespace of its own"
	claim u1 1Gi Filesystem
	pv1=$(bound_volume u1)
	nqn1=$(pv_attr "$pv1" nqn)
	run_pod wh u1 Filesystem "$(hold_script)"
	t0=$SECONDS
	wait_until "$WAIT_PATHS_UP" "the node to hold a path to every cntlr of $pv1" every_path_up "$pv1" "$nqn1"
	before=$(paths_of "$nqn1") || die "reading the node's paths failed"
	[[ -n $before ]] || die "the node holds no path of $pv1"
	PROC_N=$((PROC_N + 1))
	copy=mountcopy$PROC_N
	pid=$(ls_start "$HOST_ROLE" "$copy" -- unshare --mount --propagation private sleep "$COPY_LIMIT") ||
		die "the copy of the node's mounts did not start"
	sleep 1
	assert_eq "$(csi_helper own_mntns "$pid")" own "the mount namespace of the copy's process $pid"

	stage 06 "the pod goes; each unstage answers that the device is still held, and the node keeps its paths"
	t0=$SECONDS
	delete_pod wh
	wait_until "$WAIT_UNSTAGE_HOLD" "the node plugin to refuse an unstage of $pv1 as its device is held" \
		unstage_held "$plugin" "$t0"
	out=$(call_replies "$plugin" $((SECONDS - t0 + 10)) NodeUnstageVolume) || true
	printf '%s\n' "$out" | sed 's/^/  unstage reply: /' >&2
	! grep -q ' OK ' <<< "$out" || die "an unstage of $pv1 answered OK while its device was held"
	after=$(paths_of "$nqn1") || die "reading the node's paths failed"
	assert_eq "$after" "$before" "the node's paths of $pv1 while its device is held"
	mounts=$(csi_helper staging_mounts "$DRIVER_NAME") || mounts=unread
	assert_eq "$mounts" 0 "the node's staging mounts once the unmount is done"

	stage 07 "the copy goes; a later unstage drops the paths"
	ls_stop "$HOST_ROLE" "$copy" > /dev/null || die "ending the copy of the node's mounts failed"
	t0=$SECONDS
	wait_until "$WAIT_UNSTAGE_END" "the node to drop every path of $pv1" no_path_of "$nqn1"
	log "  the node dropped its paths $((SECONDS - t0)) s after the copy went"
	wait_until "$WAIT_SHORT" "an unstage of $pv1 to answer OK" unstage_done "$plugin" "$t0"

	stage 08 "delete, and nothing left"
	delete_claim u1
	nothing_left
	log "=== $CASE: PASS"
}

# case_many: several claims and pods at once, of the classes of one, two and
# three legs a group, each writing and reading its pattern; then every delete
# and nothing left.
case_many() {
	CASE=many
	local i n=${#MANY_CLASSES[@]} pv
	stage 01 "$n claims of one, two and three legs a group, and $n pods at once"
	for ((i = 0; i < n; i++)); do
		claim "m$i" 1Gi Filesystem "${MANY_CLASSES[i]}"
	done
	for ((i = 0; i < n; i++)); do
		pv=$(bound_volume "m$i")
		pool_shape "$pv" "${MANY_LEGS[i]}"
	done
	for ((i = 0; i < n; i++)); do
		io_pod "p$i" "m$i" Filesystem "$(write_fs_script 16)"
	done
	for ((i = 0; i < n; i++)); do
		wait_until "$WAIT_POD" "pod p$i Running" pod_running "p$i"
		wait_until "$WAIT_POD" "pod p$i to finish its step" pod_marked "p$i" /data/marker
		assert_eq "$(kc_exec "p$i" sh -c 'sha256sum -c /data/sha 2>&1')" "/data/pattern: OK" "pod p$i reads its pattern"
	done
	ctl_ok sp list
	assert_field "$CTL_OUT" '(.sp_name // []) | length' "$n" "the pools of the cluster"

	stage 02 "every delete, and nothing left"
	for ((i = 0; i < n; i++)); do delete_pod "p$i"; done
	for ((i = 0; i < n; i++)); do delete_claim "m$i"; done
	nothing_left
	log "=== $CASE: PASS"
}

# fill_run runs one pass of fio, a process of host0, over a whole device:
# it writes every block from the first to the last with direct IO, eight
# 1 MiB writes in flight, each block carrying its own check, then reads every
# block against its check. A write that needs a cluster of a data group the
# pool has not grown yet fails at once with Capacity Exceeded, which the
# kernel host reports as no space, error 28 (ENOSPC), and the pass ends
# there, before its read. FIO_OUT is its report, FIO_RC its exit status,
# FIO_LOG its log on the lane.
fill_run() { # <device>
	local name dir
	PROC_N=$((PROC_N + 1))
	name=fill$PROC_N
	dir=$(ls_dir "$HOST_ROLE")
	ls_start "$HOST_ROLE" "$name" -- fio --name=fill --filename="$1" --rw=write --bs=1M --direct=1 \
		--ioengine=libaio --iodepth=8 --verify=crc32c --do_verify=1 --lat_percentiles=1 \
		--continue_on_error=all --output-format=json "--output=$dir/$name.json" > /dev/null ||
		die "fio did not start"
	wait_proc "$HOST_ROLE" "$name" "$WAIT_FILL" "fio's fill of $1"
	FIO_RC=$(proc_rc "$HOST_ROLE" "$name") || die "reading fio's exit status failed"
	FIO_LOG=$(ls_log "$HOST_ROLE" "$name")
	FIO_OUT=$(lane_sudo cat "$dir/$name.json" | sed -n '/^{/,$p') || die "reading fio's report failed"
	printf '%s' "$FIO_OUT" | "$JQ" -e .jobs > /dev/null 2>&1 ||
		die "fio (exit $FIO_RC) wrote no report: $(lane_sudo tail -n 20 "$FIO_LOG" | tr '\n' ' ')"
}

# fill_log logs what a pass of fio measured: what it wrote, at what rate, its
# write latencies, its longest write (pause_s) and what it read back. fio's
# lat, a write's whole time from its submission to its completion, not clat,
# which leaves the submission out.
fill_log() { # <pass>
	log "  fill pass $1: $(jq_of "$FIO_OUT" '.jobs[0].write.io_kbytes') KiB written at" \
		"$(jq_of "$FIO_OUT" '.jobs[0].write.bw') KiB/s in $(jq_of "$FIO_OUT" '.jobs[0].write.runtime') ms;" \
		"write latency median $(jq_of "$FIO_OUT" '(.jobs[0].write.lat_ns.percentile["50.000000"] // 0) / 1000000 | floor') ms," \
		"99.9th $(jq_of "$FIO_OUT" '(.jobs[0].write.lat_ns.percentile["99.900000"] // 0) / 1000000 | floor') ms;" \
		"$(jq_of "$FIO_OUT" '.jobs[0].read.io_kbytes') KiB read back in $(jq_of "$FIO_OUT" '.jobs[0].read.runtime') ms;" \
		"fio's first error $(jq_of "$FIO_OUT" '.jobs[0].error'), exit status $FIO_RC"
	log "  $(awk -v ns="$(jq_of "$FIO_OUT" '.jobs[0].write.lat_ns.max // 0')" -v p="$1" \
		'BEGIN { printf "pause_s=%.2f (the longest write of fill pass %s)", ns / 1e9, p }')"
}

# fill_report checks the pass that met no error: it wrote and read back the
# whole device.
fill_report() {
	assert_eq "$(jq_of "$FIO_OUT" '.jobs[0].error')" 0 "the first error fio met on the fill's last pass"
	assert_eq "$(jq_of "$FIO_OUT" '.jobs[0].total_err')" 0 "the errors fio counted on the fill's last pass and its read back"
	assert_eq "$FIO_RC" 0 "fio's exit status"
	assert_eq "$(jq_of "$FIO_OUT" '.jobs[0].write.io_kbytes * 1024')" "$FILL_BYTES" "the bytes fio wrote"
	assert_eq "$(jq_of "$FIO_OUT" '.jobs[0].read.io_kbytes * 1024')" "$FILL_BYTES" "the bytes fio read back"
}

# fill_records prints the worker's grow records of a pool, "<kind> <old
# total> <new total> <seconds> <time>" per line (dnv-worker.md AR6, its
# record `grow done`; the totals are the store's data clusters).
fill_records() { # <sp id>
	(lane_sudo grep -aF '"grow done"' "$(ls_log "$CP_ROLE" worker)" || true) |
		"$JQ" -rR --argjson sp "$1" 'fromjson? | objects | select(.msg == "grow done" and .sp_id == $sp) |
			"\(.kind) \(.old_total) \(.new_total) \(.seconds) \(.time)"'
}

# fill_grown answers whether the worker has logged a grow of a pool's store
# to more data clusters than a count.
fill_grown() { # <sp id> <clusters>
	local recs top
	recs=$(fill_records "$1") || return 1
	top=$(awk '$1 == "grow_data" && $3 + 0 > m { m = $3 + 0 } END { print m + 0 }' <<< "$recs")
	WAIT_DETAIL="the store's last grow logged: to $top data clusters"
	((top > $2))
}

# fill_passes writes a fresh volume's device from its first block to its
# last at the device's speed while its pool grows under it, a pass of fio at
# a time (fill_run), and races the growth (plan F2.6): where a pass outruns
# the grows, its writes past the store's end fail at once with Capacity
# Exceeded, no space and no other error, and the pool, its store past its
# mark, grows on; the next pass starts once the worker has logged a grow of
# the store past where the pass ended. The pass that meets no error writes
# every block and reads every block back. A pass that meets no space with
# the pool at its max_data_groups fails the case, as does a grow that does
# not come.
fill_passes() { # <pool> <device>
	local sp csize maxg pass=0 err wrote clusters others
	ctl_ok sp get --sp "$1"
	sp=$(jq_of "$CTL_OUT" '.sp_conf.sp_id | tostring')
	csize=$(jq_of "$CTL_OUT" '.sp_conf.bdev_conf.store_conf.cluster_size | tostring')
	maxg=$(jq_of "$CTL_OUT" '.sp_conf.bdev_conf.store_conf.max_data_groups | tostring')
	[[ $sp =~ ^[0-9]+$ && $csize =~ ^[1-9][0-9]*$ && $maxg =~ ^[1-9][0-9]*$ ]] ||
		die "the pool $1 reads no id ('$sp'), cluster size ('$csize') or max_data_groups ('$maxg')"
	while :; do
		pass=$((pass + 1))
		fill_run "$2"
		fill_log "$pass"
		err=$(jq_of "$FIO_OUT" '.jobs[0].error')
		[[ $err == 28 ]] || break
		others=$(lane_sudo grep -a 'io_u error' "$FIO_LOG" | grep -v 'No space left on device' | head -n 3) || true
		[[ -z $others ]] || die "a write of fill pass $pass failed with an error other than no space: $others"
		((pass < maxg)) ||
			die "fill pass $pass met Capacity Exceeded (fio: error 28, ENOSPC) after $pass passes, as many as the $maxg data groups the pool may have"
		wrote=$(jq_of "$FIO_OUT" '.jobs[0].write.io_kbytes * 1024')
		[[ $wrote =~ ^[0-9]+$ ]] || die "fill pass $pass reads no written bytes ('$wrote')"
		clusters=$((wrote / csize))
		log "  fill pass $pass met Capacity Exceeded (fio: error 28, ENOSPC) past byte $wrote, where the pool's store ended: the writer outran the growth"
		wait_until "$WAIT_GROW" "the worker to log a grow of the pool's store past $clusters data clusters" \
			fill_grown "$sp" "$clusters"
	done
	log "  fill: pass $pass wrote and read back the whole device"
	fill_report
}

# fill_grow_chain reads the fill's grow records, "<kind> <old total> <new
# total> <seconds> <time>" per line, and prints the count of data grows and
# whether each starts from the total the one before it reached: "<n>
# chained", or "<n> broken".
fill_grow_chain() { # <records>
	awk '$1 == "grow_data" {
			if (n && $2 != last) bad = 1
			last = $3
			n++
		}
		END { printf "%d %s\n", n, bad ? "broken" : "chained" }' <<< "$1"
}

# fill_grows checks the worker's grow records of the pool: one per data group
# the pool added past its first, each from the total the one before it
# reached (dnv-worker.md AR6, its record `grow done`); their times are logged.
fill_grows() { # <pool>
	local sp recs grps
	ctl_ok sp get --sp "$1"
	sp=$(jq_of "$CTL_OUT" '.sp_conf.sp_id | tostring')
	[[ $sp =~ ^[0-9]+$ ]] || die "the pool $1 reads no id ('$sp')"
	grps=$(jq_of "$CTL_OUT" '.slice_list[0].data_grp_list | length')
	[[ $grps =~ ^[1-9][0-9]*$ ]] || die "the pool $1 reads no data group count ('$grps')"
	recs=$(fill_records "$sp") || die "reading the worker's grow records failed"
	awk 'NF { printf "  grow: %s %s -> %s in %s s, logged %s\n", $1, $2, $3, $4, $5 }' <<< "$recs" >&2
	assert_eq "$(fill_grow_chain "$recs")" "$((grps - 1)) chained" \
		"the data grows the worker logged for the fill, against the pool's $grps data groups"
}

# case_fill fills a fresh volume from its first block to its last at the
# device's speed while its pool grows under it (csi.md, The cases): a write
# past the grown store fails at once with Capacity Exceeded, the pool grows
# on until a pass writes the whole volume, and every block reads back.
case_fill() {
	CASE=fill
	local pv dev
	stage 01 "a claim of $FILL_SIZE in block mode, held by a pod"
	claim fl0 "$FILL_SIZE" Block
	pv=$(bound_volume fl0)
	run_pod fl fl0 Block "$(hold_block_script)" /tmp/marker
	dev=/dev/disk/by-id/nvme-uuid.$(pv_attr "$pv" uuid)
	wait_until "$WAIT_DEVICE" "the node to show $dev at $FILL_BYTES bytes" dev_ready "$dev" "$FILL_BYTES"

	stage 02 "fio writes the whole device with checked blocks at the device's speed while the pool grows, a pass at a time until one writes every block and reads every block back"
	fill_passes "$pv" "$dev"

	stage 03 "the grows the worker logged for the pool, one per data group it added"
	fill_grows "$pv"

	stage 04 "the pod and the claim go, and nothing left"
	delete_pod fl
	delete_claim fl0
	nothing_left
	log "=== $CASE: PASS"
}

# case_sanity: csi-sanity against both plugins run as processes on the lane;
# in the k3s form the driver's pods are taken down first, since two node
# plugins on one node would follow each other's subsystems.
case_sanity() {
	CASE=sanity
	local name rc out dir log_f
	if [[ $FORM == k8s ]]; then
		stage 01 "the driver's pods taken down; both plugins started as processes on the lane"
		panic_pods
		save_driver_logs
		driver_down
		wait_until "$WAIT_HOST_CLEAN" "the node to hold no path of the driver's volumes" host_clean
		ctl_start "$CP_ADDR:$CDC_PORT"
		node_start
	else
		stage 01 "the plugins' processes"
		lane_sudo test -S "$CTL_SOCK" -a -S "$NODE_SOCK" || die "the plugins' sockets are not there"
	fi

	stage 02 "csi-sanity $SANITY_VERSION against both plugins' sockets"
	dir=$(ls_dir "$HOST_ROLE")/sanity
	lane_sudo mkdir -p "$dir" || die "making $dir failed"
	# csi-sanity makes its mount and staging folders itself, and fails on one
	# that is there.
	lane_sudo sh -c 'printf "cluster: %s\nlegs: \"2\"\ncntlrs: \"2\"\n" "$1" > "$2"' sh "$CLUSTER" "$dir/params.yaml" ||
		die "writing the sanity parameters failed"
	PROC_N=$((PROC_N + 1))
	name=sanity$PROC_N
	log_f=$(ls_log "$HOST_ROLE" "$name")
	ls_start "$HOST_ROLE" "$name" -- "$LS_BIN/csi-sanity" --csi.endpoint "unix://$NODE_SOCK" \
		--csi.controllerendpoint "unix://$CTL_SOCK" --csi.mountdir "$dir/mnt" --csi.stagingdir "$dir/stage" \
		--csi.testvolumeparameters "$dir/params.yaml" --csi.testvolumesize 268435456 \
		--ginkgo.v --ginkgo.no-color > /dev/null || die "csi-sanity did not start"
	wait_proc "$HOST_ROLE" "$name" "$SANITY_TIMEOUT" "csi-sanity"
	rc=$(proc_rc "$HOST_ROLE" "$name") || die "reading csi-sanity's exit status failed"
	out=$(lane_sudo grep -aE '^(Ran |FAIL|SUCCESS|\[FAIL\]|  \[FAILED\])|Summarizing' "$log_f" | head -n 40) || true
	log "$out"
	if [[ $rc != 0 ]]; then
		lane_sudo grep -a -B 2 -A 12 '\[FAILED\]' "$log_f" | head -n 200 >&2 || true
		die "csi-sanity failed (exit $rc); its log, $log_f on the lane, is in the run's logs"
	fi

	stage 03 "nothing left"
	if [[ $FORM == k8s ]]; then
		ctl_stop
		node_stop
	fi
	nothing_left
	log "=== $CASE: PASS"
}

# ---------------------------------------------------------------------------
# The cases of the csi-local form: the calls Kubernetes would make, made
# through the plugins' sockets (csi.md, The cases; one machine, no kubelet)
# ---------------------------------------------------------------------------

cap_json() { # ext4|xfs|block
	case $1 in
	block) printf '{"block":{},"access_mode":{"mode":"SINGLE_NODE_WRITER"}}' ;;
	*) printf '{"mount":{"fs_type":"%s"},"access_mode":{"mode":"SINGLE_NODE_WRITER"}}' "$1" ;;
	esac
}

lv_dir() { printf '%s/vols/%s\n' "$(ls_dir "$HOST_ROLE")" "$1"; }
lv_target() { printf '%s/target\n' "$(lv_dir "$1")"; }
lv_nqn() { jq_of "${VOL_CTX[$1]}" .nqn; }
lv_dev() { printf '/dev/disk/by-id/nvme-uuid.%s\n' "$(jq_of "${VOL_CTX[$1]}" .uuid)"; }

# lv_create creates a volume of a capability (ext4, xfs or block) and a leg
# count through the controller plugin, as the provisioner would with a
# class of those parameters; the volume's name is its pool's.
lv_create() { # <name> <bytes> <ext4|xfs|block> [<legs>]
	local cap
	cap=$(cap_json "$3")
	call_ok "$CTL_SOCK" CreateVolume "$(printf '{"name":"%s","capacity_range":{"required_bytes":"%s"},"volume_capabilities":[%s],"parameters":{"cluster":"%s","legs":"%s","cntlrs":"2"}}' \
		"$1" "$2" "$cap" "$CLUSTER" "${4:-2}")"
	VOL_ID[$1]=$(jq_of "$CALL_OUT" '.volume.volume_id // ""')
	VOL_CTX[$1]=$(printf '%s' "$CALL_OUT" | "$JQ" -c '.volume.volume_context // {}')
	VOL_CAP[$1]=$cap
	[[ -n ${VOL_ID[$1]} ]] || die "CreateVolume $1 answered no volume id: $CALL_OUT"
	log "  volume $1: ${VOL_ID[$1]}, context ${VOL_CTX[$1]}"
}

lv_attach() { # <name>
	call_ok "$CTL_SOCK" ControllerPublishVolume "$(printf '{"volume_id":"%s","node_id":"%s","volume_capability":%s,"volume_context":%s}' \
		"${VOL_ID[$1]}" "$HOST_NQN" "${VOL_CAP[$1]}" "${VOL_CTX[$1]}")"
	PUB_CTX[$1]=$(printf '%s' "$CALL_OUT" | "$JQ" -c '.publish_context // {}')
}

# lv_stage_req prints a volume's stage request, with its own volume context
# or the one given.
lv_stage_req() { # <name> [<context json>]
	printf '{"volume_id":"%s","publish_context":%s,"staging_target_path":"%s/stage","volume_capability":%s,"volume_context":%s}' \
		"${VOL_ID[$1]}" "${PUB_CTX[$1]}" "$(lv_dir "$1")" "${VOL_CAP[$1]}" "${2:-${VOL_CTX[$1]}}"
}

lv_stage() { # <name>
	lane_sudo mkdir -p "$(lv_dir "$1")/stage" || die "making the staging folder of $1 failed"
	call_ok "$NODE_SOCK" NodeStageVolume "$(lv_stage_req "$1")"
}

lv_publish() { # <name>
	call_ok "$NODE_SOCK" NodePublishVolume "$(printf '{"volume_id":"%s","publish_context":%s,"staging_target_path":"%s/stage","target_path":"%s","volume_capability":%s,"volume_context":%s}' \
		"${VOL_ID[$1]}" "${PUB_CTX[$1]}" "$(lv_dir "$1")" "$(lv_target "$1")" "${VOL_CAP[$1]}" "${VOL_CTX[$1]}")"
}

lv_unpublish() { # <name>
	call_ok "$NODE_SOCK" NodeUnpublishVolume "$(printf '{"volume_id":"%s","target_path":"%s"}' \
		"${VOL_ID[$1]}" "$(lv_target "$1")")"
}

lv_unstage() { # <name>
	call_ok "$NODE_SOCK" NodeUnstageVolume "$(printf '{"volume_id":"%s","staging_target_path":"%s/stage"}' \
		"${VOL_ID[$1]}" "$(lv_dir "$1")")"
}

lv_detach_req() { printf '{"volume_id":"%s","node_id":"%s"}' "${VOL_ID[$1]}" "$HOST_NQN"; }

lv_detach() { # <name>
	call_ok "$CTL_SOCK" ControllerUnpublishVolume "$(lv_detach_req "$1")"
}

lv_delete() { # <name>
	call_ok "$CTL_SOCK" DeleteVolume "$(printf '{"volume_id":"%s"}' "${VOL_ID[$1]}")"
	unset "VOL_ID[$1]" "VOL_CTX[$1]" "VOL_CAP[$1]" "PUB_CTX[$1]"
}

# lv_up attaches, stages and publishes a volume, as the kubelet and the
# attacher do for a pod; lv_down undoes it, and waits for the node's paths
# of the volume to go between the unstage and the detach.
lv_up() {
	lv_attach "$1"
	lv_stage "$1"
	lv_publish "$1"
}

lv_down() {
	lv_unpublish "$1"
	lv_unstage "$1"
	wait_until "$WAIT_HOST_CLEAN" "the node to drop every path of $1" no_path_of "$(lv_nqn "$1")"
	lv_detach "$1"
}

# lane_write_pattern writes a pattern of MiB and its digest under a mounted
# target; lane_check_pattern checks it.
lane_write_pattern() { # <target> <MiB>
	lane_sudo sh -c 'dd if=/dev/urandom of="$1/pattern" bs=1M count="$2" conv=fsync status=none &&
		cd "$1" && sha256sum pattern > sha && sync' sh "$1" "$2" || die "writing a pattern under $1 failed"
}

lane_check_pattern() { # <target>
	lane_sudo sh -c 'cd "$1" && sha256sum -c sha' sh "$1" 2>&1
}

local_volume() {
	CASE=volume
	local avail want out t
	stage 01 "GetCapacity answers the gateway's placeable bytes for the class's shape"
	call_ok "$CTL_SOCK" GetCapacity "$(printf '{"volume_capabilities":[%s],"parameters":{"cluster":"%s","legs":"2","cntlrs":"2"}}' \
		"$(cap_json ext4)" "$CLUSTER")"
	avail=$(jq_of "$CALL_OUT" '.available_capacity // 0 | tostring')
	ctl_ok cluster get-capacity --name "$CLUSTER" --leg-cnt 2 --cntlr-cnt 2 --slice-cnt 1
	want=$(jq_of "$CTL_OUT" '.space.placeable_bytes // "" | tostring')
	assert_eq "$avail" "$want" "GetCapacity's available bytes, against the gateway's placeable bytes"
	log "  available: $avail bytes"

	stage 02 "a filesystem volume, a pool of one slice, two cntlrs and two legs, staged as ext4 on 4096-byte blocks, written"
	lv_create v0 $((1 << 30)) ext4
	pool_shape v0 2
	lv_up v0
	out=$(csi_helper blockdev "$(lv_dev v0)") || die "reading the volume's device failed"
	assert_eq "${out#* }" 4096 "the logical block size of the volume's device"
	assert_eq "${out%% *}" $((1 << 30)) "the bytes of the volume's device"
	lane_write_pattern "$(lv_target v0)" 64

	stage 03 "let go of and detached; attached and staged again: the pattern reads back, every path reconnecting without end"
	lv_down v0
	lv_up v0
	assert_eq "$(lane_check_pattern "$(lv_target v0)")" "pattern: OK" "the pattern read back"
	assert_eq "$(loss_tmos "$(lv_nqn v0)")" off "the controller-loss timeout of the node's paths to the volume"
	lv_down v0

	stage 04 "a raw block volume of 4096-byte blocks, written and read through its published device"
	lv_create b0 $((512 << 20)) block
	lv_up b0
	t=$(lv_target b0)
	assert_eq "$(lane_sudo blockdev --getss "$t")" 4096 "the logical block size of the published block volume"
	out=$(lane_sudo sh -c 'dd if=/dev/urandom of="$2.pattern" bs=1M count=16 status=none &&
		dd if="$2.pattern" of="$1" bs=1M count=16 conv=fsync status=none &&
		a=$(sha256sum < "$2.pattern" | cut -d" " -f1) && b=$(dd if="$1" bs=1M count=16 status=none | sha256sum | cut -d" " -f1) &&
		rm -f "$2.pattern" && [ "$a" = "$b" ] && echo same' sh "$t" "$(lv_dir b0)/b0") || true
	assert_eq "$out" same "the block volume's 16 MiB read back"
	lv_down b0
	lv_delete b0

	# A raw block volume written past its first MiB alone, staged as a
	# filesystem by a context with no may-format mark, as a volume record
	# written by hand gives it: the node plugin refuses the stage, naming the
	# mark (csi.md CSI17).
	stage 05 "a block volume written past its first MiB is not formatted on a stage with no may-format mark"
	lv_create h0 $((512 << 20)) block
	lv_up h0
	lane_sudo dd if=/dev/urandom of="$(lv_target h0)" bs=1M seek=2 count=4 conv=fsync status=none ||
		die "writing past the first MiB of h0 failed"
	lv_unpublish h0
	lv_unstage h0
	VOL_CAP[h0]=$(cap_json ext4)
	csi_call "$NODE_SOCK" NodeStageVolume "$(lv_stage_req h0 "$(printf '%s' "${VOL_CTX[h0]}" | "$JQ" -c 'del(.["may-format"])')")"
	((CALL_RC == 3)) && [[ $CALL_OUT == FailedPrecondition:*"has no may-format=true"* ]] ||
		die "the stage of a volume made raw, as a filesystem with no may-format mark, answered: $CALL_OUT"
	log "  refused: ${CALL_OUT:0:160}..."
	lv_unstage h0
	wait_until "$WAIT_HOST_CLEAN" "the node to drop every path of h0" no_path_of "$(lv_nqn h0)"
	lv_detach h0
	lv_delete h0

	# The node plugin formats xfs with the maker's profile of kernel 6.1
	# (csi.md CSI17), which turns off two features the maker turns on by
	# default: both off shows the profile was used.
	stage 06 "an xfs volume, formatted with the profile of kernel 6.1"
	lv_create x0 $((1 << 30)) xfs
	lv_up x0
	out=$(lane_sudo xfs_info "$(lv_target x0)" 2>&1) || die "xfs_info of x0 failed: $out"
	printf '%s\n' "$out" | sed 's/^/  /' >&2
	grep -q 'nrext64=' <<< "$out" || die "xfs_info of x0 names no nrext64 feature: $out"
	grep -qw 'nrext64=0' <<< "$out" || die "the xfs volume x0 has nrext64 on: it was not formatted with the 6.1 profile"
	grep -qw 'rmapbt=0' <<< "$out" || die "the xfs volume x0 has rmapbt on: it was not formatted with the 6.1 profile"
	lv_down x0

	stage 07 "every delete, and nothing left"
	lv_delete v0
	lv_delete x0
	nothing_left
	log "=== $CASE: PASS"
}

# The csi-local form's write loop, a process of host0: 1 MiB writes with
# fsync under a target, counting the writes, the failures and the longest
# write in ms into a file, until the file's .stop is there.
LOCAL_WRITER='t=$1 st=$2 i=0 fail=0 max=0
while [ ! -e "$st.stop" ]; do
	s=$(date +%s%N)
	dd if=/dev/zero of="$t/w" bs=1M count=1 conv=fsync status=none 2> /dev/null || fail=$((fail + 1))
	e=$(date +%s%N)
	d=$(((e - s) / 1000000))
	[ "$d" -le "$max" ] || max=$d
	i=$((i + 1))
	echo "$i $fail $max" > "$st.tmp" && mv "$st.tmp" "$st"
done'

local_failover() {
	CASE=failover
	local nqn old role st writer stat count fail max t0 t1
	stage 01 "the controller plugin with a dead cdc in its list; a volume attached, staged and written, then a write loop"
	ctl_stop
	ctl_start "$CP_ADDR:$CDC_PORT,$CP_ADDR:$DEAD_CDC_PORT"
	lv_create f0 $((1 << 30)) ext4
	lv_up f0
	nqn=$(lv_nqn f0)
	lane_write_pattern "$(lv_target f0)" 32
	PROC_N=$((PROC_N + 1))
	writer=writer$PROC_N
	st=$(ls_dir "$HOST_ROLE")/$writer.stat
	ls_start "$HOST_ROLE" "$writer" -- bash -c "$LOCAL_WRITER" writer "$(lv_target f0)" "$st" > /dev/null ||
		die "the write loop did not start"
	old=$(primary_of f0) || die "reading the primary of f0 failed"
	role=$(role_of_addr "$old") || die "the primary $old is no controller node of the suite"
	log "  the primary of f0 is $old ($role)"
	wait_until "$WAIT_PATHS_UP" "the node to hold a path to the primary on $role" has_path_to "$role"
	sleep 5

	stage 02 "the primary's cn agent stopped (SIGSTOP): the primary moves, the node drops its path to the old primary, the loop fails no write"
	agent_stop "$role"
	t0=$(ls_now) || die "reading the lane's clock failed"
	wait_until "$WAIT_FAILOVER" "the primary of f0 to move away from $old" primary_moved f0 "$old"
	t1=$(ls_now) || die "reading the lane's clock failed"
	log "  $(ls_pause "the primary's move after its agent stopped" "$t0" "$t1"); the primary: $(primary_of f0)"
	wait_until "$WAIT_PATH_DROP" "the node to drop its path to the old primary on $role" no_path_to "$role"
	sleep 20
	lane_sudo touch "$st.stop" || die "stopping the write loop failed"
	wait_proc "$HOST_ROLE" "$writer" "$WAIT_POD" "the write loop"
	stat=$(lane_sudo cat "$st") || die "reading the loop's counts failed"
	read -r count fail max <<< "$stat"
	log "  writes: $count, failed: $fail;" \
		"$(awk -v m="${max:-0}" 'BEGIN { printf "pause_s=%.2f (the longest write of the loop)", m / 1000 }')"
	assert_ge "${count:-0}" 1 "the writes of the loop"
	assert_eq "${fail:-}" 0 "the writes that failed through the failover"

	stage 03 "let go of and detached; attached again: the pattern reads back through the new primary"
	lv_down f0
	lv_up f0
	assert_eq "$(lane_check_pattern "$(lv_target f0)")" "pattern: OK" "the pattern read back after the failover"

	stage 04 "the agent back; delete, the controller plugin's list back, and nothing left"
	agent_cont "$role"
	lv_down f0
	lv_delete f0
	ctl_stop
	ctl_start "$CP_ADDR:$CDC_PORT"
	wait_until "$WAIT_PATH_DROP" "the node to hold no path of f0" no_path_of "$nqn"
	nothing_left
	log "=== $CASE: PASS"
}

# local_detach: the detach of a volume the node has let go of ends only once
# the primary has cut the node, which it cannot while the worker is stopped
# (csi.md CSI10): a detach call that runs out of time meanwhile, the
# primary's dnv_tgt still admitting the node, then the repeat once the worker
# goes on, and the primary's cut before its OK.
local_detach() {
	CASE=detach
	local nqn old role rc t0 r sbend=""
	stage 01 "a volume attached, staged and written; the primary's dnv_tgt admits the node and lists its controller"
	lv_create d0 $((1 << 30)) ext4
	lv_up d0
	nqn=$(lv_nqn d0)
	lane_write_pattern "$(lv_target d0)" 8
	old=$(primary_of d0) || die "reading the primary of d0 failed"
	role=$(role_of_addr "$old") || die "the primary $old is no controller node of the suite"
	log "  the primary of d0 is $old ($role), its subsystem $nqn"
	wait_until "$WAIT_PATHS_UP" "$role's dnv_tgt to list the node's controller of $nqn" tgt_ctrl_listed "$role" "$nqn"
	rc=0
	tgt_admits "$role" "$nqn" "$HOST_NQN" || rc=$?
	((rc == 0)) || die "$role's dnv_tgt does not admit the node to $nqn before the detach (rc $rc)"

	stage 02 "unpublished and unstaged; the worker stopped: the detach takes the node off the list and runs out of time, the primary still admitting the node"
	lv_unpublish d0
	lv_unstage d0
	wait_until "$WAIT_HOST_CLEAN" "the node to drop every path of d0" no_path_of "$nqn"
	worker_stop
	t0=$SECONDS
	csi_call "$CTL_SOCK" ControllerUnpublishVolume "$(lv_detach_req d0)" "$DETACH_CALL_S"
	[[ $CALL_RC == 3 && $CALL_OUT == DeadlineExceeded:* ]] ||
		die "the detach answered while the worker was stopped, so before any cut: $CALL_OUT"
	off_list d0 "$nqn" "$HOST_NQN" || die "the detach did not take the node off the list of $nqn"
	rc=0
	tgt_admits "$role" "$nqn" "$HOST_NQN" || rc=$?
	((rc == 0)) || die "$role's dnv_tgt does not admit the node while the worker is stopped (rc $rc)"
	log "  the detach ran out of its ${DETACH_CALL_S}s; the primary still admits the node"

	stage 03 "the worker back: the primary cuts the node, and the detach's repeat ends"
	worker_cont
	lv_detach d0
	rc=0
	tgt_admits "$role" "$nqn" "$HOST_NQN" || rc=$?
	((rc == 1)) || die "the detach ended while $role's dnv_tgt still admits the node (rc $rc)"
	rc=0
	tgt_ctrl_listed "$role" "$nqn" || rc=$?
	((rc == 1)) || die "$role's dnv_tgt still lists a controller of the node on $nqn after the detach (rc $rc)"
	for r in $(pool_roles d0); do
		[[ $r != "$role" ]] || continue
		rc=0
		tgt_admits "$r" "$nqn" "$HOST_NQN" || rc=$?
		sbend="$sbend; the standby $r admits the node: rc $rc"
	done
	log "  the detach done +$((SECONDS - t0))s after the worker stopped${sbend}"

	stage 04 "attached and staged again: the pattern reads back; a new pattern written and read"
	lv_up d0
	assert_eq "$(lane_check_pattern "$(lv_target d0)")" "pattern: OK" "the pattern read back after the detach"
	lane_sudo rm -f "$(lv_target d0)/pattern" "$(lv_target d0)/sha" || die "removing the pattern failed"
	lane_write_pattern "$(lv_target d0)" 16
	assert_eq "$(lane_check_pattern "$(lv_target d0)")" "pattern: OK" "the new pattern read back"

	stage 05 "delete, and nothing left"
	lv_down d0
	lv_delete d0
	nothing_left
	log "=== $CASE: PASS"
}

local_fill() {
	CASE=fill
	local dev
	stage 01 "a fresh block volume of $FILL_BYTES bytes, attached, staged and published"
	lv_create fl0 "$FILL_BYTES" block
	lv_up fl0
	dev=$(lv_dev fl0)
	wait_until "$WAIT_DEVICE" "the node to show $dev at $FILL_BYTES bytes" dev_ready "$dev" "$FILL_BYTES"

	stage 02 "fio writes the whole device with checked blocks at the device's speed while the pool grows, a pass at a time until one writes every block and reads every block back"
	fill_passes fl0 "$dev"

	stage 03 "the grows the worker logged for the pool, one per data group it added"
	fill_grows fl0

	stage 04 "delete, and nothing left"
	lv_down fl0
	lv_delete fl0
	nothing_left
	log "=== $CASE: PASS"
}

local_sanity() { case_sanity; }

run_case() {
	if [[ $FORM == k8s ]]; then
		"case_$1"
	else
		"local_$1"
	fi
	panic_scan
}

# ---------------------------------------------------------------------------
# Diagnostics, the k3s removal, the exit handler
# ---------------------------------------------------------------------------

diag() { # <title> <cmd…>
	local t=$1
	shift
	log "--- $t"
	"$@" >&2 2>&1 || log "  (not read)"
}

diag_pools() {
	lane_run "$LS_BIN/dnvctl" --gateway-address "$CP_ADDR:$GW_PORT" --cluster "$CLUSTER" --timeout 10 sp list
}

diagnostics() {
	local r
	log ""
	log "########## diagnostics ##########"
	diag "crash lines of the run's logs" ls_crash_scan
	if ((K3S_TRIED)); then
		diag "the k3s node" kc --request-timeout=20s get nodes -o wide
		diag "pods" kc --request-timeout=20s get pods -A -o wide
		diag "claims of $TEST_NS" kc --request-timeout=20s get pvc -n "$TEST_NS" -o wide
		diag "volumes" kc --request-timeout=20s get pv -o wide
		diag "volume attachments" kc --request-timeout=20s get volumeattachments -o wide
		diag "events of $TEST_NS" kc --request-timeout=20s get events -n "$TEST_NS" --sort-by=.lastTimestamp
		diag "leases of $DRIVER_NS" kc --request-timeout=20s get leases -n "$DRIVER_NS"
		diag "crash lines of the driver's containers" csi_helper k8s_crash "$DRIVER_NS"
		diag "the driver's container logs, kept with the run's logs" csi_helper k8s_logs "$DRIVER_NS" "$LANE_DIR/k8s"
		diag "the k3s journal's tail" lane_sudo journalctl -u k3s --no-pager -n 60
	fi
	diag "the cluster's pools" diag_pools
	for r in "${CN_ROLES[@]}" "${DN_ROLES[@]}"; do
		diag "$r's dnv_tgt" ls_tgt_listing "$r"
	done
	diag "the suite's processes" ls_proc_list
	diag "the suite's kernel controllers" ls_kh_ours
	diag "the suite's nftables table" ls_nft_list
	diag "the node's mounts of the driver's volumes" lane_sudo grep -E 'kubernetes.io/csi|/vols/' /proc/self/mountinfo
}

# k3s_remove removes the run's k3s with its uninstall script, which puts back
# the kernel settings k3s changed (k3s_uninstall), checks that the uninstall
# left nothing of k3s's in the namespace and process table the lane shares
# with the build host (k3s_residue), and that the build host still reaches
# the lane by ssh.
k3s_remove() {
	local out rc=0
	log ""
	log "=== k3s: the run's k3s uninstalled (k3s-uninstall.sh)"
	lane_sudo_cmd bash "$CSI_HELPER" k3s_uninstall "$LS_SUITE" "$LANE_DIR/k3s-uninstall.log"
	out=$(timeout --foreground "$WAIT_K3S_UNINSTALL" "${LANE_CMD[@]}" 2>&1) || rc=1
	log "  ${out//$'\n'/; }"
	((rc == 0)) || log "  ERROR: the k3s uninstall failed or ran out of its ${WAIT_K3S_UNINSTALL}s"
	if ((rc == 0)) && [[ $out == *uninstalled ]]; then
		if ! out=$(csi_helper k3s_residue 2>&1); then
			log "  ERROR: reading what the k3s uninstall left failed: $out"
			rc=1
		elif [[ -n $out ]]; then
			log "  ERROR: the k3s uninstall left: ${out//$'\n'/; }"
			rc=1
		else
			log "  the k3s uninstall left no link, chain, table, process or network namespace of k3s"
		fi
	fi
	if lane_run true; then
		log "  the build host reaches the lane by ssh after the uninstall"
	else
		log "  ERROR: the build host no longer reaches the lane by ssh after the k3s uninstall"
		rc=1
	fi
	return "$rc"
}

autoconnect_restore() {
	local out
	out=$(csi_helper autoconnect unmask "$LS_SUITE" 2>&1) || {
		log "  ERROR: nvme-cli's autoconnect: $out"
		return 1
	}
	log "  nvme-cli's autoconnect: $out"
}

# csi_on_exit, the exit handler, also on INT, TERM and HUP: a failing run's
# diagnostics; the suite's cut undone and its stopped processes continued,
# so that nothing the k3s removal unmounts waits on a cut path; the run's
# k3s removed; what a failed csi-local case left mounted in host0's folder
# detached, so that the release can remove the run folder; nvme-cli's
# autoconnect unmasked; then lanesuite.sh's handler, the teardown and the
# release.
csi_on_exit() {
	local rc=$? r
	set +e
	trap - EXIT
	trap '' INT TERM HUP
	# An error inside a command whose output was redirected ends the run
	# with that redirection in place: the run's own output again.
	exec 1>&"$CSI_STDOUT" 2>&"$CSI_STDERR"
	if ((CSI_ON_LANE)); then
		((rc == 0)) || diagnostics
		ls_nft_restore > /dev/null 2>&1
		((WORKER_STOPPED == 0)) || ls_signal "$CP_ROLE" worker CONT
		for r in "${STOPPED_AGENTS[@]}"; do ls_signal "$r" agent CONT; done
		if ((K3S_TRIED)); then
			k3s_remove || rc=1
		fi
		csi_helper umount_below "$(ls_dir "$HOST_ROLE")" >&2
		autoconnect_restore || rc=1
	fi
	if ((rc == 0)); then
		log ""
		log "=== csi: every case passed; the lane's teardown follows"
	fi
	(exit "$rc")
	ls_on_exit
}

# cleanup_only is --cleanup-only: the lane taken and swept of what an earlier
# run of the suite left (lanesuite.sh), the k3s it installed removed, and
# nvme-cli's autoconnect unmasked; the exit handler then gives the pool back.
cleanup_only() {
	local rc=0
	ls_cleanup_only "$LANE_DEST"
	define_die
	CSI_HELPER=$LANE_DIR/csi_lane.sh
	printf '%s\n' "$CSI_LANE_TEXT" > "$LANE_LOCAL/csi_lane.sh"
	lane_copy "$LANE_DIR" "$LANE_LOCAL/csi_lane.sh" || die "cannot copy the suite's helper to the lane"
	k3s_remove || rc=1
	autoconnect_restore || rc=1
	# A node plugin of a k3s that ran until the removal may have connected
	# again after the sweep.
	ls_kh_disconnect > /dev/null || rc=1
	((rc == 0)) || exit 1
	log "cleanup-only: the suite's processes, kernel controllers, table, run folders and k3s are gone"
}

# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------

main() {
	local c
	parse_args "$@"
	if ((CLEANUP_ONLY)); then
		cleanup_only
		exit 0
	fi
	local -a all=("${CASES_K8S[@]}")
	[[ $FORM == k8s ]] || all=("${CASES_LOCAL[@]}")
	for c in "${all[@]}"; do
		if [[ -z $ONLY || $ONLY == "$c" ]]; then
			RUN_CASES+=("$c")
		fi
	done
	log "csi_test.sh: the $FORM form on the lane $LANE_DEST; cases: ${RUN_CASES[*]}"
	log "  not run on the lane: k8s, policy and machine (one Kubernetes node; the header says why)"
	[[ $FORM == k8s ]] || log "  not run in the csi-local form: restart, unstage and many (they need the kubelet)"
	((SLICE_CNT == 1)) || log "  --slice-cnt $SLICE_CNT is ignored: a volume's pool has one slice"

	ls_init "$LANE_DEST"
	define_die
	exec {CSI_STDOUT}>&1 {CSI_STDERR}>&2
	trap csi_on_exit EXIT

	build_all
	lane_up
	if [[ $FORM == k8s ]]; then
		k3s_up
		image_up
	fi
	dnv_up
	if [[ $FORM == k8s ]]; then
		driver_up
	else
		local_up
	fi
	for c in "${RUN_CASES[@]}"; do
		run_case "$c"
	done
	if [[ $FORM == k8s ]] && ((DRIVER_UP)); then
		CASE=end
		stage 01 "the driver taken down"
		save_driver_logs
		driver_down
	fi
	return 0
}

main "$@"

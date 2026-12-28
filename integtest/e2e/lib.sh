#!/usr/bin/env bash
#
# lib.sh — the end-to-end suite's shared helpers (e2e_integtest.md): the
# functions more than one part of the suite calls, and the globals of their
# sections. Sourced, never run, by integtest/e2e_test.sh, first of its parts;
# the rules of the suite, its constants and its state are in that driver's
# header, which also lists the parts and what each holds. Every role runs on
# the lane (integtest/lanesuite.sh, whose functions, ls_*, this part uses).

# ---------------------------------------------------------------------------
# Logging, assertions, failure handling (shapes from stage, die and
# assert_eq and from assert_field, assert_jq and
# assert_parses (dnvctl_test.sh))
# ---------------------------------------------------------------------------

log() { echo "$*" >&2; }

# stage names the step for the failure report and mints the trace id. Every
# dnvctl call of the stage sends it; the gateway's records carry it, and so do
# an agent's records of the calls the gateway makes to it for such a call (a
# node create's size probe, an inspect). The worker never sees it: the
# converge a stage sets off runs under the worker's own per-round ids.
stage() { # <nn> <text>
	STAGE="$CASE: $2"
	TRACE="it-$CASE-$1"
	log ""
	log "=== $CASE: $2   [trace_id $TRACE]"
}

# e2e_die prints the lines the runner reads (runner.sh, failure_of) and ends
# the run. die calls it; lane_init sources the data plane's common.sh, whose
# own die would take the name, so main defines die again after ls_init and
# ls_cleanup_only (define_die).
e2e_die() {
	log ""
	log "FAILED at stage '$STAGE' (trace_id $TRACE)"
	log "  $*"
	exit 1
}
define_die() { die() { e2e_die "$@"; }; }
define_die

assert_eq() { [ "$1" = "$2" ] || die "$3: got '$1', want '$2'"; }
assert_ne() { [ "$1" != "$2" ] || die "$3: got '$1', want anything else"; }
assert_ge() { [ "$1" -ge "$2" ] || die "$3: got $1, want >= $2"; }
assert_le() { [ "$1" -le "$2" ] || die "$3: got $1, want <= $2"; }

jq_of() { printf '%s' "$1" | "$JQ" -r "$2"; }

# assert_field reads one field out of a JSON document. dnvctl renders 64-bit
# proto fields as JSON STRINGS and 32-bit ones as bare numbers (emit
# (ctl/root.go), dnvctl.md CT4), so every comparison here is textual.
assert_field() { # <json> <filter> <want> <label>
	assert_eq "$(jq_of "$1" "$2")" "$3" "$4"
}

# assert_jq is the spot-check form: a `jq -e` filter that must be truthy.
assert_jq() { # <json> <filter> <label>
	printf '%s' "$1" | "$JQ" -e "$2" >/dev/null ||
		die "$3 (filter: $2, document: $1)"
}

# assert_parses runs on every successful dnvctl call: a command that renders
# unparseable JSON has failed even when every field it names is right.
assert_parses() { # <json> <label>
	printf '%s' "$1" | "$JQ" -e . >/dev/null ||
		die "$2: stdout is not one parseable JSON document: '$1'"
}

# e2e_on_exit is the run's exit handler, installed after ls_init. On a
# failure it takes the diagnostics of e2e_integtest.md, Diagnostics on
# failure, while every process still runs; then, pass or fail, it hands
# over to lanesuite.sh's handler, which stops every process of the suite,
# disconnects its kernel controllers, deletes its nftables table, gives the
# hugepage pool back, fetches every log into LANE_LOCAL and checks that the
# lane holds nothing of the suite: on the lane a failing run does not leave
# its debris in place (the lane must be free for the next suite), so the
# evidence is the diagnostics and the fetched logs. Its own cleanup
# (host0's autoconnector unmasked) runs before that hand-over.
#
# The run's signal contract (E2E6): a run that SIGTERM, SIGINT or SIGHUP
# stops exits non-zero and logs no PASS; the teardown below still runs.
e2e_on_exit() {
	local rc=$?
	set +e
	trap - EXIT
	trap '' INT TERM HUP PIPE
	printf '\n' >&2 2>/dev/null || exec >/dev/null 2>&1
	log() { echo "$*" >&2 || :; }
	if [ "$rc" -ne 0 ] && [ "$SETUP_DONE" -eq 1 ]; then
		log ""
		log "########## diagnostics ##########"
		diagnostics || true
	fi
	if [ "$SETUP_DONE" -eq 1 ]; then
		keep_logs "$LOGS_CASE"
	fi
	# What the suite changed on the lane outside its processes: the host's
	# autoconnector masks (rule 6), the case's own nftables rules (the
	# teardown below deletes the table too) and host1's controllers.
	e2e_lane_restore || rc=1
	if [ "$rc" -eq 0 ] && [ "$CLEANUP_DIRTY" -eq 1 ]; then
		log "a node did not stop cleanly between cases (above): the run fails"
		rc=1
	fi
	log ""
	if [ "$rc" -eq 0 ]; then
		log "PASS (every case; the lane's teardown and its residue check follow)"
	else
		log "the lane is torn down next, the logs are fetched into" \
			"$LANE_LOCAL; failing stage '$STAGE'"
		log "pull the stage's records with:"
		log "  jq 'select(.trace_id==\"$TRACE\")' <a log under $LANE_LOCAL>"
	fi
	(exit "$rc")
	ls_on_exit
}

# ---------------------------------------------------------------------------
# Remote execution on the lane's roles (e2e_integtest.md, Preflight)
#
# Every role is on the lane, so every command goes to one ssh destination,
# LANE_DEST; what makes it a role's is the role's folder, address and host
# NQN its command names. The control plane's commands run as the ssh user,
# as its processes do; every other role's as root (`sudo -n`), for the
# image files, the dnv_tgt sockets and `nvme`. The command is %q-quoted for
# the lane's login shell, so an argument with a space or a metacharacter is
# not re-split. stdin is passed through (a caller may pipe a file to the
# lane).
# ---------------------------------------------------------------------------

# ssh_to runs one command on the lane as the ssh user; <target> is the lane's
# destination (every role's). QUIET is raised while wait_until polls, so a
# poll does not bury the transcript.
ssh_to() { # <target> <cmd…>
	local target=$1
	shift
	[ "$QUIET" -eq 1 ] || log "[lane] $*"
	ssh "${DNV_SSH[@]}" "$target" "$*"
}

ssh_sudo() { # <target> <cmd…>
	local target=$1
	shift
	[ "$QUIET" -eq 1 ] || log "[lane, root] $*"
	ssh "${DNV_SSH[@]}" "$target" "sudo -n bash -c $(printf '%q' "$*")"
}

ssh_cp() { ssh_to "$LANE_DEST" "$@"; }
ssh_cp_ok() { ssh_to "$LANE_DEST" "$@" || true; }
ssh_cp_sudo() { ssh_sudo "$LANE_DEST" "$@"; }
ssh_cp_sudo_ok() { ssh_sudo "$LANE_DEST" "$@" || true; }

# The node and host forms take the role's index; the command runs as root
# on the lane, in no particular folder (name the role's: dn_dir, cn_dir,
# host_dir).
ssh_dn() { # <v> <cmd…>
	shift
	ssh_sudo "$LANE_DEST" "$@"
}
ssh_dn_ok() { ssh_dn "$@" || true; }

ssh_cn() { # <v> <cmd…>
	shift
	ssh_sudo "$LANE_DEST" "$@"
}
ssh_cn_ok() { ssh_cn "$@" || true; }

ssh_host() { # <h> <cmd…>
	shift
	ssh_sudo "$LANE_DEST" "$@"
}
ssh_host_ok() { ssh_host "$@" || true; }

# ssh_host_user is ssh_host without sudo, for reads that do not need it.
ssh_host_user() { # <h> <cmd…>
	shift
	ssh_to "$LANE_DEST" "$@"
}

# role_helper ROLE: the role's helper on the lane (setup.sh, The role
# helpers): one generated script per role, its preamble the role's folder,
# address, host NQN and the run's settings, shipped into the run folder.
role_helper() { printf '%s/helpers/e2e-%s.sh' "$LANE_DIR" "$1"; }

# helper_* invoke one verb of a role's helper, as root on the lane. Helper
# arguments are joined with spaces ("$*"), so no argument may contain one.
helper_dn() { # <v> <verb> [args…]
	local v=$1
	shift
	ssh_sudo "$LANE_DEST" "bash $(role_helper "dn$v") $*"
}

helper_cn() { # <v> <verb> [args…]
	local v=$1
	shift
	ssh_sudo "$LANE_DEST" "bash $(role_helper "cn$v") $*"
}

# helper_host reaches host0, the lane's kernel host. host1 is an SPDK host
# process and has no shell verbs: its steps are its JSON-RPC calls (host1_*
# below), and a host1 stage they cannot express is a lane limit of the
# suite's test plan.
helper_host() { # <h> <verb> [args…]
	local h=$1
	shift
	[ "$h" = 0 ] ||
		die "host$h is the SPDK host process: its steps are JSON-RPC calls" \
			"(host1_* in lib.sh), not the kernel host's verb '$1'"
	ssh_sudo "$LANE_DEST" "bash $(role_helper host0) $*"
}

helper_cp() { # <verb> [args…]
	ssh_sudo "$LANE_DEST" "bash $(role_helper cp0) $*"
}
helper_cp_ok() { helper_cp "$@" || true; }

# ---------------------------------------------------------------------------
# Per-role layout accessors (e2e_integtest.md, Topology and parameters)
#
# A disk node is the PAIR (v, k): v the disk node machine (role dn<v>, one
# dnv_tgt), k its agent (process agent<k>, 0..DNS_PER_VM-1). A controller
# node is v alone (role cn<v>, process agent). These are the ONLY places the
# ports and the folders' layout appear (lanesuite.sh's ls_dn_agent_start and
# ls_cn_agent_start lay them out so).
# ---------------------------------------------------------------------------

dn_grpc_port() { printf '%s' "$((DN_PORT_BASE + $1))"; }
dn_trsvcid() { printf '%s' "$((DN_TRSVCID_BASE + $1))"; }

dn_role() { printf 'dn%s' "$1"; }
cn_role() { printf 'cn%s' "$1"; }
dn_proc() { printf 'agent%s' "$1"; }

dn_dir() { ls_dir "dn$1"; }                                   # <v>
dn_backing() { printf '%s/disk%s.img' "$(ls_dir "dn$1")" "$2"; } # <v> <k>
dn_store() { printf '%s/store-agent%s' "$(ls_dir "dn$1")" "$2"; } # <v> <k>
dn_log() { printf '%s/agent%s.log' "$(ls_dir "dn$1")" "$2"; }    # <v> <k>
dn_tgt_log() { printf '%s/tgt.log' "$(ls_dir "dn$1")"; }         # <v>
# dn_location is the location every agent of machine v registers (E2E4):
# its role name, so that a group's legs land on different machines.
dn_location() { printf 'dn%s' "$1"; }
# cn_location is the CN's: its role name, so that every controller node is
# its own failure domain.
cn_location() { printf 'cn%s' "$1"; }

cn_dir() { ls_dir "cn$1"; }                                 # <v>
cn_store() { printf '%s/store-agent' "$(ls_dir "cn$1")"; }  # <v>
cn_log() { printf '%s/agent.log' "$(ls_dir "cn$1")"; }       # <v>
cn_tgt_log() { printf '%s/tgt.log' "$(ls_dir "cn$1")"; }     # <v>

host_dir() { ls_dir "host$1"; } # <h>
cp_dir() { ls_dir cp0; }
# worker_log: the worker's log on the lane (the launcher's log of process
# worker of cp0).
worker_log() { printf '%s/worker.log' "$(ls_dir cp0)"; }

# ---------------------------------------------------------------------------
# Polling (wait_until (dnvctl_test.sh))
#
# wait_until runs its predicate in the PARENT shell, so a predicate that fills
# globals (ctl_try) keeps them. Every bound is an "eventually" bound: a
# predicate that holds earlier ends the wait at once.
# ---------------------------------------------------------------------------

wait_until() { # <secs> <label> <cmd…>
	local secs=$1 label=$2
	shift 2
	local deadline=$((SECONDS + secs)) saved=$QUIET
	QUIET=1
	while :; do
		if "$@"; then
			QUIET=$saved
			return 0
		fi
		if [ "$SECONDS" -ge "$deadline" ]; then
			QUIET=$saved
			die "timed out after ${secs}s waiting for: $label"
		fi
		sleep 0.5
	done
}

# ---------------------------------------------------------------------------
# The dnvctl driver (E2E2; wrappers from ctl_exec, ctl_ok, ctl_fail and
# ctl_fail_msg (dnvctl_test.sh))
#
# dnvctl runs on the lane as the ssh user, the control plane's (E2E2), one
# ssh per call, against the gateway on cp0's address. Its three streams are
# kept separable by writing them to files in cp0's ctl folder first: that is
# the only way "stdout is empty" and "stderr is exactly one line" can both be
# asserted, and it leaves the last call's raw output there for the
# diagnostics.
# ---------------------------------------------------------------------------

# ctl_dir: cp0's folder for dnvctl's last output, which the ssh user owns
# (made by start_cp_daemons).
ctl_dir() { printf '%s/ctl' "$(ls_dir cp0)"; }

# ctl_prefix is the global argv every call carries. --rev is deliberately NOT
# in it: the revision token is PRESENCE-based, so a case that means to test
# it passes --rev itself.
ctl_prefix() {
	printf '%s/dnvctl --gateway-address %s:%s --cluster %s --sp %s --trace-id %s --timeout %s' \
		"$LS_BIN" "$CP_IP" "$GW_PORT" "$CLUSTER" "$SP" "$TRACE" "$CTL_TIMEOUT"
}

# ctl_timeout raises --timeout for ONE invocation and restores the default
# afterwards; it returns the wrapped call's own status.
ctl_timeout() { # <secs> <ctl_ok|ctl_fail|ctl_try …>
	local secs=$1 rc=0
	shift
	CTL_TIMEOUT=$secs
	"$@" || rc=$?
	CTL_TIMEOUT=$CTL_TIMEOUT_DEFAULT
	return "$rc"
}

# ctl_section splits one framed reply. Sections are 1-based in the order
# ctl_exec emits them: exit code, stderr, stdout.
ctl_section() { # <framed> <n>
	printf '%s\n' "$1" |
		awk -v want="$2" -v frame="$FRAME" '
			BEGIN { sec = 1 }
			$0 == frame { sec++; next }
			sec == want { print }
		'
}

# ctl_exec runs ONE dnvctl invocation on the lane and fills the three CTL_*
# globals. It MUST run in the parent shell. Each argument is quoted for the
# remote shell with printf %q.
ctl_exec() { # <args…>
	local quoted remote framed d
	d=$(ctl_dir)
	quoted=$(printf '%q ' "$@")
	remote="$(ctl_prefix) $quoted"
	remote="$remote >$d/last.out 2>$d/last.err; echo \$? >$d/last.rc;"
	remote="$remote cat $d/last.rc; echo $FRAME;"
	remote="$remote cat $d/last.err; echo $FRAME;"
	remote="$remote cat $d/last.out"
	[ "$QUIET" -eq 1 ] || log "[cp0] dnvctl $*"
	framed=$(ssh -n "${DNV_SSH[@]}" "$LANE_DEST" "$remote") ||
		die "ssh to the lane failed while running: dnvctl $*"
	CTL_RC=$(ctl_section "$framed" 1)
	CTL_ERR=$(ctl_section "$framed" 2)
	CTL_OUT=$(ctl_section "$framed" 3)
	[ -n "$CTL_RC" ] || die "dnvctl $*: the framed reply carried no exit code"
}

# ctl_ok is the success wrapper: exit 0, EMPTY stderr, stdout that parses.
ctl_ok() { # <args…>
	ctl_exec "$@"
	assert_eq "$CTL_RC" "0" "exit code of: dnvctl $*"
	assert_eq "$CTL_ERR" "" "stderr of: dnvctl $* must be empty"
	assert_parses "$CTL_OUT" "dnvctl $*"
}

# ctl_fail is the failure wrapper (Execute (ctl/root.go)): exit 1, EMPTY stdout,
# and exactly ONE stderr line of the shape
# `dnvctl: <UPPER_SNAKE CODE>: <message> (trace_id <id>)`.
ctl_fail() { # <UPPER_SNAKE code> <args…>
	local code=$1
	shift
	ctl_exec "$@"
	assert_eq "$CTL_RC" "1" "exit code of: dnvctl $*"
	assert_eq "$CTL_OUT" "" "stdout of a failure must be empty"
	local lines matched
	lines=$(printf '%s\n' "$CTL_ERR" | grep -c . || true)
	assert_eq "$lines" "1" "stderr of a failure must be exactly one line"
	matched=$(printf '%s\n' "$CTL_ERR" |
		grep -c "^dnvctl: $code: .* (trace_id $TRACE)\$" || true)
	assert_ne "$matched" "0" \
		"stderr must be 'dnvctl: $code: … (trace_id $TRACE)', got '$CTL_ERR'"
}

# ctl_fail_msg is ctl_fail for a failure whose whole message is predictable.
ctl_fail_msg() { # <UPPER_SNAKE code> <message> <args…>
	local code=$1 message=$2
	shift 2
	ctl_fail "$code" "$@"
	assert_eq "$CTL_ERR" "dnvctl: $code: $message (trace_id $TRACE)" \
		"the whole stderr line"
}

# ctl_fail_grep is ctl_fail plus a FIXED-STRING substring of the message.
ctl_fail_grep() { # <UPPER_SNAKE code> <substring> <args…>
	local code=$1 want=$2
	shift 2
	ctl_fail "$code" "$@"
	local hit
	hit=$(printf '%s\n' "$CTL_ERR" | grep -cF -- "$want" || true)
	assert_ne "$hit" "0" \
		"the failure message must contain '$want', got '$CTL_ERR'"
}

# ctl_try is the polling form: it fills the CTL_* globals and returns the
# call's success as an exit status instead of dying.
ctl_try() { # <args…>
	ctl_exec "$@"
	[ "$CTL_RC" = 0 ]
}

# ---------------------------------------------------------------------------
# Derived names — the bash mirror of common/name_fmt.go and of the names of
# SPDK objects (doc/llm/dataplane.md; e2e_integtest.md, Topology and
# parameters)
#
# Every id is printed with %016x. The suite never MINTS one of these: where
# it uses one, it computes it to find, read and check what the agents made.
# A host-facing subsystem NQN is a different thing entirely — it is the
# `ss create --nqn` string, which is why $NQN_IT is a suite choice.
#
#   leg subsystem (DN)        nqn.2024-01.io.dnv:5:{c}:{sp}:{leg}
#   cntlr host NQN (CN)       nqn.2024-01.io.dnv:6:{c}:{sp}:{cntlr}:{term}
#   clone-source host (CN)    nqn.2024-01.io.dnv:7:{c}:{sp}:{cntlr}
#   disk node store (DN)      dnv-{c}-{dn}, its side lvols d4-{sp}-{side}
#   leg controller (CN)       dnv-{c}-{cn}-c9-{sp}-{leg} (bdev …n1)
#   mirror (CN)               dnv-{c}-{cn}-ca-{sp}-{grp}
#   concat (CN)               dnv-{c}-{cn}-c1-{sp}-{slice}
#   slice store (CN)          dnv-{c}-{sp}-{slice}
#   stripe (CN)               dnv-{c}-{cn}-c4-{sp}-{td}
#   namespace gate (CN)       dnv-{c}-{cn}-c6-{sp}-{ns}
# ---------------------------------------------------------------------------

# Every name above starts with the cluster id, which only exists after
# `cluster create`.
require_cluster_id() {
	[ -n "$CLUSTER_ID" ] ||
		die "CLUSTER_ID is empty: setup must read it from \`cluster get\`" \
			"before any name is computed"
}

# hex16 renders one DECIMAL id the way every Go formatter does, with %016x,
# directly from the text (a cluster id may lie above 2^63, where bash's
# arithmetic wraps). A leading zero (octal to printf), an empty or a
# non-numeric argument is a bug of the caller: it logs it and prints a poison
# string that matches nothing.
hex16() { # <decimal id>
	case "$1" in
	'')
		log "BUG: hex16 got an empty id — a jq filter probably matched nothing"
		printf 'notanid-empty'
		return 1
		;;
	*[!0-9]*)
		log "BUG: hex16 got '$1', which is not a decimal id" \
			"(dnvctl renders a uint64 as a decimal JSON string)"
		printf 'notanid-%s' "$1"
		return 1
		;;
	0) ;;
	0*)
		log "BUG: hex16 got '$1': a leading zero makes bash's printf read it" \
			"as octal"
		printf 'notanid-%s' "$1"
		return 1
		;;
	esac
	printf '%016x' "$1"
}

leg_nqn() { # <sp_id> <leg_id>
	require_cluster_id
	printf '%s:5:%s:%s:%s' "$NQN_PREFIX" "$(hex16 "$CLUSTER_ID")" \
		"$(hex16 "$1")" "$(hex16 "$2")"
}

cntlr_host_nqn() { # <sp_id> <cntlr_id> <term>
	require_cluster_id
	printf '%s:6:%s:%s:%s:%s' "$NQN_PREFIX" "$(hex16 "$CLUSTER_ID")" \
		"$(hex16 "$1")" "$(hex16 "$2")" "$(hex16 "$3")"
}

clone_src_host_nqn() { # <sp_id> <cntlr_id>
	require_cluster_id
	printf '%s:7:%s:%s:%s' "$NQN_PREFIX" "$(hex16 "$CLUSTER_ID")" \
		"$(hex16 "$1")" "$(hex16 "$2")"
}

dn_store_name() { # <dn_id>
	require_cluster_id
	printf 'dnv-%s-%s' "$(hex16 "$CLUSTER_ID")" "$(hex16 "$1")"
}

# side_alias is the side lvol's bdev alias on its disk node's dnv_tgt,
# <store>/<lvol>.
side_alias() { # <dn_id> <sp_id> <side_id>
	printf '%s/d4-%s-%s' "$(dn_store_name "$1")" "$(hex16 "$2")" "$(hex16 "$3")"
}

# cn_leg_name is a cntlr's bdev_nvme controller of one leg (its namespace
# bdev is <name>n1), the bdev a mirror holds as the leg's member.
cn_leg_name() { # <cn_id> <sp_id> <leg_id>
	require_cluster_id
	printf 'dnv-%s-%s-c9-%s-%s' "$(hex16 "$CLUSTER_ID")" "$(hex16 "$1")" \
		"$(hex16 "$2")" "$(hex16 "$3")"
}

cn_mirror_name() { # <cn_id> <sp_id> <grp_id>
	require_cluster_id
	printf 'dnv-%s-%s-ca-%s-%s' "$(hex16 "$CLUSTER_ID")" "$(hex16 "$1")" \
		"$(hex16 "$2")" "$(hex16 "$3")"
}

cn_concat_name() { # <cn_id> <sp_id> <slice_id>
	require_cluster_id
	printf 'dnv-%s-%s-c1-%s-%s' "$(hex16 "$CLUSTER_ID")" "$(hex16 "$1")" \
		"$(hex16 "$2")" "$(hex16 "$3")"
}

slice_store_name() { # <sp_id> <slice_id>
	require_cluster_id
	printf 'dnv-%s-%s-%s' "$(hex16 "$CLUSTER_ID")" "$(hex16 "$1")" "$(hex16 "$2")"
}

cn_gate_name() { # <cn_id> <sp_id> <ns_id>
	require_cluster_id
	printf 'dnv-%s-%s-c6-%s-%s' "$(hex16 "$CLUSTER_ID")" "$(hex16 "$1")" \
		"$(hex16 "$2")" "$(hex16 "$3")"
}

# The names of the suite's own prefix, the cluster's: every object an agent
# of this run's cluster made starts with it (cleanup and residue allow
# patterns read it).
cluster_obj_prefix() {
	require_cluster_id
	printf 'dnv-%s-' "$(hex16 "$CLUSTER_ID")"
}

# ---------------------------------------------------------------------------
# Device resolution on a host (e2e_integtest.md, Topology and parameters)
#
# A namespace's dev_uuid is RANDOM unless `ns create --uuid` supplies one: the
# gateway mints an RFC 4122 v4 uuid for an empty dev_uuid
# (CreateNamespace and newDevUuid (gateway/subsystem.go)). So the suite always
# passes --uuid $UUID1/$UUID2 and resolves the device by that uuid, through
# its by-id link (host_dev).
#
# The multipath head node under /dev/disk/by-id is the only name to use. The
# per-controller path device (nvme<X>c<Y>n<Z>) is hidden and has no /dev node,
# and the head's own /dev/nvme<X>n<Y> number is assigned in discovery order, so
# it moves between runs and between reconnects.
# ---------------------------------------------------------------------------

host_dev() { # <uuid>
	printf '/dev/disk/by-id/nvme-uuid.%s' "$1"
}

# host_dev_present and host_dev_absent are the predicates of wait_dev and
# wait_dev_gone, and those two are the bounded waits (host_dev_absent's
# comment says why its read is strict). `test -e` FOLLOWS the symlink, so
# what both answer is "the head disk exists", not "a dangling link exists".
#
# THE TWO DIRECTIONS ARE NOT SYMMETRIC, and getting that backwards costs a
# whole run in timeouts:
#
#  - APPEARING. A namespace whose only path has never been usable gets no head
#    disk at all — the multipath head is added the first time a path goes live
#    — so setup must wait_dev AFTER the path's ANA state is optimized, not
#    before. (Measured in this lab.)
#  - DISAPPEARING. An ANA change does NOT take away a head disk that already
#    exists. `ns set-suspended` and an xfer's --auto-suspend are a PARK, not a
#    removal: the cn agent keeps the nvmet namespace, points the ns-dev's table
#    at the td's dm-error and moves the namespace to the inaccessible ANA group
#    (the comment of nsPlan.suspended: "a **park**, not
#    a dm suspension … and the device stays live"; buildSubsystems plans it).
#    The host keeps its node and requeues IO.
#
# So wait_dev_gone is for `ns delete`, where the nvmet namespace really goes
# away. After a SUSPEND, assert with host_wait_ana … inaccessible — never with
# wait_dev_gone, which would simply run out its budget and die.
host_dev_present() { # <h> <uuid>
	ssh_host "$1" "test -e $(host_dev "$2")"
}

# host_dev_absent is strict where host_dev_present need not be: a failed ssh
# reads as "not there yet" to the appearing wait, which then polls again, but
# "gone" to the disappearing one, which would pass on it. So the guest prints
# a word for each answer of `test -e`, and only "absent" is an absence: ssh's
# 255, sudo's refusal and an empty reply all fail the poll.
host_dev_absent() { # <h> <uuid>
	local out
	out=$(ssh_host "$1" "if test -e $(host_dev "$2"); then echo present; else echo absent; fi") ||
		return 1
	[ "$out" = absent ]
}

wait_dev() { # <h> <uuid> [secs]
	wait_until "${3:-$WAIT_HOST}" \
		"host$1 to see $(host_dev "$2")" \
		host_dev_present "$1" "$2"
}

# wait_dev_gone is the other direction — after `ns delete` or an `ss delete`
# that takes the namespace with it, NOT after a suspend (see above). It is
# deliberately not named wait_gone: that
# name belongs to the process-control copy of wait_gone (gateway_test.sh), which
# waits for a pid.
wait_dev_gone() { # <h> <uuid> [secs]
	wait_until "${3:-$WAIT_HOST}" \
		"host$1 to lose $(host_dev "$2")" \
		host_dev_absent "$1" "$2"
}

# host_io_sizes_check holds the IO sizes host <h> took for the namespace
# <uuid> to common.MaxNvmeTcpCmdBytes (architecture.md, Common validation, the
# stripe's product, and Clones): queue/optimal_io_size, and
# queue/max_sectors_kb in bytes, of the namespace's head device and of each
# of its path devices (the helper's io_sizes). A host lets one request grow
# to the optimal IO size where that is over its own default largest
# request, and a controller node refuses a command that carries more than
# the bound, so a number over it here is a read that would fail; the head
# takes its sizes from one path, so every path is read too. <paths> is the
# fewest path devices the namespace must show, so that the check reads the
# paths the caller knows to be there and cannot pass on none.
host_io_sizes_check() { # <h> <uuid> <paths> <what>
	local h=$1 uuid=$2 want=$3 what=$4 out role name oio msk heads=0 paths=0
	out=$(helper_host "$h" io_sizes "$uuid") ||
		die "host$h: io_sizes $uuid failed for $what (its message is above)"
	while read -r role name oio msk; do
		[ -n "$role" ] || continue
		case "$oio$msk" in
		'' | *[!0-9]*)
			die "host$h: io_sizes printed '$role $name $oio $msk' for $what"
			;;
		esac
		log "  host$h $what: $role $name optimal_io_size $oio," \
			"max_sectors_kb $msk"
		assert_le "$oio" "$MAX_NVME_TCP_CMD_BYTES" \
			"host$h $what: $role $name queue/optimal_io_size, within common.MaxNvmeTcpCmdBytes"
		assert_le "$((msk * 1024))" "$MAX_NVME_TCP_CMD_BYTES" \
			"host$h $what: $role $name queue/max_sectors_kb x 1024, within common.MaxNvmeTcpCmdBytes"
		case "$role" in
		head) heads=$((heads + 1)) ;;
		path) paths=$((paths + 1)) ;;
		*) die "host$h: io_sizes printed role '$role' for $what" ;;
		esac
	done <<<"$out"
	assert_eq "$heads" 1 "host$h $what: the namespace's head device read"
	assert_ge "$paths" "$want" "host$h $what: the namespace's path devices read"
}

# ---------------------------------------------------------------------------
# NVMe paths and ANA state: path_field and ana_state, with
# three changes
#
# Change 1: the parsing runs on the DRIVER. cnagent_test.sh's path_field is a
# GUEST function that pipes `nvme list-subsys -o json` through the guest's jq;
# this suite asks no guest for a jq (resolve_jq builds one for the driver
# only), so the json crosses the ssh and "$JQ" reads it here. The filter is
# that of path_field with two additions: change 2 below, and
# `.Address // ""` so a path object without an Address is skipped instead of
# aborting jq.
#
# Change 2: the selector takes a trsvcid as well as a traddr. On a CN, two
# paths of one subsystem can share a traddr and differ only in trsvcid — a DN
# VM runs DNS_PER_VM agents on one IP, each with its own service id
# (e2e_integtest.md, Topology and parameters) —
# which cnagent_test.sh, with one agent per VM, never had to separate. Pass ""
# to accept any trsvcid; that is the host case, where one CN VM runs one cn
# agent on $CN_TRSVCID.
#
# Change 3: ana_of selects the NAMESPACE. See its own comment.
# ---------------------------------------------------------------------------

# subsys_json_of normalises `nvme list-subsys -o json` into something jq can
# read: an empty string is not JSON, so empty output reads as `[]`, as the
# command itself prints on a node that holds no controller.
subsys_json_of() { # <raw>
	if [ -z "${1//[[:space:]]/}" ]; then
		printf '[]'
	else
		printf '%s' "$1"
	fi
}

# node_subsys_json is the one listing of a node's NVMe paths, read through
# the dying ssh form <ssh fn> (ssh_host, ssh_cn): it prints the listing, `[]`
# for a node that holds no controller, and fails, printing nothing, when the
# read did not answer. The guest prints nvme's own exit status on a line of
# its own after the listing, and only "rc=0" is an answer: a failed ssh or
# sudo, and an nvme that failed or crashed with nothing on stdout, are a
# failed read and never a node with no path, which every negative built on
# the listing would pass on. host_subsys_json is its use on host0, the
# lane's kernel host; a controller node's paths to its legs are its
# dnv_tgt's controllers (cn_path_field).
node_subsys_json() { # <ssh fn> <idx>
	local raw rc
	raw=$("$1" "$2" 'nvme list-subsys -o json 2>/dev/null; r=$?; echo; echo "rc=$r"') ||
		return 1
	rc=$(printf '%s\n' "$raw" | tail -n 1)
	[ "$rc" = rc=0 ] || return 1
	subsys_json_of "$(printf '%s\n' "$raw" | sed '$d')"
}

host_subsys_json() { node_subsys_json ssh_host "$1"; } # <h>

# path_field reads one field of the path a node holds to one target, e.g. State
# (live/connecting/resetting/deleting) or Name (the nvme<X> controller). It
# answers "none" when there is no such path — never an empty string, so an
# assert_eq failure says which of the two it got.
#
# A path's Address is a comma-joined key=value list
# ("traddr=…,trsvcid=…,src_addr=…"); the filter compares the SINGLETON LIST of
# its traddr= element against the wanted one, which is an exact match that
# needs no anchoring. Every construct here is in the jq/gojq intersection.
path_field() { # <json> <nqn> <traddr> <trsvcid|""> <field>
	printf '%s' "$1" | "$JQ" -r \
		--arg nqn "$2" --arg a "$3" --arg s "$4" --arg f "$5" '
		[ .. | objects | select(has("NQN") and .NQN == $nqn) | .Paths[]?
		  | select([(.Address // "") | split(",")[]
		            | select(startswith("traddr="))] == ["traddr=" + $a])
		  | select($s == "" or
		           ([(.Address // "") | split(",")[]
		             | select(startswith("trsvcid="))] == ["trsvcid=" + $s]))
		  | .[$f] ] | first // "none"'
}

# host_path_field and cn_path_field answer "unread" when the listing did not
# answer (node_subsys_json), a word no field takes: a poll for "none" or
# "live" goes round on it, a reader that would take it for an absence
# (host_path_not_live) and the readers that would take it for a
# controller's name (the *_ctrl_is_present pair, connect_added_ctrl, the
# witness check of host_wait_path_not_live, and the captures of ops step 3
# and react step 12) test for it by name.
host_path_field() { # <h> <nqn> <traddr> <field>
	local j
	j=$(host_subsys_json "$1") || {
		printf 'unread'
		return 0
	}
	path_field "$j" "$2" "$3" "" "$4"
}

# host_path_state is "live" once the controller is connected and "connecting"
# while it retries. It is NOT an ANA state and says nothing about whether any
# particular namespace is reachable.
host_path_state() { # <h> <nqn> <traddr>
	host_path_field "$1" "$2" "$3" State
}

host_ctrl() { # <h> <nqn> <traddr>   → nvme<X>, or "none"
	host_path_field "$1" "$2" "$3" Name
}

# host_path_is_none is the strict end of host_path_not_live: the path is GONE,
# not merely idle. Only a controller that is gone releases the hidden path
# device that keeps a namespace head alive, so this — and not `not live` — is
# what a later `wait_dev_gone` needs to have happened first.
#
# It asks for the literal "none" rather than testing for emptiness, because
# path_field ends `first // "none"` and answers "" only when the jq did not
# run at all (host_path_not_live's `-n` guard carries the reasoning), and
# host_path_field answers "unread" when the listing did not answer. Either
# reading means the measurement failed, and "the path is gone" is the wrong
# way for a failed measurement to resolve.
host_path_is_none() { # <h> <nqn> <traddr>
	[ "$(host_path_state "$1" "$2" "$3")" = none ]
}

# cn_leg_ctrls prints controller node v's bdev_nvme controllers as its
# dnv_tgt lists them (bdev_nvme_get_controllers), one JSON document, or
# fails when the listing does not answer: a failed read is never a node with
# no controller.
cn_leg_ctrls() { # <v>
	ls_rpc "cn$1" bdev_nvme_get_controllers
}

# cn_path_field reads one field of controller node v's path to one leg's
# subsystem at <traddr>:<trsvcid> (the leg's side's disk node listener), from
# its dnv_tgt's bdev_nvme_get_controllers: State (the controller's state,
# "enabled" read as "live", as the kernel host's word for a connected
# controller) or Name (the controller's name, cn_leg_name). It answers
# "none" when no controller of that subsystem has that path, and "unread"
# when the listing did not answer.
cn_path_field() { # <v> <nqn> <traddr> <trsvcid> <field>
	local j
	j=$(cn_leg_ctrls "$1" 2>/dev/null) || {
		printf 'unread'
		return 0
	}
	printf '%s' "$j" | "$JQ" -r --arg nqn "$2" --arg a "$3" --arg s "$4" \
		--arg f "$5" '
		[ .[]? | .name as $n | .ctrlrs[]?
		  | select(.trid.subnqn == $nqn and .trid.traddr == $a
		           and ($s == "" or .trid.trsvcid == $s))
		  | if $f == "Name" then $n
		    elif $f == "State" then
		      (if .state == "enabled" then "live" else (.state // "unknown") end)
		    else .[$f] end ] | first // "none"'
}

# ANA_LAST carries the state the last host_ana_is saw. wait_until's
# timeout message names the wait, not the observation, so this is where the
# failure report learns what was actually there.
#
# It is READ only by the diagnostics dump, and written in two ways:
# host_ana_is sets it from a reading, host_ctrl_is_present CLEARS it (it
# takes no reading, and a stale value beside their fresh
# ANA_CTRL would be a claim nobody measured), and nothing else touches it — in
# particular there is no per-stage or per-case reset, which is why the clear
# has to live in the predicate.
#
# The *_ana_is form is `ANA_LAST=$(ana_of …)`: an assignment keeps its value
# in the shell that ran
# it even though the right-hand side is a subshell, and wait_until runs its
# predicate in the PARENT shell, so the value survives the timeout. That is
# also why the predicates call ana_of directly rather than through a probe
# function of their own — every caller would read such a function through $( ),
# where the assignment would die with the subshell.
ANA_LAST=""

# ANA_CTRL is the CONTROLLER the same predicate resolved, "none" when there
# was not one, or "unread" when the listing did not answer. It exists because "none" is an answer ana_of gives for two
# different faults — no controller at all, and a controller whose namespaces do
# not include this uuid — and collapsing them sends the reader to ANA and the
# cdc when the host holds no controller at all. host_wait_ana splits
# the two waits so each fault gets its own sentence; this global is what the
# diagnostics dump reads.
# Filled by the same *_is predicates and under the same rule as ANA_LAST.
ANA_CTRL=""

# ana_of reads the ANA state of ONE namespace on ONE controller.
#
# It has to come from sysfs: nvme-cli 2.16's `list-subsys -o json` carries no
# ANA state (only `show-topology` does, and that one is keyed by namespace and
# needs a device argument), which is why ana_state reads the
# attribute directly too.
#
# The ADDITION is the namespace selector. cnagent_test.sh takes the first
# readable /sys/class/nvme/<ctrl>/nvme*n*/ana_state, which is exactly right
# with one namespace per controller and wrong the moment there are two — and
# the copy and react cases put ns idx 1 and ns idx 2 on the same subsystem
# $NQN_IT:ss0, where a level change, `ns set-suspended` or an xfer's
# --auto-suspend can leave them in different ANA groups. So one grep brings
# back the uuid AND the ana_state of every namespace of the controller, and awk
# picks the directory whose uuid matches.
#
# Whether a hidden path device exposes `uuid` next to `ana_state` is a kernel
# property this tree cannot prove, so the code does not rest on it: when no
# namespace of the controller exposes a uuid the answer is a named sentinel,
# never a guess — except for the one unambiguous case, a controller with a
# single namespace, where it answers exactly what cnagent_test.sh's copy would.
#
# Three answers that are not ANA states, each a distinct fault rather than a
# guess:
#   none           no such controller, or no namespace with that uuid
#   no-uuid-attr   several namespaces and not one uuid attribute among them:
#                  the selector cannot work, and a first-match answer would be
#                  a coin flip
#   ambiguous-ns   <uuid> was "" — the caller expects a single namespace — but
#                  the controller has several
# Pass an empty <uuid> only where exactly one namespace is certain: a CN's
# controller to a side, whose nsid is sideNsid, a fixed 1.
ana_of() { # <ssh-wrapper> <idx> <ctrl> <uuid|"">
	local fn=$1 idx=$2 ctrl=$3 uuid=$4 pat lines
	if [ "$ctrl" = none ] || [ -z "$ctrl" ]; then
		printf 'none'
		return 0
	fi
	pat="/sys/class/nvme/$ctrl/nvme*n*"
	# -H because a glob that matches exactly one file would otherwise print no
	# name, -s because a glob that matches none is left literal by the remote
	# shell. That case also makes grep exit 2, which is why <ssh-wrapper> must
	# be an _ok form (ssh_host_ok) and never the bare one.
	lines=$("$fn" "$idx" "grep -sH . $pat/uuid $pat/ana_state")
	printf '%s\n' "$lines" | awk -F: -v want="$uuid" '
		{
			d = $1
			sub(/\/[^\/]+$/, "", d)
			k = $1
			sub(/^.*\//, "", k)
			if (k == "uuid") { u[d] = $2; nu++ }
			else if (k == "ana_state") { a[d] = $2; na++ }
		}
		END {
			if (want != "") {
				for (d in a) {
					if ((d in u) && u[d] == want) { print a[d]; exit }
				}
				if (nu == 0 && na == 1) {
					for (d in a) { print a[d]; exit }
				}
				if (nu == 0 && na > 1) { print "no-uuid-attr"; exit }
				print "none"
				exit
			}
			if (na == 1) { for (d in a) { print a[d]; exit } }
			if (na > 1) { print "ambiguous-ns"; exit }
			print "none"
		}'
}

# host_ana_is is the host-side probe AND the predicate in one: the ANA state
# host <h> sees for namespace <uuid> on its path to <traddr>. Two ssh calls —
# one to name the controller, one to read the attributes — which is why it is a
# predicate for wait_until and not something to spin on directly.
#
# The two steps are INLINE here rather than behind a `host_ana` helper, and
# that is the reason the helper is gone: both answers have to survive into the
# failure report, and only an assignment made in the PARENT shell does that.
# A helper read through $( ) runs in a subshell and could fill neither global.
host_ana_is() { # <h> <nqn> <traddr> <uuid> <want>
	ANA_CTRL=$(host_ctrl "$1" "$2" "$3")
	ANA_LAST=$(ana_of ssh_host_ok "$1" "$ANA_CTRL" "$4")
	[ "$ANA_LAST" = "$5" ]
}

# host_ctrl_is_present is the FIRST of host_wait_ana's two waits. It resolves
# ANA_CTRL and takes NO ANA reading — so it CLEARS ANA_LAST rather than leaving
# it.
#
# Leaving it alone was the first attempt and it was backwards. ANA_LAST is
# written in exactly one place (host_ana_is) and reset nowhere,
# so it survives across stages and across cases: a wait that times out here
# after any earlier successful ANA read would print a FRESH `last ctrl: none`
# beside a STALE `last ANA: optimized`, which is the diagnostics claiming a
# reading this wait never took — the very thing the split exists to stop.
# Clearing it makes the dump print `(none read)`, which is what happened.
host_ctrl_is_present() { # <h> <nqn> <traddr>
	ANA_LAST=""
	ANA_CTRL=$(host_ctrl "$1" "$2" "$3")
	[ -n "$ANA_CTRL" ] && [ "$ANA_CTRL" != none ] && [ "$ANA_CTRL" != unread ]
}

# host_wait_ana bounds the wait and dies with the stage and trace id. The
# states the kernel prints are optimized, non-optimized, inaccessible,
# persistent-loss and change.
#
# TWO WAITS, ONE BUDGET, AND THE SPLIT IS THE POINT. ana_of answers `none` for
# a controller that is not there and for a controller whose namespaces do not
# include this uuid, and a single wait would die on the first while its message
# describes the second: "timed out after <secs>s waiting for: host0 ANA
# 'optimized' for ns <uuid> via <traddr>" when host0 holds no controller at all,
# because `nvme connect-all` can exit 0 having connected nothing. The reader
# would be sent to ANA and to the cdc, not to the missing controller.
#
# So the no-controller case gets its own wait and its own sentence, and the ANA
# wait that follows runs on the REMAINDER of the same budget — the caller asked
# for <secs> in total, not for two of them. The remainder is floored at 1s
# rather than 0: wait_until tests its predicate before it tests the clock, so a
# 1s budget is still one honest attempt and never an immediate die.
host_wait_ana() { # <h> <nqn> <traddr> <uuid> <want> [secs]
	local secs=${6:-$WAIT_HOST} left deadline
	deadline=$((SECONDS + secs))
	wait_until "$secs" \
		"host$1 to hold ANY nvme controller for $2 via $3 (there is no ANA state without one; \`nvme connect-all\` can exit 0 having connected nothing)" \
		host_ctrl_is_present "$1" "$2" "$3"
	left=$((deadline - SECONDS))
	[ "$left" -ge 1 ] || left=1
	wait_until "$left" \
		"host$1 ANA '$5' for ns $4 via $3 (on controller $ANA_CTRL, as this wait begins)" \
		host_ana_is "$1" "$2" "$3" "$4" "$5"
}

# ---------------------------------------------------------------------------
# The write cache a path reads (e2e_integtest.md, The cases, react and copy)
#
# A path takes its write cache setting from what its NVMe target reports for
# the namespace when its host scans the namespace: at the connect, at a
# reconnect and at a rescan, never at an ANA change. A path that reads "write
# through" sends no flush: the host's block layer completes it at once. So
# the reading that matters is the path device's queue/write_cache against
# what the target reports now, the fields the kernel reads at a scan: a
# volatile write cache present in the identify controller data (vwc bit 0)
# and not denied for the namespace by the bit "volatile write cache not
# present" (0x20) of nsfeat in the command set independent identify. A dnv
# target reports none in the first (vwc 0, architecture.md: no volatile write
# cache) and leaves the second clear, as SPDK's nvmf does.
# ---------------------------------------------------------------------------

# wcache_script is the guest side of wcache_of: it prints "<path>/<target>"
# for the path device of controller <ctrl> whose namespace has <uuid> (any
# when the uuid is empty, as on a leg's controller, whose subsystem holds one
# namespace): the path's queue/write_cache, and "write back" where the target
# reports a volatile write cache for the namespace (vwc bit 0 set, nsfeat bit
# 0x20 clear), "write through" where it reports none. It
# prints "none" for a controller with no such path device and "unread" for a
# read that did not answer. <ctrl> and <uuid> are a controller name and a
# uuid, which carry no character the guest shell would read.
wcache_script() { # <ctrl> <uuid|"">
	printf 'c=%s u=%s\n' "$1" "$2"
	printf '%s\n' \
		'for d in /sys/class/nvme/$c/nvme*c*n*; do' \
		'	[ -d "$d" ] || continue' \
		'	if [ -n "$u" ] && [ "$(cat "$d/uuid" 2>/dev/null)" != "$u" ]; then continue; fi' \
		'	wc=$(cat "$d/queue/write_cache" 2>/dev/null) || { echo unread; exit 0; }' \
		'	nsid=$(cat "$d/nsid" 2>/dev/null) || { echo unread; exit 0; }' \
		'	f=$(timeout 10 nvme cmdset-ind-id-ns "/dev/$c" -n "$nsid" 2>/dev/null | awk '"'"'/^nsfeat/ {print $3}'"'"')' \
		'	case "$f" in 0 | 0x*) ;; *) echo unread; exit 0 ;; esac' \
		'	v=$(timeout 10 nvme id-ctrl "/dev/$c" 2>/dev/null | awk '"'"'$1 == "vwc" {print $3}'"'"')' \
		'	case "$v" in 0 | 0x*) ;; *) echo unread; exit 0 ;; esac' \
		'	if [ $((v & 1)) -eq 0 ] || [ $((f & 32)) -ne 0 ]; then t="write through"; else t="write back"; fi' \
		'	echo "$wc/$t"' \
		'	exit 0' \
		'done' \
		'echo none'
}

# wcache_of runs wcache_script through <ssh-wrapper> <idx>, an _ok form.
wcache_of() { # <ssh-wrapper> <idx> <ctrl> <uuid|"">
	if [ "$3" = none ] || [ -z "$3" ] || [ "$3" = unread ]; then
		printf 'none'
		return 0
	fi
	"$1" "$2" "$(wcache_script "$3" "$4")"
}

# WCACHE_LAST is the last reading of host_wcache_ok and cn_legs_wcache_ok,
# for the failure report: wait_until's own message names the wait.
WCACHE_LAST=""

# wait_wcache is wait_until for the write cache predicates above, whose
# failure names the last reading: wait_until's names only the wait.
wait_wcache() { # <secs> <label> <cmd…>
	local secs=$1 label=$2 deadline saved=$QUIET
	shift 2
	deadline=$((SECONDS + secs))
	WCACHE_LAST=""
	QUIET=1
	until "$@"; do
		if [ "$SECONDS" -ge "$deadline" ]; then
			QUIET=$saved
			die "timed out after ${secs}s waiting for: $label; last" \
				"reading: ${WCACHE_LAST:-none}"
		fi
		sleep 0.5
	done
	QUIET=$saved
	log "  $label: $WCACHE_LAST"
}

# ---------------------------------------------------------------------------
# Host IO, after sha_range and write_range
#
# RULE 1 IS ABSOLUTE HERE: no iflag=, no oflag=, anywhere, ever. The guests
# ship uutils dd 0.8.0, whose iflag=direct fails with EINVAL on a plain
# dm-linear and whose oflag=direct can report success while writing ZEROS
# through a raid0-over-thin stack — a false PASS, which is worse than a false
# failure. Every write below is buffered plus conv=fsync, and a read that must
# reach the media follows host_drop_caches.
#
# RULE 5 covers these too. host_drop_caches issues a `sync` and every dd here
# is host IO, so none of them may run between an `ns set-suspended` or an
# xfer's --auto-suspend and the matching resume. A read that might block anyway
# is host_sha_probe's job, never host_sha_range's.
#
# AND IO NOTHING EXPECTED TO BLOCK CAN STILL BLOCK. React step 3 reads and
# writes through the new primary over host0's ONLY path; a second AR5 during
# either turns the path ANA-inaccessible, the dd requeues in D state,
# and a foreground dd never returns — no EXIT trap, so no diagnostics either.
# So every foreground read here — host_sha_range (and through it host_sha_is
# and check_sha0), react_chunk_sha (and through it react_chunks_are) — the
# cache drop in front of them, and the device writes of host_write_range and
# react_chunk_write run under ssh_host_watched below. Four host dd's do
# not: host_sha_probe detaches its own and answers inside its budget,
# host_make_pattern writes a file on the host's own disk,
# host_write_probe writes only where dm-flakey fails the bio instead of
# requeueing it (its header says why that is safe), and the write loop
# (wloop_start in the host helper) runs detached and reports through files,
# because its writes are meant to queue: through a failover in the cutoff
# case, and on md until the primary cuts a migrating leg's path in react's
# step 10.
# ---------------------------------------------------------------------------

# ssh_host_watched is ssh_host under a watchdog on the DRIVER: WAIT_HOST
# seconds — the budget host_sha_probe gives a read too — unless the caller
# passes its own: WAIT_STAMP for one fio, python or file-system step of the
# stamps and the writers, WAIT_HOST and a second a chunk for
# react_chunk_write, and two a pool for many_verify_writes, and the stop wait
# and 30 s more for swrite_stop. Rule 5's point that
# `timeout` cannot bound a wedged read is about a timeout ON THE GUEST, whose
# child is the reader itself; this timeout's child is the local ssh, an
# ordinary process that dies on the TERM. Killing it abandons the session and
# nothing more: the dd or the sync stays wedged on the guest, as a `blocked`
# host_sha_probe leaves its reader, but the run goes on to die with its
# diagnostics instead of never ending.
#
# --foreground keeps ssh in this shell's process group (in timeout's own it
# would be a background job to the terminal), and stdin is /dev/null because
# none of these commands takes input. The status is ssh's own, or
# HOST_WATCH_RC when the watchdog fired — timeout's 124, or its 137 when the
# TERM needed the KILL. It does not die itself: host_sha_range and
# react_chunk_sha answer through a $( ), where a die would end only that
# subshell. host_watch_verdict is the die, in the caller's shell.
HOST_WATCH_RC=124

ssh_host_watched() { # <h> <cmd> [secs]
	local h=$1 cmd=$2 secs=${3:-$WAIT_HOST} rc=0
	[ "$h" = 0 ] || die "host$h is the SPDK host process: no shell IO on it"
	[ "$QUIET" -eq 1 ] || log "[host0] $cmd"
	timeout --foreground -k 5 "$secs" \
		ssh "${DNV_SSH[@]}" "$LANE_DEST" \
		"sudo -n bash -c $(printf '%q' "$cmd")" </dev/null || rc=$?
	case "$rc" in
	124 | 137)
		log "!!! host$h did not answer within ${secs}s, so the ssh" \
			"session running this was abandoned: $cmd"
		return "$HOST_WATCH_RC"
		;;
	esac
	return "$rc"
}

# host_watch_verdict passes a watched call's status through and turns the
# watchdog's into a die IN THE CALLING SHELL. The polling predicates need it:
# to them a failed read is one more poll, and an abandoned read polled again
# would only put a second unkillable reader beside the first. A caller that
# dies on any failure — `|| die`, or set -e — needs nothing more. A caller
# with a message of its own chains it: `|| host_watch_verdict $? <h> <what>
# <secs> || die <message>`; under set -e, a call of it on a line of its own
# ends the run at its non-zero return, before any die after it. Its message
# names the budget the caller passes, <secs>, or WAIT_HOST, ssh_host_watched's
# default, when it passes none.
host_watch_verdict() { # <rc> <h> <what was running> [secs]
	[ "$1" = "$HOST_WATCH_RC" ] || return "$1"
	die "host$2: $3 did not finish within ${4:-$WAIT_HOST}s, and its ssh" \
		"session was abandoned (rule 5). The likely cause is a task in D" \
		"state on host$2 — IO to a path that went ANA-inaccessible under" \
		"it, or to a suspended or parked device — which nothing can kill;" \
		"host$2's diagnostics below list its tasks in D state"
}

# host_drop_caches makes the next read reach the device instead of the page
# cache. `sync` first, because drop_caches never discards a DIRTY page — and
# that `sync` waits on every dirty page of the host, so it is watched too.
host_drop_caches() { # <h>
	ssh_host_watched "$1" "sync; echo 3 > /proc/sys/vm/drop_caches"
}

# host_make_pattern writes <countMiB> of /dev/urandom to a FILE on the host.
# That file is the reference the suite writes and re-compares; setup step 12's
# SHA0 is its digest.
host_make_pattern() { # <h> <path> <countMiB>
	ssh_host "$1" \
		"dd if=/dev/urandom of=$2 bs=1M count=$3 conv=fsync status=none"
}

# host_write_range copies <countMiB> from <src> to <dst> at <seekMiB> MiB. The
# seek is what the react case's AR6 trigger needs: with react's stripe of
# REACT_STRIPE_SIZE = 1 MiB a 1 MiB write at every offset
# k x (SLICE_CNT x REACT_STRIPE_SIZE) lands in slice 0, because dm-striped
# maps chunk c of a td to slice c mod slice_cnt.
#
# It runs under ssh_host_watched: a write over a path that went
# ANA-inaccessible requeues exactly as a read does (the section header). Every
# caller runs it bare, so set -e ends the run on any failure: the watchdog's,
# ssh's and dd's own. dd's reaches it because the `sync` is chained with `&&`,
# as react_chunk_write ends each of its dd's with `|| exit 1`. After a `;` the
# remote shell would return the sync's status, so a dd that failed (EIO,
# ENOSPC, a device node gone) would come back 0 and the first thing to fail
# would be the read-back after it, which blames the read.
host_write_range() { # <h> <src> <dst> <countMiB> [seekMiB]
	ssh_host_watched "$1" \
		"dd if=$2 of=$3 bs=1M count=$4 seek=${5:-0} conv=fsync status=none && sync"
}

# host_sha_range digests <countMiB> from <skipMiB> MiB in. Call
# host_drop_caches first whenever the answer must come from the device.
#
# This form is for a read that CANNOT block. If the device might be suspended,
# parked on a dm-error or ANA-inaccessible, use host_sha_probe: this one would
# wedge its dd on the guest, and a `timeout` there would not save it —
# timeout's SIGTERM does nothing to a task in D state and timeout then waits
# for its child. The watchdog it runs under (ssh_host_watched) saves only the
# RUN: it abandons the session so the run can end with its diagnostics. A
# read that is expected to block and still has to be answered is the probe's.
host_sha_range() { # <h> <path> <countMiB> [skipMiB]
	ssh_host_watched "$1" \
		"dd if=$2 bs=1M count=$3 skip=${4:-0} status=none | sha256sum | cut -d' ' -f1"
}

# ---------------------------------------------------------------------------
# How a node is addressed (e2e_integtest.md, Topology and parameters)
# ---------------------------------------------------------------------------
#
# TWO indices for a disk node, and confusing them is the easy mistake:
#
#   v  the disk node machine, 0..DN_VM_CNT-1, in the order of the --dn
#      flags: role dn<v>, one dnv_tgt, address ${DN_IP[$v]}, and the
#      location dn<v> every agent of it registers (E2E4).
#   k  the agent WITHIN machine v, 0..DNS_PER_VM-1: process agent<k>, its
#      gRPC port and its NVMe/TCP listener port on the machine's address,
#      its image file and its local store in the machine's folder.
#
# An agent is therefore the PAIR (v, k), and its gRPC endpoint — the string
# `dn create --addr` takes — is dn_addr v k. Neither index is a dn_id.
# A controller node is v alone (role cn<v>, process agent).
# ---------------------------------------------------------------------------

dn_addr() { # <v> <k>
	printf '%s:%s' "${DN_IP[$1]}" "$(dn_grpc_port "$2")"
}

cn_addr() { # <v>
	printf '%s:%s' "${CN_IP[$1]}" "$CN_GRPC_PORT"
}

# The pid files lanesuite.sh's launcher writes for each process of a role;
# the role helpers' process verbs take one and reach the process by it and
# its start file (setup.sh, The role helpers).
dn_pid_file() { printf '%s/agent%s.pid' "$(ls_dir "dn$1")" "$2"; } # <v> <k>
cn_pid_file() { printf '%s/agent.pid' "$(ls_dir "cn$1")"; }        # <v>

dn_key() { printf '%s:%s' "$1" "$2"; }

# ---------------------------------------------------------------------------
# Process control on cp0 (the four control-plane daemons, processes etcd,
# gateway, worker and cdc of role cp0; lanesuite.sh's launcher)
# (the rest of this section is in integtest/e2e/setup.sh)
# ---------------------------------------------------------------------------

# sig_dir sends <signal> to the control-plane process <name>; <target> is
# the lane's destination, kept for the callers' shape.
sig_dir() { # <target> <name> <signal>
	ls_signal cp0 "$2" "$3"
}

# proc_gone is true once the process <name> of cp0 runs no more, and only on
# the lane's word for it: a failed ssh is no answer, never an exit.
proc_gone() { # <target> <name>
	local rc=0
	ls_pid cp0 "$2" >/dev/null 2>&1 || rc=$?
	# The helper answers 1 for a process that runs no more; anything else
	# (ssh's 255) is no reading.
	[ "$rc" = 1 ]
}

# stop_proc stops the control-plane process <name>: SIGCONT, SIGTERM, up to
# <secs> for its end, then SIGKILL; it never dies, as teardown paths call it.
stop_proc() { # <target> <name> [secs]
	local name=$2 secs=${3:-$WAIT_SHORT}
	[ "${RUNNING[$name]:-0}" = 1 ] || return 0
	ls_signal cp0 "$name" CONT >/dev/null 2>&1 || true
	if ls_stop cp0 "$name" TERM "$secs" >/dev/null 2>&1 ||
		ls_kill cp0 "$name" >/dev/null 2>&1; then
		unset "RUNNING[$name]"
		log "  $name stopped"
		return 0
	fi
	log "  WARNING: $name on cp0 survived SIGKILL"
	return 1
}

# ---------------------------------------------------------------------------
# Address <-> index (the inverse of dn_addr / cn_addr)
# ---------------------------------------------------------------------------
#
# The cases' migration, repair and AR8 steps all start from a side's `addr_port`
# and have to reach the guest it names. These three are the only place that
# inversion happens. Each answers a named sentinel rather than "" so an
# assert_eq failure says which fault it was.

dn_vm_of_addr() { # <ip:port> → v | none
	local ip=${1%:*} v
	for v in "${!DN_IP[@]}"; do
		if [ "${DN_IP[$v]}" = "$ip" ]; then
			printf '%s' "$v"
			return 0
		fi
	done
	printf 'none'
}

dn_inst_of_addr() { # <ip:port> → k | none
	local port=${1##*:}
	case "$port" in
	'' | *[!0-9]*)
		printf 'none'
		return 0
		;;
	esac
	if [ "$port" -lt "$DN_PORT_BASE" ] ||
		[ "$port" -ge "$((DN_PORT_BASE + MAX_DNS_PER_VM))" ]; then
		printf 'none'
		return 0
	fi
	printf '%s' "$((port - DN_PORT_BASE))"
}

cn_vm_of_addr() { # <ip:port> → v | none
	local ip=${1%:*} v
	for v in "${!CN_IP[@]}"; do
		if [ "${CN_IP[$v]}" = "$ip" ]; then
			printf '%s' "$v"
			return 0
		fi
	done
	printf 'none'
}

# ---------------------------------------------------------------------------
# Reading the storage pool
# ---------------------------------------------------------------------------

# sp_refresh is the one `sp get` the rest of this suite shares. It dies through
# ctl_ok, so a caller that needs a non-fatal read uses ctl_try itself.
sp_refresh() {
	ctl_ok sp get
	SP_JSON=$CTL_OUT
}

sp_field() { # <filter>
	jq_of "$SP_JSON" "$1"
}

# sp_read_roles resolves SP_JSON into the arrays and the PRIMARY_*/STANDBY_*/
# IDLE_CN globals. Call it after every sp_refresh whose answer a case is
# about to act on — AR5 moves the primary, AR7 moves a whole cntlr to another
# CN, and both leave the previous values pointing at the wrong guest.
#
# It DIES when the cntlr set is not something a caller can act on (no primary,
# two primaries, the two lists out of step). A case that expects a transient
# state — the window between an old primary being declared unhealthy and a new
# one being elected — must wait for the state it wants with its own ctl_try
# predicate and call this afterwards.
sp_read_roles() {
	local n ids i prim addr v
	[ -n "$SP_JSON" ] ||
		die "sp_read_roles was called before sp_refresh filled SP_JSON"
	n=$(sp_field '.cntlr_list | length')
	case "$n" in
	'' | *[!0-9]*) die "sp get carried no cntlr_list: $SP_JSON" ;;
	esac
	ids=$(sp_field '.sp_conf.cntlr_id_list | length')
	# The pairing this whole function rests on: loadCntlrs (gateway/alloc.go)
	# reads the cntlrs in sp_conf.cntlr_id_list order, so position
	# i of cntlr_list is the cntlr whose id is cntlr_id_list[i]. If that ever
	# stops holding, every `cntlr inspect --id` below would inspect the wrong
	# controller and still return a plausible document.
	assert_eq "$ids" "$n" \
		"sp_conf.cntlr_id_list and cntlr_list must be parallel lists"
	CNTLR_IDS=()
	CNTLR_ADDRS=()
	CNTLR_TRADDRS=()
	CNTLR_TRSVCIDS=()
	CNTLR_DISABLED=()
	CNTLR_PRIMARY=()
	CNTLR_ERR_EPOCH=()
	PRIMARY_POS=-1
	STANDBY_POS=-1
	for ((i = 0; i < n; i++)); do
		CNTLR_IDS[i]=$(sp_field ".sp_conf.cntlr_id_list[$i]")
		CNTLR_ADDRS[i]=$(sp_field ".cntlr_list[$i].addr_port")
		CNTLR_TRADDRS[i]=$(sp_field ".cntlr_list[$i].nvme_tr_conf.tr_addr")
		CNTLR_TRSVCIDS[i]=$(sp_field ".cntlr_list[$i].nvme_tr_conf.tr_svc_id")
		CNTLR_DISABLED[i]=$(sp_field ".cntlr_list[$i].disabled")
		CNTLR_ERR_EPOCH[i]=$(sp_field ".cntlr_list[$i].err_epoch")
		case "${CNTLR_IDS[$i]}" in
		'' | *[!0-9]*)
			die "cntlr_id_list[$i] is '${CNTLR_IDS[$i]}', not a decimal id"
			;;
		esac
		case "${CNTLR_ERR_EPOCH[$i]}" in
		'' | *[!0-9]*)
			die "cntlr ${CNTLR_IDS[$i]}'s err_epoch reads" \
				"'${CNTLR_ERR_EPOCH[$i]}', not a decimal string"
			;;
		esac
		prim=$(sp_field ".cntlr_list[$i].primary")
		CNTLR_PRIMARY[i]=$prim
		if [ "$prim" = true ]; then
			[ "$PRIMARY_POS" -lt 0 ] ||
				die "two cntlrs of $SP claim primary" \
					"(positions $PRIMARY_POS and $i)"
			PRIMARY_POS=$i
		elif [ "$STANDBY_POS" -lt 0 ]; then
			STANDBY_POS=$i
		fi
	done
	[ "$PRIMARY_POS" -ge 0 ] || die "no cntlr of $SP is primary"
	[ "$STANDBY_POS" -ge 0 ] || die "$SP has no standby cntlr"
	PRIMARY_CNTLR_ID=${CNTLR_IDS[$PRIMARY_POS]}
	PRIMARY_ADDR=${CNTLR_ADDRS[$PRIMARY_POS]}
	PRIMARY_TRADDR=${CNTLR_TRADDRS[$PRIMARY_POS]}
	PRIMARY_TRSVCID=${CNTLR_TRSVCIDS[$PRIMARY_POS]}
	STANDBY_CNTLR_ID=${CNTLR_IDS[$STANDBY_POS]}
	STANDBY_ADDR=${CNTLR_ADDRS[$STANDBY_POS]}
	STANDBY_TRADDR=${CNTLR_TRADDRS[$STANDBY_POS]}
	STANDBY_TRSVCID=${CNTLR_TRSVCIDS[$STANDBY_POS]}
	PRIMARY_CN=$(cn_vm_of_addr "$PRIMARY_ADDR")
	STANDBY_CN=$(cn_vm_of_addr "$STANDBY_ADDR")
	assert_ne "$PRIMARY_CN" none \
		"the primary's addr_port $PRIMARY_ADDR names one of the --cn guests"
	assert_ne "$STANDBY_CN" none \
		"the standby's addr_port $STANDBY_ADDR names one of the --cn guests"

	# The idle CNs: every --cn guest carrying no cntlr of this sp. cn
	# placement dedupes by location in FindCnCandidates (model/alloc.go), and
	# every CN registers its VM's role as its location (setup step 5), so
	# with one cn agent per VM the CNTLR_CNT cntlrs are on CNTLR_CNT
	# different VMs and the rest carry none.
	IDLE_CN_LIST=()
	IDLE_CN=-1
	for v in "${!CN[@]}"; do
		addr=$(cn_addr "$v")
		local used=0 j
		for j in "${!CNTLR_ADDRS[@]}"; do
			if [ "${CNTLR_ADDRS[$j]}" = "$addr" ]; then
				used=1
			fi
		done
		if [ "$used" -eq 0 ]; then
			IDLE_CN_LIST+=("$v")
			[ "$IDLE_CN" -ge 0 ] || IDLE_CN=$v
		fi
	done
	log "  primary cntlr $PRIMARY_CNTLR_ID on cn$PRIMARY_CN ($PRIMARY_ADDR)," \
		"standby $STANDBY_CNTLR_ID on cn$STANDBY_CN ($STANDBY_ADDR)," \
		"cn(s) with no cntlr: ${IDLE_CN_LIST[*]:-none}"
}

# ---------------------------------------------------------------------------
# Polling predicates (every one of them runs in the PARENT shell under
# wait_until, so the CTL_* globals it fills survive into the assertions that
# follow the wait)
# ---------------------------------------------------------------------------

# gateway_serving is setup step 2's readiness test: against an empty etcd the
# healthy answer is NOT_FOUND, not OK; anything else is not-yet.
gateway_serving() {
	if ctl_try cluster get --name "$CLUSTER"; then
		return 0
	fi
	case "$CTL_ERR" in
	"dnvctl: NOT_FOUND: "*) return 0 ;;
	esac
	return 1
}

# ctl_create_try is the retrying create of setup step 5: an agent that still
# starts makes the gateway's inline size probe fail, so ANY failure is
# retried, and ALREADY_EXISTS is a success (a create whose reply dnvctl gave
# up on after the gateway had committed).
ctl_create_try() { # <args…>
	ctl_exec "$@"
	if [ "$CTL_RC" = 0 ]; then
		return 0
	fi
	case "$CTL_ERR" in
	"dnvctl: ALREADY_EXISTS: "*)
		log "  note: '$*' answered ALREADY_EXISTS — the record is there," \
			"so a previous attempt committed after dnvctl stopped waiting"
		return 0
		;;
	esac
	return 1
}

# DnInfo's rows (doc/llm/dnagent.md), each read as its typed status:
#   disk_info        the disk bdev over --disk (aio), of a 4096-byte block
#   listener_info    the agent's own NVMe/TCP listener on its dnv_tgt
#   local_store_info the local store has refused no write
#   lvstore_info     the disk node's store, adopted, loaded or created as
#                    dnv-{c}-{dn} with the extent as its cluster (formatted)
# and data_plane, the dnv_tgt the agent reads (dnv_tgt_get_info): absent
# while the agent cannot read it. NODE_READY_LAST keeps the last reading
# that differed, for the log.
NODE_READY_LAST=""

dn_node_ready() { # <v> <k>
	local sig
	if ! ctl_try dn inspect --addr "$(dn_addr "$1" "$2")"; then
		return 1
	fi
	sig=$(jq_of "$CTL_OUT" '[(.dn_info.disk_info.status // "absent"),
		(.dn_info.listener_info.status // "absent"),
		(.dn_info.local_store_info.status // "absent"),
		(.dn_info.lvstore_info.status // "absent"),
		(if .dn_info.data_plane then "data_plane" else "no data_plane" end)]
		| join(" ")')
	if [ "$sig" != "$NODE_READY_LAST" ]; then
		NODE_READY_LAST=$sig
		log "  dn$1 agent $2: disk, listener, local store, store: $sig"
	fi
	[ "$sig" = "RES_STATUS_OK RES_STATUS_OK RES_STATUS_OK RES_STATUS_OK data_plane" ]
}

# cn_node_ready is the CN twin: CnInfo's listener and local store rows, and
# its dnv_tgt read.
cn_node_ready() { # <v>
	local sig
	if ! ctl_try cn inspect --addr "$(cn_addr "$1")"; then
		return 1
	fi
	sig=$(jq_of "$CTL_OUT" '[(.cn_info.listener_info.status // "absent"),
		(.cn_info.local_store_info.status // "absent"),
		(if .cn_info.data_plane then "data_plane" else "no data_plane" end)]
		| join(" ")')
	if [ "$sig" != "$NODE_READY_LAST" ]; then
		NODE_READY_LAST=$sig
		log "  cn$1: listener, local store: $sig"
	fi
	[ "$sig" = "RES_STATUS_OK RES_STATUS_OK data_plane" ]
}

# sp_sides_provisioned is setup step 7's first wait: every side of the pool
# provisioned (Side.provisioned, which the sp worker sets once the side's
# disk node reports its lvol ready). It logs the count when it moves.
# Reset SIDES_LEFT to -1 before each use.
sp_sides_provisioned() {
	local left total
	if ! ctl_try sp get; then
		return 1
	fi
	left=$(jq_of "$CTL_OUT" "$SP_UNPROV_CNT")
	case "$left" in
	'' | *[!0-9]*) return 1 ;;
	esac
	if [ "$left" != "$SIDES_LEFT" ]; then
		SIDES_LEFT=$left
		total=$(jq_of "$CTL_OUT" "[$SP_SIDE_PATH] | length")
		log "  sides still provisioning: $left of $total"
	fi
	[ "$left" = 0 ]
}

# The primary's stack, as its typed rows count it (doc/llm/cnagent.md,
# Replies, rows and reads): a store and a concat per slice, a mirror per group, a leg
# controller per leg (every repair's new leg too), a volume per thin
# device: its lvol in every slice and, over several slices, its stripe. A
# standby holds none of them: its gates have no base and it
# connects legs only at takeover. The `// {}` guards the NULL cntlr_info of
# a cntlr the agent does not know yet.
CNTLR_OK_TAIL=' | select(.status == "RES_STATUS_OK")] | length'
CNTLR_OK_POOLS="[(.cntlr_info.slice_id_to_store // {})[]$CNTLR_OK_TAIL"
CNTLR_OK_CONCATS="[(.cntlr_info.slice_id_to_concat // {})[]$CNTLR_OK_TAIL"
CNTLR_OK_GRPS="[(.cntlr_info.grp_id_to_mirror // {})[]$CNTLR_OK_TAIL"
CNTLR_OK_LEGS="[(.cntlr_info.leg_id_to_leg // {})[]$CNTLR_OK_TAIL"
CNTLR_OK_GATES="[(.cntlr_info.ns_id_to_gate // {})[]$CNTLR_OK_TAIL"
# A volume is built once each of its slice lvols reads OK and, over several
# slices, its stripe does: the name keeps the striped volume's old word.
CNTLR_OK_RAID0='[(.cntlr_info.td_id_to_volume // {})[]
	| select(([.slice_id_to_lvol[]?.status] | length) > 0
		and ([.slice_id_to_lvol[]?.status] | all(. == "RES_STATUS_OK"))
		and (((.slice_id_to_lvol | length) == 1)
			or (.stripe_info.status // "") == "RES_STATUS_OK"))] | length'

# cntlr_raid0_ready waits for the primary to hold <cnt> built volumes, the
# rows `td list`'s `created` does not cover (created is the record's word
# that every slice lvol was made; the stripe over them is one step later).
cntlr_raid0_ready() { # <cntlr id> <count>
	local n
	if ! ctl_try cntlr inspect --id "$1"; then
		return 1
	fi
	n=$(jq_of "$CTL_OUT" "$CNTLR_OK_RAID0")
	[ "$n" = "$2" ]
}

# td_created polls ListThinDevices for the flip only the sp worker makes.
td_created() { # <td name>
	if ! ctl_try td list; then
		return 1
	fi
	[ "$(jq_of "$CTL_OUT" ".name_to_td.$1.created")" = true ]
}

# ---------------------------------------------------------------------------
# The data-plane gate: has the AGENT built what the host is about to connect to
# ---------------------------------------------------------------------------
#
# The cdc serves its discovery log out of etcd, so it advertises a subsystem
# and every one of its transports the instant the gateway commits the
# record, ahead of any controller node having made the subsystem behind it.
# So a host connects only once each cntlr it will reach reports, in its
# typed rows (doc/llm/cnagent.md):
#
#   ss_id_to_subsystem[ss] OK ⇒ the host-facing subsystem stands with its
#     serial, model, cntlid range of the cntlr's slot, its allowed hosts
#     EXACTLY the desired set, and its listener on the agent's address and
#     port (which is what makes the port answer for it);
#   ns_id_to_namespace[ns] OK ⇒ the namespace stands over its gate with the
#     desired uuid, nguid and ANA group (its index);
#   ns_id_to_gate[ns] OK ⇒ the namespace's gate stands: on the primary over
#     its volume, on a standby with no base.
#
# The ns rows are also the freshness proof: an ns_id that did not exist
# before `ns create` can only come from a syncup carrying the current
# record. The optional <sp name> reaches a pool that is not $SP through a
# trailing `--sp` (a persistent flag of the root command; the second one
# wins).
cntlr_ns_exported() { # <cntlr id> <ss_id> <ns_id> [sp name]
	local args=(cntlr inspect --id "$1")
	[ -z "${4:-}" ] || args=(--sp "$4" "${args[@]}")
	if ! ctl_try "${args[@]}"; then
		return 1
	fi
	[ "$(jq_of "$CTL_OUT" \
		"(.cntlr_info.ss_id_to_subsystem // {}) | .[\"$2\"] | .status // \"none\"")" \
		= RES_STATUS_OK ] &&
		[ "$(jq_of "$CTL_OUT" \
			"(.cntlr_info.ns_id_to_namespace // {}) | .[\"$3\"] | .status // \"none\"")" \
			= RES_STATUS_OK ] &&
		[ "$(jq_of "$CTL_OUT" \
			"(.cntlr_info.ns_id_to_gate // {}) | .[\"$3\"] | .status // \"none\"")" \
			= RES_STATUS_OK ]
}

# wait_ns_exported bounds it; [secs] for a caller whose cntlr rebuilds from
# nothing (WAIT_BUILD) rather than converging incrementally.
wait_ns_exported() { # <cntlr id> <what> <ss_id> <ns_id> [sp name] [secs]
	wait_until "${6:-$WAIT_PROVISION}" \
		"cntlr $1's agent to export $2 — ss_id_to_subsystem[$3], ns_id_to_namespace[$4] and ns_id_to_gate[$4] RES_STATUS_OK (the subsystem with its hosts and its listener, the namespace, its gate)" \
		cntlr_ns_exported "$1" "$3" "$4" "${5:-}"
}

# wait_ns_exported_all is the connect-all form: `nvme connect-all` connects
# EVERY transport the discovery log offers, one per listed cntlr, so every
# enabled cntlr has to export, not just the primary. It reads the CNTLR_*
# arrays (sp_read_roles first).
wait_ns_exported_all() { # <nqn> <ss_id> <ns_id> [secs]
	local i
	[ "${#CNTLR_IDS[@]}" -gt 0 ] ||
		die "wait_ns_exported_all before sp_read_roles"
	for i in "${!CNTLR_IDS[@]}"; do
		[ "${CNTLR_DISABLED[$i]}" = false ] || continue
		wait_ns_exported "${CNTLR_IDS[$i]}" \
			"$1 (ns_id $3) over its own transport ${CNTLR_TRADDRS[$i]}:${CNTLR_TRSVCIDS[$i]}" \
			"$2" "$3" "" "${4:-}"
	done
}

# ---------------------------------------------------------------------------
# host1: the SPDK host process (e2e_integtest.md, Topology and parameters)
# ---------------------------------------------------------------------------
#
# host1 is a test-build dnv_tgt with the host's start-up config
# (bdev_retry_count 3, no auto-examine), its own host NQN ${HOST_NQN[1]}
# (ls_host_nqn host1) and its own address, which its attached controllers
# use as their source (hostaddr). Its steps are JSON-RPC calls on that
# process: a discovery through the cdc is bdev_nvme_start_discovery, a
# connect is bdev_nvme_attach_controller with multipath "multipath" (a second
# path of a namespace: the same name and another cntlr's address), fio's
# writers are a dnvtest load (dnvtest_load_start, _status, _stop: a verified
# load with a journal), `cmp` readers are dnvtest_verify and
# dnvtest_read_raw, a checked write is dnvtest_io
# (dataplane/app/dnv_tgt/dnvtest.h has every parameter). A host1 stage these
# calls cannot express is a lane limit of the suite's test plan.

# host1_rpc METHOD [PARAMS]: one call on host1's dnv_tgt; its result as one
# line of JSON, or exit status 1 with the error on stderr.
host1_rpc() { ls_rpc host1 "$@"; }

# host1_discovery NAME: bdev_nvme_start_discovery through the cdc as host1
# (wait_for_attach: the call ends once the log's subsystems are attached).
# The discovery connection carries no source address (lanesuite.sh, host1).
host1_discovery() { # <name> [params json]
	local p='{"wait_for_attach":true}'
	[ -z "${2:-}" ] || p=$2
	ls_spdk_discovery host1 "$1" "$CP_IP" "$CDC_PORT" \
		--hostnqn "${HOST_NQN[1]}" --params "$p"
}

# host1_attach NAME TRADDR TRSVCID SUBNQN [PARAMS]: one path of controller
# NAME (bdev_nvme_attach_controller, multipath), from host1's address. Prints
# the bdevs it made.
host1_attach() { # <name> <traddr> <trsvcid> <subnqn> [params json]
	local p='{}'
	[ -z "${5:-}" ] || p=$5
	ls_spdk_attach host1 "$1" "$2" "$3" "$4" --hostnqn "${HOST_NQN[1]}" \
		--params "$p"
}

# host1_detach NAME: every path of controller NAME.
host1_detach() { ls_spdk_detach host1 "$1"; }

# host1_ns_bdev NAME NSID: the bdev host1 makes for namespace NSID of
# controller NAME.
host1_ns_bdev() { printf '%sn%s' "$1" "$2"; }

# host1_ctrls: host1's controllers (bdev_nvme_get_controllers), one JSON
# document.
host1_ctrls() { host1_rpc bdev_nvme_get_controllers; }

# host1_io BDEV OP OFFSET NUM [SEED]: one dnvtest_io (op read, write,
# write_zeroes, unmap), its result JSON: status success or failed, and for a
# read the runs of seeds it read.
host1_io() { # <bdev> <op> <offset_blocks> <num_blocks> [seed]
	local p
	p=$(ls_json bdev "$1" op "$2" -- "{\"offset_blocks\":$3,\"num_blocks\":$4${5:+,\"seed\":$5}}") ||
		return 1
	host1_rpc dnvtest_io "$p"
}

# host1_read_raw BDEV OFFSET NUM: dnvtest_read_raw of up to 16 blocks; the
# data base64 in .data.
host1_read_raw() { # <bdev> <offset_blocks> <num_blocks>
	host1_rpc dnvtest_read_raw \
		"{\"bdev\":\"$1\",\"offset_blocks\":$2,\"num_blocks\":$3}"
}

# host1_load_start NAME BDEV OFFSET NUM WRITE_PCT SEED_BASE JOURNAL [JSON]: a
# dnvtest load on host1 (dnvtest.h), its journal a file of host1's folder.
host1_load_start() { # <name> <bdev> <offset> <num> <write_pct> <seed_base> <journal> [json]
	local p x='{}'
	[ -z "${8:-}" ] || x=$8
	p=$(ls_json name "$1" bdev "$2" journal "$7" -- \
		"{\"offset_blocks\":$3,\"num_blocks\":$4,\"qd\":8,\"write_pct\":$5,\"seed_base\":$6}" \
		"$x") || return 1
	host1_rpc dnvtest_load_start "$p"
}

host1_load_status() { host1_rpc dnvtest_load_status "{\"name\":\"$1\"}"; }
host1_load_stop() { host1_rpc dnvtest_load_stop "{\"name\":\"$1\"}"; }

# host1_verify BDEV OFFSET NUM JOURNAL: dnvtest_verify of the range against
# the journal of a load; its result JSON (status success when nothing was
# lost, read back in time, garbage or unexpected).
host1_verify() { # <bdev> <offset> <num> <journal>
	local p
	p=$(ls_json bdev "$1" journal "$4" -- \
		"{\"offset_blocks\":$2,\"num_blocks\":$3}") || return 1
	host1_rpc dnvtest_verify "$p"
}

# host1_close BDEV: dnvtest's cached descriptor of the bdev closed (a
# descriptor it holds would keep a detach waiting).
host1_close() { host1_rpc dnvtest_close "{\"bdev\":\"$1\"}"; }

# host1_left: what host1's dnv_tgt still holds (bdevs and controllers), one
# word per object, nothing when it holds none; fails when it cannot be
# listed.
host1_left() {
	local j
	j=$(ls_tgt_listing host1) || return 1
	jq_of "$j" '((.bdevs // []) + (.controllers // []) | .[])'
}

# host1_clean detaches every controller host1 holds, and stops every
# discovery service, as the ending of a case and the cleanup need: no case
# may leave a path behind (the residue check reads host1's listing).
host1_clean() {
	local j n
	j=$(host1_rpc bdev_nvme_get_discovery_info 2>/dev/null) || j='[]'
	for n in $(jq_of "$j" '.[]?.name'); do
		host1_rpc bdev_nvme_stop_discovery "{\"name\":\"$n\"}" >/dev/null ||
			log "  host1: the discovery $n did not stop"
	done
	j=$(host1_ctrls) || return 1
	for n in $(jq_of "$j" '.[]?.name'); do
		host1_detach "$n" >/dev/null || log "  host1: $n did not detach"
	done
}

# ---------------------------------------------------------------------------
# The agents' logged mutating RPCs: what an agent changed in its dnv_tgt,
# which a case asserts on
# ---------------------------------------------------------------------------
#
# Every call an agent makes to its dnv_tgt is one JSON record of its log,
# msg "tgt rpc", with the method and its params (agent/tgt, log.md R6, R9);
# a call that changes nothing is a read (agent/tgt's IsRead: a method with
# a "get" word, or dnv_mirror_read_superblock or dnvtest_read_raw). These
# two read the rest, the mutating calls, out of a log on the lane.

AGENT_RPC_MUTATIONS='fromjson? | select(.msg == "tgt rpc")
	| select(((.method // "") | split("_") | index("get")) == null)
	| select(.method != "dnv_mirror_read_superblock" and .method != "dnvtest_read_raw")'

# agent_log_lines LOG: the line count of a log on the lane, the mark a
# later agent_rpcs counts from.
agent_log_lines() { # <log on the lane>
	local n
	n=$(ssh_sudo "$LANE_DEST" "wc -l < $1") || return 1
	case "$n" in
	'' | *[!0-9]*) return 1 ;;
	esac
	printf '%s' "$n"
}

# agent_rpcs LOG [FROM]: the agent's mutating calls after line FROM (0) of
# its log, one compact JSON object {method, params, error} per line; [JQ]
# filters them further on the driver (for instance
# 'select(.method == "nvmf_subsystem_remove_host")').
agent_rpcs() { # <log on the lane> [from line] [jq filter]
	local raw
	raw=$(ssh_sudo "$LANE_DEST" "tail -n +$((${2:-0} + 1)) $1") || return 1
	printf '%s\n' "$raw" | "$JQ" -R -c "$AGENT_RPC_MUTATIONS
		| {method, params, error} | ${3:-.}"
}

# ---------------------------------------------------------------------------
# Discovery through the cdc (setup step 10; E2E10)
# ---------------------------------------------------------------------------

# disc_records renders one discovery log as recs_of (cdc_test.sh) does, the
# comparison unit: one "<subnqn>|<traddr>|<trsvcid>" line per subsystem
# record, sorted. The cdc's record of itself, which opens every log (cdc.md
# DS12), is left out by its SUBNQN, the discovery NQN. Driver-side, like
# every other parse here — no guest has a jq.
disc_records() { # <discovery json>
	printf '%s' "$1" | "$JQ" -r --arg d "$DISC_NQN" \
		'[.records[]? | select(.subnqn != $d) |
		  "\(.subnqn)|\(.traddr)|\(.trsvcid)"] | sort | .[]'
}

# host_disc runs ONE `nvme discover` against the cdc as host <h> itself and
# echoes the JSON, or "" when the command failed. The helper's `discover`
# propagates nvme's status on purpose (a log with no subsystem record answers
# with status 0, a dead cdc is non-zero), so the two cases stay
# distinguishable here.
host_disc() { # <h>
	local out
	if ! out=$(helper_host "$1" discover "$CP_IP" "$CDC_PORT" \
		"${HOST_NQN[$1]}" "${HOST_HOSTID[$1]}" 2>/dev/null); then
		printf ''
		return 0
	fi
	case "$out" in
	'{'*) printf '%s' "$out" ;;
	*) printf '' ;;
	esac
}

# cntlr_listed is the listing rule of architecture.md [D18] — the one every
# writer of a CdcEntry applies, model.CdcListed (model/ops.go) — over the
# arrays sp_read_roles filled: cntlr <i>'s transport is in the pool's discovery
# records while it is enabled and either is the primary or has a zero
# err_epoch. So a disabled cntlr is never listed, an enabled primary always
# is, and a standby leaves the records while it is unhealthy and returns at
# its next clean round.
cntlr_listed() { # <position in the CNTLR_* arrays>
	[ "${CNTLR_DISABLED[$1]}" = false ] &&
		{ [ "${CNTLR_PRIMARY[$1]}" = true ] || [ "${CNTLR_ERR_EPOCH[$1]}" = 0 ]; }
}

# disc_want_of_sp builds the record set the cdc MUST serve for the subsystems
# of this sp: one record per cntlr cntlr_listed lists, from the transports and
# flags sp_read_roles read out of the same `sp get`. Comparing against that —
# rather than against a hand-written pair of IPs — is what makes the
# assertion prove the cdc serves what the records say.
#
# THE EXPECTATION IS A SNAPSHOT, and a standby's err_epoch can move between the
# `sp get` it came from and the discovery read. So a site that needs every
# cntlr in the log — every one that connects all of them afterwards — first
# waits for every enabled cntlr to be listed (wait_all_listed, which re-reads
# the roles), and the exact wait after it then holds unless the state moves
# again.
disc_want_of_sp() { # <subsystem nqn> → DISC_WANT
	local lines="" i
	[ "${#CNTLR_TRADDRS[@]}" -gt 0 ] ||
		die "disc_want_of_sp before sp_read_roles"
	for i in "${!CNTLR_TRADDRS[@]}"; do
		cntlr_listed "$i" || continue
		lines="$lines$1|${CNTLR_TRADDRS[$i]}|${CNTLR_TRSVCIDS[$i]}"$'\n'
	done
	# LC_ALL=C sorts by byte, as disc_records's jq sorts by code point: a
	# locale's sort can order two addresses where one is the other's prefix
	# (".12|" and ".125|") apart from jq, and the compare would then fail on
	# the same set.
	DISC_WANT=$(printf '%s' "$lines" | LC_ALL=C sort)
}

# sp_all_listed is the polling predicate wait_all_listed runs: true once every
# enabled cntlr of the sp is listed by the rule cntlr_listed states, read from
# a fresh `sp get` per poll. The cntlrs that are not are logged when that set
# changes — a standby whose err_epoch is set is the reading worth seeing
# early — and the winning poll's reply stays in $CTL_OUT. A reply whose two
# cntlr lists disagree in length is polled through, for the reason
# primary_stack_ready's header gives.
LISTED_LAST=""

sp_all_listed() {
	local n ids out
	if ! ctl_try sp get; then
		return 1
	fi
	n=$(jq_of "$CTL_OUT" '.cntlr_list | length')
	ids=$(jq_of "$CTL_OUT" '.sp_conf.cntlr_id_list | length')
	case "$n$ids" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$n" = "$ids" ] || return 1
	out=$(jq_of "$CTL_OUT" \
		'[.sp_conf.cntlr_id_list, .cntlr_list] | transpose
		 | map(select((.[1].disabled | not) and (.[1].primary | not)
		              and .[1].err_epoch != "0")
		       | "\(.[0]) (err_epoch \(.[1].err_epoch))")
		 | join(", ")')
	if [ "$out" != "$LISTED_LAST" ]; then
		LISTED_LAST=$out
		if [ -n "$out" ]; then
			log "  out of $SP's discovery records for now: cntlr $out"
		fi
	fi
	[ -z "$out" ]
}

# wait_all_listed bounds that wait and then re-reads the roles from the winning
# poll, so the disc_want_of_sp after it builds its expectation from the state
# the wait proved.
wait_all_listed() { # <secs> <what>
	LISTED_LAST=""
	wait_until "$1" "$2" sp_all_listed
	SP_JSON=$CTL_OUT
	sp_read_roles
}

# host_disc_is is the polling predicate: the subsystem records of the host's
# discovery log equal DISC_WANT. It is an EXACT set comparison, which is right while the sp has
# one subsystem; a case that adds a transfer subsystem must extend DISC_WANT
# (disc_want_of_sp + its own line) rather than switch to a subset test.
# DISC_LAST keeps what was actually there for the failure report, and
# DISC_JSON the undigested document the winning poll read — the only value in
# this area that disc_records and DISC_WANT have not both touched, which is
# what setup step 10 counts `.records` out of.
host_disc_is() { # <h>
	local json
	json=$(host_disc "$1")
	[ -n "$json" ] || return 1
	DISC_LAST=$(disc_records "$json") || return 1
	DISC_JSON=$json
	[ "$DISC_LAST" = "$DISC_WANT" ]
}

# ---------------------------------------------------------------------------
# Connecting a host — the two verbs, and why neither trusts an exit status
# ---------------------------------------------------------------------------
#
# host_connect_all and host_connect are the ONLY places the driver reaches
# nvme-cli's connect verbs. Every connect in this suite is the suite's own act
# (rule 6) except inside the cutoff case, where host0's connects are
# nvme-stas's: nvme-cli's autoconnector is masked for the whole run.
#
# THEY VERIFY; THEY DO NOT TRUST rc. `nvme connect-all` EXITS 0 HAVING
# CONNECTED NOTHING — measured on host0 against this very lab in
# two shapes, NEITHER of which is a target refusing a connect: with nothing
# listening on an address the discovery log advertised
# (`failed to connect socket: -111` in dmesg, once per record) and with a
# discovery log that held no subsystem record (a hostnqn outside
# allowed_hosts, so DS4 hid the entry and nothing was attempted at all —
# nothing on stdout, nothing on stderr, nothing in dmesg, `nvme list-subsys`
# empty afterwards; measured when such a log was empty, while it now holds
# the cdc's record of itself alone, cdc.md DS12, which connect-all skips by
# nvme-cli's source — see the host helper's connect_all). Those are two observations
# and not a law about nvme-cli, and the plain `nvme connect` behind
# host_connect was not one of them — which is exactly why neither wrapper
# judges by rc. So the helper reports
# the controllers that exist for the subsystem AFTER the command and
# connect_verdict dies on zero.
#
# THE CHECK IS INSTANTANEOUS AND MUST STAY THAT WAY. Both nvme verbs are
# synchronous — when they return the controller either exists or does not, and
# nvme-cli never retries a connect it failed — so polling here would silently
# paper over the very race this exists to catch. Whether the TARGET was ready
# is a separate question, and it is asked BEFORE the connect, by
# wait_ns_exported / wait_ns_exported_all.
#
# connect_verdict is shared because most of the sentence a reader needs is the
# same in both cases, and it is long on purpose: the point of it is that the
# next person to see this failure is not sent to look at ANA or at the cdc.
#
# <verb> IS THE NVME-CLI VERB THE HELPER ACTUALLY RAN, and it exists because
# two of the sentences are NOT the same in both cases:
#
#   * what an rc of 0 means. The silent zero was measured for `connect-all`
#     and NOT for `connect`, so only the connect-all branch may cite a
#     measurement; the other branch says why the count is what the check
#     stands on without claiming a reading nobody took.
#   * what the failure looks like on the wire. `connect-all` walks a discovery
#     log and reaches a port that may have no subsystem linked to it at all,
#     which is ECONNREFUSED (see wait_ns_exported). `connect` names ONE address, and
#     an agent has exactly ONE nvmet port (PortConf, "the one
#     port per agent") shared by every subsystem that agent exports, while
#     cn_up starts exactly one cn agent per CN guest — so at host_connect's
#     sites the port can already be listening for a DIFFERENT subsystem while
#     the one being connected does not exist yet, and printing the ECONNREFUSED
#     hint there would send the reader at the wrong thing.
connect_verdict() { # <h> <subnqn> <verb> <rc> <ctrl_cnt> <what was offered>
	local h=$1 sub=$2 verb=$3 rc=$4 cnt=$5 offered=$6 rcsaid mech
	case "$cnt" in
	'' | *[!0-9]*)
		# NOT "the helper is stale": ship_helpers regenerates all four helpers
		# and scps them to every guest on every invocation, dying on a failed
		# scp, and main runs it before cleanup_all and before anything is
		# built — so by the time any connect runs, the helper on that guest is
		# this run's. report_ctrls always prints a ctrl_cnt= line, and the
		# helper preamble is `set -uo pipefail` with no -e, so nothing in it
		# short-circuits before that line either.
		die "host$h: the connect helper printed no usable ctrl_cnt line" \
			"(got '$cnt'). The helper's raw output is above and is the first" \
			"thing to read: what can produce this is a TRUNCATED ssh reply or" \
			"a helper that died before its verification tail. A stale helper" \
			"is not a candidate — ship_helpers re-ships it to every guest on" \
			"every run, before anything connects — so re-shipping is a last" \
			"resort here, not the first move."
		;;
	esac
	if [ "$cnt" = 0 ]; then
		# The rc sentence is branched on purpose. "An exit status of 0 is not
		# evidence" is the finding this check exists for, and printing it over
		# a NON-zero rc would be a false note: there nvme-cli did say so.
		if [ "$rc" = 0 ]; then
			if [ "$verb" = connect-all ]; then
				rcsaid="AND NVME-CLI EXITED 0. THAT IS NOT EVIDENCE THAT"
				rcsaid="$rcsaid ANYTHING CONNECTED: \`nvme connect-all\` was"
				rcsaid="$rcsaid measured in this lab exiting 0,"
				rcsaid="$rcsaid with nothing on stdout and nothing on stderr,"
				rcsaid="$rcsaid both when nothing was listening on an address"
				rcsaid="$rcsaid the discovery log advertised and when the"
				rcsaid="$rcsaid discovery log it was served held no subsystem"
				rcsaid="$rcsaid record."
			else
				rcsaid="AND NVME-CLI EXITED 0, WHICH IS NOT EVIDENCE THAT"
				rcsaid="$rcsaid ANYTHING CONNECTED. The silent zero measured in"
				rcsaid="$rcsaid this lab was"
				rcsaid="$rcsaid \`nvme connect-all\`'s, not this verb's, so take"
				rcsaid="$rcsaid it as a reason to distrust rc rather than as a"
				rcsaid="$rcsaid measurement of \`nvme connect\` — the controller"
				rcsaid="$rcsaid count below is what this check stands on."
			fi
		else
			rcsaid="and nvme-cli exited $rc, so its own output above is the"
			rcsaid="$rcsaid first thing to read."
		fi
		if [ "$verb" = connect-all ]; then
			mech="An nvmet port with no subsystem linked to it does not listen"
			mech="$mech at all — the host then sees ECONNREFUSED, which dmesg"
			mech="$mech prints as \`failed to connect socket: -111\`."
		else
			mech="This connect named ONE address. That CN runs one cn agent,"
			mech="$mech an agent has one nvmet port, and every subsystem it"
			mech="$mech exports shares that port — so the port"
			mech="$mech may well have been listening for ANOTHER"
			mech="$mech subsystem while $sub did not exist on it yet — do not"
			mech="$mech expect \`failed to connect socket: -111\` in that case."
			mech="$mech The host's dmesg is the record of which it was: a"
			mech="$mech \`new ctrl: NQN\` line for a path that came up, a"
			mech="$mech \`-111\` for an address nothing was listening on."
		fi
		die "host$h holds NO nvme controller for $sub after the connect," \
			"$rcsaid" \
			"$offered." \
			"WHERE TO LOOK: at the CN agent, not at ANA and not at the host." \
			"There is no ANA state without a controller, and the transports" \
			"this connect used are the ones the gateway stored. The nvmet" \
			"subsystem, its allowed_hosts and its namespace are built by the" \
			"agent AFTER the gateway commits the record. $mech" \
			"Read the CN guest's /var/tmp/dnv-e2e/cn/agent.log for when it" \
			"created /sys/kernel/config/nvmet/subsystems/$sub and linked it to" \
			"its port."
	fi
	[ "$rc" = 0 ] ||
		log "  WARNING: nvme $verb exited $rc on host$h, although $cnt" \
			"controller(s) for $sub exist"
	log "  host$h holds $cnt nvme controller(s) for $sub"
}

# host_connect_all connects host <h> to everything the cdc offers it, then
# proves a controller for <subnqn> exists. The cdc endpoint is not a parameter
# because the cdc is the one discovery controller a host uses (E2E10); the
# connects E2E10 makes direct go through host_connect.
host_connect_all() { # <h> <subnqn> [extra…]
	local h=$1 sub=$2 out rc cnt
	shift 2
	out=$(helper_host "$h" connect_all "$CP_IP" "$CDC_PORT" "$sub" \
		"${HOST_NQN[$h]}" "${HOST_HOSTID[$h]}" "$@") ||
		die "host$h: the connect_all helper verb itself failed"
	printf '%s\n' "$out" >&2
	rc=$(printf '%s\n' "$out" | sed -n 's/^rc=//p' | tail -n 1)
	cnt=$(printf '%s\n' "$out" | sed -n 's/^ctrl_cnt=//p' | tail -n 1)
	connect_verdict "$h" "$sub" connect-all "$rc" "$cnt" \
		"The cdc on $CP_IP:$CDC_PORT offered these records, and connect-all tried every one of them: ${DISC_LAST:-(DISC_LAST is empty — no host_disc_is wait ran before this connect, which is itself a bug at the call site)}"
}

# connect_added_ctrl is the PER-ADDRESS half of the verdict, and it exists
# because connect_verdict's test is "host$h holds at least one controller for
# this subsystem", which at the two RECONNECT-ONTO-AN-EXISTING-PATH sites is
# already true before the connect runs. ops stage 03 and react stage 04 both
# connect-all to pick up ONE NEW transport while host0 still holds a live path
# to the primary — each asserts that path is still `live` two lines later — so
# there ctrl_cnt is >= 1 whatever the new transport did, connect_verdict cannot
# fire, and a connect-all that silently added nothing would fall through to the
# host_path_live wait and die WAIT_HOST later naming the path instead of the
# connect.
#
# It is INSTANTANEOUS for the reason the file's header gives: both nvme verbs
# are synchronous, so when the command returns the controller either exists or
# does not, and polling here would paper over the race. Whether that controller
# reaches `live` is the NEXT question and stays a poll at the call sites.
connect_added_ctrl() { # <h> <subnqn> <traddr>
	local c
	c=$(host_ctrl "$1" "$2" "$3")
	[ "$c" != unread ] ||
		die "host$1's \`nvme list-subsys\` did not answer after the connect" \
			"to $2 on $3 (ssh, sudo or nvme itself failed), so whether it" \
			"added a controller is not known"
	if [ -z "$c" ] || [ "$c" = none ]; then
		die "host$1 holds no nvme controller for $2 on $3 after the connect," \
			"although it does hold one or more for $2 on OTHER transports —" \
			"which is why the count above did not catch this. The controllers" \
			"it holds are listed in the helper output above. WHERE TO LOOK:" \
			"at the agent of the cntlr whose transport is $3, exactly as for" \
			"a zero count — the subsystem, its allowed_hosts and its namespace" \
			"are the last rows that cntlr builds, and its port does not listen" \
			"until the subsystem is linked to it."
	fi
	log "  host$1 holds $c for $2 on $3"
}

# host_connect is the single-subsystem form, for a namespace reached without
# the discovery log: the direct connects E2E10 names.
host_connect() { # <h> <traddr> <trsvcid> <subnqn> [extra…]
	local h=$1 a=$2 s=$3 sub=$4 out rc cnt
	shift 4
	out=$(helper_host "$h" connect "$a" "$s" "$sub" \
		"${HOST_NQN[$h]}" "${HOST_HOSTID[$h]}" "$@") ||
		die "host$h: the connect helper verb itself failed for $sub"
	printf '%s\n' "$out" >&2
	rc=$(printf '%s\n' "$out" | sed -n 's/^rc=//p' | tail -n 1)
	cnt=$(printf '%s\n' "$out" | sed -n 's/^ctrl_cnt=//p' | tail -n 1)
	connect_verdict "$h" "$sub" connect "$rc" "$cnt" \
		"No discovery log is involved: this connect names one transport, tcp $a:$s, and that is the only address it tried"
}

# ---------------------------------------------------------------------------
# Case: ops (e2e_integtest.md, The cases, ops) — the ten steps of case_ops
# (the rest of this section is in integtest/e2e/ops.sh)
# ---------------------------------------------------------------------------

sp_totals() {
	sp_totals_of "$SP_JSON" "SP_JSON"
}

# sp_totals_of is the one parser both forms share: the pool's groups, legs,
# open repairs and sides as one `sp get` holds them. SP_RETIRED_TOTAL stays 0:
# a finished repair frees its bad leg's side (no retired legs).
sp_totals_of() { # <sp get reply> <what>
	SP_GRP_TOTAL=$(jq_of "$1" "[$SP_GRP_PATH] | length")
	SP_LEG_TOTAL=$(jq_of "$1" "[$SP_LEG_PATH] | length")
	SP_REPAIR_TOTAL=$(jq_of "$1" '.sp_conf.repair_name_list | length')
	SP_RETIRED_TOTAL=0
	SP_SIDE_TOTAL=$(jq_of "$1" "[$SP_SIDE_PATH] | length")
	local n
	for n in "$SP_GRP_TOTAL" "$SP_LEG_TOTAL" "$SP_REPAIR_TOTAL" \
		"$SP_SIDE_TOTAL"; do
		case "$n" in
		'' | *[!0-9]*)
			die "sp_totals read '$n' out of \`sp get\`; $2 is not an sp"
			;;
		esac
	done
}

# ---------------------------------------------------------------------------
# The shape target, re-read on every poll
# ---------------------------------------------------------------------------
#
# A target read once goes stale when a repair appears: the primary connects
# every repair's new leg beside the groups' legs, and its leg rows count it.
# So the predicates below re-read the totals on EVERY poll, with one extra
# `sp get` per poll as the price, and they SHOUT when the shape moves under
# them: under the quiet set a moved total means a reaction fired when none
# should have.

SP_SHAPE_LAST=""

stack_wait_reset() {
	STACK_LAST=""
	SP_SHAPE_LAST=""
	PRIMARY_WAIT_ID=""
	STANDBY_WAIT_ID=""
	STANDBY_SHAPE_LAST=""
}

# sp_totals_poll refreshes the totals from a fresh `sp get` and answers false
# when the gateway could not be reached. It does NOT touch SP_JSON, and its
# callers call it FIRST and inspect second, so that a successful poll
# leaves the `cntlr inspect` reply in $CTL_OUT.
sp_totals_poll() {
	if ! ctl_try sp get; then
		return 1
	fi
	sp_totals_of "$CTL_OUT" "the \`sp get\` of a shape poll"
	SP_TERM=$(jq_of "$CTL_OUT" \
		'[.cntlr_list[]? | select(.primary) | .primary_revision] | first // "0"')
	local sig="$SP_LEG_TOTAL legs + $SP_REPAIR_TOTAL repair(s)"
	if [ -n "$SP_SHAPE_LAST" ] && [ "$sig" != "$SP_SHAPE_LAST" ]; then
		log "!!! $SP's shape MOVED while a wait was running:" \
			"$SP_SHAPE_LAST -> $sig."
		log "!!! The suite is blocked in that wait, so it did not do this: an" \
			"automatic reaction did. In the $CASE case the sp carries the" \
			"$THR_SET threshold set ($THR)."
	fi
	SP_SHAPE_LAST=$sig
	return 0
}

# SP_TERM is the pool's term the last sp_totals_poll read: the primary's
# primary_revision, which every cntlr's request carries.
SP_TERM=0

# cntlr_stack_matches is the comparison itself: one store and one concat row
# per slice, one mirror row per group, one leg row per leg (and per repair's
# new leg), all RES_STATUS_OK, and the term served at the pool's term (the
# lease wait or its skip done, its listener optimized; doc/llm/cnagent.md).
# It ASSUMES the SP_*_TOTAL globals and SP_TERM were refreshed by the
# caller's own sp_totals_poll in this same poll.
cntlr_stack_matches() { # <cntlr id>
	local stores concats grps legs want served sig
	if ! ctl_try cntlr inspect --id "$1"; then
		return 1
	fi
	stores=$(jq_of "$CTL_OUT" "$CNTLR_OK_POOLS")
	concats=$(jq_of "$CTL_OUT" "$CNTLR_OK_CONCATS")
	grps=$(jq_of "$CTL_OUT" "$CNTLR_OK_GRPS")
	legs=$(jq_of "$CTL_OUT" "$CNTLR_OK_LEGS")
	served=$(jq_of "$CTL_OUT" '.cntlr_info.term_served // "0"')
	want=$((SP_LEG_TOTAL + SP_REPAIR_TOTAL))
	sig="stores $stores/$SLICE_CNT, concats $concats/$SLICE_CNT, mirrors $grps/$SP_GRP_TOTAL, legs $legs/$want, term served $served/$SP_TERM"
	if [ "$sig" != "$STACK_LAST" ]; then
		STACK_LAST=$sig
		log "  cntlr $1: $sig"
	fi
	[ "$stores" = "$SLICE_CNT" ] && [ "$concats" = "$SLICE_CNT" ] &&
		[ "$grps" = "$SP_GRP_TOTAL" ] && [ "$legs" = "$want" ] &&
		[ "$served" = "$SP_TERM" ]
}

# cntlr_full_ready is that comparison against a NAMED cntlr.
cntlr_full_ready() { # <cntlr id>
	if ! sp_totals_poll; then
		return 1
	fi
	cntlr_stack_matches "$1"
}

# ---------------------------------------------------------------------------
# primary_stack_ready — the same comparison against WHICHEVER cntlr is primary
# (the rest of this section is in integtest/e2e/ops.sh)
# ---------------------------------------------------------------------------

primary_stack_ready() {
	local n ids prim
	if ! sp_totals_poll; then
		return 1
	fi
	n=$(jq_of "$CTL_OUT" '.cntlr_list | length')
	ids=$(jq_of "$CTL_OUT" '.sp_conf.cntlr_id_list | length')
	case "$n$ids" in
	'' | *[!0-9]*) return 1 ;;
	esac
	# Position i of cntlr_list is the cntlr whose id is cntlr_id_list[i]
	# (loadCntlrs (gateway/alloc.go)).
	[ "$n" = "$ids" ] || return 1
	prim=$(jq_of "$CTL_OUT" \
		'[.sp_conf.cntlr_id_list, [.cntlr_list[].primary]]
		 | transpose | map(select(.[1] == true) | .[0]) | join(",")')
	case "$prim" in
	'' | *[!0-9]*) return 1 ;;
	esac
	if [ "$prim" != "$PRIMARY_WAIT_ID" ]; then
		if [ -n "$PRIMARY_WAIT_ID" ]; then
			log "!!! the primary role MOVED while this wait was running:" \
				"cntlr $PRIMARY_WAIT_ID -> cntlr $prim."
			log "!!! AR5 fired. The new primary builds the whole stack from" \
				"nothing (a standby holds no leg, mirror or store), so the" \
				"progress below starts again. In the $CASE case the sp" \
				"carries the $THR_SET threshold set ($THR)."
		fi
		PRIMARY_WAIT_ID=$prim
		STACK_LAST=""
	fi
	cntlr_stack_matches "$prim"
}

# cntlr_legs_match is the leg comparison alone: the leg rows of a cntlr that
# holds the pool's legs (a primary; a standby holds none). It ASSUMES the
# caller's own sp_totals_poll, and leaves the inspect reply in $CTL_OUT.
cntlr_legs_match() { # <cntlr id>
	local legs want sig
	if ! ctl_try cntlr inspect --id "$1"; then
		return 1
	fi
	legs=$(jq_of "$CTL_OUT" "$CNTLR_OK_LEGS")
	want=$((SP_LEG_TOTAL + SP_REPAIR_TOTAL))
	sig="legs $legs/$want"
	if [ "$sig" != "$STACK_LAST" ]; then
		STACK_LAST=$sig
		log "  cntlr $1: $sig"
	fi
	[ "$legs" = "$want" ]
}

cntlr_legs_full_ready() { # <cntlr id>
	if ! sp_totals_poll; then
		return 1
	fi
	cntlr_legs_match "$1"
}

# standby_shape_ready waits for the standby's shape, whichever cntlr is the
# standby (doc/llm/cnagent.md, The standby, the release and the deposed
# primary): its sweep left
# nothing of a stack (stack_left false), and it holds no leg, mirror,
# concat, store or volume row — a demoted old primary tears its stack down
# first. Its host-facing rows (subsystem, namespaces, gates with no base)
# are the data-plane gate's to judge.
standby_shape_ready() {
	local roles prim stby sig
	if ! sp_totals_poll; then
		return 1
	fi
	roles=$(jq_of "$CTL_OUT" \
		'if (.cntlr_list | length) != (.sp_conf.cntlr_id_list | length)
		 then " "
		 else [.sp_conf.cntlr_id_list, [.cntlr_list[].primary]] | transpose
		      | [(map(select(.[1] == true) | .[0]) | join(",")),
		         (map(select(.[1] != true) | .[0]) | join(","))]
		      | join(" ")
		 end')
	prim=${roles% *}
	stby=${roles#* }
	case "$prim" in
	'' | *[!0-9]*) return 1 ;;
	esac
	case "$stby" in
	'' | *[!0-9]*) return 1 ;;
	esac
	if [ "$stby" != "$STANDBY_WAIT_ID" ]; then
		if [ -n "$STANDBY_WAIT_ID" ]; then
			log "!!! the standby role MOVED while this wait was running:" \
				"cntlr $STANDBY_WAIT_ID -> cntlr $stby (the primary is now" \
				"cntlr $prim)."
			log "!!! AR5 fired. The new standby is the DEMOTED old primary," \
				"which tears its stack down before it looks like one." \
				"In the $CASE case the sp carries the $THR_SET threshold" \
				"set ($THR)."
		fi
		STANDBY_WAIT_ID=$stby
		STACK_LAST=""
		STANDBY_SHAPE_LAST=""
	fi
	if ! ctl_try cntlr inspect --id "$stby"; then
		return 1
	fi
	sig=$(jq_of "$CTL_OUT" 'if (.cntlr_info | type) != "object" then "no cntlr_info"
		else [ "stack_left \(.cntlr_info.stack_left // false)",
		       "legs \((.cntlr_info.leg_id_to_leg // {}) | length)",
		       "mirrors \((.cntlr_info.grp_id_to_mirror // {}) | length)",
		       "concats \((.cntlr_info.slice_id_to_concat // {}) | length)",
		       "stores \((.cntlr_info.slice_id_to_store // {}) | length)",
		       "volumes \((.cntlr_info.td_id_to_volume // {}) | length)" ]
		     | join(", ") end')
	if [ "$sig" != "$STANDBY_SHAPE_LAST" ]; then
		STANDBY_SHAPE_LAST=$sig
		log "  standby cntlr $stby: $sig"
	fi
	[ "$sig" = "stack_left false, legs 0, mirrors 0, concats 0, stores 0, volumes 0" ]
}

# host_path_gone is the negation a site needs after the controller of a path
# has been DELETED — by host <h>'s own `nvme disconnect` from <nqn>, or by
# nvme-stas's stacd once the path's discovery record is gone: either deletes
# the controller OBJECT, so the path leaves `nvme list-subsys` altogether.
# path_field answers the word "none" when there is no such path, never "",
# which is why this compares text.
#
# A SITE USES IT ONLY AFTER ONE OF THOSE TWO. The suite's own disconnects are
# `helper_host <h> disconnect_prefix …`, which is by NQN, so one call covers
# the waits for every controller of the subsystem; that verb discards every
# `nvme disconnect`'s status, so the wait after it is what proves the
# disconnect landed — which is the whole reason a `none` reading is the right
# thing to demand there. The cutoff case's stage 04, which waits for stacd's,
# uses cut_old_path_dropped instead: a listing stacd catches while it deletes
# the controller can read empty, which this predicate takes for gone.
#
# IT IS NOT THE PREDICATE FOR A `cntlr delete`: after a delete the control
# plane has carried out correctly (the record gone, and on the CN both
# /sys/kernel/config/nvmet/subsystems/ and .../ports/1/subsystems/ empty),
# the host stays on the path in state `connecting`. A controller whose
# subsystem disappeared has its reconnect refused with DNR
# only after a PORT UNLINK
# on a port that goes on carrying OTHER subsystems and therefore goes on
# LISTENING: the reconnect reaches a target that answers, and a DNR answer is
# what deletes the controller. Take a port's LAST subsystem away and it does
# not listen at all — the fact wait_ns_exported's own label states in the build
# direction, "the port link that makes the port listen" — the reconnect gets
# ECONNREFUSED, and ECONNREFUSED is a
# retry and not a refusal. The controller then stays put until ctrl_loss_tmo,
# which is a retry budget rather than a deadline and which no connect in this
# suite overrides, so
# it is the kernel's 600 s default: ten times WAIT_HOST and equal to
# WAIT_PROVISION, which makes "wait for the controller to disappear" a race
# against the budget wherever it is used rather than an assertion.
# host_path_not_live below is what a site asserts when what it means is "the
# host will not use this path".
host_path_gone() { # <h> <nqn> <traddr>
	[ "$(host_path_state "$1" "$2" "$3")" = none ]
}

host_path_live() { # <h> <nqn> <traddr>
	[ "$(host_path_state "$1" "$2" "$3")" = live ]
}

# ops_level_want <level> sets LEVEL_WANT, the primary's row maps and the
# status each must carry at the level: the layers the level keeps OK, the
# rest RES_STATUS_MISSING (with RES_REASON_SP_LEVEL; agent/cnagent/levels.go
# layersOf; ops.sh ops_layers): the host side (subsystem, namespaces, gates)
# at every level but DISABLE, the legs down to NO_MIGRATION, the mirrors down
# to NO_STORE, the concat and the store above NO_STORE.
ops_level_want() { # <level, without the SP_LEVEL_ prefix>
	local legs=RES_STATUS_OK grps=RES_STATUS_OK stack=RES_STATUS_OK
	local base=RES_STATUS_OK
	case "$1" in
	READWRITE | READONLY | NO_CLONE) ;;
	NO_STORE) stack=RES_STATUS_MISSING ;;
	NO_MIRROR | NO_MIGRATION)
		stack=RES_STATUS_MISSING
		grps=RES_STATUS_MISSING
		;;
	NO_SIDE)
		stack=RES_STATUS_MISSING
		grps=RES_STATUS_MISSING
		legs=RES_STATUS_MISSING
		;;
	DISABLE)
		stack=RES_STATUS_MISSING
		grps=RES_STATUS_MISSING
		legs=RES_STATUS_MISSING
		base=RES_STATUS_MISSING
		;;
	*) die "ops_level_want: unknown sp_level '$1'" ;;
	esac
	LEVEL_WANT=(
		"leg_id_to_leg:$legs"
		"grp_id_to_mirror:$grps"
		"slice_id_to_concat:$stack"
		"slice_id_to_store:$stack"
		"ss_id_to_subsystem:$base"
		"ns_id_to_namespace:$base"
		"ns_id_to_gate:$base"
	)
}

# cntlr_level_ready is true when every row of every map LEVEL_WANT names carries
# the status that level demands. A map with no rows at all is NOT ready where
# the level keeps its layer: an InspectCntlr answered before the CN has
# accepted its first SyncupCntlr comes back with a null cntlr_info, and `null |
# length` is 0 in jq — the one shape in which "the level has been applied" and
# "the agent has never heard of this controller" would look identical. A layer
# the level does not keep may report no row (ops.sh ca_rows_are).
#
# With a second argument it is also false until the cntlr's applied_revision
# has reached that revision, which is how ops_set_level knows the rows it reads
# are the new level's and not the old one's (the note above ops_level_want).
# Without one the rows alone decide, as for the caller that only waits for a
# fresh primary's READWRITE build.
cntlr_level_ready() { # <cntlr id> [min applied revision]
	local spec map want total hit rev sig="" ok=1
	if ! ctl_try cntlr inspect --id "$1"; then
		return 1
	fi
	if [ $# -ge 2 ]; then
		rev=$(jq_of "$CTL_OUT" '.applied_revision')
		sig=" applied_revision $rev (want >= $2)"
		case "$rev" in
		'' | *[!0-9]*) ok=0 ;;
		*) [ "$rev" -ge "$2" ] || ok=0 ;;
		esac
	fi
	for spec in "${LEVEL_WANT[@]}"; do
		map=${spec%%:*}
		want=${spec#*:}
		total=$(jq_of "$CTL_OUT" "(.cntlr_info.$map // {}) | length")
		hit=$(jq_of "$CTL_OUT" \
			"[(.cntlr_info.$map // {})[] | select(.status == \"$want\")] | length")
		sig="$sig $map=$hit/$total"
		case "$total" in
		'' | *[!0-9]*) ok=0 ;;
		0) [ "$want" = RES_STATUS_MISSING ] || ok=0 ;;
		*) [ "$hit" = "$total" ] || ok=0 ;;
		esac
	done
	if [ "$sig" != "$LEVEL_LAST" ]; then
		LEVEL_LAST=$sig
		log "  cntlr $1:$sig"
	fi
	[ "$ok" = 1 ]
}

ops_set_level() { # <level, without the SP_LEVEL_ prefix>
	local lvl=$1 spec map want total rev
	log ""
	log "  --- sp_level $lvl"
	ctl_ok sp set-level --level "$lvl"
	sp_refresh
	assert_field "$SP_JSON" '.sp_conf.sp_level' "SP_LEVEL_$lvl" \
		"the stored sp_level after \`sp set-level --level $lvl\`"
	# The SpRev the set-level bumped to (or a later one: any revision at or
	# above it carries the level). The wait below takes it, because a rung's
	# row statuses can already match before the primary has applied the
	# level: READWRITE, READONLY and NO_CLONE all demand OK everywhere, so a
	# step between two of them changes no status at all.
	rev=$(sp_field '.sp_rev.revision')
	case "$rev" in
	'' | *[!0-9]* | 0) die "\`sp get\` reports sp_rev.revision '$rev'" ;;
	esac
	ops_level_want "$lvl"
	LEVEL_LAST=""
	# WAIT_BUILD, not WAIT_PROVISION: this ladder walks all the way down to
	# DISABLE and back, and the rungs around it are not incremental at all.
	# DISABLE suppresses every resource the cn role names, so the CN tears the whole
	# stack down; the step back up rebuilds all $SLICE_CNT pools and every md
	# array from nothing, which is the same piece of work setup pays for, at the
	# scale of the WAIT_BUILD comment. One budget for every rung,
	# because the cheap rungs return as soon as the primary has applied them
	# and cost nothing more.
	wait_until "$WAIT_BUILD" \
		"the primary cntlr $PRIMARY_CNTLR_ID to apply revision $rev and reach the cn role's shape for SP_LEVEL_$lvl" \
		cntlr_level_ready "$PRIMARY_CNTLR_ID" "$rev"
	# The predicate ran in this shell, so its last reply is still in $CTL_OUT.
	for spec in "${LEVEL_WANT[@]}"; do
		map=${spec%%:*}
		want=${spec#*:}
		[ "$want" = RES_STATUS_MISSING ] || continue
		total=$(jq_of "$CTL_OUT" "(.cntlr_info.$map // {}) | length")
		# The reason, the one the worker's settle reads (dnv-worker.md HL2).
		assert_field "$CTL_OUT" \
			"[(.cntlr_info.$map // {})[] | select(.reason == \"RES_REASON_SP_LEVEL\")] | length" \
			"$total" \
			"every suppressed row of $map carries the reason RES_REASON_SP_LEVEL at SP_LEVEL_$lvl"
	done
}

# ---------------------------------------------------------------------------
# dm-clone status, the one number both hydration proofs rest on
# ---------------------------------------------------------------------------
#
# `dmsetup status <dm-clone>` prints
#
#   <start> <len> clone <meta block size> <used>/<total> <region size>
#   <hydrated>/<total> <hydrating> <#feature args> …
#
# and the agents put that line into a ResInfo's details, on a line of its own
# after any text of the row's (architecture.md, Live-state reporting) — the CN
# for a clone (cloneDmRow and probeCloneDm), the DN
# for a migration's destination side (migrDstSeen).
# The gateway and the worker read field 7 of it, counting from <start> as
# field 1, in HydrationComplete: the gateway refuses
# both `clone delete` and `migr finish` unless it parses and says done >=
# total, and the worker latches a clone once it does (dnv-worker.md CLD13).
# These two helpers read the same field, so a wait that succeeds here is a
# wait after which those two RPCs cannot answer FAILED_PRECONDITION for the
# reason this case cares about.
#
# awk and not `set --`: the details can be several lines, a row's own text
# ahead of the status line. The gateway reads them with
# common.ParseCloneStatus, which skips every line that is no dm line (fewer
# than three fields, or a first or second field that is not a number) and
# parses only details holding exactly one dm line, a dm-clone's with at least
# six arguments, so nine fields; the awk counts and reads the lines by that
# same rule.

hyd_fraction() { # <raw dmsetup status details> → "<hydrated>/<total>" | none
	local out
	out=$(printf '%s\n' "$1" |
		awk 'NF >= 3 && $1 ~ /^[0-9]+$/ && $2 ~ /^[0-9]+$/ {
			dm++
			if ($3 == "clone" && NF >= 9) f = $7
		}
		END { if (dm == 1 && f != "") print f }')
	printf '%s' "${out:-none}"
}

# hyd_complete is HydrationComplete's own rule, including its two refusals: a
# value that does not parse and a total of zero are both "not complete",
# because neither is PROOF that the copy finished.
hyd_complete() { # <"<hydrated>/<total>">
	local hyd tot
	case "$1" in
	*/*) ;;
	*) return 1 ;;
	esac
	hyd=${1%%/*}
	tot=${1##*/}
	case "$hyd$tot" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$tot" -gt 0 ] || return 1
	[ "$hyd" -ge "$tot" ]
}

# ---------------------------------------------------------------------------
# Predicates
# (the rest of this section is in integtest/e2e/copy.sh)
# ---------------------------------------------------------------------------

# side_hydrated is the migration's twin of the above, one layer down: the
# destination SIDE's dm-clone lives on its DN, so the row is InspectSide's
# migr_dst_info.dm_clone_info (SideInfo.MigrDstInfo) and
# not a CntlrInfo map. It is exactly what FinishMigration (gateway/migration.go)
# reads as its own proof — a GetSideInfo of the DESTINATION side, then
# HydrationComplete on migr_dst_info.dm_clone_info.details — so a
# `migr finish` issued after this wait cannot be refused for lack of proof.
#
# Until the destination has built its dm-clone, which it does only once the
# cutover has started, the row reports a status other than OK or nothing;
# every one of them keeps the poll going.
side_hydrated() { # <side id>
	local st det frac sig
	if ! ctl_try sp inspect-side --id "$1"; then
		return 1
	fi
	st=$(jq_of "$CTL_OUT" \
		'.side_info.migr_dst_info.dm_clone_info.status // "absent"')
	det=$(jq_of "$CTL_OUT" \
		'.side_info.migr_dst_info.dm_clone_info.details // ""')
	frac=$(hyd_fraction "$det")
	sig="dm_clone=$st hydrated=$frac"
	if [ "$sig" != "$MIGR_HYD_LAST" ]; then
		MIGR_HYD_LAST=$sig
		log "  migration destination side $1: $sig"
	fi
	[ "$st" = RES_STATUS_OK ] || return 1
	hyd_complete "$frac"
}

# migr_dst_serving is "the migration's destination serves through its
# dm-clone": the dm-clone is up, which InspectSide reports in the same row
# side_hydrated reads, migr_dst_info.dm_clone_info — RES_STATUS_OK once every
# step of the destination holds over a source that serves and the device's
# status line shows the hydration its conf asks for, RES_STATUS_PROVISIONING
# while the dn role's gate is closed on the side, its node's metadata area has no
# room for it or it waits for the cutover, another status otherwise,
# by one rule on a converge and on the read a Check
# round answers from alike. After the cutover wait it is the first of the two
# waits in front of the copy case's leg bitmap read; the second is the
# primary's own path to
# the destination reading optimized (architecture.md, Migration;
# copy_migration says why).
migr_dst_serving() { # <side id>
	local st sig
	if ! ctl_try sp inspect-side --id "$1"; then
		return 1
	fi
	st=$(jq_of "$CTL_OUT" \
		'.side_info.migr_dst_info.dm_clone_info.status // "absent"')
	sig="dm_clone=$st"
	if [ "$sig" != "$MIGR_HYD_LAST" ]; then
		MIGR_HYD_LAST=$sig
		log "  migration destination side $1: $sig"
	fi
	[ "$st" = RES_STATUS_OK ]
}

# migr_cutover_started is "the worker has started the migration's cutover"
# as the gateway's record says it: `migr get` reads cutover_pending false.
# CreateMigration writes the flag set, and only the worker's cutover clears
# it (architecture.md, Migrations; dnv-worker.md, RW18). A failed read keeps
# the poll going and is logged when its message changes, so a NOT_FOUND
# from a migration that went away shows in the transcript before the wait
# times out.
migr_cutover_started() { # <migr name>
	local pending sig
	pending=""
	if ctl_try migr get --name "$1"; then
		pending=$(jq_of "$CTL_OUT" '.migr.cutover_pending')
		sig="cutover_pending=$pending"
	else
		sig=${CTL_ERR:-"dnvctl exit code $CTL_RC"}
	fi
	if [ "$sig" != "$MIGR_HYD_LAST" ]; then
		MIGR_HYD_LAST=$sig
		log "  migration $1: $sig"
	fi
	[ "$pending" = false ]
}

# copy_bm_records sets COPY_BM_RECS to the worker's `migration bitmap read`
# records of migration <migr id>, one compact JSON object per line: the
# destination side's child read the leg's bitmap from the primary's cn agent
# and cut it into pieces (the migration bitmap read, Log records). Fatal on a log it
# cannot read, as copy_flip_records is.
copy_bm_records() { # <migr id>
	local lines
	case "$1" in
	'' | *[!0-9]*) die "copy_bm_records: the migration id '$1' is not decimal" ;;
	esac
	COPY_BM_RECS=""
	lines=$(ssh_cp "grep -F '\"msg\":\"migration bitmap read\"' \
		$(worker_log) || [ \$? -eq 1 ]") ||
		die "cannot read the bitmap read records in $(worker_log) on $CP_IP"
	[ -n "$lines" ] || return 0
	COPY_BM_RECS=$(printf '%s\n' "$lines" | "$JQ" -R -c \
		"fromjson? // empty | select(.migr_id == $1)") ||
		die "copy_bm_records: jq failed on the worker's bitmap read records"
}

# copy_bm_read_logged is true once the worker's log holds a bitmap read of
# migration <migr id>.
copy_bm_read_logged() { # <migr id>
	copy_bm_records "$1"
	[ -n "$COPY_BM_RECS" ]
}

# grp_md_clean is "md holds the group's array clean": no copy runs on it and
# no place of it is degraded.
#
# WHAT THE ROW ACTUALLY CARRIES: a read's probeGroup and a converge's group
# step compose the details of grp_id_to_md_raid from sysfs, not from
# mdadm's State line (mdStateLine in agent/cnagent/md.go):
# md/array_state, then "degraded" while md/degraded is non-zero, then the
# word of a sync that is running with its "(<done> / <total>)" sectors. A
# running array of the group's own legs is RES_STATUS_OK, however degraded,
# save the cases the cn role lists in which a running array reads
# RES_STATUS_ERROR, the cn role's in-sync guard among them. So an array md copies
# onto a new member is RES_STATUS_OK with a details of "clean, degraded,
# recovering (32768 / 2093056)" — the status alone proves nothing about the
# copy, which is why this reads the words.
#
# The three words below are mdadm's State-line words, which the composition
# keeps: `degraded` while a member is missing, failed or still being copied
# onto (md/degraded counts all three), `recovering` while md copies onto one,
# `resyncing` while the array re-reads itself. Absence of all three plus
# RES_STATUS_OK is the array whole.
#
# The final non-empty test is not decoration either: an EMPTY details means
# the row carried no state at all, and "we could not read the state" must
# never pass for "the copy finished". It is only reachable under raid1,
# which is the only arm that calls this.
#
# THE REVISION ARGUMENT IS WHAT MAKES THIS A WAIT AND NOT A COIN FLIP.
# A change of the group's legs, such as a repair's finish, changes WHICH legs
# the group has, not HOW MANY, so in the window between the RPC returning and
# the CN converging the array the agent last read can be the old pair, which
# reports "clean". A bare md-state test would pass there and prove nothing.
# InspectCntlr's applied_revision is the revision of the cntlr's latest
# observation on the agent (gateway/cntlr.go's InspectCntlr copies the
# agent's own GetCntlrInfo reply revision): a
# SyncupCntlr's converge stores its observation, at its request's revision,
# only as it ends, and no read starts while it runs (dnagent.md SH28, SH30),
# so a reply at a revision is never one from before or inside the converge
# of that revision. The worker builds
# that request with the SP's current SpRev (buildCntlrPlans in
# worker/sprole.go, handed to the cntlr child by releaseCntlrs). So
# "applied_revision >= the SpRev the change bumped to" is the proof that the
# array being read is the NEW one, except after a converge whose call was cut
# off: it stores no observation, but the agent already holds its request, so
# the reads after it answer at its revision with the node as it left it
# (dnagent.md SH28 and Known limits). The group row finds the array by any
# member it names, so if the cut came before the change reached md, this
# check reads the old, whole pair at the new revision and passes. It does
# not guard against that case.
grp_md_clean() { # <cntlr id> <grp id> <min applied revision>
	local st det rev sig
	if ! ctl_try cntlr inspect --id "$1"; then
		return 1
	fi
	rev=$(jq_of "$CTL_OUT" '.applied_revision')
	st=$(jq_of "$CTL_OUT" ".cntlr_info.grp_id_to_md_raid[\"$2\"].status // \"absent\"")
	det=$(jq_of "$CTL_OUT" ".cntlr_info.grp_id_to_md_raid[\"$2\"].details // \"\"")
	sig="applied_revision $rev (want >= $3), md $st [$det]"
	if [ "$sig" != "$MD_STATE_LAST" ]; then
		MD_STATE_LAST=$sig
		log "  group $2 on cntlr $1: $sig"
	fi
	case "$rev" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$rev" -ge "$3" ] || return 1
	[ "$st" = RES_STATUS_OK ] || return 1
	case "$det" in
	*degraded* | *recovering* | *resyncing*) return 1 ;;
	esac
	[ -n "$det" ]
}

# --- the second pool's own predicates --------------------------------------
#
# Four near-twins of setup's, taking the sp name as an argument, because every
# one of setup's reads $SP through ctl_prefix. `--sp` is a persistent string
# flag of the root command, so a second occurrence in the argv simply wins
# (verified against the built binary: the last --trace-id is the one that
# reaches the trace, and spOf/traceId read through the same viper binding).
# That is the whole mechanism by which this case addresses a second sp.

src_sides_provisioned() { # <sp name>
	local left
	if ! ctl_try --sp "$1" sp get; then
		return 1
	fi
	left=$(jq_of "$CTL_OUT" "$SP_UNPROV_CNT")
	case "$left" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$left" = 0 ]
}

src_td_created() { # <sp name> <td name>
	if ! ctl_try --sp "$1" td list; then
		return 1
	fi
	[ "$(jq_of "$CTL_OUT" ".name_to_td.$2.created")" = true ]
}

# src_cntlr_ready is cntlr_full_ready for a pool whose shape is known from its
# arguments rather than from the SP_* globals (which describe sp0 and must not
# be clobbered while this case is mid-flight).
#
# IT IS THE ONE SHAPE TARGET IN THIS SUITE THAT IS STILL A CONSTANT, and that is
# safe here rather than an oversight. $SP_SRC is built by copy_src_sp_build,
# with one slice, --redund none and ONE cntlr, and nothing in this suite grows
# it, repairs it or fails it over:
#
#   * a repair needs raid1 — CreateRepair refuses a RedundNone pool
#     (architecture.md, Repairs) and AR8 only logs a RedundNone group
#     (dnv-worker.md AR8), so no repair's new leg can appear and the leg
#     count cannot move;
#   * AR5 needs a failover candidate and this pool has exactly one cntlr;
#   * AR6 would need its pool over the low water mark, and this pool holds
#     one pattern host1 writes, $BASELINE_MIB MiB for the fallback and at most
#     $COPY_FO_MIN_MIB MiB for copy step 7, with nothing else written into it,
#     well below the mark of a data group of $INIT_EXT_CNT extent(s);
#   * and it carries the QUIET threshold set anyway, because the copy case does.
#
# A shape that cannot move may be compared against a constant. sp0's can move,
# which is why it is not.
src_cntlr_ready() { # <sp name> <cntlr id> <pools> <grps> <legs>
	local pools grps legs sig
	if ! ctl_try --sp "$1" cntlr inspect --id "$2"; then
		return 1
	fi
	pools=$(jq_of "$CTL_OUT" "$CNTLR_OK_POOLS")
	grps=$(jq_of "$CTL_OUT" "$CNTLR_OK_GRPS")
	legs=$(jq_of "$CTL_OUT" "$CNTLR_OK_LEGS")
	sig="pools $pools/$3, groups $grps/$4, legs $legs/$5"
	if [ "$sig" != "$SRC_STACK_LAST" ]; then
		SRC_STACK_LAST=$sig
		log "  $1 cntlr $2: $sig"
	fi
	[ "$pools" = "$3" ] && [ "$grps" = "$4" ] && [ "$legs" = "$5" ]
}

src_raid0_ready() { # <sp name> <cntlr id> <count>
	if ! ctl_try --sp "$1" cntlr inspect --id "$2"; then
		return 1
	fi
	[ "$(jq_of "$CTL_OUT" "$CNTLR_OK_RAID0")" = "$3" ]
}

# ---------------------------------------------------------------------------
# The CN host NQNs (e2e_integtest.md, Topology and parameters)
# (the rest of this section is in integtest/e2e/copy.sh)
# ---------------------------------------------------------------------------

# copy_primary_cn_id re-reads just the primary's cn_id. It exists as its own
# call because SideToCnNqn is keyed on (cluster, sp, LEG, cn) — a stale cn_id
# would name a subsystem that CN does not export, and the wait built on it
# would time out against a name nothing serves.
copy_primary_cn_id() {
	ctl_ok cn get --addr "$PRIMARY_ADDR"
	PRIMARY_CN_ID=$(jq_of "$CTL_OUT" '.cn_conf.cn_id')
	case "$PRIMARY_CN_ID" in
	'' | *[!0-9]* | 0)
		die "cn$PRIMARY_CN ($PRIMARY_ADDR) reports cn_id '$PRIMARY_CN_ID'"
		;;
	esac
}

# ---------------------------------------------------------------------------
# The stamped writer across a procedure (e2e_integtest.md, E2E7; The cases)
# (the rest of this section is in integtest/e2e/copy.sh)
# ---------------------------------------------------------------------------

# host_swrite_volume <td name> <ns idx> <uuid> builds the writer's volume on
# $SS0, waits until host0 holds it optimized through the primary and
# inaccessible through the standby, and fills it whole (swrite_fill).
host_swrite_volume() {
	local td=$1 idx=$2 uuid=$3 out line
	SWRITE_BYTES=$((SWRITE_UNITS * TD_UNIT))
	ctl_ok td create --name "$td" --size "$SWRITE_BYTES"
	SWRITE_TD_ID=$(jq_of "$CTL_OUT" '.td_id')
	case "$SWRITE_TD_ID" in
	'' | *[!0-9]* | 0) die "td create returned td_id '$SWRITE_TD_ID'" ;;
	esac
	wait_until "$WAIT_PROVISION" "$td to report created" td_created "$td"
	ctl_ok ns create --nqn "$SS0" --idx "$idx" --td "$td" --uuid "$uuid"
	SWRITE_NS_ID=$(jq_of "$CTL_OUT" '.ns_id')
	case "$SWRITE_NS_ID" in
	'' | *[!0-9]* | 0) die "ns create returned ns_id '$SWRITE_NS_ID'" ;;
	esac
	wait_ns_exported "$PRIMARY_CNTLR_ID" "$SS0 ns $idx ($td) on cn$PRIMARY_CN" \
		"$SS0_ID" "$SWRITE_NS_ID"
	wait_ns_exported "$STANDBY_CNTLR_ID" "$SS0 ns $idx ($td) on cn$STANDBY_CN" \
		"$SS0_ID" "$SWRITE_NS_ID"
	host_wait_ana 0 "$SS0" "$PRIMARY_TRADDR" "$uuid" optimized
	host_wait_ana 0 "$SS0" "$STANDBY_TRADDR" "$uuid" inaccessible
	wait_dev 0 "$uuid"
	RUN_CAP_BYTES=$((RUN_CAP_BYTES + LEGS * SWRITE_BYTES))
	log "  the run cap takes the writer's range on all $LEGS leg(s):" \
		"$RUN_CAP_BYTES bytes"
	out=$(ssh_host_watched 0 "bash $(role_helper host0) swrite_fill $uuid $SWRITE_BYTES" \
		"$WAIT_STAMP") ||
		host_watch_verdict $? 0 "the writer's fill of $td" \
			"$WAIT_STAMP" ||
		die "host0: the swrite_fill verb failed: $out"
	line=$(printf '%s\n' "$out" | head -n 1)
	if [ "$line" != "swrite=filled rc=0 wbytes=$SWRITE_BYTES rbytes=$SWRITE_BYTES" ]; then
		printf '%s\n' "$out" >&2
		die "host0: the writer's fill of $td reads '$line'; fio must write" \
			"and read back all $SWRITE_BYTES bytes (its errors are above)"
	fi
	log "  host0: $td ($SWRITE_BYTES bytes) written whole and read back"
}

# host_swrite_start <uuid> <what> starts the writer on the volume and waits
# until its first pass runs.
host_swrite_start() {
	local rate=$((SWRITE_BYTES / SWRITE_PASS_SECS)) out
	out=$(helper_host 0 swrite_start "$1" "$SWRITE_BYTES" "$rate") ||
		die "host0: the stamped writer did not start for $2: $out"
	SWRITE_RUNNING=1
	log "  host0's stamped writer runs $2: $out, $rate bytes/s, a pass" \
		"of $SWRITE_BYTES bytes about every ${SWRITE_PASS_SECS}s"
}

# swrite_stat_field <stat line> <field> prints one field of swrite_stat's
# first line.
swrite_stat_field() {
	printf '%s\n' "$1" | head -n 1 | tr ' ' '\n' | sed -n "s/^$2=//p"
}

# host_swrite_alive <what> dies unless the writer still runs with no failed
# pass: the procedure it is called after ran under load until its end.
host_swrite_alive() {
	local out
	out=$(helper_host 0 swrite_stat) || die "host0: the swrite_stat verb failed"
	if [ "$(swrite_stat_field "$out" running)" != yes ] ||
		[ "$(swrite_stat_field "$out" failed)" != none ]; then
		printf '%s\n' "$out" >&2
		die "host0's stamped writer is not running with every pass passed" \
			"$1 (its record is above)"
	fi
	log "  host0's stamped writer still runs $1:" \
		"$(printf '%s\n' "$out" | head -n 1)"
}

# host_swrite_finish <uuid> <what> stops the writer, which ends its pass in
# hand, and judges it: no pass failed and at least one passed, and the range
# reads back whole with the last pass's seeds. The largest write latency a
# pass saw, the pause the procedure made the host wait, is logged.
host_swrite_finish() {
	local out first line
	SWRITE_OUT=$(ssh_host_watched 0 "bash $(role_helper host0) swrite_stop $SWRITE_STOP_WAIT" \
		"$((SWRITE_STOP_WAIT + 30))") ||
		host_watch_verdict $? 0 "the stop of the stamped writer" \
			"$((SWRITE_STOP_WAIT + 30))" ||
		die "host0: the swrite_stop verb failed: $SWRITE_OUT"
	SWRITE_RUNNING=0
	first=$(printf '%s\n' "$SWRITE_OUT" | head -n 1)
	out=$(printf '%s\n' "$SWRITE_OUT" | sed -n 2p)
	line=$(swrite_stat_field "$out" passed)
	case "$line" in
	'' | *[!0-9]*) line=0 ;;
	esac
	if [ "$first" != swrite=stopped ] ||
		[ "$(swrite_stat_field "$out" failed)" != none ] ||
		[ "$line" -lt 1 ]; then
		printf '%s\n' "$SWRITE_OUT" >&2
		die "host0's stamped writer $2 must stop at the end of a pass with" \
			"no failed pass and one pass or more passed (its record is above)"
	fi
	log "  host0's stamped writer $2: $out"
	out=$(ssh_host_watched 0 "bash $(role_helper host0) swrite_verify $1 $SWRITE_BYTES" \
		"$WAIT_STAMP") ||
		host_watch_verdict $? 0 "the stamped writer's verify" \
			"$WAIT_STAMP" ||
		die "host0: the swrite_verify verb failed: $out"
	line=$(printf '%s\n' "$out" | head -n 1)
	case "$line" in
	"swrite=verified rc=0 rbytes=$SWRITE_BYTES pass="*" bad=0") ;;
	*)
		printf '%s\n' "$out" >&2
		die "host0: the stamped writer's range, read back $2, reads" \
			"'$line': fio must read all $SWRITE_BYTES bytes as the last pass" \
			"wrote them (its errors are above)"
		;;
	esac
	log "  host0: the writer's range read back whole $2 ($line)"
}

# host_swrite_remove <td name> <ns idx> <uuid> deletes the writer's
# namespace and thin device, its process and directory gone first.
host_swrite_remove() {
	local out
	out=$(helper_host 0 swrite_kill) || die "host0: the swrite_kill verb failed"
	SWRITE_RUNNING=0
	ctl_ok ns delete --nqn "$SS0" --idx "$2"
	assert_field "$CTL_OUT" '.ns_id' "$SWRITE_NS_ID" "DeleteNamespaceReply.ns_id"
	wait_dev_gone 0 "$3"
	ctl_ok td delete --name "$1"
	assert_field "$CTL_OUT" '.td_id' "$SWRITE_TD_ID" "DeleteThinDeviceReply.td_id"
}

# ---------------------------------------------------------------------------
# Copy step 5 — an operator's repair of a leg whose disk node died (raid1 only)
# (the rest of this section is in integtest/e2e/copy.sh)
# ---------------------------------------------------------------------------

# copy_rep_leg_epoch is the steps' wait on a leg's health epoch in `sp get`:
# true once the leg at <position> of the group's leg_list, which must still
# be <leg id>, reads healthy (zero) or dead (set). The primary's probe of the
# leg sets it once the leg's disk node is gone
# (dnv-worker.md HL2). The leg's and its side's epochs are logged as they
# change; uint64 fields render as decimal strings, "0" while healthy
# (dnvctl.md CT4).
copy_rep_leg_epoch() { # <position> <leg id> <healthy|dead>
	local id epoch sig
	if ! ctl_try sp get; then
		return 1
	fi
	id=$(jq_of "$CTL_OUT" "$COPY_GRP0.leg_list[$1].leg_id")
	[ "$id" = "$2" ] ||
		die "leg $2 left position $1 of slice 0's first data group for" \
			"leg '$id' while the step waited on its health epoch, where the" \
			"step's thresholds or its level let no reaction move it" \
			"(dnv-worker.md AR3, AR8)"
	epoch=$(jq_of "$CTL_OUT" "$COPY_GRP0.leg_list[$1].err_epoch")
	sig="leg $2 err_epoch $epoch, its side's"
	sig="$sig $(jq_of "$CTL_OUT" "$COPY_GRP0.leg_list[$1].side_list[0].err_epoch")"
	if [ "$sig" != "$COPY_REP_LAST" ]; then
		COPY_REP_LAST=$sig
		log "  $sig"
	fi
	case "$epoch" in
	'' | *[!0-9]*) return 1 ;;
	esac
	if [ "$3" = dead ]; then
		[ "$epoch" != 0 ]
	else
		[ "$epoch" = 0 ]
	fi
}

# kv_of prints the value of <key> in a line of space-separated key=value
# words, as md_sync_read prints one, or nothing when the line has no such
# word.
kv_of() { # <line> <key>
	local w
	for w in $1; do
		case "$w" in
		"$2="*)
			printf '%s' "${w#"$2="}"
			return 0
			;;
		esac
	done
	return 0
}

# copy_rep_copying is "md copies onto leg <leg id> on the primary", read on
# the primary itself: the leg's md member holds a place in the array (a slot
# number) and its state is neither in_sync nor faulty, and the array's copy
# runs: md/sync_action reads recover and md/sync_completed has sectors left
# (md_sync_read, on the array that holds the member of the leg that stays).
# The member and the array are logged as they change, the write count left
# out.
copy_rep_copying() { # <leg id>
	local name mrd sync state slot rest action prog left total sig
	name=$(cn_leg_name "$PRIMARY_CN_ID" "$SP_ID" "$1")
	mrd=$(helper_cn "$PRIMARY_CN" md_member_read "$name" 2>/dev/null) ||
		mrd="not in its array"
	sync=$(helper_cn "$PRIMARY_CN" md_sync_read "$COPY_REP_STAY_NAME" \
		2>/dev/null) || sync="unread"
	sig="leg $1's member ${mrd% wsect=*}; its array $sync"
	if [ "$sig" != "$COPY_REP_LAST" ]; then
		COPY_REP_LAST=$sig
		log "  $sig"
	fi
	read -r state slot rest <<<"$mrd"
	state=${state#state=}
	slot=${slot#slot=}
	case ",$state," in
	*,in_sync,* | *,faulty,*) return 1 ;;
	esac
	case "$slot" in
	'' | *[!0-9]*) return 1 ;;
	esac
	action=$(kv_of "$sync" action)
	prog=$(kv_of "$sync" done)
	[ "$action" = recover ] || return 1
	left=${prog%%/*}
	total=${prog#*/}
	case "$left:$total" in
	*[!0-9:]* | :* | *:) return 1 ;;
	esac
	[ "$left" -lt "$total" ]
}

# copy_rep_dropped is "the cntlr holds every leg and not the retired one": the
# primary's whole stack (cntlr_full_ready) or a standby's legs
# (cntlr_legs_full_ready), every row OK, and no row of <leg id> at all, as no
# cntlr connects a retired leg (architecture.md, Repair). The row is needed as
# well as the count: an observation from before the finish holds the new
# leg's OK row in place of the retired leg's failing one, so the count alone
# reads full against the post-finish want until the finish reaches the cntlr.
copy_rep_dropped() { # <full|legs> <cntlr id> <leg id>
	if [ "$1" = full ]; then
		cntlr_full_ready "$2" || return 1
	else
		cntlr_legs_full_ready "$2" || return 1
	fi
	[ "$(jq_of "$CTL_OUT" "(.cntlr_info.leg_id_to_leg // {}) | has(\"$3\")")" = false ]
}

# ---------------------------------------------------------------------------
# Copy step 6 — the new leg's disk node dies during md's copy, and an
# operator's repair takes the retired leg back (raid1 only)
# (the rest of this section is in integtest/e2e/copy.sh)
# ---------------------------------------------------------------------------

# copy_ret_side_healthy is the wait on retired leg <leg id>'s side once its
# disk node is back: `retired-leg list` holds the leg and its side's health
# epoch reads zero. The epoch and the side's provisioned flag are logged as
# they change.
copy_ret_side_healthy() { # <leg id>
	local epoch prov sig
	if ! ctl_try retired-leg list; then
		return 1
	fi
	epoch=$(jq_of "$CTL_OUT" ".leg_id_to_retired_leg[\"$1\"].side.err_epoch // \"absent\"")
	prov=$(jq_of "$CTL_OUT" ".leg_id_to_retired_leg[\"$1\"].side.provisioned | tostring")
	[ "$epoch" != absent ] ||
		die "retired leg $1 left \`retired-leg list\` while the step waited" \
			"for its side to read healthy"
	sig="retired leg $1's side: err_epoch $epoch, provisioned $prov"
	if [ "$sig" != "$COPY_REP_LAST" ]; then
		COPY_REP_LAST=$sig
		log "  $sig"
	fi
	[ "$epoch" = 0 ]
}

# ---------------------------------------------------------------------------
# The thin-pool status line — AR6's own numbers
# (the rest of this section is in integtest/e2e/react.sh)
# ---------------------------------------------------------------------------

react_pool_frac() { # <raw dmsetup status details> <2 = meta, 3 = data>
	local out
	out=$(printf '%s\n' "$1" | awk -v off="$2" '
		{
			for (i = 1; i <= NF; i++) {
				if ($i == "thin-pool" && i + off <= NF) {
					print $(i + off)
					exit
				}
			}
		}')
	printf '%s' "${out:-none}"
}

# ---------------------------------------------------------------------------
# Predicates
# (the rest of this section is in integtest/e2e/react.sh)
# ---------------------------------------------------------------------------

# worker_failover_cnt prints how many failovers the worker has applied so far:
# the `reaction applied` records with kind failover in its log (dnv-worker.md,
# Log records), of every sp: the copy, react and cutoff cases hold its change
# across a window to none and to one, and the many-pools case holds it to no
# change over its build and logs it, so a failover of any pool counts toward
# it. A log that
# cannot be read is fatal rather than a zero: a zero read at both ends would
# pass the caller's unchanged-count assertion without having read the log (and
# by react's stage 05 the count is not zero: stage 03's AR5 failover is
# already in it).
worker_failover_cnt() {
	local n
	n=$(ssh_cp "grep -c '\"msg\":\"reaction applied\".*\"kind\":\"failover\"' \
		$(worker_log) || [ \$? -eq 1 ]") ||
		die "cannot count the failovers in $(worker_log) on $CP_IP"
	case "$n" in
	'' | *[!0-9]*) die "the worker log's failover count read '$n'" ;;
	esac
	echo "$n"
}

# worker_msg_cnt prints how many records of the worker's log carry <msg>, the
# msg string of a record of dnv-worker.md, Log records, matched whole and as a
# fixed string. Fatal on a log it cannot read, as worker_failover_cnt is: a
# zero read that way would pass a caller that wants none without having read
# the log. A msg holding a quote or a backslash is refused: the log escapes
# them, and the quoting below could not carry them.
worker_msg_cnt() { # <msg>
	local n
	case "$1" in
	'' | *[\'\"\\]*) die "worker_msg_cnt cannot match the msg '$1'" ;;
	esac
	n=$(ssh_cp "grep -cF '\"msg\":\"$1\"' $(worker_log) || [ \$? -eq 1 ]") ||
		die "cannot count the '$1' records in $(worker_log) on $CP_IP"
	case "$n" in
	'' | *[!0-9]*) die "the worker log's '$1' count read '$n'" ;;
	esac
	echo "$n"
}

# worker_demotion_unsynced_cnt counts the worker's `sp demotion unsynced`
# records whose cntlr_ids name <cntlr id>: a fan-out that demoted that cntlr
# held its sides for the demotion's whole wait, common.DemotionHoldTimeout,
# because the cntlr never reported it applied (dnv-worker.md RW22). Fatal on
# a log it cannot read, as worker_failover_cnt is.
worker_demotion_unsynced_cnt() { # <cntlr id>
	local lines n
	lines=$(ssh_cp "grep -F '\"msg\":\"sp demotion unsynced\"' \
		$(worker_log) || [ \$? -eq 1 ]") ||
		die "cannot read the demotion records in $(worker_log) on $CP_IP"
	if [ -z "$lines" ]; then
		echo 0
		return 0
	fi
	n=$(printf '%s\n' "$lines" | "$JQ" -R -r \
		"fromjson? // empty | select([.cntlr_ids[]? | select(. == $1)] | length > 0) | .revision" |
		grep -c . || true)
	echo "${n:-0}"
}

# worker_log_mark prints how many lines the worker's log holds now: the mark
# worker_grp_reaction_cnt and worker_rep_started read after, so that a step's
# count holds only the records written since its own baseline, never what the
# log held before it.
# Fatal on a log it cannot read, as worker_failover_cnt is.
worker_log_mark() {
	local n
	n=$(ssh_cp "wc -l < $(worker_log)") ||
		die "cannot count the lines of $(worker_log) on $CP_IP"
	case "$n" in
	'' | *[!0-9]*) die "the worker log's line count read '$n'" ;;
	esac
	echo "$n"
}

# react_primary_moved is AR5's whole observable: EXACTLY one cntlr is primary
# and it is not the one whose agent was killed. The old record is deliberately
# not required to be gone — AR5 rewrites the two cntlr records (model.Failover:
# both `primary` flags and both `settling` flags) and bumps SpRev, and nothing
# of the record itself goes away; its disappearance is AR7's signature.
react_primary_moved() { # <old cntlr id>
	local prim ids i id isprim sig
	if ! ctl_try sp get; then
		return 1
	fi
	prim=$(jq_of "$CTL_OUT" '[.cntlr_list[] | select(.primary)] | length')
	case "$prim" in
	'' | *[!0-9]*) return 1 ;;
	esac
	ids=$(jq_of "$CTL_OUT" '.sp_conf.cntlr_id_list | length')
	case "$ids" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$ids" = "$(jq_of "$CTL_OUT" '.cntlr_list | length')" ] || return 1
	sig="$prim primary cntlr(s) among $ids"
	if [ "$sig" != "$REACT_ROLE_LAST" ]; then
		REACT_ROLE_LAST=$sig
		log "  $SP: $sig"
	fi
	[ "$prim" = 1 ] || return 1
	for ((i = 0; i < ids; i++)); do
		isprim=$(jq_of "$CTL_OUT" ".cntlr_list[$i].primary")
		[ "$isprim" = true ] || continue
		id=$(jq_of "$CTL_OUT" ".sp_conf.cntlr_id_list[$i]")
		if [ "$id" = "$1" ]; then
			return 1
		fi
		return 0
	done
	return 1
}

# react_new_primary_ready is step 3's rebuild wait: primary_stack_ready, which
# follows the role, plus the one thing this case cannot do with a move, plus
# the worker's own word that the promotion completed.
#
# WHY IT IS NOT cntlr_full_ready. The rebuild is a whole stack on a node that had
# only legs — the WAIT_BUILD comment's piece of work — and a CN doing that
# work holds the reads of its cntlr off behind its converge, so the
# observation its rounds answer from grows older than the worker's bound and
# its err_epoch gets stamped (dnv-worker.md HL7). The
# elected cntlr is SETTLING for all of it (dnv-worker.md HL2: a promoted primary
# settles at its first clean report as primary that shows its stack built),
# and AR5 holds a settling primary to cntlr_unhealthy — $THR_REACT_CNTLR
# seconds here — rather than to primary_unhealthy ($THR_REACT_PRIMARY).
# Meanwhile AR7 has minted the replacement on an idle
# CN with err_epoch 0, which is all failoverEligible (worker/reaction.go)
# asks for, so AR5 has a candidate again and can move the
# role off the cntlr it just elected. Pinned to that cntlr, the wait would then
# be comparing a STANDBY against $SLICE_CNT pools and $SP_GRP_TOTAL groups —
# rows the cn role says a standby never has — and would spend its whole
# WAIT_BUILD before dying about a node doing exactly what a standby should.
#
# WHY IT DIES INSTEAD OF FOLLOWING THE MOVE, which is where it parts company
# with setup. Setup does not care which cntlr builds the stack, so it waits for
# the new one. Step 4 does care: it is written about the cntlr AR5 elected here
# — it resolves the replacement as "the cntlr that is neither this one nor the
# dead one" and asserts the replacement is a standby — and after a second AR5
# neither sentence is true of the tree's correct behaviour. So the run stops
# here, in seconds, naming what happened, instead of timing out in twenty minutes
# and then failing step 4 on an assertion that has become a false statement.
#
# WHY IT ALSO WAITS FOR settling false. A built stack is the
# agent's report; `settling` false in `sp get` is the worker's statement that it
# saw this cntlr clean as primary, its stack built, at the revision it drives,
# which is what ends the cntlr_unhealthy hold above. The field is a literal
# false, never absent: dnvctl marshals with EmitUnpopulated
# (ctl/render_test.go). The entry is indexed the way react_primary_moved does
# it, cntlr_list[i] being the cntlr whose id is sp_conf.cntlr_id_list[i].
react_new_primary_ready() { # <the cntlr AR5 elected>
	local rc=0 settling sig
	primary_stack_ready || rc=1
	# PRIMARY_WAIT_ID is empty until a poll has read a judgeable reply, and
	# primary_stack_ready has already logged the move itself.
	if [ -n "$PRIMARY_WAIT_ID" ] && [ "$PRIMARY_WAIT_ID" != "$1" ]; then
		die "AR5 fired a SECOND time while cntlr $1 was rebuilding the stack:" \
			"the primary is cntlr $PRIMARY_WAIT_ID now. That is legal —" \
			"AR7's replacement is healthy, so it is a failover candidate" \
			"(failoverEligible), and the rebuild kept cntlr $1 unhealthy past" \
			"the ${THR_CNTLR}s cntlr_unhealthy AR5 holds a settling primary to" \
			"(or, once it had settled, the ${THR_PRIMARY}s primary_unhealthy)" \
			"of the $THR_SET set ($THR). But step 4 is written about cntlr $1," \
			"so this case cannot judge AR7 after it. Re-run react; if it" \
			"repeats, the CN cannot build this shape inside" \
			"cntlr_unhealthy at all."
	fi
	[ "$rc" = 0 ] || return 1
	# $CTL_OUT is the elected cntlr's inspect reply by now, so the sp is read
	# again for its record.
	if ! ctl_try sp get; then
		return 1
	fi
	settling=$(jq_of "$CTL_OUT" \
		"[.sp_conf.cntlr_id_list, [.cntlr_list[].settling]]
		 | transpose | map(select(.[0] == \"$1\") | .[1]) | first")
	sig="cntlr $1: stack built, settling $settling"
	if [ "$sig" != "$REACT_SETTLE_LAST" ]; then
		REACT_SETTLE_LAST=$sig
		log "  $sig"
	fi
	[ "$settling" = false ]
}

# react_leg_alone is the disk-node rule of react steps 5 to 9 and of copy
# step 5, read from $SP_JSON: leg <i> of slice 0's first data group's leg_list
# has exactly one side, and that side's disk node carries no other side of
# the sp's legs (SP_SIDE_PATH). Killing that disk node then takes down
# exactly the one leg the step names. `sp get` leaves out two kinds of side:
# a repair's new leg, which every cntlr connects, and a retired leg's side,
# which no cntlr connects (architecture.md, Repair). The react steps first
# wait until the pool holds no repair (react_wait_no_repair) and apply the
# rule only while it holds none, before the worker's repair a step makes or
# once it is finished, so only retired sides are left out, and
# a retired side on the node moves nothing a step asserts; react_leg_repair
# says what a second side there would do, and copy_repair why its pool has
# no side `sp get` leaves out.
react_leg_alone() { # <i>
	local saddr hits
	if [ "$(sp_field "$COPY_GRP0.leg_list[$1].side_list | length")" != 1 ]; then
		return 1
	fi
	saddr=$(sp_field "$COPY_GRP0.leg_list[$1].side_list[0].addr_port")
	hits=$(sp_field "[$SP_SIDE_PATH | select(.addr_port == \"$saddr\")] | length")
	[ "$hits" = 1 ]
}

# react_kill_dn takes one dn instance down on both planes, which is what a
# dead DN VM looks like (see the header): the agent first, by its pid file
# (E2E8), then the instance's nvmet port, which is what takes the DATA path
# away — nvmet objects outlive their agent, so without it the primary's leg
# probe would keep succeeding and Leg.err_epoch would stay 0. The agent goes
# first, as a live agent puts its port back at its next converge,
# which is what react_return_dn relies on. React steps 5, 7, 8
# and 9 and copy steps 5 and 6 call it; react step 6 calls its two halves,
# react_stop_dn_agent and react_drop_dn_port, each over all of its disk nodes
# in turn (see step 6's header).
react_kill_dn() { # <v> <k>
	react_stop_dn_agent "$1" "$2"
	react_drop_dn_port "$1" "$2"
}

# react_stop_dn_agent stops one dn instance's agent by its pid file (E2E8)
# and checks that it is gone. [secs] is how long kill_pidfile waits after
# SIGTERM before it sends SIGKILL, stop_dn_instance's own default when it is
# left out. A SIGTERM alone does not make the worker's rounds fail at once:
# the agent's gRPC server drains (Serve (agent/agent.go)) and answers the
# worker's open check streams from its last observation for at most
# common.AgentStopGrace, about a second, and then ends every stream and exits
# (dnagent.md, Bootstrap and lifecycle). A SIGKILL breaks the streams, and
# with them the rounds, the moment it lands. SIGCONT and SIGTERM still go
# first whatever [secs] is (kill_pidfile).
react_stop_dn_agent() { # <v> <k> [secs]
	local out
	out=$(stop_dn_instance "$@") ||
		die "dn$1 instance $2: kill_pidfile failed"
	printf '%s\n' "$out" >&2
	case "$out" in
	*STILL_RUNNING*)
		die "dn$1 instance $2 survived SIGKILL: $out"
		;;
	esac
	out=$(helper_dn "$1" alive "$(dn_pid_file "$2")") ||
		die "dn$1: the alive verb failed"
	assert_eq "$out" dead "dn$1 instance $2's agent after the kill"
}

# react_drop_dn_port removes one dn instance's nvmet port, whose agent
# react_stop_dn_agent has stopped, and checks that the port was removed with
# nothing refused or stuck.
react_drop_dn_port() { # <v> <k>
	local out hits
	out=$(helper_dn "$1" port_drop "$(dn_port_id "$2")") ||
		die "dn$1: the port_drop verb failed"
	printf '%s\n' "$out" >&2
	hits=$(printf '%s\n' "$out" | grep -cF -e REFUSED -e STUCK || true)
	assert_eq "$hits" 0 \
		"port_drop refused or could not remove nvmet port $(dn_port_id "$2")"
	hits=$(printf '%s\n' "$out" | grep -cF " removed " || true)
	assert_ne "$hits" 0 \
		"port_drop removed the nvmet port of the instance it was told to"
}

# react_return_dn brings back a dn instance react_kill_dn, or its two halves,
# took down.
# start_dn_instance reuses the backing file and its loop device, so the data
# is still there, and the agent recreates its own nvmet port, which is checked
# by the port's id.
react_return_dn() { # <v> <k>
	start_dn_instance "$1" "$2"
	wait_until "$WAIT_PROVISION" \
		"dn$1 instance $2 to report disk, header, port and store OK again" \
		dn_node_ready "$1" "$2"
	assert_field "$CTL_OUT" '.dn_info.port_info.res_name' \
		"$(dn_port_id "$2")" \
		"the restarted agent recreated its OWN nvmet port, not ports/1"
}

# worker_reaction_kind_cnt counts the worker's `reaction applied` records
# after line <mark> (worker_log_mark) whose kind is <kind>. Fatal on a log it
# cannot read, as worker_failover_cnt is.
worker_reaction_kind_cnt() { # <mark> <kind>
	local n
	case "$2" in
	'' | *[!a-z_]*) die "worker_reaction_kind_cnt cannot match the kind '$2'" ;;
	esac
	n=$(ssh_cp "tail -n +$(($1 + 1)) $(worker_log) |
		grep -c '\"msg\":\"reaction applied\".*\"kind\":\"$2\"' ||
		[ \$? -eq 1 ]") ||
		die "cannot count the '$2' reactions in $(worker_log) on $CP_IP"
	case "$n" in
	'' | *[!0-9]*) die "the worker log's '$2' count read '$n'" ;;
	esac
	echo "$n"
}

# react_mc_path_is is true once cn<v>'s path to <traddr>:<trsvcid> of the
# leg subsystem <nqn> reads the controller state <want>, as path_field reads
# it: live, connecting, or none for no such path. The state is logged as it
# changes.
react_mc_path_is() { # <v> <nqn> <traddr> <trsvcid> <want>
	local st sig
	st=$(cn_path_field "$1" "$2" "$3" "$4" State)
	sig="cn$1's path to $3:$4 reads ${st:-unread}"
	if [ "$sig" != "$REACT_MC_LAST" ]; then
		REACT_MC_LAST=$sig
		log "  $sig"
	fi
	[ "$st" = "$5" ]
}

# obs_fresh <key> <cntlr id> <obs time> is true once a reply's observation
# is certain to have been read after the first call for that cntlr since
# obs_fresh_reset <key>: the third distinct observation time it is shown. The
# first is the observation the cntlr held at that call, read before it; the
# second ended after it but may have begun before; the third began after the
# second ended, as a cntlr's reads and converges run one at a time and its
# observation times only increase (dnagent.md SH11, SH28, SH29). A reply with
# no observation time, or with no cntlr id, is never fresh and leaves the
# count as it is, and another cntlr starts the count again. Each caller keeps
# a count of its own under its <key>, in the globals OBS_FRESH_CNTLR_<key>,
# OBS_FRESH_FIRST_<key> and OBS_FRESH_NEXT_<key>.
obs_fresh() { # <key> <cntlr id> <obs time>
	local c="OBS_FRESH_CNTLR_$1" f="OBS_FRESH_FIRST_$1" n="OBS_FRESH_NEXT_$1"
	[ -n "$2" ] || return 1
	case "$3" in
	'' | null) return 1 ;;
	esac
	if [ "$2" != "${!c:-}" ]; then
		printf -v "$c" '%s' "$2"
		printf -v "$f" '%s' "$3"
		printf -v "$n" '%s' ""
		return 1
	fi
	[ "$3" != "${!f:-}" ] || return 1
	if [ -z "${!n:-}" ]; then
		printf -v "$n" '%s' "$3"
		return 1
	fi
	[ "$3" != "${!n}" ]
}

# obs_fresh_reset <key> starts <key>'s count of obs_fresh again: the next
# call is its first.
obs_fresh_reset() { # <key>
	printf -v "OBS_FRESH_CNTLR_$1" '%s' ""
	printf -v "OBS_FRESH_FIRST_$1" '%s' ""
	printf -v "OBS_FRESH_NEXT_$1" '%s' ""
}

# react_gcut_reading <pool line> <fresh yes|no> [<status> <details>]... prints
# what one reading of the primary says of a cut: "needs_check" for a pool
# that reads needs_check, in any reading; "back" for a reading made after the
# writer ended (fresh) whose groups all read clean (status_array_fault, the
# whole flag taken as true) and none write-pending, as md then still holds a
# write back until its superblocks are written; "wait" otherwise.
react_gcut_reading() {
	local pool=$1 fresh=$2 st det
	shift 2
	case "$pool" in
	*needs_check*)
		echo needs_check
		return 0
		;;
	esac
	if [ "$fresh" != yes ]; then
		echo wait
		return 0
	fi
	while [ $# -ge 2 ]; do
		st=$1 det=$2
		shift 2
		if [ -n "$(status_array_fault "$st" "$det" true)" ]; then
			echo wait
			return 0
		fi
		case "${det%%,*}" in
		write-pending)
			echo wait
			return 0
			;;
		esac
	done
	echo back
}

# react_guest_rebooted is the new boot: the guest answers ssh, and its boot
# id is not the one power_reset printed.
react_guest_rebooted() { # <v> <old boot id>
	local boot
	boot=$(ssh_cn "$1" "cat /proc/sys/kernel/random/boot_id") || return 1
	[ -n "$boot" ] && [ "$boot" != "$2" ]
}

# ---------------------------------------------------------------------------
# Case: cutoff — a primary cut off from the control plane, as a host that
# follows the discovery log sees it (e2e_integtest.md, The cases, cutoff)
# (the rest of this section is in integtest/e2e/cutoff.sh)
# ---------------------------------------------------------------------------

# cntlr_field_of reads one field of the cntlr whose id is <cntlr id> out of an
# `sp get` reply, through the pairing sp_read_roles rests on (loadCntlrs
# (gateway/alloc.go)): position i of cntlr_list is the cntlr whose id is
# sp_conf.cntlr_id_list[i]. It answers `null` when no cntlr has that id.
cntlr_field_of() { # <sp get reply> <cntlr id> <field>
	jq_of "$1" "[.sp_conf.cntlr_id_list, [.cntlr_list[].$3]] | transpose
		| map(select(.[0] == \"$2\") | .[1]) | first"
}

cntlr_field_is() { # <cntlr id> <field> <want>
	local got sig
	if ! ctl_try sp get; then
		return 1
	fi
	got=$(cntlr_field_of "$CTL_OUT" "$1" "$2")
	sig="cntlr $1: $2 $got"
	if [ "$sig" != "$CNTLR_FIELD_LAST" ]; then
		CNTLR_FIELD_LAST=$sig
		log "  $sig"
	fi
	[ "$got" = "$3" ]
}

# cut_wloop_read fills the CUT_* loop summary from host0's wloop_stat verb, in
# the PARENT shell, and answers false on an answer it cannot parse — a poll's
# failed ssh is one more poll, not a verdict.
cut_wloop_read() {
	local out first kv
	out=$(helper_host 0 wloop_stat) || return 1
	first=$(printf '%s\n' "$out" | sed -n 1p)
	case "$first" in
	ok=*) ;;
	*) return 1 ;;
	esac
	CUT_WLOOP_OUT=$out
	for kv in $first; do
		case "$kv" in
		ok=*) CUT_OK=${kv#ok=} ;;
		fail=*) CUT_FAIL=${kv#fail=} ;;
		max_write_ms=*) CUT_MAX_MS=${kv#max_write_ms=} ;;
		idle_ms=*) CUT_IDLE_MS=${kv#idle_ms=} ;;
		running=*) CUT_RUNNING=${kv#running=} ;;
		esac
	done
	case "$CUT_OK$CUT_FAIL$CUT_MAX_MS" in
	'' | *[!0-9]*) return 1 ;;
	esac
	return 0
}

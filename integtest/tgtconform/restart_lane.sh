#!/usr/bin/env bash
#
# restart_lane.sh — a restart step of the conformance suite on the lane: the
# dnv_tgt of a role ended, by SIGKILL or by SIGTERM, and started again as
# run_lane.sh started it.
#
#   restart_lane.sh ENVFILE ROLE kill|term
#
# The conformance driver runs it as root on the lane (its -restart-cmd).
# ENVFILE, which run_lane.sh writes for a build, holds for each role (DN_,
# CN_) what lane_tgt_start gave the start script: STAGE, BIN, DIR, NAME, CFG,
# MASK and MEM. DIR also holds start.sh and wait.sh, run_lane.sh's copies of
# integtest/lanelib.sh's LANE_START_SCRIPT and LANE_WAIT_SCRIPT.
#
# It reads the pid of DIR/NAME.pid and signals it only while that pid runs
# BIN (as the stop script of lanelib.sh checks); waits until the process is
# gone (30 s after SIGKILL, 60 s after SIGTERM; a process the SIGTERM did
# not end gets SIGKILL, as the stop script does, and 10 s more to end) and
# for its exit status in DIR/NAME.rc; removes what a killed SPDK process
# leaves (its socket and socket lock, its hugepage, shared memory and DPDK
# runtime files); starts the process again with start.sh, which keeps
# DIR/NAME.log and writes DIR/NAME.pid and .rc anew, so that lane_tgt_stop at
# the build's end judges the last instance; and waits with wait.sh until its
# framework_wait_init answers, for at most 90 s and within 170 s of its own
# start. A killed instance's exit status is not judged.
#
# Exit status 0 once the new process serves its socket; 1 when the pid does
# not run BIN (nothing is signalled or started), when the process does not
# end on SIGKILL or record its exit status in time (nothing is started), when
# a SIGTERM does not end the process or its exit status is not 0 (the process
# is started again all the same), or when the start fails; 2 on wrong use.
set -u

PROG=restart_lane.sh
say() { printf '%s: %s\n' "$PROG" "$*"; }
die() {
	printf '%s: ERROR: %s\n' "$PROG" "$*" >&2
	exit 1
}

(($# == 3)) || { echo "usage: $PROG ENVFILE dn|cn kill|term" >&2; exit 2; }
envfile=$1 role=$2 mode=$3
case "$role" in
dn | cn) ;;
*) echo "$PROG: role '$role', want dn or cn" >&2; exit 2 ;;
esac
case "$mode" in
kill) sig=KILL gone_s=30 ;;
term) sig=TERM gone_s=60 ;;
*) echo "$PROG: mode '$mode', want kill or term" >&2; exit 2 ;;
esac
[[ -r $envfile ]] || { echo "$PROG: no env file $envfile" >&2; exit 2; }
[[ -e /etc/dnv-test-vm ]] || die "no marker /etc/dnv-test-vm"

# shellcheck disable=SC1090 # run_lane.sh writes it
. "$envfile"
pre=${role^^}_
for k in STAGE BIN DIR NAME CFG MASK MEM; do
	v=$pre$k
	[[ -n ${!v:-} ]] || { echo "$PROG: $envfile sets no $v" >&2; exit 2; }
	printf -v "$k" '%s' "${!v}"
done

pid=$(cat "$DIR/$NAME.pid" 2> /dev/null) || die "$NAME: no pid file"
[[ $pid =~ ^[0-9]+$ ]] || die "$NAME: the pid file holds '$pid'"
real=$(readlink -f "$BIN")
ours() {
	local exe
	exe=$(readlink "/proc/$pid/exe" 2> /dev/null) || return 1
	exe=${exe% (deleted)}
	[[ $exe == "$real" || $exe == "$BIN" ]]
}
ours || die "$NAME: pid $pid does not run $BIN: nothing signalled, nothing started"

kill -"$sig" "$pid" || die "$NAME: kill -$sig $pid failed"
end=$((SECONDS + gone_s))
while ours && ((SECONDS < end)); do sleep 0.2; done
bad=
if ours; then
	[[ $mode == term ]] || die "$NAME: pid $pid still runs $gone_s s after SIGKILL"
	# A SIGTERM the process did not end on: SIGKILL, as the stop script of
	# lanelib.sh does, and a start all the same, so that the suite's other
	# scripts run.
	bad="$NAME: pid $pid still ran $gone_s s after SIGTERM: SIGKILL"
	say "$bad"
	sig=KILL
	kill -KILL "$pid"
	end=$((SECONDS + 10))
	while ours && ((SECONDS < end)); do sleep 0.2; done
	ours && die "$NAME: pid $pid still runs 10 s after SIGKILL: nothing started"
fi
end=$((SECONDS + 10))
while [[ ! -s $DIR/$NAME.rc ]] && ((SECONDS < end)); do sleep 0.2; done
status=$(cat "$DIR/$NAME.rc" 2> /dev/null)
[[ -n $status ]] || die "$NAME: pid $pid ended, but no exit status was recorded"
if [[ -z $bad && $mode == term && $status != 0 ]]; then
	bad="$NAME: pid $pid exited with status $status after SIGTERM, want 0"
fi
say "$NAME: pid $pid ended by SIG$sig, exit status $status"

# What SPDK leaves of a process that did not clean up: its socket and the
# socket's lock, and its hugepage, shared memory and DPDK runtime files,
# which hold their pages until removed.
rm -f "$DIR/$NAME.sock" "$DIR/$NAME.sock.lock" /dev/hugepages/spdk_pid"$pid"map_* \
	/dev/shm/*_trace.pid"$pid" /dev/shm/spdk_pid"$pid"*
rm -rf /var/run/dpdk/spdk_pid"$pid"

npid=$(bash "$DIR/start.sh" "$STAGE" "$BIN" "$DIR" "$NAME" "$CFG" "$MASK" "$MEM") ||
	die "$NAME: the start failed"
# The start-up wait takes what is left of 170 s, at most 90 s, so that the
# helper ends within the driver's bound on a restart (180 s).
tmo=$((170 - SECONDS))
((tmo <= 90)) || tmo=90
bash "$DIR/wait.sh" "$DIR" "$NAME" "$tmo" || die "$NAME: pid $npid did not start"
say "$NAME: started again, pid $npid"
[[ -z $bad ]] || die "$bad"
exit 0

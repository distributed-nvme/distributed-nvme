#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Runs ON THE TEST VM, as root: the wrapper every suite of scripts/vm-run.sh goes through. It lives
# in a deployed stage (<stage>/dnv/scripts/vm/run.sh) and runs COMMAND from the stage root.
#
#   run.sh --run-dir DIR [--timeout SECONDS] [--env NAME=VALUE]... [--dnvtest-logs] -- COMMAND [ARG...]
#
#   --run-dir DIR     this run's directory on the VM: SPDK's output_dir (DIR/output), the mirror
#                     harness's results (DIR/harness), the blobstore logs (DIR/dnvtest-logs)
#   --timeout S       stop COMMAND (and everything in its process group) after S seconds; 0 = never
#   --env NAME=VALUE  an extra variable for COMMAND (for example ROUNDS=5)
#   --dnvtest-logs    the F-suite's logs: empty /var/lib/dnvtest/logs before, copy it to
#                     DIR/dnvtest-logs after
#
# Refuses to run on a machine without the test-VM marker /etc/dnv-test-vm. Environment given to
# COMMAND (the mirror harness reads the DNV_* paths; SPDK's test framework reads output_dir):
#   output_dir        DIR/output
#   DNV_TGT           <stage>/build/bin/dnv_tgt
#   DNV_MUTANTS_DIR   <stage>/dnv/build/mutants
#   DNV_LIB_DIR       <stage>/build/lib (the build host's sanitizer runtimes) [:<stage>/dnv/extra-lib]
#   DNV_SPDK_SETUP    <stage>/scripts/setup.sh
#   DNV_RESULTS_DIR   DIR/harness
#   LD_LIBRARY_PATH   DNV_LIB_DIR in front of the inherited value
#   PATH              plus /usr/sbin and /sbin
# Exit status: COMMAND's (124 when the timeout stopped it), 1 when refused, 2 on wrong arguments.
set -uo pipefail

MARKER=/etc/dnv-test-vm
if [[ ! -e $MARKER ]]; then
	echo "dnv-run: refusing to run: $MARKER is missing, so this machine is not a dnv test VM. SPDK runs only on a test VM prepared with scripts/vm-setup.sh, never on a build host." >&2
	exit 1
fi

run_dir=
tmo=0
dnvtest_logs=0
extra_env=()
while (($#)); do
	case "$1" in
	--run-dir) run_dir=${2:-}; shift ;;
	--timeout) tmo=${2:-}; shift ;;
	--env)
		[[ ${2:-} =~ ^[A-Za-z_][A-Za-z0-9_]*= ]] || { echo "dnv-run: --env wants NAME=VALUE (got '${2:-}')" >&2; exit 2; }
		extra_env+=("$2")
		shift
		;;
	--dnvtest-logs) dnvtest_logs=1 ;;
	--) shift; break ;;
	-h | --help) awk 'NR >= 5 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0"; exit 0 ;;
	*) echo "dnv-run: unknown argument $1" >&2; exit 2 ;;
	esac
	shift
done
(($#)) || { echo "dnv-run: no command given (... -- COMMAND)" >&2; exit 2; }
[[ $run_dir == /*/* ]] || { echo "dnv-run: --run-dir must be an absolute directory" >&2; exit 2; }
[[ $tmo =~ ^[0-9]+$ ]] || { echo "dnv-run: --timeout must be a number of seconds" >&2; exit 2; }
((EUID == 0)) || { echo "dnv-run: run as root (vm-run.sh uses sudo)" >&2; exit 2; }

stage=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd -P)
[[ -f $stage/dnv/stage.env ]] || { echo "dnv-run: $stage is not a deployed stage (no dnv/stage.env)" >&2; exit 2; }

mkdir -p "$run_dir/output" "$run_dir/harness"
# vm-run.sh stops a run it was interrupted in by sending TERM to this pid
echo $$ > "$run_dir/wrapper.pid"
export output_dir=$run_dir/output
export DNV_TGT=$stage/build/bin/dnv_tgt
export DNV_MUTANTS_DIR=$stage/dnv/build/mutants
DNV_LIB_DIR=$stage/build/lib
[[ -d $stage/dnv/extra-lib ]] && DNV_LIB_DIR=$DNV_LIB_DIR:$stage/dnv/extra-lib
export DNV_LIB_DIR
export DNV_SPDK_SETUP=$stage/scripts/setup.sh
export DNV_RESULTS_DIR=$run_dir/harness
export LD_LIBRARY_PATH=$DNV_LIB_DIR${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}
export PATH=$PATH:/usr/sbin:/sbin
export PYTHONDONTWRITEBYTECODE=1
for e in "${extra_env[@]}"; do export "${e?}"; done

if ((dnvtest_logs)); then
	rm -rf /var/lib/dnvtest/logs
	mkdir -p /var/lib/dnvtest
fi

start=$(date +%s)
echo "dnv-run: $(date -Is) stage $(sed -n 's/^DNV_STAGE_NAME=//p' "$stage/dnv/stage.env"): $(cat "$stage/DNV_SOURCE" 2> /dev/null)"
desc="dnv-run: command: $*"
((${#extra_env[@]})) && desc+=" (env ${extra_env[*]})"
((tmo > 0)) && desc+=", timeout ${tmo}s"
echo "$desc"

# COMMAND runs in its own process group under timeout(1), which stops the whole group (the SPDK
# processes a test starts in the background included); timeout also gives COMMAND the default
# SIGINT action back, which a background job of a script would otherwise lack. A hang-up or a
# stop signal to this wrapper (the ssh session went away, or vm-run.sh was interrupted) is passed
# on to it.
cd "$stage" || exit 2
timeout -k 60 "$tmo" "$@" < /dev/null &
child=$!
trap 'kill -TERM "$child" 2> /dev/null' HUP INT TERM
while :; do
	wait "$child"
	rc=$?
	# wait returns early (> 128) when a trapped signal arrives; go on waiting for the child
	kill -0 "$child" 2> /dev/null || break
done
trap - HUP INT TERM

rm -f "$run_dir/wrapper.pid"
if ((dnvtest_logs)) && [[ -d /var/lib/dnvtest/logs ]]; then
	cp -a /var/lib/dnvtest/logs "$run_dir/dnvtest-logs"
fi
chmod -R a+rX "$run_dir" 2> /dev/null
note=
((rc == 124)) && note=" (stopped by the ${tmo}s timeout)"
echo "dnv-run: exit $rc after $(($(date +%s) - start)) s$note"
exit "$rc"

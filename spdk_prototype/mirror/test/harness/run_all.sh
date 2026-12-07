#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Run ON THE VM: the module tests (TEST_PLAN.md 4), then the NVMe-oF
# scenarios (TEST_PLAN.md 5). Results go to
# /home/yupeng/tasks/dnv/mirror/results/vm/<timestamp>/ and a summary table
# is printed at the end. Exit status 0 only if every test passed.
#
# Usage: run_all.sh [--repeat K] [--module-only | --nvmf-only]
#                   [--module-args "ARGS"] [--nvmf-args "ARGS"]
#   e.g. run_all.sh --repeat 3 --nvmf-args "--only primary_crash,deposed_primary"

set -uo pipefail

ROOT=/home/yupeng/tasks/dnv/mirror
H=$ROOT/test/harness
REPEAT=1
DO_MODULE=1
DO_NVMF=1
MOD_ARGS=""
NV_ARGS=""

usage() {
	sed -n '4,13p' "$0" | sed 's/^# \{0,1\}//'
}

while (($#)); do
	case $1 in
		--repeat)
			REPEAT=$2
			shift 2
			;;
		--module-only)
			DO_NVMF=0
			shift
			;;
		--nvmf-only)
			DO_MODULE=0
			shift
			;;
		--module-args)
			MOD_ARGS=$2
			shift 2
			;;
		--nvmf-args)
			NV_ARGS=$2
			shift 2
			;;
		-h | --help)
			usage
			exit 0
			;;
		*)
			echo "unknown option: $1" >&2
			usage >&2
			exit 2
			;;
	esac
done

[[ -x $ROOT/build/bin/dnv_tgt ]] || {
	echo "missing $ROOT/build/bin/dnv_tgt: run test/harness/vm_setup.sh on the desktop" >&2
	exit 1
}
free_hp=$(awk '/HugePages_Free/ { print $2 }' /proc/meminfo)
if ((free_hp == 0)); then
	echo "no free hugepages: run test/harness/vm_setup.sh on the desktop" >&2
	exit 1
fi

TS=$(date +%Y%m%d-%H%M%S)
RUN_DIR=$ROOT/results/vm/$TS
mkdir -p "$RUN_DIR"
SUDO=()
((EUID == 0)) || SUDO=(sudo -E)
PY=(env PYTHONDONTWRITEBYTECODE=1 python3 -B)

{
	echo "run:      $TS"
	echo "host:     $(hostname) $(uname -r), $(nproc) vCPU"
	echo "dnv_tgt:  $(ls -l --time-style=+%F_%T "$ROOT/build/bin/dnv_tgt" | awk '{print $5, $6}')"
	echo "hugepages free: $free_hp"
	echo "args:     repeat=$REPEAT module=$DO_MODULE ($MOD_ARGS) nvmf=$DO_NVMF ($NV_ARGS)"
} | tee "$RUN_DIR/info.txt"

rc=0
if ((DO_MODULE)); then
	echo "=== module tests ==="
	# shellcheck disable=SC2086 # MOD_ARGS is split on purpose
	"${SUDO[@]}" "${PY[@]}" "$H/test_module.py" --run-dir "$RUN_DIR/module" --repeat "$REPEAT" $MOD_ARGS \
		2>&1 | tee "$RUN_DIR/module.out"
	((PIPESTATUS[0] == 0)) || rc=1
fi
if ((DO_NVMF)); then
	echo "=== NVMe-oF scenarios ==="
	# shellcheck disable=SC2086 # NV_ARGS is split on purpose
	"${SUDO[@]}" "${PY[@]}" "$H/test_nvmf.py" --run-dir "$RUN_DIR/nvmf" --repeat "$REPEAT" $NV_ARGS \
		2>&1 | tee "$RUN_DIR/nvmf.out"
	((PIPESTATUS[0] == 0)) || rc=1
fi

"${SUDO[@]}" chown -R "$(id -u):$(id -g)" "$RUN_DIR"
echo ""
echo "=== summary ($RUN_DIR) ==="
"${PY[@]}" "$H/common.py" summarize "$RUN_DIR" | tee "$RUN_DIR/summary.txt"
((PIPESTATUS[0] == 0)) || rc=1
exit $rc

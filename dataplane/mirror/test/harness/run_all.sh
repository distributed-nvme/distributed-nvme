#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Run ON THE TEST VM: the module tests (TEST_PLAN.md 4), then the NVMe-oF
# scenarios (TEST_PLAN.md 5). Results go to <results>/<timestamp>/
# (<results>: DNV_RESULTS_DIR, default results/vm under the dnv root) and a
# summary table is printed at the end. Exit status 0 only if every test passed.
#
# Usage: run_all.sh [--repeat K] [--module-only | --nvmf-only]
#                   [--module-args "ARGS"] [--nvmf-args "ARGS"]
#   e.g. run_all.sh --repeat 3 --nvmf-args "--only primary_crash,deposed_primary"
#
# Paths come from common.py (repository or stage layout, DNV_* overrides;
# README.md "Paths"). Refuses to run without the marker /etc/dnv-test-vm;
# re-executes itself under sudo when not run as root (DNV_* passed on).

set -uo pipefail

H=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ARGS=("$@")
REPEAT=1
DO_MODULE=1
DO_NVMF=1
MOD_ARGS=""
NV_ARGS=""

usage() {
	sed -n '4,16p' "$0" | sed 's/^# \{0,1\}//'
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

if [[ ! -e /etc/dnv-test-vm ]]; then
	echo "refusing to start SPDK: /etc/dnv-test-vm does not exist, so this machine is not a dnv test VM." >&2
	echo "SPDK programs run only on a dedicated test VM reached by ssh, never on a build host. Prepare a VM" >&2
	echo "from the build host with scripts/vm-setup.sh (it writes the marker), then run the suites there." >&2
	exit 1
fi

# Root from here on, as common.ensure_root() does for the suites: a stage deployed by
# scripts/vm-run.sh belongs to root, so the login user cannot create the default results folder in
# it. sudo may drop the environment (Ubuntu 26.04's sudo ignores -E): DNV_* goes through env.
if ((EUID != 0)); then
	fwd=()
	for v in $(compgen -e -X '!DNV_*'); do fwd+=("$v=${!v}"); done
	echo "re-executing under sudo" >&2
	exec sudo -E env "${fwd[@]}" bash "$H/${BASH_SOURCE[0]##*/}" "${ARGS[@]}"
fi

PY=(env PYTHONDONTWRITEBYTECODE=1 python3 -B)
# DNV_TGT DNV_MUTANTS_DIR DNV_LIB_DIR DNV_SPDK_SETUP DNV_RESULTS_DIR DNV_ROOT DNV_STAGE_DIR DNV_BASE_DIR
# DNV_SOURCE_LINE, values quoted by common.py.
paths=$("${PY[@]}" "$H/common.py" paths) || {
	echo "cannot derive the harness paths ($H/common.py paths)" >&2
	exit 1
}
eval "$paths"
# Shown relative to the stage (the repository root) when inside it.
shown() {
	case $1 in
		"$DNV_BASE_DIR"/*) printf '%s\n' "${1#"$DNV_BASE_DIR"/}" ;;
		*) printf '%s\n' "$1" ;;
	esac
}

[[ -x $DNV_TGT ]] || {
	echo "missing $DNV_TGT: build it on the build host and deploy a dnv stage, or set DNV_TGT" >&2
	echo "(mirror/test/harness/README.md)" >&2
	exit 1
}
free_hp=$(awk '/HugePages_Free/ { print $2 }' /proc/meminfo)
if ((free_hp == 0)); then
	echo "no free hugepages: run scripts/vm-setup.sh on the build host (it reserves them), or here:" >&2
	echo "  sudo env HUGEMEM=4096 PCI_ALLOWED=none $DNV_SPDK_SETUP config" >&2
	exit 1
fi

TS=$(date +%Y%m%d-%H%M%S)
RUN_DIR=$DNV_RESULTS_DIR/$TS
mkdir -p "$RUN_DIR" || exit 1
SUDO=()
((EUID == 0)) || SUDO=(sudo -E)
# The suites run as root; sudo may drop the environment, so the resolved paths go through env.
PY_ROOT=(env "DNV_TGT=$DNV_TGT" "DNV_MUTANTS_DIR=$DNV_MUTANTS_DIR" "DNV_LIB_DIR=$DNV_LIB_DIR"
	"DNV_SPDK_SETUP=$DNV_SPDK_SETUP" "DNV_RESULTS_DIR=$DNV_RESULTS_DIR" "${PY[@]}")

echo "results:  $RUN_DIR"
{
	echo "run:      $TS"
	echo "source:   ${DNV_SOURCE_LINE:-repository layout (no DNV_SOURCE)}"
	echo "kernel:   $(uname -r), $(nproc) vCPU"
	echo "dnv_tgt:  $(shown "$DNV_TGT") $(ls -lL --time-style=+%F_%T "$DNV_TGT" | awk '{print $5, $6}')"
	echo "hugepages free: $free_hp"
	echo "args:     repeat=$REPEAT module=$DO_MODULE ($MOD_ARGS) nvmf=$DO_NVMF ($NV_ARGS)"
} | tee "$RUN_DIR/info.txt"

rc=0
if ((DO_MODULE)); then
	echo "=== module tests ==="
	# shellcheck disable=SC2086 # MOD_ARGS is split on purpose
	"${SUDO[@]}" "${PY_ROOT[@]}" "$H/test_module.py" --run-dir "$RUN_DIR/module" --repeat "$REPEAT" $MOD_ARGS \
		2>&1 | tee "$RUN_DIR/module.out"
	((PIPESTATUS[0] == 0)) || rc=1
fi
if ((DO_NVMF)); then
	echo "=== NVMe-oF scenarios ==="
	# shellcheck disable=SC2086 # NV_ARGS is split on purpose
	"${SUDO[@]}" "${PY_ROOT[@]}" "$H/test_nvmf.py" --run-dir "$RUN_DIR/nvmf" --repeat "$REPEAT" $NV_ARGS \
		2>&1 | tee "$RUN_DIR/nvmf.out"
	((PIPESTATUS[0] == 0)) || rc=1
fi

echo ""
echo "=== summary ($RUN_DIR) ==="
"${PY[@]}" "$H/common.py" summarize "$RUN_DIR" | tee "$RUN_DIR/summary.txt"
((PIPESTATUS[0] == 0)) || rc=1
# Hand the results to the user who ran this (the sudo caller when run as root through sudo, as the
# suites' common.chown_tree does), so that a later non-root rsync or cleanup can remove them.
"${SUDO[@]}" chown -R "${SUDO_UID:-$(id -u)}:${SUDO_GID:-$(id -g)}" "$RUN_DIR"
echo "results:  $RUN_DIR"
exit $rc

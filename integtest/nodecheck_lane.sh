#!/usr/bin/env bash
#
# nodecheck_lane.sh — the node check on the lane: `dnv-agent check dn` and
# `dnv-agent check cn` against each role's product dnv_tgt, started as its
# unit starts it, on a prepared lane, where every row must pass, and on an
# unprepared one, where both checks must fail on the hugepage pool.
# What it proves is dnagent.md CM5's (Integration test plan).
#
#   integtest/nodecheck_lane.sh [--no-stage] <ssh destination>
#
# It builds dnv-agent (the product build, CGO_ENABLED=0), stages the release
# variant (make -C dataplane VARIANT=release stage; --no-stage uses the stage
# as it is), whose product dnv_tgt is the program a release carries, deploys
# the stage, checks the lane and takes it (integtest/lanelib.sh). In a run
# folder there it lays the install kit out as a machine holds it: a settings
# folder etc/ with deploy/dnv/'s dnv-tgt-dn.json, dnv-tgt-dn.env,
# dnv-tgt-cn.json, dnv-tgt-cn.env and node.env as they are (a machine of both
# roles), and etc-dn/ and etc-cn/, each with its role's two files and
# node.env (a machine of one role). Then:
#
#   prepared    the node preparation, deploy/dnv/dnv-node-prep.sh run as its
#               unit runs it, with node.env's settings, sets the pool (after
#               lanelib's reservation, which drops the page cache and
#               compacts memory first); each role's dnv_tgt runs as
#               dnv-tgt@<role> starts it: the product program, in an
#               environment of the role's settings file alone, with --json
#               the role's start-up config, -r tgt.sock in a runtime folder
#               of the role's, and -m, -s and the PCI words of the settings
#               file. check dn (--disk a sparse image file, --disk-kind aio)
#               and check cn run as root with --tgt-socket the role's socket,
#               --tgt-binary the product program and --etc-dir each settings
#               folder of the role: each must exit 0 with the rows of its
#               role, every row ok, but a warning NC_LANE_WARN below explains
#               by the lane (none does today)
#   unprepared  both dnv_tgt stopped (each must exit 0 on SIGTERM, with no
#               sanitizer or failed-assert line in its log), SPDK's files of
#               them removed and the pool given back (0 pages); the same
#               checks must exit 1 with the hugepages row failed on the empty
#               pool ("0 x 2 MiB (0 MiB) reserved")
#
# Each check's rows are printed as "<level> <row>: <detail>", and its JSON
# report is kept as check-<phase>-<role>-<folder>.json among the logs. At the
# end, also when a step fails or a signal comes, lanelib.sh's release stops
# what runs, gives the pool back and checks that no SPDK process and no
# hugepage is left. The logs land in integtest/bin/lane/nodecheck_lane-<run>/.
#
# Needs go and python3 on this machine.
#
# Exit status: 0 when every check came out as above; 1 when one did not, when
# a step failed, when a dnv_tgt did not stop cleanly or when residue is left;
# 2 on wrong use; 75 when the lane stays in use by another run for
# DNV_LOCK_WAIT seconds.
set -euo pipefail
shopt -s inherit_errexit

LANE_PROG=nodecheck_lane.sh
LANE_SUITE=nodecheck_lane
LANE_STAGE_VARIANT=release
# The run needs no kernel NVMe host: the deploy's clean steps leave the
# kernel's controllers alone, which the lane's kernel shares with the build
# host.
LANE_KEEP_KERNEL_HOST=1
# shellcheck source=lanelib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lanelib.sh"

usage() {
	awk 'NR >= 3 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "$0" >&2
	exit 2
}

# The warnings the lane explains, one "<row>|<detail regex>|<why>" line
# each: a prepared check passes such a row as a warning, and says why. Empty
# today: the lane gives each row what a machine gives it.
NC_LANE_WARN=()

# The rows of each role's check, in order (dnagent.md CM5; an aio disk has no
# IOMMU or vfio-pci row).
declare -A NC_ROWS=(
	[dn]="dnv_tgt settings|hugepages|core mask|memlock limit|dnv_tgt binary|dnv_tgt process|transport caps|disk block size"
	[cn]="dnv_tgt settings|hugepages|core mask|memlock limit|dnv_tgt binary|dnv_tgt process|transport caps"
)

# The image file of the dn check's --disk, bytes (sparse).
NC_DISK_BYTES=$((1 << 30))

NC_FAILED=()

# nc_fail WHAT: a check that did not come out as it must; the run goes on to
# the next and fails at its end.
nc_fail() {
	NC_FAILED+=("$*")
	lane_say "FAIL: $*"
}

# ---------------------------------------------------------------------------
# The lane side, run as root
# ---------------------------------------------------------------------------

# The node preparation as dnv-node-prep.service runs it: the script with
# node.env's settings in an environment of its own. dir: the run folder.
NC_PREP_SCRIPT=$(
	cat << 'EOF'
set -u
dir=$1
[[ -e /etc/dnv-test-vm ]] || { echo "no marker /etc/dnv-test-vm" >&2; exit 1; }
cd / || exit 1
exec env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
	bash -c 'set -a; . "$1" || exit 1; set +a; exec bash "$2"' dnv-node-prep \
	"$dir/etc/node.env" "$dir/bin/dnv-node-prep.sh"
EOF
)

# A role's dnv_tgt as dnv-tgt@<role>.service starts it (Type=exec,
# EnvironmentFile=, RuntimeDirectory=, the working directory /): the
# settings file read into an environment of its own, the program started
# with --json <etc>/dnv-tgt-<role>.json -r <run>/tgt.sock -m
# ${DNV_TGT_CPUMASK} -s ${DNV_TGT_MEM_MB} $DNV_TGT_PCI, the last split into
# words. A supervisor, in a session of its own, writes its pid into
# <run>/tgt.pid, its output into <run>/tgt.log and its exit status into
# <run>/tgt.rc (lanelib.sh's files of a dnv_tgt). Prints the pid. run bin
# etc role.
NC_START_SCRIPT=$(
	cat << 'EOF'
set -u
run=$1 bin=$2 etc=$3 role=$4
[[ -e /etc/dnv-test-vm ]] || { echo "no marker /etc/dnv-test-vm" >&2; exit 1; }
[[ -x $bin ]] || { echo "no program $bin" >&2; exit 1; }
envf=$etc/dnv-tgt-$role.env cfg=$etc/dnv-tgt-$role.json
[[ -f $envf && -f $cfg ]] || { echo "no $envf or $cfg" >&2; exit 1; }
mkdir -p -m 0755 "$run" || exit 1
[[ ! -e $run/tgt.sock ]] || { echo "$run/tgt.sock exists" >&2; exit 1; }
mapfile -t vals < <(env -i bash -c 'set -a; . "$1" || exit 1
printf "%s\n%s\n%s\n" "$DNV_TGT_CPUMASK" "$DNV_TGT_MEM_MB" "$DNV_TGT_PCI"' settings "$envf")
((${#vals[@]} == 3)) || { echo "$envf: no DNV_TGT_CPUMASK, DNV_TGT_MEM_MB, DNV_TGT_PCI" >&2; exit 1; }
mask=${vals[0]} mem=${vals[1]} pci=${vals[2]}
read -r -a words <<< "$pci"
cmd=(env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
	RUNTIME_DIRECTORY="$run" DNV_TGT_CPUMASK="$mask" DNV_TGT_MEM_MB="$mem" DNV_TGT_PCI="$pci"
	"$bin" --json "$cfg" -r "$run/tgt.sock" -m "$mask" -s "$mem" "${words[@]}")
rm -f "$run/tgt.pid" "$run/tgt.rc"
printf '==== %s: %s\n' "$(date -Is)" "${cmd[*]}" >> "$run/tgt.log"
cd / || exit 1
# shellcheck disable=SC2016 # the supervisor's own script
setsid bash -c 'run=$1
shift
"$@" >> "$run/tgt.log" 2>&1 < /dev/null &
echo $! > "$run/tgt.pid"
wait $!
echo $? > "$run/tgt.rc"' nodecheck-supervisor "$run" "${cmd[@]}" > /dev/null 2>&1 < /dev/null &
end=$((SECONDS + 10))
while [[ ! -s $run/tgt.pid ]] && ((SECONDS < end)); do sleep 0.1; done
[[ -s $run/tgt.pid ]] || { echo "no pid within 10 s" >&2; exit 1; }
cat "$run/tgt.pid"
EOF
)

# The pool and what holds it, for the log: nr and free 2 MiB pages, and the
# hugepage files under /dev/hugepages.
NC_POOL_SCRIPT=$(
	cat << 'EOF'
d=/sys/kernel/mm/hugepages/hugepages-2048kB
printf 'nr %s free %s files %s\n' "$(cat $d/nr_hugepages)" "$(cat $d/free_hugepages)" \
	"$(find /dev/hugepages -maxdepth 1 -type f 2> /dev/null | wc -l)"
EOF
)

# ---------------------------------------------------------------------------
# Steps
# ---------------------------------------------------------------------------

# nc_kit: the run folder's files, laid out here first: bin/ (dnv-agent, the
# node preparation's script), etc/ (both roles), etc-dn/ and etc-cn/.
nc_kit() {
	local kit=$LANE_LOCAL/kit d=$LANE_ROOT/deploy/dnv r
	mkdir -p "$kit/bin" "$kit/etc" "$kit/etc-dn" "$kit/etc-cn"
	cp -p "$LANE_LOCAL/dnv-agent" "$d/dnv-node-prep.sh" "$kit/bin/"
	cp -p "$d/node.env" "$kit/etc/"
	for r in dn cn; do
		cp -p "$d/dnv-tgt-$r.json" "$d/dnv-tgt-$r.env" "$kit/etc/"
		cp -p "$d/dnv-tgt-$r.json" "$d/dnv-tgt-$r.env" "$d/node.env" "$kit/etc-$r/"
	done
	lane_copy "$LANE_DIR" "$kit/bin" "$kit/etc" "$kit/etc-dn" "$kit/etc-cn" ||
		lane_die "cannot copy the kit to the lane"
}

# nc_pool: the pool as it stands, for the log.
nc_pool() { lane_root_script "$NC_POOL_SCRIPT"; }

# nc_tgt_start ROLE: the role's dnv_tgt as its unit starts it, with the
# settings of the run folder's etc/; registered with lanelib as ROLE, so
# that the release stops it.
nc_tgt_start() {
	local role=$1 run=$LANE_DIR/run/dnv-tgt-$1 pid
	lane_say "start dnv_tgt of the $role role, as dnv-tgt@$role starts it"
	lane_tgt_register "$role" "$NC_BIN" "$run" tgt
	pid=$(lane_root_script "$NC_START_SCRIPT" "$run" "$NC_BIN" "$LANE_DIR/etc" "$role") ||
		lane_die "cannot start the $role role's dnv_tgt"
	lane_root_cmd "$LANE_WAIT_SCRIPT" "$run" tgt 90
	lane_wait "${LANE_CMD[@]}" || lane_die "the $role role's dnv_tgt did not start"
	lane_say "the $role role's dnv_tgt runs, pid $pid: $(lane_sudo head -n 1 "$run/tgt.log")"
}

# nc_tgt_stop ROLE: SIGTERM, then exit status 0 and no sanitizer or
# failed-assert line (lanelib's lane_tgt_stop); the socket gone, as the
# unit's runtime folder goes.
nc_tgt_stop() {
	lane_tgt_stop "$1" || nc_fail "the $1 role's dnv_tgt did not stop cleanly (above)"
	lane_sudo rm -f "$LANE_DIR/run/dnv-tgt-$1/tgt.sock"
}

# nc_check PHASE ROLE FOLDER: dnv-agent check ROLE as root against the
# role's socket, with --etc-dir the run folder's FOLDER; the report into
# LANE_LOCAL/check-PHASE-ROLE-FOLDER.json, its exit status into NC_RC.
nc_check() {
	local phase=$1 role=$2 folder=$3 args=() out
	out=$LANE_LOCAL/check-$phase-$role-$folder.json
	[[ $role == dn ]] && args=(--disk "$LANE_DIR/disk0.img" --disk-kind aio)
	lane_say "dnv-agent check $role --etc-dir $folder ($phase)"
	NC_RC=0
	lane_sudo "$LANE_DIR/bin/dnv-agent" check "$role" --output json \
		--tgt-socket "$LANE_DIR/run/dnv-tgt-$role/tgt.sock" --tgt-binary "$NC_BIN" \
		--etc-dir "$LANE_DIR/$folder" "${args[@]}" > "$out" 2> "$out.err" || NC_RC=$?
	if [[ -s $out.err ]]; then
		sed 's/^/  stderr: /' "$out.err"
	fi
	NC_REPORT=$out
}

# nc_judge MODE ROLE REPORT RC: the report printed, row by row, and judged:
# MODE prepared wants exit status 0 and every row ok but the lane's
# warnings; unprepared wants exit status 1 and the hugepages row failed on
# the empty pool. Prints the verdict's lines; exit status 1 when the report
# is not as it must be.
nc_judge() {
	local mode=$1 role=$2 report=$3 rc=$4
	python3 -I - "$mode" "$rc" "${NC_ROWS[$role]}" "$report" "${NC_LANE_WARN[@]}" << 'PY'
import json, re, sys

mode, rc, rows, path = sys.argv[1], int(sys.argv[2]), sys.argv[3].split("|"), sys.argv[4]
lane_warn = [w.split("|", 2) for w in sys.argv[5:]]
try:
    with open(path) as f:
        rep = json.load(f)
except (OSError, ValueError) as e:
    print(f"  no report: {e}")
    sys.exit(1)
bad = []
for r in rep.get("results", []):
    print(f"  {r['level']:<4} {r['name']}: {r['detail']}")
    if r.get("fix"):
        print(f"       fix: {r['fix']}")
names = [r["name"] for r in rep.get("results", [])]
print(f"  {rep.get('failures')} failures, {rep.get('warnings')} warnings, exit status {rc}")
if names != rows:
    bad.append(f"rows {names}, want {rows}")
if mode == "prepared":
    if rc != 0:
        bad.append(f"exit status {rc}, want 0")
    for r in rep.get("results", []):
        if r["level"] == "ok":
            continue
        why = None
        if r["level"] == "warn":
            for name, regex, reason in lane_warn:
                if r["name"] == name and re.search(regex, r["detail"]):
                    why = reason
        if why is None:
            bad.append(f"row {r['name']!r} is {r['level']}")
        else:
            print(f"  the lane explains the warning of {r['name']!r}: {why}")
else:
    if rc != 1:
        bad.append(f"exit status {rc}, want 1")
    hp = [r for r in rep.get("results", []) if r["name"] == "hugepages"]
    if not hp or hp[0]["level"] != "fail":
        bad.append("the hugepages row did not fail")
    elif not re.match(r"0 x 2 MiB \(0 MiB\) reserved", hp[0]["detail"]):
        bad.append(f"the hugepages row does not name the empty pool: {hp[0]['detail']!r}")
for b in bad:
    print(f"  WRONG: {b}")
sys.exit(1 if bad else 0)
PY
}

# nc_run PHASE ROLE FOLDER: nc_check, then nc_judge with PHASE as the mode.
nc_run() {
	nc_check "$@"
	nc_judge "$1" "$2" "$NC_REPORT" "$NC_RC" ||
		nc_fail "check $2 --etc-dir $3 on the $1 lane"
}

# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------

no_stage=0
while (($#)); do
	case "$1" in
	--no-stage) no_stage=1 ;;
	-h | --help) usage ;;
	-*) usage ;;
	*) break ;;
	esac
	shift
done
(($# == 1)) || usage
((no_stage)) && export LANE_NO_STAGE=1
command -v python3 > /dev/null || {
	echo "$LANE_PROG: python3 is needed on this machine" >&2
	exit 2
}

lane_init "$1"

lane_say "build dnv-agent (the product build)"
(cd "$LANE_ROOT" && CGO_ENABLED=0 go build -o "$LANE_LOCAL/dnv-agent" ./cmd/dnv-agent) ||
	lane_die "dnv-agent does not build"
want_pages=$(
	# shellcheck disable=SC1091
	. "$LANE_ROOT/deploy/dnv/node.env" && printf '%s\n' "$DNV_HUGEPAGES"
)
[[ $want_pages =~ ^[0-9]+$ ]] || lane_die "deploy/dnv/node.env: DNV_HUGEPAGES '$want_pages'"

lane_stage
lane_deploy
lane_lock
lane_check_stage
NC_BIN=$LANE_VM_STAGE/$LANE_PRODUCT_TGT_REL
lane_prepare
nc_kit
lane_sudo truncate -s "$NC_DISK_BYTES" "$LANE_DIR/disk0.img" || lane_die "no image file on the lane"

# --- prepared ----------------------------------------------------------------
lane_say "=== prepared: the pool of node.env ($want_pages pages), both roles' dnv_tgt"
lane_hugepages_reserve "$want_pages" "$want_pages"
lane_root_script "$NC_PREP_SCRIPT" "$LANE_DIR" || lane_die "the node preparation failed (above)"
lane_say "pool: $(nc_pool)"
nc_tgt_start dn
nc_tgt_start cn
lane_say "pool: $(nc_pool)"
nc_run prepared dn etc
nc_run prepared cn etc
nc_run prepared dn etc-dn
nc_run prepared cn etc-cn

# --- unprepared --------------------------------------------------------------
lane_say "=== unprepared: both dnv_tgt stopped, the pool given back"
nc_tgt_stop cn
nc_tgt_stop dn
lane_root_script "$LANE_CLEAN_SCRIPT" "$DNV_VM_DIR" > /dev/null || lane_die "the lane's clean step failed"
lane_hugepages_release > /dev/null || lane_die "the pool was not given back"
pool=$(nc_pool)
lane_say "pool: $pool"
[[ $pool == "nr 0 "* ]] || lane_die "the pool is not empty: $pool"
nc_run unprepared dn etc
nc_run unprepared cn etc
nc_run unprepared dn etc-dn
nc_run unprepared cn etc-cn

if ((${#NC_FAILED[@]})); then
	lane_say "FAILED: ${#NC_FAILED[@]} of 8 checks"
	printf '  %s\n' "${NC_FAILED[@]}"
	exit 1
fi
lane_say "PASSED: 8 checks"

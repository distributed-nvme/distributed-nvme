#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Print the commands of one AWS session of the performance kit (perf/aws/README.md).

It PRINTS commands and runs none: no process, no network, no AWS API, no file written (its unit
test checks that it imports no subprocess, socket or AWS module and calls nothing that could).
The commands are to be run one by one after the owner's go for the session (perf/aws/README.md,
section 2), each answer read before the next, each created id recorded in the run's resources.env
before the next step. Prices, the image and the account's facts are read again on the day.

    python3 perf/aws/aws_plan.py --run small1 --mode small --price-per-hour 0.686 \\
        --image-id <the image of the first session> --my-ipv4 <the build host's public IPv4> \\
        [--steps S1,S2,S3] [--self-terminate-test]
    python3 perf/aws/aws_plan.py --run rehearsal1 --mode rehearsal --price-per-hour 10.982 \\
        --image-id <the image of the first session> --my-ipv4 <...>
    python3 perf/aws/aws_plan.py --run measured1 --price-per-hour 10.982 --image-id <...> \\
        --my-ipv4 <...> --case-minutes raw=69,stock=51,...

The modes (--mode):
  small      an i4i.2xlarge (at most $1 an hour, a hard stop of at most 6 h; go A): the steps
             S1 to S7 of the small-instance sessions, any of them (--steps): S1 the guard rails
             and the launch, S2 the facts (perf/aws/facts.sh, with its trim test), S3 the setup
             role, the facts after it, the kernel release's packages and the preflight, S4 the
             kernel stack and the lane matrix twice on perf/layouts/aws-small.json, S5 the
             instance-store drive through userspace NVMe and the block-size adapter
             (perf/layouts/aws-small-drive.json: raw and dnv_legs1 twice, measure-unclean),
             handed back to the kernel after, S6 a reboot, S7 (--self-terminate-test) the
             machine's own stop at its deadline, the watchdog 10 minutes later
  rehearsal  the box (i4i.metal, 3 h planned, hard stop 3.5 h, cap $40; go B): the kernel phase
             on the measured and the rehearsal layouts (each saved on the box), the hand-over,
             pass 1 (the smoke's raw, stock and dnv_base at real sizes on the measured layout),
             pass 2 (every case of aws-reduced but the kernel's on perf/layouts/aws-rehearsal.json,
             in the measured run's runs), measure-unclean's short form, the drive-sanity figures
  measured   (default) the box (9 h planned, hard stop 10 h, cap $112; go C): aws-reduced on
             perf/layouts/aws-stage-a.json in order of value (K0, K1, the hand-over, S1 raw, the
             drive-sanity check, S2 to S5, S6 measure-unclean, S7 to S9; SPDK_RUNS below)
Before each run a time check (STOP unless the run's estimate, from the kit's matrix.plan or
--case-minutes, ends 30 minutes before the hard stop, and the planned end has not passed); after
each run the watchdog and the machine's timer are checked.

The guard rails: a key pair for this run only; a security group open only to the build host's
address (tcp 22 from <ipv4>/32, nothing else); tags Project, Run and ExpiresAt on the instance,
its volume and network interface, the group and the key pair; the launch tried with --dry-run
first, in the zones of the type's offerings one by one when a zone has no capacity (never another
type or region); two hard stops: the machine's own (user data: a unit at every boot schedules the
shutdown at the deadline, a systemd timer at the same deadline powers off as well, and
instance-initiated shutdown terminates), checked by the timer check after the first login, the
setup step, a reboot and every run; and a watchdog on the build host (started detached, its pid
and arguments checked after every run) that terminates the instance at the deadline, asking
again until AWS answers shutting-down or terminated; IMDSv2 required, no instance profile, an
encrypted gp3 root deleted on
termination, no Elastic IP, on demand, termination protection off; a known-hosts file of the
run's own; termination and the check that nothing is left (by the Run tag in the region, by the
Project tag in every enabled region, the watchdog stopped, the key file removed); the cost from
the launch and termination times and one Cost Explorer query a day later.
"""

import argparse
import os
import re
import shlex
import sys

PROJECT = 'dnv-perf'
REGION = 'us-east-1'
MODES = ('small', 'rehearsal', 'measured')
BOX_TYPE = 'i4i.metal'
SMALL_TYPES = ('i4i.2xlarge',)      # one instance-store drive of the box's family, under $1/h
SMALL_MAX_PRICE = 1.0               # go A: an instance of at most $1 an hour
# per mode: the go, default type, planned hours, hard stop, the longest hard stop the go
# covers, and the cap in dollars (None: go A's $10 is for every small session together;
# perf/aws/README.md, section 2). The rehearsal is planned at 3 h (section 9), so that
# measure-unclean, its last run, keeps its place: its planned end is then the time checks' 30
# minutes before the hard stop
MODE = {
    'small': {'go': 'A', 'type': 'i4i.2xlarge', 'hours': 3.0, 'hard_stop': 4.0, 'max_stop': 6.0,
              'cap': None},
    'rehearsal': {'go': 'B', 'type': BOX_TYPE, 'hours': 3.0, 'hard_stop': 3.5, 'max_stop': 3.5,
                  'cap': 40.0},
    'measured': {'go': 'C', 'type': BOX_TYPE, 'hours': 9.0, 'hard_stop': 10.0, 'max_stop': 10.0,
                 'cap': 112.0},
}
GO_A_TOTAL = 10.0
CEILING = 200.0                     # the ceiling of every go together (perf/aws/README.md,
                                    # section 2)
GP3_GB_MONTH = 0.08                 # gp3 $ per GB-month (to be checked)
IPV4_HOUR = 0.005                   # a public IPv4 address, $ per hour (to be checked)
CE_QUERY = 0.01                     # one Cost Explorer request
HOURS_MONTH = 730.0
SELF_STOP_WATCHDOG_S = 600          # S7: the watchdog 10 minutes after the machine's deadline
CLOCK_SKEW_S = 60                   # the most the build host's clock may differ from the machine's
# S7's reading of the stop: AWS's state from 2 minutes before the deadline to 5 minutes after it
# (the bar: "within 5 minutes"), every 10 s (describe-instances is free: about 42 calls); the
# stop lies between the last read that found the instance up and the first that found it
# shutting down or terminated, and it passes only when that bracket lies wholly inside the
# window, from the clocks' allowance (CLOCK_SKEW_S) before the deadline to 5 minutes after it: a
# bracket across either edge is not read as a pass (UNTIMED)
S7_FIRST_READ_S = 120
S7_WINDOW_S = 300
S7_READ_S = 10
S7_CALL_S = 5                       # the longest a describe-instances call may last (timeout)
S7_MARGIN_S = 10                    # the gate's margin after the poll's last read (whole seconds,
                                    # the work after the loop)
# AWS's time before the deadline is set: the Date header of the answer of the address step 1
# already asks for the build host's public IPv4 (any HTTPS answer carries one)
CLOCK_REF_URL = 'https://checkip.amazonaws.com'
LOGIN_TRIES = 40                    # the login loops' tries, 15 s apart
SSH_CONNECT_TIMEOUT_S = 15          # the kit's own (scripts/lib/common.sh): one try's longest wait
DEFAULT_LAYOUT = 'perf/layouts/aws-stage-a.json'
LAYOUTS = {'small': 'perf/layouts/aws-small.json',
           'small-drive': 'perf/layouts/aws-small-drive.json',
           'rehearsal': 'perf/layouts/aws-rehearsal.json'}
STAGE_DIR = 'build-rel/stage-dnv'   # the release stage vm-run.sh --variant release deploys
VM_DIR = '/var/tmp/dnv-spdk-prototype'      # DNV_VM_DIR's default (scripts/lib/common.sh)
# the box's copies of the layouts as a kernel-phase run (or --resolve-only) resolved them
# (cores, the drives' PCI addresses, LBA formats and IOMMU groups): once the drives are handed
# to SPDK the kernel does not list them (run_perf.py --save-resolved)
RESOLVED_DIR = '/var/tmp/dnvtest/perf'
# jq filters the machine runs on a saved layout: the drive of measure-unclean's nvme base, and
# the first pcie disk's address (S5's one drive); empty output when the key is absent
UNCLEAN_FILTER = '.devices.unclean_traddr // empty'
DRIVE_FILTER = '[.processes[].disk | select(.kind? == "pcie") | .traddr][0] // empty'
INSTANCE_MODEL = 'Amazon EC2 NVMe Instance Storage'
DEADLINE_RE = re.compile(r'^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$')
# Canonical's Ubuntu 26.04 image through AWS's public SSM parameter; the first session reads it
# (--image-from-ssm) and records the id, later sessions name it (--image-id): the same image
# every session (image_check)
AMI_PARAM = '/aws/service/canonical/ubuntu/server/26.04/stable/current/amd64/hvm/ebs-gp3/ami-id'
AMI_RE = re.compile(r'^ami-[0-9a-f]{8,17}$')
VCPU_QUOTA = 'L-1216C47A'           # Running On-Demand Standard instances
ROOT_DEVICE = '/dev/sda1'           # the Ubuntu images' root device name
RUN_RE = re.compile(r'^[a-z0-9][a-z0-9-]{2,23}$')
IPV4_RE = re.compile(r'^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$')
STEP_RE = re.compile(r'^S[1-7]$')
SMALL_STEPS = ('S1', 'S2', 'S3', 'S4', 'S5', 'S6', 'S7')
KERNEL_CASES = ('kernel', 'kernel_slices4')
# The SPDK runs in the measured run's order of value (perf/aws/README.md, section 10): the
# headline first, so that a late session loses the least. vm-run.sh collects a run's results only
# when it ends: a hard stop loses the run in progress. S6 is measure-unclean, after S5. Every case
# is named: a case of the matrix in none of them is an error (spdk_runs).
SPDK_RUNS = (
    ('S1', 'raw', ('raw',)),
    ('S2', 'stock', ('stock', 'stock_forklvol')),
    ('S3', 'dnv baseline', ('dnv_base',)),
    ('S4', 'dnv, every cost off', ('dnv_floor',)),
    ('S5', 'events: failover, resync, unclean load', ('x_failover', 'x_resync', 'x_unclean')),
    ('S7', 'the dnv variants, first half', ('dnv_zoa_off', 'dnv_legs1', 'dnv_legs3',
                                            'dnv_nogate')),
    ('S8', 'the dnv variants, second half', ('dnv_slices4', 'dnv_md_inline', 'dnv_cluster4m')),
    ('S9', 'the CN core sweeps', ('x_cores_stock', 'x_cores_dnv')),
)
UNCLEAN_AFTER = 'S5'                # measure-unclean (S6) runs after this run
# measure-unclean's option that puts its nvme base on dnv_blk4k (the base goes through the
# adapter): perf/unclean_load.py's --nvme-blk4k, passed where
# the layout says devices.unclean_blk4k and on the small instance's blk4k drive (S5b). The printer
# prints only options unclean_load.py has (a unit test reads them, and fails when one naming
# blk4k is not the one set here).
UNCLEAN_BLK4K_OPTION = '--nvme-blk4k'
UNCLEAN_MIN = {'full': 18.0, 'quick': 10.0}     # measure-unclean's minutes (estimates)
# The store measure-unclean leaves on its drive (perf/unclean_load.py's LVS: a clean unload, never
# deleted). On the small instance's drive the one-leg dnv case runs once more after it (S5c), so
# that the kit's clear of a stale store (stacks/common.py) deletes a real one through the DN's
# adapter before a measured session relies on that path; a unit test reads the name from
# unclean_load.py.
UNCLEAN_STORE = 'lvsu'
# The build host's watchdog is alive when $WATCHDOG is a process whose arguments name the
# instance: kill -0 alone would take any process for it (a restarted build host may have given
# its number to another one), and an empty $IID matches nothing.
WATCHDOG_ALIVE = ('[ -n "$IID" ] && [ -n "$WATCHDOG" ] && ps -o args= -p "$WATCHDOG" 2> /dev/null '
                  '| grep -qF -- "$IID"')
WATCHDOG_RETRY_S = 30               # the watchdog's clock reading and terminate retry interval
# A line of the watchdog's log (watchdog_lines) of an attempt that found the instance still up:
# the watchdog, not the machine's own stop, ended it (S7: the test is void)
WATCHDOG_ACTED = (r'^[0-9-]+T[0-9:]+Z terminate attempt [0-9]+: rc=0 '
                  r'previous=(pending|running|stopping|stopped) ')


class PlanError(ValueError):
    pass


PERF_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def kit():
    """The kit's pure modules (perf/dnvperf/layout.py's load, section and huge_mb, which only
    read the layout file and add its numbers; matrix.py, which imports nothing that could call
    out)."""
    if PERF_DIR not in sys.path:
        sys.path.insert(0, PERF_DIR)
    from dnvperf import layout as lay
    from dnvperf import matrix as m
    return lay, m


def case_names(matrix):
    """The cases of a kit matrix (perf/dnvperf/matrix.py, pure)."""
    return kit()[1].case_names(matrix)


def layout_doc(path):
    """The layout dict of a file: path as given, or relative to the folder above perf/."""
    lay = kit()[0]
    if not os.path.isabs(path) and not os.path.isfile(path):
        path = os.path.join(os.path.dirname(PERF_DIR), path)
    try:
        return lay.load(path)
    except lay.LayoutError as e:
        raise PlanError(str(e))


def pages_of(doc):
    """2 MiB hugepages for every process of the layout at once (run_perf.py --plan's)."""
    return (kit()[0].huge_mb(doc) + 1) // 2


def pcie_dns(doc):
    """The number of DNs (role dn) of a layout dict whose disk is a pcie drive: on a machine
    with IOMMU groups the kit takes each a group of its own."""
    return sum(1 for p in (doc.get('processes') or {}).values()
               if p.get('role') == 'dn' and (p.get('disk') or {}).get('kind') == 'pcie')


def layout_facts(path):
    """(name, 2 MiB hugepages for every process at once) of a layout file."""
    doc = layout_doc(path)
    return doc.get('name'), pages_of(doc)


def case_seconds(doc, matrix):
    """{case: the kit's estimated seconds} of a matrix on a layout (matrix.plan, as run_perf.py
    --plan computes it with every lab capability present)."""
    lay, m = kit()
    sizes = lay.section(doc, 'sizes')
    counts = tuple((doc.get('cn_core_sweep') or {}).get('counts') or (1, 2, 4, 8))
    out = {}
    for row in m.plan(matrix, lay.section(doc, 'timing'), sizes['volume_gib'] * 1024 * m.MiB,
                      counts, lay.section(doc, 'kernel_stack')['mode'],
                      precondition=lay.section(doc, 'devices')['precondition'],
                      blk4k=lay.raw_blk4k(doc)):
        out[row[0].name] = row[5]
    return out


def spdk_runs(cases):
    """[(id, label, [cases])] of the SPDK phase's cases (SPDK_RUNS' order, the matrix's order
    within a run; runs without a case of the matrix left out). PlanError for a case in none."""
    out = []
    left = list(cases)
    for rid, label, names in SPDK_RUNS:
        sel = [c for c in left if c in names]
        left = [c for c in left if c not in sel]
        if sel:
            out.append((rid, label, sel))
    if left:
        raise PlanError('cases %s are in no run of the SPDK phase (SPDK_RUNS)' % ', '.join(left))
    return out


def q(*words):
    return ' '.join(shlex.quote(str(w)) for w in words)


def dq(text):
    """text as one double-quoted word of the shell (\\, ", $ and ` escaped: the shell keeps the
    rest of it as it is). No "!" (an interactive shell's history expansion) and no newline."""
    if '!' in text or '\n' in text:
        raise PlanError('dq: %r holds "!" or a newline' % text)
    return '"%s"' % re.sub(r'([\\"$`])', r'\\\1', text)


def tag_spec(kind, run):
    return '"ResourceType=%s,Tags=[{Key=Project,Value=%s},{Key=Run,Value=%s},' \
           '{Key=ExpiresAt,Value=${DEADLINE}}]"' % (kind, PROJECT, run)


def parse_minutes(text):
    """{key: minutes} of --case-minutes 'raw=69,stock=51,smoke.kernel=4,measure-unclean=18'."""
    out = {}
    for item in [x.strip() for x in (text or '').split(',') if x.strip()]:
        m = re.match(r'^([a-z0-9_.-]+)=(\d+(?:\.\d+)?)$', item)
        if not m or float(m.group(2)) <= 0:
            raise PlanError('--case-minutes %r: NAME=MINUTES, comma-separated, minutes above 0'
                            % item)
        out[m.group(1)] = float(m.group(2))
    return out


def check_args(a):
    if a.mode not in MODES:
        raise PlanError('--mode %r: %s' % (a.mode, ', '.join(MODES)))
    d = MODE[a.mode]
    if not RUN_RE.match(a.run):
        raise PlanError('--run %r: 3 to 24 lower case letters, digits and "-"' % a.run)
    if a.region != REGION:
        raise PlanError('--region %s: the sessions run in %s; another region needs the owner'
                        % (a.region, REGION))
    if a.instance_type is None:
        a.instance_type = d['type']
    if a.mode == 'small' and a.instance_type not in SMALL_TYPES:
        raise PlanError('--instance-type %s: a small-instance session takes %s (go A: at most '
                        '$%.0f an hour); another type needs the owner'
                        % (a.instance_type, ', '.join(SMALL_TYPES), SMALL_MAX_PRICE))
    if a.mode != 'small' and a.instance_type != BOX_TYPE:
        raise PlanError('--instance-type %s: the %s takes %s; another type needs the owner'
                        % (a.instance_type, a.mode, BOX_TYPE))
    if a.my_ipv4 is not None:
        m = IPV4_RE.match(a.my_ipv4)
        if not m or any(int(x) > 255 for x in m.groups()):
            raise PlanError('--my-ipv4 %r: one IPv4 address (the group admits it as /32 only)'
                            % a.my_ipv4)
    if a.hours is None:
        a.hours = d['hours']
    if a.hard_stop is None:
        a.hard_stop = d['hard_stop']
    if not 0 < a.hours <= a.hard_stop <= 24:
        raise PlanError('--hours %s and --hard-stop %s: 0 < hours <= hard stop <= 24'
                        % (a.hours, a.hard_stop))
    if a.hard_stop > d['max_stop']:
        raise PlanError('--hard-stop %s: go %s covers a hard stop of at most %s h for the %s'
                        % (a.hard_stop, d['go'], d['max_stop'], a.mode))
    if a.deadline_utc is not None and not DEADLINE_RE.match(a.deadline_utc):
        raise PlanError('--deadline-utc %r: YYYY-MM-DDTHH:MM:SSZ (UTC); a deadline that does '
                        'not parse would leave the instance without its own hard stop'
                        % a.deadline_utc)
    if a.root_gib < 30:
        raise PlanError('--root-gib %d: the stage, packages and results need at least 30'
                        % a.root_gib)
    if a.image_id is not None and not AMI_RE.match(a.image_id):
        raise PlanError('--image-id %r: an AMI id (ami-...)' % a.image_id)
    if a.image_id is not None and a.image_from_ssm:
        raise PlanError('--image-id and --image-from-ssm: one image, either the one the progress '
                        'log records or the SSM parameter\'s, not both')
    # the price is required in every mode: without it go B's and go C's caps could not be
    # checked, and the cost line of step 13 would have no price
    if a.price_per_hour is None:
        raise PlanError('--price-per-hour: required (the on-demand price read today: step 1 '
                        'prints the query); %s' % (
                            'go A covers an instance of at most $%.0f an hour' % SMALL_MAX_PRICE
                            if d['cap'] is None else 'go %s\'s cap of $%.0f is checked against '
                            'the hard stop with it' % (d['go'], d['cap'])))
    if a.price_per_hour <= 0:
        raise PlanError('--price-per-hour %s: the on-demand price read today' % a.price_per_hour)
    if a.mode == 'small' and a.price_per_hour > SMALL_MAX_PRICE:
        raise PlanError('--price-per-hour %s: go A covers an instance of at most $%.0f an hour'
                        % (a.price_per_hour, SMALL_MAX_PRICE))
    if d['cap'] is not None:
        inst, small = cost_terms(a, a.hard_stop)
        if inst + small > d['cap']:
            raise PlanError('--price-per-hour %s: the hard stop of %s h costs $%.2f (the instance '
                            '$%.2f, the root volume, the address and the query $%.2f), more than '
                            'go %s\'s cap of $%.0f: stop and ask the owner before spending'
                            % (a.price_per_hour, a.hard_stop, inst + small, inst, small, d['go'],
                               d['cap']))
    if a.mode != 'small' and a.image_from_ssm:
        raise PlanError('--image-from-ssm: a small-instance session only; the %s (go %s) takes '
                        'the image of the small-instance sessions (--image-id)' % (a.mode,
                                                                                   d['go']))
    steps =[s.strip() for s in (a.steps or '').split(',') if s.strip()]
    if a.steps is not None and a.mode != 'small':
        raise PlanError('--steps: the small-instance sessions only (the %s prints every step)'
                        % a.mode)
    if a.self_terminate_test and a.mode != 'small':
        raise PlanError('--self-terminate-test: a small instance only (the box is terminated at '
                        'once when its work ends)')
    bad = [s for s in steps if not STEP_RE.match(s)]
    if bad:
        raise PlanError('--steps %s: S1 to S7' % ','.join(bad))
    if a.mode == 'small':
        if not steps:
            steps = list(SMALL_STEPS[:6])
        if a.self_terminate_test and 'S7' not in steps:
            steps.append('S7')
        a.self_terminate_test = 'S7' in steps
        steps = [s for s in SMALL_STEPS if s in steps]
        if 'S1' in steps and 'S3' not in steps:
            need = [s for s in steps if s in ('S4', 'S5', 'S7')]
            if need:
                raise PlanError('--steps %s: a new instance (S1) needs the setup role (S3) '
                                'before %s' % (','.join(steps), ', '.join(need)))
    a.step_list = steps
    ids = [rid for rid, _, _ in SPDK_RUNS]
    runs = [r.strip() for r in (a.runs or '').split(',') if r.strip()]
    if a.runs is not None and a.mode != 'rehearsal':
        raise PlanError('--runs: a second rehearsal only (--mode rehearsal); the %s prints its own '
                        'runs' % a.mode)
    if a.runs is not None and not runs:
        raise PlanError('--runs: at least one run of the measured run (%s)' % ', '.join(ids))
    bad = [r for r in runs if r not in ids]
    if bad:
        raise PlanError('--runs %s: runs of the measured run\'s SPDK phase, %s'
                        % (','.join(bad), ', '.join(ids)))
    a.run_list = [r for r in ids if r in runs]
    image_check(a, d)
    spent_check(a, d)
    a.minutes = parse_minutes(a.case_minutes)
    known = set(case_names('aws-full')) | set('smoke.%s' % c for c in case_names('smoke')) | {
        'measure-unclean'}
    bad = sorted(k for k in a.minutes if k not in known)
    if bad:
        raise PlanError('--case-minutes: %s: not a case of the kit (smoke.<case> for the smoke\'s '
                        'runs, measure-unclean)' % ', '.join(bad))
    if a.matrix not in ('aws-reduced', 'aws-full'):
        raise PlanError('--matrix %r: aws-reduced or aws-full' % a.matrix)
    if a.matrix != 'aws-reduced' and a.mode != 'measured':
        raise PlanError('--matrix: the measured run\'s (the %s runs its own)' % a.mode)


def image_check(a, d):
    """The same image every session (perf/aws/README.md, section 3): a printout that launches
    names the image the progress log records (--image-id). Only the first small-instance session
    reads the SSM parameter, and it says so (--image-from-ssm): the parameter names the newest
    image, and a later session that read it would launch a newer image and kernel than the earlier
    sessions checked. The same holds for a new image once the recorded one cannot be launched any
    more, which takes the small instance's pass list again before the box. Called after --steps
    settled S1."""
    launches = a.mode != 'small' or 'S1' in a.step_list
    if a.image_from_ssm and not launches:
        raise PlanError('--image-from-ssm: this printout launches nothing (no S1 in --steps)')
    if launches and a.image_id is None and not a.image_from_ssm:
        if a.mode == 'small':
            raise PlanError('--image-id: required for a launch (S1): the image of the first '
                            'session, recorded in the progress log; the same image every '
                            'session. Only the first session reads the SSM parameter, and says '
                            'so with --image-from-ssm (so does a new image after the recorded '
                            'one can no longer be launched: the pass list again before the box)')
        raise PlanError('--image-id: required for the %s (go %s): the image of the first '
                        'small-instance session, recorded in the progress log; the same image '
                        'every session, never the SSM parameter\'s current one' % (a.mode,
                                                                                  d['go']))


def stop_hours(a):
    """The hours to the last stop: the hard stop, and S7's watchdog 10 minutes after it."""
    return a.hard_stop + (SELF_STOP_WATCHDOG_S / 3600.0 if a.self_terminate_test else 0)


def spent_check(a, d):
    """--spent and --spent-total against the go's cap and the ceiling (perf/aws/README.md,
    sections 2 and 3): refused when the money spent before and this session's cost at its last
    stop would pass either (stop and ask before anything would pass a cap). Called after --steps
    settled S7."""
    for name, v in (('--spent', a.spent), ('--spent-total', a.spent_total)):
        if v is not None and v < 0:
            raise PlanError('%s %s: the dollars the progress log gives, 0 or more' % (name, v))
    if a.spent is not None and a.spent_total is not None and a.spent_total < a.spent:
        raise PlanError('--spent-total %s is less than --spent %s: the total holds every go\'s '
                        'sessions, this go\'s among them' % (a.spent_total, a.spent))
    inst, small = cost_terms(a, stop_hours(a))
    cost = inst + small
    if a.spent is not None:
        if d['cap'] is not None and a.spent > 0:
            raise PlanError('--spent %s: go %s covers one launch of the box; after a launch '
                            'under it, the next needs a new go (ask the owner)' % (a.spent,
                                                                                    d['go']))
        cap = GO_A_TOTAL if d['cap'] is None else d['cap']
        if a.spent + cost > cap:
            raise PlanError('--spent %s: with this session\'s $%.2f at its last stop, go %s\'s '
                            'total would be $%.2f, more than its $%.0f: stop and ask the owner '
                            'before spending' % (a.spent, cost, d['go'], a.spent + cost, cap))
    if a.spent_total is not None and a.spent_total + cost > CEILING:
        raise PlanError('--spent-total %s: with this session\'s $%.2f at its last stop, the plan '
                        'would have spent $%.2f, more than its ceiling of $%.0f: stop and ask '
                        'the owner before spending' % (a.spent_total, cost,
                                                       a.spent_total + cost, CEILING))


def cost_terms(a, hours):
    """(instance $, root volume + IPv4 address + Cost Explorer query $) of a session of hours at
    --price-per-hour."""
    small = a.root_gib * GP3_GB_MONTH * hours / HOURS_MONTH + IPV4_HOUR * hours + CE_QUERY
    return hours * a.price_per_hour, small


class Printer:
    """The lines of one session."""

    def __init__(self, a):
        self.a = a
        self.L = []
        self.kd = a.key_dir or 'results/aws/%s' % a.run
        self.res = '%s/resources.env' % self.kd
        self.key = '%s/id_ed25519' % self.kd
        self.name = '%s-%s' % (PROJECT, a.run)
        self.tcheck = '%s/timer-check.sh' % self.kd
        self.wd_script = '%s/watchdog.sh' % self.kd
        self.wd_log = '%s/watchdog.log' % self.kd
        self.wd_pid = '%s/watchdog.pid' % self.kd
        self.ssh = 'ssh $DNV_SSH_OPTS "$DNV_TEST_VM"'

    # -- helpers ----------------------------------------------------------------------------------

    def add(self, *lines):
        self.L.extend(lines)

    def sec(self, title):
        self.add('', '# ' + '-' * 94, '# ' + title)

    def record(self, *names):
        """The variables into resources.env, single-quoted for a later shell's ". resources.env"
        (ZONES and the hand-over's list hold blanks)."""
        self.add('echo %s >> %s' % (' '.join('"%s=\'$%s\'"' % (n, n) for n in names),
                                    shlex.quote(self.res)))

    def saved(self, doc):
        return '%s/%s.resolved.json' % (RESOLVED_DIR, doc.get('name'))

    def minutes_of(self, cases, est, prefix='', repeat=1):
        total = 0.0
        for c in cases:
            m = self.a.minutes.get(prefix + c)
            total += m if m is not None else est.get(c, 0) / 60.0
        return total * repeat

    def time_check(self, rid, what, mins):
        """A shell line that echoes STOP unless the run can end 30 minutes before the hard stop
        and the planned end has not passed."""
        self.add('# %s: %s, about %.0f min (%s)' % (rid, what, mins, 'the kit\'s estimate unless '
                                                       '--case-minutes gave it'))
        self.add('[ $(( $(date -u +%%s) + %d )) -le $(date -u -d "$DEADLINE" +%%s) ] && '
                 '[ $(date -u +%%s) -lt $(date -u -d "$PLANNED_END" +%%s) ] && '
                 'echo "TIME OK: %s" || echo "STOP: skip %s (%s, ~%.0f min) and name it in the '
                 'report: it cannot end 30 minutes before the hard stop, or the planned end has '
                 'passed"' % (int(round(mins * 60)) + 1800, rid, rid, what, mins))

    def after_run(self, rid):
        self.add('# after %s: its results are on the build host (vm-run.sh collected them into '
                 '$DNV_RESULTS_DIR); a line in the progress log (the run, its results folder and '
                 'verdict, its minutes, the money so far); then the watchdog and the machine\'s '
                 'timer' % rid)
        self.add('%s && echo "WATCHDOG alive" || echo "WATCHDOG GONE: read the end of %s, then '
                 'start it again at once (step 7)"' % (WATCHDOG_ALIVE, shlex.quote(self.wd_log)))
        self.add('bash %s' % shlex.quote(self.tcheck))

    def perf(self, layout, matrix, only=None, save=None, repeat=None, note=''):
        line = 'scripts/vm-run.sh --variant release perf -- --layout %s' % layout
        if save:
            line += ' --save-resolved %s' % save
        line += ' --matrix %s' % matrix
        if only:
            line += ' --only %s' % ','.join(only)
        if repeat:
            line += ' --repeat %d' % repeat
        self.add(line + ('    # %s' % note if note else ''))

    def remote(self, *words):
        """ssh running one command of words on the machine. ssh joins the words after the host
        with blanks and the remote shell splits that line again, so a word quoted once for the
        local shell (a jq filter with blanks or "|") arrives cut up: the line is quoted once
        more, whole, for the local shell (dq), and the remote shell gets it as written."""
        return '%s %s' % (self.ssh, dq(q(*words)))

    def remote_kit(self, args, root=True):
        """run_perf.py from the deployed stage on the machine (--resolve-only needs root and the
        marker, --hand-over neither)."""
        return '%s "cd $STAGE && %spython3 -B dnv/perf/run_perf.py %s"' % (
            self.ssh, 'sudo ' if root else '', args)

    def facts(self, label, trim=False):
        tar = '%s/facts-%s.tar.gz' % (self.kd, label)
        self.add('%s %s < perf/aws/facts.sh > %s && tar -C %s -xzf %s && cat '
                 '%s/facts-%s/summary.txt'
                 % (self.ssh, shlex.quote('sudo bash -s -- %s%s' % (label, ' --trim-test' if trim
                                                                     else '')),
                    shlex.quote(tar), shlex.quote(self.kd), shlex.quote(tar),
                    shlex.quote(self.kd), label))

    def stage(self):
        self.add('STAGE=${DNV_VM_DIR:-%s}/stages/$(sed -n \'s/^DNV_STAGE_NAME=//p\' '
                 '%s/dnv/stage.env)    # where vm-run.sh deployed the release stage (DNV_VM_DIR: '
                 'local.env\'s, if it sets one)' % (VM_DIR, STAGE_DIR))
        self.record('STAGE')
        self.add('%s ls -d "$STAGE/dnv/perf/run_perf.py" "$STAGE/scripts/setup.sh"    # both '
                 'listed; else find the stage (ls -d %s/stages/* on the machine) and set STAGE'
                 % (self.ssh, VM_DIR))

    def hand_over(self, saved_files, var='HAND'):
        """The drives of the saved layouts to SPDK by whole IOMMU groups (the kit's
        --hand-over: each DN's drive and the unclean drive, plus the instance-store drives that
        share their groups; a PCI bridge in a group stays on its own driver. It refuses a group
        that holds the root drive's controller or another device, and a group that holds two
        DNs' drives: the kit selects one DN drive per group, so on the AWS layouts, whose N DNs
        select instance-store:0 to N-1, that comes only of a box with fewer groups than the
        layout's DNs)."""
        names = []
        for i, f in enumerate(saved_files):
            n = var if len(saved_files) == 1 else '%s_%d' % (var, i + 1)
            names.append(n)
            self.add('%s=$(%s) || { %s=; echo "STOP: the kit refused the hand-over of %s (its '
                     'reason above): collect, terminate, ask"; }' % (n, self.remote_kit(
                         '--hand-over --layout %s' % f, root=False), n, f))
            if n != var:
                self.record(n)          # each list for a later shell, as the union below is
        if len(names) > 1:
            self.add('if %s; then %s=$(echo %s | tr \' \' \'\\n\' | sort -u | tr \'\\n\' \' \'); '
                     'else %s=; echo "STOP: a hand-over above was refused: none goes to SPDK"; '
                     'fi    # the union, each group whole, only when every hand-over gave its list'
                     % (' && '.join('[ -n "$%s" ]' % n for n in names), var,
                        ' '.join('$%s' % n for n in names), var))
        self.record(var)
        self.add('if %s; then %s "sudo env PCI_ALLOWED=\'$%s\' $STAGE/scripts/setup.sh config"; '
                 'else echo "STOP: no list of PCI addresses in %s (\'$%s\'): nothing goes to '
                 'SPDK: collect, terminate, ask"; fi    # SPDK\'s setup.sh from the stage: '
                 'vfio-pci, or uio_pci_generic without an IOMMU; never the root drive; it keeps '
                 'the hugepages already reserved (SHRINK_HUGE unset). Only with the list: an '
                 'empty PCI_ALLOWED lets setup.sh bind every free device. Its WARNINGs on a '
                 'group of several devices ("under the same IOMMU group", "not bound to '
                 'vfio-pci", "must be bound to the same driver") are expected when they name a '
                 'PCI bridge of a listed drive\'s group (left on its own driver by design) or an '
                 'address of the list still on nvme (setup.sh binds the drives in parallel); '
                 'the status line below is the check; a WARNING that names any other device is '
                 'a stop: collect, terminate, ask'
                 % (self.bdf_list(var), self.ssh, var, var, var))
        self.add('%s "sudo $STAGE/scripts/setup.sh status"    # every address of $%s on vfio-pci '
                 'or uio_pci_generic, the root drive still on nvme' % (self.ssh, var))

    @staticmethod
    def bdf_list(var):
        """A shell test: $var holds one PCI address or more (dddd:bb:dd.f, blank-separated) and
        nothing else."""
        return ('[ -n "$(echo $%s)" ] && ! printf \'%%s\\n\' $%s | grep -q -v -E '
                '\'^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\\.[0-7]$\'' % (var, var))

    def hand_back(self, var='HAND'):
        self.add('if %s; then %s "sudo env PCI_ALLOWED=\'$%s\' $STAGE/scripts/setup.sh reset"; '
                 'else echo "nothing was handed to SPDK (%s=\'$%s\'): nothing to give back"; fi'
                 '    # back to the kernel\'s nvme driver' % (self.bdf_list(var), self.ssh, var,
                                                             var, var))
        self.add('n=$(%s lsblk -d -n -o MODEL | grep -c %s); %s "lsblk -d -o NAME,MODEL,SIZE; sudo '
                 'nvme list"; [ "$n" -ge 1 ] && echo "DRIVE BACK: the kernel lists the '
                 'instance-store drive again" || echo "DRIVE NOT BACK: the kernel does not list '
                 'it: read setup.sh status"' % (self.ssh, shlex.quote(INSTANCE_MODEL), self.ssh))

    def unclean(self, rid, traddr_var, blk4k, quick, mins, bases='nvme,malloc'):
        """measure-unclean on the drive in $traddr_var; blk4k: the layout puts that drive under
        dnv_blk4k, passed on with UNCLEAN_BLK4K_OPTION (its nvme base through the adapter; were
        it None, the line would say what follows)."""
        opt = UNCLEAN_BLK4K_OPTION if blk4k else None
        args = '%s--bases %s --nvme-traddr "$%s"%s' % ('--quick ' if quick else '', bases,
                                                       traddr_var, ' ' + opt if opt else '')
        if not blk4k:
            adapter = ''
        elif opt:
            adapter = ', its nvme base under dnv_blk4k (%s)' % opt
        else:
            adapter = ('; the layout puts this drive under dnv_blk4k, which unclean_load.py '
                       'has no option for yet (the AWS plan\'s C1): until it has, its nvme base '
                       'refuses a drive of 512-byte blocks')
        drop = ' and '.join(['--nvme-traddr'] + ([opt] if opt else []))
        self.time_check(rid, 'measure-unclean%s' % (' --quick' if quick else ''), mins)
        self.add('scripts/vm-run.sh --variant release measure-unclean -- %s    # %s: the '
                 'unclean load on a real drive%s; $%s empty (no such drive): --bases aio,malloc, '
                 'without %s' % (args, rid, adapter, traddr_var, drop))
        self.after_run(rid)

    def drive_sanity(self, why):
        self.add('python3 perf/aws/drive_sanity.py "$(ls -1d "$DNV_RESULTS_DIR"/*-perf | tail -n '
                 '1)"    # the raw run\'s perf.json: %s' % why)

    def refusal_note(self):
        """Before K0 on the box: what a refusal of fio's CPUs looks like, and that it stops."""
        self.add('# a refusal of fio\'s CPUs (REFUSED in the case\'s log, its rows "n/a: refused") '
                 'stops that run\'s later cases at once: collect, terminate, and bring its message '
                 '(it names the kernel\'s queue groups) to the owner')

    def box_stop_rule(self):
        """After K0 on the box (both box modes): every refusal of K0, of a layout's resolution or of
        the hand-over is the owner's question, and on a billing box the answer to it is collect,
        terminate, ask, never a wait on the box (perf/aws/README.md, section 11; the placement is
        the owner's, decision row 35). The IOMMU groups (decision rows 57 and 58): the kit takes
        one DN drive per group, and a PCI bridge in a drive's group is allowed (it stays on its own
        driver); what is refused is a box with fewer groups than the layout's DNs, or a drive's
        group with the root drive's controller in it, or any device but instance-store drives like
        it."""
        self.add('# STOP RULE on the box, from K0 on: any refusal by K0, by the kit\'s '
                 'resolution of a layout or by the hand-over (fio\'s CPUs: REFUSED, rows "n/a: '
                 'refused"; a drive that offers a 4096-byte format, D18\'s question, "stop and ask '
                 'the owner"; a drive\'s IOMMU group with the root drive\'s controller in it, or '
                 'any device but instance-store drives like it (a PCI bridge is allowed), or a '
                 'root drive the kit cannot resolve; the hand-over refused: besides those groups, '
                 'a box with fewer IOMMU groups than the layout\'s DNs, where two DNs\' drives '
                 'share one '
                 '(the kit takes one DN drive per group; K0\'s WARNING names them), or groups '
                 'that changed since the resolution) means: collect, terminate, ask. Never wait '
                 'on the box for an answer (D9), and never edit the layout on the box (fio\'s and '
                 'the processes\' placement is the owner\'s, D3)')

    def unclean_var(self, saved, var='UNCLEAN'):
        self.add('%s=$(%s)    # the drive of measure-unclean\'s nvme base (empty: the box has '
                 'none, devices.unclean_note)' % (var, self.remote(
                     'jq', '-r', UNCLEAN_FILTER, saved)))
        self.record(var)

    # -- the session ------------------------------------------------------------------------------

    def header(self):
        a, d = self.a, MODE[self.a.mode]
        what = {'small': 'a small-instance session, steps %s' % ','.join(a.step_list),
                'rehearsal': ('a second rehearsal on the box: %s of the measured run at real size'
                              % ','.join(a.run_list)) if a.run_list else 'the rehearsal on the box',
                'measured': 'the measured run, %s' % a.matrix}[a.mode]
        self.add('# AWS session %s (%s): commands to run one by one AFTER THE OWNER\'S GO %s.'
                 % (a.run, what, d['go']))
        self.add('# Printed by perf/aws/aws_plan.py, which runs nothing. Every AWS fact and price '
                 'here is read again on the day (to be checked).')
        self.add('# Instance %s in %s, planned %s h, hard stop %s h after launch; no other type '
                 'or region without the owner.' % (a.instance_type, a.region, a.hours,
                                                   a.hard_stop))
        self.add('# One command at a time, each answer read before the next; every id created '
                 'goes to %s. In a new shell first: . %s (the region too); . %s/dnv.env'
                 % (self.res, self.res, self.kd))
        self.cost_lines()
        self.add(q('mkdir', '-p', self.kd) + ' && ' + q('chmod', '700', self.kd))
        # most aws calls below name no --region: a new shell gets the region from resources.env,
        # not from the profile's default
        region = 'export AWS_REGION=%s AWS_DEFAULT_REGION=%s' % (shlex.quote(a.region),
                                                                 shlex.quote(a.region))
        self.add(region)
        self.add('echo %s >> %s    # for a new shell' % (shlex.quote(region),
                                                          shlex.quote(self.res)))

    def cost_lines(self):
        a, d = self.a, MODE[self.a.mode]
        self.add('# cost = H x P_instance + root GiB x P_gp3 x H / 730 + H x P_ipv4 (H = '
                 'termination - launch, billed per second), and one Cost Explorer query ($0.01)')
        stop = stop_hours(a)
        lo, lo_small = cost_terms(a, a.hours)
        hi, hi_small = cost_terms(a, stop)
        # every figure to the cent (and the price as given): a rounded instance-only figure can
        # read larger than the whole
        self.add('# at %.3f $/h (to be checked): $%.2f planned, $%.2f at the hard stop, '
                 'instance only; with the %d GiB root volume, the IPv4 address and the query: '
                 '$%.2f planned, $%.2f at the hard stop%s'
                 % (a.price_per_hour, lo, hi, a.root_gib, lo + lo_small, hi + hi_small,
                    ' (the watchdog\'s 10 minutes included)' if a.self_terminate_test else ''))
        if d['cap'] is None and a.spent is None:
            self.add('# go A: $%.0f for every small-instance session together; --spent (go A\'s '
                     'running total in the progress log) not given, so not checked: add it up '
                     'yourself, and stop and ask before the total would pass $%.0f'
                     % (GO_A_TOTAL, GO_A_TOTAL))
        elif d['cap'] is None:
            self.add('# go A: $%.2f spent before (--spent) and this session\'s $%.2f at its last '
                     'stop: $%.2f, within its $%.0f' % (a.spent, hi + hi_small,
                                                        a.spent + hi + hi_small, GO_A_TOTAL))
        else:
            self.add('# go %s\'s cap: $%.0f, which the hard stop\'s $%.2f stays within'
                     % (d['go'], d['cap'], hi + hi_small))
        if a.spent_total is None:
            self.add('# the plan\'s ceiling: $%.0f for every session of every go; --spent-total '
                     '(the running total in the progress log) not given, so not checked: add '
                     'this session\'s $%.2f to it, and stop and ask before it would pass $%.0f'
                     % (CEILING, hi + hi_small, CEILING))
        else:
            self.add('# the plan\'s ceiling: $%.2f spent before (--spent-total) and this '
                     'session\'s $%.2f at its last stop: $%.2f, within its $%.0f'
                     % (a.spent_total, hi + hi_small, a.spent_total + hi + hi_small, CEILING))

    def preconditions(self):
        a = self.a
        self.sec('1. Preconditions (reads): identity, vCPU quota, the type and its zones, the '
                 'credentials\' expiry, the image, the price of the day, the build host\'s clock '
                 'against AWS\'s')
        self.add(q('aws', 'sts', 'get-caller-identity', '--query', 'Arn', '--output', 'text'))
        self.add(q('aws', 'service-quotas', 'get-service-quota', '--service-code', 'ec2',
                   '--quota-code', VCPU_QUOTA, '--query', 'Quota.Value') +
                 '    # at least the type\'s vCPUs')
        self.add(q('aws', 'ec2', 'describe-instance-types', '--instance-types', a.instance_type)
                 + ' --query ' + shlex.quote(
                     'InstanceTypes[].{t:InstanceType,metal:BareMetal,arch:ProcessorInfo.'
                     'SupportedArchitectures,vcpu:VCpuInfo.DefaultVCpus,mib:MemoryInfo.SizeInMiB,'
                     'disks:InstanceStorageInfo.Disks,nvme:InstanceStorageInfo.NvmeSupport}'))
        self.add('ZONES=$(%s)    # the zones that offer the type: the launch tries them one by one '
                 'when a zone has no capacity' % q(
                     'aws', 'ec2', 'describe-instance-type-offerings', '--location-type',
                     'availability-zone', '--filters', 'Name=instance-type,Values=%s'
                     % a.instance_type, '--query', 'InstanceTypeOfferings[].Location',
                     '--output', 'text'))
        self.record('ZONES')
        # export-credentials prints the keys themselves: only their expiry leaves the pipe
        self.add(q('aws', 'configure', 'export-credentials', '--format', 'process') + ' | ' +
                 q('python3', '-c', 'import json, sys; print("Expiration:", json.load(sys.stdin)'
                   '.get("Expiration") or "none (long-lived keys)")') +
                 '    # the keys are never printed, only their expiry: it must be later than the '
                 'hard stop (step 2), or the watchdog\'s terminate (step 7) fails at it: refresh '
                 'them, or use credentials that outlast it')
        if a.image_id:
            self.add('AMI=%s    # the image of the first session (--image-id): the same image '
                     'every session' % shlex.quote(a.image_id))
        else:
            self.add('AMI=$(%s)    # --image-from-ssm, the first session only: record the id in '
                     'the progress log; every later session names it with --image-id' % q(
                         'aws', 'ssm', 'get-parameter', '--name', AMI_PARAM, '--query',
                         'Parameter.Value', '--output', 'text'))
        self.record('AMI')
        self.add(q('aws', 'ec2', 'describe-images', '--image-ids') + ' "$AMI" ' + q(
            '--query', 'Images[].{name:Name,arch:Architecture,root:RootDeviceName,boot:BootMode,'
            'state:State}') + '    # x86_64, root %s, state available' % ROOT_DEVICE)
        self.add(q('aws', 'pricing', 'get-products', '--region', 'us-east-1', '--service-code',
                   'AmazonEC2', '--filters',
                   'Type=TERM_MATCH,Field=instanceType,Value=%s' % a.instance_type,
                   'Type=TERM_MATCH,Field=regionCode,Value=%s' % a.region,
                   'Type=TERM_MATCH,Field=operatingSystem,Value=Linux',
                   'Type=TERM_MATCH,Field=tenancy,Value=Shared',
                   'Type=TERM_MATCH,Field=preInstalledSw,Value=NA',
                   'Type=TERM_MATCH,Field=capacitystatus,Value=Used') +
                 '    # the on-demand price per hour: --price-per-hour of this printer')
        self.add('# the build host\'s public IPv4 address (--my-ipv4 of this printer): for '
                 'example curl -4 -s %s' % CLOCK_REF_URL)
        self.aws_clock_check()

    def deadline_and_key(self):
        a = self.a
        self.sec('2. The deadline (the hard stop) and a key pair for this run only (the private '
                 'key never leaves the build host)')
        if a.deadline_utc:
            self.add('DEADLINE=%s' % shlex.quote(a.deadline_utc))
            self.add('[ "$(date -u -d "$DEADLINE" +%%s)" -le $(( $(date -u +%%s) + %d )) ] || '
                     'echo "STOP: the deadline is later than launch + %s h (--hard-stop)"'
                     % (int(round(a.hard_stop * 3600)), a.hard_stop))
        else:
            self.add('DEADLINE=$(date -u -d %s +%%Y-%%m-%%dT%%H:%%M:%%SZ)'
                     % shlex.quote('+%d minutes' % int(round(a.hard_stop * 60))))
        self.add('DEADLINE_CAL=$(date -u -d "$DEADLINE" \'+%Y-%m-%d %H:%M:%S UTC\')    # the '
                 'same instant for the poweroff timer\'s OnCalendar')
        self.add('PLANNED_END=$(date -u -d @$(( $(date -u -d "$DEADLINE" +%%s) - %d )) '
                 '+%%Y-%%m-%%dT%%H:%%M:%%SZ)    # the planned hours: start nothing after it'
                 % int(round((a.hard_stop - a.hours) * 3600)))
        if a.self_terminate_test:
            self.watchdog_after_deadline()
        else:
            self.add('WATCHDOG_AT=$DEADLINE')
        self.add('echo "DEADLINE=$DEADLINE" "DEADLINE_CAL=\'$DEADLINE_CAL\'" '
                 '"PLANNED_END=$PLANNED_END" "WATCHDOG_AT=$WATCHDOG_AT" >> %s'
                 % shlex.quote(self.res))
        self.add(q('ssh-keygen', '-t', 'ed25519', '-N', '', '-C', self.name, '-f', self.key))
        self.add(q('aws', 'ec2', 'import-key-pair', '--key-name', self.name,
                   '--public-key-material', 'fileb://%s.pub' % self.key) +
                 ' --tag-specifications ' + tag_spec('key-pair', a.run))

    def security_group(self):
        a = self.a
        ip = a.my_ipv4 or '<build-host-public-ipv4>'
        self.sec('3. A security group open only to the build host: tcp 22 from %s/32, no IPv6, '
                 'default egress' % ip)
        self.add('VPC=$(%s)' % q('aws', 'ec2', 'describe-vpcs', '--filters',
                                 'Name=isDefault,Values=true', '--query', 'Vpcs[0].VpcId',
                                 '--output', 'text'))
        self.record('VPC')
        self.add('SG=$(%s --vpc-id "$VPC" --tag-specifications %s --query GroupId --output text)'
                 % (q('aws', 'ec2', 'create-security-group', '--group-name', self.name,
                      '--description', 'dnv perf run %s: ssh from the build host only' % a.run),
                    tag_spec('security-group', a.run)))
        self.record('SG')
        self.add(q('aws', 'ec2', 'authorize-security-group-ingress', '--group-id') + ' "$SG" ' +
                 q('--protocol', 'tcp', '--port', '22', '--cidr', '%s/32' % ip))
        self.add('# if the build host\'s address changes: revoke this rule and authorize the new '
                 '/32; never a wider one')

    def user_data(self):
        self.sec('4. User data: the machine\'s own hard stop at the deadline, armed at every boot '
                 '(a unit that schedules the shutdown, and a poweroff timer at the same instant; '
                 'instance-initiated shutdown = terminate)')
        self.add('cat > %s <<EOF' % shlex.quote('%s/user-data.yaml' % self.kd))
        self.add(*user_data_lines())
        self.add('EOF')

    def user_data_check(self):
        """Before the dry run: the user data holds this run's deadline, which has not passed.
        Each call may run in a new shell: user data written in one without resources.env holds
        an empty deadline, which the machine reads as today's midnight and stops at once (a box's
        go spent on a launch that ends early)."""
        ud = shlex.quote('%s/user-data.yaml' % self.kd)
        want = [ln for ln in user_data_lines() if '${DEADLINE}' in ln or '${DEADLINE_CAL}' in ln]
        assert len(want) == 2, want
        self.add('[ -n "$DEADLINE" ] && [ -n "$DEADLINE_CAL" ] && [ "$(date -u -d "$DEADLINE" '
                 '\'+%%Y-%%m-%%d %%H:%%M:%%S UTC\')" = "$DEADLINE_CAL" ] && [ "$(date -u -d '
                 '"$DEADLINE" +%%s)" -gt "$(date -u +%%s)" ] && %s && echo "USER DATA OK: the '
                 'machine\'s own stop at $DEADLINE" || echo "STOP: %s does not hold this run\'s '
                 'deadline (\'$DEADLINE\', \'$DEADLINE_CAL\'), or it has passed: . %s, write the '
                 'user data again (step 4) and check again; launch nothing before"'
                 % (' && '.join('grep -qxF "%s" %s' % (re.sub('"', r'\\"', ln), ud)
                                for ln in want), ud, shlex.quote(self.res)))

    def launch(self):
        a = self.a
        self.sec('5. The launch: dry first (the API\'s permission check), then for real in the '
                 'zones of the offerings one by one while a zone has no capacity (a launch that '
                 'created nothing is not a launch); IMDSv2, no instance profile, an encrypted root '
                 'deleted on termination, on demand, termination protection off')
        run_inst = (q('aws', 'ec2', 'run-instances', '--image-id') + ' "$AMI" ' +
                    q('--instance-type', a.instance_type, '--count', '1', '--key-name',
                      self.name) +
                    ' --subnet-id "$SUBNET" --security-group-ids "$SG" ' +
                    q('--instance-initiated-shutdown-behavior', 'terminate',
                      '--metadata-options', 'HttpTokens=required,HttpEndpoint=enabled',
                      '--block-device-mappings',
                      'DeviceName=%s,Ebs={VolumeSize=%d,VolumeType=gp3,Encrypted=true,'
                      'DeleteOnTermination=true}' % (ROOT_DEVICE, a.root_gib),
                      '--user-data', 'file://%s/user-data.yaml' % self.kd) +
                    ' --tag-specifications ' + ' '.join(tag_spec(k, a.run) for k in (
                        'instance', 'volume', 'network-interface')))
        subnet = ('SUBNET=$(%s "Name=availability-zone,Values=$AZ" %s)'
                  % (q('aws', 'ec2', 'describe-subnets', '--filters',
                       'Name=default-for-az,Values=true'),
                     q('--query', 'Subnets[0].SubnetId', '--output', 'text')))
        self.user_data_check()
        self.add('AZ=${ZONES%%%%[[:space:]]*}; %s    # the first zone\'s default subnet'
                 % subnet)
        self.add(run_inst + ' --dry-run    # the answer must be the error "DryRunOperation" '
                 '(allowed), nothing else')
        err = shlex.quote('%s/launch.err' % self.kd)
        self.add('IID=; for AZ in $ZONES; do')
        self.add('  ' + subnet)
        self.add('  IID=$(%s --client-token "%s-$AZ-$(date -u -d "$DEADLINE" +%%s)" --query '
                 '\'Instances[0].InstanceId\' --output text 2> %s) && break'
                 % (run_inst, self.name, err))
        self.add('  IID=; cat %s' % err)
        self.add('  grep -q InsufficientInstanceCapacity %s || { echo "STOP: not a capacity error '
                 '(above): read it before anything else"; break; }' % err)
        self.add('  echo "no capacity in $AZ: the next zone of the offerings"')
        self.add('done; echo "IID=$IID AZ=$AZ SUBNET=$SUBNET"')
        self.add('[ -n "$IID" ] || echo "STOP: no zone had room: ask the owner (no other type or '
                 'region without the owner)"')
        self.record('IID', 'AZ', 'SUBNET')

    def waits(self):
        self.sec('6. The waits: running, then status ok (the CLI\'s wait gives up after 10 '
                 'minutes; a bare-metal instance may take 20 or more: up to three tries)')
        self.add(q('aws', 'ec2', 'wait', 'instance-running', '--instance-ids') + ' "$IID"')
        self.add('for i in 1 2 3; do %s "$IID" && echo "status ok (try $i)" && break; echo '
                 '"status wait $i of 3 gave up"; done' % q('aws', 'ec2', 'wait',
                                                          'instance-status-ok',
                                                          '--instance-ids'))
        self.add(q('aws', 'ec2', 'describe-instance-status', '--instance-ids') + ' "$IID" ' +
                 q('--query', 'InstanceStatuses[0].{instance:InstanceStatus.Status,'
                   'system:SystemStatus.Status}') + '    # both "ok"; still not after three '
                 'tries: terminate and stop')
        self.add('IP=$(%s --instance-ids "$IID" --query %s --output text)'
                 % (q('aws', 'ec2', 'describe-instances'),
                    shlex.quote('Reservations[0].Instances[0].PublicIpAddress')))
        self.add('LAUNCH=$(%s --instance-ids "$IID" --query %s --output text)'
                 % (q('aws', 'ec2', 'describe-instances'),
                    shlex.quote('Reservations[0].Instances[0].LaunchTime')))
        self.record('IP', 'LAUNCH')

    def write_watchdog(self):
        self.add('cat > %s <<\'EOF\'' % shlex.quote(self.wd_script))
        self.add(*watchdog_lines())
        self.add('EOF')

    def start_watchdog(self):
        """The watchdog started detached: setsid gives it a session of its own, so that it outlives
        the shell that started it (a tool's shell may kill its process group when a call ends).
        WATCHDOG is the pid the watchdog wrote itself ($! is setsid's own when the shell has job
        control)."""
        pid = shlex.quote(self.wd_pid)
        self.add('if [ -n "$IID" ] && [ -n "$WATCHDOG_AT" ]; then rm -f %s; setsid nohup sh %s '
                 '"$IID" "$WATCHDOG_AT" %s < /dev/null >> %s 2>&1 & for i in 1 2 3 4 5 6 7 8 9 '
                 '10; do [ -s %s ] && break; sleep 1; done; WATCHDOG=$(cat %s 2> /dev/null); else '
                 'WATCHDOG=; echo "STOP: IID (\'$IID\') or WATCHDOG_AT (\'$WATCHDOG_AT\') is empty: '
                 '. %s first; no watchdog started"; fi    # detached (setsid: a session of its '
                 'own); WATCHDOG: the pid it wrote'
                 % (pid, shlex.quote(self.wd_script), shlex.quote(self.a.region),
                    shlex.quote(self.wd_log), pid, pid, shlex.quote(self.res)))
        self.record('WATCHDOG')
        self.add('%s && echo "WATCHDOG alive: pid $WATCHDOG terminates $IID at $WATCHDOG_AT" || '
                 'echo "STOP: no watchdog runs for the instance (\'$IID\'; the end of %s says '
                 'why): start it again (the line two above)"' % (WATCHDOG_ALIVE,
                                                               shlex.quote(self.wd_log)))

    def watchdog_after_deadline(self):
        self.add('WATCHDOG_AT=$(date -u -d @$(( $(date -u -d "$DEADLINE" +%%s) + %d )) '
                 '+%%Y-%%m-%%dT%%H:%%M:%%SZ)    # S7: the watchdog 10 minutes after the '
                 'machine\'s deadline, so that the machine\'s own stop is what is tested'
                 % SELF_STOP_WATCHDOG_S)

    def move_watchdog(self):
        """S7 in a session printed without S1: the watchdog started at launch (by a printout
        without S7) acts at the deadline, racing the machine's own stop; it is moved."""
        self.sec('7. S7 without S1: the watchdog started at launch terminates at the deadline, '
                 'racing the machine\'s own stop: it moves to 10 minutes after the deadline (do '
                 'this before the deadline)')
        self.add('if %s; then kill "$WATCHDOG"; sleep 1; fi; %s && echo "STOP: the old watchdog '
                 'still runs" || echo "no old watchdog runs"    # $WATCHDOG killed only if it is '
                 'the watchdog (a restarted build host may have given its number to another '
                 'process)' % (WATCHDOG_ALIVE, WATCHDOG_ALIVE))
        self.watchdog_after_deadline()
        self.add('echo "WATCHDOG_AT=$WATCHDOG_AT" >> %s' % shlex.quote(self.res))
        self.write_watchdog()
        self.start_watchdog()

    def watchdog(self):
        self.sec('7. The second hard stop: a watchdog on the build host that terminates the '
                 'instance at %s (wall-clock time, so that it also acts after the build host '
                 'slept), and asks again every %d s until AWS answers shutting-down or terminated'
                 % ('$WATCHDOG_AT, 10 minutes after the deadline (S7)'
                    if self.a.self_terminate_test else 'the deadline', WATCHDOG_RETRY_S))
        self.write_watchdog()
        self.start_watchdog()
        self.add('# the watchdog depends on the build host and its credentials: check it after '
                 'every run (its process, by the instance id in its arguments; %s holds its start '
                 'line, then a line per terminate attempt with its UTC time and the instance\'s '
                 'state before and after), and start it again (the start line above, after . %s) '
                 'after a restart of the build host (every watchdog of the build host: ps -eo '
                 'pid,args | grep -F watchdog.sh); the machine\'s own stop (step 4) depends on '
                 'neither' % (shlex.quote(self.wd_log), shlex.quote(self.res)))

    def login(self):
        self.sec('8. The first login, with the run\'s key and a known-hosts file of the run\'s '
                 'own (the image\'s user ubuntu has passwordless sudo); both test-machine '
                 'variables name the instance: the perf suite runs on DNV_TEST_VM, measure-unclean '
                 'and vm-setup.sh follow DNV_TEST_VM_MIRROR (local.env sets it to the lane)')
        self.add('D=$(cd %s && pwd -P); cat > %s/dnv.env <<EOF' % (shlex.quote(self.kd),
                                                                    shlex.quote(self.kd)))
        self.add('export DNV_TEST_VM=ubuntu@$IP')
        self.add('export DNV_TEST_VM_MIRROR=ubuntu@$IP')
        # ConnectTimeout: the kit's scripts' own (scripts/lib/common.sh, which puts its options
        # first); here for the printer's ssh lines, so that a try of the login loop ends
        self.add('export DNV_SSH_OPTS="-i $D/id_ed25519 -o IdentitiesOnly=yes -o '
                 'UserKnownHostsFile=$D/known_hosts -o StrictHostKeyChecking=accept-new -o '
                 'ConnectTimeout=%d"' % SSH_CONNECT_TIMEOUT_S)
        self.add('export DNV_RESULTS_DIR=$D')
        self.add('EOF')
        self.add('. %s/dnv.env' % shlex.quote(self.kd))
        self.add('%s && echo "LOGIN OK (try $i): minutes from launch to the first login: $(( ($(date '
                 '-u +%%s) - $(date -u -d "$LAUNCH" +%%s)) / 60 ))" || echo "STOP: no login after %d '
                 'tries: terminate (step 12) and stop"    # the first login; the minutes for the '
                 'progress log' % (self.login_loop(), LOGIN_TRIES))
        self.clock_check()

    def login_loop(self):
        """ssh tried LOGIN_TRIES times, 15 s apart; ends in a test that is true only when a
        try logged in (the loop alone ends the same way either way)."""
        return ('ok=; for i in $(seq 1 %d); do %s true && { ok=1; break; }; sleep 15; done; '
                '[ -n "$ok" ]' % (LOGIN_TRIES, self.ssh))

    @staticmethod
    def skew_words(ref, host):
        """Shell words that set w to which way the build host's clock ($host) is off from the
        reference ($ref) and by how many seconds."""
        return ('if [ "$%s" -gt "$%s" ]; then w="ahead by $(( %s - %s )) s"; else w="behind by '
                '$(( %s - %s )) s"; fi' % (host, ref, host, ref, ref, host))

    def clock_check(self):
        """The build host's clock against the machine's (which Amazon's time service keeps): the
        deadline, the time checks, the watchdog and the cost read the build host's, and a
        laptop's clock may lag after it slept. No time from the machine (ssh failed: sshd
        restarted by the image's first-boot updates, a network blip) compares nothing: it is
        CLOCK UNREACHABLE, a retry, as the timer check's UNREACHABLE is, not a STOP that would
        end a box's go."""
        self.add('m=$(%s); rc=$?; h=$(date -u +%%s); echo "clocks, UTC seconds: the machine $m, '
                 'the build host $h"; if ! { [ -n "$m" ] && [ "$m" -eq "$m" ]; } 2> /dev/null; '
                 'then echo "CLOCK UNREACHABLE: no time from the machine (ssh exit $rc), so the '
                 'clocks were not compared: retry this line in a minute, and start nothing '
                 'before CLOCK OK; if it stays unreachable, read the instance\'s state (aws ec2 '
                 'describe-instances --instance-ids $IID)"; elif [ $(( m - h )) -le %d ] && '
                 '[ $(( h - m )) -le %d ]; then echo "CLOCK OK: $(( m - h )) s apart"; else %s; '
                 'echo "STOP: the build host\'s clock and the machine\'s differ by more than %d s '
                 '(the build host\'s is $w): the deadline, the time checks, the watchdog and the '
                 'cost read the build host\'s: start nothing; set the build host\'s clock right '
                 '(for example sudo hwclock -s in WSL2) and ask the owner (on the box: collect, '
                 'terminate, ask)"; fi'
                 % (self.remote('date', '-u', '+%s'), CLOCK_SKEW_S, CLOCK_SKEW_S,
                    self.skew_words('m', 'h'), CLOCK_SKEW_S))

    def aws_clock_check(self):
        """Before step 2 computes the deadline: the build host's clock against AWS's own (the
        Date header of an AWS HTTPS answer, the address step 1 already asks), so that a skew
        stops the session before anything is created or paid for; the first login's check
        (clock_check) can only find it after the launch. No Date (no answer, or none in it) is
        CLOCK UNCHECKED, a retry."""
        self.add('t_aws=$(curl -4 -s -o /dev/null -D - --max-time 15 %s | tr -d \'\\r\' | sed -n '
                 '\'s/^[Dd][Aa][Tt][Ee]: *//p\' | head -n 1); t_host=$(date -u +%%s); s_aws=; '
                 '[ -z "$t_aws" ] || s_aws=$(date -u --date="$t_aws" +%%s 2> /dev/null); echo '
                 '"clocks, UTC seconds: AWS $s_aws ($t_aws), the build host $t_host"; if [ -z '
                 '"$s_aws" ]; then echo "CLOCK UNCHECKED: no time from AWS (no answer, or no Date '
                 'header in it): retry this line; if it stays so, compare date -u with a time '
                 'source you trust by hand; step 2 waits for either"; elif [ $(( s_aws - t_host )) '
                 '-le %d ] && [ $(( t_host - s_aws )) -le %d ]; then echo "CLOCK OK (AWS): '
                 '$(( s_aws - t_host )) s apart"; else %s; echo "STOP: the build host\'s clock and '
                 'AWS\'s differ by '
                 'more than %d s (the build host\'s is $w): step 2 computes the deadline from it, '
                 'and the machine\'s own stop, the watchdog, the time checks and the cost follow: '
                 'set it right (for example sudo hwclock -s in WSL2) and run this line again; '
                 'create nothing before CLOCK OK"; fi    # the build host\'s clock before the '
                 'deadline is set' % (CLOCK_REF_URL, CLOCK_SKEW_S, CLOCK_SKEW_S,
                                      self.skew_words('s_aws', 't_host'), CLOCK_SKEW_S))

    def timer(self):
        self.sec('9. The timer check (written once to %s; run after the first login, after the '
                 'setup step, after any reboot and after every run). TIMER-CHECK FAIL: terminate '
                 'at once; TIMER-CHECK UNREACHABLE: retry' % self.tcheck)
        self.add('cat > %s <<\'EOF\'' % shlex.quote(self.tcheck))
        self.add(*timer_check_lines())
        self.add('EOF')
        self.add('bash %s    # after the first login' % shlex.quote(self.tcheck))

    def setup(self, pages, packages=False, trim=False, facts_before=True):
        if facts_before:
            self.add('# the facts before the setup role (the machine as the image has it)')
            self.facts('before', trim)
        self.add('scripts/vm-setup.sh --vm blobstore --perf --hugepages %d    # the setup role '
                 'perf: that many 2 MiB pages on every NUMA node (the layouts\' processes at '
                 'once, run_perf.py --plan prints it)' % pages)
        self.add('bash %s    # after the setup step (a package install may restart services)'
                 % shlex.quote(self.tcheck))
        self.add('# the facts after the setup role (modinfo now, nvme-cli\'s Identify data)')
        self.facts('after')
        if packages:
            self.add('# the packages tied to the kernel release (the extra modules the setup role '
                     'may have installed among them), kept in the run\'s folder for a later '
                     'session whose archive no longer has them')
            self.add('%s bash -s > %s <<\'EOF\'' % (self.ssh, shlex.quote(
                '%s/kernel-packages.tar' % self.kd)))
            self.add('r=$(uname -r); d=$(mktemp -d); cd "$d" || exit 1')
            self.add('pk=$(dpkg-query -W -f=\'${db:Status-Abbrev} ${Package}\\n\' | awk -v r="$r" '
                     '\'$1 == "ii" && index($2, r) { print $2 }\')')
            self.add('echo "kernel $r: $pk" >&2')
            self.add('apt-get download $pk < /dev/null >&2 && tar -cf - ./*.deb')
            self.add('cd / && rm -rf "$d"')
            self.add('EOF')
            self.add('tar -tvf %s    # one .deb per package named in the line above' % shlex.quote(
                '%s/kernel-packages.tar' % self.kd))
        else:
            self.add('# if the setup role cannot install the kernel\'s extra modules package (the '
                     'archive no longer has it), install it from the first small session\'s '
                     'kernel-packages.tar (copy it over, then sudo apt-get install ./<the .deb>)')
        self.add('scripts/vm-run.sh --stage %s --class perf preflight    # deploys the release '
                 'stage and checks the machine' % STAGE_DIR)
        self.stage()

    # -- the modes' work --------------------------------------------------------------------------

    def measured(self):
        a = self.a
        doc = layout_doc(a.layout)
        sv = self.saved(doc)
        est = case_seconds(doc, a.matrix)
        smoke = case_seconds(doc, 'smoke')
        dev = kit()[0].section(doc, 'devices')
        self.sec('10a. Setup: the facts, the setup role, the facts after it, the preflight (the '
                 'governor is the layout\'s: cpufreq.governor, set and recorded by every run)')
        self.setup(pages_of(doc))
        self.sec('10b. The runs in order of value: each must be able to end 30 minutes before the '
                 'hard stop (time check); at the planned end start nothing more')
        self.add('# the layout: %s. The first run (K0) resolves it on the box (auto cores: fio on '
                 'one free physical core of each queue group the kernel host will have, each DN '
                 'on its drive\'s NUMA node, the CNs on the node most DNs use; the drives by '
                 'model, one DN drive per IOMMU group, and the drive of measure-unclean\'s nvme '
                 'base, devices.unclean_select) and '
                 'checks every drive\'s LBA format, its IOMMU group and each NUMA node\'s '
                 'hugepages while the drives are on the kernel driver; it saves the result to %s '
                 'for the later runs' % (a.layout, sv))
        self.refusal_note()
        self.time_check('K0', 'the smoke\'s kernel', self.minutes_of(['kernel'], smoke, 'smoke.'))
        self.perf(a.layout, 'smoke', ['kernel'], save=sv, note='K0: resolves and saves the '
                  'layout, fio\'s CPUs against the kernel\'s queue groups')
        self.after_run('K0')
        self.box_stop_rule()
        self.time_check('K1', 'kernel, kernel_slices4', self.minutes_of(KERNEL_CASES, est))
        self.perf(sv, a.matrix, list(KERNEL_CASES), note='K1: main\'s kernel stack on the drives')
        self.after_run('K1')
        self.add('# the hand-over: the drives of the saved layout to SPDK by whole IOMMU groups')
        self.hand_over([sv])
        self.unclean_var(sv)
        self.add('# one run at a time, each collected when it ends: a hard stop loses at most the '
                 'run in progress')
        cases = [c for c in case_names(a.matrix) if c not in KERNEL_CASES]
        for rid, label, run_cases in spdk_runs(cases):
            self.time_check(rid, ', '.join(run_cases), self.minutes_of(run_cases, est))
            self.perf(sv, a.matrix, run_cases, note='%s %s' % (rid, label))
            if rid == 'S1':
                self.drive_sanity('the drive-sanity check: FAIL: collect, terminate, ask')
            self.after_run(rid)
            if rid == UNCLEAN_AFTER:
                self.unclean('S6', 'UNCLEAN', bool(dev.get('unclean_blk4k')), False,
                             self.a.minutes.get('measure-unclean', UNCLEAN_MIN['full']))
        self.add('# the list is done, or the planned end came: start nothing more; a failed case '
                 'gets one re-run here if the time check allows')

    def rehearsal(self):
        a = self.a
        mdoc = layout_doc(a.layout)
        rdoc = layout_doc(LAYOUTS['rehearsal'])
        msv, rsv = self.saved(mdoc), self.saved(rdoc)
        smoke = case_seconds(mdoc, 'smoke')
        rest = case_seconds(rdoc, 'aws-reduced')
        dns = max(pcie_dns(mdoc), pcie_dns(rdoc))
        self.sec('10a. Setup: the facts (compare the model, the formats, the PCI layout with the '
                 'small instance\'s; whether IOMMU groups exist, and how many hold the '
                 'instance-store drives: the kit takes one DN drive per group, and with fewer '
                 'groups than the layouts\' %d DNs the hand-over refuses, the stop rule after K0), '
                 'the setup role, the facts after it, the preflight; the governor is the layouts\' '
                 '(cpufreq.governor): whether the box takes it shows in K0\'s table header' % dns)
        self.setup(max(pages_of(mdoc), pages_of(rdoc)))
        self.sec('10b. The kernel phase (the drives on the kernel driver): each layout resolved '
                 'and saved on the box; then the hand-over, pass 1, pass 2, measure-unclean')
        self.refusal_note()
        self.time_check('K0', 'the smoke\'s kernel at real sizes', self.minutes_of(
            ['kernel'], smoke, 'smoke.'))
        self.perf(a.layout, 'smoke', ['kernel'], save=msv, note='K0: the measured layout, '
                  'resolved and saved; fio\'s CPUs against the kernel\'s queue groups')
        self.after_run('K0')
        self.box_stop_rule()
        self.time_check('K1', 'kernel, kernel_slices4 at small sizes', self.minutes_of(
            KERNEL_CASES, rest))
        self.perf(LAYOUTS['rehearsal'], 'aws-reduced', list(KERNEL_CASES), save=rsv,
                  note='K1: the rehearsal layout, resolved and saved')
        self.after_run('K1')
        self.add('# the hand-over: the drives of both saved layouts to SPDK, by whole IOMMU groups')
        self.hand_over([msv, rsv])
        self.unclean_var(msv)
        self.add('# pass 1, real sizes: the first bring-up at real size on the drives (its table '
                 'carries no discard banner: never quote it)')
        p1 = ['raw', 'stock', 'dnv_base']
        self.time_check('P1', ', '.join(p1), self.minutes_of(p1, smoke, 'smoke.'))
        self.perf(msv, 'smoke', p1, note='P1: pass 1 on the measured layout')
        self.after_run('P1')
        self.add('# pass 2, small sizes: every case of aws-reduced but the kernel\'s (raw, stock '
                 'and dnv_base again among them), in the measured run\'s runs and order')
        cases = [c for c in case_names('aws-reduced') if c not in KERNEL_CASES]
        for rid, label, run_cases in spdk_runs(cases):
            self.time_check(rid, ', '.join(run_cases), self.minutes_of(run_cases, rest))
            self.perf(rsv, 'aws-reduced', run_cases, note='%s %s (pass 2)' % (rid, label))
            if rid == 'S1':
                self.drive_sanity('the drive-sanity figures for the bar before go C (a fail here '
                                  'is not a stop: bring it to the note for go C)')
            self.after_run(rid)
        dev = kit()[0].section(mdoc, 'devices')
        self.unclean('U', 'UNCLEAN', bool(dev.get('unclean_blk4k')), True,
                     self.a.minutes.get('measure-unclean', UNCLEAN_MIN['quick']))
        self.add('# also for the note for go C: each run\'s wall time, bring-up and teardown '
                 'seconds at real size (pass 1), the fill rate, the kernel\'s queue groups; the '
                 'measured run\'s estimate again from them (--case-minutes)')

    def rehearsal_runs(self):
        """A second rehearsal (--runs): the setup, K0 (it resolves and saves the measured
        layout), the hand-over of that layout's drives, then only the measured run's runs named,
        at real size on the measured layout, as the measured run prints them (S1's drive-sanity
        check with them): what the first rehearsal's small sizes could not show."""
        a = self.a
        doc = layout_doc(a.layout)
        sv = self.saved(doc)
        est = case_seconds(doc, a.matrix)
        smoke = case_seconds(doc, 'smoke')
        self.sec('10a. Setup: the facts, the setup role, the facts after it, the preflight (the '
                 'governor is the layout\'s: cpufreq.governor, set and recorded by every run)')
        self.setup(pages_of(doc))
        self.sec('10b. A second rehearsal: K0, the hand-over, then %s of the measured run at real '
                 'size on %s (each must be able to end 30 minutes before the hard stop; at the '
                 'planned end start nothing more)' % (', '.join(a.run_list), a.layout))
        self.refusal_note()
        self.time_check('K0', 'the smoke\'s kernel', self.minutes_of(['kernel'], smoke, 'smoke.'))
        self.perf(a.layout, 'smoke', ['kernel'], save=sv, note='K0: resolves and saves the '
                  'layout, fio\'s CPUs against the kernel\'s queue groups')
        self.after_run('K0')
        self.box_stop_rule()
        self.add('# the hand-over: the drives of the saved layout to SPDK by whole IOMMU groups')
        self.hand_over([sv])
        cases = [c for c in case_names(a.matrix) if c not in KERNEL_CASES]
        for rid, label, run_cases in spdk_runs(cases):
            if rid not in a.run_list:
                continue
            self.time_check(rid, ', '.join(run_cases), self.minutes_of(run_cases, est))
            self.perf(sv, a.matrix, run_cases, note='%s %s (real size)' % (rid, label))
            if rid == 'S1':
                self.drive_sanity('the drive-sanity check at real size, for the bar before go C '
                                  '(a fail here is not a stop: bring it to the note for go C)')
            self.after_run(rid)
        self.add('# the runs are done, or the planned end came: start nothing more; for the note '
                 'for go C, each run\'s wall time against its estimate (--case-minutes)')

    def small(self):
        a = self.a
        sdoc = layout_doc(LAYOUTS['small'])
        ddoc = layout_doc(LAYOUTS['small-drive'])
        lane = case_seconds(sdoc, 'lane')
        drive = case_seconds(ddoc, 'lane')
        steps = a.step_list
        if 'S2' in steps:
            self.sec('10 S2. The facts, with the trim test of the instance-store drive (first '
                     'session; later sessions leave --trim-test out). Decision point: one LBA '
                     'format of 512-byte blocks and no Format command is expected; a 4096-byte '
                     'format: stop and ask')
            self.facts('before', trim=True)
        if 'S3' in steps:
            self.sec('10 S3. The setup role perf, its first run anywhere; the timer check; the '
                     'facts after it; the kernel release\'s packages; the preflight')
            self.setup(max(pages_of(sdoc), pages_of(ddoc)), packages=True, facts_before=False)
        if 'S4' in steps:
            self.sec('10 S4. The kernel stack\'s first run (loop devices over files), then the '
                     'lane matrix twice, on %s' % LAYOUTS['small'])
            self.time_check('S4a', 'kernel, kernel_slices4', self.minutes_of(KERNEL_CASES, lane))
            self.perf(LAYOUTS['small'], 'lane', list(KERNEL_CASES), note='S4a: main\'s kernel '
                      'stack, its first run')
            self.after_run('S4a')
            names = case_names('lane')
            self.time_check('S4b', 'the lane matrix twice', self.minutes_of(names, lane,
                                                                              repeat=2))
            self.perf(LAYOUTS['small'], 'lane', repeat=2, note='S4b: every case of the lane '
                      'matrix, twice')
            self.after_run('S4b')
        if 'S5' in steps:
            sv = self.saved(ddoc)
            self.sec('10 S5. The userspace NVMe path on the instance-store drive through dnv_blk4k '
                     '(%s): resolved while on the kernel driver, handed to SPDK, raw and dnv_legs1 '
                     'twice, measure-unclean, dnv_legs1 over the store it left, handed back'
                     % LAYOUTS['small-drive'])
            self.add(self.remote_kit('--resolve-only --layout %s --save-resolved %s'
                                     % (LAYOUTS['small-drive'], sv)) +
                     '    # resolves the drive by model, checks its LBA format, records its IOMMU '
                     'group; starts nothing')
            self.add('DRIVE=$(%s)    # the drive\'s PCI address' % self.remote(
                'jq', '-r', DRIVE_FILTER, sv))
            self.record('DRIVE')
            self.hand_over([sv])
            only = ['raw', 'dnv_legs1']
            self.time_check('S5a', 'raw, dnv_legs1 twice', self.minutes_of(only, drive,
                                                                             repeat=2))
            self.perf(sv, 'lane', only, repeat=2, note='S5a: the bare drive and the adapter\'s '
                      'rows, the one-leg dnv case, twice in the order raw, dnv_legs1, raw, '
                      'dnv_legs1; no dnv_legs1 meets a store of an earlier run (the first deletes '
                      'its own at its teardown, raw writes over the start of the drive): S5c does')
            self.after_run('S5a')
            self.unclean('S5b', 'DRIVE', True, True,
                         self.a.minutes.get('measure-unclean', UNCLEAN_MIN['quick']))
            self.time_check('S5c', 'dnv_legs1 once more', self.minutes_of(['dnv_legs1'], drive))
            self.perf(sv, 'lane', ['dnv_legs1'], note='S5c: the one-leg dnv case over the store '
                      'measure-unclean left at the start of the drive (%s): the kit deletes it '
                      'through the DN\'s adapter before the DN\'s first converge, and the DN '
                      'formats; the first run of that path on a drive' % UNCLEAN_STORE)
            self.after_run('S5c')
            self.add('R=$(ls -1d "$DNV_RESULTS_DIR"/*-perf | tail -n 1); grep -rh '
                     '--include=test.log -e \'by an earlier run\' -e \'no store of an earlier '
                     'run\' -e \'no store loaded or deleted\' "$R"; grep -rqs --include=test.log '
                     '\'deleted lvol store %s (\' "$R" && echo "STALE STORE CLEARED: the DN\'s '
                     'drive held measure-unclean\'s store, deleted through its adapter" || echo '
                     '"STALE STORE NOT CLEARED: S5c met no store of measure-unclean\'s (S5b '
                     'skipped or failed?): the path is still untried on a drive; say so in the '
                     'progress log"    # S5c: what the kit found on the drive' % UNCLEAN_STORE)
            self.add('# the drive back to the kernel: it must list it again')
            self.hand_back()
        if 'S6' in steps:
            self.sec('10 S6. One reboot: the machine\'s stop must be armed again for the same '
                     'deadline')
            self.add('%s "sudo systemctl reboot" || true' % self.ssh)
            self.add('sleep 60; %s && echo "LOGIN OK after the reboot (try $i)" || echo "STOP: no '
                     'login after the reboot in %d tries: read the instance\'s state (aws ec2 '
                     'describe-instances --instance-ids $IID), then terminate (step 12)"'
                     % (self.login_loop(), LOGIN_TRIES))
            self.add('bash %s    # after the reboot' % shlex.quote(self.tcheck))
            self.add('# the next vm-run.sh call\'s clean step restores the hugepages and modules '
                     'from the marker (nothing is persistent across a reboot)')

    # -- the end ----------------------------------------------------------------------------------

    def collect(self, saved_files):
        self.sec('11. Collect what the machine still holds (vm-run.sh collected every run that '
                 'ended)')
        self.add('%s "sudo ls -1 ${DNV_VM_DIR:-%s}/runs"    # empty; else a run whose collection '
                 'failed: rsync -a -e "ssh $DNV_SSH_OPTS" "$DNV_TEST_VM:<that folder>/" '
                 '"$DNV_RESULTS_DIR/left-<its name>/"' % (self.ssh, VM_DIR))
        for f in saved_files:
            self.add('%s cat %s > %s    # the layout as the machine resolved it, for the report'
                     % (self.ssh, f, shlex.quote('%s/%s' % (self.kd, f.split('/')[-1]))))

    def nothing_left(self, terminate=True):
        a = self.a
        f = 'Name=tag:Run,Values=%s' % a.run
        if terminate:
            self.sec('12. Termination, then nothing left (every answer recorded for the report)')
            self.add(q('aws', 'ec2', 'terminate-instances', '--instance-ids') + ' "$IID" ' +
                     q('--query', 'TerminatingInstances[0].CurrentState.Name'))
            self.add('TERMINATED_AT=$(date -u +%Y-%m-%dT%H:%M:%SZ)')
            self.record('TERMINATED_AT')
        # S7 too: an instance still shutting-down keeps its network interface, and the group's
        # delete fails (DependencyViolation)
        self.add(q('aws', 'ec2', 'wait', 'instance-terminated', '--instance-ids') + ' "$IID"' +
                 '    # terminated before the checks (the wait gives up after 10 minutes: run it '
                 'again)')
        self.add(q('aws', 'ec2', 'describe-instances', '--instance-ids') + ' "$IID" ' +
                 q('--query', 'Reservations[0].Instances[0].{state:State.Name,reason:'
                   'StateTransitionReason,code:StateReason.Code,launch:LaunchTime}'))
        for args, query in (
                (('describe-instances', '--filters', f, 'Name=instance-state-name,Values=pending,'
                  'running,shutting-down,stopping,stopped'),
                 'Reservations[].Instances[].InstanceId'),
                (('describe-volumes', '--filters', f), 'Volumes[].VolumeId'),
                (('describe-network-interfaces', '--filters', f),
                 'NetworkInterfaces[].NetworkInterfaceId'),
                (('describe-addresses', '--filters', f), 'Addresses[].PublicIp'),
                (('describe-snapshots', '--owner-ids', 'self', '--filters', f),
                 'Snapshots[].SnapshotId'),
                (('describe-images', '--owners', 'self', '--filters', f), 'Images[].ImageId')):
            self.add(q('aws', 'ec2', *args) + ' ' + q('--query', query, '--output', 'text') +
                     '    # empty')
        self.add(q('aws', 'ec2', 'delete-security-group', '--group-id') + ' "$SG"')
        self.add(q('aws', 'ec2', 'delete-key-pair', '--key-name', self.name))
        self.add(q('aws', 'ec2', 'describe-security-groups', '--filters', f, '--query',
                   'SecurityGroups[].GroupId', '--output', 'text') + '    # empty')
        self.add(q('aws', 'ec2', 'describe-key-pairs', '--filters', f, '--query',
                   'KeyPairs[].KeyName', '--output', 'text') + '    # empty')
        self.add('for reg in $(%s); do echo "$reg: $(%s --region "$reg" %s)"; done    # empty in '
                 'every enabled region' % (
                     q('aws', 'ec2', 'describe-regions', '--query', 'Regions[].RegionName',
                       '--output', 'text'),
                     q('aws', 'ec2', 'describe-instances'),
                     q('--filters', 'Name=tag:Project,Values=%s' % PROJECT,
                       'Name=instance-state-name,Values=pending,running,shutting-down,stopping,'
                       'stopped', '--query', 'Reservations[].Instances[].InstanceId',
                       '--output', 'text')))
        self.add('if %s; then kill "$WATCHDOG"; sleep 1; fi; %s && echo "WATCHDOG still running" '
                 '|| echo "watchdog stopped"    # $WATCHDOG killed only if it is the watchdog'
                 % (WATCHDOG_ALIVE, WATCHDOG_ALIVE))
        self.add(q('rm', '-f', self.key, self.key + '.pub') + '; ls %s* 2>/dev/null || echo '
                 '"key file removed"' % shlex.quote(self.key))

    def self_termination(self):
        self.sec('12. S7: the machine\'s own stop at its deadline. Do nothing to the instance until '
                 '$DEADLINE + 5 minutes (the watchdog waits until $WATCHDOG_AT); AWS is asked for '
                 'its state only')
        # The transition reason may carry no time ("User initiated" alone), so the stop's time is
        # read from AWS's state: from S7_FIRST_READ_S before the deadline every S7_READ_S until a
        # read that starts S7_WINDOW_S after it or later (each call cut at S7_CALL_S, an answer
        # lost then counting as none). The stop lies between the last read that found
        # the instance up and the first that found it shutting down or terminated (a read that
        # got no answer counts for neither). early: found shutting down or terminated more than
        # CLOCK_SKEW_S (the clocks' allowance) before the deadline; late: found up at or after
        # the window's end; ok: the bracket wholly inside the window (the last read up no
        # earlier than CLOCK_SKEW_S before the deadline, the first read down ended by the
        # window's end); else unread (a bracket across an edge; or no read found it up before
        # the stop: the line started after it, or AWS did not answer around it), which the
        # check prints as UNTIMED. The line blocks until the window ends and records its own
        # result (each call may be a new shell, and one cut at a time limit leaves
        # nothing); without DEADLINE and IID it reads and records nothing.
        log = shlex.quote('%s/s7-poll.log' % self.kd)
        stamp = '+%Y-%m-%dT%H:%M:%SZ'
        self.add(
            'if [ -n "$DEADLINE" ] && [ -n "$IID" ]; then dl=$(date -u -d "$DEADLINE" +%%s); up=; '
            'down=; until [ $(date -u +%%s) -ge $(( dl - %(first)d )) ]; do sleep %(step)d; done; '
            'while :; do t0=$(date -u +%%s); st=$(timeout %(call)d %(aws)s --instance-ids "$IID" '
            '--query %(q)s --output text); t1=$(date -u +%%s); echo "$(date -u -d @$t0 '
            '+%%H:%%M:%%S) $st" | tee -a %(log)s; case "$st" in pending|running|stopping|stopped) '
            'up=$t0;; shutting-down|terminated) down=$t1; break;; esac; [ $t0 -ge $(( dl + '
            '%(win)d )) ] && break; sleep '
            '%(step)d; done; if [ -n "$down" ] && [ $down -lt $(( dl - %(skew)d )) ]; then '
            'S7_TIME=early; elif [ -n "$up" ] && [ $up -ge $(( dl + %(win)d )) ]; then '
            'S7_TIME=late; elif [ -n "$up" ] && [ -n "$down" ] && [ $up -ge $(( dl - %(skew)d )) '
            '] && [ $down -le $(( dl + %(win)d )) ]; then S7_TIME=ok; '
            'else S7_TIME=unread; fi; SELF_UP_AT=${up:+$(date -u -d @$up %(stamp)s)}; '
            'SELF_STOPPED_AT=${down:+$(date -u -d @$down %(stamp)s)}; case $S7_TIME in ok) echo '
            '"STOPPED between $SELF_UP_AT and $SELF_STOPPED_AT ($(( up - dl )) s and $(( down - '
            'dl )) s from the deadline)";; early) echo "STOPPED BEFORE THE DEADLINE: found '
            'shutting down or terminated $(( dl - down )) s before it: not the deadline\'s '
            'stop";; late) echo "NOT '
            'STOPPED within 5 minutes of $DEADLINE: still up at $SELF_UP_AT";; *) echo "STOP TIME '
            'NOT READ: no two reads bracket the stop inside the window (the reads bracket it '
            'across an edge, this line started after the stop, or AWS did not answer): the '
            'check says UNTIMED";; esac | tee -a '
            '%(log)s; echo "SELF_UP_AT=\'$SELF_UP_AT\'" "SELF_STOPPED_AT=\'$SELF_STOPPED_AT\'" '
            '"S7_TIME=\'$S7_TIME\'" >> %(res)s; else echo "STOP: DEADLINE (\'$DEADLINE\') or IID '
            '(\'$IID\') is empty: . %(res)s first; nothing read, nothing recorded"; fi    # start '
            'it at the latest 2 minutes before $DEADLINE (it waits until then); it reads AWS\'s '
            'state every %(step)d s until 5 minutes after the deadline, so it blocks until then: '
            'run it in the background or detached, never in a call a time limit cuts; it records '
            'its result in resources.env and its reads in s7-poll.log'
            % {'first': S7_FIRST_READ_S, 'step': S7_READ_S, 'win': S7_WINDOW_S,
               'skew': CLOCK_SKEW_S, 'stamp': stamp, 'log': log, 'call': S7_CALL_S,
               'res': shlex.quote(self.res), 'aws': q('aws', 'ec2', 'describe-instances'),
               'q': shlex.quote('Reservations[0].Instances[0].State.Name')})
        # the gate reads the poll's record itself (the poll may run in another shell, or in the
        # background), and without one waits until the poll's last read has ended: the read before
        # the window's end, a step, the last read (two calls cut at S7_CALL_S), and a margin
        last = S7_WINDOW_S + S7_READ_S + 2 * S7_CALL_S + S7_MARGIN_S
        res = shlex.quote(self.res)
        self.add('[ -f %s ] && . %s; if [ -z "$DEADLINE" ] || [ -z "$IID" ]; then echo "STOP: '
                 'DEADLINE or IID is empty: . %s first"; elif case "$S7_TIME" in ok|early|late) '
                 'true;; *) [ $(date -u +%%s) -ge $(( $(date -u -d "$DEADLINE" +%%s) + %d )) ];; '
                 'esac; then echo "checking"; else echo "too early: wait until the line above '
                 'has recorded its reading (S7_TIME in %s), or %d s after $DEADLINE"; fi    # it '
                 'reads resources.env again: the reading the line above recorded there'
                 % (res, res, res, last, res, last))
        self.add('s=$(%s --instance-ids "$IID" --query %s --output text); echo "$s"; case "$s" in '
                 'terminated*Client.InstanceInitiatedShutdown*|shutting-down*Client.Instance'
                 'InitiatedShutdown*) case "$S7_TIME" in ok) echo "SELF-TERMINATION PASS (stopped '
                 'between $SELF_UP_AT and $SELF_STOPPED_AT)";; early) echo "SELF-TERMINATION FAIL: '
                 'the instance stopped itself before its deadline: ask";; late) echo '
                 '"SELF-TERMINATION FAIL: not stopped within 5 minutes of the deadline";; *) echo '
                 '"SELF-TERMINATION UNTIMED: the reason is right, the time of the stop was not '
                 'read (the reads bracket it across an edge of the window, the line above did not '
                 'run, started after the stop, or AWS did not answer around it: its reads in '
                 's7-poll.log)";; esac;; *) echo '
                 '"SELF-TERMINATION FAIL: terminate it now: aws ec2 terminate-instances '
                 '--instance-ids $IID";; esac'
                 % (q('aws', 'ec2', 'describe-instances'), shlex.quote(
                     'Reservations[0].Instances[0].[State.Name,StateReason.Code]')))
        self.add(q('aws', 'ec2', 'describe-instances', '--instance-ids') + ' "$IID" ' +
                 q('--query', 'Reservations[0].Instances[0].{state:State.Name,transition:'
                   'StateTransitionReason,code:StateReason.Code,message:StateReason.Message}') +
                 '    # the reason an instance-initiated shutdown; the time in '
                 'StateTransitionReason, if it carries one, within 5 minutes of $DEADLINE')
        # the watchdog acted only if one of its attempts found the instance still up: an attempt
        # after the machine's own stop (a check run later than $WATCHDOG_AT) finds it
        # shutting-down or terminated, and AWS answers it as well
        self.add('cat %s; grep -qE %s %s && echo "the watchdog acted: the test is void (an '
                 'attempt above found the instance still up)" || echo "the watchdog did not act '
                 '(no terminate attempt, or each found the instance shutting down or terminated '
                 'already)"' % (shlex.quote(self.wd_log), shlex.quote(WATCHDOG_ACTED),
                                shlex.quote(self.wd_log)))
        self.add('TERMINATED_AT=${SELF_STOPPED_AT:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}    # for the '
                 'cost: the first read that found the instance stopped, else now (either an upper '
                 'bound)')
        self.record('TERMINATED_AT')
        self.add('# then nothing left:')
        self.nothing_left(terminate=False)

    def cost(self):
        a = self.a
        self.sec('13. The cost: hours from launch to termination times the price, plus the root '
                 'volume and the address; one Cost Explorer query a day later ($0.01)')
        # the price in the line itself (known when the plan is printed): a new shell has only
        # resources.env's LAUNCH and TERMINATED_AT
        self.add('S=$(( $(date -u -d "$TERMINATED_AT" +%%s) - $(date -u -d "$LAUNCH" +%%s) )); '
                 'awk -v s="$S" -v p=%.4f -v g=%d \'BEGIN { h = s / 3600; printf "%%.3f h: '
                 '$%%.2f instance + $%%.2f root volume + $%%.2f IPv4\\n", h, h * p, g * %s * h / '
                 '%s, h * %s }\'    # p: --price-per-hour' % (a.price_per_hour, a.root_gib,
                                                          GP3_GB_MONTH, HOURS_MONTH, IPV4_HOUR))
        self.add('# a day later, one query (the Run tag counts only once it is an active cost '
                 'allocation tag, which it is not: by the session\'s days and service; other '
                 'costs of the account on those days show too)')
        self.add('aws ce get-cost-and-usage --region us-east-1 --time-period Start=$(date -u -d '
                 '"$LAUNCH" +%%F),End=$(date -u -d @$(( $(date -u -d "$TERMINATED_AT" +%%s) + '
                 '86400 )) +%%F) --granularity DAILY --metrics UnblendedCost --group-by '
                 'Type=DIMENSION,Key=SERVICE    # $%.2f' % CE_QUERY)
        self.sec('14. The progress log: what ran, the results folders, the cost, the running '
                 'total')

    def build(self):
        a = self.a
        self.header()
        launch = a.mode != 'small' or 'S1' in a.step_list
        if launch:
            if a.mode == 'small':
                self.sec('S1. The guard rails for real: the launch checklist in full (record the '
                         'time from launch to the first login)')
            self.preconditions()
            self.deadline_and_key()
            self.security_group()
            self.user_data()
            self.launch()
            self.waits()
            self.watchdog()
            self.login()
            self.timer()
        else:
            self.add('# S1 is not among the steps: the session\'s instance is running; first: . '
                     '%s; . %s/dnv.env; bash %s' % (self.res, self.kd, self.tcheck))
            self.clock_check()
            if a.self_terminate_test:
                self.move_watchdog()
        saved = []
        if a.mode == 'measured':
            self.measured()
            saved = [self.saved(layout_doc(a.layout))]
        elif a.mode == 'rehearsal' and a.run_list:
            self.rehearsal_runs()
            saved = [self.saved(layout_doc(a.layout))]
        elif a.mode == 'rehearsal':
            self.rehearsal()
            saved = [self.saved(layout_doc(a.layout)),
                     self.saved(layout_doc(LAYOUTS['rehearsal']))]
        else:
            self.small()
            if 'S5' in a.step_list:
                saved = [self.saved(layout_doc(LAYOUTS['small-drive']))]
        self.add('# results come back after every run (vm-run.sh collects them): a hard stop '
                 'loses at most the run in progress')
        self.collect(saved)
        if a.self_terminate_test:
            self.self_termination()
        else:
            self.nothing_left()
        self.cost()
        return self.L


def plan(a):
    """The session's commands as lines of text (comments start with #)."""
    check_args(a)
    return Printer(a).build()


def user_data_lines():
    """cloud-init user data, as the body of an unquoted shell heredoc (so ${DEADLINE} and
    ${DEADLINE_CAL} are the launch's, and every other $ is escaped): the deadline file, a script
    that schedules the shutdown at it (at once if it has passed or does not parse), a unit that
    runs the script at every boot, so that the stop survives a reboot, and a second, independent
    stop: a timer at the same instant (OnCalendar, Persistent) that powers the machine off, in
    case a service restart loses the scheduled shutdown. The instance's shutdown behaviour
    terminates it."""
    return [
        '#cloud-config',
        'write_files:',
        '  - path: /etc/dnv-perf-deadline',
        '    content: "${DEADLINE}"',
        '  - path: /usr/local/sbin/dnv-perf-deadline',
        "    permissions: '0755'",
        '    content: |',
        '      #!/bin/sh',
        '      # dnv perf: the hard stop at the deadline in /etc/dnv-perf-deadline, at every boot',
        '      t=\\$(date -u -d "\\$(cat /etc/dnv-perf-deadline)" +%s)',
        '      n=\\$(date -u +%s)',
        '      # a deadline that does not parse stops the machine at once (never no stop)',
        '      [ -n "\\$t" ] || exec /sbin/shutdown -h now',
        '      if [ "\\$t" -le "\\$n" ]; then exec /sbin/shutdown -h now; fi',
        '      exec /sbin/shutdown -h +\\$(( (\\$t - \\$n + 59) / 60 ))',
        '  - path: /etc/systemd/system/dnv-perf-deadline.service',
        '    content: |',
        '      [Unit]',
        '      Description=dnv perf: the hard stop at the deadline',
        '      After=time-sync.target',
        '      [Service]',
        '      Type=oneshot',
        '      ExecStart=/usr/local/sbin/dnv-perf-deadline',
        '      [Install]',
        '      WantedBy=multi-user.target',
        '  - path: /etc/systemd/system/dnv-perf-poweroff.service',
        '    content: |',
        '      [Unit]',
        '      Description=dnv perf: power off at the deadline (the timer\'s)',
        '      [Service]',
        '      Type=oneshot',
        '      ExecStart=/usr/bin/systemctl poweroff',
        '  - path: /etc/systemd/system/dnv-perf-poweroff.timer',
        '    content: |',
        '      [Unit]',
        '      Description=dnv perf: power off at the deadline, beside the scheduled shutdown',
        '      [Timer]',
        '      OnCalendar=${DEADLINE_CAL}',
        '      Persistent=true',
        '      AccuracySec=1s',
        '      Unit=dnv-perf-poweroff.service',
        '      [Install]',
        '      WantedBy=timers.target',
        'runcmd:',
        '  - [systemctl, daemon-reload]',
        '  - [systemctl, enable, --now, dnv-perf-deadline.service]',
        '  - [systemctl, enable, --now, dnv-perf-poweroff.timer]',
    ]


def watchdog_lines():
    """The build host's watchdog as a script for the run's folder (the body of a quoted heredoc):
    sh watchdog.sh <instance id> <UTC time> <region>. It refuses (exit 2, no pid file) an
    argument that is not an instance id, a time that is empty or does not parse, or no region;
    else it writes its pid to watchdog.pid beside it, reads the wall clock every
    WATCHDOG_RETRY_S seconds until the time (so that it also acts after the build host slept),
    then asks AWS to terminate the instance, and again every WATCHDOG_RETRY_S seconds until AWS
    answers shutting-down or terminated (a network that is not back yet after the build host
    woke up fails the first calls). Every attempt is a line of its own: its UTC time, the CLI's
    exit status and the instance's state before and after the call ("previous=running" when the
    watchdog is what stopped it; the S7 check reads that). It gives up only when AWS does not
    know the instance any more (a terminated instance stays listed for about an hour)."""
    return [
        '#!/bin/sh',
        '# the build host\'s watchdog, the second hard stop: terminates instance $1 at $2 (UTC) in '
        'region $3',
        'iid=$1; at=$2; region=$3',
        'now() { date -u +%Y-%m-%dT%H:%M:%SZ; }',
        't=; [ -z "$at" ] || t=$(date -u -d "$at" +%s 2> /dev/null)',
        'if ! printf \'%s\\n\' "$iid" | grep -qxE \'i-[0-9a-f]{8,17}\' || [ -z "$t" ] || '
        '[ -z "$region" ]; then',
        '  echo "$(now) WATCHDOG REFUSED: instance \'$iid\', time \'$at\', region \'$region\': an '
        'instance id, a time that parses and a region are needed"',
        '  exit 2',
        'fi',
        'echo $$ > "$(dirname "$0")/watchdog.pid"',
        'echo "$(now) watchdog $$: terminates $iid in $region at $at"',
        'while [ "$(date -u +%%s)" -lt "$t" ]; do sleep %d; done' % WATCHDOG_RETRY_S,
        'n=0',
        'while :; do',
        '  n=$((n + 1))',
        '  out=$(aws ec2 terminate-instances --region "$region" --instance-ids "$iid" --query '
        '\'TerminatingInstances[0].[PreviousState.Name,CurrentState.Name]\' --output text 2>&1); '
        'rc=$?',
        '  if [ "$rc" -eq 0 ]; then set -- $(printf \'%s\\n\' "$out" | tail -n 1); else set -- '
        'none none; fi',
        '  echo "$(now) terminate attempt $n: rc=$rc previous=${1:-none} current=${2:-none}"',
        '  [ "$rc" -eq 0 ] || printf \'%s\\n\' "$out"',
        '  case ${2:-} in shutting-down | terminated) echo "$(now) watchdog $$: AWS answered $2: '
        'done"; exit 0 ;; esac',
        '  case $out in *InvalidInstanceID.NotFound*) echo "$(now) watchdog $$: AWS does not know '
        '$iid (terminated over an hour ago?): check by the Run tag (step 12)"; exit 3 ;; esac',
        '  sleep %d' % WATCHDOG_RETRY_S,
        'done',
    ]


def timer_check_lines():
    """The timer check as a script for the run's folder (the body of a quoted heredoc): it reads
    the run's resources.env and dnv.env, asks the machine, and prints TIMER-CHECK PASS (exit 0),
    TIMER-CHECK FAIL with what failed and "FAIL: terminate at once" (exit 1), or TIMER-CHECK
    UNREACHABLE when ssh itself failed (exit 255: the timer was not read; exit 2: retry, not a
    verdict that ends the session and its go). It passes when cloud-init
    finished without error, /etc/dnv-perf-deadline holds this run's deadline, the deadline unit is
    enabled and its last run succeeded, a power-off is scheduled within a minute of the deadline
    (/run/systemd/shutdown/scheduled), and the poweroff timer is enabled, active and due within a
    minute of it."""
    return [
        '#!/bin/bash',
        '# the timer check: the machine\'s own hard stop armed for this run\'s deadline',
        'here=$(dirname "$0"); . "$here/resources.env"; . "$here/dnv.env"',
        'D=$(date -u -d "$DEADLINE" +%s)',
        'r=$(ssh $DNV_SSH_OPTS "$DNV_TEST_VM" \'cloud-init status --wait > /dev/null 2>&1; echo '
        '"cloud_init_rc=$?"',
        'cloud-init status 2> /dev/null | sed -n "s/^status: */cloud_init=/p"',
        'echo "file=$(cat /etc/dnv-perf-deadline 2> /dev/null)"',
        'echo "unit_enabled=$(systemctl is-enabled dnv-perf-deadline.service 2> /dev/null)"',
        'systemctl show -p Result -p ExecMainStatus dnv-perf-deadline.service',
        'sudo cat /run/systemd/shutdown/scheduled 2> /dev/null | sed -n '
        '"s/^USEC=/scheduled_usec=/p; s/^MODE=/scheduled_mode=/p"',
        'echo "timer_enabled=$(systemctl is-enabled dnv-perf-poweroff.timer 2> /dev/null)"',
        'echo "timer_active=$(systemctl is-active dnv-perf-poweroff.timer 2> /dev/null)"',
        'echo "timer_next=$(systemctl show -p NextElapseUSecRealtime --value --timestamp=unix '
        'dnv-perf-poweroff.timer 2> /dev/null || systemctl show -p NextElapseUSecRealtime --value '
        'dnv-perf-poweroff.timer)"\')',
        'rc=$?',
        '# ssh itself failed (255: no connection): no answer is no verdict on the timer',
        'if [ "$rc" -eq 255 ]; then',
        '  echo "TIMER-CHECK UNREACHABLE: ssh failed (exit 255), so the timer was not read: retry '
        'in a minute; the machine\'s own stop and the watchdog stand meanwhile; if it stays '
        'unreachable, read the instance\'s state (aws ec2 describe-instances --instance-ids $IID)"',
        '  exit 2',
        'fi',
        'printf \'%s\\n\' "$r"',
        'v() { printf \'%s\\n\' "$r" | sed -n "s/^$1=//p" | head -n 1; }',
        'near() { [ -n "$1" ] && [ "$1" -eq "$1" ] 2> /dev/null && [ $(( $1 - D )) -le 60 ] && '
        '[ $(( D - $1 )) -le 60 ]; }',
        'fail=',
        '[ "$(v cloud_init_rc)" = 0 ] && [ "$(v cloud_init)" = done ] || fail="$fail cloud-init"',
        '[ "$(v file)" = "$DEADLINE" ] || fail="$fail deadline-file"',
        '[ "$(v unit_enabled)" = enabled ] || fail="$fail unit-not-enabled"',
        '[ "$(v Result)" = success ] && [ "$(v ExecMainStatus)" = 0 ] || fail="$fail unit-failed"',
        'u=$(v scheduled_usec); case $u in "" | *[!0-9]*) u=0 ;; esac',
        '[ "$(v scheduled_mode)" = poweroff ] && near "$(( u / 1000000 ))" || '
        'fail="$fail no-poweroff-scheduled-at-the-deadline"',
        't=$(v timer_next); t=${t#@}',
        'case $t in "" | *[!0-9]*) t=$(date -u -d "$(v timer_next)" +%s 2> /dev/null) ;; esac',
        '[ "$(v timer_enabled)" = enabled ] && [ "$(v timer_active)" = active ] && near "$t" || '
        'fail="$fail poweroff-timer"',
        'if [ -z "$fail" ]; then echo "TIMER-CHECK PASS (deadline $DEADLINE)"; exit 0; fi',
        'echo "TIMER-CHECK FAIL:$fail"',
        'echo "FAIL: terminate at once: aws ec2 terminate-instances --instance-ids $IID"',
        'exit 1',
    ]


def parse(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.split('\n\n')[0],
                                 formatter_class=argparse.RawDescriptionHelpFormatter,
                                 epilog=__doc__.split('\n\n', 1)[1])
    ap.add_argument('--run', required=True, help='the run id (tags, names): 3 to 24 lower case '
                    'letters, digits and "-"')
    ap.add_argument('--mode', default='measured', choices=MODES,
                    help='the session (default %(default)s)')
    ap.add_argument('--region', default=REGION, help='%(default)s only (another needs the '
                    'owner)')
    ap.add_argument('--instance-type', help='default: i4i.2xlarge (small), i4i.metal (the box); '
                    'no other without the owner')
    ap.add_argument('--image-id', help='the AMI id the first session read from the SSM parameter '
                    '(the same image every session): required for every printout that launches '
                    '(the box\'s, and a small one with S1) unless --image-from-ssm')
    ap.add_argument('--image-from-ssm', action='store_true',
                    help='small, with S1: read the image from the SSM parameter (the newest one) '
                    'instead of naming it; for the first session only, or a new image after the '
                    'recorded one can no longer be launched (the small instance\'s pass list '
                    'again before the box)')
    ap.add_argument('--my-ipv4', help='the build host\'s public IPv4 address (the only source '
                    'the group admits, as /32); a placeholder is printed without it')
    ap.add_argument('--hours', type=float, help='planned hours (default: small 3, rehearsal 3, '
                    'measured 9)')
    ap.add_argument('--hard-stop', type=float, help='hours after launch at which every stop '
                    'ends the instance (default: small 4, at most 6; rehearsal 3.5; measured 10)')
    ap.add_argument('--deadline-utc', help='the absolute deadline (YYYY-MM-DDTHH:MM:SSZ); by '
                    'default computed at launch time from --hard-stop')
    ap.add_argument('--root-gib', type=int, default=100, help='gp3 root volume (default 100)')
    ap.add_argument('--matrix', default='aws-reduced',
                    help='the measured run\'s matrix: aws-reduced (default) or aws-full')
    ap.add_argument('--key-dir', help='the run\'s untracked folder for the key, the user data, '
                    'resources.env and the results (default results/aws/<run>, relative to the '
                    'working folder: run from spdk_prototype/, where git ignores results/)')
    ap.add_argument('--layout', default=DEFAULT_LAYOUT,
                    help='the measured layout (default %(default)s): the measured run\'s, and the '
                    'rehearsal\'s kernel smoke and pass 1')
    ap.add_argument('--price-per-hour', type=float,
                    help='the instance\'s on-demand price read that day (required): the cost '
                    'lines and the cap\'s check (go B, go C); at most 1.0 for a small instance')
    ap.add_argument('--runs', help='rehearsal: a second rehearsal of these runs of the measured '
                    'run (e.g. S1,S5), at real size on the measured layout: the setup, K0 (it '
                    'resolves and saves the layout), the hand-over and these runs, nothing else')
    ap.add_argument('--steps', help='small: the steps this session prints, e.g. S1,S2,S3 '
                    '(default S1 to S6; S7 is --self-terminate-test)')
    ap.add_argument('--self-terminate-test', action='store_true',
                    help='small: S7, leave the instance to its own deadline (the watchdog 10 '
                    'minutes later) and print the checks after it')
    ap.add_argument('--spent', type=float,
                    help='the running total in dollars of this go\'s earlier sessions (the '
                    'progress log\'s): a small session is refused when it and this session\'s '
                    'cost at its last stop would pass go A\'s $10; the box\'s go covers one '
                    'launch (0); without it a reminder is printed')
    ap.add_argument('--spent-total', type=float,
                    help='the running total in dollars of every earlier session of the plan, '
                    'every go (the progress log\'s): refused when it and this session\'s cost '
                    'at its last stop would pass the $200 ceiling; without it a reminder is '
                    'printed')
    ap.add_argument('--case-minutes', help='minutes per case that replace the kit\'s estimates '
                    'in the time checks, e.g. raw=69,stock=51 (smoke.<case> for the smoke\'s '
                    'runs, measure-unclean for measure-unclean)')
    return ap.parse_args(argv)


def main(argv=None):
    a = parse(argv)
    try:
        lines = plan(a)
    except PlanError as e:
        sys.stderr.write('aws_plan: %s\n' % e)
        return 2
    sys.stdout.write('\n'.join(lines) + '\n')
    return 0


if __name__ == '__main__':
    sys.exit(main())

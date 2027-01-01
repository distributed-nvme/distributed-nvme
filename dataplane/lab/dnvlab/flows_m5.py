# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The failover flows: each case of the lane suite "lab" (lab/tests/run_lab.py runs
flows_m5.<case> as lab.<case>).

The cases drive the Go agents (dnv-agent-test dn|cn beside each node's dnv_tgt) as the scripted
worker: syncups, the fence round (goagents.fence_round: every side of the pool its SyncupSide
with the new fence, the new primary's SyncupCntlr then relaying the confirmations), the
release HOLD and FLIP of a planned handover, typed reads; the agents' own loops (the fence
watch of a deposed primary) act by themselves. What an agent did is read from its log (World
.agent_mark): its mutating dnv_tgt calls ("tgt rpc" records, with their params) and the CN
agent's timeline events; a point inside a CN agent's converge where a case acts (the deposed
teardown's frozen and detaching) is a hold of its test hooks (World.hold). The checks read the
nodes' SPDK and the legs directly.

Every case: the timer rule and the CN processes' dup_host_policy (failover.start_world), a pool
p1 (one slice, 3-leg mirrors) whose first cntlr (CN A, cn_a) is primary at term 1 and CN B
(cn_b) standby, one volume of 192 MiB served as a namespace to both hosts (the kernel host's
native multipath head with a path through each CN, the SPDK host's controller h{sp}{ss} with the
same two paths), then its parts, then flows.finish (every pool sound, the model agrees,
the hosts off, everything deleted, nothing left). A failover runs under the host check
(hostcheck.HostCheck: both journaled loads, verified twice, the kernel log, the paths) and its
pause guard (pause_guard: the kernel host's longest IO and the SPDK host's longest time without
a successful IO below T_io plus the time the case itself holds the failover). Parts
are written relative to the pool's primary at the time (A is the primary, B the other CN), so
that --parts a,c runs some of them alone; the recorded run runs them all.

  standby             (a) a standby's exact RPCs and its
                      bare state (gate no_base, no lease, a read through it ANA Inaccessible,
                      no DN admitting its host); (b) a standby added to a serving pool, its path
                      joining the head inaccessible, no pause; (c) the standby's process killed
                      and started again under the host check
  planned_handover    (a) A to B (HOLD, then FLIP), the release's
                      exact RPCs, clean starts and load, no lease wait (skipped on that
                      evidence), the pause; (b) back to A (its released gate set to pass after
                      the attach); (c) a release that finds its gate suspended with the action
                      resume (resumed, then suspended with the fail action before the unload)
  takeover            (a) kill -9 under the
                      fresh-cluster writer, the metadata image checked by bsinspect, a dirty
                      load, the takeover time; (b) back, with a DN restarted inside the
                      worker's fence (it admits only the new host from its local store); (c) a
                      fence held at one DN (the worker's round leaves it out: no start, no
                      stack, the hosts wait); (d) three pools
                      and one CN cut off by nftables (the case's world gives every process a
                      loopback address of its own, --addrs, each CN agent --leg-src-addr, and
                      DN disks of 8 GiB for the three pools at four slices), each moved pool's
                      promotion checked and its pause guarded; while the drops stand, the cut
                      CN frozen by its own fence watch and a read through its gate answering a
                      path status
  deposed_primary     (a) fenced while serving (the worker's
                      fence round one DN at a time): DN-side write counters and superblock
                      bytes flat from each DN's confirmation to the new primary's first attach,
                      the old primary frozen within a lease, its agent's fence watch's deposed
                      teardown (exact RPCs), the out legs back; (e, inside a) a
                      single-path host on the old primary (a volume and subsystem of its own)
                      waits while the old primary is deposed (the host process: its listener
                      inaccessible for about 2 s of it, the fence watch held at its freeze until
                      the new primary serves; at its ANATT, 10 s, it would fail the write; the
                      Linux host is not tried on one path); (b) deposed while every
                      leg still admits it: frozen, its listener kept optimized under the loads
                      (refused at it), counters and leg bytes flat from its freeze to its last
                      detach; (c) a hung primary (SIGSTOP); (d) a re-promoted node tears down
                      a stale stack first, also with its local store lost
  host_acl            an empty list admits nobody, a grant exactly that host;
                      two pools in one CN naming one NQN
  host_cut            a host cut (its IO fails within fast_io_fail_tmo, the other
                      host untouched); a cut while a gate holds IO waits (the same converge
                      pass resumes the gate: the next one removes the host); an emptied list;
                      with restrict_per_listener a reconnect during a hold refused until the
                      old controller is gone
  park                a park longer than the host IO timeout is a pause; parked
                      across a handover; parked wins over read-only
  read_only           reads served, writes, unmaps and Write Zeroes refused through
                      both hosts, the legs unchanged; across a handover
  teardown_ladder     no_thinpool under IO is a pause; the whole ladder down
                      to disable and back, each rung's objects exact on every node; teardown
                      under IO, a stopped DN, a leg bdev claimed by hand

Several slices (stripe/design/DESIGN.md 13.4; --slices 2 or 4): the case's pool has that
many slices, its volume a dnv_stripe over them. A teardown's exact RPCs (a release, the deposed
teardown) delete every volume's stripe after the gates and before the stores, and unload a store
and delete a concat per slice (slice_counts); every promotion builds every slice's store, then
the stripes, then attaches the gates (failover.build_order_problems); takeover (a) inspects every
slice's metadata and wants one dirty load per slice; the ladder's counts are per slice, with a
stripe per volume while the stores are up; the leg bytes deposed (b) and read_only (a) hash
cover every slice's store clusters.

Decision row 25, items (16) and (17): at the levels no_thinpool to no_side, and on a deposed
primary's only path, the host waits (ANA Inaccessible), an SPDK-based host only up to its ANATT
(10 s); no gate mode is added for it.

Noted: the converge resumes any gate it finds suspended on a primary but
for the agent's own snapshot barrier, a test's suspend too (host_cut b); the DN-side write
counters (bdev_get_iostat) do not count Write Zeroes (inspect).
"""

import collections
import errno
import os
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import bitmap, faults, faults_m6, flows, goagents, hazard, names, pbconv, world
from . import failover as fo
from . import host as lhost
from . import hostcheck as hck
from . import inspect as lin
from . import loads
from . import rpc as lrpc
from . import sizes as sz
from . import status as lstatus
import checker  # noqa: E402  (mirror/test/harness)
import common  # noqa: E402
from common import TestFail, check, log  # noqa: E402

MiB = sz.MiB
BLOCK = sz.BLOCK_SIZE
POOL = 'p1'
VOL_MIB = 192                   # SPDK load [0, n/2), kernel [n/2, 3n/4), fresh
SMALL_MIB = 64
NO_PAUSE_MS = 1000              # a host that should see no pause
HOST_BACK_S = 30.0              # takeover (d): the host process's paths back after the cut
CUT_READ_GAP_S = 0.1            # takeover (d): between two reads through the cut CN's gate
READ_OK = ('zeros', 'data')     # the kinds of a read that succeeded (hazard.read_kind)
LEVEL_HOLD_S = 10.0             # teardown_ladder (a): the time at no_thinpool
SINGLE_CTRLR = 'labsingle'      # deposed_primary (e): the host process's one-path controller
SINGLE_VOLUME = 'vsingle'       # its volume, in a subsystem of its own
CUT_FAST_IO_FAIL_S = 5          # host_cut: the cut host fails its IO after 5 s
CUT_CTRL_LOSS_S = 30
HOLD_SUSPEND_MS = 10000         # a snapshot barrier's suspend (planned_handover c, host_cut b)
RECONNECT_HOLD_MS = 8000        # host_cut (d): below the target's 10 s reset of a host reset
FROZEN_HOLD_S = 2.5             # deposed_primary (b): frozen, its listener still optimized
NEXT_FREE = 8                   # deposed_primary (b): the store's next free clusters hashed
GATE_QUEUE_LIMIT = 1024         # the CN agent's gates' queue_limit (cnagent gateQueueLimit)
REMOVE_HOST_TIMEOUT_MS = 15000  # its nvmf_subsystem_remove_host (common.RemoveHostTimeoutMs)
STANDBY_WRITES = ['nvmf_create_subsystem', 'dnv_gate_create', 'nvmf_subsystem_add_ns',
                  'nvmf_subsystem_add_listener', 'nvmf_subsystem_add_host',
                  'nvmf_subsystem_add_host']

Result = flows.Result


# -- pure helpers ----------------------------------------------------------------------------------

# The JSON-RPC defaults of params a check names: a key the agent omits takes the server's
# default (nvmf_create_subsystem's request is zeroed before its decode: spdk-26.09
# lib/nvmf/nvmf_rpc.c rpc_nvmf_create_subsystem)
RPC_DEFAULTS = {'nvmf_create_subsystem': {'allow_any_host': False}}


def subset_problems(have, want, what='', defaults=None):
    """Texts naming every key of want whose value differs in have (dicts, nested by key); a
    key have omits takes its value in defaults (the RPC's own default), if it names one."""
    out = []
    for k, v in want.items():
        h = (have or {}).get(k)
        if defaults and k in defaults and k not in (have or {}):
            h = defaults[k]
        if isinstance(v, dict):
            out += subset_problems(h if isinstance(h, dict) else {}, v, '%s%s.' % (what, k))
        elif h != v:
            out.append('%s%s %r, want %r' % (what, k, h, v))
    return out


def order_problems(methods, first, then):
    """[] if every call of `first` comes before the first call of `then` in methods."""
    if then not in methods or first not in methods:
        return []
    last_first = max(i for i, m in enumerate(methods) if m == first)
    first_then = methods.index(then)
    if last_first > first_then:
        return ['%s (call %d) after %s (call %d)' % (first, last_first, then, first_then)]
    return []


def teardown_before_attach(methods):
    """[] if every write of a deposed teardown (freeze, stripe deletes over several
    slices, unload, deletes, detaches) comes before the first bdev_nvme_attach_controller of
    the new term."""
    tear = ('dnv_mirror_freeze', 'dnv_stripe_delete', 'bdev_lvol_unload_lvstore',
            'dnv_concat_delete', 'dnv_mirror_delete', 'bdev_nvme_detach_controller')
    if 'bdev_nvme_attach_controller' not in methods:
        return ['no bdev_nvme_attach_controller in the new term']
    first = methods.index('bdev_nvme_attach_controller')
    late = [(i, m) for i, m in enumerate(methods) if m in tear and i > first]
    if late:
        return ['teardown calls after the first attach (call %d): %s' % (first, late[:4])]
    if not any(m == 'dnv_mirror_freeze' for m in methods[:first]):
        return ['no dnv_mirror_freeze before the first attach: the stale stack was not torn down']
    return []


def ladder_expect(level, groups=2, legs=6, volumes=1, slices=1):
    """What each role holds of a pool at a level: {'primary': {...}, 'standby': {...}, 'dn':
    {...}}; listener and gate None where the subsystem is gone. Over several slices a concat and a
    store per slice, an lvol per volume and slice, and a stripe per volume while the stores are up
    (the no_thinpool rung deletes them)."""
    up = level in ('readwrite', 'readonly', 'no_clone')
    host = level != 'disable'
    mode = {'readwrite': 'pass', 'readonly': 'fail_writes', 'no_clone': 'fail_writes'}
    prim = {'subsystem': host, 'listener': None if not host else
            ('optimized' if up else 'inaccessible'),
            'gate': None if not host else ('active' if up else 'no_base'),
            'gate_mode': mode.get(level),
            'ctrlrs': legs if level not in ('no_side', 'disable') else 0,
            'mirrors': groups if up or level == 'no_thinpool' else 0,
            'concats': slices if up else 0, 'stores': slices if up else 0,
            'lvols': volumes * slices if up else 0,
            'stripes': volumes if up and slices > 1 else 0}
    stby = {'subsystem': host, 'listener': 'inaccessible' if host else None,
            'gate': 'no_base' if host else None, 'gate_mode': None, 'ctrlrs': 0, 'mirrors': 0,
            'concats': 0, 'stores': 0, 'lvols': 0, 'stripes': 0}
    dnx = {'sides': legs, 'exports': 0 if level in ('no_side', 'disable') else legs}
    return {'primary': prim, 'standby': stby, 'dn': dnx}


def ladder_problems(have, want):
    """Texts naming every count or state of have that differs from want (ladder_expect's
    shape, have per node: {'primary': {...}, 'standby': {...}, 'dn': {dn: {...}}})."""
    out = []
    for role in ('primary', 'standby'):
        for k, v in want[role].items():
            if k == 'gate_mode' and v is None:
                continue
            if have[role].get(k) != v:
                out.append('%s: %s %r, want %r' % (role, k, have[role].get(k), v))
    total = {k: sum(int(d.get(k) or 0) for d in have['dn'].values()) for k in want['dn']}
    for k, v in want['dn'].items():
        if total[k] != v:
            out.append('DNs: %s %d, want %d' % (k, total[k], v))
    return out


def slice_counts(p):
    """teardown_pattern's per-slice counts of pool p (a model Pool): a store and a concat per
    slice, and over several slices a stripe per volume made in every slice."""
    n = len(p.slices)
    stripes = sum(1 for v in p.volumes if all(v.created.values())) if n > 1 else 0
    return {'stores': n, 'concats': n, 'stripes': stripes}


def source_problems(entries, ctrlrs, addr):
    """Texts naming each controller of ctrlrs (names) that entries (lstatus.nvme_controllers:
    {name: bdev_nvme_get_controllers entry}) does not list or lists with no path, and each path
    of a listed one whose source address (its "host" object's addr) is not addr. [] when every
    path leaves from addr, as a CN agent started with --leg-src-addr addr attaches its legs
    (takeover d: a drop of that address's packets cuts them)."""
    out = []
    for name in ctrlrs:
        e = (entries or {}).get(name)
        if e is None:
            out.append('%s: not listed' % name)
            continue
        paths = e.get('ctrlrs') or ()
        if not paths:
            out.append('%s: no path' % name)
        for i, x in enumerate(paths):
            have = (x.get('host') or {}).get('addr')
            if have != addr:
                trid = x.get('trid') or {}
                out.append('%s path %d (to %s:%s): source address %r, want %r'
                           % (name, i, trid.get('traddr'), trid.get('trsvcid'), have, addr))
    return out


def _read_text(x):
    """A read record's answer as a problem names it: its kind, a failure's NVMe status, an
    error's text."""
    if x['kind'] == 'failed':
        return 'failed %s' % hazard.nvme_text(x)
    if x.get('error'):
        return '%s (%s)' % (x['kind'], x['error'])
    return x['kind']


def cut_read_problems(reads, t_cut, t_open, bound_s):
    """Texts of the reads through the cut CN's gate (hazard.OldReads records: start, end, kind,
    sct, ...; monotonic times) that break takeover (d)'s rule: at least hazard.READS_BEFORE reads
    succeeded and ended before the cut (t_cut); every read that started more than bound_s after
    the cut failed with a path status (NVMe status code type 3: the gate's lease lost, or its
    base gone); no read that started after the new primary's listener turned optimized (t_open;
    None: it never did) succeeded, and at least one started after it. A read is judged by its
    start: one that the cut caught in flight may end either way. [] when the rule holds."""
    out = []
    before = sum(1 for x in reads if x['kind'] in READ_OK and x['end'] < t_cut)
    if before < hazard.READS_BEFORE:
        out.append('%d read(s) succeeded and ended before the cut, want at least %d'
                   % (before, hazard.READS_BEFORE))
    for x in reads:
        if x['start'] > t_cut + bound_s and not (x['kind'] == 'failed' and x.get('sct') == 3):
            out.append('a read started %.3f s after the cut answered %s, want a path status '
                       '(type 3)' % (x['start'] - t_cut, _read_text(x)))
    if t_open is None:
        out.append('the new primary\'s listener never turned optimized: no read after it')
        return out
    for x in reads:
        if x['start'] > t_open and x['kind'] in READ_OK:
            out.append('a read started %.3f s after the new primary opened succeeded (%s)'
                       % (x['start'] - t_open, x['kind']))
    if not any(x['start'] > t_open for x in reads):
        out.append('no read started after the new primary opened')
    return out


def _cut_reads_record(reads, t_cut):
    """The reads through the cut CN's gate for takeover (d)'s record: their count by kind, the
    end of the last that succeeded and the start of the first of kind failed (an NVMe status;
    a timeout or an RPC with no answer is no failure here), each in seconds after the cut
    (t_cut), None when there is none."""
    ok = [x for x in reads if x['kind'] in READ_OK]
    failed = [x for x in reads if x['kind'] == 'failed']
    return {'reads': dict(collections.Counter(x['kind'] for x in reads)),
            'last_ok_end_s': hazard.rel(ok[-1]['end'], t_cut) if ok else None,
            'first_failed_start_s': hazard.rel(failed[0]['start'], t_cut) if failed else None}


# -- the case's setup and small tools --------------------------------------------------------------

class Case:
    """A case's World, record, pool, namespace, hosts and timers."""

    def __init__(self, w, kh, t):
        self.w = w
        self.r = w.record
        self.kh = kh
        self.t = t
        self.sh = None
        self.p = None
        self.exp = None
        self.out = Result()

    @property
    def A(self):
        """The pool's primary CN now."""
        return flows.prim_name(self.w, self.p)

    @property
    def B(self):
        """The other CN (the pool's first standby)."""
        return fo.other_cn(self.w, self.p)

    def save(self, name):
        self.w.save_flow(**{name: self.out})


def setup(w, size_mib=VOL_MIB, export=True):
    """The kernel host, the timer rule, the processes, pool p1, a volume served to both hosts
    (export): a Case."""
    kh = flows.kernel_host(w)
    t = fo.start_world(w, kh)
    c = Case(w, kh, t)
    flows.create_pool(w, POOL)
    c.p = w.record.pool(POOL)
    c.sh = flows.spdk_host(w)
    if export:
        c.exp = flows.export_volume(w, c.p, 'v1', size_mib)
        flows.attach_spdk(w, c.sh, c.exp)
        if kh is not None:
            flows.connect_kernel(w, kh, c.exp)
    return c


def marks(w):
    """{node: its agent's log mark} of every node of the World (failover.marks)."""
    return fo.marks(w)


def write_records(w, node, mark):
    """node's agent's mutating dnv_tgt calls since its log mark ("tgt rpc" records: {method,
    params, error, ms, t}), in order."""
    return [x for x in faults.agent_rpcs(w, node, mark)
            if not world.is_read_method(x.get('method') or '')]


def writes(w, node, mark):
    """The methods of node's agent's mutating dnv_tgt calls since its log mark."""
    return [x['method'] for x in write_records(w, node, mark)]


def writes_until(w, node, mark, event):
    """The methods of node's agent's mutating dnv_tgt calls since its log mark, up to its first
    timeline event named event after the mark (a release's calls: up to "released", before the
    FLIP's)."""
    out = []
    for rec in w.agent_records(node, mark):
        if rec.get('msg') == faults.MSG_TIMELINE and rec.get('event') == event:
            break
        if rec.get('msg') == 'tgt rpc' and not world.is_read_method(rec.get('method') or ''):
            out.append(rec.get('method'))
    return out


def agent_rpcs(w, node, mark, methods=None):
    """node's agent's dnv_tgt calls of methods since its log mark (faults.agent_rpcs)."""
    return faults.agent_rpcs(w, node, mark, methods)


def host_nqn(w, pool, cn_name, term=None):
    """The kind-6 host NQN CN cn_name's cntlr of pool connects to the legs with at term
    (default the pool's): one per (cntlr, term)."""
    r = w.record
    p = r.pool(pool)
    ct = r.cntlr(p, cn_name)
    return pbconv.cntlr_host_nqn(r.cluster, p.id, ct.id, p.term if term is None else term)


def leg_nqns_on(w, pool, dn_name):
    """The leg subsystems' NQNs of pool's legs on DN dn_name."""
    r = w.record
    p = r.pool(pool)
    return [names.leg_nqn(r.cluster, p.id, lg.id) for lg in flows.legs_on(w, p, dn_name)]


def pool_objects(w, name, pool):
    """{'ctrlrs', 'mirrors', 'concats', 'stores', 'stripes'} of pool on CN name as the node
    lists them (failover.pool_objects, and its stripes)."""
    r = w.record
    p = r.pool(pool)
    out = dict(fo.pool_objects(w, name, p))
    cid = r.cn(name).id
    stripes = []
    for n in lstatus.stripes(flows.clients(w)(name)):
        b = names.parse_dm(n)
        if b is not None and b.cluster == w.c and b.node == cid and \
                b.kind == names.KIND_STRIPE and b.ids and b.ids[0] == p.id:
            stripes.append(n)
    out['stripes'] = sorted(stripes)
    return out


def own_leg_writes(w, cn_name, pool, cl=None):
    """{leg bdev: write counters} of the pool's leg bdevs on CN cn_name, those it lists
    (bdev_get_iostat there, a read of the test's; cl: a client of the caller's own, for a
    thread beside the one that uses the World's shared client of the node)."""
    r = w.record
    p = r.pool(pool)
    cl = flows.clients(w)(cn_name) if cl is None else cl
    cid = r.cn(cn_name).id
    out = {}
    for _s, _g, lg in r.legs(p):
        b = names.leg_bdev(r.cluster, cid, p.id, lg.id)
        try:
            e = lin.iostat_entry(cl.bdev_get_iostat(b), b)
        except lrpc.RpcError as ex:
            if lrpc.is_not_found(ex):
                continue
            raise
        if e is not None:
            out[b] = lin.write_counters(e)
    return out


def transient(err):
    """An error a caller retries (-EBUSY, -ENOMEM: an unload under a closing bdev)."""
    code = (err or {}).get('code')
    msg = ((err or {}).get('message') or '').lower()
    return code in (-errno.EBUSY, -errno.ENOMEM) or 'busy' in msg or 'memory' in msg


def answer_problems(recs, ok=lambda res: True, what=''):
    """Texts of RPC records (agent_rpcs) that failed (but for a transient error the agent
    retried) or whose result ok() refuses (a record carries its result only when the agent logs
    at debug)."""
    out = []
    for x in recs:
        if x.get('error'):
            if not transient(x['error']):
                out.append('%s%s: error %s' % (what, flows.rpc_line(x), x['error']))
        elif 'result' in x and not ok(x['result']):
            out.append('%s%s: answered %r' % (what, flows.rpc_line(x), x['result']))
    return out


def unload_retry_problems(recs):
    """Texts of a teardown's bdev_lvol_unload_lvstore records (agent_rpcs) where a call other
    than the last of its store did not answer -EBUSY or -ENOMEM (the CN agent sends an unload
    again only after those), or a store's last call answered one."""
    by = {}
    for x in recs:
        by.setdefault((x.get('params') or {}).get('lvs_name'), []).append(x)
    out = []
    for lvs, xs in sorted(by.items(), key=lambda kv: str(kv[0])):
        for x in xs[:-1]:
            if not transient(x.get('error')):
                out.append('%s: unload sent again after %s' % (lvs, x.get('error')
                                                               or x.get('result')))
        if transient(xs[-1].get('error')):
            out.append('%s: the last unload answered %s' % (lvs, xs[-1]['error']))
    return out


def identity(c, what):
    """The identity, the paths, their ANA states and the write cache at the kernel host after a
    role change (flows._check_identity)."""
    if c.kh is None:
        return None
    flows.connect_kernel(c.w, c.kh, c.exp)
    wait_ana(c)
    idn = flows._check_identity(c.w, c.p, c.kh, c.exp)
    return {'what': what, 'paths': [(x['trsvcid'], x['ana_state'], x['cntlid'])
                                     for x in idn['paths']]}


def wait_ana(c, exp=None, pool=None):
    """The kernel host sees each path as the pool's roles want (primary optimized)."""
    if c.kh is None:
        return None
    exp = exp or c.exp
    return c.kh.wait_ana(exp.nqn, exp.nsid, flows.ana_want(c.w, pool or c.p), flows.HOST_WAIT_S)


def gate_pool(w, cn_name, gname):
    """The pool id of gate gname of CN cn_name (its name), or None when it is not one."""
    b = names.parse_dm(gname)
    if b is None or b.cluster != w.c or b.node != w.record.cn(cn_name).id or \
            b.kind != names.KIND_GATE or not b.ids:
        return None
    return b.ids[0]


def spdk_refused(w, exp, cn_name, hostnqn=names.SPDK_HOST_NQN):
    """A connect from the host process to exp's subsystem at CN cn_name with hostnqn must be
    refused (a probe controller, detached at once if admitted); the refusal's text. A refusal
    by the host process itself, -EEXIST for a controller of the same transport ID and host NQN
    it already holds (spdk-26.09/module/bdev/nvme/bdev_nvme.c:6950-6954), never reached the
    CN: TestFail (detach that controller first)."""
    cnode = w.record.cn(cn_name)
    cl = flows.clients(w)(world.HOST)
    try:
        cl.bdev_nvme_attach_controller(flows.PROBE_CTRLR, cnode.addr, cnode.port, exp.nqn,
                                       hostnqn=hostnqn)
    except lrpc.RpcError as e:
        text = lrpc.err_text(e)
        if lrpc.is_errno(e, errno.EEXIST) or 'already exists' in text:
            raise TestFail('the probe of %s on %s was refused by the host process itself, not '
                           'by the CN: %s' % (exp.nqn, cn_name, text))
        return text
    try:
        cl.bdev_nvme_detach_controller(flows.PROBE_CTRLR)
    finally:
        raise TestFail('%s admitted host %s on %s' % (cn_name, hostnqn, exp.nqn))


def kernel_refused(c, exp, cn_name):
    """A kernel connect to exp's subsystem at CN cn_name must be refused; its text."""
    cnode = c.r.cn(cn_name)
    res = c.kh.connect(exp.nqn, cnode.addr, cnode.port, expect_fail=True)
    if exp.nqn in c.kh.connected:
        c.kh.connected.remove(exp.nqn)       # nothing to disconnect at the end
    return res.text()


def connect_retry(fn, timeout=15.0, what='connect'):
    """fn() until it does not raise HostError (a reconnect refused while the old controller is
    still listed, with restrict_per_listener), at most timeout seconds."""
    deadline = time.monotonic() + timeout
    while True:
        try:
            return fn()
        except lhost.HostError as e:
            if time.monotonic() >= deadline:
                raise
            log('%s refused (%s): trying again', what, e)
            time.sleep(1.0)


def gate_state(w, cn_name, gname):
    g = fo.gate_get(w, cn_name, gname) or {}
    return {'state': g.get('state'), 'mode': (g.get('mode') or {}).get('mode'),
            'base': (g.get('base') or {}).get('name') if isinstance(g.get('base'), dict)
            else g.get('base'), 'queued': g.get('queued'), 'hold': g.get('hold'),
            'lease': g.get('lease'), 'counters': g.get('counters')}


def mirror_states(w, cn_name, pool):
    """{mirror: (state, lease.held, term)} of the pool's mirrors on CN cn_name (test client)."""
    r = w.record
    p = r.pool(pool)
    cl = flows.clients(w)(cn_name)
    out = {}
    for _s, g in r.groups(p):
        m = flows.mirror_name(w, p, g, cn_name)
        st = cl.get_mirror(m)
        out[m] = None if st is None else (st.get('state'), (st.get('lease') or {}).get('held'),
                                          st.get('term'))
    return out


def slice_layouts(c, cl, cn_name):
    """[(F3 clusters, concat layout)] of every slice of the case's pool on CN cn_name (its
    client cl), in slice order (inspect.leg_ranges per_slice wants a third item: extra)."""
    w, p = c.w, c.p
    return [(lin.store_clusters(cl, flows.store_name(w, p, i)),
             bitmap.concat_layout(cl.get_concat(flows.concat_name(w, p, cn_name, i))))
            for i in range(len(p.slices))]


def lvol_problems(c, node):
    """Every created volume of the case's pool stands in every slice on node (its typed info,
    a GetCntlrInfo: each lvol row OK), as a load that found every lvol leaves it."""
    rep = goagents.get_cntlr_info(c.w, c.p, node)
    if not rep.HasField('cntlr_info'):
        return ['%s answered no CntlrInfo (code %d)' % (node, rep.agent_reply.code)]
    info = rep.cntlr_info
    ok = pbconv.enum_value('ResStatus', 'RES_STATUS_OK')
    out = []
    for v in c.p.volumes:
        if not all(v.created.values()):
            continue
        lv = info.td_id_to_volume[v.id].slice_id_to_lvol if v.id in info.td_id_to_volume \
            else {}
        for s in c.p.slices:
            if s.id not in lv or lv[s.id].status != ok:
                out.append('volume %s: no lvol in slice %d on %s (%s)'
                           % (v.name, s.idx, node, lv[s.id].details if s.id in lv else
                              'no row'))
    return out


def check_answers(c, node, mark, methods, ok, what):
    probs = answer_problems(agent_rpcs(c.w, node, mark, methods), ok, what)
    check(not probs, '; '.join(probs))


def start_answers_clean(c, node, mark, what):
    """Every dnv_mirror_start node's agent sent since mark answered, and every mirror of the
    case's pool on node reports (its typed MirrorInfo, a GetCntlrInfo) clean_start true and no
    resync (a clean start: the serve step's evidence for opening without the lease wait); the
    names of the mirrors started."""
    recs = agent_rpcs(c.w, node, mark, ['dnv_mirror_start'])
    bad = answer_problems(recs, what=what + ': ')
    rep = goagents.get_cntlr_info(c.w, c.p, node)
    info = rep.cntlr_info if rep.HasField('cntlr_info') else None
    for _s, g in c.r.groups(c.p):
        mi = info.grp_id_to_mirror_info[g.id] if info is not None and \
            g.id in info.grp_id_to_mirror_info else None
        if mi is None:
            bad.append('%s: %s reports no mirror of group %s' % (what, node, names.hex16(g.id)))
        elif not mi.clean_start or mi.resync.active:
            bad.append('%s: %s mirror of group %s: clean_start %s, resync %s'
                       % (what, node, names.hex16(g.id), mi.clean_start, mi.resync.active))
    check(not bad, '; '.join(bad))
    return [(x.get('params') or {}).get('name') for x in recs]


def pause_guard(c, res, kind, what, own_s=0.0):
    """The host check result res of a failover part of kind (failover.FAULT_KINDS)
    within its pause guard (failover.pause_guard_s: the budget's guard, T_io, plus own_s, the
    time the case itself holds the failover): the kernel host's longest IO and the SPDK host's
    longest time without a successful IO (its failures at ANATT do not end its pause). The
    guard in seconds (recorded with the part)."""
    g = fo.pause_guard_s(c.t, kind, own_s)
    probs = fo.pause_problems(res, g, what)
    check(not probs, '; '.join(probs))
    return round(g, 3)


def no_recovery(c, node, offset, what):
    """node's log since offset has no "Performing recovery on blobstore" (a clean load)."""
    n = lin.count_lines(lin.log_since(c.w, node, offset), lin.RECOVERY_TEXT)
    check(n == 0, '%s: %s recovered a store (%d "%s" lines): the load was not clean'
          % (what, node, n, lin.RECOVERY_TEXT))


# -- standby -------------------------------------------------------------------------------------

def _standby_rpcs(c, node, mark, ss, ns):
    """standby (a): the standby's write RPCs since mark, exactly, with their params."""
    w, r, p = c.w, c.r, c.p
    recs = write_records(w, node, mark)
    have = [x['method'] for x in recs]
    check(have == STANDBY_WRITES, '%s (standby): writes %s, want %s' % (node, have,
                                                                       STANDBY_WRITES))
    ct = r.cntlr(p, node)
    lo, hi = names.cntlid_range(ct.slot)
    cnode = r.cn(node)
    gname = fo.gate_name(w, p, ns, node)
    v = r.volume(p, ns.td)
    want = [
        {'nqn': ss.nqn, 'serial_number': ss.serial, 'model_number': names.MODEL,
         'allow_any_host': False, 'ana_reporting': True, 'min_cntlid': lo, 'max_cntlid': hi,
         'max_namespaces': names.MAX_NAMESPACES},
        {'name': gname, 'num_blocks': v.size // BLOCK, 'uuid': ns.uuid, 'block_size': BLOCK,
         'hold_on_error': True, 'hold_deadline_ms': p.hold_ms, 'hold_sc': 2,
         'queue_limit': GATE_QUEUE_LIMIT},
        {'nqn': ss.nqn, 'namespace': {'bdev_name': gname, 'nsid': ns.idx, 'uuid': ns.uuid,
                                      'nguid': ns.nguid, 'anagrpid': ns.idx}},
        {'nqn': ss.nqn, 'listen_address': {'traddr': cnode.addr, 'trsvcid': str(cnode.port)},
         'ana_state': 'inaccessible'},
    ]
    probs = []
    for x, wnt in zip(recs, want):
        probs += subset_problems(x.get('params'), wnt, '%s ' % x['method'],
                                 RPC_DEFAULTS.get(x['method']))
    gp = recs[1].get('params') or {}
    if gp.get('lease_group') is not None or gp.get('lease_term') is not None:
        probs.append('dnv_gate_create of a standby carries a lease: %s' % gp)
    hosts = sorted((x.get('params') or {}).get('host') for x in recs[4:])
    if hosts != sorted(ss.hosts):
        probs.append('hosts added %s, want %s' % (hosts, sorted(ss.hosts)))
    check(not probs, '%s (standby): %s' % (node, '; '.join(probs)))
    return have


def _standby_bare(c, B, ns):
    """standby (a): B holds no stack and no DN admits its host; its gate has no base, no
    lease, A's size and UUID; a read through it completes ANA Inaccessible (3/0x02)."""
    w, r, p = c.w, c.r, c.p
    out = {'bare': flows._check_standby_bare(w, p)}
    gb = gate_state(w, B, fo.gate_name(w, p, ns, B))
    ga = fo.gate_get(w, c.A, fo.gate_name(w, p, ns, c.A)) or {}
    gbf = fo.gate_get(w, B, fo.gate_name(w, p, ns, B)) or {}
    check(gb['state'] == 'no_base' and gb['base'] is None and gb['lease'] is None,
          '%s gate: %s, want no_base, no base, no lease' % (B, gb))
    check((gbf.get('num_blocks'), (gbf.get('uuid') or '').lower())
          == (ga.get('num_blocks'), (ga.get('uuid') or '').lower()),
          '%s gate %s/%s, the primary\'s %s/%s' % (B, gbf.get('num_blocks'), gbf.get('uuid'),
                                                   ga.get('num_blocks'), ga.get('uuid')))
    cl = flows.clients(w)(B)
    gname = fo.gate_name(w, p, ns, B)
    try:
        res = checker.io(cl, gname, 'read', 0, 1)
    finally:
        flows.close_bdev(cl, gname)
    check(res.get('status') != 'success' and int(res.get('nvme_sct', -1)) == 3
          and int(res.get('nvme_sc', -1)) == 2, '%s: a read through the gate without base: '
          '%s, want ANA Inaccessible (3/0x02)' % (B, checker.describe_io(res)))
    out['probe'] = checker.describe_io(res)
    host_b = host_nqn(w, p, B)
    refused = {}
    for d in r.dns_of(p):
        for nqn in leg_nqns_on(w, p, d.name):
            ctrls = [x for x in lstatus.controllers(flows.clients(w)(d.name), nqn)
                     if x.get('hostnqn') == host_b]
            check(not ctrls, '%s: controllers of the standby\'s host on %s: %s' % (d.name, nqn,
                                                                                 ctrls))
        nqn0 = names.leg_nqn(r.cluster, p.id, flows.legs_on(w, p, d.name)[0].id)
        refused[d.name] = flows.attach_refused(w, d.name, nqn0, host_b)
    out['dn_refused'] = refused
    return out


def _standby_a(c, B, ss, ns, mark):
    out = {'rpcs': _standby_rpcs(c, B, mark, ss, ns)}
    out.update(_standby_bare(c, B, ns))
    out['identity'] = identity(c, 'standby (a)')
    return out


def _standby_b(c, B):
    """standby (b): pool p2 on A only, served to both hosts through A; a standby on B
    added under the host check: B builds the standby's objects, its path joins the same head
    inaccessible, no pause. p2 is deleted after."""
    w, r = c.w, c.r
    A = c.A
    flows.create_pool(w, 'p2', cns=[A])
    p2 = r.pool('p2')
    exp2 = flows.export_volume(w, p2, 'v1', SMALL_MIB)
    flows.attach_spdk(w, c.sh, exp2)
    if c.kh is not None:
        flows.connect_kernel(w, c.kh, exp2)
    hc = hck.HostCheck(w, exp2, c.kh, c.sh, name='standby_b')
    hc.begin('add_standby')
    m = w.agent_mark(B)
    fo.add_standby(w, p2, B)
    ss2 = r.subsystem(p2, exp2.ss)
    ns2 = r.namespace(p2, exp2.ns)
    rpcs = _standby_rpcs(Case_for(c, p2), B, m, ss2, ns2)
    if c.kh is not None:
        c.kh.connect_pool(r, p2, ss=exp2.ss, cns=[B])
        c.kh.wait_head(exp2.nqn, exp2.nsid, flows.HOST_WAIT_S, size=exp2.size, paths=2)
        wait_ana(c, exp2, p2)
    c.sh.attach_pool(r, p2, ss=exp2.ss, cns=[B])
    time.sleep(2.0)
    res = hc.end(resync=False)
    check((res.get('spdk') or {}).get('max_pause_ms', 0) < NO_PAUSE_MS,
          'standby (b): the SPDK host paused %s ms' % (res.get('spdk') or {}).get('max_pause_ms'))
    if 'kernel' in res:
        check(res['kernel']['max_io_ms'] < NO_PAUSE_MS, 'standby (b): a kernel IO took %s ms'
              % res['kernel']['max_io_ms'])
    out = {'rpcs': rpcs, 'host': {k: res.get(k) for k in ('spdk', 'kernel')}}
    if c.kh is not None:
        c2 = Case_for(c, p2, exp2)
        out['identity'] = identity(c2, 'standby added (b)')
        c.kh.disconnect(exp2.nqn)
    c.sh.detach(exp2.sp, exp2.ss)
    flows.delete_pool(w, p2)
    return out


def Case_for(c, pool, exp=None):
    """A Case of the same World and hosts for another pool (and namespace)."""
    c2 = Case(c.w, c.kh, c.t)
    c2.sh = c.sh
    c2.p = c.r.pool(pool)
    c2.exp = exp
    return c2


def _standby_c(c, hc, B):
    """standby (c): under the host check B's machine is killed; host IO on A goes on; B started
    again builds the same objects; its path comes back inaccessible; a second syncup writes
    nothing (its agent's log holds no mutating call of it)."""
    w = c.w
    hc.begin('standby_kill')
    hc.fault_at(faults.kill(w, B))
    time.sleep(3.0)
    m = w.agent_mark(B)
    fo.come_back(w, B, 'standby started again')
    have = writes(w, B, m)
    check(sorted(have) == sorted(STANDBY_WRITES), '%s started again wrote %s, want %s'
          % (B, have, STANDBY_WRITES))
    wait_ana(c)
    m2 = w.agent_mark(B)
    rows = goagents.sync_cn(w, B)
    flows.check_rows(rows, '%s: a second syncup' % B)
    again = write_records(w, B, m2)
    check(not again, '%s: a second syncup wrote %s'
          % (B, [(x['method'], x.get('params')) for x in again]))
    res = hc.end(resync=False)
    check(res['spdk']['max_pause_ms'] < NO_PAUSE_MS, 'standby (c): the SPDK host paused %s ms'
          % res['spdk']['max_pause_ms'])
    if 'kernel' in res:
        check(res['kernel']['max_io_ms'] < NO_PAUSE_MS, 'standby (c): a kernel IO took %s ms'
              % res['kernel']['max_io_ms'])
    return {'rpcs': have, 'host': {k: res.get(k) for k in ('spdk', 'kernel', 'kernel_log')}}


def standby(w):
    """A standby holds no stack (exact RPCs; gate no_base;
    a read through it ANA Inaccessible; no DN admits its host); a standby added to a serving
    pool joins the head inaccessible without a pause; the standby's process killed and started
    again under the host check."""
    c = setup(w, export=False)
    w, r, p = c.w, c.r, c.p
    ps = fo.parts(w, 'abc')
    B = c.B
    m = w.agent_mark(B)
    # one record change, one converge: the standby builds its objects in the agent's order
    ss = r.add_subsystem(p, hosts=list(flows.LAB_HOSTS))
    v = r.add_volume(p, 'v1', VOL_MIB * MiB)
    ns = r.add_namespace(p, ss, v)
    fo.sync_cns(w, 'CN converge (subsystem, volume, namespace)')
    c.exp = flows.exp_of(w, p, ns)
    flows.attach_spdk(w, c.sh, c.exp)
    if c.kh is not None:
        flows.connect_kernel(w, c.kh, c.exp)
    if 'a' in ps:
        c.out['a'] = _standby_a(c, B, ss, ns, m)
    if 'b' in ps:
        c.out['b'] = _standby_b(c, B)
    if 'c' in ps:
        hc = hck.HostCheck(w, c.exp, c.kh, c.sh, name='standby')
        c.out['c'] = _standby_c(c, hc, B)
    c.save('standby')
    flows.finish(w, c.kh, c.sh)
    return c.out


# -- planned handover ------------------------------------------------------------------------------

def _handover_checks(c, ho, offset_new, gate_steps=None):
    """The checks of planned_handover (a) on a handover's Result."""
    w, r, p = c.w, c.r, c.p
    old, new = ho.old, ho.new
    have = writes_until(w, old, ho.marks[old], 'released')       # the HOLD, before the FLIP
    pat = fo.teardown_pattern(True, gates=len(r.namespaces(p)), mirrors=len(r.groups(p)),
                              ctrlrs=len(r.legs(p)), ana_groups=len(r.namespaces(p)),
                              gate_steps=gate_steps, **slice_counts(p))
    probs = fo.match_sequence(have, pat)
    probs += unload_retry_problems(agent_rpcs(w, old, ho.marks[old],
                                              ['bdev_lvol_unload_lvstore']))
    check(not probs, '%s: its release wrote %s: %s' % (old, have, '; '.join(probs)))
    check_answers(c, old, ho.marks[old], ['bdev_lvol_unload_lvstore', 'dnv_mirror_stop'],
                  lambda res: res is True, '%s release: ' % old)
    starts = start_answers_clean(c, new, ho.marks[new], new)
    no_recovery(c, new, offset_new, 'handover')
    for d in r.dns_of(p):
        flows._check_dn_admits(w, p, d.name)
    gname = fo.gate_name(w, p, c.exp.ns, new)
    lease = (fo.gate_get(w, new, gname) or {}).get('lease') or {}
    check((lease.get('group'), lease.get('term'), lease.get('lost'))
          == (names.lease_group(r.cluster, p.id), p.term, False),
          '%s gate lease %s, want group %s term %d not lost' % (new, lease,
                                                                names.lease_group(r.cluster,
                                                                                  p.id), p.term))
    lstatus.assert_pool_sound(w, p)
    # the FLIP (failover.handover checked its writes and its bound): measured, as the HOLD's
    # share of its own deadline
    check(ho.settle_s < fo.HOLD_DEADLINE_MS / 1000.0, '%s: the FLIP took %.1f s, past the '
          'HOLD\'s deadline (%d ms)' % (old, ho.settle_s, fo.HOLD_DEADLINE_MS))
    return {'release_rpcs': have, 'starts': starts, 'term': ho.term, 'timing': ho.timing,
            'total_s': ho.total_s, 'release_s': ho.release_s, 'lease_wait_s': ho.lease_wait_s,
            'served_wait_s': ho.served_wait_s, 'settle_s': ho.settle_s, 'flip_s': ho.flip_s,
            'identity': identity(c, 'after the handover to %s' % new)}


def _handover_part(c, hc, fault, gate_steps=None, after_release=None):
    w = c.w
    hc.begin(fault)
    new = c.B
    off = lin.log_size(w, new)
    ho = fo.handover(w, c.p, new, after_release=after_release)
    hc.fault_at(ho.fault_mono)
    res = hc.end()
    out = _handover_checks(c, ho, off, gate_steps)
    out['pause_guard_s'] = pause_guard(c, res, 'handover', fault)
    out['host'] = {k: res.get(k) for k in ('spdk', 'kernel', 'kernel_log', 'paths')}
    out['after_release'] = ho.after_release
    return out, ho


def _handover_b_extra(c, ho):
    """planned_handover (b): the new primary's released gate (fail_all) is set to pass after its
    attach."""
    w, p = c.w, c.p
    gname = fo.gate_name(w, p, c.exp.ns, ho.new)
    recs = [x for x in write_records(w, ho.new, ho.marks[ho.new])
            if (x.get('params') or {}).get('name') == gname]
    ms = [(x['method'], (x.get('params') or {}).get('mode')) for x in recs]
    base = [i for i, (m, _x) in enumerate(ms) if m in ('dnv_gate_attach', 'dnv_gate_resume')]
    mode = [i for i, x in enumerate(ms) if x == ('dnv_gate_set_mode', 'pass')]
    check(base and mode and base[0] < mode[0], '%s gate %s: %s, want an attach (or a resume '
          'of a gate still suspended) then set_mode pass' % (ho.new, gname, ms))
    return ms


def _handover_c(c, hc):
    """planned_handover (c): the release (HOLD) finds its gate suspended with the action resume
    (IO held in it): resume, then suspend with the fail action and the queue, before the unload;
    right after the release the gate's hold action is fail; no base after the unload."""
    w, p = c.w, c.p
    A = c.A
    gname = fo.gate_name(w, p, c.exp.ns, A)
    hc.begin('handover_c')
    t_s = time.monotonic()
    fo.suspend_gate(w, A, gname, HOLD_SUSPEND_MS, 'resume')
    time.sleep(1.0)
    held = gate_state(w, A, gname)

    def after_release():
        return gate_state(w, A, gname)
    new = c.B
    off = lin.log_size(w, new)
    ho = fo.handover(w, p, new, after_release=after_release, what='handover (c)')
    hc.fault_at(ho.fault_mono)
    steps = [('dnv_gate_resume', 1, 1), ('dnv_gate_suspend', 1, 1)]
    out = _handover_checks(c, ho, off, steps)
    ar = ho.after_release
    check(ar['base'] is None and (ar['state'] == 'no_base' or (ar['hold'] or {}).get('action')
                                  == 'fail'),
          '%s gate right after the release: %s, want closed with the fail action' % (A, ar))
    # past the worker's suspend deadline: the gate never reopened its base
    seen = []
    while time.monotonic() < t_s + HOLD_SUSPEND_MS / 1000.0 + 2.0:
        g = gate_state(w, A, gname)
        seen.append((g['state'], g['base']))
        check(g['base'] is None, '%s gate reopened its base %s after the release' % (A,
                                                                                  g['base']))
        time.sleep(0.5)
    res = hc.end()
    # the worker's suspend held the hosts' IO from t_s, before the release
    out['pause_guard_s'] = pause_guard(c, res, 'handover', 'handover (c)',
                                       own_s=ho.fault_mono - t_s)
    out.update(held=held, after_release=ar, states=sorted(set(map(str, seen))),
               host={k: res.get(k) for k in ('spdk', 'kernel', 'kernel_log')})
    return out


def planned_handover(w):
    """The planned handover: A to B under the host check (the release's exact RPCs,
    clean starts, a clean load, no lease wait: skipped on the clean starts, the pause); back to
    A (a released gate set to pass after the attach); a release that finds its gate suspended
    with the action resume."""
    c = setup(w)
    ps = fo.parts(w, 'abc')
    hc = hck.HostCheck(w, c.exp, c.kh, c.sh, name='handover')
    if 'a' in ps:
        c.out['a'], _ho = _handover_part(c, hc, 'handover_a')
    if 'b' in ps:
        c.out['b'], ho = _handover_part(c, hc, 'handover_b')
        c.out['b']['gate_calls'] = _handover_b_extra(c, ho)
    if 'c' in ps:
        c.out['c'] = _handover_c(c, hc)
    c.save('planned_handover')
    flows.finish(w, c.kh, c.sh)
    return c.out


# -- takeover --------------------------------------------------------------------------------------

def _md_inspect(c, path):
    """Between the kill and the promotion (takeover (a)): the metadata mirror's resync source by
    its legs' superblocks, its image, bsinspect over it. Over several slices every slice's metadata
    mirror, its image at path with "-<index>" before the extension: {'slices': [each one's]}."""
    vols = [names.volume_lvol(v.id) for v in c.p.volumes]

    def one(slc, img):
        leg, sbs = lin.md_source_leg(c.w, c.p, slc)
        n = lin.md_image(c.w, c.p, leg, img)
        return {'leg': names.hex16(leg.id), 'superblocks': sbs, 'bytes': n,
                'bsinspect': lin.bsinspect(img, vols)}
    if len(c.p.slices) == 1:
        return one(0, path)
    root, ext = os.path.splitext(path)
    return {'slices': [one(i, '%s-%d%s' % (root, i, ext)) for i in range(len(c.p.slices))]}


def _takeover_a(c, hc):
    """takeover (a): kill -9 of the primary half way through the fresh-cluster writer;
    the metadata image and bsinspect between the kill and the promotion (timed apart); the new
    primary's unclean starts and dirty load; nothing made again; the takeover time."""
    w, p = c.w, c.p
    A, B = c.A, c.B
    hc.begin('takeover_a', fresh=True)
    hc.fresh.wait_fraction(0.5)
    off = lin.log_size(w, B)
    path = os.path.join(w.dir, 'md-before.img')
    to = fo.takeover(w, p, B, inspect_fn=lambda: _md_inspect(c, path))
    hc.fault_at(to.fault_mono)
    readd = fo.legs_back(w, p)
    res = hc.end()
    nsl = len(p.slices)
    for i, ins in enumerate(to.inspect['slices'] if nsl > 1 else [to.inspect]):
        probs = lin.bsinspect_problems(ins['bsinspect'], clean=0)
        check(not probs, 'takeover (a): md-before%s.img: %s'
              % ('' if nsl == 1 else '-%d' % i, '; '.join(probs)))
    n = lin.count_lines(lin.log_since(w, B, off), lin.RECOVERY_TEXT)
    check(n == nsl, 'takeover (a): %s logged "%s" %d times, want %s (one dirty load%s)'
          % (B, lin.RECOVERY_TEXT, n, 'once' if nsl == 1 else '%d times' % nsl,
             '' if nsl == 1 else ' per slice'))
    check_answers(c, B, to.marks[B], ['bdev_lvol_load_lvstore'],
                  lambda x: isinstance(x, dict) and x.get('lvols_found') == x.get('lvols_opened'),
                  'takeover (a) load: ')
    probs = lvol_problems(c, B)
    check(not probs, 'takeover (a): after the dirty load: %s' % '; '.join(probs))
    made = [m for m in writes(w, B, to.marks[B])
            if m in ('bdev_lvol_create', 'bdev_lvol_create_lvstore', 'dnv_mirror_create')]
    check(not made, 'takeover (a): %s made again: %s' % (B, made))
    guard = pause_guard(c, res, 'takeover', 'takeover (a)', own_s=to.inspect_s)
    fo.come_back(w, A)
    wait_ana(c)
    return {'term': to.term, 'timing': to.timing, 'total_s': to.total_s,
            'inspect_s': to.inspect_s, 'lease_wait_s': to.lease_wait_s, 'pause_guard_s': guard,
            'out_legs': readd['out_legs'],
            'inspect': ({k: v for k, v in to.inspect.items() if k != 'superblocks'}
                        if 'slices' not in to.inspect else
                        {'slices': [{k: v for k, v in x.items() if k != 'superblocks'}
                                    for x in to.inspect['slices']]}),
            'resync_s': res.get('resync_s'), 'fresh': res.get('fresh'),
            'host': {k: res.get(k) for k in ('spdk', 'kernel', 'kernel_log', 'paths')},
            'identity': identity(c, 'after the takeover by %s' % B)}


def _takeover_b(c, hc):
    """takeover (b): kill -9 of the primary, the worker's fence round first, then a DN's
    machine is killed and started again, its agent converging from its local store alone (no
    syncup): it admits only the new primary's host of the new term and refuses the old one's;
    then the new primary's converge."""
    w, r, p = c.w, c.r, c.p
    A, B = c.A, c.B
    d2 = r.dns_of(p)[1].name
    host_old = host_nqn(w, p, A)
    seen = {}
    hc.begin('takeover_b')

    def after_fence(fence):
        host_new = host_nqn(w, p, B)
        t_k = faults.kill(w, d2)
        seen['dn_start_s'] = round(faults.restart(w, d2), 3)
        seen['dn_up_after_kill_s'] = round(time.monotonic() - t_k, 3)
        rows = faults_m6.dn_rows(w, d2)
        flows.check_rows(rows, '%s: converge from its local store after a restart' % d2)
        subs = lstatus.subsystems(flows.clients(w)(d2))
        hosts = {}
        for lg in flows.legs_on(w, p, d2):
            nqn = names.leg_nqn(r.cluster, p.id, lg.id)
            hosts[nqn] = lstatus.hosts_of(subs.get(nqn) or {})
            check(hosts[nqn] == [host_new], '%s after its restart: %s admits %s, want [%s]'
                  % (d2, nqn, hosts[nqn], host_new))
        seen['hosts'] = hosts
        seen['old_host_refused'] = flows.attach_refused(w, d2, sorted(hosts)[0], host_old)
    to = fo.takeover(w, p, B, fence_first=True, after_fence=after_fence, what='takeover (b)')
    hc.fault_at(to.fault_mono)
    seen['out_legs'] = fo.legs_back(w, p)['out_legs']
    res = hc.end()
    # the DN restarted inside the fence is the case's own
    guard = pause_guard(c, res, 'takeover', 'takeover (b)', own_s=seen['dn_up_after_kill_s'])
    fo.come_back(w, A)
    wait_ana(c)
    return {'term': to.term, 'timing': to.timing, 'total_s': to.total_s, 'dn_restart': seen,
            'fence': to.fence, 'lease_wait_s': to.lease_wait_s, 'pause_guard_s': guard,
            'host': {k: res.get(k) for k in ('spdk', 'kernel', 'kernel_log')}}


def _held_rows(c, B, rows, held_legs, dn_id):
    """The rows of a converge while the fence of one DN is held: only that DN's legs are not
    attached (their rows, the only errors allowed); everything else not ok is pending (no start,
    no stack); nothing above a mirror is built, the gates have no base and the listener stays
    inaccessible."""
    w, r, p = c.w, c.r, c.p
    for x in flows.problem_rows(rows):
        if x['status'] == 'error':
            ok = x.get('field') == 'leg_id_to_leg' and x.get('ids') and \
                x['ids'][0] in held_legs
            check(ok, 'takeover (c): an error row besides the held legs: %s %s: %s'
                  % (x['object'], x['status'], x['text']))
    cl = flows.clients(w)(B)
    objs = pool_objects(w, B, p)
    check(not objs['concats'] and not objs['stores'] and not objs['stripes'],
          'takeover (c): %s built %s while the fence of DN %s is held'
          % (B, objs['concats'] + objs['stores'] + objs['stripes'], names.hex16(dn_id)))
    g = gate_state(w, B, fo.gate_name(w, p, c.exp.ns, B))
    check(g['base'] is None, 'takeover (c): %s gate has base %s' % (B, g['base']))
    cnode = r.cn(B)
    st = lstatus.ana_states(lstatus.listeners(cl, c.exp.nqn), cnode.addr, cnode.port) or {}
    check(st.get(c.exp.nsid) == 'inaccessible', 'takeover (c): %s listener %s' % (B, st))
    return {'pending': len([x for x in flows.problem_rows(rows) if x['status'] == 'pending']),
            'held_fences': len([x for x in rows if x['status'] == 'error'])}


def _takeover_c(c, hc):
    """takeover (c): kill -9 of the primary; the fence of one DN held for --hold-fence-s
    (failover.hold_fence: the worker's round leaves that DN out, so its sides confirm no new
    term and the new primary's syncups relay no confirmation of its legs): its converges attach
    nothing over that DN, no mirror starts (a start refused for the healthy legs missing; never
    forced), nothing above a mirror is built, the hosts wait; then the round reaches that DN and
    the stack comes up."""
    w, r, p = c.w, c.r, c.p
    A, B = c.A, c.B
    d3 = r.dns_of(p)[-1]
    held_legs = [lg.id for lg in flows.legs_on(w, p, d3.name)]
    hold_s = float(fo.opt(w, 'hold_fence_s', 15.0))
    hc.begin('takeover_c')
    m = marks(w)
    hc.fault_at(faults.kill(w, A))
    term = r.promote(p, B)
    faults.event(w, 'promote', term=term, node=B)
    fo.hold_fence(w, [d3.name])
    passes = []
    t_end = time.monotonic() + hold_s
    try:
        fr = goagents.fence_round(w, p)
        faults.event(w, 'fence_confirmed', term=term, legs=len(fr.confirmed), held=d3.name)
        check(not set(fr.confirmed) & set(held_legs), 'takeover (c): legs of the held %s '
              'confirmed: %s' % (d3.name, sorted(set(fr.confirmed) & set(held_legs))))
        while True:
            passes.append(_held_rows(c, B, goagents.sync_cn(w, B), held_legs, d3.id))
            if time.monotonic() >= t_end:
                break
            time.sleep(min(5.0, max(0.0, t_end - time.monotonic())))
        m_unheld = w.agent_mark(B)
        info = goagents.cntlr_info(w, p, B)
    finally:
        fo.release_fence(w, [d3.name])
    starts = faults.agent_rpcs(w, B, m[B], ['dnv_mirror_start'], until=m_unheld)
    check(all(x.get('error') for x in starts), 'takeover (c): mirror starts while the fence was '
          'held: %s, want every one refused' % [(x['method'], x.get('params'), x.get('error'))
                                                for x in starts])
    check(not any((x.get('params') or {}).get('force') for x in starts),
          'takeover (c): a start carried force')
    running = [names.hex16(g) for g, mi in (info.grp_id_to_mirror_info.items()
                                             if info is not None else ())
               if pbconv.enum_name('MirrorState', mi.state) == 'MIRROR_STATE_RUNNING']
    check(not running, 'takeover (c): mirrors of groups %s run on %s while the fence was held'
          % (running, B))
    fr = goagents.fence_round(w, p)
    faults.event(w, 'fence_confirmed', term=term, legs=len(fr.confirmed))
    rows = goagents.sync_cn(w, B)
    flows.check_rows(rows, 'takeover (c): %s once the fence goes through' % B,
                     lambda x: x['status'] == 'pending')
    goagents.wait_term_served(w, p)
    flows.check_rows(goagents.sync_cn(w, B), 'takeover (c): %s serving term %d' % (B, term))
    flows.sync_dns(w, what='DN converge (takeover c)')
    lease_wait_s = fo.promotion_checks(w, p, B, m[B], m[B], term, expect='wait')
    readd = fo.legs_back(w, p)
    res = hc.end()
    # the held fence is the case's own
    guard = pause_guard(c, res, 'takeover', 'takeover (c)', own_s=hold_s)
    fo.come_back(w, A)
    wait_ana(c)
    return {'term': term, 'held_dn': d3.name, 'hold_s': hold_s, 'passes': passes,
            'out_legs': readd['out_legs'], 'pause_guard_s': guard,
            'refused_starts': len(starts), 'lease_wait_s': lease_wait_s,
            'host': {k: res.get(k) for k in ('spdk', 'kernel', 'kernel_log')}}


def _host_paths_back(w, exps, addr, port, bound=HOST_BACK_S):
    """Takeover (d), once the drops end: the host process's connects to addr:port, made during
    the cut, wait for an answer on the kernel's SYN backoff (up to about two minutes); each is
    reset (ss -K, as a link that came back would let it fail at once), and every namespace's
    path through that port must be connected again within bound seconds (the cut CN's listener
    answers, inaccessible after its teardown). {'syn_sent_reset', 'back_s'}."""
    t0 = time.monotonic()
    rs = faults.reset_process_conns(w, world.HOST, addr, port, state='syn-sent')
    hcl = flows.clients(w)(world.HOST)

    def back():
        ans = hcl.call('bdev_nvme_get_io_paths')
        return all(hck.spdk_paths(ans, e.spdk_bdev).get(str(port)) not in (None, 'disconnected')
                   for e in exps)
    common.wait_until(back, bound, 0.5, "the host process's paths to %s:%s after the cut"
                      % (addr, port))
    return {'syn_sent_reset': rs['ports'], 'back_s': round(time.monotonic() - t0, 3)}


def _cut_bound_s(p):
    """takeover (d): the time after the cut by which the cut CN's lease of pool p has ended and
    its fence watch has frozen the pool (one lease, the leg deadline and 3 s, the bound of
    _silence_window)."""
    return p.lease_ms / 1000.0 + p.deadline_ms / 1000.0 + 3.0


def _cut_sources(w, X, moved):
    """takeover (d), before the cut: CN X lists one leg controller for each leg of each pool
    of moved, and every path of each leaves from X's own address (source_problems: its agent's
    --leg-src-addr), so that the pair drops cut them. {pool: X's host NQN of the pool's term},
    the old term's once the pools are promoted."""
    r = w.record
    cid = r.cn(X).id
    entries = lstatus.nvme_controllers(flows.clients(w)(X))
    old_hosts = {}
    for pi in moved:
        want = sorted(names.leg_ctrlr(r.cluster, cid, pi.id, lg.id) for _s, _g, lg in r.legs(pi))
        have = fo.pool_objects(w, X, pi)['ctrlrs']
        check(have == want, 'takeover (d): pool %s on %s: leg controllers %s, want one for '
              'each leg: %s' % (pi.name, X, have, want))
        probs = source_problems(entries, have, w.addr(X))
        check(not probs, 'takeover (d): pool %s on %s: leg paths that do not leave from its '
              'address (its agent\'s --leg-src-addr): %s' % (pi.name, X, '; '.join(probs[:10])))
        old_hosts[pi.name] = host_nqn(w, pi, X)
    return old_hosts


def _halt_readers(readers):
    """Halt every reader of {pool: hazard.OldReads} and wait for it: a read in flight ends
    first (within its timeout), then the reader closes dnvtest's descriptor of its gate."""
    for rd in readers.values():
        rd.halt()
    for rd in readers.values():
        rd.join(hazard.READ_TIMEOUT_MS / 1000.0 + hazard.JOIN_SLACK_S)


def _cut_checks(c, X, Y, moved, fw, m, t0, old_hosts, readers):
    """takeover (d), while the drops still stand (the drops of fw, the cut at t0, the agents'
    log marks m taken before it): both pair rules of each DN of a moved pool dropped packets
    (Firewall.hits); every leg export of a moved pool admits Y's host of the new term alone and
    lists no controller of X's host of the old term (old_hosts); X's own fence watch froze each
    moved pool within _cut_bound_s of the cut (its timeline event frozen), every mirror of the
    pool there frozen with its lease lost, or gone; each pool's reader through X's gate
    (readers) halted and judged by cut_read_problems from Y's first ana_optimized of the pool,
    the gate's lease lost or its base gone; every leg attach of Y carries Y's address as
    hostaddr and the pool's leg deadline as fabrics_connect_timeout_us. The record:
    {'hits': {rule: packets}, 'pools': {pool: frozen_after_cut_s and _cut_reads_record's
    fields}}."""
    w, r = c.w, c.r
    xa = w.addr(X)
    hits = fw.hits()
    miss = []
    for d in sorted({d.name for pi in moved for d in r.dns_of(pi)}):
        for rule in faults.pair_rules(xa, w.port(d)):
            if not hits.get(rule):
                miss.append('%s (%s): %s packets' % (rule, d, hits.get(rule)))
    check(not miss, 'takeover (d): drops between %s and a DN that dropped no packet: %s'
          % (X, '; '.join(miss)))
    pools = {}
    for pi in moved:
        bound = _cut_bound_s(pi)
        host_y = host_nqn(w, pi, Y)
        for d in r.dns_of(pi):
            cl = flows.clients(w)(d.name)
            subs = lstatus.subsystems(cl)
            for nqn in leg_nqns_on(w, pi, d.name):
                hosts = lstatus.hosts_of(subs.get(nqn) or {})
                check(hosts == [host_y], 'takeover (d): pool %s: %s admits %s on %s during the '
                      'cut, want [%s]' % (pi.name, d.name, hosts, nqn, host_y))
                old = [x for x in lstatus.controllers(cl, nqn)
                       if x.get('hostnqn') == old_hosts[pi.name]]
                check(not old, 'takeover (d): pool %s: %s lists controllers of %s\'s host of the '
                      'old term on %s during the cut: %s' % (pi.name, d.name, X, nqn, old))
        frozen = next((e['mono'] for e in faults.agent_events(w, X, m[X], sp=pi.id)
                       if e['event'] == 'frozen'), None)
        check(frozen is not None and frozen <= t0 + bound, 'takeover (d): pool %s: %s\'s fence '
              'watch froze it %s s after the cut, want within %.1f s'
              % (pi.name, X, None if frozen is None else round(frozen - t0, 3), bound))
        ms = mirror_states(w, X, pi)
        check(all(v is None or (v[0] == 'frozen' and v[1] is False) for v in ms.values()),
              'takeover (d): pool %s on %s during the cut: mirrors %s, want frozen with the '
              'lease lost, or gone' % (pi.name, X, ms))
        rd = readers[pi.name]
        _halt_readers({pi.name: rd})
        reads = rd.snapshot()
        check(rd.closed is True, 'takeover (d): pool %s: the reader of %s on %s did not close '
              'its descriptor: %s' % (pi.name, rd.gate, X, rd.closed))
        t_open = next((e['mono'] for e in faults.agent_events(w, Y, m[Y], sp=pi.id)
                       if e['event'] == 'ana_optimized'), None)
        probs = cut_read_problems(reads, t0, t_open, bound)
        check(not probs, 'takeover (d): pool %s: reads through %s on %s: %s (%d problems; '
              'reads %s)' % (pi.name, rd.gate, X, '; '.join(probs[:8]), len(probs),
                             hazard.kinds_text(reads)))
        g = gate_state(w, X, rd.gate)
        check((g['lease'] or {}).get('lost') is True or g['state'] == 'no_base',
              'takeover (d): pool %s: %s gate %s during the cut: %s, want its lease lost or no '
              'base' % (pi.name, X, rd.gate, g))
        cid = r.cn(Y).id
        ctrlrs = {names.leg_ctrlr(r.cluster, cid, pi.id, lg.id) for _s, _g, lg in r.legs(pi)}
        recs = fo.pool_attaches(faults.agent_rpcs(w, Y, m[Y], ['bdev_nvme_attach_controller']),
                                ctrlrs)
        want = {'hostaddr': w.addr(Y), 'fabrics_connect_timeout_us': pi.deadline_ms * 1000}
        bad = ['%s: %s' % ((x.get('params') or {}).get('name'),
                           ', '.join(subset_problems(x.get('params'), want)))
               for x in recs if subset_problems(x.get('params'), want)]
        bad += ['%s: no attach' % n for n in
                sorted(ctrlrs - {(x.get('params') or {}).get('name') for x in recs})]
        check(not bad, 'takeover (d): pool %s: %s\'s leg attaches: %s'
              % (pi.name, Y, '; '.join(bad)))
        pools[pi.name] = dict(frozen_after_cut_s=round(frozen - t0, 3),
                              **_cut_reads_record(reads, t0))
    return {'hits': hits, 'pools': pools}


def _takeover_d(c, hc):
    """takeover (d) (--pools pools, at least 3): pools with primaries on both CNs; every packet
    of the primary of p1, X, dropped (its listener, address and port, for the hosts; its
    address to each DN's port, both ways, for the legs, which leave from that address: its
    agent's --leg-src-addr, checked before the cut, with reads through each moved pool's gate
    from X's own process succeeding); the pools it served fail over once each to the other CN
    (one converge brings them all up; each pool's promotion checked on its own, its pause
    within the takeover's guard), the pools the other CN served see no pause at either host and
    keep their lease, their running mirrors and every leg. While the drops still stand
    (_cut_checks): the drops matched both ways, the DNs admit the new primary alone, X's own
    fence watch froze the moved pools within one lease, the leg deadline and 3 s of the cut and
    starts its teardown there, the reads through X's gates answer a path status from then on
    and none succeeds after the new primary opened, and the new primary's leg attaches carry
    its address and the leg deadline. Once the drops are restored (checked), the watch waits for
    the end of X's teardown: its stacks gone, its gates released. p1's loads run under the
    case's host check hc (its journals go on from parts a to c), each new pool's under a host
    check of its own."""
    w, r = c.w, c.r
    check(w.args.addrs, 'takeover (d) needs one loopback address per process (the case\'s '
          'world_needs), without which a CN cannot be cut from the DNs alone')
    X, Y = c.A, c.B
    n = max(3, int(w.args.pools or 1))
    exps = {c.p.name: c.exp}
    for i in range(2, n + 1):
        name = 'p%d' % i
        flows.create_pool(w, name, cns=[Y, X] if i % 2 == 0 else [X, Y])
        pi = r.pool(name)
        exps[name] = flows.export_volume(w, pi, 'v1', SMALL_MIB)
        flows.attach_spdk(w, c.sh, exps[name])
        if c.kh is not None:
            flows.connect_kernel(w, c.kh, exps[name])
    pools = [r.pool(x) for x in sorted(exps)]
    moved = [pi for pi in pools if flows.prim_name(w, pi) == X]
    stayed = [pi for pi in pools if pi not in moved]
    old_hosts = _cut_sources(w, X, moved)
    # reads through each moved pool's gate from X's own process, from before the cut to the
    # checks while the drops still stand; every reader halted (its descriptor of the gate
    # closed) on every path
    readers = {}
    try:
        for pi in moved:
            rd = hazard.OldReads(lambda: w.client(X, actor=lrpc.TEST),
                                 fo.gate_name(w, pi, exps[pi.name].ns, X), 0,
                                 gap_s=CUT_READ_GAP_S)
            rd.start()
            readers[pi.name] = rd
        for name, rd in readers.items():
            check(rd.wait_answers(hazard.READS_BEFORE, hazard.READS_BEFORE_S), 'takeover (d): '
                  'pool %s: %d read(s) through %s on %s answered in %.0f s, want %d'
                  % (name, len(rd.snapshot()), rd.gate, X, hazard.READS_BEFORE_S,
                     hazard.READS_BEFORE))
            bad = [x for x in rd.snapshot() if x['kind'] not in READ_OK]
            check(not bad, 'takeover (d): pool %s: reads through %s on %s before the cut: %s'
                  % (name, rd.gate, X, hazard.kinds_text(rd.snapshot())))
        hcs = {pi.name: (hc if pi.name == c.p.name else
                         hck.HostCheck(w, exps[pi.name], c.kh, c.sh, name='cut_%s' % pi.name))
               for pi in pools}
        for h in hcs.values():
            h.begin('cn_cut')
        fw = faults.Firewall.for_world(w)
        xa, xp = w.listen(X)
        m = marks(w)
        # the cut CN's listener (its address and port: nothing else on the VM), and its address
        # to each DN's port
        fw.drop_listener(xa, xp)
        for d in w.dn_names():
            fw.drop_pair(xa, w.port(d))
        t0 = fo.cut(w, X)
        for h in hcs.values():
            h.fault_at(t0)
        host_reset = {}

        def kato_expiry():
            # the host process's keep-alive expiry, which SPDK's initiator does not act on
            try:
                host_reset.update(faults.reset_process_conns(w, world.HOST, xa, xp))
                faults.event(w, 'host_paths_reset', node=world.HOST, addr=xa, port=xp,
                             ports=host_reset['ports'])
            except Exception as e:  # noqa: BLE001  (checked below)
                host_reset['error'] = '%s: %s' % (type(e).__name__, e)
        tmr = threading.Timer(max(0.0, t0 + lhost.SPDK_KATO_S - time.monotonic()), kato_expiry)
        tmr.start()
        terms = {pi.name: r.promote(pi, Y) for pi in moved}
        faults.event(w, 'promote', terms=terms, node=Y)
        try:
            for pi in moved:
                fr = goagents.fence_round(w, pi)
                faults.event(w, 'fence_confirmed', term=terms[pi.name], pool=pi.name,
                             legs=len(fr.confirmed))
            fo.sync_cns(w, 'CN converge (the pools of the cut %s)' % X,
                        allow=lambda x: x['status'] == 'pending')
            for pi in moved:
                goagents.wait_term_served(w, pi)
            fo.sync_cns(w, 'CN converge (the pools of the cut %s, served)' % X)
            flows.sync_dns(w, what='DN converge (the pools of the cut %s)' % X)
        finally:
            tmr.join()
        check('error' not in host_reset and host_reset.get('ports'), 'takeover (d): the host '
              'process\'s connections to %s:%s at its keep-alive timeout: %s'
              % (xa, xp, host_reset))
        host_reset['after_cut_s'] = round(host_reset['mono'] - t0, 3)
        # every promotion checked, per pool (the converge brought both up)
        lease_waits = {pi.name: fo.promotion_checks(w, pi, Y, m[Y], m[Y], terms[pi.name],
                                                    expect='wait')
                       for pi in moved}
        readds = {pi.name: fo.legs_back(w, pi) for pi in moved}
        kept = {}
        for pi in stayed:
            ms = mirror_states(w, Y, pi)
            check(all(v is not None and v[0] == 'running' and v[1] is True
                      for v in ms.values()),
                  'takeover (d): pool %s on %s: mirrors %s, want running with the lease held'
                  % (pi.name, Y, ms))
            outs = {k: v for k, v in fo.out_legs(w, pi).items() if v}
            check(not outs, 'takeover (d): pool %s on %s, which the cut did not touch: legs '
                  'out %s' % (pi.name, Y, outs))
            kept[pi.name] = ms
        host = {}
        guards = {}
        for pi in pools:
            res = hcs[pi.name].end()
            host[pi.name] = {k: res.get(k) for k in ('spdk', 'kernel')}
            if pi in stayed:
                ok = res['spdk']['max_ok_pause_ms']
                check(ok < NO_PAUSE_MS, 'takeover (d): pool %s, served by %s: the SPDK host '
                      'paused %s ms' % (pi.name, Y, ok))
                if 'kernel' in res:
                    check(res['kernel']['max_io_ms'] < NO_PAUSE_MS, 'takeover (d): pool %s, '
                          'served by %s: a kernel IO took %s ms'
                          % (pi.name, Y, res['kernel']['max_io_ms']))
            else:
                guards[pi.name] = pause_guard(c, res, 'takeover',
                                              'takeover (d): pool %s' % pi.name)
        cut = _cut_checks(c, X, Y, moved, fw, m, t0, old_hosts, readers)
    finally:
        _halt_readers(readers)
    probs = fw.restore()
    check(not probs, 'takeover (d): the drops not restored: %s' % '; '.join(probs))
    # X's teardown, which its fence watch started during the cut, ends
    fo.watch(w, [X], lambda: all(fo.no_stack(w, X, pi)() and fo.gates_released(w, X, pi)()
                                 for pi in moved))
    host_reset['back'] = _host_paths_back(w, [exps[pi.name] for pi in pools], xa, xp)
    fo.uncut(w, X)
    fo.sync_cns(w, 'CN converge (%s back)' % X)
    return {'pools': [pi.name for pi in pools], 'moved': terms, 'lease_wait_s': lease_waits,
            'stayed': [pi.name for pi in stayed], 'readds': readds, 'kept': kept, 'host': host,
            'pause_guard_s': guards, 'host_process_reset': host_reset, 'cut': cut}


def takeover(w):
    """The takeover: kill -9 of the primary under the
    host check and the fresh-cluster writer, bsinspect of the metadata, the takeover time; back,
    with a DN restarted inside the worker's fence; a fence held at one DN; several pools and
    one CN cut off. Its world gives every process a loopback address of its own
    (world_needs below)."""
    c = setup(w)
    ps = fo.parts(w, 'abcd')
    hc = hck.HostCheck(w, c.exp, c.kh, c.sh, name='takeover')
    for part, fn in (('a', _takeover_a), ('b', _takeover_b), ('c', _takeover_c)):
        if part in ps:
            c.out[part] = fn(c, hc)
    if 'd' in ps:
        c.out['d'] = _takeover_d(c, hc)
    lstatus.assert_pool_sound(w, c.p)
    c.save('takeover')
    flows.finish(w, c.kh, c.sh)
    return c.out


# Part (d) cuts one CN from the DNs alone: every process of the case gets a loopback address
# of its own (--addrs), whatever the run's options, and each CN agent starts with
# --leg-src-addr, its own address (World.agent_command), so that its legs leave from it and a
# drop of that address's packets cuts them. The cut CN's teardown starts during the cut, by its
# own fence watch, and the watch after the drops are restored waits for its end. Its three
# pools take three times a pool's sides on each DN: at four slices 3 x 1536 MiB (sides of whole
# 64 MiB extents, world.py), more than the default 4 GiB disk holds, so the DNs' disks are
# 8 GiB (sparse images)
TAKEOVER_DN_DISK_GIB = 8
takeover.world_needs = {'addrs': True, 'dn_disk_gib': TAKEOVER_DN_DISK_GIB}


# -- deposed primary -----------------------------------------------------------------------------

def _silence_window(c, A, t_last, s0, every=0.5, mark=None):
    """deposed_primary (a): until the last confirmation + L + D + 3 s, every `every` seconds the
    DN-side write counters of every side (against s0, taken at each DN's confirmation), the old
    primary's mirrors (when all froze: frozen with the lease lost, or gone once its agent's
    fence watch tore them down) and its gate. The freeze's time is also read from A's agent
    log (its "frozen" timeline event since mark), the earlier of the two."""
    w, p = c.w, c.p
    end = t_last + p.lease_ms / 1000.0 + p.deadline_ms / 1000.0 + 3.0
    probs, frozen_at, gate, n = [], None, None, 0
    gname = fo.gate_name(w, p, c.exp.ns, A)
    while time.monotonic() < end:
        probs += lin.silence_problems(s0, lin.side_iostat(w, p, clients=flows.clients(w)))
        ms = mirror_states(w, A, p)
        if frozen_at is None and ms and all(v is None or (v[0] == 'frozen' and v[1] is False)
                                            for v in ms.values()):
            frozen_at = time.monotonic()
        gate = gate_state(w, A, gname)
        n += 1
        time.sleep(every)
    if mark is not None:
        ev = next((e['mono'] for e in faults.agent_events(w, A, mark, sp=p.id)
                   if e['event'] == 'frozen'), None)
        if ev is not None and (frozen_at is None or ev < frozen_at):
            frozen_at = ev
    return {'problems': sorted(set(probs))[:20], 'frozen_at': frozen_at, 'gate': gate,
            'samples': n, 'end': end}


def pending(row):
    return row.get('status') == 'pending'


def promote_sync(c, new, term, what, fence=True, dns=None):
    """A promoted cntlr's bring-up, as the scripted worker does it: the fence round (unless the
    caller ran it), the new primary's syncups (pending rows allowed: its lease wait is
    asynchronous), its term served, its syncups again (their rows)."""
    w, p = c.w, c.p
    if fence:
        fr = goagents.fence_round(w, p, dns=dns)
        faults.event(w, 'fence_confirmed', term=term, pool=p.name, legs=len(fr.confirmed))
    flows.check_rows(goagents.sync_cn(w, new), '%s: %s (primary, term %d)' % (what, new, term),
                     pending)
    try:
        goagents.wait_term_served(w, p, term=term)
    except TimeoutError as e:
        raise TestFail('%s: %s' % (what, e)) from None
    return goagents.sync_cn(w, new)


def _converge_with_snapshot(c, new, heads):
    """The new primary's syncups (its SyncupCntlr relays the confirmations of the worker's fence
    round, done before), with the DN-side counters and head bytes taken right before them, after
    the round and before its first attach; then its term served: (rows, counters, hashes)."""
    w, p = c.w, c.p
    s1 = lin.side_iostat(w, p, clients=flows.clients(w))
    b1 = lin.leg_hashes(w, p, heads)
    rows = promote_sync(c, new, p.term, 'the converge after the fence', fence=False)
    return rows, s1, b1


def _deposed_writes(c, node, mark, what, watch=True):
    """The deposed teardown's exact RPCs since mark: freeze first, the listener, the gates'
    release, the abandoned unload, the concat, mirror deletes, the detaches (those bdev_nvme
    has not deleted already); no dnv_mirror_stop, every unload with abandon. Before the freeze
    (failover.deposed_split): with watch (a primary fenced while it serves), only the gate
    watch's dnv_gate_resume, at most one answered per gate of the pool, each with its
    gate_watch_resumed event (why error) before the frozen event, a failed one with the watch's
    record of it, and none after the freeze: legs fenced before the lease is lost fail the IO up
    to the gates, which the watch resumes once while the lease still reads held; without watch
    (deposed while every leg still admits it, no gate holds), nothing, and no event or failure
    record of the gate watch at all."""
    w, r, p = c.w, c.r, c.p
    recs = write_records(w, node, mark)
    have = [x['method'] for x in recs]
    n_ns = len(r.namespaces(p))
    pat = fo.teardown_pattern(False, gates=n_ns, mirrors=len(r.groups(p)),
                              ctrlrs=len(r.legs(p)), ana_groups=n_ns, set_mode=(0, 1),
                              detach_lo=0, **slice_counts(p))
    calls = [(x['method'], (x.get('params') or {}).get('name'), not x.get('error'))
             for x in recs]
    events = [(e.get('event'), e.get('gate'), e.get('why'))
              for e in faults.agent_events(w, node, mark, sp=p.id)]
    failed = fo.watch_failures(w.agent_records(node, mark), names.hex16(p.id))
    gates = {fo.gate_name(w, p, ns, node) for _ss, ns in r.namespaces(p)}
    probs, tear = fo.deposed_split(calls, events, failed, gates, watch=watch)
    probs += fo.match_sequence(tear, pat)
    unl = agent_rpcs(w, node, mark, ['bdev_lvol_unload_lvstore'])
    probs += ['an unload without abandon: %s' % (x.get('params'),) for x in unl
              if not (x.get('params') or {}).get('abandon')]
    probs += unload_retry_problems(unl)
    check(not probs, '%s: %s wrote %s: %s' % (what, node, have, '; '.join(probs)))
    return have


def _single_path_setup(c, A):
    """deposed_primary (e): a single-path host on A. A second volume served in a subsystem
    of its own, to the SPDK host only, and the host process's controller labsingle with one
    path, through A's listener. Not a second controller of the case's namespace: its bdev would
    carry the namespace's NGUID as the UUID alias h{sp}{ss}n1 already holds, which
    bdev_register refuses (spdk-26.09/module/bdev/nvme/bdev_nvme.c:4705-4719,
    lib/bdev/bdev.c:8526-8535); and in a subsystem of its own the host process has no other
    controller on A's listener, which restrict_per_listener would refuse."""
    w, r, p = c.w, c.r, c.p
    ss = flows.create_subsystem(w, p, hosts=[names.SPDK_HOST_NQN])
    v = flows.create_volume(w, p, SINGLE_VOLUME, SMALL_MIB)
    exp = flows.exp_of(w, p, flows.create_namespace(w, p, ss, v))
    a = r.cn(A)
    hcl = flows.clients(w)(world.HOST)
    hcl.bdev_nvme_attach_controller(SINGLE_CTRLR, a.addr, a.port, exp.nqn,
                                    hostnqn=names.SPDK_HOST_NQN, **lhost.SPDK_ATTACH_OPTS)
    bdev = '%sn%d' % (SINGLE_CTRLR, exp.nsid)
    common.wait_until(lambda: hcl.get_bdev(bdev), flows.HOST_WAIT_S, 0.2,
                      'bdev %s on the host process' % bdev)
    sp = {'A': A, 'exp': exp, 'bdev': bdev, 'lba': 8,
          'journal': os.path.join(w.dir, 'single.journal')}
    sp['err0'] = lin.nvme_error_counts(lin.iostat_entry(hcl.bdev_get_iostat(bdev), bdev))[1]
    return sp


def _single_path_write(c, sp):
    """The single-path write, in flight from now on (dnvtest_io async: a synchronous call
    would answer at its timeout while the write is still outstanding)."""
    hcl = flows.clients(c.w)(world.HOST)
    sp['seed'] = checker.SEEDS.one()
    j = loads.Journal(sp['journal'], append=True)
    try:
        j.write(loads.io_line('I', sp['lba'], 1, sp['seed']))
    finally:
        j.close()
    sp['id'] = checker.io_async(hcl, sp['bdev'], 'write', sp['lba'], 1, sp['seed'],
                                timeout_ms=600000)
    sp['t'] = time.monotonic()


def _single_path_finish(c, sp, B):
    """After A's deposed teardown (which set A's listener inaccessible for every group, the
    single-path subsystem's too): the write still waits 2 s later; a second path of labsingle,
    through B (the primary now): the write completes there, no error; the block reads its seed;
    labsingle detached. The wait is shown for those 2 s with the listener inaccessible (and the
    silence window before, the listener optimized, each IO refused ANA Inaccessible): the host
    process's ANATT (10 s) would fail the write had the second path come later (lab/README.md,
    the SPDK host's ANA transition timeout)."""
    w, r = c.w, c.r
    exp = sp['exp']
    hcl = flows.clients(w)(world.HOST)
    a, b = r.cn(sp['A']), r.cn(B)
    out = {'during_window': sp.get('during')}
    out['a_listener'] = lstatus.ana_states(lstatus.listeners(flows.clients(w)(sp['A']),
                                                             exp.nqn), a.addr, a.port)
    check((out['a_listener'] or {}).get(exp.nsid) == 'inaccessible', 'deposed (e): %s '
          'listener of %s after its teardown: %s, want inaccessible'
          % (sp['A'], exp.nqn, out['a_listener']))
    time.sleep(2.0)
    out['no_path'] = checker.io_poll(hcl, sp['id'])
    check(out['no_path'] is None, 'deposed (e): the single-path write ended without a path: %s'
          % (out['no_path'],))
    hcl.bdev_nvme_attach_controller(SINGLE_CTRLR, b.addr, b.port, exp.nqn,
                                    hostnqn=names.SPDK_HOST_NQN, multipath=lhost.SPDK_MULTIPATH,
                                    **lhost.SPDK_ATTACH_OPTS)
    res = checker.io_wait(hcl, sp['id'], 60.0)
    ok = checker.status_ok(res)
    j = loads.Journal(sp['journal'], append=True)
    try:
        j.write(loads.io_line('W' if ok else 'F', sp['lba'], 1, sp['seed']))
    finally:
        j.close()
    out['completion'] = checker.describe_io(res)
    out['waited_s'] = round(time.monotonic() - sp['t'], 3)
    e = lin.iostat_entry(hcl.bdev_get_iostat(sp['bdev']), sp['bdev'])
    out['nvme_error'], n = lin.nvme_error_counts(e)
    out['ana_inaccessible'] = n - sp['err0']
    check(ok, 'deposed (e): the single-path write failed: %s (it must wait, never fail)'
          % out['completion'])
    vc = w.client(world.HOST, actor=lrpc.TEST, timeout=loads.SPDK_VERIFY_TIMEOUT)
    try:
        v = loads.verify_spdk(vc, sp['bdev'], sp['lba'], 1, sp['journal'])
    finally:
        vc.close()
    checker.assert_verify_clean(v)
    hcl.bdev_nvme_detach_controller(SINGLE_CTRLR)
    return out


def _single_path_cleanup(c, sp):
    """The single-path namespace, its volume and its subsystem deleted (every CN converges;
    A is back in the lab)."""
    w, p, exp = c.w, c.p, sp['exp']
    flows.delete_namespace(w, p, exp.ns)
    flows.delete_volume(w, p, exp.td)
    flows.delete_subsystem(w, p, exp.ss)


def _deposed_a(c, hc, single):
    """deposed_primary (a) (with e): A cut from the lab while it serves;
    B promoted; the worker's fence round DN by DN (goagents.fence_round of one DN's sides at a
    time), taking each DN's side counters and head bytes at its confirmation; they stay flat
    until B's first attach; A freezes within a lease; B's syncups; A's own fence watch runs the
    deposed teardown (exact RPCs; with e, held at its freeze until B serves); the out legs
    back."""
    w, r, p = c.w, c.r, c.p
    A, B = c.A, c.B
    hc.begin('deposed_a')
    sp = _single_path_setup(c, A) if single else None
    m = marks(w)
    if sp is not None:
        # (e): A's own fence watch freezes its mirrors once its lease is lost and is held there
        # (the hold folder) until B serves: A's listener stays optimized through the silence
        # window (its gates refuse the host's IO ANA Inaccessible) and goes inaccessible at the
        # teardown, shortly before the host gets its new path, as in a deployment, where the
        # new primary serves a lease and the margin after the fence. The host process fails IO
        # once its every path has been inaccessible for its ANATT (10 s): the lab's silence
        # window and checks before B's converge would outlast that.
        w.hold(A, 'frozen')
        w.on_close(lambda: (w.unhold(A, 'frozen'), [])[1], 'release the hold of %s' % A)
    hc.fault_at(fo.cut(w, A, p))
    term = r.promote(p, B)
    faults.event(w, 'promote', term=term, node=B)
    heads = {lid: [x for x in rs if x.label == 'head'] for lid, rs in lin.leg_ranges(w, p).items()}
    t_d, s0, b0 = {}, {}, {}
    for d in r.dns_of(p):
        faults.event(w, 'fence_begin', node=d.name)
        fr = goagents.fence_round(w, p, dns=[d.name])
        check(not fr.unconfirmed and not fr.failed, 'deposed (a): the fence of %s at term %d: '
              'unconfirmed %s, failed %s' % (d.name, term, fr.unconfirmed, fr.failed))
        t_d[d.name] = time.monotonic()
        faults.event(w, 'fence_confirmed', node=d.name, term=term, legs=len(fr.confirmed))
        s0.update(lin.side_iostat(w, p, dns=[d.name], clients=flows.clients(w)))
        b0.update(lin.leg_hashes(w, p, heads, dns=[d.name]))
    t_last = max(t_d.values())
    if sp is not None:
        _single_path_write(c, sp)
    win = _silence_window(c, A, t_last, s0, mark=m[A])
    if sp is not None:
        sp['during'] = checker.io_poll(flows.clients(w)(world.HOST), sp['id'])
        check(sp['during'] is None, 'deposed (e): the single-path write ended while A was '
              'deposed: %s' % (sp['during'],))
    own_s = time.monotonic() - hc.t_fault       # the worker's fence and the silence window
    rows, s1, b1 = _converge_with_snapshot(c, B, heads)
    flows.check_rows(rows, 'deposed (a): %s (primary, term %d)' % (B, term))
    flows.sync_dns(w, what='DN converge (deposed a)')
    lease_wait_s = fo.promotion_checks(w, p, B, m[B], m[B], term, expect='wait')
    probs = win['problems'] + lin.silence_problems(s0, s1) + lin.hash_problems(b0, b1)
    check(not probs, 'deposed (a): a write of %s reached a leg after its DN\'s fence '
          'confirmation: %s' % (A, '; '.join(probs[:10])))
    check(win['frozen_at'] is not None, 'deposed (a): %s did not freeze within one lease plus '
          'the leg deadline after the last confirmation (its mirrors: %s)'
          % (A, mirror_states(w, A, p)))
    check(((win['gate'] or {}).get('lease') or {}).get('lost') is True,
          'deposed (a): %s gate lease %s, want lost' % (A, (win['gate'] or {}).get('lease')))
    if sp is not None:
        held = w.reached(A, 'frozen')
        w.unhold(A, 'frozen')
        check(p.id in held, 'deposed (e): %s\'s fence watch did not reach its freeze while B '
              'was promoted (held: %s)' % (A, [names.hex16(x) for x in held]))
    outs = fo.out_legs(w, p)
    fo.watch(w, [A], fo.no_stack(w, A, p))
    # the teardown A's own fence watch ran once its lease was lost (in the silence window)
    tear = _deposed_writes(c, A, m[A], 'deposed (a)')
    single = _single_path_finish(c, sp, B) if sp is not None else None
    readd = fo.legs_back(w, p)
    fo.uncut(w, A)
    flows.check_rows(goagents.sync_cn(w, A), 'deposed (a): %s back as a standby' % A)
    res = hc.end()
    guard = pause_guard(c, res, 'deposed_fenced', 'deposed (a)', own_s=own_s)
    if sp is not None:
        _single_path_cleanup(c, sp)
    t0 = hc.t_fault
    bp = str(r.cn(B).port)
    return {'term': term, 'confirm': {k: round(v - t0, 3) for k, v in t_d.items()},
            'frozen_after_fence_s': round(win['frozen_at'] - t_last, 3),
            'gate_counters': (win['gate'] or {}).get('counters'), 'samples': win['samples'],
            'out_legs': {k: v for k, v in outs.items() if v}, 'readd': readd,
            'teardown': tear, 'lease_wait_s': lease_wait_s, 'single_path': single,
            'pause_guard_s': guard,
            'first_via_new': {
                'spdk': hck.first_change_to((res.get('paths') or {}).get('spdk', []), bp,
                                            'current', t0),
                'kernel': hck.first_change_to((res.get('paths') or {}).get('kernel', []), bp,
                                              'optimized', t0)},
            'host': {k: res.get(k) for k in ('spdk', 'kernel', 'kernel_log', 'spdk_nvme_error')}}


def _spdk_ana_count(c):
    """The SPDK host's ANA Inaccessible completions on the case's namespace so far."""
    hcl = flows.clients(c.w)(world.HOST)
    b = c.exp.spdk_bdev
    return lin.nvme_error_counts(lin.iostat_entry(hcl.bdev_get_iostat(b), b))[1]


def _deposed_b(c, hc):
    """deposed_primary (b), CONTRACTS 5.10: the primary deposed while every leg still admits it
    (the other CN promoted, the old one's syncup first). Its teardown's frozen hook: every
    mirror frozen at once; after D + 0.5 s (leg IO in flight at the freeze ends) the snapshot
    S0 (the DN-side counters, the leg bytes: heads, metadata, sampled used clusters and the
    store's next free clusters, which an allocation's Write Zeroes and write would take, and
    its own leg bdevs' counters); then FROZEN_HOLD_S more with its listener still optimized and
    its gates passing, the loads running at it (the SPDK host's ANA Inaccessible completions
    must rise: its IO reached the frozen node and was refused): the counters must not move. A
    broken freeze, or a gate that ignores the lease, would let those writes through. Then the
    same counters and bytes stay as they were to the last detach; its RPCs are the deposed
    teardown. The positive control: the counters rose under the load up to the freeze."""
    w, r, p = c.w, c.r, c.p
    cur, new = c.A, c.B
    D = p.deadline_ms / 1000.0
    hc.begin('deposed_b')
    cl = flows.clients(w)(cur)
    stores = flows.store_names(w, p)
    lays = slice_layouts(c, cl, cur)            # every slice's
    ranges = {}
    before = lin.side_iostat(w, p, clients=flows.clients(w))
    S0, own = {}, {}
    node_ = r.cn(cur)

    def on_frozen():
        S0['entry'] = lin.side_iostat(w, p, clients=flows.clients(w))
        S0['states'] = mirror_states(w, cur, p)
        frees = [lin.store_next_free(cl, x, NEXT_FREE) for x in stores]
        S0['free'] = frees[0] if len(frees) == 1 else frees
        time.sleep(D + 0.5)             # leg IO in flight at the freeze ends (mirror DESIGN 11.3)
        ranges.update(lin.leg_ranges(w, p, cn_name=cur, per_slice=[
            (k, lay, f) for (k, lay), f in zip(lays, frees)]))
        S0['mono'] = time.monotonic()
        S0['iostat'] = lin.side_iostat(w, p, clients=flows.clients(w))
        S0['hashes'] = lin.leg_hashes(w, p, ranges)
        own['frozen'] = own_leg_writes(w, cur, p)
        S0['ana0'] = _spdk_ana_count(c)
        t_end = time.monotonic() + FROZEN_HOLD_S
        time.sleep(max(0.0, t_end - time.monotonic()))
        S0['ana1'] = _spdk_ana_count(c)
        S0['listener'] = lstatus.ana_states(lstatus.listeners(cl, c.exp.nqn), node_.addr,
                                            node_.port)
        S0['held_iostat'] = lin.side_iostat(w, p, clients=flows.clients(w))
        own['held'] = own_leg_writes(w, cur, p)
        S0['hold_s'] = round(time.monotonic() - S0['mono'], 3)

    def on_detaching():
        own['detaching'] = own_leg_writes(w, cur, p)
    m = marks(w)
    hc.fault_at(faults.event(w, 'fault', kind='depose', node=cur))
    term = r.promote(p, new)
    faults.event(w, 'promote', term=term, node=new)
    holds = [faults.EventHold(w, cur, 'frozen', on_frozen, sp=p.id),
             faults.EventHold(w, cur, 'detaching', on_detaching, sp=p.id)]
    for h in holds:
        h.start()
    try:
        rows = goagents.sync_cn(w, cur)
    finally:
        for h in holds:
            h.release()
            h.join(30.0)
    flows.check_rows(rows, 'deposed (b): %s (standby holding a stack)' % cur, pending)
    check('held_iostat' in S0 and 'detaching' in own, 'deposed (b): the teardown\'s holds did '
          'not run (frozen %s, detaching %s; %s)' % ('held_iostat' in S0, 'detaching' in own,
                                                    [h.error for h in holds if h.error]))
    check(S0['states'] and all(v is not None and v[0] == 'frozen'
                               for v in S0['states'].values()),
          'deposed (b): %s mirrors right after dnv_mirror_freeze: %s, want every one frozen'
          % (cur, S0['states']))
    check((S0['listener'] or {}).get(c.exp.nsid) == 'optimized', 'deposed (b): %s listener '
          'during the hold: %s, want optimized (the hosts\' IO must reach the frozen node)'
          % (cur, S0['listener']))
    check(S0['ana1'] > S0['ana0'], 'deposed (b): the SPDK host got no ANA Inaccessible '
          'completion in the %s s hold (%s -> %s): no host IO reached the frozen %s, so its '
          'silence proves nothing' % (S0['hold_s'], S0['ana0'], S0['ana1'], cur))
    S1 = lin.side_iostat(w, p, clients=flows.clients(w))
    H1 = lin.leg_hashes(w, p, ranges)
    probs = (['during the hold: %s' % x for x in lin.silence_problems(S0['iostat'],
                                                                     S0['held_iostat'])]
             + ['during the hold: %s own leg: %s' % (cur, x)
                for x in lin.silence_problems(own['frozen'], own['held'])]
             + lin.silence_problems(S0['iostat'], S1) + lin.hash_problems(S0['hashes'], H1)
             + ['%s own leg: %s' % (cur, x) for x in lin.silence_problems(own['frozen'],
                                                                          own['detaching'])])
    check(not probs, 'deposed (b): %s wrote to a leg after its freeze: %s'
          % (cur, '; '.join(probs[:10])))
    rose = lin.rose(before, S0['entry'])
    check(rose, 'deposed (b): no side\'s write counter rose under the load up to the freeze '
          '(the positive control)')
    tear = _deposed_writes(c, cur, m[cur], 'deposed (b)', watch=False)
    # the old primary's teardown with the case's hold and snapshots in it, and the hashing
    # after it: the case's own, before the new primary's converge
    own_s = time.monotonic() - hc.t_fault
    flows.check_rows(promote_sync(c, new, term, 'deposed (b)'),
                     'deposed (b): %s (primary, term %d)' % (new, term))
    flows.sync_dns(w, what='DN converge (deposed b)')
    lease_wait_s = fo.promotion_checks(w, p, new, m[new], m[new], term, expect='wait')
    readd = fo.legs_back(w, p)
    res = hc.end()
    guard = pause_guard(c, res, 'deposed_admitted', 'deposed (b)', own_s=own_s)
    return {'term': term, 'snapshot_after_freeze_s': round(S0['mono'] - hc.t_fault, 3),
            'own_s': round(own_s, 3), 'pause_guard_s': guard,
            'hold_s': S0['hold_s'], 'ana_inaccessible_in_hold': S0['ana1'] - S0['ana0'],
            'next_free': S0['free'], 'out_legs': readd['out_legs'],
            'ranges': {names.hex16(k): [x.label for x in v] for k, v in ranges.items()},
            'positive_control': rose, 'teardown': tear, 'lease_wait_s': lease_wait_s,
            'host': {k: res.get(k) for k in ('spdk', 'kernel', 'kernel_log')}}


def _deposed_c(c, hc):
    """deposed_primary (c): a hung primary (SIGSTOP of its machine): the worker's fence round
    (the DNs' targets drop its controllers themselves), SIGCONT at once; the same silence window
    as (a); its freeze after SIGCONT (its agent's fence watch) and the hosts' path drops
    recorded."""
    w, r, p = c.w, c.r, c.p
    A, B = c.A, c.B
    hc.begin('deposed_c')
    m = marks(w)
    fo.cut(w, A, p)
    hc.fault_at(faults.stop(w, A))
    t_cont = None
    try:
        term = r.promote(p, B)
        faults.event(w, 'promote', term=term, node=B)
        heads = {lid: [x for x in rs if x.label == 'head']
                 for lid, rs in lin.leg_ranges(w, p).items()}
        faults.event(w, 'fence_begin')
        fence = goagents.fence_round(w, p)
        t_fenced = time.monotonic()
        faults.event(w, 'fence_confirmed', term=term, legs=len(fence.confirmed))
        check(not fence.unconfirmed and not fence.failed, 'deposed (c): the fence round of '
              'term %d: unconfirmed %s, failed %s' % (term, fence.unconfirmed, fence.failed))
        s0 = lin.side_iostat(w, p, clients=flows.clients(w))
        b0 = lin.leg_hashes(w, p, heads)
        t_cont = faults.cont(w, A)
    finally:
        if t_cont is None:
            faults.cont(w, A)
    win = _silence_window(c, A, t_fenced, s0, mark=m[A])
    own_s = time.monotonic() - hc.t_fault       # the stop, the fence and the silence window
    rows, s1, b1 = _converge_with_snapshot(c, B, heads)
    flows.check_rows(rows, 'deposed (c): %s (primary, term %d)' % (B, term))
    flows.sync_dns(w, what='DN converge (deposed c)')
    lease_wait_s = fo.promotion_checks(w, p, B, m[B], m[B], term, expect='wait')
    probs = win['problems'] + lin.silence_problems(s0, s1) + lin.hash_problems(b0, b1)
    check(not probs, 'deposed (c): a write of the hung %s reached a leg after the fence: %s'
          % (A, '; '.join(probs[:10])))
    check(win['frozen_at'] is not None, 'deposed (c): %s did not freeze after SIGCONT (its '
          'mirrors: %s)' % (A, mirror_states(w, A, p)))
    outs = fo.out_legs(w, p)
    fo.watch(w, [A], fo.no_stack(w, A, p))
    tear = _deposed_writes(c, A, m[A], 'deposed (c)')
    readd = fo.legs_back(w, p)
    fo.uncut(w, A)
    flows.check_rows(goagents.sync_cn(w, A), 'deposed (c): %s back as a standby' % A)
    res = hc.end()
    guard = pause_guard(c, res, 'hung', 'deposed (c)', own_s=own_s)
    ap = str(r.cn(A).port)
    paths = res.get('paths') or {}
    drop_k = next((x['t'] for x in paths.get('kernel', []) if x['port'] == ap
                   and x['from'] == 'optimized' and x['t'] >= hc.t_fault), None)
    drop_s = next((x['t'] for x in paths.get('spdk', []) if x['port'] == ap
                   and x['from'] == 'current' and x['t'] >= hc.t_fault), None)
    return {'term': term, 'stopped_s': round(t_cont - hc.t_fault, 3),
            'frozen_after_cont_s': round(win['frozen_at'] - t_cont, 3),
            'kernel_path_dropped_s': None if drop_k is None else round(drop_k - hc.t_fault, 3),
            'spdk_path_dropped_s': None if drop_s is None else round(drop_s - hc.t_fault, 3),
            'out_legs': {k: v for k, v in outs.items() if v}, 'readd': readd,
            'teardown': tear, 'lease_wait_s': lease_wait_s, 'pause_guard_s': guard,
            'host': {k: res.get(k) for k in ('spdk', 'kernel', 'kernel_log')}}


MSG_OLD_STACK = 'cn old stack: deposed teardown'   # the CN agent's record of its term step's
MSG_DEPOSED = 'cn deposed'                          # and of its fence watch's teardown


def old_stack_why(w, node, mark, pool):
    """Why node's CN agent tore an old stack of pool down since its log mark: its term step's
    records (their "why") and its fence watch's (the lost mirrors), in order."""
    sp = names.hex16(w.record.pool(pool).id)
    out = []
    for rec in w.agent_records(node, mark):
        msg = str(rec.get('msg') or '')
        if msg == MSG_OLD_STACK and sp in str(rec.get('cntlr') or ''):
            out.append(str(rec.get('why') or ''))
        elif msg.startswith(MSG_DEPOSED) and sp in str(rec.get('cntlr') or ''):
            out.append('fence watch: %s' % (rec.get('mirrors') or ''))
    return out


def _stale_stack(c, hc, X, Y, fault, lose_files=False):
    """A stale stack, one round: X cut while it serves, its agent stopped (SIGSTOP: its fence watch
    does not run) and Y promoted (X's stack stays on its dnv_tgt, frozen by the lease); then X's
    agent goes on (lose_files: it is killed, its local store deleted, and it starts again: no term
    file) and a planned handover back to X: X's own fence watch or the new term's term step tears
    the stale stack down (freeze, abandon, deletes, detaches) before any call of the new term."""
    w, r, p = c.w, c.r, c.p
    hc.begin(fault)
    m = marks(w)
    hc.fault_at(fo.cut(w, X, p))
    w.pause_agent(X)
    w.on_close(lambda: (w.resume_agent(X), [])[1], 'SIGCONT the agent of %s' % X)
    term = r.promote(p, Y)
    faults.event(w, 'promote', term=term, node=Y)
    flows.check_rows(promote_sync(c, Y, term, fault), '%s: %s (primary, term %d)'
                     % (fault, Y, term))
    flows.sync_dns(w, what='DN converge (%s)' % fault)
    fo.promotion_checks(w, p, Y, m[Y], m[Y], term, expect='wait')
    readd = fo.legs_back(w, p)         # X wrote while Y fenced DN by DN
    for ld in (hc.sload, hc.kload):
        if ld is not None:
            loads.wait_progress(ld, 200, flows.HOST_WAIT_S)       # new host writes on Y
    if lose_files:
        w.resume_agent(X)
        w.kill_agent(X)
        w.lose_node_files(X)
        w.start_agent(X)
    else:
        w.resume_agent(X)
    fo.uncut(w, X)
    ho = fo.handover(w, p, X, allow=pending, what='%s: handover to %s' % (fault, X))
    meths = writes(w, X, m[X])
    probs = teardown_before_attach(meths)
    check(not probs, '%s: %s: %s' % (fault, X, '; '.join(probs)))
    why = old_stack_why(w, X, m[X], p)
    check(why, '%s: %s found no old stack (its log names no teardown of one)' % (fault, X))
    if lose_files:
        check(any('no term file' in t for t in why), '%s: %s old stack: %s, want "no term file"'
              % (fault, X, why))
    readd2 = fo.legs_back(w, p)
    res = hc.end()
    # two failovers in the phase, the loads' progress in between: each one's pause
    guard = pause_guard(c, res, 'takeover', fault)
    return {'cut_term': term, 'handover_term': ho.term, 'old_stack': why, 'pause_guard_s': guard,
            'out_legs': [readd['out_legs'], readd2['out_legs']],
            'rpcs_before_attach': meths[:meths.index('bdev_nvme_attach_controller')],
            'host': {k: res.get(k) for k in ('spdk', 'kernel')}}


def _deposed_d(c, hc):
    """deposed_primary (d): a planned handover to the other CN (X); X cut and the old
    primary promoted again (X keeps a frozen stack of its term); a handover back to X tears it
    down first; then the same with X's local store lost."""
    w = c.w
    X, Y = c.B, c.A
    ho = fo.handover(w, c.p, X, what='deposed (d): handover')
    out = {'handover_term': ho.term}
    out['stale'] = _stale_stack(c, hc, X, Y, 'deposed_d1')
    out['files_lost'] = _stale_stack(c, hc, X, Y, 'deposed_d2', lose_files=True)
    return out


def deposed_primary(w):
    """The deposed primary: fenced while serving (DN-side counters and head
    bytes flat from each confirmation; frozen within a lease; the deposed teardown's exact RPCs;
    a single-path host waits); deposed while every leg still admits it (counters and leg bytes
    flat from the freeze to the last detach); a hung primary; a re-promoted node never serves a
    stale stack."""
    c = setup(w)
    ps = fo.parts(w, 'abcde')
    hc = hck.HostCheck(w, c.exp, c.kh, c.sh, name='deposed')
    if 'a' in ps or 'e' in ps:
        c.out['a'] = _deposed_a(c, hc, single='e' in ps)
    if 'b' in ps:
        c.out['b'] = _deposed_b(c, hc)
    if 'c' in ps:
        c.out['c'] = _deposed_c(c, hc)
    if 'd' in ps:
        c.out['d'] = _deposed_d(c, hc)
    lstatus.assert_pool_sound(w, c.p)
    c.save('deposed_primary')
    flows.finish(w, c.kh, c.sh)
    return c.out


# -- host ACL ------------------------------------------------------------------------------------

def _host_acl_a(c):
    """host_acl (a): a subsystem with no host admits nobody, through either CN; a
    grant (the kernel host) adds exactly that host on both CNs; the SPDK host is still refused
    until it is granted too."""
    w, r, p = c.w, c.r, c.p
    ss = flows.create_subsystem(w, p, hosts=[])
    v = flows.create_volume(w, p, 'v1', SMALL_MIB)
    ns = flows.create_namespace(w, p, ss, v)
    c.exp = exp = flows.exp_of(w, p, ns)
    out = {'empty': {}}
    for n in w.cn_names():
        out['empty'][n] = {'spdk': spdk_refused(w, exp, n)}
        if c.kh is not None:
            out['empty'][n]['kernel'] = kernel_refused(c, exp, n)
    m = marks(w)
    fo.set_hosts(w, p, ss, [names.KERNEL_HOST_NQN])
    for n in w.cn_names():
        recs = write_records(w, n, m[n])
        have = [(x['method'], (x.get('params') or {}).get('host')) for x in recs]
        check(have == [('nvmf_subsystem_add_host', names.KERNEL_HOST_NQN)],
              '%s: a grant of the kernel host wrote %s' % (n, have))
    if c.kh is not None:
        connect_retry(lambda: flows.connect_kernel(w, c.kh, exp), what='kernel connect')
        out['granted_kernel'] = identity(c, 'the kernel host granted')
    out['spdk_still_refused'] = {n: spdk_refused(w, exp, n) for n in w.cn_names()}
    fo.set_hosts(w, p, ss, [names.KERNEL_HOST_NQN, names.SPDK_HOST_NQN])
    flows.attach_spdk(w, c.sh, exp)
    io = flows.HostIo(exp, sh=c.sh, journal=os.path.join(w.dir, 'acl.journal'))
    wr = io.write(16)
    check(wr['ok'], 'host_acl (a): a write of the granted SPDK host failed: %s' % wr)
    out['spdk_write'] = wr['seed']
    return out


def _host_acl_b(c):
    """host_acl (b): a second pool p2 (both CNs, A primary) names p1's NQN (the
    record refuses it: set by hand, a test tool, as dnv's etcd may hold it after two creates
    race, gateway/subsystem.go): its
    converge on A and B builds nothing under the NQN and reports the owner; the kernel host
    keeps reading p1's data; once p1's namespace and subsystem go, the next converge builds
    p2's subsystem under the NQN (its serial) and the host reads p2's volume (zeros)."""
    w, r, p = c.w, c.r, c.p
    exp = c.exp
    flows.create_pool(w, 'p2')
    p2 = r.pool('p2')
    v2 = flows.create_volume(w, p2, 'v2', SMALL_MIB)
    ss2 = r.add_subsystem(p2, nqn=names.user_nqn('p2', 'shared'), hosts=list(flows.LAB_HOSTS))
    ss2.nqn = exp.nqn
    r.touch(p2)
    ns2 = r.add_namespace(p2, ss2, v2)
    io = flows.host_ios(w, exp, c.kh, c.sh, journal=os.path.join(w.dir, 'shared.journal'))
    wr = io.write(32)
    check(wr['ok'], 'host_acl (b): a write to p1 failed: %s' % wr)
    def owner(x):
        # the shared NQN's rows (typed reason): pending on the cntlr that builds it, an error
        # naming the builder on any other
        return x.get('reason') == 'RES_REASON_SHARED_NQN'
    rows = fo.sync_cns(w, 'CN converge (p2 names p1\'s NQN)', allow=owner)
    for n, rs in rows.items():
        check([x for x in rs if owner(x) and x['status'] == 'error'],
              '%s: no row naming the NQN\'s builder (pool %s) to pool %s: %s'
              % (n, p.name, p2.name, flows.rows_text(rs) or 'every row ok'))
        gates = [g for g in lstatus.gates(flows.clients(w)(n))
                 if gate_pool(w, n, g) == p2.id]
        check(not gates, '%s built gates of p2 under p1\'s NQN: %s' % (n, gates))
        sub = flows.clients(w)(n).get_subsystem(exp.nqn)
        check(sub and sub.get('serial_number') == r.subsystem(p, exp.ss).serial,
              '%s: the NQN\'s subsystem changed serial: %s' % (n, sub and
                                                              sub.get('serial_number')))
    rd = flows.read_back(io, 32)
    check(rd == [wr['seed']], 'host_acl (b): p1 reads %s, want seed %d' % (rd, wr['seed']))
    # p1 leaves the NQN: hosts off it, its namespace and subsystem go
    if c.kh is not None:
        c.kh.disconnect(exp.nqn)
    c.sh.detach(exp.sp, exp.ss)
    r.remove_namespace(p, exp.ns)
    fo.sync_cns(w, 'CN converge (p1\'s namespace removed)', allow=owner)
    r.remove_subsystem(p, exp.ss)
    fo.sync_cns(w, 'CN converge (p1\'s subsystem removed: p2 builds under the NQN)')
    for n in w.cn_names():
        sub = flows.clients(w)(n).get_subsystem(exp.nqn)
        check(sub and sub.get('serial_number') == ss2.serial,
              '%s: the NQN\'s subsystem serial %s, want p2\'s %s' % (
                  n, sub and sub.get('serial_number'), ss2.serial))
    exp2 = flows.exp_of(w, p2, ns2)
    out = {'owner_rows': {n: [x['text'] for x in rs if owner(x)] for n, rs in rows.items()}}
    if c.kh is not None:
        connect_retry(lambda: flows.connect_kernel(w, c.kh, exp2), what='kernel connect to p2')
        nz = flows.HostIo(exp2, kh=c.kh).zeros(0, 1024)
        check(nz is None, 'host_acl (b): p2\'s new volume reads non-zero at block %s' % nz)
        out['p2_zeros'] = True
    flows.attach_spdk(w, c.sh, exp2)
    return out


def host_acl(w):
    """An empty host list admits nobody, a grant exactly that host, on both
    CNs; two pools in one CN naming one NQN."""
    c = setup(w, export=False)
    ps = fo.parts(w, 'ab')
    c.out['a'] = _host_acl_a(c)
    if 'b' in ps:
        c.out['b'] = _host_acl_b(c)
    c.save('host_acl')
    flows.finish(w, c.kh, c.sh)
    return c.out


# -- host cut ------------------------------------------------------------------------------------

def _kernel_states(c, exp=None):
    exp = exp or c.exp
    return {x['name']: x['state'] for x in c.kh.ctrls(exp.nqn)}


def _wait_kernel_live(c, exp=None, timeout=flows.HOST_WAIT_S):
    """The kernel host's controllers of exp's NQN, one per cntlr, live again; the seconds."""
    t0 = time.monotonic()
    n = len(c.p.cntlrs)
    common.wait_until(lambda: (len([s for s in _kernel_states(c, exp).values() if s == 'live'])
                               >= n), timeout, 0.2, 'the kernel host back on %s'
                      % (exp or c.exp).nqn)
    wait_ana(c, exp)
    return round(time.monotonic() - t0, 3)


def _connect_cut_host(c):
    """The kernel host connected with fast_io_fail_tmo and ctrl_loss_tmo (so that a cut host's
    IO fails soon after the cut; nvme-cli's option names unconfirmed on the lane)."""
    w = c.w
    c.kh.connect_pool(w.record, c.p, ss=c.exp.ss, ctrl_loss_tmo=CUT_CTRL_LOSS_S,
                      extra=['--fast_io_fail_tmo=%d' % CUT_FAST_IO_FAIL_S])
    c.kh.wait_head(c.exp.nqn, c.exp.nsid, flows.HOST_WAIT_S, size=c.exp.size,
                   paths=len(c.p.cntlrs))
    wait_ana(c)


def _cut_a(c, hc):
    """host_cut (a): the kernel host cut on both CNs (remove_host, then no
    controller of it left); its controllers leave live, its writes fail within
    fast_io_fail_tmo + 2 s; the SPDK host sees no failure and no pause; re-granted, the kernel
    host reconnects and its next load runs clean."""
    w, r, p = c.w, c.r, c.p
    ss = r.subsystem(p, c.exp.ss)
    hc.begin('cut_a')
    m = marks(w)
    t0 = hc.fault_at(faults.event(w, 'fault', kind='cut_host', host='kernel'))
    fo.set_hosts(w, p, ss, [names.SPDK_HOST_NQN])
    rm_s = round(time.monotonic() - t0, 3)
    for n in w.cn_names():
        recs = [x for x in write_records(w, n, m[n])]
        have = [(x['method'], (x.get('params') or {}).get('host'),
                 (x.get('params') or {}).get('timeout_ms')) for x in recs]
        check(have == [('nvmf_subsystem_remove_host', names.KERNEL_HOST_NQN,
                        REMOVE_HOST_TIMEOUT_MS)], '%s: the cut wrote %s' % (n, have))
        left = [x for x in lstatus.controllers(flows.clients(w)(n), c.exp.nqn)
                if x.get('hostnqn') == names.KERNEL_HOST_NQN]
        check(not left, '%s: controllers of the cut host left: %s' % (n, left))
    out = {'remove_s': rm_s}
    if c.kh is not None:
        common.wait_until(lambda: all(s != 'live' for s in _kernel_states(c).values()),
                          flows.HOST_WAIT_S, 0.2, 'the cut host\'s controllers to leave live')
        out['states'] = _kernel_states(c)
        t_fail = common.wait_until(
            lambda: time.monotonic() if (hc.kload.status().get('write_failures') or 0) else None,
            CUT_FAST_IO_FAIL_S + 30.0, 0.1, 'a failed write of the cut host')
        out['first_failure_s'] = round(t_fail - t0, 3)
        check(t_fail - t0 <= CUT_FAST_IO_FAIL_S + 2.0 + 1.0, 'host_cut (a): the cut host\'s '
              'first write failure %.1f s after the cut, want within fast_io_fail_tmo + 2 s'
              % (t_fail - t0))
    fo.set_hosts(w, p, ss, [names.KERNEL_HOST_NQN, names.SPDK_HOST_NQN])
    if c.kh is not None:
        out['reconnect_s'] = _wait_kernel_live(c)
    res = hc.end(kernel_failures=True, allow_io_errors=True, resync=False)
    check(res['spdk']['max_pause_ms'] < NO_PAUSE_MS and not res['spdk']['write_failures'],
          'host_cut (a): the other host paused %s ms, %s failures'
          % (res['spdk']['max_pause_ms'], res['spdk']['write_failures']))
    out['host'] = {k: res.get(k) for k in ('spdk', 'kernel', 'kernel_log')}
    hc.begin('cut_a_regranted')
    time.sleep(2.0)
    out['regranted'] = {k: v for k, v in hc.end(resync=False).items() if k in ('spdk', 'kernel')}
    return out


def _cut_b(c, hc):
    """host_cut (b): a cut while A's gate holds IO (suspended, action resume): A keeps the
    host and reports why (no remove_host while the gate holds IO), B removes it at once; A's
    next converge removes it once the gate holds nothing.

    The converge resumes, later in the same pass, any gate it finds suspended on a primary
    (its gate step takes it for its own re-stack's): the pass that reports the removal pending
    also ends the hold. The part checks that pass (the pending row; the agent's
    dnv_gate_resume in its log, no remove_host; the remove_host in the next pass) and resumes
    the gate itself only if it is still suspended. A snapshot barrier's suspend is the
    agent's own, which its gate step leaves alone; a suspend that is not, as this test's, is
    still resumed."""
    w, r, p = c.w, c.r, c.p
    A, B = c.A, c.B
    ss = r.subsystem(p, c.exp.ss)
    gname = fo.gate_name(w, p, c.exp.ns, A)
    hc.begin('cut_b')
    fo.suspend_gate(w, A, gname, HOLD_SUSPEND_MS, 'resume')
    time.sleep(0.5)
    held = gate_state(w, A, gname)
    m = marks(w)
    r.set_hosts(p, ss, [names.SPDK_HOST_NQN])
    rows_a, _n = goagents.push_cn(w, A)         # one pass (sync_cn may run a second)
    rows_b = goagents.sync_cn(w, B)
    waits = fo.rows_like('pending', 'removal of hosts %s waits' % names.KERNEL_HOST_NQN, gname)
    pend = [i for i, x in enumerate(rows_a) if waits(x)]
    check(pend, '%s: no pending row for the held gate: %s'
          % (A, flows.rows_text(rows_a) or 'every row ok'))
    flows.check_rows(rows_a, '%s (gate held)' % A, waits)
    flows.check_rows(rows_b, B)
    wa = [x for x in write_records(w, A, m[A])]
    check('nvmf_subsystem_remove_host' not in [x['method'] for x in wa], '%s removed a host '
          'while its gate held IO' % A)
    check('nvmf_subsystem_remove_host' in writes(w, B, m[B]), '%s did not remove the host' % B)
    after = gate_state(w, A, gname)
    if after['state'] == 'suspended':
        by = 'the test'
        fo.resume_gate(w, A, gname)
    else:
        by = 'the converge'
        sent = [x for x in wa if x['method'] == 'dnv_gate_resume'
                and (x.get('params') or {}).get('name') == gname]
        check(sent, '%s: gate %s is %s after the pass that kept the host, but the pass sent no '
              'resume of it (rows: %s)' % (A, gname, after['state'], flows.rows_text(rows_a)))
    m2 = w.agent_mark(A)
    flows.check_rows(goagents.sync_cn(w, A), '%s after the resume' % A)
    check('nvmf_subsystem_remove_host' in writes(w, A, m2), '%s did not remove the host after '
          'the resume' % A)
    fo.set_hosts(w, p, ss, [names.KERNEL_HOST_NQN, names.SPDK_HOST_NQN])
    if c.kh is not None:
        _wait_kernel_live(c)
    res = hc.end(kernel_failures=True, allow_io_errors=True, resync=False)
    check(not res['spdk']['write_failures'] and not res['spdk']['read_failures'],
          'host_cut (b): the SPDK host failed IO')
    return {'pending': [x['text'] for x in rows_a if waits(x)], 'held': held,
            'after_pass': after, 'resumed_by': by,
            'host': {k: res.get(k) for k in ('spdk', 'kernel')}}


def _cut_c(c):
    """host_cut (c): an emptied list: both hosts cut on both CNs, no controller left, a
    connect of either refused; restored after. The host process's controller h{sp}{ss} is
    detached first and attached again after: its paths, reconnecting, would make bdev_nvme
    refuse the probe itself (-EEXIST, same transport ID and host NQN) before any connect
    reaches a CN."""
    w, r, p = c.w, c.r, c.p
    ss = r.subsystem(p, c.exp.ss)
    c.sh.detach(c.exp.sp, c.exp.ss)
    fo.set_hosts(w, p, ss, [])
    out = {}
    for n in w.cn_names():
        left = lstatus.controllers(flows.clients(w)(n), c.exp.nqn)
        check(not left, '%s: controllers left with an empty host list: %s' % (n, left))
    if c.kh is not None:
        c.kh.disconnect(c.exp.nqn)
        out['kernel'] = {n: kernel_refused(c, c.exp, n) for n in w.cn_names()}
    out['spdk'] = {n: spdk_refused(w, c.exp, n) for n in w.cn_names()}
    fo.set_hosts(w, p, ss, [names.KERNEL_HOST_NQN, names.SPDK_HOST_NQN])
    if c.kh is not None:
        connect_retry(lambda: _connect_cut_host(c), what='kernel connect after the restore')
    flows.attach_spdk(w, c.sh, c.exp)
    io = flows.HostIo(c.exp, sh=c.sh)
    flows.read_back(io, 0)
    return out


def _reconnect_during_hold(c, how, journal, x):
    """One round of host_cut (d): A's gate suspended (RECONNECT_HOLD_MS, action resume), a
    journaled write W1 to block x held in it, then the kernel host's connection to A broken
    (how: 'reset', an nvme reset of its controller; 'tcp_reset', its sockets to A aborted with
    a TCP reset, faults.reset_kernel_conns); W1 completes, W2 follows to x and x reads W2. What
    it saw: the times, the reconnects A refused ("Host ID is already attached" in its log), the
    gate's replay count, the kernel's path lines."""
    w, p = c.w, c.p
    A = c.A
    a = c.r.cn(A)
    gname = fo.gate_name(w, p, c.exp.ns, A)
    dev = c.kh.device(c.exp.nqn, c.exp.nsid)
    off = lin.log_size(w, A)
    mark = c.kh.klog.mark('host_cut d %s' % how)
    t_s = time.monotonic()
    fo.suspend_gate(w, A, gname, RECONNECT_HOLD_MS, 'resume')
    res = {}

    def w1():
        res['w1'] = loads.journaled_write(dev, x, 1, journal)
        res['t_w1'] = time.monotonic()
    th = threading.Thread(target=w1, name='cut-d-w1', daemon=True)
    th.start()
    time.sleep(0.5)
    out = {'how': how}
    if how == 'reset':
        ctrl = c.kh.ctrl_at(c.exp.nqn, a.addr, a.port)
        check(ctrl is not None, 'host_cut (d): no kernel controller to %s' % A)
        rr = c.kh.run([lhost.NVME_CLI, 'reset', '/dev/' + ctrl['name']], check=False)
        out['reset'] = {'rc': rr.rc, 'ms': rr.ms, 'err': rr.err.strip()[-300:]}
    else:
        out['tcp_reset'] = faults.reset_kernel_conns(c.kh, a.addr, a.port)['ports']
    t_break = time.monotonic()
    th.join(RECONNECT_HOLD_MS / 1000.0 + 30.0)
    check(not th.is_alive() and res.get('w1', {}).get('ok'), 'host_cut (d, %s): W1 %s'
          % (how, res.get('w1', 'did not complete')))
    g = gate_state(w, A, gname)
    _wait_kernel_live(c)
    w2 = loads.journaled_write(dev, x, 1, journal)
    check(w2['ok'], 'host_cut (d, %s): W2 failed: %s' % (how, w2))
    got = hck.kernel_reader(dev)(x, 1)
    check(got == [w2['seed']], 'host_cut (d, %s): block %d reads %s, want W2 seed %d'
          % (how, x, got, w2['seed']))
    found = c.kh.klog.findings(mark)
    out.update(w1_after_suspend_s=round(res['t_w1'] - t_s, 3),
               w1_after_break_s=round(res['t_w1'] - t_break, 3),
               refused_connects=lin.count_lines(lin.log_since(w, A, off),
                                                'Host ID is already attached'),
               gate_replayed=(g.get('counters') or {}).get('replayed'),
               kernel_path_lines=found.get(lhost.KLOG_PATH, [])[:10])
    return out


def _cut_d(c):
    """host_cut (d), with restrict_per_listener only: a write W1 held in A's suspended
    gate while the kernel host's connection to A breaks, twice.

    First by an nvme reset of the controller. On the lane the reset waits for the hold (it takes
    about the rest of the deadline) and no reconnect is refused: Linux disables the controller
    (CC.EN 0) before it reconnects, and SPDK's target completes that only once the controller's IO
    has drained, so the old controller is gone first, with or without the policy. Recorded, not
    asserted.

    Then by a TCP reset of its connections (faults.reset_kernel_conns): the host reconnects
    after its reconnect delay while W1 is still held, and the policy refuses it ("Host ID is
    already attached", Connect without DNR) until the gate replays W1 at its deadline and the
    old controller goes; then the host resends W1 and writes W2. Asserted: the refusal, W1
    and W2 complete, the block reads W2, the journal verifies."""
    w, p = c.w, c.p
    if fo.cn_policy(w) != 'restrict' or c.kh is None:
        log('host_cut (d) skipped: it needs restrict_per_listener on the CNs and the kernel host')
        return {'skipped': 'policy %s, kernel host %s' % (fo.cn_policy(w), c.kh is not None)}
    x = c.exp.blocks - 16               # in the last quarter: no load's range
    journal = os.path.join(w.dir, 'cut_d.journal')
    out = {'reset': _reconnect_during_hold(c, 'reset', journal, x)}
    out['tcp_reset'] = _reconnect_during_hold(c, 'tcp_reset', journal, x)
    check(out['tcp_reset']['refused_connects'] > 0, 'host_cut (d): %s refused no reconnect ("Host '
          'ID is already attached") after a TCP reset while its gate held a write, with '
          'restrict_per_listener' % c.A)
    dev = c.kh.device(c.exp.nqn, c.exp.nsid)
    checker.assert_verify_clean(loads.verify_device(dev, x, 1, journal))
    return out


def host_cut(w):
    """The host cut (and the dup_host_policy evidence): a host cut on both CNs (its IO fails within
    fast_io_fail_tmo, the other host untouched); a cut while a gate holds IO waits for it; an
    emptied list; with restrict_per_listener a reconnect during a hold refused until the old
    controller is gone."""
    c = setup(w, export=False)
    w, r, p = c.w, c.r, c.p
    c.exp = flows.export_volume(w, p, 'v1', VOL_MIB)
    flows.attach_spdk(w, c.sh, c.exp)
    if c.kh is not None:
        _connect_cut_host(c)
    ps = fo.parts(w, 'abcd')
    n = c.exp.blocks
    hc = hck.HostCheck(w, c.exp, c.kh, c.sh, name='cut', spdk_range=(0, n // 2),
                       kernel_range=(n // 2, n // 4))
    for part, fn in (('a', _cut_a), ('b', _cut_b)):
        if part in ps:
            c.out[part] = fn(c, hc)
    if 'c' in ps:
        c.out['c'] = _cut_c(c)
    if 'd' in ps:
        c.out['d'] = _cut_d(c)
    c.save('host_cut')
    flows.finish(w, c.kh, c.sh)
    return c.out


# -- park ----------------------------------------------------------------------------------------

def _park_window(c, hc, exp1, exp2, park_s):
    """During a park: the kernel host's v1 head stays, its v1 paths are inaccessible, the v1
    load makes no progress and fails nothing; v2 stays optimized through the primary; the
    primary's v1 gate is active with its base, fail_all, nothing queued. Samples."""
    w, p = c.w, c.p
    A = c.A
    gname = fo.gate_name(w, p, exp1.ns, A)
    end = time.monotonic() + park_s
    ios0 = hc.kload.ios() if hc.kload is not None else None
    n = 0
    while time.monotonic() < end:
        time.sleep(1.0)
        g = gate_state(w, A, gname)
        check(g['state'] == 'active' and g['base'] and g['mode'] == 'fail_all'
              and not g['queued'], 'park: %s v1 gate %s' % (A, g))
        if c.kh is not None:
            check(c.kh.head(exp1.nqn, exp1.nsid) is not None, 'park: the v1 head went')
            ana1 = c.kh.ana_by_port(exp1.nqn, exp1.nsid)
            check(set(ana1.values()) == {'inaccessible'}, 'park: v1 paths %s' % ana1)
            ana2 = c.kh.ana_by_port(exp2.nqn, exp2.nsid)
            check(ana2.get(str(c.r.cn(A).port), ana2.get(c.r.cn(A).port)) == 'optimized',
                  'park: v2 paths %s' % ana2)
            st = hc.kload.status()
            check(not st['write_failures'] and not st['read_failures'], 'park: the v1 load '
                  'failed: %s' % st['errnos'])
            if n >= 2:
                check(hc.kload.ios() <= ios0 + 2 * hc.kload.threads, 'park: the v1 load went '
                      'on (%d IOs to a parked namespace)' % (hc.kload.ios() - ios0))
            elif n == 1:
                ios0 = hc.kload.ios()       # the IOs in flight at the park have completed
        n += 1
    return n


def _park_a(c, hc, exp1, exp2, park_s):
    """park (a): park v1 for longer than the host IO timeout: A's group 1
    inaccessible then its v1 gate fail_all; B writes nothing; the v1 load waits, v2's goes on;
    unpark (mode pass, then optimized): v1 resumes, its longest IO about the park, no failure,
    no I/O error line."""
    w, p = c.w, c.p
    A, B = c.A, c.B
    gname = fo.gate_name(w, p, exp1.ns, A)
    hc.begin('park_a')
    m = marks(w)
    hc.fault_at(faults.event(w, 'fault', kind='park'))
    fo.park(w, p, exp1.ns, True)
    recs = write_records(w, A, m[A])
    have = [(x['method'], (x.get('params') or {}).get('ana_state')
             or (x.get('params') or {}).get('mode')) for x in recs]
    # after the mode change the gate's writes in flight drain (a suspend with
    # action resume, and its resume) before the park is reported
    check(have == [('nvmf_subsystem_listener_set_ana_state', 'inaccessible'),
                   ('dnv_gate_set_mode', 'fail_all'), ('dnv_gate_suspend', None),
                   ('dnv_gate_resume', None)], '%s: the park wrote %s' % (A, have))
    check((recs[0].get('params') or {}).get('anagrpid') == exp1.nsid
          and (recs[1].get('params') or {}).get('name') == gname
          and ((recs[1].get('params') or {}).get('nvme_sct'),
               (recs[1].get('params') or {}).get('nvme_sc')) == (3, 2)
          and ((recs[2].get('params') or {}).get('name'),
               (recs[2].get('params') or {}).get('action')) == (gname, 'resume')
          and (recs[3].get('params') or {}).get('name') == gname,
          '%s: the park\'s calls %s' % (A, [x.get('params') for x in recs]))
    check(not writes(w, B, m[B]), '%s (standby) wrote at the park: %s' % (B, writes(w, B,
                                                                                 m[B])))
    samples = _park_window(c, hc, exp1, exp2, park_s)
    m2 = w.agent_mark(A)
    fo.park(w, p, exp1.ns, False)
    un = [(x['method'], (x.get('params') or {}).get('mode')
           or (x.get('params') or {}).get('ana_state'))
          for x in write_records(w, A, m2)]
    check(un == [('dnv_gate_set_mode', 'pass'),
                 ('nvmf_subsystem_listener_set_ana_state', 'optimized')],
          '%s: the unpark wrote %s, want the mode then the group optimized' % (A, un))
    res = hc.end(resync=False)
    if 'kernel' in res:
        check(res['kernel']['max_io_ms'] >= (park_s - 3.0) * 1000.0, 'park (a): the v1 load\'s '
              'longest IO %s ms, the park %.0f s: the IO did not wait' % (
                  res['kernel']['max_io_ms'], park_s))
    check(res['spdk']['max_ok_pause_ms'] < NO_PAUSE_MS, 'park (a): v2\'s load paused %s ms'
          % res['spdk']['max_ok_pause_ms'])
    guard = pause_guard(c, res, 'park', 'park (a)', own_s=park_s)
    lstatus.assert_pool_sound(w, p)
    return {'park_s': park_s, 'samples': samples, 'unpark': un, 'pause_guard_s': guard,
            'host': {k: res.get(k) for k in ('spdk', 'kernel', 'kernel_log')}}


def _park_b(c, hc, exp1, exp2):
    """park (b): parked across a handover: the new primary sets the v1 gate fail_all
    before its attach, keeps group 1 inaccessible and opens group 2; unpark there."""
    w, p = c.w, c.p
    hc.begin('park_b')
    fo.park(w, p, exp1.ns, True)
    ho = fo.handover(w, p, what='handover with v1 parked')
    hc.fault_at(ho.fault_mono)
    new = ho.new
    g1 = fo.gate_name(w, p, exp1.ns, new)
    recs = [x for x in write_records(w, new, ho.marks[new])]
    g1calls = [(x['method'], (x.get('params') or {}).get('mode')) for x in recs
               if (x.get('params') or {}).get('name') == g1 and x['method'] != 'dnv_gate_set_lease']
    check(g1calls[:2] == [('dnv_gate_set_mode', 'fail_all'), ('dnv_gate_attach', None)],
          '%s v1 gate: %s, want fail_all before the attach' % (new, g1calls))
    opened = [(x.get('params') or {}).get('anagrpid') for x in recs
              if x['method'] == 'nvmf_subsystem_listener_set_ana_state'
              and (x.get('params') or {}).get('ana_state') == 'optimized']
    check(opened == [exp2.nsid], '%s opened groups %s, want only %d' % (new, opened, exp2.nsid))
    cnode = c.r.cn(new)
    st = lstatus.ana_states(lstatus.listeners(flows.clients(w)(new), exp1.nqn), cnode.addr,
                            cnode.port) or {}
    # the listener lists a state for every ANA group of the subsystem (max_namespaces); the
    # groups of the case's two namespaces are judged
    check({g: st.get(g) for g in (exp1.nsid, exp2.nsid)}
          == {exp1.nsid: 'inaccessible', exp2.nsid: 'optimized'}, '%s listener %s'
          % (new, st))
    fo.park(w, p, exp1.ns, False)
    res = hc.end()
    # v1 parked through the handover (the kernel load), v2 handed over (the SPDK load)
    guard = pause_guard(c, res, 'park', 'park (b)')
    return {'new': new, 'v1_gate_calls': g1calls, 'timing': ho.timing, 'pause_guard_s': guard,
            'host': {k: res.get(k) for k in ('spdk', 'kernel')}}


def _park_c(c, exp1, exp2):
    """park (c): parked wins over read-only: v1's gate stays fail_all, v2's goes
    fail_writes; back to readwrite and unparked, both pass."""
    w, p = c.w, c.p
    A = c.A
    fo.park(w, p, exp1.ns, True)
    fo.set_level(w, p, 'readonly')
    g1 = gate_state(w, A, fo.gate_name(w, p, exp1.ns, A))
    g2 = gate_state(w, A, fo.gate_name(w, p, exp2.ns, A))
    check((g1['mode'], g2['mode']) == ('fail_all', 'fail_writes'), 'park (c): modes v1 %s, '
          'v2 %s, want fail_all and fail_writes' % (g1['mode'], g2['mode']))
    fo.set_level(w, p, 'readwrite')
    fo.park(w, p, exp1.ns, False)
    g1 = gate_state(w, A, fo.gate_name(w, p, exp1.ns, A))
    g2 = gate_state(w, A, fo.gate_name(w, p, exp2.ns, A))
    check((g1['mode'], g2['mode']) == ('pass', 'pass'), 'park (c): modes after %s, %s'
          % (g1['mode'], g2['mode']))
    return {'readonly_modes': ['fail_all', 'fail_writes']}


def park(w):
    """Two namespaces, the kernel load on v1 and the SPDK load on v2; a park of v1
    longer than the host IO timeout is a pause, not an error; parked across a handover; parked
    wins over read-only."""
    c = setup(w, export=False)
    w, r, p = c.w, c.r, c.p
    ss = flows.create_subsystem(w, p)
    v1 = flows.create_volume(w, p, 'v1', SMALL_MIB)
    v2 = flows.create_volume(w, p, 'v2', SMALL_MIB)
    exp1 = flows.exp_of(w, p, flows.create_namespace(w, p, ss, v1))
    exp2 = flows.exp_of(w, p, flows.create_namespace(w, p, ss, v2))
    c.exp = exp1
    flows.attach_spdk(w, c.sh, exp2)
    if c.kh is not None:
        flows.connect_kernel(w, c.kh, exp1)
        c.kh.wait_head(exp2.nqn, exp2.nsid, flows.HOST_WAIT_S, size=exp2.size,
                       paths=len(p.cntlrs))
    io_s = ((w.flow.get('host_params') or {}).get('io_timeout_ms') or fo.IO_TIMEOUT_MS) / 1000.0
    park_s = float(fo.opt(w, 'park_s', io_s + 5.0))
    ps = fo.parts(w, 'abc')
    hc = hck.HostCheck(w, exp1, c.kh, c.sh, name='park', spdk_exp=exp2, kernel_exp=exp1)
    if 'a' in ps:
        c.out['a'] = _park_a(c, hc, exp1, exp2, park_s)
    if 'b' in ps:
        c.out['b'] = _park_b(c, hc, exp1, exp2)
    if 'c' in ps:
        c.out['c'] = _park_c(c, exp1, exp2)
    c.save('park')
    flows.finish(w, c.kh, c.sh)
    return c.out


# -- read-only -----------------------------------------------------------------------------------

def _refused_writes(c, hc, what):
    """A write, an unmap and a Write Zeroes through the SPDK host fail with 0/0x06 (after its
    retries); an O_DIRECT write and a blkdiscard through the kernel host fail with EIO; each
    journaled as failed (F)."""
    w = c.w
    out = {}
    sio = flows.HostIo(c.exp, sh=c.sh, journal=hc.sload.journal)
    base = hc.spdk_range[0] + 64
    wr = sio.write(base)
    check(not wr['ok'] and (int(wr.get('nvme_sct', -1)), int(wr.get('nvme_sc', -1))) == (0, 6),
          '%s: an SPDK host write %s, want 0/0x06' % (what, checker.describe_io(wr)))
    out['spdk_write'] = checker.describe_io(wr)
    for zero in (False, True):
        d = sio.discard(base + 8, 8, zeroout=zero)
        check(not d['ok'] and 'sct=0 sc=6' in (d.get('error') or ''), '%s: an SPDK host %s: '
              '%s' % (what, d.get('via'), d))
        out['spdk_' + d['via']] = d['error']
    if c.kh is not None:
        kio = flows.HostIo(c.exp, kh=c.kh, journal=hc.kload.journal)
        kb = hc.kernel_range[0] + 64
        kw = kio.write(kb)
        check(not kw['ok'], '%s: a kernel host write succeeded' % what)
        out['kernel_write'] = kw.get('errno')
        kd = kio.discard(kb + 8, 8)
        check(not kd['ok'], '%s: a kernel host discard succeeded' % what)
        out['kernel_discard'] = kd.get('errno') or kd.get('error')
    return out


def _read_only_a(c, hc):
    """read_only (a): a journaled pattern through both hosts; readonly: A sets
    fail_writes, B and the DNs write nothing; reads return the journals' data; writes, unmaps
    and Write Zeroes fail; the legs' counters and bytes unchanged after 5 s; back to
    readwrite, writes succeed and the journals verify."""
    w, r, p = c.w, c.r, c.p
    A = c.A
    hc.begin('pattern')
    time.sleep(float(w.args.load_seconds))
    hc.end(resync=False)
    cl = flows.clients(w)(A)
    ranges = lin.leg_ranges(w, p, cn_name=A, per_slice=[(k, lay, ()) for k, lay
                                                        in slice_layouts(c, cl, A)])
    s0 = lin.side_iostat(w, p, clients=flows.clients(w))
    h0 = lin.leg_hashes(w, p, ranges)
    m = marks(w)
    mark = c.kh.klog.mark('read_only') if c.kh is not None else None
    fo.set_level(w, p, 'readonly')
    recs = write_records(w, A, m[A])
    check([(x['method'], (x.get('params') or {}).get('mode')) for x in recs]
          == [('dnv_gate_set_mode', 'fail_writes')], '%s: readonly wrote %s'
          % (A, [flows.rpc_line(x) for x in recs]))
    for n in flows.all_nodes(w):
        if n != A:
            check(not writes(w, n, m[n]), '%s wrote at readonly: %s' % (n, writes(w, n, m[n])))
    out = {'verify_readonly': {'spdk': hc.sload.verify(record=True).get('checked')}}
    if hc.kload is not None:
        out['verify_readonly']['kernel'] = hc.kload.verify(record=True).get('checked')
    out['refused'] = _refused_writes(c, hc, 'read_only (a)')
    time.sleep(5.0)
    probs = (lin.silence_problems(s0, lin.side_iostat(w, p, clients=flows.clients(w)))
             + lin.hash_problems(h0, lin.leg_hashes(w, p, ranges)))
    check(not probs, 'read_only (a): the legs changed at readonly: %s' % '; '.join(probs[:10]))
    if mark is not None:
        out['kernel_log'] = hck.klog_verdict(c.kh.klog.findings(mark),
                                             allow_io_errors=True)['counts']
    m2 = w.agent_mark(A)
    fo.set_level(w, p, 'readwrite')
    check([(x['method'], (x.get('params') or {}).get('mode'))
           for x in write_records(w, A, m2)] == [('dnv_gate_set_mode', 'pass')],
          '%s: back to readwrite wrote %s' % (A, writes(w, A, m2)))
    hc.begin('after_readonly')
    time.sleep(2.0)
    res = hc.end(resync=False)
    out['after'] = {k: res.get(k) for k in ('spdk', 'kernel')}
    return out


def _read_only_b(c, hc):
    """read_only (b): at readonly, a planned handover: the new primary sets fail_writes
    after its attach and before its listener opens; a write fails after the handover; back to
    readwrite there."""
    w, p = c.w, c.p
    fo.set_level(w, p, 'readonly')
    ho = fo.handover(w, p, what='handover at readonly')
    new = ho.new
    gname = fo.gate_name(w, p, c.exp.ns, new)
    meths = [(x['method'], (x.get('params') or {}).get('mode')
              or (x.get('params') or {}).get('ana_state'))
             for x in write_records(w, new, ho.marks[new])
             if (x.get('params') or {}).get('name') == gname
             or x['method'] == 'nvmf_subsystem_listener_set_ana_state']
    i_mode = meths.index(('dnv_gate_set_mode', 'fail_writes')) if (
        'dnv_gate_set_mode', 'fail_writes') in meths else None
    i_open = meths.index(('nvmf_subsystem_listener_set_ana_state', 'optimized')) if (
        'nvmf_subsystem_listener_set_ana_state', 'optimized') in meths else None
    check(i_mode is not None and i_open is not None and i_mode < i_open, '%s: %s, want '
          'fail_writes before the listener opens' % (new, meths))
    wr = flows.HostIo(c.exp, sh=c.sh, journal=hc.sload.journal).write(hc.spdk_range[0] + 128)
    check(not wr['ok'], 'read_only (b): a write succeeded after the handover at readonly')
    fo.set_level(w, p, 'readwrite')
    hc.begin('after_handover')
    time.sleep(2.0)
    res = hc.end()
    return {'new': new, 'calls': meths, 'write': checker.describe_io(wr),
            'host': {k: res.get(k) for k in ('spdk', 'kernel')}}


def read_only(w):
    """Readonly serves reads and refuses writes, unmaps and Write Zeroes through
    both hosts, leaving the legs unchanged; across a handover."""
    c = setup(w)
    ps = fo.parts(w, 'ab')
    hc = hck.HostCheck(w, c.exp, c.kh, c.sh, name='ro')
    c.out['a'] = _read_only_a(c, hc)
    if 'b' in ps:
        c.out['b'] = _read_only_b(c, hc)
    c.save('read_only')
    flows.finish(w, c.kh, c.sh)
    return c.out


# -- the teardown ladder ---------------------------------------------------------------------------

LADDER = ('readwrite', 'readonly', 'no_clone', 'no_thinpool', 'no_redund', 'no_migration',
          'no_side', 'disable')


def ladder_have(c):
    """What each role holds of the pool now (ladder_expect's shape)."""
    w, r, p = c.w, c.r, c.p
    out = {'dn': {}}
    for ct in p.cntlrs:
        name = r.cn(ct.cn).name
        role = 'primary' if ct.role == 'primary' else 'standby'
        cl = flows.clients(w)(name)
        objs = pool_objects(w, name, p)
        sub = cl.get_subsystem(c.exp.nqn)
        lis = None
        if sub is not None:
            st = lstatus.ana_states(lstatus.listeners(cl, c.exp.nqn), r.cn(name).addr,
                                    r.cn(name).port) or {}
            lis = st.get(c.exp.nsid)
        g = fo.gate_get(w, name, fo.gate_name(w, p, c.exp.ns, name))
        gs = None
        if g is not None:
            gs = g.get('state')
            if gs == 'suspended' and not g.get('base'):
                gs = 'no_base'              # a released gate before its deadline: base closed
        lv = 0
        for lvs in objs['stores']:
            lv += len(lstatus.lvols(cl, lvs))
        out[role] = {'subsystem': sub is not None, 'listener': lis, 'gate': gs,
                     'gate_mode': ((g or {}).get('mode') or {}).get('mode'),
                     'ctrlrs': len(objs['ctrlrs']), 'mirrors': len(objs['mirrors']),
                     'concats': len(objs['concats']), 'stores': len(objs['stores']),
                     'lvols': lv, 'stripes': len(objs['stripes'])}
    for d in r.dns_of(p):
        dcl = flows.clients(w)(d.name)
        sides = [lg for lg in flows.legs_on(w, p, d.name)]
        lvols = lstatus.lvols(dcl, names.dn_store(r.cluster, d.id))
        subs = lstatus.subsystems(dcl)
        out['dn'][d.name] = {
            'sides': len([lg for lg in sides
                          if names.side_alias(r.cluster, d.id, p.id, lg.side.id) in lvols]),
            'exports': len([n for n in leg_nqns_on(w, p, d.name) if n in subs])}
    return out


def _rung(c, level, out):
    fo.set_level(c.w, c.p, level)
    have = ladder_have(c)
    probs = ladder_problems(have, ladder_expect(level, len(c.r.groups(c.p)), len(c.r.legs(c.p)),
                                                len(c.p.volumes), len(c.p.slices)))
    check(not probs, 'teardown_ladder: at %s: %s' % (level, '; '.join(probs)))
    out.append({'level': level, 'primary': have['primary']})


def _ladder_a(c, hc):
    """teardown_ladder (a): readwrite to no_thinpool and back under the host check, 10 s at
    no_thinpool: the hosts wait (no failure: a pause; decision row 25, item (16)); the store
    loads clean."""
    w, p = c.w, c.p
    A = c.A
    off = lin.log_size(w, A)
    hc.begin('ladder_a')
    m = w.agent_mark(A)
    hc.fault_at(faults.event(w, 'fault', kind='level', level='no_thinpool'))
    down = fo.set_level(w, p, 'no_thinpool')
    time.sleep(LEVEL_HOLD_S)
    up = fo.set_level(w, p, 'readwrite')
    res = hc.end(resync=False)
    guard = pause_guard(c, res, 'level', 'teardown_ladder (a)', own_s=LEVEL_HOLD_S)
    no_recovery(c, A, off, 'teardown_ladder (a)')
    check_answers(c, A, m, ['bdev_lvol_load_lvstore'], lambda x: isinstance(x, dict),
                  'teardown_ladder (a) load: ')
    return {'down_s': down['s'], 'up_s': up['s'], 'hold_s': LEVEL_HOLD_S, 'pause_guard_s': guard,
            'host': {k: res.get(k) for k in ('spdk', 'kernel', 'kernel_log')}}


def _ladder_b(c, hc):
    """teardown_ladder (b): the loads stopped and verified; down one rung at a time to
    no_side, each rung's objects exact on every node; the hosts off; disable; back up one rung
    at a time; the hosts on; the journals verify; no dirty load; every mirror start clean."""
    w, p = c.w, c.p
    A = c.A
    off = lin.log_size(w, A)
    m = w.agent_mark(A)
    rungs = []
    for level in LADDER[1:7]:
        _rung(c, level, rungs)
    if c.kh is not None:
        c.kh.disconnect(c.exp.nqn)
    c.sh.detach(c.exp.sp, c.exp.ss)
    _rung(c, 'disable', rungs)
    for level in reversed(LADDER[:7]):
        _rung(c, level, rungs)
    flows.attach_spdk(w, c.sh, c.exp)
    if c.kh is not None:
        connect_retry(lambda: flows.connect_kernel(w, c.kh, c.exp), what='kernel connect')
    out = {'rungs': rungs, 'verify': {'spdk': hc.sload.verify(record=True).get('checked')}}
    if hc.kload is not None:
        out['verify']['kernel'] = hc.kload.verify(record=True).get('checked')
    no_recovery(c, A, off, 'teardown_ladder (b)')
    out['starts'] = start_answers_clean(c, A, m, 'teardown_ladder (b)')
    return out


def wait_legs_enabled(c, cn_name, timeout=45.0):
    """Every leg controller of the pool that bdev_nvme on CN cn_name lists is enabled again
    (after a DN ran again from SIGSTOP its controllers there are reset and reconnect, a second
    or so later; a mirror started meanwhile finds that leg without an IO channel and refuses
    "leg unreadable"); {controller: states} as they were first seen, and the seconds."""
    w, r, p = c.w, c.r, c.p
    cl = flows.clients(w)(cn_name)
    cnid = r.cn(cn_name).id
    ctrlrs = [names.leg_ctrlr(r.cluster, cnid, p.id, lg.id) for _s, _g, lg in r.legs(p)]

    def states():
        out = {}
        for n in ctrlrs:
            e = cl.get_nvme_controller(n)
            if e is not None:
                out[n] = sorted({str(x.get('state')) for x in e.get('ctrlrs') or ()})
        return out
    t0 = time.monotonic()
    first = states()
    common.wait_until(lambda: all(v == ['enabled'] for v in states().values()), timeout, 0.2,
                      'the leg controllers on %s enabled' % cn_name)
    return {'first': {k: v for k, v in first.items() if v != ['enabled']},
            's': round(time.monotonic() - t0, 3)}


def _ladder_c(c, hc):
    """teardown_ladder (c): readwrite straight to no_side under the host check (the side
    counters flat after the last detach) and back; a stopped DN while the mirrors stop
    (its machine SIGSTOPped, no_thinpool to no_redund: only its legs' rows are not ok; its legs
    come back out with a saved map and are re-added); a leg bdev claimed by a passthru made by
    hand (the mirror's start refused naming it until it goes; a detach takes it with the
    leg)."""
    w, r, p = c.w, c.r, c.p
    A = c.A
    out = {}
    # teardown under IO
    hc.begin('ladder_c')
    hc.fault_at(faults.event(w, 'fault', kind='level', level='no_side'))
    r.set_level(p, 'no_side')
    fo.sync_cns(w, 'CN converge (readwrite -> no_side)')
    s0 = lin.side_iostat(w, p, clients=flows.clients(w))
    flows.sync_dns(w, what='DN converge (no_side)')
    time.sleep(2.0)
    probs = lin.silence_problems(s0, lin.side_iostat(w, p, clients=flows.clients(w)))
    check(not probs, 'teardown_ladder (c): a side was written after the last detach: %s'
          % '; '.join(probs[:5]))
    fo.set_level(w, p, 'readwrite')
    res = hc.end(resync=False)
    out['under_io'] = {k: res.get(k) for k in ('spdk', 'kernel')}
    out['under_io']['pause_guard_s'] = pause_guard(c, res, 'level', 'teardown_ladder (c)')
    # a stopped DN while the mirrors stop
    fo.set_level(w, p, 'no_thinpool')
    d3 = r.dns_of(p)[-1].name
    d3_legs = [lg.id for lg in flows.legs_on(w, p, d3)]
    faults.stop(w, d3)
    try:
        r.set_level(p, 'no_redund')

        def fenced(x):
            # a row of one of the stopped DN's legs that is not ok, or a row still pending
            return (x.get('field') == 'leg_id_to_leg' and bool(x.get('ids'))
                    and x['ids'][0] in d3_legs) or x['status'] == 'pending'
        rows = goagents.sync_cn(w, A)
        flows.check_rows(rows, 'teardown_ladder (c): %s with %s stopped' % (A, d3), fenced)
        flows.check_rows(goagents.sync_cn(w, c.B), 'teardown_ladder (c): %s' % c.B)
        flows.sync_dns(w, [d for d in w.dn_names() if d != d3], what='DN converge (no_redund)')
        t0 = time.monotonic()
        tc = w.client(d3, actor=lrpc.TEST, timeout=2.0)
        try:
            tc.call('spdk_get_version')
            out['stopped_call'] = 'answered (not stopped?)'
        except (TimeoutError, OSError, lrpc.RpcError) as e:
            out['stopped_call'] = '%s after %.1f s' % (type(e).__name__, time.monotonic() - t0)
        finally:
            tc.close()
        out['fence_errors'] = [x['object'] for x in rows if fenced(x)]
    finally:
        faults.cont(w, d3)
    flows.sync_dns(w, what='DN converge (%s back)' % d3)
    fo.sync_cns(w, 'CN converge (%s back, no_redund)' % d3)
    out['legs_back'] = wait_legs_enabled(c, A)
    # a leg bdev held by a passthru made by hand
    g0 = p.slices[0].data_groups[0]
    mname = flows.mirror_name(w, p, g0, A)
    leg = flows.leg_bdev_of(w, p, g0.legs[0], A)
    faults.hold_bdev(w, A, leg)
    try:
        r.set_level(p, 'no_thinpool')
        flows.sync_dns(w, what='DN converge (no_thinpool)')
        refused = fo.rows_like('error', mname, 'start refused')
        texts = []
        for _ in range(2):
            rows = goagents.sync_cn(w, A)
            flows.check_rows(rows, 'teardown_ladder (c): the held leg', fo.any_of(
                refused, lambda x: x['status'] == 'pending'))
            t = [x['text'] for x in rows if refused(x)]
            check(t and leg in t[0], 'teardown_ladder (c): the start of %s with %s held: %s'
                  % (mname, leg, flows.rows_text(rows) or 'every row ok'))
            texts.append(t[0])
        out['held_refusals'] = texts
    finally:
        faults.release_hold(w, A)
    fo.sync_cns(w, 'CN converge (the hold released)')
    out['readd'] = fo.legs_back(w, p)
    # going down with the hold present: the detach takes the passthru with the leg
    fo.set_level(w, p, 'no_redund')
    faults.hold_bdev(w, A, leg)
    fo.set_level(w, p, 'no_side')
    faults.wait_gone(w, A, faults.HOLD_BDEV)
    out['hold_gone_with_the_leg'] = True
    fo.set_level(w, p, 'readwrite')
    out['resync_s'] = fo.wait_resync(w, p)
    lstatus.assert_pool_sound(w, p)
    return out


def teardown_ladder(w):
    """no_thinpool under IO is a pause; the whole ladder down to disable and
    back, each rung exact on every node; teardown under IO, with a stopped DN and with a leg
    bdev claimed by hand."""
    c = setup(w)
    ps = fo.parts(w, 'abc')
    hc = hck.HostCheck(w, c.exp, c.kh, c.sh, name='ladder')
    if 'a' in ps:
        c.out['a'] = _ladder_a(c, hc)
    if 'b' in ps:
        if hc.sload is None:
            hc.begin('ladder_b_pattern')
            time.sleep(2.0)
            hc.end(resync=False)
        c.out['b'] = _ladder_b(c, hc)
    if 'c' in ps:
        c.out['c'] = _ladder_c(c, hc)
    c.save('teardown_ladder')
    flows.finish(w, c.kh, c.sh)
    return c.out


# The failover flows in the suite's order, after those of flows.M4_FLOWS (lab/tests/run_lab.py,
# scripts/vm-run.sh LANE_CASES[lab]; lab/README.md "Recorded cases")
M5_FLOWS = ('standby', 'planned_handover', 'takeover', 'deposed_primary', 'host_acl',
            'host_cut', 'park', 'read_only', 'teardown_ladder')
LAB_FLOWS = flows.M4_FLOWS + M5_FLOWS

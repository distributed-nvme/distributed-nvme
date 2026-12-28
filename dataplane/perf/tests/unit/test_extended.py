# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the kit's adapter to the lab's flows (dnvperf/extended.py), with its mirror
watch (dnvperf/mirrorwatch.py) over a stand-in client, on the build host: no socket, no SPDK.

- every capability binds to the lab as it is in this tree, and every call extended.py makes
  through _fn() is one of CAPS's (the same positional count and keywords), so
  that the binding check is the calls' own;
- the timers a case's World takes: the lab's defaults, which the lab's timer rule accepts;
- each composition against stand-ins of the lab's functions (extended._resolve), over a real
  record (model.Record: pool p1 with 2 legs on dn1 and dn2, cntlrs on cn_a and cn_b; dn3 and dn4
  hold no leg) and a stand-in World: the calls in order with their arguments, and what it
  measures (a replace's copy and a resync, from the RPC records and the watch's samples);
- the dnv stack's choices (data group 0's last leg, the last DN outside the group, the n/a of a
  layout that cannot, its start), its bring-up at four slices (the World, the pool, the stripe
  unit's rule, the volume over the stripe, the fill of every slice store), the runner's refusal
  of x_failover on a layout of one CN, and
  what the runner keeps of the steps (a copy over before its load, the degraded mirror's fault
  and re-add).

The mirror watch's own tests are test_mirrorwatch.py's."""

import ast
import os
import re
import sys
import tempfile
import threading
import time
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
PERF_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
sys.path.insert(0, PERF_DIR)
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))     # test_mirrorwatch

import dnvperf  # noqa: E402,F401  (puts python/, lab/ and the mirror harness on sys.path)
from dnvperf import extended, matrix, runner  # noqa: E402
from dnvperf import layout as playout  # noqa: E402
from dnvperf.stacks import dnv as D  # noqa: E402
from dnvlab import flows, flows_m7, model, names  # noqa: E402
from dnvlab import sizes as lsz  # noqa: E402
from dnvlab import rpc as lrpc  # noqa: E402
from test_mirrorwatch import Mirrors, status  # noqa: E402  (the mirror stand-ins)

MiB = 1 << 20
GiB = 1 << 30
FO, LF, M7, FL = 'dnvlab.failover', 'dnvlab.legflows', 'dnvlab.flows_m7', 'dnvlab.flows'
POLL = 0.005


def read(rel):
    with open(os.path.join(PERF_DIR, rel)) as f:
        return f.read()


def lane_layout():
    return playout.load(os.path.join(PERF_DIR, 'layouts', 'lane.json'))


# -- stand-ins -------------------------------------------------------------------------------------

class Log:
    """An RpcLog stand-in: records with seq, mono, ms, actor, method, params."""

    def __init__(self):
        self.records = []
        self.lock = threading.Lock()

    def add(self, method, actor=lrpc.AGENT, **params):
        with self.lock:
            rec = {'seq': len(self.records) + 1, 'mono': time.monotonic(), 'ms': 1.0,
                   'actor': actor, 'method': method, 'params': params}
            self.records.append(rec)
            return rec

    def mark(self):
        with self.lock:
            return len(self.records)

    def since(self, mark, actor=None):
        with self.lock:
            return [r for r in self.records if r['seq'] > mark
                    and (actor is None or r['actor'] == actor)]

    def writes_since(self, mark, actor=None):
        return [r for r in self.since(mark, actor) if r['method'] not in lrpc.READ_METHODS]


class Stores(Mirrors):
    """The client stand-in: mirrors (test_mirrorwatch.Mirrors) and stores, {name: the
    bdev_lvol_get_lvstores entry} (get_lvstore)."""

    def __init__(self):
        Mirrors.__init__(self)
        self.stores = {}

    def get_lvstore(self, name):
        with self.lock:
            st = self.stores.get(name)
            return dict(st) if st is not None else None


class World:
    """What the compositions use of a lab World, over a real record (its args: the metadata
    ratio the lab's default)."""

    def __init__(self, r, client, dir_=None):
        self.record = r
        self.c = r.cluster
        self.args = types.SimpleNamespace(md_ratio=lsz.MD_RATIO)
        self.flow = {}
        self.logs = {}
        self._client = client
        self.clients = []
        self.dir = dir_ or os.path.dirname(r.path)

    def proc(self, name):
        return types.SimpleNamespace(log_path=os.path.join(self.dir, '%s.log' % name))

    def log(self, name, *lines):
        """Lines appended to process name's log."""
        with open(self.proc(name).log_path, 'a') as f:
            f.write(''.join(ln + '\n' for ln in lines))

    def cn_names(self):
        return [c.name for c in self.record.cns]

    def listen(self, name):
        c = self.record.cn(name)
        return c.addr, c.port

    def save_flow(self, **kv):
        self.flow.update(kv)

    def rpc_log(self, name):
        return self.logs.setdefault(name, Log())

    def mark(self, name):
        return self.rpc_log(name).mark()

    def agent_mark(self, name):
        """The agent's log mark (here: its call log's)."""
        return self.rpc_log(name).mark()

    def agent_writes_since(self, name, mark):
        return [x['method'] for x in self.rpc_log(name).writes_since(mark)]

    def client(self, name, actor=lrpc.TEST, log_reads=True, timeout=60.0):
        self.clients.append((name, log_reads, timeout))
        return self._client


class Lab:
    """The lab's functions the compositions call, stood in: fns[(module, name)]; every call
    recorded but the reads of the agents' logs (READS: logged in reads)."""

    READS = ('agent_timeline', 'agent_rpc_records', 'fence_timeline')

    def __init__(self):
        self.fns = {}
        self.calls = []
        self.reads = []

    def resolve(self, modname, fname):
        fn = self.fns[(modname, fname)]

        def call(*a, **k):
            (self.reads if fname in self.READS else self.calls).append((fname, a, k))
            return fn(*a, **k)
        return call

    def names(self):
        return [c[0] for c in self.calls]


def make_record(tmp, dns=('dn1', 'dn2', 'dn3', 'dn4'), legs=2, slices=1, pool=True):
    r = model.Record(os.path.join(tmp, 'etcd.json'), creation_epoch=1765000000)
    for i, n in enumerate(dns):
        r.add_dn(n, 4421 + i, '127.0.0.1', os.path.join(tmp, n + '.img'), 4 << 30)
    r.add_cn('cn_a', 4420, '127.0.0.1')
    r.add_cn('cn_b', 4430, '127.0.0.1')
    if pool:
        r.create_pool('p1', ['cn_a', 'cn_b'], dns=list(dns[:legs]), legs=legs,
                      data_size=256 * MiB, slices=slices)
    return r


def dirty_load(qd=16, start=True, done=True, md_len=2044, roots=2, tag=''):
    """A dnv_tgt's log lines of one dirty load by the batched scan, as a run of the matrix
    failover logs them (qd: the load's recovery_qd; start, done: the batched scan's start and
    completion lines)."""
    out = ['[2026-12-16 10:00:00.%s] blobstore.c:6753:bs_recover: *NOTICE*: Performing '
           'recovery on blobstore: clean=0 used_blobid_mask_len=1 force_recover=0 '
           'recovery_qd=%d' % (tag or '1', qd)]
    if start:
        out.append('blobstore.c:6740:bs_load_replay_md_batched: *NOTICE*: Starting batched '
                   'blobstore recovery: md_len=%d recovery_qd=%d scan_qd=8 '
                   'scan_pages_per_io=256' % (md_len, qd))
        out.append('blobstore.c:5944:bs_recovery_scan_continue: *NOTICE*: Batched blobstore '
                   'recovery discovered %d root pages' % roots)
    if done:
        out.append('blobstore.c:5958:bs_recovery_finish: *NOTICE*: Batched blobstore recovery '
                   'completed: roots=%d' % roots)
    return out


def mirrors_report(clean, lease_ms=None, deadline_ms=None, missing=False):
    """failover.mirror_statuses stood in: every group's mirror of the pool on CN cn_name as
    dnv_mirror_get answers it, with clean_start `clean` and the pool's timers (or those given);
    missing: the first mirror not there."""
    def fn(w, pool, cn_name):
        r = w.record
        p = r.pool(pool)
        out = {}
        for i, (_s, g) in enumerate(r.groups(p)):
            name = flows.mirror_name(w, p, g, cn_name)
            out[name] = None if missing and i == 0 else {
                'state': 'running', 'term': p.term, 'clean_start': clean,
                'lease': {'lease_ms': p.lease_ms if lease_ms is None else lease_ms,
                          'held': True, 'serving': True},
                'deadline_ms': p.deadline_ms if deadline_ms is None else deadline_ms}
        return out
    return fn


def promotion_events(p, kind, t0, term=2, margin_s=3.0, **change):
    """The new primary's timeline of pool p's promotion after a fault at t0, as the CN agent
    writes it (its timeline events): a handover's lease wait skipped on evidence, a takeover's
    kept (one lease of the pool and the margin after the last fence confirmation). change:
    {event: its mono, or None to leave it out} over the defaults."""
    last = t0 + 0.6
    end = last + p.lease_ms / 1000.0 + margin_s
    ev = [('term', t0 + 0.5, {'term': term}),
          ('fence_confirmed', last, {'last': last, 'all': True, 'legs': 2}),
          ('gates_attached', t0 + 1.0, {})]
    if kind == 'handover':
        ev += [('lease_skipped', t0 + 1.01, {'term': term, 'mirrors': 2, 'legs': 2}),
               ('ana_optimized', t0 + 1.02, {})]
    else:
        ev += [('lease_waited', end, {'term': term, 'legs': 2, 'unfenced': []}),
               ('ana_optimized', end + 0.01, {})]
    out = []
    for name, mono, kw in ev:
        mono = change.get(name, mono)
        if mono is not None:
            out.append(dict({'sp': names.hex16(p.id), 'event': name, 'mono': mono}, **kw))
    for name, mono in change.items():
        if name not in [x[0] for x in ev] and mono is not None:
            out.append({'sp': names.hex16(p.id), 'event': name, 'mono': mono, 'term': term})
    return out


class Base(unittest.TestCase):

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.r = make_record(self.tmp.name)
        self.mirrors = Stores()
        self.w = World(self.r, self.mirrors)
        self.p = self.r.pool('p1')
        self.lab = Lab()
        # the CN agent's log, stood in: its timeline (failover.agent_timeline over it; a mark
        # leaves nothing out, the compositions filter by the fault's time) and its calls
        # (failover.agent_rpc_records: the World's call log)
        self.agent = types.SimpleNamespace(timeline=[])
        self.lab.fns[(FO, 'agent_timeline')] = lambda w, name, mark: list(self.agent.timeline)
        self.lab.fns[(FO, 'agent_rpc_records')] = lambda w, name, mark: \
            w.rpc_log(name).since(mark)
        self.lab.fns[(FO, 'fence_timeline')] = lambda w, pool, term: []
        extended._CACHE.clear()
        for cap in ('failover', 'legs', 'snapshots', 'slices', 'hazard'):
            extended._CACHE[cap] = ('ok', extended.CAPS[cap][1])
        pt = mock.patch.object(extended, '_resolve', self.lab.resolve)
        pt.start()
        self.addCleanup(pt.stop)

    def tearDown(self):
        extended._CACHE.clear()
        self.tmp.cleanup()

    def group0(self):
        return self.p.slices[0].data_groups[0]


# -- the capability table against the lab ----------------------------------------------------------

class Capabilities(unittest.TestCase):

    def setUp(self):
        extended._CACHE.clear()

    def tearDown(self):
        extended._CACHE.clear()

    def test_every_capability_binds_to_the_lab(self):
        """Every function of CAPS is the lab's and takes the kit's call: no misfit; the lab in
        this tree has every capability's flows, so no capability is n/a."""
        states = {c: extended.status(c) for c in extended.CAPS}
        self.assertEqual([c for c, (s, _t) in states.items() if s == 'misfit'], [], states)
        self.assertEqual(sorted(extended.CAPS), ['failover', 'hazard', 'legs', 'slices',
                                                 'snapshots'])
        for cap in extended.CAPS:
            self.assertEqual(states[cap][0], 'ok', (cap, states[cap]))
            _ms, modname, calls = extended.CAPS[cap]
            for fname, (args, kw) in calls.items():
                fn = extended._resolve(modname, fname)
                self.assertEqual(extended.fit_problem(fn, args, kw), '', (modname, fname))
        self.assertEqual(states['slices'], ('ok', 'dnvlab.flows'))
        self.assertIsNone(extended.na('slices'))
        self.assertIsNone(matrix.skip_reason(matrix.BY_NAME['dnv_slices4'], 'skip', extended.na))
        self.assertIsNone(extended.needs('failover', 'dnv'))
        self.assertIsNone(extended.needs('snapshot', 'stock'))
        # the hazard case (decision row 142): the lab's step and its parts, a row each in the
        # kit's table
        self.assertEqual(states['hazard'], ('ok', 'dnvlab.hazard'))
        self.assertIsNone(extended.needs('stale_read', 'dnv'))
        self.assertIsNone(matrix.skip_reason(matrix.BY_NAME['x_stale_read'], 'skip',
                                             extended.na))
        self.assertEqual(matrix.STALE_READ_PARTS, extended._resolve('dnvlab.hazard', 'PARTS'))
        self.assertEqual(extended.CAPS['hazard'][2]['run_part'][0][4],
                         runner.stale_read_lba(GiB, MiB, 64 * MiB))

    def test_the_replace_deadline_is_the_agents(self):
        """REPLACE_DEADLINE_S is the Go CN agent's deadline of dnv_mirror_replace_leg, 0: none, so
        that no copy the kit waits for is dropped and started again, however long it takes (a
        check of the repository's sources, skipped where they are not)."""
        self.assertEqual(extended.REPLACE_DEADLINE_S, 0)
        src = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', '..', '..',
                           'agent', 'cnagent', 'mirrors.go')
        if not os.path.isfile(src):
            self.skipTest('no Go sources beside the kit')
        with open(src) as f:
            self.assertRegex(f.read(), r'replaceDeadlineS\s*=\s*%d\b'
                             % extended.REPLACE_DEADLINE_S)

    def test_a_call_that_does_not_fit_is_a_misfit(self):
        """A present function the kit's call does not bind to is an error, not an n/a."""
        caps = dict(extended.CAPS)
        caps['legs'] = ('M6', LF, {'fail_leg': (('w', 'p1'), {'colour': 1})})
        with mock.patch.object(extended, 'CAPS', caps):
            self.assertEqual(extended.status('legs')[0], 'misfit')
            with self.assertRaises(extended.Misfit):
                extended.needs('degraded', 'dnv')
        extended._CACHE.clear()
        caps['legs'] = ('M6', LF, {'no_such_flow': (('w',), {})})
        with mock.patch.object(extended, 'CAPS', caps):
            self.assertEqual(extended.status('legs'), ('na', 'n/a: needs M6'))

    def test_a_create_pool_without_slices_is_m8_not_joined(self):
        """A lab whose create_pool takes no "slices" reads n/a: needs M8 for the slices
        capability, which skips dnv_slices4; its other functions need no such parameter."""
        def old_create_pool(w, name='p1', legs=None, data_mib=None, dns=None,
                            max_data_groups=None, prefill=None, cns=None, cluster_size=None,
                            md_inline=False):
            return None
        real = extended._resolve

        def resolve(modname, fname):
            return old_create_pool if fname == 'create_pool' else real(modname, fname)
        with mock.patch.object(extended, '_module', lambda name: types.SimpleNamespace(
                create_pool=old_create_pool, store_states=flows.store_states,
                volume_bdev=flows.volume_bdev)), \
                mock.patch.object(extended, '_resolve', resolve):
            self.assertEqual(extended.status('slices'), ('na', 'n/a: needs M8'))
            self.assertEqual(matrix.skip_reason(matrix.BY_NAME['dnv_slices4'], 'skip',
                                                extended.na), 'n/a: needs M8')
        extended._CACHE.clear()
        self.assertEqual(extended.status('slices')[0], 'ok')

    def test_the_adapters_calls_are_its_table(self):
        """Each _fn(cap, name)(...) of extended.py calls its lab function as CAPS says (the same
        positional count and keywords), once, and every CAPS function is called, so that the
        binding check of status() is the calls' own."""
        tree = ast.parse(read('dnvperf/extended.py'))
        made = {}
        for n in ast.walk(tree):
            if (isinstance(n, ast.Call) and isinstance(n.func, ast.Call)
                    and isinstance(n.func.func, ast.Name) and n.func.func.id == '_fn'):
                cap, lab_fn = (a.value for a in n.func.args)
                self.assertNotIn((cap, lab_fn), made, 'two calls of %s.%s' % (cap, lab_fn))
                made[(cap, lab_fn)] = (len(n.args), sorted(k.arg for k in n.keywords
                                                           if k.arg is not None))
        want = {(cap, f): (len(a), sorted(kw)) for cap, (_ms, _mod, calls)
                in extended.CAPS.items() for f, (a, kw) in calls.items()}
        # create_pool_slices passes **kw on top of slices=: its table holds the kit's keywords
        got_slices = made.pop(('slices', 'create_pool'))
        want_slices = want.pop(('slices', 'create_pool'))
        self.assertEqual(got_slices, (2, ['slices']))
        self.assertIn('slices', want_slices[1])
        self.assertEqual(made, want)

    def test_the_lab_flows_the_compositions_follow(self):
        """The lab's own cases call the flows as the compositions do: flows_m6's held RPC fail;
        flows_m5's takeover (the resync's too) then legs_back and come_back, the takeover
        to the first standby (failover.other_cn, as extended.first_standby); flows_m7's
        create_snapshot."""
        src = {m: read(os.path.join('..', 'lab', 'dnvlab', m + '.py'))
               for m in ('flows_m5', 'flows_m6', 'flows_m7', 'failover')}
        self.assertIn("legflows.fail_leg(w, p, B1, 'rpc', hold=True)", src['flows_m6'])
        fo = src['failover']
        body = fo[fo.index('def other_cn'):fo.index('def agent_writes')]
        self.assertIn('st = r.standbys(pool)', body)
        self.assertIn('return r.cn(st[0].cn).name', body)
        body = fo[fo.index('def takeover('):fo.index('def come_back')]
        self.assertIn('new = to_cn or other_cn(w, p)', body)
        a = src['flows_m5']
        body = a[a.index('def _takeover_a'):a.index('def _takeover_b')]
        order = [body.index(x) for x in ('fo.takeover(', 'fo.legs_back(', 'hc.end()',
                                         'fo.come_back(', 'wait_ana(c)')]
        self.assertEqual(order, sorted(order))
        self.assertIn('def create_snapshot(w, pool, origin, name', src['flows_m7'])


# -- the timers ------------------------------------------------------------------------------------

class KitTimers(unittest.TestCase):
    """The kit has no layout key for the timers: a case's World takes the lab's defaults
    (stacks.common.lab_args over world.options; the dnv stack's make_world overrides none of
    them), and the lab's timer rule, which the kit's start runs (extended.start_world:
    failover.check_timers), holds for them (the lease 4 s and the leg deadline 2 s of decision
    row 140, the margin 3 s)."""

    def test_the_kit_takes_the_labs_timers(self):
        from dnvlab import failover as fo
        from dnvperf.stacks import common as sc
        # the runner's options hold none of the lab's timers; the stack overrides others
        a = sc.lab_args(types.SimpleNamespace(layout='lane.json'), legs=2, slices=1)
        self.assertEqual((a.lease_ms, a.deadline_ms, a.hold_ms),
                         (model.LEASE_MS, model.DEADLINE_MS, model.HOLD_MS))
        saved = {}
        w = types.SimpleNamespace(args=a, save_flow=lambda **kw: saved.update(kw))
        t = fo.check_timers(w)              # TestFail if the rule does not hold
        self.assertEqual((t['lease_ms'], t['deadline_ms'], t['lease_margin_s']),
                         (model.LEASE_MS, model.DEADLINE_MS, extended.LEASE_MARGIN_S))
        self.assertEqual(saved['timers'], t)
        self.assertEqual(fo.timer_problems(t) + fo.at_target_problems(t), [])


# -- the failover checks as the rows' own (pure) ---------------------------------------------------

class Bars(unittest.TestCase):
    """The checks the kit adds to its failover rows (x_failover, x_resync's takeover), to
    x_unclean's rows and to x_stale_read's: every dirty load by the batched scan
    (batched_problems), the new primary's mirrors' clean starts and timers (mirror_problems),
    the stores' metadata pages (md_pages_problems)."""

    def fork(self, rel):
        with open(os.path.join(PERF_DIR, '..', 'blobstore', 'spdk', rel)) as f:
            return f.read()

    def test_the_texts_are_the_forks(self):
        """Each line the check reads is one the fork's blobstore.c logs (the format strings of
        its log calls, with the fields the check parses), and RECOVERY_QD is lvol.c's queue
        depth of every lvol store load."""
        src = self.fork(os.path.join('lib', 'blob', 'blobstore.c'))
        calls = re.findall(r'SPDK_(NOTICE|WARN|ERR)LOG\(((?:"[^"]*"\s*(?:PRI\w+\s*)?)+)', src)
        fmts = {}
        for level, body in calls:
            text = ''.join(re.findall(r'"([^"]*)"', body))
            fmts.setdefault(text, level)

        def one(needle, level, *fields):
            got = [(t, lv) for t, lv in fmts.items() if needle in t]
            self.assertEqual(len(got), 1, (needle, got))
            self.assertEqual(got[0][1], level, needle)
            for f in fields:
                self.assertIn(f + '=%', got[0][0], (needle, f))
        one(extended.RECOVERY_LINE, 'NOTICE', 'recovery_qd')
        one(extended.BATCH_START, 'NOTICE', 'md_len', 'recovery_qd', 'scan_qd')
        one(extended.BATCH_DONE, 'NOTICE', 'roots')
        one(extended.BATCH_FALLBACK, 'WARN')
        one(extended.BATCH_FAILED, 'ERR')
        # the scan's other notices (its retry after a failed chunk read among them) read
        # neither as its completion nor as a failure
        others = [t for t in fmts if 'Batched blobstore recovery' in t
                  and extended.BATCH_DONE not in t and extended.BATCH_FAILED not in t]
        self.assertGreaterEqual(len(others), 4, others)
        for t in others:
            self.assertEqual(extended.batched_loads(dirty_load(done=False) + [t])[0]['done'],
                             0, t)
            self.assertEqual(extended.batched_problems('x', 'cn_b', dirty_load() + [t]), [], t)
        lvol = self.fork(os.path.join('lib', 'lvol', 'lvol.c'))
        self.assertIn('#define SPDK_LVOL_BLOB_OPTS_RECOVERY_QD %d' % extended.RECOVERY_QD, lvol)
        self.assertIn('opts->recovery_qd = SPDK_LVOL_BLOB_OPTS_RECOVERY_QD;', lvol)

    def test_one_batched_load(self):
        """A run's lines of one dirty load (dirty_load) pass, parsed; no load passes too."""
        lines = ['some other line'] + dirty_load() + ['blobstore.c: a later line']
        self.assertEqual(extended.batched_problems('takeover', 'cn_b', lines), [])
        self.assertEqual(extended.batched_loads(lines), [
            {'recovery_qd': 16, 'starts': 1, 'md_len': 2044, 'scan_qd': 8, 'done': 1,
             'roots': 2}])
        self.assertEqual(extended.batched_problems('handover', 'cn_b', ['x', 'y']), [])
        self.assertEqual(extended.batched_loads([]), [])

    def test_two_loads_each_batched(self):
        lines = dirty_load(md_len=2044, roots=2, tag='1') + dirty_load(md_len=6140, roots=3,
                                                                       tag='2')
        self.assertEqual(extended.batched_problems('x_unclean', 'cn_a', lines), [])
        self.assertEqual([(x['md_len'], x['roots']) for x in extended.batched_loads(lines)],
                         [(2044, 2), (6140, 3)])

    def test_the_serial_scan(self):
        """recovery_qd 0 (the default of a store not loaded through lvol.c) and no batched
        lines: the serial scan."""
        probs = extended.batched_problems('takeover', 'cn_b',
                                          dirty_load(qd=0, start=False, done=False))
        self.assertEqual(probs, [
            "takeover: cn_b's dirty load 1: recovery_qd=0, want 16 (lvol.c's; the serial "
            "scan)",
            "takeover: cn_b's dirty load 1: no \"Starting batched blobstore recovery\" line "
            "before the log's end: the batched scan did not run (the serial scan, or a silent "
            "fall-back to it)"])
        # a fork without the batched scan logs the line without its tail
        probs = extended.batched_problems('takeover', 'cn_b', [
            'blobstore.c:6420:bs_recover: *NOTICE*: Performing recovery on blobstore'])
        self.assertEqual(len(probs), 2, probs)
        self.assertIn('names no recovery_qd (a fork without the batched scan)', probs[0])
        # recovery_qd 16 but no start: a silent fall-back before the scan began
        probs = extended.batched_problems('takeover', 'cn_b', dirty_load(start=False,
                                                                         done=False))
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('the batched scan did not run', probs[0])

    def test_a_missing_completion(self):
        probs = extended.batched_problems('takeover', 'cn_b', dirty_load(done=False))
        self.assertEqual(probs, [
            "takeover: cn_b's dirty load 1: 0 \"Batched blobstore recovery completed\" lines "
            "after its start, want one (the scan did not complete)"])

    def test_a_fall_back(self):
        """A fall-back line fails the check wherever it is, even with the start and the
        completion there; so does a failed scan (a failed load)."""
        fell = ('[x] blobstore.c:5881:bs_recovery_batched_fallback: *WARNING*: Falling back to '
                'serial blobstore recovery: failed to record root page')
        probs = extended.batched_problems('takeover', 'cn_b', dirty_load() + [fell])
        self.assertEqual(probs, ['takeover: cn_b fell back to the serial scan: Falling back to '
                                 'serial blobstore recovery: failed to record root page'])
        failed = ('blobstore.c:5866:bs_recovery_batched_fail: *ERROR*: Batched blobstore '
                  'recovery failed: excessive root pages detected (-84)')
        probs = extended.batched_problems('takeover', 'cn_b', dirty_load(done=False) + [failed])
        self.assertEqual(len(probs), 2, probs)
        self.assertEqual(probs[1], "takeover: cn_b's batched scan failed (a failed load): "
                                   "Batched blobstore recovery failed: excessive root pages "
                                   "detected (-84)")

    def test_each_load_has_its_own_lines(self):
        """The start and completion count for the load whose recovery line comes last before
        them: two loads whose first has none, or whose lines both follow the second load's
        recovery line, fail; a completion before its start does not count; one start too
        many fails; a batched line before any recovery line fails."""
        first, second = dirty_load(tag='1'), dirty_load(tag='2')
        probs = extended.batched_problems('x', 'cn_b', first[:1] + second)
        self.assertEqual(len(probs), 1, probs)
        self.assertIn("cn_b's dirty load 1: no \"%s\" line before the next dirty load"
                      % extended.BATCH_START, probs[0])
        probs = extended.batched_problems('x', 'cn_b', first[:1] + second[:1] + first[1:]
                                          + second[1:])
        self.assertIn("dirty load 1: no", probs[0])
        self.assertIn("dirty load 2: 2 \"%s\" lines, want one" % extended.BATCH_START,
                      probs[1])
        probs = extended.batched_problems('x', 'cn_b', [first[0], first[3], first[1]])
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('0 "%s" lines after its start' % extended.BATCH_DONE, probs[0])
        probs = extended.batched_problems('x', 'cn_b', first[1:] + second)
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('cn_b logged the batched scan with no "%s" line before it'
                      % extended.RECOVERY_LINE, probs[0])

    def test_a_log_that_cannot_be_read(self):
        self.assertEqual(extended.batched_problems('part 3', 'cn_b', None), [
            "part 3: cn_b's log could not be read (the check that its dirty loads ran the "
            "batched scan)"])
        self.assertEqual(extended.batched_loads(None), [])
        self.assertIsNone(extended.count_lines(None, 'x'))
        self.assertEqual(extended.count_lines(dirty_load() * 2, extended.RECOVERY_LINE), 2)

    def test_the_mirrors(self):
        ok = {'m1': {'clean_start': True, 'lease': {'lease_ms': 4000}, 'deadline_ms': 2000},
              'm0': {'clean_start': True, 'lease': {'lease_ms': 4000}, 'deadline_ms': 2000}}
        self.assertEqual(extended.mirror_problems('handover', ok, True, 4000, 2000), [])
        self.assertEqual(extended.mirror_summary(ok)['m0'],
                         {'clean_start': True, 'lease_ms': 4000, 'deadline_ms': 2000})
        probs = extended.mirror_problems('takeover', ok, False, 4000, 2000)
        self.assertEqual(probs, ["takeover: mirror m0: clean_start True, want False (a "
                                 "takeover's starts are unclean)",
                                 "takeover: mirror m1: clean_start True, want False (a "
                                 "takeover's starts are unclean)"])
        # a field missing is no evidence: clean_start None is not False
        odd = {'m0': {'lease': {}}, 'm1': None}
        self.assertEqual(extended.mirror_problems('takeover', odd, False, 4000, 2000), [
            'takeover: mirror m0: clean_start None, want False (a takeover\'s starts are '
            'unclean)', "takeover: mirror m0: lease.lease_ms None, want the pool's 4000",
            "takeover: mirror m0: deadline_ms None, want the pool's 2000",
            'takeover: mirror m1: not on the new primary'])
        self.assertEqual(extended.mirror_summary(odd)['m1'], None)
        self.assertEqual(extended.mirror_problems('handover', {}, True, 4000, 2000),
                         ['handover: the new primary reports no mirror of the pool'])

    def test_the_pages(self):
        self.assertEqual(extended.md_pages_problems('ratio 10', {'s': 2044}, 2044, 10), [])
        self.assertEqual(extended.md_pages_problems('ratio 100', {'s': 2044, 't': 6140}, 6140,
                                                    100),
                         ['ratio 100: store s reports 2044 metadata pages, want 6140 '
                          '(sizes.SliceSizes at ratio 100)'])
        self.assertEqual(extended.md_pages_problems('takeover', {}, 2044, 10),
                         ['takeover: no store of the pool listed (its metadata pages unread)'])


# -- the compositions, against stand-ins -----------------------------------------------------------

class FailoverFlows(Base):

    def test_the_start(self):
        """failover.start_world's steps without the host process: the policy (restrict), the
        timer rule with the kernel host, the lab's start (flows.start_world), the policy read
        back from every CN."""
        seen = {}
        self.lab.fns[(FO, 'cn_policy')] = lambda w: 'restrict'
        self.lab.fns[(FO, 'check_timers')] = lambda w, kh: {'lease_ms': 10000}
        self.lab.fns[(FO, 'dup_host_policy')] = lambda w, n: 'restrict_per_listener'

        def start_world(w, dns=None, cns=None, host=True):
            seen['restrict'] = w.args.cn_restrict
            self.lab.calls.append(('flows.start_world', (w,), {'host': host}))
        with mock.patch.object(flows, 'start_world', start_world):
            out = extended.start_world(self.w, 'KH')
        self.assertEqual(self.lab.names(), ['cn_policy', 'check_timers', 'flows.start_world',
                                            'dup_host_policy', 'dup_host_policy'])
        self.assertEqual(self.lab.calls[1][1], (self.w, 'KH'))
        self.assertEqual(self.lab.calls[2][2], {'host': False})
        self.assertEqual([c[1][1] for c in self.lab.calls[3:]], ['cn_a', 'cn_b'])
        self.assertTrue(seen['restrict'])
        want = {'cn_a': 'restrict_per_listener', 'cn_b': 'restrict_per_listener'}
        self.assertEqual(out, {'policy': want, 'timers': {'lease_ms': 10000}})
        self.assertEqual(self.w.flow['cn_dup_host_policy'], want)
        # a CN that runs with SPDK's default
        self.lab.fns[(FO, 'dup_host_policy')] = lambda w, n: None if n == 'cn_b' else \
            'restrict_per_listener'
        with mock.patch.object(flows, 'start_world', start_world):
            with self.assertRaises(RuntimeError) as cm:
                extended.start_world(self.w)
        self.assertIn("'cn_b': 'allow'", str(cm.exception))

    def test_a_handover(self):
        """failover.handover, then the new primary's mirrors read (failover.mirror_statuses),
        then the case's checks: a clean load (flows_m5.no_recovery: no "Performing recovery"
        line in the new primary's log since the flow's start), the lease wait skipped
        (lease_problems over the new primary's timeline since the fault), every mirror started
        clean with the pool's timers (mirror_problems)."""
        res = flows.Result(pool='p1', term=2, old='cn_a', new='cn_b', fault_mono=5.0,
                           release_s=0.4, release_rows=9, timing={'steps': {'fault': 0.0},
                                                                  'total_s': 1.1},
                           total_s=1.1, lease_wait_s=0.01, rpcs={'cn_a': []}, marks={'x': 1})
        self.w.log('cn_b', 'an earlier start: %s (before the flow)' % extended.RECOVERY_LINE)
        lines = []
        # an earlier promotion's wait, before the fault: not this handover's
        self.agent.timeline.extend(promotion_events(self.p, 'takeover', -20.0, term=1))

        def handover(w, pool):
            self.w.log('cn_b', 'bs_load', *lines)
            self.agent.timeline.extend(promotion_events(self.p, 'handover', 5.0))
            return res
        self.lab.fns[(FO, 'handover')] = handover
        self.lab.fns[(FO, 'mirror_statuses')] = mirrors_report(True)
        out = extended.handover(self.w, self.p)
        self.assertEqual(self.lab.calls, [('handover', (self.w, self.p), {}),
                                          ('mirror_statuses', (self.w, self.p, 'cn_b'), {})])
        self.assertEqual(out['kind'], 'handover')
        self.assertEqual((out['old'], out['new'], out['term'], out['total_s']),
                         ('cn_a', 'cn_b', 2, 1.1))
        self.assertNotIn('rpcs', out)
        self.assertNotIn('marks', out)
        self.assertEqual((out['recovery_lines'], out['loads'], out['lease'], out['problems']),
                         (0, [], 'skipped', []))
        self.assertEqual(sorted(x['clean_start'] for x in out['mirrors'].values()),
                         [True, True])
        self.assertEqual({(x['lease_ms'], x['deadline_ms']) for x in out['mirrors'].values()},
                         {(self.p.lease_ms, self.p.deadline_ms)})
        # a handover whose new primary loaded the store dirty: a problem of the row (by the
        # batched scan: the count's problem alone)
        lines.extend(dirty_load())
        self.agent.timeline[:] = []
        out = extended.handover(self.w, self.p)
        self.assertEqual(out['recovery_lines'], 1)
        self.assertEqual(len(out['problems']), 1)
        self.assertIn('cn_b logged "%s" 1 times, want none (a clean load)'
                      % extended.RECOVERY_LINE, out['problems'][0])
        self.assertEqual([x['md_len'] for x in out['loads']], [2044])

    def handover_problems(self, events, clean=True, **mirrors):
        res = flows.Result(pool='p1', term=2, old='cn_a', new='cn_b', fault_mono=5.0,
                           timing={'steps': {}}, total_s=1.0)

        def handover(w, pool):
            self.w.log('cn_b', 'bs_load')
            self.agent.timeline[:] = events
            return res
        self.lab.fns[(FO, 'handover')] = handover
        self.lab.fns[(FO, 'mirror_statuses')] = mirrors_report(clean, **mirrors)
        return extended.handover(self.w, self.p)

    def test_a_handover_whose_mirrors_are_no_evidence(self):
        """A handover's mirrors as the row's problems: a mirror of the new primary that reports
        an unclean start, or another lease or leg deadline than the pool's, or none."""
        events = promotion_events(self.p, 'handover', 5.0)
        out = self.handover_problems(events, clean=False)
        self.assertEqual(len(out['problems']), 2, out['problems'])
        self.assertIn("clean_start False, want True (a handover's starts are clean)",
                      out['problems'][0])
        out = self.handover_problems(events, lease_ms=10000, deadline_ms=3000)
        self.assertEqual(len(out['problems']), 4, out['problems'])
        self.assertIn("lease.lease_ms 10000, want the pool's %d" % self.p.lease_ms,
                      out['problems'][0])
        self.assertIn("deadline_ms 3000, want the pool's %d" % self.p.deadline_ms,
                      out['problems'][1])
        out = self.handover_problems(events, missing=True)
        self.assertEqual(len(out['problems']), 1, out['problems'])
        self.assertIn(': not on the new primary', out['problems'][0])
        self.assertIn(None, list(out['mirrors'].values()))

    def test_a_handover_that_waited(self):
        """A handover's skipped wait as the row's problem: a handover whose new primary waited
        one lease (its mirrors did not all start clean), or opened before the last fence
        confirmation."""
        out = self.handover_problems(promotion_events(self.p, 'takeover', 5.0))
        self.assertEqual(out['lease'], 'waited')
        self.assertEqual(out['problems'], ['handover: the lease wait was not skipped '
                                           '(lease_waited): a mirror of the new primary did not '
                                           'start clean, or a leg was not fenced'])
        out = self.handover_problems(promotion_events(self.p, 'handover', 5.0,
                                                      lease_skipped=None))
        self.assertEqual((out['lease'], len(out['problems'])), (None, 1))
        self.assertIn('(no lease_skipped)', out['problems'][0])
        # the listener optimized before the confirmation time the pass recorded
        early = promotion_events(self.p, 'handover', 5.0, fence_confirmed=5.5,
                                 lease_skipped=5.52, ana_optimized=5.55)
        out = self.handover_problems(early)
        self.assertEqual(out['problems'], ['handover: the listener went optimized 0.050 s '
                                           'before the last fence confirmation, want at least '
                                           '0.000 s after it'])
        out = self.handover_problems(promotion_events(self.p, 'handover', 5.0,
                                                      fence_confirmed=None))
        self.assertEqual(out['problems'], ['handover: the lease wait was skipped before any '
                                           'fence pass',
                                           'handover: no fence confirmation before the '
                                           'listener went optimized'])
        out = self.handover_problems([])
        self.assertEqual(out['problems'], ['handover: the new primary never set its listener '
                                           'optimized (no ana_optimized)'])

    def test_a_handover_skipped_in_a_pass_with_a_leg_unfenced(self):
        """A skip is judged by its own pass (the lab's failover.decision_pass: the last
        fence_confirmed before the lease_skipped), which must have confirmed every leg (decision
        row 139): an earlier complete pass of the term does not count."""
        ev = promotion_events(self.p, 'handover', 5.0)
        sp = names.hex16(self.p.id)
        two = ev[:2] + [{'sp': sp, 'event': 'fence_confirmed', 'mono': 5.8, 'last': 5.75,
                         'all': False, 'legs': 1}] + ev[2:]
        out = self.handover_problems(two)
        self.assertEqual(out['lease'], 'skipped')
        self.assertEqual(out['problems'], ['handover: the lease wait was skipped after a fence '
                                           'pass that did not confirm every leg'])
        # the converse: the earlier pass left a leg unfenced, the skip's own pass did not
        swapped = [dict(e, all=not e['all']) if e['event'] == 'fence_confirmed' else e
                   for e in two]
        self.assertEqual(self.handover_problems(swapped)['problems'], [])

    def test_the_fence_round_before_the_term(self):
        """The scripted worker's fence round confirms the term on the DNs before the new
        primary takes it (failover.fence_timeline's events come before its term event): they
        are the pass the lease step is judged by, a handover's skip and a takeover's wait alike;
        a confirmation of another term before it is not."""
        for kind in ('handover', 'takeover'):
            ev = [dict(e, mono=4.9, last=4.9, term=2) if e['event'] == 'fence_confirmed' else e
                  for e in promotion_events(self.p, kind, 5.0)]
            if kind == 'takeover':
                end = 4.9 + self.p.lease_ms / 1000.0 + 3.0
                ev = [dict(e, mono=end + (0.01 if e['event'] == 'ana_optimized' else 0.0))
                      if e['event'] in ('lease_waited', 'ana_optimized') else e for e in ev]
            self.assertLess(min(e['mono'] for e in ev if e['event'] == 'fence_confirmed'),
                            min(e['mono'] for e in ev if e['event'] == 'term'))
            self.assertEqual(extended.lease_problems(kind, ev, 2, self.p.lease_ms, 3.0), [],
                             kind)
            other = [dict(e, term=1) if e['event'] == 'fence_confirmed' else e for e in ev]
            probs = extended.lease_problems(kind, other, 2, self.p.lease_ms, 3.0)
            self.assertIn('%s: no fence confirmation before the listener went optimized' % kind,
                          probs)

    def takeover_flow(self, loads=1, made=(), events=None, log_lines=None, clean=False,
                      **mirrors):
        """The lab's takeover stand-ins: the new primary (cn_b) logs `loads` dirty loads, each
        by the batched scan (dirty_load; log_lines: these lines instead), its agent writes the
        methods made after the takeover's mark, its timeline is a takeover's
        (promotion_events, events: its changes), and its mirrors report unclean starts with
        the pool's timers (mirrors_report: clean and mirrors its changes)."""
        marks = {}
        to = flows.Result(pool='p1', term=2, old='cn_a', new='cn_b', fault_mono=5.0,
                          timing={'steps': {}, 'total_s': 15.0}, total_s=15.0, inspect_s=0.0,
                          lease_wait_s=13.0, rows=[], rpcs={}, marks=marks, fence=None)
        log = self.w.rpc_log('cn_b')
        log.add('bdev_lvol_create_lvstore')       # the store made at the start: before the mark

        def takeover(w, pool):
            marks.update({'cn_a': 0, 'cn_b': log.mark()})
            log.add('dnv_mirror_start', name='m')
            log.add('bdev_lvol_load_lvstore')
            for m in made:
                log.add(m)
            self.w.log('cn_b', *(log_lines if log_lines is not None else
                                 [x for i in range(loads) for x in dirty_load(tag=str(i))]))
            self.agent.timeline[:] = promotion_events(w.record.pool(pool), 'takeover', 5.0,
                                                      **(events or {}))
            return to
        self.lab.fns[(FO, 'takeover')] = takeover
        self.lab.fns[(FO, 'mirror_statuses')] = mirrors_report(clean, **mirrors)
        self.lab.fns[(FO, 'legs_back')] = lambda w, pool, timeout: {'out_legs': 0,
                                                                          'filling': 1}
        self.lab.fns[(FO, 'wait_resync')] = lambda w, pool, timeout: 0.7
        self.lab.fns[(FO, 'come_back')] = lambda w, name: []

    def test_a_takeover(self):
        """flows_m5's takeover (a): the takeover, the new primary's mirrors read, the out legs
        re-added, the resync waited for, the case's checks (one dirty load by the batched
        scan, nothing made again, every mirror started unclean with the pool's timers), the
        killed CN back as a standby."""
        self.takeover_flow()
        out = extended.takeover(self.w, self.p)
        self.assertEqual(self.lab.names(), ['takeover', 'mirror_statuses', 'legs_back',
                                            'wait_resync', 'come_back'])
        self.assertEqual([c[1] for c in self.lab.calls],
                         [(self.w, self.p), (self.w, self.p, 'cn_b')] + [(self.w, self.p)] * 2
                         + [(self.w, 'cn_a')])
        self.assertEqual([c[2] for c in self.lab.calls[2:4]],
                         [{'timeout': extended.RESYNC_WAIT_S}] * 2)
        self.assertEqual((out['kind'], out['new'], out['out_legs'], out['filling'],
                          out['resync_wait_s']), ('takeover', 'cn_b', 0, 1, 0.7))
        self.assertEqual((out['recovery_lines'], out['made_again'], out['lease'],
                          out['problems']), (1, [], 'waited', []))
        self.assertEqual(out['loads'], [{'recovery_qd': 16, 'starts': 1, 'md_len': 2044,
                                         'scan_qd': 8, 'done': 1, 'roots': 2}])
        self.assertEqual(sorted(x['clean_start'] for x in out['mirrors'].values()),
                         [False, False])

    def test_a_takeover_whose_load_was_not_batched(self):
        """The batched scan as the row's problems: the takeover's dirty load by the serial
        scan, one whose batched scan did not complete, one that fell back to the serial
        scan."""
        self.takeover_flow(log_lines=dirty_load(qd=0, start=False, done=False))
        probs = extended.takeover(self.w, self.p)['problems']
        self.assertEqual(len(probs), 2, probs)
        self.assertIn("cn_b's dirty load 1: recovery_qd=0, want 16", probs[0])
        self.assertIn('the batched scan did not run', probs[1])
        self.lab.calls[:] = []
        self.takeover_flow(log_lines=dirty_load(done=False))
        probs = extended.takeover(self.w, self.p)['problems']
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('0 "%s" lines after its start' % extended.BATCH_DONE, probs[0])
        self.lab.calls[:] = []
        fell = dirty_load(done=False) + ['blobstore.c:5881:bs_recovery_batched_fallback: '
                                         '*WARNING*: Falling back to serial blobstore '
                                         'recovery: failed to record root page']
        self.takeover_flow(log_lines=fell)
        probs = extended.takeover(self.w, self.p)['problems']
        self.assertEqual(len(probs), 2, probs)
        self.assertEqual(probs[1], 'takeover: cn_b fell back to the serial scan: Falling back '
                                   'to serial blobstore recovery: failed to record root page')

    def test_a_takeover_whose_mirrors_started_clean(self):
        """A takeover's mirrors as the row's problems: a mirror of the new primary that reports
        a clean start after a kill -9, or another lease or leg deadline than the pool's."""
        self.takeover_flow(clean=True)
        probs = extended.takeover(self.w, self.p)['problems']
        self.assertEqual(len(probs), 2, probs)
        self.assertIn("clean_start True, want False (a takeover's starts are unclean)",
                      probs[0])
        self.lab.calls[:] = []
        self.takeover_flow(lease_ms=10000)
        probs = extended.takeover(self.w, self.p)['problems']
        self.assertEqual(len(probs), 2, probs)
        self.assertIn("lease.lease_ms 10000, want the pool's %d" % self.p.lease_ms, probs[0])
        self.lab.calls[:] = []
        self.takeover_flow(deadline_ms=3000)
        probs = extended.takeover(self.w, self.p)['problems']
        self.assertEqual(len(probs), 2, probs)
        self.assertIn("deadline_ms 3000, want the pool's %d" % self.p.deadline_ms, probs[0])

    def test_a_takeover_that_skipped_the_wait(self):
        """A takeover's kept wait as the row's problems: a takeover whose new primary skipped
        the lease wait, or opened earlier than the pool's lease and the margin the worker gave
        it after the last fence confirmation."""
        want = self.p.lease_ms / 1000.0 + 3.0
        self.takeover_flow(events={'lease_waited': None, 'lease_skipped': 6.0,
                                   'ana_optimized': 6.01})
        out = extended.takeover(self.w, self.p)
        self.assertEqual(out['lease'], 'skipped')
        self.assertEqual(out['problems'], [
            "takeover: the lease wait was skipped (lease_skipped): a takeover's starts are "
            "unclean", 'takeover: no lease_waited before the listener went optimized',
            'takeover: the listener went optimized 0.410 s after the last fence confirmation, '
            'want at least %.3f s after it (one lease and the margin)' % want])
        self.lab.calls[:] = []
        short = 5.6 + want - 0.5
        self.takeover_flow(events={'lease_waited': short - 0.01, 'ana_optimized': short})
        probs = extended.takeover(self.w, self.p)['problems']
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('want at least %.3f s after it (one lease and the margin)' % want,
                      probs[0])
        # the margin the worker gave the pool's primary counts (the pool's), not the default
        self.lab.calls[:] = []
        self.p.margin_ms = 2000
        self.takeover_flow(events={'lease_waited': short - 0.01, 'ana_optimized': short})
        self.assertEqual(extended.takeover(self.w, self.p)['problems'], [])

    def test_a_takeover_that_fails_the_cases_checks(self):
        """Two dirty loads, a store and a mirror made again after the takeover's mark: the
        row's problems (the flow still brings the killed CN back)."""
        self.takeover_flow(loads=2, made=('bdev_lvol_create_lvstore', 'dnv_mirror_create'))
        out = extended.takeover(self.w, self.p)
        self.assertEqual(self.lab.names()[-1], 'come_back')
        self.assertEqual(out['made_again'], ['bdev_lvol_create_lvstore', 'dnv_mirror_create'])
        self.assertEqual(len(out['problems']), 2, out['problems'])
        self.assertIn('logged "%s" 2 times, want once (one dirty load)' % extended.RECOVERY_LINE,
                      out['problems'][0])
        self.assertIn("cn_b made again: ['bdev_lvol_create_lvstore', 'dnv_mirror_create']",
                      out['problems'][1])
        # no dirty load at all
        self.lab.calls[:] = []
        self.takeover_flow(loads=0)
        self.assertIn('0 times, want once', extended.takeover(self.w, self.p)['problems'][0])

    def test_a_takeover_over_four_slices(self):
        """Over four slices the check wants one dirty load per slice store, as flows_m5's
        takeover (a) does with slices (n == nsl): four lines pass, one is a problem."""
        os.makedirs(os.path.join(self.tmp.name, 's4'))
        r4 = make_record(os.path.join(self.tmp.name, 's4'), slices=4)
        self.w = World(r4, self.mirrors)
        p4 = r4.pool('p1')
        self.assertEqual(len(p4.slices), 4)
        self.takeover_flow(loads=4)
        out = extended.takeover(self.w, p4)
        self.assertEqual((out['recovery_lines'], out['problems']), (4, []))
        self.lab.calls[:] = []
        self.takeover_flow(loads=1)
        probs = extended.takeover(self.w, p4)['problems']
        self.assertEqual(len(probs), 1, probs)
        self.assertIn('logged "%s" 1 times, want 4 times (one dirty load per slice)'
                      % extended.RECOVERY_LINE, probs[0])

    def test_the_cases_checks_are_the_labs(self):
        """The line and the methods the checks look for are flows_m5's (inspect.RECOVERY_TEXT;
        takeover (a)'s made-again methods; one dirty load per slice)."""
        from dnvlab import inspect as lin
        self.assertEqual(extended.RECOVERY_LINE, lin.RECOVERY_TEXT)
        self.assertEqual(D.RECOVERY_LINE, lin.RECOVERY_TEXT)
        src = read(os.path.join('..', 'lab', 'dnvlab', 'flows_m5.py'))
        body = src[src.index('def _takeover_a'):src.index('def _takeover_b')]
        self.assertIn('if m in %r' % (extended.MADE_AGAIN,), body)
        self.assertIn('lin.RECOVERY_TEXT)', body)
        self.assertIn('nsl = len(p.slices)', body)
        self.assertIn('n == nsl', body)

    def test_a_resync(self):
        """The takeover (kill -9 of cn_a, the standby cn_b starts the mirrors unclean) as
        takeover() runs it (the re-adds, the resync waited for, the checks, the killed CN
        back); the resync from cn_b's first dnv_mirror_start to its last mirror in sync at the
        new term, by a watch on cn_b (inside the takeover's lease wait, where the flow cannot
        look), not to the flow's return."""
        r, p, w = self.r, self.p, self.w
        new = 'cn_b'
        sp = names.hex16(p.id)
        ms = [flows.mirror_name(w, p, g, new) for _s, g in r.groups(p)]
        self.assertEqual(extended.first_standby(w, p), new)
        t = {}
        log = w.rpc_log(new)
        to = flows.Result(pool='p1', term=2, old='cn_a', new=new, timing={'steps': {}},
                          total_s=0.9, lease_wait_s=0.5, marks={}, rows=[], rpcs={})

        def takeover(w_, pool):
            t['kill'] = time.monotonic()
            to.marks.update({'cn_a': 0, new: log.mark()})
            time.sleep(0.05)            # the standby holds no mirror until its converge
            for m in ms:
                t[m] = log.add('dnv_mirror_start', name=m, legs=['a', 'b'], term=2)
                self.mirrors.set(m, status(2, [('a', 'healthy', None), ('b', 'healthy', None)],
                                           resync=True))
            log.add('bdev_lvol_load_lvstore')
            w_.log(new, *dirty_load())
            time.sleep(0.05)
            self.mirrors.set(ms[0], status(2, [('a', 'healthy', None), ('b', 'healthy', None)],
                                           counters={'compared_regions': 4}))
            time.sleep(0.08)
            # stamped before the last mirror reads in sync: the watch's sample of it comes after
            t['set'] = time.monotonic()
            self.mirrors.set(ms[1], status(2, [('a', 'healthy', None), ('b', 'healthy', None)],
                                           counters={'compared_regions': 10,
                                                     'copied_regions': 2,
                                                     'equalized_regions': 1}))
            t['done'] = time.monotonic()
            time.sleep(0.5)             # the rest of the promotion (the lease wait): not the resync
            self.agent.timeline.extend(promotion_events(p, 'takeover', t['kill']))
            self.agent.timeline.append({'sp': sp, 'event': 'leg_readd', 'mono': time.monotonic()})
            to['fault_mono'] = t['kill']
            return to
        self.lab.fns[(FO, 'takeover')] = takeover
        self.lab.fns[(FO, 'legs_back')] = lambda w_, pool, timeout: {'out_legs': 0,
                                                                           'filling': 0}
        self.lab.fns[(FO, 'wait_resync')] = lambda w_, pool, timeout: 0.0
        self.lab.fns[(FO, 'come_back')] = lambda w_, name: []
        self.lab.fns[(FO, 'mirror_statuses')] = mirrors_report(False)
        res = extended.resync(w, p, poll_s=POLL)
        self.assertEqual(self.lab.names(), ['takeover', 'mirror_statuses', 'legs_back',
                                            'wait_resync', 'come_back'])
        self.assertEqual(self.lab.calls[-1][1], (w, 'cn_a'))
        self.assertEqual(w.clients, [(new, False, extended.WATCH_RPC_S)])
        first_start = min(t[m]['mono'] for m in ms)
        self.assertTrue(0.12 <= res['seconds'] <= 0.6, res)
        self.assertLess(res['seconds'], res['from_kill_s'])
        # the end is the watch's first in-sync sample of the last mirror (at most a poll late),
        # not the flow's return after the lease wait; compared unrounded (a sample's time stamp
        # is taken after its read, so it is never before the set, but it can be before
        # t["done"]; "seconds" is rounded to 1 ms)
        end = max(x['done'] for x in res['mirrors'].values())
        self.assertGreaterEqual(end, t['set'])
        self.assertLessEqual(end, t['done'] + 0.1)
        self.assertAlmostEqual(res['seconds'], end - first_start, delta=0.0005)
        self.assertLessEqual(res['seconds'] + first_start, t['done'] + 0.1)
        self.assertEqual((res['compared_regions'], res['copied_regions'],
                          res['equalized_regions']), (14, 2, 1))
        self.assertEqual((res['old'], res['new'], res['term'], res['takeover_s'],
                          res['readds']), ('cn_a', new, 2, 0.9, 1))
        self.assertEqual(sorted(res['mirrors']), sorted(ms))
        self.assertEqual((res['problems'], res['takeover']['recovery_lines']), ([], 1))
        self.assertTrue(self.mirrors.closed)

    def test_a_resync_whose_takeover_fails_its_checks(self):
        """The takeover's checks are the resync row's problems too (a store made again)."""
        p, w = self.p, self.w
        ms = [flows.mirror_name(w, p, g, 'cn_b') for _s, g in self.r.groups(p)]
        log = w.rpc_log('cn_b')
        to = flows.Result(pool='p1', term=2, old='cn_a', new='cn_b', timing={'steps': {}},
                          total_s=0.2, lease_wait_s=0.1, marks={}, fault_mono=0.0)

        def takeover(w_, pool):
            to.marks['cn_b'] = log.mark()
            for m in ms:
                log.add('dnv_mirror_start', name=m)
                self.mirrors.set(m, status(2, [('a', 'healthy', None), ('b', 'healthy', None)]))
            log.add('bdev_lvol_create_lvstore')
            w_.log('cn_b', *dirty_load())
            to['fault_mono'] = time.monotonic() - 0.01
            self.agent.timeline.extend(promotion_events(p, 'takeover', to['fault_mono']))
            return to
        self.lab.fns[(FO, 'takeover')] = takeover
        self.lab.fns[(FO, 'legs_back')] = lambda w_, pool, timeout: {}
        self.lab.fns[(FO, 'wait_resync')] = lambda w_, pool, timeout: 0.0
        self.lab.fns[(FO, 'come_back')] = lambda w_, name: []
        self.lab.fns[(FO, 'mirror_statuses')] = mirrors_report(False)
        res = extended.resync(w, p, poll_s=POLL)
        self.assertEqual(len(res['problems']), 1, res['problems'])
        self.assertIn("made again: ['bdev_lvol_create_lvstore']", res['problems'][0])

    def test_a_resync_needs_a_standby(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        r = model.Record(os.path.join(tmp.name, 'etcd.json'), creation_epoch=1765000000)
        for i, n in enumerate(('dn1', 'dn2')):
            r.add_dn(n, 4421 + i, '127.0.0.1', os.path.join(tmp.name, n + '.img'), 4 << 30)
        r.add_cn('cn_a', 4420, '127.0.0.1')
        r.create_pool('p1', ['cn_a'], dns=['dn1', 'dn2'], legs=2, data_size=256 * MiB)
        w = World(r, self.mirrors)
        self.assertIsNone(extended.first_standby(w, r.pool('p1')))
        with self.assertRaises(RuntimeError) as cm:
            extended.resync(w, r.pool('p1'), poll_s=POLL)
        self.assertIn('no standby cntlr', str(cm.exception))
        self.assertEqual(self.lab.calls, [])


class LegFlows(Base):

    def checks(self, fill=None, legs=(), model=(), rounds=None):
        """Stand-ins of the lab's checks after a leg operation (extended.op_problems):
        fill_check raises TestFail(fill) when fill is given; flows.model_problems is patched
        (the caller's with-block) to answer model."""
        from common import TestFail

        def fill_check(fr, hole=True):
            if fill:
                raise TestFail(fill)
            return fr
        self.lab.fns[(LF, 'fill_check')] = fill_check
        def converge(w, what='converge'):
            if rounds:
                raise TestFail('%s: %s' % (what, rounds))
            return {}
        self.lab.fns[(LF, 'converge')] = converge
        self.lab.fns[(LF, 'leg_model_problems')] = lambda w, pool: list(legs)
        return mock.patch.object(flows, 'model_problems', lambda w, pool: list(model))

    def test_a_leg_failed_and_readded(self):
        lg = self.group0().legs[-1]
        self.lab.fns[(LF, 'fail_leg')] = lambda w, pool, leg, how, hold=False: {
            'how': how, 'out_s': 0.2, 'reason': 'failed_by_rpc', 'missed': 0,
            'leg': names.hex16(leg.id), 't_fault': 1.0}
        fr = {'mirror': 'm', 'mode': 'catchup', 'copied': 3, 'compared': 0, 'seconds': 1.5,
              'answers': 0, 'states': {}, 'kind': 'data'}
        self.lab.fns[(LF, 'readd')] = lambda w, pool, legs, timeout: [fr]
        f = extended.degrade(self.w, self.p, lg)
        with self.checks():
            back = extended.undegrade(self.w, self.p, lg)
        self.assertEqual(self.lab.calls[0], ('fail_leg', (self.w, self.p, lg, 'rpc'),
                                             {'hold': True}))
        self.assertEqual(self.lab.calls[1], ('readd', (self.w, self.p, [lg]),
                                             {'timeout': extended.RESYNC_WAIT_S}))
        # the lab's checks of the re-add's fill, as the leg-operation cases' op_check makes,
        # the model's after a converge round (the agents' sweep of what the operation left)
        self.assertEqual(self.lab.calls[2:], [
            ('fill_check', (fr,), {'hole': False}),
            ('converge', (self.w,), {'what': 'the converge round before the checks'}),
            ('leg_model_problems', (self.w, self.p), {})])
        self.assertEqual(f['how'], 'rpc')
        self.assertNotIn('t_fault', f)
        self.assertEqual(back, {'fills': [{'mirror': 'm', 'mode': 'catchup', 'copied': 3,
                                           'compared': 0, 'seconds': 1.5, 'answers': 0}],
                                'problems': []})

    def test_a_fill_the_labs_checks_reject(self):
        """A fill the lab's oracle rejects, a record whose legs do not follow the mirror, a node
        whose status disagrees with the record: each a problem of the operation, named, rather
        than a row recorded on it."""
        lg = self.group0().legs[-1]
        self.lab.fns[(LF, 'readd')] = lambda w, pool, legs, timeout: [{'mode': 'catchup'}]
        with self.checks('fill of [x] on m: catch-up copied 1 regions, it missed 3',
                         ['group g: member slots [0], healthy slots [0, 1]'],
                         ['dn2: side s not thick'], 'cn_a: ctrlr c error detach'):
            back = extended.undegrade(self.w, self.p, lg)
        what = 're-add of leg %s' % names.hex16(lg.id)
        self.assertEqual(back['problems'], [
            '%s: fill of [x] on m: catch-up copied 1 regions, it missed 3' % what,
            '%s: the converge round before the checks: cn_a: ctrlr c error detach' % what,
            '%s: group g: member slots [0], healthy slots [0, 1]' % what,
            '%s: dn2: side s not thick' % what])

    def test_a_replace(self):
        """The copy: from the agent's dnv_mirror_replace_leg (its RPC record) to the new leg
        healthy as the watch saw it, not from the flow's start (the new side and its prefill
        come first: 0.3 s here) nor to its end (the rounds after the copy); the load at the
        lab's first poll of the fill, once."""
        r, p, w = self.r, self.p, self.w
        g = self.group0()
        old, keep = g.legs[-1], g.legs[0]
        pc = 'cn_a'
        mname = flows.mirror_name(w, p, g, pc)
        kb, ob = flows.leg_bdev_of(w, p, keep, pc), flows.leg_bdev_of(w, p, old, pc)
        self.mirrors.set(mname, status(1, [(kb, 'healthy', None), (ob, 'healthy', None)]))
        loads = []
        rec = {}

        def replace_leg(w_, pool, leg, dn, rate=None, during=None, timeout=None):
            new = r.add_leg(pool, g.id, dn, replaces=leg)
            nb = flows.leg_bdev_of(w_, pool, new, pc)
            time.sleep(0.3)             # the new side and its prefill: not the copy's
            rec['rpc'] = w_.rpc_log(pc).add('dnv_mirror_replace_leg', name=mname, old=ob, new=nb,
                                            deadline_s=0)
            self.mirrors.set(mname, status(1, [(kb, 'healthy', None), (ob, 'healthy', None),
                                               (nb, 'filling', 'copy')]))
            during({})
            during({})
            time.sleep(0.15)
            self.mirrors.set(mname, status(1, [(kb, 'healthy', None), (nb, 'healthy', None)],
                                           counters={'copied_regions': 12}))
            rec['done'] = time.monotonic()
            time.sleep(0.05)            # the rounds after the copy: not the copy's
            return new, {'mirror': mname, 'mode': 'copy', 'copied': 12, 'compared': 0,
                         'seconds': 0.3, 'new': [names.hex16(new.id)]}
        self.lab.fns[(LF, 'replace_leg')] = replace_leg
        with self.checks(model=['cn_a: mirror m: 3 legs']):
            res = extended.replace(w, p, old, 'dn3', rate=64,
                                   on_copy=lambda: loads.append(time.monotonic()) or 'the load',
                                   poll_s=POLL)
        name, args, kw = self.lab.calls[0]
        # the lab's checks of the fill, the record's legs and every node's status
        self.assertEqual([c[0] for c in self.lab.calls[1:]], ['fill_check', 'converge',
                                                              'leg_model_problems'])
        self.assertEqual(self.lab.calls[1][2], {'hole': False})
        self.assertEqual(self.lab.calls[1][1][0]['copied'], 12)
        self.assertEqual(res['problems'], ['replace of leg %s by %s on dn3: cn_a: mirror m: 3 '
                                           'legs' % (names.hex16(old.id), res['new_leg'])])
        self.assertEqual((name, args, sorted(kw)), ('replace_leg', (w, p, old, 'dn3'),
                                                    ['during', 'rate', 'timeout']))
        self.assertEqual((kw['rate'], kw['timeout']), (64, extended.REPLACE_WAIT_S))
        self.assertEqual(len(loads), 1)
        self.assertGreaterEqual(loads[0], rec['rpc']['mono'])
        self.assertTrue(0 <= res['load_after_s'] < 0.1, res)
        # from the RPC record to the watch's first healthy sample (at most a poll late)
        copy = rec['done'] - rec['rpc']['mono']
        self.assertAlmostEqual(res['seconds'], res['end_mono'] - rec['rpc']['mono'], delta=0.002)
        self.assertGreaterEqual(res['end_mono'], rec['done'])
        self.assertTrue(copy - 0.002 <= res['seconds'] < copy + 0.1, (copy, res))
        self.assertGreater(res['op_s'], 0.3 + copy)
        self.assertLess(res['seconds'], res['op_s'])
        self.assertEqual((res['regions'], res['mib'], res['mode'], res['to'], res['load']),
                         (12, round(12 * p.region_size / MiB, 1), 'copy', 'dn3', 'the load'))
        self.assertEqual(res['rate_cap_mib_s'], 64)
        self.assertTrue(self.mirrors.closed)
        self.assertEqual(w.clients, [(pc, False, extended.WATCH_RPC_S)])

    def test_a_replace_without_its_rpc_record(self):
        g = self.group0()
        old = g.legs[-1]

        def replace_leg(w_, pool, leg, dn, rate=None, during=None, timeout=None):
            new = self.r.add_leg(pool, g.id, dn, replaces=leg)
            nb = flows.leg_bdev_of(w_, pool, new, 'cn_a')
            self.mirrors.set(flows.mirror_name(w_, pool, g, 'cn_a'),
                             status(1, [(nb, 'healthy', None)]))
            return new, {'copied': 0}
        self.lab.fns[(LF, 'replace_leg')] = replace_leg
        with self.assertRaises(RuntimeError) as cm:
            extended.replace(self.w, self.p, old, 'dn3', poll_s=POLL)
        self.assertIn('no dnv_mirror_replace_leg', str(cm.exception))

    def test_a_replace_started_again(self):
        """A fill the agent started again (legflows.last_start): the regions are those of the
        last start, which the seconds are timed from; the summary carries the restart. A fill
        started once has no such keys."""
        r, p, w = self.r, self.p, self.w
        g = self.group0()
        old, keep = g.legs[-1], g.legs[0]
        pc = 'cn_a'
        mname = flows.mirror_name(w, p, g, pc)
        kb, ob = flows.leg_bdev_of(w, p, keep, pc), flows.leg_bdev_of(w, p, old, pc)
        self.mirrors.set(mname, status(1, [(kb, 'healthy', None), (ob, 'healthy', None)]))

        def replace_leg(w_, pool, leg, dn, rate=None, during=None, timeout=None):
            new = r.add_leg(pool, g.id, dn, replaces=leg)
            nb = flows.leg_bdev_of(w_, pool, new, pc)
            w_.rpc_log(pc).add('dnv_mirror_replace_leg', name=mname, old=ob, new=nb,
                               deadline_s=0)
            self.mirrors.set(mname, status(1, [(kb, 'healthy', None), (nb, 'healthy', None)],
                                           counters={'copied_regions': 17}))
            return new, {'mirror': mname, 'mode': 'copy', 'copied': 17, 'compared': 0,
                         'seconds': 0.3, 'new': [names.hex16(new.id)], 'restarts': 1,
                         'last': {'copied': 12, 'compared': 0, 'equalized': 0},
                         'restart_fault': None, 'starts': ['not summed up']}
        self.lab.fns[(LF, 'replace_leg')] = replace_leg
        with self.checks(model=[]):
            res = extended.replace(w, p, old, 'dn3', poll_s=POLL)
        self.assertEqual((res['regions'], res['mib']), (12, round(12 * p.region_size / MiB, 1)))
        self.assertEqual((res['fill']['copied'], res['fill']['restarts'], res['fill']['last'],
                          res['fill']['restart_fault']),
                         (17, 1, {'copied': 12, 'compared': 0, 'equalized': 0}, None))
        self.assertNotIn('starts', res['fill'])
        self.assertEqual(extended.fill_summary({'copied': 3, 'mode': 'catchup'}),
                         {'copied': 3, 'mode': 'catchup'})


class SnapshotFlows(Base):

    def test_a_snapshot(self):
        """create_snapshot of the origin, the take's own figures from the agent's events of
        that snapshot volume after the call's start."""
        self.agent.timeline += [{'event': 'term', 'mono': 1.0}, {'event': 'x', 'mono': 2.0}]
        td = names.hex16(0x1234)
        made = {'event': 'snapshot_made', 'v': td, 'mono': 3.0, 'gates': ['g'],
                'drain_ms': 1.5, 'window_ms': 30.0, 'pause_ms': 41.0, 'snapshot_ms': {'s': 9.0},
                'clone_ms': {'s': 2.0}, 'term': 1}

        def create_snapshot(w, pool, origin, name):
            self.agent.timeline.append({'event': 'snapshot_suspended', 'v': td, 'mono': 2.5})
            self.agent.timeline.append(made)
            return types.SimpleNamespace(id=0x1234, name=name)
        self.lab.fns[(M7, 'create_snapshot')] = create_snapshot
        self.lab.fns[(M7, 'take_events')] = lambda w, cn_name, td_, since: [
            e for e in self.agent.timeline[since:] if e.get('v') == td_]
        mark = self.w.agent_mark('cn_a')
        self.agent.timeline[:] = []             # the agent's log from the mark on
        out = extended.snapshot(self.w, 'p1', 'v0', 'perfsnap1')
        self.assertEqual(self.lab.calls[0], ('create_snapshot',
                                             (self.w, 'p1', 'v0', 'perfsnap1'), {}))
        self.assertEqual(self.lab.calls[1], ('take_events', (self.w, 'cn_a', td, mark), {}))
        self.assertEqual(out['take'], {k: made[k] for k in extended.TAKE_KEYS})
        self.assertEqual(out['events'], ['snapshot_suspended', 'snapshot_made'])
        self.assertEqual((out['td'], out['primary']), (td, 'cn_a'))


class SliceFlows(Base):

    def test_a_pool_of_four_slices(self):
        """create_pool_slices: flows.create_pool with slices and the kit's keywords, as
        given."""
        self.lab.fns[(FL, 'create_pool')] = lambda w, name, **kw: 'made'
        kw = {'legs': 2, 'data_mib': 512, 'dns': ['dn1', 'dn2'], 'cluster_size': MiB,
              'md_inline': False}
        self.assertEqual(extended.create_pool_slices(self.w, 'p1', 4, **kw), 'made')
        self.assertEqual(self.lab.calls, [('create_pool', (self.w, 'p1'),
                                           dict(kw, slices=4))])

    def test_the_fill_of_every_slice_store(self):
        """slice_usage: flows.store_states of the pool, used = total - free per slice store,
        summed."""
        sts = [flows.Result(free=f, total=t) for f, t in ((10, 512), (12, 512), (500, 512),
                                                          (512, 512))]
        self.lab.fns[(FL, 'store_states')] = lambda w, pool: sts
        out = extended.slice_usage(self.w, 'p1')
        self.assertEqual(self.lab.calls, [('store_states', (self.w, 'p1'), {})])
        self.assertEqual(out['slices'], [{'used': 502, 'total': 512}, {'used': 500, 'total': 512},
                                         {'used': 12, 'total': 512}, {'used': 0, 'total': 512}])
        self.assertEqual((out['used'], out['total']), (1014, 2048))

    def test_the_volume_bdev(self):
        self.lab.fns[(FL, 'volume_bdev')] = lambda w, pool, v: 'the stripe'
        self.assertEqual(extended.volume_bdev(self.w, self.p, 'v0'), 'the stripe')
        self.assertEqual(self.lab.calls, [('volume_bdev', (self.w, self.p, 'v0'), {})])

    def test_the_stripe_unit_rule(self):
        """The first writes meet a fresh slice cluster only with a unit of whole clusters; the
        kit's cases of several slices hold it with the lab's own unit (dnv's FitStripe)."""
        from dnvlab import sizes as lsz
        self.assertIsNone(extended.stripe_problem(MiB, MiB))
        self.assertIsNone(extended.stripe_problem(2 * MiB, MiB))
        why = extended.stripe_problem(MiB, 4 * MiB)
        self.assertIn('stripe unit is %d bytes and its cluster %d' % (MiB, 4 * MiB), why)
        self.assertIn('working choice 45', why)
        self.assertIsNotNone(extended.stripe_problem(512 * 1024, MiB))
        several = [c for c in matrix.CASES if c.stack == 'dnv' and c.cfg['slices'] > 1]
        self.assertEqual([c.name for c in several], ['dnv_slices4'])
        for c in several:
            self.assertIsNone(extended.stripe_problem(lsz.fit_stripe(c.cfg['slices']),
                                                      c.cfg['cluster']), c.name)
        # brute force over the stripe's own map: with the unit the cluster, every first write
        # of a region lands in a slice cluster of its own; with a smaller unit, not
        from dnvlab import stripes
        for unit, cluster, fresh in ((MiB, MiB, True), (MiB, 4 * MiB, False)):
            seen = set()
            for k in range(64):
                i, m = stripes.member_of(k * cluster, 4, unit)
                seen.add((i, m // cluster))
            self.assertEqual(len(seen) == 64, fresh, (unit, cluster))
            self.assertEqual(extended.stripe_problem(unit, cluster) is None, fresh)


# -- the dnv stack and the runner ----------------------------------------------------------------

class HazardFlows(Base):
    """The hazard case's compositions (decision row 142): the lease a part's pool wants, and a
    part, each the lab's hazard step called as CAPS says."""

    def test_the_lease_of_a_parts_pool(self):
        self.lab.fns[('dnvlab.hazard', 'part_lease_ms')] = lambda part: {'1': 15000}.get(part)
        self.assertEqual(extended.stale_read_lease('1'), 15000)
        self.assertIsNone(extended.stale_read_lease('2'))
        self.assertEqual(self.lab.calls, [('part_lease_ms', ('1',), {}),
                                          ('part_lease_ms', ('2',), {})])

    def test_a_part(self):
        """The lab's step, then the kit's check of the new primary's store loads since the
        part's start: as many as the part wants, each by the batched scan."""
        rec = {'part': '1n', 'new': 'cn_b', 'problems': [], 'holds': True}
        self.w.log('cn_b', *dirty_load(qd=0, start=False, done=False))   # before the part
        lines = dirty_load()

        def run_part(w, pool, part, kh, lba, connect_extra=()):
            self.w.log('cn_b', *lines)
            return rec
        self.lab.fns[('dnvlab.hazard', 'run_part')] = run_part
        got = extended.stale_read(self.w, self.p, '1n', 'KH', 131072,
                                  ('--nr-io-queues=1',))
        self.assertIs(got, rec)
        self.assertEqual(self.lab.calls, [('run_part', (self.w, self.p, '1n', 'KH', 131072),
                                           {'connect_extra': ['--nr-io-queues=1']})])
        self.assertEqual((rec['problems'], rec['load_problems'], len(rec['loads']),
                          rec['recovery_lines']), ([], [], 1, 1))
        # a part whose new primary loaded by the serial scan: the kit's problem, apart from
        # the part's own verdict
        rec = {'part': '3', 'new': 'cn_b', 'problems': [], 'holds': True}
        lines = dirty_load(qd=0, start=False, done=False)
        got = extended.stale_read(self.w, self.p, '3', 'KH', 131072)
        self.assertEqual((got['problems'], got['holds'], len(got['load_problems'])),
                         ([], True, 2))
        self.assertTrue(got['load_problems'][0].startswith("part 3: cn_b's dirty load 1: "
                                                           "recovery_qd=0"))
        # a clean load (part 2): nothing to check
        rec = {'part': '2', 'new': 'cn_b', 'problems': [], 'holds': True}
        lines = ['bs_load']
        got = extended.stale_read(self.w, self.p, '2', 'KH', 131072)
        self.assertEqual((got['loads'], got['load_problems'], got['recovery_lines']),
                         ([], [], 0))
        extended._CACHE['hazard'] = ('na', 'n/a: needs F8')
        with self.assertRaises(RuntimeError) as cm:
            extended.stale_read(self.w, self.p, '1', 'KH', 1)
        self.assertIn('hazard: n/a: needs F8', str(cm.exception))


    def part(self, part, lines, new='cn_b', pool=None):
        """extended.stale_read of part over pool (self.p) with the lab's step stood in: the new
        primary logs lines during the part; the record."""
        def run_part(w, pool, part, kh, lba, connect_extra=()):
            if new:
                self.w.log(new, *lines)
            return {'part': part, 'new': new, 'problems': [], 'holds': True}
        self.lab.fns[('dnvlab.hazard', 'run_part')] = run_part
        return extended.stale_read(self.w, pool or self.p, part, 'KH', 131072)

    def test_a_part_counts_its_dirty_loads(self):
        """The kit counts the new primary's dirty loads as well: one per slice store where the
        old primary's store, made by the pool's creation, was never unloaded (parts 1, 1n: a
        takeover of a live, cut-off primary; 3: its mirrors stopped under the open store), none
        after a clean handover (part 2: the release unloads it).
        A part 1 with no dirty load, or a part 2 that loaded dirty, is the row's problem even
        when every load there is ran the batched scan."""
        once = 'logged "%s" 0 times, want once (one dirty load)' % extended.RECOVERY_LINE
        for part in ('1', '1n', '3'):
            got = self.part(part, ['bs_load'])
            self.assertEqual((got['recovery_lines'], got['loads']), (0, []))
            self.assertEqual(got['load_problems'], ['part %s: cn_b %s' % (part, once)])
            self.assertEqual(self.part(part, dirty_load())['load_problems'], [])
        got = self.part('2', dirty_load())
        self.assertEqual((got['recovery_lines'], len(got['loads'])), (1, 1))
        self.assertEqual(got['load_problems'], ['part 2: cn_b logged "%s" 1 times, want none '
                                                '(a clean load)' % extended.RECOVERY_LINE])
        self.assertEqual(self.part('2', ['bs_load'])['load_problems'], [])
        # a count that is right does not excuse a serial scan, nor the other way round
        got = self.part('2', dirty_load(qd=0, start=False, done=False))
        self.assertEqual(len(got['load_problems']), 3)
        self.assertIn('want none (a clean load)', got['load_problems'][0])
        # no log to read: both checks say so
        got = self.part('1', [], new=None)
        self.assertEqual(got['recovery_lines'], None)
        self.assertEqual(len(got['load_problems']), 2)
        self.assertIn('log could not be read', got['load_problems'][0])

    def test_a_part_over_four_slices(self):
        """One dirty load per slice store: over four slices four lines pass, one is a
        problem; part 2 still wants none."""
        os.makedirs(os.path.join(self.tmp.name, 's4'))
        r4 = make_record(os.path.join(self.tmp.name, 's4'), slices=4)
        self.w = World(r4, self.mirrors)
        p4 = r4.pool('p1')
        four = [ln for k in range(4) for ln in dirty_load(tag=str(k + 1))]
        self.assertEqual(self.part('3', four, pool=p4)['load_problems'], [])
        got = self.part('3', dirty_load(), pool=p4)
        self.assertEqual(got['load_problems'], ['part 3: cn_b logged "%s" 1 times, want 4 '
                                                'times (one dirty load per slice)'
                                                % extended.RECOVERY_LINE])
        self.assertEqual(extended.stale_read_dirty('2', 4), 0)
        self.assertEqual(extended.stale_read_dirty('1n', 4), 4)

    def test_the_dirty_loads_cover_every_part(self):
        """STALE_READ_DIRTY names every part of the case (the matrix's and the lab's)."""
        from dnvlab import hazard
        self.assertEqual(sorted(extended.STALE_READ_DIRTY), sorted(matrix.STALE_READ_PARTS))
        self.assertEqual(sorted(extended.STALE_READ_DIRTY), sorted(hazard.PARTS))
        with self.assertRaises(ValueError):
            extended.stale_read_dirty('4', 1)


class Stack(Base):

    def stack(self, layout=None):
        st = D.DnvStack.__new__(D.DnvStack)
        st.w, st.layout, st.primary = self.w, layout or lane_layout(), 'cn_a'
        st.kh, st.exp, st.with_host, st.both_paths, st.queues = None, None, False, False, None
        st.ext, st.takes, st.snaps, st.failed = {}, {}, [], None
        return st

    def test_the_rebuild_takes_the_last_dn_outside_the_group(self):
        """The layout's rebuild target (dn4) first; a layout whose every DN holds a leg of the
        group: n/a."""
        st = self.stack()
        got = []

        def replace(w, pool, leg, dn, rate=None, on_copy=None):
            got.append((w, pool, leg, dn, rate, on_copy))
            return {'seconds': 1.0, 'load': on_copy()}
        with mock.patch.object(extended, 'replace', replace):
            res = st.rebuild(64, lambda: 'load')
        g = self.group0()
        self.assertEqual(got[0][1:5], (self.p, g.legs[-1], 'dn4', 64))
        self.assertEqual(res['during'], 'load')
        # a layout whose every DN holds a leg of the group
        lay = lane_layout()
        for n in ('dn3', 'dn4'):
            del lay['processes'][n]
        res = self.stack(lay).rebuild()
        self.assertTrue(res.startswith('n/a: every DN of the layout (dn1, dn2)'), res)

    def test_degraded_fails_the_last_leg_and_readds_it(self):
        st = self.stack()
        got = []
        g = self.group0()
        with mock.patch.object(extended, 'degrade',
                               lambda w, p, lg: got.append(('degrade', lg)) or {'leg': 'x'}), \
                mock.patch.object(extended, 'undegrade',
                                  lambda w, p, lg: got.append(('undegrade', lg)) or {
                                      'fills': [], 'problems': ['p']}):
            self.assertIsNone(st.degrade())
            self.assertIsNone(st.undegrade())
        self.assertEqual(got, [('degrade', g.legs[-1]), ('undegrade', g.legs[-1])])
        self.assertEqual(st.ext['degraded'], {'fail': {'leg': 'x'}, 'readd': [],
                                              'problems': ['p']})

    def test_replace_leg_moves_the_leg_back(self):
        """Each fill level's replace moves data group 0's last leg to the layout's rebuild
        target (dn4) and then back onto the DN it came from (dn2), so that the baseline's later
        points run on dn1 and dn2, as every variant's do; each of the three levels does the
        same, the timed replace always onto dn4."""
        st = self.stack()
        st.usage = lambda: {'used': 0, 'total': 2048}
        g = self.group0()
        got = []

        def replace(w, pool, leg, dn, rate=None, on_copy=None):
            got.append((self.r.dn(leg.side.dn).name, dn))
            new = self.r.add_leg(pool, g.id, dn, replaces=leg)
            new.role, new.replaces = model.MEMBER, None      # as the agent's report makes it
            self.r.remove_leg(pool, g.id, leg)
            return {'seconds': 1.0, 'to': dn, 'op_s': 3.0, 'mib': 0.0, 'mode': 'copy',
                    'load': None, 'problems': ['%s on %s' % (names.hex16(new.id), dn)]}
        with mock.patch.object(extended, 'replace', replace):
            for _level in (0, 50, 100):
                res = st.replace_leg()
                self.assertEqual(res['to'], 'dn4')
                self.assertEqual(res['back']['to'], 'dn2')
                self.assertEqual(len(res['problems']), 2)
                self.assertEqual(sorted(self.r.dn(x.side.dn).name for x in g.legs),
                                 ['dn1', 'dn2'])
        self.assertEqual(got, [('dn2', 'dn4'), ('dn4', 'dn2')] * 3)
        # a layout whose every DN holds a leg of the group: n/a, nothing moved
        lay = lane_layout()
        for n in ('dn3', 'dn4'):
            del lay['processes'][n]
        self.assertTrue(self.stack(lay).replace_leg().startswith('n/a: every DN'))

    def unclean_load(self, ratio, pages=None, lines=None, data_mib=1024):
        """DnvStack.unclean_load against stand-ins of the lab's steps: the pool made (its store
        listed with pages metadata pages, default the lab's sizes at the ratio), its volume,
        the primary (cn_a) killed and started again (its log then holds lines, default one
        dirty load by the batched scan), promoted (the record's own), the fence round, converged,
        its term served; the pool deleted. (its result, the steps in order, the pages the sizes
        give)"""
        from dnvlab import goagents
        st = self.stack()
        steps = []
        want = lsz.SliceSizes(data_mib * MiB, 4, ratio).md_len
        log = self.w.rpc_log('cn_a')
        self.w.log('cn_a', *dirty_load(qd=0, start=False, done=False))     # an earlier run

        def create_pool(w, name, legs=None, data_mib=None, dns=None):
            steps.append(('create_pool', name, w.args.md_ratio, legs, data_mib, dns))
            self.r.create_pool(name, ['cn_a', 'cn_b'], dns=list(dns), legs=legs,
                               data_size=data_mib * MiB, ratio=w.args.md_ratio)
            p = self.r.pool(name)
            self.mirrors.stores[flows.store_name(w, p)] = {
                'total_md_pages': want if pages is None else pages}

        def restart_cn(w, name):
            steps.append(('restart_cn', name))
            self.w.log(name, *(dirty_load() if lines is None else lines))
            log.add('bdev_lvol_load_lvstore')

        def agent_rpcs(w, name, since=0):
            # the agent's "tgt rpc" records as flows.agent_rpcs gives them
            return [{'msg': 'tgt rpc', 'method': x['method'], 'params': x['params'],
                     'duration_ms': x['ms']} for x in w.rpc_log(name).since(since)]

        with mock.patch.object(flows, 'create_pool', create_pool), \
                mock.patch.object(flows, 'create_volume',
                                  lambda w, p, name, mib: steps.append(('volume', name, mib))), \
                mock.patch.object(flows, 'restart_cn', restart_cn), \
                mock.patch.object(flows, 'converge_cn',
                                  lambda w, name: steps.append(('converge', name)) or []), \
                mock.patch.object(flows, 'sync_cns', lambda w, what=None: None), \
                mock.patch.object(flows, 'sync_dns', lambda w, what=None: None), \
                mock.patch.object(flows, 'delete_pool',
                                  lambda w, p: steps.append(('delete_pool', p.name))), \
                mock.patch.object(flows, 'agent_rpcs', agent_rpcs), \
                mock.patch.object(goagents, 'fence_round',
                                  lambda w, p: steps.append(('fence_round', p.name))), \
                mock.patch.object(goagents, 'wait_term_served',
                                  lambda w, p: steps.append(('served', p.name))):
            res = st.unclean_load(ratio, data_mib)
        return res, steps, want

    def test_an_unclean_load(self):
        """x_unclean's load: the pool made at the case's ratio (the World's set first), the
        store's metadata pages read on the primary before its restart against the lab's sizes
        at that ratio, the restart, then the primary's log since just before it: one recovery
        line, by the batched scan; the pool deleted. Each holds: no problem."""
        res, steps, want = self.unclean_load(100, lines=dirty_load(md_len=6140))
        self.assertEqual([x[0] for x in steps], ['create_pool', 'volume', 'restart_cn',
                                                 'fence_round', 'converge', 'served',
                                                 'delete_pool'])
        # the same cntlr promoted after the restart: term 2
        self.assertEqual(self.r.pool('u100').term, 2)
        self.assertEqual(steps[0], ('create_pool', 'u100', 100, 1, 1024, ['dn1']))
        self.assertEqual(steps[1], ('volume', 'uv', 64))
        self.assertEqual((res['ratio'], res['md_pages'], res['md_pages_want'], want),
                         (100, 6140, 6140, 6140))
        self.assertEqual((res['recovery_lines'], res['loads'], res['problems']), (1, 1, []))
        self.assertEqual(res['batched'], [{'recovery_qd': 16, 'starts': 1, 'md_len': 6140,
                                           'scan_qd': 8, 'done': 1, 'roots': 2}])
        self.assertIsNotNone(res['load_s'])

    def test_an_unclean_load_that_fails_bars_b3_and_b4(self):
        """A store with other pages than the ratio's, a load by the serial scan: the stack's
        problems, which the runner makes the row's."""
        res, _steps, want = self.unclean_load(25, pages=6140, lines=dirty_load(
            qd=0, start=False, done=False))
        self.assertEqual(want, 2044)
        self.assertEqual(res['recovery_lines'], 1)
        self.assertEqual(len(res['problems']), 3, res['problems'])
        self.assertIn("ratio 25: cn_a's dirty load 1: recovery_qd=0", res['problems'][0])
        self.assertIn('the batched scan did not run', res['problems'][1])
        self.assertIn('reports 6140 metadata pages, want 2044 (sizes.SliceSizes at ratio 25)',
                      res['problems'][2])

    def test_degraded_needs_a_second_leg(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        st = self.stack()
        st.w = World(make_record(tmp.name, legs=1), self.mirrors)
        self.assertIn('has 1 leg', st.degrade())

    def store_pages(self, pages):
        """The pool's slice store as the CNs' bdev_lvol_get_lvstores lists it: pages metadata
        pages (None: not listed)."""
        name = flows.store_name(self.w, self.p)
        self.mirrors.stores.pop(name, None)
        if pages is not None:
            self.mirrors.stores[name] = {'name': name, 'total_md_pages': pages}
        return name

    def test_a_failover_then_the_hosts_paths(self):
        st = self.stack()
        st.exp = types.SimpleNamespace(nqn='nqn.x', nsid=1)
        waits = []
        st.kh = types.SimpleNamespace(wait_ana=lambda *a: waits.append(a))
        self.store_pages(2044)
        with mock.patch.object(extended, 'takeover',
                               lambda w, p: {'kind': 'takeover', 'new': 'cn_b',
                                             'problems': ['x']}):
            res = st.failover('takeover')
        self.assertEqual(st.primary, 'cn_b')
        self.assertEqual(waits, [('nqn.x', 1, flows.ana_want(self.w, self.p),
                                  flows.HOST_WAIT_S)])
        self.assertIn('host_paths_s', res)
        self.assertNotIn('paths_connected_again', res)
        self.assertEqual(res['problems'], ['x'])
        self.assertEqual(res['md_pages'], {'ratio': 10, 'want': 2044,
                                           'stores': {flows.store_name(self.w, self.p): 2044}})

    def test_a_failovers_store_has_the_ratios_pages(self):
        """The metadata pages as the failover row's problem: the store the new primary loaded
        reports the metadata pages the lab's sizes give the pool at the World's ratio
        (sizes.SliceSizes: 2,044 at 256 MiB data groups, at every ratio); another count, or no
        store listed, is a problem. The CN read is the new primary."""
        st = self.stack()
        name = self.store_pages(6140)
        seen = []
        real = self.w.client
        self.w.client = lambda n, **kw: seen.append(n) or real(n, **kw)
        with mock.patch.object(extended, 'handover',
                               lambda w, p: {'kind': 'handover', 'new': 'cn_b',
                                             'problems': []}):
            res = st.failover('handover')
            self.assertEqual(seen, ['cn_b'])
            self.assertEqual(res['problems'], [
                'handover: store %s reports 6140 metadata pages, want 2044 '
                '(sizes.SliceSizes at ratio 10)' % name])
            self.store_pages(None)
            res = st.failover('handover')
            self.assertEqual(res['md_pages']['stores'], {name: None})
            self.assertIn('reports None metadata pages, want 2044', res['problems'][0])

    def test_the_pages_a_ratio_gives(self):
        """md_pages' want is sizes.SliceSizes' md_len over the pool's own sizes at the ratio
        given: the figures for the small machine's 1 GiB data groups (2,044 at ratios
        10 and 25, 6,140 at 100) and every ratio's 2,044 at the lab suite's 256 MiB."""
        st = self.stack()
        self.r.create_pool('g1', ['cn_a', 'cn_b'], dns=['dn1'], legs=1, data_size=GiB)
        g1 = self.r.pool('g1')
        for ratio, want in ((10, 2044), (25, 2044), (100, 6140)):
            got = st.md_pages(g1, 'cn_a', ratio)
            self.assertEqual((got['ratio'], got['want']), (ratio, want))
            self.assertEqual(got['stores'], {flows.store_name(self.w, g1): None})
        for ratio in (10, 25, 100):
            self.assertEqual(st.md_pages(self.p, 'cn_a', ratio)['want'], 2044)
        self.assertEqual(lsz.MD_RATIO, 10)

    def test_a_path_the_kernel_dropped_is_connected_again(self):
        """Both paths (x_failover): a CN's controller the kernel deleted ctrl_loss_tmo after
        the CN's kill (the takeover's waits outlasted it) is connected again as at the start,
        once the CN is back, before the wait for the ANA states; a path still there is left
        alone."""
        st = self.stack()
        st.both_paths, st.queues = True, 2
        st.exp = types.SimpleNamespace(nqn='nqn.x', nsid=1, ss='ss1')
        ports = {self.r.cn(n).port: n for n in ('cn_a', 'cn_b')}
        have = {'cn_b': {'name': 'nvme1', 'state': 'live'}}
        got = []

        def ctrl_at(nqn, addr, port):
            self.assertEqual(nqn, 'nqn.x')
            return have.get(ports[port])

        def connect_pool(record, pool, ss=None, cns=None, **kw):
            got.append(('connect_pool', pool, ss, cns, kw))
            return {n: 'nvme9' for n in cns}
        st.kh = types.SimpleNamespace(ctrl_at=ctrl_at, connect_pool=connect_pool,
                                      wait_ana=lambda *a: got.append(('wait_ana',) + a))
        self.store_pages(2044)
        with mock.patch.object(extended, 'takeover',
                               lambda w, p: {'kind': 'takeover', 'new': 'cn_b'}):
            res = st.failover('takeover')
        self.assertEqual(got[0], ('connect_pool', self.p, 'ss1', ['cn_a'],
                                  {'extra': ['--nr-io-queues=2']}))
        self.assertEqual(got[1][0], 'wait_ana')
        self.assertEqual(res['paths_connected_again'], ['cn_a'])
        # a controller being deleted is gone; one still there (reconnecting) is not
        got[:] = []
        have['cn_a'] = {'name': 'nvme0', 'state': 'deleting'}
        with mock.patch.object(extended, 'handover',
                               lambda w, p: {'kind': 'handover', 'new': 'cn_a'}):
            self.assertEqual(st.failover('handover')['paths_connected_again'], ['cn_a'])
        got[:] = []
        have['cn_a'] = {'name': 'nvme0', 'state': 'connecting'}
        with mock.patch.object(extended, 'handover',
                               lambda w, p: {'kind': 'handover', 'new': 'cn_a'}):
            self.assertEqual(st.failover('handover')['paths_connected_again'], [])
        self.assertEqual([g[0] for g in got], ['wait_ana'])

    def test_the_resync_then_the_hosts_paths(self):
        """x_resync: the load, extended.resync (the failover capability's takeover), then as
        after a failover the primary is the new one and the host's paths (every one back) as the
        roles want; without the failover capability the row's n/a."""
        st = self.stack()
        st.both_paths, st.queues = True, 2
        st.exp = types.SimpleNamespace(nqn='nqn.x', nsid=1, ss='ss1')
        got = []
        st.kh = types.SimpleNamespace(ctrl_at=lambda nqn, addr, port: {'state': 'live'},
                                      wait_ana=lambda *a: got.append(('wait_ana',) + a))

        def resync(w, p):
            got.append(('resync', w, p))
            return {'seconds': 1.0, 'new': 'cn_b', 'problems': []}
        with mock.patch.object(extended, 'resync', resync):
            res = st.resync(lambda: got.append(('during',)) or 'the load')
        self.assertEqual([g[0] for g in got], ['during', 'resync', 'wait_ana'])
        self.assertEqual(got[1][1:], (self.w, self.p))
        self.assertEqual(got[2][3], flows.ana_want(self.w, self.p))
        self.assertEqual((st.primary, res['during'], res['paths_connected_again']),
                         ('cn_b', 'the load', []))
        extended._CACHE['failover'] = ('na', 'n/a: needs M5')
        self.assertEqual(st.resync(), 'n/a: needs M5')

    def test_the_start_is_the_m5_cases(self):
        st = self.stack()
        got = []
        with mock.patch.object(extended, 'start_world',
                               lambda w, kh=None, host=False: got.append((w, kh, host)) or {}):
            st.start_processes(self.w, 'KH')
        self.assertEqual(got, [(self.w, 'KH', False)])
        extended._CACHE['failover'] = ('na', 'n/a: needs M5')
        with mock.patch.object(flows, 'start_world', lambda w, host=True: got.append(host)):
            info = st.start_processes(self.w)
        self.assertEqual(got[-1], False)
        self.assertIn('M5 not joined', info['start'])

    def test_x_failover_and_x_resync_on_a_layout_of_one_cn(self):
        """Both take a takeover by a standby cntlr: a layout of one CN gives them none."""
        lay = lane_layout()
        case, rs = matrix.BY_NAME['x_failover'], matrix.BY_NAME['x_resync']
        self.assertIsNone(extended.layout_reason(case, lay))
        self.assertIsNone(extended.layout_reason(rs, lay))
        self.assertIsNone(extended.layout_reason(matrix.BY_NAME['dnv_base'], lay))
        del lay['processes']['cn_b']
        why = extended.layout_reason(case, lay)
        self.assertIn('a failover needs a standby cntlr on a second CN', why)
        rc = types.SimpleNamespace(case=case, layout=lay)
        self.assertEqual(runner.skip_reason(rc), why)
        why = extended.layout_reason(rs, lay)
        self.assertIn('the resync\'s takeover needs a standby cntlr on a second CN', why)
        self.assertEqual(runner.skip_reason(types.SimpleNamespace(case=rs, layout=lay)), why)
        self.assertIsNone(extended.layout_reason(matrix.BY_NAME['dnv_base'], lay))
        # the resync needs the failover capability's takeover, not the legs one
        self.assertEqual(extended.METRIC_NEEDS['resync'], 'failover')
        self.assertEqual(matrix.skip_reason(rs, 'skip', lambda cap: 'n/a: needs ' + cap),
                         'n/a: needs failover')


class StaleReadStack(Base):
    """The dnv stack's steps of x_stale_read against stand-ins: the start with the kernel host
    and no pool; each part's pool with the lease the lab's step wants (set as the World's lease
    before the pool is made, the default otherwise), its volume served through the gate, the
    Export at its primary; the part (the primary is then the new one); the host off and the pool
    deleted."""

    def stack(self):
        st = D.DnvStack.__new__(D.DnvStack)
        st.w, st.layout, st.primary = self.w, lane_layout(), 'cn_a'
        st.cfg = dict(matrix.BY_NAME['x_stale_read'].cfg)
        st.rc = types.SimpleNamespace(layout=lane_layout())
        st.kh, st.exp, st.export, st.pool, st.queues = None, None, None, None, None
        st.default_lease_ms = 4000
        return st

    def test_the_start_with_the_kernel_host(self):
        st = self.stack()
        got = []
        st.make_world = lambda **kw: got.append(('world', kw)) or self.w
        st.kernel_host = lambda: 'KH'
        st.start_processes = lambda w, kh=None: got.append(('start', w, kh)) or {'s': 1}
        st.clear_stale_stores = lambda: got.append(('clear',))
        st.start_info = {'s': 1}
        self.w.args.lease_ms = 4000
        self.assertEqual(st.start_host(), {'s': 1})
        self.assertEqual([g[0] for g in got], ['world', 'start', 'clear'])
        self.assertEqual(got[0][1]['legs'], 2)
        self.assertEqual(got[1][1:], (self.w, 'KH'))
        self.assertEqual((st.primary, st.default_lease_ms), ('cn_a', 4000))

    def test_a_parts_pool_its_part_and_its_end(self):
        st = self.stack()
        got = []
        leases = {'1': 15000, '1n': 15000}
        self.lab.fns[('dnvlab.hazard', 'part_lease_ms')] = leases.get

        def create_pool(w, name, legs=None, data_mib=None, dns=None, cluster_size=None,
                        md_inline=False):
            got.append(('create_pool', name, w.args.lease_ms, legs, dns, cluster_size,
                        md_inline))
            self.r.create_pool(name, ['cn_a', 'cn_b'], dns=list(dns), legs=legs,
                               data_size=data_mib * MiB, lease_ms=w.args.lease_ms)

        def export_volume(w, p, vol, size_mib, hosts=None):
            got.append(('export_volume', p.name, vol, hosts))
            return types.SimpleNamespace(nqn='nqn.' + p.name, nsid=1)
        with mock.patch.object(flows, 'create_pool', create_pool), \
                mock.patch.object(flows, 'export_volume', export_volume), \
                mock.patch.object(D.DnvStack, 'data_mib', lambda self_: 1024), \
                mock.patch.object(D.DnvStack, 'volume_mib', lambda self_: 1024):
            exp = st.part_pool('1')
            self.assertEqual(got[0], ('create_pool', 'stale1', 15000, 2, ['dn1', 'dn2'], MiB,
                                      False))
            self.assertEqual(got[1][1:3], ('stale1', 'v0'))
            self.assertIn(D.PERF_HOST_NQN, got[1][3])
            self.assertEqual(self.r.pool('stale1').lease_ms, 15000)
            self.assertEqual((exp.nqn, exp.port, exp.nsid, exp.size, exp.cluster),
                             ('nqn.stale1', self.r.cn('cn_a').port, 1, 1024 * MiB, MiB))
            # the part: the lab's step with the kernel host, the primary its new one
            st.kernel_host = lambda: 'KH'
            seen = []
            with mock.patch.object(extended, 'stale_read',
                                   lambda w, p, part, kh, lba, extra: seen.append(
                                       (p.name, part, kh, lba, extra)) or {'new': 'cn_b'}):
                self.assertEqual(st.stale_read('1', 131072, ['--nr-io-queues=1']),
                                 {'new': 'cn_b'})
            self.assertEqual(seen, [('stale1', '1', 'KH', 131072, ['--nr-io-queues=1'])])
            self.assertEqual(st.primary, 'cn_b')
            self.assertEqual(st.export_at('cn_b').port, self.r.cn('cn_b').port)
            # the end: the host off the pool, the pool deleted
            st.kh = types.SimpleNamespace(
                disconnect=lambda nqn, check=False: got.append(('disconnect', nqn, check)),
                wait_no_head=lambda nqn, nsid: got.append(('no_head', nqn, nsid)))
            with mock.patch.object(flows, 'delete_pool',
                                   lambda w, p: got.append(('delete_pool', p.name))):
                st.part_done()
            self.assertEqual(got[2:], [('disconnect', 'nqn.stale1', True),
                                       ('no_head', 'nqn.stale1', 1),
                                       ('delete_pool', 'stale1')])
            self.assertEqual((st.pool, st.exp, st.export), (None, None, None))
            # a part that wants no lease of its own: the World's default
            got[:] = []
            self.w.args.lease_ms = 15000
            st.part_pool('2')
            self.assertEqual(got[0][1:3], ('stale2', 4000))

    def test_the_parts_pool_is_the_one_checked_sound(self):
        st = self.stack()
        seen = []
        with mock.patch('dnvlab.status.pool_sound', lambda w, p: seen.append(p) or []):
            st.store_ok()
            st.pool = self.p
            st.store_ok()
        self.assertEqual(seen, [D.POOL, self.p])

    def test_x_stale_read_on_a_layout_of_one_cn(self):
        lay = lane_layout()
        case = matrix.BY_NAME['x_stale_read']
        self.assertIsNone(extended.layout_reason(case, lay))
        del lay['processes']['cn_b']
        why = extended.layout_reason(case, lay)
        self.assertIn('the hazard case\'s failovers needs a standby cntlr on a second CN', why)
        self.assertEqual(runner.skip_reason(types.SimpleNamespace(case=case, layout=lay)), why)


class FourSlices(unittest.TestCase):
    """DnvStack.up of a case of several slices against stand-ins: the World made with the
    case's slices and the layout's data size split over them, the start, the pool through the
    slices capability, the stripe unit's rule, then the volume (the gate's export, or the kit's
    own subsystem over the volume's stripe); the fill of every slice store."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        extended._CACHE.clear()
        self.addCleanup(extended._CACHE.clear)
        self.r = make_record(self.tmp.name, pool=False)
        self.w = World(self.r, Mirrors())
        self.got = []

    def stack(self, case, layout=None):
        rc = types.SimpleNamespace(tdir=os.path.join(self.tmp.name, 'case'),
                                   layout=layout or lane_layout(),
                                   ctx=types.SimpleNamespace(procs={}, args=None))
        st = D.DnvStack(rc, case)
        got = self.got

        def make_world(names=None, **over):
            got.append(('make_world', over))
            st.w = self.w
            return self.w
        st.make_world = make_world
        st.kernel_host = lambda: got.append(('kernel_host',)) or 'KH'
        st.start_processes = lambda w, kh=None: got.append(('start', w, kh)) or {}
        return st

    def create_pool(self, w, name, slices=1, legs=None, data_mib=None, dns=None,
                    cluster_size=None, md_inline=False):
        """The lab's create_pool as far as the record goes."""
        self.got.append(('create_pool', name, slices, legs, data_mib, dns, cluster_size,
                         md_inline))
        w.record.create_pool(name, ['cn_a', 'cn_b'], dns=dns, legs=legs,
                             data_size=data_mib * MiB, slices=slices, cluster_size=cluster_size,
                             md_inline=md_inline)
        return flows.Result(pool=name)

    def run_up(self, case):
        st = self.stack(case)
        got = self.got

        def export_volume(w, pool, name, size_mib, ss=None, hosts=None):
            got.append(('export_volume', pool.name, name, size_mib, hosts))
            return flows.Result(nqn='nqn.ss', nsid=1)

        def create_volume(w, pool, name, size_mib, sync=True):
            got.append(('create_volume', pool.name, name, size_mib))
            return w.record.add_volume(pool, name, size_mib * MiB)

        def export_bdev(cl, nqn, bdev, addr, port, serial_n=1, hosts=None):
            got.append(('export_bdev', nqn, bdev, addr, port))
        with mock.patch.object(extended, 'create_pool_slices',
                               lambda w, pool, slices, **kw: self.create_pool(
                                   w, pool, slices=slices, **kw)), \
                mock.patch.object(flows, 'create_pool',
                                  lambda w, name, **kw: self.create_pool(w, name, **kw)), \
                mock.patch.object(flows, 'export_volume', export_volume), \
                mock.patch.object(flows, 'create_volume', create_volume), \
                mock.patch.object(extended, 'volume_bdev',
                                  lambda w, p, v: got.append(('volume_bdev', p.name, v.name))
                                  or 'the-stripe'), \
                mock.patch.object(D, 'export_bdev', export_bdev):
            exp = st.up()
        return st, exp

    def test_the_bring_up_at_four_slices(self):
        """dnv_slices4 on the lane layout: --slices 4, 2 legs, 512 MiB per slice (data_gib 2
        split over 4), the failover cases' start, the pool through create_pool_slices on dn1
        and dn2 with 1 MiB clusters (unit 1 MiB), the gate's export of the 1 GiB volume."""
        case = matrix.BY_NAME['dnv_slices4']
        st, exp = self.run_up(case)
        self.assertEqual([g[0] for g in self.got], ['make_world', 'kernel_host', 'start',
                                                   'create_pool', 'export_volume'])
        self.assertEqual(self.got[0][1], {'cn_zero_on_allocate': True, 'slices': 4, 'legs': 2,
                                          'data_mib': 512})
        self.assertEqual(self.got[2][1:], (self.w, 'KH'))
        self.assertEqual(self.got[3], ('create_pool', 'p1', 4, 2, 512, ['dn1', 'dn2'], MiB,
                                       False))
        self.assertEqual(self.got[4][1:4], ('p1', 'v0', 1024))
        p = self.r.pool('p1')
        self.assertEqual((len(p.slices), p.stripe_unit, p.cluster_size), (4, MiB, MiB))
        self.assertEqual(st.primary, 'cn_a')
        self.assertEqual(exp, D.Export('nqn.ss', '127.0.0.1', 4420, 1, 1024 * MiB, MiB))
        # the volume fits four slices: a whole number of N x max(unit, cluster)
        from dnvlab import sizes as lsz
        lsz.check_volume_size(exp.size, 4, p.stripe_unit, p.cluster_size)

    def test_no_gate_at_four_slices_exports_the_stripe(self):
        """Without the gate the kit's subsystem takes the volume's stripe, not slice 0's lvol;
        at one slice the lvol alias."""
        case = matrix.Case('nogate4', 'dnv', matrix._dnv(slices=4, gate=False), (), '')
        st, exp = self.run_up(case)
        names_ = [g[0] for g in self.got]
        self.assertEqual(names_[-3:], ['create_volume', 'volume_bdev', 'export_bdev'])
        self.assertEqual(self.got[-1][2], 'the-stripe')
        self.assertEqual((exp.nqn, exp.size), (st.kit_nqn, 1024 * MiB))
        # one slice: the lvol of slice 0, no volume_bdev
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.r = make_record(tmp.name, pool=False)
        self.w = World(self.r, Mirrors())
        self.got[:] = []
        case = matrix.BY_NAME['dnv_nogate']
        st, exp = self.run_up(case)
        self.assertNotIn('volume_bdev', [g[0] for g in self.got])
        p = self.r.pool('p1')
        v = self.r.volume(p, 'v0')
        self.assertEqual(self.got[-1][2], names.volume_alias(self.r.cluster, p.id,
                                                             p.slices[0].id, v.id))

    def test_a_unit_below_the_cluster_stops_the_bring_up(self):
        """4 slices with 4 MiB clusters (unit 1 MiB): the first writes would not be first
        writes; the bring-up stops before the volume, naming the rule."""
        case = matrix.Case('slices4_4m', 'dnv', matrix._dnv(slices=4, cluster=4 * MiB), (), '')
        with self.assertRaises(RuntimeError) as cm:
            self.run_up(case)
        self.assertIn('slices4_4m: the pool\'s stripe unit is %d bytes' % MiB, str(cm.exception))
        self.assertNotIn('export_volume', [g[0] for g in self.got])

    def test_the_fill_of_a_four_slice_pool(self):
        """usage() sums every slice store over several slices (slice_usage), slice 0's at one."""
        st = self.stack(matrix.BY_NAME['dnv_slices4'])
        for sub in ('s4', 's1'):
            os.makedirs(os.path.join(self.tmp.name, sub))
        st.w = World(make_record(os.path.join(self.tmp.name, 's4'), slices=4), Mirrors())
        with mock.patch.object(extended, 'slice_usage',
                               lambda w, pool: {'used': 7, 'total': 2048, 'slices': []}):
            self.assertEqual(st.usage(), {'used': 7, 'total': 2048})
        st.w = World(make_record(os.path.join(self.tmp.name, 's1')), Mirrors())
        with mock.patch.object(flows, 'store_state',
                               lambda w, pool: flows.Result(free=500, total=512)), \
                mock.patch.object(extended, 'slice_usage', lambda w, pool: self.fail('used')):
            self.assertEqual(st.usage(), {'used': 12, 'total': 512})


class Runner(unittest.TestCase):
    """What the runner keeps of the stack's extended steps."""

    def rc(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        return types.SimpleNamespace(tdir=tmp.name, timing={'runtime_s': 3,
                                                            'rebuild_cap_mib_s': 64})

    def bench(self, got):
        def record(p, res, rep, cpu, problems, variant='', note='', seconds=None, raw=None,
                   extra=None):
            got.append((p.metric, variant, seconds, note))
        return types.SimpleNamespace(record=record, fio_point=lambda p, rep: got.append(
            (p.metric, 'point', None, '')))

    def test_a_copy_over_before_its_load(self):
        """The stack calls during() when the copy starts; a copy that never let it (none
        started) leaves the host's row n/a, its copy row recorded."""
        got = []
        doc = {'points': [], 'na': []}
        stack = types.SimpleNamespace(stack='dnv', rebuild=lambda rate, during: {
            'seconds': 0.05, 'mib_s': None, 'mib': 0.0, 'end_mono': 1.0})
        runner.run_rebuilding(self.rc(), doc, stack, self.bench(got))
        why = 'n/a: the copy (0.05 s) ended before its host load could start'
        self.assertEqual([(x['metric'], x['reason']) for x in doc['na']],
                         [('rebuild-rand-write-4k', why), ('rebuild-rand-read-4k', why)])
        self.assertEqual([(m, v, s) for m, v, s, _n in got],
                         [('rebuild-copy', 'rate unlimited', 0.05),
                          ('rebuild-copy', 'rate capped', 0.05)])

    def test_the_degraded_steps_in_samples(self):
        got = []
        doc = {'points': [], 'na': [], 'extended': {}}
        ext = {}

        def degrade():
            ext['degraded'] = {'fail': {'how': 'rpc'}}
            return None

        def undegrade():
            ext['degraded']['readd'] = [{'mode': 'catchup'}]
            ext['degraded']['problems'] = ['re-add of leg x: catch-up copied 1 regions']
        stack = types.SimpleNamespace(stack='dnv', degrade=degrade, undegrade=undegrade, ext=ext)
        doc['problems'] = []
        with mock.patch.object(runner, 'save', lambda rc, doc: None):
            runner.run_degraded(self.rc(), doc, stack, self.bench(got))
        self.assertEqual(len(got), 4)
        self.assertEqual(doc['extended']['degraded'], {
            'fail': {'how': 'rpc'}, 'readd': [{'mode': 'catchup'}],
            'problems': ['re-add of leg x: catch-up copied 1 regions']})
        # the lab's checks of the re-add fail the case
        self.assertEqual(doc['problems'], ['degraded: re-add of leg x: catch-up copied 1 '
                                           'regions'])

    def test_a_replace_rows_problems_and_its_move_back(self):
        """replace_leg's row names where the leg went and that it was moved back; the lab's
        checks of both moves are the row's problems."""
        doc = {'points': [], 'na': []}
        res = {'seconds': 2.0, 'mib_s': 256.0, 'mib': 512.0, 'to': 'dn4',
               'usage': {'used': 512, 'total': 2048}, 'problems': ['back: x'],
               'back': {'to': 'dn2', 'seconds': 2.1}}
        stack = types.SimpleNamespace(stack='dnv', replace_leg=lambda: res)
        with mock.patch.object(runner, 'save', lambda rc, doc: None):
            runner.run_replace(self.rc(), doc, stack, 50, {})
        pt = doc['points'][0]
        self.assertEqual((pt['variant'], pt['seconds'], pt['problems']),
                         ('fill 50 %', 2.0, ['back: x']))
        self.assertEqual(pt['note'], '512.0 MiB copied to dn4; the slice store 25.0 % used; '
                                     'moved back to dn2 (untimed)')

    def test_a_resync_on_both_paths_with_its_takeovers_checks(self):
        """x_resync: the stack on both paths (its takeover is by the standby, under the host's
        writes); the takeover's check problems are the resync row's, beside fio's."""
        rc = self.rc()
        rc.case = matrix.BY_NAME['x_resync']
        made = []
        bad = "takeover: cn_b made again: ['dnv_mirror_create']"

        class Stack:
            def __init__(self, rc_, case, both_paths=False):
                made.append(both_paths)

            def resync(self, during):
                during()
                return {'seconds': 1.5, 'problems': [bad]}

            def down(self):
                return []

            def close_world(self, passed):
                return []
        bench = types.SimpleNamespace(
            volume=1 << 30, cluster=1 << 20, sized_write=lambda span, what=None: None,
            background=lambda p, name, rt, span=None: {'name': name},
            finish_bg=lambda bg: {'cpu': {}, 'iops': 900.0})
        doc = {'points': [], 'na': [], 'timings': {}, 'leftovers': [], 'problems': []}
        verified = []

        def verify(rc_, doc_, b, label=None):
            verified.append((b, label, len(doc_['points'])))
        with mock.patch.object(D, 'DnvStack', Stack), \
                mock.patch.object(runner, '_up_and_connect', lambda rc_, doc_, st: bench), \
                mock.patch.object(runner, 'save', lambda rc_, doc_: None), \
                mock.patch.object(runner, 'verify', verify), \
                mock.patch.object(runner.time, 'sleep', lambda s: None):
            runner.run_resync(rc, doc)
        self.assertEqual(made, [True])
        rows = [(x['variant'], x['seconds'], x['problems']) for x in doc['points']
                if x['metric'] == 'resync']
        self.assertEqual(rows, [('token 0, fill 10 %', 1.5, [bad]),
                                ('token 0, fill 100 %', 1.5, [bad])])
        # the verify pass once, after both takeovers, before the teardown
        self.assertEqual(verified, [(bench, None, 2)])

    def test_a_failover_that_fails_the_cases_checks(self):
        """x_failover: the flow's check problems (extended.handover, extended.takeover) are the
        row's, beside fio's; a failover whose checks hold leaves the row as fio's."""
        rc = self.rc()
        rc.case = matrix.BY_NAME['x_failover']
        rc.timing['reps'] = 1
        rows = []
        bad = 'takeover: cn_a logged "%s" 2 times, want once (one dirty load)' % \
            extended.RECOVERY_LINE

        class Stack:
            def __init__(self, rc_, case, both_paths=False):
                self.both_paths = both_paths

            def failover(self, kind):
                return {'kind': kind, 'problems': [bad] if kind == 'takeover' else []}

            def down(self):
                return []

            def close_world(self, passed):
                return []
        bench = types.SimpleNamespace(
            volume=1 << 30, cluster=1 << 20, sized_write=lambda span, rep=1, what='': None,
            background=lambda p, name, rt, span=None, lat=False: {
                'prefix': os.path.join(rc.tdir, name), 'out': os.path.join(rc.tdir, name)},
            finish_bg=lambda bg: {'cpu': {}, 'iops': 900.0},
            record=lambda p, fr, rep, cpu, problems, **kw: rows.append((p.metric, problems,
                                                                       kw['extra'])))
        doc = {'points': [], 'na': [], 'timings': {}, 'leftovers': [], 'problems': []}
        verified = []
        with mock.patch.object(D, 'DnvStack', Stack), \
                mock.patch.object(runner, '_up_and_connect', lambda rc_, doc_, st: bench), \
                mock.patch.object(runner, 'verify', lambda rc_, doc_, b, label=None:
                                  verified.append((b, label, len(rows)))), \
                mock.patch.object(runner.fio, 'read_logs', lambda prefix, kind: []), \
                mock.patch.object(runner.time, 'sleep', lambda s: None):
            runner.run_failover(rc, doc)
        self.assertEqual([(m, pr) for m, pr, _x in rows],
                         [('failover-handover', []), ('failover-takeover', [bad])])
        self.assertEqual(rows[1][2]['failover']['problems'], [bad])
        # the verify pass once, after the last event, before the teardown
        self.assertEqual(verified, [(bench, None, 2)])


if __name__ == '__main__':
    unittest.main()

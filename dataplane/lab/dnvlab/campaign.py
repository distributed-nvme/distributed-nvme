# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The consistency campaign: fault injection under load with a strict oracle.

Each scenario builds the failover cases' world (fo.start_world: the timer rule, the CN policy,
the processes), a pool p1 of one slice (or what --slices says) with a volume v1 served to the
host process, a journaled load on its first half (steady writes; v1 is fresh, so a block it
never wrote must read zeros: assume_zero) with a path sampler of the host's paths and, where the
scenario wants metadata writes, an allocation writer (legflows.AllocWriter: one block into each
next cluster of the second half, each a new cluster); then the scenario's operation and fault,
the recovery (recovered(): the mark after which a write must succeed), and the oracle, end():

  writes     at least one successful write of the steady load after the recovery, and of the
             allocation writer when it runs (a recovery that fails every write is no recovery)
  journals   every load stopped and its journal verified: no acknowledged write lost, no read
             that goes back in time. Failed IO by the scenario's io rule: 'none' (dn_kill,
             leg_error: the mirror hides a leg's fault), 'anatt' (a takeover: only the SPDK
             host's failures at its ANA transition timeout, the failover cases' rule,
             hostcheck.spdk_failure_problems over the path samples; the allocation writer's
             failed writes only then), 'fails' (all_kill, md_error: the fault fails IO). A block
             whose write failed is indeterminate until its next successful write (the mirror's
             accepted cost), never an acknowledged one
  quiet      every leg healthy, the pool quiet (oracle.quiesce, as in the leg-operation cases)
  legs       a raw compare of every group's member legs (oracle.compare_legs) and their
             superblocks against the mirror's status (oracle.check_superblocks)
  store      bsinspect.py on the metadata of every slice's store (its image from a metadata
             leg's side): the super block, md page 0 and every volume's chain decode
  model      the pool sound on every node (flows.assert_model)
  owners     (scenarios 4 to 7) after a planned handover's clean unload, owners.check_slices on
             the clean image: no cluster mapped twice, the used mask the union of the maps and
             the metadata clusters (a failed insert's kept claim, fork change 58, is reclaimed by
             the dirty load before it: md_error's last takeover)

A takeover's dirty load is judged by the takeover itself (its syncup rows ok, its promotion
checks: failover.promotion_checks). The scenarios drive the Go agents (dnv-agent-test) through
the scripted worker's syncups and their test hooks: the faults under the legs are the DN agents'
wrappers (the wrap file: wrap='error' or 'delay'), and the points inside a converge where a
scenario acts are the CN agent's hold folder (World.hold at a timeline event: its store_loaded
and detaching) or its log (AgentTail: the "tgt rpc" record of a call, written once the call is
answered). A kill inside an RPC (InFlightKill: delete_kill, snapshot_kill, merge_kill) is timed
from the request, as close as the agent shows it: at the hold of the event right before the call
(snapshot_suspended before bdev_lvol_snapshot), or when the deleted lvol's bdev leaves the CN's
listing (a delete unregisters the bdev first, then deletes the blob), over legs whose writes a
delay bdev slows (wrap='delay'); the kill (of dnv_tgt first, then the agents) landed inside when
the agent's log holds no answered record of the call (a plain delete writes only Write Zeroes and
Unmaps, which a delay bdev passes, and can be answered in the RPC server round that first shows
its bdev gone: every DN's dnv_tgt is stopped from the CN agent's hold at gates_attached, right
before the delete's pass reaches it, until the kill). Every fault is asserted to have happened (a
planned kill of a process that is not running fails the case: spdk_proc). The scenarios, most
important first:

   1 primary_kill     steady writes and an allocation storm; kill -9 of the CN primary
   2 all_kill         steady writes; every process killed at once, CNs and DNs, then all
                      restarted (the same cntlr promoted again: a new term, a dirty load)
   3 primary_stop     steady writes; SIGSTOP of the CN primary, a takeover, then SIGCONT: the
                      deposed primary writes nothing to a leg (its leg bdevs' write counters from
                      SIGCONT to its teardown's detach) and serves nothing
   4 snapshot_kill    a snapshot create; kill -9 of the CN primary inside bdev_lvol_snapshot: the
                      hidden snapshot whole or absent after the load (read at the new primary's
                      store_loaded hold), is_snapshot of every hidden snapshot read there
   5 merge_kill       a snapshot delete (its hidden snapshot merged into its one clone); kill -9
                      of the CN primary inside the merge's bdev_lvol_delete: the state the load
                      finds, the other snapshot's image unchanged
   6 clone_kill       a clone in mid-hydration under a load; kill -9 of the destination's CN
                      primary (clone_takeover's checks, the load through the kill)
   7 md_error         an allocation storm and snapshots, one failed metadata write timed to each
                      of an allocation, a snapshot create, a clone create and a merge (an error
                      bdev under every metadata leg, armed at once: it fails upward through the
                      metadata mirror; armed at the CN agent's hold of snapshot_suspended and
                      snapshot_resumed, and for the merge once the snapshot volume's own lvol is
                      deleted); each failure seen (the mirror's failed_up) with the operation
                      it hit
   8 dn_kill          steady writes; kill -9 of a DN, then its return and the re-add
   9 dn_cut           steady writes; every packet of the DN listeners dropped for longer than
                      the lease (the primary is the only node connected to them): every mirror
                      of the cut primary loses its lease
  10 delete_kill      the delete of a large volume; kill -9 of the CN primary inside the delete
                      (every DN stopped from just before the call until the kill)
  11 replace_kill     a leg replace; kill -9 of the CN primary while the copy runs
  12 growth_kill      a growth; kill -9 of the CN primary in its converge (once its log shows the
                      first growth call answered); the store grown (its size and its concat's
                      members) after the takeover
  13 leg_error        steady writes; an error bdev under one leg, metadata or data
"""

import errno
import json
import os
import random
import select
import socket
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import faults, faults_m6, flows, goagents, legflows, loads, names, oracle, owners
from . import failover as fo
from . import hostcheck as hck
from . import inspect as lin
from . import rpc as lrpc
from . import status as lstatus
from . import sizes as sz
import common  # noqa: E402  (mirror/test/harness)
from common import TestFail, check, log  # noqa: E402

POOL = 'p1'
VOL_MIB = 128
BLOCK = 4096
CPB = sz.CLUSTER_SIZE // BLOCK
LOAD_SECONDS = 4.0          # the load's time before the fault
ALLOC_MAX = 48              # the allocation writer's budget (clusters of the second half)
DELAY_US = 400000           # every leg's write latency while an RPC is to be cut (wrap='delay')
# the kill's time after the request, as fractions of DELAY_US (drawn per run, recorded): any of
# the first few metadata writes of a snapshot or a merge (they write md pages). A plain delete
# writes only Write Zeroes and Unmaps, which a delay bdev does not slow, and the work it does
# after it unregisters the bdev can end before the RPC server's next round, which sends the
# watch's first "gone" (wait_gone) and the delete's answer together: no kill timed from the
# watch lands. So delete_kill stops the dnv_tgt of every DN from the CN agent's hold right
# before the call until the kill (InFlightKill's stall): the delete waits on its first
# metadata writes, and 'delete' is in units of STALL_KILL_S
KILL_AFTER = {'bdev_lvol_snapshot': (0.2, 2.5), 'merge': (0.2, 2.5), 'delete': (0.0, 1.0)}
STALL_KILL_S = 0.01         # delete_kill: its kill drawn within this long after the bdev went
# delete_kill's hold: a timeline event of a primary's pass that serves a gate, after which the
# pass makes no dnv_tgt call before its sweep's bdev_lvol_delete (agent/cnagent converge.go)
STALL_EVENT = 'gates_attached'
RECOVERY_WRITE_S = 60.0     # a successful write after the recovery within this long
HOLD_POLL_S = 0.05          # the CN agent's poll of a hold file (agent/cnagent testhooks)
TAIL_POLL_S = 0.005         # AgentTail's poll
GONE_POLL_S = 0.001         # wait_gone: one read of the bdev sent this often (pipelined)
GONE_INFLIGHT = 16          # wait_gone: at most this many reads unanswered
HIDDEN = names.LVOL_SNAPSHOT    # 'cb': a volume's hidden snapshot
VOLUME = names.LVOL_VOLUME      # 'c3': a volume's lvol
MSG_SUSPECT = 'cn store suspect'    # the CN agent's record of a store it marks suspect


class Case:
    """A scenario's World, record, pool, export, loads, path sampler and results."""

    def __init__(self, w, t, pool=POOL):
        self.w = w
        self.r = w.record
        self.t = t
        self.pool = pool
        self.sh = None
        self.p = None
        self.exp = None
        self.ld = None
        self.aw = None
        self.samp = None
        self.err0 = None
        self.mark = None
        self.out = {}

    @property
    def prim(self):
        return flows.prim_name(self.w, self.r.pool(self.pool))

    def save(self, name):
        self.w.save_flow(**{name: self.out})


def setup(w, alloc=False, size_mib=VOL_MIB, wrap=None):
    """The world, pool p1, v1 served to the host process, the steady load on its first half
    (started; v1 is fresh: assume_zero) and the path sampler, and with alloc the allocation
    writer on its second half (started, paused). wrap: a test wrapper kind ('error', 'delay')
    under every leg's side, made before the sides' first export (faults_m6.wrap_sides)."""
    t = fo.start_world(w, None)
    c = Case(w, t)

    def prefill(w_, p):
        faults_m6.wrap_sides(w, p, [lg for _s, _g, lg in w.record.legs(p)], wrap)
        return None
    flows.create_pool(w, POOL, prefill=prefill if wrap else None)
    c.p = w.record.pool(POOL)
    c.sh = flows.spdk_host(w)
    c.exp = flows.export_volume(w, c.p, 'v1', size_mib)
    flows.attach_spdk(w, c.sh, c.exp)
    half = c.exp.blocks // 2
    start_load(c, loads.SpdkLoad.for_world(w, c.exp.sp, c.exp.ss, c.exp.nsid, name='steady',
                                           offset=0, num=half, assume_zero=True))
    if alloc:
        # started by its first resume() (storm()), paused until then
        c.aw = legflows.AllocWriter(w, c.exp, first_cluster=half // CPB, max_clusters=ALLOC_MAX)
    time.sleep(LOAD_SECONDS)
    return c


def start_load(c, ld):
    """The steady load ld started, with the sampler of the host's paths to its namespace and
    the host's error completions read (the io rule 'anatt' needs both)."""
    w = c.w
    c.ld = ld
    c.err0 = hck.nvme_errors(w, c.exp.spdk_bdev, 'campaign')
    c.samp = hck.PathSampler(client=w.client('host', actor=lrpc.TEST, log_reads=False,
                                             timeout=10.0), bdev=c.exp.spdk_bdev).start()
    w.on_close(lambda s=c.samp: (s.stop(), [])[1], 'campaign: path sampler')
    if not ld.running:
        ld.start()
    loads.wait_progress(ld, 10)


def storm(c, n=None):
    """The allocation writer resumed for n clusters (the rest of its budget by default)."""
    if c.aw is not None:
        c.aw.resume(n)


def ok_writes(st):
    """Successful writes in a dnvtest load status (its writes count failed ones too)."""
    st = st or {}
    return int(st.get('writes', 0) or 0) - int(st.get('write_failures', 0) or 0)


def recovered(c):
    """The recovery's mark: end() wants a successful write of the steady load after it, and of
    the allocation writer (resumed after it by the scenario) when the scenario has one."""
    c.mark = {'mono': round(time.monotonic(), 3), 'writes_ok': ok_writes(c.ld.status()),
              'alloc': None if c.aw is None else len(c.aw.written)}
    log('campaign: recovered (%s)', c.mark)


def end(c, name, io, owners_check=False, quiet_allow=None):
    """The oracle (the module's docstring) under the io rule ('none', 'anatt', 'fails'); with
    owners_check the cluster owners on a clean image (a planned handover)."""
    w, r = c.w, c.r
    check(io in ('none', 'anatt', 'fails'), 'set-up: io rule %r' % (io,))
    check(c.mark is not None, 'set-up: %s marks no recovery' % name)
    res = {'io': io}
    common.wait_until(lambda: ok_writes(c.ld.status()) > c.mark['writes_ok'], RECOVERY_WRITE_S,
                      0.5, '%s: a successful write of the steady load after the recovery' % name)
    if c.aw is not None and c.mark['alloc'] is not None:
        common.wait_until(lambda: len(c.aw.written) > c.mark['alloc'], RECOVERY_WRITE_S, 0.5,
                          '%s: a successful allocating write after the recovery (the writer '
                          'resumed after it)' % name)
        c.aw.pause()
    res['load'], anatt = stop_load(c, name, io)
    if c.aw is not None:
        c.aw.stop()
        # a failed allocating write is indeterminate only where the fault fails IO, or where
        # the steady load's failures were the SPDK host's ANA transition timeout
        c.aw.verify(allow_failed=(io == 'fails' or anatt is not None))
        res['alloc'] = c.aw.stats()
    p = r.pool(c.pool)
    legflows.converge_until(w, p, legflows.legs_healthy(w, p, [lg for _s, _g, lg in r.legs(p)]),
                            legflows.FILL_UNCAPPED_S + 60.0, '%s: every leg healthy' % name,
                            allow=quiet_allow)
    oracle.quiesce(w, p)
    res['compare'], res['superblocks'] = {}, {}
    for _s, g in r.groups(p):
        x = oracle.compare_legs(w, p, g, what=name)
        res['compare'][names.hex16(g.id)] = {k: x.get(k) for k in ('must_equal', 'may_differ',
                                                                   'seconds')}
        res['superblocks'][names.hex16(g.id)] = oracle.check_superblocks(w, p, g)
    res['bsinspect'] = store_check(c, name)
    if owners_check:
        res['owners'] = clean_owners(c, name)
    flows.assert_model(w, p, name)
    c.out['oracle'] = res
    return res


def stop_load(c, name, io):
    """The steady load stopped and judged by the io rule, its journal verified (recording, so a
    later verify catches a read that goes back in time); (summary, the ANATT judgment or
    None)."""
    w = c.w
    if io == 'anatt':
        waited = hck.wait_spdk_path_back(c.samp, c.ld)
        if waited:
            log('%s: waited %.1f s for the SPDK host\'s path back in the samples', name, waited)
    stats = c.ld.stop()
    paths = c.samp.stop()['spdk']
    samples = list(c.samp.spdk)
    anatt = None
    if io == 'fails':
        c.ld.assert_clean(allow_write_failures=True, allow_read_failures=True)
    elif io == 'anatt':
        try:
            c.ld.assert_clean()
        except TestFail as e:
            now = hck.nvme_errors(w, c.exp.spdk_bdev, 'campaign')
            delta = hck.codes_delta(None if c.err0 is None else (c.err0[0] or {}),
                                    None if now is None else now[0])
            why, info = hck.spdk_failure_problems(stats, samples, delta)
            info.update({'assert': str(e), 'codes': delta, 'problems': why, 'paths': paths})
            w.save_flow(**{'%s_anatt' % name: info})
            check(not why, '%s: load %s: %s, not the SPDK host\'s ANA transition timeout: %s'
                  % (name, c.ld.name, e, '; '.join(why)))
            log('%s: %s IOs failed at the SPDK host\'s ANA transition timeout (%s)', name,
                info.get('failures'), e)
            anatt = info
    else:
        c.ld.assert_clean()
    v = c.ld.verify()
    out = {k: (stats or {}).get(k) for k in ('ios', 'writes', 'write_failures', 'read_failures',
                                             'max_pause_ms')}
    out.update({k: (v or {}).get(k) for k in ('checked', 'lost', 'back_in_time', 'garbage')})
    out['anatt'] = None if anatt is None else anatt.get('failures')
    return out, anatt


def store_check(c, name):
    """bsinspect.py on every slice's store metadata as a metadata leg holds it."""
    w, r = c.w, c.r
    p = r.pool(c.pool)
    out = {}
    for i, s in enumerate(p.slices):
        md = s.md_group
        leg = (md.legs if md is not None else s.data_groups[0].legs)[0]
        path = os.path.join(w.dir, 'md-%s-%d.img' % (name, i))
        lin.md_image(w, p, leg, path)
        res = lin.bsinspect(path, [names.volume_lvol(v.id) for v in p.volumes])
        probs = lin.bsinspect_problems(res)
        check(not probs, '%s: bsinspect of slice %d\'s store metadata: %s'
              % (name, i, '; '.join(probs)))
        try:
            os.unlink(path)
        except OSError:
            pass
        out[i] = {k: (v.get('rc') if isinstance(v, dict) else v) for k, v in res.items()
                  if k in ('super', 'md0')}
    return out


def clean_owners(c, name):
    """A planned handover; right after its release (the old primary unloaded every store clean,
    the new one has not loaded them), owners.check_slices on the clean image: no cluster mapped
    twice, the used mask the maps' union and the metadata clusters. The loads are stopped."""
    w = c.w
    p = c.r.pool(c.pool)
    path = os.path.join(w.dir, 'md-owners-%s.img' % name)
    ho = fo.handover(w, p, after_release=lambda: owners.check_slices(w, p, path),
                     what='%s: handover (cluster owners)' % name)
    own = ho.after_release
    check(not own['problems'], '%s: cluster owners after a clean unload: %s'
          % (name, '; '.join(own['problems'][:8])))
    for f in [path] + ['%s-%d%s' % (os.path.splitext(path)[0], i, os.path.splitext(path)[1])
                       for i in range(len(p.slices))]:
        try:
            os.unlink(f)
        except OSError:
            pass
    return {k: own.get(k) for k in ('clean', 'blobs', 'mapped', 'used')}


def takeover(c, what, allow=None):
    """A takeover (failover.takeover: kill -9 of the primary, promotion of the standby, its
    converge, the promotion checks); the killed CN back as a standby."""
    to = fo.takeover(c.w, c.pool, allow=allow, what=what)
    fo.come_back(c.w, to.old)
    return {'old': to.old, 'new': to.new, 'term': to.term, 'total_s': to.total_s}


def pending_only(row):
    return row['status'] == 'pending'


# -- the agents' logs and holds --------------------------------------------------------------------

class AgentTail(threading.Thread):
    """fn(record) for each JSON record node's agent logs from mark on (its log file read as it
    grows, every TAIL_POLL_S), until fn answers True (hit: that record and its mono) or stop()."""

    def __init__(self, w, node, fn, mark=None):
        threading.Thread.__init__(self, name='agent-tail-%s' % node, daemon=True)
        self.path = w.agent_log_path(node)
        self.offset = w.agent_mark(node) if mark is None else mark
        self.fn = fn
        self.hit = None
        self.error = None
        self._stop = threading.Event()

    def run(self):
        buf = b''
        try:
            while not self._stop.is_set():
                try:
                    with open(self.path, 'rb') as f:
                        f.seek(self.offset)
                        data = f.read()
                except OSError:
                    data = b''
                self.offset += len(data)
                buf += data
                *lines, buf = buf.split(b'\n')
                for ln in lines:
                    ln = ln.strip()
                    if not ln.startswith(b'{'):
                        continue
                    try:
                        rec = json.loads(ln.decode(errors='replace'))
                    except ValueError:
                        continue
                    if isinstance(rec, dict) and self.fn(rec):
                        self.hit = (rec, time.monotonic())
                        return
                time.sleep(TAIL_POLL_S)
        except BaseException as e:  # noqa: BLE001 - read by the caller
            self.error = e

    def stop(self):
        self._stop.set()


def tgt_call(method, match=None, answered=True):
    """fn of AgentTail: the "tgt rpc" record of method (whose params match accepts), answered
    (no error) when answered is True."""
    def fn(rec):
        if rec.get('msg') != 'tgt rpc' or rec.get('method') != method:
            return False
        if answered and rec.get('error'):
            return False
        return match is None or bool(match(rec.get('params') or {}))
    return fn


# -- a kill inside an RPC --------------------------------------------------------------------------

class InFlightKill:
    """kill -9 of CN `name` `after_s` seconds after its agent sends `method` (the first call
    match(params) accepts), timed from the request as close as the agent shows it (the module's
    docstring): hold, a timeline event of pool sp right before the call (the kill counted from
    the hold's release, plus the agent's poll of the hold file); or gone, a bdev on the CN whose
    leaving the listing starts the call (a delete). With gone, stall (event, nodes) also stops
    (SIGSTOP) the dnv_tgt of each of nodes at the CN agent's hold of event (of pool sp) before the
    call, then lets the hold go: the call's IO to those nodes waits, and they continue (SIGCONT)
    right after the kill, or at close(). landed() then reads the agent's log: no answered record
    of the call (its record is written at the answer) means the kill was inside the RPC."""

    def __init__(self, w, name, method, after_s, match=None, kind='kill', hold=None, sp=None,
                 gone=None, stall=None):
        if (hold is None) == (gone is None):
            raise ValueError('InFlightKill: a hold event or a bdev to watch, not both')
        if stall is not None and gone is None:
            raise ValueError('InFlightKill: a stall goes with a bdev to watch')
        self.w = w
        self.name = name
        self.method = method
        self.after_s = float(after_s)
        self.match = match
        self.kind = kind
        self.hold = hold
        self.sp = sp
        self.gone = gone
        self.stall = stall
        self.stalled = []               # the nodes stopped, in order, while the stall lasts
        self.stall_s = None             # the stall's seconds, from the first stop to the last go
        self.mark = w.agent_mark(name)
        self.t_req = None
        self.fault = None
        self.error = None
        self._halt = threading.Event()
        self._stall_lock = threading.Lock()
        self._t_stall = None
        if hold is not None:
            w.hold(name, hold)
        if stall is not None:
            w.hold(name, stall[0])
            w.on_close(self._go_on, 'SIGCONT of the stalled %s' % ', '.join(stall[1]))
        self._t = threading.Thread(target=self._run, name='inflight-kill', daemon=True)
        self._t.start()

    def _run(self):
        try:
            if self.hold is not None:
                self.w.wait_reached(self.name, self.hold, sp=self.sp, timeout=100.0)
                self.w.unhold(self.name, self.hold)
                t = time.monotonic() + HOLD_POLL_S
            else:
                if self.stall is not None:
                    self.w.wait_reached(self.name, self.stall[0], sp=self.sp, timeout=100.0)
                    if not self._stop():
                        return
                    self.w.unhold(self.name, self.stall[0])
                t = wait_gone(self.w, self.name, self.gone, self._halt)
                if t is None:
                    return
            self.t_req = t
            time.sleep(max(0.0, t + self.after_s - time.monotonic()))
            # dnv_tgt first: the agents' kill and reap would take milliseconds of the RPC
            self.fault = faults.kill(self.w, self.name, kind=self.kind, tgt_first=True)
            self._go_on()
        except BaseException as e:  # noqa: BLE001 - raised again by wait()
            self.error = e

    def _stop(self):
        """SIGSTOP of the stall's nodes' dnv_tgt (a timeline event "stall", not a fault: a
        takeover's pause is timed from the kill's); False, stopping none, once close() ran."""
        with self._stall_lock:
            if self._halt.is_set():
                return False
            self._t_stall = time.monotonic()
            for n in self.stall[1]:
                self.w.pause(n)
                self.stalled.append(n)
        faults.event(self.w, 'stall', mono=self._t_stall, nodes=list(self.stalled))
        return True

    def _go_on(self):
        """SIGCONT of every node the stall stopped (once; nothing when none is stopped)."""
        with self._stall_lock:
            nodes, self.stalled = self.stalled, []
            for n in nodes:
                try:
                    self.w.resume(n)
                except OSError as e:        # it ended since: nothing to let go
                    log('%s: SIGCONT of %s: %s', self.kind, n, e)
            if nodes:
                self.stall_s = round(time.monotonic() - self._t_stall, 3)
        if nodes:
            faults.event(self.w, 'stall_end', nodes=nodes)
            log('%s: %s stopped for %.3f s around the kill', self.kind, ', '.join(nodes),
                self.stall_s)
        return []

    @property
    def sent(self):
        return self.t_req is not None

    def wait(self, what, timeout=100.0):
        """Until the kill was made (TestFail if the call was never reached, or the kill
        failed)."""
        self._t.join(timeout + self.after_s + 30.0)
        self.close()
        if self.error is not None:
            raise self.error
        check(self.t_req is not None, '%s: %s was not reached by %s' % (what, self.method,
                                                                     self.name))
        check(self.fault is not None, '%s: the kill of %s was not made' % (what, self.name))
        return self.fault

    def landed(self, what):
        """The RPC's records in the agent's log: TestFail if it was answered before the kill.
        Its summary."""
        recs = [x for x in faults.agent_rpcs(self.w, self.name, self.mark, [self.method])
                if self.match is None or self.match(x.get('params') or {})]
        answered = [x for x in recs if not x.get('error')]
        out = {'method': self.method, 'after_s': round(self.after_s, 3),
               'by': 'hold %s' % self.hold if self.hold else 'bdev %s gone' % self.gone,
               'records': len(recs),
               'error': (recs[-1].get('error') or {}).get('message') if recs else None}
        if self.stall is not None:
            out['stall'] = {'at': self.stall[0], 'nodes': list(self.stall[1]),
                            'seconds': self.stall_s}
        if answered:
            raise TestFail('%s: %s was answered (in %s ms) before the kill %.3f s after its '
                           'request: the kill did not land inside it'
                           % (what, self.method, answered[-1].get('ms'), self.after_s))
        log('%s: the kill landed inside %s, %.3f s after its request (%s)', what, self.method,
            self.after_s, out['by'])
        return out

    def close(self):
        with self._stall_lock:
            self._halt.set()
        if self.hold is not None:
            self.w.unhold(self.name, self.hold)
        if self.stall is not None:
            self.w.unhold(self.name, self.stall[0])
            self._go_on()


def wait_gone(w, name, bdev, halt=None):
    """The monotonic time CN name's dnv_tgt first answered that bdev cannot be opened (a delete
    unregisters the lvol's bdev in its request's handler, then deletes the blob), or None once
    halt (an Event) is set. The reads (bdev_get_bdevs {name}) go on a socket of their own and
    are pipelined, one sent every GONE_POLL_S without waiting for the answers (at most
    GONE_INFLIGHT unanswered): dnv_tgt's RPC server sends the answers it has, then reads and
    runs the requests that came, once per round 4 ms apart (SPDK's RPC_SELECT_INTERVAL), so a
    read sent only after the last one's answer would run in one round in two. Any other error
    answer is a TestFail."""
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(10.0)
    s.connect(w.sock(name))
    dec = json.JSONDecoder()
    buf, sent, answered, due = '', 0, 0, time.monotonic()
    try:
        while halt is None or not halt.is_set():
            now = time.monotonic()
            if now >= due and sent - answered < GONE_INFLIGHT:
                sent += 1
                s.sendall(json.dumps({'jsonrpc': '2.0', 'method': 'bdev_get_bdevs',
                                      'params': {'name': bdev}, 'id': sent}).encode())
                due = now + GONE_POLL_S
            if not select.select([s], [], [], GONE_POLL_S)[0]:
                continue
            data = s.recv(65536)
            if not data:
                raise TestFail('wait_gone: %s closed the RPC socket' % name)
            buf += data.decode('utf-8', errors='replace')
            while True:
                rest = buf.lstrip()
                try:
                    obj, end = dec.raw_decode(rest)
                except ValueError:
                    buf = rest
                    break
                buf = rest[end:]
                answered += 1
                err = obj.get('error') if isinstance(obj, dict) else None
                if err is None:
                    continue
                if isinstance(err, dict) and err.get('code') in (-errno.ENODEV, -errno.ENOENT):
                    return time.monotonic()
                raise TestFail('wait_gone: bdev_get_bdevs %s on %s answered %s'
                               % (bdev, name, err))
    finally:
        s.close()
    return None


def add_args(ap):
    """The campaign's own option (run_campaign.py)."""
    ap.add_argument('--kill-after', type=float, default=None, metavar='S',
                    help='the kill inside an RPC (delete_kill, snapshot_kill, merge_kill) S '
                    'seconds after its request instead of a time drawn in its window (a '
                    'reproducer)')


def kill_after(what, rng=random, unit_s=None, w=None):
    """A kill's time after the request (KILL_AFTER of what, in units of DELAY_US, or of
    unit_s seconds), or the run's --kill-after."""
    fixed = getattr(getattr(w, 'args', None), 'kill_after', None)
    if fixed is not None:
        return round(float(fixed), 4)
    lo, hi = KILL_AFTER[what]
    return round(rng.uniform(lo, hi) * (DELAY_US / 1e6 if unit_s is None else unit_s), 4)


def slow_legs(c, on):
    """Every leg's write latency DELAY_US (on) or none (off), through the DN agents' delay
    wrappers."""
    p = c.r.pool(c.pool)
    for _s, _g, lg in c.r.legs(p):
        faults_m6.set_delay(c.w, p, lg, write_us=DELAY_US if on else 0)


def _converge_quiet(w, name):
    try:
        goagents.sync_cn(w, name)
    except Exception as e:  # noqa: BLE001 - the process is killed under it
        log('syncup of %s ended: %s', name, e)


def _converge_until_cut(w, name, kill, timeout=90.0):
    """CN name's syncup rounds until kill's call is reached (a precondition may hold the
    operation a round or two), then the round the kill cuts."""
    deadline = time.monotonic() + timeout
    while True:
        _converge_quiet(w, name)
        if kill.sent or kill.fault is not None or time.monotonic() >= deadline:
            return
        time.sleep(0.5)


def converge_cut(c, name, kill, what, slow=True):
    """CN name's syncups in a thread while kill (an InFlightKill) cuts them; the delays off once
    the kill is made (slow: they were set); the RPC's landing."""
    th = threading.Thread(target=_converge_until_cut, args=(c.w, name, kill), daemon=True)
    th.start()
    try:
        kill.wait(what)
    finally:
        kill.close()
        if slow:
            slow_legs(c, False)
    th.join(60.0)
    check(not th.is_alive(), '%s: the converge of the killed %s did not end' % (what, name))
    return kill.landed(what)


def lvol_of(alias_or_name):
    """(kind, td as 16 hex digits) of a c3- or cb- lvol name or "<store>/<lvol>" alias, or
    None."""
    name = alias_or_name.split('/', 1)[1] if '/' in alias_or_name else alias_or_name
    lv = names.parse_lvol(name)
    if lv is None or lv.kind not in (HIDDEN, VOLUME):
        return None
    return lv.kind, names.hex16(lv.ids[0])


def snapshot_tree(client, lvs):
    """{lvol name: {kind ('c3', 'cb' or None), td, alias, uuid, num_allocated_clusters,
    snapshot, clone, base_snapshot, clones, esnap_clone}} of store lvs: bdev_lvol_get_lvols,
    then bdev_get_bdevs of each lvol for driver_specific.lvol (reads only)."""
    out = {}
    for alias, lv in sorted(lstatus.lvols(client, lvs).items()):
        name = alias.split('/', 1)[1] if '/' in alias else alias
        d = ((client.get_bdev(alias) or {}).get('driver_specific') or {}).get('lvol') or {}
        k = lvol_of(name)
        out[name] = {'kind': k[0] if k else None, 'td': k[1] if k else None, 'alias': alias,
                     'uuid': lv.get('uuid'),
                     'num_allocated_clusters': int(lv.get('num_allocated_clusters') or 0),
                     'snapshot': bool(d.get('snapshot')), 'clone': bool(d.get('clone')),
                     'base_snapshot': d.get('base_snapshot'),
                     'clones': list(d.get('clones') or ()),
                     'esnap_clone': bool(d.get('esnap_clone'))}
    return out


def tree_at_load(w, cn_name, pool, holder):
    """An EventHold of CN cn_name's agent at store_loaded of pool (a takeover's dirty load,
    before the snapshot step's torn and GC rules): every loaded store's snapshot tree of the
    pool as the load left it, holder['trees'][store]; start() it before the takeover."""
    p = w.record.pool(pool)

    def fn():
        cl = w.client(cn_name, actor=lrpc.TEST)
        try:
            have = set(lstatus.lvstores(cl))
            for lvs in flows.store_names(w, p):
                if lvs not in have:
                    continue
                try:
                    holder.setdefault('trees', {})[lvs] = snapshot_tree(cl, lvs)
                except Exception as ex:  # noqa: BLE001 - checked by the scenario
                    holder.setdefault('errors', []).append('%s: %s' % (lvs, lrpc.err_text(ex)))
        finally:
            cl.close()
    return faults.EventHold(w, cn_name, 'store_loaded', fn, sp=p.id, settle_s=0.5)


def is_snapshot_problems(tree):
    """The check of scenarios 4 and 5 on a tree read right after a load: every hidden snapshot
    with a clone reads is_snapshot true and is its clones' base; one with no clone is listed with
    what it reads ({name: is_snapshot}), the GC deletes it by name. (problems, no-clone map)."""
    out, lone = [], {}
    for name, e in sorted(tree.items()):
        if e['kind'] != HIDDEN:
            continue
        if e['clones']:
            if not e['snapshot']:
                out.append('%s has clones %s but reads is_snapshot false' % (name, e['clones']))
            for cl in e['clones']:
                x = tree.get(cl.split('/', 1)[-1])
                if x is not None and (x.get('base_snapshot') or '').split('/', 1)[-1] != name:
                    out.append('%s lists clone %s, whose base is %s' % (name, cl,
                                                                        x.get('base_snapshot')))
        else:
            lone[name] = e['snapshot']
    return out, lone


# -- the scenarios -----------------------------------------------------------------------------------

def primary_kill(w):
    """1: steady writes and an allocation storm; kill -9 of the CN primary."""
    c = setup(w, alloc=True)
    storm(c, ALLOC_MAX // 2)
    time.sleep(2.0)
    c.out['takeover'] = takeover(c, 'primary_kill', allow=None)
    recovered(c)
    storm(c)
    end(c, 'primary_kill', 'anatt')
    c.save('primary_kill')
    flows.finish(w, None, c.sh)
    return c.out


def all_kill(w):
    """2: steady writes; every process killed at once, CNs and DNs, then all restarted; the same
    cntlr promoted again (a new term: unclean starts, a dirty load)."""
    c = setup(w, alloc=True)
    storm(c, ALLOC_MAX // 2)
    time.sleep(1.0)
    prim = c.prim
    t0 = time.monotonic()
    for n in list(w.cn_names()) + list(w.dn_names()):
        faults.kill(w, n, kind='all_kill')
    c.out['killed_s'] = round(time.monotonic() - t0, 3)
    for n in w.dn_names():
        faults_m6.restart_dn(w, n)
    for n in w.cn_names():
        if n != prim:
            faults.restart(w, n)
    c.out['restart'] = _restart_primary(c, prim)
    for n in w.cn_names():
        if n != prim:
            flows.check_rows(goagents.sync_cn(w, n), '%s back as a standby' % n)
    recovered(c)
    storm(c)
    end(c, 'all_kill', 'fails')
    c.save('all_kill')
    flows.finish(w, None, c.sh)
    return c.out


def _restart_primary(c, name):
    """The killed primary's machine started again and its cntlr promoted again (a new term: an
    agent never serves an old term again), the worker's fence round, its syncup (unclean
    starts, the dirty load), the term served, the promotion checks with complete False (the
    agent's wait judged by failover.lease_wait_problems)."""
    w, r = c.w, c.r
    p = r.pool(POOL)
    faults.restart(w, name)
    mark = w.agent_mark(name)
    term = r.promote(p, name)
    faults.event(w, 'promote', term=term, node=name, pool=p.name)
    fr = goagents.fence_round(w, p)
    faults.event(w, 'fence_confirmed', term=term, legs=len(fr.confirmed))
    check(not fr.unconfirmed and not fr.failed, 'all_kill: the fence round of term %d: '
          'unconfirmed %s, failed %s' % (term, fr.unconfirmed, fr.failed))
    rows = goagents.sync_cn(w, name)
    flows.check_rows(rows, 'all_kill: %s (primary, term %d)' % (name, term),
                     lambda x: x['status'] == 'pending')
    goagents.wait_term_served(w, p)
    fo.promotion_checks(w, p, name, mark, mark, term, complete=False, expect='wait')
    return {'term': term, 'fence_s': fr.seconds}


def dn_kill(w):
    """8: steady writes; kill -9 of a DN, then its return and the re-add of its legs."""
    c = setup(w)
    r = c.r
    p = r.pool(POOL)
    dname = r.dns_of(p)[-1].name
    t0 = faults_m6.kill_dn(w, dname)
    time.sleep(r.pool(POOL).deadline_ms / 1000.0 + 2.0)
    faults_m6.restart_dn(w, dname)
    legs = [lg for _s, _g, lg in r.legs(p) if r.dn(lg.side.dn).name == dname]
    legflows.readd(w, p, legs)          # the agent re-adds; the worker's syncups until healthy
    c.out['dn'] = {'name': dname, 'legs': len(legs), 'back_s': round(time.monotonic() - t0, 3)}
    recovered(c)
    end(c, 'dn_kill', 'none')
    c.save('dn_kill')
    flows.finish(w, None, c.sh)
    return c.out


def _big_volume(c, name):
    """A volume of VOL_MIB with one block written in each of its clusters (on the primary)."""
    import checker  # noqa: E402  (mirror/test/harness)
    w = c.w
    p = c.r.pool(POOL)
    v = flows.create_volume(w, p, name, VOL_MIB)
    cl = flows.clients(w)(c.prim)
    bdev = flows.volume_bdev(w, p, v)
    for k in range(VOL_MIB):
        checker.write_blocks(cl, bdev, k * CPB, 1, checker.SEEDS.one())
    flows.close_bdev(cl, bdev)
    return v


def delete_kill(w):
    """10: the delete of a large volume (one block in each of its clusters); kill -9 of the CN
    primary inside its bdev_lvol_delete (the sweep's: the record dropped it), timed from the
    bdev leaving the listing: a delete writes only Write Zeroes and Unmaps, which a delay bdev
    passes, so every DN's dnv_tgt is stopped from the CN agent's hold at STALL_EVENT until the
    kill (InFlightKill's stall), and the delete waits on its first metadata writes."""
    c = setup(w)
    r = c.r
    p = r.pool(POOL)
    pc = c.prim
    big = _big_volume(c, 'big')
    lvol = names.volume_lvol(big.id)
    kill = InFlightKill(w, pc, 'bdev_lvol_delete', kill_after('delete', unit_s=STALL_KILL_S, w=w),
                        match=lambda prm: str(prm.get('name', '')).endswith(lvol),
                        kind='delete_kill', sp=p.id,
                        gone=names.volume_alias(r.cluster, p.id, p.slices[0].id, big.id),
                        stall=(STALL_EVENT, list(w.dn_names())))
    r.remove_volume(p, big.id)
    c.out['kill'] = converge_cut(c, pc, kill, 'delete_kill', slow=False)
    to = fo.takeover(w, POOL, kill=False, what='delete_kill', allow=pending_only)
    fo.come_back(w, pc)
    c.out['takeover'] = {'old': pc, 'new': to.new, 'term': to.term, 'total_s': to.total_s}
    lvs = flows.store_name(w, p)

    # the new primary never saw the record drop the volume: when the kill came before the
    # delete was done, its sweep removes what is left of it after the agent's grace for orphans
    # (30 s from the first time its process saw it; leftovers answer code 4: pending rows)
    orphan = pending_only

    def gone():
        flows.sync_cns(w, what='CN converge (after the delete\'s takeover)', allow=orphan)
        return not [a for a in flows.clients(w)(c.prim).bdev_lvol_get_lvols(lvs_name=lvs) or ()
                    if (a.get('name') or '').endswith(lvol)]
    t0 = time.monotonic()
    common.wait_until(gone, w.args.grace_s + 60.0, 2.0, 'delete_kill: volume big removed after '
                      'the takeover (the sweep\'s grace)')
    c.out['removed_after_takeover_s'] = round(time.monotonic() - t0, 3)
    flows.sync_cns(w, what='CN converge (after the removal)')     # every row ok again
    recovered(c)
    end(c, 'delete_kill', 'anatt')
    c.save('delete_kill')
    flows.finish(w, None, c.sh)
    return c.out


def leg_error(w):
    """13: steady writes; an error bdev under one leg: the metadata leg, then a data leg; each
    is excluded, then re-added."""
    c = setup(w, alloc=True, wrap='error')
    r = c.r
    p = r.pool(POOL)
    s0 = p.slices[0]
    out = {}
    for kind, g in (('md', s0.md_group), ('data', s0.data_groups[0])):
        if g is None:
            continue
        lg = g.legs[-1]
        faults_m6.inject(w, p, lg, 'write', 'failure', 1000000)
        storm(c, 4)
        legflows.converge_until(w, p, lambda _r, sts, lg=lg: (legflows.slot_of(w, p, lg, sts)[0]
                                                              or {}).get('state') == 'out',
                                30.0, 'leg_error: %s leg out' % kind,
                                allow=lambda row: True)
        # the leg's wrapper stops failing; the primary's agent re-adds the leg
        faults_m6.inject(w, p, lg, 'clear', 'failure', 0)
        legflows.readd(w, p, [lg])
        out[kind] = names.hex16(lg.id)
    c.out['legs'] = out
    recovered(c)
    storm(c, 2)
    end(c, 'leg_error', 'none')
    c.save('leg_error')
    flows.finish(w, None, c.sh)
    return c.out


STOP_HOLD_S = 3.0           # primary_stop: the deposed primary runs this long, the load at it


def primary_stop(w):
    """3: steady writes; SIGSTOP of the CN primary, a takeover by the standby, then SIGCONT: the
    deposed primary writes nothing to a leg and serves nothing (its lease lost, its agent's fence
    watch tears its stack down and keeps no gate with a base). Its own leg bdevs' write
    counters (flows_m5.own_leg_writes) are read once the leg IO in flight at the SIGSTOP has
    ended (the leg deadline and 0.5 s after SIGCONT: completions of writes the DNs took before
    the fence), then, after STOP_HOLD_S more with the load running, again at its teardown's
    detach (its agent held at the timeline event detaching): they must not move."""
    from . import flows_m5
    c = setup(w)
    r = c.r
    p = r.pool(POOL)
    old = c.prim
    own = {}

    def at_detach():
        # the hold's thread reads with a client of its own: the watch below reads the same
        # node at the same time through the World's shared one (one socket, calls in order)
        cl = w.client(old, actor=lrpc.TEST, log_reads=False, timeout=10.0)
        try:
            own['detaching'] = flows_m5.own_leg_writes(w, old, p, cl=cl)
        finally:
            cl.close()
    hold = faults.EventHold(w, old, 'detaching', at_detach, sp=p.id)
    faults.stop(w, old)
    try:
        to = fo.takeover(w, POOL, kill=False, what='primary_stop')
    finally:
        faults.cont(w, old)
    time.sleep(p.deadline_ms / 1000.0 + 0.5)
    own['cont'] = flows_m5.own_leg_writes(w, old, p)
    check(own['cont'], 'primary_stop: the deposed %s lists no leg bdev after SIGCONT' % old)
    time.sleep(STOP_HOLD_S)
    hold.start()
    try:
        fo.watch(w, [old], fo.no_stack(w, old, p), bound=120.0)
    finally:
        hold.release()
        hold.join(30.0)
    check(hold.error is None, 'primary_stop: at the teardown\'s detach: %s' % hold.error)
    check('detaching' in own, 'primary_stop: the deposed %s detached no leg controller in its '
          'teardown' % old)
    moved = lin.silence_problems(own['cont'], own['detaching'])
    check(not moved, 'primary_stop: the deposed primary wrote to its legs after SIGCONT: %s'
          % '; '.join(moved[:6]))
    fo.watch(w, [old], fo.gates_released(w, old, p), bound=60.0)
    flows.check_rows(goagents.sync_cn(w, old), 'primary_stop: %s back as a standby' % old,
                     pending_only)
    c.out['takeover'] = {'old': old, 'new': to.new, 'term': to.term, 'total_s': to.total_s}
    c.out['deposed_leg_writes'] = {k: sum(sum(x.values()) for x in v.values())
                                   for k, v in own.items()}
    recovered(c)
    end(c, 'primary_stop', 'anatt')
    c.save('primary_stop')
    flows.finish(w, None, c.sh)
    return c.out


def snapshot_kill(w):
    """4: a snapshot create; kill -9 of the CN primary inside bdev_lvol_snapshot (timed from the
    request, over slowed leg writes); after the takeover's load the hidden snapshot is whole
    (a snapshot whose one clone is the origin) or absent, every hidden snapshot's is_snapshot
    read; the torn rule then deletes and retakes it."""
    from . import flows_m7
    c = setup(w, alloc=True, wrap='delay')
    r = c.r
    p = r.pool(POOL)
    o = r.volume(p, c.exp.td)
    pc = c.prim
    storm(c, 8)
    flows_m7.tune(w)
    slow_legs(c, True)
    kill = InFlightKill(w, pc, 'bdev_lvol_snapshot', kill_after('bdev_lvol_snapshot', w=w),
                        kind='snapshot_kill', hold='snapshot_suspended', sp=p.id)
    v = flows_m7.create_snapshot(w, p, o, 's1', sync=False)
    c.out['kill'] = converge_cut(c, pc, kill, 'snapshot_kill')
    new = fo.other_cn(w, p)
    held = {}
    c.out['at_load'] = _whole_or_absent(c, _takeover_at_load(c, new, held, 'snapshot_kill'),
                                        held, o, v, 'snapshot_kill')
    fo.come_back(w, pc)
    _snapshots_made(c, 'snapshot_kill')
    flows_m7.assert_snapshots_sound(w, p, 'snapshot_kill')
    recovered(c)
    storm(c)
    end(c, 'snapshot_kill', 'anatt', owners_check=True)
    c.save('snapshot_kill')
    flows.finish(w, None, c.sh)
    return c.out


def _takeover_at_load(c, new, held, what):
    """A takeover by CN new (no kill: the caller made the fault) with new's agent held at its
    store_loaded (tree_at_load: every loaded store's snapshot tree into held). Its Result."""
    w = c.w
    hold = tree_at_load(w, new, POOL, held)
    hold.start()
    try:
        to = fo.takeover(w, POOL, to_cn=new, kill=False, what=what, allow=pending_only)
    finally:
        hold.release()
        hold.join(30.0)
    if hold.error is not None:
        held.setdefault('errors', []).append('the hold at store_loaded: %s' % hold.error)
    return to


def _whole_or_absent(c, to, held, o, v, what):
    """The crash states of a kill inside a snapshot create: the hidden snapshot cb-{v} after the
    load either absent (the origin no clone of it) or whole (is_snapshot, the origin its clone);
    and is_snapshot of every hidden snapshot (is_snapshot_problems). to: the takeover's
    Result (kept in c.out['takeover'])."""
    c.out['takeover'] = {'new': to.new, 'term': to.term}
    check(not held.get('errors'), '%s: the tree at the load: %s' % (what, held.get('errors')))
    trees = held.get('trees') or {}
    check(trees, '%s: the takeover loaded no store (no store_loaded event)' % what)
    out = {'stores': {}}
    for lvs, t in sorted(trees.items()):
        cb, c3o = names.snapshot_lvol(v.id), names.volume_lvol(o.id)
        probs, lone = is_snapshot_problems(t)
        e, eo = t.get(cb), t.get(c3o)
        check(eo is not None, '%s: the origin %s is not in store %s after the load' % (what, c3o,
                                                                                       lvs))
        base = (eo.get('base_snapshot') or '').split('/', 1)[-1]
        if e is None:
            state = 'absent'
            if base and (lvol_of(base) or (None, None))[1] == names.hex16(v.id):
                probs.append('%s is absent, yet the origin names it as its base' % cb)
        else:
            state = 'whole'
            if not e['snapshot'] or base != cb:
                probs.append('%s is partial: is_snapshot %s, clones %s, the origin\'s base %r'
                             % (cb, e['snapshot'], e['clones'], base or None))
        check(not probs, '%s: the store %s after the load: %s' % (what, lvs, '; '.join(probs)))
        out['stores'][lvs] = {'state': state, 'no_clone_is_snapshot': lone}
        log('%s: after the load the hidden snapshot is %s; hidden snapshots with no clone: %s',
            what, state, lone or 'none')
    return out


def _snapshots_made(c, what):
    """Converge rounds until every snapshot volume of the record is made again."""
    r, w = c.r, c.w
    p = r.pool(POOL)
    common.wait_until(lambda: (flows.sync_cns(w, allow=pending_only) and False)
                      or all(model_created(r, p, x) for x in r.pool(p).volumes),
                      120.0, 1.0, '%s: every snapshot volume made again' % what)


def model_created(r, p, v):
    return all(v.created.values())


def merge_kill(w):
    """5: a snapshot delete: s1 of a chain s1, s2 of v1 removed, so its hidden snapshot cb-s1
    merges into its one clone cb-s2; kill -9 of the CN primary inside that bdev_lvol_delete
    (timed from the request, over slowed leg writes); after the takeover's load the state
    inside the merge is read (cb-s1 whole with its clone, or gone; is_snapshot of every hidden
    snapshot); the merge then finishes, and s2's image is the one it had before."""
    from . import flows_m7
    c = setup(w, alloc=True, wrap='delay')
    r = c.r
    p = r.pool(POOL)
    o = r.volume(p, c.exp.td)
    pc = c.prim
    storm(c, 8)
    s1 = flows_m7.create_snapshot(w, p, o, 's1')
    s2 = flows_m7.create_snapshot(w, p, o, 's2')        # a chain: s1's hidden snapshot merges
    img0 = _volume_image(c, s2)
    cb1 = names.snapshot_lvol(s1.id)
    slow_legs(c, True)
    kill = InFlightKill(w, pc, 'bdev_lvol_delete', kill_after('merge', w=w),
                        match=lambda prm: str(prm.get('name', '')).endswith(cb1),
                        kind='merge_kill',
                        gone=names.snapshot_alias(r.cluster, p.id, p.slices[0].id, s1.id))
    r.remove_volume(p, s1.id)
    c.out['kill'] = converge_cut(c, pc, kill, 'merge_kill')
    new = fo.other_cn(w, p)
    held = {}
    to = _takeover_at_load(c, new, held, 'merge_kill')
    c.out['at_load'] = _inside_merge(held, s1, s2, 'merge_kill')
    fo.come_back(w, pc)
    _snapshots_made(c, 'merge_kill')
    lvs = flows.store_name(w, p)
    left = [a for a in flows.clients(w)(c.prim).bdev_lvol_get_lvols(lvs_name=lvs) or ()
            if (a.get('name') or '').split('/', 1)[-1] in (cb1, names.volume_lvol(s1.id))]
    check(not left, 'merge_kill: s1\'s lvols left after the merge: %s' % left)
    flows_m7.assert_snapshots_sound(w, p, 'merge_kill')
    img1 = _volume_image(c, s2)
    check(img1 == img0, 'merge_kill: snapshot s2 reads otherwise after the merge and the crash '
          '(%d of %d blocks differ)' % (sum(1 for a, b in zip(img0, img1) if a != b), len(img0)))
    c.out['takeover'] = {'new': to.new, 'term': to.term}
    recovered(c)
    storm(c)
    end(c, 'merge_kill', 'anatt', owners_check=True)
    c.save('merge_kill')
    flows.finish(w, None, c.sh)
    return c.out


def _inside_merge(held, s1, s2, what):
    """The crash state of a kill inside a merge: right after the load, cb-s1 either gone (the
    merge done: cb-s2 names no base) or still the base of cb-s2 (is_snapshot); and is_snapshot
    of every hidden snapshot (is_snapshot_problems; one with no clone is listed: the GC deletes
    it by name)."""
    check(not held.get('errors'), '%s: the tree at the load: %s' % (what, held.get('errors')))
    trees = held.get('trees') or {}
    check(trees, '%s: the takeover loaded no store (no store_loaded event)' % what)
    out = {'stores': {}}
    cb1, cb2 = names.snapshot_lvol(s1.id), names.snapshot_lvol(s2.id)
    for lvs, t in sorted(trees.items()):
        probs, lone = is_snapshot_problems(t)
        e1, e2 = t.get(cb1), t.get(cb2)
        check(e2 is not None, '%s: %s is not in store %s after the load' % (what, cb2, lvs))
        base = (e2.get('base_snapshot') or '').split('/', 1)[-1]
        if e1 is None:
            state = 'merged'
            if base:
                probs.append('%s is gone, yet %s names base %s' % (cb1, cb2, base))
        elif base == cb1:
            state = 'not merged'
        else:
            state = 'cb-s1 left without its clone'
            if base:
                probs.append('%s names base %s, not %s' % (cb2, base, cb1))
        check(not probs, '%s: the store %s after the load: %s' % (what, lvs, '; '.join(probs)))
        out['stores'][lvs] = {'state': state, 'no_clone_is_snapshot': lone}
        log('%s: after the load the merge is %s; hidden snapshots with no clone: %s', what,
            state, lone or 'none')
    return out


def _volume_image(c, v):
    """Every block's decoded seed of volume v read on the primary (a snapshot volume: its
    stripe or its c3 lvol)."""
    import checker  # noqa: E402  (mirror/test/harness)
    w, r = c.w, c.r
    p = r.pool(POOL)
    v = r.volume(p, v.id)
    cl = flows.clients(w)(c.prim)
    bdev = flows.volume_bdev(w, p, v)
    try:
        return checker.read_blocks(cl, bdev, 0, v.size // BLOCK)
    finally:
        flows.close_bdev(cl, bdev)


def clone_kill(w):
    """6: a clone in mid-hydration (as flows_m10.clone_takeover, decision row 24's
    third check) under a journaled load on its own clusters that runs through the kill; kill -9 of the
    destination's CN primary; the takeover goes on from the lvols' map; then the campaign's
    oracle on the destination pool (the load by the io rule 'anatt', the legs, bsinspect, the
    cluster owners)."""
    from . import flows_m10 as f10
    c10 = f10.setup(w)
    r = c10.r
    # a hydration that lasts past the kill: the destination's clones' HydrateConf (also the
    # pace f10.hold lets go to)
    f10.tune(w, f10.DST, f10.SLOW_BATCH, f10.SLOW_PAUSE_S)
    p1 = r.pool(f10.SRC)
    # made, written and exported by a parked namespace: a transfer names its origin namespace
    v1, seeds, _ns1 = f10.source_volume(w, p1, 'v1', f10.HAS_DATA)
    x = f10.start_transfer(w, p1, v1.id, f10.DST)
    hd, _vcs = f10.has_data(w, p1, v1.id, f10.DST)
    f10.hold(w, f10.DST)
    v, exp = f10.start_clone(w, f10.DST, 'c1', f10.SRC, x, hd)
    io = flows.host_ios(w, exp, sh=c10.sh)
    c = Case(w, c10.t, pool=f10.DST)
    c.sh, c.exp, c.p = c10.sh, exp, r.pool(f10.DST)
    start_load(c, loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name='steady',
                                           offset=f10.LOAD_FIRST * f10.CPB,
                                           num=f10.LOAD_CLUSTERS * f10.CPB))
    out = c.out
    copied = set(f10.HAS_DATA) - set(range(f10.LOAD_FIRST, f10.LOAD_FIRST + f10.LOAD_CLUSTERS))
    quarter = max(1, len(copied) // 4)

    def some():
        flows.sync_cns(w, what='CN converge (hydrating)', allow=f10.allow_clone)
        return len(f10.allocated(f10.lvol_state(w, f10.DST, v.id)) & copied) >= quarter
    f10.hold(w, f10.DST, False)
    common.wait_until(some, 120.0, 0.2, 'a quarter of the clone hydrated')
    # the hold set before the kill keeps the hydrators waiting (the old primary's between two
    # calls; the new one's until the checks below); the load runs on through the kill
    f10.hold(w, f10.DST)
    a_kill = f10.allocated(f10.lvol_state(w, f10.DST, v.id))
    left = len(set(f10.HAS_DATA) - a_kill)
    check(left >= 2, 'set-up: %d has-data clusters left at the kill (want 2 or more to show '
          'the resume from the map)' % left)
    old = c10.prim(f10.DST)
    new = fo.other_cn(w, r.pool(f10.DST))
    m_new = w.agent_mark(new)
    to = fo.takeover(w, f10.DST, to_cn=new, allow=f10.allow_clone)
    out['takeover'] = {'old': old, 'new': to.new, 'term': to.term, 'total_s': to.total_s,
                       'left_at_kill': left}
    st = f10.lvol_state(w, f10.DST, v.id)
    check(all(s['esnap'] and not s['degraded'] for s in st.values()),
          'after the takeover the clone\'s lvols are %s (spike check 3: not degraded)' % st)
    a0 = f10.allocated(st)
    f10.hold(w, f10.DST, False)
    out['detach_s'] = f10.wait_detached(w, f10.DST, v.id)
    fo.come_back(w, old)
    recovered(c)
    targets = f10.hydrate_targets(w, f10.DST, v.id, new, m_new)
    again = sorted(targets & a_kill)
    out['p74'] = {'left_at_kill': left, 'new_call_clusters': len(targets),
                  'allocated_after_takeover': len(f10.allocated(f10.lvol_state(w, f10.DST, v.id))
                                                  - a0)}
    check(not again, 'the new primary hydrated clusters %s again (mapped at the kill)'
          % again)
    check(targets, 'the new primary made no hydrate call (%d clusters were left)' % left)
    f10.check_detached(c10, f10.DST, v.id, f10.HAS_DATA, {}, 'clone_kill')
    for k, seed in sorted(seeds.items()):
        if f10.LOAD_FIRST <= k < f10.LOAD_FIRST + f10.LOAD_CLUSTERS:
            continue
        check(flows.read_back(io, k * f10.CPB + f10.PAT, 1) == [seed],
              'cluster %d after the takeover' % k)
    end(c, 'clone_kill', 'anatt', owners_check=True, quiet_allow=f10.allow_clone)
    f10.end_transfer(w, f10.SRC, x)
    c.save('clone_kill')
    flows.finish(w, c10.kh, c10.sh)
    return out


def replace_kill(w):
    """11: a leg replace (data group 0's last leg to the DN that holds none of the group);
    kill -9 of the CN primary while the copy runs (at its first poll that sees it filling); the
    takeover; the replace then finishes."""
    c = setup(w)
    r = c.r
    p = r.pool(POOL)
    g = p.slices[0].data_groups[0]
    old = g.legs[-1]
    used = {lg.side.dn for lg in g.legs}
    dst = next((d.name for d in r.dns if d.id not in used), None)
    check(dst is not None, 'replace_kill needs a DN outside the group (--dn4)')
    pc = c.prim
    state = {'killed': False}

    def during(_sts):
        if not state['killed']:
            state['killed'] = True
            state['fault'] = faults.kill(w, pc, kind='replace_kill')
            fo.takeover(w, POOL, kill=False, what='replace_kill', allow=pending_only)
            fo.come_back(w, pc)
    legflows.replace_leg(w, p, old, dst, rate=8, during=during, allow=pending_only, exact=False)
    check(state['killed'], 'replace_kill: the copy ended before a poll saw it running: no kill '
          'was made during the replace')
    c.out['replace'] = {'to': dst, 'killed': state['killed']}
    recovered(c)
    end(c, 'replace_kill', 'anatt')
    c.save('replace_kill')
    flows.finish(w, None, c.sh)
    return c.out


replace_kill.world_needs = {'dn4': True}


def growth_kill(w):
    """12: a growth (a data group appended to slice 0); kill -9 of the CN primary right after its
    converge's first growth call is answered; the takeover finishes the growth: the store
    larger and its concat one member more on the new primary."""
    from . import bitmap
    c = setup(w, alloc=True)
    r = c.r
    p = r.pool(POOL)
    pc = c.prim
    n0 = len(p.slices[0].data_groups)
    st0 = flows.store_state(w, p)
    m0 = len(bitmap.concat_layout(flows.clients(w)(pc).get_concat(flows.concat_name(w, p))))
    r.add_data_group(p, p.slices[0])
    flows.sync_dns(w, what='DN converge (growth)')
    grows = ('dnv_concat_append', 'bdev_lvol_grow_lvstore', 'dnv_mirror_create')
    tail = AgentTail(w, pc, lambda rec: rec.get('msg') == 'tgt rpc' and rec.get('method') in
                     grows and not rec.get('error'))
    tail.start()
    th = threading.Thread(target=_converge_quiet, args=(w, pc), daemon=True)
    th.start()
    common.wait_until(lambda: tail.hit is not None or tail.error is not None or
                      not tail.is_alive(), 60.0, TAIL_POLL_S, 'growth_kill: the growth started')
    tail.stop()
    check(tail.hit is not None, 'growth_kill: no growth call in %s\'s log (%s)'
          % (pc, tail.error))
    faults.kill(w, pc, kind='growth_kill')
    c.out['first_growth_call'] = tail.hit[0].get('method')
    th.join(30.0)
    to = fo.takeover(w, POOL, kill=False, what='growth_kill', allow=pending_only)
    fo.come_back(w, pc)
    flows.sync_cns(w, what='CN converge (after the growth\'s takeover)')
    check(len(r.pool(POOL).slices[0].data_groups) == n0 + 1, 'growth_kill: the group count')
    st1 = flows.store_state(w, p)
    lay = bitmap.concat_layout(flows.clients(w)(c.prim).get_concat(flows.concat_name(w, p)))
    check(len(lay) == m0 + 1, 'growth_kill: the concat on %s has %d members, want %d'
          % (c.prim, len(lay), m0 + 1))
    check(st1.total > st0.total, 'growth_kill: the store has %d clusters after the growth, %d '
          'before' % (st1.total, st0.total))
    c.out['growth'] = {'clusters': [st0.total, st1.total], 'members': [m0, len(lay)]}
    recovered(c)
    storm(c)
    c.out['takeover'] = {'new': to.new, 'term': to.term}
    end(c, 'growth_kill', 'anatt')
    c.save('growth_kill')
    flows.finish(w, None, c.sh)
    return c.out


DN_CUT_SAMPLE_S = 0.2       # dn_cut: the cut primary's mirrors read this often through the cut
MSG_DEPOSED = 'cn deposed by the fence watch'   # the CN agent's record of the watch's teardown


def dn_cut(w):
    """9: steady writes; every packet of the pool's DN listeners dropped for longer than the
    lease, which cuts the CN primary from every DN: it is the only node connected to them (the
    standby holds nothing, checked before the cut; the host connects to the CNs; the agents
    talk to their dnv_tgt by its socket). The scenario cuts the DNs' listeners, not the
    primary's address, because it wants every CN cut: no standby can take over while the cut
    primary's lease loss is read. The cut of one CN alone, a standby still reaching the DNs, is
    lab.takeover (d) (flows_m5._takeover_d). Every mirror of the pool on the primary loses its
    lease or freezes: seen in samples of its mirrors through the cut, or frozen by its agent's
    fence watch (which tears the stack down once a lease is lost: its record, and the timeline
    event frozen of the pool). Then a takeover by the standby; counts of the lease losses and
    the leg exclusions seen on the cut primary."""
    c = setup(w)
    r = c.r
    p = r.pool(POOL)
    pc = c.prim
    dns = r.dns_of(p)
    ports = {str(d.port) for d in dns}
    for n in w.cn_names():
        if n == pc:
            continue
        held = sorted(name for name, e in lstatus.nvme_controllers(flows.clients(w)(n)).items()
                      if any(str((x.get('trid') or {}).get('trsvcid')) in ports
                             for x in e.get('ctrlrs') or ()))
        check(not held, 'dn_cut set-up: %s holds controllers to the DNs (%s): the cut of the DN '
              'listeners would cut it too' % (n, held))
    mirrors0 = set(fo.pool_objects(w, pc, p)['mirrors'])
    check(mirrors0, 'dn_cut set-up: the primary %s lists no mirror of the pool' % pc)
    mark = w.agent_mark(pc)
    fw = faults.Firewall.for_world(w)
    for d in dns:
        fw.drop_listener(d.addr, d.port)
    t0 = faults.event(w, 'fault', kind='dn_cut', node=pc)
    hold_s = p.lease_ms / 1000.0 + 5.0
    cl = flows.clients(w)(pc)
    seen, out_legs, first = set(), 0, None
    while True:
        ms = {k: v for k, v in lstatus.mirrors(cl).items() if k in mirrors0}
        for k, m in ms.items():
            if (m.get('lease') or {}).get('held') is False or m.get('state') == 'frozen':
                seen.add(k)
                first = first if first is not None else time.monotonic() - t0
        out_legs = max(out_legs, sum(1 for m in ms.values() for lg in m.get('legs') or ()
                                     if lg.get('state') == 'out'))
        if time.monotonic() - t0 >= hold_s:
            break
        time.sleep(DN_CUT_SAMPLE_S)
    fw.restore()
    deposed = [x for x in w.agent_records(pc, mark) if x.get('msg') == MSG_DEPOSED]
    frozen = [e for e in faults.agent_events(w, pc, mark, sp=p.id) if e['event'] == 'frozen']
    # the teardown freezes the pool's lease group: every mirror of the pool on the node
    lost = set(mirrors0) if deposed and frozen else seen
    c.out['counts'] = {'mirrors': len(mirrors0), 'lease_lost': len(lost), 'seen_lost': len(seen),
                       'first_lost_s': None if first is None else round(first, 3),
                       'deposed_s': round(frozen[0]['mono'] - t0, 3) if frozen else None,
                       'legs_out': out_legs, 'hold_s': hold_s}
    check(lost == mirrors0, 'dn_cut: %d of the cut primary\'s %d mirrors lost their lease in a '
          '%.0f s cut (seen %s; fence watch records %d, frozen events %d)'
          % (len(lost), len(mirrors0), hold_s, sorted(seen), len(deposed), len(frozen)))
    to = fo.takeover(w, POOL, kill=False, what='dn_cut', allow=pending_only)
    fo.watch(w, [pc], fo.no_stack(w, pc, p), bound=120.0)
    flows.check_rows(goagents.sync_cn(w, pc), 'dn_cut: %s back as a standby' % pc,
                     pending_only)
    c.out['takeover'] = {'new': to.new, 'term': to.term}
    recovered(c)
    end(c, 'dn_cut', 'anatt')
    c.save('dn_cut')
    flows.finish(w, None, c.sh)
    return c.out


dn_cut.world_needs = {'addrs': True}


def _fail_md_write(w, p):
    """One write failure armed under every metadata leg of slice 0 at once (the legs' error
    wrappers): the mirror's next metadata write fails on every healthy leg and so fails upward
    to the store (mirror DESIGN 5.2; module test 2), its region left unverified for the next
    read to equalize."""
    md = p.slices[0].md_group
    for lg in md.legs:
        faults_m6.inject(w, p, lg, 'write', 'failure', 1)


def _clear_md(w, p):
    for lg in p.slices[0].md_group.legs:
        faults_m6.inject(w, p, lg, 'clear', 'failure', 0)


class ArmAt:
    """The metadata write failure (_fail_md_write) armed right before CN name's agent sends
    `method`, as close as the agent shows it: hold, the timeline event of the pool right before
    the call (the agent held there while the failure is armed, then let go: snapshot_suspended
    before bdev_lvol_snapshot, snapshot_resumed before bdev_lvol_clone); or after, an AgentTail
    match on the record of the call the agent answers right before it (the merge: the snapshot
    volume's own lvol deleted, then its hidden snapshot merged). The failure is then timed to
    that operation's first metadata write."""

    def __init__(self, w, p, name, method, hold=None, after=None):
        if (hold is None) == (after is None):
            raise ValueError('ArmAt: a hold event or a record to follow, not both')
        self.w, self.p, self.method = w, p, method
        self.fired = None
        self._hold = None
        self._tail = None
        if hold is not None:
            self._hold = faults.EventHold(w, name, hold, self._arm, sp=p.id)
            self._hold.start()
        else:
            self._tail = AgentTail(w, name, lambda rec: after(rec) and (self._arm() or True))
            self._tail.start()

    def _arm(self):
        if self.fired is None:
            _fail_md_write(self.w, self.p)
            self.fired = {'method': self.method, 'mono': round(time.monotonic(), 6)}
        return self.fired

    def close(self):
        if self._hold is not None:
            self._hold.release()
            self._hold.join(10.0)
        if self._tail is not None:
            self._tail.stop()
            self._tail.join(10.0)


def md_failed_up(w, p):
    """(primary, the metadata mirror's failed_up counter there): host IO the mirror failed
    upward (slice 0's)."""
    r = w.record
    pc = flows.prim_name(w, p)
    w.assert_running(pc, 'md_error: the read of the metadata mirror\'s counters')
    mname = names.group_mirror(r.cluster, r.cn(pc).id, p.id, p.slices[0].md_group.id)
    st = flows.clients(w)(pc).get_mirror(mname)
    check(st is not None, 'no metadata mirror %s on %s' % (mname, pc))
    return pc, int((st.get('counters') or {}).get('failed_up') or 0)


MD_OPS = ('bdev_lvol_snapshot', 'bdev_lvol_clone', 'bdev_lvol_delete')


def load_write_failures(c):
    """The steady load's failed writes up to now (its status, or its last counters once
    stopped)."""
    st = c.ld.status() if c.ld.running else c.ld.stats
    return int((st or {}).get('write_failures', 0) or 0)


def md_hit(c, what, before, rmark, f0, a0, l0):
    """One injection's evidence, read on the primary it was armed on (before any reload): the
    metadata mirror's failed_up rose (the write failed upward to the store), and what it hit:
    the store's RPCs answered with an error since rmark, the allocation writer's and the steady
    load's failed writes. TestFail if the failure never happened."""
    w, r = c.w, c.r
    p = r.pool(POOL)
    pc, f1 = md_failed_up(w, p)
    check(pc == before, 'set-up: md_error (%s): the primary changed (%s, then %s) before the '
          'failure was read' % (what, before, pc))
    errs = [(x['method'], (x.get('error') or {}).get('message'))
            for x in faults.agent_rpcs(w, pc, rmark, MD_OPS) if x.get('error')]
    hit = {'failed_up': f1 - f0, 'rpc_errors': errs,
           'alloc_failed': (len(c.aw.failed) - a0) if c.aw is not None else None,
           'load_write_failures': load_write_failures(c) - l0}
    check(f1 > f0, 'md_error (%s): the armed metadata write failure never failed upward (the '
          'metadata mirror\'s failed_up %d before, %d after)' % (what, f0, f1))
    log('md_error (%s): the failed metadata write hit %s', what, hit)
    return hit


def md_error(w):
    """7: an allocation storm and snapshots, with one failed metadata write timed to the store's
    metadata writes of an allocation, of a snapshot create, of the snapshot's clone and of a
    merge (the delete of a snapshot volume in a chain): the write fails upward through the
    metadata mirror (_fail_md_write), and each failure is seen (md_hit: the mirror's failed_up,
    and the operation it hit). A failed snapshot, clone or delete leaves the store suspect in
    the agent (nothing more of the kind runs on it until it is loaded again), so each such
    failure is followed by a takeover (the dirty load of a store that met it), after which the
    snapshot is taken (or its torn copy deleted and taken again) and the merge done; then a
    last takeover (pending rows only: every injection is cleared), and the oracle with the
    snapshot checks and the cluster owners. Before that dirty load the space is not counted: a
    failed insert keeps its claim until a dirty load (fork change 58). The fork's seven recorded
    snapshot and clone failure-path bugs stay unfixed; this scenario injects their errors, and
    what reproduces is fixed (decision row 18)."""
    from . import flows_m7
    c = setup(w, alloc=True, wrap='error')
    r = c.r
    p = r.pool(POOL)
    o = r.volume(p, c.exp.td)
    out = {'reloads': [], 'hits': {}}
    pend = lambda row: row['status'] in ('pending', 'error')     # noqa: E731 - the retries

    def rounds(until, what, n=6):
        """Converge rounds (pending and error rows allowed) until until() or n rounds."""
        for _ in range(n):
            flows.sync_cns(w, fo.live_cns(w), what='CN converge (%s)' % what, allow=pend)
            if until():
                return True
            time.sleep(1.0)
        return until()

    def reload(what):
        """A takeover of the pool (its store loaded again, dirty), the old primary back."""
        old = flows.prim_name(w, r.pool(POOL))
        to = fo.takeover(w, POOL, what='md_error (%s)' % what, allow=pend)
        fo.come_back(w, old)
        out['reloads'].append({'after': what, 'new': to.new, 'term': to.term})

    def made(name):
        x = next((v for v in r.pool(POOL).volumes if v.name == name), None)
        return x is not None and model_created(r, p, x)

    def suspect(since):
        """The primary's agent marked a store suspect since its log's mark (a failed snapshot,
        clone or delete: its "cn store suspect" record): only a load ends it."""
        pc = flows.prim_name(w, r.pool(POOL))
        return any(str(x.get('msg') or '').startswith(MSG_SUSPECT)
                   for x in w.agent_records(pc, since))

    phases = []

    def host_off():
        """The steady load stopped (checked: no violation; its failed IO is this scenario's
        rule) so that no host write takes an armed failure first: after a snapshot, every first
        write to an origin cluster allocates (a copy on write), a metadata write."""
        st = c.ld.stop()
        c.ld.assert_clean(allow_write_failures=True, allow_read_failures=True)
        c.samp.stop()
        phases.append({k: (st or {}).get(k) for k in ('ios', 'writes', 'write_failures')})

    def host_on():
        """The steady load again, on the same journal (appended; end() verifies it whole)."""
        start_load(c, loads.SpdkLoad.for_world(w, c.exp.sp, c.exp.ss, c.exp.nsid,
                                               name='steady%d' % (len(phases) + 1), offset=0,
                                               num=c.exp.blocks // 2, journal=c.ld.journal,
                                               append=True))

    def marks():
        pc, f0 = md_failed_up(w, r.pool(POOL))
        return (pc, w.agent_mark(pc), f0, len(c.aw.failed), load_write_failures(c))

    # (a) an allocation's metadata write (an extent page or the blob's metadata)
    m = marks()
    _fail_md_write(w, p)
    storm(c, 8)
    time.sleep(3.0)
    _clear_md(w, p)
    out['hits']['alloc'] = md_hit(c, 'alloc', *m)
    # (b) the snapshot's own metadata writes (s1: armed right before its bdev_lvol_snapshot is
    # sent, the origin's gate suspended), (c) its clone's (s2: right before bdev_lvol_clone,
    # the host's load stopped: the gate is resumed before the clone)
    for name, method, event in (('s1', 'bdev_lvol_snapshot', 'snapshot_suspended'),
                                ('s2', 'bdev_lvol_clone', 'snapshot_resumed')):
        if method == 'bdev_lvol_clone':
            host_off()
        m = marks()
        flows_m7.create_snapshot(w, p, o, name, sync=False)
        arm = ArmAt(w, p, m[0], method, hold=event)
        try:
            rounds(lambda: made(name) or arm.fired is not None, 'snapshot %s under a failed '
                   'metadata write' % name)
        finally:
            arm.close()
            _clear_md(w, p)
        check(arm.fired is not None, 'md_error: the take of %s never sent %s: nothing was armed'
              % (name, method))
        hit = md_hit(c, 'snapshot %s, armed at %s' % (name, method), *m)
        # no host write takes the failure first (the gate suspended; the load stopped)
        check(any(x[0] == method for x in hit['rpc_errors']), 'md_error (%s): the failed '
              'metadata write did not fail %s: %s' % (name, method, hit))
        out['hits'][name] = dict(hit, at=method)
        if method == 'bdev_lvol_clone':
            host_on()
        if not rounds(lambda: made(name), 'snapshot %s' % name, n=3) or suspect(m[1]):
            reload('snapshot %s' % name)
        common.wait_until(lambda: (flows.sync_cns(w, fo.live_cns(w), allow=pend) and False) or
                          made(name), 120.0, 1.0, 'md_error: snapshot %s made' % name)
    # (d) a merge: s1's delete, with s2 its clone in the chain
    s1 = r.volume(p, 's1')
    s1_lvols = ({names.volume_alias(r.cluster, p.id, x.id, s1.id) for x in p.slices} |
                {names.snapshot_alias(r.cluster, p.id, x.id, s1.id) for x in p.slices})
    host_off()
    m = marks()
    cb1 = names.snapshot_lvol(s1.id)
    c3s1 = names.volume_lvol(s1.id)
    arm = ArmAt(w, p, m[0], 'bdev_lvol_delete', after=tgt_call(
        'bdev_lvol_delete', match=lambda prm: str(prm.get('name', '')).endswith(c3s1)))
    r.remove_volume(p, s1.id)

    def gone():
        """s1's lvols deleted on the primary (the record dropped the volume at once)."""
        cl = flows.clients(w)(flows.prim_name(w, r.pool(POOL)))
        return not s1_lvols & set(lstatus.lvols(cl))
    try:
        rounds(lambda: gone() or arm.fired is not None, 'the merge under a failed metadata '
               'write', n=4)
    finally:
        arm.close()
        _clear_md(w, p)
    check(arm.fired is not None, 'md_error: the merge\'s bdev_lvol_delete of %s was never '
          'sent: nothing was armed' % cb1)
    hit = md_hit(c, 'merge', *m)
    check(any(x[0] == 'bdev_lvol_delete' for x in hit['rpc_errors']), 'md_error (merge): the '
          'failed metadata write did not fail the merge\'s delete: %s' % hit)
    out['hits']['merge'] = dict(hit, at='bdev_lvol_delete')
    host_on()
    if not rounds(gone, 'the merge', n=3) or suspect(m[1]):
        reload('the merge')
    common.wait_until(lambda: (flows.sync_cns(w, fo.live_cns(w), allow=pend) and False) or
                      (gone() and all(model_created(r, p, v) for v in r.pool(POOL).volumes)),
                      120.0, 1.0, 'md_error: every volume made after the failures')
    # the space is not counted before the dirty load (a failed insert's kept claim)
    flows_m7.assert_snapshots_sound(w, p, 'md_error before the last takeover', space=False)
    # the dirty load of the store that met the failures: every injection cleared, so only
    # pending rows
    pc = flows.prim_name(w, r.pool(POOL))
    to = fo.takeover(w, POOL, what='md_error', allow=pending_only)
    fo.come_back(w, pc)
    flows_m7.assert_snapshots_sound(w, p, 'md_error after the takeover')
    out['takeover'] = {'new': to.new, 'term': to.term}
    out['load_phases'] = phases
    c.out['md_error'] = out
    recovered(c)
    storm(c, 4)
    end(c, 'md_error', 'fails', owners_check=True)
    c.save('md_error')
    flows.finish(w, None, c.sh)
    return c.out


SCENARIOS = ('primary_kill', 'all_kill', 'primary_stop', 'snapshot_kill', 'merge_kill',
             'clone_kill', 'md_error', 'dn_kill', 'dn_cut', 'delete_kill', 'replace_kill',
             'growth_kill', 'leg_error')

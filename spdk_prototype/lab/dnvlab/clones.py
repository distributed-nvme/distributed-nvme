# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The CN agent's clones (FEATURE_MAP R23 and R25): what a CN of the destination pool does for a
volume of its pool that the record makes the destination of a clone (model.Record.add_clone),
on the primary only.

  6b source  before any slice's store loads (so that the slices' esnap clones open, not
             degraded, at a takeover in mid-clone): the source's bdev_nvme controller c7 to the
             transfer's NQN, one attach per path (a path to each cntlr of the source pool,
             multipath), with this cntlr's host NQN, ctrlr_loss_timeout_sec -1 (the controller
             stays registered through an outage of the source: stripe DESIGN 15 point 14),
             reconnect_delay_sec 1, fast_io_fail_timeout_sec 1 (SRC_CTRLR_OPTS); over N > 1
             slices the member views cd, view i over the source's bdev (count N, index i, the
             pool's stripe unit, UUID names.view_uuid: the same in every term)
  11 clone   a slice's lvol c3-{td} not made yet: bdev_lvol_clone_bdev {bdev: the source's bdev
             (1 slice) or view i, lvs_name, clone_name}; reported made; an esnap clone whose
             source is missing (degraded: no bdev) is pending, not a base
  hydrate    a thread per pool (Hydrator): per clone not detached, per slice, the has-data
             clusters of the record minus what the slice's lvol maps
             (bdev_lvol_get_allocated_clusters, read again after every call), in calls of
             `batch` clusters (bdev_lvol_hydrate), `pause_s` between calls; -EBUSY, -EIO and
             the like back off and try again (the source's outage: the controller reconnects,
             the destination's gate holds the host's failed reads meanwhile)
  detach     a clone whose slices map every has-data cluster (the final check: detach trusts
             its caller, an early one loses data silently): every gate that can read its lvols
             (gates_reading: its namespaces' and any other on its lvols or stripe) suspended
             (deadline DETACH_DEADLINE_MS, action resume), per slice whose lvol still has a
             parent, with every gate still suspended (the guard window),
             bdev_lvol_detach_parent_bdev {name, parent: the external snapshot F4 names}, the
             gates resumed; reported (clone_detached); then the views and the source go (the
             detach closed the esnap devices that held them)

The hydrator is stopped before a teardown, a release, a re-stack's unload, at a level without
stores and when the CN stops serving the pool as primary (stop_others, before the sweep): a
store unload or an lvol delete during a hydrate call is refused (-EBUSY, fork change 52). A
clone lvol that loaded degraded (its source missing at the load) opens only at a load of the
store: degraded_back() makes the agent re-stack the slice once the source is there. Views and
the source's controller are torn down after the stores (cn.CnAgent._teardown): detaching the
source first would hang its unregister (the lvol module ignores remove events on an esnap bdev).
"""

import errno
import os
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import bitmap, names
from . import rpc as lrpc
import dnv_rpc  # noqa: E402

RpcError = dnv_rpc.RpcError

# the source's controller stays registered through an outage (its bdev, the esnap device, does
# not go), and fails IO after 1 s without a path: a hydrate call then ends -EIO and is tried
# again; a host read of a cluster not copied yet fails up to the destination's gate, which holds
# it (hold on error) for the pool's hold_ms, then fails it (fail_all by hold_deadline) unless a
# converge resumed it; a read whose channel to the source cannot be made while the
# controller resets fails -ENOMEM in the blobstore (fork change 56) and waits in the lvol bdev
# (the bdev layer's NOMEM retries) until it can
SRC_CTRLR_OPTS = {'ctrlr_loss_timeout_sec': -1, 'reconnect_delay_sec': 1,
                  'fast_io_fail_timeout_sec': 1}
# A silent source path (packets dropped, no reset): SPDK's initiator acts on no missed keep-alive
# and the CN has no command timeout (CONTRACTS 4: timeout_us 0), so a hydrate call and the host
# reads of clusters not copied would wait for ever. The hydrate call is the keep-alive's probe:
# one that has no answer within SPDK's keep-alive timeout makes the agent abort its process's
# connections to every path of the source (the agent's conn_reset), so the IO in flight fails
# and the controller reconnects; the hydrate is tried again after HYDRATE_BACKOFF_S, and the
# destination's gate holds the host reads that fail meanwhile (DECISIONS row 73). A batch must
# take far less than this.
SRC_KATO_S = 10.0
HYDRATE_BATCH = 4           # clusters per bdev_lvol_hydrate call (small on the lane)
HYDRATE_PAUSE_S = 0.05      # between two calls
HYDRATE_BACKOFF_S = 1.0     # after a refused or failed call
# the gates' suspend around the detach: the drain and every slice's detach (each a metadata
# write through a mirror whose leg deadline is 2 s by default: model.DEADLINE_MS); a gate that
# reopens at its deadline stops the detach before the next slice (detach())
DETACH_DEADLINE_MS = 10000
VIEW_PRODUCT = 'dnv_stripe_view'
# The lab's clone mutant: DNV_LAB_MUTANT=clone_no_final_check makes the agent
# detach a served clone at once, before its hydration is complete and without the final check
# (lab/tests/unit/test_clones.py FinalCheck catches it on the build host). Unset: the real rule.
MUTANT = os.environ.get('DNV_LAB_MUTANT', '')
NO_FINAL_CHECK = MUTANT == 'clone_no_final_check'


class CloneState:
    """Per agent: the hydrators (sp -> Hydrator) and the options."""

    def __init__(self):
        self.batch = HYDRATE_BATCH
        self.pause_s = HYDRATE_PAUSE_S
        self.hydrators = {}
        self.paused = set()         # sps whose hydration a test holds (flows_m10)


def state(agent):
    st = getattr(agent, 'clone_state', None)
    if st is None:
        st = CloneState()
        agent.clone_state = st
    return st


def configure(agent, batch=None, pause_s=None):
    st = state(agent)
    if batch is not None:
        if not 1 <= int(batch) <= 1024:
            raise ValueError('hydrate batch %r outside 1..1024' % (batch,))
        st.batch = int(batch)
    if pause_s is not None:
        st.pause_s = max(0.0, float(pause_s))


# -- pure helpers ------------------------------------------------------------------------------

def active_level(level):
    """The levels at which a clone hydrates and detaches (readwrite, readonly); from no_clone
    down the hydrator stops and nothing is detached (the sources go after the stores)."""
    return level in ('readwrite', 'readonly')


def clones_of(s):
    """The syncup's clone volumes not detached yet."""
    return [v for v in s.get('volumes') or ()
            if v.get('clone') and not v['clone'].get('detached')]


def subtract(want, have):
    """[start, count] ranges of want not covered by have (both normalized lists). Pure."""
    out = []
    have = bitmap.normalize_ranges(have)
    for a, n in bitmap.normalize_ranges(want):
        cur, end = a, a + n
        for b, m in have:
            if b + m <= cur or b >= end:
                continue
            if b > cur:
                out.append([cur, b - cur])
            cur = max(cur, b + m)
            if cur >= end:
                break
        if cur < end:
            out.append([cur, end - cur])
    return out


def count(ranges):
    return sum(int(n) for _a, n in ranges)


def next_batch(left, batch):
    """(start, n) of the next call over the ranges left: the first range, at most batch
    clusters. Pure."""
    a, n = left[0]
    return int(a), min(int(n), int(batch))


def src_ctrlr(agent, s, v):
    return names.clone_src_ctrlr(agent.cluster, agent.cn, s['sp'], v['id'])


def src_bdev(agent, s, v):
    return names.clone_src_bdev(agent.cluster, agent.cn, s['sp'], v['id'],
                                int(v['clone'].get('nsid') or 1))


def view_name(agent, s, v, i):
    return names.clone_view(agent.cluster, agent.cn, s['sp'], v['id'], i)


def esnap_bdev(agent, s, v, i):
    """The bdev slice i's clone is made over: the source's (1 slice) or view i."""
    n = len(s.get('slices') or ())
    return src_bdev(agent, s, v) if n == 1 else view_name(agent, s, v, i)


def wanted(agent, s):
    """{'ctrlrs': set, 'views': set} the clones of syncup s want on this CN (primary)."""
    out = {'ctrlrs': set(), 'views': set()}
    n = len(s.get('slices') or ())
    for v in clones_of(s):
        out['ctrlrs'].add(src_ctrlr(agent, s, v))
        if n > 1:
            out['views'].update(view_name(agent, s, v, i) for i in range(n))
    return out


def is_view_bdev(b):
    if b.get('product_name') == VIEW_PRODUCT:
        return True
    d = names.parse_dm(b.get('name'))
    return d is not None and d.kind == names.KIND_VIEW


# -- step 6b: the sources and the views --------------------------------------------------------

def _paths_of(entry):
    """{(traddr, trsvcid)} of a bdev_nvme_get_controllers entry's paths."""
    out = set()
    for x in (entry or {}).get('ctrlrs') or ():
        t = x.get('trid') or {}
        out.add((str(t.get('traddr')), str(t.get('trsvcid'))))
    return out


def sources(agent, s, P, rows):
    """Step 6b: every clone's source controller and views in place. {td: True} of the clones
    whose esnap bdevs exist (every slice's)."""
    out = {}
    n = len(s.get('slices') or ())
    for v in clones_of(s):
        cl = v['clone']
        cname = src_ctrlr(agent, s, v)
        bname = src_bdev(agent, s, v)
        have = _paths_of(P.ctrlr(cname))
        for p in cl.get('paths') or ():
            key = (str(p['addr']), str(p['port']))
            if key in have:
                continue
            try:
                agent.c.bdev_nvme_attach_controller(
                    cname, p['addr'], p['port'], cl['nqn'], hostnqn=s['host_nqn'],
                    hostaddr=agent._hostaddr(s), multipath='multipath', **SRC_CTRLR_OPTS)
                rows.ok(cname, 'source path %s:%s %s' % (p['addr'], p['port'], cl['nqn']))
            except RpcError as e:
                # a path whose export is not built (yet) or not reachable: the others serve
                rows.pending(cname, 'source path %s:%s: %s' % (p['addr'], p['port'],
                                                               lrpc.err_text(e)))
        P.ctrlr(cname, refresh=True)
        if P.bdev(bname) is None and P.bdev(bname, refresh=True) is None:
            rows.pending(cname, 'no source bdev %s yet' % bname)
            continue
        ok = True
        if n > 1:
            unit = int(s.get('stripe_unit') or 0) or None
            for i in range(n):
                vname = view_name(agent, s, v, i)
                if P.bdev(vname) is not None or P.bdev(vname, refresh=True) is not None:
                    continue
                try:
                    agent.c.dnv_stripe_view_create(vname, bname, n, i,
                                                   names.view_uuid(agent.cluster, s['sp'],
                                                                   v['id'], i), unit=unit)
                    P.bdev(vname, refresh=True)
                    rows.ok(vname, 'view %d of %d over %s' % (i, n, bname))
                except RpcError as e:
                    rows.error(vname, 'view create: %s' % lrpc.err_text(e))
                    ok = False
        if ok:
            out[v['id']] = True
    return out


def drop_source(agent, s, P, rows, v):
    """The views, then the source's controller (after the detach, or after the stores)."""
    ok = True
    n = len(s.get('slices') or ())
    if n > 1:
        for i in range(n):
            ok = delete_view(agent, view_name(agent, s, v, i), P, rows) and ok
    if ok:
        ok = agent._detach(src_ctrlr(agent, s, v), P, rows)
    return ok


def delete_view(agent, vname, P, rows):
    if P.bdev(vname) is None and P.bdev(vname, refresh=True) is None:
        return True
    try:
        agent.c.dnv_stripe_view_delete(vname)
        rows.ok(vname, 'deleted')
    except RpcError as e:
        if lrpc.is_errno(e, errno.EBUSY):
            rows.pending(vname, 'kept: a clone uses it')
        elif not lrpc.is_not_found(e):
            rows.error(vname, 'delete: %s' % lrpc.err_text(e))
        P.bdev(vname, refresh=True)
        return P.bdev(vname) is None
    P.bdevs.pop(vname, None)
    return True


def teardown(agent, sp, P, rows):
    """After the pool's stores went (cn.CnAgent._teardown): its views, then its clones' source
    controllers. True if none is left."""
    ok = True
    spi = names.id_of(sp)
    for vname in sorted(n for n, b in P.bdevs.items() if is_view_bdev(b)):
        d = names.parse_dm(vname)
        if d is None or d.cluster != names.id_of(agent.cluster) or d.node != \
                names.id_of(agent.cn) or d.ids[0] != spi:
            continue
        ok = delete_view(agent, vname, P, rows) and ok
    for cname in sorted(P.ctrlrs):
        d = names.parse_dm(cname)
        if d is None or d.kind != names.KIND_CLONE_SRC or d.cluster != \
                names.id_of(agent.cluster) or d.node != names.id_of(agent.cn) or d.ids[0] != spi:
            continue
        ok = agent._detach(cname, P, rows) and ok
    return ok


# -- step 11: a slice's clone lvol --------------------------------------------------------------

def make_lvol(agent, s, P, rows, v, slc, lvs, alias):
    """Make slice slc's lvol of clone volume v as an esnap clone of its source bdev or view.
    True once it is made (reported by the caller)."""
    i = int(slc['idx'])
    eb = esnap_bdev(agent, s, v, i)
    if P.bdev(eb) is None and P.bdev(eb, refresh=True) is None:
        rows.pending(alias, 'its source %s is not there' % eb)
        return False
    try:
        agent.c.call('bdev_lvol_clone_bdev', {'bdev': eb, 'lvs_name': lvs,
                                              'clone_name': names.volume_lvol(v['id'])})
    except RpcError as e:
        rows.error(alias, 'bdev_lvol_clone_bdev over %s: %s' % (eb, lrpc.err_text(e)))
        return False
    P.lvols(lvs, refresh=True)
    P.bdev(alias, refresh=True)
    rows.ok(alias, 'created: an esnap clone of %s' % eb)
    return True


def lvol_ok(agent, s, P, rows, v, alias):
    """A clone's lvol that exists: True if it has its bdev (not degraded)."""
    if P.bdev(alias) is None and P.bdev(alias, refresh=True) is None:
        rows.pending(alias, 'degraded: its source is missing (no bdev until it is back and the '
                     'store loads again: degraded_back)')
        return False
    return True


def degraded_back(agent, s, slc, P):
    """[alias] of slice slc's clone lvols that loaded degraded (no bdev: the source was missing
    when the store loaded) and whose source bdev (or view) is there now. The lvol module opens
    such an lvol when its external snapshot's bdev is examined, and the CN examines no new bdev
    (auto-examine off: a host's data is never examined), so only a load of the store opens it:
    the agent re-stacks the slice (cn._restack_begin) and the same pass loads it again."""
    lvs = names.slice_store(agent.cluster, s['sp'], slc['id'])
    if P.store(lvs) is None:
        return []
    lv = P.lvols(lvs) or {}
    out = []
    for v in clones_of(s):
        alias = names.volume_alias(agent.cluster, s['sp'], slc['id'], v['id'])
        if alias not in lv or P.bdev(alias) is not None or \
                P.bdev(alias, refresh=True) is not None:
            continue
        eb = esnap_bdev(agent, s, v, int(slc['idx']))
        if P.bdev(eb) is not None or P.bdev(eb, refresh=True) is not None:
            out.append(alias)
    return out


# -- hydration ---------------------------------------------------------------------------------

class Hydrator:
    """One thread per pool on the primary: hydrates its clones' has-data clusters, slice by
    slice, over its own connection to the target. status[td]: {'state': 'hydrating' |
    'hydrated' | 'waiting', 'left': clusters, 'calls', 'errors', 'last_error'}."""

    def __init__(self, agent, sp):
        self.agent = agent
        self.sp = sp
        self.lock = threading.Lock()
        self.jobs = {}              # td -> [(alias, [[start, count], ...]), ...]
        self.paths = {}             # td -> [(addr, port), ...] of its source
        self.status = {}
        self.stop_ev = threading.Event()
        self.thread = None
        self.calls = 0

    def set_jobs(self, jobs, paths=None):
        """jobs: {td: [(alias, has-data ranges)]}; paths: {td: [(addr, port)]} of each clone's
        source (the paths a silent source's reset aborts)."""
        with self.lock:
            self.jobs = {td: list(sl) for td, sl in jobs.items()}
            self.paths = {td: list(x) for td, x in (paths or {}).items()}
            for td in list(self.status):
                if td not in self.jobs:
                    del self.status[td]
            for td in self.jobs:
                self.status.setdefault(td, {'state': 'hydrating', 'left': None, 'calls': 0,
                                            'errors': 0, 'last_error': None})

    def forget(self, td):
        with self.lock:
            self.jobs.pop(td, None)
            self.status.pop(td, None)

    def alive(self):
        return self.thread is not None and self.thread.is_alive()

    def start(self):
        if self.alive():
            return
        self.stop_ev.clear()
        self.thread = threading.Thread(target=self._run, name='hydrate-%s' % self.sp,
                                       daemon=True)
        self.thread.start()

    def stop(self, timeout=120.0):
        """Ask the thread to stop and wait for its call in flight to end."""
        self.stop_ev.set()
        t = self.thread
        if t is not None:
            t.join(timeout)
        return t is None or not t.is_alive()

    def _run(self):
        st = state(self.agent)
        c = self.agent.c.twin()
        c.timeout = SRC_KATO_S          # the hydrate call is the source's keep-alive probe
        try:
            while not self.stop_ev.is_set():
                if self.sp in st.paused:
                    self.stop_ev.wait(0.2)
                    continue
                with self.lock:
                    jobs = {td: list(sl) for td, sl in self.jobs.items()}
                did = False
                for td, sl in sorted(jobs.items()):
                    if self.stop_ev.is_set():
                        break
                    try:
                        did = self._one(c, td, sl, st) or did
                    except Exception as e:  # noqa: BLE001 - a lost connection: back off
                        self._error(td, '-', 'connection', e)
                if not did:
                    self.stop_ev.wait(0.2)
        finally:
            c.close()

    def _set(self, td, **kw):
        with self.lock:
            if td in self.status:
                self.status[td].update(kw)

    def _one(self, c, td, sl, st):
        """One call for clone td (the first slice with clusters left). True if a call ran."""
        left_all = 0
        for alias, want in sl:
            try:
                ac = bitmap.allocated_clusters(c, alias)
            except RpcError as e:
                self._error(td, alias, 'allocated clusters', e)
                return False
            if ac.external is None:
                continue            # detached already (a detach cut short): nothing to copy
            have = ac.ranges
            left = subtract(want, have)
            left_all += count(left)
            if not left:
                continue
            a, n = next_batch(left, st.batch)
            try:
                c.bdev_lvol_hydrate(alias, a, n)
            except TimeoutError as e:
                self._silent(c, td, alias, a, n, have, e)
                return False
            except RpcError as e:
                self._error(td, alias, 'hydrate [%d, +%d)' % (a, n), e)
                return False
            self.calls += 1
            with self.lock:
                x = self.status.get(td)
                if x is not None:
                    x['calls'] += 1
                    x['state'] = 'hydrating'
                    x['left'] = left_all
            self.stop_ev.wait(st.pause_s)
            return True
        self._set(td, state='hydrated', left=0)
        return False

    def _silent(self, c, td, alias, a, n, have, e):
        """A hydrate call with no answer within SRC_KATO_S. If the lvol maps a cluster of the
        call's range it did not map before (the source answers, slowly: a large batch), no
        reset: the back-off of _error (the next call is refused -EBUSY until this one ends).
        Else the source's path is silent: abort this CN's connections to every path of td's
        source (the agent's conn_reset), then the back-off."""
        try:
            now = bitmap.allocated_clusters(c, alias).ranges
            moved = count(subtract(subtract(now, have), subtract(now, [[a, n]])))
        except Exception:  # noqa: BLE001 - unknown: taken as no progress
            moved = 0
        if moved:
            self.agent._event(self.sp, 'source_slow', td=td, alias=alias, start=a, num=n,
                              mapped=moved, after_s=SRC_KATO_S)
            self._error(td, alias, 'hydrate [%d, +%d): slow source (%d mapped in %.0f s)'
                        % (a, n, moved, SRC_KATO_S), e)
            return
        with self.lock:
            paths = list(self.paths.get(td) or ())
        reset, failed = [], []
        fn = getattr(self.agent, 'conn_reset', None)
        for addr, port in paths:
            if fn is None:
                failed.append('%s:%s (no conn_reset)' % (addr, port))
                continue
            try:
                x = fn(addr, port) or {}
                reset.append({'addr': addr, 'port': port, 'ports': x.get('ports')})
            except Exception as ex:  # noqa: BLE001 - recorded; the next call tries again
                failed.append('%s:%s (%s)' % (addr, port, ex))
        self.agent._event(self.sp, 'source_reset', td=td, alias=alias, reset=reset,
                          failed=failed, after_s=SRC_KATO_S)
        self.agent.log('%s: clone %s: hydrate [%d, +%d) of %s had no answer in %.0f s: the '
                       'source path is silent; %d connections reset%s', self.agent.name, td, a,
                       n, alias, SRC_KATO_S, len(reset),
                       ' (failed: %s)' % '; '.join(failed) if failed else '')
        self._error(td, alias, 'hydrate [%d, +%d): silent source' % (a, n), e)

    def _error(self, td, alias, what, e):
        with self.lock:
            x = self.status.get(td)
            if x is not None:
                x['errors'] += 1
                x['state'] = 'waiting'
                x['last_error'] = '%s %s: %s' % (alias, what, lrpc.err_text(e))
        self.stop_ev.wait(HYDRATE_BACKOFF_S)


def stop(agent, sp=None):
    """Stop the hydrator of pool sp (every pool's with None); True if every one stopped."""
    st = state(agent)
    ok = True
    for key in list(st.hydrators):
        if sp is not None and key != sp:
            continue
        h = st.hydrators.pop(key)
        ok = h.stop() and ok
    return ok


def stop_others(agent, keep):
    """Stop the hydrators of every pool not in keep (the sps this CN serves as primary)."""
    for sp in [x for x in list(state(agent).hydrators) if x not in keep]:
        stop(agent, sp)


def jobs_of(agent, s, v):
    """[(alias, has-data ranges)] of clone v's slices."""
    out = []
    hd = (v['clone'].get('has_data') or {})
    for slc in s.get('slices') or ():
        alias = names.volume_alias(agent.cluster, s['sp'], slc['id'], v['id'])
        out.append((alias, bitmap.normalize_ranges(hd.get(str(int(slc['idx']))) or ())))
    return out


def converge(agent, s, P, rows, bases):
    """After step 12 on the primary: the hydrator over the clones that are served (a base),
    and the detach of those it finished. Returns the tds detached in this pass."""
    st = state(agent)
    sp = s['sp']
    served = [v for v in clones_of(s) if v['id'] in bases]
    for v in [v for v in served if v['clone'].get('has_data') is None]:
        rows.pending('clone %s' % v['id'], 'served; its has-data clusters are not known yet: '
                     'nothing hydrated')
    served = [v for v in served if v['clone'].get('has_data') is not None]
    h = st.hydrators.get(sp)
    if not served:
        if h is not None:
            stop(agent, sp)
        return []
    if h is None:
        h = Hydrator(agent, sp)
        st.hydrators[sp] = h
    h.set_jobs({v['id']: jobs_of(agent, s, v) for v in served},
               paths={v['id']: [(p['addr'], int(p['port']))
                                for p in v['clone'].get('paths') or ()] for v in served})
    h.start()
    out = []
    for v in served:
        td = v['id']
        with h.lock:
            x = dict(h.status.get(td) or {})
        obj = 'clone %s' % td
        if x.get('state') != 'hydrated' and not NO_FINAL_CHECK:
            rows.pending(obj, 'hydrating: %s clusters left, %d calls, %d errors%s'
                         % ('?' if x.get('left') is None else x.get('left'), x.get('calls', 0),
                            x.get('errors', 0), '; last: %s' % x['last_error']
                            if x.get('last_error') else ''))
            continue
        h.forget(td)
        if detach(agent, s, P, rows, v):
            out.append(td)
            agent._report(sp, 'clone_detached', td)
            agent._event(sp, 'clone_detached', td=td)
            drop_source(agent, s, P, rows, v)
    return out


def final_check(agent, s, v):
    """(problems, {alias: external snapshot}) of clone v: every has-data cluster of each slice
    mapped by its lvol (bdev_lvol_get_allocated_clusters, every page)."""
    probs, esnaps = [], {}
    for alias, want in jobs_of(agent, s, v):
        try:
            ac = bitmap.allocated_clusters(agent.c, alias)
        except RpcError as e:
            probs.append('%s: %s' % (alias, lrpc.err_text(e)))
            continue
        if ac.external is None:
            # detached already (a detach cut short, or one whose report was lost): its has-data
            # clusters were all mapped at the detach, and a later host discard may unmap one
            continue
        miss = subtract(want, ac.ranges)
        if miss:
            probs.append('%s does not map %d has-data clusters (%s ...)'
                         % (alias, count(miss), miss[:3]))
        esnaps[alias] = ac.external
    return probs, esnaps


def gates_reading(agent, s, P, td):
    """The gates that can read volume td's lvols (DECISIONS row 71): its namespaces', and every
    other gate of the target whose base (or closed base) is td's lvol in a slice or its stripe:
    a namespace the record dropped and the sweep has not released yet (the snapshot barrier's
    rule, snapshots._origin_gates). A transfer of a volume that still hydrates is refused by the
    record."""
    from . import snapshots
    slices = list(s.get('slices') or ())
    stores = {x['id']: names.slice_store(agent.cluster, s['sp'], x['id']) for x in slices}
    return snapshots._origin_gates(agent, s, P, td, stores, slices)


def detach(agent, s, P, rows, v):
    """The final check, then the detach of every slice under the gates' suspend. True once
    every slice's lvol is a thin lvol without a parent."""
    td = v['id']
    obj = 'clone %s' % td
    probs, esnaps = final_check(agent, s, v)
    if NO_FINAL_CHECK:
        probs = []          # the mutant (MUTANT): no final check
    if probs:
        rows.error(obj, 'not detached, the final check failed: %s' % '; '.join(probs))
        return False
    gates = []
    for gname in gates_reading(agent, s, P, td):
        g = P.gate(gname, refresh=True)
        if g is not None and g.get('state') in ('active', 'held'):
            try:
                agent.c.dnv_gate_suspend(gname, DETACH_DEADLINE_MS, 'resume')
                gates.append(gname)
            except RpcError as e:
                rows.error(gname, 'suspend for the detach: %s' % lrpc.err_text(e))
                for x in gates:
                    _resume(agent, x, P, rows)
                return False
    ok = True
    try:
        for alias, parent in sorted(esnaps.items()):
            # the guard window: a gate whose suspend reached its deadline passes host IO again,
            # and a read of a hole in flight when the blob freezes would still use the channel
            # the detach destroys: stop, and detach the rest in a later pass
            reopened = [g for g in gates if (P.gate(g, refresh=True) or {}).get('state') !=
                        'suspended']
            if reopened:
                rows.pending(obj, 'detach stopped before %s: gates %s no longer suspended (their '
                             'deadline); the rest in a later pass' % (alias, ', '.join(reopened)))
                ok = False
                break
            try:
                agent.c.bdev_lvol_detach_parent_bdev(alias, parent or None)
                rows.ok(alias, 'detached from %s' % parent)
            except RpcError as e:
                rows.error(alias, 'detach: %s' % lrpc.err_text(e))
                ok = False
                break
    finally:
        for gname in gates:
            _resume(agent, gname, P, rows)
    if ok:
        rows.ok(obj, 'detached (%d slices, gates %s suspended around it)'
                % (len(esnaps), ', '.join(gates) or 'none'))
    return ok


def _resume(agent, gname, P, rows):
    try:
        agent.c.dnv_gate_resume(gname)
    except RpcError as e:
        g = P.gate(gname, refresh=True)
        if (g or {}).get('state') != 'active':
            rows.error(gname, 'resume after the detach: %s' % lrpc.err_text(e))
    P.gate(gname, refresh=True)

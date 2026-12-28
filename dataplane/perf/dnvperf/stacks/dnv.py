# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Stack 3: the dnv stack, each cost switched, brought up by the lab on the Go agents.

The processes as the lab's failover, leg-operation and snapshot cases start them
(extended.start_world: the timer rule against the kernel host's IO timeout, the CNs with
dup_host_policy restrict_per_listener, read back; then flows.start_world: each node's dnv_tgt
with its role's start-up config and its Go agents, dnv-agent-test dn per DN and cn per CN, which
the lab's scripted worker drives over gRPC), without the lab's host process (perf/README.md,
working choice 22); flows.start_world alone when the lab lacks the failover capability.
Zero-on-allocate on (the CN role's start-up config; the CN agent refuses a dnv_tgt without it,
and a pool's every slice has its metadata group: a case of the matrix that turns either off has
every row n/a, extended.layout_reason), the World's --slices the case's. Then flows.create_pool (legs on the first DNs, the layout's data size split
over the slices, cluster_size, md_inline; several slices through extended.create_pool_slices: the
pool's stripe unit then must be a whole number of clusters, extended.stripe_problem, or the bring-up
stops), then the volume (at several slices a thin lvol per slice under the volume's dnv_stripe,
which the CN agent makes):

  gate      flows.export_volume: the record's subsystem (hosts: the lab's two and the kit's
            spdk_nvme_perf host), the volume, a namespace (a gate on every cntlr, ANA; over
            several slices the gate's base is the stripe)
  no gate   flows.create_volume only (no namespace, so no gate); the kit exports the volume in a
            subsystem of its own on the primary (model dnvperf, which the CN agent's sweep leaves
            alone) and deletes it before the teardown: the volume's lvol alias at one slice, its
            stripe over several (extended.volume_bdev)

The hosts connect to the primary's listener only (x_failover and x_resync, whose takeover by the
standby goes on under the host's writes: through every cntlr).

Extended operations through extended.py, each the lab's own (each "n/a: needs M<k>" when the lab
lacks it): the snapshot (the lab's create_snapshot of v0 behind the agent's barrier, deleted after
its measurement), the degraded mirror (the lab's fail_leg of data group 0's last leg by RPC, held,
then readd), the rebuild and replace_leg (the lab's replace_leg of that leg by a new one on the
last DN that holds none of the group, dn4 first, rate unlimited or capped; the copy timed from the
agent's dnv_mirror_replace_leg to the new leg healthy, its MiB from the fill's copied regions; each
replace_leg level then moves the leg back onto its DN, untimed), the resync (the lab's takeover by
the first standby as x_failover runs it, the seconds from the new primary's start of the mirrors
to every mirror in sync), the planned handover and the takeover (the lab's, the killed CN back as
a standby, then the kernel host's paths as the roles want, a path the kernel deleted ctrl_loss_tmo
after its CN's kill connected again first). A layout that cannot give an operation what it needs
(a second leg to fail, a DN outside the group) gets the rows n/a with the reason. The store's
dirty load inside a takeover of the same cntlr (x_unclean) uses the base flows' own steps
(flows.restart_cn: the CN machine killed and started again; promote, the worker's fence round,
the converge, the term served). After each failover and in each x_unclean load the store's
metadata pages are checked against the lab's sizes at the ratio (md_pages), and x_unclean's dirty
load against the batched scan's log lines (as the failovers' in extended.py).

The hazard case (x_stale_read) starts the processes as up() does, the kernel host first, with no
pool (start_host); each part gets a fresh pool made as up() makes p1, named stale<part>, with the
lease the lab's hazard step wants of it (part_pool: extended.stale_read_lease, 15 s for parts 1
and 1n, set as the World's lease before the pool is made, as x_unclean sets the ratio), then the
part (stale_read: extended.stale_read, the lab's hazard.run_part, which connects the kernel host
to the new primary only), then, once the runner verified the volume through it, the host off the
pool and the pool deleted (part_done).

Teardown: the kit's subsystem, then flows.finish (every pool sound, the model, everything
deleted, nothing of the case left on any node, every DN store all free), then each drive's own
store deleted (common.Stack.drop_dn_stores). A drive's store of an earlier run is deleted before
the first pool (common.Stack.clear_stale_stores: up(), start_only()).
"""

import time

from .. import PERF_HOST_NQN
from .. import extended
from .common import Export, Stack, export_bdev, kit_left, kit_nqn, unexport, wait_queues

MiB = 1 << 20
POOL = 'p1'
VOL = 'v0'
# the blobstore's line of a dirty load (unclean_load.RECOVERY_LINE, the lab's
# inspect.RECOVERY_TEXT; unit tests pin both)
RECOVERY_LINE = extended.RECOVERY_LINE


class DnvStack(Stack):
    stack = 'dnv'

    def __init__(self, rc, case, layout=None, sub=None, host=False, both_paths=False):
        Stack.__init__(self, rc, case, layout, sub)
        self.with_host = host
        self.both_paths = both_paths
        self.kit_nqn = None
        self.exp = None
        self.snaps = []
        self.takes = {}
        self.ext = {}
        self.failed = None
        self.start_info = None
        self.queues = None
        self.pool = None
        self.default_lease_ms = None

    def start_processes(self, w, kh=None):
        """The World's processes (the module's docstring); start_info says how."""
        from dnvlab import flows
        if extended.na('failover'):
            flows.start_world(w, host=self.with_host)
            self.start_info = {'start': 'flows.start_world (M4: M5 not joined)'}
        else:
            self.start_info = extended.start_world(w, kh, host=self.with_host)
        return self.start_info

    def up(self):
        from dnvlab import flows, names
        cfg = self.cfg
        legs, slices = int(cfg['legs']), int(cfg['slices'])
        w = self.make_world(cn_zero_on_allocate=bool(cfg['zoa']), slices=slices, legs=legs,
                            data_mib=self.data_mib())
        # the kernel host first, as flows_m5.setup: the timer rule reads its IO timeout
        self.start_processes(w, self.kernel_host())
        self.clear_stale_stores()
        kw = dict(legs=legs, data_mib=self.data_mib(), dns=self.leg_dns(legs),
                  cluster_size=int(cfg['cluster']), md_inline=bool(cfg['md_inline']))
        if slices > 1:
            self.created = extended.create_pool_slices(w, POOL, slices, **kw)
        else:
            self.created = flows.create_pool(w, POOL, **kw)
        p = w.record.pool(POOL)
        self.pool = p
        self.primary = flows.prim_name(w, p)
        if slices > 1:
            why = extended.stripe_problem(p.stripe_unit, int(cfg['cluster']))
            if why:
                raise RuntimeError('%s: %s' % (self.case.name, why))
        addr, port = w.listen(self.primary)
        if cfg['gate']:
            exp = flows.export_volume(w, p, VOL, self.volume_mib(),
                                      hosts=list(flows.LAB_HOSTS) + [PERF_HOST_NQN])
            self.exp = exp
            nqn, nsid = exp.nqn, exp.nsid
        else:
            v = flows.create_volume(w, p, VOL, self.volume_mib())
            if slices > 1:
                bdev = extended.volume_bdev(w, p, v)
            else:
                bdev = names.volume_alias(w.c, p.id, p.slices[0].id, v.id)
            self.kit_nqn = kit_nqn(self.case.name)
            export_bdev(w.client(self.primary), self.kit_nqn, bdev, addr, port)
            nqn, nsid = self.kit_nqn, 1
        self.export = Export(nqn, addr, port, nsid, self.volume_mib() * MiB, int(cfg['cluster']))
        return self.export

    def start_only(self):
        """The processes and agents with no pool (x_unclean makes its own pools)."""
        w = self.make_world(cn_zero_on_allocate=True, legs=1)
        self.start_processes(w)
        self.clear_stale_stores()
        self.primary = self.cn_names()[0]

    def start_host(self):
        """x_stale_read: the processes as up() starts them, the kernel host first (the timer
        rule reads its IO timeout), and no pool (part_pool makes one per part); the World's
        lease of a new pool kept in default_lease_ms."""
        cfg = self.cfg
        w = self.make_world(cn_zero_on_allocate=bool(cfg['zoa']), slices=1,
                            legs=int(cfg['legs']), data_mib=self.data_mib())
        self.start_processes(w, self.kernel_host())
        self.clear_stale_stores()
        self.primary = self.cn_names()[0]
        self.default_lease_ms = int(w.args.lease_ms)
        return self.start_info

    def part_pool(self, part):
        """x_stale_read: part's pool, stale<part>, made as up() makes p1 (the case's legs on the
        first DNs, the layout's data size, the case's cluster, its volume served as a namespace
        through the gate) with the lease the lab's hazard step wants of it
        (extended.stale_read_lease, the World's lease set before the pool is made; the default
        when it wants none). The Export at its primary."""
        from dnvlab import flows
        w, cfg = self.w, self.cfg
        lease = extended.stale_read_lease(part)
        w.args.lease_ms = int(lease) if lease else self.default_lease_ms
        legs = int(cfg['legs'])
        name = 'stale' + part
        flows.create_pool(w, name, legs=legs, data_mib=self.data_mib(), dns=self.leg_dns(legs),
                          cluster_size=int(cfg['cluster']), md_inline=bool(cfg['md_inline']))
        p = w.record.pool(name)
        self.pool = p
        self.primary = flows.prim_name(w, p)
        self.exp = flows.export_volume(w, p, VOL, self.volume_mib(),
                                       hosts=list(flows.LAB_HOSTS) + [PERF_HOST_NQN])
        return self.export_at(self.primary)

    def export_at(self, cn_name):
        """The Export of the part's namespace at CN cn_name's listener."""
        addr, port = self.w.listen(cn_name)
        self.export = Export(self.exp.nqn, addr, port, self.exp.nsid, self.volume_mib() * MiB,
                             int(self.cfg['cluster']))
        return self.export

    def stale_read(self, part, lba, connect_extra=()):
        """One part of the hazard case on the part's pool (extended.stale_read: the lab's
        hazard.run_part, with the kernel host); its record. The primary is then the part's new
        one."""
        rec = extended.stale_read(self.w, self.pool, part, self.kernel_host(), lba,
                                  connect_extra)
        self.primary = rec['new']
        return rec

    def part_done(self):
        """After a part (and its verify): the kernel host off the part's pool (its subsystem
        disconnected, the head gone), the pool deleted (flows.delete_pool: its namespace,
        volume and subsystem first)."""
        from dnvlab import flows
        if self.kh is not None and self.exp is not None:
            self.kh.disconnect(self.exp.nqn, check=True)
            self.kh.wait_no_head(self.exp.nqn, self.exp.nsid)
        flows.delete_pool(self.w, self.pool)
        self.pool, self.exp, self.export = None, None, None

    def connect(self, kh, exp, queues, timeout=60.0):
        self.queues = queues
        if not self.both_paths or self.kit_nqn:
            return Stack.connect(self, kh, exp, queues, timeout)
        from dnvlab import flows
        r = self.w.record
        p = r.pool(POOL)
        kh.connect_pool(r, p, ss=self.exp.ss, extra=['--nr-io-queues=%d' % queues])
        h = kh.wait_head(exp.nqn, exp.nsid, timeout, size=exp.size, paths=len(p.cntlrs))
        kh.wait_ana(exp.nqn, exp.nsid, flows.ana_want(self.w, p), timeout)
        self.timings['queues_wait_s'] = wait_queues(h)
        return h['dev']

    def paths_back(self, p):
        """Every cntlr's path at the kernel host (both_paths) again: a CN's controller that the
        kernel deleted, ctrl_loss_tmo after its CN was killed (the lab's host.CTRL_LOSS_TMO, 600
        s: a takeover's re-adds and resync, which the kit waits for up to an hour,
        extended.RESYNC_WAIT_S, may outlast it), connected again as connect() made it, once the
        CN is back. The CN names connected again."""
        r = self.w.record
        gone = []
        for ct in p.cntlrs:
            c = r.cn(ct.cn)
            have = self.kh.ctrl_at(self.exp.nqn, c.addr, c.port)
            if have is None or have.get('state') == 'deleting':
                gone.append(c.name)
        if gone:
            self.kh.connect_pool(r, p, ss=self.exp.ss, cns=gone,
                                 extra=['--nr-io-queues=%d' % self.queues])
        return gone

    def roles(self):
        out = {n: 'cn' for n in self.cn_names()}
        out.update({n: 'dn' for n in self.dn_names()})
        if self.with_host:
            out['host'] = 'host'
        return out

    def store_ok(self):
        """The pool-sound predicate's problems of the stack's pool (p1; x_stale_read's part
        pool while it stands)."""
        from dnvlab import status as lstatus
        pool = getattr(self, 'pool', None)
        return lstatus.pool_sound(self.w, pool if pool is not None else POOL)

    def usage(self):
        """{used, total} clusters of the slice store (fill levels); over several slices every
        slice store's, summed (extended.slice_usage)."""
        from dnvlab import flows
        if len(self.w.record.pool(POOL).slices) > 1:
            u = extended.slice_usage(self.w, POOL)
            return {'used': u['used'], 'total': u['total']}
        st = flows.store_state(self.w, POOL)
        return {'used': st.total - st.free, 'total': st.total}

    # -- extended (extended.py: the lab's failover, leg and snapshot flows) ------------------

    def snapshot(self, name):
        """A snapshot volume of v0 behind the agent's barrier (extended.snapshot: the lab's
        create_snapshot); the take's own figures in takes[name]."""
        why = extended.na('snapshots')
        if why:
            return why
        self.takes[name] = extended.snapshot(self.w, POOL, VOL, name)
        self.snaps.append(name)
        return None

    def take_info(self, name):
        return self.takes.get(name)

    def delete_snapshot(self, name):
        from dnvlab import flows
        flows.delete_volume(self.w, POOL, name)
        self.snaps.remove(name)
        return None

    def _group(self):
        r = self.w.record
        p = r.pool(POOL)
        return p, p.slices[0].data_groups[0]

    def degrade(self):
        """Data group 0's last leg failed by RPC and held (extended.degrade: legflows.fail_leg),
        re-added by undegrade() (legflows.readd)."""
        why = extended.na('legs')
        if why:
            return why
        p, g = self._group()
        if len(g.legs) < 2:
            return ('n/a: data group 0 has %d leg: failing it would leave the mirror without a '
                    'healthy leg' % len(g.legs))
        lg = g.legs[-1]
        self.failed = extended.degrade(self.w, p, lg)
        self.failed_leg = lg.id
        self.ext['degraded'] = {'fail': self.failed}
        return None

    def undegrade(self):
        """The held leg released and re-added (extended.undegrade: legflows.readd, then the lab's
        checks of the fill, extended.op_problems): ext["degraded"]["readd"] (the fills) and
        ["problems"] (what did not hold; the runner makes them the case's)."""
        p, _g = self._group()
        lg = self.w.record.leg(p, self.failed_leg)
        out = extended.undegrade(self.w, p, lg)
        d = self.ext.setdefault('degraded', {})
        d['readd'] = out['fills']
        d['problems'] = out['problems']
        self.failed = None
        return None

    def spare_dns(self, g):
        """The layout's DNs that hold no leg of group g, in name order (a replace takes the
        last: the layout's rebuild target, dn4, when it is free)."""
        r = self.w.record
        held = {r.dn(x.side.dn).name for x in g.legs}
        return [d for d in self.dn_names() if d not in held]

    def rebuild(self, rate_mib_s=None, during=None):
        """Data group 0's last leg replaced by a new leg on the last DN of the layout that holds
        none of the group (the layout's rebuild target dn4 first; extended.replace:
        legflows.replace_leg), rate unlimited or capped; during() (a host load) when the copy
        starts. {seconds (the copy), end_mono, mib, mib_s, regions, mode, op_s, rate_cap_mib_s, to,
        during, ...}."""
        why = extended.na('legs')
        if why:
            return why
        p, g = self._group()
        free = self.spare_dns(g)
        if not free:
            return ('n/a: every DN of the layout (%s) holds a leg of data group 0: a replace '
                    'needs a DN outside the group' % ', '.join(self.dn_names()))
        res = extended.replace(self.w, p, g.legs[-1], free[-1], rate=rate_mib_s, on_copy=during)
        res['during'] = res.pop('load', None)
        return res

    def replace_leg(self):
        """replace_leg at a fill level (dnv_base): data group 0's last leg moved to the last
        free DN (rebuild(): the timed replace, the layout's rebuild target dn4 first), then
        moved back, untimed, onto the DN it came from, so that the case's later points run on
        the legs every one-switch variant runs on (dn1 and dn2), not on the replace's target
        (perf/README.md, working choice 14). {the replace's figures (rebuild), usage, back (the
        move back: to, seconds, op_s, mib, mode, problems), problems (both moves')}."""
        p, g = self._group()
        lg = g.legs[-1]
        home = self.w.record.dn(lg.side.dn).name
        res = self.rebuild()
        if not isinstance(res, dict):
            return res
        res['usage'] = self.usage()
        p, g = self._group()
        moved = [x for x in g.legs if self.w.record.dn(x.side.dn).name == res['to']]
        if len(moved) != 1:
            raise RuntimeError('replace_leg: data group 0 has %d leg(s) on %s after the replace, '
                               'want 1 (the leg to move back onto %s)'
                               % (len(moved), res['to'], home))
        back = extended.replace(self.w, p, moved[0], home)
        res['back'] = {k: back.get(k) for k in ('to', 'seconds', 'op_s', 'mib', 'mode',
                                                'problems')}
        res['problems'] = list(res.get('problems') or []) + list(back.get('problems') or [])
        return res

    def resync(self, during=None):
        """during() (a host load), then a takeover by the first standby and its resync
        (extended.resync: the lab's takeover, the out legs re-added, the resync waited for, the
        killed CN back as a standby), then the kernel host's paths (host_paths: both_paths, as
        x_failover): {seconds (the resync, from the new primary's start of the mirrors to every
        mirror in sync), from_kill_s, takeover_s, compared_regions, copied_regions,
        equalized_regions, problems (the takeover's checks), during, ...}."""
        why = extended.na('failover')
        if why:
            return why
        p = self.w.record.pool(POOL)
        bg = during() if during is not None else None
        res = extended.resync(self.w, p)
        self.primary = res['new']
        self.host_paths(p, res)
        res['during'] = bg
        return res

    def failover(self, kind):
        """A planned handover or a takeover (extended.handover, extended.takeover: the lab's
        failover flows; after a takeover the killed CN back as a standby), then the kernel host's
        paths as the pool's roles want (flows_m5's wait_ana), a path the kernel dropped connected
        again first (paths_back): the failover's summary, paths_connected_again, host_paths_s."""
        why = extended.na('failover')
        if why:
            return why
        p = self.w.record.pool(POOL)
        if kind == 'handover':
            res = extended.handover(self.w, p)
        else:
            res = extended.takeover(self.w, p)
        self.primary = res['new']
        # the store the new primary loaded has the pages the World's ratio gives the pool (the
        # lab's default, sizes.MD_RATIO)
        pages = self.md_pages(p, res['new'], self.w.args.md_ratio)
        res['md_pages'] = pages
        res['problems'] = list(res.get('problems') or []) + extended.md_pages_problems(
            kind, pages['stores'], pages['want'], pages['ratio'])
        self.host_paths(p, res)
        return res

    def md_pages(self, p, cn_name, ratio):
        """The metadata pages of pool p's slice stores as CN cn_name reports them, against what the
        lab's sizes give the pool's slice at metadata ratio `ratio` (sizes.SliceSizes over the
        record's data size, data groups, cluster, region and md_inline: its md_len). {ratio, want,
        stores: {store: total_md_pages of bdev_lvol_get_lvstores, None if not listed}}
        (extended.md_pages_problems checks it)."""
        from dnvlab import flows
        from dnvlab import sizes as lsz
        w = self.w
        want = lsz.SliceSizes(p.data_size, p.max_data_groups, int(ratio), 1, p.cluster_size,
                              p.region_size, md_inline=p.md_inline).md_len
        cl = w.client(cn_name)
        stores = {}
        for lvs in flows.store_names(w, p):
            st = cl.get_lvstore(lvs) or {}
            stores[lvs] = st.get('total_md_pages')
        return {'ratio': int(ratio), 'want': want, 'stores': stores}

    def host_paths(self, p, res):
        """After a failover: the kernel host's paths (both_paths: each one back, paths_back)
        with the ANA states the pool's roles want (flows_m5's wait_ana); in res
        paths_connected_again and host_paths_s."""
        from dnvlab import flows
        if self.kh is None or self.exp is None:
            return
        t0 = time.monotonic()
        if self.both_paths:
            res['paths_connected_again'] = self.paths_back(p)
        self.kh.wait_ana(self.exp.nqn, self.exp.nsid, flows.ana_want(self.w, p),
                         flows.HOST_WAIT_S)
        res['host_paths_s'] = round(time.monotonic() - t0, 3)

    def unclean_load(self, ratio, data_mib):
        """x_unclean: a pool of one slice and one leg with metadata ratio `ratio` (a volume
        made, so the store is dirty), its primary killed and started again (flows.restart_cn,
        the same cntlr promoted, its converge: mirrors started unclean, the store's dirty
        load), the pool deleted. {ratio, load_s (bdev_lvol_load_lvstore's time in the
        primary's agent log), md_pages (the store's total_md_pages before the restart),
        md_pages_want (md_pages(): the lab's sizes at the ratio), us_per_page, takeover_s,
        recovery_lines (the blobstore's "Performing recovery" lines in the primary's log since
        just before its restart: 1 for a dirty load, as unclean_load.py checks), loads (the
        successful bdev_lvol_load_lvstore calls), batched (extended.batched_loads of those log
        lines), problems (extended.batched_problems, each dirty load by the batched scan, and
        extended.md_pages_problems)}."""
        from dnvlab import flows, goagents
        w = self.w
        name = 'u%d' % ratio
        what = 'ratio %d' % ratio
        w.args.md_ratio = int(ratio)
        flows.create_pool(w, name, legs=1, data_mib=data_mib, dns=self.leg_dns(1))
        p = w.record.pool(name)
        flows.create_volume(w, p, 'uv', 64)
        pc = flows.prim_name(w, p)
        pages = self.md_pages(p, pc, ratio)
        md_pages = int(pages['stores'].get(flows.store_name(w, p)) or 0)
        probs = extended.md_pages_problems(what, pages['stores'], pages['want'], int(ratio))
        mark = w.agent_mark(pc)
        off = extended.log_offsets(w).get(pc, 0)
        t0 = time.monotonic()
        flows.restart_cn(w, pc)
        w.record.promote(p, pc)
        goagents.fence_round(w, p)
        rows = flows.converge_cn(w, pc)
        flows.check_rows(rows, '%s: converge after the restart' % pc,
                         lambda x: x['status'] == 'pending')
        goagents.wait_term_served(w, p)
        took = time.monotonic() - t0
        flows.sync_cns(w, what='CN converge after the restart')
        flows.sync_dns(w, what='DN converge after the restart')
        loads = [x for x in flows.agent_rpcs(w, pc, mark)
                 if x.get('method') == 'bdev_lvol_load_lvstore' and not x.get('error')]
        load_ms = loads[-1].get('duration_ms') if loads else None
        lines = extended.log_lines(w, pc, off)
        recovery = extended.count_lines(lines, RECOVERY_LINE)
        probs = extended.batched_problems(what, pc, lines) + probs
        flows.delete_pool(w, p)
        return {'ratio': ratio, 'md_pages': md_pages, 'md_pages_want': pages['want'],
                'recovery_lines': recovery,
                'load_s': round(load_ms / 1000.0, 4) if load_ms is not None else None,
                'us_per_page': round(load_ms * 1000.0 / md_pages, 2) if load_ms and md_pages
                else None, 'takeover_s': round(took, 3), 'loads': len(loads),
                'batched': extended.batched_loads(lines), 'problems': probs}

    # -- teardown ---------------------------------------------------------------------------------

    def down(self):
        from dnvlab import flows
        probs = list(self.disconnect())
        cl = self.w.client(self.primary) if self.w.alive(self.primary) else None
        if self.kit_nqn and cl is not None:
            try:
                unexport(cl, self.kit_nqn)
                probs += kit_left(cl, self.primary)
            except Exception as e:  # noqa: BLE001
                probs.append('%s: kit subsystem: %s' % (self.primary, e))
        try:
            flows.finish(self.w)
        except Exception as e:  # noqa: BLE001 - reported as a teardown problem
            probs.append('finish: %s' % e)
        else:
            probs += self.drop_dn_stores()
        return probs

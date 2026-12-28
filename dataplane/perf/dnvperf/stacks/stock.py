# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Stack 2: stock SPDK, a thin lvol on stock raid1 over NVMe-oF; and 2b, the same raid1 inside
dnv_tgt under the fork's lvol with zero-on-allocate off.

The DN tier is the lab's (the same as the dnv stack's, so the two differ only in the CN stack):
every DN machine with its role's start-up config and its Go agent (World.start; a drive first
cleared of an earlier run's store, common.Stack.clear_stale_stores; its own store deleted at the
end, drop_dn_stores); the record (model.Record.create_pool, not flows.create_pool, whose CN
syncups would drive a CN agent this CN does not have) holds a pool whose only cntlr is the first
CN, metadata inline (data group 0 only, of D + md_size at SPDK's default metadata ratio, 100, the
ratio the store is made at: only the DNs' syncups read the pool, and a SyncupSide is the same
with it), legs on the first DNs; flows.sync_dns makes the sides and exports, and the scripted
worker's fence round (goagents.fence_round: every side's SyncupSide with the pool's fence, until
confirmed) admits the cntlr's host NQN of the pool's term (pbconv.primary_host_nqn).
The kit then plays the CN's agent on the CN process, started by the kit with the layout's cores,
memory and port and registered in the case's processes:

  start    SPDK's own spdk_tgt (the dnv stage's perf/bin/spdk_tgt_stock; 2b: dnv_tgt) with
           --wait-for-rpc; bdev_set_options {bdev_auto_examine: false}; framework_start_init;
           bdev_nvme_set_options {timeout_us: 0, action_on_timeout: none, bdev_retry_count: 0,
           tcp_connect_timeout_ms: 3000} (the dnv CN's values, mirror/design/CONTRACTS.md 4,
           and the CN role's connect bound); 2b: bdev_lvol_set_options
           {zero_on_allocate: false}; nvmf_create_transport TCP
  legs     bdev_nvme_attach_controller per leg (sleg<i>: the leg's subsystem on its DN, hostnqn
           the cntlr's host NQN of the pool's term, ctrlr_loss_timeout_sec 30,
           reconnect_delay_sec 1)
  raid     bdev_raid_create {name: pr0, raid_level: raid1, base_bdevs, superblock: true}
  store    bdev_lvol_create_lvstore {bdev_name: pr0, lvs_name: pl0, cluster_sz, clear_method:
           none} (the stock default ratio, metadata inline)
  volume   bdev_lvol_create {lvol_name: v0, size_in_mib, lvs_name: pl0, thin_provision: true}
  export   a subsystem of the kit over pl0/v0 on the CN's listener

Snapshot: bdev_lvol_snapshot (deleted after its measurement: the volume's only clone keeps the
clusters). Degraded: bdev_raid_remove_base_bdev of leg 1. Rebuilding: leg 1 added back with
bdev_raid_add_base_bdev, a full copy (stock raid1 keeps no bitmap), rate per
bdev_raid_set_options {process_max_bandwidth_mb_sec}; the copy ends when bdev_raid_get_bdevs
shows no "process".

The raid's superblock sits on each leg, so on a real drive it outlives the case: the next case's
store and sides land at the same place, and SPDK refuses a new raid over a superblock of another.
The teardown deletes the raid with clear_sb, which clears it on every leg in the raid, even when
an earlier teardown step failed. A leg out of the raid at that moment (a case that failed while
degraded), a clear that failed (SPDK only logs it) or a CN that died leaves one behind, and no
later bring-up can clear it: SPDK's examine assembles a raid only from bdevs whose uuids its
superblock lists, and each case's legs have new ones (their NGUIDs come from the World's cluster
id). The next stock-type case whose legs land at the same place (stock_forklvol right after
stock, the next bring-up in x_cores_stock's sweep) is then refused at its raid (File exists),
unless a case in between wrote over the leg's first block.
"""

import errno
import os
import time

from .. import PERF_HOST_NQN, STOCK_TGT_BIN  # noqa: F401
from .common import Export, Stack, export_bdev, kit_left, kit_nqn, unexport

MiB = 1 << 20
RAID = 'pr0'
LVS = 'pl0'
# The stores below are made at SPDK's default metadata ratio, so the legs are sized at it too, not
# at the lab's ratio: a smaller d0 leaves the store a few clusters short of a volume that a
# snapshot doubles (the lane layout's 1 GiB volume on 2 GiB of data)
STOCK_MD_RATIO = 100
VOL = 'v0'
LEG_CTRLR = 'sleg%d'
LEG_OPTS = {'ctrlr_loss_timeout_sec': 30, 'reconnect_delay_sec': 1}
PROCESS_WAIT_S = 3600.0


def stock_binary():
    """SPDK's own spdk_tgt of the stage (DNV_STOCK_TGT overrides it)."""
    return os.environ.get('DNV_STOCK_TGT') or STOCK_TGT_BIN


class StockStack(Stack):
    stack = 'stock'

    def up(self):
        from dnvlab import flows, goagents, names, pbconv, world
        import spdk_proc
        self.c, self.nqn, self.snaps, self.removed, self.legs = None, None, [], None, []
        self.pool, self.cn = None, self.cn_names()[0]
        legs = int(self.cfg['legs'])
        dns = self.leg_dns(legs)
        cluster = int(self.cfg.get('cluster', MiB))
        w = self.make_world()
        t0 = time.monotonic()
        for n in self.dn_names():
            w.start(n)
        self.clear_stale_stores()
        r = w.record
        self.cn = self.cn_names()[0]
        self.primary = self.cn
        p = r.create_pool('p1', [self.cn], dns=dns, legs=legs,
                          data_size=self.data_mib() * MiB, max_data_groups=w.args.max_data_groups,
                          ratio=STOCK_MD_RATIO, cluster_size=cluster, md_inline=True)
        self.pool = p
        flows.sync_dns(w, what='DN converge (stock pool)')
        fr = goagents.fence_round(w, p)
        if fr.unconfirmed or fr.failed:
            raise RuntimeError('stock pool: the fence round left legs %s unconfirmed (%s)'
                               % ([names.hex16(x) for x in fr.unconfirmed], fr.failed))
        self.timings['dn_s'] = round(time.monotonic() - t0, 3)
        spec = w.spec(self.cn)
        binary = stock_binary() if self.cfg.get('binary') == 'stock' else spdk_proc.DEFAULT_BIN
        proc = spdk_proc.SpdkProc(self.cn, cores=spec.cores, mem_mb=spec.mem_mb,
                                  wait_for_rpc=True, log_dir=self.dir,
                                  log_flags=list(w.args.log_flag or ()), binary=binary)
        self.procs[self.cn] = proc
        proc.start()
        c = w.client(self.cn)
        world.init_framework(c)
        c.bdev_nvme_set_options(**world.CN_NVME_OPTS)
        if self.cfg.get('zoa') is not None:
            c.bdev_lvol_set_options(zero_on_allocate=bool(self.cfg['zoa']))
        c.nvmf_create_transport('TCP')
        self.c = c
        fh = pbconv.primary_host_nqn(r, p)
        g = p.slices[0].data_groups[0]
        self.legs = []
        for i, lg in enumerate(g.legs):
            d = r.dn(lg.side.dn)
            name = LEG_CTRLR % i
            c.bdev_nvme_attach_controller(name, d.addr, d.port,
                                          names.leg_nqn(r.cluster, p.id, lg.id), hostnqn=fh,
                                          **LEG_OPTS)
            self.legs.append(name + 'n1')
        c.call('bdev_raid_create', {'name': RAID, 'raid_level': 'raid1',
                                    'base_bdevs': list(self.legs), 'superblock': True})
        self.wait_raid(lambda st: st.get('state') == 'online', 'online')
        c.bdev_lvol_create_lvstore(RAID, LVS, cluster_sz=cluster, clear_method='none')
        c.bdev_lvol_create(VOL, self.volume_mib(), lvs_name=LVS, thin_provision=True)
        addr, port = w.listen(self.cn)
        self.nqn = kit_nqn(self.case.name)
        export_bdev(c, self.nqn, '%s/%s' % (LVS, VOL), addr, port)
        self.export = Export(self.nqn, addr, port, 1, self.volume_mib() * MiB, cluster)
        return self.export

    def raid(self):
        for st in self.c.call('bdev_raid_get_bdevs', {'category': 'all'}) or []:
            if st.get('name') == RAID:
                return st
        return None

    def wait_raid(self, pred, what, timeout=60.0, poll=0.2):
        deadline = time.monotonic() + timeout
        st = None
        while time.monotonic() < deadline:
            st = self.raid()
            if st is not None and pred(st):
                return st
            time.sleep(poll)
        raise RuntimeError('raid %s not %s within %.0f s: %s' % (RAID, what, timeout, st))

    def roles(self):
        out = {n: 'dn' for n in self.dn_names()}
        out[self.cn] = 'cn'
        return out

    def store_ok(self):
        """Sound after the bring-up: the raid online with every base, the store listed."""
        st = self.raid() or {}
        probs = []
        if st.get('state') != 'online':
            probs.append('raid %s state %s' % (RAID, st.get('state')))
        n = int(st.get('num_base_bdevs_operational') or 0)
        if self.removed is None and n != len(self.legs):
            probs.append('raid %s: %d of %d bases operational' % (RAID, n, len(self.legs)))
        if self.c.get_lvstore(LVS) is None:
            probs.append('store %s not listed' % LVS)
        return probs

    # -- extended ---------------------------------------------------------------------------------

    def snapshot(self, name):
        self.c.bdev_lvol_snapshot('%s/%s' % (LVS, VOL), name)
        self.snaps.append(name)
        return None

    def delete_snapshot(self, name):
        self.c.bdev_lvol_delete('%s/%s' % (LVS, name))
        self.snaps.remove(name)
        return None

    def degrade(self):
        self.c.call('bdev_raid_remove_base_bdev', {'name': self.legs[1]})
        self.removed = self.legs[1]
        self.wait_raid(lambda st: int(st.get('num_base_bdevs_operational') or 0)
                       == len(self.legs) - 1, 'degraded')
        return None

    def undegrade(self):
        res = self.rebuild()
        return res if isinstance(res, str) else None

    def rebuild(self, rate_mib_s=None, during=None):
        """Leg 1 removed (if it is not) and added back: a full copy. {seconds, mib, rate,
        during}."""
        if self.removed is None:
            self.degrade()
        self.c.call('bdev_raid_set_options', {'process_max_bandwidth_mb_sec':
                                              int(rate_mib_s or 0)})
        bg = during() if during is not None else None
        t0 = time.monotonic()
        self.c.call('bdev_raid_add_base_bdev', {'raid_bdev': RAID, 'base_bdev': self.removed})
        self.wait_raid(lambda st: st.get('process') is not None
                       or int(st.get('num_base_bdevs_operational') or 0) == len(self.legs),
                       'rebuilding', timeout=60.0, poll=0.05)
        st = self.wait_raid(lambda st: st.get('process') is None, 'done rebuilding',
                            timeout=PROCESS_WAIT_S, poll=0.5)
        secs = time.monotonic() - t0
        self.removed = None
        self.c.call('bdev_raid_set_options', {'process_max_bandwidth_mb_sec': 0})
        b = self.c.get_bdev(RAID) or {}
        mib = int(b.get('num_blocks') or 0) * int(b.get('block_size') or 4096) / float(MiB)
        return {'seconds': round(secs, 3), 'mib': round(mib, 1),
                'mib_s': round(mib / secs, 1) if secs else None, 'rate_cap_mib_s': rate_mib_s,
                'during': bg, 'operational': st.get('num_base_bdevs_operational')}

    # -- teardown ----------------------------------------------------------------------------------

    def down(self):
        """Hosts off, the kit's subsystem, the snapshots, the volume, the store (each as far as
        the bring-up got), the raid (its superblock cleared on every leg in it, even after a step
        before it failed), the legs; then the record's pool (down_dns); nothing of the kit left
        on the CN, nothing of the case on any DN."""
        from dnvlab import rpc as lrpc
        probs = list(self.disconnect())
        c = self.c
        if c is None:                   # the CN never answered: nothing of the kit on it
            return probs + self.down_dns()
        try:
            if self.nqn is not None:
                unexport(c, self.nqn)
            for s in list(reversed(self.snaps)):
                self.delete_snapshot(s)
            if c.get_bdev('%s/%s' % (LVS, VOL)) is not None:
                c.bdev_lvol_delete('%s/%s' % (LVS, VOL))
            if c.get_lvstore(LVS) is not None:
                c.bdev_lvol_delete_lvstore(lvs_name=LVS)
        except Exception as e:  # noqa: BLE001 - reported as a teardown problem
            probs.append('%s: teardown: %s' % (self.cn, e))
        try:
            # clear_sb: the raid's superblock off every leg in it, even after a step above
            # failed (the module docstring); no raid (the bring-up stopped before it): nothing
            try:
                c.call('bdev_raid_delete', {'name': RAID, 'clear_sb': True})
            except lrpc.RpcError as e:
                if e.code != -errno.ENODEV:
                    raise
            for i in range(len(self.legs)):
                c.bdev_nvme_detach_controller(LEG_CTRLR % i)
            probs += kit_left(c, self.cn, [RAID, '%s/%s' % (LVS, VOL)] + list(self.legs))
            if c.get_lvstore(LVS) is not None:
                probs.append('%s: store %s left' % (self.cn, LVS))
        except Exception as e:  # noqa: BLE001 - reported as a teardown problem
            probs.append('%s: teardown: %s' % (self.cn, e))
        return probs + self.down_dns()

    def down_dns(self):
        """The record's pool deleted, the DNs converged (they drop the sides), nothing left;
        then the DN stores dropped. No World (the bring-up stopped before it): nothing; no pool
        yet: the checks and the stores' drop only. [problems]."""
        from dnvlab import flows
        from dnvlab import status as lstatus
        if self.w is None:
            return []
        probs = []
        try:
            if self.pool is not None:
                r = self.w.record
                dns = [d.name for d in r.dns_of(self.pool)]
                r.delete_pool(self.pool)
                flows.sync_dns(self.w, dns, what='DN converge (stock pool deleted)')
            left = lstatus.nothing_left(self.w, cn_names=[self.cn])
            probs += left
            if not left:
                probs += self.drop_dn_stores()
        except Exception as e:  # noqa: BLE001
            probs.append('DN teardown: %s' % e)
        return probs

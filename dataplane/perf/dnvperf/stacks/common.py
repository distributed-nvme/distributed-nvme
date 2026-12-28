# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""What the stacks share: the World of a case, the kit's subsystems, the kernel
host's connection, the CPU sampler, the leftovers check.

A Stack brings one configuration up and down:

  up()                 the processes and objects; returns the Export the hosts connect to
  roles()              {SPDK process: cn|dn|host} to sample (cpu.Sampler); primary: the CN
  connect(kh, exp, k)  the kernel host on exp with --nr-io-queues=k (k = len(fio.cpus)); the
                       head device (runner.connect_bench then picks fio's CPUs for it)
  snapshot(name)       a snapshot of the volume (None: done; a text: why not, "n/a: ...")
  take_info(name)      what the stack measured of that take itself (None: nothing)
  delete_snapshot()
  degrade() / undegrade()
  rebuild(rate, during) the copy of a new leg (during(): a host load while it copies);
                       {seconds, mib, ...} or "n/a: ..."
  drive_counters()     the counters of every DN's disk (drives.py), None if unreadable
  dn_disks()           what each running DN's store sits on, against the layout's disk entry
                       (dn_disk_check: the disk option blk4k as the DN built it); the runner
                       stops a case whose DNs do not match, right after the bring-up
  down()               teardown with its checks; the problems found ([] = nothing left)

Drives keep what a case leaves on them. Each case's World has a cluster id of its own, so its DNs'
stores have names of their own, and the lab's DN never formats over a store of another name (an
error row, "never formatted over"). An image file is made fresh for each World; a drive (a pcie
disk) is not, and the store an earlier case left on it (stock, then dnv_base; dnv_legs1 twice;
one stack of a CN core sweep, then the next; unclean_load.py's on the same drive) would stop the
next case's DNs. So a stack that brings DNs up through the lab's DN role calls
clear_stale_stores() once their processes run and before their first converge: on each DN of a
pcie disk, the drive is attached as the DN's own disk would be, under its adapter with the option
blk4k, and a store that loads there whose name is not the DN's is deleted
(bdev_lvol_delete_lvstore: its lvols, then its super block zeroed) and logged; the DN's converge
then finds no store and formats. A namespace whose block size is not the one the DN's disk takes
(512 under the option blk4k, 4096 without) is left as attached, nothing loaded or deleted: the
DN's converge refuses it with its own words (a drive with a 4096-byte format under the option:
the owner's to decide), and no store is loaded from a base the DN would not take, which is the
check the layout leaves to the DN when it could not read the drive's format (check_lba: a drive
not on the kernel driver). At the end, once the stack's checks found every DN store all free
(nothing of the case left), drop_dn_stores() deletes each pcie DN's own store, so that no store of
the case is left; the delete zeroes only the store's super block, and the bytes the case wrote stay
on the drive, where the next case's sides, made at the same place with clear_method none, can meet
them (a stock raid's superblock at a leg's first block, which stacks/stock.py's teardown clears
where it can). Neither touches an image disk, an aio-dev disk, or a drive the layout does not give
that DN.

The World (lab/dnvlab/world.py) is made from the resolved layout (world.World(ctx,
layout=...)): it owns the record, the node folders, the RPC logs (<case>/rpc-<node>.jsonl) and
the processes, registered in the case's ctx.procs so that the lane runner checks their exits and
sanitizer reports. A case that brings several stacks up in turn (the CN core sweep) gives each
its own sub-folder and process table, moved into the case's at close.

Names: the kit's SPDK subsystems are nqn.2026-12.io.dnvperf:<case>:<n> with model
"dnvperf" and serial DNVPERF<n> (the lab's sweeps remove only model "dnv" subsystems), they admit
the lab's kernel host NQN (fio) and the kit's spdk_nvme_perf host NQN.
"""

import collections
import os
import time

from .. import KIT_MODEL, KIT_NQN_PREFIX, KIT_SERIAL_PREFIX, PERF_HOST_NQN
from .. import layout as playout
from .. import cpu, drives

Export = collections.namedtuple('Export', 'nqn addr port nsid size cluster')

SYSFS = '/sys'
# how long a connect waits, after the head and its paths show, for their blk-mq queues to show
QUEUE_WAIT_S = 10.0
QUEUE_POLL_S = 0.05


def _mq_shown(base):
    """True when the sysfs folder <disk>/mq lists a hardware queue and each has a readable
    cpu_list (what runner.head_info reads)."""
    try:
        qs = os.listdir(base)
        for q in qs:
            with open(os.path.join(base, q, 'cpu_list')) as f:
                f.read()
    except OSError:
        return False
    return bool(qs)


def queues_shown(dev, path_names, sysfs=None):
    """True when the head dev's blk-mq hardware queues show in sysfs as runner.head_info reads
    them: the head's own <head>/mq (a head without native multipath), or, under native
    multipath (a bio-based head with no queues of its own), every path of path_names (the path
    disks the lab sees, nvme<S>c<C>n<H>) under <head>/multipath/ with its mq."""
    sysfs = sysfs or SYSFS
    name = os.path.basename(dev)
    if _mq_shown(os.path.join(sysfs, 'block', name, 'mq')):
        return True
    mp = os.path.join(sysfs, 'block', name, 'multipath')
    return bool(path_names) and all(_mq_shown(os.path.join(mp, p, 'mq')) for p in path_names)


def wait_queues(head, timeout=None, sysfs=None, poll_s=QUEUE_POLL_S):
    """Wait until the head (KernelHost.wait_head's answer: dev, paths) shows its hardware queues
    (queues_shown), at most timeout (QUEUE_WAIT_S). The kernel registers a native multipath head
    disk, with its size, before it links the head's multipath/<path> to the path disk, so a
    head read at once may show neither queue nor path (a head read 10 ms after the connect can
    show none, and the case would fail for "no hardware queue"). The seconds waited; after
    timeout it returns, and the head is read as it is (head_info, whose missing queues fail the
    case)."""
    timeout = QUEUE_WAIT_S if timeout is None else timeout
    names = [p.get('name') for p in head.get('paths') or ()]
    t0 = time.monotonic()
    while not queues_shown(head['dev'], names, sysfs) and time.monotonic() - t0 < timeout:
        time.sleep(poll_s)
    return round(time.monotonic() - t0, 3)


class CaseCtx:
    """What a World needs of dnv_lane.Ctx: tdir, args (the lab's options for this stack), procs
    (the dict the World registers its processes in), suite."""

    def __init__(self, ctx, tdir, args, procs):
        self.suite = getattr(ctx, 'suite', 'perf')
        self.tdir = tdir
        self.args = args
        self.procs = procs


def lab_args(ctx_args, **over):
    """The lab's options (world.options) of a case: the runner's, then over."""
    from dnvlab import world
    ns = world.options(ctx_args)
    for k, v in over.items():
        setattr(ns, k, v)
    return ns


def kit_nqn(case_name, n=1):
    return '%s:%s:%d' % (KIT_NQN_PREFIX, case_name, n)


def kit_hosts():
    from dnvlab import names
    return [names.KERNEL_HOST_NQN, PERF_HOST_NQN]


def export_bdev(cl, nqn, bdev, addr, port, serial_n=1, hosts=None):
    """A subsystem of the kit over bdev: model dnvperf, no host but the kit's, namespace 1, one
    listener."""
    cl.nvmf_create_subsystem(nqn, serial_number='%s%d' % (KIT_SERIAL_PREFIX, serial_n),
                             model_number=KIT_MODEL, allow_any_host=False, max_namespaces=1)
    cl.nvmf_subsystem_add_ns(nqn, bdev, nsid=1)
    cl.nvmf_subsystem_add_listener(nqn, addr, port)
    for h in (hosts if hosts is not None else kit_hosts()):
        cl.nvmf_subsystem_add_host(nqn, h)


def unexport(cl, nqn):
    if cl.get_subsystem(nqn) is not None:
        cl.nvmf_delete_subsystem(nqn)


BLK4K_DRIVER = 'dnv_blk4k'      # the adapter's key under driver_specific in bdev_get_bdevs
# the DN agent's rule for its disk (dataplane.md, The DN agent): 4096-byte blocks, or 512 with
# the option blk4k (the adapter between the disk and the store), which aio-file and pcie disks
# take
BLK4K_KINDS = ('aio-file', 'pcie')
DISK_CHOICE_512 = ('a disk of 512-byte blocks takes the disk option blk4k (a layout\'s disk '
                   '"blk4k": true, the DN agent\'s --blk4k): the adapter dnv_blk4k between '
                   'the disk and the store, 4096-byte blocks over it')
DISK_ASK_4096 = ('the disk option blk4k is for a disk of 512-byte blocks: a drive with a '
                 '4096-byte format is the owner\'s to decide')


def block_size_refusal(kind, blk4k, bs):
    """Why the DN agent refuses a disk of kind (aio-file, aio-dev, pcie) with bs-byte blocks
    under the option blk4k (or without), or None (pure)."""
    want = playout.BLK4K_BASE_SIZE if blk4k else playout.BLOCK_SIZE
    if bs == want:
        return None
    if blk4k:
        if bs == playout.BLOCK_SIZE:
            return DISK_ASK_4096
        return 'the disk option blk4k takes a disk of %d-byte blocks' % playout.BLK4K_BASE_SIZE
    why = 'a DN disk needs %d' % playout.BLOCK_SIZE
    if bs == playout.BLK4K_BASE_SIZE and (kind or 'aio-file') in BLK4K_KINDS:
        why += '; ' + DISK_CHOICE_512
    return why


def same_traddr(a, b):
    """True if two PCI addresses are the same device (case and a missing domain aside; pure)."""
    def norm(x):
        x = (x or '').strip().lower()
        return x if x.count(':') == 2 else '0000:' + x
    return bool(a) and bool(b) and norm(a) == norm(b)


def dn_disk_check(dn, disk, store_name, store, bdev_of, disk_bdev=None):
    """({what DN dn's store sits on}, [problems]) against the layout's disk entry (disk:
    layout.dn_disk), the 4096-byte rule as the DN built it. store: the DN's lvol store store_name
    as bdev_lvol_get_lvstores lists it (None: not listed); bdev_of(name): the DN's bdev of that
    name or alias as bdev_get_bdevs gives it, or None; disk_bdev: the DN's disk bdev (the drive
    or image the drive counters read: Stack.disk_bdevs), checked when given. With the disk
    option blk4k the store must sit on a dnv_blk4k bdev (driver_specific.dnv_blk4k) of 4096-byte
    blocks whose base is the disk bdev, of 512-byte blocks; without it, on the disk bdev itself,
    of 4096-byte blocks, and on no dnv_blk4k. A layout's blk4k that never reached the DN (the lab
    makes the store on the bare disk) is so a problem, not a run of the stack without the
    adapter under the layout's name. Pure."""
    want_blk4k = bool(disk.get('blk4k'))
    info = {'store': store_name, 'on': None, 'block_size': None, 'blk4k': False, 'base': None,
            'base_block_size': None, 'layout_blk4k': want_blk4k}
    if store is None:
        return info, ['DN %s: its lvol store %s is not listed' % (dn, store_name)]
    on = store.get('base_bdev')
    info['on'] = on
    b = bdev_of(on) if on else None
    if b is None:
        return info, ['DN %s: its store %s sits on bdev %s, which is not listed'
                      % (dn, store_name, on)]
    bs = b.get('block_size')
    ad = (b.get('driver_specific') or {}).get(BLK4K_DRIVER)
    info['block_size'] = bs
    info['blk4k'] = ad is not None
    out = []
    if want_blk4k and ad is None:
        return info, ['DN %s: the layout\'s disk has the option blk4k, but its store %s sits on '
                      '%s (%s-byte blocks), not on a dnv_blk4k bdev: the option did not reach '
                      'the DN, so the case would measure the stack without the adapter'
                      % (dn, store_name, on, bs)]
    if not want_blk4k and ad is not None:
        return info, ['DN %s: its store %s sits on the dnv_blk4k bdev %s, but the layout\'s disk '
                      'has no option blk4k' % (dn, store_name, on)]
    if bs != playout.BLOCK_SIZE:
        out.append('DN %s: its store %s sits on %s of %s-byte blocks: a DN\'s store needs 4096 '
                   '(a disk of 512-byte blocks takes the option blk4k)' % (dn, store_name, on, bs))
    if ad is None:
        if disk_bdev and on != disk_bdev:
            out.append('DN %s: its store %s sits on %s, not on the DN\'s disk bdev %s'
                       % (dn, store_name, on, disk_bdev))
        return info, out
    base = ad.get('base')
    info['base'] = base
    bb = bdev_of(base) if base else None
    if bb is None:
        out.append('DN %s: the dnv_blk4k bdev %s under its store sits on %s, which is not listed'
                   % (dn, on, base))
        return info, out
    info['base_block_size'] = bb.get('block_size')
    if bb.get('block_size') != playout.BLK4K_BASE_SIZE:
        out.append('DN %s: the dnv_blk4k bdev %s sits on %s of %s-byte blocks: the option blk4k '
                   'is for a disk of 512-byte blocks' % (dn, on, base, bb.get('block_size')))
    if disk_bdev and base != disk_bdev:
        out.append('DN %s: the dnv_blk4k bdev %s sits on %s, not on the DN\'s disk bdev %s'
                   % (dn, on, base, disk_bdev))
    return info, out


def clear_stale_store(cl, traddr, blk4k, ctrlr, adapter, own):
    """What an earlier run left on a DN's drive, taken off before the DN's first converge
    (Stack.clear_stale_stores), over cl, the DN process's client. The drive at traddr is attached
    as the DN's converge attaches it (bdev_nvme_attach_controller {name: ctrlr, PCIe}), only if
    its namespace ctrlr + "n1" is absent; then clear_store_on that namespace. {traddr} and
    clear_store_on's answer."""
    base = ctrlr + 'n1'
    if cl.get_bdev(base) is None:
        cl.call('bdev_nvme_attach_controller', {'name': ctrlr, 'trtype': 'PCIe',
                                                'traddr': traddr})
    info = {'traddr': traddr}
    info.update(clear_store_on(cl, base, blk4k, adapter, own, kind='pcie'))
    return info


def clear_store_on(cl, base, blk4k, adapter, own, kind='pcie'):
    """clear_stale_store after the attach, over the DN's disk bdev base (a drive's namespace; the
    blk4k lane suite gives an AIO bdev in its place, kind aio-file). First base's block size: one
    the DN's disk does not take (512 under the option blk4k, 4096 without) touches nothing more
    (skipped: why, block_size_refusal; the DN agent then refuses the disk, and no store is loaded
    from a base the DN would not take).
    Else dnv_blk4k over it with the option blk4k (adapter) as the DN makes it, only if absent;
    then the store on that bdev, listed or loaded (bdev_lvol_load_lvstore): a store named own is
    the DN's (left to its converge); a store of any other name is deleted
    (bdev_lvol_delete_lvstore by uuid). A load that fails means nothing loads there (no store, or
    one the DN's converge formats over: it formats when its own load fails). {on (the bdev),
    block_size (base's), skipped (None, or why), found (the store's name or None), uuid, deleted
    (True when it was), load (the failed load's text)}."""
    from dnvlab import rpc as lrpc
    info = {'on': None, 'block_size': None, 'skipped': None, 'found': None, 'uuid': None,
            'deleted': False, 'load': None}
    b = cl.get_bdev(base)
    if b is None:
        info['skipped'] = 'the disk bdev %s is not listed' % base
        return info
    bs = b.get('block_size')
    info['block_size'] = bs
    why = block_size_refusal(kind, bool(blk4k), bs)
    if why:
        info['skipped'] = '%s has %s-byte blocks; %s' % (base, bs, why)
        return info
    on = base
    if blk4k:
        if cl.get_bdev(adapter) is None:
            cl.call('dnv_blk4k_create', {'name': adapter, 'base': base})
        on = adapter
    info['on'] = on
    listed = [x for x in cl.bdev_lvol_get_lvstores() or [] if x.get('base_bdev') == on]
    if listed:
        st = listed[0]
    else:
        try:
            st = cl.bdev_lvol_load_lvstore(on) or {}
        except lrpc.RpcError as e:
            info['load'] = lrpc.err_text(e)
            return info
    info['found'], info['uuid'] = st.get('name'), st.get('uuid')
    if st.get('name') == own:
        return info
    cl.bdev_lvol_delete_lvstore(uuid=st.get('uuid'))
    info['deleted'] = True
    return info


def kit_left(cl, node, bdev_names=()):
    """What of the kit is left on a process: subsystems of model dnvperf, the bdevs named."""
    out = []
    for sub in cl.nvmf_get_subsystems() or []:
        if sub.get('model_number') == KIT_MODEL:
            out.append('%s: subsystem %s' % (node, sub.get('nqn')))
    have = set()
    for b in cl.bdev_get_bdevs() or []:
        have.add(b.get('name'))
        have.update(b.get('aliases') or [])
    for n in bdev_names:
        if n in have:
            out.append('%s: bdev %s' % (node, n))
    return out


class Stack:
    """One stack of one case (the module docstring)."""

    stack = None

    def __init__(self, rc, case, layout=None, sub=None):
        self.rc = rc
        self.case = case
        self.cfg = dict(case.cfg)
        self.layout = layout or rc.layout
        self.sub = sub
        self.dir = os.path.join(rc.tdir, sub) if sub else rc.tdir
        os.makedirs(self.dir, exist_ok=True)
        self.procs = {} if sub else rc.ctx.procs
        self.w = None
        self.kh = None
        self.primary = None
        self.export = None
        self.timings = {}

    # -- the World ------------------------------------------------------------------------------

    def make_world(self, names=None, **over):
        from dnvlab import world
        args = lab_args(getattr(self.rc.ctx, 'args', None), **over)
        wl = playout.world_layout(self.layout, names)
        self.w = world.World(CaseCtx(self.rc.ctx, self.dir, args, self.procs), layout=wl)
        return self.w

    def dn_names(self):
        return playout.names_of(self.layout, 'dn')

    def pcie_dns(self, root_bdfs=False):
        """[(DN process, its record's Dn)] of the World's running DNs whose disk is a drive
        (pcie), each checked: the drive the layout gives that DN (its traddr), and not a
        controller of the root drive (root_bdfs: layout.root_controllers() by default, None when
        unresolved: the DN's process could not attach a drive the kernel holds anyway); else
        RuntimeError (nothing is touched on a drive the layout does not name)."""
        out = []
        for d in (self.w.record.dns if self.w is not None else ()):
            n = d.name
            if d.disk.kind != 'pcie' or not self.w.alive(n):
                continue
            lay = playout.dn_disk(self.layout, n)
            if lay.get('kind') != 'pcie' or not same_traddr(lay.get('traddr'), d.disk.traddr):
                raise RuntimeError('DN %s: the record\'s drive %s is not the layout\'s disk %s'
                                   % (n, d.disk.traddr, lay))
            if root_bdfs is False:
                root_bdfs = playout.root_controllers()
            if any(same_traddr(r, d.disk.traddr) for r in root_bdfs or ()):
                raise RuntimeError('DN %s: drive %s holds the root file system' % (n, d.disk.traddr))
            out.append((n, d))
        return out

    def clear_stale_stores(self):
        """Before the first converge of the stack's DNs (the module's docstring): on each running
        DN of a pcie disk, a store that an earlier run left on its drive and that is not the
        DN's, deleted (clear_stale_store), logged; {DN: what was found} in self.cleared, which
        dn_disks() reports. Image and aio-dev disks are not touched; nor is a drive whose
        namespace has a block size the DN's disk does not take (skipped: the DN's converge
        refuses it)."""
        from dnvlab import names
        from common import log as clog   # noqa: E402  (mirror/test/harness)
        self.cleared = {}
        for n, d in self.pcie_dns():
            cl = self.w.client(n)
            try:
                info = clear_stale_store(cl, d.disk.traddr, bool(d.disk.blk4k),
                                         names.disk_bdev(self.w.c, d.id),
                                         names.disk_adapter(self.w.c, d.id),
                                         names.dn_store(self.w.c, d.id))
            finally:
                cl.close()
            self.cleared[n] = info
            if info['skipped']:
                clog('%s: drive %s: %s: no store loaded or deleted; the DN\'s converge refuses '
                     'the disk', n, d.disk.traddr, info['skipped'])
            elif info['deleted']:
                clog('%s: drive %s: deleted lvol store %s (%s), left on %s by an earlier run, '
                     'before the DN\'s first converge', n, d.disk.traddr, info['found'],
                     info['uuid'], info['on'])
            else:
                clog('%s: drive %s: no store of an earlier run on %s (%s)', n, d.disk.traddr,
                     info['on'], ('the DN\'s own %s' % info['found']) if info['found']
                     else 'the load: %s' % info['load'])
        return self.cleared

    def drop_dn_stores(self):
        """At the end of a teardown whose checks found every DN store all free: each running
        pcie DN's own store deleted (the module's docstring); the problems ([] = done). A store
        that is not listed is left; one that holds anything is not deleted (a problem)."""
        from dnvlab import names
        probs = []
        for n, d in self.pcie_dns():
            own = names.dn_store(self.w.c, d.id)
            cl = self.w.client(n)
            try:
                st = cl.get_lvstore(own)
                if st is None:
                    continue
                if st.get('free_clusters') != st.get('total_data_clusters'):
                    probs.append('%s: store %s holds %s of %s clusters: not deleted'
                                 % (n, own, int(st.get('total_data_clusters') or 0)
                                    - int(st.get('free_clusters') or 0),
                                    st.get('total_data_clusters')))
                    continue
                cl.bdev_lvol_delete_lvstore(lvs_name=own)
                if cl.get_lvstore(own) is not None:
                    probs.append('%s: store %s still listed after its delete' % (n, own))
            except Exception as e:  # noqa: BLE001 - reported as a teardown problem
                probs.append('%s: delete of store %s: %s' % (n, own, e))
            finally:
                cl.close()
        return probs

    def cn_names(self):
        return playout.names_of(self.layout, 'cn')

    def leg_dns(self, legs):
        """The DNs that hold the legs: the first `legs` DNs; the last DN (dn4) is the rebuild
        target when there is one more."""
        d = self.dn_names()
        if legs > len(d):
            raise ValueError('%d legs need %d DNs, the layout has %d' % (legs, legs, len(d)))
        return d[:legs]

    def data_mib(self):
        sizes = playout.section(self.rc.layout, 'sizes')
        return int(sizes['data_gib']) * 1024 // int(self.cfg.get('slices', 1))

    def volume_mib(self):
        return int(playout.section(self.rc.layout, 'sizes')['volume_gib']) * 1024

    # -- hosts ----------------------------------------------------------------------------------

    def kernel_host(self):
        """The lab's kernel host on this World (its host NQN; disconnects at the World's close),
        an earlier case's controllers cleared; made once (the dnv stack makes it before its
        processes start, as the lab's failover cases do: the timer rule reads its IO timeout)."""
        from dnvlab import host as lhost
        if self.kh is not None:
            return self.kh
        self.w.require_test_vm()
        kh = lhost.KernelHost.for_world(self.w)
        kh.require_multipath()
        left = kh.clear_leftovers()
        if left:
            self.timings['kernel_leftovers'] = left
        self.kh = kh
        return kh

    def connect(self, kh, exp, queues, timeout=60.0):
        """The kernel host on exp through one path, --nr-io-queues=queues; the head
        device once it has the volume's size and its path, and its hardware queues show
        (wait_queues)."""
        kh.connect(exp.nqn, exp.addr, exp.port, extra=['--nr-io-queues=%d' % queues])
        h = kh.wait_head(exp.nqn, exp.nsid, timeout, size=exp.size, paths=1)
        self.timings['queues_wait_s'] = wait_queues(h)
        return h['dev']

    def disconnect(self):
        if self.kh is not None:
            return self.kh.close()
        return []

    # -- CPU ------------------------------------------------------------------------------------

    def roles(self):
        """{SPDK process name: role} to sample."""
        return {}

    def sampler(self, host_cpus=None):
        """A cpu.Sampler of the stack's running SPDK processes and of fio's CPUs: host_cpus,
        the CPUs picked for the head's connection (runner.pick_fio_cpus); default the
        layout's."""
        roles = {n: r for n, r in self.roles().items()
                 if self.procs.get(n) is not None and self.procs[n].alive()}

        def client(n):
            return self.w.client(n, log_reads=False, timeout=10.0)
        if host_cpus is None:
            host_cpus = playout.cpus_of(self.layout, 'fio')
        return cpu.Sampler({n: client(n) for n in roles}, roles, self.primary, host_cpus,
                           factory=client)

    # -- the drives -----------------------------------------------------------------------------

    def disk_bdevs(self):
        """{running DN process: its disk bdev} (the lab's DN: the AIO bdev, or namespace 1 of
        the PCIe controller)."""
        from dnvlab import names
        out = {}
        for n in self.dn_names():
            if self.w is None or self.procs.get(n) is None or not self.procs[n].alive():
                continue
            b = names.disk_bdev(self.w.c, self.w.dn(n).id)
            if self.w.record.dn(n).disk.kind == 'pcie':
                b += 'n1'
            out[n] = b
        return out

    def dn_disks(self):
        """({DN: what its store sits on}, [problems]) of every DN process of the World that
        runs (disk_bdevs): dn_disk_check of its store (the lab's names.dn_store, as listed) and
        its bdevs against the layout's disk entry; ({}, []) when no DN process runs (the kernel
        stack). Called once every DN has converged, so each holds its store."""
        from dnvlab import names
        info, probs = {}, []
        cleared = getattr(self, 'cleared', None) or {}
        for n, b in sorted(self.disk_bdevs().items()):
            cl = self.w.client(n)
            sname = names.dn_store(self.w.c, self.w.dn(n).id)
            info[n], p = dn_disk_check(n, playout.dn_disk(self.layout, n), sname,
                                       cl.get_lvstore(sname), cl.get_bdev, b)
            if n in cleared:
                info[n]['stale_store'] = cleared[n]
            probs += p
        return info, probs

    def drive_counters(self):
        """The counters of every DN disk now (drives.FIELDS, summed; a DN that has made no disk
        bdev adds nothing), None if a DN process does not answer. bdev_get_iostat of every bdev
        of the process: one of a name the process lacks would be an error."""
        tot = drives.zero()
        for n, b in self.disk_bdevs().items():
            try:
                res = self.w.client(n, log_reads=False, timeout=10.0).call('bdev_get_iostat')
            except Exception:  # noqa: BLE001 - no counters: the point records none
                return None
            tot = drives.add(tot, drives.iostat_counts(res, [b]))
        return tot

    # -- extended operations (each stack overrides what it can do) ---------------------------

    def snapshot(self, name):
        return 'n/a: not built for this stack'

    def take_info(self, name):
        """What the stack measured itself of snapshot name's take (the dnv stack: the agent's
        figures), or None."""
        return None

    def delete_snapshot(self, name):
        return None

    def degrade(self):
        return 'n/a: not built for this stack'

    def undegrade(self):
        return None

    def rebuild(self, rate_mib_s=None, during=None):
        return 'n/a: not built for this stack'

    def replace_leg(self):
        return 'n/a: not built for this stack'

    # -- teardown -------------------------------------------------------------------------------

    def close_world(self, passed):
        """Close the World (processes stopped, images removed if passed); its problems. A
        sub-stack's processes move into the case's table (the runner checks them)."""
        probs = []
        if self.w is not None:
            self.w.passed = passed
            probs = self.w.close(passed)
        if self.sub:
            for n, p in self.procs.items():
                self.rc.ctx.procs['%s/%s' % (self.sub, n)] = p
        return probs

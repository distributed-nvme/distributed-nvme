# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Stack 1: the raw disk bdev.

One dnv_tgt, the layout's first DN process, started with the DN role's start-up config
(World.start without its agent: auto-examine off, dup_host_policy restrict_per_listener, the TCP
transport; no DN agent runs beside it), with its disk as a bdev and nothing else: an AIO bdev
over the image (aio-file, the lane; the kit makes the sparse image of the layout's size,
World.ensure_image, as the World does for a DN agent's disk), or the block device (aio-dev), or
the drive attached by bdev_nvme over PCIe (pcie; the process runs with that address allowed
instead of --no-pci). The bdev has the block size of the layout's disk
(layout.disk_block_size: 4096, or 512 for a disk under the option blk4k, whose rows here stay on
the bare drive), and a bdev of any other block size stops the case: a disk option the bdev does
not show (an image of 512-byte blocks made with 4096, a drive of 512 the layout calls 4096) is
not measured as if it held; a drive of 4096-byte blocks under the option blk4k says to ask the
owner (layout.ASK_4096), as the layout's check and the DN do. The kit exports the disk's first
sizes.volume_gib (bdev_split_create, one part of the volume's size: <disk>p0) in a subsystem of
its own: host -> NVMe/TCP -> SPDK target -> drive, the floor every NVMe/TCP stack sits on. fio
and spdk_nvme_perf then cover the same range, the one the case's fill writes before anything
reads it (a drive answers a read of a block nobody wrote without its media). Every IO of the kit
is 4 KiB or more, so a namespace of 512-byte blocks takes the same points.

The adapter rows (the extended metric blk4k, runner.run_blk4k; decision row 51: the raw rows stay
on the bare drive, one short set through the adapter shows what it costs), after the bare
points and their verify, on a disk under the option blk4k (n/a without it, blk4k_reason): the
kernel host off the bare subsystem, the bare export and the bare split gone (a split claims its
base), dnv_blk4k over the bare bdev (perfraw4k: 4096-byte blocks, its block 0 the bare bdev's
block 0), a split of the same MiB over it (the same bytes of the drive, which the fill wrote), in
a subsystem of its own (the case's second NQN, serial DNVPERF2), the kernel host connected to it
(blk4k_up). down() takes them down in reverse first (blk4k_down), then the bare bdev.

Device floors (AWS; "n/a: lane (no drive)" on an image), measured before the DN process takes
the drive (runner.run_floors): spdk_nvme_perf over PCIe on a pcie disk (userspace, no network);
fio on the kernel device of an aio-dev disk (kernel driver). The kernel driver's floor of a pcie
disk is the kernel case's (its phase has the drives on the kernel driver).
"""

from .. import PYTHON_DIR  # noqa: F401  (sets sys.path)
from .common import Export, Stack, export_bdev, kit_left, kit_nqn, unexport

RAW_BDEV = 'perfraw'
RAW_CTRLR = 'perfrawc'
RAW_BLK4K = 'perfraw4k'         # dnv_blk4k over the raw bdev: the adapter rows
BLK4K_BLOCK = 4096
MiB = 1 << 20
CLAIM_WAIT_S = 10.0             # a split's parts unregister after bdev_split_delete answers
CLAIM_POLL_S = 0.05


def wait_unclaimed(c, name, timeout=None, poll=None):
    """Wait until bdev name is listed and claimed by nobody (bdev_split_delete answers before its
    parts are gone and their claim of the base released). RuntimeError after timeout (default
    CLAIM_WAIT_S, read at the call), polling every poll (default CLAIM_POLL_S)."""
    import time
    timeout = CLAIM_WAIT_S if timeout is None else timeout
    poll = CLAIM_POLL_S if poll is None else poll
    deadline = time.monotonic() + timeout
    while True:
        b = c.get_bdev(name)
        if b is None:
            raise RuntimeError('bdev %s is not listed' % name)
        if not b.get('claimed'):
            return b
        if time.monotonic() >= deadline:
            raise RuntimeError('bdev %s still claimed %.0f s after its split went: %s'
                               % (name, timeout, b.get('claim_type') or 'claimed'))
        time.sleep(poll)


class RawStack(Stack):
    stack = 'raw'

    def disk(self):
        from .. import layout as playout
        return playout.dn_disk(self.layout, self.dn_names()[0])

    def floor_target(self):
        """('pcie', bdf), ('dev', path) or ('na', why): what the device floors run on."""
        d = self.disk()
        if d['kind'] == 'pcie':
            return 'pcie', d['traddr']
        if d['kind'] == 'aio-dev':
            return 'dev', d['path']
        return 'na', 'n/a: lane (no drive: the DN disk is an image file)'

    def up(self):
        from .. import layout as playout
        name = self.dn_names()[0]
        lay_disk = self.disk()
        want = playout.disk_block_size(lay_disk)
        w = self.make_world()
        w.start(name, agents=False)
        c = w.client(name)
        disk = w.record.dn(name).disk
        if disk.kind == 'pcie':
            c.call('bdev_nvme_attach_controller', {'name': RAW_CTRLR, 'trtype': 'PCIe',
                                                   'traddr': disk.traddr})
            bdev = RAW_CTRLR + 'n1'
        else:
            # no agent makes the image here: the kit does, as World.start_agent would
            path = disk.path if disk.kind == 'aio-dev' else w.ensure_image(name, disk.size or None)
            c.bdev_aio_create(RAW_BDEV, path, block_size=want)
            bdev = RAW_BDEV
        self.bdev = bdev
        self.node = name
        b = c.get_bdev(bdev)
        if b is None:
            raise RuntimeError('%s: the raw bdev %s is not listed' % (name, bdev))
        bs = int(b.get('block_size') or 0)
        self.disk_info = {'on': bdev, 'block_size': bs, 'blk4k': False,
                          'layout_block_size': want, 'layout_blk4k': bool(lay_disk.get('blk4k'))}
        if bs != want:
            if not lay_disk.get('blk4k'):
                why = 'a disk of 512-byte blocks takes the disk option blk4k'
            elif disk.kind == 'pcie' and bs == playout.BLOCK_SIZE:
                why = 'the disk option blk4k: 512; ' + playout.ASK_4096     # a drive's format
            else:
                why = 'the disk option blk4k: 512'
            raise RuntimeError('%s: the raw bdev %s has %s-byte blocks; the layout\'s %s disk has '
                               '%d (%s)' % (name, bdev, b.get('block_size'), lay_disk['kind'],
                                            want, why))
        disk_mib = int(b['num_blocks']) * bs // MiB
        mib = min(self.volume_mib(), disk_mib)
        self.mib = mib
        c.call('bdev_split_create', {'base_bdev': bdev, 'split_count': 1, 'split_size_mb': mib})
        self.part = bdev + 'p0'
        part = c.get_bdev(self.part)
        if part is None:
            raise RuntimeError('%s: bdev_split_create made no %s' % (name, self.part))
        addr, port = w.listen(name)
        self.nqn = kit_nqn(self.case.name)
        export_bdev(c, self.nqn, self.part, addr, port)
        size = int(part['num_blocks']) * int(part.get('block_size') or bs)
        self.export = Export(self.nqn, addr, port, 1, size, int(self.cfg.get('cluster', 1 << 20)))
        return self.export

    # -- the adapter rows (decision row 51) -----------------------------------------------------

    def blk4k_reason(self):
        """Why the raw case has no rows through dnv_blk4k ("n/a: ..."), or None: the layout's
        disk has the option blk4k (a disk of 512-byte blocks)."""
        if self.disk().get('blk4k'):
            return None
        return ('n/a: the layout\'s disk has no option blk4k (the raw case\'s rows through '
                'dnv_blk4k are taken on a disk of 512-byte blocks under it)')

    def blk4k_up(self):
        """The export of the adapter rows (the module's docstring), the bare points and their
        verify done: the kernel host off the bare subsystem, the bare export and split gone,
        dnv_blk4k over the bare bdev, a split of the same MiB over it, its own subsystem. The
        Export (the volume's bytes the same as the bare export's)."""
        from .. import layout as playout
        c = self.w.client(self.node)
        if self.kh is not None:
            self.kh.disconnect(self.nqn)
            self.kh.wait_no_head(self.nqn, 1)
        unexport(c, self.nqn)
        c.call('bdev_split_delete', {'base_bdev': self.bdev})
        b = wait_unclaimed(c, self.bdev)
        if int(b.get('block_size') or 0) != playout.BLK4K_BASE_SIZE:
            raise RuntimeError('%s: the raw bdev %s has %s-byte blocks: dnv_blk4k takes %d'
                               % (self.node, self.bdev, b.get('block_size'),
                                  playout.BLK4K_BASE_SIZE))
        c.call('dnv_blk4k_create', {'name': RAW_BLK4K, 'base': self.bdev})
        a = c.get_bdev(RAW_BLK4K)
        want = int(b['num_blocks']) * int(b['block_size']) // BLK4K_BLOCK
        if a is None or int(a.get('block_size') or 0) != BLK4K_BLOCK \
                or int(a.get('num_blocks') or 0) != want:
            raise RuntimeError('%s: dnv_blk4k %s over %s is %s, want %d blocks of %d bytes'
                               % (self.node, RAW_BLK4K, self.bdev, a, want, BLK4K_BLOCK))
        c.call('bdev_split_create', {'base_bdev': RAW_BLK4K, 'split_count': 1,
                                     'split_size_mb': self.mib})
        part = c.get_bdev(RAW_BLK4K + 'p0')
        size = int((part or {}).get('num_blocks') or 0) * int((part or {}).get('block_size') or 0)
        if size != self.export.size:
            raise RuntimeError('%s: the split %sp0 over dnv_blk4k has %d bytes, the bare export '
                               '%d' % (self.node, RAW_BLK4K, size, self.export.size))
        addr, port = self.w.listen(self.node)
        self.nqn_blk4k = kit_nqn(self.case.name, 2)
        export_bdev(c, self.nqn_blk4k, RAW_BLK4K + 'p0', addr, port, serial_n=2)
        self.export_blk4k = Export(self.nqn_blk4k, addr, port, 1, size, self.export.cluster)
        self.blk4k_info = {'adapter': RAW_BLK4K, 'base': self.bdev,
                           'base_block_size': int(b['block_size']),
                           'block_size': int(a['block_size']), 'num_blocks': int(a['num_blocks']),
                           'split': RAW_BLK4K + 'p0', 'bytes': size, 'nqn': self.nqn_blk4k}
        return self.export_blk4k

    def blk4k_down(self, c):
        """The adapter rows' objects in reverse, each only if it is there: their subsystem, the
        split over the adapter, the adapter (the kernel host is off: Stack.disconnect first)."""
        nqn = getattr(self, 'nqn_blk4k', None)
        if nqn:
            unexport(c, nqn)
        if c.get_bdev(RAW_BLK4K + 'p0') is not None:
            c.call('bdev_split_delete', {'base_bdev': RAW_BLK4K})
        if c.get_bdev(RAW_BLK4K) is not None:
            wait_unclaimed(c, RAW_BLK4K)
            c.call('dnv_blk4k_delete', {'name': RAW_BLK4K})

    def disk_bdevs(self):
        p = self.procs.get(self.node) if getattr(self, 'node', None) else None
        return {self.node: self.bdev} if p is not None and p.alive() else {}

    def dn_disks(self):
        """The raw case's disk bdev as up() made it ({DN: it}, []): no store sits on it, and
        up() stopped the case if its block size is not the layout's disk's."""
        info = getattr(self, 'disk_info', None)
        return ({self.node: dict(info)} if info else {}), []

    def roles(self):
        return {self.dn_names()[0]: 'dn'}

    def down(self):
        probs = list(self.disconnect())
        if getattr(self, 'node', None) is None:     # up() stopped before it made the bdev
            return probs
        c = self.w.client(self.node)
        try:
            self.blk4k_down(c)
            if getattr(self, 'nqn', None):
                unexport(c, self.nqn)
            if c.get_bdev(self.bdev + 'p0') is not None:
                c.call('bdev_split_delete', {'base_bdev': self.bdev})
            if self.bdev == RAW_BDEV:
                c.bdev_aio_delete(RAW_BDEV)
            else:
                c.bdev_nvme_detach_controller(RAW_CTRLR)
            probs += kit_left(c, self.node, [RAW_BDEV, RAW_CTRLR + 'n1', RAW_BDEV + 'p0',
                                             RAW_CTRLR + 'n1p0', RAW_BLK4K, RAW_BLK4K + 'p0'])
        except Exception as e:  # noqa: BLE001 - reported as a teardown problem
            probs.append('%s: teardown: %s' % (self.node, e))
        return probs

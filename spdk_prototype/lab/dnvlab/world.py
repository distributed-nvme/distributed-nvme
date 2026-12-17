# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The lane topology of the lab: one World per case and repetition.

Processes (8 vCPUs, 4096 x 2 MiB hugepages):

  process        cores           hugepage MB  port  address (--addrs)  role
  cn_a           0x1 (0x3)       1024         4420  127.0.0.11         CN A
  cn_b           0x4 (0xc)       1024         4430  127.0.0.12         CN B
  dn1, dn2, dn3  0x10, 0x20,     768 each     4421  127.0.0.21 to .23  DNs
                 0x40                         to
                                              4423
  dn4 (--dn4)    0x8 (0x40)      768          4424  127.0.0.24         a DN holding no leg yet
  host           0x80            768          -     127.0.0.1          the SPDK host (a dnv_tgt
                                                                       whose bdev_nvme reaches
                                                                       both CNs)

Each CN runs on one core by default (--cn-cores 1), which leaves cores 1 and 3 to the kernel
initiator, the host tools and the lab's own Python; --cn-cores 2 gives the CNs 0x3 and 0xc.
dn4 takes core 3 (0x8) with --cn-cores 1 and shares dn3's core (0x40) with --cn-cores 2.
5120 MB with three DNs, 5888 MB with dn4. Every reactor busy-polls.

Four slices (--slices 4) keep these sizes: a four-slice pool has 24 bdev_nvme controllers per
CN at 3 legs (about half a MiB of DMA memory each, against a CN's fixed pools) and takes 1064
MiB of each DN's disk with one data group (the feature map's section 5). A case that needs
more gets it through its world_needs (--cn-mem-mb, --dn-disk-gib).

Start-up (spdk_proc.SpdkProc: --wait-for-rpc --huge-unlink --no-pci --disable-cpumask-locks,
socket /var/tmp/dnv_<name>.sock, log <case>/<name>.log), then over the node's RecordingClient:

  every process  bdev_set_options {bdev_auto_examine: false}
                 [pre_init: calls that exist only at start-up, e.g. iobuf_set_options,
                  nvmf_set_crdt]
                 nvmf_set_config {dup_host_policy: "restrict_per_listener"}   DNs; CNs but
                                                                              with --cn-dup-host
                                                                              allow
                 framework_start_init; framework_wait_init
  DN             bdev_lvol_set_options {zero_on_allocate: false}; nvmf_create_transport TCP
  CN             bdev_lvol_set_options {zero_on_allocate: true} (false with
                 --cn-no-zero-on-allocate: a measuring configuration of the perf kit only);
                 bdev_nvme_set_options {timeout_us: 0, action_on_timeout: "none",
                                        bdev_retry_count: 0}  (mirror/design/CONTRACTS.md 4);
                 nvmf_create_transport TCP
  host           bdev_nvme_set_options {bdev_retry_count: 3, nvme_error_stat: true}

This copies the harness's spdk_proc.init_framework() with a hook for the pre_init calls, and
starts the processes itself instead of through dnv_lane.Ctx.start(); each process is registered
in ctx.procs, so the runner's Ctx.close() still checks exits and sanitizer reports.

DN disks: sparse image files under /var/tmp/dnvtest/lab/<cluster id>/<dn>.img (--dn-disk-gib
GiB), deleted at the end of a case that passed (kept for a failed one; scripts/vm/clean.sh
removes them between runs). The DN agents create their AIO bdevs with fallocate on (the
syncup's disk.fallocate), so the disks have native Write Zeroes (zero range) and Unmap (punch
hole).

A machine layout (World(ctx, layout=...): the performance kit's, perf/README.md) replaces the
table above: every process of layout["processes"] with its role (cn, dn, host; the host process
is named "host"), cores (a list of CPU ids, or a mask), mem_mb, port and addr (default
127.0.0.1); a DN's disk {kind, size_gib, path, traddr, fallocate, block_size, lba_ds, blk4k} of
one of the DN's disk kinds (dn.py): aio-file (an image as above, size_gib or --dn-disk-gib, its
AIO bdev of block_size: 4096, or 512 under blk4k), aio-dev (the block device path, 4096), pcie
(the drive at traddr: its process starts with that PCI address allowed instead of --no-pci; its
namespace's block size from lba_ds, the LBA format the kit read, else 512 under blk4k and 4096
without). blk4k (the disk option, dn.py: dnv_blk4k between the disk and the store) goes into the
record as it is, with the disk's own block size, and the DN refuses what it cannot take. The
options --cn-cores, --addrs, --dn4 and the --*-mem-mb ones then do not apply. The layout must be
resolved ("auto" cores and "select" disks are the kit's to resolve).

The record (model.Record, <case>/etcd.json) gets the DNs, the CNs and the lane's two hosts at
construction; its cluster creation epoch is the World's start second (each World of a run gets
a later one), so names and NQNs of one case never decode as another's.

Close (always, also after a failure; World is a context manager): the registered cleanups in
reverse order (loads, kernel host disconnects, firewall), the bitmap responders, then host, the
CNs (SIGTERM: a store unloads at shutdown), the DNs; the DN images if the case passed. A
clean-up that fails (raises, or returns its problems) fails a case that had passed, and keeps
its images.
"""

import argparse
import collections
import json
import os
import shutil
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import bitmap, model, names, node
from . import rpc as lrpc
from . import sizes as sz
import common  # noqa: E402  (mirror/test/harness)
from common import log  # noqa: E402
import spdk_proc  # noqa: E402

Spec = collections.namedtuple('Spec', 'role cores mem_mb port addr')

DNS = ('dn1', 'dn2', 'dn3')
DN4 = 'dn4'
CNS = ('cn_a', 'cn_b')
HOST = 'host'
LOCALHOST = '127.0.0.1'

LAYOUT = {
    'cn_a': Spec('cn', '0x1', 1024, 4420, '127.0.0.11'),
    'cn_b': Spec('cn', '0x4', 1024, 4430, '127.0.0.12'),
    'dn1': Spec('dn', '0x10', 768, 4421, '127.0.0.21'),
    'dn2': Spec('dn', '0x20', 768, 4422, '127.0.0.22'),
    'dn3': Spec('dn', '0x40', 768, 4423, '127.0.0.23'),
    'dn4': Spec('dn', '0x40', 768, 4424, '127.0.0.24'),
    'host': Spec('host', '0x80', 768, None, LOCALHOST),
}
CN_CORES_DOUBLE = {'cn_a': '0x3', 'cn_b': '0xc'}
DN4_CORES_SINGLE = '0x8'        # dn4 with --cn-cores 1: core 3, free of reactors

IMG_ROOT = '/var/tmp/dnvtest/lab'

# mirror/design/CONTRACTS.md 4: before any leg controller is attached
CN_NVME_OPTS = {'timeout_us': 0, 'action_on_timeout': 'none', 'bdev_retry_count': 0}
# The host process: a path error is retried on another path only with a retry count; every
# error completion counted by its status (bdev_get_iostat "nvme_error")
HOST_NVME_OPTS = {'bdev_retry_count': 3, 'nvme_error_stat': True}
# With --addrs (a loopback address per process): socket zero copy off, a start-up call. SPDK turns
# it off by itself only for a socket whose address is assigned to a loopback interface
# (spdk_net_is_loopback); 127.0.0.11 and the others are routed to lo, not assigned, and with zero
# copy on, a read at queue depth 1 from a CN to a DN takes about 44 ms on the lane.
SOCK_NO_ZCOPY = {'impl_name': 'posix', 'enable_zerocopy_send_server': False,
                 'enable_zerocopy_send_client': False}

# The options of the lab suite (world.add_args) and their defaults
DEFAULTS = {
    'slices': 1, 'legs': 3, 'data_mib': 256, 'max_data_groups': 4, 'md_ratio': sz.MD_RATIO,
    'lease_ms': model.LEASE_MS, 'deadline_ms': model.DEADLINE_MS, 'hold_ms': model.HOLD_MS,
    'grace_s': 30.0, 'cn_mem_mb': None, 'dn_mem_mb': None, 'host_mem_mb': None,
    'cn_cores': 1, 'cn_restrict': True, 'cn_dup_host': None, 'cn_iobuf_large': None,
    'cn_iobuf_small': None,
    'cn_crdt': None, 'dn_disk_gib': 4, 'dn4': False, 'addrs': False, 'pools': 1,
    'load_seconds': 10.0, 'stop_s': 180.0, 'no_kernel_host': False, 'keep_images': False,
    'log_flag': [],
}
# The perf kit's measuring switch (--cn-no-zero-on-allocate): CNs start with zero-on-allocate off
DEFAULTS['cn_zero_on_allocate'] = True


def add_args(ap):
    """The lab suite's options (dnv_lane.Suite.main(extra_args=world.add_args))."""
    g = ap.add_argument_group('lab')
    g.add_argument('--slices', type=int, default=DEFAULTS['slices'],
                   help='slices per pool (default %(default)s): 1, 2 or 4 (M8: each volume a '
                        'dnv_stripe over its slices); the M6 cases run at 1 only')
    g.add_argument('--legs', type=int, default=DEFAULTS['legs'],
                   help='legs per mirror (default %(default)s)')
    g.add_argument('--data-mib', type=int, default=DEFAULTS['data_mib'],
                   help='data size of each data mirror, MiB (default %(default)s)')
    g.add_argument('--max-data-groups', type=int, default=DEFAULTS['max_data_groups'],
                   help='data mirrors a slice may grow to (default %(default)s)')
    g.add_argument('--md-ratio', type=int, default=DEFAULTS['md_ratio'],
                   help='metadata pages per 100 clusters of the largest store (default '
                        '%(default)s)')
    g.add_argument('--lease-ms', type=int, default=DEFAULTS['lease_ms'],
                   help='mirror lease of a new pool (default %(default)s)')
    g.add_argument('--deadline-ms', type=int, default=DEFAULTS['deadline_ms'],
                   help='mirror leg deadline (default %(default)s)')
    g.add_argument('--hold-ms', type=int, default=DEFAULTS['hold_ms'],
                   help="gates' hold-on-error deadline (default %(default)s)")
    g.add_argument('--grace-s', type=float, default=DEFAULTS['grace_s'],
                   help="the sweep's grace for orphans (default %(default)s)")
    g.add_argument('--cn-mem-mb', type=int, help='hugepage MB per CN (default %d)'
                   % LAYOUT['cn_a'].mem_mb)
    g.add_argument('--dn-mem-mb', type=int, help='hugepage MB per DN (default %d)'
                   % LAYOUT['dn1'].mem_mb)
    g.add_argument('--host-mem-mb', type=int, help='hugepage MB of the host process (default %d)'
                   % LAYOUT['host'].mem_mb)
    g.add_argument('--cn-cores', type=int, choices=(1, 2), default=DEFAULTS['cn_cores'],
                   help='cores per CN: 1 (0x1, 0x4) or 2 (0x3, 0xc) (default %(default)s)')
    g.add_argument('--cn-dup-host', choices=('restrict', 'allow'),
                   help='the CNs\' dup_host_policy in every case (default restrict: '
                        'restrict_per_listener; allow: SPDK\'s default, an evidence run)')
    g.add_argument('--cn-iobuf-large', type=int, help='CN iobuf_set_options large_pool_count')
    g.add_argument('--cn-iobuf-small', type=int, help='CN iobuf_set_options small_pool_count')
    g.add_argument('--cn-crdt', type=int,
                   help='CN nvmf_set_crdt crdt1 (units of 100 ms; default: not sent)')
    g.add_argument('--dn-disk-gib', type=int, default=DEFAULTS['dn_disk_gib'],
                   help='DN disk image size, GiB (default %(default)s)')
    g.add_argument('--dn4', action='store_true', help='a fourth DN (dn4, port 4424)')
    g.add_argument('--addrs', action='store_true',
                   help='a loopback address per process (127.0.0.11 ...), for cuts per pair '
                        '(lab.takeover always has them)')
    g.add_argument('--pools', type=int, default=DEFAULTS['pools'],
                   help='pools where a case can take several (default %(default)s)')
    g.add_argument('--load-seconds', type=float, default=DEFAULTS['load_seconds'])
    g.add_argument('--stop-s', type=float, default=DEFAULTS['stop_s'],
                   help='converge_sweep: how long every lab agent stays stopped under the '
                        'hosts\' writers (default %(default)s; P-65 asks for several minutes)')
    g.add_argument('--no-kernel-host', action='store_true',
                   help='skip the checks through the kernel NVMe/TCP host')
    g.add_argument('--keep-images', action='store_true',
                   help='keep the DN images of a case that passed')
    g.add_argument('--cn-no-zero-on-allocate', dest='cn_zero_on_allocate',
                   action='store_false',
                   help='CNs start with zero-on-allocate off: a measuring configuration only '
                        '(a thin volume then shows old bytes; perf/README.md)')


def options(args=None, needs=None):
    """args with every lab option present (the defaults for the missing ones), then the options
    a case cannot run without (needs: {option: value}, a flow's world_needs) over them; an
    option the lab does not have is refused (ValueError)."""
    ns = argparse.Namespace(**DEFAULTS)
    if args is not None:
        for k, v in vars(args).items():
            setattr(ns, k, v)
    for k, v in (needs or {}).items():
        # a case's own topology (dn4, say), whatever the runner's options say
        if k not in DEFAULTS:
            raise ValueError('no lab option %r' % (k,))
        setattr(ns, k, v)
    return ns


_LAST_EPOCH = [0]


def _next_epoch():
    """The start second of a World, later than every earlier World's of this process."""
    e = max(int(time.time()), _LAST_EPOCH[0] + 1)
    _LAST_EPOCH[0] = e
    return e


def core_mask(cores):
    """The core mask ("0x...") of a layout's cores: a list of CPU ids, or a mask as it is."""
    if isinstance(cores, str) and cores.lower().startswith('0x') and int(cores, 16) > 0:
        return cores
    if (isinstance(cores, (list, tuple)) and cores
            and all(isinstance(c, int) and not isinstance(c, bool) and c >= 0 for c in cores)):
        return hex(sum(1 << c for c in set(cores)))
    raise ValueError('cores %r: a list of CPU ids or a mask (the kit resolves "auto")' % (cores,))


def layout_specs(layout):
    """{process: Spec} of a machine layout's processes (module docstring), in name order."""
    out = {}
    for name, p in sorted((layout.get('processes') or {}).items()):
        role = p.get('role')
        if role not in ('cn', 'dn', 'host') or (role == 'host') != (name == HOST):
            raise ValueError('layout process %s: role %r (cn, dn, or host for the process '
                             'named %s)' % (name, role, HOST))
        port = p.get('port')
        if role != 'host' and not isinstance(port, int):
            raise ValueError('layout process %s: no port' % name)
        out[name] = Spec(role, core_mask(p.get('cores')), int(p['mem_mb']), port,
                         p.get('addr') or LOCALHOST)
    if not any(x.role == 'dn' for x in out.values()) or not any(x.role == 'cn'
                                                                for x in out.values()):
        raise ValueError('a layout needs at least one CN and one DN process')
    return out


BLK4K_BASE_BLOCK_SIZE = 512     # a disk under the option blk4k (dn.py)


def layout_disk(name, disk, default_size):
    """(kind, path, size, traddr, fallocate, block_size, blk4k) of a layout DN's disk entry
    (module docstring); path None for an aio-file disk (the World's image). block_size is the
    disk bdev's own (under blk4k the adapter's base)."""
    disk = disk or {}
    kind = disk.get('kind') or 'aio-file'
    size = int(disk['size_gib'] * sz.GiB) if disk.get('size_gib') else None
    blk4k = disk.get('blk4k', False)
    if not isinstance(blk4k, bool):
        raise ValueError('layout process %s: disk blk4k %r (true or false)' % (name, blk4k))
    if kind == 'aio-file':
        return (kind, None, size or default_size, None, None,
                int(disk.get('block_size') or sz.BLOCK_SIZE), blk4k)
    if kind == 'aio-dev':
        if not disk.get('path'):
            raise ValueError('layout process %s: an aio-dev disk needs its path' % name)
        return (kind, disk['path'], size or 0, None, bool(disk.get('fallocate', False)),
                sz.BLOCK_SIZE, blk4k)
    if kind == 'pcie':
        if not disk.get('traddr'):
            raise ValueError('layout process %s: a pcie disk needs its PCI address (traddr; '
                             'the kit resolves "select")' % name)
        ds = disk.get('lba_ds')
        if ds is not None:
            bs = 1 << int(ds)
        else:
            bs = BLK4K_BASE_BLOCK_SIZE if blk4k else sz.BLOCK_SIZE
        return kind, None, size or 0, disk['traddr'], None, bs, blk4k
    raise ValueError('layout process %s: disk kind %r (aio-file, aio-dev, pcie)' % (name, kind))


def cn_restrict(args):
    """True if the CNs start with dup_host_policy restrict_per_listener: --cn-dup-host when
    given, else args.cn_restrict (True by default; failover.start_world and the perf kit set it
    from their policy)."""
    v = getattr(args, 'cn_dup_host', None)
    if v:
        return v == 'restrict'
    return bool(getattr(args, 'cn_restrict', True))


def init_framework(client, pre_init=(), restrict=False, auto_examine=False):
    """Finish a --wait-for-rpc start-up (spdk_proc.init_framework with the pre_init hook):
    pre_init is a list of (method, params) sent before framework_start_init, for the calls
    that exist only at start-up."""
    client.call('bdev_set_options', {'bdev_auto_examine': auto_examine})
    for method, params in pre_init or ():
        client.call(method, params)
    if restrict:
        client.call('nvmf_set_config', {'dup_host_policy': 'restrict_per_listener'})
    client.call('framework_start_init')
    client.call('framework_wait_init')


class World:
    """One case's processes, record, node folders, RPC logs and cleanups.

    w = World(ctx); w.start_all(); ...; w.close()   (or: with World(ctx) as w: ...)

    needs: the lab options a case cannot run without (a flow's world_needs, e.g. the takeover
    case's {'addrs': True}, campaign.replace_kill's {'dn4': True}), applied over the runner's
    (options(); an unknown option is refused). Attributes: ctx, args (every lab option), dir
    (the case folder), record (model.Record), c (the cluster id), sizes (the default pool's
    SliceSizes), agents (a dict the flows fill: node -> agent), responders (bitmap.Responder
    threads), passed (set True by a case that passed when it closes the World by hand; the
    context manager sets it), layout (the machine layout given, or None: LAYOUT and the
    options)."""

    def __init__(self, ctx, epoch=None, needs=None, layout=None):
        self.ctx = ctx
        self.args = options(getattr(ctx, 'args', None), needs)
        self.layout = layout
        self._specs = None if layout is None else layout_specs(layout)
        self.dir = ctx.tdir
        os.makedirs(self.dir, exist_ok=True)
        self.case = os.path.basename(self.dir.rstrip(os.sep))
        self.record = model.Record(os.path.join(self.dir, 'etcd.json'),
                                   creation_epoch=epoch if epoch is not None else _next_epoch())
        self.c = self.record.cluster
        self.img_dir = os.path.join(IMG_ROOT, names.hex16(self.c))
        self.sizes = sz.SliceSizes(self.args.data_mib * sz.MiB, self.args.max_data_groups,
                                   self.args.md_ratio)
        self.agents = {}
        self.responders = []
        self.passed = None
        self._logs = {}
        self._rpc = {}
        self._stores = {}
        self._cleanups = []
        self._closed = False
        self.flow = {}
        for name in self.dn_names():
            s = self.spec(name)
            if layout is None:
                self.record.add_dn(name, s.port, s.addr, self.image_path(name),
                                   self.args.dn_disk_gib * sz.GiB, sz.BLOCK_SIZE)
                continue
            kind, path, size, traddr, falloc, bs, blk4k = layout_disk(
                name, layout['processes'][name].get('disk'), self.args.dn_disk_gib * sz.GiB)
            self.record.add_dn(name, s.port, s.addr, path or self.image_path(name), size, bs,
                               kind=kind, traddr=traddr, fallocate=falloc, blk4k=blk4k)
        for name in self.cn_names():
            s = self.spec(name)
            self.record.add_cn(name, s.port, s.addr)
        self.record.add_host('kernel', names.KERNEL_HOST_NQN, kernel=True)
        self.record.add_host('spdk', names.SPDK_HOST_NQN)
        log('lab world %s: cluster %s (epoch %d), %s; DNs %s, CNs %s%s', self.case,
            names.hex16(self.c), self.record.creation_epoch, self.sizes, list(self.dn_names()),
            list(self.cn_names()), '; the case needs %s' % needs if needs else '')

    # -- topology ---------------------------------------------------------------------------

    def dn_names(self):
        if self._specs is not None:
            return tuple(n for n, x in self._specs.items() if x.role == 'dn')
        return DNS + ((DN4,) if self.args.dn4 else ())

    def cn_names(self):
        if self._specs is not None:
            return tuple(n for n, x in self._specs.items() if x.role == 'cn')
        return CNS

    def spec(self, name):
        """The process's Spec after the options (cores, memory, address), or the layout's."""
        if self._specs is not None:
            if name not in self._specs:
                raise ValueError('process %s is not in the layout' % name)
            return self._specs[name]
        s = LAYOUT[name]
        cores, mem, addr = s.cores, s.mem_mb, s.addr
        if s.role == 'cn':
            if self.args.cn_cores == 2:
                cores = CN_CORES_DOUBLE[name]
            mem = self.args.cn_mem_mb or mem
        elif s.role == 'dn':
            mem = self.args.dn_mem_mb or mem
            if name == DN4 and self.args.cn_cores == 1:
                cores = DN4_CORES_SINGLE
        else:
            mem = self.args.host_mem_mb or mem
        if not self.args.addrs:
            addr = LOCALHOST
        return Spec(s.role, cores, mem, s.port, addr)

    def role(self, name):
        return self.spec(name).role if self._specs is not None else LAYOUT[name].role

    def addr(self, name):
        return self.spec(name).addr

    def port(self, name):
        return self.spec(name).port

    def listen(self, name):
        """(address, port) of a CN's host-facing listener or a DN's leg listener."""
        s = self.spec(name)
        return s.addr, s.port

    def per_node_addrs(self):
        """True with --addrs (or a layout of several addresses): a CN attaches its legs with
        hostaddr = its own address."""
        if self._specs is not None:
            return len({x.addr for x in self._specs.values()}) > 1
        return bool(self.args.addrs)

    def dn(self, name):
        """The record's Dn of a DN process."""
        return self.record.dn(name)

    def cn(self, name):
        return self.record.cn(name)

    # -- disks ------------------------------------------------------------------------------

    def image_path(self, dn):
        return os.path.join(self.img_dir, '%s.img' % dn)

    def disk_kind(self, dn):
        """The kind of the DN's disk in the record (aio-file unless a layout says otherwise)."""
        return self.record.dn(dn).disk.kind

    def ensure_image(self, dn, size=None):
        """The DN's image file, created sparse if missing."""
        path = self.image_path(dn)
        if not os.path.exists(path):
            os.makedirs(self.img_dir, exist_ok=True)
            with open(path, 'wb') as f:
                f.truncate(size or self.args.dn_disk_gib * sz.GiB)
            log('created DN image %s (%d GiB, sparse)', path, (size or self.args.dn_disk_gib
                                                                * sz.GiB) // sz.GiB)
        return path

    # -- RPC --------------------------------------------------------------------------------

    def rpc_log(self, node_name):
        """The node's RpcLog (<case>/rpc-<node>.jsonl)."""
        lg = self._logs.get(node_name)
        if lg is None:
            lg = lrpc.RpcLog(os.path.join(self.dir, 'rpc-%s.jsonl' % node_name), node_name)
            self._logs[node_name] = lg
        return lg

    def sock(self, name):
        return spdk_proc.sock_path(name)

    def rpc(self, name):
        """The node's agent client (one per node, kept across restarts: it reconnects)."""
        c = self._rpc.get(name)
        if c is None:
            c = lrpc.RecordingClient(self.sock(name), name, self.rpc_log(name), timeout=60.0,
                                     actor=lrpc.AGENT)
            self._rpc[name] = c
        return c

    def client(self, name, actor=lrpc.TEST, log_reads=True, timeout=60.0):
        """A new client of the node (another thread, the worker, a check)."""
        return lrpc.RecordingClient(self.sock(name), name, self.rpc_log(name), timeout=timeout,
                                    actor=actor, log_reads=log_reads)

    def client_factory(self, name, actor=lrpc.RESPONDER, log_reads=False, timeout=10.0):
        """A function returning a new client of the node (for a thread such as a responder)."""
        return lambda: self.client(name, actor=actor, log_reads=log_reads, timeout=timeout)

    def mark(self, name):
        """The position of the node's RPC log (rpc.RpcLog.mark)."""
        return self.rpc_log(name).mark()

    def writes_since(self, name, mark, actor=lrpc.AGENT):
        return self.rpc_log(name).writes_since(mark, actor)

    # -- node folders -----------------------------------------------------------------------

    def node_dir(self, name):
        return os.path.join(self.dir, 'nodes', name)

    def store(self, name):
        """The node's local store (node.DnStore or node.CnStore)."""
        st = self._stores.get(name)
        if st is None:
            role = self.role(name)
            if role == 'dn':
                st = node.DnStore(self.node_dir(name), self.c, self.dn(name).id, name)
            elif role == 'cn':
                st = node.CnStore(self.node_dir(name), self.c, self.cn(name).id, name)
            else:
                st = node.NodeStore(self.node_dir(name), self.c, name)
            self._stores[name] = st
        return st

    def lose_node_files(self, name):
        """Delete every file of the node's local store (a case that loses it)."""
        self.store(name).wipe()
        log('%s: local store deleted', name)

    # -- processes --------------------------------------------------------------------------

    def pre_init(self, name):
        """The start-up-only calls of a process from the options."""
        out = []
        if self.args.addrs:
            out.append(('sock_impl_set_options', dict(SOCK_NO_ZCOPY)))
        if self.role(name) == 'cn':
            io = {}
            if self.args.cn_iobuf_large:
                io['large_pool_count'] = self.args.cn_iobuf_large
            if self.args.cn_iobuf_small:
                io['small_pool_count'] = self.args.cn_iobuf_small
            if io:
                out.append(('iobuf_set_options', io))
            if self.args.cn_crdt is not None:
                out.append(('nvmf_set_crdt', {'crdt1': int(self.args.cn_crdt)}))
        return out

    def proc(self, name):
        return self.ctx.procs.get(name)

    def alive(self, name):
        p = self.proc(name)
        return p is not None and p.alive()

    def start(self, name, pre_init=None, restrict=None):
        """Start (or restart) process name and run its start-up; return its agent client.
        pre_init (list of (method, params)) and restrict (dup_host_policy) default to the
        role's and the options'."""
        s = self.spec(name)
        p = self.ctx.procs.get(name)
        if p is None:
            kw = {}
            if s.role == 'dn' and self.disk_kind(name) == 'pcie':
                kw['pci_allowed'] = [self.record.dn(name).disk.traddr]
            p = spdk_proc.SpdkProc(name, cores=s.cores, mem_mb=s.mem_mb, wait_for_rpc=True,
                                   log_dir=self.dir, log_flags=list(self.args.log_flag or ()),
                                   **kw)
            if name == HOST:
                # the host process's shutdown assert (open_questions.md A17: the lab's SPDK host
                # process can abort at its shutdown; "spdk_for_each_channel: could not find
                # io_device", seconds after its last detach): its stack in the log, so that its
                # caller can be named
                p.asan_extra = 'handle_abort=1'
            self.ctx.procs[name] = p
        if s.role == 'dn' and self.disk_kind(name) == 'aio-file':
            self.ensure_image(name, None if self.layout is None else self.dn(name).disk.size)
        p.start()
        c = self.rpc(name)
        c.close()
        if restrict is None:
            restrict = s.role == 'dn' or (s.role == 'cn' and cn_restrict(self.args))
        with c.as_actor(lrpc.START):
            init_framework(c, self.pre_init(name) if pre_init is None else pre_init, restrict)
            if s.role == 'dn':
                c.bdev_lvol_set_options(zero_on_allocate=False)
                c.nvmf_create_transport('TCP')
            elif s.role == 'cn':
                c.bdev_lvol_set_options(zero_on_allocate=bool(self.args.cn_zero_on_allocate))
                c.bdev_nvme_set_options(**CN_NVME_OPTS)
                c.nvmf_create_transport('TCP')
            else:
                c.bdev_nvme_set_options(**HOST_NVME_OPTS)
        log('%s ready (%s, cores %s, %d MB, %s:%s)', name, s.role, s.cores, s.mem_mb, s.addr,
            s.port)
        return c

    def start_all(self, dns=None, cns=None, host=True):
        """Start the DNs, then the CNs, then the host process."""
        for n in (self.dn_names() if dns is None else dns):
            self.start(n)
        for n in (self.cn_names() if cns is None else cns):
            self.start(n)
        if host:
            self.start(HOST)

    def restart(self, name, **kw):
        return self.start(name, **kw)

    def assert_running(self, name, what):
        """TestFail, with its exit and its log's report lines, if process name is not running
        when a step needs it (spdk_proc.SpdkProc.assert_running)."""
        p = self.proc(name)
        if p is None:
            raise common.TestFail('%s: %s was never started' % (what, name))
        p.assert_running(what)

    def kill(self, name):
        """kill -9 (a crash or a power loss); the agent client reconnects at the next start. A
        process that is not running fails the case (spdk_proc.SpdkProc.kill: a planned kill
        that finds it dead is a crash the case did not make, or a fault that did not happen)."""
        p = self.proc(name)
        if p is None:
            raise common.TestFail('planned kill -9 of %s: it was never started' % name)
        rc = p.kill()
        if name in self._rpc:
            self._rpc[name].close()
        return rc

    def stop(self, name, timeout=30.0):
        """SIGTERM, then SIGKILL after timeout. Returns (rc, hung)."""
        p = self.proc(name)
        res = p.stop(timeout) if p is not None else (None, False)
        if name in self._rpc:
            self._rpc[name].close()
        return res

    def pause(self, name):
        """SIGSTOP; a process that is not running fails the case (spdk_proc.SpdkProc.pause)."""
        p = self.proc(name)
        if p is None:
            raise common.TestFail('planned SIGSTOP of %s: it was never started' % name)
        p.pause()

    def resume(self, name):
        p = self.proc(name)
        if p is not None:
            p.resume()

    # -- threads and cleanups ---------------------------------------------------------------

    def add_responder(self, cn_name, mirror, provider, interval=0.1):
        """Start a data-bitmap responder for mirror on CN cn_name (its own client)."""
        r = bitmap.Responder(self.client_factory(cn_name), mirror, provider, interval)
        r.node = cn_name
        r.start()
        self.responders.append(r)
        return r

    def responder(self, mirror):
        """The running responder of mirror, or None."""
        for r in self.responders:
            if r.mirror == mirror and r.is_alive():
                return r
        return None

    def stop_responders(self, cn_name=None, mirrors=None):
        """Stop the responders of a CN (or all), or of the named mirrors."""
        keep = []
        for r in self.responders:
            if ((cn_name is None or getattr(r, 'node', None) == cn_name)
                    and (mirrors is None or r.mirror in mirrors)):
                r.stop()
            else:
                keep.append(r)
        self.responders = keep

    def on_close(self, fn, desc=None):
        """Run fn() at close, before the processes stop (latest first)."""
        self._cleanups.append((fn, desc or getattr(fn, '__name__', 'cleanup')))

    def save_flow(self, **kv):
        """Merge measurements into <case>/flow.json."""
        self.flow.update(kv)
        node.atomic_write_json(os.path.join(self.dir, 'flow.json'), self.flow)

    def close(self, passed=None):
        """Clean up, every step tried: the cleanups, the responders, host, the CNs, the DNs,
        the images of a case that passed. Returns the problems met (also logged): a cleanup's
        exception, or the problems it returns (a list of texts, as KernelHost.close and
        SpdkHost.close do). A problem keeps the DN images (the case fails: __exit__)."""
        if self._closed:
            return []
        self._closed = True
        if passed is None:
            passed = bool(self.passed)
        problems = []
        for fn, desc in reversed(self._cleanups):
            try:
                res = fn()
            except Exception as e:  # noqa: BLE001 - every step is tried
                problems.append('%s: %s' % (desc, lrpc.err_text(e)))
                continue
            if isinstance(res, (list, tuple)):
                problems += ['%s: %s' % (desc, x) for x in res if x]
        self._cleanups = []
        self.stop_responders()
        for a in list(self.agents.values()):
            # an agent's hydrator threads end with the case (clones.stop)
            st = getattr(a, 'clone_state', None)
            if st is not None:
                for h in list(st.hydrators.values()):
                    h.stop(timeout=30.0)
                st.hydrators.clear()
        order = [HOST] + list(reversed(self.cn_names())) + list(self.dn_names())
        for name in order:
            p = self.proc(name)
            if p is not None and p.alive():
                try:
                    p.stop(30.0)
                except Exception as e:  # noqa: BLE001
                    problems.append('stop %s: %s' % (name, e))
        for c in self._rpc.values():
            c.close()
        if problems:
            passed = False
        if passed and not self.args.keep_images:
            shutil.rmtree(self.img_dir, ignore_errors=True)
        elif os.path.isdir(self.img_dir):
            log('DN images kept in %s', self.img_dir)
        for lg in self._logs.values():
            lg.close()
        try:
            self.record.save()
        except OSError as e:
            problems.append('record: %s' % e)
        for p in problems:
            log('world close: %s', p)
        return problems

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        if self.passed is None:
            self.passed = exc_type is None
        problems = self.close()
        if problems and exc_type is None:
            # a case that passed but left something behind (a disconnect or a detach that
            # failed, a clean-up that raised) fails: the next case must not inherit it
            self.passed = False
            raise common.TestFail('the case passed, but its clean-up failed: %s'
                                  % '; '.join(problems))
        return False

    # -- misc -------------------------------------------------------------------------------

    def dump(self, name, obj):
        """Write obj as JSON to <case>/<name> (evidence)."""
        with open(os.path.join(self.dir, name), 'w') as f:
            json.dump(obj, f, indent=1, sort_keys=True)

    def require_test_vm(self):
        """Exit unless on a marked test VM (before any nvme command)."""
        common.require_test_vm()

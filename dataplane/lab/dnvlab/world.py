# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The lane topology of the lab: one World per case and repetition.

Each lab node is a machine of its role: a test build of dnv_tgt started with the role's start-up
config, and the node's Go agents (the test build of the agent, dnv-agent-test) beside it, which
the lab's scripted worker drives over gRPC (8 vCPUs, 4096 x 2 MiB hugepages):

  process        cores        hugepage MB  port   gRPC    address (--addrs)  role
  cn_a           0x1 (0x3)    1024         4420   24420   127.0.0.11         CN A
  cn_b           0x4 (0xc)    1024         4430   24430   127.0.0.12         CN B
  dn1, dn2, dn3  0x10, 0x20,  768 each     4421   24421   127.0.0.21 to .23  DNs
                 0x40                      to     to
                                           4423   24423
  dn4 (--dn4)    0x8 (0x40)   768          4424   24424   127.0.0.24         a DN holding no leg
                                                                             yet
  host           0x80         768          -      -       127.0.0.1          the SPDK host (a
                                                                             dnv_tgt whose
                                                                             bdev_nvme reaches
                                                                             both CNs; no agent)

Each CN runs on one core by default (--cn-cores 1), which leaves cores 1 and 3 to the kernel
initiator, the host tools, the agents and the lab's own Python; --cn-cores 2 gives the CNs 0x3
and 0xc. dn4 takes core 3 (0x8) with --cn-cores 1 and shares dn3's core (0x40) with --cn-cores 2.
5120 MB with three DNs, 5888 MB with dn4. Every reactor busy-polls.

Ports: a node's NVMe/TCP listener (a CN's host-facing one, a DN's leg one) is its port, its
agent's gRPC endpoint is port + GRPC_PORT_OFFSET (a layout's grpc_port), both on the node's
address. With --dn-shared every DN node's agent runs beside dn1's dnv_tgt (a DN machine of
several disks: dn1's process name, cores and memory); each agent keeps its own disk, gRPC port,
listener port and local store.

Four slices (--slices 4) keep these sizes: a four-slice pool has 24 bdev_nvme controllers per
CN at 3 legs (about half a MiB of DMA memory each, against a CN's fixed pools) and takes 1536
MiB of each DN's disk with one data group (sides of whole 64 MiB extents: a slice's sides of 9
and 257 MiB take 1 and 5). A case that needs more gets it through its world_needs
(--cn-mem-mb, --dn-disk-gib).

The start of a machine (World.start; start_all starts the DNs, the CNs, then the host):

  dnv_tgt  spdk_proc.SpdkProc with --json <case>/dnv-tgt-<process>.json --huge-unlink --no-pci
           --disable-cpumask-locks, socket /var/tmp/dnv_<process>.sock, log <case>/<process>.log.
           The JSON (node_config) is the role's start-up config (deploy/dnv/dnv-tgt-<role>.json
           of the stage or the repository: ROLE_CONFIG_DIR, $DNV_ROLE_CONFIG_DIR when set) with
           the case's additions: a CN's iobuf_set_options (--cn-iobuf-large, --cn-iobuf-small)
           and nvmf_set_crdt (--cn-crdt). The host process's is the World's own (host_config):
           auto-examine off, socket zero copy off, bdev_nvme_set_options HOST_NVME_OPTS.
           dnv_tgt's loader applies the config through the socket, so the World waits for
           framework_wait_init, then checks dnv_tgt_get_info (tgt_info_problems: TestFail; the
           answer stays in World.tgt_info).
  agents   AGENT_BIN (bin/dnv-agent-test of the stage, $DNV_AGENT_TEST when set), as root in
           a session of its own, its log <case>/agent-<node>.log (each start appends a line
           with its command), its folder <case>/agents/<node>/:
             dn  --disk <image file, block device or PCI address> --disk-kind aio|pcie [--blk4k]
                 --tgt-socket <its process's socket> --grpc-network tcp
                 --grpc-address <address>:<gRPC port> --tr-type tcp --adr-fam ipv4
                 --tr-addr <address> --tr-svc-id <port> --local-store <folder>/store
                 --log-level <--agent-log-level> --test-wrap-file <folder>/wrap.json
             cn  the same without the disk's flags, with --leg-src-addr <address> when the
                 processes do not all share one address (--addrs, or a layout of several
                 addresses: World.per_node_addrs; its legs and clone sources leave from its
                 address, so that a drop by that address cuts them), with --test-hold-dir
                 <folder>/hold, and DNV_LAB_MUTANT in its environment when World.mutant names
                 a mutant (default: the lab's own DNV_LAB_MUTANT)
           then wait_agent: GetDnSize (GetCnSize) answers, then GetDnInfo (GetCnInfo) answers a
           code other than AGENT_STARTING (6, the agent's startup pass runs), within
           AGENT_START_S. An agent refuses a dnv_tgt without its role's settings (it stays
           starting), so a CN under --cn-dup-host allow or --cn-no-zero-on-allocate is refused
           before anything starts (agent_refusal: TestFail).

What a case does to a machine (the agent of a DN node or a CN node is named by the node):

  kill, stop                 the machine's agents, then its dnv_tgt: SIGKILL (a crash, a power
                             loss), or SIGTERM then SIGKILL after the timeout
  machine_reset              kill, then start (a reboot)
  kill_tgt, start_tgt,       dnv_tgt alone; its agents keep running and see a new instance
  restart_tgt
  pause, resume              SIGSTOP, SIGCONT of dnv_tgt
  kill_agent, stop_agent,    one agent alone (its local store kept; lose_node_files deletes it)
  start_agent, restart_agent,
  pause_agent, resume_agent
  hold, unhold, reached,     a CN agent's hold folder: <event>.hold stops a pass at that timeline
  wait_reached               event once it wrote <event>.<sp>.reached, until the hold is gone
                             (at most 120 s); while one is set, the lab's calls to that agent
                             are bounded at 195 s, not 75 s (agent_client)
  set_wraps, wraps           a DN agent's wrap file: {side alias or "disk": {"kind": ...}}, read
                             at the start of every converge
  agent_mark, agent_records, an agent's log: its JSON records from a mark on, the methods of its
  agent_writes_since         mutating calls to dnv_tgt ("tgt rpc" records of a method
                             is_read_method refuses)

DN disks: sparse image files under /var/tmp/dnvtest/lab/<cluster id>/<dn>.img (--dn-disk-gib
GiB, made at the agent's start), deleted at the end of a case that passed (kept for a failed
one; scripts/vm/clean.sh removes them between runs).

A machine layout (World(ctx, layout=...): the performance kit's, perf/README.md) replaces the
table above: every process of layout["processes"] with its role (cn, dn, host; the host process
is named "host"), cores (a list of CPU ids, or a mask), mem_mb, port, grpc_port (default port +
GRPC_PORT_OFFSET) and addr (default 127.0.0.1); a DN's disk {kind, size_gib, path, traddr,
fallocate, block_size, lba_ds, blk4k} of one of the DN's disk kinds: aio-file (an image as
above, size_gib or --dn-disk-gib, of block_size 4096, or 512 under blk4k), aio-dev (the block
device path, 4096), pcie (the drive at traddr: its process starts with that PCI address allowed
instead of --no-pci; its namespace's block size from lba_ds, the LBA format the kit read, else
512 under blk4k and 4096 without). blk4k (the agent's --blk4k: dnv_blk4k between the disk and
the store) goes into the record as it is, with the disk's own block size, and the agent refuses
what it cannot take. The options --cn-cores, --addrs, --dn4, --dn-shared and the --*-mem-mb
ones then do not apply. The layout must be resolved ("auto" cores and "select" disks are the
kit's to resolve).

The record (model.Record, <case>/etcd.json) gets the DNs, the CNs and the lane's two hosts at
construction; its cluster creation epoch is the World's start second (each World of a run gets
a later one), so names and NQNs of one case never decode as another's.

Every process is registered in ctx.procs (an agent as agent-<node>, AgentProc), so the runner's
Ctx.close() checks its exit and its log (sanitizer reports, failed asserts, Go's panics).

Close (always, also after a failure; World is a context manager): the registered cleanups in
reverse order (loads, kernel host disconnects, firewall), the agents, then
host, the CNs (SIGTERM: a store unloads at shutdown), the DNs; the DN images if the case passed;
then the residue: a process of the World that still runs. A clean-up that fails (raises, or
returns its problems) or a residue fails a case that had passed, and keeps its images.
"""

import argparse
import collections
import copy
import json
import os
import re
import shutil
import signal
import subprocess
import time
import uuid

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import ROOT_DIR, model, names, node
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

# The tree the repository-root inputs come from: the repository for dataplane/, the stage root
# for <stage>/dnv (a stage keeps the repository's paths of these inputs)
TOP_DIR = os.path.dirname(ROOT_DIR)
# The roles' start-up configs (dnv-tgt-<role>.json), $DNV_ROLE_CONFIG_DIR when set
ROLE_CONFIG_DIR = os.environ.get('DNV_ROLE_CONFIG_DIR') or os.path.join(TOP_DIR, 'deploy', 'dnv')
# The test build of the agent ("go build -tags dnvtest"), $DNV_AGENT_TEST when set
AGENT_BIN = os.environ.get('DNV_AGENT_TEST') or os.path.join(TOP_DIR, 'bin', 'dnv-agent-test')
# An agent's gRPC port: its node's NVMe/TCP port plus this (below Linux's ephemeral ports)
GRPC_PORT_OFFSET = 20000
# The agent's starting code (common.ReplyCodeStarting): its startup pass has not ended, or it
# does not accept the dnv_tgt it reaches
AGENT_STARTING = 6
# How long a started agent gets to answer and end its startup pass (a DN agent loads its store
# in it: 60 s + 1 ms per metadata page)
AGENT_START_S = 180.0
AGENT_POLL_S = 0.2
AGENT_CALL_S = 5.0              # one probe call
AGENT_STOP_S = 30.0             # SIGTERM, then SIGKILL
# The environment variable of the CN agent's mutant (cmd/dnv-agent/cn_dnvtest.go)
MUTANT_ENV = 'DNV_LAB_MUTANT'
# The agent reads every flag from DNV_AGENT_<FLAG> too: none of the lab's environment leaks in
AGENT_ENV_PREFIX = 'DNV_AGENT_'
# The probes of wait_agent per role: (the size call, which answers as soon as gRPC serves; the
# info call, which answers AGENT_STARTING until the startup pass ends)
AGENT_PROBES = {'dn': ('GetDnSize', 'GetDnInfo'), 'cn': ('GetCnSize', 'GetCnInfo')}
# A line of a Go agent's log that is a crash (cn_smoke.sh's crash check)
GO_CRASH_RE = re.compile(r'^(panic: |fatal error: )')
# The record of a call to dnv_tgt in an agent's log (agent/tgt's MsgRpc)
MSG_TGT_RPC = 'tgt rpc'
# Methods that read although no word of theirs is "get" (agent/tgt's IsRead)
READS_BY_NAME = frozenset(['dnv_tgt_probe_bdev', 'dnv_mirror_read_superblock', 'dnvtest_read_raw'])

# A CN's initiator options (mirror/design/CONTRACTS.md 4; the CN role's start-up config carries
# them), for a process the World does not start from a role's config (the kit's stock spdk_tgt)
CN_NVME_OPTS = {'timeout_us': 0, 'action_on_timeout': 'none', 'bdev_retry_count': 0,
                'tcp_connect_timeout_ms': 3000}
# The host process: a path error is retried on another path only with a retry count; every
# error completion counted by its status (bdev_get_iostat "nvme_error")
HOST_NVME_OPTS = {'bdev_retry_count': 3, 'nvme_error_stat': True}
# Socket zero copy off (the roles' configs carry it too). SPDK turns it off by itself only for a
# socket whose address is assigned to a loopback interface (spdk_net_is_loopback); 127.0.0.11 and
# the others are routed to lo, not assigned, and with zero copy on, a read at queue depth 1 from
# a CN to a DN takes about 44 ms on the lane.
SOCK_NO_ZCOPY = {'impl_name': 'posix', 'enable_zerocopy_send_server': False,
                 'enable_zerocopy_send_client': False}
# The api_version of dnv_tgt_get_info that the lab is written for (decision row 145)
TGT_API_VERSION = 2

# The options of the lab suite (world.add_args) and their defaults
DEFAULTS = {
    'slices': 1, 'legs': 3, 'data_mib': 256, 'max_data_groups': 4, 'md_ratio': sz.MD_RATIO,
    'lease_ms': model.LEASE_MS, 'deadline_ms': model.DEADLINE_MS, 'hold_ms': model.HOLD_MS,
    'grace_s': 30.0, 'cn_mem_mb': None, 'dn_mem_mb': None, 'host_mem_mb': None,
    'cn_cores': 1, 'cn_restrict': True, 'cn_dup_host': None, 'cn_iobuf_large': None,
    'cn_iobuf_small': None,
    'cn_crdt': None, 'dn_disk_gib': 4, 'dn4': False, 'dn_shared': False, 'addrs': False,
    'pools': 1, 'load_seconds': 10.0, 'stop_s': 180.0, 'no_kernel_host': False,
    'keep_images': False, 'log_flag': [], 'agent_log_level': 'info',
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
                        'restrict_per_listener; allow: SPDK\'s default, which the CN agent '
                        'refuses)')
    g.add_argument('--cn-iobuf-large', type=int, help='CN iobuf_set_options large_pool_count')
    g.add_argument('--cn-iobuf-small', type=int, help='CN iobuf_set_options small_pool_count')
    g.add_argument('--cn-crdt', type=int,
                   help='CN nvmf_set_crdt crdt1 (units of 100 ms; default: not sent)')
    g.add_argument('--dn-disk-gib', type=int, default=DEFAULTS['dn_disk_gib'],
                   help='DN disk image size, GiB (default %(default)s)')
    g.add_argument('--dn4', action='store_true', help='a fourth DN (dn4, port 4424)')
    g.add_argument('--dn-shared', action='store_true',
                   help="every DN node's agent beside one DN-role dnv_tgt, dn1's (a DN machine "
                        'of several disks)')
    g.add_argument('--addrs', action='store_true',
                   help='a loopback address per process (127.0.0.11 ...), for cuts per pair '
                        '(lab.takeover always has them)')
    g.add_argument('--pools', type=int, default=DEFAULTS['pools'],
                   help='pools where a case can take several (default %(default)s)')
    g.add_argument('--load-seconds', type=float, default=DEFAULTS['load_seconds'])
    g.add_argument('--stop-s', type=float, default=DEFAULTS['stop_s'],
                   help='converge_sweep: how long every lab agent stays stopped under the '
                        'hosts\' writers (default %(default)s; several minutes)')
    g.add_argument('--no-kernel-host', action='store_true',
                   help='skip the checks through the kernel NVMe/TCP host')
    g.add_argument('--keep-images', action='store_true',
                   help='keep the DN images of a case that passed')
    g.add_argument('--agent-log-level', choices=('debug', 'info', 'warn'),
                   default=DEFAULTS['agent_log_level'],
                   help="the Go agents' --log-level (default %(default)s: every mutating call "
                        'to dnv_tgt is logged)')
    g.add_argument('--cn-no-zero-on-allocate', dest='cn_zero_on_allocate',
                   action='store_false',
                   help='CNs start with zero-on-allocate off: a measuring configuration only, '
                        'which the CN agent refuses (perf/README.md)')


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
        gp = p.get('grpc_port')
        if gp is not None and (not isinstance(gp, int) or isinstance(gp, bool) or gp <= 0):
            raise ValueError('layout process %s: grpc_port %r' % (name, gp))
        out[name] = Spec(role, core_mask(p.get('cores')), int(p['mem_mb']), port,
                         p.get('addr') or LOCALHOST)
    if not any(x.role == 'dn' for x in out.values()) or not any(x.role == 'cn'
                                                                for x in out.values()):
        raise ValueError('a layout needs at least one CN and one DN process')
    return out


BLK4K_BASE_BLOCK_SIZE = 512     # a disk under the option blk4k (the agent's --blk4k)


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
    """Finish the --wait-for-rpc start-up of a process the World does not start from a role's
    config (the kit's stock spdk_tgt; spdk_proc.init_framework with a hook): pre_init is a list
    of (method, params) sent before framework_start_init, for the calls that exist only at
    start-up."""
    client.call('bdev_set_options', {'bdev_auto_examine': auto_examine})
    for method, params in pre_init or ():
        client.call(method, params)
    if restrict:
        client.call('nvmf_set_config', {'dup_host_policy': 'restrict_per_listener'})
    client.call('framework_start_init')
    client.call('framework_wait_init')


def is_uuid(text):
    """True if text is a UUID of RFC 4122's variant in its lower-case text form
    (8-4-4-4-12 hex digits)."""
    try:
        u = uuid.UUID(text)
    except (AttributeError, TypeError, ValueError):
        return False
    return str(u) == text and u.variant == uuid.RFC_4122


def tgt_info_problems(info, earlier=None):
    """Problems of a process's dnv_tgt_get_info answer ([] = none; decision row 145): an
    api_version other than TGT_API_VERSION, an instance that is not a UUID (is_uuid), or the
    instance of earlier, the answer of the node's earlier process (each start makes a new
    one)."""
    if not isinstance(info, dict):
        return ['the answer %r is not an object' % (info,)]
    out = []
    v = info.get('api_version')
    if type(v) is not int or v != TGT_API_VERSION:
        out.append('api_version %r, want %d' % (v, TGT_API_VERSION))
    inst = info.get('instance')
    if not is_uuid(inst):
        out.append('instance %r is not a UUID' % (inst,))
    elif isinstance(earlier, dict) and earlier.get('instance') == inst:
        out.append('instance %s is the earlier process\'s' % inst)
    return out


# -- start-up configs (dnv_tgt --json) ------------------------------------------------------------

def role_config_path(role):
    """The role's start-up config, dnv-tgt-<role>.json of ROLE_CONFIG_DIR."""
    if role not in ('dn', 'cn'):
        raise ValueError('role %r has no start-up config (dn or cn)' % (role,))
    return os.path.join(ROLE_CONFIG_DIR, 'dnv-tgt-%s.json' % role)


def load_role_config(role):
    """The role's start-up config (a dict in SPDK's subsystem-config form)."""
    path = role_config_path(role)
    try:
        with open(path) as f:
            cfg = json.load(f)
    except (OSError, ValueError) as e:
        raise common.TestFail('the %s role\'s start-up config %s: %s (make -C dataplane stage '
                              'puts deploy/dnv into the stage)' % (role, path, e))
    if not isinstance(cfg, dict) or not isinstance(cfg.get('subsystems'), list):
        raise common.TestFail('%s: no "subsystems" list' % path)
    return cfg


def _subsystem(cfg, name, make=False):
    for s in cfg['subsystems']:
        if s.get('subsystem') == name:
            return s
    if not make:
        return None
    s = {'subsystem': name, 'config': []}
    cfg['subsystems'].append(s)
    return s


def config_params(cfg, subsystem, method):
    """The params of method in subsystem's config, or None when the config has no such call."""
    s = _subsystem(cfg, subsystem)
    for e in (s or {}).get('config') or ():
        if e.get('method') == method:
            return e.get('params')
    return None


def config_set(cfg, subsystem, method, params, first=False):
    """Give method in subsystem's config these params: its entry replaced, else a new entry
    (the subsystem made when missing), first or last in the subsystem's list."""
    s = _subsystem(cfg, subsystem, make=True)
    conf = s.setdefault('config', [])
    for e in conf:
        if e.get('method') == method:
            e['params'] = params
            return cfg
    entry = {'method': method, 'params': params}
    if first:
        conf.insert(0, entry)
    else:
        conf.append(entry)
    return cfg


def config_drop(cfg, subsystem, method):
    """Remove method from subsystem's config (nothing when it has none)."""
    s = _subsystem(cfg, subsystem)
    if s is not None:
        s['config'] = [e for e in s.get('config') or () if e.get('method') != method]
    return cfg


def host_config():
    """The host process's start-up config: auto-examine off, socket zero copy off, the host's
    bdev_nvme options."""
    return {'subsystems': [
        {'subsystem': 'sock', 'config': [
            {'method': 'sock_impl_set_options', 'params': dict(SOCK_NO_ZCOPY)}]},
        {'subsystem': 'bdev', 'config': [
            {'method': 'bdev_set_options', 'params': {'bdev_auto_examine': False}},
            {'method': 'bdev_nvme_set_options', 'params': dict(HOST_NVME_OPTS)}]},
    ]}


def agent_refusal(cfg, role):
    """Why the role's Go agent refuses a dnv_tgt started with cfg, in the settings the lab's
    options change ('' = it accepts them; agent/dataplane.go checks every setting):
    dup_host_policy restrict_per_listener, zero_on_allocate off on a DN and on on a CN."""
    out = []
    pol = (config_params(cfg, 'nvmf', 'nvmf_set_config') or {}).get('dup_host_policy')
    if pol != 'restrict_per_listener':
        out.append('dup_host_policy is %s, not restrict_per_listener' % (pol or 'allow'))
    zoa = (config_params(cfg, 'bdev', 'bdev_lvol_set_options') or {}).get('zero_on_allocate')
    want = role == 'cn'
    if zoa is not want:
        out.append('zero_on_allocate is %s, not %s' % (zoa, want))
    return '; '.join(out)


# -- the agents ------------------------------------------------------------------------------------

def agent_disk_kind(kind):
    """The agent's --disk-kind of a record's disk kind (aio-file and aio-dev are aio)."""
    if kind in ('aio-file', 'aio-dev'):
        return 'aio'
    if kind == 'pcie':
        return 'pcie'
    raise ValueError('disk kind %r (aio-file, aio-dev, pcie)' % (kind,))


def is_read_method(method):
    """True for a dnv_tgt method that changes nothing (agent/tgt's IsRead): one of whose
    underscore-separated words is "get", and dnv_tgt_probe_bdev, dnv_mirror_read_superblock and
    dnvtest_read_raw."""
    return method in READS_BY_NAME or 'get' in str(method).split('_')


def log_records(text):
    """The JSON records of an agent's log text (a line that is no JSON object is skipped: the
    World's start lines, a panic's stack)."""
    out = []
    for ln in text.splitlines():
        ln = ln.strip()
        if not ln.startswith('{'):
            continue
        try:
            rec = json.loads(ln)
        except ValueError:
            continue
        if isinstance(rec, dict):
            out.append(rec)
    return out


def tgt_writes(records):
    """The methods of the mutating calls to dnv_tgt that records hold ("tgt rpc" records of a
    method is_read_method refuses), in their order."""
    return [r.get('method') for r in records
            if r.get('msg') == MSG_TGT_RPC and not is_read_method(r.get('method') or '')]


_STALE_KILLED = set()


def kill_stale_agents(binary):
    """SIGKILL every process running binary (an agent an earlier run left; the lane is the lab's
    alone), once per binary and lab process. Returns the pids killed."""
    real = os.path.realpath(binary)
    if real in _STALE_KILLED:
        return []
    _STALE_KILLED.add(real)
    out = []
    for d in os.listdir('/proc'):
        if not d.isdigit():
            continue
        try:
            exe = os.readlink(os.path.join('/proc', d, 'exe'))
        except OSError:
            continue
        if exe.endswith(' (deleted)'):
            exe = exe[:-len(' (deleted)')]
        if exe != real:
            continue
        try:
            os.kill(int(d), signal.SIGKILL)
            out.append(int(d))
        except OSError:
            continue
    if out:
        log('killed leftover agents %s (%s)', out, binary)
    return out


class AgentProc:
    """One Go agent process of a lab node (dnv-agent-test dn|cn): its command line, environment
    and log, started by this (root) Python process in a session of its own so that a kill
    reaches the agent itself. It answers what dnv_lane.Ctx.close (spdk_proc.stop_all) reads of
    a process: alive, stop, past_exits, exit_problem, sanitizer_report (Go's panics and fatal
    errors in its log)."""

    def __init__(self, name, cmd, env, log_path):
        self.name = name
        self.cmd = list(cmd)
        self.env = dict(env)
        self.log_path = log_path
        self.popen = None
        self.log_offset = 0
        self.starts = 0
        self.expected_exit = False
        self.exit_note = ''
        self.findings = []
        self.past_exits = []
        self._scanned = None

    def start(self):
        refusal = common.marker_refusal()
        if refusal:
            raise spdk_proc.ProcError(refusal)
        if os.geteuid() != 0:
            raise spdk_proc.ProcError('the agents run as root beside dnv_tgt (run the lab with '
                                      'sudo)')
        if not os.access(self.cmd[0], os.X_OK):
            raise spdk_proc.ProcError('%s is missing or not executable (make -C dataplane stage '
                                      'builds it into the stage)' % self.cmd[0])
        if self.alive():
            raise spdk_proc.ProcError('%s is already running (pid %d)'
                                      % (self.name, self.popen.pid))
        kill_stale_agents(self.cmd[0])
        self._close_run()
        os.makedirs(os.path.dirname(self.log_path) or '.', exist_ok=True)
        logf = open(self.log_path, 'ab')
        self.log_offset = logf.tell()
        logf.write(('\n==== %s start #%d at %s: %s\n' % (
            self.name, self.starts + 1, time.strftime('%Y-%m-%d %H:%M:%S'),
            ' '.join(self.cmd))).encode())
        logf.flush()
        self.expected_exit = False
        self.exit_note = ''
        try:
            self.popen = subprocess.Popen(self.cmd, stdout=logf, stderr=subprocess.STDOUT,
                                          stdin=subprocess.DEVNULL, env=self.env,
                                          start_new_session=True, close_fds=True)
        finally:
            logf.close()
        self.starts += 1
        log('started %s pid %d', self.name, self.popen.pid)
        return self

    def alive(self):
        return self.popen is not None and self.popen.poll() is None

    @property
    def pid(self):
        return self.popen.pid if self.popen else None

    def _close_run(self):
        """Before a restart: the ended run's log scanned, and its exit kept if it was
        unexpected or unclean."""
        if self.popen is None or self.alive():
            return
        self._scan_after_exit()
        prob = self.exit_problem()
        if prob and prob not in self.past_exits:
            self.past_exits.append(prob)

    def dead_problem(self):
        """The exit and the crash lines of an agent that ended by itself ('' when it runs or
        was stopped or killed by the World)."""
        if self.popen is None or self.alive() or self.expected_exit:
            return ''
        self._scan_after_exit()
        found = [f for f in self.findings if f.startswith(self.name + ':')]
        return '%s%s' % (self.exit_problem(), '; log: %s' % ' | '.join(found[:3])
                         if found else '')

    def kill(self):
        """SIGKILL. An agent that is not running fails the case (common.TestFail): a planned
        kill that finds it dead is a crash the case did not make."""
        if not self.alive():
            if self.popen is None:
                why = 'it was never started'
            elif self.expected_exit:
                why = 'it was already %s' % self.exit_note
            else:
                why = self.dead_problem()
            raise common.TestFail('planned kill -9 of %s, but it was not running: %s'
                                  % (self.name, why))
        self.expected_exit = True
        self.exit_note = 'killed (SIGKILL)'
        os.kill(self.popen.pid, signal.SIGKILL)
        rc = self._wait(10.0)
        log('killed %s (SIGKILL), rc %s', self.name, rc)
        self._scan_after_exit()
        return rc

    def stop(self, timeout=AGENT_STOP_S):
        """SIGTERM, then SIGKILL after timeout. Returns (rc, hung)."""
        if self.popen is None:
            return None, False
        if not self.alive():
            self._scan_after_exit()
            return self.popen.returncode, False
        self.expected_exit = True
        self.exit_note = 'stopped (SIGTERM)'
        try:
            os.kill(self.popen.pid, signal.SIGCONT)
        except OSError:
            pass
        os.kill(self.popen.pid, signal.SIGTERM)
        rc = self._wait(timeout)
        hung = False
        if rc is None:
            hung = True
            log('%s did not exit within %.0f s of SIGTERM; sending SIGKILL', self.name, timeout)
            os.kill(self.popen.pid, signal.SIGKILL)
            rc = self._wait(10.0)
            self.exit_note = 'hung on SIGTERM, killed'
        log('stopped %s, rc %s', self.name, rc)
        self._scan_after_exit()
        return rc, hung

    def pause(self):
        """SIGSTOP: the agent stops answering, its sockets open."""
        if not self.alive():
            raise common.TestFail('planned SIGSTOP of %s, but it was not running' % self.name)
        os.kill(self.popen.pid, signal.SIGSTOP)
        log('paused %s (SIGSTOP)', self.name)

    def resume(self):
        if self.alive():
            os.kill(self.popen.pid, signal.SIGCONT)
            log('resumed %s (SIGCONT)', self.name)

    def _wait(self, timeout):
        try:
            return self.popen.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            return None

    def _read_log(self, from_offset=None):
        try:
            with open(self.log_path, 'rb') as f:
                if from_offset:
                    f.seek(from_offset)
                return f.read().decode(errors='replace')
        except OSError:
            return ''

    def log_tail(self, n=30):
        return '\n'.join(self._read_log(self.log_offset).splitlines()[-n:])

    def _scan_after_exit(self):
        if self._scanned == self.log_offset:
            return []
        self._scanned = self.log_offset
        found = [ln.strip() for ln in self._read_log(self.log_offset).splitlines()
                 if GO_CRASH_RE.match(ln)]
        if found:
            self.findings.extend('%s: %s' % (self.name, f) for f in found)
            log('CRASH REPORT in %s (%s):\n  %s', self.log_path, self.name,
                '\n  '.join(found[:20]))
        return found

    def sanitizer_report(self):
        """Go's panics and fatal errors found after every exit so far (and in the live log)."""
        if self.alive():
            return self.findings + ['%s: %s' % (self.name, ln.strip())
                                    for ln in self._read_log(self.log_offset).splitlines()
                                    if GO_CRASH_RE.match(ln)]
        if self.popen is not None:
            self._scan_after_exit()
        return list(self.findings)

    def exit_problem(self):
        """A string if the last exit was unexpected or unclean, else ''."""
        if self.popen is None or self.alive():
            return ''
        rc = self.popen.returncode
        if not self.expected_exit:
            return '%s exited unexpectedly with rc %s' % (self.name, rc)
        if self.exit_note.startswith('stopped') and rc not in (0, None):
            return '%s exited with rc %s after SIGTERM' % (self.name, rc)
        if self.exit_note.startswith('hung'):
            return '%s hung on SIGTERM' % self.name
        return ''


def _goagents():
    """The lab's gRPC module (goagents: Client, and schema(), the generated classes), imported
    at the first agent call."""
    from . import goagents
    return goagents


class World:
    """One case's machines, record, agents, RPC logs and cleanups.

    w = World(ctx); w.start_all(); ...; w.close()   (or: with World(ctx) as w: ...)

    needs: the lab options a case cannot run without (a flow's world_needs, e.g. the takeover
    case's {'addrs': True}, campaign.replace_kill's {'dn4': True}), applied over the runner's
    (options(); an unknown option is refused). Attributes: ctx, args (every lab option), dir (the
    case folder), record (model.Record), c (the cluster id), sizes (the default pool's SliceSizes),
    agents ({node: AgentProc}, the Go agents started), passed (set True by a case that passed when
    it closes the World by hand; the context manager sets it), layout (the machine layout given, or
    None: LAYOUT and the options), tgt_info (process -> the dnv_tgt_get_info answer of its latest
    start), mutant (the CN agents' DNV_LAB_MUTANT; '' for none)."""

    def __init__(self, ctx, epoch=None, needs=None, layout=None):
        self.ctx = ctx
        self.args = options(getattr(ctx, 'args', None), needs)
        self.layout = layout
        self._specs = None if layout is None else layout_specs(layout)
        self._grpc_ports = {} if layout is None else {
            n: p['grpc_port'] for n, p in layout['processes'].items() if p.get('grpc_port')}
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
        self.passed = None
        self.tgt_info = {}
        self.mutant = os.environ.get(MUTANT_ENV, '')
        self._logs = {}
        self._rpc = {}
        self._agent_clients = {}
        self._holds = {}                # node -> the events its agent is held at (hold())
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
        log('lab world %s: cluster %s (epoch %d), %s; DNs %s, CNs %s%s%s', self.case,
            names.hex16(self.c), self.record.creation_epoch, self.sizes, list(self.dn_names()),
            list(self.cn_names()), '; the DNs share %s\'s dnv_tgt' % self.tgt_of(DNS[0])
            if self.shared_dn() else '', '; the case needs %s' % needs if needs else '')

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
        """True with --addrs (or a layout of several addresses): a CN agent starts with
        --leg-src-addr its own address (agent_command), so it attaches its legs with hostaddr =
        that address."""
        if self._specs is not None:
            return len({x.addr for x in self._specs.values()}) > 1
        return bool(self.args.addrs)

    def shared_dn(self):
        """True when every DN node's agent runs beside one dnv_tgt (--dn-shared, no layout)."""
        return self._specs is None and bool(self.args.dn_shared)

    def tgt_of(self, name):
        """The process (dnv_tgt) of node name: dn1's for every DN node with --dn-shared, else the
        node's own."""
        if self.shared_dn() and self.role(name) == 'dn':
            return self.dn_names()[0]
        return name

    def nodes_of(self, proc):
        """The DN and CN nodes whose agents run beside process proc (none for the host)."""
        return tuple(n for n in self.dn_names() + self.cn_names() if self.tgt_of(n) == proc)

    def has_host(self):
        """True if the World has the host process (a layout may leave it out)."""
        return self._specs is None or HOST in self._specs

    def machines(self, role=None):
        """The processes of the World (DN machines, CN machines, the host), or of one role."""
        out = []
        for n in self.dn_names() + self.cn_names() + ((HOST,) if self.has_host() else ()):
            p = self.tgt_of(n)
            if p not in out and (role is None or self.role(p) == role):
                out.append(p)
        return tuple(out)

    def dn(self, name):
        """The record's Dn of a DN process."""
        return self.record.dn(name)

    def cn(self, name):
        return self.record.cn(name)

    def node_id(self, name):
        """The record's id of a DN or CN node."""
        role = self.role(name)
        if role == 'dn':
            return self.record.dn(name).id
        if role == 'cn':
            return self.record.cn(name).id
        raise ValueError('%s has no agent' % name)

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
        """The RPC socket of node name's dnv_tgt."""
        return spdk_proc.sock_path(self.tgt_of(name))

    def rpc(self, name):
        """The World's client of node name's dnv_tgt (one per node, kept across restarts: it
        reconnects)."""
        c = self._rpc.get(name)
        if c is None:
            c = lrpc.RecordingClient(self.sock(name), name, self.rpc_log(name), timeout=60.0,
                                     actor=lrpc.AGENT)
            self._rpc[name] = c
        return c

    def client(self, name, actor=lrpc.TEST, log_reads=True, timeout=60.0):
        """A new client of node name's dnv_tgt (another thread, the worker, a check)."""
        return lrpc.RecordingClient(self.sock(name), name, self.rpc_log(name), timeout=timeout,
                                    actor=actor, log_reads=log_reads)

    def mark(self, name):
        """The position of the node's RPC log (rpc.RpcLog.mark)."""
        return self.rpc_log(name).mark()

    def writes_since(self, name, mark, actor=lrpc.AGENT):
        return self.rpc_log(name).writes_since(mark, actor)

    def _close_clients(self, proc):
        for n in set(self.nodes_of(proc)) | {proc}:
            if n in self._rpc:
                self._rpc[n].close()

    # -- agent folders ----------------------------------------------------------------------

    def agent_dir(self, name):
        """<case>/agents/<node>/: the Go agent's local store (store/), its wrap file (DN) or its
        hold folder (CN)."""
        return os.path.join(self.dir, 'agents', name)

    def agent_store_dir(self, name):
        """The agent's --local-store folder."""
        return os.path.join(self.agent_dir(name), 'store')

    def agent_store_files(self, name):
        """The names of the files in the agent's local store, sorted."""
        d = self.agent_store_dir(name)
        try:
            return sorted(f for f in os.listdir(d) if os.path.isfile(os.path.join(d, f)))
        except FileNotFoundError:
            return []

    def lose_node_files(self, name):
        """Delete every file of the agent's local store (a node that lost it); the agent reads
        its store at its next start."""
        d = self.agent_store_dir(name)
        gone = self.agent_store_files(name)
        for f in gone:
            os.unlink(os.path.join(d, f))
        if os.path.isdir(d):
            node.fsync_dir(d)
        log('%s: local store deleted (%d files)', name, len(gone))
        return gone

    def config_path(self, proc):
        """<case>/dnv-tgt-<process>.json: the start-up config the process starts with."""
        return os.path.join(self.dir, 'dnv-tgt-%s.json' % proc)

    # -- start-up configs -------------------------------------------------------------------

    def node_config(self, proc):
        """The start-up config of process proc (module docstring): its role's with the case's
        additions; the host process's own."""
        role = self.role(proc)
        if role == 'host':
            return host_config()
        cfg = copy.deepcopy(load_role_config(role))
        if role == 'cn':
            io = {}
            if self.args.cn_iobuf_large:
                io['large_pool_count'] = int(self.args.cn_iobuf_large)
            if self.args.cn_iobuf_small:
                io['small_pool_count'] = int(self.args.cn_iobuf_small)
            if io:
                config_set(cfg, 'iobuf', 'iobuf_set_options', io)
            if self.args.cn_crdt is not None:
                config_set(cfg, 'nvmf', 'nvmf_set_crdt', {'crdt1': int(self.args.cn_crdt)},
                           first=True)
            if not cn_restrict(self.args):
                config_drop(cfg, 'nvmf', 'nvmf_set_config')
            if not self.args.cn_zero_on_allocate:
                config_set(cfg, 'bdev', 'bdev_lvol_set_options', {'zero_on_allocate': False})
        return cfg

    def write_node_config(self, proc):
        """Write process proc's start-up config to config_path; the path and the config."""
        cfg = self.node_config(proc)
        path = self.config_path(proc)
        node.atomic_write_json(path, cfg)
        return path, cfg

    # -- dnv_tgt ----------------------------------------------------------------------------

    def proc(self, name):
        """The SpdkProc of node name's dnv_tgt (None before its first start)."""
        return self.ctx.procs.get(self.tgt_of(name))

    def alive(self, name):
        """True if node name's dnv_tgt runs."""
        p = self.proc(name)
        return p is not None and p.alive()

    def start_tgt(self, name):
        """Start (or start again) the dnv_tgt of node name with its start-up config
        (write_node_config), wait for its framework, check its dnv_tgt_get_info
        (tgt_info_problems: TestFail); return the World's client of it. The agents of the
        machine are neither started nor stopped."""
        proc = self.tgt_of(name)
        s = self.spec(proc)
        path, _cfg = self.write_node_config(proc)
        p = self.ctx.procs.get(proc)
        if p is None:
            kw = {}
            pci = [self.record.dn(n).disk.traddr for n in self.nodes_of(proc)
                   if self.role(n) == 'dn' and self.disk_kind(n) == 'pcie']
            if pci:
                kw['pci_allowed'] = pci
            p = spdk_proc.SpdkProc(proc, cores=s.cores, mem_mb=s.mem_mb, wait_for_rpc=False,
                                   log_dir=self.dir, log_flags=list(self.args.log_flag or ()),
                                   extra_args=['--json', path], **kw)
            if proc == HOST:
                # the host process's shutdown assert (open_questions.md A17: the lab's SPDK host
                # process can abort at its shutdown; "spdk_for_each_channel: could not find
                # io_device", seconds after its last detach): its stack in the log, so that its
                # caller can be named
                p.asan_extra = 'handle_abort=1'
            self.ctx.procs[proc] = p
        p.start()
        c = self.rpc(proc)
        c.close()
        try:
            with c.as_actor(lrpc.START):
                # the loader runs the config through the socket: the socket answers first
                ready = c.call('framework_wait_init')
                info = c.dnv_tgt_get_info()
        except Exception:
            # a config the process refused ends it: its exit and its log's report lines
            p.assert_running('the start-up of %s with %s' % (proc, path))
            raise
        common.check(ready is True, '%s: framework_wait_init answered %r' % (proc, ready))
        probs = tgt_info_problems(info, self.tgt_info.get(proc))
        common.check(not probs, '%s: dnv_tgt_get_info: %s' % (proc, '; '.join(probs)))
        self.tgt_info[proc] = info
        log('%s ready (%s, cores %s, %d MB, %s:%s; instance %s)', proc, s.role, s.cores,
            s.mem_mb, s.addr, s.port, info['instance'])
        return c

    def kill_tgt(self, name):
        """kill -9 of node name's dnv_tgt alone (a data-plane crash: its agents keep running).
        A process that is not running fails the case (spdk_proc.SpdkProc.kill: a planned kill
        that finds it dead is a crash the case did not make, or a fault that did not happen)."""
        proc = self.tgt_of(name)
        p = self.ctx.procs.get(proc)
        if p is None:
            raise common.TestFail('planned kill -9 of %s: it was never started' % proc)
        rc = p.kill()
        self._close_clients(proc)
        return rc

    def restart_tgt(self, name, kill=True):
        """dnv_tgt of node name killed (kill: SIGKILL; else SIGTERM) and started again, its
        agents running throughout; the seconds the start took."""
        if kill:
            self.kill_tgt(name)
        else:
            self.stop_tgt(name)
        t0 = time.monotonic()
        self.start_tgt(name)
        return time.monotonic() - t0

    def stop_tgt(self, name, timeout=30.0):
        """SIGTERM of node name's dnv_tgt alone, then SIGKILL after timeout. Returns (rc,
        hung)."""
        p = self.proc(name)
        res = p.stop(timeout) if p is not None else (None, False)
        self._close_clients(self.tgt_of(name))
        return res

    def assert_running(self, name, what):
        """TestFail, with its exit and its log's report lines, if node name's dnv_tgt is not
        running when a step needs it (spdk_proc.SpdkProc.assert_running)."""
        p = self.proc(name)
        if p is None:
            raise common.TestFail('%s: %s was never started' % (what, self.tgt_of(name)))
        p.assert_running(what)

    def pause(self, name):
        """SIGSTOP of node name's dnv_tgt; a process that is not running fails the case
        (spdk_proc.SpdkProc.pause)."""
        p = self.proc(name)
        if p is None:
            raise common.TestFail('planned SIGSTOP of %s: it was never started'
                                  % self.tgt_of(name))
        p.pause()

    def resume(self, name):
        p = self.proc(name)
        if p is not None:
            p.resume()

    # -- agents -----------------------------------------------------------------------------

    def grpc_port(self, name):
        """The gRPC port of node name's agent: the layout's grpc_port, else port +
        GRPC_PORT_OFFSET."""
        if name in self._grpc_ports:
            return int(self._grpc_ports[name])
        return int(self.spec(name).port) + GRPC_PORT_OFFSET

    def agent_addr(self, name):
        """"address:port" of node name's agent (gRPC)."""
        return '%s:%d' % (self.addr(name), self.grpc_port(name))

    def agent_log_path(self, name):
        return os.path.join(self.dir, 'agent-%s.log' % name)

    def wrap_file(self, name):
        """A DN agent's --test-wrap-file."""
        return os.path.join(self.agent_dir(name), 'wrap.json')

    def hold_dir(self, name):
        """A CN agent's --test-hold-dir."""
        return os.path.join(self.agent_dir(name), 'hold')

    def agent_command(self, name):
        """The command line of node name's agent (module docstring)."""
        role = self.role(name)
        if role not in AGENT_PROBES:
            raise ValueError('%s (%s) has no agent' % (name, role))
        addr, port = self.listen(name)
        cmd = [AGENT_BIN, role]
        if role == 'dn':
            d = self.record.dn(name).disk
            cmd += ['--disk', d.traddr if d.kind == 'pcie' else d.path,
                    '--disk-kind', agent_disk_kind(d.kind)]
            if d.blk4k:
                cmd.append('--blk4k')
        cmd += ['--tgt-socket', self.sock(name),
                '--grpc-network', 'tcp', '--grpc-address', self.agent_addr(name),
                '--tr-type', 'tcp', '--adr-fam', 'ipv4', '--tr-addr', addr,
                '--tr-svc-id', str(port),
                '--local-store', self.agent_store_dir(name),
                '--log-level', self.args.agent_log_level]
        if role == 'dn':
            cmd += ['--test-wrap-file', self.wrap_file(name)]
        else:
            if self.per_node_addrs():
                cmd += ['--leg-src-addr', addr]
            cmd += ['--test-hold-dir', self.hold_dir(name)]
        return cmd

    def agent_env(self, name):
        """The environment of node name's agent: the lab's without DNV_AGENT_* (the agent reads
        its flags from those too) and DNV_LAB_MUTANT, which a CN agent gets from World.mutant."""
        env = {k: v for k, v in os.environ.items()
               if not k.startswith(AGENT_ENV_PREFIX) and k != MUTANT_ENV}
        if self.role(name) == 'cn' and self.mutant:
            env[MUTANT_ENV] = self.mutant
        return env

    def agent_alive(self, name):
        a = self.agents.get(name)
        return a is not None and a.alive()

    def start_agent(self, name, wait=True):
        """Start (or start again) node name's agent: its folders, a DN's image, the command of
        agent_command; then, with wait, wait_agent. Returns the AgentProc."""
        os.makedirs(self.agent_store_dir(name), exist_ok=True)
        if self.role(name) == 'cn':
            os.makedirs(self.hold_dir(name), exist_ok=True)
        elif self.disk_kind(name) == 'aio-file':
            self.ensure_image(name, None if self.layout is None else self.dn(name).disk.size)
        a = self.agents.get(name)
        cmd, env = self.agent_command(name), self.agent_env(name)
        if a is None:
            a = AgentProc('agent-%s' % name, cmd, env, self.agent_log_path(name))
            self.agents[name] = a
            self.ctx.procs[a.name] = a
        else:
            a.cmd, a.env = cmd, env
        self._drop_agent_client(name)
        a.start()
        if wait:
            self.wait_agent(name)
        return a

    def start_agents(self, name, wait=True):
        """The agents of node name's machine that do not run, started (start_agent), then each
        waited for (wait_agent)."""
        started = []
        for n in self.nodes_of(self.tgt_of(name)):
            if not self.agent_alive(n):
                self.start_agent(n, wait=False)
                started.append(n)
        if wait:
            self.wait_agents(started)
        return started

    def kill_agent(self, name):
        """kill -9 of node name's agent alone (dnv_tgt serves on); an agent that is not running
        fails the case. Returns its exit status."""
        a = self.agents.get(name)
        if a is None:
            raise common.TestFail('planned kill -9 of %s\'s agent: it was never started' % name)
        self._drop_agent_client(name)
        return a.kill()

    def stop_agent(self, name, timeout=AGENT_STOP_S):
        """SIGTERM of node name's agent, then SIGKILL after timeout. Returns (rc, hung)."""
        a = self.agents.get(name)
        self._drop_agent_client(name)
        return a.stop(timeout) if a is not None else (None, False)

    def restart_agent(self, name, kill=True, wait=True):
        """Node name's agent killed (kill: SIGKILL; else SIGTERM) and started again over its
        local store; the seconds from the start until it answered (wait), or until it was
        started."""
        if kill:
            self.kill_agent(name)
        else:
            self.stop_agent(name)
        t0 = time.monotonic()
        self.start_agent(name, wait=wait)
        return time.monotonic() - t0

    def pause_agent(self, name):
        """SIGSTOP of node name's agent (it stops answering; dnv_tgt serves on)."""
        a = self.agents.get(name)
        if a is None:
            raise common.TestFail('planned SIGSTOP of %s\'s agent: it was never started' % name)
        a.pause()

    def resume_agent(self, name):
        a = self.agents.get(name)
        if a is not None:
            a.resume()

    def agent_client(self, name):
        """The lab's gRPC client of node name's agent (goagents), one per node, dropped when the
        agent stops or starts again. While the case holds the agent at an event (hold()), its
        calls' bound is the worker's plus the hook's own bound (goagents.HELD_CALL_TIMEOUT_S):
        the converge waits at the hold as long as the case acts there."""
        ga = _goagents()
        c = self._agent_clients.get(name)
        if c is None:
            c = ga.Client(self.agent_addr(name))
            self._agent_clients[name] = c
        c.timeout = ga.HELD_CALL_TIMEOUT_S if self._holds.get(name) else ga.CALL_TIMEOUT_S
        return c

    def _drop_agent_client(self, name):
        c = self._agent_clients.pop(name, None)
        if c is not None:
            try:
                c.close()
            except Exception:  # noqa: BLE001 - a client of a dead agent
                pass

    def agent_probe(self, name, stage):
        """One probe of node name's agent: stage 'size' (GetDnSize or GetCnSize: the agent
        serves gRPC) or 'info' (GetDnInfo or GetCnInfo). Returns the reply; a gRPC error
        raises."""
        ga = _goagents()
        role = self.role(name)
        size_m, info_m = AGENT_PROBES[role]
        method = size_m if stage == 'size' else info_m
        key = 'dn_id' if role == 'dn' else 'cn_id'
        req = getattr(ga.schema(), method + 'Request')(cluster_id=self.c,
                                                       **{key: self.node_id(name)})
        return self.agent_client(name).call(method, req, timeout=AGENT_CALL_S)

    def wait_agent(self, name, timeout=AGENT_START_S):
        """Wait until node name's agent serves and its startup pass is over, as
        integtest/dnagentctl's --wait does: the size call answers, then the info call answers a
        code other than AGENT_STARTING. Returns the seconds waited. TestFail when the agent ends
        (its exit and its log's end), or at timeout with its last answer (an agent that refuses
        its dnv_tgt stays starting; the details say why)."""
        a = self.agents.get(name)
        if a is None:
            raise common.TestFail('%s: its agent was never started' % name)
        t0 = time.monotonic()
        stage, last = 'size', None
        while True:
            if not a.alive():
                raise common.TestFail('%s: the agent ended during its start (%s); its log ends:'
                                      '\n%s' % (name, a.dead_problem() or a.exit_note,
                                                a.log_tail(30)))
            try:
                rep = self.agent_probe(name, stage)
                if stage == 'size':
                    stage = 'info'
                    continue
                code = rep.agent_reply.code
                if code != AGENT_STARTING:
                    dt = time.monotonic() - t0
                    log('%s: agent ready at %s in %.1f s (code %d)', name, self.agent_addr(name),
                        dt, code)
                    return dt
                last = 'starting: %s' % (rep.agent_reply.details or '(no details)')
            except (ImportError, TypeError, ValueError):
                raise           # no generated classes or grpc, or a request of the wrong form
            except Exception as e:  # noqa: BLE001 - retried until the bound
                last = '%s: %s' % (type(e).__name__, e)
            if time.monotonic() - t0 > timeout:
                raise common.TestFail('%s: the agent at %s did not end its start within %.0f s '
                                      '(%s call; last: %s)' % (name, self.agent_addr(name),
                                                               timeout, stage, last))
            time.sleep(AGENT_POLL_S)

    def wait_agents(self, nodes, timeout=AGENT_START_S):
        """wait_agent for each node, within one bound; {node: seconds}."""
        t0 = time.monotonic()
        out = {}
        for n in nodes:
            out[n] = self.wait_agent(n, max(1.0, timeout - (time.monotonic() - t0)))
        return out

    # -- the agents' test hooks ---------------------------------------------------------------

    def hold(self, name, event):
        """Make CN node name's agent stop at timeline event (its <event>.hold file; the marks of
        an earlier hold of the event deleted first). Returns the hold file."""
        d = self.hold_dir(name)
        os.makedirs(d, exist_ok=True)
        for f in os.listdir(d):
            if f.startswith(event + '.') and f.endswith('.reached'):
                os.unlink(os.path.join(d, f))
        path = os.path.join(d, event + '.hold')
        with open(path, 'w'):
            pass
        self._holds.setdefault(name, set()).add(event)
        log('%s: hold at %s', name, event)
        return path

    def unhold(self, name, event):
        """Let CN node name's agent go on past event (its hold file deleted)."""
        self._holds.get(name, set()).discard(event)
        try:
            os.unlink(os.path.join(self.hold_dir(name), event + '.hold'))
        except FileNotFoundError:
            return False
        log('%s: hold at %s released', name, event)
        return True

    def reached(self, name, event):
        """The pools (ids) whose pass reached event on CN node name's agent while it was held
        (its <event>.<sp>.reached marks), sorted."""
        d = self.hold_dir(name)
        try:
            files = os.listdir(d)
        except FileNotFoundError:
            return []
        out = []
        for f in files:
            head, sep, sp = f[:-len('.reached')].rpartition('.') if f.endswith('.reached') \
                else ('', '', '')
            if sep and head == event:
                try:
                    out.append(int(sp, 16))
                except ValueError:
                    continue
        return sorted(out)

    def wait_reached(self, name, event, sp=None, timeout=120.0, poll=0.05):
        """Wait until CN node name's agent reached event (of pool sp, or of any pool); the
        seconds waited. TestFail at timeout, or when the agent ends."""
        t0 = time.monotonic()
        while True:
            got = self.reached(name, event)
            if got and (sp is None or int(sp) in got):
                return time.monotonic() - t0
            if not self.agent_alive(name):
                raise common.TestFail('%s: the agent ended before it reached %s' % (name, event))
            if time.monotonic() - t0 > timeout:
                raise common.TestFail('%s: the agent did not reach %s%s within %.0f s'
                                      % (name, event, '' if sp is None else
                                         ' of pool %s' % names.hex16(int(sp)), timeout))
            time.sleep(poll)

    def wraps(self, name):
        """DN node name's wrap file: {side alias or "disk": {"kind": ...}} ({} when absent)."""
        return node.read_json(self.wrap_file(name), {})

    def set_wraps(self, name, entries):
        """Write DN node name's wrap file ({side alias or "disk": {"kind": "error" or
        "delay"}}); the agent reads it at its next converge."""
        for k, v in entries.items():
            if not isinstance(v, dict) or v.get('kind') not in ('error', 'delay') or (
                    k == 'disk' and v.get('kind') != 'error'):
                raise ValueError('wrap %r: %r (error or delay; the disk takes error)' % (k, v))
        os.makedirs(self.agent_dir(name), exist_ok=True)
        node.atomic_write_json(self.wrap_file(name), dict(entries))
        log('%s: wrap file %s', name, json.dumps(entries, sort_keys=True))
        return self.wrap_file(name)

    # -- the agents' logs ---------------------------------------------------------------------

    def agent_mark(self, name):
        """The size of node name's agent log now (a mark for agent_records)."""
        try:
            return os.path.getsize(self.agent_log_path(name))
        except OSError:
            return 0

    def agent_records(self, name, since=0):
        """The JSON records of node name's agent log from mark since on (log_records)."""
        try:
            with open(self.agent_log_path(name), 'rb') as f:
                f.seek(since or 0)
                return log_records(f.read().decode(errors='replace'))
        except OSError:
            return []

    def agent_writes_since(self, name, since=0):
        """The methods of the mutating calls to dnv_tgt node name's agent logged from mark since
        on (tgt_writes; logged at the info level, --agent-log-level)."""
        return tgt_writes(self.agent_records(name, since))

    # -- machines -------------------------------------------------------------------------------

    def start(self, name, agents=True, wait=True):
        """Start machine name (node name's process): its dnv_tgt (start_tgt), then its agents
        (start_agents; agents False: none), waited for (wait). Returns the World's client of
        dnv_tgt. A CN whose start-up config its agent would refuse (agent_refusal) fails before
        anything starts."""
        proc = self.tgt_of(name)
        role = self.role(proc)
        if agents and role in AGENT_PROBES:
            why = agent_refusal(self.node_config(proc), role)
            common.check(not why, '%s: the %s agent refuses this dnv_tgt: %s'
                         % (proc, role, why))
        c = self.start_tgt(proc)
        if agents:
            self.start_agents(proc, wait=wait)
        return c

    def start_all(self, dns=None, cns=None, host=True):
        """Start the DN machines, then the CN machines (dnv_tgt, then the agents), then the host
        process; then wait for every agent started."""
        started = []
        for role, given in (('dn', dns), ('cn', cns)):
            procs = self.machines(role) if given is None else \
                tuple(dict.fromkeys(self.tgt_of(n) for n in given))
            for p in procs:
                self.start(p, wait=False)
                started += self.nodes_of(p)
        if host:
            self.start(HOST)
        return self.wait_agents(started)

    def restart(self, name, **kw):
        """Start machine name again after the case stopped or killed it (start)."""
        return self.start(name, **kw)

    def kill(self, name, tgt_first=False):
        """kill -9 of machine name (a crash, a power loss): its agents, then its dnv_tgt
        (tgt_first: its dnv_tgt, then its agents, for a kill timed inside one of dnv_tgt's
        RPCs: an agent's kill and reap take milliseconds). An agent or a process that ended by
        itself fails the case. Returns dnv_tgt's exit status."""
        proc = self.tgt_of(name)
        p = self.ctx.procs.get(proc)
        if p is None:
            raise common.TestFail('planned kill -9 of %s: it was never started' % proc)
        rc = None
        if tgt_first:
            rc = p.kill()
        for n in self.nodes_of(proc):
            a = self.agents.get(n)
            if a is None:
                continue
            if a.alive():
                self.kill_agent(n)
            elif a.dead_problem():
                raise common.TestFail('planned kill -9 of %s, but its agent had ended: %s'
                                      % (proc, a.dead_problem()))
        if not tgt_first:
            rc = p.kill()
        self._close_clients(proc)
        return rc

    def machine_reset(self, name, wait=True):
        """Machine name killed (kill) and started again (start): a reboot. The seconds the start
        took."""
        self.kill(name)
        t0 = time.monotonic()
        self.start(name, wait=wait)
        return time.monotonic() - t0

    def stop(self, name, timeout=30.0):
        """Machine name stopped: its agents (SIGTERM), then its dnv_tgt (SIGTERM; SIGKILL after
        timeout). Returns dnv_tgt's (rc, hung)."""
        proc = self.tgt_of(name)
        for n in self.nodes_of(proc):
            if n in self.agents:
                self.stop_agent(n)
        p = self.ctx.procs.get(proc)
        res = p.stop(timeout) if p is not None else (None, False)
        self._close_clients(proc)
        return res

    # -- cleanups ---------------------------------------------------------------------------

    def on_close(self, fn, desc=None):
        """Run fn() at close, before the processes stop (latest first)."""
        self._cleanups.append((fn, desc or getattr(fn, '__name__', 'cleanup')))

    def save_flow(self, **kv):
        """Merge measurements into <case>/flow.json."""
        self.flow.update(kv)
        node.atomic_write_json(os.path.join(self.dir, 'flow.json'), self.flow)

    def residue(self):
        """The processes of the World that still run (texts)."""
        out = []
        for n, a in sorted(self.agents.items()):
            if a.alive():
                out.append('residue: %s still runs (pid %s)' % (a.name, a.pid))
        for proc in self.machines():
            p = self.ctx.procs.get(proc)
            if p is not None and p.alive():
                out.append('residue: %s still runs (pid %s)' % (proc, p.pid))
        return out

    def close(self, passed=None):
        """Clean up, every step tried: the cleanups, the agents, host, the CNs,
        the DNs, the images of a case that passed. Returns the problems met (also logged): a
        cleanup's exception, or the problems it returns (a list of texts, as KernelHost.close and
        SpdkHost.close do), and the residue. A problem keeps the DN images (the case fails:
        __exit__)."""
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
        for n in list(self._agent_clients):
            self._drop_agent_client(n)
        for n in list(self.cn_names()) + list(self.dn_names()):
            a = self.agents.get(n)
            if a is not None and a.alive():
                try:
                    a.stop(AGENT_STOP_S)
                except Exception as e:  # noqa: BLE001
                    problems.append('stop %s: %s' % (a.name, e))
        order = [HOST] + list(reversed(self.machines('cn'))) + list(self.machines('dn'))
        for name in order:
            p = self.ctx.procs.get(name)
            if p is not None and p.alive():
                try:
                    p.stop(30.0)
                except Exception as e:  # noqa: BLE001
                    problems.append('stop %s: %s' % (name, e))
        for c in self._rpc.values():
            c.close()
        problems += self.residue()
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
            # failed, a clean-up that raised, a process still running) fails: the next case
            # must not inherit it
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

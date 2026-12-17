#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unclean-load time of an lvol store against the size of its metadata region.

The unclean-load measurement of the full-stack prototype: the metadata ratios 10, 25 and 100
(docs/DECISIONS.md rows 15 and 19; row 137: the batched scan, the region still fixed in size;
row 138: 10 is the slice stores' default ratio), relative numbers only on a shared test lane.
perf/README.md says what it measures and how to run it.

Why the size matters: a load after a crash (super block "not clean") reads the whole metadata
region, from page 0 to md_len, used or not (bs_recover in blobstore/spdk/lib/blob/blobstore.c);
a clean load reads the masks instead. md_len is ratio x clusters / 100
(num_md_pages_per_cluster_ratio of bdev_lvol_create_lvstore), so the unclean load grows with the
reserved region, not with what is in use. With fork changes 61 and 62 (upstream reviews 29524
and 29525) every lvol store load, this script's too, takes the batched scan: the region in reads
of up to 256 pages, up to 16 at a time (recovery_qd), then the chains and extent pages of the
blobs it found, the masks rebuilt serially. The serial scan reads one page at a time, each read
sent when the one before has completed. So a dirty load's reads are about md_len / 256 for the
scan, not md_len, its io_share can pass 1, and its us/page is the load's seconds over the
region's pages, not one read's cost: the batched scan's figures do not compare with the serial
scan's (perf/README.md, "Output").

For each base and ratio, in a fresh dnv_tgt process 'uc' (one core, auto examine off):
  1. base   aio: a sparse file of --slice-gib (256 GiB) under --work-dir, an aio bdev on it
                 (no fallocate, so every scan read is a real read);
            malloc (optional, --bases aio,malloc): the CPU floor, a malloc bdev of --malloc-mib
                 with the ratio scaled by slice clusters / malloc clusters, so that md_len is
                 the aio store's
            nvme (optional, --bases nvme --nvme-traddr BDF: a machine with drives, the AWS
                 box): the drive at that PCI address over userspace NVMe (the process runs
                 with -A <bdf> instead of --no-pci; the drive must be bound to vfio-pci or
                 uio_pci_generic before), bdev_nvme_attach_controller {trtype PCIe}, its
                 namespace 1 of 4096-byte blocks, and the first --slice-gib of it as the base
                 (bdev_split_create, one split): the aio store's size on a real drive. With
                 --nvme-blk4k (a drive of 512-byte blocks, as the dnv stack's DNs have it under
                 the disk option blk4k): the namespace of 512-byte blocks, dnv_blk4k over it
                 (ucnvme4k, 4096-byte blocks), and the split over the adapter (ucnvme4kp0), so
                 that the store sees 4096-byte blocks as the DNs' stores do; made again after
                 each restart (the adapter keeps nothing). A namespace of 4096-byte blocks with
                 the option stops the configuration (a drive with a 4096-byte format is the
                 owner's to decide), one of 512 without it too (the message names the option)
  2. store  bdev_lvol_create_lvstore, 1 MiB clusters, clear method none, the ratio; its
            total_md_pages must be ratio x clusters / 100
  3. fill   --lvols thin lvols of --windows x 512 MiB, one 4 KiB dnvtest_io write at the start
            of each 512-cluster window (one extent page per window)
  4. --reps times:
       clean  clean unload, then the timed load
       dirty  a metadata change first (rename the store and back: a store marks itself dirty
              only at its first metadata write after a load), then aio: kill -9, restart,
              bdev_aio_create of the same file; nvme: kill -9, restart, the controller and the
              split again; malloc: unload with abandon (its memory would not survive a kill);
              then the timed load
     The timed load is bdev_lvol_load_lvstore on an open RPC connection: the seconds of the
     RPC, which answers once the store and every lvol are open. Checks per load: a dirty load
     logged "Performing recovery on blobstore" once, a clean one not at all; every lvol was
     found and opened; total_md_pages, used_md_pages and free_clusters equal the filled
     store's.
  5. every written block reads back with its seed; clean unload, SIGTERM stop with no sanitizer
     report and no unclean exit; the image is removed.

Output, stdout and <run>/test.log:
  UNCLEAN ratio=<r> md_pages=<n> kind=clean|dirty rep=<k> seconds=<s> base=<b> reads=... ...
    one line per sample, as it is taken (reads, read_wait_s: the base's bdev_get_iostat
    deltas; read_wait_s sums the reads' latencies, so it exceeds seconds when reads overlap;
    the malloc base's dirty seconds are the scan's CPU floor: perf/README.md, "Output"); a
    sample of the nvme base under the adapter ends with adapter=dnv_blk4k
  UNCLEAN-NVME traddr=<bdf> ns_block_size=<n> adapter=dnv_blk4k|none base=<bdev> ...
    one line per nvme configuration, at its first attach: what the store sits on
  UNCLEAN-TABLE ...   median, min and max seconds per base, ratio and kind; us per md page for
                      the dirty rows ("-" for the clean ones: a clean load does not scan the region)
  UNCLEAN-FIT ...     least squares of the median seconds on md_pages, per base and kind: for dirty
                      loads the cost per page (us_per_page), for clean loads the dependence of the
                      time on the region's size (region_dependence_us_per_page)
  UNCLEAN-STATUS ...
  DNV-RESULT measure.unclean PASS   every configuration ran to the end with its checks (there
                                    is no pass bar on the numbers); else FAIL <reason>, exit 1
Files in <results>/unclean_<timestamp>/ (<results> is DNV_RESULTS_DIR, default results/vm under
the dnv root): unclean.json (every sample, rewritten after each configuration), summary.txt
(the lines above; scripts/vm-run.sh copies it into the run's summary), test.log, and per
configuration <base>_r<ratio>/uc.log (the process log). The image never lies under a results
folder: the VM's run folder is copied back with rsync, which would expand a sparse file.

Runs only on a test VM with the marker /etc/dnv-test-vm (common.ensure_root), as root (it
re-executes itself with sudo), from a dnv stage (dnv_tgt: the fill uses dnvtest_io):
    scripts/vm-run.sh --variant release measure-unclean [-- --quick]   (from the build host)
    python3 -B dnv/perf/unclean_load.py [--quick] [--bases aio,malloc] (on the VM, stage root)
    python3 -B dnv/perf/unclean_load.py --bases nvme,malloc --nvme-traddr <bdf>   (real drives)
    python3 -B dnv/perf/unclean_load.py --bases nvme,malloc --nvme-traddr <bdf> --nvme-blk4k
                                                       (a drive of 512-byte blocks: the AWS box)
--plan prints the configurations and starts nothing (no marker needed).
"""

import sys
sys.dont_write_bytecode = True

import argparse
import datetime
import json
import os
import platform
import re
import signal
import statistics
import time
import traceback

# The harness (common.py, spdk_proc.py) and python/dnv_rpc.py, found as the harness's own
# programs find them: perf/ sits beside mirror/ and python/ under the dnv root (the repository
# folder, or <stage>/dnv in a stage); common.py derives every path from its own location.
PERF_DIR = os.path.dirname(os.path.abspath(__file__))
HARNESS_DIR = os.path.join(os.path.dirname(PERF_DIR), 'mirror', 'test', 'harness')
if HARNESS_DIR not in sys.path:
    sys.path.insert(0, HARNESS_DIR)

import common  # noqa: E402
from common import MiB, TestFail, check, log  # noqa: E402
import spdk_proc  # noqa: E402
from spdk_proc import SpdkProc  # noqa: E402

BLOCK = 4096                        # bdev block size and md page size
CLUSTER = MiB                       # the default cluster (docs/DECISIONS.md row 19)
PAGES_PER_CLUSTER = CLUSTER // BLOCK
WINDOW_CLUSTERS = 512               # clusters one extent page maps (4 KiB md pages)
WINDOW_BLOCKS = WINDOW_CLUSTERS * CLUSTER // BLOCK
LVS = 'lvsu'
LVS_TMP = 'lvsu_d'
BASE = 'ucbase'
NVME_CTRLR = 'ucnvme'               # base nvme: the controller, its namespace ucnvmen1, and the
NVME_NS = NVME_CTRLR + 'n1'         # split of --slice-gib over it, the base ucnvmen1p0
NVME_BASE = NVME_NS + 'p0'
NVME_BLK4K = NVME_CTRLR + '4k'      # --nvme-blk4k: dnv_blk4k over the namespace, the split over
NVME_BASE_BLK4K = NVME_BLK4K + 'p0' # it the base ucnvme4kp0
BLK4K_BASE_SIZE = 512               # the namespace's block size under --nvme-blk4k
ADAPTER = 'dnv_blk4k'
BASES = ('aio', 'malloc', 'nvme')
PROC = 'uc'                         # socket /var/tmp/dnv_uc.sock
IMG_NAME = 'unclean_slice.img'
RECOVERY_LINE = 'Performing recovery on blobstore'
EBUSY = -16
DEFAULT_WORK_DIR = '/var/tmp/dnvtest/unclean'

FULL = {'slice_gib': 256, 'ratios': '10,25,100', 'lvols': 64, 'windows': 4, 'reps': 3}
QUICK = {'slice_gib': 16, 'ratios': '10,100', 'lvols': 8, 'windows': 2, 'reps': 1}

# Lines of the final report (also written to summary.txt).
REPORT = []


def emit(line):
    """A result line: stdout, test.log and the report."""
    log.raw(line)
    REPORT.append(line)


# ---------------------------------------------------------------------------
# Configurations
# ---------------------------------------------------------------------------

def plan_configs(a):
    """[{base, ratio, lvs_ratio, clusters, md_pages, mem_mb}] in run order."""
    slice_clusters = a.slice_gib * 1024 * MiB // CLUSTER
    out = []
    for base in a.bases:
        if base in ('aio', 'nvme'):
            clusters, mem = slice_clusters, a.mem_mb
        else:
            clusters, mem = a.malloc_mib * MiB // CLUSTER, a.malloc_mib + a.mem_mb
        for r in a.ratios:
            lvs_ratio = r if base != 'malloc' else max(1, int(round(r * slice_clusters / float(clusters))))
            md = lvs_ratio * clusters // 100
            out.append({'base': base, 'ratio': r, 'lvs_ratio': lvs_ratio, 'clusters': clusters,
                        'md_pages': md, 'mem_mb': mem})
    return out


def check_plan(a, cfgs):
    """Usage errors: a store whose md region and fill do not fit its clusters."""
    for c in cfgs:
        if c['md_pages'] < 1 or c['md_pages'] >= 2 ** 32 - 1:
            return '%s ratio %d: %d md pages is out of range' % (c['base'], c['ratio'], c['md_pages'])
        md_clusters = -(-(c['md_pages'] + 64) // PAGES_PER_CLUSTER)    # + super block and masks
        need = md_clusters + a.lvols * a.windows
        if need > c['clusters']:
            return ('%s ratio %d: md region (about %d clusters) plus the fill (%d clusters) does '
                    'not fit %d clusters' % (c['base'], c['ratio'], md_clusters,
                                              a.lvols * a.windows, c['clusters']))
    return None


def nvme_base_text(a):
    """What the nvme base sits on (the plan, the summary's header): '' without base nvme."""
    if 'nvme' not in a.bases:
        return ''
    if getattr(a, 'nvme_blk4k', False):
        return ('nvme base %s: the split over %s %s over the namespace %s of %d-byte blocks '
                '(--nvme-blk4k): the store sees 4096-byte blocks' % (
                    NVME_BASE_BLK4K, ADAPTER, NVME_BLK4K, NVME_NS, BLK4K_BASE_SIZE))
    return 'nvme base %s: the split over the namespace %s of 4096-byte blocks' % (NVME_BASE,
                                                                                    NVME_NS)


def print_plan(a, cfgs):
    print('unclean-load plan: %d lvols of %d MiB (thin), %d written window(s) each, %d rep(s) of '
          'each kind; work dir %s' % (a.lvols, a.windows * WINDOW_CLUSTERS * CLUSTER // MiB,
                                      a.windows, a.reps, a.work_dir))
    if nvme_base_text(a):
        print(nvme_base_text(a))
    print('%-6s %5s %9s %9s %9s %10s %7s' % ('base', 'ratio', 'lvs_ratio', 'clusters', 'md_pages',
                                            'md_MiB', 'mem_MB'))
    for c in cfgs:
        print('%-6s %5d %9d %9d %9d %10.1f %7d' % (c['base'], c['ratio'], c['lvs_ratio'], c['clusters'],
                                                  c['md_pages'], c['md_pages'] * BLOCK / float(MiB),
                                                  c['mem_mb']))


# ---------------------------------------------------------------------------
# Small helpers
# ---------------------------------------------------------------------------

def binary_info(path):
    """Path (relative to the stage), size, and whether it is a sanitizer build (slower CPU part)."""
    info = {'path': common.display_path(path)}
    try:
        info['size'] = os.path.getsize(path)
        found = False
        tail = b''
        with open(path, 'rb') as f:
            while True:
                chunk = f.read(1 << 20)
                if not chunk:
                    break
                if b'__asan_init' in tail + chunk:
                    found = True
                    break
                tail = chunk[-16:]
        info['asan'] = found
    except OSError as e:
        info['error'] = str(e)
    return info


def inside(path, top):
    p, t = os.path.realpath(path), os.path.realpath(top)
    return p == t or p.startswith(t + os.sep)


def seed_of(a, lvol, window):
    return 1 + lvol * a.windows + window


def lvs_info(c):
    res = c.call('bdev_lvol_get_lvstores', {'lvs_name': LVS})
    check(isinstance(res, list) and len(res) == 1, 'bdev_lvol_get_lvstores %s: %r' % (LVS, res))
    return res[0]


def base_stat(c, base=BASE):
    """(tick_rate, iostat entry of the base bdev)."""
    res = c.call('bdev_get_iostat', {'names': [base]})
    for b in res.get('bdevs', []):
        if b.get('name') == base:
            return int(res.get('tick_rate') or 0), b
    raise TestFail('bdev_get_iostat has no entry for %s: %r' % (base, res))


def unload(c, abandon=False, wait_s=30.0):
    """bdev_lvol_unload_lvstore (retried while it answers -EBUSY); must answer true."""
    params = {'lvs_name': LVS}
    if abandon:
        params['abandon'] = True
    deadline = time.monotonic() + wait_s
    while True:
        try:
            res = c.call('bdev_lvol_unload_lvstore', params)
        except Exception as e:  # noqa: BLE001 - -EBUSY is retried, anything else fails
            if common.is_rpc_error(e) and e.code == EBUSY and time.monotonic() < deadline:
                time.sleep(0.2)
                continue
            raise
        check(res is True, 'bdev_lvol_unload_lvstore %r answered %r' % (params, res))
        return


def mark_dirty(c):
    """A metadata write, so that the super block says "not clean" (written lazily, at the first
    metadata write after a load); the store keeps its name and its page count."""
    c.call('bdev_lvol_rename_lvstore', {'old_name': LVS, 'new_name': LVS_TMP})
    c.call('bdev_lvol_rename_lvstore', {'old_name': LVS_TMP, 'new_name': LVS})


def sample_line(s):
    return ('UNCLEAN ratio=%d md_pages=%d kind=%s rep=%d seconds=%.3f base=%s reads=%d '
            'read_mib=%.1f read_wait_s=%.3f writes=%d recovery=%d lvols_opened=%s%s%s'
            % (s['ratio'], s['md_pages'], s['kind'], s['rep'], s['seconds'], s['base'], s['reads'],
               s['read_mib'], s['read_wait_s'], s['writes'], s['recovery'], s['lvols_opened'],
               (' restart_s=%.2f' % s['restart_s']) if s.get('restart_s') is not None else '',
               (' adapter=%s' % s['adapter']) if s.get('adapter') else ''))


def nvme_line(n):
    """The UNCLEAN-NVME line of an nvme configuration's base (Config.attach_nvme's record)."""
    return ('UNCLEAN-NVME traddr=%s ns_block_size=%s adapter=%s base=%s store_block_size=%d'
            % (n['traddr'], n['ns_block_size'], n['adapter'] or 'none', n['base_bdev'],
               n['store_block_size']))


def nvme_problem(ns_block_size, blk4k, traddr):
    """Why the nvme base's namespace (ns_block_size) is refused, or None: 4096-byte blocks
    without --nvme-blk4k, 512 with it; a namespace of 4096 with the option stops for the
    owner's decision (a drive with a 4096-byte format), one of 512 without it names the
    option. Pure."""
    if blk4k:
        if ns_block_size == BLK4K_BASE_SIZE:
            return None
        if ns_block_size == BLOCK:
            return ('%s (%s) has 4096-byte blocks: --nvme-blk4k is for a drive of 512-byte '
                    'blocks, and a drive with a 4096-byte format is the owner\'s to decide: stop '
                    'and ask' % (NVME_NS, traddr))
        return ('%s (%s) has %s-byte blocks: --nvme-blk4k takes a namespace of %d-byte blocks '
                '(%s takes no other base)' % (NVME_NS, traddr, ns_block_size, BLK4K_BASE_SIZE,
                                              ADAPTER))
    if ns_block_size == BLOCK:
        return None
    return ('%s (%s) has %s-byte blocks; the store needs 4096-byte blocks%s'
            % (NVME_NS, traddr, ns_block_size,
               ': a drive of 512-byte blocks takes --nvme-blk4k (%s between the namespace and the '
               'split)' % ADAPTER if ns_block_size == BLK4K_BASE_SIZE else ''))


# ---------------------------------------------------------------------------
# One configuration
# ---------------------------------------------------------------------------

class Config:
    """One base and ratio: its process, store, fill and samples."""

    def __init__(self, a, spec, run_dir, out):
        self.a = a
        self.spec = spec
        self.out = out
        self.dir = os.path.join(run_dir, '%s_r%d' % (spec['base'], spec['ratio']))
        self.aio = spec['base'] == 'aio'
        self.nvme = spec['base'] == 'nvme'
        self.blk4k = self.nvme and bool(getattr(a, 'nvme_blk4k', False))
        self.base = (NVME_BASE_BLK4K if self.blk4k else NVME_BASE) if self.nvme else BASE
        self.img = os.path.join(a.work_dir, IMG_NAME) if self.aio else None
        self.proc = SpdkProc(PROC, cores=a.cores, mem_mb=spec['mem_mb'], wait_for_rpc=True,
                             log_dir=self.dir, log_flags=a.log_flag, binary=a.binary,
                             pci_allowed=[a.nvme_traddr] if self.nvme else None)
        self.c = None
        self.lvols = []          # bdev names (lvol uuids), in creation order
        self.ref = None          # bdev_lvol_get_lvstores of the filled store

    def start(self):
        self.proc.start(timeout=180)
        self.c = self.proc.client(timeout=self.a.load_timeout)
        spdk_proc.init_framework(self.c)       # auto examine off: the load RPC refuses otherwise
        if self.aio:
            self.c.call('bdev_aio_create', {'name': BASE, 'filename': self.img, 'block_size': BLOCK})
        elif self.nvme:
            self.attach_nvme()
        else:
            self.c.call('bdev_malloc_create', {'name': BASE, 'block_size': BLOCK,
                                               'num_blocks': self.a.malloc_mib * MiB // BLOCK})

    def attach_nvme(self):
        """The drive over userspace NVMe, its namespace of 4096-byte blocks (with --nvme-blk4k:
        of 512, and dnv_blk4k over it), the first --slice-gib of it as one split (the base).
        Called at every start, so that after a restart the adapter is made again before the
        load. The first attach of the configuration emits its UNCLEAN-NVME line."""
        c = self.c
        c.call('bdev_nvme_attach_controller', {'name': NVME_CTRLR, 'trtype': 'PCIe',
                                               'traddr': self.a.nvme_traddr})
        ns = c.call('bdev_get_bdevs', {'name': NVME_NS})[0]
        nbs = int(ns.get('block_size') or 0)
        why = nvme_problem(nbs, self.blk4k, self.a.nvme_traddr)
        check(why is None, why)
        need = self.a.slice_gib * 1024 * MiB
        have = int(ns.get('num_blocks') or 0) * nbs
        check(have >= need, '%s holds %d MiB, below --slice-gib %d' % (NVME_NS, have // MiB,
                                                                       self.a.slice_gib))
        top = NVME_NS
        if self.blk4k:
            st = c.call('dnv_blk4k_create', {'name': NVME_BLK4K, 'base': NVME_NS})
            check(isinstance(st, dict) and st.get('block_size') == BLOCK
                  and st.get('base') == NVME_NS,
                  'dnv_blk4k_create %s over %s answered %r' % (NVME_BLK4K, NVME_NS, st))
            top = NVME_BLK4K
        c.call('bdev_split_create', {'base_bdev': top, 'split_count': 1,
                                     'split_size_mb': self.a.slice_gib * 1024})
        b = c.call('bdev_get_bdevs', {'name': self.base})
        check(b and b[0].get('block_size') == BLOCK, 'the base %s: %r' % (self.base, b))
        n = self.out.get('nvme')
        if n is None:
            n = self.out['nvme'] = {'traddr': self.a.nvme_traddr, 'ns_block_size': nbs,
                                    'adapter': ADAPTER if self.blk4k else None,
                                    'base_bdev': self.base, 'store_block_size': BLOCK,
                                    'attaches': 0}
            emit(nvme_line(n))
        n['attaches'] += 1
        if self.blk4k:
            log('%s over %s made (attach %d of this configuration), the split %s over it',
                NVME_BLK4K, NVME_NS, n['attaches'], self.base)

    def remove_image(self):
        if self.img and os.path.exists(self.img):
            os.unlink(self.img)

    def create(self):
        sp = self.spec
        if self.aio:
            self.remove_image()
            os.makedirs(self.a.work_dir, exist_ok=True)
            with open(self.img, 'wb') as f:
                f.truncate(self.a.slice_gib * 1024 * MiB)       # sparse
        self.start()
        t0 = time.monotonic()
        self.c.call('bdev_lvol_create_lvstore', {
            'bdev_name': self.base, 'lvs_name': LVS, 'cluster_sz': CLUSTER, 'clear_method': 'none',
            'num_md_pages_per_cluster_ratio': sp['lvs_ratio']})
        self.out['create_s'] = round(time.monotonic() - t0, 3)
        info = lvs_info(self.c)
        self.out['store'] = {k: info.get(k) for k in ('total_data_clusters', 'free_clusters',
                                                     'total_md_pages', 'used_md_pages')}
        log('store created in %.2f s: %s', self.out['create_s'], self.out['store'])
        check(info.get('total_md_pages') == sp['md_pages'],
              'total_md_pages %s, expected %d (ratio %d x %d clusters / 100)'
              % (info.get('total_md_pages'), sp['md_pages'], sp['lvs_ratio'], sp['clusters']))

    def fill(self):
        a, c = self.a, self.c
        t0 = time.monotonic()
        size_mib = a.windows * WINDOW_CLUSTERS * CLUSTER // MiB
        for i in range(a.lvols):
            bdev = c.call('bdev_lvol_create', {'lvs_name': LVS, 'lvol_name': 'v%03d' % i,
                                              'size_in_mib': size_mib, 'thin_provision': True})
            check(isinstance(bdev, str) and bdev, 'bdev_lvol_create v%03d answered %r' % (i, bdev))
            self.lvols.append(bdev)
        # Roots first (pages 1..L), then the extent pages, window by window.
        for w in range(a.windows):
            for i, bdev in enumerate(self.lvols):
                res = c.call('dnvtest_io', {'bdev': bdev, 'op': 'write', 'offset_blocks': w * WINDOW_BLOCKS,
                                            'num_blocks': 1, 'seed': seed_of(a, i, w), 'timeout_ms': 60000})
                check(res.get('status') == 'success', 'write of lvol %d window %d: %r' % (i, w, res))
        for bdev in self.lvols:
            c.call('dnvtest_close', {'bdev': bdev})
        self.out['fill_s'] = round(time.monotonic() - t0, 3)
        self.ref = lvs_info(c)
        self.out['filled'] = {k: self.ref.get(k) for k in ('free_clusters', 'used_md_pages')}
        log('filled in %.2f s: %d lvols x %d windows, %s', self.out['fill_s'], a.lvols, a.windows,
            self.out['filled'])
        check(self.ref.get('free_clusters') == self.out['store']['free_clusters'] - a.lvols * a.windows,
              'free clusters %s after the fill, expected %d' % (
                  self.ref.get('free_clusters'), self.out['store']['free_clusters'] - a.lvols * a.windows))

    def crash(self):
        """Leave the store dirty on its base and unloaded: returns the restart seconds (aio) or None."""
        mark_dirty(self.c)
        if not self.aio and not self.nvme:
            unload(self.c, abandon=True)        # writes nothing: the super block stays dirty
            return None
        self.proc.kill()
        t0 = time.monotonic()
        self.start()
        return time.monotonic() - t0

    def timed_load(self, kind, rep, restart_s=None):
        c, sp = self.c, self.spec
        n0 = len(self.proc.grep_log(RECOVERY_LINE))
        hz, s0 = base_stat(c, self.base)
        t0 = time.monotonic()
        res = c.call('bdev_lvol_load_lvstore', {'bdev_name': self.base})
        secs = time.monotonic() - t0
        hz, s1 = base_stat(c, self.base)
        n1 = len(self.proc.grep_log(RECOVERY_LINE))
        info = lvs_info(c)

        def delta(k):
            return int(s1.get(k, 0)) - int(s0.get(k, 0))
        s = {'base': sp['base'], 'ratio': sp['ratio'], 'lvs_ratio': sp['lvs_ratio'],
             'md_pages': sp['md_pages'], 'kind': kind, 'rep': rep, 'seconds': round(secs, 4),
             'reads': delta('num_read_ops'), 'read_mib': round(delta('bytes_read') / float(MiB), 2),
             'read_wait_s': round(delta('read_latency_ticks') / float(hz), 4) if hz else 0.0,
             'writes': delta('num_write_ops'),
             'write_wait_s': round(delta('write_latency_ticks') / float(hz), 4) if hz else 0.0,
             'recovery': n1 - n0, 'lvols_found': res.get('lvols_found'),
             'lvols_opened': res.get('lvols_opened'), 'total_md_pages': info.get('total_md_pages'),
             'used_md_pages': info.get('used_md_pages'), 'free_clusters': info.get('free_clusters'),
             'restart_s': round(restart_s, 3) if restart_s is not None else None,
             'adapter': ADAPTER if self.blk4k else None}
        self.out['samples'].append(s)
        emit(sample_line(s))
        want = 1 if kind == 'dirty' else 0
        check(s['recovery'] == want, '%s load %d: %d "%s" line(s) in the log, expected %d'
              % (kind, rep, s['recovery'], RECOVERY_LINE, want))
        check(res.get('name') == LVS, '%s load %d loaded store %r' % (kind, rep, res.get('name')))
        n = self.a.lvols
        check(s['lvols_found'] == n and s['lvols_opened'] == n,
              '%s load %d: lvols_found %s, lvols_opened %s, expected %d'
              % (kind, rep, s['lvols_found'], s['lvols_opened'], n))
        for k in ('total_md_pages', 'used_md_pages', 'free_clusters'):
            check(info.get(k) == self.ref.get(k), '%s load %d: %s %s, %s before'
                  % (kind, rep, k, info.get(k), self.ref.get(k)))

    def data_check(self):
        a, c = self.a, self.c
        bad = []
        for i, bdev in enumerate(self.lvols):
            for w in range(a.windows):
                off = w * WINDOW_BLOCKS
                res = c.call('dnvtest_io', {'bdev': bdev, 'op': 'read', 'offset_blocks': off,
                                            'num_blocks': 1, 'timeout_ms': 60000})
                want = [[off, 1, seed_of(a, i, w)]]
                if res.get('status') != 'success' or res.get('runs') != want:
                    bad.append('lvol %d window %d: %s runs %s, expected %s'
                               % (i, w, res.get('status'), res.get('runs'), want))
            c.call('dnvtest_close', {'bdev': bdev})
        check(not bad, '%d written block(s) read back wrong: %s' % (len(bad), '; '.join(bad[:5])))
        log('data check: %d blocks read back with their seeds', a.lvols * a.windows)

    def run(self):
        a = self.a
        log('=== %s ratio %d (lvs ratio %d): %d clusters, md_pages %d', self.spec['base'],
            self.spec['ratio'], self.spec['lvs_ratio'], self.spec['clusters'], self.spec['md_pages'])
        self.create()
        self.fill()
        for rep in range(1, a.reps + 1):
            unload(self.c)
            self.timed_load('clean', rep)
            restart_s = self.crash()
            self.timed_load('dirty', rep, restart_s)
        self.data_check()
        unload(self.c)


def run_config(a, spec, run_dir, doc, write_doc):
    out = dict(spec)
    out.update({'status': 'running', 'samples': []})
    doc['configs'].append(out)
    t0 = time.monotonic()
    cfg = None
    try:
        cfg = Config(a, spec, run_dir, out)
        cfg.run()
        out['status'] = 'ok'
    except (KeyboardInterrupt, SystemExit):
        out['status'] = 'interrupted'
        raise
    except Exception as e:  # noqa: BLE001 - recorded; the next configuration still runs
        out['status'] = 'error'
        out['error'] = '%s: %s' % (type(e).__name__, common.err_text(e))
        log('ERROR: %s', out['error'])
        log.raw(traceback.format_exc())
    finally:
        if cfg is not None:
            if out['status'] == 'interrupted':
                cfg.proc.kill()             # no time for a clean stop: the run is being stopped
            problems = spdk_proc.stop_all([cfg.proc], 60)
            if problems:
                out['process_problems'] = problems
                log('process problems: %s', '; '.join(problems[:10]))
                if out['status'] == 'ok':
                    out['status'] = 'problems'
            if not a.keep:
                try:
                    cfg.remove_image()
                except OSError as e:
                    log('cannot remove %s: %s', cfg.img, e)
        out['seconds'] = round(time.monotonic() - t0, 1)
        log('=== %s ratio %d: %s (%.0f s)', spec['base'], spec['ratio'], out['status'], out['seconds'])
        write_doc()
    return out['status'] == 'ok'


# ---------------------------------------------------------------------------
# Report
# ---------------------------------------------------------------------------

def fit(points):
    """(slope, intercept) of the least-squares line through [(x, y)], or None."""
    if len(points) < 2:
        return None
    n = float(len(points))
    mx = sum(x for x, _ in points) / n
    my = sum(y for _, y in points) / n
    den = sum((x - mx) ** 2 for x, _ in points)
    if den <= 0:
        return None
    slope = sum((x - mx) * (y - my) for x, y in points) / den
    return slope, my - slope * mx


def report(doc):
    groups = {}
    for cfg in doc['configs']:
        for s in cfg['samples']:
            groups.setdefault((s['base'], s['ratio'], s['md_pages'], s['kind']), []).append(s)
    emit('UNCLEAN-TABLE seconds of bdev_lvol_load_lvstore (relative numbers only on a shared lane)')
    emit('UNCLEAN-TABLE %-6s %5s %9s %-5s %2s %9s %9s %9s %9s %9s %8s'
         % ('base', 'ratio', 'md_pages', 'kind', 'n', 'median_s', 'min_s', 'max_s', 'us/page',
            'reads', 'io_share'))
    table = []
    medians = {}
    for key in sorted(groups, key=lambda k: (k[0], k[2], k[3])):
        base, ratio, md, kind = key
        ss = groups[key]
        secs = [s['seconds'] for s in ss]
        med = statistics.median(secs)
        share = statistics.median([s['read_wait_s'] / s['seconds'] for s in ss if s['seconds'] > 0] or [0])
        # Only a dirty load scans the region (in chunks, the batched scan of fork change 61: its
        # seconds over md_len, not one read's cost): a clean row has no cost per page
        per_page = round(med * 1e6 / md, 2) if md and kind == 'dirty' else None
        row = {'base': base, 'ratio': ratio, 'md_pages': md, 'kind': kind, 'n': len(ss),
               'median_s': round(med, 4), 'min_s': round(min(secs), 4), 'max_s': round(max(secs), 4),
               'us_per_page': per_page,
               'reads': int(statistics.median([s['reads'] for s in ss])), 'io_share': round(share, 3)}
        table.append(row)
        medians.setdefault((base, kind), []).append((md, med))
        emit('UNCLEAN-TABLE %-6s %5d %9d %-5s %2d %9.3f %9.3f %9.3f %9s %9d %8.2f'
             % (base, ratio, md, kind, len(ss), med, min(secs), max(secs),
                '-' if per_page is None else '%.1f' % per_page, row['reads'], share))
    fits = []
    for (base, kind), pts in sorted(medians.items()):
        f = fit(pts)
        if f is None:
            continue
        # The slope of a clean load is how its time depends on the region's size, not a cost per
        # page: the key says so
        key = 'us_per_page' if kind == 'dirty' else 'region_dependence_us_per_page'
        fits.append({'base': base, 'kind': kind, key: round(f[0] * 1e6, 2),
                     'intercept_s': round(f[1], 4), 'points': len(pts)})
        emit('UNCLEAN-FIT base=%s kind=%s %s=%.2f intercept_s=%.3f points=%d'
             % (base, kind, key, f[0] * 1e6, f[1], len(pts)))
    doc['table'] = table
    doc['fits'] = fits


# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------

def parse_args():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument('--quick', action='store_true',
                    help='a smoke after changes: %s (each overridable)'
                         % ', '.join('%s %s' % (k.replace('_', '-'), v) for k, v in QUICK.items()))
    ap.add_argument('--bases', default='aio',
                    help='comma list of aio, malloc, nvme (default %(default)s; malloc is the CPU '
                         'floor; nvme a real drive over userspace NVMe, with --nvme-traddr)')
    ap.add_argument('--nvme-traddr', help='base nvme: the drive\'s PCI address (dddd:bb:dd.f), '
                    'bound to vfio-pci or uio_pci_generic; the first --slice-gib of its namespace 1 '
                    'is overwritten')
    ap.add_argument('--nvme-blk4k', action='store_true',
                    help='base nvme on a drive of 512-byte blocks: dnv_blk4k over its namespace, '
                         'the split over the adapter, so that the store sees 4096-byte blocks as '
                         'the dnv stack\'s DNs\' stores do (a namespace of 4096-byte blocks with '
                         'it stops: the owner decides)')
    ap.add_argument('--ratios', help='metadata ratios, comma list (default %s)' % FULL['ratios'])
    ap.add_argument('--slice-gib', type=int, help='aio store size in GiB (default %d)' % FULL['slice_gib'])
    ap.add_argument('--lvols', type=int, help='thin lvols in the fill (default %d)' % FULL['lvols'])
    ap.add_argument('--windows', type=int,
                    help='written 512-cluster windows per lvol (default %d)' % FULL['windows'])
    ap.add_argument('--reps', type=int, help='samples of each kind per configuration (default %d)'
                    % FULL['reps'])
    ap.add_argument('--malloc-mib', type=int, default=2048, help='malloc base size (default %(default)s)')
    ap.add_argument('--mem-mb', type=int, default=1024,
                    help='hugepage MB of the process (malloc: on top of the malloc base; '
                         'default %(default)s)')
    ap.add_argument('--cores', default='0x1',
                    help='core mask (default %(default)s: the load runs on one thread)')
    ap.add_argument('--load-timeout', type=float, default=1800.0,
                    help='seconds for one RPC (load, create) (default %(default)s)')
    ap.add_argument('--work-dir', default=DEFAULT_WORK_DIR,
                    help='where the aio image lives, never under a results folder (default %(default)s)')
    ap.add_argument('--keep', action='store_true', help='keep the last aio image')
    ap.add_argument('--binary', default=spdk_proc.DEFAULT_BIN, help='dnv_tgt (default %(default)s)')
    ap.add_argument('--run-dir', help='results folder (default <results>/unclean_<timestamp>)')
    ap.add_argument('--log-flag', action='append', default=[], help='SPDK -L flag (repeatable)')
    ap.add_argument('--plan', action='store_true', help='print the configurations and exit')
    a = ap.parse_args()
    defaults = QUICK if a.quick else FULL
    for k, v in defaults.items():
        if getattr(a, k) is None:
            setattr(a, k, v)
    try:
        a.ratios = [int(x) for x in str(a.ratios).split(',') if x.strip()]
    except ValueError:
        ap.error('--ratios wants whole numbers')
    a.bases = [x.strip() for x in a.bases.split(',') if x.strip()]
    if not a.bases or any(b not in BASES for b in a.bases) or len(set(a.bases)) != len(a.bases):
        ap.error('--bases: a comma list of %s' % ', '.join(BASES))
    if ('nvme' in a.bases) != bool(a.nvme_traddr):
        ap.error('--bases nvme goes with --nvme-traddr BDF (and only with it)')
    if a.nvme_blk4k and 'nvme' not in a.bases:
        ap.error('--nvme-blk4k puts the base nvme under dnv_blk4k: it needs nvme in --bases')
    if a.nvme_traddr and not re.match(r'^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-7]$',
                                      a.nvme_traddr):
        ap.error('--nvme-traddr %r: a PCI address dddd:bb:dd.f' % a.nvme_traddr)
    if not a.ratios or min(a.ratios) < 1 or len(set(a.ratios)) != len(a.ratios):
        ap.error('--ratios: distinct positive numbers')
    for k in ('slice_gib', 'lvols', 'windows', 'reps', 'malloc_mib', 'mem_mb'):
        if getattr(a, k) < 1:
            ap.error('--%s must be positive' % k.replace('_', '-'))
    a.work_dir = os.path.abspath(a.work_dir)
    cfgs = plan_configs(a)
    err = check_plan(a, cfgs)
    if err:
        ap.error(err)
    return a, cfgs


def on_term(signum, _frame):
    """SIGTERM (vm-run.sh's timeout or interrupt): unwind, so that the process is killed and the
    image removed. Further TERMs are ignored while that runs."""
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
    sys.exit(128 + signum)


def main():
    a, cfgs = parse_args()
    if a.plan:
        print_plan(a, cfgs)
        return 0
    common.ensure_root()             # refuses off a test VM (marker), re-executes under sudo
    common.rpc()
    a.binary = os.path.abspath(a.binary)
    if not os.access(a.binary, os.X_OK):
        raise SystemExit('%s is missing or not executable (run from a dnv stage, or --binary)' % a.binary)
    spdk_proc.set_binary(a.binary)   # cleanup_stale() also knows this binary's leftovers
    run_dir = os.path.abspath(a.run_dir or os.path.join(
        common.RESULTS_ROOT, 'unclean_' + datetime.datetime.now().strftime('%Y%m%d-%H%M%S')))
    for top in (common.RESULTS_ROOT, run_dir):
        if inside(a.work_dir, top):
            raise SystemExit('--work-dir %s lies under the results folder %s: the collect step '
                             'would expand the sparse image' % (a.work_dir, top))
    os.makedirs(run_dir, exist_ok=True)
    signal.signal(signal.SIGTERM, on_term)
    log.set_file(os.path.join(run_dir, 'test.log'))
    if 'aio' in a.bases:
        os.makedirs(a.work_dir, exist_ok=True)
        leftover = os.path.join(a.work_dir, IMG_NAME)
        if os.path.exists(leftover):
            os.unlink(leftover)
        st = os.statvfs(a.work_dir)
        need = max(c['md_pages'] for c in cfgs if c['base'] == 'aio') * BLOCK + 512 * MiB
        if st.f_bavail * st.f_frsize < need:
            raise SystemExit('%s has %d MiB free; the largest aio configuration needs about %d MiB'
                             % (a.work_dir, st.f_bavail * st.f_frsize // MiB, need // MiB))

    json_path = os.path.join(run_dir, 'unclean.json')
    meta_args = dict(vars(a))
    meta_args['binary'] = common.display_path(a.binary)
    meta_args['run_dir'] = common.display_path(run_dir)
    # No host name: the summary stays anonymous (kernel and CPU count say enough).
    doc = {'meta': {'started': datetime.datetime.now().isoformat(timespec='seconds'),
                    'source': common.SOURCE, 'kernel': os.uname().release, 'cpus': os.cpu_count(),
                    'python': platform.python_version(), 'binary': binary_info(a.binary),
                    'args': meta_args, 'cluster_size': CLUSTER, 'md_page_size': BLOCK,
                    'nvme_base': nvme_base_text(a) or None,
                    'note': 'relative numbers only on a shared lane'},
           'configs': []}

    def write_doc():
        tmp = json_path + '.tmp'
        with open(tmp, 'w') as f:
            json.dump(doc, f, indent=1, default=str)
        os.replace(tmp, json_path)

    write_doc()
    spdk_proc.cleanup_stale()
    log('unclean-load measurement: %d configuration(s), binary %s (asan %s), %d rep(s); results in %s',
        len(cfgs), a.binary, doc['meta']['binary'].get('asan'), a.reps, run_dir)
    t0 = time.monotonic()
    interrupted = None
    try:
        for spec in cfgs:
            run_config(a, spec, run_dir, doc, write_doc)
    except (KeyboardInterrupt, SystemExit) as e:
        interrupted = 'interrupted (%s)' % type(e).__name__
        log('ERROR: %s', interrupted)
    finally:
        bad = [c for c in doc['configs'] if c['status'] != 'ok']
        nsamp = sum(len(c['samples']) for c in doc['configs'])
        try:
            report(doc)
        except Exception as e:  # noqa: BLE001 - the status line still follows
            bad.append({'base': '-', 'ratio': 0, 'status': 'report', 'error': str(e)})
        complete = len(doc['configs']) == len(cfgs) and nsamp > 0
        status = 'ok' if complete and not bad and not interrupted else 'FAIL'
        doc['status'] = status
        doc['seconds'] = round(time.monotonic() - t0, 1)
        emit('UNCLEAN-STATUS %s configs=%d/%d samples=%d seconds=%.0f'
             % (status, len(doc['configs']) - len(bad), len(cfgs), nsamp, doc['seconds']))
        for c in bad:
            why = c.get('error') or '; '.join(c.get('process_problems', [])[:3])
            emit('UNCLEAN-STATUS %s ratio %s: %s%s' % (c['base'], c['ratio'], c['status'],
                                                       (' ' + why[:300]) if why else ''))
        emit('results: %s' % common.display_path(json_path))
        if status == 'ok':
            emit('DNV-RESULT measure.unclean PASS')
        else:
            why = interrupted or '%d of %d configuration(s) did not end ok' % (
                len(bad) + len(cfgs) - len(doc['configs']), len(cfgs))
            emit('DNV-RESULT measure.unclean FAIL %s' % why)
        try:
            write_doc()
            with open(os.path.join(run_dir, 'summary.txt'), 'w') as f:
                f.write('# unclean-load measurement (perf/unclean_load.py); source: %s; binary asan: %s\n'
                        % (common.SOURCE, doc['meta']['binary'].get('asan')))
                if nvme_base_text(a):
                    f.write('# %s\n' % nvme_base_text(a))
                for line in REPORT:
                    f.write(line + '\n')
        except OSError as e:
            print('cannot write the results in %s: %s' % (run_dir, e))
        log.close()
        common.chown_tree(run_dir)
    return 0 if doc.get('status') == 'ok' else 1


if __name__ == '__main__':
    sys.exit(main())

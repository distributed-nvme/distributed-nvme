# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The DN role: a DN agent's start-up, syncups, converge, fence and sweep.

A DN exports the sides it holds for the pools' legs, and nothing else:

  object        SPDK object                      name
  disk          AIO bdev, 4096-byte blocks,      dnv-{c}-{dn}-dk
                fallocate on (native Write
                Zeroes and Unmap); see "Disk
                kinds" for the perf kit's
  disk adapter  dnv_blk4k over the disk (the     dnv-{c}-{dn}-da
                disk option blk4k only: below)
  disk format   lvol store, 1 MiB clusters, on   dnv-{c}-{dn}
                the disk (or its adapter)
  side          thick lvol, data offset + data   d4-{sp}-{side}   (alias dnv-{c}-{dn}/d4-...)
                size, a whole number of MiB
  leg export    NVMe-oF subsystem, nsid 1        nqn.2024-01.io.dnv:5:{c}:{sp}:{leg}
                (uuid and nguid DnNsIdentity, serial = leg id, model dnv, cntlids 10000 to
                14999, max_namespaces 1, allow_any_host off, listener on the DN's address and
                port, hosts: exactly the pool's stored fence host, once confirmed)

Start-up (start(w, name), or startup(client) for a dnv_tgt started with --wait-for-rpc):
bdev_set_options {bdev_auto_examine: false}; nvmf_set_config {dup_host_policy:
"restrict_per_listener"}, which exists only before framework_start_init; framework_start_init,
framework_wait_init; bdev_lvol_set_options {zero_on_allocate: false} (a DN never zeroes a
side: the mirror's create wipes its superblock slots, the slice store zeroes its metadata
region, the CN's zero-on-allocate zeroes each new cluster); nvmf_create_transport TCP.
startup_problems(client) reads the settings back.

Syncups (syncup(dn=..., sides=[...])): the SyncupDn and the whole set of SyncupSides of the DN
go to the node's files under the revision gate (a lower revision refuses the whole call and
changes nothing). A held side that the set no longer names is marked "removed" in its file:
the next converge deletes its export and its lvol at once and then the file (a deliberate
removal waits for no grace; only an object no file names does).

Converge (converge() -> DnRows, one row per object, named by its SPDK name; the fence rows are
"fence-<sp>"):

  probe    bdev_get_bdevs; bdev_lvol_get_lvstores; bdev_lvol_get_lvols {lvs_name};
           nvmf_get_subsystems (a pass with nothing to do calls only these)
  disk     bdev_aio_create {name, filename, block_size: 4096, fallocate: true} if absent; a
           disk of another block size is refused before anything is made on it (error row
           naming disk, file and size; no store); a bdev of the disk's name on another file is
           an error row and is not touched (the other disk kinds and the option blk4k: below)
  adapter  the disk option blk4k only: dnv_blk4k_create {name: dnv-{c}-{dn}-da, base: <disk>}
           if absent; checked against the disk (its base, 4096-byte blocks, the disk's bytes
           over 4096) or an error row and no store. The store's bdev <disk> below is then the
           adapter, made before any load: auto-examine is off, and the store under the adapter
           is loaded by the adapter's name only
  store    the disk's store listed -> adopted if named dnv-{c}-{dn}, else an error row
           formatted true:  bdev_lvol_load_lvstore {bdev_name: <disk>} (a dirty load recovers);
                            a failure is an error row and nothing is exported
           formatted false: the load first; a store of this name -> adopted; another name ->
                            error row, never formatted over; the load failed -> unless it is
                            transient (-EEXIST, -EBUSY, -ENOMEM, -EPERM, -ENODEV: retried at the
                            next pass), bdev_lvol_create_lvstore {lvs_name: dnv-{c}-{dn},
                            cluster_sz: 1 MiB, clear_method: none}; reported "formatted"
  terms    per pool whose side syncups carry a fence {term, host}: nothing stored, no other
           host listed and no controller at all on the pool's leg subsystems (a new pool, a
           restarted target whose files were lost) -> the record {term, host, confirmed:
           true}; nothing stored otherwise, or a term above the stored one
           -> depose(): the record {term, host, confirmed: false} is written, every host is
           removed from the pool's leg subsystems on this DN (no wait), and nobody is admitted
           until the new primary's own fence() call (below), which it makes once its old
           objects are gone; the stored term with another host -> error row; a lower term is
           stale and changes nothing
  sides    bdev_lvol_create {lvol_name, size_in_mib, lvs_name, thin_provision: false,
           clear_method: none} if absent; present thin, or of another size -> error row, no
           change; an unprovisioned side that is ready is reported ("side")
  exports  per side with provisioned true and level below no_side: nvmf_create_subsystem,
           nvmf_subsystem_add_ns (before any host), nvmf_subsystem_add_listener, and, once the
           pool's fence is confirmed, nvmf_subsystem_add_host of its host; any other host on
           the list is removed by the fence procedure (a bounded wait for its controllers),
           never by a bare remove; while the fence is unconfirmed the hosts are left to it.
           A side that must not be exported (not provisioned, level no_side or disable) has
           its export deleted.
  removed  a removed side: nvmf_delete_subsystem of its export, bdev_lvol_delete of its lvol
           (unless something else exports it), then its file goes
  sweep    a leg subsystem of this cluster that no side file names, and a side lvol in this DN's
           store that no side file names and nothing exports, first seen more than grace_s ago
           (seen.json): deleted. Foreign objects, other clusters' and dnv-looking names that do
           not decode are left.

The fence of pool sp for term t and host H (fence(); the new primary's CN agent calls it after
its own teardown of anything older and before it attaches the legs; the worker may call it for
a pool with no CN, fence_pool()):

  rec = the stored record {term t0, host H0, confirmed}
  t < t0                    refused (FenceError 'refuse_lower'; nothing written)
  t == t0, H != H0          refused (FenceError 'refuse_other': one term, one primary)
  t == t0, H == H0          'idempotent' when confirmed: remove only other hosts; wait only for
                            other hosts' controllers (H's are the live primary's legs)
                            'resume' when not confirmed: as below, without a new write
  otherwise ('new', 'self') write {term t, host H, confirmed: false} (synced) before any RPC,
                            then per leg subsystem of sp on this DN:
                              nvmf_subsystem_remove_host {timeout_ms} of every host on the list,
                                      H included (the self-fence: the same cntlr promoted again
                                      under a higher term drains its own earlier controllers);
                                      a timeout answer is not an error: poll
                              old_H = cntlids of H's controllers listed then (H cannot connect
                                      any more, and nothing under t is connected yet: the new
                                      primary attaches only after the confirmation, so they
                                      are an earlier process's)
                              poll nvmf_subsystem_get_controllers until no controller is left
                                      whose host is not H, nor one of old_H (bound timeout_s)
                              nvmf_subsystem_add_host H, once its old controllers are gone
                            then the record gets confirmed: true; the answer is the confirmation
                            time (time.monotonic(), after the last leg).

Every leg subsystem of sp listed on the DN is fenced, also one no syncup names any more. With
dup_host_policy restrict_per_listener the target itself refuses a reconnect of a host while its
old controller still drains (G2). After a restart of the DN's dnv_tgt the converge re-exports
each side with its pool's stored host only (G1 across a restart); with the node's files lost
too, the worker's syncups bring the current term and host, taken as they are only while the
pool's leg subsystems list no other host and have no controller at all (a controller of the
same host NQN may be an earlier term's: the NQN is one per cntlr). Otherwise only the cntlr's
own fence() call adds its host: an earlier controller of the same host NQN still trying to
reconnect (bdev_nvme retries for ctrlr_loss_timeout_sec) would be admitted again once H is on
the list, so the CN agent detaches its old leg controllers before it fences, and no other live
process may use the same host NQN (one dnv_tgt per CN).

The CN agents reach the fence per leg through the module's fence(dn_node, leg, term,
new_host_nqn, old_host_nqn) (or fencer(w), bound to a World): the cntlr's host NQN names the
pool, and dn_node is a DnAgent or a DN id. A pool's later legs on the same DN find the fence
done and get the same confirmation time.

Test wrappers (a test hook, the Go port has none). DnAgent.test_wrap maps a
side alias to {"kind": "error"} or {"kind": "delay"}: before the side's export, if its wrapper
is absent, the converge makes it over the side (bdev_error_create {base_name: <alias>}, bdev
EE_<alias>; or bdev_delay_create {name: dnvlab-dl-<sp>-<side>, base_bdev_name: <alias>, every
latency 0}) and exports it instead (export_bdev); before the side's bdev_lvol_delete it deletes
the wrapper (bdev_error_delete / bdev_delay_delete {name}). The World keeps the same DnAgent
across a process restart (dn.start, faults.restart), so the wrapper is made again after a
restart, after the store's load and before the export. A side gets its entry before its first
export (the flows set it while the side is not provisioned yet).

Disk kinds (the SyncupDn's disk.kind; the performance kit's machines, perf/README.md):

  aio-file   (the default, and the lane's) the AIO bdev above over a sparse image file, of
             disk.block_size: 4096, or 512 under the option blk4k
  aio-dev    the same AIO bdev over a kernel block device (disk.path), block_size 4096, fallocate
             as the record says (off by default: a device's zero range is to be checked); not
             used for reported numbers, and never under the option blk4k
  pcie       a userspace NVMe drive: bdev_nvme_attach_controller {name: dnv-{c}-{dn}-dk, trtype
             PCIe, traddr: disk.traddr}; the disk bdev is its namespace 1, dnv-{c}-{dn}-dkn1. The
             process must have been started with that PCI address allowed (-A, not --no-pci).
             The block size check is the same: a namespace formatted with other blocks is an
             error row and gets no store (the controller stays attached)

The disk option blk4k (disk.blk4k; a layout's disk "blk4k": true; aio-file and pcie only): the
disk bdev has 512-byte blocks (disk.block_size 512) and the adapter dnv_blk4k
(blk4k/design/DESIGN.md) presents 4096-byte blocks over it, under the store, so the store, the
sides and the legs have 4096-byte blocks. A disk of 512-byte blocks without the option is refused,
its error row naming the option (DISK_CHOICE_512); so is the option over a disk of 4096-byte
blocks (DISK_ASK_4096: a drive with a 4096-byte format is the owner's to decide) or on an aio-dev
disk. After a restart the converge makes the disk and then the adapter again before the store's
load (the adapter writes nothing of its own and keeps no configuration).

The agent reads only its own files (node.DnStore) and its target; the worker-side helpers at
the end of this module (push, apply_reports, sync, sync_all, fence_pool) move the record's
syncups and the agent's reports, and fence a pool for a flow that has no CN agent.
"""

import contextlib
import errno
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import model, names, node
from . import rpc as lrpc
from . import sizes as sz
import agent as harness_agent  # noqa: E402  (mirror/test/harness)
import common  # noqa: E402
from common import log  # noqa: E402

# The disk, the store and the exports
DISK_BLOCK_SIZE = sz.BLOCK_SIZE
DISK_AIO_FILE = 'aio-file'      # the disk kinds (the SyncupDn's disk.kind; module docstring)
DISK_AIO_DEV = 'aio-dev'
DISK_PCIE = 'pcie'
DISK_KINDS = (DISK_AIO_FILE, DISK_AIO_DEV, DISK_PCIE)
BLK4K_KINDS = (DISK_AIO_FILE, DISK_PCIE)    # the disks the option blk4k takes
BLK4K_BASE_BLOCK_SIZE = 512     # a disk under dnv_blk4k (the adapter takes 512-byte bases only)
BLK4K_DRIVER = 'dnv_blk4k'      # the adapter's key under driver_specific in bdev_get_bdevs
# a disk of 512-byte blocks without the option: the way out, named by its refusal (decision
# row 34; perf/README.md, working choice 2)
DISK_CHOICE_512 = ('a disk of 512-byte blocks takes the disk option blk4k (the SyncupDn\'s '
                   'disk.blk4k, a layout\'s disk "blk4k": true): the adapter dnv_blk4k between '
                   'the disk and the store, 4096-byte blocks over it')
# the option over a disk of 4096-byte blocks: not the DN's to settle (decision row 50)
DISK_ASK_4096 = ('the disk option blk4k is for a disk of 512-byte blocks: a drive with a '
                 '4096-byte format is the owner\'s to decide')
DISK_NSID = 1                   # a pcie disk: the namespace that holds the store
STORE_CLUSTER_SIZE = sz.CLUSTER_SIZE
STORE_CLEAR_METHOD = 'none'
SIDE_CLEAR_METHOD = 'none'
LEG_NSID = 1
LEG_CNTLID = names.cntlid_range(0)
LEG_MAX_NAMESPACES = 1

# Start-up of a DN process (sent in this order)
BDEV_OPTS = {'bdev_auto_examine': False}
NVMF_CONFIG = {'dup_host_policy': 'restrict_per_listener'}
LVOL_OPTS = {'zero_on_allocate': False}
TRANSPORT = 'TCP'

# Fence timing
REMOVE_TIMEOUT_MS = 15000       # nvmf_subsystem_remove_host's own wait
FENCE_TIMEOUT_S = 120.0         # the bound of one fence (every leg)
PROBE_TIMEOUT_S = 5.0           # the fence's first call: a target that does not answer
POLL_S = 0.1
CONVERGE_REMOVE_TIMEOUT_MS = 2000   # a converge does not block on old controllers: its
CONVERGE_WAIT_S = 5.0               # removals wait this long, its polls this long

GRACE_S = 30.0

# Load errors that never lead to a format (formatted false): transient, or the disk is held
LOAD_RETRY_ERRNOS = (errno.EEXIST, errno.EBUSY, errno.ENOMEM, errno.EPERM, errno.ENODEV)

NO_SIDE = model.LEVELS.index('no_side')

# Test wrappers
WRAP_ERROR = 'error'
WRAP_DELAY = 'delay'
WRAP_ERROR_PREFIX = 'EE_'           # bdev_error_create names its bdev EE_<base_name>
WRAP_DELAY_PREFIX = 'dnvlab-dl-'

# Fence decisions
REFUSE_LOWER = 'refuse_lower'
REFUSE_OTHER = 'refuse_other'
IDEMPOTENT = 'idempotent'
RESUME = 'resume'
SELF = 'self'
NEW = 'new'

_h = names.hex16


class FenceError(harness_agent.FenceError):
    """A fence refused or not confirmed.

    reason: 'refuse_lower', 'refuse_other' (refused: nothing written, nothing called);
    'unreachable', 'rpc', 'timeout' (the record holds the new term, unconfirmed: a later fence
    of the same term and host resumes it)."""

    def __init__(self, dn, sp, term, host, reason, text, held=None):
        harness_agent.FenceError.__init__(
            self, '%s: fence of pool %s for term %s (%s): %s: %s'
            % (dn, _h(names.id_of(sp)), term, host, reason, text))
        self.dn = dn
        self.sp = names.id_of(sp)
        self.term = term
        self.host = host
        self.reason = reason
        self.text = text
        self.held = held


class DnRows(node.Rows):
    """The rows of one DN converge pass, and its reports to the worker (.reports):
    {"kind": "formatted", "dn"} once the disk holds the DN's store while the SyncupDn says
    formatted false; {"kind": "side", "dn", "sp", "side", "leg", "uuid"} for each side present
    as wanted whose syncup says provisioned false (ready to be provisioned)."""

    def __init__(self, *a):
        node.Rows.__init__(self, *a)
        self.reports = []


# -- pure helpers -------------------------------------------------------------------------------

def fence_decision(record, term, host):
    """node.fence_decision, plus RESUME: the stored term and host of a fence that was not
    confirmed (a record with "confirmed": false), which goes on as a fence of a new term would,
    without a new write. A record without the field counts as confirmed."""
    d = node.fence_decision(record, int(term), host)
    if d == IDEMPOTENT and record is not None and record.get('confirmed') is False:
        return RESUME
    return d


def level_index(level):
    """The rank of a level (0 readwrite ... disable); an unknown level counts as disable."""
    try:
        return model.LEVELS.index(level or 'readwrite')
    except ValueError:
        return len(model.LEVELS) - 1


def exported(side, dn_level='readwrite'):
    """True if a side (its SyncupSide) is to be exported: provisioned, not removed, and the
    stricter of the DN's level and the pool's below no_side."""
    if side.get('removed') or not side.get('provisioned'):
        return False
    return max(level_index(dn_level), level_index(side.get('level'))) < NO_SIDE


def leg_key(nqn, c):
    """(sp, leg) of a leg subsystem NQN of cluster c, else None."""
    n = names.parse_nqn(nqn)
    if n is None or n.kind != names.NQN_LEG or n.ids[0] != names.id_of(c):
        return None
    return n.ids[1], n.ids[2]


def side_key(lvol_name):
    """(sp, side) of a side lvol name d4-{sp}-{side}, else None."""
    lv = names.parse_lvol(lvol_name)
    if lv is None or lv.kind != names.LVOL_SIDE:
        return None
    return lv.ids[0], lv.ids[1]


def hosts_of(sub):
    return [h.get('nqn') for h in (sub or {}).get('hosts') or ()]


def has_listener(sub, addr, port):
    for a in (sub or {}).get('listen_addresses') or ():
        if a.get('traddr') == addr and str(a.get('trsvcid')) == str(port):
            return True
    return False


def _hexnorm(s):
    return (s or '').replace('-', '').lower()


def leg_fence_plan(hosts, controllers, host, idempotent):
    """What a fence does on one leg subsystem: (remove, old_h, add).

    remove: the hosts to remove (idempotent: every host but `host`; otherwise every host,
    `host` included); old_h: cntlids of `host`'s controllers among `controllers` (read once the
    removals are done, when `host` can no longer connect) to wait for (none when idempotent:
    they are the live primary's); add: whether `host` is added at the end."""
    if idempotent:
        remove = [h for h in hosts if h != host]
        old_h = set()
    else:
        remove = list(hosts)
        old_h = {x.get('cntlid') for x in controllers if host and x.get('hostnqn') == host}
    add = bool(host) and (host not in hosts or host in remove)
    return remove, old_h, add


def controllers_left(controllers, host, old_h):
    """The controllers a fence still waits for: any whose host is not `host`, and `host`'s
    listed in old_h."""
    return [x for x in controllers
            if x.get('hostnqn') != host or x.get('cntlid') in old_h]


def disk_kind(disk):
    """The kind of a SyncupDn's disk (aio-file when it names none)."""
    return (disk or {}).get('kind') or DISK_AIO_FILE


def disk_blk4k(disk):
    """True if a SyncupDn's disk has the option blk4k (dnv_blk4k between it and the store)."""
    return bool((disk or {}).get('blk4k'))


def disk_block_size(disk):
    """The block size the disk bdev itself must have: 512 under the option blk4k, else 4096."""
    return BLK4K_BASE_BLOCK_SIZE if disk_blk4k(disk) else DISK_BLOCK_SIZE


def block_size_refusal(disk, bs):
    """Why a disk of bs-byte blocks is refused for the SyncupDn's disk (its option blk4k), or
    None: the text after "has <bs>-byte blocks; " (a 512-byte disk without the option names the
    option; a 4096-byte disk under it, the owner's decision)."""
    if bs == disk_block_size(disk):
        return None
    if disk_blk4k(disk):
        if bs == DISK_BLOCK_SIZE:
            return DISK_ASK_4096
        return 'the disk option blk4k takes a disk of %d-byte blocks' % BLK4K_BASE_BLOCK_SIZE
    why = 'a DN disk needs %d' % DISK_BLOCK_SIZE
    if bs == BLK4K_BASE_BLOCK_SIZE and disk_kind(disk) in BLK4K_KINDS:
        why += '; ' + DISK_CHOICE_512
    return why


def adapter_problems(bdev, base):
    """Why bdev (bdev_get_bdevs) is not the dnv_blk4k over the disk bdev base ([] = it is): its
    driver_specific.dnv_blk4k names base, it has 4096-byte blocks and the base's bytes over
    4096 (rounded down)."""
    ad = ((bdev or {}).get('driver_specific') or {}).get(BLK4K_DRIVER)
    if ad is None:
        return ['%s is not a dnv_blk4k bdev' % (bdev or {}).get('name')]
    errs = []
    if ad.get('base') != base.get('name'):
        errs.append('over %s, want the disk %s' % (ad.get('base'), base.get('name')))
    if bdev.get('block_size') != DISK_BLOCK_SIZE:
        errs.append('%s-byte blocks, want %d' % (bdev.get('block_size'), DISK_BLOCK_SIZE))
    want = int(base.get('num_blocks') or 0) * int(base.get('block_size') or 0) // DISK_BLOCK_SIZE
    if int(bdev.get('num_blocks') or 0) != want:
        errs.append('%s blocks, want %d (the disk\'s %s blocks of %s bytes)'
                    % (bdev.get('num_blocks'), want, base.get('num_blocks'),
                       base.get('block_size')))
    return errs


def same_traddr(a, b):
    """True if two PCI addresses are the same device (case and a missing domain aside)."""
    def norm(x):
        x = (x or '').strip().lower()
        return x if x.count(':') == 2 else '0000:' + x
    return bool(a) and bool(b) and norm(a) == norm(b)


def disk_problems(bdev, disk):
    """(errors, notes) of the disk bdev against the SyncupDn's disk {path, size, block_size,
    fallocate, [kind, traddr, blk4k]}. An error means: another disk, or one the DN refuses (no
    store on it): a block size other than disk_block_size (block_size_refusal), the option blk4k
    on a kind it does not take."""
    errs, notes = [], []
    ds = (bdev or {}).get('driver_specific') or {}
    aio = ds.get('aio')
    bs = bdev.get('block_size')
    size = int(bdev.get('num_blocks') or 0) * int(bs or 0)
    where = disk.get('path')
    if disk_kind(disk) == DISK_PCIE:
        aio = None
        where = disk.get('traddr')
        paths = [(x.get('trid') or {}) for x in ds.get('nvme') or () if isinstance(x, dict)]
        if not paths:
            errs.append('not an NVMe bdev')
        elif not any((t.get('trtype') or '').lower() == 'pcie'
                     and same_traddr(t.get('traddr'), disk.get('traddr')) for t in paths):
            errs.append('on controller %s, want PCIe %s'
                        % (', '.join('%s %s' % (t.get('trtype'), t.get('traddr')) for t in paths),
                           disk.get('traddr')))
    elif aio is None:
        errs.append('not an AIO bdev')
    elif aio.get('filename') != disk.get('path'):
        errs.append('on file %s, want %s' % (aio.get('filename'), disk.get('path')))
    if disk_blk4k(disk) and disk_kind(disk) not in BLK4K_KINDS:
        errs.append('the disk option blk4k on an %s disk: dnv_blk4k goes over a %s disk'
                    % (disk_kind(disk), ' or an '.join(BLK4K_KINDS)))
    why = block_size_refusal(disk, bs)
    if why:
        errs.append('disk %s (%s, %d bytes) has %s-byte blocks; %s'
                    % (bdev.get('name'), where, size, bs, why))
    if aio is not None and bool(aio.get('fallocate')) != bool(disk.get('fallocate', True)):
        notes.append('fallocate %s (want %s)' % (aio.get('fallocate'),
                                                 bool(disk.get('fallocate', True))))
    if disk.get('size') and size != int(disk['size']):
        notes.append('%d bytes (the record says %d)' % (size, int(disk['size'])))
    return errs, notes


def side_problems(lvol, bdev, size):
    """Why an existing side lvol is not the wanted side of `size` bytes ([] = it is)."""
    p = []
    if lvol.get('is_thin_provisioned'):
        p.append('thin provisioned')
    if lvol.get('is_snapshot') or lvol.get('is_clone') or lvol.get('is_esnap_clone'):
        p.append('a snapshot or a clone')
    if lvol.get('is_degraded'):
        p.append('degraded')
    if bdev is None:
        p.append('no bdev %s' % lvol.get('uuid'))
    else:
        have = int(bdev.get('num_blocks') or 0) * int(bdev.get('block_size') or 0)
        if have != size:
            p.append('%d bytes, want %d' % (have, size))
    return p


def export_problems(sub, leg, ns_bdevs=(), ns_uuid=None, ns_nguid=None):
    """Why an existing leg subsystem is not the export of leg ([] = it is, or it lacks only
    parts the converge adds: namespace, listener, hosts). ns_bdevs: names its namespace may
    show (the lvol's bdev name, its alias, an override)."""
    p = []
    if sub.get('serial_number') != names.serial(leg):
        p.append('serial %s, want %s' % (sub.get('serial_number'), names.serial(leg)))
    if sub.get('model_number') != names.MODEL:
        p.append('model %s' % sub.get('model_number'))
    if sub.get('allow_any_host'):
        p.append('allow_any_host')
    lo, hi = LEG_CNTLID
    if 'min_cntlid' in sub and (sub.get('min_cntlid'), sub.get('max_cntlid')) != (lo, hi):
        p.append('cntlids %s-%s, want %d-%d' % (sub.get('min_cntlid'), sub.get('max_cntlid'),
                                               lo, hi))
    nss = sub.get('namespaces') or []
    if len(nss) > 1:
        p.append('%d namespaces' % len(nss))
    for ns in nss:
        if ns.get('nsid') != LEG_NSID:
            p.append('nsid %s' % ns.get('nsid'))
        if ns_bdevs and ns.get('bdev_name') not in ns_bdevs:
            p.append('namespace bdev %s' % ns.get('bdev_name'))
        if ns_uuid and _hexnorm(ns.get('uuid')) != _hexnorm(ns_uuid):
            p.append('namespace uuid %s' % ns.get('uuid'))
        if ns_nguid and _hexnorm(ns.get('nguid')) != _hexnorm(ns_nguid):
            p.append('namespace nguid %s' % ns.get('nguid'))
    return p


def wrap_name(kind, alias, sp, side):
    """The bdev a test wrapper of kind ('error', 'delay') over side alias is named."""
    if kind == WRAP_ERROR:
        return WRAP_ERROR_PREFIX + alias
    if kind == WRAP_DELAY:
        return '%s%s-%s' % (WRAP_DELAY_PREFIX, _h(names.id_of(sp)), _h(names.id_of(side)))
    raise ValueError('test wrapper kind %r' % (kind,))


def wrap_create(kind, alias, sp, side):
    """(method, params) that make a test wrapper of kind over side alias (latencies 0)."""
    if kind == WRAP_ERROR:
        return 'bdev_error_create', {'base_name': alias}
    if kind == WRAP_DELAY:
        return 'bdev_delay_create', {'name': wrap_name(kind, alias, sp, side),
                                     'base_bdev_name': alias, 'avg_read_latency': 0,
                                     'p99_read_latency': 0, 'avg_write_latency': 0,
                                     'p99_write_latency': 0}
    raise ValueError('test wrapper kind %r' % (kind,))


def wrap_delete(kind, name):
    """(method, params) that delete a test wrapper."""
    if kind == WRAP_ERROR:
        return 'bdev_error_delete', {'name': name}
    if kind == WRAP_DELAY:
        return 'bdev_delay_delete', {'name': name}
    raise ValueError('test wrapper kind %r' % (kind,))


@contextlib.contextmanager
def _timeout(client, seconds, at_least=False):
    """Within the block, the client's per-call timeout is seconds (at_least: never shorter
    than it was; a client without a timeout keeps none)."""
    old = client.timeout
    if at_least:
        client.timeout = None if old is None else max(old, seconds)
    else:
        client.timeout = seconds
    try:
        yield client
    finally:
        client.timeout = old


class _Probe:
    """What a converge pass read, kept up to date by its own changes."""

    def __init__(self):
        self.bdevs = {}
        self.lvstores = []
        self.lvols = {}             # the lvols of the DN's store: name -> lvol
        self.subs = {}              # nqn -> subsystem (no discovery subsystem)
        self.deleted = set()        # NQNs deleted in this pass

    def live_subs(self):
        return {n: s for n, s in self.subs.items() if n not in self.deleted}


# -- the agent ----------------------------------------------------------------------------------

class DnAgent:
    """The agent of one DN: its local store (node.DnStore) and its target's client.

    a = DnAgent('dn1', client, store); a.syncup(dn=..., sides=[...]); rows = a.converge();
    t = a.fence(sp, term, host). It keeps nothing in memory that its files do not hold (a new
    DnAgent over the same files is the same agent), except export_bdev (test tools: side
    alias -> a bdev to export instead of the side, such as an error or delay bdev made over
    it before the export), test_wrap (side alias -> {"kind"}: a wrapper the converge makes
    itself, see the module's docstring) and last_confirm."""

    def __init__(self, name, client, store, grace_s=GRACE_S, remove_timeout_ms=REMOVE_TIMEOUT_MS,
                 fence_timeout_s=FENCE_TIMEOUT_S,
                 converge_remove_timeout_ms=CONVERGE_REMOVE_TIMEOUT_MS,
                 converge_wait_s=CONVERGE_WAIT_S):
        self.name = name
        self.client = client
        self.store = store
        self.c = store.cluster
        self.dn = store.dn
        self.grace_s = grace_s
        self.remove_timeout_ms = remove_timeout_ms
        self.fence_timeout_s = fence_timeout_s
        self.converge_remove_timeout_ms = converge_remove_timeout_ms
        self.converge_wait_s = converge_wait_s
        self.export_bdev = {}
        self.test_wrap = {}         # side alias -> {'kind': 'error' | 'delay'} (a test hook)
        self.last_confirm = {}      # sp (16 hex digits) -> (term, monotonic time)

    def __repr__(self):
        return 'DnAgent(%s, dn %s)' % (self.name, _h(self.dn))

    # -- names ----------------------------------------------------------------------------

    @property
    def disk_name(self):
        return names.disk_bdev(self.c, self.dn)

    @property
    def adapter_name(self):
        return names.disk_adapter(self.c, self.dn)

    def disk_base_of(self, dn):
        """The disk bdev of the SyncupDn dn: the disk's AIO bdev, or namespace 1 of a pcie
        disk's controller (named disk_name)."""
        if disk_kind((dn or {}).get('disk')) == DISK_PCIE:
            return '%sn%d' % (self.disk_name, DISK_NSID)
        return self.disk_name

    def disk_bdev_of(self, dn):
        """The bdev the DN's store sits on, for the SyncupDn dn: the adapter dnv_blk4k over the
        disk bdev under the disk option blk4k, else the disk bdev itself (disk_base_of)."""
        if disk_blk4k((dn or {}).get('disk')):
            return self.adapter_name
        return self.disk_base_of(dn)

    @property
    def store_name(self):
        return names.dn_store(self.c, self.dn)

    def side_alias(self, sp, side):
        return names.side_alias(self.c, self.dn, sp, side)

    def leg_nqn(self, sp, leg):
        return names.leg_nqn(self.c, sp, leg)

    # -- syncups ----------------------------------------------------------------------------

    def _owner(self, what, s):
        if s.get('cluster') != _h(self.c) or s.get('dn') != _h(self.dn):
            raise node.Refused(what, 'another DN', (_h(self.c), _h(self.dn)),
                               (s.get('cluster'), s.get('dn')))

    def syncup(self, dn=None, sides=None):
        """Apply the SyncupDn and/or the whole set of SyncupSides (sides: a list; None leaves
        the sides as they are). The revision gate is checked for every object before anything
        is written: one lower revision refuses the call (node.Refused) and changes nothing.
        A held side the set does not name is marked removed. Returns {"dn": 'new'|'same'|
        'newer', "sides": {"<sp>-<side>": 'new'|'same'|'newer'|'removed'}}."""
        if dn is not None:
            self._owner('SyncupDn', dn)
            held = self.store.get_dn()
            if held is not None and int(held.get('revision', 0)) > int(dn['revision']):
                raise node.Refused('SyncupDn', 'lower revision', int(held['revision']),
                                   int(dn['revision']))
        if sides is not None:
            seen = set()
            for s in sides:
                self._owner('SyncupSide', s)
                k = (s['sp'], s['side'])
                if k in seen:
                    raise node.Refused('SyncupSide', 'named twice', None, k)
                seen.add(k)
                held = self.store.get_side(s['sp'], s['side'])
                if held is not None and int(held.get('revision', 0)) > int(s['revision']):
                    raise node.Refused('SyncupSide %s-%s' % k, 'lower revision',
                                       int(held['revision']), int(s['revision']))
        out = {}
        if dn is not None:
            out['dn'] = self.store.put_dn(dn)
        if sides is not None:
            res = {}
            for s in sides:
                res['%s-%s' % (s['sp'], s['side'])] = self.store.put_side(s)
            for held in self.store.sides():
                if not held:
                    continue
                k = '%s-%s' % (held['sp'], held['side'])
                if k not in res and not held.get('removed'):
                    d = dict(held, removed=True, removed_at=round(time.time(), 3))
                    self.store.write(self.store.side_file(held['sp'], held['side']), d)
                    res[k] = 'removed'
            out['sides'] = res
        return out

    def syncup_side(self, side):
        """Apply one SyncupSide (the others are left as they are)."""
        self._owner('SyncupSide', side)
        return self.store.put_side(side)

    def sides(self, removed=False):
        """The held SyncupSides (removed ones only if removed)."""
        return [s for s in self.store.sides() if s and (removed or not s.get('removed'))]

    # -- reads ------------------------------------------------------------------------------

    def _probe(self):
        p = _Probe()
        p.bdevs = {b['name']: b for b in self.client.bdev_get_bdevs() or []}
        p.lvstores = list(self.client.bdev_lvol_get_lvstores() or [])
        if any(s.get('name') == self.store_name for s in p.lvstores):
            p.lvols = {lv['name']: lv
                       for lv in self.client.bdev_lvol_get_lvols(lvs_name=self.store_name) or []}
        p.subs = self._subsystems()
        return p

    def _subsystems(self):
        return {s['nqn']: s for s in self.client.nvmf_get_subsystems() or []
                if s.get('subtype') != 'Discovery'}

    def _reread(self, p, bdevs=True, lvols=True, lvstores=False):
        if lvstores:
            p.lvstores = list(self.client.bdev_lvol_get_lvstores() or [])
        if bdevs:
            p.bdevs = {b['name']: b for b in self.client.bdev_get_bdevs() or []}
        if lvols:
            p.lvols = {lv['name']: lv
                       for lv in self.client.bdev_lvol_get_lvols(lvs_name=self.store_name) or []}

    def leg_subsystems(self, sp=None):
        """{nqn: subsystem} of this cluster's leg subsystems on the DN (of pool sp if given)."""
        sp = None if sp is None else names.id_of(sp)
        out = {}
        for nqn, s in self._subsystems().items():
            k = leg_key(nqn, self.c)
            if k is not None and (sp is None or k[0] == sp):
                out[nqn] = s
        return out

    def controllers(self, nqn):
        """The controllers of subsystem nqn ([] if it does not exist)."""
        try:
            return list(self.client.nvmf_subsystem_get_controllers(nqn) or [])
        except lrpc.RpcError as e:
            if lrpc.is_not_found(e):
                return []
            raise

    def lvstore(self):
        """The DN's store as listed, or None."""
        return self.client.get_lvstore(self.store_name)

    def snapshot(self):
        """What the DN holds now (reads only): {"store", "lvols", "exports", "fences"}, for
        checks and evidence."""
        st = self.lvstore()
        lvols = self.client.bdev_lvol_get_lvols(lvs_name=self.store_name) if st else []
        exports = {}
        for nqn, s in self.leg_subsystems().items():
            exports[nqn] = {'hosts': hosts_of(s), 'namespaces': s.get('namespaces') or [],
                            'listen_addresses': s.get('listen_addresses') or [],
                            'allow_any_host': s.get('allow_any_host'),
                            'serial_number': s.get('serial_number'),
                            'controllers': [{'cntlid': x.get('cntlid'),
                                             'hostnqn': x.get('hostnqn')}
                                            for x in self.controllers(nqn)]}
        return {'store': st, 'lvols': lvols, 'exports': exports, 'fences': self.store.fences()}

    # -- the fence --------------------------------------------------------------------------

    def _write_fence(self, sp, term, host, confirmed):
        self.store.write(self.store.fence_file(sp), {'term': int(term), 'host': host,
                                                     'confirmed': bool(confirmed)})

    def fence(self, sp, term, host, remove_timeout_ms=None, timeout_s=None):
        """Fence pool sp's legs on this DN for term and host (the new primary cntlr's host
        NQN). Returns the confirmation time (time.monotonic(); for a fence that finds nothing
        to do, the time this agent confirmed the term first, if it did); raises FenceError when
        refused (nothing written) or not confirmed within timeout_s (the record keeps the term,
        unconfirmed; the same fence again resumes it). See the module's docstring."""
        sp = names.id_of(sp)
        term = int(term)
        if not host:
            raise ValueError('a fence needs a host NQN')
        remove_timeout_ms = self.remove_timeout_ms if remove_timeout_ms is None \
            else remove_timeout_ms
        timeout_s = self.fence_timeout_s if timeout_s is None else timeout_s
        rec = self.store.fence(sp)
        d = fence_decision(rec, term, host)
        if d == REFUSE_LOWER:
            raise FenceError(self.name, sp, term, host, d, 'stored term %d' % rec['term'], rec)
        if d == REFUSE_OTHER:
            raise FenceError(self.name, sp, term, host, d,
                             'term %d is stored with host %s: one term, one primary'
                             % (rec['term'], rec.get('host')), rec)
        if d in (NEW, SELF):
            self._write_fence(sp, term, host, confirmed=False)
        t_begin = time.monotonic()
        deadline = t_begin + timeout_s
        try:
            with _timeout(self.client, PROBE_TIMEOUT_S):
                subs = self.leg_subsystems(sp)
        except lrpc.RpcError as e:
            raise FenceError(self.name, sp, term, host, 'rpc', lrpc.err_text(e), rec)
        except (OSError, TimeoutError) as e:
            raise FenceError(self.name, sp, term, host, 'unreachable', lrpc.err_text(e), rec)
        acted = False
        try:
            for nqn in sorted(subs):
                if self._fence_leg(sp, term, nqn, subs[nqn], host, d == IDEMPOTENT, deadline,
                                   remove_timeout_ms):
                    acted = True
        except lrpc.RpcError as e:
            raise FenceError(self.name, sp, term, host, 'rpc', lrpc.err_text(e), rec)
        except (OSError, TimeoutError) as e:
            raise FenceError(self.name, sp, term, host, 'unreachable', lrpc.err_text(e), rec)
        confirm = time.monotonic()
        held = self.last_confirm.get(_h(sp))
        if d == IDEMPOTENT and not acted and held is not None and held[0] == term:
            return held[1]      # nothing changed since this term's confirmation
        if d != IDEMPOTENT:
            self._write_fence(sp, term, host, confirmed=True)
            log('%s: pool %s fenced for term %d (%s, %s): %d leg(s) admit only %s (%.2f s)',
                self.name, _h(sp), term, d, 'held %s' % (rec,) if rec else 'nothing held',
                len(subs), host, confirm - t_begin)
        self.last_confirm[_h(sp)] = (term, confirm)
        return confirm

    def depose(self, sp, term, host, remove_timeout_ms=None):
        """A higher term for pool sp without the new primary's call: store {term, host,
        confirmed: false} (synced) before any RPC, then remove every host from the pool's leg
        subsystems on this DN (host included: nothing can be connected legitimately under an
        unconfirmed term), without waiting for their controllers and admitting nobody. The
        cntlr's own fence() then resumes: it waits for the old controllers and admits its
        host. Returns the decision (only 'new' and 'self' act); FenceError when refused, or
        when a removal fails ('rpc', 'unreachable': the record is written already)."""
        sp = names.id_of(sp)
        term = int(term)
        rec = self.store.fence(sp)
        d = fence_decision(rec, term, host)
        if d == REFUSE_LOWER:
            raise FenceError(self.name, sp, term, host, d, 'stored term %d' % rec['term'], rec)
        if d == REFUSE_OTHER:
            raise FenceError(self.name, sp, term, host, d,
                             'term %d is stored with host %s: one term, one primary'
                             % (rec['term'], rec.get('host')), rec)
        if d not in (NEW, SELF):
            return d
        self._write_fence(sp, term, host, confirmed=False)
        timeout_ms = self.converge_remove_timeout_ms if remove_timeout_ms is None \
            else remove_timeout_ms
        removed = []
        try:
            for nqn, sub in sorted(self.leg_subsystems(sp).items()):
                for h in hosts_of(sub):
                    if self._remove_host(sp, term, nqn, h, host, timeout_ms):
                        removed.append((nqn, h))
        except lrpc.RpcError as e:
            raise FenceError(self.name, sp, term, host, 'rpc', lrpc.err_text(e), rec)
        except (OSError, TimeoutError) as e:
            raise FenceError(self.name, sp, term, host, 'unreachable', lrpc.err_text(e), rec)
        log('%s: pool %s at term %d (%s, held %s): %d host(s) removed; %s waits for its fence',
            self.name, _h(sp), term, d, rec, len(removed), host)
        return d

    def _fence_leg(self, sp, term, nqn, sub, host, idempotent, deadline, remove_timeout_ms):
        """One leg subsystem of a fence (FenceError if a call fails or the old controllers
        outlive the deadline). host None admits nobody (an export with no stored fence).
        Returns True if it changed or waited for anything."""
        hosts = hosts_of(sub)
        remove, _, add = leg_fence_plan(hosts, [], host, idempotent)
        for h in remove:
            if not self._remove_host(sp, term, nqn, h, host, remove_timeout_ms):
                return True     # the subsystem went away: nothing of it left to fence
        # host's controllers, listed once no host can connect any more (it is off the list,
        # or it never was on it), are all old unless the fence is idempotent
        _, old_h, _ = leg_fence_plan(hosts, [] if idempotent else self.controllers(nqn), host,
                                     idempotent)
        waited = False
        while True:
            left = controllers_left(self.controllers(nqn), host, old_h)
            if not left:
                break
            if time.monotonic() >= deadline:
                raise FenceError(self.name, sp, term, host, 'timeout',
                                 '%s: controllers %s still listed' % (
                                     nqn, ['%s/%s' % (x.get('hostnqn'), x.get('cntlid'))
                                           for x in left]))
            waited = True
            time.sleep(POLL_S)
        if add:
            try:
                self.client.nvmf_subsystem_add_host(nqn, host)
            except lrpc.RpcError as e:
                if lrpc.is_not_found(e) or host in hosts_of(self.client.get_subsystem(nqn)):
                    return True
                raise FenceError(self.name, sp, term, host, 'rpc',
                                 'nvmf_subsystem_add_host %s: %s' % (nqn, lrpc.err_text(e)))
        return bool(remove) or waited or add

    def _remove_host(self, sp, term, nqn, h, host, remove_timeout_ms):
        """nvmf_subsystem_remove_host; a timeout answer is not an error (the caller polls).
        Returns False if the subsystem is gone."""
        try:
            with _timeout(self.client, remove_timeout_ms / 1000.0 + 10.0, at_least=True):
                self.client.nvmf_subsystem_remove_host(nqn, h, timeout_ms=int(remove_timeout_ms))
            return True
        except lrpc.RpcError as e:
            if lrpc.is_not_found(e):
                return False
            if lrpc.is_remove_host_timeout(e):
                log('%s: removal of %s from %s timed out; polling its controllers', self.name,
                    h, nqn)
                return True
            sub = self.client.get_subsystem(nqn)
            if sub is None:
                return False
            if h not in hosts_of(sub):
                return True
            raise FenceError(self.name, sp, term, host, 'rpc',
                             'nvmf_subsystem_remove_host %s %s: %s' % (nqn, h, lrpc.err_text(e)))

    # -- the converge -----------------------------------------------------------------------

    def converge(self, sweep=True):
        """One pass over the node's files (see the module's docstring). Returns DnRows."""
        rows = DnRows()
        dn = self.store.get_dn()
        if dn is None:
            rows.missing('syncup', 'no SyncupDn held: nothing to converge')
            return rows
        held = [s for s in self.store.sides() if s]
        wanted = [s for s in held if not s.get('removed')]
        removed = [s for s in held if s.get('removed')]
        try:
            p = self._probe()
            if not self._converge_disk(dn, p, rows):
                return rows
            if self._converge_store(dn, p, rows) is None:
                return rows
            self._converge_terms(wanted, p, rows)
            ready = self._converge_sides(wanted, p, rows)
            self._converge_exports(dn, wanted, ready, p, rows)
            self._converge_removed(removed, p, rows)
            if sweep:
                self._sweep(p, rows)
            self._drop_stale_fences(p)
        except (OSError, TimeoutError) as e:
            rows.error('target', 'unreachable: %s' % lrpc.err_text(e))
        except lrpc.RpcError as e:
            rows.error('target', 'unexpected answer: %s' % lrpc.err_text(e))
        return rows

    def _converge_disk(self, dn, p, rows):
        """The disk bdev (made if absent, checked), then under the option blk4k its adapter
        (_converge_adapter). False: no store this pass (an error row says why)."""
        disk = dn.get('disk') or {}
        kind = disk_kind(disk)
        name = self.disk_base_of(dn)
        b = p.bdevs.get(name)
        made = False
        if b is None:
            bs = int(disk.get('block_size') or 0)
            where = disk.get('traddr') if kind == DISK_PCIE else disk.get('path')
            if kind not in DISK_KINDS:
                rows.error(name, 'disk kind %r: the DN knows %s; refused, no store'
                           % (kind, ', '.join(DISK_KINDS)))
                return False
            if disk_blk4k(disk) and kind not in BLK4K_KINDS:
                rows.error(name, 'disk %s: the disk option blk4k on an %s disk: dnv_blk4k goes '
                                 'over a %s disk; refused, no store'
                           % (where, kind, ' or an '.join(BLK4K_KINDS)))
                return False
            why = block_size_refusal(disk, bs)
            if why:
                rows.error(name, 'disk %s (%s bytes) has %d-byte blocks; %s: refused, no store'
                           % (where, disk.get('size'), bs, why))
                return False
            try:
                if kind == DISK_PCIE:
                    self.client.call('bdev_nvme_attach_controller',
                                     {'name': self.disk_name, 'trtype': 'PCIe',
                                      'traddr': disk.get('traddr')})
                else:
                    self.client.bdev_aio_create(name, disk['path'], block_size=bs,
                                                fallocate=bool(disk.get('fallocate', True)))
            except lrpc.RpcError as e:
                if kind == DISK_PCIE:
                    rows.error(name, 'bdev_nvme_attach_controller of PCIe %s: %s'
                               % (disk.get('traddr'), lrpc.err_text(e)))
                else:
                    rows.error(name, 'bdev_aio_create of %s (%s bytes, %d-byte blocks): %s'
                               % (disk.get('path'), disk.get('size'), bs, lrpc.err_text(e)))
                return False
            b = self.client.get_bdev(name)
            if b is None:
                rows.error(name, 'created but not listed')
                return False
            p.bdevs[name] = b
            made = True
        errs, notes = disk_problems(b, disk)
        if errs:
            rows.error(name, '; '.join(errs + notes) + ': no store')
            return False
        rows.ok(name, ', '.join(['created' if made else 'present'] + notes))
        if not disk_blk4k(disk):
            return True
        return self._converge_adapter(b, p, rows)

    def _converge_adapter(self, base, p, rows):
        """The disk option blk4k: dnv_blk4k over the disk bdev base, made if absent
        (dnv_blk4k_create), checked against it (adapter_problems). False: no store this pass
        (an error row says why)."""
        name = self.adapter_name
        a = p.bdevs.get(name)
        made = False
        if a is None:
            try:
                self.client.call('dnv_blk4k_create', {'name': name, 'base': base['name']})
            except lrpc.RpcError as e:
                rows.error(name, 'dnv_blk4k_create over %s (%s-byte blocks): %s; no store'
                           % (base['name'], base.get('block_size'), lrpc.err_text(e)))
                return False
            a = self.client.get_bdev(name)
            if a is None:
                rows.error(name, 'created but not listed')
                return False
            p.bdevs[name] = a
            made = True
        errs = adapter_problems(a, base)
        if errs:
            rows.error(name, 'dnv_blk4k %s: %s: no store' % (name, '; '.join(errs)))
            return False
        rows.ok(name, '%s: %d blocks of %d bytes over %s (%s-byte blocks)'
                % ('created' if made else 'present', int(a.get('num_blocks') or 0),
                   DISK_BLOCK_SIZE, base['name'], base.get('block_size')))
        return True

    def _report_formatted(self, dn, rows):
        if not dn.get('formatted'):
            rows.reports.append({'kind': 'formatted', 'dn': _h(self.dn)})

    def _converge_store(self, dn, p, rows):
        own = self.store_name
        disk = self.disk_bdev_of(dn)
        on_disk = [s for s in p.lvstores if s.get('base_bdev') == disk]
        if on_disk:
            s = on_disk[0]
            if s.get('name') != own:
                rows.error(own, 'disk %s holds lvol store %s (%s): never formatted over'
                           % (disk, s.get('name'), s.get('uuid')))
                return None
            if s.get('cluster_size') != STORE_CLUSTER_SIZE:
                rows.error(own, 'cluster size %s, the DN formats with %d'
                           % (s.get('cluster_size'), STORE_CLUSTER_SIZE))
                return None
            self._report_formatted(dn, rows)
            rows.ok(own, 'held: %s of %s clusters free' % (s.get('free_clusters'),
                                                          s.get('total_data_clusters')))
            return s
        elsewhere = [s for s in p.lvstores if s.get('name') == own]
        if elsewhere:
            rows.error(own, 'listed on bdev %s, not on the disk %s'
                       % (elsewhere[0].get('base_bdev'), disk))
            return None
        try:
            res = self.client.bdev_lvol_load_lvstore(disk)
            loaded = True
        except lrpc.RpcError as e:
            if dn.get('formatted'):
                rows.error(own, 'bdev_lvol_load_lvstore %s: %s; nothing exported'
                           % (disk, lrpc.err_text(e)))
                return None
            if lrpc.is_errno(e, *LOAD_RETRY_ERRNOS):
                rows.error(own, 'bdev_lvol_load_lvstore %s: %s; not formatted, tried again at '
                                'the next pass' % (disk, lrpc.err_text(e)))
                return None
            loaded = False
            why = lrpc.err_text(e)
        if loaded:
            if (res or {}).get('name') != own:
                rows.error(own, 'disk %s holds lvol store %s (%s): never formatted over'
                           % (disk, (res or {}).get('name'), (res or {}).get('uuid')))
                return None
            text = 'loaded: %s of %s lvols opened' % (res.get('lvols_opened'),
                                                       res.get('lvols_found'))
        else:
            try:
                self.client.bdev_lvol_create_lvstore(disk, own, cluster_sz=STORE_CLUSTER_SIZE,
                                                     clear_method=STORE_CLEAR_METHOD)
            except lrpc.RpcError as e:
                rows.error(own, 'bdev_lvol_create_lvstore on %s: %s' % (disk, lrpc.err_text(e)))
                return None
            text = 'formatted (the load found no store: %s)' % why
            log('%s: formatted disk %s: store %s', self.name, disk, own)
        self._reread(p, bdevs=True, lvols=True, lvstores=True)
        s = next((x for x in p.lvstores if x.get('name') == own), None)
        if s is None:
            rows.error(own, '%s, but not listed' % text)
            return None
        self._report_formatted(dn, rows)
        rows.ok(own, '%s; %s of %s clusters free' % (text, s.get('free_clusters'),
                                                    s.get('total_data_clusters')))
        return s

    def _converge_terms(self, wanted, p, rows):
        """Per pool of the held sides: the syncups' fence {term, host} against the stored
        record (depose() for a higher term). One row "fence-<sp>" per pool."""
        want = {}
        for s in wanted:
            f = s.get('fence') or {}
            if not f.get('host') or f.get('term') is None:
                continue
            cur = want.get(s['sp'])
            if cur is None or int(f['term']) > int(cur['term']):
                want[s['sp']] = {'term': int(f['term']), 'host': f['host']}
        acted = False
        for sp in sorted(set(s['sp'] for s in wanted)):
            obj = 'fence-' + sp
            rec = self.store.fence(sp)
            f = want.get(sp)
            if f is None:
                rows.ok(obj, 'no primary in the syncups; stored %s' % (rec,))
                continue
            d = fence_decision(rec, f['term'], f['host'])
            if rec is None and self._unconnected(sp, f['host'], p):
                self._write_fence(sp, f['term'], f['host'], confirmed=True)
                rows.ok(obj, 'no fence stored, no other host listed and no controller on the '
                             'target: term %d, %s stored' % (f['term'], f['host']))
                log('%s: pool %s: term %d and host %s taken from the syncups (nothing held, no '
                    'other host and no controller on the target)', self.name, sp, f['term'],
                    f['host'])
                continue
            if d in (NEW, SELF):
                acted = True
                try:
                    self.depose(sp, f['term'], f['host'])
                    rows.ok(obj, 'term %d stored (%s; held %s): every host removed, %s is '
                                 'admitted by its fence' % (f['term'], d, rec, f['host']))
                except FenceError as e:
                    rows.error(obj, str(e))
            elif d == RESUME:
                rows.ok(obj, 'term %d stored, unconfirmed: %s is admitted by its fence'
                        % (f['term'], f['host']))
            elif d == REFUSE_OTHER:
                rows.error(obj, 'the syncups name host %s for term %d; stored %s: kept'
                           % (f['host'], f['term'], rec))
            elif d == REFUSE_LOWER:
                rows.ok(obj, 'stored term %d, the syncups say %d: kept' % (rec['term'],
                                                                           f['term']))
            else:
                rows.ok(obj, 'term %d, %s' % (rec['term'], rec.get('host')))
        if acted:
            p.subs = self._subsystems()

    def _unconnected(self, sp, host, p):
        """True if no leg subsystem of pool sp on the target lists a host other than host, and
        none has a controller at all (a new pool, a restarted target): only then may the
        syncups' {term, host} be stored as confirmed without a fence. A controller of host
        itself does not qualify: its host NQN is one per cntlr, the same in every term, so an
        earlier term's or process's controller cannot be told from the live primary's; with
        files lost while the target served, the pool is deposed and the cntlr's own fence
        waits for every controller listed then (self-fence)."""
        for nqn, sub in p.live_subs().items():
            k = leg_key(nqn, self.c)
            if k is None or k[0] != names.id_of(sp):
                continue
            if any(h != host for h in hosts_of(sub)):
                return False
            if self.controllers(nqn):
                return False
        return True

    def _converge_sides(self, wanted, p, rows):
        """The side lvols; returns {(sp, side): lvol} of the sides present as wanted."""
        own = self.store_name
        ready, made = {}, []
        for s in sorted(wanted, key=lambda x: (x['sp'], x['side'])):
            lname = names.side_lvol(s['sp'], s['side'])
            alias = self.side_alias(s['sp'], s['side'])
            size = int(s['size'])
            if size <= 0 or size % sz.MiB:
                rows.error(alias, 'size %d is not a whole number of MiB' % size)
                continue
            lv = p.lvols.get(lname)
            if lv is None:
                try:
                    self.client.bdev_lvol_create(lname, size // sz.MiB, lvs_name=own,
                                                 thin_provision=False,
                                                 clear_method=SIDE_CLEAR_METHOD)
                except lrpc.RpcError as e:
                    rows.error(alias, 'bdev_lvol_create (%d MiB, thick): %s'
                               % (size // sz.MiB, lrpc.err_text(e)))
                    continue
                made.append(s)
                continue
            self._side_ready(s, lv, p, rows, ready, 'present')
        if made:
            self._reread(p, bdevs=True, lvols=True)
            for s in made:
                lv = p.lvols.get(names.side_lvol(s['sp'], s['side']))
                if lv is None:
                    rows.error(self.side_alias(s['sp'], s['side']), 'created but not listed')
                    continue
                self._side_ready(s, lv, p, rows, ready, 'created')
        return ready

    def _side_ready(self, s, lv, p, rows, ready, how):
        alias = self.side_alias(s['sp'], s['side'])
        probs = side_problems(lv, p.bdevs.get(lv.get('uuid')), int(s['size']))
        if probs:
            rows.error(alias, '%s: not changed' % '; '.join(probs))
            return
        ready[(s['sp'], s['side'])] = lv
        rows.ok(alias, '%s, thick, %d MiB, %s' % (how, int(s['size']) // sz.MiB, lv.get('uuid')))
        if not s.get('provisioned'):
            rows.reports.append({'kind': 'side', 'dn': _h(self.dn), 'sp': s['sp'],
                                 'side': s['side'], 'leg': s['leg'], 'uuid': lv.get('uuid')})

    def _converge_exports(self, dn, wanted, ready, p, rows):
        for s in sorted(wanted, key=lambda x: (x['sp'], x['leg'])):
            nqn = self.leg_nqn(s['sp'], s['leg'])
            sub = p.subs.get(nqn) if nqn not in p.deleted else None
            if not exported(s, dn.get('level')):
                why = 'not provisioned' if not s.get('provisioned') else 'level %s' % max(
                    (dn.get('level'), s.get('level')), key=level_index)
                if sub is None:
                    rows.ok(nqn, 'not exported: %s' % why)
                    continue
                try:
                    self.client.nvmf_delete_subsystem(nqn)
                    p.deleted.add(nqn)
                    rows.ok(nqn, 'export deleted: %s' % why)
                except lrpc.RpcError as e:
                    rows.error(nqn, 'nvmf_delete_subsystem (%s): %s' % (why, lrpc.err_text(e)))
                continue
            lv = ready.get((s['sp'], s['side']))
            if lv is None:
                rows.pending(nqn, 'its side is not ready')
                continue
            if not self._ensure_wrap(s, p, rows):
                continue
            self._ensure_export(dn, s, nqn, sub, lv, p, rows)

    def _ensure_wrap(self, s, p, rows):
        """A side's test wrapper (test_wrap), made if absent and exported instead of the side.
        False (an error row) if it cannot be made: the side is not exported then."""
        alias = self.side_alias(s['sp'], s['side'])
        tw = self.test_wrap.get(alias)
        if not tw:
            return True
        kind = tw.get('kind')
        try:
            name = wrap_name(kind, alias, s['sp'], s['side'])
        except ValueError as e:
            rows.error(alias, str(e))
            return False
        if name not in p.bdevs:
            method, params = wrap_create(kind, alias, s['sp'], s['side'])
            try:
                self.client.call(method, params)
            except lrpc.RpcError as e:
                rows.error(alias, '%s: %s' % (method, lrpc.err_text(e)))
                return False
            b = self.client.get_bdev(name)
            if b is None:
                rows.error(alias, '%s: %s not listed' % (method, name))
                return False
            p.bdevs[name] = b
            rows.ok(name, 'test wrapper (%s) over %s' % (kind, alias))
            log('%s: test wrapper %s (%s) over side %s', self.name, name, kind, alias)
        self.export_bdev[alias] = name
        return True

    def _drop_wrap(self, alias, sp, side, p, rows):
        """Delete a side's test wrapper before its lvol goes; False (an error row) if it stays."""
        tw = self.test_wrap.get(alias)
        name = self.export_bdev.get(alias)
        kind = (tw or {}).get('kind')
        if kind is None and name:
            kind = WRAP_ERROR if name.startswith(WRAP_ERROR_PREFIX) else WRAP_DELAY
        if kind is None:
            return True
        if not name:
            name = wrap_name(kind, alias, sp, side)
        if name in p.bdevs:
            method, params = wrap_delete(kind, name)
            try:
                self.client.call(method, params)
            except lrpc.RpcError as e:
                if not lrpc.is_not_found(e):
                    rows.error(alias, '%s %s: %s' % (method, name, lrpc.err_text(e)))
                    return False
            p.bdevs.pop(name, None)
            rows.ok(name, 'test wrapper deleted')
        self.test_wrap.pop(alias, None)
        self.export_bdev.pop(alias, None)
        return True

    def _ensure_export(self, dn, s, nqn, sub, lv, p, rows):
        sp, leg = s['sp'], s['leg']
        alias = self.side_alias(sp, s['side'])
        ns_uuid, ns_nguid = names.dn_ns_identity(self.c, sp, leg)
        bdev = self.export_bdev.get(alias) or alias
        ns_bdevs = (bdev,) if alias in self.export_bdev else (lv.get('uuid'), alias)
        rec = self.store.fence(sp)
        host = rec.get('host') if rec else None
        confirmed = rec is None or rec.get('confirmed', True)
        lo, hi = LEG_CNTLID
        c = self.client
        done = []
        try:
            made = sub is None
            if made:
                c.nvmf_create_subsystem(nqn, serial_number=names.serial(leg),
                                        model_number=names.MODEL, allow_any_host=False,
                                        min_cntlid=lo, max_cntlid=hi,
                                        max_namespaces=LEG_MAX_NAMESPACES)
                done.append('created')
                sub = {'nqn': nqn, 'serial_number': names.serial(leg),
                       'model_number': names.MODEL, 'allow_any_host': False, 'min_cntlid': lo,
                       'max_cntlid': hi, 'namespaces': [], 'listen_addresses': [], 'hosts': []}
                p.subs[nqn] = sub
            probs = export_problems(sub, leg, ns_bdevs, ns_uuid, ns_nguid)
            if probs:
                rows.error(nqn, 'another identity: %s; not touched' % '; '.join(probs))
                return
            if not sub.get('namespaces'):
                c.nvmf_subsystem_add_ns(nqn, bdev, nsid=LEG_NSID, uuid=ns_uuid, nguid=ns_nguid)
                done.append('namespace %s' % bdev)
            if not has_listener(sub, dn['addr'], dn['port']):
                c.nvmf_subsystem_add_listener(nqn, dn['addr'], dn['port'])
                done.append('listener %s:%s' % (dn['addr'], dn['port']))
        except lrpc.RpcError as e:
            rows.error(nqn, '%s: %s' % (', '.join(done) or 'nvmf_create_subsystem',
                                        lrpc.err_text(e)))
            return
        hs = hosts_of(sub)
        if not confirmed:
            # the cntlr's fence call admits its host; until then the hosts are the fence's
            rows.ok(nqn, '%s; admits %s until the fence for term %s (%s) is confirmed'
                    % (', '.join(done) or 'exported', hs or 'no host', rec.get('term'), host))
            if done:
                log('%s: export %s (%s): %s', self.name, nqn, alias, ', '.join(done))
            return
        want = [host] if host else []
        if hs != want:
            if made:
                if host:
                    try:
                        c.nvmf_subsystem_add_host(nqn, host)
                    except lrpc.RpcError as e:
                        rows.error(nqn, 'nvmf_subsystem_add_host %s: %s' % (host,
                                                                            lrpc.err_text(e)))
                        return
                    done.append('host %s' % host)
            else:
                try:
                    self._fence_leg(sp, rec.get('term') if rec else None, nqn, sub, host, True,
                                    time.monotonic() + self.converge_wait_s,
                                    self.converge_remove_timeout_ms)
                except FenceError as e:
                    (rows.pending if e.reason == 'timeout' else rows.error)(nqn, e.text)
                    return
                except lrpc.RpcError as e:
                    rows.error(nqn, 'hosts %s, want %s: %s' % (hs, want, lrpc.err_text(e)))
                    return
                done.append('hosts %s -> %s' % (hs, want))
        rows.ok(nqn, '%s; admits %s' % (', '.join(done) or 'exported', host or 'no host'))
        if done:
            log('%s: export %s (%s): %s', self.name, nqn, alias, ', '.join(done))

    def _exporters(self, lv, alias, p):
        """NQNs of the live subsystems with lvol lv (or its alias) as a namespace."""
        out = []
        for nqn, sub in p.live_subs().items():
            for ns in sub.get('namespaces') or ():
                if ns.get('bdev_name') in (lv.get('uuid'), alias):
                    out.append(nqn)
        return out

    def _delete_lvol(self, alias, p, lname):
        self.client.bdev_lvol_delete(alias)
        p.lvols.pop(lname, None)

    def _converge_removed(self, removed, p, rows):
        for s in removed:
            sp, side, leg = s['sp'], s['side'], s['leg']
            nqn = self.leg_nqn(sp, leg)
            lname = names.side_lvol(sp, side)
            alias = self.side_alias(sp, side)
            gone = True
            if nqn in p.subs and nqn not in p.deleted:
                try:
                    self.client.nvmf_delete_subsystem(nqn)
                    p.deleted.add(nqn)
                    rows.ok(nqn, 'export of a removed side deleted')
                except lrpc.RpcError as e:
                    if lrpc.is_not_found(e):
                        p.deleted.add(nqn)
                    else:
                        rows.error(nqn, 'nvmf_delete_subsystem: %s' % lrpc.err_text(e))
                        gone = False
            lv = p.lvols.get(lname)
            if lv is not None and gone and not self._drop_wrap(alias, sp, side, p, rows):
                gone = False
                lv = None           # its test wrapper stays over it: the side stays too
            if lv is not None:
                by = self._exporters(lv, alias, p)
                if by:
                    rows.error(alias, 'a removed side still exported by %s: kept' % by)
                    gone = False
                else:
                    try:
                        self._delete_lvol(alias, p, lname)
                        rows.ok(alias, 'removed side deleted')
                    except lrpc.RpcError as e:
                        if not lrpc.is_not_found(e):
                            rows.error(alias, 'bdev_lvol_delete: %s' % lrpc.err_text(e))
                            gone = False
            if gone:
                self.store.drop_side(sp, side)
                log('%s: side %s (leg %s) removed', self.name, alias, leg)

    def _sweep(self, p, rows):
        held = [s for s in self.store.sides() if s]
        legs = {(names.id_of(s['sp']), names.id_of(s['leg'])) for s in held}
        sides = {(names.id_of(s['sp']), names.id_of(s['side'])) for s in held}
        now = time.time()
        orphans = []
        for nqn in sorted(p.live_subs()):
            k = leg_key(nqn, self.c)
            if k is None or k in legs:
                continue
            key = 'subsystem ' + nqn
            orphans.append(key)
            if not self.store.past_grace(key, self.grace_s, now):
                rows.pending(nqn, 'orphan leg subsystem, deleted once past the grace (%.0f s '
                                  'left)' % self._grace_left(key, now))
                continue
            try:
                self.client.nvmf_delete_subsystem(nqn)
                p.deleted.add(nqn)
                orphans.remove(key)
                rows.ok(nqn, 'orphan leg subsystem deleted')
                log('%s: swept orphan leg subsystem %s', self.name, nqn)
            except lrpc.RpcError as e:
                rows.error(nqn, 'orphan: nvmf_delete_subsystem: %s' % lrpc.err_text(e))
        for lname in sorted(p.lvols):
            lv = p.lvols[lname]
            k = side_key(lname)
            if k is None or k in sides:
                continue
            alias = lv.get('alias') or '%s/%s' % (self.store_name, lname)
            key = 'lvol ' + alias
            orphans.append(key)
            by = self._exporters(lv, alias, p)
            if by:
                self.store.first_seen(key, now)
                rows.pending(alias, 'orphan side, exported by %s' % by)
                continue
            if not self.store.past_grace(key, self.grace_s, now):
                rows.pending(alias, 'orphan side, deleted once past the grace (%.0f s left)'
                             % self._grace_left(key, now))
                continue
            if not self._drop_wrap(alias, k[0], k[1], p, rows):
                continue
            try:
                self._delete_lvol(alias, p, lname)
                orphans.remove(key)
                rows.ok(alias, 'orphan side deleted')
                log('%s: swept orphan side %s', self.name, alias)
            except lrpc.RpcError as e:
                rows.error(alias, 'orphan: bdev_lvol_delete: %s' % lrpc.err_text(e))
        self.store.forget(keep=orphans)

    def _grace_left(self, key, now):
        return max(0.0, self.store.first_seen(key, now) + self.grace_s - now)

    def _drop_stale_fences(self, p):
        """Drop the fence record of a pool of which nothing is left on the DN: no side file,
        no leg subsystem, no side lvol."""
        held = {names.id_of(s['sp']) for s in self.store.sides() if s}
        live = {k[0] for k in (leg_key(n, self.c) for n in p.live_subs()) if k}
        lvs = {k[0] for k in (side_key(n) for n in p.lvols) if k}
        for sp_hex in self.store.fences():
            sp = names.parse_hex16(sp_hex)
            if sp is None or sp in held or sp in live or sp in lvs:
                continue
            self.store.drop_fence(sp)


# -- start-up -----------------------------------------------------------------------------------

def startup(client, pre_init=()):
    """The DN process's start-up over a dnv_tgt started with --wait-for-rpc (world.World.start
    sends the same calls for a DN)."""
    client.call('bdev_set_options', dict(BDEV_OPTS))
    for method, params in pre_init or ():
        client.call(method, params)
    client.call('nvmf_set_config', dict(NVMF_CONFIG))
    client.call('framework_start_init')
    client.call('framework_wait_init')
    client.bdev_lvol_set_options(**LVOL_OPTS)
    client.nvmf_create_transport(TRANSPORT)


def _config(client, subsystem):
    return {e.get('method'): e.get('params') or {}
            for e in client.call('framework_get_config', {'name': subsystem}) or []}


def startup_problems(client):
    """What a DN process's settings lack ([] = as the role wants): auto-examine off,
    zero-on-allocate off, dup_host_policy restrict_per_listener, a TCP transport."""
    out = []
    bdev = _config(client, 'bdev')
    if bdev.get('bdev_set_options', {}).get('bdev_auto_examine') is not False:
        out.append('bdev_auto_examine %s' % bdev.get('bdev_set_options', {}).get(
            'bdev_auto_examine'))
    if bdev.get('bdev_lvol_set_options', {}).get('zero_on_allocate') is not False:
        out.append('zero_on_allocate %s' % bdev.get('bdev_lvol_set_options', {}).get(
            'zero_on_allocate'))
    nvmf = _config(client, 'nvmf')
    pol = nvmf.get('nvmf_set_config', {}).get('dup_host_policy')
    if pol != NVMF_CONFIG['dup_host_policy']:
        out.append('dup_host_policy %s' % pol)
    if not any((t.get('trtype') or '').upper() == TRANSPORT
               for t in client.nvmf_get_transports() or []):
        out.append('no %s transport' % TRANSPORT)
    return out


# -- the World's DN agents (lane) ---------------------------------------------------------------

_REGISTRY = {}     # (cluster, dn) -> DnAgent: whom fence() reaches for a DN id


def register(a):
    """Make DnAgent a the one fence() reaches for its (cluster, DN); returns it."""
    _REGISTRY[(a.c, a.dn)] = a
    return a


def new_agent(w, name):
    """A new DnAgent of DN process name over its node files (an agent restart: it keeps
    nothing but its files), registered in w.agents and for fence()."""
    a = DnAgent(name, w.rpc(name), w.store(name), grace_s=w.args.grace_s)
    w.agents[name] = a
    return register(a)


def agent(w, name):
    """The World's DnAgent of DN process name (made on first use)."""
    a = w.agents.get(name)
    if not isinstance(a, DnAgent):
        a = new_agent(w, name)
    return a


def start(w, name, pre_init=None, check=True):
    """Start (or restart) DN process name with the DN's start-up (World.start: auto-examine
    off, dup_host_policy restrict_per_listener, zero-on-allocate off, the TCP transport), check
    the settings, and return its agent. The agent converges once the worker calls it."""
    w.start(name, pre_init=pre_init, restrict=True)
    if check:
        c = w.client(name, actor=lrpc.START)
        try:
            probs = startup_problems(c)
        finally:
            c.close()
        common.check(not probs, '%s: start-up settings: %s' % (name, '; '.join(probs)))
    return agent(w, name)


class FenceResult:
    """The fences of one pool on several DNs: fenced (names), failed {name: text}, confirm
    {name: time}, last_confirm (the latest; None if none confirmed)."""

    def __init__(self):
        self.started = time.monotonic()
        self.last_confirm = None
        self.fenced = []
        self.failed = {}
        self.confirm = {}

    @property
    def ok(self):
        return not self.failed

    def __repr__(self):
        return 'FenceResult(fenced=%s, failed=%s)' % (self.fenced, self.failed)


def pool_of_host(host_nqn):
    """(cluster, sp, cntlr) of a cntlr host NQN (kind 6), else ValueError."""
    n = names.parse_nqn(host_nqn)
    if n is None or n.kind != names.NQN_CNTLR_HOST:
        raise ValueError('not a cntlr host NQN: %r' % (host_nqn,))
    return n.ids


def fence(dn_node, leg, term, new_host_nqn, old_host_nqn=None, **kw):
    """The fence as a CN agent calls it per leg (cn.CnAgent's fence hook): fence the leg's
    pool on the DN for term and the cntlr's host NQN, which names the pool (kind 6), and
    return the confirmation time. dn_node: a DnAgent, or the DN's id (int or 16 hex digits)
    of an agent made by new_agent() (register()). leg is not needed (the fence covers every
    leg of the pool on the DN, and its record is the pool's); old_host_nqn is not used (every
    other host is removed). Later calls for the pool's other legs on the same DN find nothing
    to do and answer the same confirmation time."""
    c, sp, _ = pool_of_host(new_host_nqn)
    if isinstance(dn_node, DnAgent):
        a = dn_node
    else:
        a = _REGISTRY.get((c, names.id_of(dn_node)))
        if a is None:
            raise FenceError('dn %s' % dn_node, sp, term, new_host_nqn, 'unknown',
                             'no DN agent registered for it')
    return a.fence(sp, term, new_host_nqn, **kw)


def agent_by_id(w, dn_id):
    """The World's DnAgent of the DN with id dn_id (int or 16 hex digits)."""
    return agent(w, w.record.dn(names.id_of(dn_id)).name)


def fencer(w):
    """fence() bound to World w (a DN id is looked up in its record): the CN agents' fence
    hook in a World."""
    def fn(dn_node, leg, term, new_host_nqn, old_host_nqn=None, **kw):
        a = dn_node if isinstance(dn_node, DnAgent) else agent_by_id(w, dn_node)
        return fence(a, leg, term, new_host_nqn, old_host_nqn, **kw)
    return fn


def fence_dns(agents, sp, term, host, require_all=False, **kw):
    """Fence pool sp for (term, host) on each DnAgent of agents, in order. A DN that refuses
    or does not confirm is in .failed (FenceError if require_all)."""
    res = FenceResult()
    for a in agents:
        try:
            t = a.fence(sp, term, host, **kw)
        except FenceError as e:
            res.failed[a.name] = str(e)
            log('fence of %s for term %d failed: %s', a.name, term, e)
            continue
        res.fenced.append(a.name)
        res.confirm[a.name] = t
        res.last_confirm = t if res.last_confirm is None else max(res.last_confirm, t)
    if require_all and res.failed:
        raise FenceError('dns', sp, term, host, 'failed', '%s' % res.failed)
    return res


# -- worker-side helpers (the worker moves syncups and reports; the agent never reads the
#    record) -----------------------------------------------------------------------------------

def push(w, name, sides=True):
    """Hand DN name its SyncupDn and (sides) every SyncupSide from the record."""
    r = w.record
    return agent(w, name).syncup(dn=r.syncup_dn(name),
                                 sides=r.syncup_sides(name) if sides else None)


def apply_reports(record, reports, provision=False):
    """Apply a DN converge's reports to the record: "formatted" sets the DN formatted; "side"
    (a side ready) sets it provisioned if provision. Returns the number of changes."""
    n = 0
    for rp in reports or ():
        if rp['kind'] == 'formatted':
            d = record.dn(names.parse_hex16(rp['dn']))
            if not d.formatted:
                record.set_formatted(d)
                n += 1
        elif rp['kind'] == 'side' and provision:
            sp = names.parse_hex16(rp['sp'])
            side = names.parse_hex16(rp['side'])
            try:
                p = record.pool(sp)
            except model.RecordError:
                continue
            for _, _, lg in record.legs(p):
                if lg.side.id == side and not lg.side.provisioned:
                    record.set_provisioned(p, lg.side)
                    n += 1
    return n


def sync(w, name, provision=True, sweep=True, passes=3):
    """push, converge, apply the reports; again while the reports changed the record (a new
    format, a side provisioned), at most passes times. Returns the last pass's rows."""
    rows = None
    for _ in range(max(1, passes)):
        push(w, name)
        rows = agent(w, name).converge(sweep=sweep)
        if not apply_reports(w.record, rows.reports, provision):
            break
    return rows


def sync_all(w, names_=None, provision=True, sweep=True):
    """sync() of every DN of the World that runs (or of names_). Returns {name: rows}."""
    out = {}
    for n in (names_ or w.dn_names()):
        if w.alive(n):
            out[n] = sync(w, n, provision=provision, sweep=sweep)
    return out


def fence_pool(w, pool, dns=None, require_all=True, **kw):
    """The record's fence of a pool (its term, its primary cntlr's host NQN) on the DNs that
    hold its legs (or dns): what the primary's CN agent does before it attaches; for flows
    with no CN (the DN role alone) or a worker that fences ahead of the CN. Returns a
    FenceResult."""
    r = w.record
    p = r.pool(pool)
    host = r.fence_host(p)
    if host is None:
        raise ValueError('pool %s has no primary' % p.name)
    names_ = dns if dns is not None else [d.name for d in r.dns_of(p)]
    return fence_dns([agent(w, n) for n in names_], p.id, p.term, host,
                     require_all=require_all, **kw)


def check_rows(rows, what=''):
    """TestFail naming every row that is not ok."""
    probs = rows.problems()
    common.check(not probs, '%s: %s' % (what or 'DN converge', '; '.join(
        '%s %s: %s' % (r['object'], r['status'], r['text']) for r in probs)))

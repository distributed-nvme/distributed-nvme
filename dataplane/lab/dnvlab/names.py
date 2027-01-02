# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Names, ids and NVMe identities of the lab, in dnv's formats (common/name_fmt.go).

Pure: no RPC, no file, standard library only.

Ids. Every id is an unsigned 64-bit integer printed as 16 lower-case hex digits
(common.IdKeyFmt "%016x"). The cluster id is fnv64a over the cluster name's bytes followed by the
creation epoch as a big-endian uint64 (dnv's ClusterId, model/keys.go). DN, CN and pool ids come
from per-cluster counters, every per-pool object's id from the pool's one counter (model.py).

Names. Objects that live in a node's memory carry the node id, so that a sweep can attribute
them to a node: "dnv-{cluster}-{node}-{kind}-{id}...", as dnv names them. Objects written on
disk (lvol stores, lvols) carry no CN id: they move with the legs to the next primary. All ids
in a name are "%016x".

  object               SPDK object                 name
  DN disk              AIO bdev                    dnv-{c}-{dn}-dk
  DN disk adapter      dnv_blk4k over the disk     dnv-{c}-{dn}-da     (the disk option blk4k)
  DN store             lvol store                  dnv-{c}-{dn}
  side                 thick lvol                  d4-{sp}-{side}      (alias dnv-{c}-{dn}/d4-...)
  leg export           NVMe-oF subsystem, nsid 1   nqn.2024-01.io.dnv:5:{c}:{sp}:{leg}
  cntlr host           bdev_nvme host NQN          nqn.2024-01.io.dnv:6:{c}:{sp}:{cntlr}
  leg on a CN          bdev_nvme controller        dnv-{c}-{cn}-c9-{sp}-{leg}  (bdev ...n1)
  group                dnv_mirror                  dnv-{c}-{cn}-ca-{sp}-{grp}
  slice's concat       dnv_concat                  dnv-{c}-{cn}-c1-{sp}-{slice}
  slice store          lvol store                  dnv-{c}-{sp}-{slice}
  volume, per slice    thin lvol                   c3-{td}    (alias dnv-{c}-{sp}-{slice}/c3-...)
  hidden snapshot      lvol snapshot               cb-{td}
  stripe               dnv_stripe                  dnv-{c}-{cn}-c4-{sp}-{td}
  namespace gate       dnv_gate                    dnv-{c}-{cn}-c6-{sp}-{ns}
  lease group          mirror and gate lease       dnv-{c}-{sp}
  host-facing          NVMe-oF subsystem           the user's NQN (nqn.2026-12.io.dnvlab:{pool})

NQN kinds: 4 a transfer's subsystem (dnv's XferNqn); 5 a leg's subsystem, one per leg, no CN id
(dnv's LegNqn); 6 the host NQN a cntlr uses toward the legs of its pool, its own for a term
(mirror/design/CONTRACTS.md section 3 item 2), which dnv's CntlrHostNqn makes with the term
(pbconv.cntlr_host_nqn; cntlr_host_nqn here makes it without one); 7 a cntlr's clone-source host
NQN (pbconv.clone_src_host_nqn). dnv has no kinds 0 to 3; parse_nqn still decodes them (0 and 1
as dn_host_nqn and cn_host_nqn make them), and kind 6 only without the term.

Parsers are strict, as dnv's (common/name_parse.go): a name that does not decode exactly is "not
a dnv name" (None), never a half-decoded one, because a sweep's next move is a removal.
"""

import collections
import hashlib
import re
import struct
import uuid as _uuid

# -- prefixes and limits ------------------------------------------------------------------------

DM_PREFIX = 'dnv'
NQN_PREFIX = 'nqn.2024-01.io.dnv'           # common.NqnPrefix
LAB_NQN_PREFIX = 'nqn.2026-12.io.dnvlab'     # the lab's own NQNs: host-facing subsystems, hosts
MODEL = 'dnv'                                # NVMe model number of every dnv subsystem
CLUSTER_NAME = 'lab'

# The lane's two hosts (the kernel initiator and the host dnv_tgt process)
KERNEL_HOST_NQN = LAB_NQN_PREFIX + ':host.kernel'
SPDK_HOST_NQN = LAB_NQN_PREFIX + ':host.spdk'

UINT64_MAX = (1 << 64) - 1
LVOL_NAME_MAX = 63          # lvol store and lvol names: 1 to 63 characters (SPDK's lvol.h)
MIRROR_NAME_MAX = 127       # dnv_mirror names (mirror/module/dnv_mirror_internal.h)
SERIAL_MAX = 20             # NVMe serial number
MODEL_MAX = 40              # NVMe model number
NQN_MAX = 223               # NVMe qualified name
USER_NAME_MAX = 64          # pool, volume, ... names (common.MaxStrSize)
USER_NAME_RE = re.compile(r'^[a-zA-Z0-9\-_/.:]+$')

# dnv's limits a lab pool copies (common/constants.go)
MAX_CNTLRS = 4
MAX_SUBSYSTEMS = 4          # per pool
MAX_NAMESPACES = 4          # per subsystem (also the subsystem's max_namespaces)
MAX_HOSTS = 8               # per subsystem
CNTLID_BASE = 10000
CNTLID_SLOT = 5000
CNTLID_SLOTS = 8            # slots 0..7 (cntlid at most 0xffef)

# -- kinds --------------------------------------------------------------------------------------

# NQN kinds and the number of 16-digit ids each carries
NQN_DN_HOST = 0             # cluster, dn
NQN_CN_HOST = 1             # cluster, cn
NQN_SIDE_TO_CN = 2          # cluster, sp, leg, cn (not used by the lab)
NQN_MIGR_SRC = 3            # cluster, dn, sp, migr (not used by the lab)
NQN_XFER = 4                # cluster, sp, xfer    (dnv's XferNqn)
NQN_LEG = 5                 # cluster, sp, leg     (one subsystem per leg; dnv's LegNqn)
NQN_CNTLR_HOST = 6          # cluster, sp, cntlr   (one host NQN per cntlr; dnv's adds the term)
NQN_KIND_IDS = {NQN_DN_HOST: 2, NQN_CN_HOST: 2, NQN_SIDE_TO_CN: 4, NQN_MIGR_SRC: 4,
                NQN_XFER: 3, NQN_LEG: 3, NQN_CNTLR_HOST: 3}

# In-memory object kinds ("dnv-{c}-{node}-{kind}-{ids}") and their id counts (sp first)
KIND_DISK = 'dk'            # DN: the disk bdev (no id)
KIND_DISK_ADAPTER = 'da'    # DN: dnv_blk4k over the disk bdev, the disk option blk4k (no id)
KIND_CONCAT = 'c1'          # CN: sp, slice
KIND_STRIPE = 'c4'          # CN: sp, td
KIND_GATE = 'c6'            # CN: sp, ns
KIND_CLONE_SRC = 'c7'       # CN: sp, clone
KIND_XFER = 'c8'            # CN: sp, xfer
KIND_LEG = 'c9'             # CN: sp, leg
KIND_GROUP = 'ca'           # CN: sp, grp
KIND_VIEW = 'cd'            # CN: sp, clone, destination member index
DM_KIND_IDS = {KIND_DISK: 0, KIND_DISK_ADAPTER: 0, KIND_CONCAT: 2, KIND_STRIPE: 2, KIND_GATE: 2,
               KIND_CLONE_SRC: 2, KIND_XFER: 2, KIND_LEG: 2, KIND_GROUP: 2, KIND_VIEW: 3}
DN_KINDS = frozenset([KIND_DISK, KIND_DISK_ADAPTER])
CN_KINDS = frozenset(k for k in DM_KIND_IDS if k not in DN_KINDS)

# On-disk lvol kinds ("{kind}-{ids}") and their id counts
LVOL_SIDE = 'd4'            # sp, side
LVOL_VOLUME = 'c3'          # td
LVOL_SNAPSHOT = 'cb'        # td of the snapshot volume
LVOL_KIND_IDS = {LVOL_SIDE: 2, LVOL_VOLUME: 1, LVOL_SNAPSHOT: 1}

DmName = collections.namedtuple('DmName', 'cluster node kind ids')
BdevName = collections.namedtuple('BdevName', 'cluster node kind ids nsid')
NqnName = collections.namedtuple('NqnName', 'kind ids')
StoreName = collections.namedtuple('StoreName', 'kind cluster ids')     # kind 'dn' or 'slice'
LvolName = collections.namedtuple('LvolName', 'kind ids')
AliasName = collections.namedtuple('AliasName', 'store lvol')

# -- ids ----------------------------------------------------------------------------------------

_HEX16_RE = re.compile(r'^[0-9a-f]{16}$')


def hex16(i):
    """An id as dnv prints it (common.IdKeyFmt): 16 lower-case hex digits."""
    if isinstance(i, bool) or not isinstance(i, int) or not 0 <= i <= UINT64_MAX:
        raise ValueError('not a 64-bit id: %r' % (i,))
    return '%016x' % i


def parse_hex16(s):
    """The id of exactly 16 lower-case hex digits, else None (dnv's parseHex64,
    common/name_parse.go)."""
    if not isinstance(s, str) or not _HEX16_RE.match(s):
        return None
    return int(s, 16)


def id_of(v):
    """An id given as an int or as its 16-digit form; ValueError otherwise."""
    if isinstance(v, str):
        i = parse_hex16(v)
        if i is None:
            raise ValueError('not a 16-digit id: %r' % (v,))
        return i
    hex16(v)
    return v


def fnv64a(data):
    """64-bit FNV-1a of bytes."""
    h = 0xcbf29ce484222325
    for b in data:
        h ^= b
        h = (h * 0x100000001b3) & UINT64_MAX
    return h


def cluster_id(name, creation_epoch):
    """dnv's ClusterId (model/keys.go): fnv64a(name bytes + creation_epoch as a big-endian
    uint64)."""
    return fnv64a(name.encode('utf-8') + struct.pack('>Q', creation_epoch))


def _uuid_str(b16):
    h = b16.hex()
    return '%s-%s-%s-%s-%s' % (h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])


def dnv_uuid(kind, *ids):
    """A deterministic version-4-shaped UUID: the first 16 bytes of
    sha256("{kind}:{id:%016x}:...") with the version and variant bits set. An agent tells its
    own array from a stranger's by it."""
    text = ':'.join([kind] + [hex16(id_of(i)) for i in ids])
    b = bytearray(hashlib.sha256(text.encode('ascii')).digest()[:16])
    b[6] = (b[6] & 0x0f) | 0x40
    b[8] = (b[8] & 0x3f) | 0x80
    return _uuid_str(bytes(b))


def _identity(text):
    b = hashlib.sha256(text.encode('ascii')).digest()[:16]
    return _uuid_str(b), b.hex()


def dn_ns_identity(c, sp, leg):
    """common.DnNsIdentity: (uuid, nguid) of a leg's namespace, the first 16 bytes of
    sha256("dnv-ns:{c}:{sp}:{leg}"), as an 8-4-4-4-12 string and as 32 hex digits."""
    return _identity('dnv-ns:%s:%s:%s' % (hex16(id_of(c)), hex16(id_of(sp)), hex16(id_of(leg))))


def xfer_ns_identity(c, sp, xfer):
    """common.XferNsIdentity: sha256("dnv-xfer-ns:{c}:{sp}:{xfer}")."""
    return _identity('dnv-xfer-ns:%s:%s:%s' % (hex16(id_of(c)), hex16(id_of(sp)),
                                               hex16(id_of(xfer))))


def nvme_host_id(host_nqn):
    """common.NvmeHostId: the first 16 bytes of sha256("dnv-hostid:" + host NQN) as a UUID
    (the kernel host's --hostid; an SPDK process makes its own Host ID at start)."""
    return _uuid_str(hashlib.sha256(('dnv-hostid:' + host_nqn).encode('utf-8')).digest()[:16])


def random_ns_identity():
    """A host-facing namespace's identity at creation, as dnv's gateway makes it: a random
    version-4 UUID and, independently, a random 32-hex-digit NGUID."""
    return str(_uuid.uuid4()), _uuid.uuid4().hex


def serial(i):
    """NVMe serial number of a leg (leg id) or a host-facing subsystem (ss_id)."""
    return hex16(id_of(i))


def cntlid_range(slot):
    """(min_cntlid, max_cntlid) of cntlid slot `slot` (0..7)."""
    if not 0 <= slot < CNTLID_SLOTS:
        raise ValueError('cntlid slot %r outside 0..%d' % (slot, CNTLID_SLOTS - 1))
    lo = CNTLID_BASE + CNTLID_SLOT * slot
    return lo, lo + CNTLID_SLOT - 1


def valid_user_name(s):
    """dnv's rule for user names (pool, volume, ...; common.ValidStrPattern, MaxStrSize): 1 to 64
    bytes of [a-zA-Z0-9-_/.:]."""
    return (isinstance(s, str) and 0 < len(s.encode('utf-8')) <= USER_NAME_MAX
            and USER_NAME_RE.match(s) is not None)


# -- formatters ---------------------------------------------------------------------------------

def _dm(c, node, kind, *ids):
    if DM_KIND_IDS.get(kind) != len(ids):
        raise ValueError('kind %r takes %s ids, got %d' % (kind, DM_KIND_IDS.get(kind), len(ids)))
    return '-'.join([DM_PREFIX, hex16(id_of(c)), hex16(id_of(node)), kind]
                    + [hex16(id_of(i)) for i in ids])


def _nqn(kind, *ids):
    if NQN_KIND_IDS.get(kind) != len(ids):
        raise ValueError('NQN kind %r takes %s ids, got %d' % (kind, NQN_KIND_IDS.get(kind),
                                                                len(ids)))
    return ':'.join([NQN_PREFIX, '%01x' % kind] + [hex16(id_of(i)) for i in ids])


def _lvol(kind, *ids):
    if LVOL_KIND_IDS.get(kind) != len(ids):
        raise ValueError('lvol kind %r takes %s ids, got %d' % (kind, LVOL_KIND_IDS.get(kind),
                                                                 len(ids)))
    return '-'.join([kind] + [hex16(id_of(i)) for i in ids])


# DN
def disk_bdev(c, dn):
    """The DN's disk: an AIO bdev (a pcie disk: the bdev_nvme controller, its namespace bdev
    "<name>n1")."""
    return _dm(c, dn, KIND_DISK)


def disk_adapter(c, dn):
    """The DN's dnv_blk4k over its disk bdev (the disk option blk4k): 4096-byte blocks over a
    disk of 512, the bdev the DN's store sits on."""
    return _dm(c, dn, KIND_DISK_ADAPTER)


def dn_store(c, dn):
    """The DN's store: one lvol store per disk (37 characters)."""
    return '-'.join([DM_PREFIX, hex16(id_of(c)), hex16(id_of(dn))])


def side_lvol(sp, side):
    """A side: a thick lvol in the DN's store (36 characters)."""
    return _lvol(LVOL_SIDE, sp, side)


def side_alias(c, dn, sp, side):
    """The side lvol's bdev alias "<store>/<lvol>"."""
    return dn_store(c, dn) + '/' + side_lvol(sp, side)


def leg_nqn(c, sp, leg):
    """The subsystem that exports one leg's side on its DN (kind 5, no node id)."""
    return _nqn(NQN_LEG, c, sp, leg)


def dn_host_nqn(c, dn):
    """A DN's kind-0 NQN (no kind of dnv's: a disk node connects to nothing)."""
    return _nqn(NQN_DN_HOST, c, dn)


def cn_host_nqn(c, cn):
    """A CN's kind-1 NQN (no kind of dnv's). The legs admit the cntlr's host NQN of the term
    instead (pbconv.cntlr_host_nqn)."""
    return _nqn(NQN_CN_HOST, c, cn)


def cntlr_host_nqn(c, sp, cntlr):
    """A cntlr's kind-6 NQN without a term. The host NQN its pool's legs admit carries the term
    too (pbconv.cntlr_host_nqn, dnv's CntlrHostNqn: one per cntlr and term), so no agent admits
    this one."""
    return _nqn(NQN_CNTLR_HOST, c, sp, cntlr)


def xfer_nqn(c, sp, xfer):
    """A transfer's subsystem (kind 4; dnv's XferNqn)."""
    return _nqn(NQN_XFER, c, sp, xfer)


# CN
def leg_ctrlr(c, cn, sp, leg):
    """A leg's bdev_nvme controller on a CN."""
    return _dm(c, cn, KIND_LEG, sp, leg)


def leg_bdev(c, cn, sp, leg, nsid=1):
    """The bdev of a leg's namespace: "<controller>n<nsid>" (bdev_nvme's naming)."""
    return '%sn%d' % (leg_ctrlr(c, cn, sp, leg), nsid)


def group_mirror(c, cn, sp, grp):
    """A group: one dnv_mirror (74 characters)."""
    return _dm(c, cn, KIND_GROUP, sp, grp)


def group_uuid(c, sp, grp):
    """The array UUID of a group's mirror (written on its legs): DnvUuid("dnv-grp", c, sp, grp)."""
    return dnv_uuid('dnv-grp', c, sp, grp)


def slice_concat(c, cn, sp, slc):
    """A slice's dnv_concat: [md mirror | data mirror 0 | data mirror 1 ...]."""
    return _dm(c, cn, KIND_CONCAT, sp, slc)


def slice_store(c, sp, slc):
    """A slice's store: the lvol store on its concat (54 characters, no CN id)."""
    return '-'.join([DM_PREFIX, hex16(id_of(c)), hex16(id_of(sp)), hex16(id_of(slc))])


def volume_lvol(td):
    """A volume's thin lvol in one slice's store (19 characters)."""
    return _lvol(LVOL_VOLUME, td)


def volume_alias(c, sp, slc, td):
    return slice_store(c, sp, slc) + '/' + volume_lvol(td)


def snapshot_lvol(td):
    """The hidden snapshot under a snapshot volume td."""
    return _lvol(LVOL_SNAPSHOT, td)


def snapshot_alias(c, sp, slc, td):
    return slice_store(c, sp, slc) + '/' + snapshot_lvol(td)


def stripe(c, cn, sp, td):
    """A volume's dnv_stripe over its slices' lvols, in slice order (absent at one slice)."""
    return _dm(c, cn, KIND_STRIPE, sp, td)


def stripe_uuid(c, sp, td):
    """The UUID of volume td's dnv_stripe (stripe/design/DESIGN.md 11): DnvUuid("dnv-stripe",
    c, sp, td), the same on every cntlr and in every term."""
    return dnv_uuid('dnv-stripe', c, sp, td)


def ns_gate(c, cn, sp, ns):
    """A namespace's dnv_gate (ns = the namespace's id, not its index)."""
    return _dm(c, cn, KIND_GATE, sp, ns)


def gate_of(c, cn, sp, ss, ns):
    """The gate of namespace ns of subsystem ss on CN cn: a transfer's (kind c8, named by
    the transfer's id) or a host-facing namespace's (kind c6). ss and ns are syncup dicts or
    record objects."""
    tr = ss.get('transfer') if isinstance(ss, dict) else getattr(ss, 'transfer', None)
    if tr is not None:
        return xfer_gate(c, cn, sp, ss['id'] if isinstance(ss, dict) else ss.id)
    return ns_gate(c, cn, sp, ns['id'] if isinstance(ns, dict) else ns.id)


def xfer_gate(c, cn, sp, xfer):
    """A transfer's dnv_gate on a CN of the source pool (dnv's XferGateName): read-only
    over the origin's base, mode fail_writes; xfer = the transfer subsystem's id."""
    return _dm(c, cn, KIND_XFER, sp, xfer)


def xfer_gate_uuid(c, sp, xfer):
    """The bdev UUID of a transfer's gate: DnvUuid("dnv-xfer-gate", c, sp, xfer), not the
    transfer namespace's identity (a host-facing gate takes its namespace's UUID). The clone's
    source on a destination CN is a bdev_nvme bdev whose UUID is that identity (its NGUID), and a
    CN that is both the destination's primary and the source pool's standby holds both: one
    UUID twice would make the second bdev's register fail."""
    return dnv_uuid('dnv-xfer-gate', c, sp, xfer)


def clone_src_ctrlr(c, cn, sp, td):
    """A clone's source on a CN of the destination pool: the bdev_nvme controller of the
    transfer's NQN (dnv's CloneSrcCtrlrName); td = the destination volume's id."""
    return _dm(c, cn, KIND_CLONE_SRC, sp, td)


def clone_src_bdev(c, cn, sp, td, nsid=1):
    """The bdev of a clone's source namespace: "<controller>n<nsid>" (bdev_nvme's naming)."""
    return '%sn%d' % (clone_src_ctrlr(c, cn, sp, td), nsid)


def clone_view(c, cn, sp, td, i):
    """Member view i of a clone's source over N > 1 destination slices: i is the
    destination stripe's member index (stripe/design/DESIGN.md 11 and 15, point 17)."""
    return _dm(c, cn, KIND_VIEW, sp, td, i)


def view_uuid(c, sp, td, i):
    """The UUID of a clone's member view i, the esnap id its slice's clone stores:
    DnvUuid("dnv-view", c, sp, td, i), the same in every term (a takeover makes it again)."""
    return dnv_uuid('dnv-view', c, sp, td, i)


def lease_group(c, sp):
    """The pool's lease group (mirrors and gates); its term is the pool's term."""
    return '-'.join([DM_PREFIX, hex16(id_of(c)), hex16(id_of(sp))])


def user_nqn(pool_name, suffix=None):
    """The lab's host-facing NQN for a pool (dnv takes the user's): never in dnv's NQN namespace
    (common.NqnPrefix)."""
    if not valid_user_name(pool_name):
        raise ValueError('bad pool name %r' % (pool_name,))
    nqn = '%s:%s' % (LAB_NQN_PREFIX, pool_name)
    if suffix:
        nqn += '.' + suffix
    if len(nqn) > NQN_MAX or nqn.startswith(NQN_PREFIX + ':'):
        raise ValueError('bad host-facing NQN %r' % nqn)
    return nqn


def spdk_host_ctrlr(sp, ss):
    """The host dnv_tgt's bdev_nvme controller for host-facing subsystem ss of pool sp (a path
    per cntlr): h{sp}{ss}. Subsystem ids are per pool (model: ids in creation order), so two
    pools made alike have the same ss id and the pool's id is part of the name."""
    return 'h%s%s' % (hex16(id_of(sp)), hex16(id_of(ss)))


def spdk_host_bdev(sp, ss, nsid):
    """The host dnv_tgt's bdev of namespace nsid of subsystem ss of pool sp."""
    return '%sn%d' % (spdk_host_ctrlr(sp, ss), nsid)


# -- parsers ------------------------------------------------------------------------------------

def parse_dm(name):
    """Decode an in-memory object name "dnv-{c}-{node}-{kind}-{ids}" into a DmName, or None."""
    if not isinstance(name, str):
        return None
    f = name.split('-')
    if len(f) < 4 or f[0] != DM_PREFIX:
        return None
    c, node, kind = parse_hex16(f[1]), parse_hex16(f[2]), f[3]
    if c is None or node is None or kind not in DM_KIND_IDS or len(f) != 4 + DM_KIND_IDS[kind]:
        return None
    ids = tuple(parse_hex16(x) for x in f[4:])
    if any(i is None for i in ids):
        return None
    return DmName(c, node, kind, ids)


_NSID_RE = re.compile(r'^(.*[0-9a-f])n([1-9][0-9]{0,9})$')


def parse_bdev(name):
    """Decode a bdev name of the lab's in-memory objects into a BdevName, or None.

    A leg's namespace bdev "<c9 controller>n<nsid>" decodes with its nsid; every other kind with
    nsid None. Lvol bdevs (named by UUID, aliased "<store>/<lvol>") decode with parse_alias."""
    d = parse_dm(name)
    if d is not None:
        return BdevName(d.cluster, d.node, d.kind, d.ids, None)
    if not isinstance(name, str):
        return None
    m = _NSID_RE.match(name)
    if not m:
        return None
    d = parse_dm(m.group(1))
    if d is None or d.kind != KIND_LEG:
        return None
    return BdevName(d.cluster, d.node, d.kind, d.ids, int(m.group(2)))


def parse_nqn(nqn):
    """Decode a dnv NQN "nqn.2024-01.io.dnv:{kind}:{ids}" into an NqnName, or None (a
    host-facing NQN, a foreign one, or one in the dnv namespace that does not decode)."""
    if not isinstance(nqn, str) or not nqn.startswith(NQN_PREFIX + ':'):
        return None
    f = nqn[len(NQN_PREFIX) + 1:].split(':')
    if len(f) < 2 or len(f[0]) != 1 or f[0] not in '0123456789abcdef':
        return None
    kind = int(f[0], 16)
    if kind not in NQN_KIND_IDS or len(f) != 1 + NQN_KIND_IDS[kind]:
        return None
    ids = tuple(parse_hex16(x) for x in f[1:])
    if any(i is None for i in ids):
        return None
    return NqnName(kind, ids)


def is_dnv_nqn(nqn):
    """In dnv's NQN namespace, whether or not it decodes (common.IsDnvNqn)."""
    return isinstance(nqn, str) and nqn.startswith(NQN_PREFIX + ':')


def parse_store(name):
    """Decode an lvol store name: StoreName('dn', c, (dn,)) for a DN's store,
    StoreName('slice', c, (sp, slice)) for a slice's store, else None."""
    if not isinstance(name, str):
        return None
    f = name.split('-')
    if f[0] != DM_PREFIX or len(f) not in (3, 4):
        return None
    ids = tuple(parse_hex16(x) for x in f[1:])
    if any(i is None for i in ids):
        return None
    return StoreName('dn' if len(f) == 3 else 'slice', ids[0], ids[1:])


def parse_lvol(name):
    """Decode an lvol name: LvolName('d4', (sp, side)), LvolName('c3', (td,)),
    LvolName('cb', (td,)), else None."""
    if not isinstance(name, str):
        return None
    f = name.split('-')
    if f[0] not in LVOL_KIND_IDS or len(f) != 1 + LVOL_KIND_IDS[f[0]]:
        return None
    ids = tuple(parse_hex16(x) for x in f[1:])
    if any(i is None for i in ids):
        return None
    return LvolName(f[0], ids)


def parse_alias(alias):
    """Decode an lvol alias "<store>/<lvol>" whose parts both decode, and fit each other (a
    side in a DN store, a volume or snapshot in a slice store), into an AliasName, else None."""
    if not isinstance(alias, str) or alias.count('/') != 1:
        return None
    s, lv = alias.split('/')
    st, lo = parse_store(s), parse_lvol(lv)
    if st is None or lo is None:
        return None
    if (st.kind == 'dn') != (lo.kind == LVOL_SIDE):
        return None
    return AliasName(st, lo)


def lvol_alias_of(bdev):
    """The "<store>/<lvol>" alias of an lvol bdev as bdev_get_bdevs lists it, or None."""
    for a in bdev.get('aliases') or ():
        if '/' in a:
            return a
    return None

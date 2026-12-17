# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The control-plane record: the lab's stand-in for main's etcd, and the syncups built from it.

The record holds main's objects under main's names:

  cluster {name, creation_epoch, id}
    dn   {id, name, port, addr, disk {path, size, block_size, kind, traddr, fallocate, blk4k},
          formatted, level, revision}        (disk kinds and the option blk4k: dn.py; the
                                             lane's disk is aio-file without it)
    cn   {id, name, port, addr, revision}
    host {name, nqn, host_id}                    the lane's hosts (kernel initiator, host dnv_tgt)
    pool (sp) {id, name, next_id, term, level, revision, sizes and timers, stripe_unit,
               cntlrs: [{id, cn, slot, role}],
               slices: [{id, idx, store_created, md_group, data_groups}],   (md_group None
                        with md_inline: data group 0 holds the store's metadata; sizes.py)
               volumes (td): [{id, name, size, created {slice: bool}, snapshot_of, torn}],
               subsystems: [{id (ss_id), nqn, serial, hosts, namespaces: [{id, idx, td, uuid,
                             nguid, parked}]}]}
      group (= one dnv_mirror) {id, kind meta|data, uuid, data_size, created, force, legs}
        leg {id, state, role, replaces, hold, uuid, side {id, dn, size, provisioned}}

Legs. A leg's role is the worker's intent, which the primary's CN agent turns
into the mirror's RPCs: member (a leg of the mirror), joining (to be added; with replaces, a
leg id of the group, by dnv_mirror_replace_leg in that leg's place), leaving (to be removed;
a joining leg the worker cancels leaves too). hold: the agent leaves the leg alone (no re-add,
no add), a test's or an operator's "keep it out". uuid and state are what the agent reports
from the mirror's status: the mirror makes leg UUIDs (CONTRACTS 5 item 2), and state is the
slot's (healthy, out, filling, failing, removed) or absent (no slot). The agent reports a
joining leg done (role member), and a leg the mirror no longer holds gone (the record drops
it); the CN's sweep then detaches its controller and its DN drops its export and side.
A group's force {term, legs, by, at} is a person's confirmation of one forced start
(confirm_forced_start): valid only for that term, consumed by the start's report. A group's
lineage_ok (confirm_lineage_wipe) is a person's confirmation of the wipe of legs another
lineage wrote, each with the forced-start record seen: valid only for that term, each leg's
entry consumed by the agent's report 'lineage_wiped'.

Ids: DN, CN and pool ids from per-cluster counters starting at 1; every per-pool object
(cntlr, slice, group, leg, side, volume, subsystem, namespace) from the pool's one counter
next_id, in creation order (a leg takes its id, then its side). Positions (slice idx, namespace
idx = NSID) are apart from ids. Every change bumps the revision of the DN, CN or pool it
changes and is saved at once (<case>/etcd.json, atomically).

created and provisioned are the record's: the worker sets them when an agent reports the object
made (an agent persists the fact in its own files and reports it before it builds the next layer
on it). The term is main's primary revision: promote() raises it by one at every handover or
takeover.

Syncups hand a node the whole desired state of one object, with a revision, and name no
removals (what a syncup does not name goes):

  syncup_dn(dn)            SyncupDn: the DN (disk, port, level)
  syncup_sides(dn)         a SyncupSide per side on the DN: sp, side, leg, group, size,
                           provisioned, level, and the pool's fence {term, host}
  syncup_cn(cn)            SyncupCn: the CN (port, address)
  syncup_cntlr(pool, ct)   SyncupCntlr: the whole pool as this cntlr must hold it (role, term,
                           slot, level, host NQN, cntlid range, slices with groups, legs and
                           their DNs' addresses, created flags, volumes, subsystems, namespaces,
                           hosts, timers; over several slices the stripe unit)

Slices (stripe/design/DESIGN.md 11). A pool has 1 to 32 slices, fixed at its creation, and
keeps a stripe unit, main's FitStripe of 1 MiB (sizes.fit_stripe: 1 MiB up to 4 slices). A
volume of a pool of N > 1 slices is a whole number of N x max(unit, cluster) (sizes
.check_volume_size): its lvol in each slice is a whole number of units and clusters; its
dnv_stripe, which the CN agent makes over them, is in no record (it holds nothing on disk and
is made again by every primary), and the syncup hands the unit as stripe_unit. A pool of one
slice has no stripe: its syncup carries no stripe_unit.

Ids in syncups are 16 hex digits; sizes are bytes.
"""

import copy
import dataclasses
import os
import time
from dataclasses import dataclass, field
from typing import Dict, List, Optional

from . import names
from . import sizes as sz
from .node import atomic_write_json, read_json

LEVELS = ('readwrite', 'readonly', 'no_clone', 'no_thinpool', 'no_redund', 'no_migration',
          'no_side', 'disable')
PRIMARY = 'primary'
STANDBY = 'standby'
META = 'meta'
DATA = 'data'

# A leg's role and the states the agent reports
MEMBER = 'member'
JOINING = 'joining'
LEAVING = 'leaving'
ROLES = (MEMBER, JOINING, LEAVING)
LEG_STATES = ('healthy', 'out', 'filling', 'failing', 'removed', 'absent')

# Defaults of a pool's timers (ms) and the gate's hold. The lease and the leg deadline are
# decision row 140's (the mirror module's own fallbacks, for a call that gives none, are 10 s
# and 3 s); the agents pass them at create and start.
LEASE_MS = 4000
DEADLINE_MS = 2000
HOLD_MS = 10000

_h = names.hex16


class RecordError(Exception):
    """A request the record refuses (a limit, an unknown object)."""


# -- objects ------------------------------------------------------------------------------------

@dataclass
class Disk:
    path: Optional[str]
    size: int
    block_size: int = 4096
    kind: str = 'aio-file'              # aio-file, aio-dev (path) or pcie (traddr): dn.py
    traddr: Optional[str] = None        # pcie: the drive's PCI address
    fallocate: Optional[bool] = None    # None: as syncup_dn's argument says
    blk4k: bool = False                 # dnv_blk4k between the disk and the store (dn.py);
                                        # block_size is then the disk's own, 512


@dataclass
class Dn:
    id: int
    name: str
    port: int
    addr: str
    disk: Disk
    formatted: bool = False
    level: str = 'readwrite'
    revision: int = 1


@dataclass
class Cn:
    id: int
    name: str
    port: int
    addr: str
    revision: int = 1


@dataclass
class Host:
    name: str
    nqn: str
    host_id: Optional[str] = None


@dataclass
class Cntlr:
    id: int
    cn: int
    slot: int
    role: str = STANDBY


@dataclass
class Side:
    id: int
    dn: int
    size: int
    provisioned: bool = False


@dataclass
class Leg:
    id: int
    side: Side
    state: str = 'healthy'
    role: str = MEMBER
    replaces: Optional[int] = None      # a joining leg's: the leg it replaces
    hold: bool = False
    uuid: Optional[str] = None          # the mirror's leg UUID, as reported


@dataclass
class Group:
    id: int
    kind: str
    uuid: str
    data_size: int
    created: bool = False
    legs: List[Leg] = field(default_factory=list)
    force: Optional[dict] = None        # {term, legs, by, at}: one forced start confirmed
    # lineage_ok: {term, legs: [{id, forced_term, forced_generation}], by, at}: a person
    # confirmed the wipe of legs another lineage wrote whose superblock carries that forced-start
    # record; for that term only, each leg's entry used once (report 'lineage_wiped')
    lineage_ok: Optional[dict] = None


@dataclass
class Slice:
    id: int
    idx: int
    md_group: Optional[Group]                   # None: metadata inline (Pool.md_inline)
    data_groups: List[Group] = field(default_factory=list)
    store_created: bool = False

    def groups(self):
        """[md, d0, d1, ...], the concat's members in order ([d0, d1, ...] inline)."""
        return ([self.md_group] if self.md_group is not None else []) + list(self.data_groups)


@dataclass
class Volume:
    id: int
    name: str
    size: int
    created: Dict[str, bool] = field(default_factory=dict)     # slice id (hex) -> created
    snapshot_of: Optional[int] = None
    torn: int = 0               # how many times a torn snapshot of it was deleted (retaken)
    # the destination of a clone: {'src_pool', 'src_sp', 'xfer', 'nqn', 'nsid', 'paths':
    # [{'addr', 'port'}], 'has_data': {slice idx (str): [[start cluster, count], ...]},
    # 'detached': bool} (add_clone)
    clone: Optional[dict] = None


@dataclass
class Namespace:
    id: int
    idx: int
    td: int
    uuid: str
    nguid: str
    parked: bool = False        # main's suspended namespace: ANA inaccessible, gate fail_all


@dataclass
class Subsystem:
    id: int
    nqn: str
    serial: str
    hosts: List[str] = field(default_factory=list)
    namespaces: List[Namespace] = field(default_factory=list)
    # a transfer's export (add_transfer): the id of the volume it exports, read-only through
    # a gate in fail-writes mode; its NQN, serial and namespace identity are the transfer's own
    transfer: Optional[int] = None


@dataclass
class Pool:
    id: int
    name: str
    legs: int
    data_size: int
    max_data_groups: int
    ratio: int
    md_size: int
    max_growable_size: int
    region_size: int = sz.REGION_SIZE
    cluster_size: int = sz.CLUSTER_SIZE
    lease_ms: int = LEASE_MS
    deadline_ms: int = DEADLINE_MS
    hold_ms: int = HOLD_MS
    rate_mib_s: int = 0
    stripe_unit: int = sz.STRIPE_DEFAULT_UNIT     # main's FitStripe (no stripe at 1 slice)
    md_inline: bool = False         # no metadata group: d0 holds the metadata (sizes.py)
    next_id: int = 1
    term: int = 0
    level: str = 'readwrite'
    revision: int = 1
    cntlrs: List[Cntlr] = field(default_factory=list)
    slices: List[Slice] = field(default_factory=list)
    volumes: List[Volume] = field(default_factory=list)
    subsystems: List[Subsystem] = field(default_factory=list)


# -- JSON round trip ----------------------------------------------------------------------------

def _side(d):
    return Side(**d)


def _leg(d):
    return Leg(id=d['id'], side=_side(d['side']), state=d.get('state', 'healthy'),
               role=d.get('role', MEMBER), replaces=d.get('replaces'),
               hold=bool(d.get('hold', False)), uuid=d.get('uuid'))


def _group(d):
    return Group(id=d['id'], kind=d['kind'], uuid=d['uuid'], data_size=d['data_size'],
                 created=d.get('created', False), legs=[_leg(x) for x in d.get('legs', [])],
                 force=d.get('force'), lineage_ok=d.get('lineage_ok'))


def _has_data(has_data):
    """{slice idx (str): [[start, count], ...]} of a clone's has-data clusters."""
    return {str(int(k)): [[int(a), int(n)] for a, n in r] for k, r in has_data.items()}


def member_legs(group):
    """The group's legs of role member (the mirror's legs once every change is done)."""
    return [lg for lg in group.legs if lg.role == MEMBER]


def _slice(d):
    return Slice(id=d['id'], idx=d['idx'],
                 md_group=_group(d['md_group']) if d.get('md_group') else None,
                 data_groups=[_group(x) for x in d.get('data_groups', [])],
                 store_created=d.get('store_created', False))


def _subsystem(d):
    return Subsystem(id=d['id'], nqn=d['nqn'], serial=d['serial'], hosts=list(d.get('hosts', [])),
                     namespaces=[Namespace(**x) for x in d.get('namespaces', [])],
                     transfer=d.get('transfer'))


def _pool(d):
    d = dict(d)
    d['cntlrs'] = [Cntlr(**x) for x in d.get('cntlrs', [])]
    d['slices'] = [_slice(x) for x in d.get('slices', [])]
    d['volumes'] = [Volume(**x) for x in d.get('volumes', [])]
    d['subsystems'] = [_subsystem(x) for x in d.get('subsystems', [])]
    return Pool(**d)


# -- the record ---------------------------------------------------------------------------------

class Record:
    """The control-plane record of one World (one case), saved to path after every change."""

    def __init__(self, path, cluster_name=names.CLUSTER_NAME, creation_epoch=None):
        self.path = path
        self.cluster_name = cluster_name
        self.creation_epoch = int(time.time() if creation_epoch is None else creation_epoch)
        self.cluster = names.cluster_id(cluster_name, self.creation_epoch)
        self.next_dn = 1
        self.next_cn = 1
        self.next_sp = 1
        self.revision = 0           # the record's own revision (every save)
        self.dns: List[Dn] = []
        self.cns: List[Cn] = []
        self.hosts: List[Host] = []
        self.pools: List[Pool] = []
        if path:
            self.save()

    # -- persistence ------------------------------------------------------------------------

    def to_dict(self):
        return {'cluster_name': self.cluster_name, 'creation_epoch': self.creation_epoch,
                'cluster': _h(self.cluster), 'next_dn': self.next_dn, 'next_cn': self.next_cn,
                'next_sp': self.next_sp, 'revision': self.revision,
                'dns': [dataclasses.asdict(x) for x in self.dns],
                'cns': [dataclasses.asdict(x) for x in self.cns],
                'hosts': [dataclasses.asdict(x) for x in self.hosts],
                'pools': [dataclasses.asdict(x) for x in self.pools]}

    def save(self):
        self.revision += 1
        if self.path:
            atomic_write_json(self.path, self.to_dict())

    @classmethod
    def load(cls, path):
        d = read_json(path)
        if d is None:
            raise RecordError('no record at %s' % path)
        r = cls.__new__(cls)
        r.path = path
        r.cluster_name = d['cluster_name']
        r.creation_epoch = d['creation_epoch']
        r.cluster = names.cluster_id(r.cluster_name, r.creation_epoch)
        r.next_dn, r.next_cn, r.next_sp = d['next_dn'], d['next_cn'], d['next_sp']
        r.revision = d.get('revision', 0)
        r.dns = [Dn(**dict(x, disk=Disk(**x['disk']))) for x in d.get('dns', [])]
        r.cns = [Cn(**x) for x in d.get('cns', [])]
        r.hosts = [Host(**x) for x in d.get('hosts', [])]
        r.pools = [_pool(x) for x in d.get('pools', [])]
        return r

    # -- lookups ----------------------------------------------------------------------------

    @staticmethod
    def _find(items, key, what):
        for x in items:
            if key in (x.id, getattr(x, 'name', None)):
                return x
        if isinstance(key, (Dn, Cn, Pool)):
            return key
        raise RecordError('no %s %r' % (what, key))

    def dn(self, key):
        """A DN by id, name or object."""
        return key if isinstance(key, Dn) else self._find(self.dns, key, 'dn')

    def cn(self, key):
        return key if isinstance(key, Cn) else self._find(self.cns, key, 'cn')

    def pool(self, key):
        return key if isinstance(key, Pool) else self._find(self.pools, key, 'pool')

    def host(self, name):
        for h in self.hosts:
            if name in (h.name, h.nqn):
                return h
        raise RecordError('no host %r' % (name,))

    def cntlr(self, pool, key):
        """A cntlr of pool: key is a Cntlr, a cntlr id (int), or its CN (a Cn or a CN name
        such as 'cn_a'; never a CN id, which would be ambiguous with a cntlr id)."""
        p = self.pool(pool)
        if isinstance(key, Cntlr) or (isinstance(key, int) and not isinstance(key, bool)):
            for c in p.cntlrs:
                if key is c or key == c.id:
                    return c
        elif isinstance(key, (Cn, str)):
            cn = self.cn(key)
            for c in p.cntlrs:
                if c.cn == cn.id:
                    return c
        raise RecordError('pool %s has no cntlr %r' % (p.name, key))

    def cntlrs_on(self, cn):
        """[(pool, cntlr)] of every cntlr on cn."""
        c = self.cn(cn)
        return [(p, ct) for p in self.pools for ct in p.cntlrs if ct.cn == c.id]

    def primary(self, pool):
        """The pool's primary cntlr, or None."""
        for c in self.pool(pool).cntlrs:
            if c.role == PRIMARY:
                return c
        return None

    def standbys(self, pool):
        return [c for c in self.pool(pool).cntlrs if c.role != PRIMARY]

    def slice(self, pool, key):
        p = self.pool(pool)
        for s in p.slices:
            if key is s or key == s.id:
                return s
        raise RecordError('pool %s has no slice %r' % (p.name, key))

    def groups(self, pool):
        """[(slice, group)] of every group of the pool, metadata group first per slice."""
        return [(s, g) for s in self.pool(pool).slices for g in s.groups()]

    def group(self, pool, gid):
        for s, g in self.groups(pool):
            if g is gid or g.id == gid:
                return g
        raise RecordError('no group %r' % (gid,))

    def slice_of(self, pool, group):
        for s, g in self.groups(pool):
            if g is group or g.id == group:
                return s
        raise RecordError('no group %r' % (group,))

    def legs(self, pool):
        """[(slice, group, leg)] of the pool."""
        return [(s, g, lg) for s, g in self.groups(pool) for lg in g.legs]

    def leg(self, pool, lid):
        for s, g, lg in self.legs(pool):
            if lg is lid or lg.id == lid:
                return lg
        raise RecordError('no leg %r' % (lid,))

    def sides_on(self, dn):
        """[(pool, slice, group, leg)] of every side on dn."""
        d = self.dn(dn)
        return [(p, s, g, lg) for p in self.pools for s, g, lg in self.legs(p)
                if lg.side.dn == d.id]

    def dns_of(self, pool):
        """The DNs holding a leg of the pool, in id order."""
        ids = sorted({lg.side.dn for _, _, lg in self.legs(pool)})
        return [self.dn(i) for i in ids]

    def volume(self, pool, key):
        p = self.pool(pool)
        for v in p.volumes:
            if key in (v, v.id, v.name):
                return v
        raise RecordError('pool %s has no volume %r' % (p.name, key))

    def subsystem(self, pool, key=None):
        """A subsystem by id or NQN (the pool's only host-facing one if key is None: a
        transfer's export is not counted)."""
        p = self.pool(pool)
        if key is None:
            hf = [s for s in p.subsystems if s.transfer is None]
            if len(hf) != 1:
                raise RecordError('pool %s has %d host-facing subsystems' % (p.name, len(hf)))
            return hf[0]
        for s in p.subsystems:
            if key in (s, s.id, s.nqn):
                return s
        raise RecordError('pool %s has no subsystem %r' % (p.name, key))

    def namespaces(self, pool):
        """[(subsystem, namespace)] of the pool."""
        return [(s, n) for s in self.pool(pool).subsystems for n in s.namespaces]

    def namespace(self, pool, key):
        for s, n in self.namespaces(pool):
            if key is n or key == n.id:
                return n
        raise RecordError('no namespace %r' % (key,))

    def namespaces_of_volume(self, pool, td):
        v = self.volume(pool, td)
        return [(s, n) for s, n in self.namespaces(pool) if n.td == v.id]

    def sizes(self, pool):
        """The pool's SliceSizes."""
        p = self.pool(pool)
        return sz.SliceSizes(p.data_size, p.max_data_groups, p.ratio, 1, p.cluster_size,
                             p.region_size, md_inline=p.md_inline)

    def host_nqn(self, pool, cntlr):
        """The host NQN cntlr uses toward the legs of pool."""
        p = self.pool(pool)
        return names.cntlr_host_nqn(self.cluster, p.id, self.cntlr(p, cntlr).id)

    def fence_host(self, pool):
        """The host NQN the DNs admit for pool: its primary cntlr's, or None."""
        pr = self.primary(pool)
        return None if pr is None else self.host_nqn(pool, pr)

    # -- nodes and hosts --------------------------------------------------------------------

    def add_dn(self, name, port, addr, disk_path, disk_size, block_size=4096, kind='aio-file',
               traddr=None, fallocate=None, blk4k=False):
        """A DN; its disk an image file (kind aio-file, the lane's), a block device (aio-dev,
        disk_path) or a userspace NVMe drive (pcie, traddr); blk4k: the disk option (dn.py),
        block_size then the disk's own (512)."""
        d = Dn(self.next_dn, name, port, addr, Disk(disk_path, disk_size, block_size, kind,
                                                     traddr, fallocate, bool(blk4k)))
        self.next_dn += 1
        self.dns.append(d)
        self.save()
        return d

    def add_cn(self, name, port, addr):
        c = Cn(self.next_cn, name, port, addr)
        self.next_cn += 1
        self.cns.append(c)
        self.save()
        return c

    def add_host(self, name, nqn, kernel=False):
        """A host of the lane; a kernel host gets main's NvmeHostId as its --hostid."""
        h = Host(name, nqn, names.nvme_host_id(nqn) if kernel else None)
        self.hosts.append(h)
        self.save()
        return h

    def set_formatted(self, dn, value=True):
        d = self.dn(dn)
        d.formatted = bool(value)
        d.revision += 1
        self.save()

    def set_dn_level(self, dn, level):
        if level not in LEVELS:
            raise RecordError('level %r' % (level,))
        d = self.dn(dn)
        d.level = level
        d.revision += 1
        self.save()

    def touch_dn(self, dn):
        """A new revision of the DN's syncup with nothing changed."""
        self.dn(dn).revision += 1
        self.save()

    def touch_cn(self, cn):
        self.cn(cn).revision += 1
        self.save()

    # -- pools ------------------------------------------------------------------------------

    def _id(self, p):
        i = p.next_id
        p.next_id += 1
        return i

    def _changed(self, p):
        p.revision += 1
        self.save()

    def _place(self, dns, legs):
        dns = [self.dn(d) for d in (dns if dns is not None else self.dns)]
        if len({d.id for d in dns}) < legs:
            raise RecordError('%d legs need %d DNs, have %d' % (legs, legs, len(dns)))
        out, seen = [], set()
        for d in dns:
            if d.id not in seen:
                out.append(d)
                seen.add(d.id)
            if len(out) == legs:
                break
        return out

    def _new_group(self, p, kind, data_size, dns):
        gid = self._id(p)
        g = Group(gid, kind, names.group_uuid(self.cluster, p.id, gid), data_size)
        for d in dns:
            lid = self._id(p)
            sid = self._id(p)
            g.legs.append(Leg(lid, Side(sid, d.id, sz.side_size(data_size, p.region_size))))
        return g

    def create_pool(self, name, cns, dns=None, legs=3, data_size=256 * sz.MiB,
                    max_data_groups=4, ratio=sz.MD_RATIO, slices=1, lease_ms=LEASE_MS,
                    deadline_ms=DEADLINE_MS, hold_ms=HOLD_MS, rate_mib_s=0, primary=True,
                    cluster_size=sz.CLUSTER_SIZE, md_inline=False, slot_base=0):
        """Allocate a pool: one cntlr per CN in cns (slots 0, 1, ...), then per slice its
        metadata group and data group 0, each with `legs` legs on the first `legs` DNs of dns
        (default: every DN in id order). primary: promote the first cntlr (term 1). slices: 1
        to 32; the stripe unit is sizes.fit_stripe(slices). cluster_size: the slice
        stores' cluster (1 MiB; the perf kit also measures 4 MiB): the sizes and the alignment
        follow it (sizes.SliceSizes). md_inline (the perf kit's): no metadata group; data group
        0 of D + md_size holds the store's metadata region. slot_base: the first cntlid
        slot, so that two pools that share an NQN (a live migration's) have disjoint cntlid
        ranges (P-43, P-77)."""
        if not names.valid_user_name(name):
            raise RecordError('bad pool name %r' % (name,))
        try:
            unit = sz.fit_stripe(slices)
        except ValueError as e:
            raise RecordError(str(e))
        if any(p.name == name for p in self.pools):
            raise RecordError('pool %r exists' % (name,))
        cns = [self.cn(c) for c in cns]
        if not 1 <= len(cns) <= names.MAX_CNTLRS or len({c.id for c in cns}) != len(cns):
            raise RecordError('a pool has 1 to %d cntlrs on distinct CNs' % names.MAX_CNTLRS)
        if not 1 <= legs <= 3:
            raise RecordError('1 to 3 legs per group')
        if not 0 <= slot_base <= names.CNTLID_SLOTS - len(cns):
            raise RecordError('cntlid slots %d.. for %d cntlrs: outside 0..%d'
                              % (slot_base, len(cns), names.CNTLID_SLOTS - 1))
        s = sz.SliceSizes(data_size, max_data_groups, ratio, cluster_size=cluster_size,
                          md_inline=md_inline)
        placed = self._place(dns, legs)
        p = Pool(id=self.next_sp, name=name, legs=legs, data_size=data_size,
                 max_data_groups=max_data_groups, ratio=ratio, md_size=s.md_size,
                 max_growable_size=s.max_growable_size, region_size=s.region_size,
                 cluster_size=s.cluster_size, lease_ms=lease_ms, deadline_ms=deadline_ms,
                 hold_ms=hold_ms, rate_mib_s=rate_mib_s, stripe_unit=unit,
                 md_inline=bool(md_inline))
        self.next_sp += 1
        for slot, c in enumerate(cns, start=slot_base):
            p.cntlrs.append(Cntlr(self._id(p), c.id, slot))
        for idx in range(slices):
            sid = self._id(p)
            md = None if md_inline else self._new_group(p, META, s.md_size, placed)
            sl = Slice(sid, idx, md)
            sl.data_groups.append(self._new_group(p, DATA, s.d0_size, placed))
            p.slices.append(sl)
        self.pools.append(p)
        self.save()
        if primary:
            self.promote(p, p.cntlrs[0])
        return p

    def delete_pool(self, pool):
        p = self.pool(pool)
        self.pools.remove(p)
        self.save()

    def add_cntlr(self, pool, cn):
        """A new standby cntlr of pool on CN cn: its id from the pool's counter, the lowest
        free cntlid slot (flows_m5.standby, part b)."""
        p = self.pool(pool)
        c = self.cn(cn)
        if any(x.cn == c.id for x in p.cntlrs):
            raise RecordError('pool %s has a cntlr on %s' % (p.name, c.name))
        if len(p.cntlrs) >= names.MAX_CNTLRS:
            raise RecordError('pool %s has %d cntlrs' % (p.name, len(p.cntlrs)))
        free = sorted(set(range(names.CNTLID_SLOTS)) - {x.slot for x in p.cntlrs})
        if not free:
            raise RecordError('pool %s has no free cntlid slot' % p.name)
        ct = Cntlr(self._id(p), c.id, free[0])
        p.cntlrs.append(ct)
        self._changed(p)
        return ct

    def remove_cntlr(self, pool, cntlr):
        """Drop a standby cntlr of pool (a primary is not removed: promote another first)."""
        p = self.pool(pool)
        ct = self.cntlr(p, cntlr)
        if ct.role == PRIMARY:
            raise RecordError('cntlr %s of pool %s is the primary' % (_h(ct.id), p.name))
        p.cntlrs.remove(ct)
        self._changed(p)
        return ct

    def promote(self, pool, cntlr):
        """Make cntlr (a Cntlr, a cntlr id, or a CN name or Cn: see cntlr()) the pool's primary
        under a new term (term + 1); every other cntlr becomes a standby. Returns the new
        term."""
        p = self.pool(pool)
        c = self.cntlr(p, cntlr)
        for x in p.cntlrs:
            x.role = PRIMARY if x is c else STANDBY
        p.term += 1
        self._changed(p)
        return p.term

    def demote_all(self, pool):
        """No primary (every cntlr a standby); the term is unchanged."""
        p = self.pool(pool)
        for x in p.cntlrs:
            x.role = STANDBY
        self._changed(p)

    def set_level(self, pool, level):
        if level not in LEVELS:
            raise RecordError('level %r' % (level,))
        p = self.pool(pool)
        p.level = level
        self._changed(p)

    def set_rate(self, pool, rate_mib_s):
        p = self.pool(pool)
        p.rate_mib_s = int(rate_mib_s)
        self._changed(p)

    def touch(self, pool):
        """A new revision of the pool's syncups with nothing changed."""
        self._changed(self.pool(pool))

    def add_data_group(self, pool, slc, dns=None):
        """Growth: a new data group at the end of the slice, its legs on the first `legs` DNs
        of dns (default: the DNs of the slice's last data group). Refused past
        max_data_groups (the lab's limit, before any RPC)."""
        p = self.pool(pool)
        s = self.slice(p, slc)
        if len(s.data_groups) >= p.max_data_groups:
            raise RecordError('slice %s has %d data groups, the most the pool allows'
                              % (_h(s.id), len(s.data_groups)))
        if dns is None:
            dns = [lg.side.dn for lg in s.data_groups[-1].legs]
        g = self._new_group(p, DATA, p.data_size, self._place(dns, p.legs))
        s.data_groups.append(g)
        self._changed(p)
        return g

    def add_leg(self, pool, group, dn, replaces=None, hold=False):
        """A new leg (and side) of a group on dn, role joining (a repair or a move): the
        agent adds it to the mirror (dnv_mirror_add_leg), or with replaces (a leg of the group)
        puts it in that leg's place (dnv_mirror_replace_leg). hold: the agent attaches it but
        leaves it out of the mirror until hold_leg(..., False)."""
        p = self.pool(pool)
        g = self.group(p, group)
        rid = None
        if replaces is not None:
            old = self._group_leg(g, replaces)
            if old.role == JOINING:
                raise RecordError('leg %s is joining: it cannot be replaced' % _h(old.id))
            rid = old.id
        lid = self._id(p)
        sid = self._id(p)
        lg = Leg(lid, Side(sid, self.dn(dn).id, sz.side_size(g.data_size, p.region_size)),
                 state='absent', role=JOINING, replaces=rid, hold=bool(hold))
        g.legs.append(lg)
        self._changed(p)
        return lg

    @staticmethod
    def _group_leg(g, leg):
        for lg in g.legs:
            if leg is lg or leg == lg.id or getattr(leg, 'id', None) == lg.id:
                return lg
        raise RecordError('group %s has no leg %r' % (_h(g.id), getattr(leg, 'id', leg)))

    def group_of_leg(self, pool, leg):
        """The group holding leg (a Leg or a leg id)."""
        lid = getattr(leg, 'id', leg)
        for _s, g, lg in self.legs(pool):
            if lg.id == lid:
                return g
        raise RecordError('no leg %r' % (lid,))

    def leave_leg(self, pool, leg):
        """The leg leaves its mirror: the agent removes it (a member), or cancels it (a joining
        leg: a fill stopped by dnv_mirror_fail_leg, then removed); the record drops it at the
        agent's leg_gone report."""
        p = self.pool(pool)
        lg = self.leg(p, getattr(leg, 'id', leg))
        lg.role = LEAVING
        lg.replaces = None
        self._changed(p)
        return lg

    def hold_leg(self, pool, leg, hold=True):
        """Hold a leg (the agent neither re-adds nor adds it) or release it."""
        p = self.pool(pool)
        lg = self.leg(p, getattr(leg, 'id', leg))
        lg.hold = bool(hold)
        self._changed(p)
        return lg

    def confirm_forced_start(self, pool, group, legs):
        """A person's confirmation of a forced start of group from legs:
        force = {term: the next term, legs, by, at}, then the pool's primary cntlr promoted (a
        fresh term, CONTRACTS 5 item 4). Refused (nothing changed) for a leg that is not the
        group's or is joining (it never was a member), or a pool with no primary. The worker's
        own checks (no mirror running, no acknowledged write lost) come first
        (flows_m6.confirm_forced_start). Returns the new term."""
        p = self.pool(pool)
        g = self.group(p, getattr(group, 'id', group))
        pr = self.primary(p)
        if pr is None:
            raise RecordError('pool %s has no primary: no forced start' % p.name)
        ids = []
        for x in legs:
            lg = self._group_leg(g, x)
            if lg.role == JOINING:
                raise RecordError('leg %s is joining (never a member): not given to a forced '
                                  'start' % _h(lg.id))
            ids.append(lg.id)
        if not ids:
            raise RecordError('a forced start needs at least one leg')
        g.force = {'term': p.term + 1, 'legs': ids, 'by': 'lab', 'at': round(time.time(), 3)}
        return self.promote(p, pr)

    def confirm_lineage_wipe(self, pool, group, legs):
        """A person's confirmation that legs of group, which another lineage wrote
        and whose superblock carries a forced-start record, may be wiped and added again. Each
        item of legs is (leg, forced_term, forced_generation): the record the person saw in the
        agent's pending row (its event lineage_held); the agent wipes the leg only while its
        superblock holds that record. Valid for the pool's current term only, as a forced
        start's confirmation is handed to its term; each leg's entry is used once (the agent's
        report 'lineage_wiped' drops it). A second confirmation in the same term adds its legs
        (a leg named again: the newer record); one of an older term is dropped."""
        p = self.pool(pool)
        g = self.group(p, getattr(group, 'id', group))
        new = {}
        for x in legs:
            try:
                leg, ft, fg = x
            except (TypeError, ValueError):
                raise RecordError('a lineage confirmation names (leg, forced term, forced '
                                  'generation), the record the person saw: %r' % (x,))
            lid = self._group_leg(g, leg).id
            if int(ft) <= 0:
                raise RecordError('leg %s: forced term %r is no forced-start record'
                                  % (_h(lid), ft))
            new[lid] = {'id': lid, 'forced_term': int(ft), 'forced_generation': int(fg)}
        if not new:
            raise RecordError('a confirmation names at least one leg')
        old = g.lineage_ok if (g.lineage_ok is not None
                               and int(g.lineage_ok.get('term', -1)) == p.term) else None
        keep = [e for e in (old or {}).get('legs') or () if isinstance(e, dict)
                and e.get('id') not in new]
        g.lineage_ok = {'term': p.term, 'legs': keep + list(new.values()), 'by': 'lab',
                        'at': round(time.time(), 3)}
        self._changed(p)

    def _report_lineage_wiped(self, pool, group, leg):
        """The agent used a lineage confirmation: leg removed and added with wipe. Its entry is
        dropped (the confirmation allows one wipe)."""
        p = self.pool(pool)
        g = self.group(p, group)
        lo = g.lineage_ok
        if lo is None:
            return g
        legs = [e for e in lo.get('legs') or () if not (isinstance(e, dict)
                                                        and e.get('id') == leg)]
        if len(legs) != len(lo.get('legs') or ()):
            g.lineage_ok = dict(lo, legs=legs) if legs else None
            self._changed(p)
        return g

    def remove_leg(self, pool, group, leg):
        p = self.pool(pool)
        g = self.group(p, group)
        lg = self.leg(p, leg)
        g.legs.remove(lg)
        self._changed(p)
        return lg

    def set_leg_state(self, pool, leg, state):
        p = self.pool(pool)
        self.leg(p, leg).state = state
        self._changed(p)

    # -- reports (an agent made the object) -------------------------------------------------

    def set_provisioned(self, pool, side_or_leg, value=True):
        p = self.pool(pool)
        for _, _, lg in self.legs(p):
            if side_or_leg in (lg, lg.side, lg.id, lg.side.id):
                lg.side.provisioned = bool(value)
                self._changed(p)
                return lg.side
        raise RecordError('no side %r' % (side_or_leg,))

    def provision_all(self, pool):
        p = self.pool(pool)
        for _, _, lg in self.legs(p):
            lg.side.provisioned = True
        self._changed(p)

    def set_group_created(self, pool, group, value=True):
        p = self.pool(pool)
        self.group(p, group).created = bool(value)
        self._changed(p)

    def set_store_created(self, pool, slc, value=True):
        p = self.pool(pool)
        self.slice(p, slc).store_created = bool(value)
        self._changed(p)

    def set_volume_created(self, pool, td, slc, value=True):
        p = self.pool(pool)
        v = self.volume(p, td)
        v.created[_h(self.slice(p, slc).id)] = bool(value)
        self._changed(p)

    def report(self, pool, kind, obj_id, slc=None, **kw):
        """An agent's report: kind 'group' (a mirror made), 'store' (slice obj_id's store
        made), 'volume' (volume obj_id made in slice slc), 'side' (a side ready); the leg
        reports: 'leg' (leg obj_id's uuid, state, and role member once its add or replace is
        done: keywords), 'leg_gone' (the mirror no longer holds leg obj_id: the record drops
        it), 'forced' (group obj_id's forced start was tried: its confirmation is consumed;
        keyword term), 'lineage_wiped' (a leg of group obj_id wiped on a person's lineage
        confirmation: its entry is consumed; keyword leg); the snapshot reports: 'snapshot'
        (snapshot volume obj_id made in every slice, at one instant: one change, never a partial
        set) and 'torn' (a torn snapshot of volume obj_id deleted; it is taken again); and
        'clone_detached' (every slice's lvol of clone volume obj_id detached from its source)."""
        if kind == 'snapshot':
            return self.set_snapshot_created(pool, obj_id)
        if kind == 'torn':
            return self.add_torn(pool, obj_id)
        if kind == 'group':
            return self.set_group_created(pool, obj_id)
        if kind == 'store':
            return self.set_store_created(pool, obj_id)
        if kind == 'volume':
            return self.set_volume_created(pool, obj_id, slc)
        if kind == 'side':
            return self.set_provisioned(pool, obj_id)
        if kind == 'leg':
            return self._report_leg(pool, obj_id, **kw)
        if kind == 'leg_gone':
            return self._report_leg_gone(pool, obj_id)
        if kind == 'forced':
            return self._report_forced(pool, obj_id, kw.get('term'))
        if kind == 'lineage_wiped':
            return self._report_lineage_wiped(pool, obj_id, kw.get('leg'))
        if kind == 'clone_detached':
            return self.set_clone_detached(pool, obj_id)
        raise RecordError('report of kind %r' % (kind,))

    def _report_leg(self, pool, leg, uuid=None, state=None, role=None):
        p = self.pool(pool)
        lg = self.leg(p, leg)
        changed = False
        if uuid is not None and uuid != lg.uuid:
            lg.uuid = uuid
            changed = True
        if state is not None and state != lg.state:
            if state not in LEG_STATES:
                raise RecordError('leg state %r' % (state,))
            lg.state = state
            changed = True
        if role is not None and role != lg.role:
            if role != MEMBER:
                raise RecordError('leg %s: role %s reported as %s' % (_h(lg.id), lg.role, role))
            if lg.role == JOINING:
                lg.role = MEMBER
                lg.replaces = None
                changed = True
            # a leaving leg stays leaving: the worker cancelled it after the agent's syncup
        if changed:
            self._changed(p)
        return lg

    def _report_leg_gone(self, pool, leg):
        p = self.pool(pool)
        for _s, g, lg in self.legs(p):
            if lg.id == leg:
                g.legs.remove(lg)
                for x in g.legs:
                    if x.replaces == lg.id:
                        x.replaces = None
                self._changed(p)
                return lg
        return None             # gone already (a report repeated after an agent restart)

    def _report_forced(self, pool, group, term=None):
        p = self.pool(pool)
        g = self.group(p, group)
        if g.force is not None and (term is None or int(g.force['term']) == int(term)):
            g.force = None
            self._changed(p)
        return g

    def set_snapshot_created(self, pool, td):
        """A snapshot volume made in every slice: every created flag set in one change."""
        p = self.pool(pool)
        v = self.volume(p, td)
        if v.snapshot_of is None:
            raise RecordError('volume %s is not a snapshot volume' % v.name)
        v.created = {_h(s.id): True for s in p.slices}
        self._changed(p)
        return v

    def add_torn(self, pool, td):
        """A torn snapshot of volume td was found and deleted (the agent takes it again)."""
        p = self.pool(pool)
        v = self.volume(p, td)
        v.torn += 1
        self._changed(p)
        return v.torn

    # -- volumes, subsystems, namespaces ----------------------------------------------------

    @staticmethod
    def volume_created(v):
        """True if volume v is created in every slice."""
        return bool(v.created) and all(v.created.values())

    def is_clone_destination(self, pool, td):
        """True while volume td is the destination of a clone that is not detached from its
        source yet (main's hydrating volume; P-71)."""
        v = self.volume(pool, td)
        return v.clone is not None and not v.clone.get('detached')

    # -- transfers and clones ---------------------------------------------------------------

    def transfers(self, pool):
        """The pool's transfer exports (subsystems with transfer set)."""
        return [s for s in self.pool(pool).subsystems if s.transfer is not None]

    def add_transfer(self, pool, td, hosts=()):
        """A transfer of volume td (R24): its own subsystem (main's XferNqn, kind 4,
        serial = its id), one namespace (nsid 1) with the transfer's identity (main's
        XferNsIdentity), the destination's host NQNs as its hosts. The volume must be created
        in every slice and must not hydrate still (a clone destination not detached). The
        export is read-only (a gate in fail-writes mode); quiescing the origin (a
        park, or a snapshot volume as the source) is the worker's (R24 step 1)."""
        p = self.pool(pool)
        v = self.volume(p, td)
        if not self.volume_created(v):
            raise RecordError('volume %s is not created in every slice: no transfer of it'
                              % v.name)
        if self.is_clone_destination(p, v.id):
            raise RecordError('volume %s still hydrates (a clone not detached): no transfer of it'
                              % v.name)
        if len(p.subsystems) >= names.MAX_SUBSYSTEMS:
            raise RecordError('pool %s has %d subsystems' % (p.name, len(p.subsystems)))
        hosts = list(hosts)
        if len(hosts) > names.MAX_HOSTS:
            raise RecordError('at most %d hosts per subsystem' % names.MAX_HOSTS)
        xid = self._id(p)
        u, g = names.xfer_ns_identity(self.cluster, p.id, xid)
        ss = Subsystem(xid, names.xfer_nqn(self.cluster, p.id, xid), names.serial(xid), hosts,
                       [Namespace(self._id(p), 1, v.id, u, g)], transfer=v.id)
        p.subsystems.append(ss)
        self._changed(p)
        return ss

    def clones_of_transfer(self, pool, xfer):
        """[(pool, volume)] of the clones not detached whose source is transfer xfer of pool."""
        p = self.pool(pool)
        s = self.subsystem(p, getattr(xfer, 'id', xfer))
        return [(q, v) for q in self.pools for v in q.volumes
                if v.clone is not None and not v.clone.get('detached')
                and v.clone.get('src_sp') == _h(p.id) and v.clone.get('xfer') == _h(s.id)]

    def remove_transfer(self, pool, xfer):
        """The transfer's export goes, refused while a clone of it is not detached (its source
        would go under it; R24's removal step)."""
        p = self.pool(pool)
        s = self.subsystem(p, xfer)
        if s.transfer is None:
            raise RecordError('subsystem %s is not a transfer' % s.nqn)
        busy = self.clones_of_transfer(p, s)
        if busy:
            raise RecordError('transfer %s is the source of clones not detached: %s'
                              % (s.nqn, ', '.join('%s/%s' % (q.name, v.name) for q, v in busy)))
        p.subsystems.remove(s)
        self._changed(p)
        return s

    def add_clone(self, pool, name, src_pool, xfer, has_data):
        """A volume of pool that is the destination of a clone of src_pool's transfer xfer
        (R23): its size the source volume's; its source the transfer's NQN, nsid 1, a path to
        each cntlr of src_pool; has_data {slice idx: [[start cluster, count], ...]} of this
        pool's slices (the source's clusters that hold data, mapped through both stripes:
        flows_m10.has_data). It is a thin volume whose lvols the agent makes as esnap clones of
        the source (or of member views over several slices), served at once, hydrated over
        has_data and then detached (the agent reports it: set_clone_detached). has_data None:
        not known yet (a live migration's source is parked only after the destination serves,
        P-41): the agent makes and serves the clone and hydrates nothing until
        set_clone_has_data."""
        p = self.pool(pool)
        q = self.pool(src_pool)
        if p is q:
            raise RecordError('a clone within one pool: use a snapshot')
        xs = self.subsystem(q, xfer)
        if xs.transfer is None:
            raise RecordError('subsystem %s of pool %s is not a transfer' % (xs.nqn, q.name))
        src = self.volume(q, xs.transfer)
        bad = [k for k in (has_data or {}) if not 0 <= int(k) < len(p.slices)]
        if bad:
            raise RecordError('has_data names slices %s of a %d-slice pool' % (bad, len(p.slices)))
        v = self.add_volume(p, name, src.size)
        paths = [{'addr': self.cn(ct.cn).addr, 'port': self.cn(ct.cn).port} for ct in q.cntlrs]
        v.clone = {'src_pool': q.name, 'src_sp': _h(q.id), 'xfer': _h(xs.id), 'nqn': xs.nqn,
                   'nsid': 1, 'paths': paths, 'size': src.size,
                   'has_data': None if has_data is None else _has_data(has_data),
                   'detached': False}
        self._changed(p)
        return v

    def set_clone_has_data(self, pool, td, has_data):
        """The has-data clusters of a clone recorded without them (add_clone's has_data None)."""
        p = self.pool(pool)
        v = self.volume(p, td)
        if v.clone is None:
            raise RecordError('volume %s is not a clone' % v.name)
        bad = [k for k in has_data if not 0 <= int(k) < len(p.slices)]
        if bad:
            raise RecordError('has_data names slices %s of a %d-slice pool' % (bad, len(p.slices)))
        v.clone['has_data'] = _has_data(has_data)
        self._changed(p)

    def set_clone_detached(self, pool, td, value=True):
        """The agent reported every slice's lvol detached from the source (R23 step 7)."""
        p = self.pool(pool)
        v = self.volume(p, td)
        if v.clone is None:
            raise RecordError('volume %s is not a clone' % v.name)
        v.clone['detached'] = bool(value)
        self._changed(p)

    def add_volume(self, pool, name, size, snapshot_of=None):
        """A thin volume, or (snapshot_of: an origin volume) a snapshot volume of it: the
        origin must be created in every slice (main's rule); the size is the origin's (size 0
        or None: the origin's; another size is refused: a larger snapshot would be a resize,
        out of scope). A snapshot of a snapshot volume is allowed once that one is created. A
        snapshot of a clone's destination that still hydrates is recorded and waits: the agent
        takes it after the detach (snapshots.take_blockers)."""
        p = self.pool(pool)
        if not names.valid_user_name(name):
            raise RecordError('bad volume name %r' % (name,))
        if any(v.name == name for v in p.volumes):
            raise RecordError('volume %r exists' % (name,))
        if snapshot_of is not None:
            o = self.volume(p, snapshot_of)
            if not self.volume_created(o):
                raise RecordError('volume %s is not created in every slice: no snapshot of it'
                                  % o.name)
            if not size:
                size = o.size
            if size != o.size:
                raise RecordError('a snapshot of %s has its size %d, not %d' % (o.name, o.size,
                                                                               size))
        sz.volume_size_mib(size)
        if len(p.slices) > 1:
            # a whole number of N x max(unit, cluster) (stripe/design/DESIGN.md 11)
            try:
                sz.check_volume_size(size, len(p.slices), p.stripe_unit, p.cluster_size)
            except ValueError as e:
                raise RecordError(str(e))
        v = Volume(self._id(p), name, size, {_h(s.id): False for s in p.slices},
                   None if snapshot_of is None else self.volume(p, snapshot_of).id)
        p.volumes.append(v)
        self._changed(p)
        return v

    def remove_volume(self, pool, td):
        """Refused while the volume is a namespace, or (main's msgSnapshotNotCreated)
        while a snapshot volume of it is not created: the agent's take needs the origin's lvol.
        A snapshot volume goes at any time, created or not (that ends the agent's tries)."""
        p = self.pool(pool)
        v = self.volume(p, td)
        if self.namespaces_of_volume(p, v):
            raise RecordError('volume %s is a namespace' % v.name)
        waiting = [x.name for x in p.volumes
                   if x.snapshot_of == v.id and not self.volume_created(x)]
        if waiting:
            raise RecordError('volume %s has snapshots not created yet: %s'
                              % (v.name, ', '.join(waiting)))
        p.volumes.remove(v)
        self._changed(p)
        return v

    def add_subsystem(self, pool, nqn=None, hosts=(), same_as=None):
        """A host-facing subsystem (serial = its ss_id); nqn defaults to the pool's lab NQN.
        same_as (a live migration's destination, R25): (pool, subsystem) whose NQN and
        serial this one takes, the one host device seeing both pools' controllers (their
        cntlid slots must be disjoint: create_pool's slot_base)."""
        p = self.pool(pool)
        if same_as is not None:
            q = self.pool(same_as[0])
            src = self.subsystem(q, same_as[1])
            if q is p or src.transfer is not None:
                raise RecordError('same_as names a subsystem of another pool, not a transfer')
            mine = {c.slot for c in p.cntlrs}
            theirs = {c.slot for c in q.cntlrs}
            if mine & theirs:
                raise RecordError('pools %s and %s share cntlid slots %s' % (
                    p.name, q.name, sorted(mine & theirs)))
            ssid = self._id(p)
            ss = Subsystem(ssid, src.nqn, src.serial, list(hosts or src.hosts))
            p.subsystems.append(ss)
            self._changed(p)
            return ss
        if len(p.subsystems) >= names.MAX_SUBSYSTEMS:
            raise RecordError('pool %s has %d subsystems' % (p.name, len(p.subsystems)))
        if nqn is None:
            nqn = names.user_nqn(p.name, None if not p.subsystems else str(len(p.subsystems)))
        if names.is_dnv_nqn(nqn):
            raise RecordError('a host-facing NQN must not be in the dnv namespace: %s' % nqn)
        for q in self.pools:
            for s in q.subsystems:
                if s.nqn == nqn:
                    raise RecordError('NQN %s is pool %s\'s' % (nqn, q.name))
        hosts = list(hosts)
        if len(hosts) > names.MAX_HOSTS:
            raise RecordError('at most %d hosts per subsystem' % names.MAX_HOSTS)
        ssid = self._id(p)
        ss = Subsystem(ssid, nqn, names.serial(ssid), hosts)
        p.subsystems.append(ss)
        self._changed(p)
        return ss

    def renew_subsystem(self, pool, ss):
        """The same NQN under a new ss_id and serial (P-50); namespaces and hosts kept."""
        p = self.pool(pool)
        s = self.subsystem(p, ss)
        s.id = self._id(p)
        s.serial = names.serial(s.id)
        self._changed(p)
        return s

    def remove_subsystem(self, pool, ss):
        p = self.pool(pool)
        s = self.subsystem(p, ss)
        if s.namespaces:
            raise RecordError('subsystem %s has namespaces' % s.nqn)
        p.subsystems.remove(s)
        self._changed(p)
        return s

    def set_hosts(self, pool, ss, hosts):
        p = self.pool(pool)
        hosts = list(hosts)
        if len(hosts) > names.MAX_HOSTS:
            raise RecordError('at most %d hosts per subsystem' % names.MAX_HOSTS)
        self.subsystem(p, ss).hosts = hosts
        self._changed(p)

    def add_namespace(self, pool, ss, td, idx=None, identity=None, parked=False):
        """A namespace of volume td in subsystem ss: idx (the NSID) the lowest free of 1..4
        unless given; a random UUID and NGUID, as main makes them, unless identity (uuid,
        nguid) is given (a live migration's destination takes the source namespace's);
        parked: created parked (the destination until the source is parked)."""
        p = self.pool(pool)
        s = self.subsystem(p, ss)
        v = self.volume(p, td)
        used = {n.idx for n in s.namespaces}
        if idx is None:
            free = [i for i in range(1, names.MAX_NAMESPACES + 1) if i not in used]
            if not free:
                raise RecordError('subsystem %s has %d namespaces' % (s.nqn, len(used)))
            idx = free[0]
        elif idx in used or not 1 <= idx <= names.MAX_NAMESPACES:
            raise RecordError('namespace index %r not free' % (idx,))
        u, g = identity if identity is not None else names.random_ns_identity()
        n = Namespace(self._id(p), idx, v.id, u, g, bool(parked))
        s.namespaces.append(n)
        self._changed(p)
        return n

    def set_parked(self, pool, ns, value=True):
        """Park a namespace (value False: unpark): its ANA group inaccessible on the primary and
        its gate fail_all; the host keeps the device and its IO waits (main's suspended)."""
        p = self.pool(pool)
        n = self.namespace(p, getattr(ns, 'id', ns))
        if not value and n.parked:
            # P-41: a transferred origin stays quiet while its transfer exists (a clone's
            # has-data set was read from it)
            xs = [s for s in p.subsystems if s.transfer == n.td]
            if xs:
                raise RecordError('namespace %d exports volume %s, which transfers %s export: '
                                  'unpark it after they go' % (n.idx, self.volume(p, n.td).name,
                                                               ', '.join(s.nqn for s in xs)))
        n.parked = bool(value)
        self._changed(p)

    def remove_namespace(self, pool, ns):
        p = self.pool(pool)
        for s, n in self.namespaces(p):
            if n is ns or n.id == ns:
                s.namespaces.remove(n)
                self._changed(p)
                return n
        raise RecordError('no namespace %r' % (ns,))

    # -- syncups ----------------------------------------------------------------------------

    def syncup_dn(self, dn, fallocate=True):
        d = self.dn(dn)
        disk = {'path': d.disk.path, 'size': d.disk.size, 'block_size': d.disk.block_size,
                'fallocate': bool(fallocate if d.disk.fallocate is None else d.disk.fallocate)}
        if d.disk.kind != 'aio-file':
            disk['kind'] = d.disk.kind
        if d.disk.traddr:
            disk['traddr'] = d.disk.traddr
        if d.disk.blk4k:
            disk['blk4k'] = True
        return {'kind': 'dn', 'revision': d.revision, 'cluster': _h(self.cluster),
                'dn': _h(d.id), 'name': d.name, 'addr': d.addr, 'port': d.port,
                'disk': disk, 'formatted': d.formatted, 'level': d.level}

    def syncup_side(self, pool, leg):
        p = self.pool(pool)
        lg = self.leg(p, leg)
        g = next(g for _, g, x in self.legs(p) if x is lg)
        host = self.fence_host(p)
        return {'kind': 'side', 'revision': p.revision, 'cluster': _h(self.cluster),
                'dn': _h(lg.side.dn), 'sp': _h(p.id), 'side': _h(lg.side.id), 'leg': _h(lg.id),
                'grp': _h(g.id), 'group_kind': g.kind, 'size': lg.side.size,
                'size_mib': lg.side.size // sz.MiB, 'data_size': g.data_size,
                'provisioned': lg.side.provisioned, 'level': p.level,
                'fence': {'term': p.term, 'host': host}}

    def syncup_sides(self, dn):
        """Every SyncupSide of dn (the sides it must hold; the others go)."""
        return [self.syncup_side(p, lg) for p, _, _, lg in self.sides_on(dn)]

    def syncup_cn(self, cn):
        c = self.cn(cn)
        return {'kind': 'cn', 'revision': c.revision, 'cluster': _h(self.cluster),
                'cn': _h(c.id), 'name': c.name, 'addr': c.addr, 'port': c.port}

    def syncup_cntlr(self, pool, cntlr):
        """The whole pool as cntlr must hold it."""
        p = self.pool(pool)
        ct = self.cntlr(p, cntlr)
        cn = self.cn(ct.cn)
        lo, hi = names.cntlid_range(ct.slot)

        def leg_d(lg):
            d = self.dn(lg.side.dn)
            return {'id': _h(lg.id), 'side': _h(lg.side.id), 'dn': _h(d.id), 'addr': d.addr,
                    'port': d.port, 'state': lg.state, 'provisioned': lg.side.provisioned,
                    'role': lg.role, 'replaces': None if lg.replaces is None else _h(lg.replaces),
                    'hold': lg.hold, 'uuid': lg.uuid}

        def group_d(g):
            out = {'id': _h(g.id), 'kind': g.kind, 'uuid': g.uuid, 'data_size': g.data_size,
                   'created': g.created, 'legs': [leg_d(lg) for lg in g.legs]}
            f = g.force
            if f is not None and int(f.get('term', -1)) == p.term:
                # a confirmation is handed only to the term it was given for
                out['force'] = {'term': int(f['term']), 'legs': [_h(x) for x in f['legs']],
                                'by': f.get('by'), 'at': f.get('at')}
            lo = g.lineage_ok
            if lo is not None and int(lo.get('term', -1)) == p.term:
                # handed only to the term it was given for, as a forced start's; each leg
                # with the forced-start record the person saw
                out['lineage_ok'] = {'term': int(lo['term']),
                                     'legs': [{'id': _h(x['id']),
                                               'forced_term': int(x['forced_term']),
                                               'forced_generation': int(x['forced_generation'])}
                                              for x in lo.get('legs') or ()
                                              if isinstance(x, dict)],
                                     'by': lo.get('by'), 'at': lo.get('at')}
            return out

        slices = [{'id': _h(s.id), 'idx': s.idx, 'store_created': s.store_created,
                   'md_size': p.md_size, 'max_growable_size': p.max_growable_size,
                   'groups': [group_d(g) for g in s.groups()]} for s in p.slices]
        if p.md_inline:
            for x in slices:
                x['md_inline'] = True       # groups[0] is d0, its head the metadata region
        vols = [{'id': _h(v.id), 'name': v.name, 'size': v.size, 'created': dict(v.created),
                 'snapshot_of': None if v.snapshot_of is None else _h(v.snapshot_of)}
                for v in p.volumes]
        for d, v in zip(vols, p.volumes):
            if v.clone is not None:
                d['clone'] = copy.deepcopy(v.clone)     # the destination of a clone
        subs = [{'id': _h(s.id), 'nqn': s.nqn, 'serial': s.serial, 'hosts': list(s.hosts),
                 'namespaces': [{'id': _h(n.id), 'idx': n.idx, 'td': _h(n.td), 'uuid': n.uuid,
                                 'nguid': n.nguid, 'parked': n.parked} for n in s.namespaces]}
                for s in p.subsystems]
        for d, s in zip(subs, p.subsystems):
            if s.transfer is not None:
                d['transfer'] = _h(s.transfer)        # a transfer's export
        out = {'kind': 'cntlr', 'revision': p.revision, 'cluster': _h(self.cluster),
               'cn': _h(cn.id), 'sp': _h(p.id), 'pool': p.name, 'cntlr': _h(ct.id),
               'role': ct.role, 'term': p.term, 'slot': ct.slot, 'cntlid': [lo, hi],
               'level': p.level, 'host_nqn': self.host_nqn(p, ct),
               'lease_group': names.lease_group(self.cluster, p.id), 'lease_ms': p.lease_ms,
               'deadline_ms': p.deadline_ms, 'hold_ms': p.hold_ms, 'rate_mib_s': p.rate_mib_s,
               'region_size': p.region_size, 'cluster_size': p.cluster_size,
               'listen': {'addr': cn.addr, 'port': cn.port},
               'slices': slices, 'volumes': vols, 'subsystems': subs}
        if len(p.slices) > 1:
            out['stripe_unit'] = p.stripe_unit     # the volumes' stripes (none at 1 slice)
        return out

    def syncup_cntlrs_on(self, cn):
        """Every SyncupCntlr of cn (one per pool with a cntlr on it)."""
        return [self.syncup_cntlr(p, ct) for p, ct in self.cntlrs_on(cn)]


def load_or_new(path, **kw):
    """The record at path if it exists, else a new one."""
    if path and os.path.exists(path):
        return Record.load(path)
    return Record(path, **kw)

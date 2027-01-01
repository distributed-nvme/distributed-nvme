# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The scripted worker's conversions: the lab's record (model.Record) to the requests of dnv's
schema (the repository's pb/schema.proto), as the Go agents take them.

The record stays the stand-in for etcd. What the product keeps in etcd records that the lab's
record has no field for, and what the product's worker derives from the agents' reports, lives
beside it in a Relay (the scripted worker's own memory, one per World):

  leg_fence         (sp, leg) -> FenceState(term, host, confirmed): the fence each side's last
                    report showed (SideInfo.fence); a primary's SyncupCntlr carries, as
                    leg_id_to_fence, the legs confirmed at the pool's term and the primary's host
                    NQN of that term, and nothing older
  release           (sp, cntlr) -> 'hold' or 'flip': a standby's release in a planned handover
                    (Cntlr.release_phase in the product)
  scrub             (sp, grp) -> the request epoch of the group's scrub (Group.scrub)
  force_overrides   (sp, grp) -> the refusals a forced start passes ('older_leg', 'copy_target')
  migrations        new-leg ids the record's joining legs are converted as (a Migration instead
                    of a Repair)
  joined            (sp, new leg) -> the leg it replaces (None: none): every joining leg a
                    conversion saw, so that a joining leg the worker cancels (the record's
                    leave_leg clears replaces) still names the leg it replaced
  hydrate           (sp, td) or (sp, None) -> (batch, pause_ms): a clone's HydrateConf
  extent_size       the cluster's extent size (DnBinConf.extent_size; the DN store's cluster)
  margin_ms, low_water_mark_pct   the pool timers' margin and the growth mark, which the record
                    has no field for
  dn_info, cn_info, side_info, cntlr_info   each object's last typed reply (goagents fills them)
  sent_cntlr        (sp, cntlr) -> the last SyncupCntlrRequest sent (a check reply is read
                    against it)
  pushed            (sp, cntlr, td, src slice, bm_idx) -> the clone chunk last pushed

The conversions (each answers a message of the generated module, schema()):

  syncup_dn(r, dn)                   SyncupDnRequest: the DN's listener, its sides, the extent
                                     size, formatted
  syncup_side(r, pool, leg)          SyncupSideRequest: the side's extents, provisioned, level,
                                     group, and the pool's fence {term, host NQN of the primary at
                                     that term} (absent while the pool has no primary)
  syncup_sides(r, dn)                every SyncupSideRequest of the DN
  syncup_cn(r, cn)                   SyncupCnRequest: the CN's cntlr pointers
  syncup_cntlr(r, pool, cntlr)       SyncupCntlrRequest: the whole pool as the cntlr holds it
  syncup_cntlrs_on(r, cn)            every SyncupCntlrRequest of the CN
  thin_device_bm(...), inspect_grp(...), get_*_info(...), check_*(...)   the other requests

The leg changes. Every change of a group's legs is a repair's or a migration's: a new leg takes
the place of one leg of the group, and the CN agent picks the mirror's calls (a replace, an add
then a remove, or a remove first). The record's leg roles convert so:

  member                     Group.leg_list
  joining with replaces R    the new leg of a Repair of the group (Group.rep_name) with
                             bad_leg_id_list [R], or, when the leg is in relay.migrations, of a
                             Migration whose src_side_id is R's side
  joining, no replaces       the new leg of a Repair with no bad leg (the agent adds it); paired
                             with the group's one leaving member when there is exactly one such
                             pair (the record's add then remove): that member is the bad leg
  leaving, once joining      the new leg of its Repair or Migration with try_to_abort (the agent
                             fails it while it fills and removes its slot; a leg the replace made
                             healthy stays)
  leaving member, unpaired   the new leg of a Repair with try_to_abort and no bad leg, out of
                             leg_list (the agent removes an out slot and fails a filling one)

A group has one repair; a second change with a replaced leg becomes a Migration; a change that
fits neither raises ConvError. A shape of the record that the schema cannot carry raises
ConvError too: a pool with its metadata inline (no metadata group), a transfer of a volume that
no host-facing namespace exports (a transfer names its origin namespace).

Ids: the clone of a destination volume takes the volume's id as its clone_id; a repair and a
migration take their new leg's id, and the names lab-rep-<leg> and lab-migr-<leg>.

Clone bitmaps. The product's has-data chunks are bitmaps of the source's slices, one bit per
source cluster, set where the source holds NO data, so that a copy may skip it (GetThinDeviceBm
answers them so); a clear bit, a bit past a short chunk's end and an absent chunk all read as
holding data, so that a lost bit costs a copy, never data. clone_chunks() makes them from the
record's has_data (clusters of this pool's slices), and has_data_from_bitmaps() makes the
record's form from GetThinDeviceBm answers; both go through the stripes as the CN agent's
hydrator does (cloneGeom in agent/cnagent/clones.go).
"""

import importlib
import math
import os
import sys
import threading
from collections import namedtuple

from . import ROOT_DIR
from . import model
from . import names
from . import sizes as sz

MiB = sz.MiB
EXTENT_SIZE = 64 * MiB          # the lane's image disks (a power of two, 64 MiB to 1 GiB)
MARGIN_MS = 3000                # the lease margin of a new primary (common.DefaultMarginMs)
LOW_WATER_MARK_PCT = 50         # common.DefaultPoolLowWatermarkPct
TR_TYPE = 'tcp'
ADR_FAM = 'ipv4'
CLONE_BM_CHUNK_BYTES = 1 << 20  # common.CloneBmChunkBytes
MAX_CLONE_BM_CNT = 16           # common.MaxCloneBmCnt
REPAIR_PREFIX = 'lab-rep-'
MIGRATION_PREFIX = 'lab-migr-'
NQN_CNTLR_HOST = 6              # cluster, sp, cntlr, term
NQN_CLONE_SRC_HOST = 7          # cluster, sp, cntlr

PB_DIR_ENV = 'DNV_LAB_PB_DIR'
PB_DIR = os.path.join(ROOT_DIR, 'build', 'pb')

# the record's levels -> SpLevel value names
LEVEL_NAMES = {
    'readwrite': 'SP_LEVEL_READWRITE',
    'readonly': 'SP_LEVEL_READONLY',
    'no_clone': 'SP_LEVEL_NO_CLONE',
    'no_thinpool': 'SP_LEVEL_NO_STORE',
    'no_redund': 'SP_LEVEL_NO_MIRROR',
    'no_migration': 'SP_LEVEL_NO_MIGRATION',
    'no_side': 'SP_LEVEL_NO_SIDE',
    'disable': 'SP_LEVEL_DISABLE',
}
RELEASE_NAMES = {None: 'RELEASE_MODE_NONE', 'none': 'RELEASE_MODE_NONE',
                 'hold': 'RELEASE_MODE_HOLD', 'flip': 'RELEASE_MODE_FLIP'}
OVERRIDE_NAMES = {'older_leg': 'FORCED_START_OVERRIDE_OLDER_LEG',
                  'copy_target': 'FORCED_START_OVERRIDE_COPY_TARGET'}

_h = names.hex16


class ConvError(Exception):
    """A shape of the record that the schema cannot carry."""


# -- the generated module -----------------------------------------------------------------------

_schema = None
_schema_lock = threading.Lock()


def pb_dir():
    """The folder of the generated module schema_pb2: $DNV_LAB_PB_DIR, else <root>/build/pb
    (dataplane/build/pb in the repository, dnv/build/pb in a stage)."""
    return os.environ.get(PB_DIR_ENV) or PB_DIR


def schema():
    """The generated module schema_pb2 (make -C dataplane pb writes it), imported once with
    its folder put on sys.path."""
    global _schema
    if _schema is not None:
        return _schema
    with _schema_lock:
        if _schema is None:
            d = pb_dir()
            if not os.path.isfile(os.path.join(d, 'schema_pb2.py')):
                raise ImportError('no schema_pb2.py in %s: run make -C dataplane pb (or set %s)'
                                  % (d, PB_DIR_ENV))
            if d not in sys.path:
                sys.path.insert(0, d)
            _schema = importlib.import_module('schema_pb2')
    return _schema


def enum_value(enum_name, value_name):
    """The number of value value_name of enum enum_name."""
    return schema().DESCRIPTOR.enum_types_by_name[enum_name].values_by_name[value_name].number


def enum_name(enum_name_, number):
    """The value name of number in enum enum_name_ (str(number) for a number it lacks)."""
    v = schema().DESCRIPTOR.enum_types_by_name[enum_name_].values_by_number.get(number)
    return v.name if v is not None else str(number)


def level_value(level):
    """The SpLevel of a record level ('readwrite', ..., 'disable')."""
    if level not in LEVEL_NAMES:
        raise ConvError('level %r' % (level,))
    return enum_value('SpLevel', LEVEL_NAMES[level])


def release_value(mode):
    """The ReleaseMode of None, 'hold' or 'flip'."""
    if mode not in RELEASE_NAMES:
        raise ConvError('release %r: none, hold or flip' % (mode,))
    return enum_value('ReleaseMode', RELEASE_NAMES[mode])


# -- names the protocol adds to the lab's -------------------------------------------------------

def cntlr_host_nqn(c, sp, cntlr, term):
    """The host NQN a cntlr attaches its pool's legs by while it serves term (kind 6: cluster,
    sp, cntlr, term; common.CntlrHostNqn): one per (cntlr, term)."""
    return ':'.join([names.NQN_PREFIX, '%01x' % NQN_CNTLR_HOST, _h(c), _h(sp), _h(cntlr),
                     _h(term)])


def clone_src_host_nqn(c, sp, cntlr):
    """The host NQN by which a cntlr reads the transfers its pool's clones copy from (kind 7:
    cluster, sp, cntlr; common.CloneSrcHostNqn); it carries no term."""
    return ':'.join([names.NQN_PREFIX, '%01x' % NQN_CLONE_SRC_HOST, _h(c), _h(sp), _h(cntlr)])


def lease_group(c, sp):
    """A pool's lease group (common's LeaseGroupName)."""
    return 'dnv-%s-%s' % (_h(c), _h(sp))


def repair_name(new_leg):
    return REPAIR_PREFIX + _h(new_leg)


def migration_name(new_leg):
    return MIGRATION_PREFIX + _h(new_leg)


def id_key(i):
    """An id as the request's maps key it (id_to_slice): 16 hex digits."""
    return _h(i)


def tr_conf(addr, port):
    """An NvmeTrConf of a TCP listener."""
    return schema().NvmeTrConf(tr_type=TR_TYPE, adr_fam=ADR_FAM, tr_addr=str(addr),
                               tr_svc_id=str(port))


# -- the scripted worker's memory ---------------------------------------------------------------

FenceState = namedtuple('FenceState', 'term host confirmed')


class Relay:
    """What the scripted worker keeps beside the record (the module's docstring lists it)."""

    def __init__(self, extent_size=EXTENT_SIZE, margin_ms=MARGIN_MS,
                 low_water_mark_pct=LOW_WATER_MARK_PCT):
        self.lock = threading.RLock()
        self.extent_size = int(extent_size)
        self.margin_ms = int(margin_ms)
        self.low_water_mark_pct = int(low_water_mark_pct)
        self.leg_fence = {}
        self.release = {}
        self.scrub = {}
        self.force_overrides = {}
        self.migrations = set()
        self.joined = {}
        self.hydrate = {}
        self.dn_info = {}
        self.cn_info = {}
        self.side_info = {}
        self.cntlr_info = {}
        self.sent_cntlr = {}
        self.pushed = {}

    # -- the worker's own writes (the flows call these) -----------------------------------------

    def set_release(self, sp, cntlr, mode):
        """A standby's release in a planned handover: 'hold', 'flip', or None (no release)."""
        release_value(mode)
        with self.lock:
            k = (names.id_of(sp), names.id_of(cntlr))
            if mode in (None, 'none'):
                self.release.pop(k, None)
            else:
                self.release[k] = mode

    def set_scrub(self, sp, grp, epoch):
        """Ask the primary to scrub group grp (epoch: the request's, unix seconds; 0 or None:
        no request)."""
        with self.lock:
            k = (names.id_of(sp), names.id_of(grp))
            if not epoch:
                self.scrub.pop(k, None)
            else:
                self.scrub[k] = int(epoch)

    def set_force_overrides(self, sp, grp, overrides):
        """The refusals the group's forced start passes: names of OVERRIDE_NAMES."""
        for o in overrides or ():
            if o not in OVERRIDE_NAMES:
                raise ConvError('forced-start override %r: %s' % (o, ', '.join(OVERRIDE_NAMES)))
        with self.lock:
            self.force_overrides[(names.id_of(sp), names.id_of(grp))] = list(overrides or ())

    def as_migration(self, leg, value=True):
        """Convert the joining leg as a Migration's new leg (value False: a Repair's)."""
        with self.lock:
            (self.migrations.add if value else self.migrations.discard)(names.id_of(leg))

    def set_hydrate(self, sp, td=None, batch=None, pause_ms=None):
        """A clone's HydrateConf (td None: every clone of the pool); batch and pause_ms None:
        the agent's defaults."""
        with self.lock:
            k = (names.id_of(sp), None if td is None else names.id_of(td))
            if batch is None and pause_ms is None:
                self.hydrate.pop(k, None)
            else:
                self.hydrate[k] = (int(batch or 0), int(pause_ms or 0))

    def note_fence(self, sp, leg, term, host, confirmed):
        """A side's report of its pool's fence; True if the confirmation changed."""
        with self.lock:
            k = (names.id_of(sp), names.id_of(leg))
            new = FenceState(int(term), host or '', bool(confirmed))
            old = self.leg_fence.get(k)
            self.leg_fence[k] = new
            return (old is not None and old.confirmed and (old.term, old.host)) != \
                (new.confirmed and (new.term, new.host))

    def forget_fence(self, sp, leg=None):
        """Drop the fences relayed for a pool's leg (every leg of the pool when leg is None)."""
        with self.lock:
            sp = names.id_of(sp)
            for k in [k for k in self.leg_fence if k[0] == sp and
                      (leg is None or k[1] == names.id_of(leg))]:
                del self.leg_fence[k]

    def confirmed_fence(self, sp, leg, term, host):
        """True if the leg's side last reported its fence confirmed at term and host."""
        f = self.leg_fence.get((names.id_of(sp), names.id_of(leg)))
        return f is not None and f.confirmed and f.term == term and f.host == host

    def note_joining(self, sp, leg, replaces):
        with self.lock:
            k = (names.id_of(sp), names.id_of(leg))
            if replaces is not None or k not in self.joined:
                self.joined[k] = replaces

    def cntlr(self, sp, cntlr):
        """(revision, CntlrInfo) of the cntlr's last typed reply, or None."""
        return self.cntlr_info.get((names.id_of(sp), names.id_of(cntlr)))

    def side(self, sp, leg):
        """The SideInfo of the side of leg's last typed reply, or None."""
        return self.side_info.get((names.id_of(sp), names.id_of(leg)))


# -- terms and fences ---------------------------------------------------------------------------

def term_of(r, pool):
    """The pool's term (the record's; the product's Cntlr.primary_revision of its primary)."""
    return r.pool(pool).term


def primary_host_nqn(r, pool):
    """The host NQN of the pool's primary at the pool's term, or None without a primary."""
    p = r.pool(pool)
    pr = r.primary(p)
    return None if pr is None else cntlr_host_nqn(r.cluster, p.id, pr.id, p.term)


def fence_of(r, pool):
    """The pool's fence (a Fence message): its term and its primary's host NQN at that term;
    None while the pool has no primary."""
    host = primary_host_nqn(r, pool)
    if host is None:
        return None
    return schema().Fence(term=r.pool(pool).term, host_nqn=host)


def leg_fences(r, relay, pool):
    """{leg id: Fence} of the pool's legs whose sides last reported the fence confirmed at the
    pool's term and its primary's host NQN (empty without a primary)."""
    p = r.pool(pool)
    host = primary_host_nqn(r, p)
    if host is None or relay is None:
        return {}
    S = schema()
    return {lg.id: S.Fence(term=p.term, host_nqn=host) for _, _, lg in r.legs(p)
            if relay.confirmed_fence(p.id, lg.id, p.term, host)}


# -- DN requests --------------------------------------------------------------------------------

def _extent(relay):
    return relay.extent_size if relay is not None else EXTENT_SIZE


def ext_cnt(size, extent_size=EXTENT_SIZE):
    """The extents of a side of size bytes: a whole number, rounded up."""
    return max(1, sz.ceil_div(int(size), int(extent_size)))


def syncup_dn(r, dn, relay=None):
    """The DN's SyncupDnRequest."""
    S = schema()
    d = r.dn(dn)
    ptrs = [S.SidePointer(sp_id=p.id, leg_id=lg.id, side_id=lg.side.id)
            for p, _, _, lg in r.sides_on(d)]
    return S.SyncupDnRequest(cluster_id=r.cluster, dn_id=d.id, revision=d.revision,
                             side_pointer_list=ptrs, extent_size=_extent(relay),
                             formatted=bool(d.formatted), nvme_tr_conf=tr_conf(d.addr, d.port))


def syncup_side(r, pool, leg, relay=None):
    """The SyncupSideRequest of leg's side: the pool's revision, level and fence."""
    S = schema()
    p = r.pool(pool)
    lg = r.leg(p, getattr(leg, 'id', leg))
    g = r.group_of_leg(p, lg)
    conf = S.SyncupSideRequest.SideConf(
        ext_cnt=ext_cnt(lg.side.size, _extent(relay)), sp_level=level_value(p.level),
        provisioned=bool(lg.side.provisioned), grp_id=g.id)
    f = fence_of(r, p)
    if f is not None:
        conf.fence.CopyFrom(f)
    return S.SyncupSideRequest(
        cluster_id=r.cluster, dn_id=lg.side.dn,
        side_pointer=S.SidePointer(sp_id=p.id, leg_id=lg.id, side_id=lg.side.id),
        revision=p.revision, side_conf=conf)


def syncup_sides(r, dn, relay=None):
    """Every SyncupSideRequest of dn, as (pool, leg, request)."""
    return [(p, lg, syncup_side(r, p, lg, relay)) for p, _, _, lg in r.sides_on(dn)]


def get_dn_info(r, dn):
    S = schema()
    return S.GetDnInfoRequest(cluster_id=r.cluster, dn_id=r.dn(dn).id)


def get_side_info(r, pool, leg):
    S = schema()
    p = r.pool(pool)
    lg = r.leg(p, getattr(leg, 'id', leg))
    return S.GetSideInfoRequest(cluster_id=r.cluster, dn_id=lg.side.dn, side_pointer=S.SidePointer(
        sp_id=p.id, leg_id=lg.id, side_id=lg.side.id))


def get_dn_size(r, dn):
    return schema().GetDnSizeRequest(cluster_id=r.cluster, dn_id=r.dn(dn).id)


def check_dn(r, dn, trace_id=''):
    d = r.dn(dn)
    return schema().CheckDnRequest(cluster_id=r.cluster, dn_id=d.id, revision=d.revision,
                                   show_info=True, trace_id=trace_id)


def check_side(r, pool, leg, trace_id=''):
    S = schema()
    p = r.pool(pool)
    lg = r.leg(p, getattr(leg, 'id', leg))
    return S.CheckSideRequest(cluster_id=r.cluster, dn_id=lg.side.dn, side_pointer=S.SidePointer(
        sp_id=p.id, leg_id=lg.id, side_id=lg.side.id), revision=p.revision, show_info=True,
        trace_id=trace_id)


# -- CN requests --------------------------------------------------------------------------------

def syncup_cn(r, cn):
    """The CN's SyncupCnRequest: a pointer per cntlr of the CN."""
    S = schema()
    c = r.cn(cn)
    ptrs = [S.CntlrPointer(sp_id=p.id, cntlr_id=ct.id) for p, ct in r.cntlrs_on(c)]
    return S.SyncupCnRequest(cluster_id=r.cluster, cn_id=c.id, revision=c.revision,
                             cntlr_pointer_list=ptrs)


def get_cn_info(r, cn):
    return schema().GetCnInfoRequest(cluster_id=r.cluster, cn_id=r.cn(cn).id)


def get_cn_size(r, cn):
    return schema().GetCnSizeRequest(cluster_id=r.cluster, cn_id=r.cn(cn).id)


def check_cn(r, cn, trace_id=''):
    c = r.cn(cn)
    return schema().CheckCnRequest(cluster_id=r.cluster, cn_id=c.id, revision=c.revision,
                                   show_info=True, trace_id=trace_id)


def _pointer(r, pool, cntlr):
    p = r.pool(pool)
    ct = r.cntlr(p, cntlr)
    return p, ct, schema().CntlrPointer(sp_id=p.id, cntlr_id=ct.id)


def get_cntlr_info(r, pool, cntlr, read_io_stats=False):
    p, ct, ptr = _pointer(r, pool, cntlr)
    return schema().GetCntlrInfoRequest(cluster_id=r.cluster, cn_id=ct.cn, cntlr_pointer=ptr,
                                        read_io_stats=bool(read_io_stats))


def check_cntlr(r, pool, cntlr, trace_id=''):
    p, ct, ptr = _pointer(r, pool, cntlr)
    return schema().CheckCntlrRequest(cluster_id=r.cluster, cn_id=ct.cn, cntlr_pointer=ptr,
                                      revision=p.revision, show_info=True, trace_id=trace_id)


def thin_device_bm(r, pool, cntlr, td, slice_idx, start_cluster=0, cluster_cnt=0):
    """GetThinDeviceBmRequest: the has-data bitmap of slice index slice_idx's lvol of volume
    td, on cntlr (the pool's primary); cluster_cnt 0 reads to the slice's end."""
    p, ct, _ = _pointer(r, pool, cntlr)
    v = r.volume(p, getattr(td, 'id', td))
    return schema().GetThinDeviceBmRequest(
        cluster_id=r.cluster, cn_id=ct.cn, sp_id=p.id, cntlr_id=ct.id, td_id=v.id,
        slice_idx=int(slice_idx), start_cluster=int(start_cluster), cluster_cnt=int(cluster_cnt))


def inspect_grp(r, pool, cntlr, grp, leg=None, extra=(), overrides=()):
    """InspectGrpRequest of group grp on cntlr; with leg, the dry run of a forced start from leg
    and the legs of extra, passing overrides (names of OVERRIDE_NAMES)."""
    p, ct, _ = _pointer(r, pool, cntlr)
    g = r.group(p, getattr(grp, 'id', grp))
    req = schema().InspectGrpRequest(cluster_id=r.cluster, cn_id=ct.cn, sp_id=p.id,
                                     cntlr_id=ct.id, grp_id=g.id)
    if leg is not None:
        req.leg_id = names.id_of(getattr(leg, 'id', leg))
        req.extra_leg_id_list.extend(names.id_of(getattr(x, 'id', x)) for x in extra)
        req.override_list.extend(_overrides(overrides))
    return req


def get_cn_store(r, cn=None):
    return schema().GetCnStoreRequest(cluster_id=r.cluster,
                                      cn_id=0 if cn is None else r.cn(cn).id)


def _overrides(overrides):
    out = []
    for o in overrides or ():
        if o not in OVERRIDE_NAMES:
            raise ConvError('forced-start override %r: %s' % (o, ', '.join(OVERRIDE_NAMES)))
        out.append(enum_value('ForcedStartOverride', OVERRIDE_NAMES[o]))
    return out


def bdev_conf(r, pool, relay=None):
    """The pool's BdevConf."""
    S = schema()
    p = r.pool(pool)
    margin = getattr(p, 'margin_ms', None) or (relay.margin_ms if relay is not None
                                                else MARGIN_MS)
    mark = getattr(p, 'low_water_mark_pct', 0) or (relay.low_water_mark_pct if relay is not None
                                                   else LOW_WATER_MARK_PCT)
    return S.BdevConf(
        redund_conf=S.RedundConf(redund_mirror=S.RedundMirror(leg_cnt=p.legs,
                                                              region_size=p.region_size)),
        store_conf=S.StoreConf(cluster_size=p.cluster_size, md_ratio=p.ratio,
                               low_water_mark_pct=mark, max_data_groups=p.max_data_groups),
        stripe_conf=S.StripeConf(unit=p.stripe_unit),
        lease_conf=S.LeaseConf(lease_ms=p.lease_ms, deadline_ms=p.deadline_ms,
                               margin_ms=int(margin), hold_ms=p.hold_ms),
        fill_rate_mib_s=int(p.rate_mib_s))


def _side_msg(r, lg):
    S = schema()
    d = r.dn(lg.side.dn)
    return S.Side(side_id=lg.side.id, addr_port='%s:%s' % (d.addr, d.port),
                  nvme_tr_conf=tr_conf(d.addr, d.port), provisioned=bool(lg.side.provisioned),
                  dn_id=d.id)


def _leg_msg(r, lg, idx):
    S = schema()
    return S.Leg(leg_id=lg.id, leg_idx=idx, side_list=[_side_msg(r, lg)], hold=bool(lg.hold),
                 uuid=lg.uuid or '')


Change = namedtuple('Change', 'leg idx replaces abort')


def leg_changes(r, relay, pool, group):
    """(members, changes) of a group: the legs of Group.leg_list, and the changes the record's
    other legs make (Change(leg, idx, replaces, abort)), as the module's docstring says."""
    p = r.pool(pool)
    g = r.group(p, getattr(group, 'id', group))
    idx = {lg.id: i for i, lg in enumerate(g.legs)}
    joined = relay.joined if relay is not None else {}
    members, joining, leaving_new, leaving_members = [], [], [], []
    for lg in g.legs:
        if lg.role == model.MEMBER:
            members.append(lg)
        elif lg.role == model.JOINING:
            if relay is not None:
                relay.note_joining(p.id, lg.id, lg.replaces)
            joining.append(lg)
        elif (p.id, lg.id) in joined:
            leaving_new.append(lg)
        else:
            leaving_members.append(lg)
    changes = []
    free = [lg for lg in joining if lg.replaces is None]
    if len(free) == 1 and len(leaving_members) == 1:
        # the record's add then remove: the joining leg takes the leaving member's place
        old = leaving_members.pop()
        members.append(old)
        changes.append(Change(free[0], idx[free[0].id], old.id, False))
        joining.remove(free[0])
    for lg in joining:
        changes.append(Change(lg, idx[lg.id], lg.replaces, False))
    for lg in leaving_new:
        rep = lg.replaces if lg.replaces is not None else joined.get((p.id, lg.id))
        changes.append(Change(lg, idx[lg.id], rep, True))
    for lg in leaving_members:
        changes.append(Change(lg, idx[lg.id], None, True))
    members.sort(key=lambda x: idx[x.id])
    return members, changes


def _group_msg(r, relay, p, s, g, repairs, migrations):
    S = schema()
    members, changes = leg_changes(r, relay, p, g)
    in_list = {lg.id for lg in members}
    size = max([lg.side.size for lg in g.legs] or [sz.side_size(g.data_size, p.region_size)])
    out = S.Group(grp_id=g.id, ext_cnt=ext_cnt(size, _extent(relay)),
                  leg_list=[_leg_msg(r, lg, i) for i, lg in enumerate(g.legs)
                            if lg.id in in_list],
                  created=bool(g.created), data_size=g.data_size,
                  forced_term=int(g.forced_term))
    migr = relay.migrations if relay is not None else set()
    # a change whose replaced leg is no member of leg_list only a repair carries; the group's
    # one repair goes to it, else to the first change not marked a migration
    must = [c for c in changes if c.replaces not in in_list]
    if len(must) > 1:
        raise ConvError('group %s of pool %s: legs %s change with no replaced member, but a '
                        'group has one repair' % (_h(g.id), p.name,
                                                  ', '.join(_h(c.leg.id) for c in must)))
    rep = must[0] if must else next((c for c in changes if c.leg.id not in migr), None)
    for c in changes:
        new = _leg_msg(r, c.leg, c.idx)
        if c is rep:
            name = repair_name(c.leg.id)
            out.rep_name = name
            repairs[name] = S.Repair(
                rep_id=c.leg.id, grp_id=g.id, slice_id=s.id,
                rep_stage=enum_value('RepStage', 'REP_STAGE_CREATED'), new_leg_list=[new],
                bad_leg_id_list=[c.replaces] if c.replaces in in_list else [],
                try_to_abort=bool(c.abort))
        else:
            old = next(lg for lg in g.legs if lg.id == c.replaces)
            name = migration_name(c.leg.id)
            migrations[name] = S.Migration(
                migr_id=c.leg.id, src_side_id=old.side.id, dst_side_id=c.leg.side.id,
                new_leg=new, state=enum_value('MigrState', 'MIGR_STATE_COPYING'),
                try_to_abort=bool(c.abort))
    f = g.force
    if f is not None and int(f.get('term', -1)) == p.term and f.get('legs'):
        legs = [int(x) for x in f['legs']]
        ovr = (relay.force_overrides.get((p.id, g.id)) if relay is not None else None) or ()
        out.forced_start.CopyFrom(S.ForcedStart(leg_id=legs[0], revision=int(f['term']),
                                                extra_leg_id_list=legs[1:],
                                                override_list=_overrides(ovr)))
    lo = g.lineage_ok
    if lo is not None:
        for e in lo.get('legs') or ():
            if isinstance(e, dict):
                out.lineage_ok_list.add(leg_id=int(e['id']), forced_term=int(e['forced_term']),
                                        forced_generation=int(e['forced_generation']),
                                        revision=int(lo.get('term', 0)))
    epoch = relay.scrub.get((p.id, g.id)) if relay is not None else None
    if epoch:
        out.scrub.request_epoch = int(epoch)
    return out


def _slice_msg(r, relay, p, s, repairs, migrations):
    S = schema()
    if s.md_group is None:
        raise ConvError('pool %s keeps its store metadata inline (md_inline): the schema gives '
                        'every slice a metadata group' % p.name)
    return S.Slice(slice_idx=s.idx,
                   meta_grp_list=[_group_msg(r, relay, p, s, s.md_group, repairs, migrations)],
                   data_grp_list=[_group_msg(r, relay, p, s, g, repairs, migrations)
                                  for g in s.data_groups],
                   store_created=bool(s.store_created), max_growable_size=p.max_growable_size)


def transfer_origin(r, pool, ss):
    """(origin NQN, namespace index) of the host-facing namespace that exports transfer ss's
    volume: the first by subsystem then index. ConvError when no namespace exports it."""
    p = r.pool(pool)
    s = r.subsystem(p, getattr(ss, 'id', ss))
    found = sorted((r.subsystem(p, x.id).nqn, n.idx) for x, n in r.namespaces(p)
                   if x.transfer is None and n.td == s.transfer)
    if not found:
        raise ConvError('transfer %s of pool %s: no host-facing namespace exports volume %s (a '
                        'transfer names its origin namespace)' % (s.nqn, p.name, _h(s.transfer)))
    return found[0]


def clones_of(r, pool):
    """The pool's clone destination volumes not detached (the clones its requests carry, a clone
    latched for deletion among them until its detach)."""
    return [v for v in r.pool(pool).volumes
            if v.clone is not None and not v.clone.get('detached')]


def source_pool(r, v):
    """The source pool of clone volume v, or None when the record holds no such pool."""
    sp = names.parse_hex16(v.clone.get('src_sp') or '')
    for q in r.pools:
        if q.id == sp:
            return q
    return None


def clone_msg(r, relay, pool, v):
    """The Clone of destination volume v of pool: clone_id the volume's id, src_ns_idx the
    record's nsid (1, the transfer's one namespace, whatever its origin's index: architecture.md,
    Transfers), the source pool's geometry, the record's parented (the copy started: the agent
    detaches only such a clone) and deleting (latched for deletion: the agent detaches it with no
    final check)."""
    S = schema()
    p = r.pool(pool)
    q = source_pool(r, v)
    c = S.Clone(clone_id=v.id, src_nqn=v.clone['nqn'], src_ns_idx=int(v.clone.get('nsid', 1)),
                dst_td_id=v.id, parented=bool(v.clone.get('parented')),
                deleting=bool(v.clone.get('deleting')))
    if q is not None:
        c.src_slice_cnt = len(q.slices)
        c.src_stripe_unit = q.stripe_unit
        c.src_cluster_size = q.cluster_size
    hc = None
    if relay is not None:
        hc = relay.hydrate.get((p.id, v.id)) or relay.hydrate.get((p.id, None))
    if hc is not None:
        c.hydrate_conf.CopyFrom(S.HydrateConf(batch=hc[0], pause_ms=hc[1]))
    return c


def clone_src_paths(r, v):
    """The NvmeTrConf list of the paths to clone v's source: the listeners of the source pool's
    current cntlrs (the recorded paths when the record holds no source pool)."""
    q = source_pool(r, v)
    if q is None:
        return [tr_conf(x['addr'], x['port']) for x in v.clone.get('paths') or ()]
    return [tr_conf(r.cn(ct.cn).addr, r.cn(ct.cn).port) for ct in q.cntlrs]


def transfer_clone_hosts(r, pool, ss):
    """The clone-source host NQNs a transfer of pool admits beside its own hosts: of every cntlr
    of each pool holding a clone of the transfer not detached, sorted."""
    p = r.pool(pool)
    s = r.subsystem(p, getattr(ss, 'id', ss))
    out = set()
    for q, v in r.clones_of_transfer(p, s):
        for ct in q.cntlrs:
            out.add(clone_src_host_nqn(r.cluster, q.id, ct.id))
    return sorted(out)


def syncup_cntlr(r, pool, cntlr, relay=None):
    """The SyncupCntlrRequest of cntlr: the whole pool as the cntlr holds it, the pool's term,
    a primary's leg_id_to_fence, a standby's release."""
    S = schema()
    p = r.pool(pool)
    ct = r.cntlr(p, cntlr)
    cn = r.cn(ct.cn)
    primary = ct.role == model.PRIMARY
    req = S.SyncupCntlrRequest(
        cluster_id=r.cluster, cn_id=cn.id, cntlr_pointer=S.CntlrPointer(sp_id=p.id,
                                                                        cntlr_id=ct.id),
        revision=p.revision, bdev_conf=bdev_conf(r, p, relay), sp_level=level_value(p.level),
        cntlr=S.Cntlr(addr_port='%s:%s' % (cn.addr, cn.port), nvme_tr_conf=tr_conf(cn.addr,
                                                                                    cn.port),
                      cntlid_slot=ct.slot, primary=primary,
                      primary_revision=p.term if primary else 0),
        term=p.term)
    repairs, migrations = {}, {}
    for s in p.slices:
        req.id_to_slice[id_key(s.id)].CopyFrom(_slice_msg(r, relay, p, s, repairs, migrations))
    for name, x in repairs.items():
        req.name_to_repair[name].CopyFrom(x)
    for name, x in migrations.items():
        req.name_to_migration[name].CopyFrom(x)
    for v in p.volumes:
        req.td_list.add(td_id=v.id, size=v.size, created=r.volume_created(v),
                        origin_td_id=v.snapshot_of or 0)
    for s in p.subsystems:
        if s.transfer is not None:
            continue
        x = req.nqn_to_subsystem[s.nqn]
        x.ss_id = s.id
        x.serial = s.serial
        x.model = names.MODEL
        x.allowed_hosts.extend(s.hosts)
        for n in s.namespaces:
            x.ns_list.add(ns_id=n.id, ns_idx=n.idx, td_id=n.td, dev_uuid=n.uuid,
                          dev_nguid=n.nguid, suspended=bool(n.parked))
    for s in p.subsystems:
        if s.transfer is None:
            continue
        nqn, idx = transfer_origin(r, p, s)
        req.xfer_list.add(xfer_id=s.id, ori_nqn=nqn, ori_ns_idx=idx, allowed_hosts=s.hosts)
        hosts = transfer_clone_hosts(r, p, s)
        if hosts:
            req.xfer_id_to_clone_hosts[s.id].host_nqn_list.extend(hosts)
    for v in clones_of(r, p):
        req.clone_list.append(clone_msg(r, relay, p, v))
        req.clone_id_to_src_paths[v.id].nvme_tr_conf_list.extend(clone_src_paths(r, v))
    if primary:
        for leg, f in leg_fences(r, relay, p).items():
            req.leg_id_to_fence[leg].CopyFrom(f)
    elif relay is not None:
        req.release = release_value(relay.release.get((p.id, ct.id)))
    return req


def syncup_cntlrs_on(r, cn, relay=None):
    """Every SyncupCntlrRequest of cn, as (pool, cntlr, request), the primaries first."""
    out = [(p, ct, syncup_cntlr(r, p, ct, relay)) for p, ct in r.cntlrs_on(cn)]
    out.sort(key=lambda x: 0 if x[1].role == model.PRIMARY else 1)
    return out


# -- the roles a request derives, as the CN agent derives them ----------------------------------

LegOfRequest = namedtuple('LegOfRequest', 'leg_id grp_id role replaces')


def request_legs(req):
    """[LegOfRequest] of a SyncupCntlrRequest: each group's leg_list (role 'member'), then its
    repair's new leg and each migration's whose source side is a leg of the group ('joining', or
    'leaving' under the record's abort flag), as agent/cnagent's legsOf derives them."""
    out = []
    for key in sorted(req.id_to_slice):
        s = req.id_to_slice[key]
        for g in list(s.meta_grp_list) + list(s.data_grp_list):
            for lg in g.leg_list:
                out.append(LegOfRequest(lg.leg_id, g.grp_id, 'member', 0))
            rep = req.name_to_repair[g.rep_name] if g.rep_name in req.name_to_repair else None
            if rep is not None and len(rep.new_leg_list):
                out.append(LegOfRequest(rep.new_leg_list[0].leg_id, g.grp_id,
                                        'leaving' if rep.try_to_abort else 'joining',
                                        rep.bad_leg_id_list[0] if rep.bad_leg_id_list else 0))
            for name in sorted(req.name_to_migration):
                m = req.name_to_migration[name]
                if not m.HasField('new_leg'):
                    continue
                for lg in g.leg_list:
                    if lg.side_list and lg.side_list[0].side_id == m.src_side_id:
                        out.append(LegOfRequest(m.new_leg.leg_id, g.grp_id,
                                                'leaving' if m.try_to_abort else 'joining',
                                                lg.leg_id))
    return out


# -- clone bitmaps ------------------------------------------------------------------------------

Geom = namedtuple('Geom', 'size n unit cl src_n src_unit src_cl')


def clone_geom(r, pool, v):
    """The Geom of clone volume v of pool (the CN agent's cloneGeom): the volume's size, this
    pool's slices, stripe unit and cluster, the source pool's."""
    p = r.pool(pool)
    q = source_pool(r, v)
    if q is None:
        raise ConvError('clone %s of pool %s: the record holds no source pool %s'
                        % (v.name, p.name, v.clone.get('src_sp')))
    return Geom(v.size, max(len(p.slices), 1), p.stripe_unit, p.cluster_size,
                max(len(q.slices), 1), q.stripe_unit, q.cluster_size)


def _logical(g, idx, so):
    if g.n == 1:
        return so
    u = so // g.unit
    return (u * g.n + idx) * g.unit + so % g.unit


def _source(g, off):
    if g.src_n == 1:
        return 0, off
    c = off // g.src_unit
    return c % g.src_n, (c // g.src_n) * g.src_unit + off % g.src_unit


def _step(g):
    step = g.cl
    if g.n > 1:
        step = math.gcd(step, g.unit)
    if g.src_n > 1:
        step = math.gcd(step, g.src_unit)
    return math.gcd(step, g.src_cl)


def _clusters(g):
    return sz.ceil_div(g.size // g.n, g.cl)


def _src_bits(g):
    return sz.ceil_div(g.size // g.src_n, g.src_cl)


def _ranges(clusters):
    out = []
    for k in sorted(clusters):
        if out and out[-1][0] + out[-1][1] == k:
            out[-1][1] += 1
        else:
            out.append([k, 1])
    return out


def _all_set(nbits):
    """A bitmap of nbits bits, every one set, the pad bits of its last byte clear."""
    b = bytearray(sz.ceil_div(nbits, 8))
    for k in range(nbits):
        b[k // 8] |= 1 << (k % 8)
    return b


def source_bitmaps(r, pool, v, has_data=None):
    """{source slice idx: bytes} of clone volume v: one bit per source cluster (bit k of byte
    k // 8, LSB first), set where the source holds no data, clear where a cluster of has_data
    ({slice idx of this pool: [[start, count], ...]}, default the record's) falls through both
    stripes; the pad bits of the last byte clear."""
    g = clone_geom(r, pool, v)
    hd = v.clone.get('has_data') if has_data is None else has_data
    if hd is None:
        raise ConvError('clone %s: its has-data clusters are not known' % v.name)
    bms = {s: _all_set(_src_bits(g)) for s in range(g.src_n)}
    per = g.size // g.n
    step = _step(g)
    for idx_s, rngs in hd.items():
        idx = int(idx_s)
        for start, count in rngs:
            for k in range(int(start), int(start) + int(count)):
                for so in range(k * g.cl, min((k + 1) * g.cl, per), step):
                    s, off = _source(g, _logical(g, idx, so))
                    bit = off // g.src_cl
                    bms[s][bit // 8] &= ~(1 << (bit % 8)) & 0xff
    return {s: bytes(b) for s, b in bms.items()}


def clone_chunks(r, pool, v, has_data=None):
    """{(source slice idx, bm_idx): bytes} of clone volume v's has-data chunks (source_bitmaps
    cut into CLONE_BM_CHUNK_BYTES pieces); {} while the record does not know the has-data
    clusters (with no chunk the agent copies every cluster)."""
    if (v.clone.get('has_data') if has_data is None else has_data) is None:
        return {}
    out = {}
    for s, b in source_bitmaps(r, pool, v, has_data).items():
        for i in range(0, max(len(b), 1), CLONE_BM_CHUNK_BYTES):
            bm = i // CLONE_BM_CHUNK_BYTES
            if bm >= MAX_CLONE_BM_CNT:
                raise ConvError('clone %s: source slice %d needs more than %d chunks'
                                % (v.name, s, MAX_CLONE_BM_CNT))
            out[(s, bm)] = b[i:i + CLONE_BM_CHUNK_BYTES]
    return out


def push_clone_bitmaps(r, pool, cntlr, v, chunks=None):
    """[PushCloneBitmapRequest] of clone volume v's chunks (default clone_chunks()) to cntlr."""
    S = schema()
    p, ct, ptr = _pointer(r, pool, cntlr)
    if chunks is None:
        chunks = clone_chunks(r, p, v)
    return [S.PushCloneBitmapRequest(cluster_id=r.cluster, cn_id=ct.cn, cntlr_pointer=ptr,
                                     clone_id=v.id, src_slice_idx=s, bm_idx=bm, bitmap=b)
            for (s, bm), b in sorted(chunks.items())]


def bit_set(bitmap, bit):
    """Bit bit of bitmap (LSB first); a bit past its end reads as clear."""
    i = bit // 8
    return i < len(bitmap) and bool(bitmap[i] & (1 << (bit % 8)))


def has_data_from_bitmaps(r, pool, v, bitmaps):
    """The record's has_data ({slice idx of this pool (str): [[start, count], ...]}) of clone
    volume v from the source's has-data bitmaps ({source slice idx: bytes from cluster 0}, as
    GetThinDeviceBm answers them): a cluster of this pool holds data when a byte of it, through
    both stripes, falls in a source cluster whose bit is clear (the CN agent's rule; a bit past
    a bitmap's end, and every bit of a source slice with no bitmap, read as clear)."""
    g = clone_geom(r, pool, v)
    per = g.size // g.n
    step = _step(g)
    out = {}
    for idx in range(g.n):
        got = []
        for k in range(_clusters(g)):
            for so in range(k * g.cl, min((k + 1) * g.cl, per), step):
                s, off = _source(g, _logical(g, idx, so))
                b = bitmaps.get(s)
                if b is None or not bit_set(b, off // g.src_cl):
                    got.append(k)
                    break
        if got:
            out[str(idx)] = _ranges(got)
    return out


def bitmap_clusters(bitmap, start=0, count=None):
    """The sorted clusters that hold data in a has-data bitmap whose bit 0 is cluster start:
    those whose bits are clear, of its first count bits (default every bit of its bytes, the
    pad bits of its last byte among them, which read as holding data)."""
    n = len(bitmap) * 8 if count is None else count
    return [start + i for i in range(n) if not bit_set(bitmap, i)]


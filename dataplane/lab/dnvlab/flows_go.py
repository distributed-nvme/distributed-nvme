# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The cases of the Go agents' own rules on the data plane, and of the faults the agents meet
there: each a case of the lane suite "lab" (lab/tests/run_lab.py registers them through
register(); lab.<case> runs flows_go.<case>), all recorded at one slice. The first five are the
agents' core rules (GO_CORE): an agent's restart and its dnv_tgt's, the reply codes, the planned
handover's hold and flip, the creation that never builds over what may exist.

  agent_restart         every agent killed (kill -9) and started again over its local store while
                        its dnv_tgt serves on, under the host process's journaled load, a snapshot
                        volume present: the start-up pass and the first converge issue reads only,
                        the stamp names a new agent start and no data-plane restart, the primary
                        serves its term again from its term file with no lease wait, a syncup of a
                        revision below the stored one is refused (code 1) and changes nothing, the
                        load sees no failure; the new primary's agent killed during its asynchronous
                        lease wait after a takeover: once started again it waits a full lease plus
                        the margin from its own restart (the state an agent restart loses)
  data_plane_restart    dnv_tgt alone killed and started again, the agents running on: (a) a DN: its
                        agent sees the new instance and rebuilds every object from its local store
                        with no syncup (nothing made again; the exports admit only the stored host),
                        the primary re-adds its legs, the host sees no failure; (b) the standby's
                        CN: its standby shape again; (c) the primary's CN: every row of its cntlrs
                        of the old term an error with the reason DATA_PLANE_RESTARTED and nothing
                        built under that term, the pool taken over by the standby, the old CN a
                        standby at the new term; (d) a pool with no other cntlr on that CN: the same
                        cntlr promoted again under a new term, built again, its data intact; every
                        reply of a restarted agent says data_plane_restarted
  reply_codes           every AgentReply code on the agents: 0 (an equal revision applied again with
                        no write; a higher one accepted), 1 (a lower revision of SyncupDn,
                        SyncupSide, SyncupCn, SyncupCntlr), 2 (an unknown disk node, side, cntlr), 3
                        (a zero extent size, a fence of term 0, a zero lease margin), 4 (an orphan
                        named and left: applied), 5 (a probe DN agent whose local store is full:
                        refused, its local-store row an error, accepted once freed), 6 (a probe CN
                        agent beside a DN-role dnv_tgt, a probe DN agent beside a CN-role one:
                        starting, the reason named; a DN agent's size call UNAVAILABLE), 7 (a lower
                        term); every refusal leaves the local store byte-equal and the agent's
                        dnv_tgt untouched
  hold_flip_handover    planned handovers A -> B -> A under the host process's journaled load while
                        a sampler reads both listeners' ANA states every 20 ms: no sample has every
                        path inaccessible and the old path is never inaccessible before the new one
                        is optimized; the old primary's HOLD runs at the new, higher term on its
                        served stack (its mirrors stopped in order, none deleted) and its "released"
                        comes before its "term" event of the new term; the new primary skips the
                        lease wait; no IO fails
  non_destructive_create (a) a takeover after the reports of the groups, the store and two volumes
                        never reached the record: the new primary starts the mirrors (never creates
                        them), adopts the store, adopts the empty volume and refuses the one holding
                        data (VOLUME_NOT_ADOPTED, nothing deleted) until the record says created;
                        (d) a superblock read that fails is never taken as "none": the group neither
                        started nor created; (e) a create that never completed (generation 1, no
                        orderly stop, a member with no superblock) made again with wipe; (c) a
                        formatted DN whose store's super block is damaged: an error row, never a
                        create, the store back once the bytes are restored
  shared_dn_process     the three DN agents beside one DN dnv_tgt (--dn-shared): each its own store,
                        listener and exports; orphans made for two of them: each agent's sweep names
                        and removes its own only; one agent killed and started again (with its local
                        store, then without it) leaves the others' objects and the host's IO
                        untouched
  store_full            a DN agent's local store on a full 1 MiB tmpfs: a new pool's SyncupDn
                        refused (code 5) with nothing made and its sides unknown (code 2), the
                        local-store row an error, the served pool untouched; freed: accepted; full
                        again across a restart of the agent: it serves its sides
  dn_disk_error         an error bdev under a DN's disk (the wrap file's "disk"): read failures and
                        a write failure there fail only that DN's legs on the primary (the host sees
                        none), the DN's disk counters name the failed IOs, and the legs come back
                        once cleared
  dn_side_held          a side lvol held by hand while its pool is deleted (read-only with two
                        clones, which SPDK refuses to delete; a claim holds nothing against a
                        delete): the DN names it (code 4) and keeps its file, retries at every
                        syncup, and removes it once the hold is gone
  attach_silent_dn      a takeover whose new primary attaches its legs while one DN drops every
                        packet of its listener: the SyncupCntlr answers within the worker's bound,
                        the start uses the other legs, the term is served, only that DN's legs wait,
                        and they come back once the drops end
  group_cut_long        every leg of every group cut for 2, 8 and 20 s under the journaled load:
                        measured (the pause, whether the primary kept its lease or was deposed and
                        taken over); no acknowledged write lost
  metadata_damage       the slice store's super block damaged raw on every metadata leg (on the DNs'
                        disks) after a crash of the primary: the new primary's load fails,
                        STORE_LOAD_FAILED, no store made over it, the term not served; the bytes
                        restored: loaded, served, nothing lost
  volume_lost           a created volume's lvol deleted by hand: VOLUME_LOST on the primary and
                        after a takeover, never made again, the other volume served; the volume
                        deleted by the worker clears it
  handover_waits_served (open_questions.md A1) a planned handover asked while the primary's term is
                        not served yet waits for it (the HOLD only after its lease wait ended); a
                        primary that cannot serve within the bound (a lease longer than it) is taken
                        over instead, with no HOLD and no FLIP
  release_unserved      (open_questions.md A1) a HOLD sent to a primary whose term is not served:
                        its mirrors deleted, none stopped in order; the next primary's start is
                        unclean and waits a lease
  forced_start_once     a forced start whose call fails is tried once per group and term (the made
                        file), across syncups and an agent restart; the next term's confirmation
                        tries it again
  clone_agent_restart   the destination primary's agent killed in mid-hydration with dnv_tgt alive:
                        the host's load goes on without failure, the new agent's hydrator goes on
                        from the lvols' map (nothing hydrated twice) and the clone detaches with the
                        source's data
  dn_partition          a probe DN agent over a partition of a loop device (aio, 4096-byte sectors):
                        its size, its store made and loaded again; a partition of 512-byte sectors
                        refused without blk4k

Every case ends as the lab's cases do (flows.finish: every pool sound, the hosts off, everything
deleted, nothing left on any node), measures its pauses (logged as "pause_s=<s>", saved under
"pauses" in <case>/flow.json, never a gate) and keeps its figures in flow.json.
"""

import errno
import os
import subprocess
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import faults, faults_m6, flows, flows_m7, flows_m10, flows_m11, goagents, legflows
from . import loads, model, names, pbconv, world
from . import failover as fo
from . import rpc as lrpc
from . import sizes as sz
from . import status as lstatus
import common  # noqa: E402  (mirror/test/harness)
from common import TestFail, check, log  # noqa: E402

MiB = sz.MiB
BLOCK = sz.BLOCK_SIZE
POOL = 'p1'
POOL2 = 'p2'
VOL_MIB = 64
SMALL_MIB = 16
LOAD_IOS = 200                  # a load's IOs before a fault (it runs)
BACK_IOS = 100                  # a load's IOs after a fault (the host is back)
BACK_S = 120.0                  # their bound
IO_TIMEOUT_S = fo.IO_TIMEOUT_MS / 1000.0
LEGS_BACK_S = 300.0             # a leg re-added and filled (a compare may run)
SERVED_S = 120.0
SETTLE_S = 120.0
DEPOSED_S = 30.0                # a cut primary's own fence watch deposes it (lease + polls)
GRACE_S = flows.SWEEP_GRACE_S + flows.SWEEP_MARGIN_S
WORKER_CALL_S = 60.0            # the worker cancels a syncup call at 60 s
SILENT_S = 45.0                 # attach_silent_dn (a): how long the DN stays silent
SAMPLE_S = 0.02                 # hold_flip_handover's ANA sampler
CUTS_S = (2.0, 8.0, 20.0)       # group_cut_long (dnv's e2e react case: 1, 3, 8, 20 and 60 s)
PROBE_GRPC_OFFSET = 1100        # the probe agents' gRPC ports: their node's plus this
PROBE_CN_PORT = 4440            # a probe CN agent's listener port (it makes no listener)
PROBE_DISK_BYTES = 512 * MiB    # a probe DN agent's image (reply_codes)
PROBE_WAIT_S = 60.0
TMPFS_KIB = 1024                # store_full, reply_codes: the full local store's tmpfs
STALE_SB_OFFSET = 4096 + 64     # non_destructive_create (e): a byte inside superblock slot B
SB_SIGNATURE = b'SPDKBLOB'      # the blobstore super block's first bytes
DN_SIGNATURE_BYTES = 8
HANDOVER_LONG_LEASE_MS = 12000  # handover_waits_served (b): a lease longer than the A1 bound
CLONE_RESTART_SHARE = 4         # clone_agent_restart: the kill after a quarter is hydrated
PARTITION_BYTES = 1024 * MiB    # dn_partition: the loop device's image
REASON_DPR = 'RES_REASON_DATA_PLANE_RESTARTED'
REASON_LOST = 'RES_REASON_VOLUME_LOST'
REASON_NOT_ADOPTED = 'RES_REASON_VOLUME_NOT_ADOPTED'
REASON_LOAD_FAILED = 'RES_REASON_STORE_LOAD_FAILED'
MSG_MIRROR_CREATED = 'mirror created'           # the CN agent's record of a create (mirrors.go)
MSG_DN_REBUILD = 'dn rebuild after a data plane restart'
MSG_SAVE_FAILED = 'agent data plane instance save failed'
WHY_REMADE = 'never completed'                  # the create's why of a create made again
# the DN agent's store row when a formatted DN's load finds no valid store (dnagent store.go;
# the row's text is cut in its middle at the row-text cap, common.CutRowText: these words are
# in the head it keeps)
STORE_REFUSED = 'finds no valid store, and the node reported its store before'
STATE_RUNNING = 'MIRROR_STATE_RUNNING'
STATE_FROZEN = 'MIRROR_STATE_FROZEN'


# -- pure parts (lab/tests/unit/test_flows_go.py) -------------------------------------------------

def mirror_calls(recs, mirrors):
    """{mirror: [(method, params), ...]} of the dnv_mirror_create, dnv_mirror_start,
    dnv_mirror_stop and dnv_mirror_delete calls among an agent's "tgt rpc" records (faults.
    agent_rpcs' dicts) that name one of mirrors, in their order."""
    want = set(mirrors)
    out = {m: [] for m in mirrors}
    for rec in recs:
        meth = rec.get('method')
        if meth not in ('dnv_mirror_create', 'dnv_mirror_start', 'dnv_mirror_stop',
                        'dnv_mirror_delete'):
            continue
        prm = flows.rpc_params(rec)
        name = prm.get('name')
        if name in want:
            out[name].append((meth, prm))
    return out


def forced_starts(recs, mirror):
    """[(term, failed)] of the forced starts (dnv_mirror_start with force true) of mirror among
    an agent's "tgt rpc" records, in their order: the term each named and whether it failed."""
    out = []
    for rec in recs:
        if rec.get('method') != 'dnv_mirror_start':
            continue
        prm = flows.rpc_params(rec)
        if prm.get('name') != mirror or not prm.get('force'):
            continue
        out.append((int(prm.get('term') or 0), bool(rec.get('error'))))
    return out


def calls_naming(recs, method, needle):
    """The records of method among an agent's "tgt rpc" records whose params name needle (any
    string value equal to it, or holding it as a store/lvol alias part)."""
    out = []
    for rec in recs:
        if rec.get('method') != method:
            continue
        vals = [v for v in flows.rpc_params(rec).values() if isinstance(v, str)]
        if any(v == needle or v.endswith('/' + needle) or v.startswith(needle + '/')
               for v in vals):
            out.append(rec)
    return out


def ana_overlap_problems(samples):
    """hold_flip_handover's check of the ANA samples [(t, old state, new state)] (each sample
    reads the old primary's listener first, then the new one's: a sample never sees the old
    not optimized and the new not yet optimized unless the flip came first): no sample with no
    path optimized (a read that failed, 'error', proves nothing either way), and none with the
    old path not optimized before any sample saw the new one optimized. [] when they hold."""
    out = []
    seen_new = False
    for t, old, new in samples:
        if new == 'optimized':
            seen_new = True
        if 'error' in (old, new):
            continue
        if old != 'optimized' and new != 'optimized':
            out.append('%.3f: no path optimized (old %s, new %s)' % (t, old, new))
        elif old != 'optimized' and not seen_new:
            out.append('%.3f: the old path %s before the new one was optimized' % (t, old))
    return out[:10]


def ana_transitions(samples):
    """{'new_optimized': t, 'old_inaccessible': t, 'overlap_s': t(old inaccessible) - t(new
    optimized)} of the first sample of each, None where none was seen."""
    t_new = next((t for t, _o, n in samples if n == 'optimized'), None)
    t_old = next((t for t, o, _n in samples if o == 'inaccessible'), None)
    ov = None if t_new is None or t_old is None else round(t_old - t_new, 3)
    return {'new_optimized': t_new, 'old_inaccessible': t_old, 'overlap_s': ov}


def event_order_problems(events, first, then, term):
    """The CN agent's timeline events (faults.timeline_events' dicts) must hold event `first`
    of term before the first event `then` of term: [] when they do."""
    a = next((i for i, e in enumerate(events)
              if e.get('event') == first and int(e.get('term') or 0) == int(term)), None)
    b = next((i for i, e in enumerate(events)
              if e.get('event') == then and int(e.get('term') or 0) == int(term)), None)
    if a is None:
        return ['no %s event of term %d' % (first, term)]
    if b is None:
        return ['no %s event of term %d' % (then, term)]
    if b < a:
        return ['%s (term %d) before %s' % (then, term, first)]
    return []


def lease_wait_after_restart_problems(events, restart_mono, lease_ms, margin_ms, term, eps=0.05):
    """The state an agent restart loses: a primary's agent started again (at restart_mono
    or later, the lab's monotonic clock: failover.timeline_events' 'mono') before it served term
    waits a full lease plus the margin from its own receipt of the request: its lease_waited
    event of term at least lease + margin after restart_mono, and no lease_skipped. [] when it
    holds."""
    evs = [e for e in events if int(e.get('term') or 0) == int(term)]
    if any(e.get('event') == 'lease_skipped' for e in evs):
        return ['term %d: the lease wait was skipped after the restart' % term]
    lw = [e for e in evs if e.get('event') == 'lease_waited']
    if not lw:
        return ['term %d: no lease_waited event after the restart' % term]
    waited = lw[-1]['mono'] - restart_mono
    want = (lease_ms + margin_ms) / 1000.0
    if waited + eps < want:
        return ['term %d served %.3f s after the agent\'s restart, want at least %.3f (a full '
                'lease and the margin from its own receipt)' % (term, waited, want)]
    return []


def allow_reason(reason):
    """allow() of a settle: a row carrying reason (a ResReason name), and the reply's leftover
    row (code 4) the agent may add for it, so that the worker sends the request again."""
    def fn(row):
        return row.get('reason') == reason or (row.get('field') == 'agent_reply' and
                                               row.get('code') == goagents.CODE_LEFTOVER)
    return fn


def reason_rows(rows, reason, status=None):
    """The rows (goagents' row dicts) carrying reason (a ResReason name), of status if given."""
    return [x for x in rows if x.get('reason') == reason
            and (status is None or x.get('status') == status)]


def leftover_text(rows):
    """The text of the reply-code-4 rows (the agent's leftovers), '' when none."""
    return ' '.join(x.get('text') or '' for x in rows if x.get('code') == goagents.CODE_LEFTOVER)


def cut_outcome(mirrors):
    """'deposed' if a mirror (lstatus.mirrors' answer of the primary) is frozen or does not hold
    its lease, 'gone' if none is listed (its own fence watch tore them down), else 'kept'."""
    if not mirrors:
        return 'gone'
    for m in mirrors.values():
        if m.get('state') == 'frozen' or (m.get('lease') or {}).get('held') is False:
            return 'deposed'
    return 'kept'


def locate_extent(read_at, head, cluster_size, clusters, start=1):
    """The byte offset of the store cluster (an extent of a DN's disk) whose first len(head)
    bytes equal head (a side lvol's first bytes, read through dnv_tgt), read_at(offset, length)
    reading the disk; None when no cluster in [start, clusters) does. A thick side's first
    cluster: its later clusters follow it on a store that only grew."""
    for k in range(start, clusters):
        if read_at(k * cluster_size, len(head)) == head:
            return k * cluster_size
    return None


def xor_bytes(data, value=0xff, length=None):
    """data with its first length bytes (all by default) XORed with value."""
    n = len(data) if length is None else min(len(data), length)
    return bytes(b ^ value for b in data[:n]) + bytes(data[n:])


def pause_entry(stats):
    """The pause figures of a load's stats: {'pause_s', 'ok_pause_s', 'ios', 'write_failures',
    'read_failures'}."""
    st = stats or {}
    return {'pause_s': round((st.get('max_pause_ms') or 0) / 1000.0, 3),
            'ok_pause_s': round((st.get('max_ok_pause_ms') or 0) / 1000.0, 3),
            'ios': st.get('ios'), 'write_failures': st.get('write_failures'),
            'read_failures': st.get('read_failures')}


def probe_command(binary, role, sock, gaddr, addr, port, store, log_level, disk=None,
                  disk_kind='aio', blk4k=False, hold_dir=None):
    """A probe agent's command line (an agent no record names, beside a node's dnv_tgt), as
    world.World.agent_command makes a node's."""
    cmd = [binary, role]
    if role == 'dn':
        cmd += ['--disk', disk, '--disk-kind', disk_kind]
        if blk4k:
            cmd.append('--blk4k')
    cmd += ['--tgt-socket', sock, '--grpc-network', 'tcp', '--grpc-address', gaddr,
            '--tr-type', 'tcp', '--adr-fam', 'ipv4', '--tr-addr', addr, '--tr-svc-id', str(port),
            '--local-store', store, '--log-level', log_level]
    if role == 'cn' and hold_dir:
        cmd += ['--test-hold-dir', hold_dir]
    return cmd


def tmpfs_mount_cmd(path, kib=TMPFS_KIB):
    return ['mount', '-t', 'tmpfs', '-o', 'size=%dk,mode=0700' % int(kib), 'tmpfs', path]


def tmpfs_umount_cmd(path):
    return ['umount', '-l', path]


def sfdisk_script():
    """One partition over the whole loop device (a GPT), sfdisk's input."""
    return 'label: gpt\n,,L\n'


# -- a case's World --------------------------------------------------------------------------------

class Case:
    """A case's World, record, hosts, timers, its pool p1 and volume v1, and its results."""

    def __init__(self, w, name, kh=None, t=None):
        self.w = w
        self.r = w.record
        self.name = name
        self.kh = kh
        self.t = t
        self.sh = None
        self.p = None
        self.exp = None
        self.dn = None
        self.out = flows.Result()

    @property
    def A(self):
        """The CN of the pool's primary now."""
        return flows.prim_name(self.w, self.p)

    @property
    def B(self):
        """The CN of the pool's first standby."""
        return fo.other_cn(self.w, self.p)

    def pause(self, what, seconds, **extra):
        """A measured pause (logged and saved, never a gate)."""
        e = {'pause_s': round(float(seconds or 0.0), 3)}
        e.update(extra)
        self.out.setdefault('pauses', {})[what] = e
        log('%s: %s pause_s=%.3f%s', self.name, what, e['pause_s'],
            ''.join(' %s=%s' % (k, v) for k, v in sorted(extra.items())))
        return e

    def save(self):
        self.w.save_flow(**{self.name: self.out})


def setup(w, name, size_mib=VOL_MIB, export=True, kernel=False, prefill=None, cns=None,
          legs=None, dns=None):
    """The failover cases' start (the timer rule, the CNs' restrict_per_listener, the machines),
    pool p1 (prefill: create_pool's hook before its sides are provisioned; legs on the first
    legs DNs of dns), the host process, and with export volume v1 served to it (and to the
    kernel host with kernel). A Case."""
    kh = flows.kernel_host(w) if kernel else None
    t = fo.start_world(w, kh)
    c = Case(w, name, kh, t)
    flows.create_pool(w, POOL, prefill=prefill, cns=cns, legs=legs, dns=dns)
    c.p = w.record.pool(POOL)
    c.sh = flows.spdk_host(w)
    if export:
        c.exp = flows.export_volume(w, c.p, 'v1', size_mib)
        flows.attach_spdk(w, c.sh, c.exp)
        if kh is not None:
            flows.connect_kernel(w, kh, c.exp)
    return c


def start_load(c, name, exp=None, assume_zero=False):
    """The host process's journaled load over the whole of exp's namespace (default v1), running
    (LOAD_IOS done)."""
    exp = exp or c.exp
    ld = loads.SpdkLoad.for_world(c.w, exp.sp, exp.ss, exp.nsid, name=name,
                                  assume_zero=assume_zero)
    ld.start()
    loads.wait_progress(ld, LOAD_IOS, timeout=60.0)
    return ld


def end_load(c, ld, what, failures=False):
    """The load's IOs going again after the fault (BACK_IOS within BACK_S), then stopped: no
    violation, no failure (failures: failed IOs allowed, as the SPDK host's ANA transition
    timeout fails IO across a takeover), and its journal verified (no acknowledged write lost,
    nothing back in time). Its pause measured (Case.pause). The figures."""
    loads.wait_progress(ld, BACK_IOS, timeout=BACK_S)
    st = ld.stop()
    ld.assert_clean(allow_write_failures=failures, allow_read_failures=failures)
    res = ld.verify(record=True)
    e = pause_entry(st)
    e.update({k: (res or {}).get(k) for k in ('checked', 'lost', 'back_in_time', 'garbage')
              if k in (res or {})})
    c.pause(what, e.pop('pause_s'), **{k: v for k, v in e.items() if v is not None})
    return e


def record_pool(w, name, cns=None, dns=None, legs=None, lease_ms=None):
    """A pool in the record only (no syncup), with the lab's options (flows.create_pool's
    record part)."""
    a = w.args
    return w.record.create_pool(name, list(cns or w.cn_names()), dns=dns, legs=legs or a.legs,
                                data_size=a.data_mib * MiB, max_data_groups=a.max_data_groups,
                                ratio=a.md_ratio, slices=int(a.slices),
                                lease_ms=lease_ms or a.lease_ms, deadline_ms=a.deadline_ms,
                                hold_ms=a.hold_ms, cluster_size=sz.CLUSTER_SIZE)


def build_pool(w, name, what=None):
    """The rest of flows.create_pool for a pool the record holds: the DNs' syncups until its
    sides are reported ready, the CNs' until every group and store is read back made, then its
    term served. The seconds."""
    t0 = time.monotonic()
    what = what or 'pool %s' % name
    flows.sync_dns(w, what='DN converge (%s)' % what)
    r = w.record
    p = r.pool(name)
    bad = [names.hex16(lg.id) for _s, _g, lg in r.legs(p) if not lg.side.provisioned]
    check(not bad, '%s: sides of legs %s not reported ready' % (what, bad))
    flows.sync_cns(w, what='CN converge (%s)' % what, until=lambda: flows.made(w, name))
    flows.wait_served(w, name)
    return round(time.monotonic() - t0, 3)


def marks(w):
    return flows.marks(w)


def rpcs(w, node, since, methods=None):
    """node's agent's dnv_tgt calls since its log mark (faults.agent_rpcs)."""
    return faults.agent_rpcs(w, node, since, methods)


def write_methods(w, node, since):
    """The methods of node's agent's mutating dnv_tgt calls since its log mark."""
    return [x['method'] for x in rpcs(w, node, since)
            if not world.is_read_method(x.get('method') or '')]


def check_reads_only(w, node, since, what):
    made = write_methods(w, node, since)
    check(not made, '%s: %s issued %s (want reads only)' % (node, what, made))


def pool_mirrors(w, pool, cn_name):
    """Every group mirror's name of pool on CN cn_name."""
    r = w.record
    p = r.pool(pool)
    return [flows.mirror_name(w, p, g, cn_name) for _s, g in r.groups(p)]


def records_named(w, node, since, msg):
    """node's agent's log records whose msg is msg, since its log mark."""
    return [x for x in w.agent_records(node, since) if x.get('msg') == msg]


def stamp_of(reply):
    """The reply's ObsStamp, or None."""
    if 'obs_stamp' in reply.DESCRIPTOR.fields_by_name and reply.HasField('obs_stamp'):
        return reply.obs_stamp
    return None


def call(w, node, method, req):
    """One call to node's agent; the reply."""
    return goagents.client_of(w, node).call(method, req)


def refused(w, node, method, req, code, what):
    """req sent to node's agent must be refused with code, leave its local store byte-equal and
    make no dnv_tgt write. The reply's details."""
    before = flows.store_snapshot(w, node)
    m = w.agent_mark(node)
    rep = call(w, node, method, req)
    check(rep.agent_reply.code == code, '%s: %s with %s answered code %d (%s), want %d'
          % (node, method, what, rep.agent_reply.code, rep.agent_reply.details, code))
    check(flows.store_snapshot(w, node) == before, '%s: the refused %s (%s) changed its local '
          'store' % (node, method, what))
    check_reads_only(w, node, m, 'the refused %s (%s)' % (method, what))
    log('%s: %s with %s refused: code %d (%s)', node, method, what, code,
        rep.agent_reply.details)
    return rep.agent_reply.details


def wait_rows(fn, pred, timeout, what, every=1.0):
    """fn() (rows) again every `every` seconds until pred(rows); the rows. TestFail after
    timeout with the last rows."""
    t0 = time.monotonic()
    while True:
        rows = fn()
        if pred(rows):
            return rows
        if time.monotonic() - t0 >= timeout:
            raise TestFail('%s: not seen within %.0f s: %s' % (what, timeout,
                                                               flows.rows_text(rows)))
        time.sleep(every)


def fresh_reply(client, method, req, timeout=PROBE_WAIT_S, every=0.2):
    """The reply of a check stream (method CheckDn or CheckCn on client, a goagents.Client;
    req with show_info) whose observation was made after this call began: rounds (each starts a
    read when none runs) until a reply's ObsStamp.obs_time is after the first round's
    answer_time, both of the agent's own clock (goagents.fresh_cntlr_info's rule). GetDnInfo and
    GetCnInfo answer the latest observation, which may predate the state a check wants. TestFail
    after timeout with the last answer."""
    t0 = time.monotonic()
    begun = None
    last = None
    with client.stream(method) as st:
        while True:
            rep = st.round(req)
            stamp = stamp_of(rep)
            if begun is None:
                begun = goagents.stamp_seconds(stamp, 'answer_time')
            obs = goagents.stamp_seconds(stamp, 'obs_time')
            if begun is not None and obs is not None and obs > begun:
                return rep
            last = 'code %d (%s), observed %s' % (rep.agent_reply.code, rep.agent_reply.details,
                                                  obs)
            if time.monotonic() - t0 >= timeout:
                raise TestFail('%s: no observation after the call began within %.0f s (last: %s)'
                               % (method, timeout, last))
            time.sleep(every)


def run_cmd(argv, what):
    """A command of the lane machine (mount, losetup, ...): its stdout; TestFail when it
    fails."""
    res = subprocess.run(argv, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    check(res.returncode == 0, '%s: %s failed (%d): %s' % (what, ' '.join(argv), res.returncode,
                                                         res.stdout.strip()))
    return res.stdout


def tmpfs_store(w, folder, kib=TMPFS_KIB):
    """A small tmpfs mounted over folder (made if missing), unmounted (lazily) at the World's
    close. The folder."""
    w.require_test_vm()
    os.makedirs(folder, exist_ok=True)
    run_cmd(tmpfs_mount_cmd(folder, kib), 'a tmpfs local store')
    w.on_close(lambda: subprocess.run(tmpfs_umount_cmd(folder), stdout=subprocess.DEVNULL,
                                      stderr=subprocess.DEVNULL) and [],
               'umount %s' % folder)
    log('tmpfs of %d KiB over %s', kib, folder)
    return folder


BALLAST = '.lab-ballast'


def fill(folder):
    """Fill folder's file system with one file (BALLAST) until a write answers ENOSPC; the
    bytes written."""
    path = os.path.join(folder, BALLAST)
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
    n = 0
    try:
        for chunk in (64 * 1024, 4096, 512, 1):
            buf = b'\xa5' * chunk
            while True:
                try:
                    k = os.write(fd, buf)
                except OSError as e:
                    if e.errno != errno.ENOSPC:
                        raise
                    break
                n += k
                if k < chunk:
                    break
        os.fsync(fd)
    finally:
        os.close(fd)
    log('%s filled (%d bytes of ballast)', folder, n)
    return n


def unfill(folder):
    try:
        os.unlink(os.path.join(folder, BALLAST))
    except FileNotFoundError:
        pass
    log('%s freed', folder)


class Probe:
    """An agent no record names (a probe), beside node's dnv_tgt (or a socket given): its own
    gRPC port (PROBE_GRPC_OFFSET + k above the node's), local store and log under
    <case>/agents/probe-<label>. start() starts it; client is its goagents.Client; stop()."""

    def __init__(self, w, label, role, node, k=0, sock=None, disk=None, disk_kind='aio',
                 blk4k=False, port=None, store=None):
        self.w = w
        self.label = label
        self.role = role
        self.folder = os.path.join(w.dir, 'agents', 'probe-%s' % label)
        self.store = store or os.path.join(self.folder, 'store')
        os.makedirs(self.store, exist_ok=True)
        host = w.agent_addr(node).rsplit(':', 1)[0]
        self.gaddr = '%s:%d' % (host, w.grpc_port(node) + PROBE_GRPC_OFFSET + k)
        addr, nport = w.listen(node)
        hold = os.path.join(self.folder, 'hold') if role == 'cn' else None
        if hold:
            os.makedirs(hold, exist_ok=True)
        self.cmd = probe_command(world.AGENT_BIN, role, sock or w.sock(node), self.gaddr, addr,
                                 port or nport, self.store, w.args.agent_log_level, disk=disk,
                                 disk_kind=disk_kind, blk4k=blk4k, hold_dir=hold)
        self.log_path = os.path.join(self.folder, 'agent.log')
        self.proc = world.AgentProc('agent-probe-%s' % label, self.cmd, w.agent_env(node),
                                    self.log_path)
        self.client = None

    def start(self):
        self.proc.start()
        self.client = goagents.Client(self.gaddr)
        self.w.on_close(self.stop, 'probe %s: stop' % self.label)
        return self

    def mark(self):
        try:
            return os.path.getsize(self.log_path)
        except OSError:
            return 0

    def records(self, since=0):
        try:
            with open(self.log_path, 'rb') as f:
                f.seek(since)
                return world.log_records(f.read().decode(errors='replace'))
        except OSError:
            return []

    def writes(self, since=0):
        return world.tgt_writes(self.records(since))

    def call(self, method, req, timeout=10.0):
        return self.client.call(method, req, timeout=timeout)

    def wait(self, method, req, pred, timeout=PROBE_WAIT_S, what=''):
        """The probe's reply to req once pred(reply) holds (gRPC errors retried); TestFail at
        timeout with the last answer."""
        t0 = time.monotonic()
        last = None
        while True:
            check(self.proc.alive(), 'probe %s ended: %s' % (self.label, self.proc.exit_problem()
                                                            or 'no exit status'))
            try:
                rep = self.call(method, req)
                if pred(rep):
                    return rep
                last = rep
            except goagents.AgentCallError as e:
                last = e
            if time.monotonic() - t0 > timeout:
                raise TestFail('probe %s: %s %s: last answer %s' % (self.label, method,
                                                                    what, last))
            time.sleep(0.5)

    def stop(self):
        if self.client is not None:
            try:
                self.client.close()
            except Exception:  # noqa: BLE001
                pass
            self.client = None
        if self.proc.alive():
            self.proc.stop(world.AGENT_STOP_S)
        return []


def node_info(w, node):
    """GetDnInfo or GetCnInfo of node's agent; the reply."""
    r = w.record
    if w.role(node) == 'dn':
        return call(w, node, 'GetDnInfo', pbconv.get_dn_info(r, node))
    return call(w, node, 'GetCnInfo', pbconv.get_cn_info(r, node))


def start_time_of(reply):
    """ObsStamp.agent_start_time of a reply in seconds (the agent's clock), or None."""
    return goagents.stamp_seconds(stamp_of(reply), 'agent_start_time')


def restarted_flag(reply):
    st = stamp_of(reply)
    return None if st is None else bool(st.data_plane_restarted)


def all_restarted(replies):
    """True if the replies that carry a stamp (and some do) all say data_plane_restarted."""
    flags = [x for x in (restarted_flag(r) for r in replies) if x is not None]
    return bool(flags) and all(flags)


def wait_term(w, pool, cntlr, term, what, timeout=SERVED_S):
    """The cntlr reports term served (failover.cntlr_until: its SyncupCntlr again each round,
    its lease waiter may need it); the seconds. TestFail after timeout."""
    t0 = time.monotonic()
    try:
        fo.cntlr_until(w, pool, cntlr, lambda i: i.term_served == int(term), timeout, what)
    except TimeoutError as e:
        raise TestFail(str(e)) from None
    return round(time.monotonic() - t0, 3)


def idle_pass(w, what, allow=None):
    """One pass of every node's syncups (the DNs', then the CNs' primaries first): every row
    ok (allow()ed) and no dnv_tgt write in any agent's log since the pass began."""
    mk = marks(w)
    for n in w.dn_names():
        flows.check_rows(flows.converge_dn(w, n), '%s: %s' % (n, what), allow)
    for n in goagents.cn_order(w):
        flows.check_rows(flows.converge_cn(w, n), '%s: %s' % (n, what), allow)
    for n in flows.all_nodes(w):
        check_reads_only(w, n, mk[n], what)


def promote_pending(c, pool, to_cn, what):
    """A promotion of to_cn whose term is not served yet when this returns: the pool's primary
    made a standby first (its SyncupCntlr at the new term: the deposed teardown), the fence
    round of the new term, then the new primary's SyncupCntlr (it attaches, starts, loads, and
    answers with its lease wait pending). The new term."""
    w, r = c.w, c.r
    p = r.pool(pool)
    old_ct = r.primary(p)
    new_ct = r.cntlr(p, to_cn)
    t = r.promote(p, new_ct)
    faults.event(w, 'promote', term=t, node=to_cn, pool=p.name)
    goagents.sync_cntlr(w, p, old_ct)
    fr = goagents.fence_round(w, p)
    check(not fr.unconfirmed and not fr.failed, '%s: the fence round of term %d: unconfirmed '
          '%s, failed %s' % (what, t, [names.hex16(x) for x in fr.unconfirmed], fr.failed))
    goagents.sync_cntlr(w, p, new_ct)
    info = goagents.cntlr_info(w, p, new_ct)
    check(info is None or info.term_served != t, '%s: %s served term %d at once: the case needs '
          'its lease wait pending' % (what, to_cn, t))
    return t


# -- agent_restart (core) --------------------------------------------------------------------------

def agent_restart(w):
    """Every agent killed and started again with its dnv_tgt serving on; the lease wait of a
    primary whose agent restarts before it served (module docstring)."""
    c = setup(w, 'agent_restart')
    r, p = c.r, c.p
    relay = goagents.relay_of(w)
    out = c.out
    ld = start_load(c, 'restarts', assume_zero=True)
    flows_m7.create_snapshot(w, p, 'v1', 's1')
    # requests of the revision stored now, refused once a later one is stored (the revision gate
    # is the local store's, so it outlives the agent)
    d0 = w.dn_names()[0]
    lg = flows.legs_on(w, p, d0)[0]
    A, B = c.A, c.B
    stale = [(d0, 'SyncupDn', pbconv.syncup_dn(r, d0, relay)),
             (d0, 'SyncupSide', pbconv.syncup_side(r, p, lg.id, relay)),
             (A, 'SyncupCn', pbconv.syncup_cn(r, A)),
             (A, 'SyncupCntlr', pbconv.syncup_cntlr(r, p, r.primary(p), relay))]
    for n in w.dn_names():
        r.touch_dn(n)
    for n in w.cn_names():
        r.touch_cn(n)
    r.touch(p)
    flows.sync_dns(w, what='DN converge (new revisions)')
    flows.sync_cns(w, what='CN converge (new revisions)')
    # (a) every agent killed and started again, the DNs first, the primary last
    res = {}
    for n in list(w.dn_names()) + [B, A]:
        t_before = start_time_of(node_info(w, n))
        mk = w.agent_mark(n)
        s = w.restart_agent(n, kill=True)
        check_reads_only(w, n, mk, 'its start-up after a kill -9 over its local store')
        rep = node_info(w, n)
        t_after = start_time_of(rep)
        check(t_after is not None and (t_before is None or t_after > t_before),
              '%s: the agent start time %s after the restart, %s before' % (n, t_after, t_before))
        check(restarted_flag(rep) is False, '%s: data_plane_restarted after an agent restart '
              'alone' % n)
        res[n] = {'start_s': round(s, 3), 'mark': mk}
    idle_pass(w, 'the first converge after the agents\' restarts')
    served_s = flows.wait_served(w, p)
    evs = fo.pool_timeline(w, A, res[A]['mark'], p)
    waits = [e['event'] for e in evs if e['event'] in ('lease_waited', 'lease_skipped')]
    check(not waits, '%s served its term again with %s after its agent\'s restart (its term file '
          'says served: no new wait)' % (A, waits))
    refusals = {}
    for n, meth, req in stale:
        refusals['%s %s' % (n, meth)] = refused(w, n, meth, req, goagents.CODE_STALE_REVISION,
                                                'the revision stored before its restart')
    out['a'] = {'restarts': {n: x['start_s'] for n, x in res.items()}, 'served_s': served_s,
                'refusals': refusals, 'load': end_load(c, ld, '(a) the agents restarted')}
    # (b) the new primary's agent killed in its converge, before its lease wait began (held at
    # its gates_attached event, the step before the serve), then started again: it waits a full
    # lease and the margin from its own restart
    ld = start_load(c, 'lease')
    old, new = c.A, c.B
    new_ct = r.cntlr(p, new)
    faults.kill(w, old)
    t = r.promote(p, new_ct)
    faults.event(w, 'promote', term=t, node=new, pool=p.name)
    fr = goagents.fence_round(w, p)
    check(not fr.unconfirmed and not fr.failed, '(b) the fence round of term %d: %s %s'
          % (t, fr.unconfirmed, fr.failed))
    errs = []

    def push():
        try:
            goagents.push_cntlr(w, p, new_ct)
        except Exception as e:  # noqa: BLE001 - the agent dies under the call
            errs.append(e)
    hold = faults.EventHold(w, new, 'gates_attached', lambda: w.kill_agent(new), sp=p.id)
    hold.start()
    th = threading.Thread(target=push, name='agent-restart-push', daemon=True)
    th.start()
    hold.join(150.0)
    th.join(90.0)
    check(hold.reached is not None and hold.error is None, '(b) %s did not reach gates_attached '
          'of term %d, or its kill failed: %s' % (new, t, hold.error))
    mk = w.agent_mark(new)
    t_restart = time.monotonic()
    w.start_agent(new)
    flows.sync_cns(w, [new], what='(b) %s after its restart' % new,
                   allow=lambda x: x['status'] == 'pending')
    wait_term(w, p, new_ct, t, '(b) %s serves term %d after its restart' % (new, t))
    probs = lease_wait_after_restart_problems(fo.pool_timeline(w, new, mk, p), t_restart,
                                              p.lease_ms, relay.margin_ms, t)
    check(not probs, '(b) %s' % '; '.join(probs))
    fo.come_back(w, old)
    out['b'] = {'term': t, 'push_errors': [str(e) for e in errs],
                'load': end_load(c, ld, '(b) a takeover whose agent restarted', failures=True)}
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- data_plane_restart (core) ---------------------------------------------------------------------

def restart_tgt(w, name):
    """kill -9 of node name's dnv_tgt alone and its start again (World.restart_tgt), the flows'
    clients of every node of its machine dropped (their connections died with it); the
    seconds the start took."""
    s = w.restart_tgt(name, kill=True)
    for n in faults._machine_nodes(w, name):
        faults._forget_clients(w, n)
    return s


def cntlr_rows(w, pool, cntlr):
    """(Rows, reply) of one CheckCntlr round of the cntlr (a fresh stream)."""
    r = w.record
    p = r.pool(pool)
    ct = r.cntlr(p, cntlr)
    name = r.cn(ct.cn).name
    rep = goagents.client_of(w, name).check('CheckCntlr', pbconv.check_cntlr(r, p, ct))
    rows = goagents.Rows()
    rows.add_reply(rep, name)
    goagents.apply_cntlr_reply(r, goagents.relay_of(w), p, ct, rep)
    return rows, rep


def all_lost(rows):
    """Every row of a cntlr's reply an error with the reason DATA_PLANE_RESTARTED (and some)."""
    own = [x for x in rows if x.get('field') != 'agent_reply']
    return bool(own) and all(x['status'] == 'error' and x.get('reason') == REASON_DPR
                             for x in own)


def built_under(recs):
    """The calls of an agent's records that build a primary's stack (legs, mirrors, stores)."""
    return [x['method'] for x in recs if x.get('method') in (
        'bdev_nvme_attach_controller', 'dnv_mirror_start', 'dnv_mirror_create',
        'bdev_lvol_load_lvstore', 'bdev_lvol_create_lvstore', 'dnv_concat_create')]


def data_plane_restart(w):
    """dnv_tgt alone killed and started again on a DN, the standby's CN, the primary's CN
    (module docstring)."""
    c = setup(w, 'data_plane_restart')
    r, p = c.r, c.p
    out = c.out
    A, B = c.A, c.B
    flows.create_pool(w, POOL2, cns=[A])
    p2 = r.pool(POOL2)
    v2 = flows.create_volume(w, p2, 'v2', SMALL_MIB)
    seeds2 = flows_m10.write_pattern(w, p2, v2.id, range(0, SMALL_MIB, 3))
    # (a) a DN
    dname = w.dn_names()[-1]
    uuids = flows.side_uuids(w, dname)
    ld = start_load(c, 'dn', assume_zero=True)
    mk = w.agent_mark(dname)
    inst0 = (w.tgt_info.get(w.tgt_of(dname)) or {}).get('instance')
    s = restart_tgt(w, dname)
    check(w.tgt_info[w.tgt_of(dname)]['instance'] != inst0, '(a) %s: the same instance after '
          'its restart' % dname)

    def rebuilt(rows):
        return not flows.problem_rows(rows) and all_restarted(rows.replies)
    wait_rows(lambda: faults_m6.dn_rows(w, dname), rebuilt, SETTLE_S,
              '(a) %s rebuilt after its data plane restart, every reply saying so' % dname)
    check(records_named(w, dname, mk, MSG_DN_REBUILD), '(a) %s logged no rebuild' % dname)
    made = [x for x in write_methods(w, dname, mk)
            if x in ('bdev_lvol_create', 'bdev_lvol_create_lvstore')]
    check(not made, '(a) %s made again: %s' % (dname, made))
    check(flows.side_uuids(w, dname) == uuids, '(a) %s: other side lvols after the rebuild'
          % dname)
    tc = flows.clients(w)(dname)
    subs = lstatus.subsystems(tc)
    for pool in (p, p2):
        host = flows.fence_host(w, pool)
        for lg in flows.legs_on(w, pool, dname):
            probs = lstatus.dn_host_problems(subs.get(names.leg_nqn(r.cluster, pool.id, lg.id)),
                                             host)
            check(not probs, '(a) %s leg %s: %s' % (dname, names.hex16(lg.id), '; '.join(probs)))
    backs = {x.name: fo.legs_back(w, x, LEGS_BACK_S) for x in (p, p2)}
    out['a'] = {'restart_s': round(s, 3), 'legs_back': backs,
                'load': end_load(c, ld, '(a) a DN\'s data plane restarted')}
    # (b) the standby's CN
    ld = start_load(c, 'standby')
    s = restart_tgt(w, B)
    rows = flows.sync_cns(w, [B], what='(b) %s, a standby, after its data plane restart' % B)[B]
    check(all_restarted(rows.replies), '(b) a reply of %s does not say its data plane '
          'restarted' % B)
    out['b'] = {'restart_s': round(s, 3), 'load': end_load(c, ld, '(b) a standby\'s data plane '
                                                                  'restarted')}
    # (c) the primary's CN: its cntlrs of the old term lost, the pool taken over
    ld = start_load(c, 'primary')
    t_old = p.term
    mk = w.agent_mark(A)
    faults.event(w, 'fault', kind='data_plane_restart', node=A, pool=p.name)
    s = restart_tgt(w, A)
    for pool in (p, p2):
        # the worker's rounds: a check round (a read sees the new instance), and the request
        # sent again
        rows = wait_rows(lambda pool=pool: goagents.Rows().merge(cntlr_rows(w, pool, A)[0]).merge(
            goagents.sync_cntlr(w, pool, r.cntlr(pool, A))), all_lost, 60.0,
            '(c) %s: the rows of pool %s say DATA_PLANE_RESTARTED' % (A, pool.name))
    rows, rep = cntlr_rows(w, p, A)
    check(all_lost(rows) and restarted_flag(rep), '(c) %s after a SyncupCntlr at term %d: %s'
          % (A, t_old, flows.rows_text(rows)))
    built = built_under(rpcs(w, A, mk))
    check(not built, '(c) %s built under the term its data plane lost: %s' % (A, built))
    to = fo.takeover(w, p, to_cn=B, kill=False, what='(c) takeover of a lost primary')

    flows.sync_cns(w, [A], what='(c) %s a standby of %s at term %d' % (A, p.name, p.term),
                   allow=allow_reason(REASON_DPR))
    out['c'] = {'restart_s': round(s, 3), 'term': to.term, 'total_s': to.total_s,
                'lease_wait_s': to.lease_wait_s}
    c.pause('(c) the takeover of a lost primary', to.total_s)
    # (d) the pool with no other cntlr: the same cntlr promoted again under a new term
    mk = w.agent_mark(A)
    t2 = r.promote(p2, r.cntlr(p2, A))
    faults.event(w, 'promote', term=t2, node=A, pool=p2.name)
    fr = goagents.fence_round(w, p2)
    check(not fr.unconfirmed and not fr.failed, '(d) the fence round of %s at term %d: %s %s'
          % (p2.name, t2, fr.unconfirmed, fr.failed))
    flows.sync_cns(w, [A], what='(d) %s at term %d' % (p2.name, t2),
                   until=lambda: flows.made(w, p2))
    served = flows.wait_served(w, p2)
    mc = mirror_calls(rpcs(w, A, mk), pool_mirrors(w, p2, A))
    for m, calls in sorted(mc.items()):
        meths = [x[0] for x in calls]
        check('dnv_mirror_start' in meths and 'dnv_mirror_create' not in meths,
              '(d) %s: mirror %s: %s, want a start and no create' % (A, m, meths))
    got = {k: flows_m10.read_cn(w, p2, v2.id, k) for k in seeds2}
    check(got == seeds2, '(d) %s\'s volume after its re-promotion: %s, want %s'
          % (p2.name, got, seeds2))
    out['d'] = {'term': t2, 'served_s': served}
    out['c']['load'] = end_load(c, ld, '(c, d) a primary\'s data plane restarted', failures=True)
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- reply_codes (core) ----------------------------------------------------------------------------

RC_PROBE_DN = 0x5c5             # reply_codes: the probe DN agents' ids (no record names them)
RC_UNKNOWN = 0x7a7a             # an id no request named
RC_ORPHAN_SP, RC_ORPHAN_SIDE = 0xfff3, 0xfff2


def _applied(w, node, meth, req, what):
    rep = call(w, node, meth, req)
    check(rep.agent_reply.code == goagents.CODE_OK, '%s: %s (%s) answered code %d (%s), want 0'
          % (node, meth, what, rep.agent_reply.code, rep.agent_reply.details))
    return rep


def _probe_dn_request(w, near, dn_id, revision, formatted=False):
    S = pbconv.schema()
    d = w.record.dn(near)
    return S.SyncupDnRequest(cluster_id=w.c, dn_id=dn_id, revision=revision,
                             extent_size=goagents.relay_of(w).extent_size, formatted=formatted,
                             nvme_tr_conf=pbconv.tr_conf(d.addr, d.port))


def _drop_probe_store(w, near, dn_id):
    """The store and disk bdev a probe DN agent made beside near's dnv_tgt, deleted."""
    tc = flows.clients(w)(near)
    own = names.dn_store(w.c, dn_id)
    if tc.get_lvstore(own) is not None:
        tc.bdev_lvol_delete_lvstore(lvs_name=own)
    disk = names.disk_bdev(w.c, dn_id)
    if tc.get_bdev(disk) is not None:
        tc.bdev_aio_delete(disk)


def _codes_full(w, out):
    """Code 5: a probe DN agent whose local store (a tmpfs) is full."""
    S = pbconv.schema()
    near = w.dn_names()[1]
    label = 'full'
    store = tmpfs_store(w, os.path.join(w.dir, 'agents', 'probe-%s' % label, 'store'))
    img = w.ensure_image('probe-%s' % label, PROBE_DISK_BYTES)
    pr = Probe(w, label, 'dn', near, k=0, disk=img, store=store).start()
    try:
        pr.wait('GetDnSize', S.GetDnSizeRequest(cluster_id=w.c, dn_id=RC_PROBE_DN),
                lambda rep: True, what='(its start)')
        rep = pr.call('SyncupDn', _probe_dn_request(w, near, RC_PROBE_DN, 1), timeout=90.0)
        check(rep.agent_reply.code == goagents.CODE_OK, '5: the probe\'s first SyncupDn: code %d '
              '(%s)' % (rep.agent_reply.code, rep.agent_reply.details))
        fill(store)
        mk = pr.mark()
        rep = pr.call('SyncupDn', _probe_dn_request(w, near, RC_PROBE_DN, 2, True), timeout=90.0)
        check(rep.agent_reply.code == goagents.CODE_SAVE_FAILED and rep.revision == 1,
              '5: a SyncupDn on a full local store answered code %d revision %d (%s), want %d at '
              'revision 1' % (rep.agent_reply.code, rep.revision, rep.agent_reply.details,
                              goagents.CODE_SAVE_FAILED))
        check(not pr.writes(mk), '5: the refused SyncupDn wrote %s' % pr.writes(mk))
        info = fresh_reply(pr.client, 'CheckDn', S.CheckDnRequest(
            cluster_id=w.c, dn_id=RC_PROBE_DN, revision=1, show_info=True))
        ls = info.dn_info.local_store_info if info.HasField('dn_info') else None
        check(ls is not None and pbconv.enum_name('ResStatus', ls.status) == 'RES_STATUS_ERROR',
              '5: the local-store row of a read after a refused save: %s' % ls)
        out['5'] = rep.agent_reply.details
        unfill(store)
        rep = pr.call('SyncupDn', _probe_dn_request(w, near, RC_PROBE_DN, 2, True), timeout=90.0)
        check(rep.agent_reply.code == goagents.CODE_OK and rep.revision == 2, '5: freed, the '
              'SyncupDn answered code %d (%s)' % (rep.agent_reply.code, rep.agent_reply.details))
        info = fresh_reply(pr.client, 'CheckDn', S.CheckDnRequest(
            cluster_id=w.c, dn_id=RC_PROBE_DN, revision=2, show_info=True))
        ls = info.dn_info.local_store_info
        check(pbconv.enum_name('ResStatus', ls.status) == 'RES_STATUS_OK', '5: the local-store '
              'row of a read once a save held: %s' % ls)
    finally:
        pr.stop()
        _drop_probe_store(w, near, RC_PROBE_DN)


def _codes_starting(w, out):
    """Code 6: probe agents beside a dnv_tgt of the other role."""
    S = pbconv.schema()
    dn0, cn0 = w.dn_names()[0], w.cn_names()[0]
    # a CN agent beside a DN-role dnv_tgt
    pc = Probe(w, 'cn-on-dn', 'cn', cn0, k=5, sock=w.sock(dn0), port=PROBE_CN_PORT).start()
    try:
        pc.wait('GetCnSize', S.GetCnSizeRequest(cluster_id=w.c, cn_id=RC_UNKNOWN),
                lambda rep: True, what='(it serves gRPC)')
        rep = pc.wait('GetCnInfo', S.GetCnInfoRequest(cluster_id=w.c, cn_id=RC_UNKNOWN),
                      lambda x: x.agent_reply.code == goagents.CODE_STARTING, 30.0,
                      'code 6 beside a DN-role dnv_tgt')
        check(rep.agent_reply.details, '6: the starting code names no reason')
        rep2 = pc.call('SyncupCn', S.SyncupCnRequest(cluster_id=w.c, cn_id=RC_UNKNOWN,
                                                     revision=1))
        check(rep2.agent_reply.code == goagents.CODE_STARTING, '6: a SyncupCn to a CN agent that '
              'refuses its dnv_tgt answered code %d' % rep2.agent_reply.code)
        check(not pc.writes(), '6: the CN agent wrote to a DN-role dnv_tgt: %s' % pc.writes())
        out['6_cn'] = rep.agent_reply.details
    finally:
        pc.stop()
    # a DN agent beside a CN-role dnv_tgt
    img = w.ensure_image('probe-dn-on-cn', PROBE_DISK_BYTES)
    pd = Probe(w, 'dn-on-cn', 'dn', cn0, k=6, sock=w.sock(cn0), disk=img).start()
    try:
        def unavailable(e):
            return isinstance(e, goagents.AgentCallError) and e.code == 'UNAVAILABLE'
        t0 = time.monotonic()
        seen = None
        while time.monotonic() - t0 < 30.0 and seen is None:
            try:
                pd.call('GetDnSize', S.GetDnSizeRequest(cluster_id=w.c, dn_id=RC_PROBE_DN))
            except goagents.AgentCallError as e:
                if unavailable(e):
                    seen = e
            time.sleep(0.5)
        check(seen is not None, '6: GetDnSize of a DN agent beside a CN-role dnv_tgt never '
              'answered UNAVAILABLE (a call whose reply carries no code)')
        rep = pd.wait('GetDnInfo', S.GetDnInfoRequest(cluster_id=w.c, dn_id=RC_PROBE_DN),
                      lambda x: x.agent_reply.code == goagents.CODE_STARTING, 30.0,
                      'code 6 beside a CN-role dnv_tgt')
        check(not pd.writes(), '6: the DN agent wrote to a CN-role dnv_tgt: %s' % pd.writes())
        out['6_dn'] = {'size': seen.details, 'info': rep.agent_reply.details}
    finally:
        pd.stop()


def reply_codes(w):
    """Every AgentReply code (module docstring)."""
    c = setup(w, 'reply_codes')
    r, p = c.r, c.p
    relay = goagents.relay_of(w)
    out = c.out
    d0 = w.dn_names()[0]
    A = c.A
    lg = flows.legs_on(w, p, d0)[0]
    pct = r.primary(p)

    def reqs():
        return [(d0, 'SyncupDn', pbconv.syncup_dn(r, d0, relay)),
                (d0, 'SyncupSide', pbconv.syncup_side(r, p, lg.id, relay)),
                (A, 'SyncupCn', pbconv.syncup_cn(r, A)),
                (A, 'SyncupCntlr', pbconv.syncup_cntlr(r, p, pct, relay))]
    # 0: an equal revision applied again with nothing to do (no write); a higher one accepted
    mk = marks(w)
    for n, meth, req in reqs():
        _applied(w, n, meth, req, 'the stored revision again')
    for n in (d0, A):
        check_reads_only(w, n, mk[n], 'an equal revision applied again')
    r.touch_dn(d0)
    r.touch_cn(A)
    r.touch(p)
    for n, meth, req in reqs():
        _applied(w, n, meth, req, 'a higher revision')
    out['0'] = 'equal and higher revisions applied'
    # 1: a lower revision
    out['1'] = {}
    for n, meth, req in reqs():
        req.revision -= 1
        out['1'][meth] = refused(w, n, meth, req, goagents.CODE_STALE_REVISION,
                                 'a lower revision')
    # 2: an unknown object
    rq = pbconv.get_dn_info(r, d0)
    rq.dn_id = RC_UNKNOWN
    rep = call(w, d0, 'GetDnInfo', rq)
    check(rep.agent_reply.code == goagents.CODE_UNKNOWN_OBJECT, '2: GetDnInfo of an unknown DN: '
          'code %d' % rep.agent_reply.code)
    rq = pbconv.get_side_info(r, p, lg)
    rq.side_pointer.side_id = RC_UNKNOWN
    rep = call(w, d0, 'GetSideInfo', rq)
    check(rep.agent_reply.code == goagents.CODE_UNKNOWN_OBJECT, '2: GetSideInfo of an unknown '
          'side: code %d' % rep.agent_reply.code)
    rq = pbconv.get_cntlr_info(r, p, pct)
    rq.cntlr_pointer.cntlr_id = RC_UNKNOWN
    rep = call(w, A, 'GetCntlrInfo', rq)
    check(rep.agent_reply.code == goagents.CODE_UNKNOWN_OBJECT, '2: GetCntlrInfo of an unknown '
          'cntlr: code %d' % rep.agent_reply.code)
    rq = pbconv.syncup_side(r, p, lg.id, relay)
    rq.side_pointer.side_id = RC_UNKNOWN
    rq.side_pointer.leg_id = RC_UNKNOWN + 1
    out['2'] = refused(w, d0, 'SyncupSide', rq, goagents.CODE_UNKNOWN_OBJECT,
                       'a side its SyncupDn does not list')
    # 3: an invalid configuration
    out['3'] = {}
    rq = pbconv.syncup_dn(r, d0, relay)
    rq.extent_size = 0
    out['3']['SyncupDn'] = refused(w, d0, 'SyncupDn', rq, goagents.CODE_INVALID_CONF,
                                   'a zero extent size')
    rq = pbconv.syncup_side(r, p, lg.id, relay)
    rq.side_conf.fence.term = 0
    out['3']['SyncupSide'] = refused(w, d0, 'SyncupSide', rq, goagents.CODE_INVALID_CONF,
                                     'a fence of term 0')
    rq = pbconv.syncup_cntlr(r, p, pct, relay)
    rq.bdev_conf.lease_conf.margin_ms = 0
    out['3']['SyncupCntlr'] = refused(w, A, 'SyncupCntlr', rq, goagents.CODE_INVALID_CONF,
                                      'a zero lease margin')
    # 4: leftovers named, the request applied
    tc = flows.clients(w)(d0)
    own = names.dn_store(r.cluster, r.dn(d0).id)
    orphan = names.side_lvol(RC_ORPHAN_SP, RC_ORPHAN_SIDE)
    tc.bdev_lvol_create(orphan, 1, lvs_name=own, thin_provision=False)
    try:
        req = pbconv.syncup_dn(r, d0, relay)
        rep = call(w, d0, 'SyncupDn', req)
        check(rep.agent_reply.code == goagents.CODE_LEFTOVER and orphan in rep.agent_reply.details
              and rep.revision == req.revision and rep.HasField('dn_info'),
              '4: a SyncupDn with an orphan on the node answered code %d revision %d (%s), want '
              '%d naming %s, applied' % (rep.agent_reply.code, rep.revision,
                                         rep.agent_reply.details, goagents.CODE_LEFTOVER, orphan))
        check(goagents.applied(rep), '4: a leftover reply reads as not applied')
        out['4'] = rep.agent_reply.details
    finally:
        if '%s/%s' % (own, orphan) in lstatus.lvols(tc, own):
            tc.bdev_lvol_delete('%s/%s' % (own, orphan))
    # 5, 6: probes
    _codes_full(w, out)
    _codes_starting(w, out)
    # 7: a lower term
    rq = pbconv.syncup_cntlr(r, p, pct, relay)
    rq.revision += 1
    rq.term -= 1
    out['7'] = refused(w, A, 'SyncupCntlr', rq, goagents.CODE_STALE_TERM, 'a lower term')
    idle_pass(w, 'a converge after the refusals')
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- hold_flip_handover (core) ---------------------------------------------------------------------

class AnaSampler(threading.Thread):
    """Every SAMPLE_S, the ANA state of exp's namespace group at the old primary's listener,
    then at the new one's (clients of their own: a read of each node, actor test): samples
    [(lab monotonic time, old state, new state)]; a read that fails reads 'error', a listener
    or group not listed 'none'."""

    def __init__(self, w, exp, old, new, every=SAMPLE_S):
        threading.Thread.__init__(self, name='ana-sampler', daemon=True)
        self.w, self.exp, self.old, self.new, self.every = w, exp, old, new, every
        self.samples = []
        self._stop = threading.Event()
        self._cl = {n: w.client(n, actor=lrpc.TEST, log_reads=False) for n in (old, new)}

    def _state(self, name):
        addr, port = self.w.listen(name)
        try:
            st = lstatus.ana_states(lstatus.listeners(self._cl[name], self.exp.nqn), addr, port)
        except Exception:  # noqa: BLE001 - a read that failed is a sample too
            return 'error'
        if not st:
            return 'none'
        return st.get(int(self.exp.nsid), 'none')

    def run(self):
        while not self._stop.is_set():
            so = self._state(self.old)
            sn = self._state(self.new)
            self.samples.append((round(time.monotonic(), 4), so, sn))
            self._stop.wait(self.every)

    def finish(self):
        self._stop.set()
        self.join(10.0)
        for cl in self._cl.values():
            cl.close()
        return self.samples


def _checked_handover(c, what):
    """One planned handover of p1 from its primary to its standby (fo.handover: A1, HOLD,
    released, the fence round, the new primary served with its lease wait skipped, FLIP) with
    the ANA sampler and the checks of hold_flip_handover; its figures."""
    w, r, p = c.w, c.r, c.p
    old, new = c.A, c.B
    mk = w.agent_mark(old)
    samp = AnaSampler(w, c.exp, old, new)
    samp.start()
    try:
        res = fo.handover(w, p, to_cn=new, what=what)
    finally:
        samples = samp.finish()
    probs = ana_overlap_problems(samples)
    check(samples and not probs, '%s: the ANA states of the two paths: %s (%d samples)'
          % (what, '; '.join(probs) or 'no sample', len(samples)))
    tr = ana_transitions(samples)
    check(tr['new_optimized'] is not None and tr['old_inaccessible'] is not None,
          '%s: the sampler saw no flip: %s' % (what, tr))
    mc = mirror_calls(rpcs(w, old, mk), pool_mirrors(w, p, old))
    for m, calls in sorted(mc.items()):
        meths = [x[0] for x in calls]
        check('dnv_mirror_stop' in meths and 'dnv_mirror_delete' not in meths,
              '%s: the HOLD of %s at a served term: mirror %s %s, want stopped in order, never '
              'deleted' % (what, old, m, meths))
    probs = event_order_problems(fo.pool_timeline(w, old, mk, p), 'released', 'term', res.term)
    check(not probs, '%s: %s: %s (the HOLD runs at the new term on the old stack, the term '
          'written after released)' % (what, old, '; '.join(probs)))
    e = {'term': res.term, 'old': old, 'new': new, 'release_s': res.release_s,
         'settle_s': res.settle_s, 'flip_s': res.flip_s, 'total_s': res.total_s,
         'lease_wait_s': res.lease_wait_s, 'samples': len(samples), 'ana': tr}
    c.pause(what, res.total_s, release_s=res.release_s, overlap_s=tr['overlap_s'])
    return e


def hold_flip_handover(w):
    """Planned handovers A -> B -> A: HOLD at the higher term, no moment with every path
    inaccessible (module docstring)."""
    c = setup(w, 'hold_flip_handover')
    out = c.out
    ld = start_load(c, 'handover', assume_zero=True)
    out['ab'] = _checked_handover(c, 'handover A -> B')
    loads.wait_progress(ld, BACK_IOS, timeout=BACK_S)
    out['ba'] = _checked_handover(c, 'handover B -> A')
    out['load'] = end_load(c, ld, 'both handovers')
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- non_destructive_create (core) -----------------------------------------------------------------

NDC_CLUSTERS = (0, 2, 5, 9, 14)         # v2's clusters written (one block each)


def _ndc_unread(c, p2, md_leg):
    """(d): p2's first CN converge with every read of one metadata leg failing (the error bdev
    over its side): the metadata group neither started nor created, pending; then cleared."""
    w = c.w
    A = flows.prim_name(w, p2)
    faults_m6.inject(w, p2, md_leg, 'read', 'failure', 1000000)
    mk = w.agent_mark(A)
    try:
        rows = flows.converge_cn(w, A)
    finally:
        faults_m6.clear(w, p2, md_leg)
    md = flows.mirror_name(w, p2, p2.slices[0].md_group, A)
    pend = [x for x in rows if x['status'] == 'pending'
            and 'neither started nor created' in (x.get('text') or '')]
    check(pend, '(d) a superblock that could not be read: want the pending row "neither started '
          'nor created" of %s: %s' % (md, flows.rows_text(rows) or 'every row ok'))
    mc = mirror_calls(rpcs(w, A, mk), pool_mirrors(w, p2, A))
    check(not any(mc.values()), '(d) %s started or created a mirror of %s with a superblock '
          'unread: %s' % (A, p2.name, mc))
    return {'row': pend[0]['text']}


def _ndc_hold_and_kill(c, p2):
    """(e)'s and (a)'s fault: p2's mirrors created by its primary (held at its mirrors_started
    event, so that its reply never comes back and nothing is built on them), then the primary's
    machine killed. The mirrors it had made."""
    w, r = c.w, c.r
    A = flows.prim_name(w, p2)
    ct = r.primary(p2)
    errs = []

    def push():
        try:
            goagents.push_cntlr(w, p2, ct)
        except Exception as e:  # noqa: BLE001 - the machine dies under the call
            errs.append(e)
    w.hold(A, 'mirrors_started')
    th = threading.Thread(target=push, name='ndc-push', daemon=True)
    th.start()
    try:
        w.wait_reached(A, 'mirrors_started', sp=p2.id, timeout=120.0)
        cl = flows.clients(w)(A)
        made = sorted(m for m in pool_mirrors(w, p2, A) if cl.get_mirror(m) is not None)
        faults.kill(w, A)
    finally:
        w.unhold(A, 'mirrors_started')
    th.join(90.0)
    check(made, '(e) %s held at mirrors_started made no mirror of %s' % (A, p2.name))
    return made


def _ndc_lose_reports(c, vols):
    """(a)'s record: the reports of p1's groups, stores and volumes vols never reached it."""
    r, p = c.r, c.p
    for _s, g in r.groups(p):
        r.set_group_created(p, g.id, False)
    for s in p.slices:
        r.set_store_created(p, s.id, False)
    for v in vols:
        for s in p.slices:
            r.set_volume_created(p, v.id, s.id, False)


def _ndc_takeover_checks(c, new, mk, v2, v3):
    """(a)'s checks on the new primary's calls since its log mark mk."""
    w, r, p = c.w, c.r, c.p
    recs = rpcs(w, new, mk)
    for m, calls in sorted(mirror_calls(recs, pool_mirrors(w, p, new)).items()):
        meths = [x[0] for x in calls]
        check('dnv_mirror_create' not in meths and 'dnv_mirror_start' in meths,
              '(a) %s: mirror %s %s, want started and never created' % (new, m, meths))
    for s in p.slices:
        lvs = names.slice_store(r.cluster, p.id, s.id)
        made = calls_naming(recs, 'bdev_lvol_create_lvstore', lvs)
        check(not made, '(a) %s made store %s over the adopted one' % (new, lvs))
    for v in (v2, v3):
        lv = names.volume_lvol(v.id)
        bad = calls_naming(recs, 'bdev_lvol_create', lv) + calls_naming(recs, 'bdev_lvol_delete',
                                                                        lv)
        check(not bad, '(a) %s made or deleted volume %s: %s' % (new, v.name,
                                                                [x['method'] for x in bad]))
    check(flows.made(w, p), '(a) the groups and stores not read back made from %s' % new)
    v3 = r.volume(p, v3.id)
    check(model.Record.volume_created(v3), '(a) the empty volume %s not adopted' % v3.name)
    v2 = r.volume(p, v2.id)
    check(not model.Record.volume_created(v2), '(a) %s read back made: it holds data the record '
          'never said created' % v2.name)
    rows, _rep = cntlr_rows(w, p, new)
    na = [x for x in reason_rows(rows, REASON_NOT_ADOPTED, 'error') if v2.id in x.get('ids', ())]
    check(na, '(a) %s: no VOLUME_NOT_ADOPTED row of %s: %s' % (new, v2.name,
                                                             flows.rows_text(rows)))
    return na[0]['text']


def _ndc_remade(c, p2, md_leg, new):
    """(e): p2 promoted on CN new with one metadata leg reading no superblock (a byte of its
    slot B corrupted on its first read): the metadata group made again (a create that never
    completed), the data group started."""
    w, r = c.w, c.r
    ct = r.cntlr(p2, new)
    mk = w.agent_mark(new)
    faults_m6.inject(w, p2, md_leg, 'read', 'corrupt_data', 1, corrupt_offset=STALE_SB_OFFSET,
                     corrupt_value=0xff)
    t = r.promote(p2, ct)
    faults.event(w, 'promote', term=t, node=new, pool=p2.name)
    fr = goagents.fence_round(w, p2)
    check(not fr.unconfirmed and not fr.failed, '(e) the fence round of %s at term %d: %s %s'
          % (p2.name, t, fr.unconfirmed, fr.failed))
    try:
        goagents.sync_cntlr(w, p2, ct)
    finally:
        faults_m6.clear(w, p2, md_leg)
    flows.sync_cns(w, [new], what='(e) %s at term %d' % (p2.name, t),
                   until=lambda: flows.made(w, p2))
    flows.wait_served(w, p2)
    md = flows.mirror_name(w, p2, p2.slices[0].md_group, new)
    made = [x for x in records_named(w, new, mk, MSG_MIRROR_CREATED) if x.get('mirror') == md]
    check(made and WHY_REMADE in str(made[0].get('why') or ''), '(e) %s: mirror %s not made '
          'again as a create that never completed: %s' % (new, md, made))
    recs = rpcs(w, new, mk)
    data = [flows.mirror_name(w, p2, g, new) for g in p2.slices[0].data_groups]
    for m, calls in sorted(mirror_calls(recs, data).items()):
        meths = [x[0] for x in calls]
        check('dnv_mirror_start' in meths and 'dnv_mirror_create' not in meths,
              '(e) %s: data mirror %s %s, want started (its every leg carries the array)'
              % (new, m, meths))
    return {'term': t, 'why': made[0].get('why')}


def _ndc_dn_store(c, dname):
    """(c): DN dname killed, its store's super block damaged on its disk (the image), started:
    an error row, never a create; killed again, the bytes restored, started: loaded, the legs
    back."""
    w, r = c.w, c.r
    w.require_test_vm()
    path = w.image_path(dname)
    own = names.dn_store(r.cluster, r.dn(dname).id)
    uuids = flows.side_uuids(w, dname)
    faults.kill(w, dname)
    page = read_image(path, 0, BLOCK)
    check(page[:len(SB_SIGNATURE)] == SB_SIGNATURE, '(c) %s: the first block of %s holds no '
          'blobstore super block: %r' % (dname, path, page[:16]))
    write_image(path, 0, xor_bytes(page, 0xff, DN_SIGNATURE_BYTES))
    mk = w.agent_mark(dname)
    try:
        faults.restart(w, dname)
        rep = node_info(w, dname)
        rows = goagents.Rows()
        rows.add_reply(rep, dname)
        rows.merge(goagents.push_dn(w, dname)[0])
        lv = [x for x in rows.by_field('lvstore_info') if x['status'] == 'error']
        check(lv and STORE_REFUSED in (lv[-1].get('text') or ''), '(c) %s with a damaged '
              'store: want an error row of its store, never created over: %s'
              % (dname, flows.rows_text(rows) or 'every row ok'))
        made = calls_naming(rpcs(w, dname, mk), 'bdev_lvol_create_lvstore', own) + [
            x for x in rpcs(w, dname, mk) if x.get('method') == 'bdev_lvol_create_lvstore']
        check(not made, '(c) %s formatted its disk over a damaged store' % dname)
        text = lv[-1]['text']
    finally:
        faults.kill(w, dname)
        write_image(path, 0, page)
    faults.restart(w, dname)
    flows.sync_dns(w, [dname], what='(c) %s with its store back' % dname)
    check(flows.side_uuids(w, dname) == uuids, '(c) %s: other sides after the restore' % dname)
    return {'row': text}


def read_image(path, offset, length):
    """length bytes of a DN's image file at offset, read past the page cache."""
    fd = os.open(path, os.O_RDONLY)
    try:
        if hasattr(os, 'posix_fadvise'):
            os.posix_fadvise(fd, offset, length, os.POSIX_FADV_DONTNEED)
        return os.pread(fd, length, offset)
    finally:
        os.close(fd)


def write_image(path, offset, data):
    """data written into a DN's image file at offset, synced (its dnv_tgt reads it O_DIRECT)."""
    fd = os.open(path, os.O_RDWR)
    try:
        n = os.pwrite(fd, data, offset)
        check(n == len(data), 'a short write into %s: %d of %d' % (path, n, len(data)))
        os.fsync(fd)
        if hasattr(os, 'posix_fadvise'):
            os.posix_fadvise(fd, offset, len(data), os.POSIX_FADV_DONTNEED)
    finally:
        os.close(fd)


def non_destructive_create(w):
    """Creation never destroys (module docstring: parts a, d, e, c)."""
    c = setup(w, 'non_destructive_create')
    r, p = c.r, c.p
    out = c.out
    A, B = c.A, c.B
    v2 = flows.create_volume(w, p, 'v2', SMALL_MIB)
    seeds2 = flows_m10.write_pattern(w, p, v2.id, NDC_CLUSTERS)
    v3 = flows.create_volume(w, p, 'v3', SMALL_MIB)
    # p2, made by hand: its sides, one metadata side under an error bdev (the wrap file)
    p2 = record_pool(w, POOL2)
    md_leg = next(lg for lg in p2.slices[0].md_group.legs
                  if r.dn(lg.side.dn).name == w.dn_names()[-1])
    flows.sync_dns(w, provision=False, what='DN converge (%s, sides not provisioned)' % POOL2)
    faults_m6.wrap_sides(w, p2, [md_leg], 'error')
    flows.sync_dns(w, what='DN converge (%s)' % POOL2)
    out['d'] = _ndc_unread(c, p2, md_leg)
    ld = start_load(c, 'takeover', assume_zero=True)
    loads.wait_progress(ld, LOAD_IOS)
    out['e_made'] = _ndc_hold_and_kill(c, p2)
    # (a) the reports of p1's groups, store, v2 and v3 never reached the record; p2's neither
    _ndc_lose_reports(c, (v2, v3))
    check(not any(g.created for _s, g in r.groups(p2)), 'set-up: %s read back created' % POOL2)
    mk = w.agent_mark(B)

    to = fo.takeover(w, p, to_cn=B, kill=False, allow=allow_reason(REASON_NOT_ADOPTED),
                     what='(a) a takeover with the reports lost')
    out['a'] = {'term': to.term, 'total_s': to.total_s, 'lease_wait_s': to.lease_wait_s,
                'not_adopted': _ndc_takeover_checks(c, B, mk, v2, v3)}
    c.pause('(a) the takeover', to.total_s)
    for s in p.slices:
        r.set_volume_created(p, v2.id, s.id, True)
    flows.sync_cns(w, [B], what='(a) %s said created' % v2.name)
    got = {k: flows_m10.read_cn(w, p, v2.id, k) for k in seeds2}
    check(got == seeds2, '(a) %s after the takeover: %s, want %s' % (v2.name, got, seeds2))
    out['e'] = _ndc_remade(c, p2, md_leg, B)
    fo.come_back(w, A)
    out['a']['load'] = end_load(c, ld, '(a, e) the takeovers', failures=True)
    # (c) a DN's store damaged
    ld = start_load(c, 'dn_store')
    dname = w.dn_names()[-1]
    out['c'] = _ndc_dn_store(c, dname)
    out['c']['legs_back'] = {x.name: fo.legs_back(w, x, LEGS_BACK_S) for x in (p, r.pool(POOL2))}
    out['c']['load'] = end_load(c, ld, '(c) a DN with a damaged store')
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- shared_dn_process -----------------------------------------------------------------------------

SH_ORPHAN_SP, SH_ORPHAN_LEG, SH_ORPHAN_SIDE = 0xffe0, 0xffdf, 0xffde


def _shared_orphans(w, tc, dname, k):
    """An orphan side lvol in DN dname's store and an orphan leg subsystem whose only listener
    is dname's port (no namespace), made by hand on the shared process: {'lvol', 'nqn'}."""
    r = w.record
    d = r.dn(dname)
    own = names.dn_store(r.cluster, d.id)
    sp = SH_ORPHAN_SP - k
    lvol = names.side_lvol(sp, SH_ORPHAN_SIDE)
    nqn = names.leg_nqn(r.cluster, sp, SH_ORPHAN_LEG)
    tc.bdev_lvol_create(lvol, 1, lvs_name=own, thin_provision=False)
    tc.nvmf_create_subsystem(nqn, serial_number='labshared%d' % k, allow_any_host=False)
    tc.nvmf_subsystem_add_listener(nqn, d.addr, d.port)
    return {'lvol': lvol, 'alias': '%s/%s' % (own, lvol), 'nqn': nqn, 'store': own}


def _orphans_left(tc, o):
    """Which of orphan set o (_shared_orphans) the shared process still lists."""
    out = []
    if o['nqn'] in lstatus.subsystems(tc):
        out.append(o['nqn'])
    if o['alias'] in lstatus.lvols(tc, o['store']):
        out.append(o['alias'])
    return out


def shared_dn_process(w):
    """Three DN agents beside one DN dnv_tgt (module docstring)."""
    c = setup(w, 'shared_dn_process')
    r, p = c.r, c.p
    out = c.out
    dns_ = list(w.dn_names())
    proc = w.tgt_of(dns_[0])
    check(all(w.tgt_of(n) == proc for n in dns_), 'set-up: the DN agents do not share %s\'s '
          'dnv_tgt (--dn-shared)' % proc)
    tc = flows.clients(w)(proc)
    # (a) each agent its own store on its own disk, each leg exported on its own DN's listener
    stores = lstatus.lvstores(tc)
    subs = lstatus.subsystems(tc)
    for n in dns_:
        d = r.dn(n)
        own = names.dn_store(r.cluster, d.id)
        st = stores.get(own) or {}
        check(st.get('base_bdev') == names.disk_bdev(r.cluster, d.id), '(a) %s: store %s on %s, '
              'want its own disk %s' % (n, own, st.get('base_bdev'),
                                        names.disk_bdev(r.cluster, d.id)))
        for lg in flows.legs_on(w, p, n):
            sub = subs.get(names.leg_nqn(r.cluster, p.id, lg.id)) or {}
            ls = sub.get('listen_addresses') or []
            check(len(ls) == 1 and flows.has_listener(sub, d.addr, d.port), '(a) %s leg %s: '
                  'listeners %s, want its own %s:%d only' % (n, names.hex16(lg.id), ls, d.addr,
                                                           d.port))
    # (b) each sweep names and removes its own orphans only
    who = dns_[1:3]
    orphans = {n: _shared_orphans(w, tc, n, k) for k, n in enumerate(who)}
    t0 = time.monotonic()
    named = {}
    try:
        for n in dns_:
            left = leftover_text(flows.converge_dn(w, n))
            for m, o in orphans.items():
                has = [x for x in (o['lvol'], o['nqn']) if x in left]
                want = 2 if m == n else 0
                check(len(has) == want, '(b) %s\'s first sweep names %s of %s\'s orphans, want '
                      '%s: %s' % (n, has, m, 'both' if want else 'none', left or 'nothing'))
            named[n] = left
        time.sleep(max(0.0, GRACE_S - (time.monotonic() - t0)))
        first, second = who
        flows.sync_dns(w, [first], what='(b) %s\'s sweep past the grace' % first)
        check(not _orphans_left(tc, orphans[first]), '(b) %s\'s orphans outlived its sweep: %s'
              % (first, _orphans_left(tc, orphans[first])))
        check(len(_orphans_left(tc, orphans[second])) == 2, '(b) %s\'s sweep removed %s\'s '
              'orphans' % (first, second))
        flows.sync_dns(w, [second], what='(b) %s\'s sweep past the grace' % second)
        check(not _orphans_left(tc, orphans[second]), '(b) %s\'s orphans outlived its sweep'
              % second)
    finally:
        for o in orphans.values():
            for x in _orphans_left(tc, o):
                if x == o['nqn']:
                    tc.nvmf_delete_subsystem(x)
                else:
                    tc.bdev_lvol_delete(x)
    out['b'] = {'named': named}
    # (c) one agent killed and started again: the others' objects untouched
    ld = start_load(c, 'shared', assume_zero=True)
    n = who[0]
    others = [x for x in dns_ if x != n]
    for lose in (False, True):
        what = '(c) %s restarted%s' % (n, ' with its local store lost' if lose else '')
        mk = marks(w)
        w.kill_agent(n)
        if lose:
            w.lose_node_files(n)
        w.start_agent(n)
        for x in others:
            check_reads_only(w, x, mk[x], '%s: the other agent' % what)
        if lose:
            rep = node_info(w, n)
            check(rep.agent_reply.code == goagents.CODE_UNKNOWN_OBJECT, '%s: GetDnInfo before any '
                  'syncup answers code %d, want 2' % (what, rep.agent_reply.code))
        check_reads_only(w, n, mk[n], '%s: its start-up pass' % what)
        flows.sync_dns(w, what=what)
        for x in others:
            check_reads_only(w, x, mk[x], '%s: the other agent after the syncups' % what)
        fo.legs_back(w, p, LEGS_BACK_S)
    out['c'] = {'load': end_load(c, ld, '(c) a shared DN agent restarted')}
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


shared_dn_process.world_needs = {'dn_shared': True}


# -- store_full ------------------------------------------------------------------------------------

def _local_store_row(w, node):
    """The local-store row of node's agent from a read made after this call began (fresh_reply
    of CheckDn or CheckCn: a read probes a refused store, so its row is current): a row dict,
    or None."""
    r = w.record
    cl = goagents.client_of(w, node)
    if w.role(node) == 'dn':
        rep = fresh_reply(cl, 'CheckDn', pbconv.check_dn(r, node))
    else:
        rep = fresh_reply(cl, 'CheckCn', pbconv.check_cn(r, node))
    rows = goagents.Rows()
    rows.add_reply(rep, node)
    got = rows.by_field('local_store_info')
    return got[0] if got else None


def store_full(w):
    """A DN agent's full local store (module docstring)."""
    dname = 'dn3'
    folder = tmpfs_store(w, w.agent_store_dir(dname))
    c = setup(w, 'store_full')
    r, p = c.r, c.p
    relay = goagents.relay_of(w)
    out = c.out
    ld = start_load(c, 'served', assume_zero=True)
    # refuse: a new pool's SyncupDn on the full DN; its sides unknown there
    out['ballast'] = fill(folder)
    p2 = record_pool(w, POOL2)
    # the record's DN revision counts the DN's own changes, not its side list: a new one, so
    # that the refusal shows as an answer below the request's revision
    r.touch_dn(dname)
    before = flows.store_snapshot(w, dname)
    mk = w.agent_mark(dname)
    req = pbconv.syncup_dn(r, dname, relay)
    rep = call(w, dname, 'SyncupDn', req)
    check(rep.agent_reply.code == goagents.CODE_SAVE_FAILED and rep.revision < req.revision,
          'refuse: a SyncupDn naming %s\'s sides on a full local store answered code %d at '
          'revision %d (%s), want %d below %d' % (POOL2, rep.agent_reply.code, rep.revision,
                                                  rep.agent_reply.details,
                                                  goagents.CODE_SAVE_FAILED, req.revision))
    lg2 = flows.legs_on(w, p2, dname)[0]
    rep2 = call(w, dname, 'SyncupSide', pbconv.syncup_side(r, p2, lg2.id, relay))
    check(rep2.agent_reply.code == goagents.CODE_UNKNOWN_OBJECT, 'unknown: a SyncupSide of %s '
          'after the refused SyncupDn answered code %d (%s), want 2'
          % (POOL2, rep2.agent_reply.code, rep2.agent_reply.details))
    check_reads_only(w, dname, mk, 'the refused requests')
    check(flows.store_snapshot(w, dname) == before, 'the refused requests changed %s\'s local '
          'store' % dname)
    row = _local_store_row(w, dname)
    check(row is not None and row['status'] == 'error', 'the local-store row after a refused '
          'save: %s' % row)
    out['refuse'] = {'details': rep.agent_reply.details, 'row': row['text']}
    loads.wait_progress(ld, BACK_IOS, timeout=BACK_S)
    # freed: accepted, the new pool built
    unfill(folder)
    out['p2_s'] = build_pool(w, POOL2, 'pool %s once %s\'s store is freed' % (POOL2, dname))
    row = wait_rows(lambda: [_local_store_row(w, dname) or {'status': 'missing', 'text': ''}],
                    lambda rs: rs[0]['status'] == 'ok', 30.0,
                    'the local-store row of %s once a save held' % dname)
    out['freed_row'] = row[0]['text']
    # full again across a restart of the agent: it serves its sides
    fill(folder)
    mk = w.agent_mark(dname)
    out['restart_s'] = round(w.restart_agent(dname, kill=True), 3)
    check_reads_only(w, dname, mk, 'its start-up over a full local store')
    for x in (p, r.pool(POOL2)):
        for lg in flows.legs_on(w, x, dname):
            si = goagents.get_side_info(w, x, lg)
            check(si.agent_reply.code == goagents.CODE_OK and si.side_info.ready,
                  'restart: %s side of leg %s after the restart: code %d, ready %s'
                  % (dname, names.hex16(lg.id), si.agent_reply.code,
                     si.HasField('side_info') and si.side_info.ready))
    row = wait_rows(lambda: [_local_store_row(w, dname) or {'status': 'missing', 'text': ''}],
                    lambda rs: rs[0]['status'] == 'error', 120.0,
                    'the local-store row of %s full after its restart (its store test)' % dname)
    out['restart_row'] = row[0]['text']
    fo.legs_back(w, p, LEGS_BACK_S)
    unfill(folder)
    out['load'] = end_load(c, ld, 'a full local store')
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- dn_disk_error ---------------------------------------------------------------------------------

def _failed_legs(info, gids):
    """The leg ids a primary's typed info shows in a slot that is not healthy (out, failing,
    filling, ...)."""
    cnt = fo.slot_counts(info, gids)
    out = set()
    for k in ('out', 'filling', 'other'):
        for ids in cnt[k].values():
            out.update(ids)
    return out


def _slot_failures(info, gids, legs):
    """{leg hex: failure reason name} of the slots of legs in a primary's typed info."""
    out = {}
    for gid in gids:
        mi = info.grp_id_to_mirror_info[gid] if gid in info.grp_id_to_mirror_info else None
        if mi is None:
            continue
        for s in mi.slot_list:
            if s.leg_id in legs:
                out[names.hex16(s.leg_id)] = pbconv.enum_name('LegFailReason', s.failure.reason) \
                    if s.HasField('failure') else None
    return out


def _disk_fault(c, ee, io_type, num, what):
    """io_type failures injected under the DN's store (num of them), until a leg of that DN
    is not healthy on the primary; then cleared and the legs back. The failed legs and their
    failure reasons."""
    w, r, p = c.w, c.r, c.p
    dname = c.dn
    tc = flows.clients(w)(dname)
    gids = [g.id for _s, g in r.groups(p)]
    mine = {lg.id for lg in flows.legs_on(w, p, dname)}
    tc.call('bdev_error_inject_error', faults_m6.inject_params(ee, io_type, 'failure', num))
    faults.event(w, 'inject', node=dname, bdev=ee, io_type=io_type, num=num)
    try:
        info = fo.cntlr_until(w, p, r.primary(p), lambda i: bool(_failed_legs(i, gids) & mine),
                              120.0, '%s: a leg of %s failed by its disk' % (what, dname))
    except TimeoutError as e:
        raise TestFail(str(e)) from None
    finally:
        tc.call('bdev_error_inject_error', faults_m6.inject_params(ee, 'clear', 'failure', 0))
    bad = _failed_legs(info, gids)
    others = sorted(names.hex16(x) for x in bad - mine)
    check(not others, '%s: legs of other DNs failed: %s' % (what, others))
    st = flows.clients(w)(dname).bdev_get_iostat(ee)
    errs = ((st.get('bdevs') or [{}])[0] if isinstance(st, dict) else {}).get('io_error') or {}
    fails = _slot_failures(info, gids, bad)
    back = fo.legs_back(w, p, LEGS_BACK_S)
    return {'failed': fails, 'io_error': errs, 'back_s': back.get('s')}


def dn_disk_error(w):
    """An error bdev under a DN's disk (module docstring)."""
    dname = 'dn3'
    w.set_wraps(dname, {'disk': {'kind': 'error'}})
    c = setup(w, 'dn_disk_error')
    c.dn = dname
    r = c.r
    out = c.out
    d = r.dn(dname)
    disk = names.disk_bdev(r.cluster, d.id)
    ee = faults.error_bdev_name(disk)
    own = names.dn_store(r.cluster, d.id)
    st = flows.clients(w)(dname).get_lvstore(own) or {}
    check(st.get('base_bdev') == ee, 'set-up: %s\'s store on %s, want the test wrapper %s'
          % (dname, st.get('base_bdev'), ee))
    ld = start_load(c, 'disk', assume_zero=True)
    out['reads'] = _disk_fault(c, ee, 'read', 1000000, '(a) read failures')
    loads.wait_progress(ld, BACK_IOS, timeout=BACK_S)
    out['writes'] = _disk_fault(c, ee, 'write', 1, '(b) a write failure')
    rep = call(w, dname, 'GetDnInfo', _dn_info_io(r, dname))
    io = rep.disk_io_stat if rep.HasField('disk_io_stat') else None
    check(io is not None and not io.read_error and io.num_read_ops > 0, 'the disk counters of %s '
          '(GetDnInfo read_io_stats): %s' % (dname, io))
    out['disk_io'] = {'reads': io.num_read_ops, 'writes': io.num_write_ops}
    out['load'] = end_load(c, ld, 'disk errors under a DN')
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


def _dn_info_io(r, dname):
    req = pbconv.get_dn_info(r, dname)
    req.read_io_stats = True
    return req


# -- dn_side_held ----------------------------------------------------------------------------------

PIN_CLONES = ('lab-pin-a', 'lab-pin-b')     # dn_side_held: the clones that hold the side


def pin_side(w, dname, alias):
    """Side lvol alias on DN dname held against bdev_lvol_delete the way the data plane holds
    an lvol: made read-only and cloned twice by hand (vbdev_lvol_destroy refuses an lvol with
    more than one clone, -EPERM). A claim (a passthru over it) holds nothing: the delete's
    unregister removes the claimer. The clones' aliases."""
    tc = flows.clients(w)(dname)
    store = alias.split('/')[0]
    tc.call('bdev_lvol_set_read_only', {'name': alias})
    out = []
    for n in PIN_CLONES:
        tc.call('bdev_lvol_clone', {'snapshot_name': alias, 'clone_name': n})
        out.append('%s/%s' % (store, n))
    faults.event(w, 'pin_side', node=dname, side=alias, clones=out)
    return out


def unpin_side(w, dname, clones):
    """The clones of pin_side deleted (gone already is fine)."""
    tc = flows.clients(w)(dname)
    for n in clones:
        try:
            tc.bdev_lvol_delete(n)
        except lrpc.RpcError as e:
            if not lrpc.is_not_found(e):
                raise
    faults.event(w, 'unpin_side', node=dname, clones=list(clones))


def dn_side_held(w):
    """A claimed side lvol during a teardown (module docstring)."""
    c = setup(w, 'dn_side_held', export=False)
    r, p = c.r, c.p
    out = c.out
    dname = w.dn_names()[-1]
    d = r.dn(dname)
    lg = flows.legs_on(w, p, dname)[0]
    alias = names.side_alias(r.cluster, d.id, p.id, lg.side.id)
    fo.set_level(w, p, 'no_side')
    tc = flows.clients(w)(dname)
    check(names.leg_nqn(r.cluster, p.id, lg.id) not in lstatus.subsystems(tc),
          'set-up: %s still exports leg %s at no_side' % (dname, names.hex16(lg.id)))
    hold = pin_side(w, dname, alias)
    try:
        files0 = [f for f in w.agent_store_files(dname) if f.startswith('side-')]
        r.delete_pool(p)
        flows.sync_cns(w, what='CN converge (pool deleted)')
        others = [n for n in w.dn_names() if n != dname]
        flows.sync_dns(w, others, what='DN converge (pool deleted)')
        tries = []
        for i in range(3):
            mk = w.agent_mark(dname)
            rows = goagents.push_dn(w, dname)[0]
            left = leftover_text(rows)
            check(alias in left, 'held: %s\'s syncup %d after the delete does not name the held '
                  'side %s: %s' % (dname, i, alias, flows.rows_text(rows) or 'every row ok'))
            tried = calls_naming(rpcs(w, dname, mk), 'bdev_lvol_delete', alias)
            check(tried and all(x.get('error') for x in tried), 'held: syncup %d tried no delete '
                  'of %s, or it was answered: %s' % (i, alias, tried))
            tries.append(len(tried))
            time.sleep(1.0)
        check(alias in lstatus.aliases(tc), 'held: the claimed side %s is gone' % alias)
        files1 = [f for f in w.agent_store_files(dname) if f.startswith('side-')]
        check(files1 and set(files1) <= set(files0), 'held: %s\'s side file of the held side '
              'went with the side still there: %s (had %s)' % (dname, files1, files0))
        out['held'] = {'tries': tries, 'left': left, 'files': files1}
    finally:
        unpin_side(w, dname, hold)
    flows.sync_dns(w, [dname], what='DN converge (the hold gone)')
    check(alias not in lstatus.aliases(tc), 'released: %s still lists %s' % (dname, alias))
    files2 = [f for f in w.agent_store_files(dname) if f.startswith('side-')]
    check(not files2, 'released: side files left on %s: %s' % (dname, files2))
    lstatus.assert_nothing_left(w)
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- attach_silent_dn ------------------------------------------------------------------------------

def _timed_syncups(w, pool, cntlr, n, what):
    """n SyncupCntlr of the cntlr, each answered within the worker's bound (WORKER_CALL_S); the
    seconds each took and the last rows."""
    out = []
    rows = None
    for _ in range(n):
        t0 = time.monotonic()
        try:
            rows = goagents.sync_cntlr(w, pool, cntlr)
        except goagents.AgentCallError as e:
            raise TestFail('%s: a SyncupCntlr did not answer: %s' % (what, e)) from None
        s = time.monotonic() - t0
        check(s < WORKER_CALL_S, '%s: a SyncupCntlr took %.1f s, past the worker\'s %d s'
              % (what, s, WORKER_CALL_S))
        out.append(round(s, 3))
        time.sleep(1.0)
    return out, rows


def _attach_records(w, node, since, ctrlrs):
    """node's agent's bdev_nvme_attach_controller calls of the controllers ctrlrs since its log
    mark: [(name, ms, error)]."""
    out = []
    for x in rpcs(w, node, since, ['bdev_nvme_attach_controller']):
        name = flows.rpc_params(x).get('name')
        if name in ctrlrs:
            out.append((name, x.get('ms'), (x.get('error') or {}).get('message')))
    return out


def attach_silent_dn(w):
    """A DN silent to new connections when a leg attaches (module docstring)."""
    c = setup(w, 'attach_silent_dn')
    r, p = c.r, c.p
    out = c.out
    dname = w.dn_names()[-1]
    mine = {lg.id for lg in flows.legs_on(w, p, dname)}
    gids = [g.id for _s, g in r.groups(p)]
    ld = start_load(c, 'silent', assume_zero=True)
    # (a) the primary's legs of that DN lost and their controllers gone (ctrlr_loss), then
    # attached again by its agent while the DN drops every packet of its listener
    A = c.A
    ctrlrs = {names.leg_ctrlr(r.cluster, r.cn(A).id, p.id, x) for x in mine}
    mk = w.agent_mark(A)
    t_drop = faults_m6.drop_dn(w, dname)
    try:
        fo.cntlr_until(w, p, r.primary(p), lambda i: mine <= _failed_legs(i, gids), 60.0,
                       '(a) the legs of %s out' % dname)
        cl = flows.clients(w)(A)
        took = []
        while time.monotonic() < t_drop + SILENT_S:
            took += _timed_syncups(w, p, r.primary(p), 1, '(a) %s silent' % dname)[0]
        left = sorted(set(lstatus.nvme_controllers(cl)) & ctrlrs)
        info = goagents.cntlr_info(w, p, r.primary(p))
        check(info is not None and info.term_served == p.term, '(a) %s stopped serving term %d '
              'while one DN is silent' % (A, p.term))
        bad = _failed_legs(info, gids) - mine
        check(not bad, '(a) legs of other DNs not healthy: %s' % sorted(names.hex16(x)
                                                                       for x in bad))
        loads.wait_progress(ld, BACK_IOS, timeout=BACK_S)
        out['a'] = {'syncup_s': took, 'attaches': _attach_records(w, A, mk, ctrlrs),
                    'ctrlrs_left': left, 'silent_s': round(time.monotonic() - t_drop, 3)}
    finally:
        faults_m6.restore(w)
    out['a']['back'] = fo.legs_back(w, p, LEGS_BACK_S)
    out['a']['load'] = end_load(c, ld, '(a) a silent DN under a running primary')
    # (b) a takeover while that DN is silent and its legs are out: the new primary starts from
    # the legs the newest superblock calls healthy, serves, and only that DN's legs wait
    ld = start_load(c, 'takeover')
    t_drop = faults_m6.drop_dn(w, dname)
    try:
        fo.cntlr_until(w, p, r.primary(p), lambda i: mine <= _failed_legs(i, gids), 60.0,
                       '(b) the legs of %s out before the takeover' % dname)
        old, new = c.A, c.B
        new_ct = r.cntlr(p, new)
        mk = w.agent_mark(new)
        faults.kill(w, old)
        t = r.promote(p, new_ct)
        faults.event(w, 'promote', term=t, node=new, pool=p.name)
        fr = goagents.fence_round(w, p)
        check(not fr.failed, '(b) the fence round of term %d: %s' % (t, fr.failed))
        took, rows = _timed_syncups(w, p, new_ct, 2, '(b) the new primary, %s silent' % dname)
        served = wait_term(w, p, new_ct, t, '(b) %s serves term %d with %s silent'
                           % (new, t, dname))
        info = goagents.cntlr_info(w, p, new_ct)
        bad = _failed_legs(info, gids) - mine
        check(not bad, '(b) legs of other DNs not healthy on %s: %s'
              % (new, sorted(names.hex16(x) for x in bad)))
        nctrl = {names.leg_ctrlr(r.cluster, r.cn(new).id, p.id, x) for x in mine}
        out['b'] = {'term': t, 'syncup_s': took, 'served_s': served,
                    'attaches': _attach_records(w, new, mk, nctrl),
                    'silent_s': round(time.monotonic() - t_drop, 3)}
    finally:
        faults_m6.restore(w)
    out['b']['back'] = fo.legs_back(w, p, LEGS_BACK_S)
    fo.come_back(w, old)
    out['b']['load'] = end_load(c, ld, '(b) a takeover with a silent DN', failures=True)
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- group_cut_long --------------------------------------------------------------------------------

def _cut_group(c, cut_s):
    """Every leg of every group of p1 cut (every DN's listener drops every packet) for cut_s
    under the journaled load; then the worker's reaction: the primary deposed (its lease lost:
    a frozen mirror, or none left once its own fence watch tore them down) is taken over by the
    standby, else its legs come back by its own leg step. No acknowledged write lost."""
    w, r, p = c.w, c.r, c.p
    what = 'cut %.0f s' % cut_s
    ld = start_load(c, 'cut%d' % int(cut_s))
    A = c.A
    for d in r.dns_of(p):
        faults_m6.drop_dn(w, d.name)
    t0 = time.monotonic()
    time.sleep(cut_s)
    faults_m6.restore(w)
    cut = round(time.monotonic() - t0, 3)
    cl = flows.clients(w)(A)
    t1 = time.monotonic()
    outcome = 'kept'
    while time.monotonic() - t1 < DEPOSED_S:
        outcome = cut_outcome({k: v for k, v in lstatus.mirrors(cl).items()
                               if k in set(pool_mirrors(w, p, A))})
        if outcome != 'kept':
            break
        time.sleep(1.0)
    e = {'cut_s': cut, 'outcome': outcome, 'primary': A}
    t2 = time.monotonic()
    if outcome == 'kept':
        e['back'] = fo.legs_back(w, p, LEGS_BACK_S)
    else:
        to = fo.takeover(w, p, kill=False, what='%s: the deposed primary taken over' % what)
        fo.watch(w, [A], fo.no_stack(w, A, p), bound=120.0)
        flows.sync_cns(w, [A], what='%s: %s back as a standby' % (what, A))
        e.update(new=to.new, term=to.term, takeover_s=to.total_s)
        fo.legs_back(w, p, LEGS_BACK_S)
    e['reaction_s'] = round(time.monotonic() - t2, 3)
    e['load'] = end_load(c, ld, what, failures=True)
    log('%s: the primary %s %s; the worker\'s reaction %.1f s', what, A, outcome,
        e['reaction_s'])
    return e


def group_cut_long(w):
    """Every leg of a group cut for 2, 8 and 20 s (module docstring)."""
    c = setup(w, 'group_cut_long')
    out = c.out
    for s in CUTS_S:
        out['cut_%d' % int(s)] = _cut_group(c, s)
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- metadata_damage -------------------------------------------------------------------------------

MD_HEAD_BLOCKS = 16             # a side's first blocks compared to find its extent on the disk


def side_image_offset(w, pool, leg):
    """(DN name, image path, byte offset) of leg's side on its DN's disk image: the store
    cluster whose first bytes are the side's first MD_HEAD_BLOCKS blocks (read through dnvtest,
    read-only) (locate_extent)."""
    r = w.record
    p = r.pool(pool)
    dname, alias = flows.side_of(w, p, leg)
    cl = flows.clients(w)(dname)
    head = flows.read_side(cl, alias, 0, MD_HEAD_BLOCKS)
    flows.close_bdev(cl, alias)
    st = cl.get_lvstore(names.dn_store(r.cluster, r.dn(dname).id)) or {}
    cs = int(st.get('cluster_size') or 0)
    check(cs > 0, '%s: its store lists no cluster size' % dname)
    path = w.image_path(dname)
    clusters = os.path.getsize(path) // cs
    off = locate_extent(lambda o, n: read_image(path, o, n), head, cs, clusters)
    check(off is not None, '%s: side %s not found on its disk %s' % (dname, alias, path))
    return dname, path, off


def metadata_damage(w):
    """The slice store's super block damaged on every metadata leg (module docstring)."""
    c = setup(w, 'metadata_damage')
    w.require_test_vm()
    r, p = c.r, c.p
    out = c.out
    ld = start_load(c, 'before', assume_zero=True)
    loads.wait_progress(ld, 2 * LOAD_IOS, timeout=60.0)
    st = ld.stop()
    ld.assert_clean()
    old, new = c.A, c.B
    md = p.slices[0].md_group
    doff = sz.mirror_data_offset(sz.mirror_region_count(md.data_size, p.region_size))
    places = [side_image_offset(w, p, lg) + (lg,) for lg in md.legs]
    faults.kill(w, old)
    saved = []
    for dname, path, off, lg in places:
        page = read_image(path, off + doff, BLOCK)
        check(page[:len(SB_SIGNATURE)] == SB_SIGNATURE, 'leg %s on %s: no store super block at '
              'its data offset: %r' % (names.hex16(lg.id), dname, page[:16]))
        saved.append((path, off + doff, page))
        write_image(path, off + doff, xor_bytes(page, 0xff, DN_SIGNATURE_BYTES))
    faults.event(w, 'damage', legs=[names.hex16(x[3].id) for x in places])
    new_ct = r.cntlr(p, new)
    mk = w.agent_mark(new)
    try:
        t = r.promote(p, new_ct)
        faults.event(w, 'promote', term=t, node=new, pool=p.name)
        fr = goagents.fence_round(w, p)
        check(not fr.unconfirmed and not fr.failed, 'the fence round of term %d: %s %s'
              % (t, fr.unconfirmed, fr.failed))
        goagents.sync_cn(w, new)
        rows = wait_rows(lambda: goagents.sync_cntlr(w, p, new_ct),
                         lambda rs: reason_rows(rs, REASON_LOAD_FAILED, 'error'), SETTLE_S,
                         'a STORE_LOAD_FAILED row of %s' % new)
        for _ in range(3):
            rows = goagents.sync_cntlr(w, p, new_ct)
            time.sleep(1.0)
        recs = rpcs(w, new, mk)
        made = [x for x in recs if x.get('method') == 'bdev_lvol_create_lvstore']
        check(not made, '%s made a store over the damaged one' % new)
        tried = [x for x in recs if x.get('method') == 'bdev_lvol_load_lvstore']
        check(tried and all(x.get('error') for x in tried), 'the loads of the damaged store: %s'
              % [(x.get('method'), x.get('error')) for x in tried])
        info = goagents.cntlr_info(w, p, new_ct)
        check(info is None or info.term_served != t, '%s served term %d with no store' % (new, t))
        out['refused'] = {'term': t, 'loads': len(tried),
                          'row': reason_rows(rows, REASON_LOAD_FAILED, 'error')[0]['text']
                          if reason_rows(rows, REASON_LOAD_FAILED, 'error') else None}
    finally:
        for path, off, page in saved:
            write_image(path, off, page)
        faults.event(w, 'restore')
    t_restore = time.monotonic()
    flows.sync_cns(w, [new], what='the store restored on every metadata leg',
                   until=lambda: flows.made(w, p))
    flows.wait_served(w, p)
    out['served_s'] = round(time.monotonic() - t_restore, 3)
    fo.come_back(w, old)
    res = ld.verify(record=True)
    out['verify'] = {k: (res or {}).get(k) for k in ('checked', 'lost') if k in (res or {})}
    c.pause('the takeover over a damaged store (the bytes restored to its term served)',
            out['served_s'], load_pause_s=pause_entry(st)['pause_s'])
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- volume_lost -----------------------------------------------------------------------------------

def _lost_rows(rows, v):
    return [x for x in reason_rows(rows, REASON_LOST, 'error') if v.id in x.get('ids', ())]


def volume_lost(w):
    """A created volume's lvol deleted by hand (module docstring)."""
    c = setup(w, 'volume_lost')
    r, p = c.r, c.p
    out = c.out
    ld = start_load(c, 'served', assume_zero=True)
    v2 = flows.create_volume(w, p, 'v2', SMALL_MIB)
    flows_m10.write_pattern(w, p, v2.id, (0, 3, 7))
    A = c.A
    lv = names.volume_lvol(v2.id)
    for alias in flows.volume_aliases(w, p, v2):
        flows.clients(w)(A).bdev_lvol_delete(alias)
    faults.event(w, 'fault', kind='lvol_deleted', node=A, volume=v2.name)
    mk = w.agent_mark(A)
    rows = wait_rows(lambda: flows.converge_cn(w, A), lambda rs: _lost_rows(rs, v2), 60.0,
                     'a VOLUME_LOST row of %s on %s' % (v2.name, A))
    for _ in range(2):
        rows = flows.converge_cn(w, A)
    check(_lost_rows(rows, v2), '%s: VOLUME_LOST went without the volume' % A)
    made = calls_naming(rpcs(w, A, mk), 'bdev_lvol_create', lv)
    check(not made, '%s made the lost volume %s again' % (A, v2.name))
    check(model.Record.volume_created(r.volume(p, v2.id)), 'the record no longer says %s '
          'created' % v2.name)
    out['primary'] = _lost_rows(rows, v2)[0]['text']
    loads.wait_progress(ld, BACK_IOS, timeout=BACK_S)
    # a takeover: the new primary reports it lost too, and makes nothing
    mk = w.agent_mark(c.B)

    to = fo.takeover(w, p, allow=allow_reason(REASON_LOST), what='a takeover with a volume lost')
    rows, _rep = cntlr_rows(w, p, to.new)
    check(_lost_rows(rows, v2), 'the new primary %s: no VOLUME_LOST row of %s: %s'
          % (to.new, v2.name, flows.rows_text(rows)))
    check(not calls_naming(rpcs(w, to.new, mk), 'bdev_lvol_create', lv), 'the new primary %s '
          'made the lost volume %s' % (to.new, v2.name))
    out['takeover'] = {'term': to.term, 'total_s': to.total_s}
    c.pause('the takeover', to.total_s)
    fo.come_back(w, to.old)
    # the worker deletes the volume: the row goes
    r.remove_volume(p, v2.id)
    flows.sync_cns(w, what='CN converge (%s deleted)' % v2.name)
    out['load'] = end_load(c, ld, 'a volume lost', failures=True)
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- handover_waits_served, release_unserved (A1) --------------------------------------------------

def handover_waits_served(w):
    """A planned handover waits for the primary's term served; one that cannot be served in
    time is a takeover (module docstring)."""
    c = setup(w, 'handover_waits_served')
    r, p = c.r, c.p
    out = c.out
    ld = start_load(c, 'a1', assume_zero=True)
    # (a) a handover asked while the primary's lease wait runs: it waits
    A, B = c.A, c.B
    t = promote_pending(c, p, B, '(a)')
    mk = w.agent_mark(B)
    mk_all = len(faults.timeline(w))
    res = fo.handover(w, p, to_cn=A, what='(a) a handover asked before term %d is served' % t)
    hold = next((e for e in faults.timeline(w)[mk_all:]
                 if e.get('event') == 'fault' and e.get('kind') == 'handover'), None)
    waited = [e for e in fo.agent_timeline(w, B, 0) if e.get('sp') == names.hex16(p.id)
              and e.get('event') in ('lease_waited', 'lease_skipped')
              and int(e.get('term') or 0) == t]
    check(hold is not None and waited and waited[-1]['mono'] <= hold['mono'] + 0.002,
          '(a) the HOLD (at %s) before %s served term %d (%s)'
          % (hold and hold['mono'], B, t, [(e['event'], e['mono']) for e in waited]))
    check(res.served_wait_s >= 0.5, '(a) the handover did not wait (%.3f s): term %d was served '
          'already' % (res.served_wait_s, t))
    out['a'] = {'term': t, 'served_wait_s': res.served_wait_s, 'total_s': res.total_s,
                'release_s': res.release_s}
    c.pause('(a) the handover after its A1 wait', res.total_s, served_wait_s=res.served_wait_s)
    out['a']['load'] = end_load(c, ld, '(a) a handover asked early', failures=True)
    # (b) a pool whose lease is longer than the A1 bound: its primary cannot serve in time
    record_pool(w, POOL2, lease_ms=HANDOVER_LONG_LEASE_MS)
    out['b_build_s'] = build_pool(w, POOL2)
    p2 = r.pool(POOL2)
    # a namespace of its own: a primary's term served shows as its listener optimized, which
    # the takeover's checks read (fo.promotion_checks)
    flows.export_volume(w, p2, 'v2', SMALL_MIB)
    A2, B2 = flows.prim_name(w, p2), fo.other_cn(w, p2)
    t2 = promote_pending(c, p2, B2, '(b)')
    mk = w.agent_mark(B2)
    res = fo.handover(w, p2, to_cn=A2, unserved='takeover',
                      what='(b) a handover of a primary that cannot serve term %d in time' % t2)
    check(res.unserved, '(b) the handover of %s went on as a handover: %s served term %d within '
          'the bound (its lease %d ms)' % (p2.name, B2, t2, HANDOVER_LONG_LEASE_MS))
    evs = fo.pool_timeline(w, B2, mk, p2)
    rel = [e for e in evs if e['event'] == 'released']
    check(not rel, '(b) %s released (a HOLD was sent) although a takeover was due' % B2)
    mc = mirror_calls(rpcs(w, B2, mk), pool_mirrors(w, p2, B2))
    for m, calls in sorted(mc.items()):
        meths = [x[0] for x in calls]
        check('dnv_mirror_stop' not in meths, '(b) %s stopped mirror %s in order under the '
              'unserved term %d: %s' % (B2, m, t2, meths))
    out['b'] = {'term': res.term, 'served_wait_s': res.served_wait_s, 'total_s': res.total_s,
                'mirror_calls': {m: [x[0] for x in v] for m, v in mc.items()}}
    c.pause('(b) the takeover instead of a handover', res.total_s)
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


def release_unserved(w):
    """A HOLD sent to a primary whose term is not served (module docstring)."""
    c = setup(w, 'release_unserved')
    r, p = c.r, c.p
    relay = goagents.relay_of(w)
    out = c.out
    ld = start_load(c, 'unserved', assume_zero=True)
    A, B = c.A, c.B
    t2 = promote_pending(c, p, B, 'release_unserved')
    b_ct, a_ct = r.cntlr(p, B), r.cntlr(p, A)
    mk_b, mk_a = w.agent_mark(B), w.agent_mark(A)
    t3 = r.promote(p, a_ct)
    faults.event(w, 'promote', term=t3, node=A, pool=p.name)
    relay.set_release(p.id, b_ct.id, 'hold')
    try:
        goagents.sync_cntlr(w, p, b_ct)
        fo.cntlr_until(w, p, b_ct, lambda i: i.released == t3, 60.0,
                       'the release of %s at term %d' % (B, t3))
    except TimeoutError as e:
        raise TestFail(str(e)) from None
    evs = fo.pool_timeline(w, B, mk_b, p)
    served = [e for e in fo.agent_timeline(w, B, 0) if e.get('sp') == names.hex16(p.id)
              and e.get('event') in ('lease_waited', 'lease_skipped')
              and int(e.get('term') or 0) == t2]
    check(not served, 'set-up: %s served term %d before its HOLD (its lease %d ms)'
          % (B, t2, p.lease_ms))
    mc = mirror_calls(rpcs(w, B, mk_b), pool_mirrors(w, p, B))
    for m, calls in sorted(mc.items()):
        meths = [x[0] for x in calls]
        check('dnv_mirror_delete' in meths and 'dnv_mirror_stop' not in meths,
              'the HOLD of %s under the unserved term %d: mirror %s %s, want deleted, never '
              'stopped in order (A1)' % (B, t2, m, meths))
    check(not event_order_problems(evs, 'released', 'term', t3), 'the HOLD of %s: %s'
          % (B, event_order_problems(evs, 'released', 'term', t3)))
    fr = goagents.fence_round(w, p)
    check(not fr.unconfirmed and not fr.failed, 'the fence round of term %d: %s %s'
          % (t3, fr.unconfirmed, fr.failed))
    t_start = time.monotonic()
    goagents.sync_cn(w, A)
    wait_term(w, p, a_ct, t3, '%s serves term %d' % (A, t3))
    served_s = round(time.monotonic() - t_start, 3)
    lw = fo.promotion_checks(w, p, A, mk_a, mk_a, t3, expect='wait')
    relay.set_release(p.id, b_ct.id, 'flip')
    try:
        fo.cntlr_until(w, p, b_ct, lambda i: fo.gates_no_base(i, [n.id for _s, n in
                                                                   r.namespaces(p)]),
                       60.0, 'the FLIP of %s' % B)
    except TimeoutError as e:
        raise TestFail(str(e)) from None
    finally:
        relay.set_release(p.id, b_ct.id, None)
    flows.sync_cns(w, what='CN converge after the release of term %d' % t2)
    flows.sync_dns(w, what='DN converge after the release of term %d' % t2)
    out.update(term_unserved=t2, term=t3, lease_wait_s=lw, served_s=served_s,
               mirror_calls={m: [x[0] for x in v] for m, v in mc.items()})
    c.pause('the next start after a release of an unserved term (its SyncupCntlr to its term '
            'served)', served_s, lease_wait_s=lw)
    out['load'] = end_load(c, ld, 'a release under an unserved term', failures=True)
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


release_unserved.world_needs = {'lease_ms': HANDOVER_LONG_LEASE_MS}


# -- forced_start_once -----------------------------------------------------------------------------

OVERRIDES = ['older_leg']       # forced_start_once: the person accepts a leg left out


def force_groups(w, pool, legs_by_group):
    """A person's confirmation of a forced start of each group of legs_by_group ([(Group, [leg
    ids])], pairs: a record Group is no dict key) at one new term
    (model.Record.confirm_forced_start's form, every group at the same term): each group's
    guard first (legflows.mirror_runs: no mirror of it runs; the primary's
    InspectGrp dry run with the override OLDER_LEG: the person accepts that a leg left out may
    hold writes the given legs lack), then the record's force of each group and the primary
    promoted once. The new term."""
    r = w.record
    p = r.pool(pool)
    relay = goagents.relay_of(w)
    pr = r.primary(p)
    check(pr is not None, 'pool %s has no primary: no forced start' % p.name)
    for g, ids in legs_by_group:
        running, silent = legflows.mirror_runs(w, p, g)
        dry = goagents.inspect_group(w, p, g, leg=ids[0], extra=ids[1:],
                                     overrides=OVERRIDES).dry_run
        probs = legflows.forced_start_refusals(running, [], dry, silent)
        check(not probs, 'the forced start of group %s: %s' % (names.hex16(g.id),
                                                             '; '.join(probs)))
    term = p.term + 1
    for g, ids in legs_by_group:
        r.group(p, g.id).force = {'term': term, 'legs': list(ids), 'by': 'lab',
                                  'at': round(time.time(), 3)}
        relay.set_force_overrides(p.id, g.id, OVERRIDES)
    got = r.promote(p, pr)
    check(got == term, 'the forced start\'s term %d, the promotion gave %d' % (term, got))
    faults.event(w, 'forced_confirmed', term=term,
                 groups=[names.hex16(g.id) for g, _ids in legs_by_group])
    return term


def forced_start_once(w):
    """One forced start per group and term (module docstring)."""
    dn_a, dn_b = w.dn_names()[0], w.dn_names()[1]

    def wrap(w_, p_):
        md_ = p_.slices[0].md_group
        lg_ = next(x for x in md_.legs if w_.record.dn(x.side.dn).name == dn_b)
        return faults_m6.wrap_sides(w_, p_, [lg_], 'error')
    c = setup(w, 'forced_start_once', legs=2, dns=[dn_a, dn_b], prefill=wrap)
    r, p = c.r, c.p
    out = c.out
    ld = start_load(c, 'before', assume_zero=True)
    loads.wait_progress(ld, 2 * LOAD_IOS, timeout=60.0)
    st = ld.stop()
    ld.assert_clean()
    s0 = p.slices[0]
    md, d0 = s0.md_group, s0.data_groups[0]

    def on(g, dname):
        return next(x.id for x in g.legs if r.dn(x.side.dn).name == dname)
    old, new = c.A, c.B
    new_ct = r.cntlr(p, new)
    # the primary and the DN of every group's other leg lost; the standby promoted: no start
    faults.kill(w, old)
    faults.kill(w, dn_a)
    t = r.promote(p, new_ct)
    faults.event(w, 'promote', term=t, node=new, pool=p.name)
    fr = goagents.fence_round(w, p)
    check(not fr.unconfirmed, 'the fence round of term %d: %s' % (t, fr.unconfirmed))
    rows = goagents.sync_cn(w, new)
    mirrors = {g.id: flows.mirror_name(w, p, g, new) for g in (md, d0)}
    running = [m for m in mirrors.values() if flows.clients(w)(new).get_mirror(m)]
    check(not running, 'set-up: %s started %s with the legs of %s lost' % (new, running, dn_a))
    out['refused'] = flows.rows_text(flows.problem_rows(rows))[:400]
    # the first forced start fails (a write error under the metadata leg it names)
    mk = w.agent_mark(new)
    faults_m6.inject(w, p, on(md, dn_b), 'write', 'failure', 1)
    t1 = force_groups(w, p, [(md, [on(md, dn_b)]), (d0, [on(d0, dn_b)])])
    fr = goagents.fence_round(w, p)
    check(not fr.unconfirmed, 'the fence round of term %d: %s' % (t1, fr.unconfirmed))
    for _ in range(3):
        goagents.sync_cn(w, new)
        time.sleep(1.0)

    def attempts():
        recs = rpcs(w, new, mk)
        return {g: forced_starts(recs, m) for g, m in mirrors.items()}
    got = attempts()
    check(got[md.id] == [(t1, True)] and got[d0.id] == [], 'one failed forced start of the '
          'metadata group at term %d, none of the data group, want: %s' % (t1, got))
    # an agent restart: the made file remembers the attempt
    w.restart_agent(new, kill=True)
    for _ in range(3):
        goagents.sync_cn(w, new)
        time.sleep(1.0)
    got = attempts()
    check(got[md.id] == [(t1, True)] and got[d0.id] == [], 'after %s\'s restart the forced '
          'starts of term %d are %s: a second attempt' % (new, t1, got))
    out['term_failed'] = {'term': t1, 'attempts': {names.hex16(k): v for k, v in got.items()}}
    # the next term's confirmation tries again, once per group
    faults_m6.clear(w, p, on(md, dn_b))
    t_conf = time.monotonic()
    t2 = force_groups(w, p, [(md, [on(md, dn_b)]), (d0, [on(d0, dn_b)])])
    fr = goagents.fence_round(w, p)
    check(not fr.unconfirmed, 'the fence round of term %d: %s' % (t2, fr.unconfirmed))
    flows.sync_cns(w, [new], what='the forced starts of term %d' % t2,
                   until=lambda: all(r.group(p, g.id).force is None for g in (md, d0)),
                   allow=lambda x: x['status'] == 'pending' or (
                       x.get('field') == 'leg_id_to_leg' and x['status'] != 'ok'))
    wait_term(w, p, new_ct, t2, '%s serves term %d' % (new, t2))
    served_s = round(time.monotonic() - t_conf, 3)
    got = attempts()
    check(got[md.id] == [(t1, True), (t2, False)] and got[d0.id] == [(t2, False)],
          'the forced starts after the confirmation of term %d: %s' % (t2, got))
    out['term_ok'] = {'term': t2, 'attempts': {names.hex16(k): v for k, v in got.items()},
                      'served_s': served_s}
    # the lost DN back: its legs re-added (or, held by the lineage rule, wiped on a person's
    # confirmation), the old primary back as a standby
    faults.restart(w, dn_a)
    # the worker's DN syncups: the sides of the DN that missed both terms' fence rounds get the
    # pool's fence of the current term, which the primary's next SyncupCntlr relays (the
    # worker's rule for a DN that comes back)
    flows.sync_dns(w, [dn_a], what='%s back: its sides at term %d' % (dn_a, t2))
    gids = [md.id, d0.id]
    try:
        info = fo.cntlr_until(w, p, new_ct, lambda i: fo.legs_settled(i, gids) or any(
            legflows.held_legs(i, g) for g in (md, d0)), LEGS_BACK_S,
            'the legs of %s back, or held by the lineage rule' % dn_a)
    except TimeoutError as e:
        raise TestFail(str(e)) from None
    held = [g for g in (md, d0) if legflows.held_legs(info, g)]
    for g in held:
        legflows.confirm_lineage_wipe(w, p, g)
    out['lineage_wiped'] = [names.hex16(g.id) for g in held]
    fo.legs_back(w, p, LEGS_BACK_S)
    fo.come_back(w, old)
    res = ld.verify(record=True)
    out['verify'] = {k: (res or {}).get(k) for k in ('checked', 'lost') if k in (res or {})}
    c.pause('the forced starts of the second term (its confirmation to its term served)',
            served_s, load_pause_s=pause_entry(st)['pause_s'])
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- clone_agent_restart ---------------------------------------------------------------------------

def clone_agent_restart(w):
    """The destination primary's agent killed in mid-hydration (module docstring)."""
    m = flows_m10
    cc = m.setup(w)
    c = Case(w, 'clone_agent_restart', cc.kh, cc.t)
    c.sh = cc.sh
    r = c.r
    out = c.out
    m.tune(w, m.DST, m.SLOW_BATCH, m.SLOW_PAUSE_S)
    p1 = r.pool(m.SRC)
    v1, seeds, _ns = m.source_volume(w, p1, 'v1', m.HAS_DATA)
    x = m.start_transfer(w, p1, v1.id, m.DST)
    hd, _vcs = m.has_data(w, p1, v1.id, m.DST)
    m.hold(w, m.DST)
    v, exp = m.start_clone(w, m.DST, 'c1', m.SRC, x, hd)
    c.p = r.pool(m.DST)
    c.exp = exp
    io = flows.host_ios(w, exp, sh=c.sh)
    load = set(range(m.LOAD_FIRST, m.LOAD_FIRST + m.LOAD_CLUSTERS))
    ld = loads.SpdkLoad.for_world(w, exp.sp, exp.ss, exp.nsid, name='clone',
                                  offset=m.LOAD_FIRST * m.CPB, num=m.LOAD_CLUSTERS * m.CPB)
    ld.start()
    loads.wait_progress(ld, LOAD_IOS, timeout=60.0)
    copied = set(m.HAS_DATA) - load
    some = max(1, len(copied) // CLONE_RESTART_SHARE)

    def enough():
        flows.sync_cns(w, what='CN converge (hydrating)', allow=m.allow_clone)
        return len(m.allocated(m.lvol_state(w, m.DST, v.id)) & copied) >= some
    m.hold(w, m.DST, False)
    common.wait_until(enough, 120.0, 0.2, 'a share of the clone hydrated')
    dst = flows.prim_name(w, c.p)
    w.kill_agent(dst)
    time.sleep(1.0)                 # a hydrate call in flight ends in dnv_tgt
    a_kill = m.allocated(m.lvol_state(w, m.DST, v.id))
    left = len(set(m.HAS_DATA) - a_kill)
    check(left >= 1, 'set-up: nothing left to hydrate at the agent\'s kill')
    mk = w.agent_mark(dst)
    t0 = time.monotonic()
    w.start_agent(dst)
    out['restart_s'] = round(time.monotonic() - t0, 3)
    out['detach_s'] = m.wait_detached(w, m.DST, v.id)
    targets = m.hydrate_targets(w, m.DST, v.id, dst, mk)
    again = sorted(targets & a_kill)
    check(not again, 'the restarted agent hydrated clusters %s again (mapped at its kill)'
          % again)
    check(targets, 'the restarted agent made no hydrate call (%d clusters were left)' % left)
    out['hydrate'] = {'left_at_kill': left, 'calls_after': len(targets)}
    out['load'] = end_load(c, ld, 'an agent restart in mid-hydration')
    m.check_detached(cc, m.DST, v.id, m.HAS_DATA, {}, 'clone_agent_restart')
    for k, seed in sorted(seeds.items()):
        if k in load:
            continue
        check(flows.read_back(io, k * m.CPB + m.PAT, 1) == [seed], 'cluster %d after the '
              'restart and the detach' % k)
    m.end_transfer(w, m.SRC, x)
    c.save()
    flows.finish(w, c.kh, c.sh)
    return out


# -- dn_partition ----------------------------------------------------------------------------------

PART_DN = {4096: 0x5a4, 512: 0x5a5}     # dn_partition: the probe DN agents' ids
PART_WAIT_S = 10.0


def _loop_partition(w, label, sector):
    """A loop device of `sector`-byte sectors over a new image, partitioned (GPT, one
    partition): (loop device, its partition), detached at the World's close."""
    img = w.ensure_image('part-%s' % label, PARTITION_BYTES)
    loop = run_cmd(['losetup', '--find', '--show', '--partscan', '--sector-size', str(sector),
                    img], 'dn_partition').strip()
    w.on_close(lambda: subprocess.run(['losetup', '-d', loop], stdout=subprocess.DEVNULL,
                                      stderr=subprocess.DEVNULL) and [], 'losetup -d %s' % loop)
    res = subprocess.run(['sfdisk', '--quiet', loop], input=sfdisk_script(), text=True,
                         stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    check(res.returncode == 0, 'sfdisk %s: %s' % (loop, res.stdout.strip()))
    part = loop + 'p1'
    t0 = time.monotonic()
    while not os.path.exists(part):
        if time.monotonic() - t0 > PART_WAIT_S:
            run_cmd(['partx', '-u', loop], 'dn_partition')
        check(time.monotonic() - t0 < 2 * PART_WAIT_S, 'no partition %s' % part)
        time.sleep(0.2)
    return loop, part


def _part_bytes(part):
    name = os.path.basename(part)
    with open('/sys/class/block/%s/size' % name) as f:
        return int(f.read().strip()) * 512


def dn_partition(w):
    """A DN agent over a partition (module docstring)."""
    w.require_test_vm()
    flows.start_world(w)
    out = flows.Result()
    S = pbconv.schema()
    near = w.dn_names()[0]
    tc = flows.clients(w)(near)
    # 4096-byte sectors: accepted, its store made, then loaded by the restarted agent
    _loop, part = _loop_partition(w, '4k', 4096)
    dn = PART_DN[4096]
    pr = Probe(w, 'part4k', 'dn', near, k=20, disk=part,
               disk_kind=world.agent_disk_kind('aio-dev')).start()
    try:
        size = pr.wait('GetDnSize', S.GetDnSizeRequest(cluster_id=w.c, dn_id=dn),
                       lambda rep: True, what='(the partition\'s size)').size
        check(size == _part_bytes(part), 'GetDnSize of %s: %d, the partition holds %d'
              % (part, size, _part_bytes(part)))
        rep = pr.call('SyncupDn', _probe_dn_request(w, near, dn, 1), timeout=90.0)
        rows = goagents.Rows()
        rows.add_reply(rep, 'part4k')
        flows.check_rows(rows, 'a store on %s' % part)
        own = names.dn_store(w.c, dn)
        st = tc.get_lvstore(own)
        check(st is not None and st.get('base_bdev') == names.disk_bdev(w.c, dn),
              'the store %s on %s: %s' % (own, part, st))
        ext = goagents.relay_of(w).extent_size
        counts = rep.dn_info.disk_counts
        check(counts.total_ext_cnt == size // ext - 1, 'the store on %s holds %d extents, want '
              '%d (one for its metadata)' % (part, counts.total_ext_cnt, size // ext - 1))
        pr.stop()
        mk = pr.mark()
        pr.start()
        pr.wait('GetDnInfo', S.GetDnInfoRequest(cluster_id=w.c, dn_id=dn),
                lambda x: x.agent_reply.code == goagents.CODE_OK, what='(its restart)')
        made = [x for x in pr.writes(mk) if x == 'bdev_lvol_create_lvstore']
        check(not made, 'the restarted agent made its store on %s again' % part)
        out['4096'] = {'size': size, 'extents': counts.total_ext_cnt}
    finally:
        pr.stop()
        _drop_probe_store(w, near, dn)
    # 512-byte sectors without blk4k: refused
    _loop, part = _loop_partition(w, '512', 512)
    dn = PART_DN[512]
    pr = Probe(w, 'part512', 'dn', near, k=21, disk=part,
               disk_kind=world.agent_disk_kind('aio-dev')).start()
    try:
        t0 = time.monotonic()
        err = None
        while time.monotonic() - t0 < PROBE_WAIT_S and err is None:
            try:
                pr.call('GetDnSize', S.GetDnSizeRequest(cluster_id=w.c, dn_id=dn))
                err = 'answered a size'
            except goagents.AgentCallError as e:
                if e.code != 'UNAVAILABLE':
                    err = e
            time.sleep(0.5)
        check(isinstance(err, goagents.AgentCallError) and '512' in (err.details or ''),
              'GetDnSize of a partition of 512-byte sectors without blk4k: %s' % err)
        mk = pr.mark()
        rep = pr.call('SyncupDn', _probe_dn_request(w, near, dn, 1), timeout=90.0)
        rows = goagents.Rows()
        rows.add_reply(rep, 'part512')
        errs = [x for x in rows if x['status'] == 'error' and x.get('field') == 'disk_info']
        check(errs and '512' in errs[0]['text'], 'a SyncupDn over 512-byte sectors: %s'
              % (flows.rows_text(rows) or 'every row ok'))
        check(not pr.writes(mk), 'the refusal wrote %s' % pr.writes(mk))
        check(tc.get_lvstore(names.dn_store(w.c, dn)) is None, 'a store on %s' % part)
        out['512'] = errs[0]['text']
    finally:
        pr.stop()
        _drop_probe_store(w, near, dn)
    w.save_flow(dn_partition=out)
    flows.finish(w)
    return out


# -- the suite's cases -----------------------------------------------------------------------------

# the core cases, then the others, in the suite's order
GO_CORE = ('agent_restart', 'data_plane_restart', 'reply_codes', 'hold_flip_handover',
           'non_destructive_create')
GO_FLOWS = GO_CORE + ('shared_dn_process', 'store_full', 'dn_disk_error', 'dn_side_held',
                      'attach_silent_dn', 'group_cut_long', 'metadata_damage', 'volume_lost',
                      'handover_waits_served', 'release_unserved', 'forced_start_once',
                      'clone_agent_restart', 'dn_partition')
# every one recorded at one slice (they are about the agents, not the slices)
GO_ONE_SLICE = GO_FLOWS
LAB_FLOWS = flows_m11.LAB_FLOWS + GO_FLOWS
ONE_SLICE_FLOWS = flows_m11.ONE_SLICE_FLOWS + GO_ONE_SLICE


def sliced_flows():
    """The cases a lab run at several slices runs: every case but ONE_SLICE_FLOWS."""
    return tuple(n for n in LAB_FLOWS if n not in ONE_SLICE_FLOWS)


def one_slice_only(ctx, name):
    """A case of GO_ONE_SLICE fails here at --slices above 1, before any process starts
    (run_lab.one_slice_only's rule)."""
    slices = world.options(getattr(ctx, 'args', None)).slices
    if isinstance(slices, int) and slices != 1 and name in GO_ONE_SLICE:
        raise TestFail('lab.%s runs at one slice only (--slices %d): the cases the Go agents add '
                       '(flows_go.GO_ONE_SLICE) are recorded at one slice (scripts/vm-run.sh '
                       'leaves them out of a run at several slices)' % (name, slices))


def case_doc(name):
    """The suite's text of case name: its flow's docstring."""
    fn = globals().get(name)
    return ' '.join((getattr(fn, '__doc__', None) or name).split())


def register(suite, run_flow):
    """Declare the cases of GO_FLOWS in suite (a dnv_lane.Suite), in order. Each case refuses
    several slices (one_slice_only), then runs run_flow(ctx, flow) (lab/tests/run_lab.py's: a
    World of its own with the flow's world_needs), the flow looked up by its name when the case
    runs."""
    for name in GO_FLOWS:
        def case(ctx, name=name):
            one_slice_only(ctx, name)
            return run_flow(ctx, globals()[name])
        case.__name__ = name
        case.__doc__ = case_doc(name)
        suite.case(name)(case)
    return GO_FLOWS

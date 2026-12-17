#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Stack 4: main's kernel stack built by hand to the dnv shape, without main's control plane: a
pure command generator, and an executor that keeps a registry.

Shape (main's), per slice, with the DN and CN roles in one kernel:

  DN side   per leg: dmsetup create dnvperf-<run>-s<s><g><l> (linear over the drive's range),
            its head zeroed (no old md superblock is ever assembled), and per cntlr
            dnvperf-<run>-x<s><g><l> (linear over the side); an nvmet subsystem per leg
            (nqn.2026-12.io.dnvperf:<run>:s<s>g<g>l<l>, attr_allow_any_host 0, the CN's host
            NQN linked), namespace 1 = the per-cntlr linear, the DN's nvmet port on 127.0.0.1
  CN legs   nvme connect -t tcp ... -q <cn host NQN> -I <host id> --fast_io_fail_tmo=5
            --ctrl-loss-tmo=-1 (full) / 30 (smoke); a wrapper dnvperf-<run>-w<s><g><l> (linear
            over the leg's /dev/nvmeXnY)
  groups    mdadm --create /dev/md/dnvperf<run>s<s>g<g> --metadata=1.2 --level=1
            --raid-devices=<n> --bitmap=internal --bitmap-chunk=128M --assume-clean --run
            --homehost=any --failfast <wrappers>; 1 leg: a dm-linear group (main's RedundNone)
  slice     dnvperf-<run>-pm<s> (linear concat of the meta group), dnvperf-<run>-pd<s> (of the
            data group); the meta concat's first 4 KiB zeroed; dnvperf-<run>-pool<s>: thin-pool
            block 2048 sectors (1 MiB), low water mark 50 % of the data blocks, block zeroing
            and discard passdown on (no feature argument; smoke: error_if_no_space)
  volume    "create_thin 0" in each pool, dnvperf-<run>-t<s> (thin); dnvperf-<run>-r0 (striped
            over the slices' thins, chunk 2048 sectors; one stripe at 1 slice, as main always
            builds the raid0); dnvperf-<run>-ns (linear over r0: the ns-dev)
  export    nvmet subsystem nqn.2026-12.io.dnvperf:<run>:vol, namespace 1 = the ns-dev, the
            hosts' NQNs, the CN's port

A step is {id, what, do: [action], undo: [action]}; an action is a list: ["cmd", argv...],
["capture", var, argv...] (stdout kept as {var}), ["ns", var, nqn] (the head device of the NQN's
namespace 1, from sysfs), ["mkdir", path], ["rmdir", path], ["write", path, text],
["symlink", target, link], ["unlink", link], ["modprobe", module] (only if /sys/module/<m> is
absent; never unloaded), ["truncate", path, bytes], ["rm", path], ["mdout", md, dev] (dev failed
and removed from md if it is a member now: /sys/block/<mdN>/md/dev-<kernel name>; nothing
otherwise, so that a leg a later step already took out is not failed twice). Placeholders in an
action:
{var}, {sectors:DEV} (blockdev --getsz), {lwm:DEV} (half the 1 MiB blocks of DEV), {mdsys:DEV}
(/sys/block/<mdN>/md of an md device).

The executor writes each step to the registry (<root>/<run>/kstack.json, root
/var/tmp/dnvtest/perf) before it runs it; teardown undoes the done steps in reverse, each undo
action with a timeout and, when it fails, tried again after `udevadm settle` (udev's probe of a
device just written holds it open for a moment: EBUSY), the progress kept in the registry so that
a later --clean goes on from the action that failed; a done step whose undo still fails stops the
teardown and names what is left (no forced removal). A step left "pending" (its do failed
part-way) may not have made all of its objects: every undo action of it is tried, and its
failures are logged, not raised. An md member's superblock is zeroed in the undo of the step that
put it in an array (the md create, a rebuild's add), after the array let it go, never in the
wrapper's own undo: a wrapper that never became a member has none. The executor makes kernel
objects only on a marked test machine with the role perf (scripts/vm-setup.sh --perf), never on
a WSL2 kernel (the lane's, shared with the build host); its undo needs only the marker.
scripts/vm/clean.sh runs `kernel.py --clean <registry>` on any registry it finds before its
nvme disconnect-all. `kernel.py --plan` prints the steps of a configuration and runs nothing.

Any layout may ask for this stack (kernel_stack.mode smoke or full), its numbers reported or
discarded; whether this machine may hold its kernel objects is the executor's guard at run time
(change_refusal: never a WSL2 kernel, the lane's, shared with the build host; only with the role
perf). The lane's own layout skips it (kernel_stack.mode skip; perf/README.md, working choice 3).
Standard library only, so that clean.sh can run this file on its own.
"""

import argparse
import json
import os
import re
import subprocess
import sys
import time

KIT_NQN_PREFIX = 'nqn.2026-12.io.dnvperf'      # dnvperf.KIT_NQN_PREFIX (a unit test pins it)
CONFIGFS = '/sys/kernel/config/nvmet'
MARKER = '/etc/dnv-test-vm'
SECTOR = 512
MiB = 1024 * 1024
GiB = 1024 * MiB
POOL_BLOCK_SECTORS = 2048           # 1 MiB thin-pool block (main's common/constants.go)
STRIPE_CHUNK_SECTORS = 2048         # min(block, 1 MiB)
SIDE_HEAD_ZERO_MIB = 8              # zeroed before the md create (no old md superblock assembled)
MD_ROOM = 256 * MiB                 # a side's room for md's superblock, bitmap and data offset
MODULES = ('nvmet', 'nvmet_tcp', 'nvme_tcp', 'raid1', 'dm_thin_pool')
UNDO_TIMEOUT_S = 120
UNDO_TRIES = 4                      # a done step's undo action: tries, udevadm settle between
UNDO_RETRY_S = 1.0
OSRELEASE = '/proc/sys/kernel/osrelease'
# md's resync speed of an array (KiB/s, its own sync_speed_min and _max): "rate unlimited" is
# this for both (md then neither throttles the copy nor yields to host IO; the global defaults
# would cap it at /proc/sys/dev/raid/speed_limit_max and yield above speed_limit_min)
MD_UNLIMITED_KIB_S = 100000000
RUN_RE = re.compile(r'^[a-z0-9]{1,12}$')
GROUPS = ('m', 'd')                 # per slice: the meta group, data group 0


class KstackError(Exception):
    pass


# -- names ----------------------------------------------------------------------------------------

def dm(run, kind, *ix):
    return 'dnvperf-%s-%s%s' % (run, kind, ''.join(str(i) for i in ix))


def mapper(run, kind, *ix):
    return '/dev/mapper/' + dm(run, kind, *ix)


def md_name(run, s, g):
    return 'dnvperf%ss%sg%s' % (run, s, g)


def nqn(run, what):
    return '%s:%s:%s' % (KIT_NQN_PREFIX, run, what)


def leg_nqn(run, s, g, l):
    return nqn(run, 's%sg%sl%s' % (s, g, l))


# -- the configuration ------------------------------------------------------------------------------

def config(run, mode, legs, slices, volume_bytes, data_bytes, backing, cn_host_nqn, host_id,
           export_hosts, meta_bytes=256 * MiB, dn_port_base=4521, cn_port=4529,
           port_id_base=9101, addr='127.0.0.1', model='dnvperf'):
    """A checked configuration dict. backing: one entry per DN, {"dev": "/dev/..."} (full: a
    drive's kernel device) or {"file": path} (smoke: a loop device over a sparse file the
    executor makes); data_bytes: the data group of one slice; volume_bytes: the whole volume
    (split evenly over the slices)."""
    if not RUN_RE.match(str(run)):
        raise KstackError('run id %r: 1 to 12 lower case letters and digits' % (run,))
    if mode not in ('smoke', 'full'):
        raise KstackError('mode %r (smoke, full)' % (mode,))
    if not 1 <= legs <= 3 or legs > len(backing):
        raise KstackError('%d legs over %d DN devices' % (legs, len(backing)))
    if slices < 1:
        raise KstackError('slices %r' % (slices,))
    per = volume_bytes // slices
    if per % (STRIPE_CHUNK_SECTORS * SECTOR) or per <= 0:
        raise KstackError('volume %d bytes: not a whole number of MiB per slice' % volume_bytes)
    if per > data_bytes:
        raise KstackError('volume slice %d bytes above the data group %d' % (per, data_bytes))
    for b in backing:
        if not (b.get('dev') or b.get('file')):
            raise KstackError('a backing entry needs dev or file: %r' % (b,))
        if mode == 'smoke' and not b.get('file'):
            raise KstackError('the smoke runs on loop devices over files, never a drive')
    return {'run': run, 'mode': mode, 'legs': legs, 'slices': slices,
            'volume_bytes': volume_bytes, 'data_bytes': data_bytes, 'meta_bytes': meta_bytes,
            'backing': [dict(b) for b in backing], 'cn_host_nqn': cn_host_nqn,
            'host_id': host_id, 'export_hosts': list(export_hosts),
            'dn_port_base': dn_port_base, 'cn_port': cn_port, 'port_id_base': port_id_base,
            'addr': addr, 'model': model,
            'ctrl_loss_tmo': -1 if mode == 'full' else 30, 'fast_io_fail_tmo': 5}


def side_bytes(cfg, g):
    return (cfg['meta_bytes'] if g == 'm' else cfg['data_bytes']) + (MD_ROOM if cfg['legs'] > 1
                                                                     else 0)


def backing_needs(cfg):
    """Bytes each DN's device must hold: every side it carries, per slice and group."""
    out = [0] * len(cfg['backing'])
    for _s in range(cfg['slices']):
        for g in GROUPS:
            for l in range(cfg['legs']):
                out[l] += side_bytes(cfg, g)
    return out


def _step(sid, what, do, undo=()):
    return {'id': sid, 'what': what, 'do': [list(a) for a in do], 'undo': [list(a) for a in undo]}


def _dm_remove(name):
    """The undo of a device-mapper device (--retry: dmsetup tries again while udev holds it)."""
    return ['cmd', 'dmsetup', 'remove', '--retry', name]


def _md_speed(md, rate_kib_s):
    """Writes of an array's own resync speed: rate_kib_s None = unlimited (MD_UNLIMITED_KIB_S),
    else a cap; min = max either way, so that md neither yields to host IO below it nor goes
    above it; "system" = md's defaults again."""
    v = 'system' if rate_kib_s == 'system' else str(int(rate_kib_s or MD_UNLIMITED_KIB_S))
    return [['write', '{mdsys:%s}/sync_speed_max' % md, v],
            ['write', '{mdsys:%s}/sync_speed_min' % md, v]]


def _cf(*p):
    return os.path.join(CONFIGFS, *p)


def _port_steps(cfg, pid, port, what):
    base = _cf('ports', str(pid))
    return [_step('port%d' % pid, 'nvmet port %d (%s) on %s:%d' % (pid, what, cfg['addr'], port),
                  [['mkdir', base], ['write', os.path.join(base, 'addr_trtype'), 'tcp'],
                   ['write', os.path.join(base, 'addr_adrfam'), 'ipv4'],
                   ['write', os.path.join(base, 'addr_traddr'), cfg['addr']],
                   ['write', os.path.join(base, 'addr_trsvcid'), str(port)]],
                  [['rmdir', base]])]


def _subsystem_steps(cfg, sid, sub_nqn, device, hosts, pid, serial=None):
    sub = _cf('subsystems', sub_nqn)
    out = [_step(sid + '-sub', 'nvmet subsystem %s' % sub_nqn,
                 [['mkdir', sub], ['write', os.path.join(sub, 'attr_allow_any_host'), '0']]
                 + ([['write', os.path.join(sub, 'attr_serial'), serial]] if serial else []),
                 [['rmdir', sub]])]
    for h in hosts:
        out.append(_step(sid + '-host-' + h, 'host %s allowed on %s' % (h, sub_nqn),
                         [['symlink', _cf('hosts', h), os.path.join(sub, 'allowed_hosts', h)]],
                         [['unlink', os.path.join(sub, 'allowed_hosts', h)]]))
    ns = os.path.join(sub, 'namespaces', '1')
    out.append(_step(sid + '-ns', 'namespace 1 of %s = %s' % (sub_nqn, device),
                     [['mkdir', ns], ['write', os.path.join(ns, 'device_path'), device],
                      ['write', os.path.join(ns, 'enable'), '1']],
                     [['write', os.path.join(ns, 'enable'), '0'], ['rmdir', ns]]))
    out.append(_step(sid + '-link', '%s on nvmet port %d' % (sub_nqn, pid),
                     [['symlink', sub, _cf('ports', str(pid), 'subsystems', sub_nqn)]],
                     [['unlink', _cf('ports', str(pid), 'subsystems', sub_nqn)]]))
    return out


def build_steps(cfg):
    """The steps that bring the stack up, in order (each with its undo)."""
    run = cfg['run']
    steps = [_step('mod-%s' % m, 'module %s (loaded only if absent; never unloaded)' % m,
                   [['modprobe', m]]) for m in MODULES]
    devs = []
    for i, b in enumerate(cfg['backing'][:cfg['legs']]):
        if b.get('file'):
            var = 'loop%d' % i
            need = backing_needs(cfg)[i]
            steps.append(_step('back%d' % i, 'loop device over %s (direct IO)' % b['file'],
                               [['truncate', b['file'], str(max(need, 1 * GiB))],
                                ['capture', var, 'losetup', '--find', '--show', '--direct-io=on',
                                 b['file']]],
                               [['cmd', 'losetup', '-d', '{%s}' % var], ['rm', b['file']]]))
            devs.append('{%s}' % var)
        else:
            devs.append(b['dev'])
    hosts_dir = [cfg['cn_host_nqn']] + [h for h in cfg['export_hosts'] if h != cfg['cn_host_nqn']]
    for h in hosts_dir:
        steps.append(_step('host-' + h, 'nvmet host %s' % h, [['mkdir', _cf('hosts', h)]],
                           [['rmdir', _cf('hosts', h)]]))
    for l in range(cfg['legs']):
        steps += _port_steps(cfg, cfg['port_id_base'] + 1 + l, cfg['dn_port_base'] + l,
                             'DN %d' % (l + 1))
    offset = [0] * len(cfg['backing'])
    group_dev = {}
    for s in range(cfg['slices']):
        for g in GROUPS:
            wrappers = []
            for l in range(cfg['legs']):
                size = side_bytes(cfg, g)
                sectors = size // SECTOR
                side = dm(run, 's', s, g, l)
                steps.append(_step('side-%s%s%s' % (s, g, l), 'DN %d side of slice %d group %s'
                                   % (l + 1, s, g),
                                   [['cmd', 'dmsetup', 'create', side, '--table',
                                     '0 %d linear %s %d' % (sectors, devs[l],
                                                            offset[l] // SECTOR)],
                                    ['cmd', 'dd', 'if=/dev/zero', 'of=/dev/mapper/' + side,
                                     'bs=1M', 'count=%d' % SIDE_HEAD_ZERO_MIB, 'oflag=direct',
                                     'status=none']],
                                   [_dm_remove(side)]))
                offset[l] += size
                x = dm(run, 'x', s, g, l)
                steps.append(_step('cntlr-%s%s%s' % (s, g, l), 'per-cntlr linear of %s' % side,
                                   [['cmd', 'dmsetup', 'create', x, '--table',
                                     '0 %d linear /dev/mapper/%s 0' % (sectors, side)]],
                                   [_dm_remove(x)]))
                ln = leg_nqn(run, s, g, l)
                steps += _subsystem_steps(cfg, 'leg-%s%s%s' % (s, g, l), ln, '/dev/mapper/' + x,
                                          [cfg['cn_host_nqn']], cfg['port_id_base'] + 1 + l)
                var = 'leg%s%s%s' % (s, g, l)
                steps.append(_step('connect-%s%s%s' % (s, g, l), 'CN leg %s' % ln,
                                   [['cmd', 'nvme', 'connect', '-t', 'tcp', '-a', cfg['addr'],
                                     '-s', str(cfg['dn_port_base'] + l), '-n', ln,
                                     '-q', cfg['cn_host_nqn'], '-I', cfg['host_id'],
                                     '--fast_io_fail_tmo=%d' % cfg['fast_io_fail_tmo'],
                                     '--ctrl-loss-tmo=%d' % cfg['ctrl_loss_tmo']],
                                    ['ns', var, ln]],
                                   [['cmd', 'nvme', 'disconnect', '-n', ln]]))
                w = dm(run, 'w', s, g, l)
                steps.append(_step('wrap-%s%s%s' % (s, g, l), 'leg wrapper over {%s}' % var,
                                   [['cmd', 'dmsetup', 'create', w, '--table',
                                     '0 {sectors:{%s}} linear {%s} 0' % (var, var)]],
                                   [_dm_remove(w)]))
                wrappers.append('/dev/mapper/' + w)
            if cfg['legs'] > 1:
                md = '/dev/md/' + md_name(run, s, g)
                steps.append(_step('md-%s%s' % (s, g), 'md RAID1 %s over %d legs' % (md, len(wrappers)),
                                   [['cmd', 'mdadm', '--create', md, '--metadata=1.2', '--level=1',
                                     '--raid-devices=%d' % len(wrappers), '--bitmap=internal',
                                     '--bitmap-chunk=128M', '--assume-clean', '--run',
                                     '--homehost=any', '--failfast'] + wrappers],
                                   [['cmd', 'mdadm', '--stop', md]]
                                   + [['cmd', 'mdadm', '--zero-superblock', x]
                                      for x in wrappers]))
                group_dev[(s, g)] = md
            else:
                gd = dm(run, 'g', s, g)
                steps.append(_step('grp-%s%s' % (s, g), 'group %s: one leg, a linear (RedundNone)'
                                   % gd, [['cmd', 'dmsetup', 'create', gd, '--table',
                                           '0 {sectors:%s} linear %s 0' % (wrappers[0],
                                                                         wrappers[0])]],
                                   [_dm_remove(gd)]))
                group_dev[(s, g)] = '/dev/mapper/' + gd
        pm, pd = dm(run, 'pm', s), dm(run, 'pd', s)
        steps.append(_step('concat-%s' % s, 'slice %d: meta and data concats' % s,
                           [['cmd', 'dmsetup', 'create', pm, '--table',
                             '0 {sectors:%s} linear %s 0' % (group_dev[(s, 'm')],
                                                             group_dev[(s, 'm')])],
                            ['cmd', 'dmsetup', 'create', pd, '--table',
                             '0 {sectors:%s} linear %s 0' % (group_dev[(s, 'd')],
                                                             group_dev[(s, 'd')])],
                            ['cmd', 'dd', 'if=/dev/zero', 'of=/dev/mapper/' + pm, 'bs=4096',
                             'count=1', 'oflag=direct', 'status=none']],
                           [_dm_remove(pd), _dm_remove(pm)]))
        pool = dm(run, 'pool', s)
        feat = ' 1 error_if_no_space' if cfg['mode'] == 'smoke' else ''
        steps.append(_step('pool-%s' % s, 'slice %d: thin-pool' % s,
                           [['cmd', 'dmsetup', 'create', pool, '--table',
                             '0 {sectors:/dev/mapper/%s} thin-pool /dev/mapper/%s /dev/mapper/%s '
                             '%d {lwm:/dev/mapper/%s}%s' % (pd, pm, pd, POOL_BLOCK_SECTORS, pd,
                                                            feat)]],
                           [_dm_remove(pool)]))
        per = cfg['volume_bytes'] // cfg['slices'] // SECTOR
        t = dm(run, 't', s)
        steps.append(_step('thin-%s' % s, 'slice %d: thin 0 of %d sectors' % (s, per),
                           [['cmd', 'dmsetup', 'message', '/dev/mapper/' + pool, '0',
                             'create_thin 0'],
                            ['cmd', 'dmsetup', 'create', t, '--table',
                             '0 %d thin /dev/mapper/%s 0' % (per, pool)]],
                           [_dm_remove(t)]))
    vol = cfg['volume_bytes'] // SECTOR
    legs_txt = ' '.join('/dev/mapper/%s 0' % dm(run, 't', s) for s in range(cfg['slices']))
    steps.append(_step('raid0', 'striped over %d slice(s), chunk %d sectors' % (
        cfg['slices'], STRIPE_CHUNK_SECTORS),
        [['cmd', 'dmsetup', 'create', dm(run, 'r', 0), '--table',
          '0 %d striped %d %d %s' % (vol, cfg['slices'], STRIPE_CHUNK_SECTORS, legs_txt)]],
        [_dm_remove(dm(run, 'r', 0))]))
    steps.append(_step('nsdev', 'the ns-dev', [['cmd', 'dmsetup', 'create', dm(run, 'ns'),
                                                '--table', '0 %d linear %s 0' % (
                                                    vol, mapper(run, 'r', 0))]],
                       [_dm_remove(dm(run, 'ns'))]))
    steps += _port_steps(cfg, cfg['port_id_base'], cfg['cn_port'], 'CN')
    steps += _subsystem_steps(cfg, 'export', nqn(run, 'vol'), mapper(run, 'ns'),
                              cfg['export_hosts'], cfg['port_id_base'],
                              serial='DNVPERF%s' % run.upper()[:12])
    return steps


def export_of(cfg):
    """(nqn, address, port, nsid, size bytes) the hosts connect to."""
    return nqn(cfg['run'], 'vol'), cfg['addr'], cfg['cn_port'], 1, cfg['volume_bytes']


# -- operations on a built stack ---------------------------------------------------------------

def snapshot_steps(cfg, snap_id=1):
    """A snapshot of the volume: the ns-dev and every thin suspended (top down), create_snap of
    thin 0 in every pool, resumed (bottom up). No undo (the pools go at teardown)."""
    run = cfg['run']
    thins = [dm(run, 't', s) for s in range(cfg['slices'])]
    do = [['cmd', 'dmsetup', 'suspend', dm(run, 'ns')]]
    do += [['cmd', 'dmsetup', 'suspend', t] for t in thins]
    do += [['cmd', 'dmsetup', 'message', mapper(run, 'pool', s), '0',
            'create_snap %d 0' % snap_id] for s in range(cfg['slices'])]
    do += [['cmd', 'dmsetup', 'resume', t] for t in thins]
    do.append(['cmd', 'dmsetup', 'resume', dm(run, 'ns')])
    return [_step('snap%d' % snap_id, 'snapshot %d of thin 0 in every pool' % snap_id, do)]


def degrade_steps(cfg, s=0, g='d', l=1):
    """Leg l of group g of slice s failed and removed from its md array (mdadm --fail,
    --remove)."""
    if cfg['legs'] < 2:
        raise KstackError('a degraded array needs 2 legs or more')
    md = '/dev/md/' + md_name(cfg['run'], s, g)
    w = mapper(cfg['run'], 'w', s, g, l)
    return [_step('fail-%s%s%s' % (s, g, l), 'leg %d of %s failed and removed' % (l, md),
                  [['cmd', 'mdadm', '--manage', md, '--fail', w],
                   ['cmd', 'mdadm', '--manage', md, '--remove', w]])]


def rebuild_steps(cfg, dn_index, s=0, g='d', rate_kib_s=None, n=0):
    """The n-th new leg on DN dn_index (its device in backing, at offset n sides) added to group
    g of slice s: side, per-cntlr linear, export, connect, wrapper, mdadm --add; rate_kib_s: the
    array's own md/sync_speed_min and _max (never the global speed_limit), None = unlimited
    (_md_speed)."""
    run = cfg['run']
    if not cfg['legs'] <= dn_index < len(cfg['backing']):
        raise KstackError('a new leg goes to a DN that holds no leg (index %d to %d), not %d'
                          % (cfg['legs'], len(cfg['backing']) - 1, dn_index))
    b = cfg['backing'][dn_index]
    dev = '{loop%d}' % dn_index if b.get('file') else b['dev']
    size = side_bytes(cfg, g)
    sectors = size // SECTOR
    tag = 'n%dr%d' % (dn_index, n)
    side, x, w = dm(run, 's', s, g, tag), dm(run, 'x', s, g, tag), dm(run, 'w', s, g, tag)
    ln = leg_nqn(run, s, g, tag)
    pid = cfg['port_id_base'] + 1 + dn_index
    md = '/dev/md/' + md_name(run, s, g)
    steps = []
    if n == 0:
        if b.get('file'):
            steps.append(_step('back%d' % dn_index, 'loop device over %s' % b['file'],
                               [['truncate', b['file'], str(max(2 * size, 1 * GiB))],
                                ['capture', 'loop%d' % dn_index, 'losetup', '--find', '--show',
                                 '--direct-io=on', b['file']]],
                               [['cmd', 'losetup', '-d', '{loop%d}' % dn_index],
                                ['rm', b['file']]]))
        steps += _port_steps(cfg, pid, cfg['dn_port_base'] + dn_index, 'DN %d' % (dn_index + 1))
    steps.append(_step('side-%s' % tag, 'new side on DN %d' % (dn_index + 1),
                       [['cmd', 'dmsetup', 'create', side, '--table',
                         '0 %d linear %s %d' % (sectors, dev, n * sectors)],
                        ['cmd', 'dd', 'if=/dev/zero', 'of=/dev/mapper/' + side, 'bs=1M',
                         'count=%d' % SIDE_HEAD_ZERO_MIB, 'oflag=direct', 'status=none']],
                       [_dm_remove(side)]))
    steps.append(_step('cntlr-%s' % tag, 'per-cntlr linear of %s' % side,
                       [['cmd', 'dmsetup', 'create', x, '--table',
                         '0 %d linear /dev/mapper/%s 0' % (sectors, side)]],
                       [_dm_remove(x)]))
    steps += _subsystem_steps(cfg, 'leg-%s' % tag, ln, '/dev/mapper/' + x, [cfg['cn_host_nqn']],
                              pid)
    steps.append(_step('connect-%s' % tag, 'CN leg %s' % ln,
                       [['cmd', 'nvme', 'connect', '-t', 'tcp', '-a', cfg['addr'], '-s',
                         str(cfg['dn_port_base'] + dn_index), '-n', ln, '-q',
                         cfg['cn_host_nqn'], '-I', cfg['host_id'],
                         '--fast_io_fail_tmo=%d' % cfg['fast_io_fail_tmo'],
                         '--ctrl-loss-tmo=%d' % cfg['ctrl_loss_tmo']], ['ns', 'leg' + tag, ln]],
                       [['cmd', 'nvme', 'disconnect', '-n', ln]]))
    steps.append(_step('wrap-%s' % tag, 'leg wrapper over {leg%s}' % tag,
                       [['cmd', 'dmsetup', 'create', w, '--table',
                         '0 {sectors:{leg%s}} linear {leg%s} 0' % (tag, tag)]],
                       [_dm_remove(w)]))
    do = _md_speed(md, rate_kib_s)
    do.append(['cmd', 'mdadm', '--manage', md, '--add', '/dev/mapper/' + w])
    # the undo takes the leg out only if it is still a member (a later rebuild fails and removes
    # it itself), then zeroes its superblock
    steps.append(_step('add-%s' % tag, 'new leg added to %s (a rebuild)' % md, do,
                       [['mdout', md, '/dev/mapper/' + w],
                        ['cmd', 'mdadm', '--zero-superblock', '/dev/mapper/' + w]]))
    return steps


def check_steps(cfg, s=0, g='d'):
    """md's full-scan check of a group (echo check > md/sync_action) at md's default speeds (a
    rebuild before it set the array's own): its rate is the table's check-rate."""
    md = '/dev/md/' + md_name(cfg['run'], s, g)
    return [_step('check-%s%s' % (s, g), 'md check of %s' % md,
                  _md_speed(md, 'system') + [['write', '{mdsys:%s}/sync_action' % md, 'check']])]


# -- what is left after the teardown, pure parsers --------------------------------------------------

def dm_left(dmsetup_ls, run):
    """Device-mapper names of the run in `dmsetup ls` output."""
    pre = 'dnvperf-%s-' % run
    return [ln.split()[0] for ln in (dmsetup_ls or '').splitlines()
            if ln.split() and ln.split()[0].startswith(pre)]


def md_left(md_links, run):
    """md names of the run among /dev/md/ entries."""
    return [n for n in md_links if n.startswith('dnvperf%ss' % run)]


def nvmet_left(subsystems, ports_links, run):
    """The run's nvmet subsystems and port links (names under configfs)."""
    pre = '%s:%s:' % (KIT_NQN_PREFIX, run)
    return [n for n in list(subsystems) + list(ports_links) if n.startswith(pre)]


def loops_left(losetup_a, files):
    return [ln for ln in (losetup_a or '').splitlines() if any(f in ln for f in files)]


# -- the executor (a marked test machine only) ------------------------------------------------------

_PH_RE = re.compile(r'\{(sectors|lwm|mdsys):([^{}]+)\}|\{([a-z0-9]+)\}')


def change_refusal(marker_text, osrelease):
    """Why kernel objects may not be made here, or None (pure): marker_text is the marker's
    content (None: missing), osrelease the kernel's release. The kit's machine is set up with the
    role perf (scripts/vm-setup.sh --perf: roles=...,perf); a WSL2 kernel (release "...-microsoft-
    standard-WSL2") is the lane's, shared with the build host and every lane distro."""
    if marker_text is None:
        return '%s does not exist (not a test machine)' % MARKER
    if 'microsoft' in (osrelease or '').lower():
        return ('kernel %s is a WSL2 kernel (the lane\'s, shared with the build host): main\'s '
                'kernel stack never runs there (perf/README.md, working choice 3)'
                % (osrelease or '').strip())
    roles = ''
    for line in marker_text.splitlines():
        if line.startswith('roles='):
            roles = line[len('roles='):].strip()
    if 'perf' not in roles.split(','):
        return ('the marker %s has roles=%s, not the role perf (scripts/vm-setup.sh --perf sets '
                'up the kit\'s machine)' % (MARKER, roles or '-'))
    return None


class Executor:
    """Runs steps on the machine with a registry: every step is written (state "pending")
    before its first action and marked "done" after its last; the variables it captured are
    kept, so that a new process (kernel.py --clean) can undo it."""

    def __init__(self, registry, log=None, timeout=UNDO_TIMEOUT_S):
        self.registry = registry
        self.log = log or (lambda msg: print(msg, flush=True))
        self.timeout = timeout
        self.retry_s = UNDO_RETRY_S
        self.doc = {'steps': [], 'vars': {}}
        if os.path.exists(registry):
            with open(registry) as f:
                self.doc = json.load(f)

    # -- guard, registry, placeholders ------------------------------------------------------------

    @staticmethod
    def guard(changes=False):
        """Refuse without the marker or root; changes (making objects, not undoing them): also
        without the role perf and on a WSL2 kernel (change_refusal)."""
        try:
            with open(MARKER) as f:
                marker = f.read()
        except OSError:
            marker = None
        try:
            with open(OSRELEASE) as f:
                release = f.read()
        except OSError:
            release = ''
        why = change_refusal(marker, release) if changes else (
            None if marker is not None else '%s does not exist (not a test machine)' % MARKER)
        if why:
            raise KstackError('refusing kernel changes: %s' % why)
        if os.geteuid() != 0:
            raise KstackError('the kernel stack needs root')

    def save(self):
        os.makedirs(os.path.dirname(os.path.abspath(self.registry)), exist_ok=True)
        tmp = self.registry + '.tmp'
        with open(tmp, 'w') as f:
            json.dump(self.doc, f, indent=1)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, self.registry)

    def _sh(self, argv, timeout=None, capture=False):
        self.log('kstack: %s' % ' '.join(argv))
        p = subprocess.run(argv, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                           timeout=timeout or self.timeout, stdin=subprocess.DEVNULL)
        if p.returncode != 0:
            raise KstackError('%s: rc %d: %s' % (' '.join(argv), p.returncode,
                                                  (p.stderr or p.stdout).strip()[-400:]))
        return p.stdout.strip()

    def resolve(self, text):
        def one(m):
            if m.group(3):
                v = self.doc['vars'].get(m.group(3))
                if v is None:
                    raise KstackError('no value for {%s}' % m.group(3))
                return v
            dev = self.resolve(m.group(2))
            if m.group(1) == 'mdsys':
                return '/sys/block/%s/md' % os.path.basename(os.path.realpath(dev))
            n = int(self._sh(['blockdev', '--getsz', dev]))
            if m.group(1) == 'sectors':
                return str(n)
            return str(max(1, n // POOL_BLOCK_SECTORS // 2))
        prev = None
        while prev != text:
            prev, text = text, _PH_RE.sub(one, text)
        return text

    def _head_of(self, want_nqn, timeout=30.0):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            base = '/sys/class/nvme-subsystem'
            for sub in os.listdir(base) if os.path.isdir(base) else []:
                try:
                    with open(os.path.join(base, sub, 'subsysnqn')) as f:
                        if f.read().strip() != want_nqn:
                            continue
                except OSError:
                    continue
                for ent in sorted(os.listdir(os.path.join(base, sub))):
                    if re.match(r'^nvme\d+n\d+$', ent):
                        try:
                            with open(os.path.join(base, sub, ent, 'nsid')) as f:
                                if f.read().strip() == '1':
                                    return '/dev/' + ent
                        except OSError:
                            continue
            time.sleep(0.2)
        raise KstackError('no head device for %s namespace 1' % want_nqn)

    def act(self, a):
        kind = a[0]
        if kind == 'cmd':
            self._sh([self.resolve(x) for x in a[1:]])
        elif kind == 'capture':
            self.doc['vars'][a[1]] = self._sh([self.resolve(x) for x in a[2:]])
        elif kind == 'ns':
            self.doc['vars'][a[1]] = self._head_of(self.resolve(a[2]))
        elif kind == 'mkdir':
            os.mkdir(self.resolve(a[1]))
        elif kind == 'rmdir':
            os.rmdir(self.resolve(a[1]))
        elif kind == 'write':
            with open(self.resolve(a[1]), 'w') as f:
                f.write(self.resolve(a[2]))
        elif kind == 'symlink':
            os.symlink(self.resolve(a[1]), self.resolve(a[2]))
        elif kind == 'unlink':
            os.unlink(self.resolve(a[1]))
        elif kind == 'modprobe':
            if not os.path.isdir('/sys/module/%s' % a[1]):
                self._sh(['modprobe', a[1]])
                self.doc.setdefault('modules_loaded', []).append(a[1])
        elif kind == 'truncate':
            path = self.resolve(a[1])
            os.makedirs(os.path.dirname(path), exist_ok=True)
            with open(path, 'ab') as f:
                f.truncate(int(a[2]))
        elif kind == 'rm':
            os.unlink(self.resolve(a[1]))
        elif kind == 'mdout':
            md, dev = self.resolve(a[1]), self.resolve(a[2])
            if self.md_member(md, dev):
                self._sh(['mdadm', '--manage', md, '--fail', dev])
                self._sh(['mdadm', '--manage', md, '--remove', dev])
            else:
                self.log('kstack: %s is not a member of %s: nothing to take out' % (dev, md))
        else:
            raise KstackError('unknown action %r' % (kind,))

    @staticmethod
    def md_member(md, dev):
        """True when dev is a member (in sync, faulty or spare) of the running array md
        (/sys/block/<mdN>/md/dev-<kernel name of dev>)."""
        mdn = os.path.basename(os.path.realpath(md))
        kn = os.path.basename(os.path.realpath(dev))
        return os.path.isdir('/sys/block/%s/md/dev-%s' % (mdn, kn))

    def _settle(self):
        try:
            self._sh(['udevadm', 'settle', '--timeout=10'])
        except (KstackError, OSError, subprocess.SubprocessError) as e:
            self.log('kstack: udevadm settle: %s' % e)

    def undo_action(self, a):
        """One undo action of a done step, tried UNDO_TRIES times (udevadm settle between)."""
        for i in range(UNDO_TRIES):
            try:
                return self.act(a)
            except (KstackError, OSError, subprocess.SubprocessError) as e:
                if i + 1 == UNDO_TRIES:
                    raise
                self.log('kstack: %s: %s; again after udevadm settle' % (' '.join(a), e))
                self._settle()
                time.sleep(self.retry_s)

    # -- up and down ------------------------------------------------------------------------------

    def run(self, steps):
        """Run steps in order; each is in the registry before it starts."""
        self.guard(changes=True)
        for st in steps:
            rec = dict(st)
            rec['state'] = 'pending'
            self.doc['steps'].append(rec)
            self.save()
            self.log('kstack step %s: %s' % (st['id'], st['what']))
            for a in st['do']:
                self.act(a)
            rec['state'] = 'done'
            self.save()

    def teardown(self):
        """Undo every step in reverse. A done step's undo actions run in order, each retried
        (undo_action), the count done kept in the step ("undone"), so that a later teardown goes
        on from the action that failed. A pending step may have made only some of its objects:
        every undo action of it is tried, its failures logged. Removes the registry once nothing
        is left (none was written when run()'s guard refused before the first step: nothing to
        undo, nothing left); else KstackError naming the step that could not be undone and what
        is still recorded."""
        self.guard()
        while self.doc['steps']:
            st = self.doc['steps'][-1]
            undo = st.get('undo') or []
            if st.get('state') == 'done':
                while int(st.get('undone', 0)) < len(undo):
                    a = undo[int(st.get('undone', 0))]
                    try:
                        self.undo_action(a)
                    except (KstackError, OSError, subprocess.SubprocessError) as e:
                        left = [x['id'] for x in self.doc['steps']]
                        raise KstackError('undo of step %s (%s) failed at %s: %s; left: %s'
                                          % (st['id'], st['what'], ' '.join(a), e,
                                             ', '.join(left)))
                    st['undone'] = int(st.get('undone', 0)) + 1
                    self.save()
            else:
                for a in undo:
                    try:
                        self.act(a)
                    except (KstackError, OSError, subprocess.SubprocessError) as e:
                        self.log('kstack: pending step %s: %s not needed or not possible (%s)'
                                 % (st['id'], ' '.join(a), e))
            self.doc['steps'].pop()
            self.save()
        if not os.path.exists(self.registry):
            self.log('kstack: no registry %s: nothing was made' % self.registry)
            return
        os.unlink(self.registry)
        self.log('kstack: everything undone, registry %s removed' % self.registry)


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.split('\n\n')[0],
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument('--clean', metavar='REGISTRY', help='undo what a registry records, in '
                    'reverse; exit 0 once nothing is left (scripts/vm/clean.sh)')
    ap.add_argument('--plan', action='store_true', help='print the steps of a configuration')
    ap.add_argument('--run', default='plan1')
    ap.add_argument('--mode', default='full', choices=('smoke', 'full'))
    ap.add_argument('--legs', type=int, default=2)
    ap.add_argument('--slices', type=int, default=1)
    ap.add_argument('--volume-gib', type=int, default=64)
    ap.add_argument('--data-gib', type=int, default=128)
    a = ap.parse_args(argv)
    if a.clean:
        try:
            Executor(a.clean).teardown()
        except KstackError as e:
            print('kernel.py --clean: %s' % e, file=sys.stderr)
            return 1
        return 0
    if a.plan:
        backing = ([{'file': '/var/tmp/dnvtest/perf/kstack/%s/dn%d.img' % (a.run, i + 1)}
                    for i in range(4)] if a.mode == 'smoke'
                   else [{'dev': '/dev/<drive %d>' % (i + 1)} for i in range(4)])
        cfg = config(a.run, a.mode, a.legs, a.slices, a.volume_gib * GiB,
                     a.data_gib * GiB // a.slices, backing, KIT_NQN_PREFIX + ':host.kcn',
                     '00000000-0000-0000-0000-000000000000', [KIT_NQN_PREFIX + ':host.k'])
        for st in build_steps(cfg):
            print('%-16s %s' % (st['id'], st['what']))
            for x in st['do']:
                print('%16s   do   %s' % ('', ' '.join(x)))
            for x in st['undo']:
                print('%16s   undo %s' % ('', ' '.join(x)))
        return 0
    ap.error('--clean REGISTRY or --plan')
    return 2


if __name__ == '__main__':
    sys.exit(main())

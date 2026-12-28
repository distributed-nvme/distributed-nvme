# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Stack 4 as a Stack: kernel.py's steps run by its Executor with a registry under
/var/tmp/dnvtest/perf/<run>/kstack.json (scripts/vm/clean.sh finds it there).

The runner skips a kernel case on a layout whose kernel_stack.mode is "skip" (the lane's:
perf/README.md, working choice 3) and writes its rows "n/a: lane (shared kernel)". A layout that
runs it says "smoke" (loop devices over sparse files under the registry's folder, never a drive)
or "full" (the drives' kernel devices: a pcie disk's namespace on the kernel NVMe driver, or an
aio-dev disk's path), whatever its numbers; the executor's guard refuses a WSL2 kernel and a
machine without the role perf at the bring-up (kernel.change_refusal), before anything is made.
The hosts are the kit's: the lab's kernel host NQN (fio) and the spdk_nvme_perf host NQN; the CN
legs connect with the kit's own CN host NQN.
"""

import os
import re
import time

from .. import KIT_NQN_PREFIX, KSTACK_ROOT
from .. import drives
from .. import layout as playout
from . import kernel
from .common import Export, Stack, kit_hosts

MiB = 1 << 20
GiB = 1 << 30
KCN_HOST = KIT_NQN_PREFIX + ':host.kcn'
MD_WAIT_S = 6 * 3600.0


def kernel_device(bdf, sysfs='/sys'):
    """The block device of namespace 1 of the PCIe NVMe controller at bdf on the kernel driver
    (reads sysfs): the controller's own nvmeXnY without the kernel's native multipath; with it,
    the head of the controller's subsystem (its number is the subsystem's, which need not be
    the controller's)."""
    base = os.path.join(sysfs, 'bus', 'pci', 'devices', bdf, 'nvme')
    for ctrl in sorted(os.listdir(base)) if os.path.isdir(base) else []:
        for ent in sorted(os.listdir(os.path.join(base, ctrl))):
            if re.match(r'^%sn1$' % re.escape(ctrl), ent):
                return '/dev/' + ent
        subs = os.path.join(sysfs, 'class', 'nvme-subsystem')
        for sub in sorted(os.listdir(subs)) if os.path.isdir(subs) else []:
            if not os.path.exists(os.path.join(subs, sub, ctrl)):
                continue
            for ent in sorted(os.listdir(os.path.join(subs, sub))):
                if re.match(r'^nvme\d+n1$', ent):
                    return '/dev/' + ent
        return '/dev/%sn1' % ctrl
    raise RuntimeError('PCI device %s has no kernel NVMe controller (the kernel phase needs the '
                       'drives on the nvme driver)' % bdf)


class KernelStack(Stack):
    stack = 'kernel'

    def floor_target(self):
        """The kernel driver's device floor (fio on the drive) of a pcie disk: this case runs in
        the phase that has the drives on the kernel driver. ('dev', path) or ('na', why)."""
        d = playout.dn_disk(self.layout, self.dn_names()[0])
        if d['kind'] == 'pcie':
            return 'dev', kernel_device(d['traddr'])
        if d['kind'] == 'aio-dev':
            return 'na', 'n/a: an aio-dev disk: the raw case measures its kernel floor'
        return 'na', 'n/a: lane (no drive: the DN disk is an image file)'

    def drive_counters(self):
        """/proc/diskstats of the drives (or the smoke's loop devices) the stack's legs sit on,
        summed (drives.py); None before the bring-up or if unreadable."""
        ex = getattr(self, 'ex', None)
        if ex is None:
            return None
        devs = set()
        for i, b in enumerate(self.kcfg['backing']):
            dev = b.get('dev') or ex.doc['vars'].get('loop%d' % i)
            if dev:
                devs.add(os.path.basename(os.path.realpath(dev)))
        try:
            with open('/proc/diskstats') as f:
                return drives.diskstats_counts(f.read(), devs)
        except OSError:
            return None

    def up(self):
        from dnvlab import names
        ks = playout.section(self.rc.layout, 'kernel_stack')
        mode = ks['mode']
        self.make_world()                   # the record's hosts; no process starts
        self.run_id = self.rc.run_id + ('c%d' % self.rc.case_index)
        root = os.path.join(KSTACK_ROOT, self.run_id)
        backing = []
        for n in self.dn_names():
            d = playout.dn_disk(self.layout, n)
            if mode == 'smoke':
                backing.append({'file': os.path.join(root, '%s.img' % n)})
            elif d['kind'] == 'aio-dev':
                backing.append({'dev': d['path']})
            elif d['kind'] == 'pcie':
                backing.append({'dev': kernel_device(d['traddr'])})
            else:
                raise RuntimeError('kernel stack mode full on an image disk (%s): use smoke'
                                   % n)
        legs, slices = int(self.cfg['legs']), int(self.cfg['slices'])
        self.kcfg = kernel.config(
            self.run_id, mode, legs, slices, self.volume_mib() * MiB,
            self.data_mib() * MiB, backing, KCN_HOST, names.nvme_host_id(KCN_HOST), kit_hosts(),
            dn_port_base=int(ks['dn_port_base']), cn_port=int(ks['cn_port']),
            port_id_base=int(ks['port_id_base']))
        from common import log  # noqa: E402  (mirror/test/harness)
        self.ex = kernel.Executor(os.path.join(root, 'kstack.json'), log=lambda m: log(m))
        self.ex.run(kernel.build_steps(self.kcfg))
        self.members = [kernel.mapper(self.run_id, 'w', 0, 'd', 1)] if legs > 1 else []
        self.new_legs = 0
        self.snap_id = 0
        nqn, addr, port, nsid, size = kernel.export_of(self.kcfg)
        self.export = Export(nqn, addr, port, nsid, size, kernel.POOL_BLOCK_SECTORS * 512)
        return self.export

    def md(self, s=0, g='d'):
        return '/dev/md/' + kernel.md_name(self.run_id, s, g)

    def md_sys(self, md):
        return '/sys/block/%s/md' % os.path.basename(os.path.realpath(md))

    def wait_idle(self, md, timeout=MD_WAIT_S):
        path = os.path.join(self.md_sys(md), 'sync_action')
        deadline = time.monotonic() + timeout
        busy_seen = False
        while time.monotonic() < deadline:
            with open(path) as f:
                v = f.read().strip()
            if v != 'idle':
                busy_seen = True
            elif busy_seen or time.monotonic() > deadline - timeout + 2.0:
                return
            time.sleep(0.2)
        raise RuntimeError('%s did not go idle within %.0f s' % (md, timeout))

    def store_ok(self):
        out = []
        with open('/proc/mdstat') as f:
            stat = f.read()
        if '_' in ''.join(ln for ln in stat.splitlines() if '[' in ln and 'U' in ln):
            out.append('/proc/mdstat shows a missing member')
        for s in range(int(self.cfg['slices'])):
            res = self.ex._sh(['dmsetup', 'status', kernel.dm(self.run_id, 'pool', s)])
            if 'Fail' in res or 'out_of_data_space' in res:
                out.append('pool %d: %s' % (s, res))
        return out

    # -- extended ---------------------------------------------------------------------------------

    def snapshot(self, name):
        self.snap_id += 1
        self.ex.run(kernel.snapshot_steps(self.kcfg, self.snap_id))
        return None

    def delete_snapshot(self, name):
        for s in range(int(self.cfg['slices'])):
            self.ex._sh(['dmsetup', 'message', kernel.mapper(self.run_id, 'pool', s), '0',
                         'delete %d' % self.snap_id])
        return None

    def degrade(self):
        if not self.members:
            return 'n/a: one leg, no array'
        self.ex.run(kernel.degrade_steps(self.kcfg, l=1))
        return None

    def undegrade(self):
        w = self.members[0]
        self.ex.run([kernel._step('readd-%d' % time.monotonic_ns(), '%s re-added' % w,
                                  [['cmd', 'mdadm', '--manage', self.md(), '--re-add', w]])])
        self.wait_idle(self.md())
        return None

    def rebuild(self, rate_mib_s=None, during=None):
        """A new leg on the first DN that holds none (mdadm --add after the current second
        member failed and removed): a full recovery; {seconds, mib, rate_cap_mib_s, during}."""
        if not self.members:
            return 'n/a: one leg, no array'
        legs = int(self.cfg['legs'])
        if legs >= len(self.kcfg['backing']):
            return 'n/a: no DN without a leg (the layout needs one more DN)'
        cur = self.members[-1]
        self.ex.run([kernel._step('fail-%d' % self.new_legs, '%s failed and removed' % cur,
                                  [['cmd', 'mdadm', '--manage', self.md(), '--fail', cur],
                                   ['cmd', 'mdadm', '--manage', self.md(), '--remove', cur]])])
        bg = during() if during is not None else None
        t0 = time.monotonic()
        self.ex.run(kernel.rebuild_steps(self.kcfg, legs, rate_kib_s=(rate_mib_s or 0) * 1024
                                         or None, n=self.new_legs))
        self.wait_idle(self.md())
        secs = time.monotonic() - t0
        self.members[-1] = kernel.mapper(self.run_id, 'w', 0, 'd', 'n%dr%d' % (legs,
                                                                              self.new_legs))
        self.new_legs += 1
        mib = self.data_mib()
        return {'seconds': round(secs, 3), 'mib': mib, 'mib_s': round(mib / secs, 1),
                'rate_cap_mib_s': rate_mib_s, 'during': bg}

    def check_rate(self):
        if not self.members:
            return 'n/a: one leg, no array'
        t0 = time.monotonic()
        self.ex.run(kernel.check_steps(self.kcfg))
        self.wait_idle(self.md())
        secs = time.monotonic() - t0
        return {'seconds': round(secs, 3), 'mib': self.data_mib(),
                'mib_s': round(self.data_mib() / secs, 1) if secs else None}

    # -- teardown ---------------------------------------------------------------------------------

    def down(self):
        import subprocess
        probs = list(self.disconnect())
        try:
            self.ex.teardown()
        except Exception as e:  # noqa: BLE001 - what is left is named
            return probs + ['kernel stack teardown: %s' % e]
        ls = subprocess.run(['dmsetup', 'ls'], stdout=subprocess.PIPE, text=True).stdout
        probs += ['dm %s left' % n for n in kernel.dm_left(ls, self.run_id)]
        mdl = os.listdir('/dev/md') if os.path.isdir('/dev/md') else []
        probs += ['md %s left' % n for n in kernel.md_left(mdl, self.run_id)]
        subs = os.listdir(os.path.join(kernel.CONFIGFS, 'subsystems')) \
            if os.path.isdir(os.path.join(kernel.CONFIGFS, 'subsystems')) else []
        probs += ['nvmet %s left' % n for n in kernel.nvmet_left(subs, [], self.run_id)]
        lo = subprocess.run(['losetup', '-a'], stdout=subprocess.PIPE, text=True).stdout
        files = [b['file'] for b in self.kcfg['backing'] if b.get('file')]
        probs += ['loop %s left' % x for x in kernel.loops_left(lo, files)]
        return probs

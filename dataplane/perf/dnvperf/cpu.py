# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""CPU of a point: the whole box from /proc/stat, and every SPDK process's reactors
from framework_get_reactors. The arithmetic is pure; Sampler reads on the machine.

Whole box (every stack, the common denominator): the busy jiffies of each CPU (all but idle and
iowait) between two samples -> CPU microseconds per IO, split into the host's CPUs (fio's: the
CPUs the point's jobs ran on; a spdk_nvme_perf point has none, so no figures of fio's CPUs) and
the rest. For the kernel stack (stack 4) this is the only CN figure: its CN work runs in kernel
threads that no layout pins.

SPDK reactors (stacks 1 to 3): framework_get_reactors gives per lcore "busy" and "idle" in TSC
ticks (spdk-26.09/lib/event/app_rpc.c); the busy fraction of an lcore is delta busy / delta
(busy + idle). A busy-polling reactor counts as busy only while a poller did work, so this is the
work, not the 100 % the OS shows. "CN busy cores" is the sum over the primary CN's lcores; "IOPS
per CN core" is IOPS / CN busy cores. A DN lcore above 90 % busy is noted (the point is
DN-bound); so are fio's CPUs when they were busy above 90 % of the window (host-bound: the
kernel host, not the CN, was the limit).

The window of a timed point lies inside its measured runtime (runner.Bench: the samples are
taken after the tool's start-up and its ramp, and before its end), and its IO count is the
point's IOPS times the window, so that the CPU per IO and the CN's busy share are those of the
steady state the IOPS are. A process that does not answer framework_get_reactors is named in
the point's "missing" (sanity.py fails the point for it).
"""

import time

USER_HZ = 100           # /proc/stat's unit (sysconf(_SC_CLK_TCK) on Linux)
DN_BOUND = 0.9
HOST_BOUND = 0.9


def parse_proc_stat(text):
    """{cpu id: (busy jiffies, total jiffies)} of /proc/stat's per-CPU lines."""
    out = {}
    for line in (text or '').splitlines():
        if not line.startswith('cpu') or line.startswith('cpu '):
            continue
        f = line.split()
        try:
            cpu = int(f[0][3:])
            vals = [int(x) for x in f[1:]]
        except ValueError:
            continue
        idle = vals[3] + (vals[4] if len(vals) > 4 else 0)
        # guest and guest_nice (fields 9, 10) are already counted in user and nice
        total = sum(vals[:8])
        out[cpu] = (total - idle, total)
    return out


def box_delta(before, after, host_cpus=()):
    """{busy_s, host_busy_s, other_busy_s, cpus} between two parse_proc_stat() samples."""
    host = set(host_cpus)
    busy = hb = 0
    for cpu, (b1, _t1) in after.items():
        b0 = before.get(cpu, (b1, 0))[0]
        d = max(0, b1 - b0)
        busy += d
        if cpu in host:
            hb += d
    return {'busy_s': round(busy / float(USER_HZ), 3), 'host_busy_s': round(hb / float(USER_HZ), 3),
            'other_busy_s': round((busy - hb) / float(USER_HZ), 3), 'cpus': len(after)}


def us_per_io(busy_s, ios):
    return round(busy_s * 1e6 / ios, 2) if ios else None


def reactor_delta(before, after):
    """{lcore: busy fraction} between two framework_get_reactors answers of one process (None
    when the process restarted in between: another pid)."""
    if not before or not after or before.get('pid') != after.get('pid'):
        return None
    b = {r['lcore']: r for r in before.get('reactors') or []}
    out = {}
    for r in after.get('reactors') or []:
        r0 = b.get(r['lcore'])
        if r0 is None:
            continue
        db = max(0, int(r['busy']) - int(r0['busy']))
        di = max(0, int(r['idle']) - int(r0['idle']))
        out[int(r['lcore'])] = round(db / float(db + di), 4) if db + di else 0.0
    return out


def summarize(proc_fracs, roles, primary_cn, iops):
    """The CPU figures of a point: {cn_busy (cores), iops_per_cn_core, dn_max (the busiest DN
    lcore), dn_bound, by_proc {name: {lcore: fraction}}} from {process: {lcore: fraction}} and
    {process: role}."""
    cn = proc_fracs.get(primary_cn) if primary_cn else None
    cn_busy = round(sum(cn.values()), 3) if cn else None
    dn_vals = [v for n, fr in proc_fracs.items() if roles.get(n) == 'dn' and fr
               for v in fr.values()]
    dn_max = max(dn_vals) if dn_vals else None
    return {'cn_busy': cn_busy,
            'iops_per_cn_core': round(iops / cn_busy, 1) if cn_busy and iops else None,
            'dn_max': dn_max, 'dn_bound': bool(dn_max is not None and dn_max > DN_BOUND),
            'by_proc': proc_fracs}


def window_rate(iops, ios, window_s):
    """The IO rate over a CPU window: its IOs over its seconds (iops without them). The CN's
    busy share is the window's, so IOPS per CN core is this rate over it: the IOs per busy CN
    core-second. A timed point's IOs are its IOPS times the window, so the rate is its IOPS; a
    sized point's window holds fio's start-up too, where the CN idles, and fio's IOPS (over its
    IO time only) over that share would overstate IOPS per CN core by the window's share of
    start-up (the lane's 4 KiB overwrites: 1.1 million). Pure."""
    if ios and window_s and window_s > 0:
        return ios / float(window_s)
    return iops


def host_share(host_busy_s, host_cpus, window_s):
    """The busy share of fio's CPUs over a window (None without CPUs or a window)."""
    if not host_cpus or not window_s or window_s <= 0:
        return None
    return round(host_busy_s / (float(len(host_cpus)) * window_s), 3)


class Sampler:
    """Samples of the box and of every SPDK process of a stack around one point. clients:
    {process name: an RPC client}; roles: {process name: cn|dn|host}; factory: name -> a new
    client of that process (fork). An RPC client is not thread-safe (dnv_rpc.Client: one per
    thread), so a Sampler is used by one thread; another thread takes a fork."""

    def __init__(self, clients, roles, primary_cn, host_cpus, stat_path='/proc/stat',
                 clock=time.monotonic, factory=None):
        self.clients = clients
        self.roles = roles
        self.primary_cn = primary_cn
        self.host_cpus = list(host_cpus)
        self.stat_path = stat_path
        self.clock = clock
        self.factory = factory

    def fork(self):
        """A Sampler of the same processes, roles and CPUs whose clients are new ones (factory's),
        for another thread; its samples and this one's compare (delta). ValueError when this one
        has clients but no factory: sharing them across threads is not safe."""
        if self.clients and self.factory is None:
            raise ValueError('a Sampler of SPDK processes forks only with a client factory')
        return Sampler({n: self.factory(n) for n in self.clients}, dict(self.roles),
                       self.primary_cn, self.host_cpus, self.stat_path, self.clock, self.factory)

    def close(self):
        """Close the clients' connections (each one's close, if it has one)."""
        for c in self.clients.values():
            close = getattr(c, 'close', None)
            if close is None:
                continue
            try:
                close()
            except Exception:  # noqa: BLE001 - a connection already gone
                pass

    def _stat(self):
        with open(self.stat_path) as f:
            return parse_proc_stat(f.read())

    def _reactors(self, missing):
        out = {}
        for n, c in self.clients.items():
            try:
                out[n] = c.call('framework_get_reactors')
            except Exception as e:  # noqa: BLE001 - a process that does not answer is noted
                missing.append('%s: %s' % (n, e))
                out[n] = None
        return out

    def sample(self):
        """One sample: {t, stat, reactors, missing}."""
        missing = []
        return {'t': self.clock(), 'stat': self._stat(), 'reactors': self._reactors(missing),
                'missing': missing}

    def before(self):
        return self.sample()

    def after(self, b, iops, ios, host_cpus=None):
        """The CPU figures from b to now over ios IOs (a run's whole span)."""
        return self.delta(b, self.sample(), iops, ios, host_cpus)

    def delta(self, b, a, iops, ios, host_cpus=None):
        """The CPU figures between samples b and a, with iops the point's rate and ios the IOs
        done in that window: cpu.summarize's (IOPS per CN core over window_rate), the box's busy
        seconds and CPU microseconds per IO, window_s, host_share and host_bound (fio's CPUs
        above HOST_BOUND busy), missing (the processes that did not answer), expect_cn (the
        primary CN is sampled: its busy share is owed). host_cpus: fio's CPUs of this point (the
        ones its jobs ran on; default the Sampler's), recorded as "host_cpus"; empty: a point
        fio did not run (spdk_nvme_perf's), whose figures of fio's CPUs are None."""
        hc = list(self.host_cpus if host_cpus is None else host_cpus)
        box = box_delta(b['stat'], a['stat'], hc)
        fr = {n: reactor_delta(b['reactors'].get(n), a['reactors'].get(n)) for n in self.clients}
        window = round(a['t'] - b['t'], 3)
        out = summarize({n: v for n, v in fr.items() if v is not None}, self.roles,
                        self.primary_cn, window_rate(iops, ios, window))
        share = host_share(box['host_busy_s'], hc, window)
        out.update({'box_busy_s': box['busy_s'],
                    'host_busy_s': box['host_busy_s'] if hc else None,
                    'box_us_per_io': us_per_io(box['busy_s'], ios),
                    'host_us_per_io': us_per_io(box['host_busy_s'], ios) if hc else None,
                    'other_us_per_io': us_per_io(box['other_busy_s'], ios),
                    'host_cpus': hc, 'window_s': window, 'ios': ios, 'host_share': share,
                    'host_bound': bool(share is not None and share > HOST_BOUND),
                    'missing': sorted(set((b.get('missing') or []) + (a.get('missing') or []))),
                    'expect_cn': bool(self.primary_cn and self.primary_cn in self.clients)})
        return out

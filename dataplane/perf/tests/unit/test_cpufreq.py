# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of perf/dnvperf/cpufreq.py on fake sysfs trees: a machine without frequency
control (WSL2, a virtual instance), an intel_pstate box set to "performance" (its EPP following,
as the driver does), a CPU that refuses, a layout that does not ask, an offline CPU, a dry
record (run_perf.py --resolve-only), and the header's lines of every record, read back from
perf.json too. Pure: no write reaches the real /sys."""

import errno
import json
import os
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvperf import cpufreq as F  # noqa: E402


class Tree:
    """devices/system/cpu of a fake sysfs."""

    def __init__(self, root, cpus, online=None):
        self.base = os.path.join(root, 'devices', 'system', 'cpu')
        os.makedirs(os.path.join(self.base, 'cpufreq'))     # present and empty on WSL2
        for c in range(cpus):
            os.makedirs(os.path.join(self.base, 'cpu%d' % c))
        with open(os.path.join(self.base, 'online'), 'w') as f:
            f.write((online or ('0-%d' % (cpus - 1))) + '\n')

    def freq(self, c, driver='intel_pstate', governor='powersave',
             available='performance powersave', epp='balance_performance'):
        d = os.path.join(self.base, 'cpu%d' % c, 'cpufreq')
        os.makedirs(d, exist_ok=True)
        for k, v in (('scaling_driver', driver), ('scaling_governor', governor),
                     ('scaling_available_governors', available),
                     ('energy_performance_preference', epp)):
            if v is not None:
                with open(os.path.join(d, k), 'w') as f:
                    f.write(v + '\n')


def pstate_writer(refuse=()):
    """A writer like intel_pstate's: the governor taken (and EPP set to performance with it),
    or EINVAL for the CPUs of refuse."""
    calls = []

    def write(path, text):
        calls.append((path, text))
        cpu = int(path.split(os.sep)[-3][3:])
        if cpu in refuse:
            raise OSError(errno.EINVAL, 'Invalid argument')
        with open(path, 'w') as f:
            f.write(text + '\n')
        epp = os.path.join(os.path.dirname(path), 'energy_performance_preference')
        if os.path.exists(epp):
            with open(epp, 'w') as f:
                f.write('performance\n')
    write.calls = calls
    return write


def never(path, text):
    raise AssertionError('wrote %s' % path)


class Cpufreq(unittest.TestCase):

    def setUp(self):
        self.d = tempfile.TemporaryDirectory()
        self.sys = self.d.name

    def tearDown(self):
        self.d.cleanup()

    def test_no_frequency_control(self):
        """WSL2: cpufreq/ empty, no cpu<N>/cpufreq: recorded as such, nothing written, no
        problem, even when the layout asks."""
        Tree(self.sys, 8)
        rec = F.apply('performance', self.sys, never)
        self.assertEqual((rec['control'], rec['after'], rec['problem']), (False, None, None))
        self.assertEqual(rec['before'], {c: None for c in range(8)})
        self.assertEqual(F.lines(rec), [
            'CPU frequency: no frequency control (no cpufreq on any CPU: a virtual machine or '
            'WSL2); nothing set (the layout asks for performance)'])
        self.assertTrue(F.lines(F.apply(None, self.sys, never))[0].endswith('nothing set'))

    def test_set_to_performance(self):
        """An intel_pstate box: every CPU set, read back; EPP follows (the driver's, not the
        kit's); both records in the header."""
        t = Tree(self.sys, 4)
        for c in range(4):
            t.freq(c)
        t.freq(3, governor='performance', epp='performance')
        w = pstate_writer()
        rec = F.apply('performance', self.sys, w)
        self.assertEqual(len(w.calls), 3)                   # CPU 3 was on it already
        self.assertEqual(rec['before'][0]['governor'], 'powersave')
        self.assertEqual({c: s['governor'] for c, s in rec['after'].items()},
                         {c: 'performance' for c in range(4)})
        self.assertEqual(rec['after'][1]['epp'], 'performance')
        self.assertIsNone(rec['problem'])
        self.assertEqual(F.lines(rec), [
            'CPU frequency before: driver intel_pstate, governor powersave (EPP '
            'balance_performance) on CPUs 0-2; driver intel_pstate, governor performance (EPP '
            'performance) on CPUs 3',
            'CPU frequency after: governor performance (EPP performance) on CPUs 0-3 (the '
            'layout asks for performance)'])

    def test_a_cpu_that_refuses(self):
        """A CPU whose write fails, or whose driver does not offer the governor: the problem
        names it (and the others go on)."""
        t = Tree(self.sys, 4)
        for c in range(4):
            t.freq(c)
        t.freq(3, driver='acpi-cpufreq', available='ondemand powersave', epp=None)
        rec = F.apply('performance', self.sys, pstate_writer(refuse=(2, 3)))
        self.assertEqual(sorted(rec['errors']), [2, 3])
        p = rec['problem']
        self.assertIn('CPU(s) 2-3 did not take the "performance" frequency governor', p)
        self.assertIn('CPUs 2: OSError: Invalid argument', p)
        self.assertIn('the driver acpi-cpufreq offers ondemand powersave', p)
        self.assertEqual(rec['after'][0]['governor'], 'performance')
        self.assertTrue(F.lines(rec)[-1].startswith('CPU frequency: REFUSED: CPU(s) 2-3'))

    def test_not_asked(self):
        """The lane's layout does not ask: read once, nothing written, no after."""
        t = Tree(self.sys, 2)
        t.freq(0, driver='acpi-cpufreq', governor='ondemand', epp=None)
        t.freq(1, driver='acpi-cpufreq', governor='ondemand', epp=None)
        rec = F.apply(None, self.sys, never)
        self.assertEqual((rec['control'], rec['after'], rec['problem']), (True, None, None))
        self.assertEqual(F.lines(rec), [
            'CPU frequency: driver acpi-cpufreq, governor ondemand on CPUs 0-1; not changed '
            '(the layout does not ask)'])

    def test_offline_and_mixed(self):
        """Only online CPUs are read; a CPU without cpufreq among others is said and is no
        problem (it has no frequency control to set)."""
        t = Tree(self.sys, 4, online='0-2')
        t.freq(0)
        t.freq(1)
        t.freq(3)
        rec = F.apply('performance', self.sys, pstate_writer())
        self.assertEqual(sorted(rec['before']), [0, 1, 2])
        self.assertIsNone(rec['before'][2])
        self.assertIsNone(rec['problem'])
        self.assertIn('no frequency control on CPUs 2', F.lines(rec)[1])

    def test_dry(self):
        """run_perf.py --resolve-only: recorded, nothing set, no problem."""
        t = Tree(self.sys, 2)
        t.freq(0)
        t.freq(1)
        rec = F.apply('performance', self.sys, never, dry=True)
        self.assertEqual((rec['after'], rec['problem'], rec['dry']), (None, None, True))
        self.assertIn('--resolve-only sets nothing', F.lines(rec)[0])

    def test_lines_of_a_record_from_perf_json(self):
        """perf.json turns the CPU keys into strings: the lines and the problem are the same."""
        t = Tree(self.sys, 3)
        for c in range(3):
            t.freq(c)
        for writer in (pstate_writer(), pstate_writer(refuse=(1,))):
            for c in range(3):
                t.freq(c)
            rec = F.apply('performance', self.sys, writer)
            back = json.loads(json.dumps(rec))
            self.assertEqual(F.lines(back), F.lines(rec))
            self.assertEqual(F.problem(back), F.problem(rec))
        self.assertEqual(F.lines(None), [])


if __name__ == '__main__':
    unittest.main()

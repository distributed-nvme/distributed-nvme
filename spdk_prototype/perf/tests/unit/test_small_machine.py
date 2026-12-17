# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the small-machine allowance (a machine of a few vCPUs and less than 16 GiB that
runs the kit's functional cases): the setup's exact hugepage count (scripts/vm-setup.sh
--hugepages-exact N, scripts/vm/setup.sh --exact, the marker's hugepages_exact, the clean step
of every run that keeps the count); the layout's machine entry (perf/dnvperf/layout.py,
machine_problems) and the perf preflight's use of it (scripts/vm/preflight.sh: its minimums from
the entry for the perf class on a layout whose numbers are discarded, the fixed ones for every
other class and layout, so that a small machine of 2 vCPUs and 7,831,532 kB passes with the
entry and is refused without it), and run_perf.py --plan, which
names the setup's exact flag for such a layout. The scripts' own pieces run in
bash here over files that stand for sysfs, the marker and the machine's figures, and
vm-setup.sh in its dry run, from a copy of scripts/ with no local.env beside it: no ssh, no
machine read, nothing written outside a temporary folder."""

import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
PERF_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
ROOT = os.path.dirname(os.path.abspath(PERF_DIR))
sys.path.insert(0, PERF_DIR)

from dnvperf import layout as L  # noqa: E402
from dnvperf import matrix as M  # noqa: E402

SCRIPTS = os.path.join(ROOT, 'scripts')
SETUP = os.path.join(SCRIPTS, 'vm', 'setup.sh')
CLEAN = os.path.join(SCRIPTS, 'vm', 'clean.sh')
PREFLIGHT = os.path.join(SCRIPTS, 'vm', 'preflight.sh')
LANE = os.path.join(PERF_DIR, 'layouts', 'lane.json')
BOX = '/sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages'
NODES = '/sys/devices/system/node/'
# documentation addresses (RFC 5737): nothing is reached in a dry run
VM_A, VM_B = 'tester@192.0.2.1', 'tester@192.0.2.2'
VM_DIR = '/var/tmp/dnv-spdk-prototype'
# a small test machine as read: 2 vCPUs, MemTotal 7,831,532 kB, 2 MiB hugepages, with the
# layout's 1,824 pages reserved exactly
SMALL = {'cpus': 2, 'mem_kb': 7831532, 'hp_size': 2048, 'hp_free': 1824, 'hp_total': 1824}


def read(path):
    with open(path) as f:
        return f.read()


def part(text, pattern):
    m = re.search(pattern, text, re.M | re.S)
    if m is None:
        raise AssertionError('no match for %r' % pattern)
    return m.group(1)


def bash(script, env=None):
    return subprocess.run(['bash', '-c', script], stdout=subprocess.PIPE,
                          stderr=subprocess.STDOUT, text=True, env=env)


class FakeSysfs:
    """A 2 MiB pool for the box and for each NUMA node, as files: box() and node(i) read them."""

    def __init__(self, d, box, nodes=()):
        self.d = d = tempfile.mkdtemp(dir=d)          # a folder of its own: no node left over
        self.box_path = os.path.join(d, 'nr_hugepages')
        self.write(self.box_path, box)
        self.node_paths = []
        for i, n in enumerate(nodes):
            p = os.path.join(d, 'node', 'node%d' % i, 'hugepages', 'hugepages-2048kB',
                             'nr_hugepages')
            os.makedirs(os.path.dirname(p))
            self.write(p, n)
            self.node_paths.append(p)

    @staticmethod
    def write(path, n):
        with open(path, 'w') as f:
            f.write('%d\n' % n)

    def box(self):
        return int(read(self.box_path))

    def node(self, i):
        return int(read(self.node_paths[i]))

    def over(self, text):
        """text with the sysfs paths replaced by these files."""
        if BOX not in text:
            raise AssertionError('%s not in the script part' % BOX)
        return text.replace(BOX, self.box_path).replace(NODES, os.path.join(self.d, 'node') + '/')


class SetupExact(unittest.TestCase):
    """scripts/vm/setup.sh step 3: the pool raised to N and never shrunk, or with --exact (from
    vm-setup.sh --hugepages-exact N) N exactly: a larger pool brought down; with the role perf
    each NUMA node's pool so, the box's then their sum."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()

    def tearDown(self):
        self.tmp.cleanup()

    def setup(self, box, nodes=(), huge=1824, exact=0, perf=0):
        fs = FakeSysfs(self.tmp.name, box, nodes)
        step = part(read(SETUP), r'^(HP_2M=.*?)^if ! mountpoint -q /dev/hugepages; then$')
        script = ('say() { echo "setup: $*"; }\ndie() { echo "setup: ERROR: $*"; exit 1; }\n'
                  'huge=%d exact=%d perf=%d\n%s\necho "per_node=$per_node"\n'
                  % (huge, exact, perf, fs.over(step)))
        r = bash(script)
        self.assertEqual(r.returncode, 0, r.stdout)
        return fs, r.stdout

    def test_the_count_is_raised_and_never_shrunk_without_exact(self):
        for before, after in ((0, 4096), (1000, 4096), (4096, 4096), (9728, 9728)):
            fs, out = self.setup(before, huge=4096)
            self.assertEqual(fs.box(), after, out)
        fs, out = self.setup(4096)
        self.assertEqual(fs.box(), 4096)
        self.assertIn('setup: hugepages: 4096 reserved (need 1824; never shrunk)', out)

    def test_exact_brings_the_pool_to_the_count_both_ways(self):
        for before in (0, 1000, 1824, 4096):
            fs, out = self.setup(before, exact=1)
            self.assertEqual(fs.box(), 1824, (before, out))
        self.assertIn('setup: hugepages: 4096 -> 1824 (asked for 1824 exactly)',
                      self.setup(4096, exact=1)[1])
        self.assertIn('setup: hugepages: 1824 reserved (exactly 1824)',
                      self.setup(1824, exact=1)[1])

    def test_exact_with_the_role_perf_is_each_nodes(self):
        """Two nodes, each brought to N exactly; the box's pool (their sum on the machine) is
        only raised, so that it never undoes the nodes' (here its file is a file of its own)."""
        fs, out = self.setup(8192, nodes=(4096, 0), exact=1, perf=1)
        self.assertEqual((fs.node(0), fs.node(1)), (1824, 1824), out)
        self.assertEqual(fs.box(), 8192, out)
        self.assertIn('per_node=1824', out)
        fs, out = self.setup(0, nodes=(0,), exact=1, perf=1)
        self.assertEqual((fs.node(0), fs.box()), (1824, 1824), out)

    def test_the_marker_records_the_exact_count(self):
        text = read(SETUP)
        self.assertRegex(text, r'(?m)^hugepages=\$huge\nhugepages_per_node=\$per_node\n'
                               r'hugepages_exact=\$exact$')
        self.assertIn('--exact) exact=1 ;;', text)

    def test_exact_needs_a_count(self):
        step = part(read(SETUP), r'^(\(\(exact == 0 \|\| huge > 0\)\).*?)$')
        r = bash('die() { echo "setup: ERROR: $*"; exit 1; }\nhuge=0 exact=1\n%s\n' % step)
        self.assertEqual(r.returncode, 1)
        self.assertIn('--exact needs --hugepages above 0', r.stdout)


class CleanKeepsTheCount(unittest.TestCase):
    """scripts/vm/clean.sh, before and after every run: the pool back to the marker's count,
    raised when below (a reboot empties it); with hugepages_exact=1 also brought down when above,
    so that an exact 1824-page reservation on a 7.5 GiB machine survives every clean step; a
    marker without hugepages_exact only raised."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()

    def tearDown(self):
        self.tmp.cleanup()

    def clean(self, marker, box, nodes=()):
        fs = FakeSysfs(self.tmp.name, box, nodes)
        text = read(CLEAN)
        getter = part(text, r'^(marker_get\(\) \{.*?\})$')
        step = part(text, r'^(# --- hugepages and modules, as the marker records them.*?)'
                          r'^if ! mountpoint -q /dev/hugepages; then$')
        mk = os.path.join(self.tmp.name, 'dnv-test-vm')
        with open(mk, 'w') as f:
            f.write(marker)
        script = ('say() { echo "clean: $*"; }\nMARKER=%s\n%s\n%s\n' % (mk, getter, fs.over(step)))
        r = bash(script)
        self.assertEqual(r.returncode, 0, r.stdout)
        return fs, r.stdout

    @staticmethod
    def marker(huge, per_node='', exact=None):
        """The marker as scripts/vm/setup.sh writes it (exact None: a marker without the
        key)."""
        out = 'roles=blobstore,mirror\nhugepages=%s\nhugepages_per_node=%s\n' % (huge, per_node)
        if exact is not None:
            out += 'hugepages_exact=%d\n' % exact
        return out + 'modules=nvme-tcp,nvme-fabrics,nbd\n'

    def test_an_exact_count_survives_the_clean_step(self):
        mk = self.marker(1824, exact=1)
        for before in (0, 1824, 4096):           # after a reboot; as set up; raised by anything
            fs, out = self.clean(mk, before)
            self.assertEqual(fs.box(), 1824, (before, out))
        self.assertIn('clean: hugepages: 4096 -> 1824 x 2 MiB (want 1824 exactly)',
                      self.clean(mk, 4096)[1])
        self.assertEqual(self.clean(mk, 1824)[1], '')     # nothing to do, nothing said

    def test_a_count_that_is_not_exact_is_only_raised(self):
        for mk in (self.marker(4096), self.marker(4096, exact=0), self.marker(1824, exact=0)):
            for before, after in ((0, None), (9728, 9728)):
                fs, out = self.clean(mk, before)
                want = int(re.search(r'hugepages=(\d+)', mk).group(1))
                self.assertEqual(fs.box(), after or want, (mk, before, out))

    def test_the_role_perf_keeps_each_nodes_exact_count(self):
        mk = self.marker(1824, per_node=1824, exact=1)
        fs, out = self.clean(mk, 8192, nodes=(4096, 0))
        self.assertEqual((fs.node(0), fs.node(1)), (1824, 1824), out)
        self.assertEqual(fs.box(), 8192, out)      # the box's file here stands alone: raised only
        fs, out = self.clean(self.marker(1824, per_node=1824, exact=0), 0, nodes=(4096, 0))
        self.assertEqual((fs.node(0), fs.node(1)), (4096, 1824), out)


class VmSetupFlag(unittest.TestCase):
    """scripts/vm-setup.sh on the build host, in its dry run (it prints the ssh command and runs
    nothing): --hugepages-exact N sends exactly N with --exact, below the roles' counts too;
    --hugepages means at least N (the AWS printer's commands rely on it). The script reads
    local.env beside its own folder (scripts/lib/common.sh: DNV_ROOT from the script's place,
    dnv_load_env), which names a developer's VMs: so a copy of scripts/ in a temporary folder
    with no local.env runs, and only the environment given here counts."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        shutil.copytree(SCRIPTS, os.path.join(self.tmp.name, 'scripts'))
        self.vm_setup = os.path.join(self.tmp.name, 'scripts', 'vm-setup.sh')

    def run_setup(self, *args, mirror=None):
        self.assertFalse(os.path.exists(os.path.join(self.tmp.name, 'local.env')))
        env = {'PATH': os.environ.get('PATH', '/usr/bin:/bin'), 'DNV_TEST_VM': VM_A,
               'DNV_VM_DIR': VM_DIR, 'LC_ALL': 'C'}
        if mirror:
            env['DNV_TEST_VM_MIRROR'] = mirror
        return subprocess.run(['bash', self.vm_setup] + list(args) + ['--dry-run'],
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                              env=env)

    def test_the_copy_reads_no_local_env_but_its_own(self):
        """The copy's DNV_ROOT is its temporary folder: a local.env there is read (a second VM
        for the mirror suites splits the roles), the build tree's never is."""
        with open(os.path.join(self.tmp.name, 'local.env'), 'w') as f:
            f.write('DNV_TEST_VM_MIRROR=%s\n' % VM_B)
        env = {'PATH': os.environ.get('PATH', '/usr/bin:/bin'), 'DNV_TEST_VM': VM_A,
               'DNV_VM_DIR': VM_DIR, 'LC_ALL': 'C'}
        r = subprocess.run(['bash', self.vm_setup, '--dry-run'], stdout=subprocess.PIPE,
                           stderr=subprocess.STDOUT, text=True, env=env)
        self.assertEqual(r.returncode, 0, r.stdout)
        self.assertEqual(self.sent(r.stdout), ['--roles blobstore --hugepages 4096 --vm-dir '
                                               + VM_DIR, '--roles mirror --hugepages 2048 '
                                               '--vm-dir ' + VM_DIR])

    def sent(self, out):
        """The setup.sh arguments of each VM's ssh command."""
        return re.findall(r'sudo bash <scripts/vm/setup\.sh> (.*)$', out, re.M)

    def test_exact(self):
        r = self.run_setup('--vm', 'blobstore', '--hugepages-exact', '1824')
        self.assertEqual(r.returncode, 0, r.stdout)
        self.assertEqual(self.sent(r.stdout),
                         ['--roles blobstore\\,mirror --hugepages 1824 --exact --vm-dir ' + VM_DIR])
        self.assertIn('1824 hugepages exactly', r.stdout)

    def test_exact_on_every_vm_and_with_the_role_perf(self):
        r = self.run_setup('--hugepages-exact', '1824', '--perf', mirror=VM_B)
        self.assertEqual(r.returncode, 0, r.stdout)
        self.assertEqual(self.sent(r.stdout),
                         ['--roles %s\\,perf --hugepages 1824 --exact --vm-dir %s' % (role, VM_DIR)
                          for role in ('blobstore', 'mirror')])

    def test_hugepages_keeps_its_meaning(self):
        for args, huge in ((('--hugepages', '1824'), 4096), (('--hugepages', '9728'), 9728),
                           ((), 4096)):
            r = self.run_setup('--vm', 'blobstore', *args)
            self.assertEqual(r.returncode, 0, r.stdout)
            self.assertEqual(self.sent(r.stdout),
                             ['--roles blobstore\\,mirror --hugepages %d --vm-dir %s'
                              % (huge, VM_DIR)], args)
        r = self.run_setup('--vm', 'blobstore', '--perf', '--hugepages', '9728')
        self.assertEqual(self.sent(r.stdout),
                         ['--roles blobstore\\,mirror\\,perf --hugepages 9728 --vm-dir ' + VM_DIR])

    def test_refusals(self):
        for args, why in ((('--hugepages', '4096', '--hugepages-exact', '1824'),
                           '--hugepages and --hugepages-exact exclude each other'),
                          (('--hugepages-exact', '0'), '--hugepages-exact must be a positive'),
                          (('--hugepages-exact', 'many'), '--hugepages-exact must be a positive')):
            r = self.run_setup(*args)
            self.assertEqual(r.returncode, 1, (args, r.stdout))
            self.assertIn(why, r.stdout)
            self.assertEqual(self.sent(r.stdout), [])


def small_layout(**over):
    """A layout of the small machine's shape (every CN and DN on CPU 1, fio and spdk_nvme_perf
    on CPU 0, 3648 MB of hugepages) on the lane's other keys, numbers discarded, with its machine
    entry; over: top-level keys replaced (None: removed)."""
    lay = L.load(LANE)
    lay['name'] = 'small'
    lay['processes'] = {
        'cn_a': {'role': 'cn', 'cores': [1], 'mem_mb': 1024, 'port': 4420},
        'cn_b': {'role': 'cn', 'cores': [1], 'mem_mb': 1024, 'port': 4430},
        'dn1': {'role': 'dn', 'cores': [1], 'mem_mb': 768, 'port': 4421,
                'disk': {'kind': 'aio-file', 'size_gib': 4}},
        'dn2': {'role': 'dn', 'cores': [1], 'mem_mb': 768, 'port': 4422,
                'disk': {'kind': 'aio-file', 'size_gib': 4}}}
    lay['nvme_perf'] = {'cores': [0], 'mem_mb': 64}
    lay['fio'] = {'cpus': [0], 'ioengine': 'io_uring'}
    lay.pop('cn_core_sweep', None)
    lay['machine'] = {'cpus': 2, 'mem_mib': 7000}
    for k, v in over.items():
        if v is None:
            lay.pop(k, None)
        else:
            lay[k] = v
    return lay


class MachineEntry(unittest.TestCase):
    """The layout's optional machine entry (layout.machine_problems through problems())."""

    def problems(self, lay):
        return L.problems(lay, M.MATRICES)

    def refused(self, lay, needle):
        probs = self.problems(lay)
        self.assertTrue(any(needle in p for p in probs), '%r not in %r' % (needle, probs))
        with self.assertRaises(L.LayoutError):
            L.check(lay, M.MATRICES)

    def test_valid(self):
        self.assertEqual(self.problems(small_layout()), [])
        for m in ({'cpus': 1, 'mem_mib': 1}, {'mem_mib': 7000, 'cpus': 64}):
            self.assertEqual(self.problems(small_layout(machine=m)), [], m)
        # absent or null: no entry (the preflight's fixed minimums)
        lay = small_layout()
        del lay['machine']
        self.assertEqual(self.problems(lay), [])
        lay['machine'] = None
        self.assertEqual(self.problems(lay), [])
        self.assertNotIn('machine', L.load(LANE))          # the shipped lane has none

    def test_wrong_types(self):
        for m in ({'cpus': '2', 'mem_mib': 7000}, {'cpus': 2, 'mem_mib': 7000.0},
                  {'cpus': True, 'mem_mib': 7000}, {'cpus': 0, 'mem_mib': 7000},
                  {'cpus': 2, 'mem_mib': -1}, [2, 7000], 'small', 2):
            self.refused(small_layout(machine=m), 'machine %r: {"cpus"' % (m,))

    def test_missing_or_extra_fields(self):
        for m in ({'cpus': 2}, {'mem_mib': 7000}, {},
                  {'cpus': 2, 'mem_mib': 7000, 'hugepages': 1824}):
            self.refused(small_layout(machine=m), 'machine %r' % (m,))

    def test_refused_unless_the_numbers_are_discarded(self):
        lay = small_layout(numbers='report', checks='full')
        self.refused(lay, 'the small-machine allowance goes with numbers "discard" only '
                          '(numbers \'report\')')
        lay['machine'] = None
        self.assertEqual([p for p in self.problems(lay) if 'machine' in p], [])
        self.refused(small_layout(numbers='maybe'), 'machine: the small-machine allowance')
        self.refused(small_layout(numbers=None), 'machine: the small-machine allowance')


class PreflightAllowance(unittest.TestCase):
    """scripts/vm/preflight.sh: its pieces (the layout reader LAYOUT_PY, class_minimums,
    read_layout, layout_minimums, fit_checks) run in bash on a layout file and on the small
    machine's figures. The entry is honoured for the perf class on a layout whose numbers are
    discarded, and ignored for every other class, for numbers other than discard and for a
    layout without it, so the small machine is refused then."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()

    def tearDown(self):
        self.tmp.cleanup()

    def preflight(self, lay, cls='perf', machine=SMALL):
        """(need_cpus, need_mem_kb, need_huge, lay_machine, the check lines) of the preflight's
        decision for the layout lay (a dict, or a file name) on machine."""
        if isinstance(lay, dict):
            path = os.path.join(self.tmp.name, 'layout.json')
            with open(path, 'w') as f:
                json.dump(lay, f)
        else:
            path = lay
        text = read(PREFLIGHT)
        pieces = [part(text, r"^(layout_path= .*?^lay_disks=\(\))$"),
                  part(text, r"^(LAYOUT_PY='.*?^')$")]
        pieces += [part(text, r'^(%s\(\) \{.*?^\})$' % fn)
                   for fn in ('class_minimums', 'read_layout', 'layout_minimums', 'fit_checks')]
        script = ('ok() { echo "ok $*"; }; warn() { echo "warn $*"; }; fail() { echo "FAIL $*"; }\n'
                  'class=%s\n%s\nclass_minimums\nread_layout %s\nlayout_minimums\n'
                  'echo "need $need_cpus $need_mem_kb $need_huge $lay_machine"\n'
                  'fit_checks %d %d %d %d %d\n'
                  % (cls, '\n'.join(pieces), path, machine['cpus'], machine['mem_kb'],
                     machine['hp_size'], machine['hp_free'], machine['hp_total']))
        r = bash(script)
        self.assertEqual(r.returncode, 0, r.stdout)
        lines = r.stdout.splitlines()
        need = [ln for ln in lines if ln.startswith('need ')]
        self.assertEqual(len(need), 1, r.stdout)
        cpus, mem_kb, huge, honoured = (int(x) for x in need[0].split()[1:])
        return cpus, mem_kb, huge, honoured, [ln for ln in lines if not ln.startswith('need ')]

    def fails(self, lines):
        return [ln for ln in lines if ln.startswith('FAIL ')]

    def test_honoured_for_perf_with_numbers_discarded(self):
        cpus, mem_kb, huge, honoured, lines = self.preflight(small_layout())
        self.assertEqual((cpus, mem_kb, huge, honoured), (2, 7000 * 1024, 1824, 1))
        self.assertEqual(self.fails(lines), [])
        self.assertIn('ok vCPUs: 2 (need 2: the layout\'s machine entry)', lines)
        self.assertIn('ok RAM: 7647 MiB (need 7000 MiB: the layout\'s machine entry)', lines)
        self.assertIn('ok hugepages: 1824 free of 1824 (need 1824)', lines)
        # the layout's highest core still counts: a machine entry below it is raised
        lay = small_layout(machine={'cpus': 1, 'mem_mib': 7000})
        self.assertEqual(self.preflight(lay)[:4], (2, 7000 * 1024, 1824, 1))
        # a machine short of the entry is refused by it
        short = dict(SMALL, cpus=1, mem_kb=6000 * 1024, hp_free=1000)
        fails = self.fails(self.preflight(small_layout(), machine=short)[4])
        self.assertEqual(len(fails), 3, fails)
        self.assertIn('FAIL RAM: 6000 MiB, need MemTotal >= 7000 MiB (the layout\'s machine '
                      'entry)', fails)
        self.assertIn('--hugepages-exact 1824', fails[2])

    def test_the_shipped_small_layout(self):
        """perf/layouts/tiny-2cpu.json on the small machine with its 1,824 pages: it passes
        with its machine entry, and the same layout without the entry is refused."""
        tiny = os.path.join(PERF_DIR, 'layouts', 'tiny-2cpu.json')
        cpus, mem_kb, huge, honoured, lines = self.preflight(tiny)
        self.assertEqual((cpus, mem_kb, huge, honoured), (2, 7000 * 1024, 1824, 1))
        self.assertEqual(self.fails(lines), [])
        lay = L.load(tiny)
        del lay['machine']
        self.assertEqual(L.problems(lay, M.MATRICES), [])
        got = self.preflight(lay)
        self.assertEqual(got[:4], (8, 15 * 1024 * 1024, 4096, 0))
        self.assertEqual([ln.split(':')[0] for ln in self.fails(got[4])],
                         ['FAIL vCPUs', 'FAIL RAM', 'FAIL hugepages'])

    def test_refused_without_the_entry(self):
        """The preflight refuses the small machine without the layout's machine entry (the
        fixed minimums of the perf class: 8 vCPUs, 15 GiB, 4096 hugepages)."""
        for lay in (small_layout(machine=None), small_layout(machine=None, numbers='report',
                                                             checks='full')):
            cpus, mem_kb, huge, honoured, lines = self.preflight(lay)
            self.assertEqual((cpus, mem_kb, huge, honoured), (8, 15 * 1024 * 1024, 4096, 0))
            self.assertEqual(self.fails(lines),
                             ['FAIL vCPUs: 2, need 8 for the perf suites',
                              'FAIL RAM: 7647 MiB, need a 16 GiB VM (MemTotal >= 15360 MiB)',
                              'FAIL hugepages: 1824 free of 1824, need 4096 free '
                              '(scripts/vm-setup.sh reserves them; SPDK processes still running '
                              'hold them)'])

    def test_ignored_with_numbers_other_than_discard(self):
        """The kit refuses such a layout; the preflight keeps the fixed minimums for it."""
        for numbers in ('report', 'maybe'):
            got = self.preflight(small_layout(numbers=numbers, checks='full'))
            self.assertEqual(got[:4], (8, 15 * 1024 * 1024, 4096, 0), numbers)
            self.assertEqual(len(self.fails(got[4])), 3)

    def test_ignored_for_another_class(self):
        """Only the perf class takes a layout (preflight.sh refuses --layout with another);
        the decision itself ignores the entry for every other class too."""
        for cls, fixed in (('fullstack', (8, 15 * 1024 * 1024, 4096)),
                           ('blobstore', (8, 15 * 1024 * 1024, 4096)),
                           ('mirror', (4, 15 * 1024 * 1024, 2048))):
            got = self.preflight(small_layout(), cls=cls)
            self.assertEqual(got[:4], fixed + (0,), cls)
            self.assertTrue(self.fails(got[4]), cls)

    def test_an_entry_that_is_not_two_whole_numbers_is_ignored(self):
        for m in ({'cpus': '2', 'mem_mib': 7000}, {'cpus': 2, 'mem_mib': 7000.5},
                  {'cpus': True, 'mem_mib': 7000}, {'cpus': 2}, {'cpus': 0, 'mem_mib': 7000}):
            self.assertEqual(self.preflight(small_layout(machine=m))[:4],
                             (8, 15 * 1024 * 1024, 4096, 0), m)

    def test_a_layout_only_raises_the_fixed_minimums(self):
        """Without the allowance: the hugepages of every process of the layout and
        vCPUs up to its highest core raise the fixed minimums (the lane's 6400 MB: 3200 pages,
        below 4096; a layout of 9000 MB: 4500)."""
        self.assertEqual(self.preflight(LANE)[:4], (8, 15 * 1024 * 1024, 4096, 0))
        lay = L.load(LANE)
        lay['processes']['dn1']['mem_mb'] = 768 + 2600
        lay['processes']['dn1']['cores'] = [9]
        self.assertEqual(self.preflight(lay)[:4], (10, 15 * 1024 * 1024, 4500, 0))

    def test_the_reader_prints_numbers_and_machine(self):
        code = part(read(PREFLIGHT), r"^LAYOUT_PY='(.*?)^'$")
        path = os.path.join(self.tmp.name, 'x.json')
        for lay, rows in ((small_layout(), [['numbers', 'discard'], ['machine', '2', '7000']]),
                          (small_layout(machine={'cpus': '2', 'mem_mib': True}),
                           [['numbers', 'discard'], ['machine', '"2"', 'true']]),
                          (small_layout(machine=None, numbers='report'), [['numbers', 'report']])):
            with open(path, 'w') as f:
                json.dump(lay, f)
            out = subprocess.run(['python3', '-B', '-c', code, path], stdout=subprocess.PIPE,
                                 text=True, check=True).stdout
            got = [ln.split('\t') for ln in out.splitlines()
                   if ln.split('\t')[0] in ('numbers', 'machine')]
            self.assertEqual(got, rows)


class PlanLine(unittest.TestCase):
    """run_perf.py --plan (prints only): the hugepages with the setup's flag that reserves them,
    --hugepages-exact for a layout with a machine entry (--hugepages would reserve the roles'
    4096 there), and the entry's minimums."""

    def plan(self, lay):
        import contextlib
        import io
        import run_perf
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, 'layout.json')
            with open(path, 'w') as f:
                json.dump(lay, f)
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                rc = run_perf.main(['--plan', '--layout', path, '--matrix', 'failover'])
        self.assertEqual(rc, 0)
        return out.getvalue().splitlines()

    def test_with_and_without_the_entry(self):
        lines = self.plan(small_layout())
        self.assertIn('hugepages: 3648 MB for every process of the layout at once, 1824 x 2 MiB '
                      '(scripts/vm-setup.sh --hugepages-exact 1824)', lines)
        self.assertTrue(lines[-1].startswith('machine: 2 vCPUs, MemTotal >= 7000 MiB (the '
                                             'layout\'s machine entry'), lines[-1])
        lines = self.plan(small_layout(machine=None))
        self.assertEqual(lines[-1], 'hugepages: 3648 MB for every process of the layout at once, '
                                    '1824 x 2 MiB (scripts/vm-setup.sh --hugepages 1824)')


if __name__ == '__main__':
    unittest.main()

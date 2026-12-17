# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of perf/dnvperf/queues.py: fio's CPUs for a connection of the kernel host, one per
hardware queue of its head (perf/README.md, working choice 36). Pure: the queue groups are
written as /sys/block/<dev>/mq/<queue>/cpu_list would show them."""

import os
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

from dnvperf import layout as L  # noqa: E402
from dnvperf import queues as Q  # noqa: E402
from dnvperf import workloads as W  # noqa: E402

PERF_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
LANE_MQ = {'0': '0, 1, 2, 3', '1': '4, 5, 6, 7'}      # blk-mq's own format, as on the lane
# lscpu -p=CPU,CORE,SOCKET,NODE of the lane's 8 vCPUs (two threads per core)
LANE_LSCPU = '# CPU,Core,Socket,Node\n0,0,0,0\n1,0,0,0\n2,1,0,0\n3,1,0,0\n4,2,0,0\n5,2,0,0\n' \
             '6,3,0,0\n7,3,0,0\n'


def lane():
    return L.load(os.path.join(PERF_DIR, 'layouts', 'lane.json'))


def lane_choice(lay=None, mqs=None, numbers=None, **kw):
    lay = lay or lane()
    return Q.choose(mqs or {'nvme0c0n1': dict(LANE_MQ)}, L.cpus_of(lay, 'fio'),
                    Q.layout_procs(lay), L.cpus_of(lay, 'nvme_perf'),
                    numbers or lay['numbers'], **kw)


def rules(ch):
    return [(s['cpu'], s['rule']) for s in ch['slots']]


class Helpers(unittest.TestCase):

    def test_cpu_lists(self):
        self.assertEqual(Q.parse_cpu_list('0, 1, 2, 3'), [0, 1, 2, 3])
        self.assertEqual(Q.parse_cpu_list('0-1,4,6-7\n'), [0, 1, 4, 6, 7])
        with self.assertRaises(ValueError):
            Q.parse_cpu_list('x')
        self.assertEqual(Q.cpu_list_text([79, 0, 1, 2, 64, 65, 9]), '0-2,9,64-65,79')
        self.assertEqual(Q.cpu_list_text([]), '')
        self.assertEqual(Q.groups_text({'10': [5], '2': '0-3', '0': [4, 6, 7]}),
                         'queue 0: 4,6-7; queue 2: 0-3; queue 10: 5')

    def test_topology(self):
        t = Q.topology(L.parse_lscpu(LANE_LSCPU))
        self.assertEqual(t[6], t[7])
        self.assertNotEqual(t[5], t[6])

    def test_the_layouts_processes(self):
        """Every process, and the CN core sweep's CPUs as a CN; a sub-layout of the sweep adds
        its CN's cores (merged); spdk_nvme_perf and fio are not processes."""
        lay = lane()
        p = Q.layout_procs(lay)
        self.assertEqual(p['cn_a'], ('cn', [0]))
        self.assertEqual(p['host'], ('host', [7]))
        self.assertEqual(p['dn4'], ('dn', [6]))
        self.assertEqual(p[Q.SWEEP], ('cn', [0, 1]))
        self.assertNotIn('nvme_perf', p)
        sub = L.with_cn_cores(lay, 'cn_a', [0, 5])
        self.assertEqual(Q.layout_procs(lay, sub)['cn_a'], ('cn', [0, 5]))
        del lay['cn_core_sweep']
        self.assertNotIn(Q.SWEEP, Q.layout_procs(lay))

    def test_the_heads_queues(self):
        """A head's own queues, else its paths' (native multipath)."""
        self.assertEqual(Q.mqs_of({'dev': 'nvme0n1', 'mq': {'0': '0-7'}}),
                         {'nvme0n1': {'0': '0-7'}})
        self.assertEqual(Q.mqs_of({'dev': 'nvme0n1', 'mq': {'0': '0-3', '1': '4-7'},
                                   'paths': {'nvme0c0n1': {'0': '0-3', '1': '4-7'}}}),
                         {'nvme0c0n1': {'0': '0-3', '1': '4-7'}})
        self.assertEqual(Q.mqs_of({'dev': 'nvme0n1', 'mq': {}, 'paths': {}}), {'nvme0n1': {}})


class Lane(unittest.TestCase):
    """The lane: 8 CPUs, two queues (0-3, 4-7), fio on 1 and 3, the host process and
    spdk_nvme_perf on 7, the DNs on 4, 5, 6, the CNs on 0 and 2, the CN core sweep on 0 and 1;
    numbers discarded."""

    def test_one_cpu_per_queue(self):
        """1 is the CN core sweep's second core (CN A's in x_cores at 2 cores): fio may not take
        it. 3 keeps its place (rule 1: queue 0); queue 1 has no free CPU and none of
        spdk_nvme_perf's alone (4, 5, 6 are the DNs', 7 is the host process's and
        spdk_nvme_perf's), and 7 is taken by rule 4 in 1's slot: the numbers are discarded and
        the kit never starts the host process. fio's jobs take 3 first (the layout's own)."""
        ch = lane_choice()
        self.assertEqual(ch['cpus'], [3, 7])
        self.assertEqual(rules(ch), [(7, 4), (3, 1)])
        self.assertEqual(ch['queues'], {3: '0', 7: '1'})
        self.assertEqual(ch['layout_queues'], {1: '0', 3: '0'})
        self.assertEqual(ch['groups'], {'0': '0-3', '1': '4-7'})
        self.assertEqual(ch['numbering'], 'nvme0c0n1')
        self.assertEqual(ch['layout_cpus'], [1, 3])
        self.assertEqual((ch['problem'], ch['kind'], ch['refused'], ch['unit']),
                         (None, None, False, 'CPU'))
        self.assertEqual(ch['slots'][1]['why'], 'the layout\'s fio CPU (queue 0)')
        why = ch['slots'][0]['why']
        self.assertTrue(why.startswith('the host process\'s, which does not run in this case '
                                       '(the lane checks) (queue 1); spdk_nvme_perf\'s too'),
                        why)
        self.assertIn('in place of the layout\'s 1: a CN\'s or a DN\'s (cn_core_sweep)', why)
        # the lane's topology changes nothing: a discarded layout counts each CPU alone
        topo = Q.topology(L.parse_lscpu(LANE_LSCPU))
        self.assertEqual(lane_choice(topology=topo)['cpus'], [3, 7])

    def test_the_cn_core_sweep_at_two_cores(self):
        """x_cores at 2 cores: CN A on 0 and 1 (its sub-layout). fio never runs on CN A's
        second reactor, though the layout names 1 for fio."""
        lay = lane()
        sub = L.with_cn_cores(lay, 'cn_a', [0, 1])
        ch = Q.choose({'nvme0c0n1': dict(LANE_MQ)}, [1, 3], Q.layout_procs(lay, sub), [7],
                      'discard')
        self.assertEqual(ch['cpus'], [3, 7])
        self.assertNotIn(1, ch['cpus'])
        self.assertIn('in place of the layout\'s 1: a CN\'s or a DN\'s (cn_a, cn_core_sweep)',
                      ch['slots'][0]['why'])
        self.assertIsNone(ch['problem'])

    def test_the_host_process_running(self):
        """With the host process running, 7 is not taken: queue 1 gets no CPU, 1 keeps its
        slot (the layout's, a CN's) and shares queue 0 with 3 (a problem; not a refusal:
        numbers discarded)."""
        ch = lane_choice(host_running=True)
        self.assertEqual(ch['cpus'], [3, 1])
        self.assertEqual(rules(ch), [(1, 'kept'), (3, 1)])
        self.assertIn('shares queue 0 with fio CPU 3', ch['slots'][0]['why'])
        self.assertIn('it is a CN\'s or a DN\'s (cn_core_sweep)', ch['slots'][0]['why'])
        self.assertIn('queue 1 (4-7) has no CPU fio may take', ch['problem'])
        self.assertIn('7: the host process\'s, which runs in this case', ch['problem'])
        self.assertIn('the layout\'s CPU 1 is a CN\'s or a DN\'s (cn_core_sweep)', ch['problem'])
        self.assertTrue(ch['problem'].startswith('fio\'s CPUs 1,3 share hardware queues'))
        self.assertEqual((ch['kind'], ch['refused']), ('share', False))

    def test_a_report_layout_is_refused(self):
        """The same box with its numbers reported: the host process's CPU is never taken, so
        queue 1 gets no CPU and the choice is refused, naming the groups and the owner's
        options."""
        ch = lane_choice(numbers='report')
        self.assertEqual(ch['cpus'], [3, 1])
        self.assertTrue(ch['refused'])
        self.assertEqual(ch['kind'], 'share')
        p = ch['problem']
        self.assertIn('queue 0: 0-3; queue 1: 4-7', p)
        self.assertIn('4: a CN\'s or a DN\'s (dn1)', p)
        self.assertIn('6: a CN\'s or a DN\'s (dn3, dn4)', p)
        self.assertIn('7: the host process\'s (taken only under the lane checks)', p)
        self.assertIn('layout\'s 2 fio CPUs 1,3', p)
        self.assertIn(Q.OWNER_CHOICES, p)
        self.assertIn('option (a)', p)

    def test_spdk_nvme_perf_alone(self):
        """Rule 3: with the host process elsewhere, 7 is spdk_nvme_perf's only, which never runs
        while fio does: taken on a reported layout too (counted by CPU: no topology), in the
        slot of 1 (the CN core sweep's)."""
        lay = lane()
        lay['processes']['host']['cores'] = [3]
        ch = lane_choice(lay, numbers='report')
        self.assertEqual(rules(ch), [(7, 3), (3, 1)])
        self.assertEqual(ch['cpus'], [3, 7])
        self.assertFalse(ch['refused'])
        self.assertIsNone(ch['problem'])

    def test_by_physical_core_on_a_reported_layout(self):
        """A reported layout counts physical cores: on the lane's topology 7 is the sibling of
        the DNs' 6, so queue 1 has no CPU (refused); 5 alone (its sibling 4 a DN's) neither."""
        lay = lane()
        lay['processes']['host']['cores'] = [3]
        topo = Q.topology(L.parse_lscpu(LANE_LSCPU))
        ch = lane_choice(lay, numbers='report', topology=topo)
        self.assertEqual(ch['unit'], 'physical core')
        self.assertTrue(ch['refused'])
        self.assertIn('queue 1 (4-7) has no CPU fio may take (by physical core)', ch['problem'])
        self.assertIn('6-7: a CN\'s or a DN\'s (dn3, dn4)', ch['problem'])


class Choice(unittest.TestCase):

    MQ = {'0': '0-3', '1': '4-7'}
    PROCS = {'cn_a': ('cn', [0]), 'dn1': ('dn', [4])}

    def choose(self, fio, procs=None, nvp=(), numbers='report', mq=None, **kw):
        return Q.choose({'nvme1n1': mq or self.MQ}, fio, self.PROCS if procs is None else procs,
                        list(nvp), numbers, **kw)

    def test_already_one_per_queue(self):
        """fio's CPUs with a queue each are kept as they are, in the layout's order."""
        for fio in ([1, 5], [5, 1], [3, 7]):
            ch = self.choose(fio)
            self.assertEqual(ch['cpus'], fio)
            self.assertEqual([s['rule'] for s in ch['slots']], [1, 1])
            self.assertIsNone(ch['problem'])

    def test_the_rules_in_order(self):
        """A free CPU (rule 2) before one of spdk_nvme_perf's alone (3) before the host
        process's (4); the lowest CPU id within a rule."""
        procs = {'cn_a': ('cn', [0]), 'host': ('host', [5]), 'dn1': ('dn', [4])}
        ch = self.choose([1, 2], procs, nvp=[5, 6], numbers='discard')
        self.assertEqual(rules(ch), [(1, 1), (7, 2)])
        ch = self.choose([1, 2], dict(procs, dn2=('dn', [7])), nvp=[5, 6], numbers='discard')
        self.assertEqual(rules(ch), [(1, 1), (6, 3)])
        ch = self.choose([1, 2], dict(procs, dn2=('dn', [6, 7])), nvp=[5], numbers='discard')
        self.assertEqual(rules(ch), [(1, 1), (5, 4)])

    def test_never_a_cn_or_a_dn_cpu(self):
        procs = {'cn_a': ('cn', [4, 5]), 'dn1': ('dn', [6, 7])}
        ch = self.choose([1, 2], procs, numbers='discard')
        self.assertEqual(ch['cpus'], [1, 2])
        self.assertIn('4-5: a CN\'s or a DN\'s (cn_a); 6-7: a CN\'s or a DN\'s (dn1)',
                      ch['problem'])

    def test_never_a_cn_or_a_dn_cpu_of_the_layouts_fio(self):
        """A layout's fio CPU that is a DN's is not taken (rule 1 neither): another CPU of its
        queue's group takes its slot."""
        ch = self.choose([4, 1])
        self.assertEqual(rules(ch), [(5, 2), (1, 1)])
        self.assertEqual(ch['cpus'], [1, 5])
        self.assertEqual(ch['slots'][0]['why'], 'used by no process of the layout and not by '
                         'spdk_nvme_perf (queue 1); in place of the layout\'s 4: a CN\'s or a '
                         'DN\'s (dn1)')
        self.assertIsNone(ch['problem'])

    def test_a_kept_cpu_fio_may_not_take(self):
        """When no CPU of its group can take the place of a layout's fio CPU that is a DN's,
        the slot keeps it: it has a queue of its own, but fio may not take it (kind "taken"),
        refused on a reported layout."""
        procs = {'cn_a': ('cn', [0]), 'dn1': ('dn', [4, 5, 6, 7])}
        ch = self.choose([4, 1], procs)
        self.assertEqual(rules(ch), [(4, 'kept'), (1, 1)])
        self.assertEqual(ch['queues'], {1: '0', 4: '1'})
        self.assertEqual((ch['kind'], ch['refused']), ('taken', True))
        self.assertTrue(ch['problem'].startswith('fio\'s CPUs 1,4 include one fio may not '
                                                 'take'))
        self.assertIn('the layout\'s CPU 4 is a CN\'s or a DN\'s (dn1)', ch['problem'])
        self.assertEqual(ch['slots'][0]['why'], 'the layout\'s: no queue without a fio CPU '
                         'could take its place; it is a CN\'s or a DN\'s (dn1)')
        self.assertFalse(self.choose([4, 1], procs, numbers='discard')['refused'])

    def test_an_empty_group(self):
        """A queue whose CPU list is empty is named so."""
        ch = self.choose([1, 3], mq={'0': '0-7', '1': ''}, numbers='discard')
        self.assertEqual(ch['cpus'], [1, 3])
        self.assertIn('queue 1 lists no CPU', ch['problem'])
        self.assertEqual(ch['kind'], 'share')

    def test_never_the_cn_core_sweeps_cpu(self):
        """The CN core sweep's CPUs are a CN's even when the stack's CN does not use them."""
        lay = lane()
        lay['cn_core_sweep']['cores'] = [0, 5]
        lay['processes']['host']['cores'] = [3]
        lay['processes']['dn2']['cores'] = [4]
        lay['nvme_perf']['cores'] = [3]
        ch = lane_choice(lay)
        self.assertEqual(rules(ch), [(1, 1), (7, 2)])
        lay['processes']['dn4']['cores'] = [7]
        ch = lane_choice(lay)
        self.assertEqual(ch['cpus'], [1, 3])
        self.assertIn('5: a CN\'s or a DN\'s (cn_core_sweep)', ch['problem'])

    def test_cpu_0_only_when_the_layout_names_it(self):
        ch = self.choose([5, 6], {'cn_a': ('cn', [1, 2, 3])}, numbers='discard')
        self.assertEqual(ch['cpus'], [5, 6])
        self.assertIn('0: CPU 0', ch['problem'])
        ch = self.choose([0, 5], {'cn_a': ('cn', [1, 2, 3])}, numbers='discard')
        self.assertEqual(rules(ch), [(0, 1), (5, 1)])
        self.assertIsNone(ch['problem'])

    def test_cpu_0s_core_by_physical_core(self):
        """By physical core CPU 0's sibling is CPU 0's core: not taken from the layout either,
        unless the layout's fio CPUs hold CPU 0 itself."""
        topo = Q.topology(L.parse_lscpu(LANE_LSCPU))      # cores 0-1, 2-3, 4-5, 6-7
        procs = {'cn_a': ('cn', [6])}
        ch = self.choose([1, 5], procs, topology=topo)
        self.assertEqual(rules(ch), [(2, 2), (5, 1)])
        self.assertIn('in place of the layout\'s 1: CPU 0\'s core', ch['slots'][0]['why'])
        self.assertIsNone(ch['problem'])
        ch = self.choose([0, 5], procs, topology=topo)
        self.assertEqual(rules(ch), [(0, 1), (5, 1)])

    def test_two_cpus_of_one_core(self):
        """By physical core two of fio's CPUs never share a core, the layout's included: with
        groups that split the threads of a core (0,2,4,6 and 1,3,5,7), 3 (2's sibling) is not
        kept for queue 1 nor picked for it; 5 is. With 4 and 5 a CN's too, queue 1 has no CPU:
        refused."""
        topo = Q.topology(L.parse_lscpu(LANE_LSCPU))
        mq = {'0': '0,2,4,6', '1': '1,3,5,7'}
        ch = self.choose([2, 3], {'cn_a': ('cn', [6])}, mq=mq, topology=topo)
        self.assertEqual(rules(ch), [(2, 1), (5, 2)])
        self.assertIn('in place of the layout\'s 3: the core of a chosen fio CPU',
                      ch['slots'][1]['why'])
        ch = self.choose([2, 3], {'cn_a': ('cn', [4, 6])}, mq=mq, topology=topo)
        self.assertTrue(ch['refused'])
        self.assertIn('3: the core of a chosen fio CPU', ch['problem'])
        # counted by CPU (no topology) 3 has a queue of its own and is kept
        self.assertEqual(self.choose([2, 3], {'cn_a': ('cn', [6])}, mq=mq)['cpus'], [2, 3])

    def test_fewer_queues_than_cpus(self):
        ch = self.choose([1, 3], mq={'0': '0-7'}, numbers='discard')
        self.assertEqual(rules(ch), [(1, 1), (3, 'kept')])
        self.assertIn('the head has 1 hardware queue(s) for 2 fio CPUs', ch['problem'])
        self.assertFalse(ch['refused'])
        self.assertTrue(self.choose([1, 3], mq={'0': '0-7'})['refused'])

    def test_more_queues_than_cpus(self):
        """The best CPU over every queue without one: a free one (rule 2) on queue 0 before the
        free one on queue 3 and spdk_nvme_perf's."""
        mq = {'0': '0-1', '1': '2-3', '2': '4-5', '3': '6-7'}
        ch = self.choose([2, 3], {'cn_a': ('cn', [0]), 'dn1': ('dn', [4, 5])}, nvp=[7], mq=mq)
        self.assertEqual(rules(ch), [(2, 1), (1, 2)])
        self.assertEqual(ch['queues'], {2: '1', 1: '0'})
        self.assertIsNone(ch['problem'])

    def test_a_fio_cpu_no_queue_lists(self):
        ch = self.choose([1, 9], numbers='discard')
        self.assertEqual(rules(ch), [(1, 1), (5, 2)])
        ch = self.choose([1, 9], {'cn_a': ('cn', [0]), 'dn1': ('dn', [4, 5, 6, 7])},
                         numbers='discard')
        self.assertEqual(rules(ch), [(1, 1), (9, 'kept')])
        self.assertEqual(ch['slots'][1]['why'], 'the layout\'s: no hardware queue lists it')
        self.assertIsNotNone(ch['problem'])

    def test_queues_that_cannot_be_read(self):
        """No queue, a list that does not parse, a CPU in two queues: fio stays on the
        layout's CPUs with a problem, refused on a reported layout."""
        for mqs, why in (({}, 'no hardware queue'), ({'nvme0n1': {}}, 'shows no hardware'),
                         ({'nvme0n1': {'0': 'x'}}, 'does not parse'),
                         ({'nvme0n1': {'0': '0-3', '1': '3-7'}}, 'CPU 3 is in queues 0 and 1')):
            for numbers in ('discard', 'report'):
                ch = Q.choose(mqs, [1, 3], self.PROCS, [], numbers)
                self.assertEqual(ch['cpus'], [1, 3])
                self.assertEqual([s['rule'] for s in ch['slots']], ['kept', 'kept'])
                self.assertIn(why, ch['problem'])
                self.assertIn(Q.OWNER_CHOICES, ch['problem'])
                self.assertEqual(ch['refused'], numbers == 'report')


class Kinds(unittest.TestCase):
    """What a refused row and the table's header say of a choice's problem."""

    def test_without_topology(self):
        """A layout whose numbers are reported on a machine whose topology was not read: the
        choice (by CPU) is refused, its own problem kept after the reason."""
        lay = lane()
        lay['processes']['host']['cores'] = [3]
        ch = Q.without_topology(lane_choice(lay, numbers='report'))
        self.assertEqual(ch['cpus'], [3, 7])
        self.assertEqual((ch['kind'], ch['refused']), ('topology', True))
        self.assertTrue(ch['problem'].startswith('the machine\'s topology (lscpu) was not read'))
        ch = Q.without_topology(lane_choice(numbers='report'))
        self.assertEqual(ch['kind'], 'share')
        self.assertIn('; fio\'s CPUs 1,3 share hardware queues', ch['problem'])

    def test_status(self):
        ok = lane_choice()
        self.assertEqual(Q.status(ok), 'one per hardware queue of the head')
        self.assertEqual(Q.status(lane_choice(host_running=True)),
                         'SHARE a hardware queue of the head')
        bad = lane_choice(mqs={'nvme0c0n1': {}})
        self.assertEqual(Q.kind_of(bad), 'groups')
        self.assertEqual(Q.status(bad), 'may share a hardware queue of the head (its queue '
                         'groups are not known)')
        self.assertEqual(Q.status(lane_choice(numbers='report')),
                         'REFUSED, no point on this connection: ' + Q.KINDS['share'])
        # a choice recorded without "kind": by its groups
        old = dict(lane_choice(host_running=True), kind=None)
        self.assertEqual(Q.kind_of(old), 'share')
        self.assertEqual(Q.kind_of(dict(old, groups={})), 'groups')
        self.assertIsNone(Q.kind_of(ok))


class Jobs(unittest.TestCase):
    """A layout whose numbers are reported needs a fio CPU (and a queue) per job of its
    matrix's points."""

    def aws(self, cpus):
        lay = L.load(os.path.join(PERF_DIR, 'layouts', 'aws-stage-a.json'))
        lay['fio']['cpus'] = cpus
        return lay

    def test_the_aws_template(self):
        for mx in ('aws-full', 'aws-reduced', 'smoke'):
            self.assertIsNone(Q.jobs_problem(self.aws('auto:8'), mx))

    def test_too_few_fio_cpus(self):
        """4 fio CPUs for the per-core sweep's QD 256 (8 jobs): refused, unless the cases run
        have no such point; a layout without the sweep needs 4 (QD 128)."""
        why = Q.jobs_problem(self.aws('auto:4'), 'aws-full')
        self.assertIn('fio.cpus: 4 CPU(s), so 4 hardware queue(s)', why)
        self.assertIn('up to 8 fio jobs (QD 256) in matrix aws-full', why)
        self.assertIn('give fio at least 8 CPUs', why)
        self.assertIsNone(Q.jobs_problem(self.aws([40, 41, 42, 43]), 'aws-full', ['raw']))
        self.assertIsNone(Q.jobs_problem(self.aws('auto:1'), 'smoke'))
        lay = self.aws('auto:2')
        del lay['cn_core_sweep']
        self.assertIn('up to 4 fio jobs (QD 128)', Q.jobs_problem(lay, 'aws-full'))
        self.assertIsNone(Q.jobs_problem(lay, 'aws-full', ['x_cores_dnv']))  # no sweep: n/a

    def test_the_lane(self):
        """The lane's numbers are discarded (the lane checks by default): its 2 fio CPUs run
        QD 128 and 256 anyway."""
        self.assertIsNone(Q.jobs_problem(lane(), 'lane'))

    def test_the_full_checks_on_a_discarded_layout(self):
        """The rule follows the layout's checks, not its numbers: the lane's layout with checks
        "full" is refused for its 2 fio CPUs; the rehearsal (numbers discarded, checks full,
        8 fio CPUs) passes."""
        lay = lane()
        lay['checks'] = 'full'
        self.assertIn('under the full checks each job needs a CPU', Q.jobs_problem(lay, 'lane'))
        reh = L.load(os.path.join(PERF_DIR, 'layouts', 'aws-rehearsal.json'))
        self.assertIsNone(Q.jobs_problem(reh, 'aws-reduced'))
        reh['fio']['cpus'] = 'auto:4'
        self.assertIn('up to 8 fio jobs (QD 256)', Q.jobs_problem(reh, 'aws-reduced'))

    def test_checks_values(self):
        """choose() takes a layout's checks; a numbers value reads as the checks it defaults
        to; anything else is an error."""
        self.assertEqual([Q.is_full(x) for x in ('full', 'report', 'lane', 'discard')],
                         [True, True, False, False])
        with self.assertRaises(ValueError):
            Q.is_full('some')
        mqs = {'nvme0c0n1': dict(LANE_MQ)}
        for checks, refused in (('full', True), ('lane', False)):
            ch = Q.choose(mqs, [1, 3], Q.layout_procs(lane()), [7], checks)
            self.assertEqual(ch['refused'], refused, checks)


class Multipath(unittest.TestCase):
    """Native multipath with several paths (x_failover): every path must have the same groups."""

    def test_paths_with_the_same_groups(self):
        ch = lane_choice(mqs={'nvme0c0n1': dict(LANE_MQ), 'nvme0c1n1': {'0': '0-3', '1': '4-7'}})
        self.assertEqual(ch['cpus'], [3, 7])
        self.assertIsNone(ch['problem'])
        # the same partition under other queue numbers is the same groups
        ch = lane_choice(mqs={'nvme0c1n1': {'0': '4-7', '1': '0-3'}, 'nvme0c0n1': dict(LANE_MQ)})
        self.assertEqual(ch['cpus'], [3, 7])
        self.assertEqual(ch['numbering'], 'nvme0c0n1')     # the first path's numbers
        self.assertEqual(ch['queues'], {3: '0', 7: '1'})
        self.assertEqual(ch['layout_queues'], {1: '0', 3: '0'})

    def test_paths_with_other_groups(self):
        """A fio CPU's queue would depend on the path: the layout's CPUs, a problem, refused on
        a reported layout."""
        mqs = {'nvme0c0n1': dict(LANE_MQ), 'nvme0c1n1': {'0': '0-7'}}
        ch = lane_choice(mqs=mqs)
        self.assertEqual(ch['cpus'], [1, 3])
        self.assertEqual((ch['kind'], ch['numbering'], ch['layout_queues']), ('groups', None, {}))
        self.assertIn('the paths\' queue groups differ', ch['problem'])
        self.assertIn('nvme0c0n1: queue 0: 0-3; queue 1: 4-7; nvme0c1n1: queue 0: 0-7',
                      ch['problem'])
        self.assertFalse(ch['refused'])
        self.assertTrue(lane_choice(mqs=mqs, numbers='report')['refused'])
        mqs = {'nvme0c0n1': dict(LANE_MQ), 'nvme0c1n1': {}}
        self.assertIn('nvme0c1n1 shows no hardware queue', lane_choice(mqs=mqs)['problem'])


class TwoNodeBox(unittest.TestCase):
    """A box shaped like an i4i.metal: 128 CPUs, two NUMA nodes (node 0: 0-31 and 64-95, node 1:
    32-63 and 96-127, CPU i and i + 64 the threads of one core), four drives; the AWS template
    with fio on 4 CPUs (k = 4 queues). The queue groups are what group_cpus_evenly gives for 4
    queues on 2 nodes, siblings together (node 0's two first; layout.blk_mq_groups): to be read
    on the box."""

    MQ = {'0': '0-15,64-79', '1': '16-31,80-95', '2': '32-47,96-111', '3': '48-63,112-127'}

    def lscpu(self):
        return [{'cpu': i, 'core': i % 64, 'socket': (i % 64) // 32, 'node': (i % 64) // 32}
                for i in range(128)]

    def resolved(self, nodes, k=4):
        lay = L.load(os.path.join(PERF_DIR, 'layouts', 'aws-stage-a.json'))
        lay['fio']['cpus'] = 'auto:%d' % k
        drives = [{'bdf': '0000:%02x:00.0' % (0x81 + i),
                   'model': 'Amazon EC2 NVMe Instance Storage', 'node': n}
                  for i, n in enumerate(nodes)]
        return L.resolve(lay, self.lscpu(), drives)

    def choose(self, lay, numbers='report', mq=None):
        return Q.choose({'nvme0c0n1': dict(mq or self.MQ)}, L.cpus_of(lay, 'fio'),
                        Q.layout_procs(lay), L.cpus_of(lay, 'nvme_perf'), numbers,
                        topology=Q.topology(self.lscpu()))

    def test_the_groups_simulated(self):
        """layout.blk_mq_groups gives the fixture's groups at 4 queues."""
        groups = L.blk_mq_groups(self.lscpu(), 4)
        self.assertEqual({str(i): Q.cpu_list_text(g) for i, g in enumerate(groups)}, self.MQ)

    def test_the_drives_on_node_0(self):
        """fio's auto CPUs are one free physical core in each queue's group, the group's last
        (15, 31 on node 0; 47, 63 on node 1, which the layout lists first), kept from the DNs
        (1-8) and the CNs (9-14, 16-19): every queue keeps the layout's own CPU, nothing
        refused. fio on 40-43, all in queue 2, with queue 0's cores CPU 0's, the DNs' and CN
        A's, is refused."""
        lay = self.resolved([0, 0, 0, 0])
        self.assertEqual(L.cpus_of(lay, 'fio'), [47, 63, 15, 31])
        self.assertEqual(L.cpus_of(lay, 'dn1'), [1, 2])
        self.assertEqual(L.cpus_of(lay, 'dn4'), [7, 8])
        ch = self.choose(lay)
        self.assertEqual(rules(ch), [(47, 1), (63, 1), (15, 1), (31, 1)])
        self.assertEqual((ch['problem'], ch['refused'], ch['unit']),
                         (None, False, 'physical core'))
        # fio's jobs take the layout's first, off the drives' node: a one-job point on 47
        self.assertEqual(W.job_cpus(32, ch['cpus']), [47])
        # fio on 40-43: refused by physical core
        old = dict(lay, fio=dict(lay['fio'], cpus=[40, 41, 42, 43]))
        old['processes'] = dict(lay['processes'])
        for n, c in (('dn1', [1, 2]), ('dn2', [3, 4]), ('dn3', [5, 6]), ('dn4', [7, 8]),
                     ('cn_a', list(range(9, 17))), ('cn_b', [17, 18])):
            old['processes'][n] = dict(lay['processes'][n], cores=c)
        ch = self.choose(old)
        self.assertEqual((ch['kind'], ch['refused']), ('share', True))
        self.assertIn('queue 0 (0-15,64-79) has no CPU fio may take (by physical core)',
                      ch['problem'])

    def test_the_drives_on_both_nodes(self):
        """Two drives on each node: the DNs 1-4 and 32-35, the CNs 5-14, spdk_nvme_perf 36-43,
        the host process 44; fio on one free core of each queue's group, every queue kept."""
        lay = self.resolved([0, 0, 1, 1])
        self.assertEqual(L.cpus_of(lay, 'fio'), [47, 63, 15, 31])
        self.assertEqual(L.cpus_of(lay, 'host'), [44])
        self.assertEqual(L.cpus_of(lay, 'nvme_perf'), list(range(36, 44)))
        ch = self.choose(lay)
        self.assertEqual(rules(ch), [(47, 1), (63, 1), (15, 1), (31, 1)])
        self.assertEqual(ch['queues'], {47: '2', 63: '3', 15: '0', 31: '1'})
        self.assertIsNone(ch['problem'])
        self.assertEqual(ch['cpus'], [47, 63, 15, 31])
        self.assertEqual(W.job_cpus(128, ch['cpus']), [47, 63, 15, 31])

    def test_a_saved_layout_on_cpu_0s_sibling(self):
        """A saved layout that names CPU 0's sibling (64) or a DN's sibling (97: 33's) for fio:
        neither is kept by physical core; CPUs of their groups take their slots."""
        lay = self.resolved([0, 0, 1, 1])
        lay['fio']['cpus'] = [64, 97, 46, 47]
        ch = self.choose(lay)
        self.assertEqual(rules(ch), [(15, 2), (16, 2), (46, 1), (48, 2)])
        self.assertIn('in place of the layout\'s 64: CPU 0\'s core', ch['slots'][0]['why'])
        self.assertIn('in place of the layout\'s 97: a CN\'s or a DN\'s (dn3)',
                      ch['slots'][1]['why'])
        self.assertEqual(ch['cpus'], [46, 15, 16, 48])
        self.assertIsNone(ch['problem'])


class TheTemplateOnBoxes(unittest.TestCase):
    """The AWS template as it is (fio auto:8, so 8 queues) resolved on boxes shaped like the
    runbook's types, the kernel's groups simulated (layout.blk_mq_groups): by physical core no
    connection is refused, wherever the four drives sit, so that no refusal waits for the
    kernel phase's smoke, after the launch and the setup. The box's own groups are still read
    at every connect."""

    def lscpu(self, cores, nodes=2):
        n = cores * nodes
        return [{'cpu': i, 'core': i % n, 'socket': (i % n) // cores, 'node': (i % n) // cores}
                for i in range(2 * n)]

    def check(self, cores, nodes):
        rows = self.lscpu(cores)
        lay = L.load(os.path.join(PERF_DIR, 'layouts', 'aws-stage-a.json'))
        drives = [{'bdf': '0000:%02x:00.0' % (0x81 + i),
                   'model': 'Amazon EC2 NVMe Instance Storage', 'node': n}
                  for i, n in enumerate(nodes)]
        r = L.resolve(lay, rows, drives)
        k = len(L.cpus_of(r, 'fio'))
        self.assertEqual(k, 8)
        groups = L.blk_mq_groups(rows, k)
        mq = {str(i): Q.cpu_list_text(g) for i, g in enumerate(groups)}
        ch = Q.choose({'nvme0c0n1': mq}, L.cpus_of(r, 'fio'), Q.layout_procs(r),
                      L.cpus_of(r, 'nvme_perf'), 'report', topology=Q.topology(rows))
        self.assertEqual((ch['problem'], ch['refused']), (None, False), (cores, nodes))
        self.assertEqual(rules(ch), [(c, 1) for c in L.cpus_of(r, 'fio')])
        # the queues' numbers may differ on the box (nodes of equal size in no set order): the
        # same choice with node 1's groups numbered first
        swapped = {str(i): mq[str((i + k // 2) % k)] for i in range(k)}
        ch = Q.choose({'nvme0c0n1': swapped}, L.cpus_of(r, 'fio'), Q.layout_procs(r),
                      L.cpus_of(r, 'nvme_perf'), 'report', topology=Q.topology(rows))
        self.assertIsNone(ch['problem'])
        return r, groups

    def test_an_i4i_metal_shaped_box(self):
        for nodes in ([0, 0, 0, 0], [0, 0, 1, 1], [0, 1, 0, 1], [1, 1, 1, 1]):
            r, groups = self.check(32, nodes)
        r, groups = self.check(32, [0, 0, 0, 0])
        self.assertEqual(Q.cpu_list_text(groups[0]), '0-7,64-71')
        self.assertEqual(Q.cpu_list_text(groups[7]), '56-63,120-127')
        self.assertEqual(L.cpus_of(r, 'fio'), [39, 47, 55, 63, 7, 15, 23, 31])
        self.assertEqual([L.cpus_of(r, n) for n in ('dn1', 'dn2', 'dn3', 'dn4')],
                         [[1, 2], [3, 4], [5, 6], [8, 9]])
        self.assertEqual(L.cpus_of(r, 'cn_a'), [10, 11, 12, 13, 14, 16, 17, 18])

    def test_an_i3en_metal_shaped_box(self):
        """96 CPUs, two nodes of 24 cores: groups of 6 cores."""
        for nodes in ([0, 0, 0, 0], [0, 0, 1, 1]):
            r, groups = self.check(24, nodes)
        self.assertEqual(Q.cpu_list_text(groups[0]), '0-5,48-53')


class Groups(unittest.TestCase):
    """layout.blk_mq_groups, the kernel's group_cpus_evenly simulated."""

    def test_the_lane(self):
        rows = L.parse_lscpu(LANE_LSCPU)
        self.assertEqual(L.blk_mq_groups(rows, 2), [[0, 1, 2, 3], [4, 5, 6, 7]])
        self.assertEqual({str(i): ', '.join(str(c) for c in g)
                          for i, g in enumerate(L.blk_mq_groups(rows, 2))}, LANE_MQ)
        self.assertEqual(L.blk_mq_groups(rows, 1), [list(range(8))])
        # 3 queues on 8 CPUs: 3, 3 and 2 (the rounding's extra groups first), siblings kept
        # together while the group has room
        self.assertEqual(L.blk_mq_groups(rows, 3), [[0, 1, 2], [3, 4, 5], [6, 7]])

    def test_nodes_of_unequal_size_and_fewer_queues_than_nodes(self):
        rows = ([{'cpu': i, 'core': i, 'socket': 0, 'node': 0} for i in range(12)] +
                [{'cpu': 12 + i, 'core': i, 'socket': 1, 'node': 1} for i in range(4)])
        # node 1 (4 CPUs) first: the kernel takes the nodes from the fewest CPUs up
        self.assertEqual(L.blk_mq_groups(rows, 4), [list(range(12, 16)), [0, 1, 2, 3],
                                                    [4, 5, 6, 7], [8, 9, 10, 11]])
        self.assertEqual(L.blk_mq_groups(rows, 2), [list(range(12)), list(range(12, 16))])
        self.assertEqual(L.blk_mq_groups(rows, 1), [list(range(16))])


if __name__ == '__main__':
    unittest.main()

# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of dnvlab.flows' pure helpers (the mapping of a store cluster to its leg blocks,
F3 diffs, the token-0 rows, counter deltas, the fill plans) and of the agreement between the
flows (flows.py's, flows_m5's, flows_m6's and flows_m7's), the suite's cases (lab/tests/run_lab.py)
and the recorded cases of scripts/vm-run.sh; every load on the host process names its pool. No
socket, no SPDK, no device."""

import ast
import importlib.util
import inspect
import os
import re
import subprocess
import sys
import unittest
from unittest import mock

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
LAB = os.path.dirname(os.path.dirname(HERE))
ROOT = os.path.dirname(LAB)
sys.path.insert(0, LAB)

from dnvlab import bitmap, flows, flows_m5, flows_m6, flows_m7, flows_m8, flows_m10  # noqa: E402
from dnvlab import flows_m11  # noqa: E402
from dnvlab import model, node  # noqa: E402
from dnvlab import world  # noqa: E402
from dnvlab import sizes as sz  # noqa: E402
import common  # noqa: E402  (mirror/test/harness, via dnvlab)

MiB = sz.MiB


class PureHelpers(unittest.TestCase):

    def test_result_reads_keys_as_attributes(self):
        r = flows.Result(a=1)
        self.assertEqual(r.a, 1)
        self.assertEqual(r['a'], 1)
        with self.assertRaises(AttributeError):
            r.missing

    def test_token0_counts(self):
        rows = node.Rows()
        rows.ok('dnv-x-ca-1 bitmap', 'token 0: 1 of 1 regions')
        rows.ok('dnv-x-ca-2 bitmap', 'token 0: 3 of 32 regions')
        rows.error('dnv-x-ca-3 bitmap', 'token 0 refused: -22')
        rows.ok('dnv-x-ca-4', 'started on a, b, term 2')
        self.assertEqual(flows.token0_counts(rows), {'dnv-x-ca-1': (1, 1),
                                                     'dnv-x-ca-2': (3, 32)})

    def test_new_answers(self):
        reqs = [{'token': 5, 'regions': 1}, {'token': 9, 'regions': 2},
                {'token': 5, 'regions': 3}, {'token': 0, 'regions': 4},
                {'token': 11, 'regions': 5}]
        self.assertEqual([q['regions'] for q in flows.new_answers(reqs, 2)], [5])
        self.assertEqual([q['regions'] for q in flows.new_answers(reqs, 0)], [1, 2, 3, 5])
        self.assertEqual(flows.new_answers(reqs, 5), [])
        self.assertEqual(flows.new_answers([], 0), [])

    def test_growth_actions(self):
        groups = {(1, 10): 1, (1, 11): 1, (2, 20): 3, (3, 30): 2}
        limits = {1: 4, 2: 3, 3: 4}
        # one growth per pool per pass; a slice at its pool's limit is refused, never grown
        self.assertEqual(flows.growth_actions([(1, 10), (1, 11), (2, 20), (3, 30)], groups,
                                              limits),
                         ([(1, 10), (3, 30)], [(2, 20)]))
        self.assertEqual(flows.growth_actions([], groups, limits), ([], []))
        self.assertEqual(flows.growth_actions([(2, 20), (2, 20)], groups, limits), ([], [(2, 20)]))
        # an unknown slice or pool counts as at its limit (nothing grows that the record lacks)
        self.assertEqual(flows.growth_actions([(9, 90)], groups, limits), ([], [(9, 90)]))

    def test_auto_grow_phases(self):
        """Each phase's range crosses the mark of the store as it is, never fills it, and
        stays below the mark once the phase's growth is done; the last phase meets the
        limit."""
        d = flows.AUTO_GROW_DATA_MIB
        ends = [d * e // 8 for e in flows.AUTO_GROW_ENDS]
        self.assertEqual(len(ends), flows.AUTO_GROW_GROUPS)
        self.assertEqual(ends, sorted(ends))
        for k, hi in enumerate(ends):
            total = d * (k + 1)
            self.assertGreaterEqual(100.0 * hi / total, 50.0, k)    # crosses the mark
            self.assertLess(hi, total, k)                            # never a full store
            if k + 1 < flows.AUTO_GROW_GROUPS:
                self.assertLess(100.0 * hi / (total + d), 50.0, k)  # below it after the growth
        self.assertLessEqual(ends[-1], flows.AUTO_GROW_GROUPS * d)  # inside the volume

    def test_new_clusters(self):
        self.assertEqual(flows.new_clusters([[0, 8]], [[0, 9]]), [8])
        self.assertEqual(flows.new_clusters([[0, 8], [20, 2]], [[0, 10], [20, 3]]),
                         [8, 9, 22])
        self.assertEqual(flows.new_clusters([[0, 8]], [[0, 8]]), [])

    def test_member_of_and_leg_lba(self):
        cs = sz.CLUSTER_SIZE
        layout = [bitmap.Member(0, 'md', 0, 8 * MiB, 'present'),
                  bitmap.Member(1, 'd0', 8 * MiB, 256 * MiB, 'present'),
                  bitmap.Member(2, 'd1', 264 * MiB, 256 * MiB, 'present')]
        self.assertEqual(flows.member_of(layout, 0).bdev, 'md')
        self.assertEqual(flows.member_of(layout, 7).bdev, 'md')
        self.assertEqual(flows.member_of(layout, 8).bdev, 'd0')
        self.assertEqual(flows.member_of(layout, 263).bdev, 'd0')
        self.assertEqual(flows.member_of(layout, 264).bdev, 'd1')
        self.assertIsNone(flows.member_of(layout, 520))
        d0 = layout[1]
        off = sz.mirror_data_offset(32)           # 1 MiB for a 256 MiB mirror
        self.assertEqual(off, MiB)
        # store cluster 8 is d0's first: leg byte = data offset
        self.assertEqual(flows.leg_lba(8, 0, d0, off), off // 4096)
        # block 5 of store cluster 10: 2 clusters into d0
        self.assertEqual(flows.leg_lba(10, 5, d0, off), (off + 2 * cs) // 4096 + 5)
        with self.assertRaises(ValueError):
            flows.leg_lba(7, 0, d0, off)

    def test_counter_delta(self):
        a = {'m1': {'writes': 5, 'write_zeroes': 1}, 'm2': {'writes': 1}}
        b = {'m1': {'writes': 7, 'write_zeroes': 4}, 'm2': {'writes': 10}, 'm3': {'writes': 2}}
        self.assertEqual(flows.counter_delta(a, b, 'writes', ['m1']), 2)
        self.assertEqual(flows.counter_delta(a, b, 'write_zeroes', ['m1', 'm2']), 3)
        self.assertEqual(flows.counter_delta(a, b, 'writes'), 2 + 9 + 2)

    def test_named(self):
        probs = ['cn_a: gate of namespace 1: mode fail_all, want pass',
                 'dn1: leg 0000000000000006: hosts [a, b], want [a]']
        self.assertTrue(flows.named(probs, 'cn_a', 'gate of namespace 1', 'fail_all'))
        self.assertTrue(flows.named(probs, 'dn1', '0000000000000006', 'b'))
        self.assertFalse(flows.named(probs, 'cn_a', 'hosts'))
        self.assertFalse(flows.named([], 'x'))

    def test_rpc_line(self):
        self.assertEqual(flows.rpc_line({'method': 'dnv_mirror_create',
                                         'params': {'name': 'm', 'legs': ['a']}}),
                         'dnv_mirror_create m')
        self.assertEqual(flows.rpc_line({'method': 'nvmf_subsystem_add_host',
                                         'params': {'nqn': 'q', 'host': 'h'}}),
                         'nvmf_subsystem_add_host q')
        self.assertEqual(flows.rpc_line({'method': 'bdev_lvol_create_lvstore',
                                         'params': {'bdev_name': 'c', 'lvs_name': 's'},
                                         'error': {'code': -17}}),
                         'bdev_lvol_create_lvstore s -> error -17')
        self.assertEqual(flows.rpc_line({'method': 'framework_start_init', 'params': None,
                                         'refused': True}),
                         'framework_start_init -> refused')

    def test_problem_rows_and_check_rows(self):
        rows = node.Rows()
        rows.ok('a', 'fine')
        rows.pending('m', 'running without x (re-add is M6)')
        rows.error('b', 'broken')
        self.assertEqual([r['object'] for r in flows.problem_rows(rows)], ['m', 'b'])
        allow = lambda r: r['object'] == 'm'          # noqa: E731
        self.assertEqual([r['object'] for r in flows.problem_rows(rows, allow)], ['b'])
        with self.assertRaises(common.TestFail) as cm:
            flows.check_rows(rows, 'cn_a: test', allow)
        self.assertIn('b error: broken', str(cm.exception))
        self.assertNotIn('re-add', str(cm.exception))
        ok = node.Rows()
        ok.ok('a')
        self.assertIs(flows.check_rows(ok, 'x'), ok)

    def test_fill_plans(self):
        s = sz.SliceSizes(256 * MiB, 4)
        md = model.Group(1, model.META, 'u', s.md_size)
        d0 = model.Group(2, model.DATA, 'u', 256 * MiB)
        md_leg = model.Leg(3, model.Side(4, 1, s.md_side_size))
        d_leg = model.Leg(5, model.Side(6, 1, s.data_side_size))
        self.assertEqual(flows.head_and_tail_plan(md, md_leg), [(0, 16)])
        blocks = s.data_side_size // 4096
        self.assertEqual(flows.head_and_tail_plan(d0, d_leg),
                         [(0, 16), (blocks - flows.SIDE_CONTROL_BLOCKS,
                                    flows.SIDE_CONTROL_BLOCKS)])
        plan = flows.data_head_plan(32)
        self.assertEqual(plan(md, md_leg), [])
        self.assertEqual(plan(d0, d_leg), [(s.data_data_offset // 4096, 32 * 256)])
        # the filled area is the data area's first clusters, within the side
        lba, n = plan(d0, d_leg)[0]
        self.assertLessEqual((lba + n) * 4096, s.data_side_size)

    def test_cmp(self):
        out = []
        flows._cmp(out, 'p', 'x', 1, 1)
        flows._cmp(out, 'p', 'y', 1, 2)
        flows._cmp(out, 'p', 'z', 5, '>= 6', 5 >= 6)
        self.assertEqual(out, ['p: y 1, want 2', "p: z 5, want '>= 6'"])


class SuiteAgreement(unittest.TestCase):
    """The flows, the suite's cases and the recorded cases of scripts/vm-run.sh agree."""

    @classmethod
    def setUpClass(cls):
        spec = importlib.util.spec_from_file_location(
            'run_lab', os.path.join(LAB, 'tests', 'run_lab.py'))
        cls.run_lab = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.run_lab)

    def test_suite_cases_are_the_flows(self):
        self.assertEqual(self.run_lab.S.name, 'lab')
        self.assertEqual([n for n, _ in self.run_lab.S.cases], list(flows_m11.LAB_FLOWS))
        self.assertEqual(flows_m5.LAB_FLOWS, flows.M4_FLOWS + flows_m5.M5_FLOWS)
        self.assertEqual(flows_m6.LAB_FLOWS, flows_m5.LAB_FLOWS + flows_m6.M6_FLOWS)
        self.assertEqual(flows_m7.LAB_FLOWS, flows_m6.LAB_FLOWS + flows_m7.M7_FLOWS)
        self.assertEqual(flows_m8.LAB_FLOWS, flows_m7.LAB_FLOWS + flows_m8.M8_FLOWS)
        self.assertEqual(flows_m8.M8_FLOWS, ('stripe_no_space',))
        self.assertEqual(flows_m8.ONE_SLICE_FLOWS, flows_m6.M6_FLOWS)
        self.assertEqual(flows_m8.sliced_flows(),
                         flows.M4_FLOWS + flows_m5.M5_FLOWS + flows_m7.M7_FLOWS
                         + flows_m8.M8_FLOWS)
        # the clone and transfer cases after the stripe case; clone and clone_takeover also at
        # several slices
        self.assertEqual(flows_m10.LAB_FLOWS, flows_m8.LAB_FLOWS + flows_m10.M10_FLOWS)
        self.assertEqual(flows_m10.ONE_SLICE_FLOWS,
                         flows_m8.ONE_SLICE_FLOWS + flows_m10.M10_ONE_SLICE)
        self.assertEqual(flows_m10.sliced_flows(),
                         flows_m8.sliced_flows() + ('clone', 'clone_takeover'))
        for n in flows_m10.M10_FLOWS:
            self.assertTrue(callable(getattr(flows_m10, n)), n)
        # single_path after the clone and transfer cases, at one slice only
        self.assertEqual(flows_m11.LAB_FLOWS, flows_m10.LAB_FLOWS + flows_m11.M11_FLOWS)
        self.assertEqual(flows_m11.ONE_SLICE_FLOWS,
                         flows_m10.ONE_SLICE_FLOWS + flows_m11.M11_FLOWS)
        for n in flows.M4_FLOWS:
            self.assertTrue(callable(getattr(flows, n)), n)
        for n in flows_m5.M5_FLOWS:
            self.assertTrue(callable(getattr(flows_m5, n)), n)
        for n in flows_m6.M6_FLOWS:
            self.assertTrue(callable(getattr(flows_m6, n)), n)
            self.assertIn(n, flows_m6.M6_WORLD)
        for n in flows_m7.M7_FLOWS:
            self.assertTrue(callable(getattr(flows_m7, n)), n)
        for n in flows_m8.M8_FLOWS:
            self.assertTrue(callable(getattr(flows_m8, n)), n)

    def test_every_case_builds_its_world_and_calls_its_flow(self):
        """Each case of the suite run with a stand-in World and stand-in flows: the World is
        built with arguments world.World takes and needs that are lab options, the flow called
        with arguments its own signature takes (a renamed World parameter or flow argument
        otherwise shows only on the lane, as a TypeError)."""
        sig = inspect.signature(world.World)
        made = []

        class StandIn:
            def __init__(self, *a, **kw):
                b = sig.bind(*a, **kw)            # TypeError on a call World does not take
                world.options(None, b.arguments.get('needs'))   # ValueError: no lab option
                made.append(b.arguments.get('needs'))

            def __enter__(self):
                return self

            def __exit__(self, *_e):
                return False

        def stand_in_for(fn, called):
            fsig = inspect.signature(fn)

            def run(*a, **kw):
                fsig.bind(*a, **kw)               # TypeError on a call the flow does not take
                called.append(fn.__name__)
            run.world_needs = getattr(fn, 'world_needs', None)
            return run

        mods = [(flows, flows.M4_FLOWS), (flows_m5, flows_m5.M5_FLOWS),
                (flows_m6, flows_m6.M6_FLOWS), (flows_m7, flows_m7.M7_FLOWS),
                (flows_m8, flows_m8.M8_FLOWS), (flows_m10, flows_m10.M10_FLOWS),
                (flows_m11, flows_m11.M11_FLOWS)]
        for name, case in self.run_lab.S.cases:
            called = []
            made.clear()
            with mock.patch.object(self.run_lab.world, 'World', StandIn):
                patches = [mock.patch.object(m, n, stand_in_for(getattr(m, n), called))
                           for m, ns in mods for n in ns]
                for x in patches:
                    x.start()
                try:
                    case(mock.Mock(tdir='/nonexistent/%s' % name))
                finally:
                    for x in patches:
                        x.stop()
            self.assertEqual(called, [name], name)
            self.assertEqual(len(made), 1, name)
            if name in flows_m6.M6_FLOWS:
                self.assertEqual(made[0], flows_m6.M6_WORLD[name], name)
            if name == 'takeover':
                self.assertEqual(made[0], {'addrs': True})
            if name == 'stripe_no_space':
                self.assertEqual(made[0], {'slices': 4})

    def test_one_slice_cases_refused_at_several_slices(self):
        """At --slices above 1 a leg-operation case fails at once, before its World is made; at
        one slice it runs; the other cases do not refuse."""
        made = []

        class StandIn:
            def __init__(self, *a, **kw):
                made.append(kw.get('needs'))

            def __enter__(self):
                return self

            def __exit__(self, *_e):
                return False
        cases = dict(self.run_lab.S.cases)
        for slices in (4, 2):
            for name in flows_m11.ONE_SLICE_FLOWS:
                made.clear()
                ctx = mock.Mock(tdir='/nonexistent/%s' % name,
                                args=world.options(None, {'slices': slices}))
                mod = flows_m6 if name in flows_m6.M6_FLOWS else (
                    flows_m11 if name in flows_m11.M11_FLOWS else flows_m10)
                with mock.patch.object(self.run_lab.world, 'World', StandIn), \
                        mock.patch.object(mod, name) as fn:
                    with self.assertRaises(common.TestFail) as e:
                        cases[name](ctx)
                    fn.assert_not_called()
                self.assertEqual(made, [], name)
                self.assertIn('one slice only', str(e.exception))
        for name in ('md_leg_fail_readd', 'host_io', 'stripe_no_space', 'clone', 'transfer'):
            made.clear()
            mod = flows_m6 if name in flows_m6.M6_FLOWS else (
                flows_m8 if name in flows_m8.M8_FLOWS else
                flows_m10 if name in flows_m10.M10_FLOWS else flows)
            slices = 1 if name in flows_m11.ONE_SLICE_FLOWS else 4
            ctx = mock.Mock(tdir='/nonexistent/%s' % name,
                            args=world.options(None, {'slices': slices}))
            with mock.patch.object(self.run_lab.world, 'World', StandIn), \
                    mock.patch.object(mod, name) as fn:
                cases[name](ctx)
                fn.assert_called_once()
            self.assertEqual(len(made), 1, name)

    def vm_run_text(self):
        with open(os.path.join(ROOT, 'scripts', 'vm-run.sh')) as f:
            return f.read()

    def test_vm_run_records_the_cases(self):
        text = self.vm_run_text()
        m = re.search(r'^\s*\[lab\]="([^"]*)"', text, re.M)
        self.assertIsNotNone(m, 'no LANE_CASES[lab] list in scripts/vm-run.sh')
        self.assertEqual(m.group(1).split(), list(flows_m11.LAB_FLOWS))
        m = re.search(r'^LAB_ONE_SLICE="([^"]*)"', text, re.M)
        self.assertIsNotNone(m, 'no LAB_ONE_SLICE list in scripts/vm-run.sh')
        self.assertEqual(m.group(1).split(), list(flows_m11.ONE_SLICE_FLOWS))

    def vm_run_bash(self, body):
        """body run by bash after vm-run.sh's lane case lists and its lane_* functions (taken
        from the script's text; the script itself is not run), with a usage_die that exits 2:
        (exit status, stdout lines, stderr)."""
        text = self.vm_run_text()
        cases = re.search(r'^declare -A LANE_CASES=\(.*?^\)$', text, re.S | re.M).group(0)
        one = re.search(r'^LAB_ONE_SLICE=.*$', text, re.M).group(0)
        funcs = text[text.index('# lane_opt NAME'):text.index('LANE_EXPECT=\nlane=')]
        script = '\n'.join(['set -euo pipefail', 'usage_die() { printf "%s\\n" "$*" >&2; exit 2; }',
                            cases, one, funcs, body])
        res = subprocess.run(['bash', '-c', script], capture_output=True, text=True, timeout=30)
        return res.returncode, res.stdout.split(), res.stderr

    def test_vm_run_expects_the_cases_of_a_run(self):
        """scripts/vm-run.sh's expected cases (lane_expect) and a lab run's arguments at
        several slices (lane_sliced_args): every recorded case at one slice; at --slices 4 or
        --slices=4 all but the one-slice cases, which a run without --only leaves out and a
        run that names one is refused."""
        lab = ['lab.%s' % n for n in flows_m11.LAB_FLOWS]
        sliced = ['lab.%s' % n for n in flows_m11.sliced_flows()]
        for args in ('--repeat 2', '--slices 1', '--slices=1', ''):
            self.assertEqual(self.vm_run_bash('lane_expect lab %s' % args)[:2], (0, lab), args)
        for args in ('--slices 4', '--slices=4 --repeat 1', '--slices=2'):
            self.assertEqual(self.vm_run_bash('lane_expect lab %s' % args)[:2], (0, sliced),
                             args)
        self.assertEqual(self.vm_run_bash('lane_expect lab --slices=4 --only=host_io,snapshot,'
                                          'stripe_no_space')[:2],
                         (0, ['lab.host_io', 'lab.snapshot', 'lab.stripe_no_space']))
        self.assertEqual(self.vm_run_bash('lane_expect lab --slices 4 --only md_leg_fail_readd'
                                          )[:2], (0, []))
        self.assertEqual(self.vm_run_bash('lane_expect stripe --slices 4')[1][:1],
                         ['stripe.layout'])
        # a run's arguments at several slices
        rc, out, _e = self.vm_run_bash('lane_args=(--slices=4 --repeat 1); lane_sliced_args; '
                                       'printf "%s\\n" "${lane_args[@]}"')
        self.assertEqual((rc, out), (0, ['--only', ','.join(flows_m11.sliced_flows()),
                                         '--slices=4', '--repeat', '1']))
        rc, out, _e = self.vm_run_bash('lane_args=(--only host_io --slices 4); '
                                       'lane_sliced_args; printf "%s\\n" "${lane_args[@]}"')
        self.assertEqual((rc, out), (0, ['--only', 'host_io', '--slices', '4']))
        for args in ('--slices=4 --only=host_io,scrub', '--only leg_repair --slices 2',
                     '--slices=four'):
            rc, _o, err = self.vm_run_bash('lane_args=(%s); lane_sliced_args' % args)
            self.assertEqual(rc, 2, args)
            self.assertTrue(err.strip(), args)
        for args, want in (('lab --slices 4', 0), ('lab --slices=2 --repeat 1', 0),
                           ('lab --slices 1', 1), ('lab', 1), ('stripe --slices 4', 1),
                           ('lab --slices=x', 0)):
            rc, _o, _e = self.vm_run_bash('lane_sliced %s' % args)
            self.assertEqual(rc, want, args)

    def test_stage_carries_the_lab(self):
        with open(os.path.join(ROOT, 'scripts', 'stage-files.txt')) as f:
            entries = [ln.split() for ln in f if ln.strip() and not ln.startswith('#')]
        self.assertIn(['dnv', 'repo', 'lab/', 'dnv/lab/'], entries)


class PoolRatio(unittest.TestCase):
    """A pool's metadata ratio: the World's --md-ratio (sizes.MD_RATIO by default) unless the
    flow gives one; the leg-operation cases' pool keeps 100 (flows_m6.M6_RATIO)."""

    class Stop(Exception):
        pass

    def world(self, **over):
        w = mock.Mock(args=world.options(None, over or None), record=mock.Mock())
        w.cn_names.return_value = ('cn_a', 'cn_b')
        w.record.create_pool.side_effect = self.Stop
        return w

    def ratio_of(self, w, **kw):
        with self.assertRaises(self.Stop):
            flows.create_pool(w, **kw)
        return w.record.create_pool.call_args.kwargs['ratio']

    def test_the_default_follows_sizes(self):
        self.assertEqual(world.DEFAULTS['md_ratio'], sz.MD_RATIO)
        self.assertEqual(world.options().md_ratio, 10)
        self.assertEqual(self.ratio_of(self.world()), 10)

    def test_an_option_or_a_flow_gives_another(self):
        self.assertEqual(self.ratio_of(self.world(md_ratio=25)), 25)
        self.assertEqual(self.ratio_of(self.world(), ratio=100), 100)
        self.assertEqual(self.ratio_of(self.world(md_ratio=25), ratio=100), 100)

    def test_m6_keeps_its_ratio(self):
        w = self.world()
        with mock.patch.object(flows_m6.fo, 'start_world', return_value=None), \
                mock.patch.object(flows_m6.flows, 'create_pool', side_effect=self.Stop) as cp:
            with self.assertRaises(self.Stop):
                flows_m6.setup(w)
        self.assertEqual(cp.call_args.kwargs['ratio'], flows_m6.M6_RATIO)
        self.assertEqual(cp.call_args.kwargs['max_data_groups'], flows_m6.MAX_DG)


class HostProcessCalls(unittest.TestCase):
    """The host process's names take the pool (names.spdk_host_bdev(sp, ss, nsid)): ids are per
    pool, so a call that passes only the subsystem's id names another pool's bdev or fails."""

    def test_spdk_loads_name_their_pool(self):
        bad = []
        for fn in sorted(os.listdir(os.path.join(LAB, 'dnvlab'))):
            if not fn.endswith('.py'):
                continue
            path = os.path.join(LAB, 'dnvlab', fn)
            with open(path) as f:
                tree = ast.parse(f.read(), path)
            for n in ast.walk(tree):
                if not (isinstance(n, ast.Call) and isinstance(n.func, ast.Attribute)
                        and n.func.attr == 'for_world'):
                    continue
                v = n.func.value
                if (v.attr if isinstance(v, ast.Attribute) else getattr(v, 'id', None)) \
                        != 'SpdkLoad':
                    continue
                given = len(n.args) + sum(1 for k in n.keywords if k.arg in ('sp', 'ss', 'nsid'))
                if given < 4:       # w, sp, ss, nsid
                    bad.append('%s:%d' % (fn, n.lineno))
        self.assertEqual(bad, [], 'SpdkLoad.for_world without w, sp, ss, nsid')


if __name__ == '__main__':
    unittest.main()

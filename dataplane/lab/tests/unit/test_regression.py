# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of scripts/regression.sh's canonical list against scripts/vm-run.sh: every suite
string of the list parses as vm-run.sh parses its arguments (its options, those that take a value
with it), and the suite it names is one that vm-run.sh dispatches and lists in its usage, with
arguments only where vm-run.sh takes them; and the list covers the regression: every lane suite,
the lab at one and at four slices and the campaign with every recorded case, the kit's three runs
on the release stage, each stage's preflight before its suites. The scripts' text is read;
neither script is run. No socket, no SPDK, no device."""

import fnmatch
import os
import re
import sys
import unittest

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(os.path.dirname(HERE)))


def script_text(name):
    with open(os.path.join(ROOT, 'scripts', name)) as f:
        return f.read()


def canonical_lines(text):
    """The lines between regression.sh's 'CANONICAL=(' and its closing ')', stripped, without
    blank and comment lines; None if there is no such array."""
    m = re.search(r'^CANONICAL=\(\n(.*?)^\)$', text, re.S | re.M)
    if m is None:
        return None
    return [ln.strip() for ln in m.group(1).splitlines()
            if ln.strip() and not ln.strip().startswith('#')]


def case_arms(block, indent):
    """(patterns, body) of each arm of a bash case statement whose arms start at indent: an arm
    line is indent, then the patterns, then ')'; its body runs to the next arm line."""
    arm = re.compile('^%s([^\\s#()][^()]*)\\)(.*)$' % re.escape(indent))
    arms = []
    for ln in block.splitlines():
        m = arm.match(ln)
        if m:
            arms.append(([p.strip() for p in m.group(1).split('|')], m.group(2)))
        elif arms:
            arms[-1] = (arms[-1][0], arms[-1][1] + '\n' + ln)
    return arms


def vm_run_options(text):
    """vm-run.sh's options from its option loop: (those that take a value, those that do not).
    An option takes a value when its arm reads $2."""
    m = re.search(r'^while \(\(\$#\)\); do\n\tcase "\$1" in\n(.*?)^\tesac$', text, re.S | re.M)
    if m is None:
        return None, None
    value, flag = set(), set()
    for pats, body in case_arms(m.group(1), '\t'):
        names = [p for p in pats if re.fullmatch(r'--?[A-Za-z][A-Za-z0-9-]*', p)]
        (value if re.search(r'\$\{?2\b', body) else flag).update(names)
    return value, flag


def vm_run_suites(text):
    """The suite patterns vm-run.sh dispatches (the top-level case on $suite whose last arm
    refuses an unknown suite), and those of the check that lets a suite take arguments."""
    blocks = re.findall(r'^case "\$suite" in\n(.*?)^esac$', text, re.S | re.M)
    dispatch = [b for b in blocks if 'unknown suite' in b]
    with_args = [b for b in blocks if 'takes no arguments' in b]
    if len(dispatch) != 1 or len(with_args) != 1:
        return None, None
    suites = [p for pats, _b in case_arms(dispatch[0], '') for p in pats if p != '*']
    takes = [p for pats, body in case_arms(with_args[0], '') if 'usage_die' not in body
             for p in pats]
    return suites, takes


def vm_run_usage(text):
    """The Suites part of vm-run.sh's usage (its header comment, up to Options)."""
    start = text.index('# Suites')
    return text[start:text.index('# Options:', start)]


def parse_suite_string(spec, value_opts, flag_opts):
    """(suite, the words after it) of a suite string, parsed as vm-run.sh parses its arguments;
    raises ValueError on an option vm-run.sh does not know or a string without a suite."""
    words = spec.split()
    i = 0
    while i < len(words):
        w = words[i]
        if w == '--':
            i += 1
            break
        if not w.startswith('-'):
            break
        if w in value_opts:
            if i + 1 >= len(words):
                raise ValueError('%s: option %s without its value' % (spec, w))
            i += 2
        elif w in flag_opts:
            i += 1
        else:
            raise ValueError('%s: vm-run.sh has no option %s' % (spec, w))
    if i >= len(words):
        raise ValueError('%s: no suite' % spec)
    return words[i], words[i + 1:]


class CanonicalList(unittest.TestCase):
    """scripts/regression.sh's canonical list names suites that scripts/vm-run.sh runs."""

    @classmethod
    def setUpClass(cls):
        cls.vm_run = script_text('vm-run.sh')
        lines = canonical_lines(script_text('regression.sh'))
        if lines is None:
            raise AssertionError('no CANONICAL=( ... ) array in scripts/regression.sh')
        cls.lines = lines

    def specs(self):
        out = []
        for ln in self.lines:
            m = re.fullmatch(r'"(.*)"', ln)
            self.assertTrue(m and not set(m.group(1)) & set('"$`\\\''),
                            'scripts/regression.sh CANONICAL: not a plain double-quoted suite'
                            ' string: %s' % ln)
            out.append(m.group(1))
        return out

    def test_list_is_plain_and_unique(self):
        specs = self.specs()
        self.assertTrue(specs, 'scripts/regression.sh: the canonical list is empty')
        self.assertEqual(len(specs), len(set(specs)), 'a suite string twice in the list')
        for s in specs:
            self.assertEqual(s, ' '.join(s.split()), 'blanks in %r' % s)

    def test_parsers_read_vm_run(self):
        """The parts of vm-run.sh the checks below read are found (a changed layout of the
        script fails here, not as a wrong verdict below)."""
        value, flag = vm_run_options(self.vm_run)
        self.assertIsNotNone(value, 'no option loop in scripts/vm-run.sh')
        self.assertLessEqual({'--stage', '--variant', '--rounds', '--timeout', '--env'}, value)
        self.assertLessEqual({'--dry-run', '--no-deploy', '--help'}, flag)
        self.assertFalse(value & flag)
        suites, takes = vm_run_suites(self.vm_run)
        self.assertIsNotNone(suites, 'no suite dispatch in scripts/vm-run.sh')
        self.assertLessEqual({'fsuite', 'preflight', 'clean', 'perf', 'f-*'}, set(suites))
        self.assertLessEqual({'mirror', 'lab', 'perf', 'run'}, set(takes))
        self.assertNotIn('fsuite', takes)
        self.assertEqual(parse_suite_string('--timeout 9 --dry-run lab --slices=4', value, flag),
                         ('lab', ['--slices=4']))
        self.assertEqual(parse_suite_string('-- fsuite', value, flag), ('fsuite', []))
        for bad in ('--rounds 1', '--no-such-option fsuite', '--stage'):
            with self.assertRaises(ValueError, msg=bad):
                parse_suite_string(bad, value, flag)

    def test_every_suite_is_known_to_vm_run(self):
        value, flag = vm_run_options(self.vm_run)
        suites, takes = vm_run_suites(self.vm_run)
        usage = vm_run_usage(self.vm_run)
        for spec in self.specs():
            with self.subTest(spec=spec):
                suite, rest = parse_suite_string(spec, value, flag)
                self.assertTrue(any(fnmatch.fnmatchcase(suite, p) for p in suites),
                                '%r: scripts/vm-run.sh runs no suite %s' % (spec, suite))
                self.assertRegex(usage, r'(?<![\w-])%s(?![\w-])' % re.escape(suite),
                                 'scripts/vm-run.sh --help does not list %s' % suite)
                if rest:
                    self.assertTrue(any(fnmatch.fnmatchcase(suite, p) for p in takes),
                                    '%r: vm-run.sh suite %s takes no arguments' % (spec, suite))

    def test_perf_strings_name_a_recorded_matrix(self):
        """vm-run.sh refuses a perf run without --matrix or with a matrix it has no cases of."""
        m = re.search(r'^declare -A PERF_CASES=\((.*?)^\)$', self.vm_run, re.S | re.M)
        self.assertIsNotNone(m, 'no PERF_CASES in scripts/vm-run.sh')
        matrices = set(re.findall(r'^\s*\[([\w-]+)\]=', m.group(1), re.M))
        value, flag = vm_run_options(self.vm_run)
        for spec in self.specs():
            suite, rest = parse_suite_string(spec, value, flag)
            if suite != 'perf':
                continue
            with self.subTest(spec=spec):
                args = rest[1:] if rest[:1] == ['--'] else rest
                named = [b for a, b in zip(args, args[1:]) if a == '--matrix']
                named += [a[len('--matrix='):] for a in args if a.startswith('--matrix=')]
                self.assertTrue(named, 'perf without --matrix')
                self.assertIn(named[-1], matrices)


def lane_suites(text):
    """The lane suites of vm-run.sh: the keys of its LANE_SCRIPT (the declared array and the
    entries set after it)."""
    m = re.search(r'^declare -A LANE_SCRIPT=\((.*?)^\)$', text, re.S | re.M)
    if m is None:
        return None
    names = set(re.findall(r'^\s*\[([\w-]+)\]=', m.group(1), re.M))
    names.update(re.findall(r'(?:^|\s)LANE_SCRIPT\[([\w-]+)\]=', text, re.M))
    return names


def option_value(args, name):
    """The value of option name in args (--name=V or --name V; the last one wins), or None."""
    val = None
    for i, a in enumerate(args):
        if a.startswith(name + '='):
            val = a[len(name) + 1:]
        elif a == name and i + 1 < len(args):
            val = args[i + 1]
    return val


class CanonicalCoverage(unittest.TestCase):
    """The canonical list runs what the regression stands for: every lane suite of vm-run.sh;
    the lab at one slice and at four, and the campaign, each with every recorded case (no
    --only: vm-run.sh then expects all of LANE_CASES, at four slices all but LAB_ONE_SLICE);
    the kit's three runs on the release stage; each stage's preflight before its suites."""

    @classmethod
    def setUpClass(cls):
        cls.vm_run = script_text('vm-run.sh')
        cls.value, cls.flag = vm_run_options(cls.vm_run)
        cls.specs = [re.fullmatch(r'"(.*)"', ln).group(1)
                     for ln in canonical_lines(script_text('regression.sh'))]

    def parsed(self):
        out = []
        for spec in self.specs:
            words = spec.split()
            suite, rest = parse_suite_string(spec, self.value, self.flag)
            opts = words[:len(words) - len(rest) - 1]
            out.append((spec, opts, suite, rest))
        return out

    def test_every_lane_suite_runs(self):
        names = lane_suites(self.vm_run)
        self.assertTrue(names, 'no LANE_SCRIPT in scripts/vm-run.sh')
        self.assertLessEqual({'concat', 'gate', 'stripe', 'blk4k', 'lab', 'campaign', 'perf'},
                             names)
        ran = {suite for _s, _o, suite, _r in self.parsed()}
        self.assertFalse(names - ran, 'lane suites the canonical list never runs')

    def test_lab_and_campaign_run_every_recorded_case(self):
        slices = []
        for spec, _opts, suite, rest in self.parsed():
            if suite not in ('lab', 'campaign', 'concat', 'gate', 'stripe', 'blk4k'):
                continue
            with self.subTest(spec=spec):
                self.assertIsNone(option_value(rest, '--only'),
                                  '%r: --only narrows the recorded cases' % spec)
                self.assertFalse([a for a in rest if a.startswith('--parts')],
                                 '%r: --parts runs part of a case' % spec)
            if suite == 'lab':
                slices.append(option_value(rest, '--slices') or '1')
        self.assertEqual(sorted(slices), ['1', '4'],
                         'the lab runs once at one slice and once at four')
        self.assertEqual(sum(s == 'campaign' for _a, _b, s, _c in self.parsed()), 1)

    def test_kit_runs_on_the_release_stage(self):
        runs = []
        for spec, opts, suite, rest in self.parsed():
            if suite != 'perf':
                continue
            with self.subTest(spec=spec):
                self.assertEqual(option_value(opts, '--variant'), 'release',
                                 '%r: the kit measures the release stage' % spec)
                args = rest[1:] if rest[:1] == ['--'] else rest
                layout = option_value(args, '--layout')
                self.assertTrue(layout and os.path.isfile(os.path.join(ROOT, layout)),
                                '%r: no layout file %s' % (spec, layout))
                runs.append((layout, option_value(args, '--matrix'),
                             option_value(args, '--only')))
        self.assertEqual(sorted(runs, key=str), sorted([
            ('perf/layouts/lane.json', 'lane', None),
            ('perf/layouts/lane-blk4k.json', 'lane', 'raw,stock,dnv_base'),
            ('perf/layouts/lane.json', 'failover', None)], key=str))
        m = re.search(r'^\s*\[lane\]="([^"]*)"', self.vm_run, re.M)
        self.assertIsNotNone(m, 'no PERF_CASES[lane] in scripts/vm-run.sh')
        for layout, _matrix, only in runs:
            if only:
                self.assertLessEqual(set(only.split(',')), set(m.group(1).split()))

    def test_each_stage_is_checked_before_its_suites(self):
        parsed = self.parsed()
        self.assertEqual(parsed[0][0], '--stage build/stage-dnv preflight',
                         'the debug dnv stage is checked first')
        rel = [i for i, (s, _o, _su, _r) in enumerate(parsed)
               if s == '--stage build-rel/stage-dnv preflight']
        self.assertEqual(len(rel), 1, 'one preflight of the release dnv stage')
        for i, (spec, opts, suite, _rest) in enumerate(parsed):
            if option_value(opts, '--variant') == 'release' and suite != 'preflight':
                with self.subTest(spec=spec):
                    self.assertGreater(i, rel[0], '%r runs before the release preflight' % spec)


if __name__ == '__main__':
    unittest.main()

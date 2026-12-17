# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of scripts/regression.sh's canonical list against scripts/vm-run.sh: every suite
string of the list parses as vm-run.sh parses its arguments (its options, those that take a value
with it), and the suite it names is one that vm-run.sh dispatches and lists in its usage, with
arguments only where vm-run.sh takes them. The scripts' text is read; neither script is run. No
socket, no SPDK, no device."""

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


if __name__ == '__main__':
    unittest.main()

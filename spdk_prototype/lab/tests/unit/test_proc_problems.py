# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the harness's process checks (mirror/test/harness/spdk_proc.py), which every
lab and campaign case relies on: a failed assert() in a process log is a problem like a sanitizer
report; a planned kill -9 or SIGSTOP of a process that is not running fails the case; an
unexpected exit stays recorded across a restart. No process is started: a fake Popen stands for
one that has exited."""

import os
import signal
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..'))

import dnvlab  # noqa: E402,F401  (puts the harness on sys.path)
import common  # noqa: E402
import spdk_proc  # noqa: E402

ASSERT_LINE = "dnv_tgt: blobstore.c:4270: bs_blob_list_add: Assertion `blob != NULL' failed."


class FakePopen:
    """A process that has exited with rc (None: still running)."""

    def __init__(self, rc, pid=424242):
        self.pid = pid
        self.returncode = rc

    def poll(self):
        return self.returncode

    def wait(self, timeout=None):
        return self.returncode


class ProcProblems(unittest.TestCase):

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.p = spdk_proc.SpdkProc('cn_b', cores='0xc', mem_mb=1024, log_dir=self.tmp.name)

    def tearDown(self):
        self.tmp.cleanup()

    def run_of(self, rc, lines=()):
        """The process's current run: its log lines appended, its Popen exited with rc."""
        with open(self.p.log_path, 'a') as f:
            self.p.log_offset = f.tell()
            for ln in lines:
                f.write(ln + '\n')
        self.p.popen = FakePopen(rc)
        self.p.expected_exit = False
        self.p.exit_note = ''

    def test_assert_line_is_a_problem(self):
        self.assertTrue(spdk_proc.problem_line(ASSERT_LINE))
        self.assertTrue(spdk_proc.problem_line(
            "dnv_tgt: thread.c:2701: spdk_for_each_channel: Assertion 'false' failed."))
        self.assertTrue(spdk_proc.problem_line('SUMMARY: AddressSanitizer: heap-use-after-free'))
        self.assertFalse(spdk_proc.problem_line('AssertionError: the load stopped'))
        self.assertFalse(spdk_proc.problem_line('blobstore.c:8112: *ERROR*: Failed to open'))

    def test_assert_in_the_log_is_reported(self):
        self.run_of(-6, ['[ 1.0] starting', ASSERT_LINE])
        problems = spdk_proc.stop_all([self.p])
        self.assertIn('cn_b exited unexpectedly with rc -6', problems)
        self.assertTrue(any('Assertion `blob != NULL' in x for x in problems), problems)

    def test_assert_after_a_planned_kill_is_reported(self):
        """A kill that lands while the process aborts: the exit was expected, the assert is not."""
        self.run_of(-9, [ASSERT_LINE])
        self.p.expected_exit = True
        self.p.exit_note = 'killed (SIGKILL)'
        problems = spdk_proc.stop_all([self.p])
        self.assertEqual(len(problems), 1, problems)
        self.assertIn('Assertion', problems[0])

    def test_planned_kill_of_a_crashed_process_fails(self):
        self.run_of(-6, [ASSERT_LINE])
        with mock.patch.object(spdk_proc.os, 'kill') as k:
            with self.assertRaises(common.TestFail) as cm:
                self.p.kill()
        k.assert_not_called()
        msg = str(cm.exception)
        self.assertIn('planned kill -9 of cn_b, but it was not running', msg)
        self.assertIn('exited unexpectedly with rc -6', msg)
        self.assertIn('Assertion `blob != NULL', msg)
        # and the case's close reports it too (a kill in a thread may swallow the exception)
        problems = spdk_proc.stop_all([self.p])
        self.assertEqual(problems.count('cn_b exited unexpectedly with rc -6'), 1, problems)

    def test_second_kill_fails(self):
        """A kill of a process the case already killed: the planned moment is not the fault's."""
        self.run_of(-9)
        self.p.expected_exit = True
        self.p.exit_note = 'killed (SIGKILL)'
        with self.assertRaises(common.TestFail) as cm:
            self.p.kill()
        self.assertIn('already exited (killed (SIGKILL), rc -9)', str(cm.exception))
        self.assertEqual(spdk_proc.stop_all([self.p]), [])

    def test_planned_stop_of_a_dead_process_fails(self):
        self.run_of(-11)
        with mock.patch.object(spdk_proc.os, 'kill') as k:
            with self.assertRaises(common.TestFail) as cm:
                self.p.pause()
        k.assert_not_called()
        self.assertIn('planned SIGSTOP of cn_b', str(cm.exception))

    def test_never_started(self):
        with self.assertRaises(common.TestFail):
            self.p.kill()

    def test_unexpected_exit_survives_a_restart(self):
        """start() closes the ended run first: its exit and its log's reports are kept, though
        the new run's expected_exit starts False again."""
        self.run_of(-6, [ASSERT_LINE])
        self.p._close_run()                      # what start() does before the new Popen
        self.run_of(-9)                          # the new run, killed by the case
        self.p.expected_exit = True
        self.p.exit_note = 'killed (SIGKILL)'
        problems = spdk_proc.stop_all([self.p])
        self.assertIn('cn_b exited unexpectedly with rc -6', problems)
        self.assertTrue(any('Assertion' in x for x in problems), problems)
        self.assertEqual(len(problems), 2, problems)

    def test_start_closes_the_ended_run(self):
        self.run_of(-6, [ASSERT_LINE])
        with mock.patch.object(spdk_proc.common, 'marker_refusal', return_value=None), \
                mock.patch.object(spdk_proc.os, 'geteuid', return_value=0), \
                mock.patch.object(spdk_proc.os, 'access', return_value=True), \
                mock.patch.object(spdk_proc.subprocess, 'Popen',
                                  side_effect=OSError('no process in a unit test')):
            with self.assertRaises(OSError):
                self.p.start()
        self.assertEqual(self.p.past_exits, ['cn_b exited unexpectedly with rc -6'])
        self.assertFalse(self.p.expected_exit)

    def test_clean_kill_is_no_problem(self):
        self.p.popen = FakePopen(None)
        calls = []

        def fake_kill(pid, sig):
            calls.append(sig)
            self.p.popen.returncode = -9
        with mock.patch.object(spdk_proc.os, 'kill', side_effect=fake_kill):
            self.p.kill()
        self.assertEqual(calls, [signal.SIGKILL])
        self.assertEqual(spdk_proc.stop_all([self.p]), [])


if __name__ == '__main__':
    unittest.main()

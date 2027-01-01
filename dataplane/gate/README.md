<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# dnv_gate

`dnv_gate` is the bdev under each exported namespace of dnv's data plane, on every cntlr of the
pool (with a base on the primary only). It holds, fails and replays host IO, so that the stack below a namespace can be closed, swapped or lost while the namespace
stays (rows 14 and 27 of [docs/DECISIONS.md](../docs/DECISIONS.md)). Start with the top-level
[README.md](../README.md) for the rules and the quick start.

## What it is

1. An out-of-tree SPDK v26.09 bdev module, built against an unmodified SPDK. It holds IO in its own
   queue, not with `spdk_bdev_quiesce`, which has no timeout and no cancel (section 2 of
   [design/DESIGN.md](design/DESIGN.md)).
2. One gate per namespace, at the top of the stack only. It registers with its own size, block size
   and UUID, so a standby shows the namespace with a gate that has no base. A read-write gate takes
   a claim on its base that only other gates share, so two namespaces of one volume are two gates
   over one base.
3. Every hold has a deadline and an action (resume, or fail with a chosen NVMe status), and every
   held IO fails 20 s after it reached the gate at the latest. A resume may bring another base and
   replays the held IO in arrival order.
4. Modes `pass`, `fail_all` and `fail_writes` fail IO with a chosen NVMe status, which reaches the
   host unchanged; with no base, or once the pool's lease is lost (the mirror's lease flag reads
   1), IO fails with ANA Inaccessible. While the flag reads 2, held but not serving (no mirror of
   the pool runs on the node), and once the lease's expiry has come (the clock against the
   mirror's `valid_until`, checked inline), IO bound for the base fails the same way and held IO
   waits for its replay. An IO that comes back from the base with success completes with success
   only while the flag reads 0 and the expiry is ahead.
5. Hold on error, on by default: a base error other than no-space holds the gate until the agent
   resumes (its gate watch within a second, or a converge) or demotes, or the deadline fails the
   queue with a path status. With the option `hold_on_no_space` on (off by default; the agent sets
   it while the pool can grow), a no-space answer of the base holds the gate too, until the agent
   resumes it once the store has room, or the deadline fails the queue with Capacity Exceeded.
6. Read, write, Unmap, Write Zeroes and reset; no write cache, no flush, no abort. A reset is
   completed by the gate and fails what is queued.
7. Nine RPCs: `dnv_gate_create`, `dnv_gate_delete`, `dnv_gate_attach`, `dnv_gate_suspend`,
   `dnv_gate_resume`, `dnv_gate_set_mode`, `dnv_gate_set_lease`, `dnv_gate_set_options`,
   `dnv_gate_get`; and `dnv_gate_rpc_shutdown()` for `dnv_tgt`'s shutdown.
8. Reservations are not built; the design records the two routes SPDK v26.09 leaves open.
9. The code is MIT, written from the design; nothing is copied from Linux or any GPL source.

## Status

The module, its two unit-test programs, its seven mutants and the lane suite `gate` (20 cases, with
the `reset` op of `dnvtest_io`) are built as [design/DESIGN.md](design/DESIGN.md) sections 11 to 14
describe them; `dnv_tgt` links the module and calls `dnv_gate_rpc_shutdown()` from its shutdown
callback. Expected results: `gate_io_ut` 15 of 15 and `gate_ctl_ut` 15 of 15 under
`make unit-run`; the suite 20 of 20 `DNV-RESULT gate.*` lines PASS on a debug stage, no sanitizer
report; each of the seven mutants CAUGHT. The suite and the mutants are in the regression of the
top-level README (section 4, `scripts/regression.sh`). Section 15 of the design lists the design's
working choices, kept as built (decision row 108).

## Files

| Path | What |
|---|---|
| [design/DESIGN.md](design/DESIGN.md) | the contract, SPDK facts, threads, IO path, states (suspend, hold on error, resume and replay, deadlines and the age cap, release, delete, shutdown, reset, queue limit), attach checks, statuses, RPCs, the lab's flows, reservations, tests, mutants, and the design's working choices |
| [design/CITATIONS.md](design/CITATIONS.md) | a checked quote for every `spdk-26.09/<path>:<line>` reference of the design |
| `module/` | `dnv_gate.c` (bdev module, create, attach and its checks, the states: suspend, hold on error, resume and replay, deadlines, release, base removal; delete, destruct, set_mode, set_lease, set_options, shutdown), `dnv_gate_io.c` (channels, the IO path, the walks, the channel side of a replay, the age cap, reset), `dnv_gate_rpc.c` (the nine RPCs, the status JSON, `dnv_gate_rpc_shutdown()`), `dnv_gate_internal.h`, `include/dnv_gate.h` |
| `test/unit/` | two CUnit programs on SPDK's simulated threads, `gate_io_ut` (15 tests: rows 1-10, 5a, 5b, 5c, 24 and 27 of DESIGN.md section 11) and `gate_ctl_ut` (15 tests: rows 11-23, 25 and 26), the fake bdev layer and JSON-RPC server they share (`gate_ut_fakes.h`), and the `Makefile` around `mk/unit.mk` |
| `test/lane/` | `test_gate.py`, the lane suite `gate` (20 cases, DESIGN.md section 13: 16 in-process cases with exact statuses, the mutants' catchers; 4 cases through the lane's kernel NVMe/TCP host), and `hostload.py`, the host's journaled load (worker threads, O_DIRECT, dnvtest's block pattern and journal lines, checked live, by a read of the whole range from the host, and by `dnvtest_verify` in the target) |

## How the code follows the design

- The gate thread is the app thread. A change that channels must see is written to the published
  record under the gate's spinlock and pushed by a walk (`spdk_for_each_channel`); a channel copies
  the whole record at its create and at every visit, so the latest record always wins. One field
  is taken at the create only: the generation of the last resume's R1, which tells the gate whether
  a base error reported during a resume is already in its replay.
- A channel that sees a base error with hold on error queues the IO at once and keeps every later
  IO behind it (its own hold) until the gate, told by a message, holds every channel; a hold ends
  only with a deadline action, a resume, a release or the age cap. A message that arrives during
  an attach or a resume is kept until it ends, unless the resume's replay has the IO already, so
  that no channel holds IO without a gate hold and its deadline.
- A drain counts in one word, the drain's id and its count: a channel counts itself only while the
  id is the running drain's, so a drain called off at a deadline is ignored by every late visit
  and every late "drained".
- A replay collects the held IO of every channel into one array (R1), sorts it by arrival number
  and sends it to the channels run by run (R2), one run at a time, each acknowledged once its IO
  are at the base; R3 re-admits what arrived meanwhile.
- Every held IO keeps its arrival tick; an age poller per channel that holds IO fails it at 20 s.

## Mutants

Seven `#ifdef DNV_MUTANT_<NAME>` blocks in `module/`, `DNV_MUTANTS_gate` in the top `Makefile`
(DESIGN.md section 12). Each makes the unit test of the design's last column fail when the program
is built with the define (each test run alone, `-t <test>`, on a build with
`EXTRA_CFLAGS=-DDNV_MUTANT_<NAME>` in a scratch `BUILD_DIR`); the same test passes on the normal
build:

| Mutant | Unit test that fails | Lane catcher (`run_mutants.py`) |
|---|---|---|
| `gate_early_release` | `gate_ctl_ut` `test_suspend_drain` (row 13) | `gate.drain_stuck` |
| `gate_replay_unordered` | `gate_ctl_ut` `test_replay_order` (row 14) | `gate.replay_order` |
| `gate_no_deadline` | `gate_ctl_ut` `test_deadline_resume`, `test_deadline_fail` (rows 16, 17) | `gate.deadline_resume`, `gate.deadline_fail` |
| `gate_write_leak` | `gate_io_ut` `test_modes` (row 4) | `gate.modes` |
| `gate_no_lease` | `gate_io_ut` `test_lease`, `test_not_serving`, `test_lease_expiry`, `test_lease_at_completion` (rows 5, 5a, 5b, 5c) | `gate.lease_loss` |
| `gate_error_up` | `gate_io_ut` `test_hold` (row 6) | `gate.hold_on_error` |
| `gate_no_geometry` | `gate_ctl_ut` `test_other_base` (row 15) | `gate.resume_geometry` |

`make mutants` builds `dnv_tgt_gate_<rule>` beside the mirror's eleven and the stripe's
`stripe_view_member`, 19 builds in all. `run_mutants.py` names their catchers in the lane suite
`gate` (`test_gate.py` in `test/lane/`); `--bdev-module gate` runs the gate's seven alone, expected
7 CAUGHT. The regression runs every module's: `scripts/vm-run.sh mutants --repeat 2 --timeout 300`,
expected 18 CAUGHT of 19, the gate's seven among them, and the mirror's `no_epoch_drain` MISSED
(judged equivalent: [open_questions.md](../open_questions.md) B14).

## Build and test

On the build host, from the dataplane folder. The build host never starts an SPDK program
(rule 1 of the top-level README, section 2). The module is listed in `DNV_NEW_MODULES` of the top
`Makefile`:

```
make                          # builds the module into build/lib/libdnv_gate.a, linked into dnv_tgt
make unit-run                 # every CUnit program, the gate's two among them, with recorded counts
make UT=gate_io_ut unit-run   # one program
make mutants MUTANTS=gate_error_up   # one mutant dnv_tgt (DESIGN.md section 12)
make check                    # static checks; check-citations covers design/CITATIONS.md
make check-app                # dnv_tgt carries the gate's 9 RPCs and its bdev module
```

On the test lane, from a stage (the top-level README, section 4); the suite runs on the blobstore
VM with the preflight class `fullstack` (`nvme_tcp` loaded, `nvme-cli`, the kernel's native NVMe
multipath on):

```
scripts/vm-run.sh gate --repeat 1             # the recorded cases, once
scripts/vm-run.sh gate --only hold_on_error
scripts/vm-run.sh mutants --bdev-module gate --repeat 2 --timeout 300    # the seven mutants
```

The suite prints one `DNV-RESULT gate.<case> PASS|FAIL` line per case, and `scripts/vm-run.sh`
compares them with the recorded cases (`LANE_CASES`). The in-process cases check exact NVMe
statuses with `dnvtest_io` and catch the mutants; the `host_*` cases run a journaled load from the
lane's kernel NVMe/TCP host and check that it sees no error and loses or reorders nothing. A host
case connects to its own subsystem (an NQN per case) and disconnects only that one, in a finally
block: on a WSL2 lane the kernel, and so its NVMe host, is shared with the other distros.

<!-- SPDX-License-Identifier: MIT -->
<!-- Copyright (c) 2026 dnv authors -->

# dnv_stripe

`dnv_stripe` is the stripe layer of dnv's data plane. One stripe per volume of more than one slice,
on the pool's primary controller node, spreads the volume
over its thin lvols, one per slice, and the volume's gate sits on it (decision rows 16 and 19 of
[docs/DECISIONS.md](../docs/DECISIONS.md)). The same module has a second kind of bdev, the member
view: a read-only bdev that shows member i of an N-way stripe laid over one source bdev, the
external snapshot device of one slice's clone when a clone's destination has several slices
(decision row 24). Start with the top-level [README.md](../README.md) for the rules and the quick
start.

## What it is

1. An out-of-tree SPDK v26.09 bdev module, built against an unmodified SPDK. It uses SPDK's bdev
   interface, not SPDK's raid0, which turns a member's status into a plain failure and takes the
   array offline when a member goes (section 1 of [design/DESIGN.md](design/DESIGN.md)).
2. N members, 2 to 32, fixed at create in the order the agent gives, all of one size and a whole
   number of stripe units. The unit U is a power of two from 4 KiB to 1 MiB, 1 MiB by default, and
   U x N is at most 4 MiB: the control plane's bounds. A layout outside them is refused, never
   adjusted; the control plane narrows a default unit to fit (`model.FitStripe` in the repository;
   a unit the request names is judged, never narrowed), and the lab does the same. No stripe of one
   member: at one slice the gate sits on the lvol.
3. A pass-through with an address map: nothing on disk, no examine, nothing in the saved
   configuration. N, U and the member order live only in the control plane's record, which the CN
   agent's request carries; the agent compares them with `dnv_stripe_get` before it attaches a
   gate.
4. Reads and writes are cut by the bdev layer at unit ends, so each lies in one member. Unmap and
   Write Zeroes go to each member as one whole range, so a large discard still frees whole clusters
   in every member's lvol; Write Zeroes is never turned into writes. No write cache, no flush; a
   member that reports a volatile write cache is refused.
5. A member's status, NVMe detail included, passes up unchanged, so Capacity Exceeded from one full
   slice reaches the host. A removed member leaves a hole that fails IO while the other members
   serve; the stripe stays registered until it is deleted.
6. A reset is never passed to a member: the layer skips it when the IO drains, else the stripe
   completes it with a failure.
7. Member views are read-only and take a UUID at create, the link a clone keeps to its device; N
   views share one source, each with a read-many-write-none claim on it.
8. Six RPCs: `dnv_stripe_create`, `dnv_stripe_delete`, `dnv_stripe_get`,
   `dnv_stripe_view_create`, `dnv_stripe_view_delete`, `dnv_stripe_view_get`. A delete is refused
   while the object is claimed: a gate on a stripe, a clone on a view.
9. The code is MIT, written from the design; nothing is copied from Linux or any GPL source.

## Status

The module and its unit tests are as [design/DESIGN.md](design/DESIGN.md) sections 12 and 14
describe them; `dnv_tgt` links the module. The lane suite `stripe` has the eleven cases of the
design's section 13.1, listed in `LANE_CASES[stripe]` of `scripts/vm-run.sh`; once through, it
gives 11 of 11 PASS with no sanitizer report, and the regression (`scripts/regression.sh`) runs it
once.

dnv's CN agent (in the repository, `agent/cnagent`) puts a volume over several slices on a stripe:
made, or adopted only as the request has it, never healed, and torn down after the gate and before
the lvols and the stores; its unit tests run it against the Go fake of `dnv_tgt`. The lab's maps of
the stripe (`lab/dnvlab/stripes.py`) predict where a volume byte lands, and its cases at four
slices (the design's section 13.4: the cases of `flows.py`, `flows_m5.py` and `flows_m7.py`,
`clone`, `clone_takeover` and `clone_force_delete`, with `lab --slices=4`; and
`lab.stripe_no_space`, always at four slices) run over it. A clone over several slices uses the
member views (`agent/cnagent/clones.go`; the lab cases `clone`, `clone_takeover` and
`clone_force_delete` at four slices).

The module has one mutant, `stripe_view_member` (`DNV_MUTANT_STRIPE_VIEW_MEMBER`: view i maps
member i + 1 of its source; `DNV_MUTANTS_stripe` of the top `Makefile`, the suite `stripe` of
`mirror/test/harness/run_mutants.py`). The lane case `view_clone` catches it: the stripe over the
four clones of the views must read the source exactly. `scripts/vm-run.sh mutants` expects it
CAUGHT.

Section 15 of the design lists the module's working choices (points 1 to 13, kept as built:
decision row 108), the view's questions and how the clone code answers them (14 to 17), and two
points of the lab's use (18, 19).

## Files

| Path | What |
|---|---|
| [design/DESIGN.md](design/DESIGN.md) | the contract, the geometry and its maps, states, concurrency rules, IO path, the member view, removal, create and delete, failure cases, RPCs, the lab's use, tests, and the working choices |
| [design/CITATIONS.md](design/CITATIONS.md) | a checked quote for every `spdk-26.09/<path>:<line>` reference of the design |
| `module/` | `dnv_stripe.c` (bdev module, the registry, create of stripes and views with their checks, the control queue: detach after a removal, delete; destruct), `dnv_stripe_io.c` (channels, the IO path of both kinds, the detach visit), `dnv_stripe_map.h` (the block, range and view maps, no SPDK dependency), `dnv_stripe_rpc.c` (the six RPCs, the status JSON), `dnv_stripe_internal.h` |
| `test/unit/` | two CUnit programs on SPDK's simulated threads, `stripe_io_ut` (11 tests: rows 1-11 of DESIGN.md section 12) and `stripe_ctl_ut` (6 tests: rows 12-17, the RPCs in row 16), the fake bdev layer they share (`stripe_ut_fakes.h`), and the `Makefile` around `mk/unit.mk` |
| `test/lane/` | `test_stripe.py`, the lane suite `stripe` (eleven cases, DESIGN.md section 13.1: eight on stripes over thin lvols in four stores, three on member views of a malloc source, one of them with esnap clones), run by `scripts/vm-run.sh stripe` through `python/dnv_lane.py` |

## How the code follows the design

- One object, `struct dnv_stripe`, serves both kinds: a stripe has N member slots, a view one, its
  source. The slot table is filled before the io_device and the bdev are registered and never
  changes, except each slot's state word (`present`, `removed`, `closed`), which the IO path loads
  with acquire; so reads and writes take no lock and no shared atomic beyond that load, but for the
  relaxed status counters when a member IO fails.
- The channel context is sized for the object's slots at its io_device registration; each slot has
  the member's channel, a count of pieces in flight and a `detaching` flag.
- Reads and writes arrive cut at unit ends by the bdev layer (`optimal_io_boundary` = u with the
  split flag): one map (`dnv_stripe_map_member`, a shift and one division by N) and one member IO,
  whose status is copied into the stripe's IO with `spdk_bdev_io_set_base_io_status`.
- Unmap and Write Zeroes arrive whole (`max_unmap` and `max_write_zeroes` 0): one piece per member
  with a non-empty share (`dnv_stripe_map_share`, F_i(b) - F_i(a)), in member order, the first
  failure in completion order kept with its detail; -ENOMEM waits on that member's bdev and resumes
  at the refused piece. This is the concat's code with another cut.
- A REMOVE sets the slot `removed` at once and queues a detach on the app thread: every channel
  puts the member's channel once its pieces have ended, then the descriptor is closed. The object
  stays registered; destruct waits for a running detach before it unregisters the io_device.
- Delete checks for a claim with a write open of the object itself (a claimed bdev refuses a
  writer), then unregisters and answers after destruct.

## Build and test

On the build host, from the dataplane folder. The build host never starts an SPDK program
(rule 1 of the top-level README, section 2). The module is listed in `DNV_NEW_MODULES` of the top
`Makefile`:

```
make                          # builds the module into build/lib/libdnv_stripe.a, linked into dnv_tgt
make unit-run                 # every CUnit program, the stripe's two among them, with recorded counts
make UT=stripe_io_ut unit-run # one program
make check                    # static checks; check-citations covers design/CITATIONS.md already
make check-app                # dnv_tgt carries the stripe's 6 RPCs and its bdev module
```

On the test lane, from a stage (the top-level README, section 4); the suite's cases are recorded
in `LANE_CASES[stripe]` of `scripts/vm-run.sh`, and `scripts/stage-files.txt` puts `test/lane/`
into the dnv stage (DESIGN.md sections 13.1 and 14):

```
scripts/vm-run.sh stripe --repeat 1           # the eleven recorded cases, once
scripts/vm-run.sh stripe --only member_removed
```

The suite prints one `DNV-RESULT stripe.<case> PASS|FAIL` line per case, and `scripts/vm-run.sh`
compares them with the recorded cases (`LANE_CASES`). Its members are thin lvols in four stores on
AIO files, each made with the fork's metadata-size option (`md_size`, fork changes 32 to 34 of
[blobstore/README.md](../blobstore/README.md)); the cases read each member's allocated clusters with
the fork's `bdev_lvol_get_allocated_clusters` (fork change 39), and `view_clone` loads stores with
the fork's `bdev_lvol_load_lvstore` (fork change 28). The lab's cases at four slices run over the
stripe (DESIGN.md section 13.4).

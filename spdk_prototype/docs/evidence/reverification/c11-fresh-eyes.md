# Check 11: fresh eyes

An agent with no context got only a fresh clone (and a clean Ubuntu 26.04 container holding a second
clone of the same commit) and the task list of the plan's section 9.1: read README.md, answer ten
questions citing the files used, follow the quick start on a build host, report every stumble. A judge
with full context compared the answers with the sources (code, `main`, the investigation record).

| # | Question | Judge |
|---|---|---|
| 1 | 1. Kernel facilities of a CN today for thin provisioning, redundancy and export, and their | correct |
| 2 | 2. What are a leg, a side, a slice and a cntlr? | correct |
| 3 | 3. Why does the blobstore fork exist? Three defects; where is the full list? | correct |
| 4 | 4. Where may SPDK programs run, and what stops them elsewhere? | correct |
| 5 | 5. How do you build everything and run the unit tests on a new machine? What output is exp | correct |
| 6 | 6. How do you run the blobstore functional suite, and what result is expected? | correct |
| 7 | 7. What does dnv_mirror do when one leg fails a write, and where is that specified? | correct |
| 8 | 8. Which decisions are still open, and where is each explained? | correct |
| 9 | 9. How do you change the fork and keep the difference reviewable? How do you move to a new | correct |
| 10 | 10. Where on main is the seam an SPDK back end would replace, and how do you read that fil | correct |

Quick start in the container (build host steps only; there was no test VM):

- `scripts/install-deps.sh`: PASS (exit 0). Printed the apt-get command with 31 packages. The container is Ubuntu 26.04.1, root, 32 CPUs, AVX2 present.
- `scripts/install-deps.sh --yes`: PASS (exit 0). Ran apt-get update and install as root; ended 'install-deps.sh: done'.
- `scripts/bootstrap.sh`: PASS (exit 0, 53 s wall time, -j16). Cloned SPDK v26.09 with submodules, HEAD 0bbb7fe4dccfb31e8d446da8822360704949d1e9. Configured debug+ASan+UBSan for x86-64-v
- `scripts/bootstrap.sh --release`: PASS (exit 0, 60 s). Cloned and built spdk-26.09-rel/. The debug tree said 'already built with the same flags; nothing to do'.
- `make`: PASS (exit 0, 5.8 s). Built the generated header, forklib, the mirror module, dnv_tgt, the five SPDK programs and all unit tests. The guard was clean for every
- `make unit-run`: PASS (exit 0, 7.7 s). The table is identical to README section 3: blob_ut 805/805 (246888 asserts), lvol_ut 55/55, vbdev_lvol_ut 58/58, concurrency_ut 13/13, dn
- `make check`: PASS (exit 0, 2.0 s): portability self-test passed and 0 findings; citations, header checksum, guard and audit passed.
- `make VARIANT=release`: PASS (exit 0, 6.3 s). Same results as the debug make (guard clean, nm audit fork stack everywhere, check-app ok, 214/3/14 RPCs), into build-rel/. Disk used: spd

Stumbles the judge found real (9 of 15); each was fixed in the documents
(11 fixes in README.md, blobstore/README.md, docs/HISTORY.md):

- Build files and make check's output cite 'plan 5.6', 'plan 5.9', 'plan 7.6', 'plan 6.8' and others, which point to a plan that is not in the repository. blobstore_prototype_plan.md numbers its sections differently.
- README section 3 (and the Makefile comment) say fill_ut prints 'all ok'; mirror/README.md says 'ALL OK'; the real output is 'ALL OK'.
- gcc 15 on Ubuntu 26.04 prints "cc: warning: '-mavx10.1' is aliased to 512 bit ..." on every compile (905 lines in the bootstrap log, 38 in make). No document mentions it.
- bootstrap.sh prints 'warning: refs/tags/v26.09 e1a7838a... is not a commit!' on each clone, and the quick start does not say to expect it.
- make unit-run ends '(logs: unit-logs)', but the logs are in build/unit-logs/ (build-rel/ for release).
- README section 1 says 'The folder refers to nothing outside itself', yet it points to ../LICENSE, GitHub and main, and the carried documents hold 442 '(local only, not in the repo)' marks.
- README section 6's table folds dm-striped into the row that the blobstore fork replaces; the digest says dm-striped's replacement is open (O16) and the concat is designed but not built.
- README section 8 lists O11, O12 and O13 under 'Open decisions' although they are settled or partly settled.
- The blobstore documents use two D-numberings (decisions D1-D7 and defects D1-D10) and patch numbers 1-14 beside series commits 1-30.

A second fresh reader then got the questions whose text had changed: 11 of 11 answers correct (the purpose of the folder and the ten questions).

Two points need a code change and were left, because any change to the Makefile or to the scripts would
mean repeating the whole verification: the build output and some script comments cite the
implementation plan by section number ("plan 7.6"), a document that is not part of the repository; and
the comment above the unit-run expectations in the Makefile does not say that "all ok" is matched
without regard to case. README.md explains both.

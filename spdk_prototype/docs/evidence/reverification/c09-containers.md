# Check 9: clean Ubuntu containers

Each container (`ubuntu:24.04`, `ubuntu:26.04`) got the work branch as a git bundle, cloned it, ran the
documented dependency install (`scripts/install-deps.sh --yes`; nothing had to be added), then
`scripts/bootstrap.sh --jobs 12`, `make`, `make unit-run`, `make check` and `make stage`. Containers never
start an SPDK program. The clone and the SPDK tree lived on a named Docker volume.

## ubuntu:24.04

```
HEAD 6493acd7f0814b3cb890fc0a19b911eb854c3106 tree 7730b4a82690d9bbc8abbb106d00e31ebdfd9bf5
OS Ubuntu 24.04.5 LTS; gcc none-yet
gcc (Ubuntu 13.3.0-6ubuntu2~24.04.1) 13.3.0
GNU Make 4.3
Python 3.12.3
bootstrap: spdk-26.09 built
bootstrap: done
  program          result   tests  passed  failed   asserts  sanitizer  seconds  expected
  blob_ut          PASS       805     805       0    246888          0        4  805 tests
  lvol_ut          PASS        55      55       0      2370          0        0  55 tests
  vbdev_lvol_ut    PASS        58      58       0      4000          0        0  58 tests
  concurrency_ut   PASS        13      13       0      2037          0        0  13 tests
  dnvtest_ut       PASS        12      12       0      3253          0        0  12 tests
  fill_ut          PASS         -       -       -         -          0        2  "all ok"
  format_ut        PASS        22      22       0      2913          0        0  22 tests
  io_ut            PASS        16      16       0       480          0        0  16 tests
  owner_ut         PASS         -       -       -         -          0        0  "all ok"
all 9 unit-test programs passed (logs: unit-logs)
check_portable: self-test passed
check_portable: 365 files; 208 Markdown links, 835 path tokens, 1321 spdk-26.09 citations checked; 0 findings
130 citation rows, 150 inline references, 0 problems
build/gen/spdk_internal/rpc_autogen.h: SHA-256 6c0a90ab37786985e67614b224aadc769e4f913d7579ea3f8b0e2406eb37dc9a, regenerated identically
make check: all checks passed
exit=0
```

## ubuntu:26.04

```
HEAD 6493acd7f0814b3cb890fc0a19b911eb854c3106 tree 7730b4a82690d9bbc8abbb106d00e31ebdfd9bf5
OS Ubuntu 26.04.1 LTS; gcc none-yet
gcc (Ubuntu 15.2.0-16ubuntu1) 15.2.0
GNU Make 4.4.1
Python 3.14.4
bootstrap: spdk-26.09 built
bootstrap: done
  program          result   tests  passed  failed   asserts  sanitizer  seconds  expected
  blob_ut          PASS       805     805       0    246888          0        6  805 tests
  lvol_ut          PASS        55      55       0      2370          0        0  55 tests
  vbdev_lvol_ut    PASS        58      58       0      4000          0        0  58 tests
  concurrency_ut   PASS        13      13       0      2037          0        0  13 tests
  dnvtest_ut       PASS        12      12       0      3253          0        0  12 tests
  fill_ut          PASS         -       -       -         -          0        2  "all ok"
  format_ut        PASS        22      22       0      2913          0        0  22 tests
  io_ut            PASS        16      16       0       480          0        0  16 tests
  owner_ut         PASS         -       -       -         -          0        0  "all ok"
all 9 unit-test programs passed (logs: unit-logs)
check_portable: self-test passed
check_portable: 365 files; 208 Markdown links, 835 path tokens, 1321 spdk-26.09 citations checked; 0 findings
130 citation rows, 150 inline references, 0 problems
build/gen/spdk_internal/rpc_autogen.h: SHA-256 6c0a90ab37786985e67614b224aadc769e4f913d7579ea3f8b0e2406eb37dc9a, regenerated identically
make check: all checks passed
exit=0
```

Notes:
- gcc 15.2 (Ubuntu 26.04) prints a driver note "'-mavx10.1' is aliased to 512 bit since GCC14.3 and
  GCC15.1 ..." on every compile that uses SPDK's own flags (40 times in this log; 0 with gcc 13). The
  flag is SPDK's (`-mno-avx10.1`, set in SPDK's `spdk-26.09/mk/spdk.common.mk`); it is not a diagnostic on our code
  and `-Werror` is not affected. SPDK's own build is left as it is.
- The git of Ubuntu 26.04 prints "warning: refs/tags/v26.09 ... is not a commit!" when the bootstrap clones
  the annotated tag shallowly (1 times; 0 on 24.04). Harmless: the bootstrap checks the commit id.
- No `--cap-add SYS_PTRACE` was needed for the sanitizer-built unit tests.

# dnv_rpc.py

A JSON-RPC client for SPDK applications and the calls of the `dnv_mirror`
module ([`mirror/design/DESIGN.md`](../mirror/design/DESIGN.md) section 13), of the `dnv_concat`
module ([`concat/design/DESIGN.md`](../concat/design/DESIGN.md) section 9), of the `dnv_gate`
module ([`gate/design/DESIGN.md`](../gate/design/DESIGN.md) section 8), of the `dnv_stripe`
module ([`stripe/design/DESIGN.md`](../stripe/design/DESIGN.md) section 10), of the
`dnv_blk4k` module ([`blk4k/design/DESIGN.md`](../blk4k/design/DESIGN.md) section 8), and
`dnv_tgt`'s own `dnv_tgt_get_info` ([`app/dnv_tgt/dnv_tgt_info.c`](../app/dnv_tgt/dnv_tgt_info.c))
and `dnv_tgt_probe_bdev` ([`app/dnv_tgt/dnv_tgt_probe.c`](../app/dnv_tgt/dnv_tgt_probe.c)).
Python 3, standard library only.

Where it is: `python/dnv_rpc.py` in this folder (`dataplane/`); in a dnv test stage it
is `<stage>/dnv/python/dnv_rpc.py` (the stage's own `<stage>/python/` is
SPDK's). The mirror harness imports it from the `python/` folder of its dnv
root in both layouts ([`mirror/test/harness/README.md`](../mirror/test/harness/README.md), "Paths").
It talks to a running SPDK application over its Unix socket, so it is used on
the test VM, where SPDK runs.

## Command line

```
python3 dnv_rpc.py [-s SOCK] [-t TIMEOUT] METHOD [JSON_PARAMS]
```

- `SOCK`: the application's Unix socket, default `/var/tmp/spdk.sock`.
- `TIMEOUT`: seconds to wait for the answer, default 60; `0` waits forever.
- `JSON_PARAMS`: a JSON object (or array); `-` reads it from stdin. Leave it
  out to send no params.
- Works for any SPDK method. Prints the result as JSON. Exit codes: 0 done,
  1 error response (its `code` and `message` go to stderr as JSON), 2 bad
  arguments, 3 timeout or socket error.

```
python3 dnv_rpc.py dnv_mirror_get
python3 dnv_rpc.py dnv_mirror_get '{"name": "m0"}'
python3 dnv_rpc.py dnv_mirror_start '{"name": "m0", "legs": ["n0n1", "n1n1"], "term": 5, "lease_group": "pool1"}'
python3 dnv_rpc.py bdev_get_bdevs
```

Run it with `python3 -B` (or `PYTHONDONTWRITEBYTECODE=1`) if no
`__pycache__` folder may be written next to it.

## Module

```python
import sys
sys.path.insert(0, '<root>/python')    # <root>: this folder (dataplane/), or <stage>/dnv in a stage
from dnv_rpc import Client, RpcError, bitmap_from_regions, regions_from_bitmap

c = Client('/var/tmp/spdk.sock', timeout=60.0)
st = c.dnv_mirror_create('m0', ['n0n1', 'n1n1'], region_size=1 << 20, term=1,
                         lease_group='pool1')              # status object
try:
    c.dnv_mirror_start('m0', ['n0n1'], term=2, lease_group='pool1')
except RpcError as e:
    print(e.code, e.message)   # -11, "nothing written: start refused: healthy legs missing: <uuid>"

# Answer a data bitmap request (DESIGN 9.2), or narrow a resync with token 0.
st = c.dnv_mirror_get('m0')[0]
if st['data_bitmap']['wanted']:
    bm = bitmap_from_regions(st['region_count'], used_regions)
    c.dnv_mirror_set_data_regions('m0', st['data_bitmap']['token'],
                                  st['region_count'], bm)
```

- `Client.call(method, params=None)` sends any request and returns its
  result. It raises `RpcError` (`.code`, `.message`, `.data`) on an error
  response, `TimeoutError` when no answer comes in time, and `OSError` (for
  example `ConnectionError`) when the socket fails. One connection is reused
  and is reopened after a timeout or socket error. A `Client` is not
  thread-safe.
- There is one method per `dnv_mirror_*`, `dnv_concat_*`, `dnv_gate_*`, `dnv_stripe_*` and
  `dnv_blk4k_*` call,
  with the call's parameter names as arguments. Optional parameters are keyword
  arguments; when one is `None` it is left out of the request.
- Error codes: a parameter that does not decode gives -32602 (invalid
  params). An error from the mirror gives its negative errno (for example
  -19 no such mirror, -11 refused start, -16 busy) and the module's message.
- `dnv_mirror_get()` returns a list of status objects (one when `name` is
  given). `dnv_mirror_create` and `dnv_mirror_start` return the mirror's
  status object. A forced start's status also has a `warning` member.
  `dnv_mirror_read_superblock(bdev)` returns `{"bdev", "slots"}` with both
  superblock slots of any bdev, decoded or with the reason they do not decode,
  each read on its own: a slot whose read failed has `"unread": true` (every
  other `"unread": false`), and the call fails with -5 only when both reads
  fail (DESIGN 13). The other calls return `True`.
- `dnv_mirror_start` takes three more optional arguments (DESIGN 7.2, 13):
  `uuid`, the array the start expects (the first given leg of another array
  is refused with -22, whatever the other legs carry); `min_term`, the floor
  of an ordinary start (refused with -34 when the newest superblock among
  the legs is of an older term; a forced start ignores it); and `dry_run`,
  which opens nothing for write, writes nothing and returns what the same
  call would decide: `{"dry_run", "name", "force", "term", "would_start",
  "refusal", "array_uuid", "newest", "clean", "legs", "left_out"}`, its
  `refusal` `null` or `{"errno", "verdict", "bdev", "message"}`. Every
  refusal of a start after its parameters were accepted (the start rule, a
  leg that cannot be opened, the layout, a lost lease or a freeze before the
  first write) begins with `nothing written: `; the RPC's own refusals of
  its parameters (-32602) do not.
- A forced start (`force=True`) needs a fresh term from etcd, larger than
  every term on the legs it is given; an equal term is refused with -116
  (`-ESTALE`). The same code refuses a re-add whose leg holds a superblock
  that is not older than the mirror's.
- Status members (DESIGN 13): `lease.legs` is a list of
  `{"slot", "ms_since_contact"}` for each healthy leg (`ms_since_contact` is
  `null` when the leg has no open descriptor), and each `legs[]` entry has
  its `ms_since_contact` too. `sb_stuck` is true when the superblock writer is stuck, or
  has made no progress for longer than the deadline (a write still in
  flight, or writes held for a generation that is not durable). The lease is
  lost once that lasts a whole lease, and `sb_stuck` stays true after the
  freeze. `fill_stop` is `null`, or the last fill of the instance that stopped
  because no healthy leg could be read in a region: `{"target", "source_slot",
  "region", "time", "count"}`.
- `dnv_concat_get()` returns a list of status objects (one when `name` is
  given); `dnv_concat_create` and `dnv_concat_append` return the concat's
  status object, `dnv_concat_delete` returns `True` once the concat is gone.
  A concat's errors are negative errnos too (for example -19 no such bdev,
  -16 a delete while a store is on the concat, -22 a member of the wrong
  size, -95 a member without native Unmap or Write Zeroes, -7 too many
  members).
- `dnv_gate_get()` returns a list of status objects (one when `name` is
  given; `in_flight` is summed over the gate's channels before the answer).
  `dnv_gate_create` returns the gate's name, `dnv_gate_suspend`
  `{"queued", "drain_ms"}` once the base is closed, `dnv_gate_resume`
  `{"replayed"}`, `dnv_gate_set_lease` `{"lost"}`; the other calls return
  `True` (`dnv_gate_delete` once the gate is gone). A gate's errors are
  negative errnos too (for example -19 no such gate or bdev, -16 a
  transition runs or a delete while the gate is a namespace, -22 a refused
  parameter, base or state, -110 a deadline that passed first, -125 a
  suspend cancelled by a release, -108 the application is shutting down).
- `dnv_stripe_get()` and `dnv_stripe_view_get()` return a list of status objects (one when
  `name` is given), each of its own kind; `dnv_stripe_create` and `dnv_stripe_view_create` return
  the new object's status object, `dnv_stripe_delete` and `dnv_stripe_view_delete` return `True`
  once it is gone. A stripe's `unit` defaults to 1048576 bytes; a view needs its `uuid`. Their
  errors are negative errnos too (for example -19 no such bdev, stripe or view, -16 a delete while
  a gate or a clone holds the object, -1 a member or source claimed or open for writing elsewhere,
  -22 a refused geometry, size or member, -95 a member without native Unmap or Write Zeroes, -7
  more than 32 members, -17 a name or UUID in use).
- `dnv_blk4k_get()` returns a list of status objects (one when `name` is given); each names its
  `base`, `base_block_size`, `base_num_blocks`, `factor`, `block_size`, `num_blocks` and
  `unused_bytes`. `dnv_blk4k_create` (parameters `name`, `base`, optional `uuid`) returns the
  adapter's status object, `dnv_blk4k_delete` returns `True` once the adapter is gone. Its errors
  are negative errnos too (for example -19 no such bdev or adapter, -16 a delete while a store is
  on the adapter, -1 a base claimed or open for writing elsewhere, -22 a base whose blocks are
  not 512 bytes, with metadata, too small, or with limits that cannot be divided by 8, -95 a base
  without native read or write, -17 a name in use).
- `dnv_tgt_get_info()` returns the process's identity, `{version, api_version, spdk_version,
  instance, pid, start_time, build}`: `api_version` is the version of `dnv_tgt`'s RPCs an agent
  checks, `instance` a random UUID made once when the process starts (another instance is another
  process), `start_time` in seconds since the Unix epoch, `build` `"product"` or `"test"`.
- `dnv_tgt_probe_bdev(name, offset_blocks=None, timeout_ms=None)` reads one block of a bdev,
  opened read-only without a claim, and returns `{"ok": true, "write_cache": <bool>}`, the bdev's
  volatile write cache as SPDK reports it. `offset_blocks` defaults to 0, `timeout_ms` to 2000
  (1 to 60000). Its errors are negative errnos (-19 no such bdev, -22 a timeout outside its range
  or a block beyond the end, -5 a failed read, -110 a read that did not end within `timeout_ms`,
  or an earlier probe read of the bdev at least that old that has not ended, -16 an earlier probe
  read of the bdev in flight, -108 the application is shutting down, -12 no memory for the read,
  and any other negative errno that the open of the bdev or the submit of the read answered, its
  message "cannot open NAME: ..." or "cannot read NAME: ..."), and -32602 for params that do not
  decode. A timeout never aborts the read: one bdev has at most one probe read in flight.
- `bitmap_from_regions(region_count, regions)` and
  `regions_from_bitmap(bitmap, region_count)` convert between region lists
  and the bitmap format: bit i is byte i//8, bit i%8, LSB first,
  ceil(region_count / 8) bytes. A `range` is filled quickly.

## Limits of SPDK's JSON-RPC server

- A request may be at most 256 KiB (`SPDK_JSONRPC_RECV_BUF_SIZE`). A larger
  request makes the server drop the connection without an answer.
  `dnv_mirror_set_data_regions` therefore sends a bitmap over 144 KiB in
  pieces, using the module's optional `offset` (byte offset of the piece)
  and `more` (true while pieces follow) parameters. The module puts the
  pieces together and hands the mirror one whole bitmap. The answer to the
  last piece is the mirror's answer. A new piece at offset 0 starts the
  upload again.
- A request may hold at most 8192 JSON values, so `dnv_mirror_scrub` takes
  at most 8000 `regions` per call.

# dnv_lane.py

The runner of the lane tests of dnv's bdev modules besides the mirror (a
module's `test/lane/test_<m>.py`), of the lab and of the performance kit
(`perf/run_perf.py`). Like the mirror harness it runs only on a test VM, from
a dnv stage (`<stage>/dnv/python/dnv_lane.py`), started by
[`scripts/vm-run.sh`](../scripts/vm-run.sh) (suites `concat`, `gate`,
`stripe`, `blk4k`, `lab`, `lab-<flow>`, `campaign`, `perf`); its module
docstring is the reference.

- It reuses the mirror harness's `common.py` and `spdk_proc.py` unchanged
  (the marker guard and `sudo`, the stage layout, the `dnv_tgt` processes,
  the results files), from `mirror/test/harness/` of the same dnv root.
- A suite is one Python file: `S = dnv_lane.Suite('<suite>', __doc__)`, one
  `@S.case('<name>')` function per case (each gets a context whose
  `start(name)` starts a `dnv_tgt` with the lane layout's cores and memory
  and returns its RPC client), and `sys.exit(S.main())`.
- Every suite takes `--only NAME[,NAME...]`, `--repeat K`, `--run-dir DIR`,
  `--binary FILE` (a mutant), `--log-flag FLAG`, `--stop-on-fail` and
  `--list`. After the case every process is stopped; an unexpected exit (also
  one before a restart), a sanitizer report or a failed `assert()` fails the
  case, and so does a planned kill -9 or SIGSTOP of a process that is not
  running (`spdk_proc.py`).
- At its end it prints `DNV-RESULT <suite>.<case> PASS|FAIL reps=<K>
  failed=<n>` once per selected case (PASS only if all K repetitions passed)
  and writes `<run_dir>/summary.txt`; `scripts/vm-run.sh` passes a suite
  only when exactly the suite's cases listed in its `LANE_CASES` (narrowed
  by `--only`) report PASS. A suite with no cases listed there fails.

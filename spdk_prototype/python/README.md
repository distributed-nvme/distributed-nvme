# dnv_rpc.py

A JSON-RPC client for SPDK applications and the `dnv_mirror` module's calls
([`mirror/design/DESIGN.md`](../mirror/design/DESIGN.md) section 13). Python 3, standard library only.

Where it is: `python/dnv_rpc.py` in this repository; in a dnv test stage it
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
sys.path.insert(0, '<root>/python')    # <root>: this repository folder, or <stage>/dnv in a stage
from dnv_rpc import Client, RpcError, bitmap_from_regions, regions_from_bitmap

c = Client('/var/tmp/spdk.sock', timeout=60.0)
st = c.dnv_mirror_create('m0', ['n0n1', 'n1n1'], region_size=1 << 20, term=1,
                         lease_group='pool1')              # status object
try:
    c.dnv_mirror_start('m0', ['n0n1'], term=2, lease_group='pool1')
except RpcError as e:
    print(e.code, e.message)   # -11, "start refused: healthy legs missing: <uuid>"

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
- There is one method per `dnv_mirror_*` call, with the call's parameter
  names as arguments. Optional parameters are keyword arguments; when one is
  `None` it is left out of the request.
- Error codes: a parameter that does not decode gives -32602 (invalid
  params). An error from the mirror gives its negative errno (for example
  -19 no such mirror, -11 refused start, -16 busy) and the module's message.
- `dnv_mirror_get()` returns a list of status objects (one when `name` is
  given). `dnv_mirror_create` and `dnv_mirror_start` return the mirror's
  status object. A forced start's status also has a `warning` member. The
  other calls return `True`.
- A forced start (`force=True`) needs a fresh term from etcd, larger than
  every term on the legs it is given; an equal term is refused with -116
  (`-ESTALE`). The same code refuses a re-add whose leg holds a superblock
  that is not older than the mirror's.
- Status members (DESIGN 13): `lease.legs` is a list of
  `{"slot", "ms_since_contact"}` for each healthy leg (`ms_since_contact` is
  `null` when the leg has no open descriptor); `legs[].ms_since_contact`
  stays as well. `sb_stuck` is true when the superblock writer is stuck, or
  has made no progress for longer than the deadline (a write still in
  flight, or writes held for a generation that is not durable). The lease is
  lost once that lasts a whole lease, and `sb_stuck` stays true after the
  freeze.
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

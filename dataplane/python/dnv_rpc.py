#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""JSON-RPC client for SPDK applications, the dnv_mirror, dnv_concat,
dnv_gate, dnv_stripe and dnv_blk4k modules, and dnv_tgt's own RPCs
(dnv_tgt_get_info, dnv_tgt_probe_bdev).

Standard library only. As a module::

    from dnv_rpc import Client, RpcError, bitmap_from_regions

    c = Client('/var/tmp/spdk.sock')
    st = c.dnv_mirror_create('m0', ['nvme0n1', 'nvme1n1'], region_size=1 << 20,
                             term=1, lease_group='pool1')
    c.dnv_mirror_set_data_regions('m0', 0, st['region_count'],
                                  bitmap_from_regions(st['region_count'], range(16)))

As a command (works for any SPDK method)::

    python3 dnv_rpc.py [-s SOCK] [-t TIMEOUT] METHOD [JSON_PARAMS]

Errors from the server raise RpcError: .code is the JSON-RPC error code (a
negative errno for an error from the mirror, the concat, the gate, the
stripe or the block-size adapter, -32602 for invalid parameters), .message
its text. A call that gets
no answer within the timeout raises TimeoutError. A Client is not
thread-safe; use one per thread.
"""

import argparse
import base64
import json
import operator
import socket
import sys
import time

__all__ = [
    'DEFAULT_SOCK',
    'RpcError',
    'Client',
    'bitmap_from_regions',
    'regions_from_bitmap',
    'main',
]

DEFAULT_SOCK = '/var/tmp/spdk.sock'

# SPDK's JSON-RPC server reads a request into a fixed buffer
# (SPDK_JSONRPC_RECV_BUF_SIZE = 256 KiB, spdk-26.09/lib/jsonrpc/jsonrpc_internal.h)
# and closes the connection when a request does not fit, and it refuses a
# request with more than SPDK_JSONRPC_MAX_VALUES = 8192 JSON values.
SPDK_RECV_BUF_SIZE = 256 * 1024
SPDK_MAX_VALUES = 8192

# Raw bitmap bytes per dnv_mirror_set_data_regions piece: 144 KiB raw is
# 192 KiB of base64, well inside the 256 KiB request buffer (a multiple of 3,
# so no piece but the last carries base64 padding).
BITMAP_PIECE_BYTES = 144 * 1024

# Most regions one dnv_mirror_scrub call can carry (8192 JSON values per
# request, less the request's own fields).
MAX_SCRUB_REGIONS = 8000


class RpcError(Exception):
    """An error response from the server.

    code: the JSON-RPC error code (negative errno from the mirror, or one of
    the JSON-RPC codes such as -32602 invalid params, -32601 no such method).
    message: the error text. data: the optional error data member.
    """

    def __init__(self, code, message, data=None, method=None):
        self.code = code
        self.message = message
        self.data = data
        self.method = method
        text = '%s (code %s)' % (message, code)
        if method:
            text = '%s: %s' % (method, text)
        super().__init__(text)


def _params(**kwargs):
    """The keyword arguments that are not None, as a params object."""
    return {k: v for k, v in kwargs.items() if v is not None}


class Client:
    """A JSON-RPC 2.0 client over the SPDK application's Unix socket.

    One connection is opened on the first call and reused; it is closed
    after a timeout or a connection error (the next call reconnects).
    timeout is in seconds per call; None or <= 0 waits forever.
    """

    def __init__(self, sock=DEFAULT_SOCK, timeout=60.0):
        self.sock = sock
        self.timeout = timeout if timeout is not None and timeout > 0 else None
        self._id = 0
        self._conn = None
        self._buf = b''
        self._decoder = json.JSONDecoder()

    # -- connection ---------------------------------------------------

    def close(self):
        """Close the connection (the next call opens a new one)."""
        if self._conn is not None:
            try:
                self._conn.close()
            finally:
                self._conn = None
                self._buf = b''

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()
        return False

    def __del__(self):
        try:
            self.close()
        except Exception:
            pass

    @staticmethod
    def _remaining(deadline):
        if deadline is None:
            return None
        left = deadline - time.monotonic()
        if left <= 0:
            raise TimeoutError('timed out')
        return left

    def _connect(self, deadline):
        if self._conn is None:
            s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            try:
                s.settimeout(self._remaining(deadline))
                s.connect(self.sock)
            except BaseException:
                s.close()
                raise
            self._conn = s
            self._buf = b''
        return self._conn

    def _try_parse(self):
        """One complete JSON value from the front of the buffer, or None."""
        stripped = self._buf.lstrip()
        if not stripped:
            self._buf = b''
            return None
        try:
            text = stripped.decode('utf-8')
        except UnicodeDecodeError:
            return None     # a multi-byte character cut in two: read more
        try:
            obj, end = self._decoder.raw_decode(text)
        except ValueError:
            return None     # not complete yet: read more
        self._buf = text[end:].encode('utf-8')
        return obj

    def _read_response(self, deadline):
        while True:
            obj = self._try_parse()
            if obj is not None:
                return obj
            self._conn.settimeout(self._remaining(deadline))
            chunk = self._conn.recv(65536)
            if not chunk:
                raise ConnectionError('connection closed by %s before a complete response'
                                      % self.sock)
            self._buf += chunk

    # -- calls --------------------------------------------------------

    def call(self, method, params=None):
        """Send one request and return its result.

        params: a dict (or list), or None to send no params. Raises RpcError
        on an error response, TimeoutError on timeout, OSError (for example
        ConnectionError) when the socket fails.
        """
        self._id += 1
        req_id = self._id
        req = {'jsonrpc': '2.0', 'method': method, 'id': req_id}
        if params is not None:
            req['params'] = params
        data = json.dumps(req).encode('utf-8')
        deadline = None if self.timeout is None else time.monotonic() + self.timeout
        try:
            conn = self._connect(deadline)
            conn.settimeout(self._remaining(deadline))
            conn.sendall(data)
            while True:
                resp = self._read_response(deadline)
                if isinstance(resp, dict) and resp.get('id') == req_id:
                    break
                # Not ours (cannot happen on a connection used in order): skip.
        except (socket.timeout, TimeoutError):
            self.close()
            raise TimeoutError('%s: no response from %s within %s s'
                               % (method, self.sock, self.timeout)) from None
        except ConnectionError as e:
            self.close()
            if len(data) > SPDK_RECV_BUF_SIZE:
                raise ConnectionError(
                    '%s: request of %d bytes exceeds the SPDK JSON-RPC receive buffer '
                    '(%d bytes); the server dropped the connection'
                    % (method, len(data), SPDK_RECV_BUF_SIZE)) from e
            raise
        except BaseException:
            self.close()
            raise

        err = resp.get('error')
        if err is not None:
            if isinstance(err, dict):
                raise RpcError(err.get('code'), err.get('message', ''), err.get('data'), method)
            raise RpcError(None, str(err), None, method)
        return resp.get('result')

    # -- dnv_mirror RPCs (DESIGN 13); sizes in bytes --------------------

    def dnv_mirror_create(self, name, legs, region_size, term, lease_group, uuid=None,
                          size=None, wipe=None, lease_ms=None, deadline_ms=None,
                          rate_mib_s=None):
        """Create a mirror on 1 to 3 empty legs; returns its status object."""
        return self.call('dnv_mirror_create', _params(
            name=name, legs=list(legs), region_size=region_size, term=term,
            lease_group=lease_group, uuid=uuid, size=size, wipe=wipe, lease_ms=lease_ms,
            deadline_ms=deadline_ms, rate_mib_s=rate_mib_s))

    def dnv_mirror_start(self, name, legs, term, lease_group, force=None, lease_ms=None,
                         deadline_ms=None, rate_mib_s=None, uuid=None, min_term=None,
                         dry_run=None):
        """Start a mirror from its fenced legs (1 to 4); returns its status
        object. A refused start raises RpcError naming the missing legs; a
        forced start's status carries a "warning". A forced start needs a
        fresh term, larger than every term on its legs (else -ESTALE). uuid
        is the array the start expects (a leg of another array is refused,
        -EINVAL); min_term the floor of an ordinary start (a newest superblock
        of an older term is refused, -ERANGE). Every refusal after the
        parameters were accepted (the start rule, a leg that cannot be opened,
        the layout, a lost lease or a freeze before the first write) begins
        with "nothing written: "; the RPC's own refusals of its parameters
        (-32602) do not. With dry_run=True nothing is opened for write: the
        result is what the same call would decide, {"dry_run", "name",
        "force", "term", "would_start", "refusal", "array_uuid", "newest",
        "clean", "legs", "left_out"}."""
        return self.call('dnv_mirror_start', _params(
            name=name, legs=list(legs), term=term, lease_group=lease_group, force=force,
            lease_ms=lease_ms, deadline_ms=deadline_ms, rate_mib_s=rate_mib_s, uuid=uuid,
            min_term=min_term, dry_run=dry_run))

    def dnv_mirror_stop(self, name):
        """Orderly stop (saves the maps); returns True."""
        return self.call('dnv_mirror_stop', _params(name=name))

    def dnv_mirror_freeze(self, name=None, lease_group=None, term=None):
        """Freeze one mirror by name, or every mirror of (lease_group, term)."""
        return self.call('dnv_mirror_freeze', _params(name=name, lease_group=lease_group,
                                                      term=term))

    def dnv_mirror_delete(self, name):
        """Close the legs and unregister without writing; returns True."""
        return self.call('dnv_mirror_delete', _params(name=name))

    def dnv_mirror_get(self, name=None):
        """A list of status objects: every mirror, or just the named one."""
        return self.call('dnv_mirror_get', _params(name=name) or None)

    def dnv_mirror_add_leg(self, name, bdev, wipe=None):
        """Add an empty leg (full copy over the data bitmap); returns True."""
        return self.call('dnv_mirror_add_leg', _params(name=name, bdev=bdev, wipe=wipe))

    def dnv_mirror_readd_leg(self, name, bdev):
        """Bring back an out leg (catch-up or compare); returns True."""
        return self.call('dnv_mirror_readd_leg', _params(name=name, bdev=bdev))

    def dnv_mirror_replace_leg(self, name, old, new, deadline_s, wipe=None):
        """Replace leg old (UUID or bdev name) by bdev new; returns True. deadline_s: the seconds
        the copy may take before new is dropped, 0 for no deadline. wipe: overwrite a superblock
        found on new, as dnv_mirror_add_leg's wipe."""
        return self.call('dnv_mirror_replace_leg', _params(name=name, old=old, new=new,
                                                           deadline_s=deadline_s, wipe=wipe))

    def dnv_mirror_remove_leg(self, name, leg):
        """Remove a healthy or out leg (UUID or bdev name); returns True."""
        return self.call('dnv_mirror_remove_leg', _params(name=name, leg=leg))

    def dnv_mirror_fail_leg(self, name, leg):
        """Fail a leg (UUID or bdev name); returns True."""
        return self.call('dnv_mirror_fail_leg', _params(name=name, leg=leg))

    def dnv_mirror_set_data_regions(self, name, token, region_count, bitmap,
                                    piece_bytes=BITMAP_PIECE_BYTES):
        """Give the data bitmap (bytes, bit i = byte i//8 bit i%8, LSB first).

        token 0 narrows a resync; otherwise it must be the token of the
        mirror's request (status data_bitmap.token). A bitmap longer than
        piece_bytes is sent in pieces ("offset"/"more"), because SPDK cannot
        receive a request over 256 KiB; the mirror sees one whole bitmap.
        Returns True.
        """
        bitmap = bytes(bitmap)
        if piece_bytes <= 0:
            raise ValueError('piece_bytes must be positive')
        if len(bitmap) <= piece_bytes:
            return self.call('dnv_mirror_set_data_regions', _params(
                name=name, token=token, region_count=region_count,
                bitmap=base64.b64encode(bitmap).decode('ascii')))
        result = None
        for offset in range(0, len(bitmap), piece_bytes):
            piece = bitmap[offset:offset + piece_bytes]
            more = offset + len(piece) < len(bitmap)
            result = self.call('dnv_mirror_set_data_regions', _params(
                name=name, token=token, region_count=region_count,
                bitmap=base64.b64encode(piece).decode('ascii'), offset=offset,
                more=True if more else None))
        return result

    def dnv_mirror_scrub(self, name, action, rate_mib_s=None, regions=None):
        """Scrub: action 'start', 'stop' or 'repair' (repair needs regions)."""
        if regions is not None:
            regions = [operator.index(r) for r in regions]
            if len(regions) > MAX_SCRUB_REGIONS:
                raise ValueError('at most %d regions per call (SPDK accepts %d JSON values '
                                 'per request)' % (MAX_SCRUB_REGIONS, SPDK_MAX_VALUES))
        return self.call('dnv_mirror_scrub', _params(name=name, action=action,
                                                     rate_mib_s=rate_mib_s, regions=regions))

    def dnv_mirror_set_options(self, name, rate_mib_s=None, deadline_ms=None):
        """Change the rate cap (MiB/s, 0 = none) and/or the leg deadline."""
        return self.call('dnv_mirror_set_options', _params(name=name, rate_mib_s=rate_mib_s,
                                                           deadline_ms=deadline_ms))

    def dnv_mirror_read_superblock(self, bdev):
        """Both superblock slots of any bdev (a mirror's leg or not), read without a claim,
        a read per slot: {"bdev": bdev, "slots": [slot A, slot B]}, each slot {"slot",
        "valid": true, the decoded fields, "unread": false} or {"slot", "valid": false,
        "reason", "unsupported", "unread"}; "unread" is true (reason "read error") for a
        slot whose read failed. An unknown bdev raises RpcError -ENODEV, a bdev whose two
        reads both fail -EIO."""
        return self.call('dnv_mirror_read_superblock', _params(bdev=bdev))

    # -- dnv_concat RPCs (concat/design/DESIGN.md 9); sizes in bytes ----

    def dnv_concat_create(self, name, members, alignment, uuid=None):
        """Create a concat of the member bdevs, in that order; every member's
        size must be a multiple of alignment. Returns its status object."""
        return self.call('dnv_concat_create', _params(
            name=name, members=list(members), alignment=alignment, uuid=uuid))

    def dnv_concat_append(self, name, member):
        """Append a member while the concat is open; returns the status object
        with the new size. The store on it is then grown with
        bdev_lvol_grow_lvstore."""
        return self.call('dnv_concat_append', _params(name=name, member=member))

    def dnv_concat_delete(self, name):
        """Delete the concat; returns True once it is gone. Refused with -16
        (-EBUSY) while it is claimed, for example by an lvol store: unload the
        store first."""
        return self.call('dnv_concat_delete', _params(name=name))

    def dnv_concat_get(self, name=None):
        """A list of status objects: every concat, or just the named one."""
        return self.call('dnv_concat_get', _params(name=name) or None)

    # -- dnv_gate RPCs (gate/design/DESIGN.md 8); sizes in blocks --------
    # NVMe statuses are (nvme_sct, nvme_sc); ANA Inaccessible is (3, 2).

    def dnv_gate_create(self, name, num_blocks, block_size=None, uuid=None, base=None,
                        hold_on_error=None, hold_deadline_ms=None, hold_sc=None,
                        queue_limit=None, lease_group=None, lease_term=None,
                        hold_on_no_space=None):
        """Create a gate (registered at once, with or without a base); returns
        its name. lease_group and lease_term go together (or neither)."""
        return self.call('dnv_gate_create', _params(
            name=name, num_blocks=num_blocks, block_size=block_size, uuid=uuid, base=base,
            hold_on_error=hold_on_error, hold_deadline_ms=hold_deadline_ms, hold_sc=hold_sc,
            queue_limit=queue_limit, lease_group=lease_group, lease_term=lease_term,
            hold_on_no_space=hold_on_no_space))

    def dnv_gate_delete(self, name):
        """Delete the gate (its held IO fail with 3/0x02 first); returns True
        once it is gone. Refused with -16 (-EBUSY) while it is a namespace."""
        return self.call('dnv_gate_delete', _params(name=name))

    def dnv_gate_attach(self, name, base, read_only=None):
        """Open, check and claim a base for a gate that has none; returns True.
        A read-only base needs mode fail_writes or fail_all first."""
        return self.call('dnv_gate_attach', _params(name=name, base=base, read_only=read_only))

    def dnv_gate_suspend(self, name, deadline_ms, action, nvme_sct=None, nvme_sc=None):
        """Hold new IO, drain the IO in flight, close the base. action is
        'resume' or 'fail' (with nvme_sct and nvme_sc), taken at the deadline
        (1 to 20000 ms). Returns {"queued", "drain_ms"} once the base is closed;
        -110 (-ETIMEDOUT) if the deadline came first."""
        return self.call('dnv_gate_suspend', _params(
            name=name, deadline_ms=deadline_ms, action=action, nvme_sct=nvme_sct,
            nvme_sc=nvme_sc))

    def dnv_gate_resume(self, name, base=None, read_only=None):
        """Resume on the old base or on another one (checked like an attach)
        and replay the held IO in arrival order; returns {"replayed"}. After a
        hold's deadline it ends the mode fail_all that the deadline set."""
        return self.call('dnv_gate_resume', _params(name=name, base=base, read_only=read_only))

    def dnv_gate_set_mode(self, name, mode, nvme_sct=None, nvme_sc=None):
        """mode 'pass', 'fail_all' (needs a status) or 'fail_writes' (0/0x06
        unless given); returns True once every channel has it."""
        return self.call('dnv_gate_set_mode', _params(name=name, mode=mode, nvme_sct=nvme_sct,
                                                      nvme_sc=nvme_sc))

    def dnv_gate_set_lease(self, name, lease_group=None, lease_term=None, clear=None):
        """Follow the mirror's lease flag of (lease_group, lease_term), or
        clear=True for none; returns {"lost"}."""
        return self.call('dnv_gate_set_lease', _params(name=name, lease_group=lease_group,
                                                       lease_term=lease_term, clear=clear))

    def dnv_gate_set_options(self, name, hold_on_error=None, hold_deadline_ms=None,
                             hold_sc=None, queue_limit=None, hold_on_no_space=None):
        """Options for later holds; returns True."""
        return self.call('dnv_gate_set_options', _params(
            name=name, hold_on_error=hold_on_error, hold_deadline_ms=hold_deadline_ms,
            hold_sc=hold_sc, queue_limit=queue_limit, hold_on_no_space=hold_on_no_space))

    def dnv_gate_get(self, name=None):
        """A list of status objects: every gate, or just the named one."""
        return self.call('dnv_gate_get', _params(name=name) or None)

    # -- dnv_stripe RPCs (stripe/design/DESIGN.md 10); sizes in bytes ----

    def dnv_stripe_create(self, name, members, unit=None, uuid=None):
        """Create a stripe over 2 to 32 member bdevs, in that order (slice
        order), all of one size, a whole number of units; unit is a power of
        two from 4096 to 1048576 bytes (default 1048576) with unit x members
        <= 4 MiB. Returns its status object."""
        return self.call('dnv_stripe_create', _params(
            name=name, members=list(members), unit=unit, uuid=uuid))

    def dnv_stripe_delete(self, name):
        """Delete the stripe; returns True once it is gone. Refused with -16
        (-EBUSY) while it is claimed, for example by a gate: release the gate
        first."""
        return self.call('dnv_stripe_delete', _params(name=name))

    def dnv_stripe_get(self, name=None):
        """A list of status objects: every stripe, or just the named one."""
        return self.call('dnv_stripe_get', _params(name=name) or None)

    def dnv_stripe_view_create(self, name, source, count, index, uuid, unit=None):
        """Create a read-only member view: member index of a stripe (count,
        unit) laid over source. The UUID is required (a clone keeps it as
        its external snapshot's ID). Returns the view's status object."""
        return self.call('dnv_stripe_view_create', _params(
            name=name, source=source, count=count, index=index, unit=unit, uuid=uuid))

    def dnv_stripe_view_delete(self, name):
        """Delete the view; returns True once it is gone. Refused with -16
        (-EBUSY) while a clone uses it."""
        return self.call('dnv_stripe_view_delete', _params(name=name))

    def dnv_stripe_view_get(self, name=None):
        """A list of view status objects: every view, or just the named one."""
        return self.call('dnv_stripe_view_get', _params(name=name) or None)

    # -- dnv_blk4k RPCs (blk4k/design/DESIGN.md 8); sizes in blocks ------

    def dnv_blk4k_create(self, name, base, uuid=None):
        """Create the block-size adapter: 4096-byte blocks over the base bdev,
        which must have 512-byte blocks and no metadata (num_blocks = the
        base's bytes / 4096, rounded down). Returns its status object."""
        return self.call('dnv_blk4k_create', _params(name=name, base=base, uuid=uuid))

    def dnv_blk4k_delete(self, name):
        """Delete the adapter; returns True once it is gone. Refused with -16
        (-EBUSY) while it is claimed, for example by an lvol store: unload
        the store first."""
        return self.call('dnv_blk4k_delete', _params(name=name))

    def dnv_blk4k_get(self, name=None):
        """A list of status objects: every adapter, or just the named one."""
        return self.call('dnv_blk4k_get', _params(name=name) or None)

    # -- dnv_tgt's own RPCs (app/dnv_tgt/dnv_tgt_info.c, dnv_tgt_probe.c) --

    def dnv_tgt_get_info(self):
        """The process's identity: {version, api_version, spdk_version, instance, pid,
        start_time, build}. api_version is the version of dnv_tgt's RPCs an agent checks (2);
        instance is a random UUID made once when the process starts, so another instance
        means another process; start_time is in seconds since the Unix epoch; build is
        "product" or "test". Sends no params (the RPC refuses any with -32602)."""
        return self.call('dnv_tgt_get_info')

    def dnv_tgt_probe_bdev(self, name, offset_blocks=None, timeout_ms=None):
        """Read one block of a bdev (by name or alias), opened read-only without a claim:
        {"ok": True, "write_cache": the bdev's volatile write cache}. offset_blocks is the
        block (0 when None); timeout_ms bounds the read (1 to 60000; 2000 when None). Errors
        are negative errnos: -19 no such bdev, -22 a timeout outside its range or a block
        beyond the end, -5 the read failed, -110 the read did not end within timeout_ms (or
        an earlier probe read of the bdev, at least that old, has not ended), -16 an
        earlier probe read of the bdev is in flight, -108 the application is shutting down,
        -12 no memory for the read, and any other negative errno that the open of the bdev or
        the submit of the read answered ("cannot open NAME: ..." or "cannot read NAME: ...");
        -32602 for params that do not decode."""
        return self.call('dnv_tgt_probe_bdev', _params(name=name, offset_blocks=offset_blocks,
                                                      timeout_ms=timeout_ms))


# -- data bitmap helpers --------------------------------------------------

def _set_bit_range(bm, start, stop):
    """Set bits [start, stop) of bytearray bm."""
    while start < stop and start & 7:
        bm[start >> 3] |= 1 << (start & 7)
        start += 1
    full_end = stop & ~7
    if start < full_end:
        bm[start >> 3:full_end >> 3] = b'\xff' * ((full_end - start) >> 3)
        start = full_end
    while start < stop:
        bm[start >> 3] |= 1 << (start & 7)
        start += 1


def bitmap_from_regions(region_count, regions):
    """A data bitmap of region_count bits with the given regions set.

    regions: any iterable of region numbers (a range is filled fast). Bit i is
    byte i//8, bit i%8 (LSB first); the result has ceil(region_count / 8)
    bytes. Raises ValueError for a region outside [0, region_count).
    """
    region_count = operator.index(region_count)
    if region_count < 0:
        raise ValueError('region_count must not be negative')
    bm = bytearray((region_count + 7) // 8)
    if isinstance(regions, range) and regions.step == 1:
        if len(regions) > 0:
            if regions.start < 0 or regions.stop > region_count:
                raise ValueError('regions %r outside [0, %d)' % (regions, region_count))
            _set_bit_range(bm, regions.start, regions.stop)
        return bytes(bm)
    for r in regions:
        r = operator.index(r)
        if not 0 <= r < region_count:
            raise ValueError('region %d outside [0, %d)' % (r, region_count))
        bm[r >> 3] |= 1 << (r & 7)
    return bytes(bm)


def regions_from_bitmap(bitmap, region_count):
    """The sorted list of regions set in a data bitmap (bits >= region_count
    are ignored). Raises ValueError if the bitmap is too short."""
    bitmap = bytes(bitmap)
    region_count = operator.index(region_count)
    need = (region_count + 7) // 8
    if region_count < 0 or len(bitmap) < need:
        raise ValueError('bitmap has %d bytes; %d regions need %d'
                         % (len(bitmap), region_count, need))
    out = []
    for i in range(need):
        byte = bitmap[i]
        if byte:
            base = i << 3
            for j in range(8):
                if (byte >> j) & 1 and base + j < region_count:
                    out.append(base + j)
    return out


# -- command line ---------------------------------------------------------

def main(argv=None):
    ap = argparse.ArgumentParser(
        description='Call a JSON-RPC method of an SPDK application (any method, '
                    'including the dnv_mirror_*, dnv_concat_*, dnv_gate_*, dnv_stripe_* and dnv_blk4k_* '
                    'calls) '
                    'and print its result as JSON.')
    ap.add_argument('-s', '--sock', default=DEFAULT_SOCK,
                    help='Unix socket of the SPDK application (default %(default)s)')
    ap.add_argument('-t', '--timeout', type=float, default=60.0,
                    help='seconds to wait for the answer; 0 waits forever '
                         '(default %(default)s)')
    ap.add_argument('method', metavar='METHOD', help='method name, e.g. dnv_mirror_get')
    ap.add_argument('params', metavar='JSON_PARAMS', nargs='?',
                    help="params as a JSON object (or array); '-' reads them from stdin")
    args = ap.parse_args(argv)

    params = None
    if args.params is not None:
        text = sys.stdin.read() if args.params == '-' else args.params
        try:
            params = json.loads(text)
        except ValueError as e:
            ap.error('JSON_PARAMS is not valid JSON: %s' % e)
        if not isinstance(params, (dict, list)):
            ap.error('JSON_PARAMS must be a JSON object or array')

    try:
        with Client(args.sock, args.timeout) as client:
            result = client.call(args.method, params)
    except RpcError as e:
        print(json.dumps({'code': e.code, 'message': e.message}, indent=2), file=sys.stderr)
        return 1
    except TimeoutError as e:
        print('error: %s' % e, file=sys.stderr)
        return 3
    except OSError as e:
        print('error: %s: %s' % (args.sock, e), file=sys.stderr)
        return 3
    print(json.dumps(result, indent=2))
    return 0


if __name__ == '__main__':
    sys.exit(main())

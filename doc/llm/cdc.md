# cdc.md — `dnv-cdc`: NVMe-oF Central Discovery Controller

This document owns the `dnv-cdc` binary: package `cdc` and the
`cmd/dnv-cdc` command, with the discovery service model (DS1 to DS12), the
etcd watcher (WV1 to WV7), the NVMe/TCP discovery service (NP1 to NP14),
the command (CM1 to CM5), its log records and the intent of the cdc
integration suite. It leans on `architecture.md` for the system context,
the etcd data model with the `CdcEntry` key, and the listing rule that
decides an entry's transports, with the writers that apply it ([D18]); on
`dnv-worker.md` for `etcdutil` (EU1 to EU7) and the key helpers of `model`
(MD2); on `log.md` and `grpc.md` for logging and trace ids; and on
`layout.md` for package placement and the dependency rules.
"The specs" are the NVMe Base 2.x, NVMe over Fabrics and NVMe/TCP
specifications: the byte encodings — the identify layout, the log entry
layout, the status codes — are theirs, and this document names fields,
never offsets. "nvmet" is the Linux kernel NVMe target, whose discovery
controller is the rule wherever this document is silent (NP14).

## Scope and placement

`dnv-cdc` is the control-plane process that serves NVMe-oF discovery to
hosts (`architecture.md`, System overview and dnv-cdc): it watches the
`{p} cdc` keys, keeps a per-host filtered view of the discovery log,
answers the well-known discovery subsystem NQN, `NvmeDiscoveryNqn`, over
NVMe/TCP, and sends Discovery Log Page Change AENs to exactly the hosts a
change impacts. It never writes etcd, never serves or dials dnv-internal
gRPC, so it chains no interceptor (`grpc.md`, Wiring), and never touches the
local kernel's nvmet.

The discovery controller is implemented in userspace and served straight
from etcd, with no kernel state to converge, rather than built as a hub of
kernel nvmet referrals. A referral hub built from a local nvmet port cannot
filter per host, because referrals are served to every connecting host; it
can only redirect, so each host would still need a persistent discovery
connection per controller node, defeating centralization; it needs an
anchor subsystem just to listen, because a referral-only nvmet port never
comes up; and its AENs cannot carry per-host meaning.

The gateway and the worker maintain the entries, every writer by the
listing rule of `architecture.md` [D18]. `dnv-cdc`, the only process that
renders them to a host, reads them and never writes them (WV6).

One process, three parts:

```
dnv-cdc process  (--range …; one listener)
├── watcher (WV) — scan + watch of {p} cdc, filtered on owned shard codes,
│                  feeding the view registry
├── view registry (DS) — per active hostnqn: rendered records, GENCTR
└── NVMe/TCP server (NP) — accept loop; per-connection admin-queue state
                   machine (Connect, properties, Identify, Get Log Page,
                   Features, Keep Alive, AER) and pending bit
```

The package `cdc` is the engine and `cmd/dnv-cdc` the command; what each
may import is `layout.md`, Dependency rules.

Out of scope here: how operators distribute cdc endpoints to hosts (static
nvme-cli scripts or the nvme-stas configuration; mDNS discovery, TP-8009,
is not implemented), gateway and worker behavior, and what the integration
suite leaves out (Integration test plan).

## Constants and schema

### Constants this document owns

The shared constants of `dnv-cdc` are one region of the constant block in
`common/constants.go`, which is authoritative for their comments:

* `NvmeDiscoveryNqn`, the well-known discovery subsystem NQN (NP5);
* `DefaultCdcTrType`, the only accepted `--tr-type` (The NVMe/TCP discovery
  service); `DefaultCdcAdrFam`, the default `--adr-fam`, and
  `CdcAdrFamIpv6`, its other accepted value (CM1, CM2); `DefaultCdcTrSvcId`,
  the default `--tr-svc-id`, the standard discovery port;
* `CdcRangeAll`, the `--range` default: every range (CM1);
* `CdcMaxAdminSqSize`, the admin submission queue's entry count: CAP.MQES,
  a 0's-based value, is one less, Connect's 0's-based SQSIZE is capped at
  CAP.MQES so the queue never holds more entries than this (NP4), and it is
  the ASQSZ of every discovery log entry (DS3) and of the record of the cdc
  itself (DS12);
* `CdcAerl`, Identify's AERL: up to `CdcAerl` + 1 outstanding AERs per
  connection (NP11);
* `CdcMaxH2CData`, ICResp's MAXH2CDATA and the framing cap of `readPdu`: a
  PDU whose PLEN exceeds the CapsuleCmd header plus this value is refused
  before its payload is read. Connect's data is the only host-to-controller
  data `dnv-cdc` ever interprets; in-capsule data on any other command is
  accepted and discarded (NP2, NP3);
* `CdcDiscLogHeaderSize`, the discovery log's header block of GENCTR,
  NUMREC and RECFMT, and `CdcDiscLogEntrySize`, one discovery log entry
  (DS9);
* `CdcCntlIdMax`, the top of the dynamic CNTLID range that Connect assigns
  round-robin (NP5);
* `CdcMaxPendingConnCnt`, the most pending connections an instance holds,
  at which its accept loop stops accepting (NP1);
* `DefaultCdcPendingTmoMs`, a pending connection's pre-Connect deadline,
  counted from accept and never restarted (NP10);
* `DefaultCdcKeepAliveGraceMs`, the grace past its KATO before a connected
  connection expires, and `DefaultCdcZeroKatoTmoMs`, the idle cutoff of a
  connected connection whose KATO is zero (NP10);
* `DefaultCdcRescanInterval`, the seconds between retries of a failed etcd
  scan (WV5), and `DefaultCdcFullReadInterval`, the seconds a watch
  generation runs before the watcher reads its whole prefix again (WV7).

### Key helpers this document owns

`CdcEntryKey` and `CdcEntryPrefix` are `model`'s (`dnv-worker.md` MD2), and
so is the parser `ParseCdcEntryKey`, in the same style as `ParseDnRevKey`:
a malformed key parses as not ok, and the watcher skips it (WV2).

### Schema

`CdcEntry` — `nqn`, `nvme_tr_conf_list` and `allowed_hosts` — and its key
schema belong to `architecture.md`, Key table.

## The discovery service model

DS1. **Source of truth.** The served state is exactly the `CdcEntry`
messages under `{p} cdc` whose shard-code key field is owned (DS2), across
all clusters: the key places `cluster_id` before `shard_code`, so one prefix
watch covers every cluster and a host allowed in two clusters sees both.
Beside them every log page opens with the record of the cdc itself (DS12),
which comes from the connection and from no entry; `dnv-cdc` adds nothing
else, caches nothing else, and persists nothing.

DS2. **Ownership.** The owned shard-code set is fixed at startup from
`--range`: range digit h owns the codes h0 to hf (CM2). An entry is owned
iff its `shard_code` is in the set. Ranges are static configuration and
active-active, with no vote worker: two instances given the same range are
twins that both serve, and the redundancy mechanism is hosts holding
discovery connections to all configured cdc endpoints, not election.
Overlap is harmless, because the service is read-only; a coverage gap is an
operations error no instance can detect, and it is documented, not handled.
`dnv-cdc` registers nothing in etcd and never writes it (WV6).

DS3. **Record rendering.** One `CdcEntry` renders to one discovery log
entry per element of `nvme_tr_conf_list`:

* TRTYPE and ADRFAM from `tr_type` and `adr_fam`, tcp naming TCP and ipv4
  and ipv6 their address families. An element with any other `tr_type` is
  skipped with reason `foreign_tr_type`, since only TCP is served (The
  NVMe/TCP discovery service), and a tcp element with any other `adr_fam`
  with reason `foreign_adr_fam`: an address family this controller cannot
  name has no byte to put in the record. Either way the rest of the entry
  still serves. These skips log `cdc entry skipped` once per distinct
  reason each time the entry is rendered (by a scan, save a full read that
  repeats the last scan, WV7, or by a put event carrying it), not once per skipped element: however many elements share
  a foreign transport, they are one record.
* TRADDR and TRSVCID verbatim from `tr_addr` and `tr_svc_id`; SUBNQN from
  `nqn`. Each fits its field by the gateway's validation
  (`architecture.md`, Common validation).
* SUBTYPE an NVM subsystem; TREQ not specified; CNTLID the dynamic
  controller; ASQSZ `CdcMaxAdminSqSize`; no EFLAGS; TSAS TCP with no
  security type.
* PORTID an FNV-64a hash of `tr_addr` and `tr_svc_id`, cut to the field:
  deterministic, equal for the same CN port wherever it appears; a
  collision is harmless, because the field is informational.

The record of the cdc itself that opens every log page renders no entry;
DS12 owns it.

DS4. **Visibility.** Host h — its Connect hostnqn, matched as an exact
string — sees entry e iff e's `allowed_hosts` contains h, so an entry with
an empty `allowed_hosts` is visible to no host. Visibility thereby mirrors
the subsystem's admission (`architecture.md`, Primary cntlr, step 6): a
host is offered only subsystems whose allowed hosts name it.

DS5. **View.** A host's view is the rendered records of its visible owned
entries in the deterministic order (`cluster_id`, `shard_code`, `sp_id`,
`ss_id`, tr-conf index). The log page a connection reads is the record of
the cdc itself (DS12) followed by its host's view: NUMREC counts both, and
GENCTR comes from DS7.
Views are materialized only for active hosts (DS7), and re-rendered when
read after an event moved them (DS6) or by a rescan (WV4).

DS6. **Impact.** Applying one watched event (a put or a delete of an owned
entry, WV3): for every active host where the entry was visible before or is
visible after, if its view's rendered content differs, that host is
impacted — its GENCTR advances, `view changed` is logged, the pending bit
is set on each of the host's connections, and delivery is attempted on each
(NP11). An entry visible to a host on neither side changes nothing for it,
not even its GENCTR. So a watched change produces an AEN only on the hosts
whose rendered, filtered log page content actually changes — gaining an
entry, losing one (including by `allowed_hosts` removal), or a field change
inside a visible entry. An entry with an empty `allowed_hosts` is visible to
no host (DS4), so while its list stays empty nothing that happens to it
impacts a host: not its creation, not a field change and not its deletion.
An `allowed_hosts` edit that keeps a host's membership changes no rendered
byte and therefore does not impact it.

The decision renders no view: the event changes one entry, whose place in
the DS5 order its key fixes, so a view differs exactly when the records the
entry puts into it — all of its records for a host it is visible to, none
for one it is not — differ between before and after. An impacted host's
view is marked dirty instead of re-rendered — its record count moves by
the difference, so `view changed` carries the new count, the view's, one
less than the NUMREC a connection reads (DS12) — and is rendered by the
host's next snapshot (DS9), or by a rescan that comes first (WV4).
Cost: under the registry mutex an event costs, per active host, a
visibility test on each side and at most one compare of the entry's own
records, plus a `view changed` record per impacted host, and never a
render. A render copies every record the host sees, under the same mutex;
a view is rendered once per read that finds it moved, however many events
moved it since its last render.

DS7. **Host state.** Created at a hostnqn's first live connection, with a
fresh GENCTR and its view rendered; shared by all its
connections on this instance; dropped at its last disconnect. The pending
bit is each connection's own (DS6, NP11), so a second connection of a host
starts with it clear whatever the first holds. Hosts without
a connection are never tracked and never notified — they catch up by
reading the log when they next connect, which is the whole point of
persistent discovery connections. GENCTR is therefore scoped to the
instance and the hostnqn while the host holds a live connection, and
restarts when the host state is recreated (all connections gone, or the
instance restarted). That is legal: every fabrics connection is a fresh
dynamic controller, and hosts compare GENCTR only between reads on one
controller; a reconnecting host re-reads the full log anyway.

DS8. **AEN value.** A delivered AEN completes an AER with the Notice event
type and the event information Discovery Log Page Changed, naming the
discovery log page; it is gated per connection by NP9's feature mask.

DS9. **Log page layout and snapshot.** The log page is the
`CdcDiscLogHeaderSize` header — GENCTR, NUMREC and the record format — then
the record of the cdc itself (DS12), then the view's records in view order,
`CdcDiscLogEntrySize` each. Each Get Log Page command serves offsets from a
snapshot of GENCTR and the view taken when the command arrives: a read that
starts inside the log or at its end gets zeros past the end, and one that
starts past the end is refused (NP8). Paged offsets within one command are
therefore self-consistent; consistency across commands is the host's GENCTR
re-read protocol, as the specs intend, save that a view that shrinks between
two commands of one host's paged read can leave the later command starting
past the new end: that command is refused, the read fails, and the host has
to read again. nvmet's discovery controller refuses the same command, so a
host stack meets the case there too.

DS10. **Staleness.** Through etcd outages `dnv-cdc` keeps serving its last
known state (WV5): stale-but-consistent beats unavailable, though a stale
instance also keeps listing an old primary a failover has taken out of the
entries (`architecture.md` [D18]; `architecture.md`, Known limits;
`operations.md`, A host that keeps a withdrawn path). So
does an instance whose watch etcd stops serving while etcd still answers:
the cdc has no check like the worker's registry echo check (`dnv-worker.md`
VW8 (b)), so the full read of WV7 ends such a watch within
`DefaultCdcFullReadInterval` seconds, whether it hears nothing from etcd,
which `etcdutil`'s silence threshold (`dnv-worker.md` EU3) would end only
after its far longer bound, or goes on hearing progress notifications while
it loses events, which that threshold never ends.
Recovery rescans diff against the held state — each re-renders every active
host and impacts, by the DS6 rule, the hosts whose view moved (WV4) — so
changes missed during the outage still AEN. A last known state
exists only once the first scan has landed: before it the registry is
empty, which is not the same as "no subsystems", so nothing is served from
it — the accept loop starts only after that scan (CM4).

DS11. **Restart.** Nothing persists. Every connection drops; hosts
reconnect, host states are rebuilt, GENCTRs restart (DS7).

DS12. **The record of the cdc itself.** Every log page a connection reads
begins with one record that names this cdc, ahead of the host's view
(DS5, DS9):

* TRTYPE TCP. ADRFAM, TRADDR and TRSVCID are the connection's local address
  and port: IPv4 for an address with a four-byte form, an IPv4-mapped
  address on a dual-stack listener included, IPv6 for any other; TRADDR the
  address's text, never a wildcard; TRSVCID the port.
* SUBTYPE the current discovery subsystem; SUBNQN `NvmeDiscoveryNqn`, the
  NQN Identify reports (NP7).
* EFLAGS the explicit persistent connection support flag alone; TREQ not
  specified, with SQ flow control disable supported.
* CNTLID, ASQSZ, TSAS and PORTID as DS3 gives them, PORTID over the
  record's own address and port.

The record is the connection's, rendered once when it is accepted, and is
no part of the view: the registry, GENCTR, DS6's impact and its `view
changed` record neither count it nor move for it, so a host that sees no
entry reads this record alone, and every host reads it, a host named in no
entry included.

Reasons. nvmet lists its own record first in every discovery log it serves,
so host stacks already read one and skip it: nvme-cli's `connect-all` never
connects a record of the current discovery subsystem, nvme-stas connects
only NVM subsystem records and follows only referrals, and the node plugin
of dnv's Kubernetes driver connects it neither, but requires it: a log
without it is no answer of a dnv cdc and holds the plugin's drops
(`parseDiscoveryLog`; `csi.md` CSI15). The
record is per connection rather than in the host's view because it names
the address the connection reached, and one host can reach one instance at
two addresses while holding one view (DS7). The address comes from the
connection, since a listener on a wildcard address has no address a host
can dial, and nvme-stas drops a record that names a wildcard or no address;
behind address translation (a published container port, a Kubernetes
service) the connection's local address is the cdc's own, which the host
may not reach, and that costs nothing, since no host connects through this
record. EFLAGS departs from nvmet, whose record sets no flag: a host that
keeps a discovery connection only to a controller that advertises explicit
persistent connections would otherwise drop it, and DS6's notices need that
connection; such a host gets them only when it sets the
discovery-log-change bit of the Asynchronous Event Configuration itself, as
a Linux host does, since the cdc leaves that bit clear at Connect where the
specs would have it set for the connection the flag claims (NP9). TREQ says
what this controller honors (NP4), as nvmet's own record says it of nvmet.

## The etcd watcher

The watcher is the shard worker's skeleton (`dnv-worker.md` SW2 to SW4)
minus the per-key workers: one goroutine owns the entry map, and the view
registry is serialized under one mutex. Entry mutations and the impact
fan-out run on the watcher goroutine, while host-state attach and detach (a
connection materializing or dropping its view) and the render of a dirty
view (a Get Log Page's snapshot, DS6) run on connection goroutines under
that same mutex; `cdc/view.go` states the rule as Go expresses it. The
serialization invariant is what matters: no served state is ever mutated
concurrently.

WV1. **Scan then watch.** A `Range` of `CdcEntryPrefix` builds the owned
entry map; a `WatchTyped` from the scan's revision plus one, decoding every
value as a `CdcEntry`, then delivers the events, which are applied
serially. Log `cdc scan complete` after each scan.

WV2. **Parse and filter.** Keys parse with `ParseCdcEntryKey`; a key whose
shard code is not owned is skipped silently — it is expected, the key-field
filter of `architecture.md`, dnv-cdc — and a malformed key logs
`cdc entry skipped` and is dropped, from a scan, save a full read that
repeats the last scan (WV7), and from a watch event
alike (the rule of `dnv-worker.md` SW2). A malformed value is dropped the
same way by a scan; in a watch event it ends the watch generation instead,
because `WatchTyped` reports a value it cannot decode as the watch's error,
so the rescan that follows (WV4) is what skips it: one such put costs a
rescan and a re-render of every active host. The skip withdraws the entry:
the rescan installs the freshly scanned map wholesale (WV4), so the last
good value of that key leaves the served state, and every active host that
saw the subsystem gets an AEN and an answer without it (DS6; one without a
connection sees the loss at its next read, DS7); a twin reads the same etcd
and withdraws it too, so once no discovery controller the host reads still
lists it, nvme-stas drops the data connections it made for it
(`architecture.md`, Known limits); the
entry stays gone until a valid value is written.

WV3. **Events.** A put upserts the entry (log `cdc entry applied`, `op`
put); a delete removes it (`op` delete). Either way the DS6 impact pass runs
against the change.

WV4. **Watch failure ⇒ rescan.** Any watch error, compaction included, logs
`cdc watch restarting` and returns to WV1. The rescan does not walk the two
maps key by key: it installs the freshly scanned map wholesale and
re-renders every active host, impacting the hosts whose rendered bytes
moved. The diff is against what the held state renders, so a view an event
left dirty (DS6) is rendered against the held state first, then against the
new map. The impacted set is exactly the one a per-key diff would name —
DS6 impact is defined on rendered content, not on which key changed — so
changes missed across the gap still AEN. GENCTR is where the two differ:
one rescan bumps an impacted host once for the whole gap, where the same
changes arriving as separate watch events bump it once each. Hosts compare
GENCTR between reads rather than counting its steps (DS7), so that
difference is not one they can act on, and a rescan is rare enough that
re-rendering every host (a dirty one twice) costs far less than getting a
per-key diff subtly wrong.

WV5. **Scan failure ⇒ retry.** A failed `Range` retries every
`DefaultCdcRescanInterval` seconds; the server keeps answering from the
held state meanwhile (DS10) — or, while the first scan has not landed,
answers no host at all, its accept loop not yet started (CM4). The
`etcdutil` record carries the error.

WV6. **Read-only.** No puts, no deletes, no leases, no locks, ever. The
watcher reaches etcd only through the narrow `etcdStore` interface, which
has no write method, so the rule holds by construction.

WV7. **A full read every few minutes.** A watch generation that has run
`DefaultCdcFullReadInterval` seconds ends with no error and no record,
its etcd watch closed, and the watcher returns to WV1: the rescan installs
the scanned map and impacts the hosts whose rendered bytes moved (WV4), and
the next generation watches from the rescan's revision plus one. A full read
whose scanned map equals the held one, entry for entry, and that owes the
same `cdc entry skipped` records as the last scan that wrote them, installs
nothing and renders no host, writes none of those records, and logs its
`cdc scan complete` at Debug, as it repeats and changes nothing (`log.md`
R6); one that finds a change, or owes a record the last one did not, as for
a malformed record whose event the watch lost, works as a rescan (WV4), its
records at their levels. The
reason: a watch that still hears etcd's progress notifications while it
loses events is noticed by nothing else, as `etcdutil` ends only a watch
that hears nothing at all (`dnv-worker.md` EU3), and without the full read
the cdc would go on listing a failed-over primary, and no host would be
told, until it was restarted. So a lost change is served, and its hosts
told, within one interval. A failed rescan retries as WV5 says. What it
does not do: a range of pools that no cdc serves stays served by none
(`scope.md` entry "A host whose cdcs leave out some pools").

## The NVMe/TCP discovery service

The service is NVMe/TCP only, admin queue only and pull only. There is no
other transport (`--tr-type` accepts only tcp, CM2), no TLS, no in-band
authentication, no header or data digest (negotiated off, NP3), no I/O
queue (NP4), and no TP-8010 host registration (DIM/DDC): `dnv-cdc` reads
etcd and answers hosts, and nothing registers into it. Identify reports the
Direct Discovery Controller type (NP7), and a Discovery Information
Management command is refused with invalid command opcode — refused as a
command, never by dropping the connection (NP2, NP12).

NP1. **Listener.** One TCP listener on `--tr-addr` and `--tr-svc-id`. Per
accepted connection: one connection state behind the connection's lock, and
three goroutines of its own — the reader, which runs the NP3 handshake and
every command and writes every response but an AEN; the AEN writer, the
only goroutine that completes an AER with an AEN (NP11), so an impact just
sets the pending bit (taking that lock) and wakes it, and the watcher never
writes to a socket (DS6); and the NP10 reaper, armed at accept on the
pre-Connect deadline. A second lock serializes socket writes, so an AEN
never interleaves with a response inside one PDU.

A connection is **pending** from its accept until a Connect succeeds on
it; a refused Connect leaves it pending. At most `CdcMaxPendingConnCnt`
connections are pending at once: at that cap the accept loop accepts
nothing until a pending connection connects or ends, so a new connection
waits in the kernel's listen backlog (while it has room), its ICReq
unanswered, as it does before the first scan (CM4). A pending connection
names no host yet and still holds a read buffer and three goroutines, so
without a cap any number of them could pile up; the cap delays rather
than refuses, because a refusal at accept would turn the burst of
reconnects that follows a cdc restart (DS11) into failed connects. A
connected connection counts against no cap: its keep-alive bounds it
(NP10).

An `Accept` error that is not the shutdown logs `cdc accept failed` and
pauses for `acceptRetryDelay` before accepting again, so a transient
failure (a file-descriptor shortage, say) costs a pause rather than a spin
that fills the log and the CPU. SIGTERM or SIGINT: stop accepting — a loop
waiting at the cap stops too — close every connection, stop. The listener
is open
from startup, but nothing is accepted before the watcher's first scan has
landed (CM4): until then a connecting host's TCP handshake completes into
the kernel's listen backlog (while it has room) and nothing answers its
ICReq. A SIGTERM or SIGINT in that window closes the listener, which
resets those connections unanswered.

NP2. **PDU subset.** Implemented: ICReq, ICResp, H2CTermReq, C2HTermReq,
CapsuleCmd (Connect is the only command whose in-capsule data is read),
CapsuleResp, C2HData. Never sent: R2T, since no host data is ever solicited.
Anything malformed — an unknown PDU type, a bad HLEN or PLEN, a PDU carrying
data whose PDO lies outside the range from HLEN to PLEN (an H2CTermReq
excepted, below), a PLEN over `CdcMaxH2CData` plus the CapsuleCmd header
(the one cap for every PDU type) — answers C2HTermReq with the fitting FES
and closes (log `pdu error`). The
C2HTermReq carries, as its data, the header of the PDU in error as far as it
was read, cut to the specs' C2HTermReq size: the common header alone for a
fault found before the rest of the header is read, the whole header for a
fault found after. Its FEI names the offending field's offset, and stays
zero where the specs reserve it, as for a PLEN over the cap.

An H2CTermReq after the ICReq ends the connection the way a closed socket
does — no C2HTermReq, reason `closed` (NP13) — once it passes the type,
HLEN and PLEN checks above. Its PDO, which the specs reserve, is not read,
and its data, the header of the PDU in error, follows its header, where the
specs place it; nothing in that data is acted on. One that fails those
checks is a PDU error like any other: `pdu error`, a C2HTermReq, reason
`pdu_error`. The connection ends either way; only the C2HTermReq and the
records differ.

In-capsule data on any other command is accepted and discarded, and the
command is then answered on its own merits (NP12: an unsupported opcode is
invalid command opcode, DNR). nvme-stas, the production host stack, sends
the TP-8010 Discovery Information Management command with its payload in
the capsule to every discovery controller it connects to, and treating that
data as a terminal PDU error puts the host in a permanent connect and reset
loop. The framing cap NP2 exists to enforce is unaffected: a PDU past that
cap is still refused on its common header, before the rest of it is read.

NP3. **Connection establishment.** ICReq must carry the PDU format version
this controller speaks and ask for no host PDU data alignment (HPDA), else
C2HTermReq with FES unsupported parameter and FEI the offending field's
byte offset: this controller pads no PDU data, so a host that demands
alignment is refused, not ignored (nvmet refuses a non-zero HPDA too).
ICResp: the same format version, no controller PDU data alignment (CPDA),
both digests disabled regardless of what the host requested (a controller
enables only what both sides support), MAXH2CDATA `CdcMaxH2CData`. Exactly
one ICReq, and first: a first PDU of another type, a second ICReq, or an
H2CData, which is never solicited since no R2T is ever sent (NP2), is a PDU
sequence error that ends the connection the way NP4 describes.

NP4. **One admin queue.** The first capsule MUST be a Fabrics Connect of
the admin queue; SQSIZE, a 0's-based value, is capped at CAP.MQES, so the
admin queue never exceeds `CdcMaxAdminSqSize` entries. A Connect of
any other queue is refused with connect invalid parameters — there are no
I/O queues. A first capsule that is no Connect, and a second Connect on one
connection, end the connection with a PDU error (NP2: the `pdu error`
record names the fault; the connected one then also logs
`host disconnected`, reason `pdu_error`, the never-connected one nothing
more, NP13), where nvmet answers a status and keeps the connection:
a departure from the mirror rule (NP14), kept because the admin queue does
not exist before Connect has made it, so such a first capsule is a fault of
the connection and no command to answer, and a second Connect is treated
the same as a decision, since a connection carries one admin queue and a
host that asks for another has lost track of the queue it holds. The
Disable SQ Flow Control attribute
is honored; without it,
SQHD is maintained in every response.

NP5. **Connect.** Connect validates its connect data: SUBNQN must be
`NvmeDiscoveryNqn` (else connect invalid parameters, IPO pointing at
SUBNQN), HOSTNQN non-empty and at most `MaxNqnLength` bytes (else connect
invalid host, IPO pointing at HOSTNQN), its format unchecked; HOSTID is
recorded for the logs. KATO comes from the command, rounded up to whole
seconds, the unit nvmet keeps it in. On success a CNTLID
from the round-robin counter, which wraps at `CdcCntlIdMax`, is assigned
and returned, the connection registers under its hostnqn (DS7), and
`host connected` is logged. The connect data's CNTLID field is not
validated, because this controller is dynamic: it assigns the id and
returns it, and every conforming host asks for the dynamic controller
there; only a host asking for a static CNTLID could observe the difference.
The counter walks round robin so that a host that reconnects to a running
instance does not get its old id back before the counter has walked the
whole range. A restarted instance starts the walk again, because nothing
persists (DS11), so after a restart a host may get its old id back. Past
the wrap the counter hands out the next id whether or not a live
connection still holds it, and it withholds no id. NP5 makes this choice
itself, so the mirror rule (NP14) does not decide it. A Linux host never
refuses a controller over a shared id, because it gives every controller of
the well-known discovery NQN a subsystem of its own and compares controller
ids only within one subsystem. The records of one
connection are joined by the trace id it gets at accept (`grpc.md`, T4),
not by its CNTLID.

NP6. **Properties.** Property Get: CAP (MQES one below
`CdcMaxAdminSqSize`, contiguous queues required, the smallest doorbell
stride and memory page size, the NVM command set, the enable timeout per
NP14), VS per NP14, CC, CSTS. Property Set: CC only, the value written
stored and then acted on. Any other offset: invalid field, DNR. The
controller state is that of nvmet's discovery controller:

* An enable (CC.EN rising) whose memory page size, arbitration mechanism or
  command set nvmet does not take sets CSTS.CFS, the fatal status, and
  leaves the controller not ready; any other enable makes it ready. Either
  sets CSTS afresh, so an enable clears an earlier CFS or shutdown status.
  IOSQES and IOCQES are not checked: nvmet skips them for a discovery
  controller, which has no I/O queues for them to describe.
* A disable (CC.EN falling) or a shutdown notice (CC.SHN rising) clears CC
  to zero and CSTS.RDY, and leaves CFS; a shutdown notice also sets
  CSTS.SHST to shutdown complete, which stays until the next enable, and
  the host is expected to close. Teardown is left to the socket.
* Until the controller is ready, every command but the fabrics ones is
  refused with invalid command opcode, DNR, and the connection stays;
  Property Get, Property Set and an unknown fabrics command type (NP12) are
  answered as when ready. A Linux host enables the controller before its
  first admin command.

NP7. **Identify.** The Identify Controller data structure only: CNTRLTYPE
discovery controller, DCTYPE Direct Discovery Controller, MDTS reporting no
limit, KAS its keep-alive granularity, AERL `CdcAerl`, OAES with the
Discovery Log Page Change bit set, LPA advertising the extended NUMD and
LPO, SGLS advertising SGLs with in-capsule data, SUBNQN `NvmeDiscoveryNqn`,
MN `NvmeModel`, SN derived from the listen endpoint, FR from the build and
VER the version VS reports (NP6); every unlisted field per NP14. Any other
CNS: invalid field, DNR.

NP8. **Get Log Page.** The discovery log page only (anything else: invalid
field, DNR — nvmet's discovery parser does the same). NUMDL and NUMDU, LPOL
and LPOU are honored against the DS9 snapshot, and the command's SGL length
bounds the transfer whatever NUMD asked for — the controller never writes
past the buffer the host described. LPO must be dword aligned (nvmet says
the same), and a read whose LPO lies past the end of the snapshot is
refused with invalid field, DNR, as the specs and nvmet refuse it, while
one that starts at the end gets zeros (DS9); one transfer is bounded by
`maxLogTransfer`, and a larger
request is refused with invalid field, because a controller has to bound
the buffer one command can make it allocate (hosts read the log in chunks
far below the bound). RAE is accepted and ignored: event clearing is
delivery-based (NP11). Data returns as C2HData followed by a CapsuleResp;
the SUCCESS-flag shortcut is not used.

NP9. **Features.** Set and Get Features of the Asynchronous Event
Configuration: stored per connection and all clear at Connect, where Linux
nvmet starts with its namespace-attribute and ANA-change bits set, bits no
event here reads; the discovery-log-change bit, the only one meaningful
here, is clear at Connect whatever the KATO, as Linux nvmet leaves it too,
and it gates DS8 delivery. NP9 pins these values itself, so the mirror rule
(NP14) does not decide them. The specs say a discovery controller shall
enable that bit itself when Connect carries a non-zero KATO, so a host that
follows them and sends no Set Features gets no notice: a departure from the
specs, the one nvmet makes, kept because a Linux host sets the bit itself,
since Identify's OAES advertises the notice (NP7). The record of the cdc
itself sets the flag that claims explicit persistent connections (DS12),
and by the specs such a connection is one whose Connect carries a non-zero
KATO, which thereby asks for these notices. So the flag and the bit left
clear at Connect disagree: a host that relies on the specs' rule gets no
notice, while a Linux host, which sets the bit itself, gets every one. A
Set of the Asynchronous
Event Configuration with any bit other than the discovery-log-change one is
an invalid field, DNR, and a Set accepted returns the value written, as
nvmet's discovery controller does. Set of the Keep Alive Timer updates the
connection's KATO, rounded up to whole seconds, and returns the seconds; Get
returns the KATO in milliseconds, the same rounded value, as nvmet does,
save a zero KATO from Connect, which reads back as zero where nvmet's
discovery controller stores its own default (NP10 owns the zero-KATO
cutoff). Any other FID: invalid field, DNR.

NP10. **Keep Alive.** A pending connection (NP1) has no keep-alive yet: it
ends at its pre-Connect deadline, `DefaultCdcPendingTmoMs` after its accept,
and nothing moves that deadline — not the ICReq, not a Connect the
controller refused. A host's kernel sends its ICReq at its TCP connect and
its Connect within moments of the ICResp, which the controller sends as soon
as it accepts, so a deadline counted from the accept costs a real host
nothing, while one that a refused Connect moved would let a client that
never connects keep its place under the cap for as long as it keeps sending
Connects the controller refuses. From a successful Connect on, every
received command restarts the timer, as nvmet's keep-alive does for every
command but one its command parser refuses, as an unknown opcode or an
unknown fabrics command type, or a command but a fabrics one before the
controller is ready (NP6); here those restart it too, because the timer
asks whether the host is still there, and a host that sends is. A non-zero
KATO expires at KATO plus `DefaultCdcKeepAliveGraceMs`; a zero KATO
expires after `DefaultCdcZeroKatoTmoMs` idle, because zero does not mean
immortal: such connections, a one-shot "nvme discover" among them, get a
fixed idle cutoff: the default nvmet's discovery controller gives a zero
KATO at Connect, kept here for a zero a later Set Features writes too,
where nvmet runs no keep-alive timer. Expiry closes the socket; a
connected connection then logs `host disconnected`, reason `keep_alive`,
and a pending one logs nothing (NP13).

NP11. **AER.** Up to `CdcAerl` + 1 outstanding per connection; one more is
refused with the AER-limit-exceeded status. An armed AER completes
immediately when the connection's pending bit is set (and NP9 allows);
delivery clears the bit; impacts while unarmed coalesce into the bit.
Impact marks every connection of the host: a connection with an armed AER
completes it at once, and one without gets the completion when its next AER
arrives, so several impacts before a delivery coalesce into one AEN — never
lost, never queued up. AERs never complete on disconnect: the queue dies
with the socket.

NP12. **Everything else.** Unknown admin opcodes: invalid command opcode,
DNR — which is what a TP-8010 Discovery Information Management command
gets, since nothing registers into this controller, in-capsule payload and
all (NP2); before the controller is ready every admin command gets the
same (NP6). Unknown fabrics command types: invalid field, DNR, ready or
not. `dnv-cdc`
never fails a well-formed supported command for load reasons: NP8's
transfer bound is a buffer limit stated up front, not a load decision, and
NP1's pending cap, which delays accepting a connection, fails no command
and refuses no connection.

NP13. **Teardown.** On a socket close or error, a keep-alive expiry, a
pending connection's pre-Connect deadline (NP10), a terminal PDU error,
a stop on SIGTERM or SIGINT, which closes every live connection (NP1,
CM5), or a write that does not complete within `socketWriteTimeout` — set
on every PDU write, because a host that has stopped reading is gone and
the controller must not hold a goroutine and a socket on it forever:
cancel the timers, discard the outstanding AERs, and then either unregister
from the host state (DS7: the last connection drops the state) and log
`host disconnected` with the reason, one of the reason constants of `cdc`
(the stop has one of its own), or, for a connection that never completed
Connect, give its place under the cap back (NP1). A write that hits its
write deadline
has no reason of its own: like any other socket error it ends the
connection as `closed`, the same value a host that simply went away
produces, since the record's reasons have nothing finer (Log records). A
connection that never completed Connect has no hostnqn and no CNTLID and
belongs to no host state, so it logs nothing here — a port scan is not a
host, and neither is a flood of connections that never connect; what went
wrong with one, if anything, is already in its `pdu error` record.

NP14. **The mirror rule.** Field values and statuses this section does not
pin — identify field values, status codes, property behavior — follow the
reference kernel's nvmet discovery controller, byte for byte where hosts
can observe them. This pins the countless byte-level choices to something
every host is already tested against.

## `cmd/dnv-cdc`

CM1. **Flags.** A cobra root command with viper and no subcommands: the
environment prefix is `DNV_CDC_`, every flag but the `--version` every
program answers (`architecture.md`, Components: invocation reference) is
also a config-file key and an environment variable, and the optional
`--config` file is read when it is named. `--log-level` is one of the three
words of `log.md` R6, `info` by default, and SIGUSR1 and SIGUSR2 change the
log level while the process runs (`log.md` R13). `--etcd-endpoints` and
`--tr-addr` are required. `--range`
defaults to `CdcRangeAll`, every range, mirroring the worker's `--roles`
defaulting to all three roles: a single-instance deployment needs no
sharding flag. The flags, their types and their defaults are the code's,
and `--help` lists them.

CM2. **Validation.** Refuse to start on a `--range` element outside
[0-9a-f], a duplicate element, a `--tr-type` other than tcp, an unparsable
`--adr-fam`, `--tr-addr` or `--tr-svc-id`, a `--log-level` other than the
three words, or an empty `--etcd-endpoints`.

CM3. **Wiring.** Build the `etcdutil` client and hand off to `cdc.Run`,
which runs the watcher, the listener and the view registry. No interceptors
(`grpc.md`, Wiring). The `init` of `common/log.go` installs the JSON logger
(`log.md` R3).

CM4. **Lifecycle logs, the start half.** `cdc starting` first, with the
build version (`common.BuildVersion`). Then the
start order: the listener opens (a busy port fails the process before the
watcher exists, with the etcd client closed first; a close that fails logs
an Info record, a stop-time event `dnv-cdc` cannot act on, as in the gateway
and the worker), the watcher starts, and the accept loop starts only once
the watcher's first scan has landed. Before that scan the registry holds no
state at all — empty, not "no subsystems" — yet a host answered out of it
would be told there are no subsystems. After a control-plane restart in
which etcd answers later than `dnv-cdc` listens, every discovery controller
would tell every host so at once, and nvme-stas would disconnect the data
connections it made. So until then nothing is accepted (NP1), and every
`firstScanLogInterval` of waiting logs `cdc waiting for first scan` at
Error. A SIGTERM or SIGINT while waiting still ends the process (CM5).

CM5. **Lifecycle logs, the stop half.** `cdc stopping` on SIGTERM or
SIGINT, after the listener and the watcher have stopped and the etcd
client is closed; a close that fails logs an Info record (CM4) and stops
nothing. A second signal
during that stop exits at once with status 1, after an Info record and
with no `cdc stopping`, as the gateway and the worker do (`gateway.md`
CM3; `dnv-worker.md` CM5).

Production placement: one `dnv-cdc` per control-plane server (the physical
view of `architecture.md`, System overview), twins of a range on different
control-plane servers, and all endpoints listed on every host. A twin pair
covering the whole cluster runs the same command line on both servers, each
with its own `--tr-addr`, and omits `--range`, whose default is every range
(`architecture.md`, Components: invocation reference).

## Log records

The records of `dnv-cdc` are JSON records under the rules of `log.md`, R1
to R13, at Info unless stated. Record names and attribute names are
normative, and so are the reason values of `cdc entry skipped` and
`host disconnected`, so that the cdc suite can read them (Integration test
plan); the normative record names and those reasons are constants in
`cdc`, never formatted. The "etcd …" records `etcdutil` emits for every
scan, decode and watch event come on top, at Debug while they succeed
(`log.md`, etcd), and so does `log level changed`, at Warn (`log.md` R13);
`dnv-cdc` has no gRPC records (`grpc.md`, Wiring). The normative records and the
decision each marks:

* `cdc starting` and `cdc stopping`, the two ends of the lifecycle (CM4,
  CM5);
* `cdc scan complete`, a scan or rescan that landed (WV1), at Debug for a
  full read that found nothing new (WV7);
* `cdc watch restarting`, a watch generation ended by an error, a
  compaction included (WV4);
* `cdc entry applied`, a put or a delete folded into the held state (WV3);
* `cdc entry skipped`, with the reason: a malformed key or value dropped
  (WV2), at Warn, since the entry is gone from every host until an operator
  mends the record (`log.md` R6), or a transport element the record cannot
  name (DS3), at Info, the entry's other elements served;
* `host connected` and `host disconnected`, the latter with the reason, the
  life of a connection that completed Connect (NP5, NP13);
* `view changed`, once per impacted host, with its new GENCTR (DS6);
* `aen sent`, once per delivered AER (DS8);
* `pdu error`, a terminal PDU error: a framing fault (NP2), a PDU out of
  sequence (NP3) or a capsule out of sequence (NP4).

The Error records — the wait for the first scan (CM4) and a failed accept
(NP1) — and the Info records of a failed client close (CM4, CM5) and of the
first and the second signal (CM5) are diagnostics, not normative: they exist so a
failure is visible, and the suite keys off none of them.

## Integration test plan

**What the suite proves.** `integtest/cdc_test.sh` proves a real `dnv-cdc`
fleet — the real `cdc`, `model` and `etcdutil` packages over a real
single-node etcd — against the kernel's NVMe/TCP host, under two host
identities of its own, and a real NVMe-oF target, one test-build `dnv_tgt`
that stands in for the controller nodes: range sharding and twins that serve
the same subsystem records, per-host filtering, the record of the cdc itself
first in every log, the per-host AEN and GENCTR semantics of DS6 and DS7,
automatic connect, re-point and disconnect end to end through nvme-stas, the
high availability of twins and of restarts, that a flood of connections that
never connect leaves a connected host served (NP1, NP10), and that many
nvme-stas hosts on one kernel each keep reading exactly their own discovery
log through adds and removals of entries. nvme-stas is the production host
stack, and the service serves plain nvme-cli equally: the AEN path is stock
kernel — the host kernel publishes the discovery-change AEN as an
"NVME_AEN" uevent — and nvme-stas adds the automatic connect, re-point and
disconnect on top, which is the host's part of the failover contract
(`architecture.md`, Host view). The suite tests the two layers separately,
so that an nvme-stas configuration problem cannot be mistaken for a cdc bug.
It does not prove what the gateway and the worker write into `CdcEntry`: the
gateway suite reads back the entry the gateway's subsystem and cntlr RPCs
write (`gateway.md`, Integration test plan), and the worker suite asserts the
worker's rewrites of it, at a cntlr's health transitions, at a failover and
at a cntlr replacement (`dnv-worker.md`, Integration test plan). Nor does it
prove data-path correctness beyond one read and a write loop that must not
fail (the e2e suite, `e2e_integtest.md`), or etcd failures.

**What the Go cases prove.** The package's own tests prove, on the developer
machine, what the suite leaves out or cannot force; every test binary of the
package starts the real etcd of `dnv-worker.md` EU7 and fails without one as
EU7 says, which one test proves by running the test binary again with no etcd.
Most tests drive the codec, the registry, the watcher and the connection state
machine directly, or run an instance over an in-memory store. One test runs
`Run` itself, to prove that it goes through the gate of CM4, over an etcd
client whose only endpoint refuses connections, so that no scan ever lands.
The cases that plant entries run whole instances, composed as `Run` composes
them, over a real etcd whose watchers scan and watch it: the one the test
binary starts, except for the case at the largest shape, which starts an etcd
of its own so that its entries, written and deleted on every run, do not grow
the shared one's history. In every test but the one that runs `Run`, the
timers of NP10, WV5, WV7 and CM4 run on a fake clock; `Run` builds its instance on
the real clock. The entries the real-etcd instances serve are written into
etcd as the worker writes them: keys by `model`'s helpers, transport lists by
the listing rule over the pool's cntlrs ([D18]). Those instances serve
in-process fake hosts, NVMe/TCP hosts written in Go inside the test that speak
the PDU subset of NP2 and NP3 over loopback sockets, and they prove the
discovery service model at the largest shape a cluster holds — its most pools,
each with its most subsystems, every entry with the widest transport list and
the most allowed hosts, and one host seeing every record — through ownership
by range (DS2), the order of DS5 and the impact of one change (DS6); that a
burst of more hosts than `CdcMaxPendingConnCnt` waits at the cap and none is
refused (NP1, NP12); that one change reaches every connection of every host it
concerns on twins (DS6, NP11); that a host which stops reading is ended by its
write deadline while the watcher and the other hosts go on, and that a slow
host loses nothing and stalls nobody (NP13, DS9); the host NQN bounds of NP5;
NP8's transfer bound at its limit and one record past it; and the wrap of the
CNTLID counter (NP5).

**Topology.** The suite runs on the lane alone, in the lane mode of the
system suites (`layout.md`, Directory tree, The lane mode): its four roles,
the control plane, the target and the two hosts, are each a set of
processes on the lane on a loopback address of its own, and every one of
the suite's four destinations names the lane; a run without the lane mode,
or with destinations that differ, is a usage error. The suite holds the
lane's lock, so no other suite runs while it does, and its ports collide
with no other suite's. The control-plane role runs, as the ssh user, one
etcd, configured with the request caps every etcd serving dnv must have (its
transaction-op cap at `EtcdMaxTxnOps` and its request-size cap at
`EtcdMaxRequestBytes`, which the suite reads from the `workerctl` it builds
instead of copying the numbers), four `dnv-cdc` instances — two twins of the
low half of the shard-code space and two of the high half — each at
`--log-level debug`, the log level the suites run their dnv daemons at, save
the tutorial suite's, which runs the tutorial's start lines as written, and
`cdcctl`. The target role is one test-build `dnv_tgt` with the controller
node's start-up config, the stand-in for the controller nodes: seven test
subsystems, each with one `bdev_null` namespace of 4096-byte blocks under
its uuid, on four listeners, one subsystem on two listeners so that it has
two paths. The hosts, h1 and h2, are two identities of the lane's one kernel
NVMe/TCP host, each its own host NQN and host id under the suite's prefix
and its own source address, the address of its role: every nvme-cli command
names its identity and its source, and every connection of an identity
comes from its address. A third, ghost identity, named in no entry's allowed
hosts, discovers from h1's address under a host NQN of the suite's prefix
and a host id of its own. In the manyhosts case each identity's role also
runs many copies of nvme-stas's discovery daemon, `stafd`, each a host of
its own.

**Cases.** The cases run in a fixed order and fail fast, each against a
wiped cdc prefix, its own fabricated cluster ids and a restarted fleet
whose logs start empty, so nothing leaks between cases and every count a
case makes counts only its own records; the target is built once at setup,
and the one case that changes it restores it. Together they exercise the
launch (CM1 to CM3), the watcher's scan, events and recovery of identical
served state from etcd alone (WV1, WV3), the discovery service model on a
real kernel (DS1 to DS8, DS11 and DS12, an entry with an empty
`allowed_hosts` included, and the record of the cdc itself, which every
identity reads first from every instance and which neither nvme-cli's
`connect-all` nor nvme-stas's connector connects; a stafd that followed it
would add no discovery controller, since the record names the one stafd is
configured with, so the suite cannot tell), the connection records and
keep-alive of NP5, NP10 and NP13,
the pending cap and the pre-Connect deadline of NP1 and NP10, the AER
path (NP11), and NP2 and NP12 on the in-capsule Discovery Information
Management command nvme-stas sends to every discovery controller. The
smoke case reads 4 KiB off a namespace and checks that 4 KiB came back: a
`bdev_null` read leaves the transport's buffer as it finds it, so the bytes
are not compared. The pending cap and the deadline meet a flood of idle
connections from h2: a persistent discovery connection made before the
flood keeps reading the log and receiving its AEN while the flood's
connections past the cap wait in the listen backlog, the flood's
connections end at their deadline, and a new discover is answered once they
are gone; the flood and its waits are sized by `CdcMaxPendingConnCnt` and
`DefaultCdcPendingTmoMs`, read from the same `workerctl`. The stas case
re-points a subsystem by adding its new listener first and removing the old
one last. In the ha and outage cases each identity runs nvme-stas: a stafd
and a stacd of its own, on a private bus, each in a mount namespace whose
nvme-stas configuration directory holds the identity's configuration, since
both daemons read the host NQN and the host id from a fixed path, each with a
runtime directory of its own, all processes of the identity's role; the
lane's own nvme-stas units are left as they run, since a private bus takes
no name of the system bus, the suite's configuration names no other fleet,
and nvme-stas adopts no controller of another host NQN. The ha case kills
one instance with SIGKILL while its twin serves its half and starts it
again, then kills the whole fleet with SIGKILL and starts it again, every
wait of that restart probing that the identities keep their controllers to
each subsystem they use (What a pass means, "undisturbed throughout"). The
outage case gives h1 a subsystem on a path no earlier case gave it, starts a
loop on h1's namespace that writes 4 KiB with fsync every second, counting
the writes that failed, and kills the whole fleet with SIGKILL for
`OUTAGE_SECS`, past the `ctrl_loss_tmo` after which the kernel gives up a
host's lost connection at its default, or for as long as a run of the case
alone asks; every `OUTAGE_PROBE` h1 still holds its controller, the loop has
written more and no write has failed, and from `OUTAGE_GIVEUP` on neither
identity holds a discovery controller to the fleet, which shows the kernel
gave them up; an outage shorter than that logs that it did not check the
give-up. The fleet then starts again, both identities reconnect, each wait
bounded by `OUTAGE_RECONNECT`, as stafd connects a controller the kernel gave
up only at its own retry, once a minute, and the controller still stands,
with no write failed over the whole case. The loop is a process of h1's
role, like the flood, the uevent captures and the buses, stopped by its pid
file, and ends by itself after a time limit. The manyhosts
case runs many copies of the discovery daemon in each identity's role, all
on the lane's one kernel, each its own host — its own host NQN and host id,
its own private bus, its own mount namespace and its own runtime directory —
listing every instance, with nvme-cli's autoconnect unit masked as for every
case: each daemon starts that unit for every AEN another daemon receives,
so unmasked it would try to connect every entry of the other daemons' logs
at every change. Only the discovery daemon runs, because the case proves
the log each host reads: its entries then need no subsystem behind them,
and the stas case covers the connector. Each change of the entries is one
transaction of the driver, and after the adds, after removals that also
move entries from one host to another and narrow an entry's hosts, and
once every entry is gone, each daemon's log, read
over its own bus, holds exactly, from each instance, that instance's record
of itself and the records of the entries in that instance's range that
name the daemon (DS2 to DS4, DS12). Each daemon holds a live
discovery connection to every instance under its own identity, every
instance sees connections from exactly the daemons' identities, so a daemon
that fell back to the lane's own identity fails the case, and no instance
sees a daemon disconnect while the case runs, so every change reached the
daemons as an AEN on a persistent connection (DS6, NP11). The case leaves
the lane as it found it, which a record of its state taken before and after
the case proves: the role's processes of the case, the autoconnect mask, the
override of nvme-cli's autoconnect rule, the suite's kernel controllers, the
files under the nvme-stas and NVMe configuration directories, any mount over
the first in the lane's own namespace, and the copies' folder. Left to the
unit tests, never forced on a kernel: log paging past one page, keep-alive
expiry, AER-limit exhaustion, a refused Connect that keeps its connection
pending, the exact instant a pre-Connect deadline ends a connection, the
refusals of NP6 (a command before the host enables the controller, an enable
a target would fail) and of NP8 (a read that starts past the end of the log),
which a Linux host meets only through a fault or the race of DS9, and a
host's terminate request (NP2), which a Linux host never sends.

Out of scope: etcd quorum loss and compaction races, and the worker
suite's three-member etcd mode (`dnv-worker.md`, Integration test plan).
The cdc reaches etcd through the same `etcdutil` client as the worker, and
of that client the mode shows that a stopped member holds the calls sent
to it until the etcd operation timeout (`dnv-worker.md` EU5), the path the
cdc's scans take too, and that after a member's kill and restart a watch
resumes from the revision after the last event it heard and ends compacted
when that lies under a compaction; the cdc's own part, a restart of its watch
on any error, a compaction's included (WV4), is held by the watcher's unit
tests, which end its watch with a compaction's error and with a broken
connection's. No suite runs a cdc whose watch stream sits on a member
stopped with no TCP reset; such a stream stays silent until the keepalive
of `dnv-worker.md` EU1 closes its connection, the cdc serving its last known
state meanwhile (DS10). Also out of scope: TLS and in-band
authentication; non-TCP transports; digests; scale past the manyhosts
case — every shard code, more host identities than one kernel can run;
mDNS (TP-8009); TP-8010 registration; the nvme-stas version matrix, the lane
pinning one version; referrals; and hosts on machines of their own, as the
two identities share one kernel, one udev and one network stack.

**What a pass means.** Exit status zero and `PASS` mean every case's
assertions held, in a run that stops at the first failure, and that the
ending left nothing of the suite on the lane. Discovery is asserted as the
set of (subsystem NQN, transport address, service id) triples of the
subsystem records a discover returns, compared with the expected set, never
as two whole documents; the record of the cdc itself is asserted apart, in
every log the matrix case's discovery grid reads: the one record of the
discovery NQN, first, naming the address and port the host reached (DS12);
GENCTR only on a persistent discovery connection, because a one-shot
discover creates and drops its host state each time (DS7). nvme-stas is
judged by kernel state, read from sysfs per identity — a controller of the
identity's host NQN to a subsystem, its state and its address — never by its
own output, whose format varies by version, and never by a device node: a
subsystem both identities connect is one subsystem and one namespace head of
the kernel, so a device node cannot tell them apart. A presence is a live
controller of the identity; an absence is no controller of it in any state.
The manyhosts case is the one exception, because it runs the discovery
daemon without the connector and so what a daemon read leaves no trace in
the kernel: it reads each daemon's cached log over that daemon's bus, parses
the answer as data rather than as text, and keeps the triples of every
record, the cdc's record of itself included, in one sorted set, while the
daemons' discovery connections are judged by kernel state. Every wait for a
state the suite judges is a bounded poll with a generous bound, longest for
nvme-stas, the manyhosts case and the outage's reconnects (`WAIT_MANY`,
`OUTAGE_RECONNECT`), and "undisturbed throughout" holds on every poll of the
wait, the identity holding a controller to the subsystem, in any state, on
each, not at two point samples, which would pass a connection that dropped
and came back between them; a check that something did not happen reads
after a fixed wait, and the keep-alive stage waits three keep-alive timeouts
and then judges by the `host disconnected` records with the keep-alive
reason and one final read of each controller. The protocol's own times, the
settle, the keep-alive window and the outage's length, stay as they are. The
cdc records are matched by their exact names (Log records), read through a
filter that drops a line torn by a concurrent append. The flood case judges
accepting by kernel socket state — the listener's accept queue on the lane
and the flooding identity's sockets the instance has closed — never by a
record, since a pending connection logs none (NP13), and never by a timing
window. A crash fails the run: as each case ends, and in the reset before
each case, right before it empties the cdc logs, the suite reads every log of
the run on the lane, Go's crash lines, a line that starts `panic: ` or
`fatal error: `, in every program's log, while a record that holds those
words inside a field never matches, and the sanitizer and failed-assert lines
in the `dnv_tgt`'s log; a hit fails the run with the log and the line. The
preflight proves the read on planted sample logs, a Go program's and one
marked as a `dnv_tgt`'s. The ending, after the last case, takes the hosts
down, deletes the test subsystems and their namespaces and checks, by its
RPC listing, that the `dnv_tgt` holds nothing, stops every program, the
`dnv_tgt` held to a clean stop, its exit status zero and its log free of a
sanitizer finding or a failed assert, checks that no process of the suite
runs, and scans every log once more. Two times are measured and logged as
pauses, never judged: in the ha case from the whole fleet's kill until both
identities reconnected to every instance, and in the outage case from the
fleet's relaunch until they reconnected.

**Cleanup.** Every run, passed or failed, leaves the lane as it found it.
A failing run prints its diagnostics first, while everything runs — the
crash lines of every log, the failing stage and its trace id, the tail of
every cdc log, the entries in etcd, the listening sockets, the target's RPC
listing and subsystems, the suite's kernel controllers, the uevent captures,
the flood's sockets, the nvme-stas logs, the suite's processes and the kernel
log's NVMe lines — then the hosts go down: every nvme-stas daemon and copy
stopped first, so that their reconnect loops die before their targets
vanish, then the rest of the host roles, then every kernel controller of the
suite's host NQNs disconnected, then nvme-cli's autoconnect rule override
and unit put back; then the lane mode's teardown stops the rest, the
`dnv_tgt` last, checks the residue, gives the hugepage pool back and fetches
every log into `integtest/bin/`. The override of nvme-cli's autoconnect rule,
which every stafd writes at its start and removes at its stop, is recorded
once before the first stafd of a run, outside the run folder, and put back
after the last stafd stops; a run killed before that leaves the record to the
next run's start or to a cleanup-only run, which put it back. A cleanup-only
run does the teardown alone. A run that SIGTERM, SIGINT or SIGHUP stops
before its exit handler exits non-zero and logs no PASS; the handler's
removals are best effort, as a signal while they run, a dead terminal or tee
or a full disk can end them early; after a stopped or failed run, run the
suite's `--cleanup-only`, as the runner does after a failed run
(`e2e_integtest.md` E2E6). Cleanup touches only what is the suite's: its
processes by pid file or by the suite's mark, its kernel controllers by host
NQN, never every controller and never a module, and its own run folder; it
leaves nvme-stas installed and the lane's own nvme-stas units as they run.

**The driver, `cdcctl`.** `cdcctl` is the etcd driver that plays the
gateway and the worker for `CdcEntry` keys only: it formats the keys
through `model`, marshals `pb.CdcEntry`, and puts, deletes, wipes and lists
the prefix. It also applies a batch of puts and deletes as one
transaction, refused as a whole when any of its lines would be: the
instances apply the events of one transaction back to back, so a host the
batch moves gets an AEN or two for the batch rather than about one per
entry, which is what keeps a case that writes many entries for many
daemons on one kernel from spending its run in their AEN handling,
every daemon there reacting to every AEN the others receive. `dnv-cdc`
reads only those keys and never a `ClusterConf`, so
the suite fabricates its cluster ids and writes no other key, and the
pipeline that builds real entries stays out of this suite. It runs on the
lane as the ssh user against the suite's etcd on the control-plane role's
address, a batch read on its standard input from the run folder, prints its
result on stdout, and leaves its `etcdutil` records on stderr under the
stage's trace id; it keeps the transport list in the order it is given,
since that order is DS5's tr-conf index.

**The stand-in target.** The target is built by RPCs to the target role's
`dnv_tgt`: for each test subsystem a `bdev_null` bdev under the
subsystem's uuid, the subsystem, its namespace and its listeners; the stas
case's re-point adds the new listener first and removes the old one last,
and a listener's removal ends that listener's connections; the ending
deletes the subsystems and the bdevs. Simulated controller-node namespaces
are `bdev_null` bdevs — no image files; reads return whatever the transport's
buffer holds and writes vanish — because discovery correctness needs
connectable targets, not durable data. Every test subsystem admits any host,
deliberately: if `dnv-cdc` ever leaked an entry to the wrong host, the
resulting connect would succeed and the wrong-device assertion would catch
it, instead of the target's host list masking the leak.

**The lane helper.** The lane helper, cdc_lane.sh, generated by
`cdc_test.sh` into the run folder and run there as root, carries what the
hosts' side needs: the suite's controllers read from sysfs, by the suite's
host NQN prefix; the scoped wipes, by host NQN or by a prefix that must be
the suite's; a namespace's block device by its uuid; the mask of nvme-cli's
autoconnect unit, which would otherwise connect on the very AEN the lowlevel
case measures, so it is masked for every case and setup checks the mask
rather than trusting it; the record of the autoconnect rule's override; the
nvme-stas folders of an identity and of each copy, each daemon's
configuration with every cdc endpoint, no mDNS, connect every entry and
disconnect only the connections nvme-stas made or took over once their entry
vanishes; the waits for the daemons' buses and the copies' reads over them;
the manyhosts case's record of the lane's state; the flood's bookkeeping;
and the crash scan's sample logs. The wipes disconnect only the suite's
controllers; while nvme-stas runs, the reset leaves the discovery
controllers to it, because stafd connects one taken down behind its back
again only at its next retry, most often a minute later, and the identity
misses that cdc's AENs until then (read in the nvme-stas 2.4.1 source: on a
removal, its controller object restarts the connect retry timer, whose
period is 60 seconds unless a 3-second fast retry last set it). The flood,
the outage's write loop, the uevent captures, the buses and the nvme-stas
daemons are processes of the identity's role, started by its launcher and
stopped by their pid files, so that the lane mode's teardown finds every
one. Everything the suite is lives in the script and the driver.

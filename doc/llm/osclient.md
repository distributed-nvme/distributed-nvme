# osclient.md — OS client

This document owns the one path every dnv binary takes to the operating
system: the `OsClient` interface for OS commands, for directory listings,
for modification-time reads, for device-number reads, for exclusive
opens, for a TCP connect that tests whether an address answers, for
a TCP bind that tests whether the machine holds an address and for
file, protobuf and direct block IO, its production implementation
`LimitedOsClient` with its concurrency limit, its command timeouts and kill
rule, the guarantees of each operation (a listing's names, all of them in
byte order or none; the time of the path itself, never of what a link names;
the number of the block device a path leads to, links followed;
the dial's timeout told from a refusal; the atomic replace and
fsync of a file write; the exact-length direct read of a block),
the exported raw helper behind its direct read, and what emitting the record
of each operation requires. It leans on `log.md` for the helpers it reuses
(`PbToLogValue`, `TruncForLog`, `LogStrDataLimit`, `ReadLevel`,
`LogEnabled`), for its rules on log levels, records, typed attributes and
ctx propagation, and for the names and attributes of the records (`log.md`,
OS commands and file IO); on `architecture.md`, Common agent rules, for the
command timeouts and the local-store write protocol this client makes
automatic; and on `dnagent.md` for the agents' calls (OS
calls — `oswrap.go`, `disk.go`).

## Scope and placement

* Files: `common/osclient.go` (the interface, `LimitedOsClient` and the
  exported raw block helper `ReadBlockDirectAt` of "Exported raw helpers")
  and
  `common/osclient_fake.go` (the test double). Package `common`, alongside
  `constants.go` and `name_fmt.go` (the `Local*Path` files that go through
  `ReadProto` and `WriteProto`).
* Consumers: `dnv-agent`, whose data-plane work goes to its node's `dnv_tgt`
  and not through this client, uses it for the node's own files and tools,
  through package `agent` (`dnagent.md`, OS calls — `oswrap.go`, `disk.go`):
  both roles for the local store — the listing of its directory,
  the `Local*Path` protobuf state files and the removal of files by `rm`
  (`dnagent.md` SH4 to SH7) — and for the host-name and kernel release reads
  (`dnagent.md` SH34, CM4); the dn role for its disk's size, a block
  device's by its device number and two sysfs reads, an image file's by
  `stat` (`dnagent.md` DN26, DN28), for a block device's volatile write
  cache (`dnagent.md` DN51), and, in the test build, for the read of
  its wrap file (`dnagent.md` DN49); the cn role for its dials of the disk
  nodes' listeners (`cnagent.md` CN10) and for the `ss` commands that
  reset its node's connections to a clone's source (`cnagent.md` CN53); and the
  node check and the gather for their reads, the local store's modification
  times among them, their commands, the node check's bind test of a
  controller node's leg source address and the archive's write (`dnagent.md`
  CM5, CM6). And `dnv-csi`'s node plugin, for its nvme-cli, blkid,
  blockdev, filesystem maker and mount commands, its sysfs and mount table
  reads, its read of a volume's device link, the empty file it makes as a
  block volume's mount target, its direct read of a volume's start before
  a format (`csi.md`, The node plugin, CSI17), its exclusive open of a
  volume's device before it drops the volume's paths (`csi.md` CSI16) and
  its write of a path's ctrl_loss_tmo in sysfs (`csi.md` CSI14). **All** OS
  command execution, directory listing, modification-time read,
  device-number read, exclusive open of a block device made to test whether
  anything holds it (OpenExclusive), TCP connect made to test whether an
  address answers (DialTcp), TCP bind made to test whether the machine
  holds an address (BindTcp) and disk file IO in production code goes
  through an `OsClient` — never call `os/exec` or
  `os.ReadFile`/`os.WriteFile`, and never read a directory, stat a path,
  make such a test open, open such a connection or make such a bind
  directly outside this file. This is what makes the logging rules of
  `log.md` R8 (its first, second, fifth to eighth, tenth and eleventh
  items) enforceable and makes every consumer unit-testable via
  `FakeOsClient`. The package-level helper `ReadBlockDirectAt` is the body
  of `ReadBlockDirect` (Exported raw helpers); no production code outside
  `common` calls it. Test fixtures that spawn a
  helper process for their own package (the etcd fixtures that start a real
  etcd binary, and the tests that re-run the test binary itself) are outside
  the rule, not exceptions to it: no production code path spawns them, so
  routing them through an `OsClient` would buy neither the logging nor the
  `FakeOsClient` testability the rule exists for. The connections of the
  gRPC clients and servers (`grpc.md`), of the etcd clients and of the
  agents' `dnv_tgt` client (`dataplane.md`, The client) are outside the rule
  too, not exceptions to it: they carry dnv's own calls, whose rules are
  `grpc.md`'s, `dnv-worker.md` EU1's and `dataplane.md`'s, and are no OS
  work.
* Dependencies: the semaphore and protobuf modules of `dependencies.md`,
  Direct dependencies; the command's `Cancel` and `WaitDelay` fields come
  with the Go version `go.mod` pins.

## Interface

`OsClient` is the contract every consumer compiles against and every
implementation — `LimitedOsClient` in production, `FakeOsClient` in tests —
satisfies; `common/osclient.go` holds the signatures, which are fixed, and
the method set is exactly the following, each taking the caller's ctx:

* `RunCommand` executes an OS binary with its command-line arguments and an
  optional stdin payload (empty when none) and returns the captured stdout
  and stderr separately, the exit code (zero on success, non-zero for an
  error exit, -1 when the process never reported) and an error that is
  non-nil for a non-zero exit or an execution failure.
* `ReadFile` loads the whole file at a path into memory as a string; the
  error is non-nil when the ctx is cancelled, the file is missing or the IO
  fails.
* `ReadDir` lists the directory at a path in the caller's own process and
  returns every name in it but "." and "..", untrimmed, names that start
  with a dot included, sorted in byte order (the order `ls` prints in the C
  locale); it opens no entry. A missing directory is an error wrapping
  `fs.ErrNotExist`; any other failure — a path that is not a directory, a
  read that fails part-way through — is an error, with no names.
* `ReadMtime` reads the modification time of the path itself in the
  caller's own process, following no symbolic link, and returns that time
  and nothing else. A missing path is an error wrapping `fs.ErrNotExist`;
  any other failure is an error, with the zero time.
* `ReadDevNo` reads the number of the block device at a path in the
  caller's own process, following symbolic links, and returns it as
  "major:minor" and nothing else. A missing path is an error wrapping
  `fs.ErrNotExist`; a path that is not a block device, and any other
  failure, is an error, with an empty number.
* `WriteFile` creates or overwrites a file with string data under the
  default file permissions, by atomic replace.
* `WriteFileDirect` writes string data straight into the existing file at a
  path — no temp file, no rename, no create — and exists only for kernel
  virtual filesystems.
* `ReadBlockDirect` reads exactly the requested length at a byte offset of
  a block device with O_DIRECT in the caller's own process; offset and
  length must be multiples of the alignment `ReadBlockDirectAt` checks and
  the length not zero; a short read is an error (ReadBlockDirect).
* `OpenExclusive` opens a block device for exclusive use in the caller's own
  process and closes it at once; the kernel refuses it while any mount of
  the device is left or another exclusive opener holds it
  (OpenExclusive).
* `DialTcp` opens one TCP connection to an address ("host:port") in the
  caller's own process, waits at most the caller's timeout for the peer,
  closes the connection at once and sends no byte; a nil error means the
  peer completed the TCP handshake. An address that did not answer within
  the timeout, while the ctx was still live, is an error wrapping
  `ErrDialTimeout` that names the address; a dial the ctx ended wraps the
  ctx's error and not `ErrDialTimeout`; a refusal wraps
  `syscall.ECONNREFUSED`, and it and every other failure do not wrap
  `ErrDialTimeout` (DialTcp).
* `BindTcp` opens a TCP socket in the caller's own process, binds it to an
  IP literal with the port left to the kernel and closes it at once; the
  socket never listens and never connects. The kernel refuses an address
  the machine does not hold with an error that wraps
  `syscall.EADDRNOTAVAIL`; a host that is no IP literal is refused before
  any system call (BindTcp).
* `ReadProto` reads a protobuf binary file and deserializes it into a
  non-nil target message.
* `WriteProto` serializes a message to wire binary and writes it with the
  same atomic replace as `WriteFile`.

## `LimitedOsClient` — normative behavior

### Construction and concurrency limit

* `NewLimitedOsClient` takes the limit; a limit of zero or less means "use
  `DefaultOsClientLimit`", the default cap on in-flight operations
  (commands, directory listings, modification-time reads, device-number
  reads, exclusive opens, dials, binds, file IO and proto IO combined) that
  `constants.go` holds. Its reason: a process can fan out many commands,
  listings and state-file writes at once, and the default bounds fork and
  disk pressure while leaving ample parallelism.
* The limit caps the **sum of in-flight calls across all interface
  methods**. It does not cover the package-level raw helper called
  directly (Exported raw helpers): such a call holds no slot. One weighted semaphore
  (`semaphore.NewWeighted`) carries the limit. Every public method first
  acquires one unit (blocking, ctx-aware: a cancelled or expired ctx returns
  the ctx error without performing the operation and without logging an
  operation record) and releases it when it returns.
* `LimitedOsClient` is safe for concurrent use. Besides the semaphore it
  holds one value, the dial source (`SetDialSource`, DialTcp), which a
  process sets once, before it shares the client. One instance per process
  is the expected usage, but for the CSI node plugin, which holds two, one
  for each side of its work (`csi.md`, The node plugin).

### RunCommand

* The command runs through `exec.CommandContext`; the stdin payload is
  attached only when it is non-empty; stdout and stderr are captured into
  separate buffers. A name no binary answers to by PATH never starts: its
  error wraps `ErrCommandNotFound`, with exit code -1, so a caller tells a
  tool that is not installed from one that failed without reading text
  (the gather's read of an agent log by a tool the node may lack,
  `dnagent.md` CM6).
* The command runs in the C locale: it gets the process's own environment
  with `LC_ALL` set to the C locale on top, which overrides whatever locale
  the process was started with. Reason: callers read the tools' output
  (the node plugin parses nvme-cli's and blkid's), and under a translated
  locale its words change, so a reading built on them goes wrong
  silently.
* Timeout and kill semantics (implements the command timeouts of
  `architecture.md`, Common agent rules): the **caller** owns the deadline —
  agents wrap the ctx with the `CmdSoftTimeout` deadline (`agent.CmdCtx`;
  `dnagent.md` SH15) before calling, and the CSI node plugin does the same
  for its connects and discovery reads, never for a disconnect (`csi.md`
  CSI14). `LimitedOsClient` adds no deadline of
  its own, but configures:
  * SIGTERM when the ctx fires (the soft timeout), through the command's
    `Cancel`;
  * a `WaitDelay` of the difference between `CmdHardTimeout` and
    `CmdSoftTimeout` — if the process ignores SIGTERM, it is SIGKILLed after
    this grace, i.e. at the hard timeout relative to the soft one.
    `WaitDelay` also prevents the wait from hanging on inherited pipes.
  * Neither signal bounds a child blocked in an uninterruptible kernel wait.
    Both are delivered, but the child exits only when the kernel returns,
    and the wait reaps it before anything else: the call returns, and gives
    back the semaphore slot it holds, only then. An `nvme disconnect` whose
    target vanishes mid-delete waits out the kernel's admin timeout this
    way.
* Exit-code mapping: a nil error → 0; an `exec.ExitError` → its exit code
  (a signal-killed process reports -1 here, with a non-nil error —
  acceptable); any other error (start failure, ctx cancelled before start)
  → -1. The semaphore refusal of "Construction and concurrency limit"
  returns -1 with the ctx error as well, and logs no record, because no
  command ran.
* The error is returned exactly as produced (non-nil for a non-zero exit,
  signal death, start failure, or ctx cancellation). stderr is not wrapped
  into the error; the caller already receives stderr separately.
* **"Did not answer" is not "absent".** The mapping above yields exactly two
  classes of outcome, and every caller keeps them apart:
  * an exit code above zero, always with a non-nil error — the tool RAN and
    answered. For a probe that answer is "no": the device is not there,
    the directory is not there.
  * an exit code of -1 with a non-nil error — the process never reported:
    SIGTERMed at the caller's soft timeout, SIGKILLed at the hard one,
    failed to start, ctx cancelled, or refused a semaphore slot. The caller
    learned NOTHING about the object. (A child in an uninterruptible kernel
    wait comes back this way only when the kernel lets it go, however long
    after the hard timeout that is.)

  A killed command may still have completed in the kernel — the ioctl or
  the sysfs write runs to the end regardless of the signal that hit the
  process waiting on it — so neither "it happened" nor "it did not" follows
  from the kill, and only a fresh probe afterwards can say which it was.
  Reading the second class as the first makes an object that is there read
  as gone, and a removal or a reuse decided on that reading takes what is
  still in use. The agents' `Cmd` keeps the two apart (`CmdError` carries
  the exit status; `dnagent.md`, OS calls — `oswrap.go`, `disk.go`), and
  so does every in-process read of this client: only
  `fs.ErrNotExist` is "absent", every other error propagates, which is
  what keeps a stalled sysfs read (the size reads of `Cmd.DiskSizes`, the
  node plugin's sysfs reads) from making a live object read as an absent
  one.

### ReadFile / WriteFile / WriteFileDirect

* Each checks the ctx error after acquiring the semaphore and returns it if
  non-nil. That is the call's last cancellation point: the IO itself is not
  cancelable. For plain file IO on local disks this best-effort cancellation
  is sufficient; a sysfs access the kernel holds returns only
  when the kernel does, however far past the caller's deadline
  (`dnagent.md` SH13, SH15).
* `ReadFile` reads the whole file (`os.ReadFile`) and returns it as a
  string.
* `WriteFile` is an **atomic replace**: write to a temp file in the same
  directory, sync it, close it, set the default file permissions, then
  rename it onto the path, then open the directory and sync it. The temp
  file is named after the target with `AtomicWriteTmpInfix` and a random
  suffix, and every failure path removes it, the removal's own error aside,
  so what leaves one behind is a removal that fails, a process that dies
  between creating it and the rename, or a machine crash that undoes a
  rename (below) or a removal not yet durable; the agents' local store
  never reads such a leftover and deletes it at startup (`dnagent.md` SH6).
  The rename is a change to the directory, so until the directory is
  fsynced a crash can undo it — bring the old file back or, for a first
  write, leave none — however durable the temp file's own sync made the
  bytes; a failed directory sync therefore fails the write, although the
  rename has already happened: readers see the new file at the path, and
  only whether it survives a crash is unknown. This makes the agents'
  local-store requirement ("temp file in the same dir, fsync, rename, fsync
  the dir"; `architecture.md`, Common agent rules) automatic for every
  state file, and is the right default for every regular-file write.
* `WriteFileDirect` is a plain in-place write of an existing file
  (`writeExisting`): it opens the file write-only and truncated, never with
  the create flag, and overwrites it in place, with no temp file, no fsync
  and no rename; a missing file is an error wrapping `fs.ErrNotExist`, and
  nothing is made. Reason: sysfs has no create operation, so a create only
  ever worked on a path that left it for a real file system, where it made a
  file at a path a request's name chose. It exists for kernel virtual
  filesystems (the node plugin's write of a path's ctrl_loss_tmo in sysfs,
  `csi.md` CSI14), where the atomic replace is impossible: none lets a file
  be created, so `WriteFile` can never succeed there. Use it **only** for
  such attribute writes; the agents' local-store state files keep using
  `WriteFile`/`WriteProto` (`dnagent.md` SH4).

### ReadDir

* `ReadDir` lists a directory in the caller's own process; no child process
  runs. Reason: a process lists many sysfs directories in one read, and
  starting a process for each listing costs far more than the listing
  itself; and its error tells a directory that is not there from a listing
  that failed, which the exit status of `ls` does not. The agents list
  their local store this way (`dnagent.md` SH6), and the node plugin
  sysfs.
* Like `ReadFile`, it holds one semaphore slot and checks the ctx error after
  acquiring it. That is its last cancellation point: the listing itself is
  not cancelable, and one the kernel holds returns only when the kernel does
  (`dnagent.md` SH13).
* A path that is not a directory fails at the open and never waits on what
  sits there, a FIFO included, which a plain open would wait on until a
  writer comes. A symlink to a directory lists that directory: each entry of
  a sysfs class or block directory is such a link.
* It reads the names alone: it opens and stats no entry.
* It returns every name but "." and "..", untrimmed, names that start with a
  dot included, which `ls` leaves out. dnv makes no such name in a directory
  it lists, the local store keeps only the names of its kinds (`dnagent.md`
  SH6), and sysfs holds none where dnv lists; a name the listing hides
  would be an entry no caller sees. The names are sorted in byte order, the
  order `ls` prints in the C locale. The order is fixed because callers
  take the first match.
* A missing directory is absent: the error wraps `fs.ErrNotExist`. Every
  other failure — a path that is not a directory, a read that fails part-way
  through — is an error that comes with no names, and the caller reads it as
  a listing that did not answer (RunCommand). Reason: a part of a listing
  read as the whole would make a present entry read as absent.

### ReadMtime

* `ReadMtime` reads a path's modification time in the caller's own process;
  no child process runs. The gather reads the times of the local store's
  files this way (`dnagent.md` CM6).
* It returns the time and nothing else. Reason: its callers need the time,
  or only whether the path is there, and a general stat would add surface
  no caller needs.
* Like `ReadDir`, it holds one semaphore slot and checks the ctx error after
  acquiring it. That is its last cancellation point: the read itself is not
  cancelable, and one the kernel holds returns only when the kernel does
  (`dnagent.md` SH13).
* It reads the path itself and follows no symbolic link, as `stat` without
  its follow flag does: a link answers its own time, one that leads nowhere
  included. Reading a directory's time looks up none of its entries.
* The time is the file system's own, to the precision it keeps; nothing
  rounds it.
* A missing path is absent: the error wraps `fs.ErrNotExist`, whether the
  path or a directory on it is missing. Every other failure — a path that
  runs through a file, an I/O error — is an error that comes with the zero
  time, and the caller reads it as a read that did not answer (RunCommand).
  Reason: the split is the one every other read of this client keeps, so a
  failed read is never taken for a path that is gone.

### ReadDevNo

* `ReadDevNo` reads the number of a block device in the caller's own
  process; no child process runs. An agent reads a disk's number this way,
  to read the disk's size, logical block size and volatile write cache
  from sysfs, which names each block device by its number
  (`Cmd.DiskSizes`, `Cmd.WriteCache`; `dnagent.md`, OS calls —
  `oswrap.go`, `disk.go`).
* It returns the number and nothing else, as "major:minor", the form sysfs
  prints. Reason: the sysfs reads use the number to find the device's
  directory in sysfs — the node plugin calls it too, to test that a block
  device is there, and drops the number (Scope and placement) — and a
  general stat would add surface no caller needs.
* Like `ReadMtime`, it holds one semaphore slot and checks the ctx error
  after acquiring it. That is its last cancellation point: the read itself
  is not cancelable, and one the kernel holds returns only when the kernel
  does (`dnagent.md` SH13).
* It follows symbolic links, as `lsblk` does: the names under
  "/dev/disk" by which a disk is often given are links to its node. It
  reads the node's own device number and opens nothing, so it waits on no
  device.
* A missing path is absent: the error wraps `fs.ErrNotExist`, whether the
  path, a directory on it or the end of a link is missing. A path that is
  not a block device — a plain file, a directory, a character device — is
  an error that does not, and so is every other failure; each comes with
  an empty number. Reason: a path that is there but is no block device is
  not a device that is gone, and the split is the one every other read of
  this client keeps.

### ReadProto / WriteProto

* `ReadProto` reads the file bytes, then unmarshals them into the target
  through `UnmarshalProto`, whose error wraps `ErrProtoDecode`: a caller
  tells bytes that were read and do not decode from a read that failed, as
  the agents' start does (`dnagent.md` SH6). The store's test fake decodes
  through `UnmarshalProto` too; the shared `FakeOsClient` decodes nothing
  unless a test gives it a `ReadProtoFn`.
* `WriteProto` marshals the message (`proto.Marshal`), then does the same
  atomic replace as `WriteFile`.
* These are the methods the agents use for the `Local*Path` files
  (`architecture.md`, Agent local-store paths and Common agent rules): per
  object, the last `Syncup*Request` saved for it — `dnagent.md` SH5 says
  when — and the received `PushCloneBitmapRequest` chunks; `WriteProto` also
  writes the store's test file (`dnagent.md` SH35).

### ReadBlockDirect

How the CSI node plugin reads a volume's start before it formats it
(`csi.md` CSI17): bytes another writer puts on the device with IO of its
own, past any page cache, so a buffered read could answer an old copy from
the page cache; the bytes it judges are the device's own now.

* It takes one semaphore slot, checks the ctx error after acquiring it,
  and runs the body of the helper `ReadBlockDirectAt`: the alignment check
  before the open, an O_RDONLY, O_DIRECT and O_CLOEXEC open, one pread into
  an aligned buffer, a short read an error, the close.
* It cannot be cut off once the pread has started: it waits for as long as
  the device holds the IO, and holds its slot until then, as a command whose
  child sits in an uninterruptible kernel wait does (RunCommand). The node
  plugin's read of a volume's start waits this way when every path of the
  volume goes between blkid and the read: its paths reconnect without end,
  so the IO waits (`csi.md` CSI14), and the read holds that stage and its
  slot until a path returns.
* One `os read block direct` record covers the call, with `path`, `offset`
  and `length` — **never** `data` (`log.md`, OS commands and file IO).

### OpenExclusive

How the CSI node plugin learns that nothing holds a volume's device before
it drops the volume's paths (`csi.md` CSI16): an open with `O_EXCL` in the
caller's own process, which the kernel refuses with EBUSY while a file
system mounted from the device, in any mount namespace, or another
exclusive opener holds it, an unmount still writing its file system's data
among them, and which plain opens do not stop.

* It takes one semaphore slot, checks the ctx error after acquiring it,
  opens the path read-only with `O_EXCL`, reads nothing and closes it at
  once, then gives the slot back. The open sends no IO of its own, but the
  call can still wait, and the ctx bounds none of it: the open waits behind
  another opener that holds the disk's open lock while it waits, and the
  close of the last opener writes the device's dirty page cache back, which
  a raw block volume can have, and which waits while no path serves.
* A refusal returns the open's error, which wraps `syscall.EBUSY`; a
  missing path one that wraps `fs.ErrNotExist`.
* One `os open exclusive` record covers the call (`log.md`, OS commands and
  file IO).

### DialTcp

How an agent tests whether a listener answers: a TCP connect in the
agent's own process, bounded by the caller's timeout.

* It takes one semaphore slot, checks the ctx error after acquiring it
  (a ctx that ended before the slot, or right after, dials nothing and
  logs nothing), and holds the slot until it returns, so a dial to an
  address that does not answer holds it for up to its timeout. Callers
  therefore bound how many dials they run at once and dial an address once
  per read.
* A dial is bounded by its own timeout and by its ctx for its whole length,
  unlike the other in-process calls, whose ctx is checked once, after the
  slot (`dnagent.md` SH15).
* A connection that opened is closed at once with a plain close, a FIN: no
  byte is sent, no linger option is set and nothing holds the connection
  open. Reason: an SPDK target logs nothing above its debug level for a
  connection that opens and closes with no byte, while a reset before the
  target has read the connection's addresses is an error line there.
* A dial that succeeds proves the listener's TCP reach: not the host's
  admission, and not an NVMe-oF Connect.
* A dial that the timeout ended, while the caller's ctx was still live, is
  an error wrapping `ErrDialTimeout` that names the address: the one
  outcome its caller decides by, told apart without reading the error's
  text. A dial the ctx ended returns an error that wraps the ctx's and not
  `ErrDialTimeout`, so a caller that went away never reads an address as
  dead. A refusal, and every other failure, comes back as the dialer gave
  it.
* The dial source. A client given one by `SetDialSource` (an IPv4 or IPv6
  literal; the empty text clears it) binds the dial's local address to it
  when the destination's host is an IP literal of the source's address
  family, and the kernel picks the local port; a destination of the other
  family, or one that is no IP literal, binds nothing, and so does a client
  with no source. `SetDialSource` refuses a value that is no IP literal, or
  the unspecified address, and keeps the earlier source; `DialSource`
  answers the source in its canonical text. The cn agent's process sets it
  from its leg source address (`cnagent.md` CN-CM2).
* One `os dial` record covers the call (`log.md`, OS commands and file
  IO), at Debug when the connection opened and at Info otherwise.

### BindTcp

How the node check learns whether the machine holds a controller node's
leg source address (`dnagent.md` CM5): a bind in the checker's own process,
which the kernel refuses for an address no interface of the machine
carries.

* It takes one semaphore slot, checks the ctx error after acquiring it,
  and gives the slot back when it returns.
* A host that `net.ParseIP` does not parse is refused with no system call.
  Else it opens a TCP socket of the address's family, close-on-exec, binds
  it to the address with port 0, so the kernel picks a port, and closes
  it. The socket never listens and never connects: no packet leaves, and
  nothing is left on the node.
* A refused bind returns an error that wraps the bind's errno: an address
  the machine does not hold is `syscall.EADDRNOTAVAIL`. A machine that
  allows binds to addresses it does not hold (the kernel's non-local bind
  setting) grants every bind, and the call says what the kernel said.
* One `os bind` record covers the call (`log.md`, OS commands and file
  IO), at Debug when the bind was granted and at Info otherwise.

### Exported raw helpers

The raw body of the direct read is exported from `common/osclient.go` as a
plain package-level function. It takes no ctx, acquires **no** semaphore
slot, and logs **nothing**:

* `ReadBlockDirectAt` preads exactly the requested length at a byte offset
  with O_RDONLY, O_DIRECT and O_CLOEXEC into an aligned bounce buffer,
  copies the bytes out, then closes. Offset and length MUST be multiples of
  its alignment, a size every device dnv touches accepts for O_DIRECT, and
  the length must not be zero — checked **before** the open, so a
  misaligned caller never touches the device. A short read is an error. A
  fresh close-on-exec fd per call: no command started while the read blocks
  inherits it.

`LimitedOsClient.ReadBlockDirect` wraps `ReadBlockDirectAt` with the
semaphore and the `os read block direct` record (ReadBlockDirect). No
production code outside `common` calls the helper. A caller that did would
have to log its own record under the payload rule of ReadBlockDirect
(`path`, `offset` and `length` only, never `data`), and would hold no slot
while its IO blocks: a read through a device whose IO waits without limit
sits in an uninterruptible wait that cancelling its ctx does not end.

### Logging

One record per call, emitted on completion, under the `msg` strings and
attributes `log.md` owns (R8, and OS commands and file IO: each `OsClient`
method emits the "os …" record assigned to it there, and `error` is appended
only when the error is non-nil), at the log level `log.md` R9 gives. Debug:
a read that succeeded, and an `OpenExclusive` that was granted, an answer
its caller decides by though it reads nothing, a dial that connected and a
bind that was granted; a `ReadFile`, `ReadProto`, `ReadMtime`,
`ReadDevNo`, `ReadDir` or `OpenExclusive` that found its path
absent (`pathReadLevel`), an error wrapping
`fs.ErrNotExist` that its callers decide by (Interface); a `ReadDevNo` that
found no block device at its path (`devNoLevel`), by which the CSI node
plugin tells a block volume from a mounted filesystem on every stats call;
and a command of the read list (`commandReadsOnly`) that succeeded. Info:
every other outcome, a block read that finds its device absent among them,
and every write. A call that can log at Debug — a read, a listing, an
exclusive open, a dial, a bind or a command — works out its log level
first and builds the record's attributes only when the process logs that
log level, so a dropped read pays no `TruncForLog` or `PbToLogValue`; a
write is always at Info and builds its record as it logs it (`log.md` R9).
`ReadProto` and `WriteProto` log the decoded message through `PbToLogValue`
rather than the file bytes (`log.md` R11).

Notes:

* Command stdin, stdout and stderr, and every name of a directory listing,
  are logged in full, and `TruncForLog` cuts file string data only
  (`log.md`, R8, R11 and OS commands and file IO).
* `PbToLogValue` already reduces embedded `bytes` fields (the `bitmap` of a
  persisted `PushCloneBitmapRequest`, for one) to a byte count, so large
  payloads never reach the log.
* A semaphore-acquire failure (ctx cancelled while waiting) logs nothing —
  the operation never happened.

## Test double — `common/osclient_fake.go`

`FakeOsClient` is the configurable `OsClient` test double: a function field
per interface method, of which a test sets only the ones it needs; an unset
field succeeds with zero values. An unset listing field answers an empty
listing, never a missing directory, so a test that expects a listing to fail
or its directory to be missing sets that field and checks that it ran. An
unset mtime-read field is the exception: it fails, with an error that
does not wrap `fs.ErrNotExist`. Reason: the zero time reads as older than
any age a caller judges by, and a "not exist" default would pass every path
over as gone, so a test that reads times says what they are. It is
exported — not a `_test.go` file — so tests in other packages can reuse it.
Its field for the direct read serves `ReadBlockDirect` alone: the raw
helper is not on the interface, so this double cannot stand in for it. An
unset `DialTcpFn` succeeds: the address answers. `FakeDialer` is a
programmable dial for a test that dials several addresses: it answers each
address with the outcome the test set (`DialAnswers`, `DialRefused`,
`DialTimesOut`), or a default, in the error shapes of `LimitedOsClient`,
records every call (`Calls`, `Count`, `Reset`), opens no socket and never
waits; its `Dial` has the signature of `DialTcpFn`, and a test that runs a
real `LimitedOsClient` overrides its `DialTcp` with it. An unset
`BindTcpFn` succeeds: the machine holds the address.

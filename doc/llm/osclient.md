# osclient.md — OS client

This document owns the one path every dnv binary takes to the operating
system: the `OsClient` interface for OS commands, for detached children, for
directory listings, for modification-time reads, for device-number reads, for
discards, for TCP dials and for file, protobuf and raw block IO, its
production implementation `LimitedOsClient` with its concurrency limit, its
command timeouts and kill rule, the guarantees of each operation (a listing's
names, all of them in byte order or none; the time of the path itself, never
of what a link names; the number of the block device a path leads to, links
followed; the dial's timeout told from a refusal; the atomic replace and fsync
of a file write; the exact-length read and fsynced write of a block), the
exported raw helpers and the probe-IO carve-out that is the one sanctioned
bypass, and what emitting the record of each operation requires. It leans on
`log.md` for the helpers it reuses (`PbToLogValue`, `TruncForLog`,
`LogStrDataLimit`, `ReadLevel`, `LogEnabled`), for its rules on log levels,
records, typed attributes and ctx propagation, and for the names and
attributes of the records (`log.md`, OS commands and file IO); on
`architecture.md`, Common validation, for the command timeouts, and Common
agent rules for the local-store write protocol this client makes automatic;
and on `dnagent.md` and `cnagent.md` for the wrappers and probers that call
it.

## Scope and placement

* Files: `common/osclient.go` (the interface, `LimitedOsClient` and the
  exported raw block helpers `WriteBlockAt` and `ReadBlockDirectAt` of
  "Exported raw helpers and the probe-IO carve-out") and
  `common/osclient_fake.go` (the test double). Package `common`, alongside
  `constants.go` and `name_fmt.go` (the `Local*Path` files that go through
  `ReadProto` and `WriteProto`).
* Consumers: `dnv-agent` in both roles, for its dmsetup, mdadm, nvme and
  nvmet-configfs work, for its listings of sysfs and of its local store,
  for the dn's read of an nvmet subsystem directory's age, for both roles'
  read of whether their nvmet port's directory is there, for the dn's read
  of its disk's device number, for both roles' reads of a device's number
  for an inspect call's block counters (`cnagent.md` CN23, `dnagent.md`
  DN16), for both roles' discards on a dm-clone and the cn sweep's discard
  of a thin volume whose id it deletes (`cnagent.md` CN14), for the cn's
  direct read of an md member's superblock area, for the cn's dial of a
  side's or a clone source's address before a connect (`cnagent.md` CN10),
  for its node check's reads and the md replay's commands and block reads
  and writes (`dnagent.md` CM5), for its gather's reads, the detached
  children among them, and the archive's write (`dnagent.md` CM6), and for
  persisting the `Local*Path` protobuf state files; and `dnv-csi`'s node
  plugin, for its nvme-cli, blkid, filesystem maker and mount commands, its
  sysfs and mount table reads, its read of a volume's device link, its
  direct read of a volume's start before a format (`csi.md`, The node
  plugin, CSI17), its exclusive open of a volume's device before it drops
  the volume's paths (`csi.md` CSI16) and its write of a path's
  ctrl_loss_tmo in sysfs (`csi.md` CSI14). **All** OS command execution, detached
  child start, directory listing, modification-time read, device-number
  read, discard, TCP connect made to test whether an address answers
  (DialTcp), exclusive open of a block device made to test whether anything
  holds it (OpenExclusive), NVMe Identify sent to a controller
  (NvmeNsWriteCache) and disk file IO in production code goes through
  an `OsClient` — never call `os/exec` or `os.ReadFile`/`os.WriteFile`, and
  never read a directory, stat a path, make such a test connect or such a
  test open, directly outside this file. This is what makes the logging
  rules of `log.md` R8 (its first, second, fifth, sixth, seventh, eighth,
  ninth, tenth, eleventh and twelfth items) enforceable
  and makes every consumer unit-testable via `FakeOsClient`. There is
  exactly **one** sanctioned exception in production code, recorded under
  "Exported raw helpers and the probe-IO carve-out": the CN11 leg-health
  probers call the package-level helpers `WriteBlockAt` /
  `ReadBlockDirectAt` directly — outside the semaphore, never under a lock
  — and log their own records. Test fixtures that spawn a helper process
  for their own package (the etcd fixtures that start a real etcd binary,
  and the tests that re-run the test binary itself) are outside the rule,
  not exceptions to it: no production code path spawns them, so routing
  them through an `OsClient` would buy neither the logging nor the
  `FakeOsClient` testability the rule exists for. The connections of the
  gRPC clients and servers (`grpc.md`) and of the etcd clients are outside
  the rule too, not exceptions to it: they carry dnv's own calls, whose
  rules are `grpc.md`'s and `dnv-worker.md` EU1's, and are no OS work.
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
* `ReadBlock` reads exactly the requested length at a byte offset of a block
  device (or regular file); a short read is an error; buffered IO, fit
  only for regions no dm table references; no agent calls it (below).
* `ReadBlockDirect` reads exactly the requested length at a byte offset of
  a block device with O_DIRECT in the caller's own process; offset and
  length must be multiples of the alignment `LegHealthBlockSize` names and
  the length not zero; a short read is an error (ReadBlockDirect).
* `WriteBlock` writes data at a byte offset and fsyncs the file descriptor
  before returning.
* `DiscardRanges` discards byte ranges of a block device in the caller's own
  process, one open, not exclusive, and one BLKDISCARD per range, and returns how
  many it discarded and the first error (DiscardRanges).
* `OpenExclusive` opens a block device for exclusive use in the caller's own
  process and closes it at once; the kernel refuses it while any mount of
  the device is left or another exclusive opener holds it
  (OpenExclusive).
* `NvmeNsWriteCache` asks an NVMe controller, by its character device,
  whether it reports a volatile write cache for one namespace now, in the
  caller's own process (NvmeNsWriteCache).
* `DialTcp` opens a TCP connection to an address in the caller's own
  process, waiting at most a timeout the caller passes, and lets it go; an
  address that did not answer within the timeout is an error wrapping
  `ErrDialTimeout`, and every other failure is an error that does not
  (DialTcp).
* `StartDetached` starts an OS binary as a child in a process group of its
  own, its stdout and stderr in one file it creates, and returns at once
  with a handle (`Detached`) that says when and how the child ended; it
  never waits for the child (StartDetached).
* `ReadProto` reads a protobuf binary file and deserializes it into a
  non-nil target message.
* `WriteProto` serializes a message to wire binary and writes it with the
  same atomic replace as `WriteFile`.

## `LimitedOsClient` — normative behavior

### Construction and concurrency limit

* `NewLimitedOsClient` takes the limit; a limit of zero or less means "use
  `DefaultOsClientLimit`", the default cap on in-flight operations
  (commands, detached starts, directory listings, modification-time reads,
  device-number reads, discards, dials, file IO and proto IO combined) that
  `constants.go` holds. Its reason: during convergence an agent fans out
  many dmsetup, mdadm, nvme and blkdiscard invocations plus state-file
  writes, and the default bounds fork and disk pressure while leaving ample
  parallelism.
* The limit caps the **sum of in-flight calls across all interface
  methods**. It deliberately does **not** cover the package-level helpers of
  the carve-out: probe IO must never consume a slot. One weighted semaphore
  (`semaphore.NewWeighted`) carries the limit. Every public method first
  acquires one unit (blocking, ctx-aware: a cancelled or expired ctx returns
  the ctx error without performing the operation and without logging an
  operation record) and releases it when it returns.
* `LimitedOsClient` is safe for concurrent use and holds no other mutable
  state. One instance per process is the expected usage, but for the CSI
  node plugin, which holds two, one for each side of its work (`csi.md`,
  The node plugin).

### WithSlotWait

* `WithSlotWait(ctx)` returns a ctx that carries a fresh count and a func
  that reads it. Every operation of a `LimitedOsClient` under that ctx, or
  under one derived from it, adds to the count the time it waited for its
  semaphore unit, a wait that ended in the ctx's error included; an
  operation under a ctx with no count adds nothing. The count is safe for
  concurrent use. Its one caller is the cn agent's cntlr read, which logs
  how much of its run went to the wait for slots (`cnagent.md` CN28).

### RunCommand

* The command runs through `exec.CommandContext`; the stdin payload is
  attached only when it is non-empty; stdout and stderr are captured into
  separate buffers. A name no binary answers to by PATH never starts: its
  error wraps `ErrCommandNotFound`, with exit code -1, so a caller tells a
  tool that is not installed from one that failed without reading text
  (the node check's lvm2 row, `dnagent.md` CM5).
* The command runs in the C locale: it gets the process's own environment
  with `LC_ALL` set to the C locale on top, which overrides whatever locale
  the process was started with. Reason: callers read the tools' output,
  and the one place that turns a dmsetup refusal into an errno matches
  strerror's English words (`dnagent.md`, OS wrappers — `dm.go`,
  `nvmet.go`, `nvmehost.go`); under a translated locale those words
  change, nothing matches, and a decision built on the match goes wrong
  silently.
* Timeout and kill semantics (implements the command timeouts of
  `architecture.md`, Common validation): the **caller** owns the deadline —
  agents wrap the ctx with the `CmdSoftTimeout` deadline (`agent.CmdCtx`;
  `dnagent.md` SH15), or a cn array build's `MdBuildTimeout`, before
  calling, and the CSI node plugin does the same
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
    way, which is why the cn sweep issues it off its locks (`cnagent.md`
    CN10).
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
    answered. For a probe that answer is "no": the array is not running,
    the dm device does not exist, the directory is not there.
  * an exit code of -1 with a non-nil error — the process never reported:
    SIGTERMed at the caller's soft timeout, SIGKILLed at the hard one,
    failed to start, ctx cancelled, or refused a semaphore slot. The caller
    learned NOTHING about the object. (A child in an uninterruptible kernel
    wait comes back this way only when the kernel lets it go, however long
    after the hard timeout that is.)

  A killed command may still have completed in the kernel — the ioctl or
  the configfs write runs to the end regardless of the signal that hit the
  process waiting on it — so neither "it happened" nor "it did not" follows
  from the kill, and only a fresh probe afterwards can say which it was.
  Reading the second class as the first lets a dn teardown free an extent
  record while the device still maps those extents, and the next allocation
  hands them out twice; reading an in-process read that failed as one that
  found nothing lets a cn teardown find no array to stop and disconnect its
  legs from under the live array (`cnagent.md` CN21, which reads CN12's
  `ListArrays` strictly for that reason).

  `agent.Reported` (`agent/oswrap.go`) is the one predicate — a nil error,
  or an exit code above zero — and `osBase.runProbe` is the one probe
  wrapper that applies it to a probe whose non-zero exit means "absent",
  so it is the one place such an exit code is classified; the two
  whole-node dm listings below apply it under their own rule. Every probe
  whose non-zero exit means "absent" runs through it, a role package's own through `Cmd.RunProbe`, and answers "absent"
  only for a reported non-zero exit and an error for a run that did not
  answer. `Dm.Info` and `Dm.InfoDevNo` do not take every reported
  non-zero exit for an absence: dmsetup exits 1 for a device that is not
  there and for a read that failed, so they answer "absent" only for the
  typed refusal that says the device does not exist, and an error for
  every other failure (`dnagent.md` SH15). The agents list no directory by
  a command: `Nvmet` lists the nvmet configfs tree and its debug directory,
  and `Cmd.ListDir` sysfs, in the agent's own process through `ReadDir`,
  and both answer "absent" only for `fs.ErrNotExist` (`dnagent.md` SH18);
  so do `Nvmet.SubsysMtime`, which reads a subsystem directory's age
  through `ReadMtime`, and the port probe's test of whether the port's
  directory is there (`Nvmet.ProbePort`, `Nvmet.ProbePortState`), read the
  same way. Of the probe's attribute reads, only those of
  `Nvmet.ProbePortState` keep that split; `Nvmet.ProbePort` reads them
  loosely, so a read that failed for any reason makes the port read as not
  matching. `dnagent.md` SH15 names the primitives whose callers act on
  either "absent".
  `Dm.BlkZeroout` applies the predicate as well and is not a probe: it
  returns the verdict as answered, so the `dnagent.md` DN9 zeroing loop
  can tell a batch the soft timeout killed from one the tool refused. The
  enumerators a removal decision is taken from — `Dm.List`, `Md.ListArrays`,
  `NvmeHost.ListAllSubsys`, `Nvmet.ListSubsystems` — and `Md.Gone`, the
  probe that judges a stop, propagate that error to their caller instead of
  answering "nothing there"; the md walk applies the same rule
  (`cnagent.md` CN12). The agents' sweeps record an enumeration that did
  not answer as a failure of the pass (`SweepResult.Fail`, which keeps it
  from being clean exactly as a leftover object does), because a listing
  that failed cannot prove a node holds nothing. `Dm.List` goes one step
  further and treats every non-zero exit as an error: `dmsetup ls` exits
  zero and prints "No devices found" on an empty node, so a failure there
  is never an empty listing. Unlike `Dm.List`, the two whole-node
  listings that a cntlr's background read takes — `Dm.ListInfo`, each
  device's number and attr
  flags, and `Dm.ListTables`, each device's live table — answer with the
  devices they name even when `dmsetup` exits above zero, as it does when a
  device goes away during the listing. Such a listing is
  partial, and so is one with a line the agent cannot read: it can lack a
  device the node holds. A listing whose process never reported, or in
  which the agent can read no device, did not answer, but "No devices
  found" alone, with exit zero, is an empty node. Why a cntlr's verdict may
  rest on a partial listing is `cnagent.md` CN30's.
  The file-read half of the same rule is `osBase.readAttrStrict`
  over `ReadFile`: only `fs.ErrNotExist` is "absent", every other error
  propagates, which is what keeps a stalled sysfs or configfs read
  (`NvmeHost.readTrimmed`, `Nvmet.NsDevicePath`, `Nvmet.NsAnaGrpId`, the
  "enable" reads of `Nvmet.RemoveNamespace` / `RemoveSubsystem`, the
  attribute reads of `Nvmet.ProbeNamespace` and of
  `Nvmet.ProbePortState`, on which a verdict rests (`dnagent.md` DN16,
  SH31), `Dm.DiskSizes`, and through `Cmd.ReadAttr` the md sysfs reads
  of `cnagent.md` CN12, among them) from making a live object read as an
  absent one.

### ReadFile / WriteFile / WriteFileDirect

* Each checks the ctx error after acquiring the semaphore and returns it if
  non-nil. That is the call's last cancellation point: the IO itself is not
  cancelable. For plain file IO on local disks this best-effort cancellation
  is sufficient; a sysfs or configfs access the kernel holds returns only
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
  nothing is made. Reason: configfs and sysfs have no create operation, so a
  create only ever worked on a path that left them for a real file system,
  where it made a file at a path a request's name chose. It exists for
  kernel virtual filesystems (nvmet configfs, sysfs, and the cn agent's
  write of "fatal" to an nvmet connection's "state" in debugfs, `cnagent.md`
  CN33), where the atomic replace is impossible: none of the three lets a
  file be created, so `WriteFile` can never succeed there. Use it **only**
  for such attribute writes; the agents' local-store state files keep using
  `WriteFile`/`WriteProto` (`dnagent.md` SH18).

### ReadDir

* `ReadDir` lists a directory in the caller's own process; no child process
  runs. Reason: an agent lists many sysfs directories in one background
  read or converge, and starting a process for each listing costs far more
  than the listing itself; and its error tells a directory that is not
  there from a listing that failed, which the exit status of `ls` does not.
  The agents list sysfs, nvmet's debug directory, their local store and
  the nvmet configfs tree this way (`dnagent.md` SH17, SH18).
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
  SH6), and sysfs holds none where dnv lists, but nvmet refuses none in
  configfs: a link made by hand under a subsystem's `allowed_hosts` with
  such a name admits its host, and the listing shows it, so a converge
  unlinks it and a probe names it like any other entry (`dnagent.md` SH18).
  The names are sorted in byte order, the order `ls` prints in the C locale.
  The order is fixed because callers take the first match, such as a lookup
  that stops at the first subsystem entry naming its NQN.
* A missing directory is absent: the error wraps `fs.ErrNotExist`. Every
  other failure — a path that is not a directory, a read that fails part-way
  through — is an error that comes with no names, and the caller reads it as
  a listing that did not answer (RunCommand). Reason: a part of a listing
  read as the whole would make a present entry read as absent.

### ReadMtime

* `ReadMtime` reads a path's modification time in the caller's own process;
  no child process runs. The dn's attribution reads a subsystem directory's
  age this way, and both agents' port probe whether their port's directory
  is there, for the reasons the configfs access rule gives (`dnagent.md`
  SH18, DN6).
* It returns the time and nothing else. Reason: its callers need the time,
  or only whether the path is there, and a general stat would add surface
  no caller needs.
* Like `ReadDir`, it holds one semaphore slot and checks the ctx error after
  acquiring it. That is its last cancellation point: the read itself is not
  cancelable, and one the kernel holds returns only when the kernel does
  (`dnagent.md` SH13).
* It reads the path itself and follows no symbolic link, as `stat` without
  its follow flag does: a link answers its own time, one that leads nowhere
  included. Reading a directory's time looks up none of its entries, which
  on configfs matters: a lookup of one of a subsystem's attribute files
  moves the subsystem directory's time on some kernels (`dnagent.md` SH18).
* The time is the file system's own, to the precision it keeps; nothing
  rounds it.
* A missing path is absent: the error wraps `fs.ErrNotExist`, whether the
  path or a directory on it is missing. Every other failure — a path that
  runs through a file, an I/O error — is an error that comes with the zero
  time, and the caller reads it as a read that did not answer (RunCommand).
  Reason: the dn's attribution passes a gone export over, and the cn's port
  probe answers a missing port directory with a re-sent `SyncupCn`, so a
  failed read taken as absent would make a live export read as gone and the
  verdict clean, or a port that is there read as missing.

### ReadDevNo

* `ReadDevNo` reads the number of a block device in the caller's own
  process; no child process runs. The dn reads its disk's number this way,
  to read the disk's size and logical block size from sysfs, which names
  each block device by its number, for the reason the probing conventions
  give (`dnagent.md` SH17); both roles read a device's number this way, the
  cn a leg wrapper's or an ns-dev's and the dn its disk's, to read that
  device's block counters from sysfs for an inspect call (`cnagent.md` CN23,
  `dnagent.md` DN16).
* It returns the number and nothing else, as "major:minor", the form sysfs
  and dm tables print. Reason: the disk node's size reads (the agent's, and
  the node check's, which also reads the disk's IO sizes) and the inspect
  calls' counter reads use the number to find the device's directory in
  sysfs, and the gather prints it to name the array each `/dev/md` link
  leads to (`dnagent.md` CM5, CM6) — the node plugin calls it too, to test
  that a block device is there, and drops the number (Scope and placement) —
  and a general stat would add surface no caller needs.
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
  the agents' start does (`dnagent.md` SH6). The agents' fake nodes and the
  store's test fake decode through `UnmarshalProto` too; the shared
  `FakeOsClient` decodes nothing unless a test gives it a `ReadProtoFn`.
* `WriteProto` marshals the message (`proto.Marshal`), then does the same
  atomic replace as `WriteFile`.
* These are the methods the agents use for the `Local*Path` files
  (`architecture.md`, Agent local-store paths and Common agent rules): per
  object, the last `Syncup*Request` saved for it — `dnagent.md` SH5 says
  when — and the received `Push*BitmapRequest` chunks; `WriteProto` also
  writes the store's probe file (`dnagent.md` DN18).

### ReadBlock / WriteBlock

The raw-device metadata path of `architecture.md`, [D13]: the dn agent
writes its own on-disk format (header block, A/B volume-table slots,
dm-clone metadata slots) directly on the `--disk` device through
`WriteBlock`, and reads it through ReadBlockDirect (`dnagent.md` DN18).
`ReadBlock` has no caller in the agents; it stays a method of the
interface.

* Each checks the ctx error after acquiring the semaphore, exactly like the
  file methods.
* `ReadBlock` opens the path read-only, reads exactly the requested length
  at the offset (`io.ReadFull` over a section reader), and closes. **A short
  read is an error** — the method never returns a partially filled buffer,
  so a caller can trust the returned length whenever the error is nil. The
  bound is checked before the buffer is allocated, against a seek to the end
  (a stat reports no size for a block device), so a nonsense length — a
  corrupt on-disk length field, say — fails before it can become a huge
  allocation. A region inside the device that was never written reads as
  zeros; that is not an error.
* `WriteBlock` opens the path write-only, writes at the offset, syncs (the
  fsync the caller's crash protocol depends on), and closes. It never
  *creates* a file (no O_CREATE); the intended target is a block device,
  which always exists at full size. Against a regular file — tests — a write
  past the end extends it, as pwrite does. The body is the package-level
  helper `WriteBlockAt`; `WriteBlock` adds only the semaphore slot and the
  `os write block` record.
* **Buffered IO, never O_DIRECT.** Durability comes from the sync. The DN
  agent writes its header block, its two volume-table slots and the
  zeroing of a freshly allocated clone-metadata slot this way, and reads
  none of them back through `ReadBlock`: it reads the header and the slots
  with ReadBlockDirect (`dnagent.md` DN18), as the page cache a side device
  keeps alive can hold another disk's blocks once the device under the path
  changes, and it never reads the clone-metadata area. The sync puts each
  write on the device before such a read, and before anything maps a
  clone-metadata slot.
* **Never shell out to dd for this.** The lab VMs ship a uutils dd whose
  direct-IO flags silently misbehave — false failures and dropped writes
  (`dnagent_integtest.md`, Assumptions and preflight checks).
* The payload is **never** logged: the records carry `path`, `offset` and
  `length` only (Logging). Metadata blocks are large and uninteresting in a
  log, and a device region may hold arbitrary user data.

### ReadBlockDirect

How the cn agent reads an md member's superblock area (`cnagent.md` CN12,
The superblock read): metadata another writer puts on the device with IO of
its own, past any page cache — the kernel writes an md superblock with bios
of its own — so a buffered read could answer an old copy from the page
cache. The md replay reads its legs' superblock areas the same way, and
reads back past the page cache the block it wrote through its array
(`dnagent.md` CM5). The CSI node plugin reads a volume's start the same way
before it formats it (`csi.md` CSI17), so the bytes it judges are the
device's own now, never a page the cache kept. The dn agent reads its
disk's header and volume table the same way, in its check round and in a
load of the table (`dnagent.md` DN18), as a side device keeps the disk's
page cache alive while it holds the disk open.

* It takes one semaphore slot, checks the ctx error after acquiring it,
  and runs the body of the probe's helper `ReadBlockDirectAt`: the
  alignment check before the open, an O_RDONLY, O_DIRECT and O_CLOEXEC open,
  one pread into an aligned buffer, a short read an error, the close.
* It cannot be cut off once the pread has started: it waits for as long as
  the device holds the IO, and holds its slot until then, as a command whose
  child sits in an uninterruptible kernel wait does (RunCommand). Its
  callers read a leg that serves, or the md replay's loop devices and its
  array over them, or the dn agent's own disk; but a disk node that stalls
  while the leg's path stays live holds the superblock read without limit,
  and with it the slot, and so does a dn agent's disk that stops answering
  its check round's header read or a load of its table (`dnagent.md`
  DN18); the
  leg probe, whose IO waits by design, never uses it (Exported raw helpers
  and the probe-IO carve-out). The node plugin's read of a volume's start
  waits the same way when every path of the volume goes between blkid and
  the read: its paths reconnect without end, so the IO waits (`csi.md`
  CSI14), and the read holds that stage and its slot until a path returns.
* One `os read block direct` record covers the call, with `path`, `offset`
  and `length` — **never** `data` (`log.md`, OS commands and file IO).

### DiscardRanges

How the agents mark dm-clone regions "already hydrated" (`architecture.md`,
Bitmap push protocol): the whole set of a chunk apply in one call, where a
child process per range would hold the caller's locks for tens of seconds on
a fragmented source. The cn agent's sweep discards a thin volume whose id it
deletes through it too, in chunks, one call per volume (`cnagent.md` CN14).

* It takes one semaphore slot for the whole call, opens the path once,
  write-only and, as `blkdiscard --force` does, not exclusively, and sends
  one BLKDISCARD ioctl per range, in the order given, the ctx checked
  before each, so a cancelled caller sends no further range. It returns how
  many ranges it discarded and the first error — a ctx error, the open's,
  or an ioctl's — after which it discards no more. The open is not
  exclusive because the dm-clone a chunk marks is held while it serves, by
  a primary's per-CN dm-linear (`dnagent.md` DN13) or by the ns-devs
  (`cnagent.md` CN18); the caller pauses those holders around the call
  instead (`architecture.md`, Bitmap push protocol, The apply pauses the
  writers).
* It waits for each range's ioctl to return, however long the kernel
  takes, and a cancelled ctx stops it only before the next range: when it
  returns, no discard it sent is still in the kernel, so its caller may
  resume the writes it paused around the call (`architecture.md`, Bitmap
  push protocol, The apply pauses the writers). Its wait for a slot is
  bounded by the ctx and the soft timeout (`CmdSoftTimeout`), as a
  command's caller's is. It holds its slot and the open device until it
  returns; while the device is open, a `dmsetup remove` of it fails EBUSY.
* One `os discard ranges` record covers the call (`log.md`, OS commands and
  file IO), with the path, the range count, the ranges done and at most the
  first `discardLogRanges` ranges, whatever the count.

### DialTcp

How the cn agent tests a side's or a clone source's address before it
runs `nvme connect` (`cnagent.md` CN10): a TCP connect in the agent's own
process, which an address that does not answer meets without taking the
kernel's one fabrics connect at a time.

* It takes one semaphore slot, checks the ctx error after acquiring it,
  and dials with the caller's timeout; it gives the slot back as soon as
  the dial returns, whatever its outcome.
* A dial that the timeout ended, while the caller's ctx was still live, is
  an error wrapping `ErrDialTimeout` that names the address: the one
  outcome its caller decides by, told apart without reading the error's
  text. A dial the ctx ended returns the ctx's error, which does not wrap
  it, so a caller that went away never reads an address as dead. A
  refusal, and every other failure, comes back as the dialer gave it.
* A connection that opened is closed `dialHold` after it opened, on its
  own, and the call returns at once, sending no byte. Reason: nvmet-tcp
  logs an error for a connection that closes before the target has set its
  queue up, and a dial before every connect must not write an error on the
  target's node, a disk node or the node that exports a clone's source, a
  controller node's transfer among them; one held that long closes in
  silence. The hold takes no slot, and nobody waits for it.
* One `os dial` record covers the call (`log.md`, OS commands and file
  IO).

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

### NvmeNsWriteCache

How the cn agent learns what a disk node's target reports of a leg's
namespace now, which its path read only at its last scan (`cnagent.md`
CN10, The write cache of a leg's path): one Identify of the namespace's
command set independent data structure, the structure the kernel reads at
a scan, sent as an admin command through `NVME_IOCTL_ADMIN_CMD` on the
controller's character device, and its bit "volatile write cache not
present" read.

* It takes one semaphore slot, checks the ctx error after acquiring it,
  opens the device read-only, sends the command with a time limit of its
  own, which the kernel takes as the request's, closes the device, then
  gives the slot back. The ctx bounds none of the ioctl.
* The answer is true when the bit is clear. A command the controller
  fails, or an open that fails, returns the error and false; a missing
  device one that wraps `fs.ErrNotExist`.
* One `os nvme ns write cache` record covers the call (`log.md`, OS
  commands and file IO).

### StartDetached

How the gather runs a read that can wait in the kernel (`dnagent.md` CM6):
a thread stuck in such a wait cannot be killed and keeps its whole process
from exiting, and a `RunCommand` waits for its child to exit whatever its
timeouts say, so such a read runs as a child nobody waits on.

* It takes one semaphore slot for the start alone and gives it back as
  soon as the child started or failed to start: a child that waits in the
  kernel holds no slot. It checks the ctx error before it starts anything.
* The child runs with the C locale, as `RunCommand`'s does, no stdin, and
  a process group of its own, whose id is its process id (`Detached.Pid`);
  its stdout and stderr both go to one new file the call creates in the
  directory the caller names, or in the system's temporary directory
  (`Detached.Output`). The caller reads the file with `ReadFile`, as far as
  the child has written it, and removes it.
* The call returns once the child started. One goroutine of the client
  waits for the child and records its end, which `Detached.Done` and
  `Detached.Exit` give in `RunCommand`'s terms: the exit code, -1 for a
  child a signal ended, and an error for any end but a zero exit.
* The end of the ctx the call took sends SIGKILL to the child's whole
  group, so a shell's children go with it; the kill takes effect only once
  a wait in the kernel ends, and the caller never waits for it.
* One `os start detached` record covers the start (`log.md`, OS commands
  and file IO); the child's end is logged by no one, since a child stuck in
  the kernel never ends.

### Exported raw helpers and the probe-IO carve-out

The `OsClient` interface's direct read (ReadBlockDirect) holds a semaphore
slot, and a prober must never hold one (below), so the CN11 leg-health
prober reads through a raw helper. The two raw bodies are exported from
`common/osclient.go` as plain package-level functions. They take no ctx,
acquire **no** semaphore slot, and log **nothing**:

* `WriteBlockAt` pwrites data at a byte offset and fsyncs the file
  descriptor before returning. Buffered IO; a fresh fd per call, never a
  cached one; never O_CREATE (the target is a block device that already
  exists at full size).
* `ReadBlockDirectAt` preads exactly the requested length at a byte offset
  with O_RDONLY, O_DIRECT and O_CLOEXEC into an aligned bounce buffer,
  copies the bytes out, then closes. Offset and length MUST be multiples of
  the alignment and the length must not be zero — checked **before** the
  open, so a misaligned caller never touches the device. A short read is an
  error, exactly like `ReadBlock`. A fresh close-on-exec fd per call: no
  command started while the read blocks inherits it.

The alignment is the probe's natural unit, the size `LegHealthBlockSize`
names: O_DIRECT alignment is per-device, and that unit satisfies every device
dnv touches. `LimitedOsClient.WriteBlock` is a thin wrapper over
`WriteBlockAt` (the semaphore plus the `os write block` record), and
`LimitedOsClient.ReadBlockDirect` wraps `ReadBlockDirectAt` the same way
(ReadBlockDirect). The buffered
`readBlockAt` behind `ReadBlock` stays **unexported** — nothing outside the
`OsClient` may bypass it for metadata IO (`architecture.md`, [D13]).

**The recorded carve-out.** Probe IO — and only probe IO — is the one
sanctioned direct-syscall path in dnv:

* *What it is.* The leg health probe (`cnagent.md` CN11 and Leg-probe IO
  leaves the `OsClient`; `architecture.md`, [D6] and Group on-leg layout:
  meta region, data region, health block): write a block through the leg
  wrapper with `WriteBlockAt`, read it back with `ReadBlockDirectAt`. The
  read must bypass the page cache — a buffered read of a just-written block
  would be answered from cache and observe no device IO at all, making the
  read-back vacuous. The write half needs no direct twin: its fsync already
  forces the data to the device and surfaces the IO error.
* *It may block indefinitely, by design.* A leg's IO waits on its multipath
  namespace, not on one controller. The IO fails at once when the teardown's
  disconnect of the leg's NQN deletes every controller (`cnagent.md` CN10),
  and, once the leg has lost every controller, at the latest when the last
  failfast window ends (`dnagent.md` SH20). While a path of the leg stays live
  and none can serve, the IO waits without limit: a target that stalls but
  still takes the reconnect, or an ANA-inaccessible path — a migrating leg's
  destination path from the cntlr's connect to it until dst step 5, its source
  path from src step 1 on, so both in the migration gap (`architecture.md`,
  Migration). The calling goroutine then sits in uninterruptible D state until
  the target answers, a path turns usable, or the IO fails as above. This is
  the feature working: a hung probe is how a silently stalled target is
  detected. Two consequences the implementer must not design around:
  **cancelling the prober's context does not unblock a syscall already in
  flight** (the helpers take no ctx; the prober's ctx is checked once before
  the call and otherwise only carries the CN2 per-attempt trace id into the
  records below), and **nothing ever waits for a prober to finish** — cancel
  and move on, never cancel-and-wait. (Contrast the dn zeroing goroutines of
  `dnagent.md` DN9, which *are* waited for: their blkdiscard is a child process
  SIGKILL ends, not a blocked syscall of the agent's own — though one in an
  uninterruptible kernel wait dies only when the kernel returns, RunCommand
  above.)
* *Its descriptor is close-on-exec.* `ReadBlockDirectAt` opens with
  O_CLOEXEC, as `os.OpenFile` opens every descriptor (`WriteBlockAt`'s
  included); a bare `syscall.Open` does not add it. Every command the agent
  forks while a probe is blocked would otherwise inherit the leg wrapper's
  descriptor, and one that outlives the probe — an `nvme disconnect` stalled
  on its target — keeps the wrapper open, so the teardown's `dmsetup remove`
  fails with EBUSY until that command exits.
* *It must never run under a lock.* `cnagent.md` CN1 already keeps the
  probers out of the lock hierarchy; a wedged probe under the node or object
  lock would freeze every converge and background read on the node, so its
  observations would only age.
* *It must never run through the semaphore.* `LimitedOsClient` is a
  `DefaultOsClientLimit`-slot semaphore held across the blocking syscall.
  One DN can back more legs on a CN than the client has slots
  (`MaxSideCntPerDn` is far above `DefaultOsClientLimit`). If it dies and its
  legs have no other path, that many wedged probes would starve **every** OS
  operation on the node until the failfast window ends; if its targets stall
  but still take the reconnect, or its legs keep a live path that cannot serve,
  they would starve them without limit — the `nvme disconnect` that releases
  those very probes included, and the mdadm and dm commands the self-healing of
  `architecture.md`, Automatic reactions, needs. Deadlock by construction;
  hence the helpers, not a second `OsClient` and not a probe budget.
* *Who may call them.* Only the cn agent's lock-free prober goroutines
  (`cnagent.md` CN1 and CN11), through the small fakeable probe-IO
  dependency defined in `healthcheck.go`, and the `OsClient`'s own
  wrappers. These two helpers are the
  only block-IO syscalls any package outside `common` may call; every other
  caller — the dn `diskmeta.go` header/volume-table path above all — keeps
  using the `OsClient` methods: `WriteBlock` of "ReadBlock / WriteBlock",
  and ReadBlockDirect.
* *Records.* Because the helpers log nothing, the prober emits its own two
  records, `probe write block` and `probe read block direct` (Logging). They
  are deliberately **not** "os …" messages.

Everything "ReadBlock / WriteBlock" says about payload logging (`path`,
`offset` and `length` only, never `data` — a device region may hold arbitrary
user data) and about never shelling out to dd (the lab's uutils dd and its
broken direct-IO flags, `dnagent_integtest.md`, Assumptions and preflight
checks) applies to the helpers and to the prober's records unchanged.

### Logging

One record per call, emitted on completion, under the `msg` strings and
attributes `log.md` owns (R8, and OS commands and file IO: each `OsClient`
method emits the "os …" record assigned to it there, and `error` is appended
only when the error is non-nil), at the log level `log.md` R9 gives. Debug:
a read that succeeded, and an `OpenExclusive` that was granted, an answer
its caller decides by though it reads nothing; a `ReadFile`, `ReadProto`,
`ReadMtime`, `ReadDevNo`, `ReadDir`, `OpenExclusive` or `NvmeNsWriteCache`
that found its path
absent (`pathReadLevel`), an error wrapping
`fs.ErrNotExist` that its callers decide by (Interface); a `ReadDevNo` that
found no block device at its path (`devNoLevel`), by which the CSI node
plugin tells a block volume from a mounted filesystem on every stats call;
and a command of the read list (`commandReadsOnly`) that succeeded. Info:
every other outcome, a block read that finds its device absent among them,
and every write. A call that can log at Debug — a read, a listing, a dial
or a command — works out its log level first and builds the record's
attributes only when the process logs that log level, so a dropped read
pays no `TruncForLog` or `PbToLogValue`; a write, a discard and a detached
start are always at Info and build their record as they log it (`log.md`
R9). `ReadProto` and `WriteProto` log the decoded message through
`PbToLogValue` rather than the file bytes (`log.md` R11).

The CN11 leg probers do **not** call an `OsClient`. They call the
package-level helpers and emit the two "probe …" records of `log.md`,
OS commands and file IO, themselves, one per probe half, under the attempt's fresh trace id — same
attributes as the block records, same "never `data`" rule, at Debug when the
half succeeded and at Info when it failed. The "probe …"
prefix is load-bearing: the cn suite's mutation grep (`mutations` in
`integtest/cnagent_test.sh`; `cnagent_integtest.md`, Conventions) names
`os write block` explicitly, and the continuous health probes must fall out
of that grep **by construction** rather than by a path-based exemption; an
`os read block direct` record is a ReadBlockDirect read, the cn agent's
superblock read, the dn agent's reads of its disk header and table slots,
in a check round and at every load of its table (`dnagent.md` DN18), the
md replay's or the CSI node plugin's read of a volume's start, and never a
leg prober's. `os write block` is the dn
agent's `diskmeta.go` record, so a "probe …" record and an "os …" record can
never be confused for one another.

Notes:

* Command stdin, stdout and stderr, and every name of a directory listing,
  are logged in full, and `TruncForLog` cuts file string data only
  (`log.md`, R8, R11 and OS commands and file IO).
* `PbToLogValue` already reduces embedded `bytes` fields (the `bitmap` of a
  persisted `PushMigrBitmapRequest`, for one) to a byte count, so large
  payloads never reach the log.
* A semaphore-acquire failure (ctx cancelled while waiting) logs nothing —
  the operation never happened.
* The "probe …" records carry no semaphore semantics: a prober never waits
  for a slot. The same "never happened, never logged" rule still applies to
  it, through the one ctx check the prober makes *before* calling a helper —
  an attempt cancelled there emits no record at all.

## Test double — `common/osclient_fake.go`

`FakeOsClient` is the configurable `OsClient` test double: a function field
per interface method, of which a test sets only the ones it needs; an unset
field succeeds with zero values. An unset listing field answers an empty
listing, never a missing directory, so a test that expects a listing to fail
or its directory to be missing sets that field and checks that it ran. An
unset mtime-read field is one exception: it fails, with an error that
does not wrap `fs.ErrNotExist`. Reason: the zero time reads as older than
any age a caller judges by, so with a zero default every unit test that met
an export without namespace one would read it as old and remove it, and a
"not exist" default would pass every such export over as gone. An unset
detached-start field is the other: it fails, since no child stands behind
a handle it could give; a test that models a child builds its handle with
`NewDetached`, whose end function closes `Detached.Done`. It is
exported — not a `_test.go` file — so
tests in other packages can reuse it. Its field for the direct read serves
`ReadBlockDirect` alone: the probe read is not on the interface, and probe
IO is faked through the cn agent's own probe-IO dependency (`cnagent.md`,
Leg-probe IO leaves the `OsClient`, and Server type and lock mapping), not
through this double.

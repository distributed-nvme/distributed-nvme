# tutorial_integtest.md — the tutorial suite (`integtest/tutorial_test.sh`)

This document owns the tutorial suite: what it proves, the markers it reads
in the two tutorials, where it runs, how it puts the lane back and what it
does not prove. The tutorials themselves are human docs,
[`tutorial_all_in_one.md`](../human/tutorial_all_in_one.md) and
[`tutorial_csi.md`](../human/tutorial_csi.md); the release archive it
unpacks is the `Makefile` row of `layout.md`, Directory tree; the suite
builds it into a folder of its own on the suite's machine, which it
removes at its end, never into the tree's `_out/`.

## Purpose

The suite proves that a release archive, unpacked on the lane, runs the
tutorials as written: every shell block of a tutorial, in the order the
tutorial gives them, from the commands a reader copies, with the output the
tutorial's text says each check prints. The tutorials run the product as a
reader runs it on one machine: the archive's product `dnv_tgt`, one for each
role, started by the command line its unit runs, after the tutorial's own
hugepage step, the agents and the control plane beside them, and the node
check, the pool's create, a volume and a host's connect, read back through
the RPC listings of the two `dnv_tgt` processes and the agents' inspect rows.
It runs before each tag, so that a change to a program, a flag, a default, a
start-up config or a manifest that a tutorial's command no longer matches
fails here and not in a reader's terminal; a tutorial that changes is
checked by the same run. It proves nothing about dnv beyond what the
tutorials show: the other suites own the behaviour.

A block runs as its own file under `bash -e`, as the ssh user, in the
unpacked release folder, with no input and with the suite's mark in its
environment, so that any command of it that fails fails the block, where a
reader would see the error, and the programs a block starts carry the mark
the lane's sweep and residue checks read (`layout.md`, Directory tree). A
block whose command a reader repeats until a stated output ("repeat until",
"run it again") runs again until its checks hold, within the time its marker
gives.

A crash fails the run: after each block the suite reads every log of the
release folder for a line that starts as Go's report of a crash starts,
`panic: ` or `fatal error: `, while a record that holds those words inside a
field never matches, and each `dnv_tgt` log of the folder also for a
sanitizer's report or a failed assert; in the CSI part it reads the log of
every container of the driver's pods the same way, with the log of its
previous run when it restarted. A hit fails the run with the log and the
line. The read follows each block, not the run's end, as the tutorial's
teardown removes its programs' logs and pods, and each read keeps a copy of
every log of the folder in the run folder, which the lane's release fetches;
each read of the containers logs how many logs it read, and a CSI part in
which no read found one fails. The preflight proves the read on sample logs
it plants: a Go record that holds both prefixes inside a field must not
match, the crash lines planted after it must, and so must a failed assert
in a log marked as a `dnv_tgt`'s. A failed run prints every crash line first.
A crash while the suite's own cleanup stops a program is not read, as the
read has ended by then.

## The markers

A tutorial carries, beside each block that needs one, an HTML comment that
the suite reads and a reader's markdown viewer hides: it starts with
`<!-- test`, ends with `-->` on the line just before the block's opening
fence, and holds one directive per line. A marker travels with its block, so
a block added or moved keeps its checks; a block index would bind silently
to the wrong block. A marker that binds to no block, a directive the suite
does not know, or a fence left open fails the parse before anything runs.

The directives: `wait SECS` runs the block again, a second apart, until it
exits zero and its checks hold, for at most that long; `timeout SECS` bounds
one run of the block; `out TEXT`, given once per line, is the block's whole
output, line for line, and an `out` with no text wants an empty output;
`line TEXT` is one line of the output, whole; `has TEXT` and `lacks TEXT`
are text the output holds or does not hold; `word TEXT` is text the output
holds as a whole word, so that Ready is not read in NotReady; `count N TEXT`
says that exactly N lines of the output hold the text, as two pods each
`Running`; `same-first-word` says that the output has two lines or more and
that every one starts with the same word, as two checksums of one data do;
`save NAME` keeps the first word of the output's last line, and `same NAME`
in a later block wants it again, as a sum read before and after a step;
`skip REASON` keeps the block from running; `omit TEXT` runs the block
without its line that starts with the text and the lines that line continues
to, for a line only a terminal can run, as `sudo -v`, which asks for a
password when any sudoers rule of the user wants one, a rule without a
password beside it or not; `replaces TEXT` marks a block that one tutorial runs in place of a
command of another (Topology, The CSI part); `run` is a marker with no
check, for a block of the CSI tutorial that needs none (below). Every check
reads the block's standard output; its error output goes to the transcript
only. A directive is a check the tutorial's own text states; a marker never
adds a check the text does not make, so that the tutorial stays the source of
what a reader sees; where the text states a check for every line, as "`closed`
for every address", the block's marker reads every line, so that one wrong
line fails it.

**The plan.** Before any block runs, the suite checks every block the run
will run, and refuses the run on the first fault: an `omit` that takes no
line of its block, or more than one; a CSI tutorial with no block marked
`replaces`, or more than one, and a `replaces` that takes no line of the
prelude, or more than one; a last section of the prelude the tutorial does
not have; a block of the CSI tutorial with no marker, since in the CSI part
a block runs only when its marker lets it; and a tutorial that no longer
names an identity by which the cleanup finds what the tutorials leave on
the lane (Topology): the all-in-one tutorial's host NQN and subsystem, the
CSI driver's subsystem prefix, the cdc's address, the folders of the two
`dnv_tgt` sockets and the path of k3s's uninstall script. Reason: the
cleanup acts on those identities alone, so a tutorial that moved one away
would leave what the cleanup can no longer find.

## Topology

**The lane.** The suite runs on the lane alone, the one test machine SPDK
programs run on (`dataplane.md` DP26). It builds the release archive before
it takes the lane, or takes the one a run names: the release target refuses
a git worktree and needs a product `dnv_tgt`, so the suite clones the
tree's commit beside the tree, runs the release target there with a fixed
version and the tree's product `dnv_tgt` of the release variant, which the
clone, with no SPDK tree, cannot link, and removes the clone after. The
archive holds the commit alone, without the tree's uncommitted changes. The
release target refuses a `dnv_tgt` that does not carry the commit's version,
so the suite first links the tree's product `dnv_tgt` again when it carries
another and the tree has no change to tracked files, as after a commit since
the last link; a `dnv_tgt` the run names is never linked. The
suite takes the lane as the lane mode does (`layout.md`, Directory tree, The
lane mode), its lock, a run folder and the sweep of what an earlier run of
the suite left, but stages and deploys nothing and reserves no hugepages:
the `dnv_tgt` is the archive's, and the hugepages are the tutorial's own
step, which the product's node preparation script carries out from the
tutorial's settings. The archive is unpacked in the run folder, and the
blocks run there.

The tutorials' programs listen on 127.0.0.1 and on the ports the tutorials
name, not on a loopback address of a role: a tutorial is a reader's one
machine, and the suite runs it as written, alone on the lane under its lock;
the preflight refuses a port that is taken, since the lane's network is the
build host's too. On the lane's kernel NVMe host, which is the build host's
kernel, the tutorials' controllers are those of the all-in-one tutorial's
host NQN, of the cdc's address and of the CSI driver's subsystems under the
lane's own host NQN; the suite disconnects those alone, by device, never
every controller. A run starts only when the kernel holds no discovery
controller at all, since the all-in-one tutorial's teardown disconnects by
the discovery NQN. The tutorials' processes are those whose program file
lies in a run folder of the suite; `dnv_tgt` is found by its file, not by
its name. Both parts run under one suite name, so that a cleanup-only run of
either puts back what either left.

**The all-in-one part** runs `tutorial_all_in_one.md` whole: the
prerequisites, the hugepages, the disks as image files, the control plane,
the two `dnv_tgt` processes and the agents, the cluster and its nodes, a
pool, a volume and its export, a host over nvme-stas, and the teardown.

**The CSI part** runs `tutorial_csi.md`, whose own blocks install a
single-node k3s on the lane, build the driver's image with podman and import
it, and uninstall k3s at their end. It first runs the prelude its tutorial
asks for: the all-in-one tutorial from its start through "Cluster and
nodes", with the CSI tutorial's gateway start, the block marked `replaces`,
in place of the all-in-one's, which the transcript says where that block
stands. Before the blocks run the suite writes the mark of a k3s a suite
installed, naming itself, which the csi suite keeps too (`csi.md` CSI1), and
its cleanup removes a k3s only under that mark. After the mark it puts in
place what the csi suite's cache on the suite's machine holds of that k3s
(`csi.md` CSI1): the release's binary where the tutorial's installer looks,
which keeps an installed binary whose checksum is the release's instead of
downloading it and replaces any other, and the archives of the sidecar
images the driver's manifests name in k3s's images folder, which k3s imports
when it starts, so that the rollout pulls none; what the cache lacks the
tutorial's commands download. Reason: the tutorial's commands still run as
written, while a slow release download or registry, which the lane meets,
no longer outlasts a block's time. While the part runs, k3s and its network
rules live in the network namespace the lane shares with the build host.

## Preflight

On the suite's machine: the tools the run calls, the parse and the plan of
both tutorials, and the archive when the run names one. On the lane, once
the lane is held and the sweep has run: the crash scan's proof on its
planted samples (Purpose); no process of the tutorials' programs, no kernel
controller of the tutorials and no discovery controller at all, no folder of
a `dnv_tgt` socket and no hugepage file of SPDK; no k3s and no mark of one;
every port the tutorials listen on free, and in the CSI part those of the
node plugin's health probe and of a k3s server too; and no save an earlier
run left. A tutorial installs its packages with no upgrade, so that it adds
what is missing and changes no tool the other suites run with; the preflight
logs the versions found.

## Cleanup

**The save.** Before the first block the suite saves what a tutorial changes
and its teardown may not put back: the installed packages, the masks of
nvme-cli's connector units, nvme-stas's files and the state of its two
daemons, the hugepage pool, the folders a k3s and podman make, k3s's network
links, the tables that iptables makes in nftables for k3s's network programs
and k3s's uninstall script empties and leaves, podman's named images, the
identity files under `/etc/nvme`, and the kernel settings a k3s changes when
it starts and its uninstall script leaves (`csi.md` CSI1), which reach the
build host, whose kernel and network the lane shares. The save lives beside the run folders, not in one, so that a
cleanup-only run still finds it once a run folder is gone. A reading that
fails fails the save, and a reading it could not keep is never written; the
save records last that it is complete, once every other record is written and
read back, and only a complete save lets the cleanup stop nvme-stas and run
the restore. A save that did not complete runs no block, so it leaves nothing
to put back.

**After the teardown.** When the last block has run, the suite reads the lane
before its own cleanup touches it, and fails the run on anything the
tutorial's teardown left that the tutorial says it removes: a process of a
tutorial's programs, a kernel controller of the tutorials, a folder of a
`dnv_tgt` socket, a hugepage file of SPDK, a hugepage pool other than before
the run, its surplus included, and a connector unit whose mask differs from
before the run; for the all-in-one tutorial, whose teardown puts nvme-stas's
files back and leaves its daemons stopped, a file of `/etc/stas` that differs
from before the run or a daemon that runs; for the CSI tutorial a k3s and a
named podman image the run added; and a reading that fails. Reason: the
cleanup below removes all of these, so a read after it cannot tell a teardown
that works from one that does not.

**Cleanup.** At the end, passed or failed, the suite removes the k3s its mark
names; then takes down what the tutorials left, in the order a holder goes
first: nvme-stas, when the save is complete, so that it connects nothing
again; the tutorials' kernel controllers, while their targets still answer;
their programs, the worker first, so that no converge rebuilds what the steps
after take down, then the agents, the control plane, and the two `dnv_tgt`
processes last; the socket folders once no `dnv_tgt` runs; and SPDK's files of
the processes gone. It then restores what the save kept: the masks, the
packages the run added purged, nvme-stas's files and daemons, the folders and
links a k3s and podman left (the kubelet's folder, which k3s's uninstall
script leaves mounted on itself, after its mounts, deepest first, and the
loop devices backed below it, which a raw block volume still mapped leaves),
the tables of iptables the run left that hold no rule (one with a rule stays
and fails the read back), podman's images the run added, the identity files
the run wrote, the hugepage pool and the kernel settings (a key the kernel did
not have before the run, made by a module k3s loaded, stays, as the module
does), and reads every reading back. The restore acts only on what the save
recorded: a step whose reading the save could not keep changes nothing and is
reported. Last come the lane mode's teardown and the lane's release, which
give the pool back, fetch the logs, remove the run folder and check that
nothing of the suite is left, before the run prints PASS. Any step that fails
and anything left fail the run. A restore that failed leaves the save on the
lane, which the next run's preflight refuses until a cleanup-only run has put
the lane back; a cleanup-only run does the cleanup above, runs no block, and
sweeps. A run that SIGTERM, SIGINT or SIGHUP stops before its exit handler
exits non-zero and logs no PASS; the handler's removals are best effort, as a
signal while they run, a dead terminal or tee or a full disk can end them
early; after a stopped or failed run, run the suite's `--cleanup-only`, as the
runner does after a failed run (`e2e_integtest.md` E2E6).

## Known limits

- The lane is a used machine, not a fresh one: a package, a module or a
  setting that the lane carries and a fresh Ubuntu lacks is not caught. The
  kernel modules the tutorial loads stay loaded, as the tutorial says.
- The CSI part is the lane's form of the CSI tutorial: a k3s of one node on
  the lane, which the tutorial's own blocks install and remove. A lane on
  which k3s cannot run cannot run the part, which is then recorded as not
  run, as the csi suite's fallback is (`csi.md`, Integration test plan).
- The checks read what a tutorial's text states, no more: a check the text
  makes in words alone ("a line with the machine's hostname") is read only
  as far as a fixed text can say it.
- A run with no `--archive` builds its release from the tree's commit alone,
  and the release target refuses a `dnv_tgt` that was not linked from that
  commit with a clean tree (the `Makefile` row of `layout.md`, Directory
  tree). In a tree with changes to tracked files the suite cannot link one,
  so there the run passes only with a product `dnv_tgt` linked from the
  committed tree before the changes, and changes to what the archive ships,
  the programs and `deploy/`, are not in the run; a run given `--archive`
  builds nothing and starts from any tree. The tutorials read no binary's
  version stamp, so the suite would not catch a wrong one.
- The tutorials' programs listen on the loopback of a machine whose network
  is the build host's too: a port the build host holds stops the run at its
  preflight.

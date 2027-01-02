# csi.md — dnv-csi, the CSI driver, and its suite

This document owns the Kubernetes side of dnv: `dnv-csi`, the driver that
connects dnv to Kubernetes through the Container Storage Interface (CSI),
the plugin API Kubernetes uses to create, attach and mount volumes, in
`cmd/dnv-csi/` and `csi/`, and the suite that proves it,
`integtest/csi_test.sh`. It leans on
`architecture.md` for the object model and the API contract, on
`gateway.md` for each call the driver makes, and on `cdc.md` for what a host
must do to follow a pool's cntlrs. Its Kubernetes words are the glossary's:
CSI driver, controller plugin, node plugin, storage class, persistent volume
claim, attach, stage, publish, sidecar, capacity object, topology segment,
lease, network policy, dnv name, follower and k3s. Here "the driver" is
dnv-csi, the machine a suite runs on is the suite's machine, and a stage is
the node plugin's call, not a step of a suite case, as the glossary's
entries for driver and stage say.

## The volume model

Every Kubernetes volume is a storage pool of its own with one thin device,
one subsystem and one namespace. The pool, the thin device and the
subsystem's NQN carry the volume's dnv name, the namespace uuid derives
from it, and the volume id Kubernetes stores names the cluster and that
name. The dnv name is the name Kubernetes gives the volume when dnv takes
it as a name (`architecture.md`, Common validation) free of the id's
separator and of "..", which the gateway refuses in the subsystem's NQN
(`architecture.md`, Common validation); any other name, longer than dnv's
names, with a character outside their set or holding the separator or
"..", which the spec lets a caller send, becomes its leading characters,
each one outside the set, the separator and the second dot of each ".."
among them made a dash, and a hash of the whole name, the same for the
same name, so a repeated create finds its objects; so every name the spec
allows makes a volume, mapped before any create. So every object of a
volume is found by one name, the per-pool limits on subsystems, namespaces
and hosts never bind, and the tenant promise of dnv holds per volume
(`architecture.md`, System overview). A volume costs the cluster what a
pool costs: its cntlrs count against the controller nodes' cntlr ceiling;
its sides, one per leg of each of its groups and one more for the new leg
of each repair or migration a group holds, against the disk nodes' side
ceiling; and the pool itself against the cluster's pool ceiling; so how
many volumes a cluster can hold follows from those ceilings and the node
counts, the free extents each volume reserves, the class's cntlr count, its
legs and the groups auto-grow adds to each volume (`architecture.md`,
Cardinality limits).

A storage class names one dnv cluster, the legs of every group and the
cntlr count of every pool. A pool has one slice, with its metadata group,
whose metadata region is sized for the slice's most data groups
(`architecture.md`, Storage pools), and a first data group of one part in
`volumeSteps` of the volume size, rounded up to whole extents, or of the
fewest extents above that whose group holds data and whose data covers the
volume in at most `MaxMaxDataGroups` groups (`volumeGroups`). A data group
holds less than its extents, its legs' superblock area and the rounding to
the mirror's region and the store's cluster taken off (`common.DataGroupSize`),
so the pool's `max_data_groups` is the number of data groups of the first
one's data size that cover the volume. A volume of more clusters than a
slice's store counts (`common.CheckStoreClusters`) is out of range before
any group is sized; the gateway judges the store's whole
`max_growable_size`, the metadata region with it (`architecture.md`,
Storage pools). The pool's `max_data_groups` data groups of that data size
cover the volume, so the gateway's volume ceiling, the slice count times
`max_data_groups` times the first data group's data size
(`architecture.md`, Thin devices), holds every volume the driver creates by
construction. Auto-grow adds a data group of that size each time the
pool's data use passes the mark the driver sets at every create,
`DefaultPoolLowWatermarkPct`, until the slice holds its
`max_data_groups` data groups and so covers the volume (`dnv-worker.md`
AR6); the metadata region does not grow. So a volume reserves its metadata
group's extents and one part in `volumeSteps` of its size when it is
created and the cluster can be over-committed; a write that needs a new
cluster of its full store while the pool's next grow has not landed waits in
the volume's gate for the grow, up to the pool's gate hold, and when no
free extent is left for its next grow it fails with Capacity Exceeded, as
on any full pool (Known limits). Every volume exposes
logical blocks of `BlockSize` bytes (`architecture.md`, Host view).

Attach sets the subsystem's allowed hosts to the node's host NQN alone, and
writes the node into an empty list only once the primary cntlr has cut
every host off the list: removed it from the subsystem, which ends its
controllers (`architecture.md`, Primary cntlr); detach empties the list,
which closes the subsystem to new connections and hides it from discovery
(`cdc.md` DS4), and returns once the primary cntlr has cut the old node, or
once the subsystem's record is gone (CSI10). The attach's wait, not the
detach's return, keeps the next node out while an old one is still
connected: Kubernetes may attach the next node before a detach has returned.
The node plugin follows the discovery log as a host must (`architecture.md`,
Host view): it holds a persistent discovery connection to every cdc address
of its own configuration, and to no other, connects every listed cntlr of the
subsystems it has staged, drops a path the cdc withdraws, and touches no
connection but those CSI15 names its own. It never talks to the gateway: the
controller plugin hands it the subsystem NQN and the namespace uuid at attach
time (CSI10).

## The driver

dnv-csi is one program with one subcommand per plugin; the controller
subcommand serves the identity service and the controller plugin, and the
node subcommand the identity service and the node plugin. Each is a thin
main over the library package `csi`: flags, a config file and the
environment are one thing, bound under the prefix `DNV_CSI`, as for every
daemon (`architecture.md`, Components: invocation reference). The
controller plugin takes the socket to serve (`--csi-address`), the
gateway's address (`--gateway-address`), the cdc addresses it puts in the
publish context at attach (`--cdc-addresses`; CSI10) and the bound on one
gateway call (`--gateway-timeout`). Both plugins take `--log-level`, one of
the three words of `log.md` R6, `info` by default, and change the log level on
SIGUSR1 and SIGUSR2 while they run (`log.md` R13). In a pod the plugin is
the first process of its container, and the signal is sent to it from the
pod's node, as root, at the pid the container runtime reports for the
container: a `kill` from a `kubectl exec` in a controller copy's container
is refused by the container runtime's AppArmor profile under the copy's
least rights, though the process runs as the same user. Whether a `kubectl
exec` in a node pod, which is privileged, may signal its plugin has not
been checked. A cdc address, in either plugin's list, is an IP literal and a port, an IPv6 address in brackets, since the
node connects to the addresses of its own list as the kernel's discovery
address, and the manifests give both plugins their list from one config
map (CSI19). The identity service reports the driver's name and its build
version (`common.BuildVersion`) and advertises the controller service and the
accessibility constraints (CSI13) from both plugins, since a capability
describes the driver, not the process that answers: the conformance test reads
it off the node plugin's socket before it drives a volume through the
controller plugin, and the sidecars read it off the controller plugin's.

CSI7. **The gateway is the controller plugin's only peer.** It holds one
plaintext connection to the gateway under the shared client chain and the
shared message limit (`grpc.md`, Wiring), and every gateway call is bounded by
the configured timeout, which is kept below what the provisioner sidecar gives
a whole create, since a create makes several calls. A detach's or an attach's
wait for the cut (The volume model; CSI10) is a series of such calls, and the whole call, every
attempt of its write and every wait of it, has one bound, set at the call's
start: the call's deadline or a bound of the driver's own, whichever comes
first. The attacher sidecar, as the manifests run it, gives every call a
deadline far shorter than the driver's bound, which holds a caller that gives
none, as the conformance test does, and is sized for an attach right after a
create, which waits for the primary's first converge at the pool's revision
and reads and waits again at each move the worker makes to that revision
while it builds the pool. The driver takes no flag for its own bound; the
attacher's deadline is the attacher's own `--timeout`, which the manifests
leave at its default. It never touches etcd and never talks to an agent or a
node: the primary's report reaches it through the gateway. A gateway code
passes through to the CSI caller behind a message that names the call; a
connection failure is UNAVAILABLE, which every sidecar retries.

CSI8. **The CSI services take the driver's own interceptor.** The gRPC
rules of the tree bind the dnv services only (`grpc.md`, Placement), and the
shared server interceptor logs every message, so the CSI services get a
chain of their own, under the shared message limit as every server of the
tree: it mints a trace id for each call, since the kubelet
and the sidecars send none, logs the method on the way in and the method,
the code and the duration on the way out, and never logs a request or a
reply, so nothing the kubelet may send as a secret reaches a log. The calls
Kubernetes repeats on a timer — the liveness probe's, the provisioner's
capacity poll (`GetCapacity`), and the kubelet's volume stats of each
mounted volume (`NodeGetVolumeStats`) with the capability call it makes
before them (`NodeGetCapabilities`) — log both records at Debug while they
succeed and their reply at Info when they fail, as a read is logged
(`log.md` R6, R9), so at the default log level a node plugin with mounted
volumes logs no record per volume per minute. The minted id
travels to the gateway on the shared client chain, so the gateway's records
of the calls a CSI call makes carry it.

CSI9. **Create makes four objects in order, each step repeatable.** The
pool, named as the volume: one slice, the class's legs and cntlr count, the
first data group and the `max_data_groups` of the volume model, dnv's
default auto-grow mark whatever the cluster stores, since a cluster's mark
can switch auto-grow off and the volume model needs it on, and the
cluster's defaults for the rest, its store's cluster size and its mirror's
region among them. The thin device, named as the volume and sized in whole
clusters of the pool's store: the required bytes rounded up, or the limit
rounded down when only a limit is given, or the driver's default when
neither is, and at least one cluster, the smallest volume dnv makes, and
OUT_OF_RANGE when no positive multiple of the cluster fits the range, or
when the volume is above a store's limit or no data group covers it (The
volume model), before the pool's step makes anything. The gateway takes a
size only as a positive multiple of the slice count times the larger of
the stripe unit and the store's cluster size (`architecture.md`, Common
validation), which for one slice is the cluster size, since no stripe unit
is above the smallest cluster size. The
driver reads the cluster's extent size, store cluster size and mirror
region on every create, ahead of the pool's step, as a one-slice pool that
names none takes its cluster's, and a cluster that stores a zero for any of
them is INTERNAL. The subsystem with the volume's NQN and no host. The namespace at
index one with the volume's uuid. A step that finds its object there reads
it back and goes on when it matches; a pool of another leg count is
ALREADY_EXISTS, the spec's word for an incompatible volume of the same
name, and so are a pool of a slice count other than one, of a store cluster
size other than the one the create read from the cluster, since the thin
device is sized in that cluster's units, or of a `max_data_groups` other
than the volume's, since its slice grows to hold the volume only up to that
count, a thin device of another size and a namespace that is not the
volume's; a pool's cntlr count is not compared, since
an operator may add or delete cntlrs; a pool still being deleted under the name
is ABORTED, so the caller retries once the drain has removed it. The create
returns once the four records exist; the node plugin waits for the device. A
delete removes the objects in the reverse order, each step repeatable: the
namespace, the subsystem and the thin device, then the pool, last since its
delete is refused while a user-created object remains (`architecture.md`,
Storage pools); the worker drains the rest (`dnv-worker.md`, The sp drain). An
object already gone is done, and so is an id that names no volume of this
driver. The gateway refuses the namespace's delete both when the pool is
already deleting and while a transfer names the namespace as its origin
(`architecture.md`, Transfers), so a refused namespace delete reads the pool:
one already deleting or gone is done, and otherwise the refusal is passed on,
since the transfer is the operator's to end.
A create from a snapshot or another volume is refused.

## Attach and detach

CSI10. **Attach sets the host list to the node alone.** A node id is the node's
host NQN, which the node plugin reports and the controller plugin checks the
form of: an id of another form names no node of this driver, NOT_FOUND. Attach
reads the volume's subsystem: the node already alone in the allowed hosts is
done; an empty list is set to the node; another node in it is
FAILED_PRECONDITION, the spec's word for a volume published elsewhere under
single-node access, naming that node. The reply's publish context carries the
subsystem NQN, the namespace uuid as the record holds it, and the cdc addresses
of the controller plugin's configuration joined by commas, which the node
plugin does not read (CSI15); the key stays, so that every publish context
Kubernetes holds keeps one form. The volume context of a create carries the NQN
and the uuid as well, and, for a volume asked for as a filesystem by every
capability of the create, the driver's mark that it may format the volume
(`ctxMayFormat`, CSI17). Detach takes the node out of the list, which empties it,
or empties it outright when no node is named; a subsystem or a pool that is
gone, an id of another form and a node id that is no host NQN, which no attach
put on a list, are done at once. Each of the two reads the pool's revision,
then the subsystem, and, when the list changes, writes it with that revision as
its token (`gateway.md` GW6): a write the gateway refuses as stale ran over
another change of the pool, another attach or detach among them, so the call
reads and decides again, a few times, and then answers ABORTED for the caller
to retry, but for an attach whose write waits for the cut, which reads and
decides again until its call's bound (below); any other refusal is passed on.
So two attaches of one volume to two nodes never both succeed, and a detach
that runs late finds its node gone and leaves the next attach to another node
alone; a late detach cannot tell an attach of its own node apart from the one
it was asked to undo.

The detach then waits for the cut, the primary cntlr's removal of every
host off the list from the subsystem, which ends each such host's
controllers (`architecture.md`, Primary cntlr), and an attach that puts its
node on the empty list waits for the same cut before its write, at the
revision its attempt read, whose list is empty; an attach that writes
nothing does not wait. The attach's wait is exact: a poll that reads the
pool, or a report, past that revision ends the attempt, which reads and
decides again with the new revision as its token and its target, as a
stale refusal of its write does, since the worker sends the primary the
latest revision alone (`dnv-worker.md` RW3) and a report at the revision
read may never come; so the attach never writes under a token without an
OK report at that token's revision made in the same attempt. Such attempts
count against no limit, so the moves the worker makes to the revision while
it builds a pool do not end the attach; the call's one bound (CSI7) does.
Reason for the attach's wait: Kubernetes' forced detach, by the
out-of-service taint, attaches the volume to the next node as soon as one
detach call has failed, while the detach that its timeout ended has taken
the old node off the list and its cut has not held, so only the attach's
own wait keeps the next node from being let in beside a host whose
connection still stands (the Kubernetes suite's detach case shows the
order). The detach's revision is the one its write made, the token's plus
one, since a write bumps the pool's revision once (`architecture.md`,
Revision keys and the sync fan-out); a detach that writes nothing, its node
already off the list as when Kubernetes repeats a detach, waits all the
same, for the pool's revision its first poll reads, which comes after its
subsystem read, so that another detach of the node that landed between the
two reads is in it. Each poll reads the pool, takes its primary from the
pool's cntlr list, when the list names one, and asks the gateway for that
cntlr's report (`gateway.md`, Cntlrs and inspects); the wait ends once a
report made at the wait's revision, or for a detach a later one, reads the
volume's subsystem row OK, a later revision counting for a detach since the
worker sends the primary the latest revision alone (`dnv-worker.md` RW3).
An OK row means the primary took the hosts off the list and no waiter for
their controllers runs, not that no controller is left: the waiter ends at
its bound, and an agent restart ends it, with the row OK while a removed
host's controller may still stand (`cnagent.md` CN33 and Known limits;
`architecture.md`, Primary cntlr, step 6; Known limits below). A report older than the revision, a row that is not
OK or is missing, an agent that answers no rows, a pool with no primary, a
failed inspect, its NOT_FOUND for a cntlr replaced during the wait among
them, and a pool read that fails but with NOT_FOUND each mean another poll,
and the polls of one call keep the poll period apart across its attempts,
so a pool that moves often, or a report ahead of the pool's revision, makes
no busy loop. Each poll takes the primary afresh, so the wait follows a
failover; standbys are not waited for, since they serve no IO. A pool or a
subsystem that is gone and a pool being deleted end a detach's wait as
done: what is gone takes no attach, and a pool is deleting only once it
holds no subsystem (CSI9); an attach's exact wait reads them as a move
instead, so that its next attempt's own reads answer NOT_FOUND and no write
goes out without an OK report at its token's revision; the cn agents' sweep
takes down a subsystem whose record is gone (`architecture.md`, Teardown by
sweep), and the sp drain takes down the rest of a deleting pool
(`dnv-worker.md`, The sp drain), so a host still connected can keep its IO
until then. The call's one bound (CSI7) ends the call wherever it is, in a
wait or in a gateway call of an attempt, with DEADLINE_EXCEEDED, or
CANCELED where the caller ended the call first, as the attacher sidecar
does at its own deadline, naming the volume, the call, the node and the
last state the polls saw, the last report and any gateway call that failed
after it, and Kubernetes repeats the call, which waits again. So a pool
whose primary's agent does not answer holds the detach until the agent
answers or a failover makes another cntlr the primary, and the attach to
another node waits as long, so no other node gets the volume meanwhile.

## Capacity

CSI11. **Capacity is the gateway's answer.** The plugin asks the gateway's
capacity read for a pool of the class's shape — its legs, its cntlr count
as the class states it, the gateway's default where it states none, as a
create sends it, one slice, and `maxVolumeGroups` data groups, the most
`volumeGroups` gives any volume — and does no capacity
arithmetic of its own: which nodes count, the limits, the locations and the
largest first data group are the gateway's (`architecture.md`, Clusters,
GetClusterCapacity), so the driver and an operator's `dnvctl cluster
get-capacity` read one answer. The available bytes are the answer's
placeable bytes. The largest volume is the one whose first data group, one
part in `volumeSteps` of it, is the largest first data group the answer
names, never above the available bytes; it is always reported, zero
included, since an absent one means no bound per volume. The answer names
only a first data group that holds data, so such a volume gets that first
data group and the `max_data_groups` that cover it (The volume model). Both
are estimates, as the gateway's answer is: the available bytes can be
over-promised, since a volume reserves its metadata group's extents and one
part in `volumeSteps` of itself (The volume model). The driver asks for the
most data groups it gives a volume, so the largest volume it reports has a
pool whose metadata group is no larger than the answer assumed, and that
pool fits where the answer says so; the answer can fall short of the true
largest volume by the difference of two metadata groups. A create does not
check them: whether it builds a claim
depends on the gateway's placement, which draws each slice's metadata group
first and at random and can take a retry. A cluster that does
not exist has nothing free: both answers are zero, not an error, since
Kubernetes asks the capacity of every class on a timer and a class may name
a cluster still to be created; a create in it is the class's error (CSI12).
A reply that carries no space answer, which a gateway older than the plugin
sends, is `UNAVAILABLE`, not zero: the provisioner then leaves the capacity
object as it last wrote it, where a zero would stop every claim of the class
that waits for its pod's node. Any other refusal of the gateway is the
call's.

## Parameters and capabilities

CSI12. **Three parameters, single-node access, two filesystems.** A storage
class carries the cluster name, with the gateway's default when absent, the
legs of every group, `legs`, a decimal count from `MinLegCntPerGrp`, a mirror
of one leg and so no redundancy, to `MaxLegCntPerGrp`, with
`DefaultLegCntPerGrp` when absent, and the cntlr count, with the gateway's
default when absent; a `legs` value that is no such count is
INVALID_ARGUMENT, naming the range; a cluster that does not exist is
INVALID_ARGUMENT on a create, the class's error; any other key is
INVALID_ARGUMENT, so a typo never passes silently, except the keys
Kubernetes reserves for itself, which are ignored, since the provisioner
strips them from a create but hands them over whole with a capacity query. A
volume capability is a single-node access mode, in every form the spec has
for one node, and a block volume or a mount volume of ext4 or xfs, ext4 when
no filesystem is named; a multi-node mode or another filesystem is
INVALID_ARGUMENT on a create and leaves a validation unconfirmed with the
reason. The controller plugin advertises create and delete, publish and
unpublish, and get capacity, and nothing else; the volume list, snapshots,
expansion and modification are not served.

## The node plugin

The node subcommand runs on every Kubernetes node that may mount a volume. It
takes the socket to serve (`--csi-address`), the cdc addresses it follows
(`--cdc-addresses`; CSI15), the two identity files
(`--hostnqn-file`, `--hostid-file`), the bound on a stage's wait for the device
(`--device-wait`) and the follower's period (`--sync-period`). Everything it
does to the node goes through the OS client, the one path to the operating
system (`osclient.md`): nvme-cli for what the kernel takes as a command, the
mount tools, blkid, the direct read of a volume's start, the filesystem
makers, the exclusive open of a volume's device (CSI16), the sysfs and mount
table reads, and one sysfs write, a path's ctrl_loss_tmo (CSI14). It holds
two OS clients, each with `DefaultOsClientLimit` command slots: one for the
NVMe side, the follower's connects and drops, the stage's wait for the
device and the unstage's disconnect among them, and one for the mount side,
the mount tools, blkid, the direct read, the mount table and the exclusive
open, so that the mount side's commands of stages and unstages that wait
for IO, which a kill cannot end, never leave the follower's connects, which
would end that wait, without a slot (CSI16).
Only the kernel's event socket is the plugin's own, since the OS client has no
socket. The plugin reports nothing to dnv, and the worker's reactions read the
agents' reports and the stored records, never a host (`architecture.md`,
Automatic reactions), so no reaction fails over a primary the worker reaches
but the node cannot, at the cntlr's address, and the node's IO to the volume
queues while a standby's path is left (`architecture.md`, Host view) and
otherwise waits with no error, since the plugin's connect never gives up
(CSI14); on a pool with an enabled standby of a zero
health epoch the operator ends that by disabling first each such standby
that a node using the pool cannot reach, since `dnv-worker.md` AR5 elects
among such standbys by what their agents reach of the pool's legs, then by
`cntlr_id`, whatever the nodes see, and a standby's
disable starts no failover, then, while such a standby that every node
using the pool reaches is left, the primary (`UpdateCntlrEnabled`), which
starts a failover with no threshold wait (`dnv-worker.md` AR5), and by
enabling each disabled cntlr again once every such node reaches it, since a
disabled cntlr is never a candidate (`dnv-worker.md` AR3) and an enabled
one is; where none that every such node reaches is left, the operator
disables nothing more and enables again each standby it disabled, since on
a pool with no such standby a disable starts no failover
(`dnv-worker.md` AR5) and takes the primary out of the discovery records
(`architecture.md`, Cntlrs), so the follower drops the node's last path and
the mount does not survive it (CSI14; `operations.md`, A fault only a host
sees).

CSI13. **The node id is the host NQN, and every node is in one topology
segment.** The plugin reads the node's identity files at start and refuses
to start when either is missing, empty or not a host NQN, naming the file
and the fix: on a node whose connections carry an identity, the one they
carry, which sysfs shows, and on a node with no connection the commands that
generate the pair. It then reads the node's kernel as sysfs shows it and
refuses to start, with one error that names each fact it read wrong and its
fix, when native NVMe multipath is off or not built, since
without it the loss of one path takes the device the mount uses, or when the
NVMe over Fabrics device is missing, through which every connect goes and
which nothing loads on demand; a read of either that fails refuses as well.
It does not read the NVMe/TCP module, which the kernel loads at the first
connect, and it loads nothing: from the pod a module the kernel could load cannot be told from one
it lacks, and a module named at boot is the one fix that holds after a reboot
(`operations.md`, A Kubernetes node plugin that does not start). Last, it
reads the node's controllers (CSI15) and refuses to start, dropping nothing,
when a controller of the driver's NQN prefix that the kernel still counts as a
path shows a host NQN other than its identity files', naming a few such
connections with the fix above: a plugin under a new host NQN would hear from
the cdcs, which list a subsystem only to the hosts on its list, no path of the
volumes attached under the old one, and drop their paths as after a detach.
It does not compare the host id. A kept host NQN with a new host id drops
nothing, as the plugin reads the cdcs through the discovery connections it
holds under that host NQN and they list its paths; but every new connect of
the node fails while its old connections hold the old pair, so the node
makes no path to a cntlr it did not reach before, as a cntlr replacement's
new cntlr (`scope.md` entry "A Kubernetes machine
whose host id changes while it keeps its host NQN makes no new path"). Every
connect
carries both the host NQN and the host id, since the kernel keeps a one-to-one
map between them.
The files are the operator's; the plugin never writes them. With its id the
plugin reports one topology segment, the same on every node, since a dnv
volume is reachable from every node that runs the plugin: the segment says
nothing of its own, and it exists because the provisioner sidecar deletes a
capacity object whose node selector is empty as soon as it has made it, so
a driver without a segment has no capacity objects at all (CSI19). A create
ignores the topology requirements it is sent, which can only name that
segment, and names no accessible topology for the volume, which Kubernetes
reads as every node.

CSI14. **The plugin's own connect, which never gives up.** A node's path to a
volume is made by nvme-cli with the node's identity and a reconnect that never
gives up, and the kernel's defaults for the rest. So a mount survives an
outage of every path, however long, since IO waits and the kernel reconnects
onto the same device: a controller node refuses a connect it cannot take —
to a subsystem it has not built again, as on a controller node that comes
back holding other volumes' cntlrs, past a cntlid slot that has run out
(`architecture.md`, cntlid slots), or from a host off the list — with no
do-not-retry mark, so the kernel goes on reconnecting until a connect is
taken. A node that a detach took off the subsystem's list, whose
connections the cut ended (CSI10), reconnects the same way and is refused
each time, so its IO waits, with no error and never reaching the volume,
until its own plugin drops the path, which it does once the cdcs list no
cntlr of the subsystem to it (CSI15), or the operator disconnects it. A mount
does not survive the drop of its last path: the kernel deletes the
controller, and a later connect to the subsystem makes a new namespace device,
which the mount does not follow. The cost of a reconnect without end is that IO
to a volume none of whose cntlrs comes back waits for ever, with no error; a
pod blocked in it cannot be killed, and the operator ends the wait with `nvme
disconnect -n` of the volume's subsystem on the node (`architecture.md`, Known
limits; `operations.md`, A Kubernetes mount that lost its last path). The
follower takes every path of a staged subsystem as its own, whoever made it,
so at each pass it reads each such path's ctrl_loss_tmo in sysfs and sets a
limited one to no limit, by writing -1 straight into the attribute, which the
kernel takes as a reconnect that never gives up, after it has read the
controller's subsystem and address again, as a drop does (CSI15), since the
pass's list was read before its log reads; it logs
`csi path loss limit lifted` with the old limit:
a path that nvme-cli's own connect unit or a person made gives up after 600
seconds at nvme-cli's default, which would end the promise above. A kernel
that shows no such attribute is left as it is; a read or a write that fails
is the pass's failure, at Warn, and the limit stays. The operator still
switches nvme-cli's unit off on a Kubernetes node, so that the plugin is the
only program that connects the node's paths (`operations.md`, Give hosts the
cdc addresses). The
follower keeps a withdrawn path until a listed cntlr's path shows the volume's
namespace, or until the cdcs list no cntlr for the subsystem (CSI15), so on a
pool of one cntlr a cntlr replacement, whose new cntlr the cdc lists before its
agent has exported the subsystem, keeps the old path until the new one has
joined the device; the new one cannot join while the old path holds the
CNTLID the replacement's controller node gives the connect, since the kernel
takes no second controller of one CNTLID in a subsystem, and the old path
then stays, its IO waiting and its reconnects refused, until the operator
disconnects it (`architecture.md`, Known limits). Each path holds at most the
controller node's cap of IO queue pairs per controller, one per CPU up to the
cap, plus its admin queue (`dataplane.md` DP7): the cap binds this connect
too. Each connect and each of the two discovery reads of CSI15 runs under the
OS client's soft bound on a command (`osclient.md`, RunCommand), since the
follower runs them one at a time and one that hangs would hold up
every stage of the node. The bound ends a hang of nvme-cli and a wait the
kernel lets a signal end, as the TCP connect and the first message of a
connection, and no wait the kernel holds whatever the signal: the Connect
command of a path or of a discovery connection to a cntlr or a cdc that took
the TCP connection and does not answer, which lasts up to the kernel's admin
timeout, and the discovery log read, a command on the persistent discovery
connection that a cdc which keeps that connection and does not answer holds
until the kernel's error recovery of the connection ends it: once the
connection's keep-alive fails, or, while the cdc still answers the keep-alives,
once the read's own admin timeout passes, the distribution kernel the lab runs
starting that recovery half a keep-alive period late, so the wait comes to
about a minute or a little more (CSI15). A disconnect has no bound, the stop's
included: the kernel's delete runs to its end whatever the signal, and a kill
would only make a delete that was done look failed. A connect that fails, or
that the bound ends, counts as made when sysfs then shows a controller of the
subsystem at the cntlr's address under the node's host NQN that is not being
deleted or dead, one for which the kernel would refuse a second connect,
whatever nvme-cli printed; the connect reads none of nvme-cli's words. The
plugin reports no volume health, so nothing in the driver or in Kubernetes acts
on a dead mount, and the operator ends it. A filesystem volume's publish binds
whatever is mounted at the staging path, with no read of the device under it,
and a stage that finds the volume mounted there takes that mount as it is
(CSI17), so a pod the kubelet starts on the node while a dead mount stands
there is given the dead mount, whether the kubelet publishes over the standing
stage or stages again first: the operator stops the volume's pods on the node
and starts them again only once the kubelet's unstage has unmounted it.
A block volume's publish binds the device its uuid link names at that
publish, so a new pod gets the new device (`operations.md`, A Kubernetes mount
that lost its last path). A stage connects to every
cntlr the cdcs list for the volume's subsystem and repeats the connects, since
the cdc lists a subsystem before its cntlrs have built it, until a pass ends
with no error or the node holds a path to the subsystem, a standby's included,
and a stage whose wait runs out first is UNAVAILABLE; a cntlr still refusing
when the connects end is handed to the follower's loop at once, whose retry
timer tries it again a second later and then at delays that double up to the
follower's period (CSI15), so the wait the stage has left covers those retries
while they come within it, as the first ones do at the defaults; the stage then
waits for the volume's device link by uuid under the disk-by-id directory,
which appears once a path is live and optimized. A volume whose link does not
come within the wait is UNAVAILABLE, and the kubelet calls again.

CSI15. **The follower.** The plugin keeps the set of subsystems it has staged
and follows the cdcs of its own configuration, read once at its start, and no
other; it holds one persistent discovery connection to each, and on every
trigger reads the discovery log through each of them, then for every staged
subsystem connects a listed cntlr the node has no path to and drops, by
controller, a path to a cntlr no cdc lists any more, which is the node's part
of the failover contract (`architecture.md`, Host view). It drops such a path
only once the node holds a path to a listed cntlr under which the kernel shows
the volume's namespace, a path connected in the same pass counting from the
next one and a path being dropped not counting, or when the cdcs list no cntlr
for the subsystem, which a detach leaves (CSI10): a cntlr that replaced the
withdrawn one but still refuses the connect, or whose path has not yet joined
the multipath device, does not cost the volume its last path. A drop goes by
the controller's device name, and the kernel gives a later connection the
lowest free number, the name of a controller that is gone among them; the
drop runs apart from the pass that decided it, once a drop slot is free, by
a name read at the pass's start, before its log reads; so right before its
disconnect it reads the controller's subsystem and address again
and drops nothing, logging `csi path drop skipped`, when they are no longer
the path's: another volume's path would otherwise go. The read and the
disconnect each wait for a slot of the NVMe side's OS client, so the time between them
stays short only while slots are free. A cdc's log counts as its answer only when it holds
the record of the cdc itself, which every log page of a dnv cdc holds first
(`cdc.md` DS12): a log without it, an empty list included, cannot be read and
holds the drops, since read as a list it would say that the cdc lists no
cntlr for any staged subsystem, and with one cdc in the list every path of
every volume in use would go.

The triggers are a stage; one pass when the loop starts, so a plugin that
restarted acts at once on a log that changed while it was away; every
change event of an nvme controller, read off the kernel's event socket,
among them the discovery-log-change notification and the notice of a
controller's connect or reconnect, but not a controller's add or remove
event, which a connect that fails makes, so a refused connect does not
start the next pass at once; a retry timer; and a timer of the follower's
period as the safety net. The retry timer runs one more pass after a pass
that failed, a cdc it could not reach or read included, or that held a
drop back only because no listed path shows the namespace yet, for which
no event comes: a path's namespace device sends none. Its delay starts at
a second, doubles after each such pass up to the period, and starts again
from a second after a pass that a stage or an event began, since news can
end what held the passes back, and after a pass that leaves nothing to
retry. The event socket survives a receive overflow, which starts a pass,
since events were lost, and any other failure, which starts a pass as well
and after which the socket is opened again after a pause that doubles up
to the period, its opening starting one more pass for the events lost
meanwhile; each receive returns within a second, so the loop sees its
stop, and a failure of the socket logs a sync error.

A stage, a pass, an unstage's forget and drop of the discovery connections, and
the stop's drop run one at a time, so an unstage that empties the set never
drops the discovery connections under a stage of another volume, whose pass
would read no log and hear no change notice until a later pass opened them
again. The connects, the discovery connects and log reads, and the last
unstage's drop of the discovery connections run inside that order, so a wait
the kernel holds whatever the signal (CSI14), a Connect command or a log read
to a cntlr or a cdc that keeps its TCP connection and does not answer, or the
delete of a connection to one, holds every stage and every pass of the node
for about a minute or a little more, and a cdc twin whose machine stops
without closing its connections costs every node one such wait besides holding
its drops (`architecture.md`, Known limits). The path drops run outside that
order, tracked by controller, at most a fixed number at once, since an
`nvme disconnect` of a target that vanished can wait out the kernel's admin
timeout: no other volume's stage waits for them, a pass does not start a
second drop of a controller being dropped, an unstage waits for the drops of
its own volume and then disconnects the subsystem outside the order too, a
disconnect neither tracked by controller nor counted in that number, and a
stage of a volume whose unstage still runs waits for it.

A cdc that cannot be reached, or whose log cannot be read, holds every drop off
and leaves the connects to the others, since twins exist so that one can be
down; a pass that read no log drops nothing: an answer that is missing is not
an answer that the cntlr is gone. A log whose output is empty, or is not
nvme-cli's JSON with its list of records, cannot be read: every dnv cdc lists
itself first in every log (`cdc.md` DS12), so a real answer is never empty. The
plugin's discovery connections are those under the node's host NQN to a cdc of
its configuration, and it uses and drops no other; a connection another tool
made to the same cdc under the same host NQN cannot be told apart from the
plugin's. After a restart the plugin reads the staged subsystems back from
sysfs, those of the driver's NQN prefix with a controller under its own host
NQN or under none; a controller under another host NQN that the kernel still
counts as a path refuses the start (CSI13), and one being deleted or dead
stages nothing. It follows the configured cdcs from
the start, so a configured cdc that cannot be read holds the drops off after a
restart as before one, whichever shard codes each cdc serves. A discovery
connection under the node's host NQN to an address the configuration does not
name, as one the plugin opened before its configuration changed, is another
tool's: the plugin neither reads nor drops it. The list is the node's alone and
is read once: a change of it takes a restart of the plugin, since the
environment of a running pod does not follow its config map, and a list that
omits a cdc serving staged volumes drops their paths at the first pass in which
the listed cdcs answer, since they list no cntlr for those subsystems, which
reads as a detach; so the list names a cdc of every range that serves the
cluster's volumes (`architecture.md`, Known limits; `operations.md`, Change the
cdc addresses of the Kubernetes driver). The plugin touches no path of a
subsystem that is not its own.

CSI16. **Nothing staged, nothing connected.** The last unstage drops the
subsystem's paths and the persistent discovery connections with them, each
discovery connection even when the drop of another fails, and so does a stop
of the plugin with nothing staged; a stop with volumes staged
leaves every connection in place, since the data path must outlive the
plugin's pod. A stage that fails with a final code, after which the kubelet
counts the volume as not staged and never unstages it, leaves the set at once,
with its paths, and with the discovery connections when nothing else is staged,
as the last unstage does; a code after which the stage may still be running
keeps it, as does a mount at the staging path, which an earlier stage made, a
mount table that cannot be read, since a missing answer is not an answer that
nothing is mounted, and a device something still holds (below).

An unstage drops the paths only once nothing holds the volume's device: after
its unmount it opens the device for exclusive use (`osclient.md`,
OpenExclusive), which the kernel refuses while anything holds the device for
exclusive use: any mount of it, the one an unmount still tears down while it writes the file
system's unwritten data included, a copy of the mount that another mount
namespace keeps, which no mount table the plugin reads shows, and a block
device stacked over a raw block volume, as an LVM volume, a software RAID
array or a cache device, that the node's own tools made of what a pod wrote
there. While the open is refused
the unstage fails FAILED_PRECONDITION, naming the device as still held, and
keeps every path and the subsystem in the staged set; a device that is gone
has no path left to keep. A call that ended first answers its end,
DEADLINE_EXCEEDED or CANCELED, not a hold it never read: one whose unmount
outlived it, as the command returns only once the umount process exits
(`osclient.md`, RunCommand), killed then by the signal the call's end sent,
and one that ended between the unmount and the open. No two of a volume's stages and unstages run side by side: a try that
comes while another of the volume runs is ABORTED, naming what runs, and
runs no command, so a stage or an unstage whose command waits for IO keeps
its volume, and the kubelet's tries that follow each deadline take no
command slot; without the lock each try of a stage whose blkid waits
would leave one more command waiting, one every two minutes, and take all
of the mount side's slots in about an hour. A stage that
fails with a final code drops its paths only after the same open, so a
device still held keeps them there too. The reason: an unmount takes the
mount out of the table before it writes the file system's unwritten data,
which waits while no cntlr serves, so the kubelet's deadline can end the
call while the unmount still runs, and its next try, reading the table
alone, would find nothing mounted and drop the paths, and the kernel would
fail those writes. What it leaves: a volume whose device something else on
the node holds stays on its node, attached, until that holder goes (Known
limits); and each volume whose command waits still holds one of the mount
side's command slots until a path serves, so on a node where as many
volumes wait as there are such slots no other volume stages until one of
them ends.

CSI17. **Format only what is blank, mount by binding, repeat for free.** A
stage of a filesystem volume reads the device's filesystem and partition
table straight from the device: a device that carries the capability's
filesystem is mounted as it is, and a device that carries another, or a
partition table and no filesystem, is FAILED_PRECONDITION, since formatting
it would destroy data. A device in which blkid finds nothing and reports no
error is formatted with the capability's filesystem, ext4 when none is
named, only when the volume's context carries the driver's mark
(`ctxMayFormat`), and only once it is proven blank: its start,
the first MiB or the whole of a smaller device, read past the page cache,
is all zero. A device blkid finds nothing on, of a volume with no mark, is
FAILED_PRECONDITION, read no more than blkid's probe, the refusal naming
the mark and the record to write again with it. Reason for the mark: Kubernetes fixes a volume's kind,
raw or filesystem, when its record is made, and the driver makes no volume
from a snapshot or from another volume, so a volume the driver made for a
filesystem is new; a device used raw before, by a host or a pod, and given
to Kubernetes as a filesystem volume by a record written by hand, can
hold data past its start in a form blkid does not know, and its record
has no mark unless the operator gives it one on purpose. A read that
fails is UNAVAILABLE, so the kubelet stages the volume again and the
follower keeps its paths (CSI16), and a byte that is not zero is
FAILED_PRECONDITION. The reason: blkid gives the same silent answer when a
read of its probe fails as when it finds nothing, so that answer alone
would format over data; a thin device reads zeros where nobody wrote, so a
new volume passes; and the start holds the signatures of ext4 and xfs, the
two filesystems the driver makes, and of almost every other format. What
it leaves: a device whose data lies only past its first MiB, in a form
blkid does not know, under a record that carries the mark, is formatted:
a record written by hand with the mark, or a volume the driver made for a
filesystem whose device was written raw before its first stage, through
a second raw block record over the same handle or a host given its
subsystem by hand; and a first format cut off part way, by
the end of the stage's time or a restart of the plugin, can leave bytes at
the start that blkid does not take for a filesystem, so every later stage
of that volume is refused until an operator zeroes its start
(`operations.md`, A Kubernetes volume the node plugin will not format). The
plugin makes xfs with the maker's profile of the oldest kernel series a node
may run (`xfsProfile`; Deployment), which names every feature the maker
knows, on or off, so the image's maker makes nothing that kernel cannot
mount, whatever its own defaults, and ext4 with the maker's defaults, which
that kernel mounts. A device already formatted is never formatted again, so
a volume keeps the features it was made with. The xfs maker refuses a device
smaller than 300 MiB, so such a volume's stage fails. A block volume is never
formatted or mounted at stage. Publish bind-mounts the staging path at the
target, read-only when asked, and for a block volume makes a file at the
target and bind-mounts the device node onto it. A read-only bind takes a
second mount, a remount of the bind read-only, so a publish whose remount
failed, or a plugin stopped between the two, leaves the bind read-write in the
plugin's own mount table: a repeat of a read-only publish that finds it so
runs the remount and answers its result, so that the plugin answers done only
for what it did. The remount changes the plugin's own mount alone: the copy of
the bind that reaches the host through the kubelet's directory, mounted both
ways, keeps the flags it had, and a write to a device node passes a read-only
bind, so what keeps a pod from writing is the read-only flag Kubernetes puts
on the container's mount. A read-write publish whose target is read-only is
done: a bind takes the read-only flag of its source, and the volume's mount
options can make the staging mount read-only. Unpublish unmounts the target
and removes it, a directory with a plain rmdir, never recursively; unstage
unmounts the staging path. Every step reads the mount table first, so a
repeat is done, as the spec asks, and a capability the driver does not serve
is FAILED_PRECONDITION at stage and publish, the spec's word for a capability
the volume does not support. A stage that finds the capability's filesystem
mounted at the staging path mounts nothing and does not compare the device
under that mount with the volume's device, and of the staging path a
filesystem volume's publish checks only that something is mounted there,
refusing when nothing is, and binds that mount with no read of its device, so
a mount whose device is gone stays the one publish binds until an unstage
removes it (CSI14). The
used-space report reads a mounted filesystem's totals in bytes and inodes
through the OS client, and a block volume's size alone.

## Deployment

The driver ships as one container image and plain manifests in `deploy/`:
one file per Kubernetes object, and the Dockerfile beside them. It promises
Kubernetes 1.34 and newer; the lab proves it on the k3s release the suite
pins, with the sidecar images the manifests name.
The image is the Ubuntu release the lab runs with nvme-cli, the mount tools,
blkid and the two filesystem makers, plus the one binary; the pod's command
names the subcommand. Every Kubernetes node that runs the node plugin runs a
kernel of the 6.1 series or newer: the plugin formats
xfs with the maker's profile of that series (CSI17), and the image's build
fails on a base whose xfs maker has no such profile; the plugin reads no
kernel release, since an older kernel refuses an xfs mount with its own error
and loses nothing. Native NVMe multipath is on, and the NVMe over Fabrics
module, which nvme-tcp brings, loads at boot, since the plugin refuses to
start without either (CSI13). The manifests name the image by the
release's version, with no registry, and pull it only when it is absent, so a
lab imports it into every node under that name, and a user who publishes it in
a registry names it there in the controller and node manifests or maps that
name to the registry in every node's container runtime.
The kubelet directory is the one value of the node manifest an operator changes
per distribution, in its mounts and in the registrar's registration path, since
a distribution may keep the kubelet elsewhere; the manifest's header says where
it stands. The driver's namespace asks Kubernetes' pod security admission for
its privileged level, the one level that admits the node pods (CSI18), since a
cluster whose default level is stricter would refuse them with no sign but the
daemon set's events. The pods take the critical priority classes, which k3s
admits in any namespace; a cluster that admits them in kube-system alone
refuses the pods until the operator removes the class from the manifests or
allows it in the driver's namespace. Of dnv's services, the controller pod
reaches the gateway alone (CSI7) and the node pods the cdcs and the cntlrs'
ports; every other pod of the cluster reaches those ports, and the agents' and
etcd's, through its machine as well unless a network policy or the operator's
firewall blocks it (CSI20), and dnv authenticates no user and no host beyond
its NQN (`architecture.md`, Known limits), so a gateway bound to every address
of its machine is open to every pod and to the machine's network.

CSI18. **The node pods run privileged on their node's own network.** The kernel
keeps an NVMe/TCP connection in the network namespace of the process that made
it, so a connect from a pod's own namespace would die with the pod. The
kubelet's pod and plugin directories are mounted both ways, so the mounts the
plugin makes reach the host and the pods; the device and sysfs trees give the
plugin the volumes' devices and the controllers' state; the host's nvme
directory, read-only, gives it the node's identity, and is made empty where it
is absent, so that the plugin starts and its own refusal names the missing
files (CSI13). The registrar sidecar announces the socket to the kubelet, and
the liveness probe sidecar answers the kubelet's health checks for the node
plugin, on the node's loopback alone, so the node pod opens no port to the
network; the controller copy's probe answers at its pod's own address (CSI20).
The two run as root, the owner of the plugin's socket and of the kubelet's
registration directory, so they need no capability, and have none, no
privilege escalation, the runtime's default system call filter and a read-only
root; no container of the pod talks to the API server, so the pod mounts no
account token. The node pods take the node-critical priority, so that the
scheduler makes room for them and the kubelet's eviction under resource
pressure passes them by, and every container of the driver requests a little
CPU and memory and has no limit: a memory limit could kill the plugin in the
middle of a stage, and a CPU limit would slow the follower.

CSI19. **The controller plugin runs as two copies, each sidecar leading in one
copy at a time.** Each copy is one pod with the plugin, the provisioner, the
attacher and the liveness probe around one socket, and both plugins serve: the
plugin keeps no state of its own, a create is repeatable by name (CSI9), and
an attach or a detach writes under the pool's revision (CSI10). The
provisioner and the attacher watch Kubernetes' objects and would act twice on
each, so each elects one leader through a lease in the driver's namespace; the
two leaders can sit in different copies, and a leader whose lease runs out
stops, its container starting again as a follower. A lease is no fence: at a
handover the old leader acts until its own renewal deadline passes, a few
seconds in which both copies can act. CSI9's create by name covers a create
made twice, and CSI10's revision covers two attaches to two nodes and a late
detach against an attach to another node, but not a late detach after a new
attach of its own node: it takes the node off the list, as it cannot tell
the new attach from the one it was asked to undo (Known limits). When a
machine is lost, the other copy takes both leases within one lease time and
one retry of the sidecars' election. The copies prefer two machines, as a
preference and no rule, so that a cluster of one machine and a rolling
update on two still run both; they tolerate the control-plane taint, and
leave a machine Kubernetes cannot reach after the manifests' shorter
toleration rather than Kubernetes' default, so that a second copy runs
elsewhere soon after Kubernetes marks the machine unreachable, and a second
loss finds two copies again. No run loses a machine (Known limits). They take the cluster-critical priority, for CSI18's reason.
Every container of the pod runs as one unprivileged user, the owner of the
socket they share, with no capability, no privilege escalation, the runtime's
default system call filter and a read-only root. The pod keeps its account
token, which the sidecars need, and the plugin's container keeps it too:
hiding it from one container takes a token volume written by hand in the
others, and the plugin holds the gateway, the larger power. The sidecars'
rights within the driver's namespace, the leases, the capacity objects and the
lookup of the pod's owner, which every provisioner makes at its start, are a
namespaced role; their rights over the volume objects are a cluster role. The
plugin reads the gateway address and the cdc addresses from a config map, as
environment, and the node plugin reads the cdc addresses from the same map, so
the manifests of a cluster differ from the examples in that map, in the
storage classes, which name the operator's clusters, in the kubelet directory
where a distribution keeps the kubelet elsewhere, in the driver's image name
where a registry serves the image (Deployment), and in the addresses of the
example network policy, which stand as placeholders (CSI20). The driver object
asks for attach, no pod information on mount, the persistent lifecycle and
capacity tracking, since the plugin answers capacity; the leading provisioner
polls it and owns the capacity objects, for every class of the driver, those
with immediate binding included, since no scheduler needs those but the
capacity objects are the one place Kubernetes shows dnv's free space.

CSI20. **The driver opens one port per pod, and an example policy keeps other
pods off dnv.** The plugins serve their unix sockets alone; the controller
copy's liveness probe answers on its pod's own address, which the kubelet
probes, and the node pod's on the node's loopback (CSI18). Every other pod of
the cluster reaches dnv's ports through its machine unless something stops it,
and dnv checks no caller (`architecture.md`, Known limits).
`deploy/networkpolicy.yaml` is the example: one copy in every namespace whose
pods are not dnv's, `kube-system` aside where a dnv machine is a Kubernetes
node (below), an egress policy that lets the namespace's pods reach every IPv4
address but those of the dnv machines, and the API server's address and port
where a dnv machine runs it. The except list names every address of each dnv
machine, a Kubernetes node's pod bridge and overlay addresses and a docker
bridge included, since a dnv program bound to every address answers on each.
The policy is per namespace and allows only, so it allows all but dnv's
addresses. It names addresses, not ports, which keeps the list short and
closes a dnv program on whatever port it listens on, and so every other port
of a dnv machine too: the API server rule is the one way through, and it names
the API server's endpoint, which the policy sees after the cluster translates
the service address. Where a dnv machine is also a Kubernetes node, the
namespace's pods lose that node's own services with it: its kubelet, which a
metrics service in `kube-system` reads, any service on the node's own
network, and a node-local name cache, whose addresses sit on the node and so
stand in the except list. So `kube-system` takes no copy there, and a
namespace whose pods need such a service adds a rule for its address and port,
as the API server rule does. The cluster's name service otherwise needs no
rule: it runs in pods, whose addresses the first rule allows. The driver's
namespace takes no copy: its pods must reach dnv, the controller copies the
gateway and the node pods the cdcs and the cntlrs, and the node pods run on
their node's own network, which no policy holds. On k3s, whose embedded
controller enforces egress policies, the policy holds for a new pod within
about a second of its start, so its first connects can pass; network software
that enforces no egress policy, flannel alone, gives it no effect.

## The suite's dnv stack

This section, the Integration test plan's Preflight and its Diagnostics on
failure state the suite's stack as the product runs it, on the lane, in the
lane mode of the system suites (`layout.md`, Directory tree, The lane
mode): every role a set of processes on a loopback address of its own.

The suite deploys the dnv stack itself, as the e2e suite does, with its
own copies of the deployment verbs: etcd, the gateway, the worker and the
cdc on the control-plane role as the ssh user; two controller-node roles,
each a controller-node `dnv_tgt` and its cn agent; two disk-node machines,
each a disk-node `dnv_tgt` shared by three dn agents on image files of their
own, every dn agent its own location, passed at its node's create (the
default location is the host name, which every process of the lane shares:
`architecture.md`, Disk nodes); and a cluster with every node registered.
The node check of each node machine runs once its processes start: the rows
of the `dnv_tgt` itself, its binary, its process and its settings, must not
fail, and the rows the lane cannot hold by its nature, its one hugepage pool
shared by every `dnv_tgt` of the run, its one set of cores and a role with no
peer role's files, are logged (`dnagent.md` CM5). The host role is the lane's
kernel NVMe/TCP host, the one Kubernetes node, with nvme-cli's autoconnector
masked for the run. Every detach of the suite waits for a real cut (CSI10).
The stack listens on ports of its own on its roles' addresses. The suite
never builds a pool: the driver does, one per volume, so a pool of three legs
puts the six legs of its metadata group and first data group on six disk
nodes of their own in six locations, which the two machines' six dn agents
give, and the failover needs the second controller-node role. The storage
classes of the cases name the suite's cluster and two cntlrs: two legs on
ext4, two legs on xfs, one leg and three legs.

## Log records

The controller plugin logs `csi controller starting` with its endpoint,
gateway address, cdc addresses and build version (`common.BuildVersion`),
`csi controller serving` once it listens, and `csi controller stopping` when
it ends; the node plugin logs `csi node starting` with its endpoint, node
id, cdc addresses and build version, `csi node serving`
and `csi node stopping` the same way, and, since those are the moments the
failover contract turns on, `csi path connected` and `csi path dropped`
with the subsystem and the cntlr address, `csi path drop skipped` with the
same and the controller's name for a drop that found the name no longer the
path's, `csi path loss limit lifted` with the same, the controller's name
and the old limit for a path whose reconnects would have given up (CSI14,
CSI15), `csi discovery connection opened`
and `csi discovery connection dropped` with the cdc address, and
`csi follower sync error` with what failed when a follow could not finish or
the kernel's event socket failed: at Warn for a listed cdc it cannot reach
or whose log it cannot read, naming the cdc, since every drop waits and a
path that cdc alone lists is never learned until the cdc comes back or the
list is fixed, and for a path whose limit it cannot read or lift, naming the
path, since the limit stays (CSI14), and at Info for every other failure, which its next pass, its
timer, the stage's own retry or the socket's reopening clears, but for a
failed drop after a stage that failed or at the stop, which nothing retries
(`log.md` R6).
Every CSI call logs `csi request` with the method and `csi reply` with the
method, the code, the duration and, on a failure, the error, under the
trace id the interceptor minted, at Info, but for the calls Kubernetes
repeats on a timer, whose records are at Debug while they succeed (CSI8).
The gateway calls a CSI call makes are the shared client chain's records
under the same id, at Info, the one `GetClusterCapacity` of a capacity poll
among them, and a pool read for every poll of a detach's or an attach's wait
and at most
one inspect of the primary for each poll, each with its whole reply (CSI10);
both plugins log
`log level changed` too (`log.md` R13).

## The Kubernetes node

The suite's Kubernetes is a single-node k3s at the pinned version on the
lane, installed at each run's start and removed at its end (CSI1), its
components the suite does not use switched off. The lane's kernel host is
its one node: the node plugin runs there with the run's NVMe identity
(CSI2), and every pod of the suite runs there. The controller plugin runs as
one copy (CSI22). k3s and its network rules live, for the run, in the
network namespace the lane shares with the build host.

## Integration test plan

### Purpose — what the suite proves

The suite drives a single-node k3s on the lane and the dnv stack beside it,
with the driver deployed from its manifests and its image built on the lane.
It first proves the floor everything else stands on: the pinned k3s
installs and its node is Ready, the image built from the driver's recipe
reaches the node without a registry, and the driver's pods run from it. On
that floor it proves the driver: a claim becomes a pool that a pod reads and
writes, as a filesystem and as a raw block device of 4096-byte logical
blocks, its leg count the class's, over the whole range of the class
parameter `legs`, and an xfs volume is formatted with the profile of the
oldest kernel series a node may run; a volume written raw is refused a
stage as a filesystem whose record carries no mark that it may be
formatted; a failover under IO fails no write, the node drops its path to the old primary though every attach
names a dead cdc, and the data written before it reads back, for one pool at
a time, as the cut of a controller node that holds many pools is the e2e
suite's many-pools case's (Known limits); a node plugin away during a
failover drops the old primary's path at its start; a detach ends only once
the primary has ended the node's connection, which it cannot while the
worker is stopped, and the attachment stands until then; a node cut off
from every controller node keeps a volume's paths while the unmount of its
deleted pod still waits to write, though the kubelet asks again to let go,
and once the cut goes the data the pod wrote while cut off reads back; a
node keeps a volume's paths while another mount namespace holds a copy of
its mount, and drops them once the copy goes; several volumes live at once;
a fresh volume written from its first block to its last at the device's
speed, faster than its pool grows, in one pass whose writes past its grown
store wait for the grow, with no error, and which reads back whole;
the upstream conformance test passes; and every delete leaves nothing
behind, in the cluster, in any `dnv_tgt` or on the node.

**The checks it carries for the data plane.** A failover whose primary's
agent is stopped is a pause: its `dnv_tgt` serves on until the fence and
the lease end it, and no write fails. A detach takes the node off the
subsystem's hosts, and the primary's `dnv_tgt` admits the node until the
primary converges, then ends its connections, while the node's other
volumes are untouched. A full store holds a write that needs a new cluster
in the volume's gate until the grow lands, and the pool's growth goes on, one
data group per crossing of its mark, each from the total the one before
reached, until the store holds the volume.
A volume's logical blocks are 4096 bytes. Every delete gives back every
object of the volume in each `dnv_tgt`.

**The csi-local form.** Where k3s cannot run on the lane, the suite's
csi-local form runs without Kubernetes: the controller plugin a process of
the control-plane role and the node plugin a process of the host role, with
the run's NVMe identity, and the suite makes through their sockets the calls
Kubernetes would make, with a CSI caller of its own built from the tree's
module. It runs the cases volume, failover, detach, fill and sanity in their
one-machine forms; restart, unstage and many need the kubelet, and that form
does not run them.

The controller plugin's Go tests answer its gateway calls from a stand-in of
their own, `fakeGateway`, which keeps the plugin's clusters, pools, thin
devices, subsystems and cntlr lists in maps and answers with the gateway's
codes; it is not the dnvctl suite's fake gateway, which models no cluster
state and answers each method from its behavior file (`dnvctl.md`,
Integration test plan, The fake gateway). A difference between that stand-in
and the gateway shows only in this suite.

### Topology and parameters

The suite runs on the lane alone: every role flag names the lane, and a run
without the lane mode is a usage error. It uses one control-plane role, two
controller-node roles, two disk-node machines and one host, the node; other
role flags are accepted and unused. Parameters: the form, k3s or csi-local;
one case to run alone; a cleanup-only run that sweeps the lane and stops; and
a slice count the suite accepts and every pool ignores, since a volume's
pool has one slice. The pinned k3s version is a constant of the suite. The
suite trims the hugepage pool, after the lane's setup reserved it, to what
its `dnv_tgt` processes take and a margin, since k3s and podman need the
rest of the lane's memory. The suite's processes carry its mark and are
signalled by their pid files (`layout.md`, Directory tree, The lane mode),
the plugins' processes and the mount copy of the unstage case among them;
dnv's programs run as root, but the control plane, which runs as the ssh
user, as the other suites run it.

### The rules

CSI1. **Kubernetes is installed for the run and removed at its end.** Each
run installs the pinned k3s as a single-node server, the components the
suite does not use switched off, and removes it at its end with k3s's own
uninstall script, also when the run fails or a signal stops it. The
release's k3s binary is downloaded once into the build host's cache
(`integtest/bin/cache`), checked against the release's sha256, which the
suite pins, and shipped to the lane with the run's files, where k3s's
installer puts it in place and downloads none, so that a run does not wait
on the release's download; the sidecar images are kept there too once a run
has pulled them, one archive of the node's platform each, and imported into
a later run's k3s. The build
host must still reach the lane by ssh after the removal, or the run fails. A
mark the suite writes before the installer runs names the suite that
installed the k3s: a k3s without the mark, or with another suite's, stops
the run and stays, and one with this suite's mark, which an earlier run
killed before its end left, is removed first. The tutorial suite's CSI part
keeps the same mark under its own name, so that neither suite removes the
other's k3s. The ports a k3s server takes must be free before the install,
since the lane's network is the build host's too. A k3s changes kernel
settings when it starts, the kubelet's (`kernel.panic`,
`kernel.panic_on_oops`, `vm.overcommit_memory` and others) and kube-proxy's
and flannel's (`net.ipv4.ip_forward`, `net.ipv4.conf.all.route_localnet`,
the bridge's netfilter calls, the connection tracking's size and timeouts),
which its uninstall script leaves and which reach the build host, whose
kernel and network the lane shares: the suite records them beside the mark
before the installer runs and writes them back after the uninstall script.
The uninstall script also leaves the tables iptables makes in nftables
(`ip filter`, `ip nat`, `ip mangle` and their `ip6` peers), emptied of
k3s's rules: the suite records which of them were there before the
installer runs, and deletes after the uninstall script each of the others
that holds no rule; one that holds a rule stays. Nor does the uninstall
script take back what of the kubelet outlives it: the loop device the
kubelet holds a raw block volume's device open with, which keeps the
volume's bind mount busy when the run ended with the volume mapped, and the
bind mount of `/var/lib/kubelet` on itself: the suite detaches every loop
device backed by a file below `/var/lib/kubelet` and every mount at or below
it, and removes the folders a k3s makes (`/var/lib/kubelet`,
`/var/lib/rancher`, `/etc/rancher`) that its record, taken before the
installer runs, does not name.
After the removal no link, iptables chain or nftables table of k3s, no
process run from its data folder, no network namespace of its CNI, and no
loop device or mount of the kubelet's is left, or the run fails.

CSI2. **The node's NVMe identity is the run's.** The node plugin reads its
host NQN and host id from the node's identity folder, which the suite points
at a folder of the run holding the host role's host NQN under the suite's
prefix and its host id, so that every kernel controller the driver makes is
one the suite's cleanup and the runner's check of the lane find by its host
NQN; the lane's own identity files are never touched.

CSI3. **kubectl runs on the lane only**, as the k3s binary's subcommand over
ssh, with every manifest piped from the suite's machine, which installs no
package: besides the tree's own builds it puts only csi-sanity, the pinned
etcd release, the k3s binary and the sidecar images' archives (CSI1) and,
when the machine has no `jq`, `gojq` into `integtest/bin` (`layout.md`,
Directory tree); it needs Go, ssh and rsync, and curl, tar, sha256sum and
flock for the etcd fetch.

CSI4. **The driver's image reaches the node by import.** The suite builds
the driver's image on the lane with podman from the driver's recipe, its
base image named by its whole registry name, since podman resolves no short
name, on the machine's own network, so that podman adds no bridge, firewall
rule or forwarding setting to the lane; saves it and imports it into k3s's
image store, so no pod pulls it and no registry of the suite's takes part.
podman's store is then as the build found it: the driver's image, the base
image the build pulled and the layers it left are removed, an image that
was there before is kept. The sidecar images the manifests name
come from their public registry, which k3s pulls from.

CSI5. **Cleanup removes what the suite started and nothing else, and leaves
the lane as it found it.** Every run, passed or failed, ends the same way: a
failing run prints its diagnostics first, while everything runs; then the
suite's nftables table goes and every process it stopped goes on, so that no
unmount waits on a cut path; the run's k3s is removed (CSI1), which takes
every object of the driver and of the cases with it; what a failed csi-local
case left mounted below the host role's folder is detached; nvme-cli's
autoconnector is unmasked, under a mark that names the suite that masked it,
so that neither the csi suite nor the tutorial suite unmasks the other's;
then the lane mode's teardown stops every process of the suite, disconnects
its kernel controllers, holds each `dnv_tgt` to a clean stop, gives the
hugepage pool back and fetches every log. A run that SIGTERM, SIGINT or
SIGHUP stops before its exit handler exits non-zero and logs no PASS; the
handler's removals are best effort, as a signal while they run, a dead
terminal or tee or a full disk can end them early; after a stopped or failed
run, run the suite's `--cleanup-only`, as the runner does after a failed run
(`e2e_integtest.md` E2E6), which sweeps what an earlier run of the suite
left, removes the k3s its mark names and unmasks the autoconnector.

CSI21. **A crash fails the case.** As each case ends, the suite reads every
log of the run's processes on the lane, the sanitizer and failed-assert
lines of each `dnv_tgt` log and, in every other log, a line that starts as
Go's report of a crash starts, `panic: ` or `fatal error: `, while a record
that holds those words inside a field never matches; and the log of every
container of the driver's pods that has run, with the log of its previous
run when its restart count is above zero, the same way. A hit fails the case
with the process or the container, the log and the line. Since a deleted
pod's logs go with it, the suite reads the containers the same way right
before each step of its own that deletes or replaces a driver pod. While the
driver is up, a read that lists no pod, or reads no log of a pod not being
deleted, fails, and each read logs how many logs it read; a pod being
deleted whose log is gone, or a pod gone between the listing and its read,
is skipped and logged. A restart alone fails nothing, as a sidecar that
loses its lease exits by design (CSI19); the read logs the count of each
container that restarted. The preflight proves the read of the processes'
logs on planted samples, a Go program's and one marked as a `dnv_tgt`'s. Not
read: a container's runs before its previous one; what a driver container
writes after the read that comes right before a step of the suite deletes
or replaces its pod; and a crash while the run's end stops a program.

CSI22. **The controller plugin runs as one copy on the node's own
network.** The gateway's loopback address is reached from the node's own
network alone, and two copies on one node would take its one probe port, so
the controller's deployment runs one copy, a new one started only once the
old one is gone; both sidecar leases name that copy, by the node's host
name, which a sidecar on the node's own network reads as its own.

### The cases

Every case runs on the suite's dnv stack with the driver deployed from the
manifests, the config map and the storage classes of the suite in place of
the examples, and both plugins at `--log-level debug`, the log level the
suites run their dnv daemons at, save the tutorial suite's, which runs the
tutorial's start lines as written; the IO pods run the driver's own image,
since it carries the tools they need and is already on the node. The deploy
checks the driver's shape: one controller copy holding both leases (CSI22),
the critical priorities the pods were given, and the node probe listening on
the loopback alone. Before the cases, the suite sends SIGUSR1 and then
SIGUSR2 to the controller plugin, from the node as root, at the pid of its
container's first process, as the operations doc's step for a pod does
(`operations.md`, The logs), and each must show as one `log level changed`
record, both naming debug, the plugin's start log level (`log.md` R13). On
one node, a case's second pod runs on the node of the first once the volume
has been let go of, unstaged, its paths dropped and its attachment gone, so
that it reads through the device and not through the first pod's page
cache. Each case that creates volumes ends with the check that nothing is
left: no pool in the cluster, no object of a volume in any `dnv_tgt`, a
disk-node `dnv_tgt` holding its disks and stores alone, no path of the
driver's on the node, and no process of the suite but those that run
between cases. Every detach of a case waits for the primary's cut (CSI10),
one converge and one report of the primary after the detach's write, and
every attach to an empty list waits for a report at the revision it read, as
in the sanity case, whose conformance test also unpublishes volumes it has
just published. Every wait is a generous bound, and the pauses a case
measures are logged, never judged.

**volume.** The first class's capacity object is published with a capacity
above zero, and comes to hold the gateway's placeable bytes for the class's
shape, read with `dnvctl cluster get-capacity` (CSI11), which proves that
the provisioner publishes the gateway's figure; a filesystem claim becomes a
pool of one slice, two cntlrs and the class's legs in every group; a pod
writes a pattern and its digest; the claim's next pod checks the digest,
while every path the node holds to it shows a controller-loss timeout of
"off" (CSI14); a raw block claim is written and read back through the device,
which reads 4096-byte logical blocks, as a filesystem volume's device does;
a raw block claim written past its first MiB alone is kept by its reclaim
policy `Retain`, its record deleted and written again by hand as a
filesystem volume with no `may-format` mark, under a new claim, and the node
plugin refuses its stage, named in the pod's events, the pod never running,
and the claim's delete takes the volume with it (CSI17); a claim of the
class that names xfs is formatted with the profile of the 6.1 series
(CSI17), which the filesystem's own report shows, read in the node plugin's
container at the target of a pod that holds the claim: two features the
image's maker turns on by default are off; then every delete, and nothing
left. The csi-local form makes the same volumes through the plugins'
sockets, with the may-format refusal and the xfs profile read on the lane.

**failover.** The controller plugin's cdc list names a dead address beside
the cdc for the case, so the publish context of every attach does, while the
node plugin keeps the list it started with (CSI15). A pod writes a pattern,
then writes in a loop with fsync, counting failures and the longest write.
The suite reads which controller node holds the volume's primary and stops
that cn agent with SIGSTOP, as the e2e suite's cutoff case does, so that
every object it built in its `dnv_tgt` goes on serving until the fence and
the lease end it; the primary moves; the node drops its path to the old
primary within a bound, which a node that followed the dead cdc of the
context would never do; the loop runs on against the new primary and is
stopped; it has failed nothing, and the primary's move and the longest write
are logged as pauses. The pod goes, and the claim's next pod reads the
pattern back through the new primary. The agent is given back, then every
delete, the controller plugin's list back, and nothing left. The csi-local
form runs the same through a mounted target and a write loop of the host
role.

**restart.** A pod holds a claim and runs no write loop. The node plugin is
taken off the node by a node selector on its daemon set, which leaves the
node's paths and mount in place (CSI16), and the primary's cn agent is
stopped: the primary moves while no plugin runs on the node, which keeps its
path to the old primary. The plugin comes back, and within a bound well
under its timer's period the node holds no path to the old primary, since
the plugin's first pass runs at its start (CSI15); the pod still writes its
volume. No change notice starts that pass: the old primary is not replaced
within the case. The agent is given back, then every delete, and nothing
left.

**detach.** A pod writes a pattern and its digest, and the worker is
stopped, so that no cn agent converges and the primary cannot cut. The pod
goes; the node unstages, and Kubernetes detaches the volume: the detach
takes the node off the subsystem's list and then waits. For a time longer
than two calls of the attacher, the volume's attachment stands and the
primary's `dnv_tgt` still admits the node, each read by a pass whose reads
both answered, and the controller plugin's log shows a detach that ran out
of time meanwhile. The worker goes on; the primary's admission of the node
goes, and only then the attachment (CSI10), the last detach reply, a repeat,
OK; the standby's at the detach's end is logged, as no detach waits for it.
The claim's next pod checks the pattern, then writes and checks its own. The
case logs the controller plugin's detach replies and the times from the
pod's delete. Not on one node: the forced detach of a node cut off from the
control plane, the attach to a second node that waits for the same cut, and
the old node's late writes, which need a second Kubernetes node (Not run on
the lane, below). The csi-local form makes the detach call itself, with the same
waits and reads.

**unstage.** A pod writes a 16 MiB file with fsync. The node is then cut off
from every controller node, by drops in the suite's nftables table of every
packet to each controller node's host-facing listener, and only then does
the pod write 16 MiB of random data over the file with no fsync, a write
that needs no read and no new block, so that data can only be in the node's
page cache, and the volume's IO waits. The pod goes, and the kubelet's first
unstage unmounts and waits to write the data, until the kubelet's deadline
ends the call; within a bound the node plugin answers a later try ABORTED,
as another unstage of the volume runs, no unstage has answered OK, and the
node holds the same paths as before the cut (CSI16). The cut goes; within a
bound the node holds no path of the volume and an unstage has answered OK,
and the claim's next pod reads the data with the digest the first pod kept.
A second claim's pod then runs, and a process of the host role keeps a copy
of the node's mounts in a mount namespace of its own, as a container that
keeps a private copy does. The pod goes: the unmount ends at once, but within
a bound the plugin answers a try FAILED_PRECONDITION naming the device as
still held, the kernel having refused the exclusive open, no unstage answers
OK, and the node keeps its paths; once the copy's process is ended, within a
bound the node holds no path of the volume and an unstage has answered OK.
Then every delete, and nothing left.

**many.** Four claims and four pods at once, of the classes of one, two,
three and two legs, each writing a pattern and checking it; each pool's legs
are its class's; the cluster holds four pools; then every delete, and
nothing left.

**fill.** A fresh claim of 4 GiB in block mode, held by a pod, and fio, a
process of the host role, against the volume's device, in one pass: it
writes every block from the first to the last with direct IO, eight writes
of 1 MiB in flight, each block carrying its own check, then reads every
block against its check. The pool starts with one data group of about one
part in `volumeSteps` of the volume and grows one group at a time while the
fill runs (`dnv-worker.md` AR6), and a write past the grown store waits in
the volume's gate for the grow (`cnagent.md` CN66). Any error fails the
case, as do a check that fails, a short count, and a count of the worker's
data grow records for the pool other than the data groups the pool added
past its first, or a record that does not start from the total the one
before it reached (`dnv-worker.md` AR6, its record `grow done`). The pass's
bytes, write rate, longest write and median, and each grow's record, its
time and its seconds, are measured and logged, not asserted, since no rule
bounds how long a grow takes. Then the pod and the claim go, and nothing
left.

**sanity.** csi-sanity, the upstream conformance test, built on the suite's
machine from its pinned module in a module of its own, runs on the lane
against both plugins started there as processes, with the stack's gateway
and cdc, after the driver's pods are taken down in the k3s form, since two
node plugins on one node would follow each other's subsystems. The tests of
capabilities the driver does not advertise skip on their own; a failure
names its test. Then the plugins stop, and nothing is left.

**Not run on the lane.** k8s, the floor of three Kubernetes machines, their
distinct names and identities and an image reaching every node: the run's
import of the image and the driver's pods running from it stand for its one
machine. policy, the example network policy keeping the test namespace's
pods off dnv's ports: every dnv program binds a loopback address of the
lane, which no pod's own network reaches, so a policy has nothing to close.
machine, the loss of the leading controller copy's machine and the other
copy's taking both leases: it needs a second Kubernetes node. In the
csi-local form also restart, unstage and many, which need the kubelet.

### Preflight

The suite's machine's checks run first: its tools, the build of the
binaries, the CSI caller of the csi-local form, the tree's two etcd constants
read from the worker's constants printer, and the pinned etcd release. Then
the lane is taken, staged and swept of what an earlier run of the suite
left (`layout.md`, Directory tree, The lane mode), and its checks run: the
packages of the form, podman for the k3s form and the node plugin's tools
for the csi-local form, installed when absent; the tools the cases run; in
the csi-local form the xfs profile of the 6.1 series (CSI17); native NVMe
multipath on the lane's kernel; the node's identity files written into the
run's folder (CSI2); the free space the run, and the fill case, need; the
hugepage pool trimmed (Topology and parameters); nvme-cli's autoconnector
masked; the crash scan's proof (CSI21). Then, in the k3s form, k3s: none on
the lane but one this suite's mark names, which is removed first (CSI1), its
ports free, the install, the node Ready at the pin and the cluster's own name
service available. Then the dnv stack, each node machine's node check (The
suite's dnv stack), and the driver.

### Diagnostics on failure

A failing run prints, while everything still runs, first the crash lines of
the run's logs (CSI21); then, once k3s is installed, the node, every pod,
the claims, volumes and attachments, the events of the suite's namespace,
the sidecars' leases, the crash lines of the driver's containers, whose logs
it keeps with the run's, and the tail of k3s's journal; then dnvctl's list of
pools, the RPC listing of every node's `dnv_tgt`, the suite's processes, its
kernel controllers and its nftables table, and the node's mounts of the
driver's volumes. Every log of the run is then fetched by the lane's
release, whether the run passed or failed.

## Known limits

A limit no run has shown says so ("Not run"), and so does a defect the
driver knows of and keeps ("A known issue"), as `architecture.md`, Known
limits, marks them; whether dnv accepts a limit or fixes it is `scope.md`'s.

* **A volume costs a pool, with a pool's whole share of every ceiling.**
  Every volume is a pool of its own (The volume model), so the volume counts
  a cluster holds are pool counts. A volume's cntlrs, the class's cntlr
  count of them, count against `MaxCntlrCntPerCn` on the controller nodes,
  so a cluster of two-cntlr volumes holds at most half of
  `MaxCntlrCntPerCn` volumes per controller node it has: on fewer than
  twice `MaxSpCntPerCluster` over `MaxCntlrCntPerCn` controller nodes that
  limit binds first, and on more the cluster's pool ceiling,
  `MaxSpCntPerCluster`, does. A volume
  takes a side for each leg of its metadata group and of its first data
  group at its create, four for a class of two legs, and one more for each
  leg of every data group auto-grow adds, against `MaxSideCntPerDn` on the
  disk nodes. A claim far smaller than `DefaultDnExtSize` still reserves
  whole extents on every leg, its metadata group's and its first data
  group's (`architecture.md`, Cardinality limits). The capacity the driver reports is the gateway's
  answer for one more pool of the class's shape (CSI11), which counts these
  ceilings for that pool, not for the groups the cluster's volumes will grow.
* **A late detach can end a new attach of the same node.** At a handover
  of the attacher's lease both copies can act for a few seconds (CSI19),
  and a detach the old leader began can run after the volume was attached
  to the same node again. The detach takes the node off the list, since it
  names only the volume and the node and cannot tell the new attach from the
  one it undoes (CSI10). The cdcs then list the subsystem to the node no
  more, so the node's own plugin drops every path of it at its next pass
  (CSI15), and the primary cuts it, ending its controllers
  (`architecture.md`, Primary cntlr). The mount then dies under a
  running pod, whose
  writes not yet flushed are lost (`operations.md`, A Kubernetes mount that
  lost its last path). No fix is known: no call of
  the CSI spec carries a mark of which attach a detach undoes. A known
  issue; not run.
* **A volume whose device something else holds stays on its node.** The
  node plugin lets go of a volume only once nothing holds its device
  (CSI16). A copy of the volume's mount that another container keeps, in a
  mount namespace of its own, holds it, and so does a block device that the
  node's own tools stack over a raw block volume from what a pod wrote
  there, as an LVM volume or a software RAID array that the node's rules
  assemble by themselves. The plugin ends neither, and no mount table it reads
  shows the first: each unstage fails FAILED_PRECONDITION naming the device
  as still held, the kubelet tries again, and the volume stays attached to
  the node, so no pod with it starts on another node, until the holder goes
  (`operations.md`, A Kubernetes mount that lost its last path). An unstage
  whose unmount waits for a cntlr to serve, which keeps the pods' unflushed
  writes, holds the volume's lock instead: the next tries are ABORTED until
  it ends, once a cntlr serves (The cases, unstage).
* **A failover of many volumes at once is measured on the e2e suite's
  many-pools case.** This suite fails over one volume's pool at a time
  (The cases, failover); the cut of a controller node that holds the
  primaries of many pools, each a CSI volume's shape of one slice, two
  cntlrs and two legs, is the e2e suite's many-pools case, which states the
  pool counts it ran and the times it measured (`e2e_integtest.md`, The
  cases; `e2e_integtest.md`, Known limits).
* **Many volumes created at once age the disk nodes' side reports.** A
  Kubernetes cluster that creates many volumes in a burst has the disk
  nodes build many new sides at once, which can answer the check rounds of
  the sides they have built with observations too old; that moves no
  reaction at the default side threshold (`architecture.md`, Known
  limits). The controller nodes' builds of the new primaries hold off no
  read of a primary built already, as an agent's object locks keep apart
  the cntlrs of different pools (`dnagent.md`, Concurrency — `locks.go`),
  and the e2e suite's many-pools case asserts that no pool fails over while
  its pools build (`e2e_integtest.md`, The cases).
* **A writer faster than its pool's growth pauses.** A volume's pool starts
  with about one part in `volumeSteps` of the volume's data and grows by a
  data group at a time once its data use passes the mark (The volume
  model). A write that needs a new cluster of a full slice store waits in
  the volume's gate, with every IO of the volume, for the pool's gate hold
  at most, until the grow lands (`cnagent.md` CN66), and fails with Capacity
  Exceeded when the hold ends first; a Linux host sends it again up to five
  times, so a grow of up to about six gate holds is covered, and a slower
  one is an IO error the filesystem or the pod sees. On the lane a writer at
  the device's speed outruns the grows, and the fill case's writes past the
  store's end wait for them (The cases, fill).
* **A removed node's controller that outlives the cut's waiter is not
  waited for.** A detach and an attach to another node wait for an OK row
  of the volume's subsystem (CSI10), which the primary reports once no
  waiter for the removed host's controllers runs: the waiter ends at its
  bound, and an agent restart ends it, with a controller of the removed
  node still connected (`cnagent.md` CN33 and Known limits). The detach then
  returns, and the attach lets the next node in beside the old node's
  controller, which can still write; only the cn agent's record "cn host's
  controllers remain" shows it. A known issue.
* **The cut between two Kubernetes nodes is not run.** The detach case runs
  on the lane's one node (The cases, detach): the forced detach of a node
  cut off from the control plane, the attach to a second node that waits for
  the same cut (CSI10), and the old node's late writes against the next
  node's need a second Kubernetes node, so the safety CSI10's waits exist
  for has no run. Not run.
* **Kubernetes on several machines is not run.** The floor of three
  Kubernetes machines, their distinct names and node identities, and an
  image that reaches every node through the registry or the import of each
  (Deployment) stand on the lane's single-node k3s, whose one import and
  one identity stand for all (The cases, Not run on the lane). Not
  run.
* **The example network policy is not run.** The policy that keeps the
  test namespace's pods off dnv's ports (CSI20) has nothing to close on the
  lane, where every dnv program binds a loopback address no pod's network
  reaches (The cases, Not run on the lane). Not run.
* **The loss of a controller copy's machine is not run.** The other copy's
  taking of both leases, the time it takes, and the second copy's start on
  another machine once Kubernetes marks the lost one unreachable (CSI19)
  need a second Kubernetes node (The cases, Not run on the lane). Not run.

package common

import "time"

const (
	ValidStrPattern = `^[a-zA-Z0-9\-_/.:]+$`
	MaxStrSize      = 64
	// ValidNqnPattern is "nqn.", a date, a lower-case domain, a ':' and a
	// suffix of letters, digits, '.', '_', ':' and '-': no '/' and no
	// whitespace. The gateway refuses ".." on top of it. The ':' after the
	// domain part is required, so the well-known discovery NQN
	// "nqn.2014-08.org.nvmexpress.discovery" can never validate
	// (architecture.md, Common validation).
	ValidNqnPattern = `^nqn\.\d{4}-(0[1-9]|1[0-2])\.[a-z0-9][a-z0-9.-]*:[A-Za-z0-9._:-]+$`
	MaxNqnLength    = 223
	// MaxTrSvcIdLength is the longest NvmeTrConf.tr_svc_id the gateway
	// takes: the width of the TRSVCID field of a discovery log entry, which
	// dnv-cdc fills with it verbatim (cdc.md DS3; architecture.md, Common
	// validation). The cdc's log page code keeps the width of its own and
	// does not build when this bound is raised past it.
	MaxTrSvcIdLength = 32
	// NvmeTrTypeTcp is the one NvmeTrConf.tr_type the gateway takes, and
	// NvmeAdrFamIpv4 and NvmeAdrFamIpv6 the two adr_fam values
	// (architecture.md, Common validation): the agents hand them to dnv_tgt's
	// listener and controller calls, and dnv-cdc renders no other words into
	// a discovery log entry (cdc.md DS3).
	NvmeTrTypeTcp  = "tcp"
	NvmeAdrFamIpv4 = "ipv4"
	NvmeAdrFamIpv6 = "ipv6"

	ShardBucketSize = 256
	ShardCodeFmt    = "%02x"

	// The extent size of a cluster's disk nodes: a power of two from
	// MinDnExtSize to MaxDnExtSize (IsPow2; architecture.md, Common
	// validation). A DN's store takes the extent as its cluster, a side is a
	// whole number of extents, and the DN's first extent holds the store's
	// metadata and no side.
	MaxDnExtSize       = 1 * 1024 * 1024 * 1024
	MinDnExtSize       = 64 * 1024 * 1024
	DefaultDnExtSize   = 1 * 1024 * 1024 * 1024
	DefaultDnBin0Shift = 0
	DefaultDnBin1Shift = 4
	DefaultDnBin2Shift = 8
	DefaultDnBin3Shift = 12

	MaxHealthCheckInterval     = 3600
	MinHealthCheckInterval     = 1
	DefaultHealthCheckInterval = 2

	// The scrub of a cluster's groups (dnv-worker.md AR16): the days between
	// two scrubs of one group by its mirror, the default a cluster created
	// without the setting stores and the largest a create takes; zero turns
	// the scrub off.
	DefaultScrubDays = 30
	MaxScrubDays     = 365
	// The hold of an agent that answers it is starting
	// (ClusterConf.start_hold_conf; dnv-worker.md HL8): the seconds from the
	// agent's start during which the worker judges none of its objects by a
	// starting reply, the value a cluster that names none reads and the
	// largest a create takes; zero turns the hold off.
	DefaultStartHoldSeconds = 120
	MaxStartHoldSeconds     = 3600
	// AgentStopGrace bounds an agent's graceful stop (dnagent.md, Bootstrap
	// and lifecycle): the RPCs in flight get that long to end, and then the
	// server stops at once, which ends the worker's Check* streams, so a
	// stopping agent stops answering within about a second of its signal; it
	// exits once its background work has unwound.
	AgentStopGrace = time.Second
	// AgentHandshakeTimeout bounds a connection's handshake on an agent's
	// server (grpc's connection timeout): a stop waits for a handshake
	// still pending before it ends any stream, so a client that connected
	// and then went silent could otherwise hold the stop for grpc's default
	// of two minutes.
	AgentHandshakeTimeout = 3 * time.Second
	// ScrubRequestBound is how long the sp worker lets one scrub request
	// stand before it ends the request unfinished and schedules the next
	// (dnv-worker.md AR16), in seconds: two days, far more than a mirror
	// takes to read a group.
	ScrubRequestBound = 2 * 24 * 3600
	// ObsMaxAgeIntervals is how many of an object's health-check intervals
	// the observation a round's reply answers from may be old before the
	// worker counts the round as a missed one (dnv-worker.md HL7).
	ObsMaxAgeIntervals = 3

	MinAllocDnBatchSize     = 1
	MaxAllocDnBatchSize     = 1024
	DefaultAllocDnBatchSize = 16
	MinAllocCnBatchSize     = 1
	MaxAllocCnBatchSize     = 1024
	DefaultAllocCnBatchSize = 16

	// A pool's store geometry (StoreConf; architecture.md, Common
	// validation). The cluster of every slice store is a power of two from
	// MinStoreClusterSize to MaxStoreClusterSize, below the pool's mirror
	// region; the mirror region is a power of two above the cluster, at most
	// MaxMirrorRegionSize; a data group's data size is a whole number of
	// both (IsPow2). The region rule is the tighter bound: a cluster below a
	// region of at most MaxMirrorRegionSize is at most 32 MiB, so no pool
	// validates at MaxStoreClusterSize.
	MinStoreClusterSize     = 1 * 1024 * 1024
	MaxStoreClusterSize     = 64 * 1024 * 1024
	DefaultStoreClusterSize = 1 * 1024 * 1024
	MaxMirrorRegionSize     = 64 * 1024 * 1024
	DefaultMirrorRegionSize = 8 * 1024 * 1024
	// The slice metadata ratio (StoreConf): metadata pages per 100 clusters
	// of a slice's largest store, the store at the pool's most data groups.
	// It sizes the metadata region of every slice store, which never grows.
	MinMdRatio     = 1
	MaxMdRatio     = 100
	DefaultMdRatio = 10
	// The most data groups one slice of a pool may hold (StoreConf): a
	// slice's metadata region is sized for that many, and growth stops at
	// it.
	MinMaxDataGroups     = 1
	MaxMaxDataGroups     = 255
	DefaultMaxDataGroups = 4
	// MdPageSize is a store's metadata page in bytes: the page the slice
	// metadata ratio counts, a store's used and total metadata pages come in
	// and the store load's timeout grows by (StoreLoadTimeout).
	MdPageSize = 4096
	// MdPagesWarnPct is the share of a store's metadata pages in use, in
	// percent, at or above which its report warns: the metadata region never
	// grows, so a slice near it can take few more volumes and snapshots.
	MdPagesWarnPct = 80
	// The stripe unit of a pool (StripeConf): a power of two from
	// MinStripeUnit to MaxStripeUnit, with the unit times the pool's slice
	// count at most MaxNvmeTcpCmdBytes. A pool that names none takes
	// DefaultStripeUnit, narrowed so that its row fits (model.FitStripe).
	MinStripeUnit     = 4 * 1024
	MaxStripeUnit     = 1 * 1024 * 1024
	DefaultStripeUnit = 1 * 1024 * 1024
	// MaxNvmeTcpCmdBytes is the widest stripe row, the unit times the slice
	// count: dnv_stripe refuses a wider one (architecture.md, Common
	// validation).
	MaxNvmeTcpCmdBytes = 4 * 1024 * 1024
	// The legs of each group of a pool (RedundConf): from MinLegCntPerGrp,
	// no redundancy, to MaxLegCntPerGrp, each leg on a disk node of its own;
	// a pool that names none takes DefaultLegCntPerGrp. The allocating paths
	// and the transaction budgets a group's legs widen (EtcdMaxTxnOps,
	// MaxDelGrpPerTxn) cite MaxLegCntPerGrp, so that widening a group fails
	// a test instead of a deployment.
	MinLegCntPerGrp     = 1
	MaxLegCntPerGrp     = 3
	DefaultLegCntPerGrp = 2
	// A clone's hydration (HydrateConf): the clusters the hydrator copies in
	// one call, from MinHydrateBatch to MaxHydrateBatch, and its pause
	// between two calls, at most MaxHydratePauseMs; a clone that names none
	// takes the defaults.
	MinHydrateBatch       = 1
	MaxHydrateBatch       = 1024
	DefaultHydrateBatch   = 4
	MaxHydratePauseMs     = 10000
	DefaultHydratePauseMs = 50
	// BlockSize is the logical block size, in bytes, of every leg, mirror,
	// concat, store and volume: hosts see blocks of it. A disk node's disk
	// has blocks of BlockSize, or of DnBlk4kDiskBlockSize under the agent's
	// blk4k adapter, which presents BlockSize over it; the agent refuses any
	// other.
	BlockSize            = 4096
	DnBlk4kDiskBlockSize = 512
	// A pool's lease timers (LeaseConf), fixed at its creation, in
	// milliseconds: the lease of its mirrors and gates, the mirrors' leg
	// deadline, the margin a new primary waits beyond the lease, and the
	// gates' hold of IO on a path error. TimerProblems states the rule they
	// keep; a pool that names none takes the defaults, which keep it.
	DefaultLeaseMs    = 4000
	DefaultDeadlineMs = 2000
	DefaultMarginMs   = 3000
	DefaultHoldMs     = 10000
	// The fixed times the timer rule reads (TimerProblems), in milliseconds.
	// MaxGateHoldMs is the longest hold a gate takes and MaxGateSuspendMs
	// the longest deadline of a gate's suspend, such as a planned release's
	// queue; GateAgeCapMs is the age at which a gate fails an IO it holds,
	// whatever its deadline; HostIoTimeoutMs is a host's IO timeout, which a
	// lease and a hold together stay below, and so does the age cap.
	// MinLeaseMarginMs is the margin's floor for clock rate and delay. A
	// mirror polls its lease every lease / LeasePollsPerLease and its legs'
	// deadlines every LegDeadlinePollMs.
	MaxGateHoldMs      = 19000
	MaxGateSuspendMs   = 20000
	GateAgeCapMs       = 20000
	HostIoTimeoutMs    = 30000
	MinLeaseMarginMs   = 500
	LeasePollsPerLease = 16
	LegDeadlinePollMs  = 100
	// The ends of each timer, which TimerProblems judges beside the
	// relations, at a pool's or a cluster's create only.
	//
	// MinLeaseMs: with the deadline's floor the relations already need a
	// lease above 872 ms, and a mirror polls its lease every sixteenth of
	// it only from a lease of 160 ms up, its poll never faster than 10 ms,
	// so the relations' lease poll is the module's from the floor up.
	//
	// MaxLeaseMs: twice the mirror module's own default lease; at it the
	// least margin the relations admit keeps a new primary's wait, lease
	// plus margin, below HostIoTimeoutMs, and the relation of the lease and
	// the hold still leaves a hold above MinGateHoldMs.
	//
	// MinDeadlineMs: five periods of the mirror's deadline poller
	// (LegDeadlinePollMs), so that the poller's step is at most a fifth of
	// the deadline; it is also the bound SPDK gives a Fabrics Connect,
	// which every attach of a leg replaces by the pool's leg deadline.
	//
	// MaxMarginMs: twice HostIoTimeoutMs. The margin is slack for clock
	// rate and delay over one lease poll (MinLeaseMarginMs): no step of a
	// failover needs more, and every unplanned failover of the pool waits
	// lease plus margin, so a larger value is a unit typed wrongly.
	//
	// MinGateHoldMs: two periods of the cn agent's watch
	// (CnFenceCheckInterval), which resumes a held gate, while the gate
	// itself takes any hold from one millisecond: a shorter hold can reach
	// its deadline between two passes of the watch, and then holds nothing.
	MinLeaseMs    = 1000
	MaxLeaseMs    = 20000
	MinDeadlineMs = 500
	MaxMarginMs   = 60000
	MinGateHoldMs = 2000

	MaxDnCntPerCluster   = 1024
	MaxCnCntPerCluster   = 1024
	MaxSpCntPerCluster   = 4096
	MaxTdCntPerSp        = 1024
	MaxSsCntPerSp        = 4
	MaxNsCntPerSs        = 4
	MaxHostCntPerSs      = 8
	MaxSliceCntPerSp     = 32
	MaxCntlrCntPerSp     = 4
	MinCntlrCntPerSp     = 1
	DefaultCntlrCntPerSp = 2
	// DefaultSliceCntPerSp is the slice count CreateStoragePool substitutes
	// for a slice_cnt of 0, exactly as DefaultCntlrCntPerSp above is
	// substituted for a cntlr_cnt of 0 (the Defaults of architecture.md,
	// Storage pools). The help of `dnvctl sp create --slice-cnt` — and of
	// gatewayctl's own --slice-cnt — prints the number an operator gets for
	// that zero, and both build it from this constant with a %d rather than
	// typing the number, so moving the default moves what the two CLIs say.
	DefaultSliceCntPerSp = 1
	MaxCloneCntPerSp     = 64
	MaxXferCntPerSp      = 4
	// MaxMigrCntPerSp is also the size of the sp drain's migration batch
	// (dnv-worker.md SPD16), which deletes every migration of a latched
	// pool in one transaction. Its fixed part is four compares, the SpConf
	// and SpRev read and written; the walk that finds each moved side reads
	// every slice once at most; and each migration costs its own key read
	// and deleted plus the one side its new leg gives back, at most six
	// compares on a DN of its own. So
	//
	//	4 + MaxSliceCntPerSp + 8 x MaxMigrCntPerSp <= EtcdMaxTxnOps
	//
	// which gateway/txnbudget_test.go asserts from the named constants, and
	// model/migrationdrain_test.go commits at the widest shape.
	MaxMigrCntPerSp = 4
	// MaxSideCntPerDn is the most sides one disk node holds: a DN's store
	// sizes its metadata pages for that many lvols.
	MaxSideCntPerDn  = 1024
	MaxCntlrCntPerCn = 256
	// MaxDelGrpPerTxn is the most groups ONE sp-drain batch removes from one
	// slice in a single transaction (dnv-worker.md SPD10). It bounds
	// transaction SIZE, not rate — strictly sequential batches are the
	// pacing — and it is a package constant rather than configuration for
	// exactly that reason. A batch runs only once the pool's repairs are gone
	// (MaxDelRepPerTxn below), so a popped group gives back its legs' sides
	// alone, at most six compares on a DN of its own, and the SPD13
	// arithmetic it must satisfy is
	//
	//	6 + 6 x MaxDelGrpPerTxn x MaxLegCntPerGrp <= EtcdMaxTxnOps
	//
	// which gateway/txnbudget_test.go asserts from the named constants (SPD14).
	MaxDelGrpPerTxn = 20
	// MaxDelRepPerTxn is the most repairs ONE batch of the sp drain's repair
	// phase deletes in a single transaction (dnv-worker.md, The sp drain).
	// Like MaxDelGrpPerTxn it bounds transaction SIZE, not rate, and is a
	// package constant for that reason. A batch takes the repairs of one
	// slice and reads that slice for its groups' ext_cnt. Its fixed part is
	// six compares, the SpConf, the slice and SpRev read and written, and
	// each repair costs its own key read and deleted plus the one side its
	// new leg gives back, at most six compares on a DN of its own. So
	//
	//	6 + 8 x MaxDelRepPerTxn <= EtcdMaxTxnOps
	//
	// which gateway/txnbudget_test.go asserts from the named constants, and
	// model/repairdrain_test.go commits at the widest shape.
	MaxDelRepPerTxn = 64
	// MaxDelBmPerTxn is the most clone-bitmap chunk keys ONE clone-drain batch
	// deletes in a single transaction (dnv-worker.md CLD8). Like
	// MaxDelGrpPerTxn it bounds transaction SIZE, not rate, and is a package
	// constant rather than configuration for that reason.
	//
	// Chunk removal is ledger-free — no DN or CN accounting, pure point
	// deletes — so the arithmetic is one line. etcd caps a transaction at
	// max(len(Compare), len(Success), len(Failure)), and etcdutil's
	// serializable-snapshot STM compares every key it READ and every key it
	// WROTE, so the COMPARE count binds: 2 reads (SpConf, Clone) plus
	// MaxDelBmPerTxn writes = MaxDelBmPerTxn + 2 = 66, against 64 success
	// ops — a batch neither reads nor writes SpRev (CLD8), so it has no fixed
	// write. It is independent of every ceiling constant. Growing
	// MaxCloneBmCnt or MaxSliceCntPerSp therefore grows the batch COUNT and
	// never the transaction's legality; at the ceilings a maximum-shape drain is
	// ceil(MaxSliceCntPerSp x MaxCloneBmCnt / MaxDelBmPerTxn) batches. 66 also
	// fits etcd's DEFAULT --max-txn-ops of 128 — prose, not a tripwire: the
	// deployment requirement stays EtcdMaxTxnOps for the transactions that do
	// NOT fit 128, such as CreateStoragePool's widest shape and the sp
	// drain's group batch (see EtcdMaxTxnOps and MaxFlipCreatedPerTxn below).
	MaxDelBmPerTxn = 64

	// IdStepStride is how far the id step, AdvanceClusterIds, moves each
	// uint64 id counter of a cluster: the next_id of its three globals and
	// of each of its pools (architecture.md, etcd backup and restore;
	// Clusters). 2^40 is far more ids than a cluster hands out between a
	// backup and its restore, and it leaves a counter room for about 2^24
	// steps; the step refuses one that would wrap.
	IdStepStride = 1 << 40
	// cntlid slots (architecture.md, cntlid slots): the controller ids of a
	// subsystem lie in one slot, CntlidSlotSize ids from CntlidSlotBase +
	// slot x CntlidSlotSize, slot 0 to CntlidSlotCnt - 1 (CntlidRange). A
	// cntlr's host-facing subsystems take its slot's range, so the cntlrs of
	// a pool never hand a host one controller id twice; every leg subsystem
	// takes the range of DnLegCntlidSlot.
	CntlidSlotBase  = 10000
	CntlidSlotSize  = 5000
	CntlidSlotCnt   = 8
	DnLegCntlidSlot = 0

	DefaultClusterName = "default"
	// DefaultCnCap is the budget of a controller node whose agent states
	// none: the largest, MaxCnCap, since a budget is a limit an operator
	// sets on purpose and an unset one should not cap a cluster unseen
	// (architecture.md, Size → extents). The capacity read names the budget
	// when it is the limit a cluster reaches first (architecture.md,
	// Clusters, GetClusterCapacity).
	DefaultCnCap   = MaxCnCap
	MaxCnCap       = 64 * 1024 * 1024 * 1024 * 1024
	MinCnCap       = 1024
	DefaultListCnt = 64
	MaxListCnt     = 1024
	// MaxStatusRowPerSp is the most rows the status read lists for one pool
	// (architecture.md, Clusters, GetClusterStatus); a pool with more gets
	// one row more that counts what was left out. It keeps a page of
	// MaxListCnt pools, every row at its widest, within GrpcMaxMsgSize
	// (gateway's TestStatusWidestReplyFits).
	MaxStatusRowPerSp = 32

	// DnvPrefix starts every name dnv gives an object of dnv_tgt but an lvol
	// (architecture.md, Naming), and NqnPrefix every NQN dnv mints.
	DnvPrefix = "dnv"
	NqnPrefix = "nqn.2024-01.io.dnv"
	// NvmeModel is the NVMe model number dnv sets (architecture.md [D2]): the
	// model of every leg subsystem and transfer subsystem, the model the
	// gateway stamps on every Subsystem, which the cn agent writes verbatim,
	// and the MN of dnv-cdc's Identify (cdc.md NP7). Hosts see one device
	// only while every cntlr presents the same serial and model, so it never
	// moves with a build; it shares the prefixes' spelling, not their role.
	NvmeModel = "dnv"

	// DefaultLocalStorPrefix is the directory an agent keeps its local store
	// in when --local-store is not given (architecture.md, Agent local-store paths).
	// It must exist before the agent starts (dnagent.md SH3). Not /var/tmp, where the
	// stock tmpfiles rule of some distributions deletes files that nothing
	// has touched for 30 days: a store file is written only when its object's
	// request or record changes, and most are read only at startup.
	DefaultLocalStorPrefix = "/var/lib/dnv"

	IdKeyFmt     = "%016x"
	FreeSpaceFmt = "%016x"
	BinIdxFmt    = "%01x"
	BmIdxFmt     = "%02x"

	CmdSoftTimeout = 3
	CmdHardTimeout = 5

	// MaxCloneBmCnt is the number of chunks ONE source slice's bitmap may be
	// split into: a clone bitmap chunk is addressed (src_slice_idx, bm_idx)
	// and bm_idx < MaxCloneBmCnt (architecture.md, Bitmap push protocol).
	// It is NOT a cap on the source slice count — that is MaxSliceCntPerSp,
	// enforced by CreateClone. 16 chunks × CloneBmChunkBytes = 16 MiB per slice.
	MaxCloneBmCnt = 16
	// CloneBmChunkBytes is the fixed capacity of one clone bitmap chunk and
	// the quantum that positions it: chunk (s, b) holds bytes
	// [b*CloneBmChunkBytes, b*CloneBmChunkBytes+len) of source slice s's
	// bitmap. 1 MiB keeps a grown chunk value plus the rev-bump put inside
	// etcd's default ~1.5 MiB request cap, so a clone append asks nothing of
	// EtcdMaxRequestBytes, and every PushCloneBitmap message far inside
	// GrpcMaxMsgSize. It is a clone positioning quantum only.
	CloneBmChunkBytes = 1 << 20

	DefaultPrimaryUnhealthy    = 4
	DefaultCntlrUnhealthy      = 600
	DefaultSideUnhealthy       = 600
	DefaultLegUnhealthy        = 1200
	DefaultPoolLowWatermarkPct = 50

	// NvmeNsidAll is the NSID that addresses every namespace of a
	// controller in NVMe; no subsystem has a namespace of it, nor of 0, so
	// CreateNamespace refuses both as an ns_idx and CreateClone both as a
	// source's src_ns_idx (architecture.md, Subsystems, namespaces and
	// Clones).
	NvmeNsidAll = 0xFFFFFFFF

	// IoStatErrorMax bounds the text an inspect call puts in an object's
	// counter entry when the counter read fails, keeping the text's end,
	// where the cause is; the agent's own record of the failed read holds it
	// whole. So a cntlr's inspect reply, an entry per object beside the cntlr
	// report, fits GrpcMaxMsgSize at the cardinality limits.
	IoStatErrorMax = 128
	// AgentTextMax bounds every text an agent writes into a row or beside
	// one (architecture.md, Live-state reporting): a row's details, a group
	// member's read error, a repair verdict's refusal, a forced start dry
	// run's refusal and each text of its lists of refusals and of refused
	// legs, the error of each failure line of a leftover answer and every
	// other AgentReply's details. A longer text keeps its head, what failed,
	// and its end, where a call's cause is; the agent's log record of a call
	// keeps its text whole. The value is the largest round one at which a
	// cntlr's inspect reply, every such text at the cap, fits GrpcMaxMsgSize
	// at the cardinality limits (model's TestWidestMessagesFitGrpcMaxMsgSize).
	AgentTextMax = 224

	// Default cap on the number of in-flight OsClient operations
	// (commands + directory listings + modification-time reads +
	// device-number reads + exclusive opens + dials + binds + file I/O +
	// proto I/O combined). See osclient.md.
	DefaultOsClientLimit = 32

	// Maximum number of characters of string file data included in a log
	// record (see log.md R11).
	LogStrDataLimit = 128

	// GrpcMaxMsgSize is the largest message, in bytes, every dnv gRPC server
	// and client sends and takes (grpc.md, Wiring). gRPC's own receive
	// default is below the widest cntlr syncup, cntlr report and pool get
	// reply (architecture.md, Known limits); model's
	// TestWidestMessagesFitGrpcMaxMsgSize holds each under it. It is at least
	// EtcdMaxRequestBytes, so a value etcd took, a clone bitmap chunk among
	// them, also fits a message that carries it alone, such as the push that
	// hands that chunk to its agent.
	GrpcMaxMsgSize = 64 * 1024 * 1024

	// gRPC keepalive of the worker's connections to the agents (grpc.md,
	// Wiring), in seconds: while a call is open, a connection that has read
	// nothing for GrpcKeepaliveTime is pinged, and one whose ping is not
	// answered within GrpcKeepaliveTimeout is closed, which fails every call
	// on it. The time is gRPC's floor for a client, which raises a shorter one
	// to it; the timeout leaves an agent on a loaded machine room to answer.
	// GrpcKeepaliveMinTime is how often every dnv server lets a client ping
	// while a call is open, below the client's time: a server at gRPC's
	// default ends, after a few pings, a connection that pings more often
	// than every five minutes while the server writes nothing to it.
	// GrpcConnectTimeout bounds the first attempt to reconnect a lost
	// connection, which is what a call waits for at most before it fails, and
	// GrpcReconnectMaxDelay caps the pause between later attempts, so the
	// worker reaches an agent that resumes after a long stop within it.
	GrpcKeepaliveTime     = 10
	GrpcKeepaliveTimeout  = 10
	GrpcKeepaliveMinTime  = 5
	GrpcConnectTimeout    = 10
	GrpcReconnectMaxDelay = 10

	// AgentReply.code values (dnagent.md SH8, SH9). 0 = OK. Codes 1-3,
	// ReplyCodeSaveFailed, ReplyCodeStarting and ReplyCodeStaleTerm are
	// rejections: the request was not applied, so the worker reads no verdict
	// from the reply's rows. ReplyCodeLeftover (4) is accepted: the worker
	// reads the rows exactly as for 0 (worker/health.go accepted). A worker
	// reads a code it does not know as a rejection (dnv-worker.md RW5).
	// Any code != 0 in a Check* reply whose observation is not too old makes
	// the worker issue a Syncup* (dnv-worker.md RW4 step 5, HL7), and in a
	// Push*Bitmap reply ends that push plan. Among the rejections the specific
	// value sets the level of the worker's `syncup rejected` record (a stale
	// revision, a stale term and a failed save log at Error), and a round's
	// reply that refuses the object as unknown is not judged by its
	// observation's age (dnv-worker.md HL7); otherwise the value serves
	// details and tests.
	ReplyCodeStaleRevision = 1
	ReplyCodeUnknownObject = 2
	// ReplyCodeInvalidConf refuses a request whose conf carries a value the
	// control plane cannot have written — a proto3 zero where architecture.md,
	// Common validation, requires a concrete geometry. The object is known
	// and the revision is current; it is the conf that is unusable, which is
	// why it is neither of the two above.
	ReplyCodeInvalidConf = 3
	// ReplyCodeLeftover reports an ACCEPTED request with residue: the
	// desired state is stored and the converge built what it could, but the
	// node still holds objects the desired state does not want, or an
	// enumeration of what exists did not answer. It is the one thing that
	// travels in agent_reply rather than in the *Info rows, because a
	// leftover by definition has no row — nothing wanted names it. An agent
	// also reports a few conditions this way so that the worker re-sends the
	// Syncup* whose converge acts on them (architecture.md, Teardown by
	// sweep).
	//
	// It is not a rejection: the worker evaluates the reply's rows exactly as
	// for code 0 and re-issues the Syncup* on every round whose reply carries
	// it (RW12, no backoff) until the code changes. "Pending" is never stored
	// as work owed; the code is recomputed by enumerating the node in every
	// converge and every background read, and kept only as the code of the
	// object's observation, which rounds answer from (dnagent.md SH28).
	ReplyCodeLeftover = 4
	// ReplyCodeSaveFailed refuses a request the gates admitted whose save to
	// the agent's local store failed (dnagent.md SH5): the request did not
	// become the desired state and nothing was converged, and the reply's
	// revision is the one the agent still holds, zero when it holds none.
	// The details carry the save's error. It is neither a stale revision nor
	// an invalid conf: the request is current and usable, and the agent
	// cannot keep it. A push reply carries no revision.
	ReplyCodeSaveFailed = 5
	// ReplyCodeStarting answers a request to an agent whose startup pass has
	// not ended, or that does not accept the dnv_tgt it reaches (dnagent.md
	// SH33): every check round and info read, which carry no observation,
	// and every Syncup* and push, which the agent does not apply. A bitmap
	// read and the inspect call, whose replies carry no code, fail with the
	// gRPC status Unavailable instead. The reply's stamp carries the agent's
	// start time (ObsStamp.agent_start_time), by which the worker bounds how
	// long it holds its verdict (dnv-worker.md HL8).
	// It is a rejection: nothing was applied.
	ReplyCodeStarting = 6
	// ReplyCodeStaleTerm refuses a SyncupCntlr whose term is below the term
	// the cn agent holds for the cntlr, the highest term of a request it
	// applied: the request is older than what the agent holds, as for a
	// stale revision, and an agent never serves an old term again. The
	// reply's revision is the one the agent holds. It is a rejection:
	// nothing was applied.
	ReplyCodeStaleTerm = 7

	// OrphanGrace is how long an agent's sweep leaves an object of its node
	// that no held request wants before it removes it (architecture.md,
	// Teardown by sweep), counted on the agent's monotonic clock from the
	// first time this agent process listed it: such an object may be a build
	// in flight between two calls, of this agent or of another agent of the
	// same dnv_tgt. An agent restart starts every grace again.
	OrphanGrace = 30 * time.Second

	// The waits inside a converge. A poll that a syncup call runs, such as a
	// fence's wait until the controllers of the hosts it removed are gone,
	// stops InCallPollBound into the call, leaves its row pending and hands
	// the rest to a background waiter of its object, which ends
	// BackgroundPollBound after the poll began. RemoveHostTimeoutMs is the
	// timeout an agent gives dnv_tgt's removal of a host from a subsystem.
	InCallPollBound     = 30 * time.Second
	BackgroundPollBound = 120 * time.Second
	RemoveHostTimeoutMs = 15000

	// StoreLoadBaseTimeout and StoreLoadPageTimeout make the timeout of a
	// store's load, a DN's or a slice's (StoreLoadTimeout): the base, and
	// that much more per metadata page, since a load after an unclean stop
	// reads every page.
	StoreLoadBaseTimeout = 60 * time.Second
	StoreLoadPageTimeout = time.Millisecond

	// DnStoreTestInterval is how often an agent's store test loop tests its
	// local store's disk with a small write while no refusal holds
	// (agent.Store.Test), so a full disk marks the node before a save is
	// needed; the cn agent's loop runs at the dn agent's values.
	// DnStoreTestSize is that write's size in bytes. A time.Duration and a
	// count.
	DnStoreTestInterval = 60 * time.Second
	DnStoreTestSize     = 4096

	// DnDiskProbeInterval is the least time between two probes of a disk
	// node's disk by its agent's read passes (dnagent.md DN50): five check
	// rounds at DefaultHealthCheckInterval, a constant because a
	// SyncupDnRequest carries no check interval. DnDiskProbeTimeoutMs is the
	// timeout_ms the probe gives dnv_tgt's read of one block, the value of
	// DefaultDeadlineMs. A time.Duration and milliseconds.
	DnDiskProbeInterval  = 10 * time.Second
	DnDiskProbeTimeoutMs = 2000

	// CnFenceCheckInterval is the period of the cn agent's fence watch loop:
	// a read of the mirrors and the lease of each pool the node is primary
	// of, whose loss starts the deposed teardown on the node itself, since a
	// node cut off from the worker gets no call. The same round runs the
	// gate watch (cnagent.md CN65).
	CnFenceCheckInterval = 1 * time.Second

	// LegDialTimeoutMs is the bound, in milliseconds, of one TCP dial a cn
	// agent makes of a disk node's listener (cnagent.md CN10): a check read
	// names a leg whose controller is gone only once its disk node answers,
	// and a standby reports the legs whose listener does not answer
	// (CntlrInfo.unreached_leg_id_list). It outlives one lost SYN, which
	// Linux sends again after a second, and stays below CmdSoftTimeout.
	LegDialTimeoutMs = 1500

	// dnv-worker (dnv-worker.md, Constants this document owns), plus one
	// constant this block holds for another document: EtcdMaxTxnOps is the
	// addition of gateway.md, Constants this document owns, and the
	// arithmetic tripwired against it is that section's and dnv-worker.md's
	// for the transactions EtcdMaxTxnOps names.
	//
	// Seconds between two refreshes of a worker's registry key (VW2); a
	// registration not refreshed for 2 × this is dead (VW3).
	DefaultVoteWorkerInterval = 10
	// Seconds an observed membership transition must hold before it is
	// committed into the effective membership (VW5): a join's, and a
	// leave's, the shorter, so that a dead worker's pools move to another
	// worker sooner, at the defaults. A leave grace must exceed the vote
	// interval plus DefaultEtcdOpTimeout, so that a worker cut off from
	// etcd fences itself before its peers commit it dead (VW8;
	// dnv-worker.md CM3).
	DefaultVoteWorkerGraceTime      = 60
	DefaultVoteWorkerLeaveGraceTime = 25
	// Per-call deadlines of the worker's agent RPCs (RW5, BM3).
	DefaultWorkerSyncupTimeout = 60
	DefaultWorkerPushTimeout   = 60
	// Seconds a fan-out that demotes a primary holds its sides and its other
	// cntlrs for the demoted cntlr to report its demotion applied (RW22): long
	// enough for a host running nvme-stas to drop the path the failover took
	// out of the discovery records before the sides fence it.
	DemotionHoldTimeout = 3
	// Seconds a fan-out that demotes a primary by a planned handover holds
	// its sides and its other cntlrs for the old primary to report its
	// release ended (RW22). It stays below MaxGateSuspendMs: the old
	// primary's gates hold the hosts' IO for that long from the HOLD, and
	// the rest is for the fence round and the promotion.
	HandoverReleaseTimeout = 15
	// The bound of a fence round, in cntlr_intervals (RW24): the round ends
	// at once when every side whose disk node answers reports its fence
	// confirmed at the new term, so the bound costs time only when such a
	// side is slow to confirm; a side that has not confirmed by then is
	// waited for no further, and its leg is not attached. The worker also
	// bounds by it its wait for a primary to report its term served before
	// a planned handover.
	FenceRoundIntervals = 5
	// A worker whose rounds have gone unanswered by every agent for this
	// many cntlr_intervals holds every reaction of its passes (AR3), and
	// one with a live peer fences itself once they have gone unanswered for
	// AgentsUnreachedSeconds (VW8): it reaches etcd but no agent.
	AgentsUnreachedIntervals = 5
	AgentsUnreachedSeconds   = 30
	// etcd client: dial, and per plain operation / per whole
	// transaction, every retry included (EU1, EU5).
	DefaultEtcdDialTimeout = 5
	DefaultEtcdOpTimeout   = 10
	// A worker's heartbeat put of one role's registration waits this long
	// a try, and when it fails is sent again at once, which the client's
	// balancer usually sends to another member (VW2): a member that hangs
	// then costs a tick this long, not DefaultEtcdOpTimeout, which a tick
	// and the next, failing at the keepalive's close, would together take
	// past VW8 (a)'s limit at the default vote timers.
	HeartbeatPutTimeout = 3
	// etcd client keepalive (EU1): seconds without a read on a connection
	// before the client pings it, and seconds it waits for the ping's answer
	// before it closes the connection. The time is gRPC's floor for a client,
	// which raises a shorter one to it, and above the etcd server's default
	// --grpc-keepalive-min-time of 5 seconds, under which the server closes
	// a connection that pings, so an etcd at its defaults needs no flag for
	// it.
	DefaultEtcdKeepaliveTime    = 10
	DefaultEtcdKeepaliveTimeout = 5
	// Seconds a watch may hear nothing from etcd, neither an event nor a
	// progress notification, before the etcd client ends it with an error
	// (EU3): three times etcd's default --watch-progress-notify-interval of
	// 10 minutes. etcd draws each stream's interval up to a tenth longer and
	// skips the first notification after an event, so a live watch hears
	// something at least every 2.2 intervals; the deployment requirement
	// (architecture.md, Components: invocation reference) keeps the server's
	// interval at most a third of this.
	DefaultEtcdWatchSilence = 30 * 60
	// EtcdMaxTxnOps is a DEPLOYMENT REQUIREMENT, not a client setting: every
	// etcd serving dnv MUST run with --max-txn-ops=2048 or higher; etcd's
	// default is 128. etcd caps on max(len(Compare), len(Success), …),
	// and etcdutil's serializable-snapshot STM compares every key it read AND
	// every key it wrote, so that sum is what has to fit.
	//
	// The transaction this number is SIZED by is CreateStoragePool at its
	// widest shape, 1415 COMPARES. Its STM costs 7 fixed (ClusterConf, SpConf
	// and SpGlobal read; SpConf, SpName, SpRev and SpGlobal put) + one put
	// per slice + 7 per distinct DN (DnConf, the scan's dn_capacity key and
	// DnRev read; DnConf, the dn_capacity del and put, and DnRev written)
	// + 8 per CN (the DN seven CN-keyed, plus that cntlr's own put), and
	// every factor of the widest shape is a ceiling constant:
	//
	//	7 + MaxSliceCntPerSp
	//	  + 7 x (2 x MaxSliceCntPerSp x MaxLegCntPerGrp)
	//	  + 8 x MaxCntlrCntPerSp                        <= EtcdMaxTxnOps
	//
	// with 2 groups per slice at creation (a metadata group and a data
	// group), every leg of the pool on a DN of its own (the growing black
	// list of architecture.md, Per-operation allocation), and every cntlr on
	// a CN of its own: 32 slices x 2 groups x 3 legs is 192 DNs and 4
	// cntlrs are on 4 CNs, so it is 7 + 32 + 7 x 192 + 8 x 4 = 1415, which
	// 2048 clears by 633. init_ext_cnt never enters that count — it moves
	// ExtCnt VALUES, not key counts — so the shape is bounded by those three
	// ceilings alone, and gateway/txnbudget_test.go's
	// TestCreateStoragePoolBudget asserts the arithmetic from them. One more
	// key read or written per DN inside that STM costs 192 compares.
	//
	// Other bounded transactions exceed etcd's default 128 too, without
	// sizing this number: the sp drain's group batch (SPD13,
	// 6 + 6 x MaxDelGrpPerTxn x MaxLegCntPerGrp = 366), its repair batch
	// (6 + 8 x MaxDelRepPerTxn = 518), the created flip (RW19, 514; see
	// MaxFlipCreatedPerTxn below), and the three cntlr transactions that
	// bump the pools a pool's cntlr set links it to — CreateCntlr and
	// DeleteCntlr (13 fixed + (MaxCntlrCntPerSp − 1) + MaxSliceCntPerSp
	// + 3 x MaxSsCntPerSp + 5 x MaxCloneCntPerSp + 4 x MaxXferCntPerSp
	// = 396) and model.ReplaceCntlr (19 fixed + MaxCntlrCntPerSp
	// + MaxSliceCntPerSp + 3 x MaxSsCntPerSp + 5 x MaxCloneCntPerSp
	// + 4 x MaxXferCntPerSp = 403), each clone of the pool read with the
	// pool it copies from, and one pool counted per transfer that clones
	// from it, though nothing caps how many pools clone from one transfer
	// (4 compares more for each further one). gateway/txnbudget_test.go
	// asserts each from the named constants, and model's tests commit the
	// drain's and the flip's against a real etcd at their ceilings, and
	// ReplaceCntlr's at a narrower shape, with no clone and no transfer
	// (TestReplaceCntlrAtTheCeiling). The sp drain's migration batch (SPD16,
	// 4 + MaxSliceCntPerSp + 8 x MaxMigrCntPerSp = 68; see MaxMigrCntPerSp)
	// stays below etcd's default, and gateway/txnbudget_test.go asserts it
	// there.
	//
	// The shipped etcd unit, deploy/systemd/dnv-etcd.service, carries this
	// value (common/deploy_test.go). The Go test etcd launchers pass it from
	// here; the shell suites that start an etcd cannot import common, so they
	// read it at preflight from workerctl's constants subcommand.
	EtcdMaxTxnOps = 2048
	// EtcdMaxRequestBytes is a DEPLOYMENT REQUIREMENT like EtcdMaxTxnOps:
	// every etcd serving dnv MUST run with --max-request-bytes at this value
	// or higher (etcd's default is 1.5 MiB; above its recommended 10 MiB it
	// logs a warning at start), and etcdutil.New sets the client's send limit
	// to it (the client default is 2 MiB). It is sized by the transactions
	// that write every slice, or every slice and every clone, of a pool at
	// once at the widest shape, such as the provisioned flip (RW18); model's
	// tests commit them at the ceiling, the Go test launchers pass it, and
	// the shell suites read it from `workerctl constants`.
	EtcdMaxRequestBytes = 32 * 1024 * 1024
	// MaxFlipCreatedPerTxn is the most candidates ONE created-flip
	// transaction carries (dnv-worker.md RW19). model.FlipCreated
	// commits its list this many at a time, in list order, one STM each, and
	// each STM that wrote bumps SpRev once. The list is bounded only by
	// MaxTdCntPerSp: the sp worker folds every td one drain of its reports
	// completed into one call, and an SP whose tds were all created before
	// its pool came up can complete them in one reply. One STM over the whole
	// list would exceed EtcdMaxTxnOps at MaxTdCntPerSp candidates and be
	// refused on every round, so nothing would flip. Like MaxDelBmPerTxn it
	// bounds transaction SIZE, not rate, and is a package constant rather than
	// configuration for that reason.
	//
	// The arithmetic is one line. The STM compares every key it read and
	// every key it wrote: a Get of the td key per candidate, a Put per
	// candidate it flips, and the SpRev read and put. At worst every
	// candidate flips, so
	//
	//	2 x MaxFlipCreatedPerTxn + 2 = 514 <= EtcdMaxTxnOps
	//
	// which gateway/txnbudget_test.go's TestFlipCreatedTxnBudget asserts from
	// the named constants and model/ops_test.go's
	// TestFlipCreatedAtTheTdCeiling commits against a real etcd. 514 is over
	// etcd's default 128, so the created flip, like CreateStoragePool and the
	// sp drain's D2 batch, needs the raised flag. 256 keeps a whole
	// MaxTdCntPerSp of candidates to four transactions and at most four SpRev
	// bumps.
	MaxFlipCreatedPerTxn = 256

	WorkerRoleDn = "dn"
	WorkerRoleCn = "cn"
	WorkerRoleSp = "sp"

	// dnv-gateway (gateway.md, Constants this document owns). That section
	// adds six constants and four land here, DefaultGatewayAgentTimeout,
	// MaxCandidateRoundCnt, StatusAgentTimeout and StatusFanOut:
	// CloneBmChunkBytes sits beside MaxCloneBmCnt above, and EtcdMaxTxnOps
	// in the dnv-worker block, whose header says so.
	//
	// DefaultGatewayAgentTimeout is the per-call budget of the gateway's
	// agent RPCs (GetDnSize/GetCnSize, the Get*Info behind Inspect*, behind
	// the force = false proof of DeleteDiskNode/DeleteControllerNode that
	// the node is clean, behind the proofs of DeleteClone, FinishRepair,
	// FinishMigration and ConfirmLegWipe and behind GetMigration's read,
	// ForceStartGroup's dry run and its check of the group's mirrors,
	// GetThinDeviceBitmap's check of the parks and its bitmap read, the
	// GetCntlrInfo and InspectGrp behind InspectGroup, and the
	// GetCnStore behind CheckControllerNodeRestore), in seconds; the status
	// read's calls, and the GetCntlrInfo behind CancelMigration's forced
	// cancel, take StatusAgentTimeout instead. Applied with
	// context.WithTimeout around each dial and its calls (AG2), so
	// InspectGroup's two calls share one budget, and the loss guard's reads,
	// made at once, share one more (readGuard); chosen equal to
	// DefaultEtcdOpTimeout so a hung agent and a hung etcd bound an RPC
	// alike. A Get*Info answers from
	// the agent's latest observation and reads nothing of the node but an
	// inspect call's counters (dnagent.md SH28), so for it the budget bounds
	// the dial and a hung agent; the size probes and the bitmap read still
	// do their work inside it.
	DefaultGatewayAgentTimeout = 10
	// MaxCandidateRoundCnt is the most rounds one candidate unit runs
	// (gateway.md GW9): candidateUnit plans again after a round that ends in
	// candidate changed, and after this many such rounds it answers ABORTED
	// with the "did not settle" text instead. It keeps a request whose client
	// set no deadline from spinning a handler for ever under steady churn,
	// and it is well above the rounds the gateway suite's ten parallel pool
	// creates can need.
	MaxCandidateRoundCnt = 32
	// StatusAgentTimeout is the per-call budget, in seconds, of the status
	// read's agent calls (gateway.md GW20), in place of
	// DefaultGatewayAgentTimeout: short enough that a page with a node
	// that does not answer still answers inside dnvctl's default deadline,
	// since the read calls an address that failed once in a read no more.
	// The forced cancel of a migration bounds its read of the primary's
	// report by it too, so that a primary whose machine is off, which lets
	// the cancel through, leaves the write time inside that deadline.
	StatusAgentTimeout = 3
	// StatusFanOut is how many pools one status read loads and calls at
	// once (gateway.md GW20): a bound per request, which keeps the replies
	// a read holds at once to a few primary reports.
	StatusFanOut = 4

	// dnv-cdc (cdc.md, Constants this document owns).
	//
	// NvmeDiscoveryNqn is the well-known discovery subsystem NQN every
	// host connects to (NP5). It deliberately fails ValidNqnPattern above:
	// no dnv object may ever be named it.
	NvmeDiscoveryNqn = "nqn.2014-08.org.nvmexpress.discovery"
	// The listen endpoint defaults of cmd/dnv-cdc (CM1). Only tcp is
	// accepted (CM2); 8009 is the IANA discovery port.
	DefaultCdcTrType  = "tcp"
	DefaultCdcAdrFam  = "ipv4"
	DefaultCdcTrSvcId = "8009"
	// CdcAdrFamIpv6 is the other legal --adr-fam value (CM2).
	CdcAdrFamIpv6 = "ipv6"
	// CdcRangeAll is the --range default: all sixteen ranges, so a
	// single-instance deployment needs no sharding flag (CM1). Range
	// digit h owns the sixteen shard codes h0…hf (DS2).
	CdcRangeAll = "0,1,2,3,4,5,6,7,8,9,a,b,c,d,e,f"
	// CdcMaxAdminSqSize is the admin SQ entry count: CAP.MQES is one less,
	// Connect's 0's-based SQSIZE is capped at CAP.MQES so the queue never
	// holds more entries than this (NP4), and it is the ASQSZ of every
	// discovery log entry (DS3) and of the cdc's own record (DS12). 32 is
	// NVME_AQ_DEPTH, what the Linux host asks for.
	CdcMaxAdminSqSize = 32
	// CdcAerl is Identify's AERL: up to CdcAerl + 1 outstanding AERs per
	// connection (NP11).
	CdcAerl = 3
	// CdcMaxH2CData is ICResp's MAXH2CDATA and the framing cap: readPdu
	// refuses any PDU whose PLEN exceeds the CapsuleCmd header plus this
	// value, before reading its payload. The 1024 B Connect data blob is the
	// only host-to-controller data dnv-cdc ever interprets — in-capsule data
	// on any other command is accepted and discarded (NP2, NP3). 8192 is
	// NVME_TCP_ADMIN_CCSZ, the host's own admin capsule budget.
	CdcMaxH2CData = 8192
	// The discovery log page geometry (DS9): a header block followed by
	// fixed-size entries, both as the specs lay them out.
	CdcDiscLogHeaderSize = 1024
	CdcDiscLogEntrySize  = 1024
	// CdcCntlIdMax is the top of the dynamic CNTLID range [1, CdcCntlIdMax]
	// assigned round-robin at Connect (NP5). 0xffff is the "dynamic
	// controller" wildcard and 0xfff0…0xfffe are reserved.
	CdcCntlIdMax = 0xffef
	// CdcMaxPendingConnCnt is the most pending connections an instance
	// holds: accepted, with no successful Connect yet, a refused Connect
	// included (NP1). At it the accept loop stops accepting until one
	// connects or ends, so new connections wait in the kernel's listen
	// backlog as they do before the first scan (CM4).
	CdcMaxPendingConnCnt = 256
	// DefaultCdcPendingTmoMs is a pending connection's pre-Connect deadline,
	// counted from accept and moved by nothing: not the ICReq, not a refused
	// Connect (NP10). A host's kernel sends its ICReq at its TCP connect and
	// its Connect within moments of the ICResp, which the controller sends as
	// soon as it accepts.
	DefaultCdcPendingTmoMs = 10000
	// DefaultCdcKeepAliveGraceMs is added to a connection's KATO before it
	// is reaped (NP10): dnv's own fixed allowance for a late keep-alive. nvmet
	// has no fixed grace: its timer runs for KATO, rounded up to whole
	// seconds, and, having seen a command since it was armed (a Keep Alive,
	// which also re-arms it, counts), runs once more before it reaps
	// (traffic-based keep-alive), so its cutoff lies between one and two
	// KATO after the last command, exactly two after a Keep Alive.
	DefaultCdcKeepAliveGraceMs = 10000
	// DefaultCdcZeroKatoTmoMs is the idle cutoff of a connected connection
	// whose KATO is zero (NP10) — a one-shot `nvme discover` is not
	// immortal. It mirrors nvmet's NVMET_DISC_KATO_MS.
	DefaultCdcZeroKatoTmoMs = 120000
	// DefaultCdcRescanInterval is the seconds between retries of a failed
	// etcd scan (WV5). The server keeps answering from the held state
	// meanwhile (DS10) — or, before the first scan has landed, answers no
	// host at all (CM4).
	DefaultCdcRescanInterval = 10
	// DefaultCdcFullReadInterval is the seconds a watch generation runs
	// before the cdc reads its whole prefix again (WV7): the bound on how
	// long a change that a watch lost while it still heard etcd stays
	// unserved.
	DefaultCdcFullReadInterval = 300
)

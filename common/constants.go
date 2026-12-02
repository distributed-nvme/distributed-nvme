package common

import "time"

const (
	ValidStrPattern = `^[a-zA-Z0-9\-_/.:]+$`
	MaxStrSize      = 64
	// ValidNqnPattern is "nqn.", a date, a lower-case domain, a ':' and a
	// suffix of letters, digits, '.', '_', ':' and '-': no '/' and no
	// whitespace, since an NQN names a configfs directory. The gateway
	// refuses ".." on top of it. The ':' after the domain part is required,
	// so the well-known discovery NQN "nqn.2014-08.org.nvmexpress.discovery"
	// can never validate (architecture.md, Common validation).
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
	// (architecture.md, Common validation): the agents hand tr_type to the
	// kernel, which matches the transport's name exactly, and dnv-cdc
	// renders no other words into a discovery log entry (cdc.md DS3).
	NvmeTrTypeTcp  = "tcp"
	NvmeAdrFamIpv4 = "ipv4"
	NvmeAdrFamIpv6 = "ipv6"

	ShardBucketSize = 256
	ShardCodeFmt    = "%02x"

	MaxDnExtSize       = 1024 * 1024 * 1024 * 1024
	MinDnExtSize       = 64 * 1024 * 1024
	DefaultDnExtSize   = 1 * 1024 * 1024 * 1024
	DefaultDnBin0Shift = 0
	DefaultDnBin1Shift = 4
	DefaultDnBin2Shift = 8
	DefaultDnBin3Shift = 12
	// DnExtSizeUnit is the unit an extent size comes in: CreateCluster
	// refuses one that is not a whole number of it (architecture.md, Common
	// validation), so every run of a side starts and ends on a sector and on
	// a 4 KiB physical block, and the runs of a side sum to the side.
	DnExtSizeUnit = 4096

	MaxHealthCheckInterval     = 3600
	MinHealthCheckInterval     = 1
	DefaultHealthCheckInterval = 2

	// The md check of a cluster's groups (ClusterConf.md_check_conf;
	// dnv-worker.md AR16): the days between two checks of one group, the
	// default a cluster created without the setting stores and the largest
	// a create takes; zero turns the check off.
	DefaultMdCheckDays = 30
	MaxMdCheckDays     = 365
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
	// MdCheckRequestBound is how long the sp worker lets one check request
	// stand before it ends the request unfinished and schedules the next
	// (dnv-worker.md AR16), in seconds: two days, far more than md takes to
	// read a group at its own minimum speed.
	MdCheckRequestBound = 2 * 24 * 3600
	// MdCheckDoneFresh is how long, in seconds, a check the primary ran to
	// its end (MdCheck.done_epoch) counts for the sp worker's repair of a
	// leg for md's bad-block ranges (dnv-worker.md AR8): two days, the
	// bound on a request, so a group whose repair waits on something else
	// asks for a new check at most once that long while its checks end.
	MdCheckDoneFresh = 2 * 24 * 3600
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

	// CreateClone checks a source's stripe and block size against these same
	// bounds (architecture.md, raid0 bitmap math), so every legal pool is a
	// legal clone source. A pool's own block is held further, to
	// MaxNvmeTcpCmdBytes (architecture.md, Common validation, the block's
	// bound), so MaxDmPoolDataBlockSize bounds a clone source's block alone.
	MaxDmPoolDataBlockSize     = 1 * 1024 * 1024 * 1024
	MinDmPoolDataBlockSize     = 64 * 1024
	DefaultDmPoolDataBlockSize = 1 * 1024 * 1024
	// A cluster that names no stripe stores its data block size, at most
	// MaxDmRaid0StripeSize (model.DefaultStripeSize). A pool that names none
	// takes the cluster's, narrowed so that the stripe times the pool's slice
	// count stays within MaxNvmeTcpCmdBytes (model.FitStripe).
	MaxDmRaid0StripeSize = 1 * 1024 * 1024
	MinDmRaid0StripeSize = 4 * 1024
	// MaxNvmeTcpCmdBytes is the most data one NVMe/TCP command may carry to a
	// node's kernel target: nvmet-tcp refuses a larger one with an IO error
	// that is not retried. The value is the kernel's, not a dnv setting. A
	// host lets one request grow to the optimal IO size its namespace
	// reports when that is larger, so CreateStoragePool holds a pool's
	// stripe times its slice count, the optimal IO size of its volumes, to
	// this bound, and CreateClone holds a clone's dm-clone to it
	// (architecture.md, Common validation and Clones).
	MaxNvmeTcpCmdBytes = 4 * 1024 * 1024
	// ThinMetaBlockSize is dm-thin's fixed metadata block size: a thin pool
	// counts its metadata used and total in these blocks, never in its
	// data_block_size, and a meta group's data region holds data_blocks x
	// block size / ThinMetaBlockSize of them (dnv-worker.md AR6;
	// model.GrowUncounted).
	ThinMetaBlockSize = 4096
	// ThinMetaMaxBlocks is the most metadata blocks a thin pool uses, however
	// large its metadata device: dm-thin caps the device at
	// DM_SM_METADATA_MAX_SECTORS, 255 x (2^14 - 64) blocks of
	// ThinMetaBlockSize (ThinMetaBlocks; cnagent.md CN13). A pool that
	// reports this total has no meta grow pending (model.GrowPending;
	// dnv-worker.md AR6), since no grow can raise it.
	ThinMetaMaxBlocks = 255 * ((1 << 14) - 64)

	// MinChunkBlockCnt, MaxChunkBlockCnt and DefaultChunkBlockCnt are the
	// bounds and the default of redund_md_raid1.bitmap_chunk_block_cnt, the
	// md bitmap chunk counted in pool data blocks (architecture.md, Common
	// validation). A dm-clone region has no parameter of its own: it is the
	// data_block_size of the SP a clone copies into or whose side a migration
	// moves.
	MinChunkBlockCnt     = 1
	MaxChunkBlockCnt     = 1024
	DefaultChunkBlockCnt = 128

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
	// typing a 2, so moving the default moves what the two CLIs say.
	DefaultSliceCntPerSp = 2
	MaxCloneCntPerSp     = 64
	MaxXferCntPerSp      = 4
	MaxMigrCntPerSp      = 4
	// MigrCancelWaitSeconds bounds how long a forced CancelMigration's
	// answer waits, after its write, for the primary to use the old side's
	// path alone (architecture.md, Migrations): the old side's disk node and
	// the new side's each apply the cancel at their next syncup, and the
	// primary at its own cntlr's, which the worker sends within a few check
	// rounds, and a minute leaves room for a slow round without holding the
	// caller long.
	MigrCancelWaitSeconds = 60
	MaxSideCntPerDn       = 1024
	MaxCntlrCntPerCn      = 256
	// MaxRetiredLegPerGrp is the most retired legs a group holds: the kept
	// sides of the legs its finished repairs replaced. A retired side keeps
	// its extents and its place in its disk node's side_ptr_list, and the
	// drains' transactions, which give a group's retired sides back, and the
	// messages that carry the lists need a bound; two keeps the copies the
	// group's last two repairs set aside. An operator's CreateRepair with a
	// fresh new leg refuses a group at the bound, and from a retired leg it
	// is allowed there, since FinishRepair then retires one leg and the
	// repair took one. The sp worker's repair takes a fresh leg at the bound,
	// and its FinishRepair gives back the group's oldest retired leg before
	// it retires one, so FinishRepair never passes the bound.
	MaxRetiredLegPerGrp = 2
	// MaxGrpCntPerSlice is the most groups EACH of a slice's two group lists
	// (meta_grp_list, data_grp_list) holds. A group's two md names carry its
	// index in its list as two hex digits (%02x, architecture.md, md names), and
	// that fixed width is what keeps "md_" + CnMdDevName within the kernel's
	// DISK_NAME_LEN; index 256 would widen to three digits. GrowSlice, the
	// one op that appends a group to an existing slice, refuses at the
	// ceiling (model.GrpListFull), and common/name_fmt_test.go
	// TestMdNamesAtTheGroupCeiling is the tripwire that fails when the
	// ceiling is raised past what the names can carry.
	MaxGrpCntPerSlice = 255
	// MaxAllocLegPerGrp is the allocator's per-group leg count, the most legs
	// a group has: every allocating path picks between 1 leg (RedundNone)
	// and 2 (RedundMdRaid1), and no allocating path builds a wider group.
	//
	// SPD1: it is CITED from all three places that make that choice —
	// gateway/alloc.go legCntOf, model/ops.go legCntOf and worker/reaction.go
	// legCnt — and from the sp-drain batch budget tripwire
	// (gateway/txnbudget_test.go TestSpDrainBatchBudget), the clone drain's
	// final-step tripwire (TestFinishCloneDeleteTxnBudget) and CreateClone's
	// (TestCreateCloneTxnBudget), so that widening the allocator's group
	// shape without revisiting MaxDelGrpPerTxn fails a test instead of a
	// deployment.
	MaxAllocLegPerGrp = 2
	// MaxDelGrpPerTxn is the most groups ONE sp-drain batch removes from one
	// slice in a single transaction (dnv-worker.md SPD10). It bounds
	// transaction SIZE, not rate — strictly sequential batches are the
	// pacing — and it is a package constant rather than configuration for
	// exactly that reason. A batch runs only once the pool's repairs and
	// retired legs are gone (MaxDelRepPerTxn below), so a popped group gives
	// back its legs' sides alone, at most six compares on a DN of its own,
	// and the SPD13 arithmetic it must satisfy is
	//
	//	6 + 6 x MaxDelGrpPerTxn x MaxAllocLegPerGrp <= EtcdMaxTxnOps
	//
	// which gateway/txnbudget_test.go asserts from the named constants (SPD14).
	MaxDelGrpPerTxn = 20
	// MaxDelRepPerTxn is the most repairs ONE batch of the sp drain's
	// repair phase deletes in a single transaction, and
	// MaxDelRetiredLegPerTxn the most retired legs one batch of its
	// retired-leg phase deletes (dnv-worker.md, The sp drain). Like
	// MaxDelGrpPerTxn they bound transaction SIZE, not rate, and are package
	// constants for that reason. A batch takes the repairs or the retired
	// legs of one parent, a slice or a clone, and reads that parent for its
	// groups' ext_cnt. Its fixed part is six compares, the SpConf, the parent
	// and SpRev read and written, and each item costs its own key read and
	// deleted plus the one side it gives back, at most six compares on a DN
	// of its own: a repair has one new leg of one side, and a retired leg
	// one side. So
	//
	//	6 + 8 x MaxDelRepPerTxn        <= EtcdMaxTxnOps
	//	6 + 8 x MaxDelRetiredLegPerTxn <= EtcdMaxTxnOps
	//
	// which gateway/txnbudget_test.go asserts from the named constants, and
	// model/repairdrain_test.go commits at the widest shape.
	MaxDelRepPerTxn        = 64
	MaxDelRetiredLegPerTxn = 64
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
	// NOT fit 128, such as
	// CreateStoragePool's 967-compare maximum shape, the sp drain's
	// 246-compare D2 batch and the created flip's 514-compare transaction
	// (see EtcdMaxTxnOps and MaxFlipCreatedPerTxn below).
	MaxDelBmPerTxn = 64

	// IdStepStride is how far the id step, AdvanceClusterIds, moves each
	// uint64 id counter of a cluster: the next_id of its three globals and
	// of each of its pools (architecture.md, etcd backup and restore;
	// Clusters). 2^40 is far more ids than a cluster hands out between a
	// backup and its restore, and it leaves a counter room for about 2^24
	// steps; the step refuses one that would wrap.
	IdStepStride = 1 << 40
	// ThinIdStepStride is how far the id step moves each pool's next_dev_id,
	// one sixteenth of dm-thin's id range; the step never moves one past
	// MaxThinDevId + 1, nor backward (architecture.md, Clusters). Unlike
	// IdStepStride it is not far more than a pool can hand out between a
	// backup and its restore: a pool that handed out more thin ids than this
	// since the backup hands some of them out again after the step
	// (architecture.md, Known limits).
	ThinIdStepStride = 1 << 20
	// MaxThinDevId is the largest thin id dm-thin takes: its device ids are
	// 24 bits wide. CreateThinDevice refuses a pool whose next_dev_id has
	// passed it, so no thin id above it is handed out (architecture.md, Thin
	// devices).
	MaxThinDevId = 1<<24 - 1

	CnCntlidSlotBase = 10000
	CnCntlidSlotStep = 5000
	CnCntlidSlotCnt  = 8

	DnCntlidSlotBase = 10000
	DnCntlidSlotStep = 5000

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

	DnvPrefix = "dnv"
	DmPrefix  = "dnv"
	NqnPrefix = "nqn.2024-01.io.dnv"
	// NvmeModel is the NVMe model number dnv sets (architecture.md [D2]): the
	// attr_model of every side export (dnagent.md DN10) and transfer subsystem
	// (cnagent.md CN17), the model the gateway stamps on every Subsystem, which
	// the cn agent writes verbatim (cnagent.md CN16), and the MN of dnv-cdc's
	// Identify (cdc.md NP7); a migration source export carries none. Hosts see
	// one device only while every cntlr presents the same serial and model, so
	// it never moves with a build; it shares the prefixes' spelling, not their
	// role.
	NvmeModel = "dnv"

	// CloneMetaBaseBytes is the dm-clone superblock budget of CloneMetaBytes
	// and CloneMetaUnits, the part of a copy's metadata that does not grow
	// with its regions. It is exactly one DnCloneMetaUnit, so a copy of one
	// region or more needs two units or more (architecture.md, Metadata
	// units).
	CloneMetaBaseBytes = 4 * 1024 * 1024
	// CloneMetaGrpExtCnt is the ext_cnt of a clone meta group, the group a
	// clone owns (architecture.md, Terminology and object model): one extent
	// per side, the same for every clone, so every clone meta group has one
	// shape.
	CloneMetaGrpExtCnt = 1

	// dnv DN disk format ([D13]). All byte offsets on the raw --disk device.
	DnHeaderOffset     = 0 // 4 KiB header block
	DnHeaderSize       = 4096
	DnTableSlotAOffset = 4 * 1024 * 1024  // volume-table slot A
	DnTableSlotBOffset = 20 * 1024 * 1024 // volume-table slot B
	DnTableSlotSize    = 16 * 1024 * 1024
	DnCloneMetaOffset  = 64 * 1024 * 1024  // dm-clone metadata slot area
	DnCloneMetaSize    = 192 * 1024 * 1024 // 48 units
	DnCloneMetaUnit    = 4 * 1024 * 1024   // slot allocation granularity
	DnDataOffset       = 256 * 1024 * 1024 // extent area start (fixed!)

	// DnLogicalBlockSize is the one logical block size, in bytes, a disk
	// node's --disk may have (dnagent.md DN3): GetDnSize refuses any other,
	// and the DN converge reports it and formats no blank disk of it.
	DnLogicalBlockSize = 512

	// DnCloneMetaUnitCnt is the DN clone-metadata slot area in units, shared
	// by every migration destination the node hosts: the ceiling of a DN's
	// used_meta_units, which CreateMigration never passes (architecture.md,
	// Metadata units). It is derived from the disk format above and is not
	// part of it.
	DnCloneMetaUnitCnt = DnCloneMetaSize / DnCloneMetaUnit

	// DefaultLocalStorPrefix is the directory an agent keeps its local store
	// in when --local-store is not given (architecture.md, Agent local-store paths).
	// It must exist before the agent starts (dnagent.md SH3). Not /var/tmp, where the
	// stock tmpfiles rule of some distributions deletes files that nothing
	// has touched for 30 days: a store file is written only when a request for
	// its object is applied and read only at startup.
	DefaultLocalStorPrefix = "/var/lib/dnv"

	IdKeyFmt     = "%016x"
	FreeSpaceFmt = "%016x"
	BinIdxFmt    = "%01x"
	BmIdxFmt     = "%02x"

	CmdSoftTimeout = 3
	CmdHardTimeout = 5
	// MdBuildTimeout bounds a cn agent's mdadm --create and --assemble of a
	// group's array in place of CmdSoftTimeout, the hard stop following
	// CmdHardTimeout-CmdSoftTimeout later as for every command: on a node
	// that builds many arrays at once an assembly can take longer than
	// CmdSoftTimeout, and a stop once md holds a member leaves the array
	// inactive (cnagent.md CN12).
	MdBuildTimeout = 15
	// ThinCheckTimeout bounds, in seconds, each thin_check run of a cn
	// agent's background check of a slice's thin-pool metadata (cnagent.md
	// CN13, The needs-check mark): thin_check reads every
	// mapping of the metadata, which dm-thin caps at 16 GiB, so a run can
	// take minutes; an hour is far past that and still ends a run that
	// hangs.
	ThinCheckTimeout = 3600
	// ThinCheckConcurrency is how many of those runs a cn agent makes at
	// once: each holds one of the OsClient's command places for as long as
	// it runs, so after a switch reload that marked many slices' pools the
	// checks still leave the agent's other commands their places.
	// ThinCheckRetrySeconds is how long a slice whose run did not pass
	// waits before its next run.
	ThinCheckConcurrency  = 2
	ThinCheckRetrySeconds = 30

	// The clone pair has no defaults: a clone's DmCloneConf is stored as sent
	// and forwarded to the cn agent untouched, so a zero there leaves the
	// dm-clone target's own default in place (model/ops.go,
	// ResolveEventThreshold's note). Only the migration pair is resolved, by
	// worker/sprole.go's migrCloneConf. validateDmCloneConf
	// (gateway/validate.go) holds both pairs to these two maxima.
	MaxCloneThreshold = 8
	MaxCloneBatchSize = 4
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

	DefaultMigrThreshold = 1
	DefaultMigrBatchSize = 1
	// MigrBmPieceBytes is the size of every piece of a migration's bitmap
	// but the last: the worker reads a leg's bitmap whole and cuts it into
	// such pieces (dnv-worker.md BM7), each a multiple of 8 blocks, so the
	// pieces join at the byte.
	MigrBmPieceBytes = 4 << 20
	// MaxMigrBmCnt bounds a migration piece's bm_idx on the destination's
	// DN (dnagent.md DN15): MaxMigrBmCnt pieces cover GrpcMaxMsgSize, more
	// than the largest leg bitmap one GetLegBm reply carries.
	MaxMigrBmCnt = 16

	DefaultPrimaryUnhealthy    = 4
	DefaultCntlrUnhealthy      = 600
	DefaultSideUnhealthy       = 600
	DefaultLegUnhealthy        = 1200
	DefaultPoolLowWatermarkPct = 50

	// NvmeNsidAll is the NSID that addresses every namespace of a
	// controller in NVMe; nvmet makes no namespace of it, nor of 0, so
	// CreateNamespace refuses both as an ns_idx and CreateClone both as a
	// source's src_ns_idx (architecture.md, Subsystems, namespaces and
	// Clones).
	NvmeNsidAll = 0xFFFFFFFF

	// DefaultNvmeFastIoFailTmo is the fast IO fail timeout, in seconds, of
	// every connection an agent makes (dnagent.md SH20) but a leg's whose
	// pool sets event_threshold.leg_fast_io_fail_tmo, and the most that
	// member may set; MinLegFastIoFailTmo is the least (architecture.md,
	// Common validation).
	DefaultNvmeFastIoFailTmo = 5
	MinLegFastIoFailTmo      = 1

	// IoStatErrorMax bounds the text an inspect call's counter read puts in
	// a device's entry when the read fails (cnagent.md CN23; dnagent.md
	// DN16), keeping the text's end, where the cause is; the agent's own
	// record of the failed read holds it whole. So a cntlr's inspect reply,
	// an entry per leg beside the cntlr report, fits GrpcMaxMsgSize at the
	// cardinality limits.
	IoStatErrorMax = 128
	// AgentTextMax bounds every text an agent writes into a row or beside
	// one (architecture.md, Live-state reporting): a row's details, a group
	// reading's refusal, a repair verdict's refusal and waits, a forced
	// start dry run's refusal and each text of its list of refusals, the
	// error of each failure line of a leftover answer and every other
	// AgentReply's details. A longer text keeps its head, what failed, and
	// its end, where a command's cause is; the agent's log record of a
	// command keeps the command's text whole. The value is the largest round
	// one at which a cntlr's inspect reply, every such text at the cap, fits
	// GrpcMaxMsgSize at the cardinality limits (model's
	// TestWidestMessagesFitGrpcMaxMsgSize); the longest texts the agents
	// compose from ids, md change counts and md identities fit it uncut, but
	// for the error of a forced start refused for two refusals or more,
	// whose head names their kinds (cnagent.md CN12).
	AgentTextMax = 224

	// Default cap on the number of in-flight OsClient operations
	// (commands + directory listings + modification-time reads +
	// device-number reads + file I/O + proto I/O combined). See osclient.md.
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

	// The DEFAULT configfs id of the nvmet port an agent converges
	// (architecture.md, Disk node; Controller node, common: exactly one port
	// per agent).
	// `dnv-agent --nvmet-port-id` overrides it, which is what lets several
	// agents share one node's kernel, each converging its own port.
	NvmetPortId = 1

	// The DEFAULT IO queue cap of every subsystem an agent links to its
	// port: the subsystem's attr_qid_max, the number of IO queues one
	// controller of it may create, each its own TCP connection
	// (dnagent.md SH32). `dnv-agent --nvmet-qid-max` overrides it, and 0
	// writes none, which leaves nvmet's own default, NvmetQidMaxLimit.
	// No measurement on a host with many CPUs chose it (architecture.md,
	// Known limits).
	NvmetQidMax = 8

	// nvmet's bound on attr_qid_max (NVMET_NR_QUEUES), which is also its
	// default for a new subsystem.
	NvmetQidMaxLimit = 128

	// The three fixed ANA groups on every nvmet port (architecture.md
	// [D4]). Group 1 always exists in nvmet and defaults to optimized;
	// groups 2 and 3 are created at port setup. Each group's state is fixed
	// — EnsurePort writes it probe-first and rewrites a drifted one — and
	// every ANA transition rewrites a namespace's ana_grpid instead.
	AnaGrpIdOptimized    = 1
	AnaGrpIdNonOptimized = 2
	AnaGrpIdInaccessible = 3

	// AgentReply.code values (dnagent.md SH8, SH9). 0 = OK. Codes 1-3 and
	// ReplyCodeSaveFailed are rejections: the request was not applied, so
	// the worker reads no verdict from the reply's rows. ReplyCodeLeftover
	// (4) is accepted: the worker reads the rows exactly as for 0
	// (worker/health.go accepted). A worker reads a code it does not know as
	// a rejection (dnv-worker.md RW5).
	// Any code != 0 in a Check* reply whose observation is not too old makes
	// the worker issue a Syncup* (dnv-worker.md RW4 step 5, HL7), and in a
	// Push*Bitmap reply ends that push plan. Among the rejections the
	// specific value sets the level of the worker's `syncup rejected` record
	// (a stale revision and a failed save log at Error), and a round's reply
	// that refuses the object as unknown is not judged by its observation's
	// age (dnv-worker.md HL7); otherwise the value serves details and tests.
	ReplyCodeStaleRevision = 1
	ReplyCodeUnknownObject = 2
	// ReplyCodeInvalidConf refuses a request whose conf carries a value the
	// control plane cannot have written — a proto3 zero where architecture.md,
	// Common validation, requires a concrete geometry, or a side's length to
	// zero the sp worker cannot have derived from it (dnagent.md DN8). The
	// object is known and the revision is current; it is the conf that is
	// unusable, which is why it is neither of the two above.
	ReplyCodeInvalidConf = 3
	// ReplyCodeLeftover reports an ACCEPTED request with residue: the
	// desired state is stored and the converge built what it could, but the
	// node still holds objects the desired state does not want, or an
	// enumeration of what exists did not answer. It is the one thing that
	// travels in agent_reply rather than in the *Info rows, because a
	// leftover by definition has no row — nothing wanted names it. An agent
	// also reports a few conditions this way so that the worker re-sends the
	// Syncup* whose converge acts on them (architecture.md, Teardown by
	// sweep); dnagent.md, Names and constants in `common`, and cnagent.md
	// CN30 say which.
	// Only a read's verdict names most of them; a converge's code names the
	// dn's unconfirmed disk identity too, and alone the record its pass could
	// not free (dnagent.md DN16, DN19).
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
	// cannot keep it. A dn agent refuses with it too a migration bitmap
	// piece whose push could not first remove the chunks stored at its
	// index and above, or could not then save the piece (dnagent.md DN15);
	// a push reply carries no revision.
	ReplyCodeSaveFailed = 5
	// ReplyCodeStarting answers a request to an agent whose startup pass has
	// not ended (dnagent.md SH33): every check round and info read, which
	// carry no observation, and every Syncup* and push, which the agent does
	// not apply. A bitmap read and the inspect call, whose replies carry no
	// code, fail with the gRPC status Unavailable instead. The reply's stamp
	// carries the agent's start time (ObsStamp.agent_start_time), by which
	// the worker bounds how long it holds its verdict (dnv-worker.md HL8).
	// It is a rejection: nothing was applied.
	ReplyCodeStarting = 6

	// The migration destination's in-pass retry of its connect to the
	// migration source export (dnagent.md DN13 step (3)). After the cutover
	// the src side links that export to its nvmet port only after its step 1
	// and the suspend that starts its step 2 (DN12), in its own pass, so the
	// dst side's first connect often comes too early. A connect that fails
	// is tried again after DnMigrConnectRetryPause, within the same converge,
	// for as long as the pass's budget covers the pause; each failed
	// connect's own elapsed time draws on the budget too. The budget is
	// DnMigrCutoverConnectBudget in the converge the cutover brings — a
	// request without cutover_pending for a migration whose flag the request
	// this process held before it carried — sized to outlast the src side's
	// own cutover pass on a loaded node, and DnMigrConnectPassBudget in
	// every other converge. Only once it is spent does the pass fail its
	// connect, which the side's verdict names, so a src side whose pass
	// outlasts even the longer budget leaves the migration gap to the
	// converge the worker's next re-send brings. The namespace wait below
	// has a budget of its own. These three are time.Durations.
	DnMigrConnectPassBudget    = 1 * time.Second
	DnMigrCutoverConnectBudget = 5 * time.Second
	DnMigrConnectRetryPause    = 100 * time.Millisecond

	// The migration destination's wait for the source namespace (dnagent.md
	// DN13 step (3)). The kernel returns from `nvme connect` once the
	// controller is live and only QUEUES the namespace scan that adds the
	// namespace node, so right after a connect that succeeded the pass
	// re-reads the subsystem until the device is there, pausing
	// DnMigrDstNsPause between reads and DnMigrDstNsWait in all (the reads
	// themselves are not counted). It is not a connect retry: that is the
	// in-pass retry above. time.Durations, like the three above.
	DnMigrDstNsWait  = 1 * time.Second
	DnMigrDstNsPause = 50 * time.Millisecond

	// DnExportOrphanGrace is the age a :2: export without namespace one must
	// exceed before a sweep lists its namespaces and, when it has none, its port
	// links, and before a sweep removes it when it has no namespace at all, is
	// linked to no nvmet port or only to this agent's own, and no held side
	// claims it (dnagent.md DN6). Having no namespace is ALSO every export's
	// shape between its subsystem `mkdir` and its namespace `mkdir`, and on a
	// kernel shared by several dn agents the build in that window may be a
	// sibling's, whose request this agent cannot see; only age tells an
	// abandoned one from one in flight, so a younger one is left alone whatever
	// it holds and whatever port it is linked to. The age comes first because it
	// is one read of the directory itself (dnagent.md SH18), while the
	// namespaces are a listing, and the port links a listing of the ports
	// directory and one of each port's links. So the grace also bounds that
	// cost: a live export that reads older than it while it has no namespace — a
	// removal, a build that slow — costs each agent on the kernel that holds a
	// side of its sp, save one whose held side claims it, those listings once in
	// each pass that meets it, background reads included, and a lower grace makes
	// more of them read old (dnagent.md, Known limits). The age is read from the
	// node — the subsystem directory's mtime, as exact as the kernel keeps it —
	// and never remembered. A time.Duration, like the two above.
	DnExportOrphanGrace = 30 * time.Second

	// CnSubsysOrphanGrace is the age a host-facing subsystem with no
	// namespace device, no allowed host and no port link, which no held
	// cntlr request claims, must exceed before the cn agent's node-level
	// sweep removes it, whatever its model (cnagent.md CN21); a younger one
	// is left alone. It is the dn's export grace, for the same reason: such
	// a subsystem may be a build in flight between its `mkdir` and its
	// first namespace, and only its age tells it from one left behind. The
	// age is the subsystem directory's mtime, read in the agent's own
	// process, and no attribute file of such a subsystem is ever read: on a
	// kernel that stamps the directory on an attribute lookup, each read
	// would keep it young. One with a host or a port link is judged by its
	// model alone, with no age. A time.Duration, like the one above.
	CnSubsysOrphanGrace = DnExportOrphanGrace

	// Side provisioning ([D15], architecture.md, Side provisioning protocol,
	// dnagent.md DN9): the background zeroing goroutine zeroes the prefix of
	// the side that side_conf.zero_bytes names, through the side's
	// dm-linear, at most DnZeroBatchMaxBytes per `blkdiscard --zeroout`
	// command, and persists the count of bytes zeroed from the side's start
	// after each success. A bound in bytes keeps a command's length, and so
	// its run time, independent of the extent size. A failed or timed-out
	// batch is retried no sooner than DnZeroRetryInterval seconds later,
	// never a hot loop.
	DnZeroBatchMaxBytes = 64 * 1024 * 1024
	DnZeroRetryInterval = 5

	// DnStoreTestInterval is how often an agent's store test loop tests its
	// local store's disk with a small write while no refusal holds
	// (agent.Store.Test; dnagent.md DN18, cnagent.md CN28), so a full disk
	// marks the node before a save is needed; the cn agent's loop runs at
	// the dn agent's values. DnStoreTestSize is that write's size in bytes.
	// A time.Duration and a count.
	DnStoreTestInterval = 60 * time.Second
	DnStoreTestSize     = 4096
	// DnZeroBatchMinBytes is the floor a side's batch backs off to. A batch
	// the soft timeout killed halves the side's next one, rounded down to a
	// whole DnZeroBatchMinBytes and never below it; a success doubles it
	// again up to DnZeroBatchMaxBytes; DnZeroKillBackoff kills in a row drop
	// it straight to the floor. So the floor, not DnZeroBatchMaxBytes,
	// decides whether zeroing makes progress on a slow or busy disk
	// (architecture.md, Side provisioning protocol). Both bounds are whole
	// multiples of DnZeroAlign, so a batch starts and ends on one.
	DnZeroBatchMinBytes = 1 * 1024 * 1024
	// DnZeroAlign is the unit a side's length to zero comes in: the side conf
	// gate refuses a side_conf.zero_bytes that is not a whole multiple of it
	// (dnagent.md DN8), since a `blkdiscard --zeroout` must start and end on
	// the disk's logical block. The sp worker's lengths are whole pool
	// blocks, which are multiples of it.
	DnZeroAlign = 4096
	// DnZeroConcurrency caps the zeroing batches one agent runs at once,
	// however many of its sides are zeroing: N concurrent batches split the
	// disk's zeroing rate N ways, so with no cap a busy DN would have every
	// batch killed at CmdSoftTimeout and redone for ever. The batch size is
	// rate control that lives in the side's goroutine only — a restart
	// begins again at DnZeroBatchMaxBytes — and never decides what is
	// zeroed: the record's zeroed count does.
	DnZeroConcurrency = 2
	DnZeroKillBackoff = 2

	// Seconds between two leg health-probe rounds (architecture.md, Group
	// on-leg layout: meta region, data region, health block) on a primary
	// cntlr, and how long one probe IO may stay in flight before the leg
	// is reported stalled (cnagent.md CN11). Probes are single-flight per
	// leg and run outside every lock.
	CnLegProbeInterval     = 5
	CnLegProbeStallSeconds = 15

	// The primary's discard of a deleted thin volume (cnagent.md CN14, CN21):
	// the sweep's thin layer discards each volume whose id it deletes, from
	// the end of the volume's highest mapped block down, top chunk first, in
	// BLKDISCARDs of CnThinDiscardChunkBytes rounded down to whole pool
	// blocks, and sends at most CnThinDiscardPassChunks of them in one pass
	// over all its volumes.
	// Each one holds the cntlr's CN1 locks until the kernel answers it,
	// however long that takes, so the count is what bounds a pass's time in
	// them. What the count leaves is not discarded once the volume is
	// removed: the delete that follows ends the volume, and nothing
	// remembers it. The cn suite's discard case logs how long the discard
	// of a written volume takes, which is what the two sizes answer to.
	CnThinDiscardChunkBytes = 1 << 30
	CnThinDiscardPassChunks = 16

	// The leg health block (architecture.md, Group on-leg layout: meta region,
	// data region, health block): the last 4 KiB of the leg's meta region.
	// Payload = magic + writer id + timestamp, never interpreted on read
	// ([D6]).
	LegHealthBlockSize = 4096
	LegHealthMagic     = "DNVHLTH1"

	// The connect step's one wait budget per converge pass (cnagent.md CN10,
	// CN18). A pass — one convergeCntlr, whether a SyncupCntlr or the
	// startup reconcile runs it — gets one budget of CnConnectPassBudget, shared by every leg and every clone
	// source it connects, and exactly four things draw on it: a failed
	// attempt's own elapsed time, its dial of the side's address and its
	// `nvme connect`; the CnConnectRetryPause before each
	// in-pass retry of a failed connect; the steps of the wait for the
	// multipath namespace head after a connect this pass made, until the
	// head is complete — a CnNsScanPause while no head is picked, the far
	// shorter CnNsHeadPause while one is picked but its ng device is not
	// listed yet: the kernel's steps left once the head is listed end well
	// inside one CnNsScanPause, and a pause of that size there would spend
	// the budget the other legs of a large pass need; and the steps of the
	// wait for a leg path's write cache after a rescan (CnRescanPause).
	// A pause starts only while it fits in what is left; a failed attempt is
	// charged after it ran, so a slow one can overdraw the budget. The dial
	// bounds a side's first attempt at an address that does not answer by
	// CnConnectDialTimeout, which overdraws the budget at once: half as much
	// again as the budget, so a dial outlives one lost SYN, which Linux sends
	// again after a second. Once it is spent the pass behaves as it did
	// without it: the leg or the clone source fails with the same error, and
	// a later read names what a converge would connect or build (cnagent.md
	// CN30).
	// Unlike the whole-second integers above them, these five are
	// time.Durations.
	CnConnectPassBudget  = 1 * time.Second
	CnConnectRetryPause  = 100 * time.Millisecond
	CnNsScanPause        = 50 * time.Millisecond
	CnNsHeadPause        = 5 * time.Millisecond
	CnConnectDialTimeout = CnConnectPassBudget * 3 / 2
	// CnRescanPause is the step of the wait for a leg path's write cache
	// after the rescan of its controller (cnagent.md CN10, The write cache
	// of a leg's path): the fourth draw on the pass's wait budget. The
	// kernel's scan of one namespace ends well inside a few of them, and
	// CnRescanPauses caps the steps of one leg, so a leg whose rescan does
	// not take spends no more of the budget the pass's other legs need.
	CnRescanPause  = 5 * time.Millisecond
	CnRescanPauses = 20

	// CnFenceCheckInterval is the period of the cn agent's fence watch loop
	// (cnagent.md CN34), one NVMe walk of the node and a read of each
	// primary's legs that stops at its first optimized path: a host whose
	// path to an old primary comes back sends IO within its first second.
	CnFenceCheckInterval = 1 * time.Second

	// DmErrorWcSectors is the length of the last target of the table of a
	// device that fails every IO and reports a write cache (agent.
	// ErrorWcTable; architecture.md, Data-plane device stacks): an error
	// target that names a device with the write cache wanted, which it takes
	// and sends no IO. 8 sectors are 4 KiB, a whole block of every logical
	// block size a disk node or a loop device has.
	DmErrorWcSectors = 8
	// TdSizeFloor is the size in bytes a size a CreateThinDevice request
	// names must exceed (architecture.md, Thin devices; gateway.md GW17):
	// two DmErrorWcSectors blocks of 512-byte sectors, the largest device to
	// which agent.ErrorWcTable gives the one-target table, which reports no
	// write cache.
	TdSizeFloor = 2 * DmErrorWcSectors * 512
	// CnWcacheDir holds the file of a cn agent's write cache loop device
	// (cnagent.md CN15): a memory file system, which a reboot empties as it
	// ends the loop device. CnWcacheFileBytes is the file's size, one
	// DmErrorWcSectors.
	CnWcacheDir       = "/run/dnv"
	CnWcacheFileBytes = DmErrorWcSectors * 512
	// CnWcacheRetry is how long a cn agent waits after a make of its write
	// cache loop device failed before it tries again (cnagent.md CN15): a
	// make that fails, as without losetup, fails again at once, and every
	// converge asks for the device.
	CnWcacheRetry = time.Minute

	// The cut's wait (cnagent.md CN33). After a converge pass writes
	// "fatal" to a subsystem's stray connections, it lists the subsystem's
	// debug directory again, pausing CnStrayCutPause between listings,
	// until no stray connection is left; the pauses of every cut of one
	// pass draw on one budget of CnStrayCutPassBudget (the listings
	// themselves are not counted), so a pass whose cuts do not hold waits
	// that long in all, however many subsystems it steps. A kernel frees a
	// connection's directory a fraction of a second after the write, so
	// the pass's own row and reply say the cut held in the common case; a
	// cut the budget does not see hold is left to the worker's re-send.
	// time.Durations, like the connect step's five above.
	CnStrayCutPassBudget = 2 * time.Second
	CnStrayCutPause      = 50 * time.Millisecond

	// SuspendSeconds is the src-cutover grace window (architecture.md,
	// Migration, src step 2): a migration
	// source's per-CN dm-linears are held suspended for at least this long
	// before they are reloaded onto their dm-errors, so IO the old primary
	// still had in flight is absorbed rather than immediately failed. The
	// deferred bios are released against the dm-error table the reload
	// installs, so they error at the end of the window instead of replaying
	// onto the side's data ([D12]). It is a floor, not a deadline: the
	// reload happens on the first converge at or after it, and sooner where
	// an export above the linear is to go, since disabling a namespace waits
	// for its in-flight IO, which a suspended device does not complete
	// (dnagent.md DN12).
	SuspendSeconds = 60

	// dnv-worker (dnv-worker.md, Constants this document owns), plus one
	// constant this block holds for another document: EtcdMaxTxnOps is the
	// addition of gateway.md, Constants this document owns, and the
	// arithmetic tripwired against it is that section's for CreateStoragePool,
	// DeleteThinDevice, CreateCntlr and DeleteCntlr, dnv-worker.md's for the
	// created flip (RW19), for the cntlr replacement and the clone flip (MD6),
	// for the write of the flag that a group's array has run (AR15) and for
	// the two drains — SPD13/SPD14 for the sp drain, CLD11 for the clone
	// drain.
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
	// RetiredLegMaxAge is the age, in seconds from its retired_epoch, at
	// which the sp worker's retire timer may delete a retired leg: seven
	// days. The kept copy is stale by then, and the timer deletes one only
	// while its group's array is whole, so its data exists twice elsewhere.
	RetiredLegMaxAge = 7 * 24 * 3600
	// Per-call deadlines of the worker's agent RPCs (RW5, BM3).
	DefaultWorkerSyncupTimeout = 60
	DefaultWorkerPushTimeout   = 60
	// Seconds a fan-out that demotes a primary holds its sides and its other
	// cntlrs for the demoted cntlr to report its demotion applied (RW22): long
	// enough for a host running nvme-stas to drop the path the failover took
	// out of the discovery records before the sides fence it.
	DemotionHoldTimeout = 3
	// The bound of a failover's fence round, in cntlr_intervals (RW24): the
	// round ends at once with the last report it waits for, so the bound
	// costs time only when a side that answers its check rounds is slow to
	// report its fence; on the lab at 32 slices the reports took up to 4.8
	// seconds.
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
	// etcd serving dnv MUST run with --max-txn-ops=1024 or higher; etcd's
	// default is 128. etcd caps on max(len(Compare), len(Success), …), and
	// etcdutil's serializable-snapshot STM compares every key it read AND
	// every key it wrote, so that sum is what has to fit.
	//
	// The transaction this number is SIZED by is CreateStoragePool at its
	// widest shape, 967 COMPARES. Its STM costs 7 fixed (ClusterConf, SpConf
	// and SpGlobal read; SpConf, SpName, SpRev and SpGlobal put) + one put
	// per slice + 7 per distinct DN (DnConf, the scan's dn_capacity key and
	// DnRev read; DnConf, the dn_capacity del and put, and DnRev written)
	// + 8 per CN (the DN seven CN-keyed, plus that cntlr's own put), and
	// every factor of the widest shape is a ceiling constant:
	//
	//	7 + MaxSliceCntPerSp
	//	  + 7 x (2 x MaxSliceCntPerSp x MaxAllocLegPerGrp)
	//	  + 8 x MaxCntlrCntPerSp                        <= EtcdMaxTxnOps
	//
	// 32 slices x 2 groups per slice (planSpGroups) x MaxAllocLegPerGrp = 2
	// legs is 128 DNs, all distinct (the growing black list of architecture.md,
	// Per-operation allocation), and
	// MaxCntlrCntPerSp = 4 cntlrs on 4 distinct CNs, so it is
	// 7 + 32 + 7x128 + 8x4 = 967, which 1024 clears by 57. init_ext_cnt never
	// enters that count — it moves ExtCnt VALUES, not key counts — so the
	// shape is bounded by those three ceilings alone, and
	// gateway/txnbudget_test.go's TestCreateStoragePoolBudget asserts the
	// arithmetic from them. The headroom is thin in the DN dimension: one
	// more key read or written per DN inside that STM costs 128 compares.
	//
	// Other bounded transactions exceed etcd's default 128 too, without
	// sizing this number. The sp drain's D2 batch is one:
	// 6 + 6·MaxDelGrpPerTxn·MaxAllocLegPerGrp = 246
	// COMPARES at the maximum shape — SPD13's arithmetic, asserted at the
	// named constants by gateway/txnbudget_test.go's SPD14 tripwire and
	// committed against a real etcd by model/drain_test.go's
	// TestDrainSpSliceAtTheCeiling (dnv-worker.md SPD14). The created flip's
	// transaction is another, 2 x MaxFlipCreatedPerTxn + 2 = 514 COMPARES
	// (dnv-worker.md RW19; TestFlipCreatedTxnBudget,
	// TestFlipCreatedAtTheTdCeiling; see MaxFlipCreatedPerTxn below).
	// The sp drain's repair and retired-leg batches are two more:
	// 6 + 8 x MaxDelRepPerTxn and 6 + 8 x MaxDelRetiredLegPerTxn, 518
	// COMPARES each at the maximum shape (TestSpDrainRepairBatchBudget,
	// TestSpDrainRetiredLegBatchBudget; model/repairdrain_test.go's
	// TestDrainSpRepairsAtTheCeiling and TestDrainSpRetiredLegsAtTheCeiling
	// commit them).
	// The clone flip, the provisioned flip of the sides of clone meta groups,
	// is another (dnv-worker.md MD6): one STM reads and writes every Clone
	// its refs name, so a flip over every clone of a pool commits
	//
	//	2 x MaxCloneCntPerSp + 2 = 130 COMPARES
	//
	// (gateway/txnbudget_test.go's TestFlipCloneProvisionedTxnBudget; model's
	// TestFlipCloneProvisionedAtTheCloneCeiling commits it).
	// The write of the flag that a group's array has run is another
	// (dnv-worker.md AR15): one STM reads and writes every Slice and Clone
	// its refs name, with the SpConf read and SpRev, so a write over every
	// slice and every clone of a pool, which a pool whose records come from
	// before the flag existed gets in its first pass, commits
	//
	//	3 + 2 x MaxSliceCntPerSp + 2 x MaxCloneCntPerSp = 195 COMPARES
	//
	// (gateway/txnbudget_test.go's TestMarkGroupsArrayMadeTxnBudget; model's
	// TestMarkGroupsArrayMadeAtTheCeiling commits it).
	//
	// Three transactions that read every clone of the pool stay under etcd's
	// default: CreateClone, which also verifies and charges the DN of each
	// leg of its clone meta group and reads every transfer (93 COMPARES,
	// TestCreateCloneTxnBudget), CreateTransfer (75,
	// TestCreateTransferTxnBudget), and UpdateStoragePoolCntlidSlotList
	// (105, TestUpdateCntlidSlotListTxnBudget). The cntlr mutators
	// read no clone, since a clone charges no CN: the gateway's CreateCntlr
	// and DeleteCntlr commit 60 COMPARES each at the ceilings
	// (TestCreateCntlrTxnBudget, TestDeleteCntlrTxnBudget), and the worker's
	// ReplaceCntlr (dnv-worker.md MD6)
	//
	//	19 + MaxCntlrCntPerSp + MaxSliceCntPerSp + 3 x MaxSsCntPerSp
	//	   = 67 COMPARES
	//
	// — 19 fixed keys, one read per cntlr and slice, and a Subsystem read
	// and a CdcEntry read and put per subsystem
	// (gateway/txnbudget_test.go's TestReplaceCntlrTxnBudget; model's
	// TestReplaceCntlrAtTheCeiling commits it).
	//
	// DeleteThinDevice stays below all seven — the create, D2, the sp
	// drain's repair and retired-leg batches (dnv-worker.md SPD15), the two
	// flips and the array_made write — whatever the td count: its deciding
	// STM commits having read the fixed resolution and token keys, the
	// target td and one key per subsystem and per clone of the SP, so with
	// its three writes it is
	// 7 + MaxSsCntPerSp + MaxCloneCntPerSp = 75 COMPARES at the ceilings
	// (gateway/txnbudget_test.go's TestDeleteThinDeviceBudget). The
	// walk over every td for uncreated snapshots is a read-only plan outside
	// the transaction, verified inside it by the pool's identity and revision
	// (architecture.md, Thin devices), and TestDeleteThinDeviceAtTheTdCeiling commits a
	// delete in a pool of MaxTdCntPerSp tds. A walk inside the STM would cost
	// one compare per td and put a delete from a full pool past the budget.
	//
	// The clone drain's batches, MaxDelBmPerTxn + 2 ops each, fit the default,
	// and so does its final transaction, which gives a clone meta group's
	// sides back (dnv-worker.md CLD11).
	//
	// The Go test etcd launchers pass it from here; the shell suites that
	// start an etcd cannot import common, so they read it at preflight from
	// workerctl's constants subcommand.
	EtcdMaxTxnOps = 1024
	// EtcdMaxRequestBytes is a DEPLOYMENT REQUIREMENT like EtcdMaxTxnOps:
	// every etcd serving dnv MUST run with --max-request-bytes at this value
	// or higher (etcd's default is 1.5 MiB; above its recommended 10 MiB it
	// logs a warning at start), and etcdutil.New sets the client's send limit
	// to it (the client default is 2 MiB).
	//
	// It is SIZED by the write of the flag that a group's array has run
	// (dnv-worker.md AR15) over every slice and every clone of a pool at the
	// widest shape: MarkGroupsArrayMade writes each slice and clone it
	// touches once, in one transaction, and MaxSliceCntPerSp widest slices
	// with MaxCloneCntPerSp widest clones are about 15.1 MiB. The provisioned
	// flip (RW18), which writes every slice alone, is about 14.9 MiB. model's
	// TestMarkGroupsArrayMadeAtTheRequestCeiling and
	// TestFlipProvisionedAtTheSliceCeiling commit them; the Go test launchers
	// pass it, and the shell suites read it from `workerctl constants`.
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
	// the node is clean, behind the force = false checks of
	// DeleteClone/FinishMigration, behind ForceStartGroup's check of the
	// group's array, behind CreateRepair's read of the bad leg's row and
	// behind GetThinDeviceBitmap's check of the parks, the Get*Bm bitmap
	// reads, the GetCntlrInfo and InspectGrp behind InspectGroup, and the
	// GetCnStore behind CheckControllerNodeRestore), in seconds; the status
	// read's calls take StatusAgentTimeout instead. Applied with
	// context.WithTimeout around each dial and its calls (AG2), so
	// InspectGroup's two calls share one budget; chosen equal to
	// DefaultEtcdOpTimeout so a hung agent and a hung etcd bound an RPC
	// alike. A Get*Info answers from
	// the agent's latest observation and reads nothing of the node
	// (dnagent.md SH28), so for it the budget bounds the dial and a hung
	// agent; the size probes and the bitmap reads still do their work inside
	// it.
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

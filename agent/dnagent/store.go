package dnagent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"syscall"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The disk node's store (DN29). Its cluster is the
// cluster's extent size, so that one cluster is one extent, and its metadata
// pages are few and fit in its first extent, which holds no side. The agent
// never creates a store over something that may be one: it adopts the store
// listed on the disk; else it loads one; it creates one only when the load
// says the disk holds no valid store (-EILSEQ, which a store whose create
// never completed also gives) and the request says the node never reported
// its store (SyncupDnRequest.formatted false), since a damaged super block
// gives the same answer. A store of another name, or of another cluster
// size, is the store row's error and is never formatted over.

// The DN store's metadata sizing: two pages for each side the store can
// hold, one extent page for each 512 clusters, and the pages of the masks.
const (
	mdPagesPerSide      = 2
	clustersPerExtPage  = 512
	mdMaskPages         = 64
	mdRatioPercentScale = 100
)

// storeMdPages (DN29) is how many metadata pages a DN store of total clusters
// needs: two per side, for at most common.MaxSideCntPerDn sides and never more
// sides than clusters, one extent page per 512 clusters, and 64 pages of
// masks.
func storeMdPages(total uint64) uint64 {
	sides := min(total, uint64(common.MaxSideCntPerDn))
	extPages := (total + clustersPerExtPage - 1) / clustersPerExtPage
	return mdPagesPerSide*sides + extPages + mdMaskPages
}

// storeMdRatio (DN29) is the num_md_pages_per_cluster_ratio a DN store of
// total clusters is created with: the smallest whole number of pages per
// hundred clusters that gives the store at least storeMdPages pages, as the
// blobstore counts them (ratio × total / 100, rounded down).
func storeMdRatio(total uint64) uint32 {
	if total == 0 {
		return 1
	}
	need := storeMdPages(total) * mdRatioPercentScale
	return uint32(max((need+total-1)/total, 1))
}

// storeLoadPages is the metadata page count a load's timeout is sized by:
// the pages a store of the disk's size is created with.
func storeLoadPages(total uint64) uint64 {
	return uint64(storeMdRatio(total)) * total / mdRatioPercentScale
}

// ensureStore (DN29) is the store step of a disk node's converge, or with
// mutate false its judge alone, over base, the bdev the disk step answered. It
// answers the store, nil when none stands, and its row.
func (s *DnAgentServer) ensureStore(
	ctx context.Context,
	t *agent.ResTracker,
	d dnIds,
	l *listing,
	base string,
	req *pb.SyncupDnRequest,
	mutate bool,
) (*tgt.Lvstore, *pb.ResInfo) {
	own := d.storeName()
	if l.storeErr != nil {
		return nil, t.Err(resKeyLvstore, own, "bdev_lvol_get_lvstores: "+
			l.storeErr.Error())
	}
	if st, row := s.judgeStore(t, d, l, base, req); st != nil || row != nil {
		return st, row
	}
	if !mutate {
		return nil, t.Missing(resKeyLvstore, own, "the store is not loaded")
	}
	b := l.bdevs[base]
	if b == nil {
		return nil, t.Err(resKeyLvstore, own, "no bdev "+base+" to load "+
			"the store from")
	}
	total := bdevBytes(b) / req.GetExtentSize()
	text, err := s.loadOrCreate(ctx, d, base, total, req)
	if err != nil {
		return nil, t.Err(resKeyLvstore, own, err.Error())
	}
	s.listStores(ctx, d, l)
	s.listBdevs(ctx, l)
	if l.storeErr != nil {
		return nil, t.Err(resKeyLvstore, own, "bdev_lvol_get_lvstores: "+
			l.storeErr.Error())
	}
	st, row := s.judgeStore(t, d, l, base, req)
	if st == nil && row == nil {
		return nil, t.Err(resKeyLvstore, own, text+", but not listed")
	}
	if st != nil {
		row = t.Ok(resKeyLvstore, own, text+"; "+storeText(st))
	}
	return st, row
}

// judgeStore (DN29) judges the stores listed against the disk node's: the
// store on base, adopted when it is the node's own of the extent's cluster
// size, an error row otherwise; the node's store listed on another bdev, an
// error row. It answers nil and no row when no store is on base and the node's
// store is listed nowhere.
func (s *DnAgentServer) judgeStore(
	t *agent.ResTracker,
	d dnIds,
	l *listing,
	base string,
	req *pb.SyncupDnRequest,
) (*tgt.Lvstore, *pb.ResInfo) {
	own := d.storeName()
	if st := l.storeOn(base); st != nil {
		switch {
		case st.Name != own:
			return nil, t.Err(resKeyLvstore, own, fmt.Sprintf("%s holds "+
				"the store %s (%s): never formatted over", base, st.Name,
				st.UUID))
		case st.ClusterSize != req.GetExtentSize():
			return nil, t.Err(resKeyLvstore, own, fmt.Sprintf("the store "+
				"has clusters of %d bytes, the extent is %d bytes",
				st.ClusterSize, req.GetExtentSize()))
		}
		return st, t.Ok(resKeyLvstore, own, storeText(st))
	}
	if st := l.store(own); st != nil {
		return nil, t.Err(resKeyLvstore, own, fmt.Sprintf("the store is on "+
			"%s, not on %s", st.BaseBdev, base))
	}
	return nil, nil
}

// storeText is an OK store row's details.
func storeText(st *tgt.Lvstore) string {
	return fmt.Sprintf("%d of %d extents free; %d of %d metadata pages "+
		"used", st.FreeClusters, st.TotalDataClusters, st.UsedMdPages,
		st.TotalMdPages)
}

// loadOrCreate (DN29) loads the store on base (bdev_lvol_load_lvstore, timed
// by the metadata pages a store of the disk's size has), and creates it only
// when the load answers -EILSEQ and the request says the node never reported
// its store. It answers what it did, or why there is no store.
func (s *DnAgentServer) loadOrCreate(
	ctx context.Context,
	d dnIds,
	base string,
	total uint64,
	req *pb.SyncupDnRequest,
) (string, error) {
	own := d.storeName()
	timeout := common.StoreLoadTimeout(storeLoadPages(total))
	res, err := s.tgt.BdevLvolLoadLvstore(ctx,
		tgt.BdevLvolLoadLvstoreParams{BdevName: base}, timeout)
	if err == nil {
		if res.Name != own {
			return "", fmt.Errorf("%s holds the store %s (%s): never "+
				"formatted over", base, res.Name, res.UUID)
		}
		return fmt.Sprintf("loaded: %d of %d lvols opened", res.LvolsOpened,
			res.LvolsFound), nil
	}
	if !tgt.IsErrno(err, syscall.EILSEQ) {
		return "", fmt.Errorf("bdev_lvol_load_lvstore %s: %w", base, err)
	}
	if req.GetFormatted() {
		return "", fmt.Errorf("bdev_lvol_load_lvstore %s finds no valid "+
			"store, and the node reported its store before: never "+
			"created over: %w", base, err)
	}
	if total < 2 {
		return "", fmt.Errorf("%s holds %d extents of %d bytes; a store "+
			"needs at least two", base, total, req.GetExtentSize())
	}
	ratio := storeMdRatio(total)
	if _, err := s.tgt.BdevLvolCreateLvstore(ctx,
		tgt.BdevLvolCreateLvstoreParams{BdevName: base, LvsName: own,
			ClusterSz:                 uint32(req.GetExtentSize()),
			ClearMethod:               tgt.ClearMethodNone,
			NumMdPagesPerClusterRatio: ratio}); err != nil {
		return "", fmt.Errorf("bdev_lvol_create_lvstore on %s: %w", base, err)
	}
	slog.InfoContext(ctx, msgStoreCreated,
		slog.String("store", own), slog.String("bdev", base),
		slog.Uint64("extents", total),
		slog.Uint64("md_ratio", uint64(ratio)))
	return fmt.Sprintf("created (the load found no store), %d metadata "+
		"pages per hundred extents", ratio), nil
}

// msgStoreCreated is the record of a disk node's store created on its disk.
const msgStoreCreated = "dn store created"

// storeInfo (DN29) is the typed reading of the disk node's store (StoreInfo);
// a disk node's store has no metadata region of its own, so md_size is zero.
func storeInfo(st *tgt.Lvstore) *pb.StoreInfo {
	return &pb.StoreInfo{
		ClusterSize:       st.ClusterSize,
		TotalDataClusters: st.TotalDataClusters,
		FreeClusters:      st.FreeClusters,
		UsedMdPages:       st.UsedMdPages,
		TotalMdPages:      st.TotalMdPages,
	}
}

// diskCounts are the store's counts in extents: one cluster is one extent.
func diskCounts(st *tgt.Lvstore) *pb.DnInfo_DiskCounts {
	return &pb.DnInfo_DiskCounts{
		TotalExtCnt: st.TotalDataClusters,
		FreeExtCnt:  st.FreeClusters,
	}
}

// listenerRow is the agent's own NVMe/TCP listener against the one the record
// gives the node (DN31; SyncupDnRequest.nvme_tr_conf), which the cntlrs
// connect to: an error row when they differ, or when the transport is not TCP.
// The subsystems listen at the agent's own address either way.
func (s *DnAgentServer) listenerRow(
	t *agent.ResTracker,
	req *pb.SyncupDnRequest,
) *pb.ResInfo {
	own := s.tr
	name := own.GetTrAddr() + ":" + own.GetTrSvcId()
	if !strings.EqualFold(own.GetTrType(), common.NvmeTrTypeTcp) {
		return t.Err(resKeyListener, name, fmt.Sprintf("transport %q: a "+
			"disk node listens on %s", own.GetTrType(), common.NvmeTrTypeTcp))
	}
	want := req.GetNvmeTrConf()
	if want != nil && (!strings.EqualFold(want.GetTrType(), own.GetTrType()) ||
		!strings.EqualFold(want.GetAdrFam(), own.GetAdrFam()) ||
		!strings.EqualFold(want.GetTrAddr(), own.GetTrAddr()) ||
		want.GetTrSvcId() != own.GetTrSvcId()) {
		return t.Err(resKeyListener, name, fmt.Sprintf("the record gives "+
			"the node %s %s %s:%s; this agent listens at %s %s %s:%s",
			want.GetTrType(), want.GetAdrFam(), want.GetTrAddr(),
			want.GetTrSvcId(), own.GetTrType(), own.GetAdrFam(),
			own.GetTrAddr(), own.GetTrSvcId()))
	}
	return t.Ok(resKeyListener, name, fmt.Sprintf("%s %s", own.GetTrType(),
		own.GetAdrFam()))
}

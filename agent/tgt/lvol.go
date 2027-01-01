package tgt

import (
	"context"
	"time"
)

// BdevLvolSetOptionsParams are the fork's bdev_lvol_set_options' params.
type BdevLvolSetOptionsParams struct {
	// ZeroOnAllocate zeroes each cluster a thin lvol allocates: on for a
	// CN's process, off for a DN's.
	ZeroOnAllocate *bool `json:"zero_on_allocate,omitempty"`
}

// BdevLvolSetOptions sets the lvol module's process-wide options.
func (c *Client) BdevLvolSetOptions(ctx context.Context, p BdevLvolSetOptionsParams) error {
	return c.Call(ctx, MethodBdevLvolSetOptions, p, nil)
}

// The values of bdev_lvol_create_lvstore's and bdev_lvol_create's
// clear_method.
const (
	ClearMethodNone        = "none"
	ClearMethodUnmap       = "unmap"
	ClearMethodWriteZeroes = "write_zeroes"
)

// BdevLvolCreateLvstoreParams are the fork's bdev_lvol_create_lvstore's
// params: a CN's store sets MdSize and MaxGrowableSize, a DN's
// NumMdPagesPerClusterRatio.
type BdevLvolCreateLvstoreParams struct {
	BdevName                  string `json:"bdev_name"`
	LvsName                   string `json:"lvs_name"`
	ClusterSz                 uint32 `json:"cluster_sz,omitempty"`
	ClearMethod               string `json:"clear_method,omitempty"`
	NumMdPagesPerClusterRatio uint32 `json:"num_md_pages_per_cluster_ratio,omitempty"`
	MdPageSize                uint32 `json:"md_page_size,omitempty"`
	MaxGrowableSize           uint64 `json:"max_growable_size,omitempty"`
	MdSize                    uint64 `json:"md_size,omitempty"`
}

// BdevLvolCreateLvstore makes a store on a bdev, writing its metadata over
// what the bdev holds; it answers the store's UUID.
func (c *Client) BdevLvolCreateLvstore(ctx context.Context,
	p BdevLvolCreateLvstoreParams) (string, error) {
	var out string
	err := c.Call(ctx, MethodBdevLvolCreateLvstore, p, &out)
	return out, err
}

// BdevLvolLoadLvstoreParams are the fork's bdev_lvol_load_lvstore's params.
type BdevLvolLoadLvstoreParams struct {
	BdevName     string `json:"bdev_name"`
	ForceRecover bool   `json:"force_recover,omitempty"`
}

// LvstoreLoad is bdev_lvol_load_lvstore's answer: the store loaded and how
// many of its lvols it found and opened.
type LvstoreLoad struct {
	UUID        string `json:"uuid"`
	Name        string `json:"name"`
	BaseBdev    string `json:"base_bdev"`
	LvolsFound  int32  `json:"lvols_found"`
	LvolsOpened int32  `json:"lvols_opened"`
}

// BdevLvolLoadLvstore loads the store on a bdev, under timeout:
// LoadTimeout of the store's metadata pages (0: LoadTimeout(0)). -EILSEQ
// says the bdev holds no valid store, or a store whose create never
// completed.
func (c *Client) BdevLvolLoadLvstore(ctx context.Context, p BdevLvolLoadLvstoreParams,
	timeout time.Duration) (*LvstoreLoad, error) {
	if timeout <= 0 {
		timeout = LoadTimeout(0)
	}
	var out LvstoreLoad
	if err := c.CallTimeout(ctx, MethodBdevLvolLoadLvstore, p, &out, timeout); err != nil {
		return nil, err
	}
	return &out, nil
}

// LvstoreRef names a store by its UUID or by its name, exactly one of them.
type LvstoreRef struct {
	UUID    string `json:"uuid,omitempty"`
	LvsName string `json:"lvs_name,omitempty"`
}

// BdevLvolUnloadLvstoreParams are the fork's bdev_lvol_unload_lvstore's params.
type BdevLvolUnloadLvstoreParams struct {
	UUID    string `json:"uuid,omitempty"`
	LvsName string `json:"lvs_name,omitempty"`
	// Abandon unloads without writing the store's clean state.
	Abandon bool `json:"abandon,omitempty"`
}

// BdevLvolUnloadLvstore unloads a store and releases its bdev: ENODEV says
// there is no such store, EIO that it unloaded without its clean state,
// EBUSY and ENOMEM that it is still loaded.
func (c *Client) BdevLvolUnloadLvstore(ctx context.Context, p BdevLvolUnloadLvstoreParams) error {
	return c.Call(ctx, MethodBdevLvolUnloadLvstore, p, nil)
}

// BdevLvolDeleteLvstore destroys a store and every lvol in it.
func (c *Client) BdevLvolDeleteLvstore(ctx context.Context, ref LvstoreRef) error {
	return c.Call(ctx, MethodBdevLvolDeleteLvstore, ref, nil)
}

// Lvstore is one entry of bdev_lvol_get_lvstores, with the fork's metadata
// page counts; sizes are in bytes.
type Lvstore struct {
	UUID              string `json:"uuid"`
	Name              string `json:"name"`
	BaseBdev          string `json:"base_bdev"`
	TotalDataClusters uint64 `json:"total_data_clusters"`
	FreeClusters      uint64 `json:"free_clusters"`
	BlockSize         uint64 `json:"block_size"`
	ClusterSize       uint64 `json:"cluster_size"`
	MaxGrowableSize   uint64 `json:"max_growable_size"`
	TotalMdPages      uint64 `json:"total_md_pages"`
	UsedMdPages       uint64 `json:"used_md_pages"`
	MdSize            uint64 `json:"md_size"`
}

// BdevLvolGetLvstores lists every store, or the one ref names (ENODEV when
// there is none). A zero ref lists every store.
func (c *Client) BdevLvolGetLvstores(ctx context.Context, ref LvstoreRef) ([]Lvstore, error) {
	var out []Lvstore
	var p any
	if ref != (LvstoreRef{}) {
		p = ref
	}
	if err := c.Call(ctx, MethodBdevLvolGetLvstores, p, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetLvstore is the store named lvsName, or nil when there is none.
func (c *Client) GetLvstore(ctx context.Context, lvsName string) (*Lvstore, error) {
	return getOne(c.BdevLvolGetLvstores(ctx, LvstoreRef{LvsName: lvsName}))
}

// BdevLvolGrowLvstore grows a store to the size of its bdev.
func (c *Client) BdevLvolGrowLvstore(ctx context.Context, ref LvstoreRef) error {
	return c.Call(ctx, MethodBdevLvolGrowLvstore, ref, nil)
}

// BdevLvolGetLvolsParams are bdev_lvol_get_lvols' params; the zero value
// lists the lvols of every store.
type BdevLvolGetLvolsParams struct {
	LvsUUID string `json:"lvs_uuid,omitempty"`
	LvsName string `json:"lvs_name,omitempty"`
}

// Lvol is one entry of bdev_lvol_get_lvols. Alias is "<store>/<lvol>"; UUID
// is also the lvol bdev's name.
type Lvol struct {
	Alias                string `json:"alias"`
	UUID                 string `json:"uuid"`
	Name                 string `json:"name"`
	IsThinProvisioned    bool   `json:"is_thin_provisioned"`
	IsSnapshot           bool   `json:"is_snapshot"`
	IsClone              bool   `json:"is_clone"`
	IsEsnapClone         bool   `json:"is_esnap_clone"`
	IsDegraded           bool   `json:"is_degraded"`
	NumAllocatedClusters uint64 `json:"num_allocated_clusters"`
	Lvs                  struct {
		Name string `json:"name"`
		UUID string `json:"uuid"`
	} `json:"lvs"`
}

// BdevLvolGetLvols lists the lvols of one store (ENODEV when there is no such
// store), or of every store.
func (c *Client) BdevLvolGetLvols(ctx context.Context, p BdevLvolGetLvolsParams) ([]Lvol, error) {
	var out []Lvol
	var params any
	if p != (BdevLvolGetLvolsParams{}) {
		params = p
	}
	if err := c.Call(ctx, MethodBdevLvolGetLvols, params, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// BdevLvolCreateParams are bdev_lvol_create's params.
type BdevLvolCreateParams struct {
	LvolName      string `json:"lvol_name"`
	SizeInMib     uint64 `json:"size_in_mib"`
	ThinProvision bool   `json:"thin_provision,omitempty"`
	UUID          string `json:"uuid,omitempty"`
	LvsName       string `json:"lvs_name,omitempty"`
	ClearMethod   string `json:"clear_method,omitempty"`
}

// BdevLvolCreate makes an lvol; it answers its UUID, the lvol bdev's name.
func (c *Client) BdevLvolCreate(ctx context.Context, p BdevLvolCreateParams) (string, error) {
	var out string
	err := c.Call(ctx, MethodBdevLvolCreate, p, &out)
	return out, err
}

// BdevLvolDelete deletes an lvol by bdev name, alias or UUID. The fork
// answers its refusals with CodeInternalError and strerror text: EPERM says
// the lvol has clones, EBUSY that it is busy (Error.Errno).
func (c *Client) BdevLvolDelete(ctx context.Context, name string) error {
	return c.Call(ctx, MethodBdevLvolDelete, nameParams{name}, nil)
}

// BdevLvolSnapshot snapshots an lvol; it answers the snapshot's UUID. Its
// refusals come with CodeInvalidParams and strerror text (Error.Errno).
func (c *Client) BdevLvolSnapshot(ctx context.Context, lvolName, snapshotName string) (string, error) {
	p := struct {
		LvolName     string `json:"lvol_name"`
		SnapshotName string `json:"snapshot_name"`
	}{lvolName, snapshotName}
	var out string
	err := c.Call(ctx, MethodBdevLvolSnapshot, p, &out)
	return out, err
}

// BdevLvolClone clones a snapshot; it answers the clone's UUID.
func (c *Client) BdevLvolClone(ctx context.Context, snapshotName, cloneName string) (string, error) {
	p := struct {
		SnapshotName string `json:"snapshot_name"`
		CloneName    string `json:"clone_name"`
	}{snapshotName, cloneName}
	var out string
	err := c.Call(ctx, MethodBdevLvolClone, p, &out)
	return out, err
}

// BdevLvolCloneBdevParams are bdev_lvol_clone_bdev's params: Bdev is the
// external snapshot, a read-only bdev, by name or UUID.
type BdevLvolCloneBdevParams struct {
	Bdev      string `json:"bdev"`
	LvsName   string `json:"lvs_name"`
	CloneName string `json:"clone_name"`
}

// BdevLvolCloneBdev makes an lvol that clones an external bdev; it answers
// the clone's UUID.
func (c *Client) BdevLvolCloneBdev(ctx context.Context, p BdevLvolCloneBdevParams) (string, error) {
	var out string
	err := c.Call(ctx, MethodBdevLvolCloneBdev, p, &out)
	return out, err
}

// ClusterRange is a run of clusters, [first, first + count), as the fork's
// cluster listings write it: a two-number array.
type ClusterRange [2]uint64

// First is the range's first cluster.
func (r ClusterRange) First() uint64 { return r[0] }

// Count is the number of clusters in the range.
func (r ClusterRange) Count() uint64 { return r[1] }

// BdevLvolGetLvstoreUsedClustersParams are
// bdev_lvol_get_lvstore_used_clusters' params: the store, and one page of
// its ranges from StartCluster, at most MaxRanges of them (0: the fork's
// default).
type BdevLvolGetLvstoreUsedClustersParams struct {
	UUID         string `json:"uuid,omitempty"`
	LvsName      string `json:"lvs_name,omitempty"`
	StartCluster uint64 `json:"start_cluster,omitempty"`
	MaxRanges    uint32 `json:"max_ranges,omitempty"`
}

// UsedClusters is one page of a store's used clusters; More says that
// another page starts at NextCluster.
type UsedClusters struct {
	UUID         string         `json:"uuid"`
	Name         string         `json:"name"`
	ClusterSize  uint64         `json:"cluster_size"`
	NumClusters  uint64         `json:"num_clusters"`
	UsedClusters uint64         `json:"used_clusters"`
	Ranges       []ClusterRange `json:"ranges"`
	NextCluster  uint64         `json:"next_cluster"`
	More         bool           `json:"more"`
}

// BdevLvolGetLvstoreUsedClusters reads one page of a store's used clusters.
func (c *Client) BdevLvolGetLvstoreUsedClusters(ctx context.Context,
	p BdevLvolGetLvstoreUsedClustersParams) (*UsedClusters, error) {
	var out UsedClusters
	if err := c.Call(ctx, MethodBdevLvolGetLvstoreUsedClusters, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// BdevLvolGetAllocatedClustersParams are bdev_lvol_get_allocated_clusters'
// params: the lvol, and one page of its ranges as for the store's.
type BdevLvolGetAllocatedClustersParams struct {
	Name         string `json:"name"`
	StartCluster uint64 `json:"start_cluster,omitempty"`
	MaxRanges    uint32 `json:"max_ranges,omitempty"`
}

// AllocatedClusters is one page of an lvol's allocated clusters;
// ExternalSnapshot is the UUID of an esnap clone's external parent, nil for
// none.
type AllocatedClusters struct {
	UUID              string         `json:"uuid"`
	Alias             string         `json:"alias"`
	ClusterSize       uint64         `json:"cluster_size"`
	NumClusters       uint64         `json:"num_clusters"`
	AllocatedClusters uint64         `json:"allocated_clusters"`
	ExternalSnapshot  *string        `json:"external_snapshot"`
	IsDegraded        bool           `json:"is_degraded"`
	Ranges            []ClusterRange `json:"ranges"`
	NextCluster       uint64         `json:"next_cluster"`
	More              bool           `json:"more"`
}

// BdevLvolGetAllocatedClusters reads one page of an lvol's allocated
// clusters.
func (c *Client) BdevLvolGetAllocatedClusters(ctx context.Context,
	p BdevLvolGetAllocatedClustersParams) (*AllocatedClusters, error) {
	var out AllocatedClusters
	if err := c.Call(ctx, MethodBdevLvolGetAllocatedClusters, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// BdevLvolHydrateParams are the fork's bdev_lvol_hydrate's params.
type BdevLvolHydrateParams struct {
	Name         string `json:"name"`
	StartCluster uint64 `json:"start_cluster"`
	NumClusters  uint64 `json:"num_clusters"`
}

// Hydrate is bdev_lvol_hydrate's answer: the clusters of the range the lvol
// still does not map once the copy is over.
type Hydrate struct {
	ClusterSize         uint64 `json:"cluster_size"`
	StartCluster        uint64 `json:"start_cluster"`
	NumClusters         uint64 `json:"num_clusters"`
	UnallocatedClusters uint64 `json:"unallocated_clusters"`
}

// BdevLvolHydrate copies the parent's data into the clusters of a range the
// lvol does not map, under timeout (0: the client's): a call that does not
// answer within it may still run in dnv_tgt (cnagent.md CN53).
func (c *Client) BdevLvolHydrate(ctx context.Context, p BdevLvolHydrateParams,
	timeout time.Duration) (*Hydrate, error) {
	var out Hydrate
	if err := c.CallTimeout(ctx, MethodBdevLvolHydrate, p, &out, timeout); err != nil {
		return nil, err
	}
	return &out, nil
}

// BdevLvolSetParentBdevParams are bdev_lvol_set_parent_bdev's params: Lvol
// is the lvol's bdev by name or alias, Parent the external snapshot, a
// read-only bdev, by name or UUID.
type BdevLvolSetParentBdevParams struct {
	Lvol   string `json:"lvol_name"`
	Parent string `json:"parent_name"`
}

// BdevLvolSetParentBdev makes a thin lvol with no parent an esnap clone of an
// external bdev: every cluster it does not hold reads from that bdev.
func (c *Client) BdevLvolSetParentBdev(ctx context.Context,
	p BdevLvolSetParentBdevParams) error {
	return c.Call(ctx, MethodBdevLvolSetParentBdev, p, nil)
}

// BdevLvolDetachParentBdevParams are bdev_lvol_detach_parent_bdev's params:
// Parent, when given, is the external snapshot's id the caller saw, and the
// detach is refused if the clone's parent is another.
type BdevLvolDetachParentBdevParams struct {
	Name   string `json:"name"`
	Parent string `json:"parent,omitempty"`
}

// BdevLvolDetachParentBdev makes an esnap clone a thin lvol with no parent.
func (c *Client) BdevLvolDetachParentBdev(ctx context.Context,
	p BdevLvolDetachParentBdevParams) error {
	return c.Call(ctx, MethodBdevLvolDetachParentBdev, p, nil)
}

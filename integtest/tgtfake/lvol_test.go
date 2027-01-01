package tgtfake

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

const lvMiB = 1 << 20

// lvFake is a DN-role fake (auto examine off) with an aio bdev "dk" over a
// file "/dk" of size bytes in 4096-byte blocks.
func lvFake(t *testing.T, size uint64) (*Fake, *tgt.Client) {
	t.Helper()
	f, c := startFake(t, Options{Role: RoleDN})
	lvAio(t, f, c, "dk", size, 4096)
	return f, c
}

// lvAio registers a file "/<name>" of size bytes and makes aio bdev name
// over it.
func lvAio(t *testing.T, f *Fake, c *tgt.Client, name string, size uint64, bs uint32) {
	t.Helper()
	f.Media().AddFile("/"+name, size, bs)
	if _, err := c.BdevAioCreate(context.Background(),
		tgt.BdevAioCreateParams{Name: name, Filename: "/" + name}); err != nil {
		t.Fatal(err)
	}
}

// lvCase is one call of a table: its answer is code and msg (msg "" with
// an errno code: the errno's text), or a result when code is 0.
type lvCase struct {
	name   string
	method string
	params any
	code   int
	msg    string
}

// lvRun runs the cases in order and answers the results of those that
// succeed, by case name.
func lvRun(t *testing.T, c *tgt.Client, cases []lvCase) map[string]json.RawMessage {
	t.Helper()
	out := map[string]json.RawMessage{}
	for _, tc := range cases {
		raw, err := c.CallRaw(context.Background(), tc.method, tc.params)
		if tc.code == 0 {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			out[tc.name] = raw
			continue
		}
		msg := tc.msg
		if msg == "" && tc.code < 0 && tc.code > -4096 {
			msg = strerror(syscall.Errno(-tc.code))
		}
		e := asTgtError(t, err)
		if e.Code != tc.code || e.Message != msg {
			t.Errorf("%s: got %d %q, want %d %q", tc.name, e.Code, e.Message, tc.code, msg)
		}
	}
	return out
}

// lvErrnoCode is the code of a refusal answered as the negative errno.
func lvErrnoCode(e syscall.Errno) int { return -int(e) }

// lvMkStore makes store lvs on bdev with 1 MiB clusters and params' other
// settings.
func lvMkStore(t *testing.T, c *tgt.Client, bdev, lvs string, p tgt.BdevLvolCreateLvstoreParams) string {
	t.Helper()
	p.BdevName, p.LvsName = bdev, lvs
	if p.ClusterSz == 0 {
		p.ClusterSz = lvMiB
	}
	u, err := c.BdevLvolCreateLvstore(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// lvStore is store lvs's listing.
func lvStore(t *testing.T, c *tgt.Client, lvs string) tgt.Lvstore {
	t.Helper()
	s, err := c.GetLvstore(context.Background(), lvs)
	if err != nil || s == nil {
		t.Fatalf("store %s: %+v %v", lvs, s, err)
	}
	return *s
}

// lvLvols are store lvs's lvols by name.
func lvLvols(t *testing.T, c *tgt.Client, lvs string) map[string]tgt.Lvol {
	t.Helper()
	l, err := c.BdevLvolGetLvols(context.Background(), tgt.BdevLvolGetLvolsParams{LvsName: lvs})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]tgt.Lvol{}
	for _, lv := range l {
		out[lv.Name] = lv
	}
	return out
}

// lvMk makes lvol name of mib MiB in lvs, thin or thick.
func lvMk(t *testing.T, c *tgt.Client, lvs, name string, mib uint64, thin bool) string {
	t.Helper()
	u, err := c.BdevLvolCreate(context.Background(), tgt.BdevLvolCreateParams{LvolName: name,
		SizeInMib: mib, ThinProvision: thin, LvsName: lvs})
	if err != nil {
		t.Fatalf("create %s/%s: %v", lvs, name, err)
	}
	return u
}

// lvUsed is the store's used clusters as one page of ranges.
func lvUsed(t *testing.T, c *tgt.Client, lvs string) [][2]uint64 {
	t.Helper()
	u, err := c.BdevLvolGetLvstoreUsedClusters(context.Background(),
		tgt.BdevLvolGetLvstoreUsedClustersParams{LvsName: lvs})
	if err != nil {
		t.Fatal(err)
	}
	out := [][2]uint64{}
	for _, r := range u.Ranges {
		out = append(out, [2]uint64(r))
	}
	return out
}

// lvAllocated is the lvol's allocated clusters as one page.
func lvAllocated(t *testing.T, c *tgt.Client, name string) *tgt.AllocatedClusters {
	t.Helper()
	a, err := c.BdevLvolGetAllocatedClusters(context.Background(),
		tgt.BdevLvolGetAllocatedClustersParams{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// lvDriver is bdev name's driver_specific lvol entry.
func lvDriver(t *testing.T, c *tgt.Client, name string) map[string]any {
	t.Helper()
	b := getBdev(t, c, name)
	if b == nil {
		t.Fatalf("no bdev %s", name)
	}
	var ds map[string]map[string]any
	if err := json.Unmarshal(b.DriverSpecific, &ds); err != nil {
		t.Fatal(err)
	}
	return ds["lvol"]
}

func TestLvolCreateLvstoreGeometry(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	lvAio(t, f, c, "dk2", 64*lvMiB, 4096)
	lvAio(t, f, c, "dk3", 64*lvMiB, 4096)
	// The default ratio, 100: one md page per cluster, the masks and the
	// super block in front, all in the first cluster.
	lvMkStore(t, c, "dk", "dflt", tgt.BdevLvolCreateLvstoreParams{})
	// A CN's store: md_size and a growth reserve that needs three pages of
	// used-cluster mask.
	lvMkStore(t, c, "dk2", "cn", tgt.BdevLvolCreateLvstoreParams{MdSize: 8 * lvMiB,
		MaxGrowableSize: 64 << 30})
	// A DN's store: few md pages.
	lvMkStore(t, c, "dk3", "dn", tgt.BdevLvolCreateLvstoreParams{NumMdPagesPerClusterRatio: 10,
		ClearMethod: tgt.ClearMethodNone})
	for _, tc := range []struct {
		lvs                                    string
		data, mdPages, mdSize, maxGrowClusters uint64
	}{
		{"dflt", 63, 64, lvMiB, (4096 - 5) * 8},
		{"cn", 56, 2042, 8 * lvMiB, (3*4096 - 5) * 8},
		{"dn", 63, 6, lvMiB, (4096 - 5) * 8},
	} {
		s := lvStore(t, c, tc.lvs)
		if s.TotalDataClusters != tc.data || s.FreeClusters != tc.data || s.TotalMdPages != tc.mdPages ||
			s.UsedMdPages != 1 || s.MdSize != tc.mdSize || s.ClusterSize != lvMiB || s.BlockSize != 4096 ||
			s.MaxGrowableSize != tc.maxGrowClusters*lvMiB || len(s.UUID) != 36 {
			t.Errorf("%s: %+v", tc.lvs, s)
		}
	}
	// The default cluster is 4 MiB.
	lvAio(t, f, c, "dk4", 64*lvMiB, 4096)
	if _, err := c.BdevLvolCreateLvstore(context.Background(),
		tgt.BdevLvolCreateLvstoreParams{BdevName: "dk4", LvsName: "big"}); err != nil {
		t.Fatal(err)
	}
	if s := lvStore(t, c, "big"); s.ClusterSize != 4*lvMiB || s.TotalDataClusters != 15 ||
		s.TotalMdPages != 16 {
		t.Errorf("default cluster: %+v", s)
	}
	// The store claims its base read-many-write-one.
	if b := getBdev(t, c, "dk"); !b.Claimed || b.ClaimType != claimReadManyWriteOne {
		t.Errorf("base %+v", b)
	}
	// The growth limit of one page of used-cluster mask, in bytes.
	if s := lvStore(t, c, "dflt"); s.MaxGrowableSize != 34317795328 {
		t.Errorf("max growable %d", s.MaxGrowableSize)
	}
}

func TestLvolCreateLvstoreRefusals(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	lvAio(t, f, c, "d512", 64*lvMiB, 512)
	lvAio(t, f, c, "small", 64*lvMiB, 4096)
	lvAio(t, f, c, "taken", 64*lvMiB, 4096)
	lvMkStore(t, c, "taken", "exists", tgt.BdevLvolCreateLvstoreParams{})
	f.Media().AddFile("/under", 64*lvMiB, 512)
	if _, err := c.BdevAioCreate(context.Background(), tgt.BdevAioCreateParams{Name: "under",
		Filename: "/under"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvBlk4kCreate(context.Background(), tgt.DnvBlk4kCreateParams{Name: "ad",
		Base: "under"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(context.Background(), tgt.MethodBdevErrorCreate,
		map[string]any{"base_name": "small"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(context.Background(), tgt.MethodBdevErrorInjectError, map[string]any{
		"name": "EE_small", "io_type": "write", "error_type": "failure", "num": 1}, nil); err != nil {
		t.Fatal(err)
	}
	m := tgt.MethodBdevLvolCreateLvstore
	p := func(kv ...any) map[string]any {
		out := map[string]any{"bdev_name": "dk", "lvs_name": "s", "cluster_sz": lvMiB}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i].(string)] = kv[i+1]
		}
		return out
	}
	decode := "spdk_json_decode_object failed"
	lvRun(t, c, []lvCase{
		{"no lvs_name", m, map[string]any{"bdev_name": "dk"}, codeInternalError, decode},
		{"bad clear method", m, p("clear_method", "zero"), codeInternalError, decode},
		{"unknown member", m, p("lvs", "x"), codeInternalError, decode},
		{"empty name", m, p("lvs_name", ""), lvErrnoCode(syscall.EINVAL), ""},
		{"long name", m, p("lvs_name", strings.Repeat("n", 64)), lvErrnoCode(syscall.EINVAL), ""},
		{"md page size", m, p("md_page_size", 1000), lvErrnoCode(syscall.EINVAL), ""},
		{"md page size not a power of two", m, p("md_page_size", 12288), lvErrnoCode(syscall.EINVAL), ""},
		{"md_size with ratio", m, p("md_size", 2*lvMiB, "num_md_pages_per_cluster_ratio", 10),
			lvErrnoCode(syscall.EINVAL), ""},
		{"no bdev", m, p("bdev_name", "nosuch"), lvErrnoCode(syscall.ENODEV), ""},
		{"claimed base", m, p("bdev_name", "under"), lvErrnoCode(syscall.EPERM), ""},
		{"loaded store's base", m, p("bdev_name", "taken"), lvErrnoCode(syscall.EPERM), ""},
		{"cluster below the block", m, p("cluster_sz", 2048), lvErrnoCode(syscall.EINVAL), ""},
		{"md_size not whole clusters", m, p("md_size", lvMiB+lvMiB/2), lvErrnoCode(syscall.EINVAL), ""},
		{"md_size past the device", m, p("md_size", 65*lvMiB), lvErrnoCode(syscall.EINVAL), ""},
		{"name taken", m, p("lvs_name", "exists"), lvErrnoCode(syscall.EEXIST), ""},
		// The blobstore's init refuses as invalid params.
		{"cluster not of whole pages", m, p("bdev_name", "d512", "cluster_sz", 6144),
			codeInvalidParams, strerror(syscall.EINVAL)},
		{"no md page", m, p("cluster_sz", 128*lvMiB), codeInvalidParams, strerror(syscall.EINVAL)},
		{"cluster below the md page", m, p("md_page_size", 8192, "cluster_sz", 4096),
			codeInvalidParams, strerror(syscall.EINVAL)},
		{"md_size too small for its area", m, p("cluster_sz", 4096, "md_size", 4096),
			codeInvalidParams, strerror(syscall.EINVAL)},
		{"md larger than the device", m, p("cluster_sz", 64*1024,
			"num_md_pages_per_cluster_ratio", 10000), codeInvalidParams, strerror(syscall.ENOMEM)},
		{"base fails the write", m, p("bdev_name", "EE_small"), codeInvalidParams, strerror(syscall.EIO)},
	})
	// Nothing was made, and nothing kept the bases.
	if all, err := c.BdevLvolGetLvstores(context.Background(), tgt.LvstoreRef{}); err != nil ||
		len(all) != 1 || all[0].Name != "exists" {
		t.Fatalf("%+v %v", all, err)
	}
	for _, n := range []string{"dk", "d512", "EE_small"} {
		if b := getBdev(t, c, n); b.Claimed {
			t.Errorf("%s claimed after a refused create", n)
		}
	}
	// A create goes over what the base holds.
	f.w.mu.Lock()
	m0, _ := f.mediumOf("dk", ioWrite)
	m0.Put(lvsMediumKey, "junk")
	f.w.mu.Unlock()
	lvMkStore(t, c, "dk", "over", tgt.BdevLvolCreateLvstoreParams{})
	if st, ok := f.StoreOn(m0); !ok || st.Name != "over" {
		t.Fatalf("%+v %v", st, ok)
	}
}

func TestLvolGetLvstores(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	lvAio(t, f, c, "dk2", 32*lvMiB, 4096)
	u1 := lvMkStore(t, c, "dk", "a", tgt.BdevLvolCreateLvstoreParams{})
	lvMkStore(t, c, "dk2", "b", tgt.BdevLvolCreateLvstoreParams{})
	m := tgt.MethodBdevLvolGetLvstores
	res := lvRun(t, c, []lvCase{
		{"all", m, nil, 0, ""},
		{"by name", m, map[string]any{"lvs_name": "b"}, 0, ""},
		{"by uuid in upper case", m, map[string]any{"uuid": strings.ToUpper(u1)}, 0, ""},
		{"neither", m, map[string]any{}, lvErrnoCode(syscall.EINVAL), ""},
		{"both", m, map[string]any{"uuid": u1, "lvs_name": "a"}, lvErrnoCode(syscall.EINVAL), ""},
		{"unknown name", m, map[string]any{"lvs_name": "c"}, lvErrnoCode(syscall.ENODEV), ""},
		{"not a uuid", m, map[string]any{"uuid": "x"}, lvErrnoCode(syscall.ENODEV), ""},
		{"bad member", m, map[string]any{"name": "a"}, codeInternalError, "spdk_json_decode_object failed"},
	})
	var all, one, byUUID []tgt.Lvstore
	json.Unmarshal(res["all"], &all)
	json.Unmarshal(res["by name"], &one)
	json.Unmarshal(res["by uuid in upper case"], &byUUID)
	if len(all) != 2 || all[0].Name != "a" || all[1].Name != "b" || all[1].BaseBdev != "dk2" ||
		len(one) != 1 || one[0].Name != "b" || len(byUUID) != 1 || byUUID[0].UUID != u1 {
		t.Fatalf("%+v %+v %+v", all, one, byUUID)
	}
	// The listing carries every field the fork writes.
	var raw []map[string]any
	json.Unmarshal(res["all"], &raw)
	for _, k := range []string{"uuid", "name", "base_bdev", "total_data_clusters", "free_clusters",
		"block_size", "cluster_size", "max_growable_size", "total_md_pages", "used_md_pages", "md_size"} {
		if _, ok := raw[0][k]; !ok {
			t.Errorf("no %s in %v", k, raw[0])
		}
	}
}

func TestLvolLoadLvstore(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvAio(t, f, c, "empty", 64*lvMiB, 4096)
	lvAio(t, f, c, "twin", 64*lvMiB, 4096)
	lvAio(t, f, c, "rd", 64*lvMiB, 4096)
	u := lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	thick := lvMk(t, c, "s", "thick", 2, false)
	thin := lvMk(t, c, "s", "thin", 4, true)
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	// A store of the same name on another disk.
	lvMkStore(t, c, "twin", "s", tgt.BdevLvolCreateLvstoreParams{})
	// A store whose base fails the read.
	lvMkStore(t, c, "rd", "r", tgt.BdevLvolCreateLvstoreParams{})
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "r"}); err != nil {
		t.Fatal(err)
	}
	for _, call := range []struct {
		m string
		p map[string]any
	}{
		{tgt.MethodBdevErrorCreate, map[string]any{"base_name": "rd"}},
		{tgt.MethodBdevErrorInjectError, map[string]any{"name": "EE_rd", "io_type": "read",
			"error_type": "failure", "num": 1}},
	} {
		if err := c.Call(ctx, call.m, call.p, nil); err != nil {
			t.Fatal(err)
		}
	}
	m := tgt.MethodBdevLvolLoadLvstore
	lvRun(t, c, []lvCase{
		{"no params", m, nil, lvErrnoCode(syscall.EINVAL), ""},
		{"unknown member", m, map[string]any{"bdev_name": "dk", "x": 1}, lvErrnoCode(syscall.EINVAL), ""},
		{"no bdev", m, map[string]any{"bdev_name": "nosuch"}, lvErrnoCode(syscall.ENODEV), ""},
		{"no store", m, map[string]any{"bdev_name": "empty"}, lvErrnoCode(syscall.EILSEQ), ""},
		{"name taken", m, map[string]any{"bdev_name": "dk"}, lvErrnoCode(syscall.EEXIST), ""},
		{"loaded already", m, map[string]any{"bdev_name": "twin"}, lvErrnoCode(syscall.EEXIST), ""},
		{"base fails the read", m, map[string]any{"bdev_name": "EE_rd"}, lvErrnoCode(syscall.EIO), ""},
	})
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	res, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "dk",
		ForceRecover: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if *res != (tgt.LvstoreLoad{UUID: u, Name: "s", BaseBdev: "dk", LvolsFound: 2, LvolsOpened: 2}) {
		t.Fatalf("%+v", res)
	}
	lv := lvLvols(t, c, "s")
	if lv["thick"].UUID != thick || lv["thin"].UUID != thin || lv["thick"].NumAllocatedClusters != 2 ||
		!lv["thin"].IsThinProvisioned {
		t.Fatalf("%+v", lv)
	}
	if b := getBdev(t, c, "s/thin"); b == nil || b.Name != thin || b.NumBlocks != 4*lvMiB/4096 {
		t.Fatalf("%+v", b)
	}
	if s := lvStore(t, c, "s"); s.FreeClusters != 61 {
		t.Fatalf("%+v", s)
	}
	// Its base is claimed: loading it again finds the store listed, and a
	// load of a claimed base is refused.
	lvRun(t, c, []lvCase{
		{"listed", m, map[string]any{"bdev_name": "dk"}, lvErrnoCode(syscall.EEXIST), ""},
	})
	f.Media().AddFile("/u512", 64*lvMiB, 512)
	if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "u512", Filename: "/u512"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvBlk4kCreate(ctx, tgt.DnvBlk4kCreateParams{Name: "a4k", Base: "u512"}); err != nil {
		t.Fatal(err)
	}
	lvMkStore(t, c, "a4k", "on-adapter", tgt.BdevLvolCreateLvstoreParams{})
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "on-adapter"}); err != nil {
		t.Fatal(err)
	}
	lvRun(t, c, []lvCase{
		// The store is on the disk under the adapter, which the adapter
		// claims.
		{"claimed base", m, map[string]any{"bdev_name": "u512"}, lvErrnoCode(syscall.EPERM), ""},
	})
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "a4k"}, 0); err != nil {
		t.Fatal(err)
	}
	// A base smaller than the store holds no valid store.
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	f.w.mu.Lock()
	f.lookupBdev("dk").numBlocks--
	f.w.mu.Unlock()
	lvRun(t, c, []lvCase{
		{"shrunk base", m, map[string]any{"bdev_name": "dk"}, lvErrnoCode(syscall.EILSEQ), ""},
	})
}

func TestLvolLoadNeedsAutoExamineOff(t *testing.T) {
	f, c := startFake(t, Options{})
	lvAio(t, f, c, "dk", 64*lvMiB, 4096)
	lvRun(t, c, []lvCase{{"auto examine", tgt.MethodBdevLvolLoadLvstore,
		map[string]any{"bdev_name": "dk"}, lvErrnoCode(syscall.EPERM), lvsMsgAutoExamine}})
}

func TestLvolUnloadLvstore(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	u := lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	lvMk(t, c, "s", "v", 4, true)
	f.w.mu.Lock()
	med, _ := f.mediumOf("dk", ioRead)
	f.w.mu.Unlock()
	if err := f.SetLvolBusy("s/v", true); err != nil {
		t.Fatal(err)
	}
	m := tgt.MethodBdevLvolUnloadLvstore
	lvRun(t, c, []lvCase{
		{"no params", m, nil, lvErrnoCode(syscall.EINVAL), ""},
		{"neither", m, map[string]any{}, lvErrnoCode(syscall.EINVAL), ""},
		{"both", m, map[string]any{"uuid": u, "lvs_name": "s"}, lvErrnoCode(syscall.EINVAL), ""},
		{"unknown", m, map[string]any{"lvs_name": "x"}, lvErrnoCode(syscall.ENODEV), ""},
		{"bad abandon", m, map[string]any{"lvs_name": "s", "abandon": "yes"}, lvErrnoCode(syscall.EINVAL), ""},
		// A hydrate in flight: refused; with abandon, abandoned all the same.
		{"busy", m, map[string]any{"lvs_name": "s"}, lvErrnoCode(syscall.EBUSY), ""},
		{"busy abandon", m, map[string]any{"uuid": u, "abandon": true}, lvErrnoCode(syscall.EBUSY), ""},
	})
	if err := f.WriteClusters("s/v", 0); tgt.ErrnoOf(err) != syscall.EIO {
		t.Fatalf("write to an abandoned store: %v", err)
	}
	if err := f.SetLvolBusy("s/v", false); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.StoreOn(med); st.Clean {
		t.Fatal("an abandoned store unloaded clean")
	}
	if b := getBdev(t, c, "dk"); b.Claimed || getBdev(t, c, "s/v") != nil {
		t.Fatalf("base %+v after the unload", b)
	}
	lvRun(t, c, []lvCase{{"second unload", m, map[string]any{"lvs_name": "s"}, lvErrnoCode(syscall.ENODEV), ""}})
	// A clean unload writes the clean state.
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "dk"}, 0); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.StoreOn(med); st.Clean {
		t.Fatal("a loaded store is clean")
	}
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{UUID: u}); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.StoreOn(med); !st.Clean || !reflect.DeepEqual(st.Lvols, []string{"v"}) {
		t.Fatalf("%+v", st)
	}
	// A base that fails the write: unloaded, released, not clean, -EIO.
	if err := c.Call(ctx, tgt.MethodBdevErrorCreate, map[string]any{"base_name": "dk"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "EE_dk"}, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, tgt.MethodBdevErrorInjectError, map[string]any{"name": "EE_dk",
		"io_type": "write", "error_type": "failure", "num": 1}, nil); err != nil {
		t.Fatal(err)
	}
	lvRun(t, c, []lvCase{{"failing base", m, map[string]any{"lvs_name": "s"}, lvErrnoCode(syscall.EIO), ""}})
	if st, _ := f.StoreOn(med); st.Clean {
		t.Fatal("clean after a failed write")
	}
	if b := getBdev(t, c, "EE_dk"); b.Claimed {
		t.Fatal("base kept")
	}
	if all, _ := c.BdevLvolGetLvstores(ctx, tgt.LvstoreRef{}); len(all) != 0 {
		t.Fatalf("%+v", all)
	}
}

func TestLvolDeleteLvstore(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	lvMk(t, c, "s", "v", 4, false)
	if _, err := c.BdevLvolSnapshot(ctx, "s/v", "snap"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetLvolBusy("s/v", true); err != nil {
		t.Fatal(err)
	}
	m := tgt.MethodBdevLvolDeleteLvstore
	lvRun(t, c, []lvCase{
		{"no params", m, nil, codeInternalError, "spdk_json_decode_object failed"},
		{"neither", m, map[string]any{}, lvErrnoCode(syscall.EINVAL), ""},
		{"unknown", m, map[string]any{"lvs_name": "x"}, lvErrnoCode(syscall.ENODEV), ""},
		{"busy", m, map[string]any{"lvs_name": "s"}, codeInvalidParams, strerror(syscall.EBUSY)},
	})
	f.SetLvolBusy("s/v", false)
	if err := c.BdevLvolDeleteLvstore(ctx, tgt.LvstoreRef{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	if getBdev(t, c, "s/v") != nil || getBdev(t, c, "dk").Claimed {
		t.Fatal("lvols or the claim stay")
	}
	lvRun(t, c, []lvCase{{"destroyed", tgt.MethodBdevLvolLoadLvstore, map[string]any{"bdev_name": "dk"},
		lvErrnoCode(syscall.EILSEQ), ""}})
}

func TestLvolGrowLvstore(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	lvAio(t, f, c, "dk2", 64*lvMiB, 4096)
	lvMkStore(t, c, "dk2", "tight", tgt.BdevLvolCreateLvstoreParams{})
	setBlocks := func(name string, n uint64) {
		f.w.mu.Lock()
		f.lookupBdev(name).numBlocks = n
		f.w.mu.Unlock()
	}
	m := tgt.MethodBdevLvolGrowLvstore
	// The same size: nothing to do.
	if err := c.BdevLvolGrowLvstore(ctx, tgt.LvstoreRef{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	setBlocks("dk", 128*lvMiB/4096)
	if err := c.BdevLvolGrowLvstore(ctx, tgt.LvstoreRef{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	if s := lvStore(t, c, "s"); s.TotalDataClusters != 127 || s.FreeClusters != 127 {
		t.Fatalf("%+v", s)
	}
	used, err := c.BdevLvolGetLvstoreUsedClusters(ctx, tgt.BdevLvolGetLvstoreUsedClustersParams{LvsName: "s"})
	if err != nil || used.NumClusters != 128 {
		t.Fatalf("%+v %v", used, err)
	}
	setBlocks("dk", 96*lvMiB/4096)
	// Past the room of the used-cluster mask: one page, 32728 clusters.
	setBlocks("dk2", (32728+1)*lvMiB/4096)
	lvRun(t, c, []lvCase{
		{"no params", m, nil, codeInternalError, "spdk_json_decode_object failed"},
		{"neither", m, map[string]any{}, lvErrnoCode(syscall.EINVAL), ""},
		{"unknown", m, map[string]any{"lvs_name": "x"}, lvErrnoCode(syscall.ENODEV), ""},
		{"shrunk", m, map[string]any{"lvs_name": "s"}, codeInvalidParams, strerror(syscall.ENOSPC)},
		{"past the room", m, map[string]any{"lvs_name": "tight"}, codeInvalidParams, strerror(syscall.ENOSPC)},
	})
	setBlocks("dk2", 32728*lvMiB/4096)
	if err := c.BdevLvolGrowLvstore(ctx, tgt.LvstoreRef{LvsName: "tight"}); err != nil {
		t.Fatal(err)
	}
	if s := lvStore(t, c, "tight"); s.TotalDataClusters != 32727 {
		t.Fatalf("%+v", s)
	}
}

func TestLvolCreate(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	lvAio(t, f, c, "dk2", 64*lvMiB, 4096)
	su := lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	// Few md pages: the super blob's and two lvols'.
	lvMkStore(t, c, "dk2", "few", tgt.BdevLvolCreateLvstoreParams{NumMdPagesPerClusterRatio: 5})
	m := tgt.MethodBdevLvolCreate
	p := func(kv ...any) map[string]any {
		out := map[string]any{"lvol_name": "v", "size_in_mib": 4, "lvs_name": "s"}
		for i := 0; i < len(kv); i += 2 {
			if kv[i+1] == nil {
				delete(out, kv[i].(string))
				continue
			}
			out[kv[i].(string)] = kv[i+1]
		}
		return out
	}
	res := lvRun(t, c, []lvCase{
		{"thick", m, p(), 0, ""},
		{"thin by uuid", m, p("lvol_name", "thin", "thin_provision", true, "lvs_name", nil, "uuid", su), 0, ""},
		{"write zeroes", m, p("lvol_name", "wz", "clear_method", "write_zeroes"), 0, ""},
		{"size rounded up", m, p("lvol_name", "odd", "size_in_mib", 3, "thin_provision", true), 0, ""},
		{"no size", m, p("size_in_mib", nil), codeInternalError, "spdk_json_decode_object failed"},
		{"bad clear method", m, p("clear_method", "zero"), codeInternalError, "spdk_json_decode_object failed"},
		{"neither store", m, p("lvs_name", nil), lvErrnoCode(syscall.EINVAL), ""},
		{"both stores", m, p("uuid", su), lvErrnoCode(syscall.EINVAL), ""},
		{"unknown store", m, p("lvs_name", "x"), lvErrnoCode(syscall.ENODEV), ""},
		{"name taken", m, p(), lvErrnoCode(syscall.EEXIST), ""},
		{"empty name", m, p("lvol_name", ""), lvErrnoCode(syscall.EINVAL), ""},
		{"long name", m, p("lvol_name", strings.Repeat("n", 64)), lvErrnoCode(syscall.EINVAL), ""},
		{"thick past the store", m, p("lvol_name", "huge", "size_in_mib", 64), codeInvalidParams,
			strerror(syscall.ENOSPC)},
		{"md page 2", m, p("lvol_name", "a", "lvs_name", "few", "thin_provision", true), 0, ""},
		{"md page 3", m, p("lvol_name", "b", "lvs_name", "few", "thin_provision", true), 0, ""},
		{"no md page", m, p("lvol_name", "c", "lvs_name", "few", "thin_provision", true), codeInvalidParams,
			strerror(syscall.ENOMEM)},
	})
	var thick, thin string
	json.Unmarshal(res["thick"], &thick)
	json.Unmarshal(res["thin by uuid"], &thin)
	lv := lvLvols(t, c, "s")
	if lv["v"].UUID != thick || lv["v"].IsThinProvisioned || lv["v"].NumAllocatedClusters != 4 ||
		lv["v"].Alias != "s/v" || lv["v"].Lvs.Name != "s" || lv["v"].Lvs.UUID != su ||
		lv["thin"].UUID != thin || !lv["thin"].IsThinProvisioned || lv["thin"].NumAllocatedClusters != 0 {
		t.Fatalf("%+v", lv)
	}
	// The lvol's bdev: named by its UUID, aliased store/lvol.
	b := getBdev(t, c, thick)
	if b.Name != thick || b.UUID != thick || !reflect.DeepEqual(b.Aliases, []string{"s/v"}) ||
		b.ProductName != "Logical Volume" || b.BlockSize != 4096 || b.NumBlocks != 4*lvMiB/4096 ||
		!b.SupportedIoTypes["write"] || b.SupportedIoTypes["flush"] {
		t.Fatalf("%+v", b)
	}
	if odd := getBdev(t, c, "s/odd"); odd.NumBlocks != 3*lvMiB/4096 {
		t.Fatalf("%+v", odd)
	}
	ds := lvDriver(t, c, "s/v")
	if ds["lvol_store_uuid"] != su || ds["base_bdev"] != "dk" || ds["thin_provision"] != false ||
		ds["num_allocated_clusters"] != float64(4) || ds["snapshot"] != false || ds["clone"] != false ||
		ds["esnap_clone"] != false {
		t.Fatalf("%v", ds)
	}
	// Thick lvols take the lowest free clusters.
	if u := lvUsed(t, c, "s"); !reflect.DeepEqual(u, [][2]uint64{{0, 9}}) {
		t.Fatalf("used %v", u)
	}
	if s := lvStore(t, c, "s"); s.FreeClusters != 55 || s.UsedMdPages != 7 {
		t.Fatalf("%+v", s)
	}
	// An lvol bdev writes no config entry: the store is found by its load.
	for _, e := range configParams(t, c, "bdev") {
		if _, ok := e["lvol_name"]; ok {
			t.Fatalf("config %v", e)
		}
	}
}

func TestLvolGetLvols(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	lvAio(t, f, c, "dk2", 64*lvMiB, 4096)
	lvMkStore(t, c, "dk", "a", tgt.BdevLvolCreateLvstoreParams{})
	u := lvMkStore(t, c, "dk2", "b", tgt.BdevLvolCreateLvstoreParams{})
	lvMk(t, c, "a", "x", 1, true)
	lvMk(t, c, "b", "y", 1, true)
	lvMk(t, c, "b", "z", 1, false)
	m := tgt.MethodBdevLvolGetLvols
	res := lvRun(t, c, []lvCase{
		{"all", m, nil, 0, ""},
		{"by uuid", m, map[string]any{"lvs_uuid": u}, 0, ""},
		{"unknown", m, map[string]any{"lvs_name": "c"}, lvErrnoCode(syscall.ENODEV), ""},
		{"neither", m, map[string]any{}, lvErrnoCode(syscall.EINVAL), ""},
		{"bad member", m, map[string]any{"uuid": u}, codeInternalError, "spdk_json_decode_object failed"},
	})
	var all, b []tgt.Lvol
	json.Unmarshal(res["all"], &all)
	json.Unmarshal(res["by uuid"], &b)
	if len(all) != 3 || all[0].Alias != "a/x" || len(b) != 2 || b[0].Name != "y" || b[1].Name != "z" {
		t.Fatalf("%+v %+v", all, b)
	}
}

func TestLvolDelete(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	byUUID := lvMk(t, c, "s", "a", 2, false)
	lvMk(t, c, "s", "b", 2, false)
	lvMk(t, c, "s", "open", 2, false)
	lvMk(t, c, "s", "origin", 2, false)
	lvMk(t, c, "s", "busy", 2, true)
	if _, err := c.BdevLvolSnapshot(ctx, "s/origin", "snap"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolClone(ctx, "s/snap", "c2"); err != nil {
		t.Fatal(err)
	}
	// An opener of the bdev gets its hot-remove event: the delete goes on.
	if _, err := c.BdevPassthruCreate(ctx, tgt.BdevPassthruCreateParams{Name: "pt",
		BaseBdevName: "s/open"}); err != nil {
		t.Fatal(err)
	}
	if err := f.SetLvolBusy("s/busy", true); err != nil {
		t.Fatal(err)
	}
	m := tgt.MethodBdevLvolDelete
	lvRun(t, c, []lvCase{
		{"no params", m, nil, codeInternalError, "spdk_json_decode_object failed"},
		{"unknown", m, map[string]any{"name": "s/x"}, lvErrnoCode(syscall.ENODEV), ""},
		{"by alias", m, map[string]any{"name": "s/b"}, 0, ""},
		{"by upper-case uuid", m, map[string]any{"name": strings.ToUpper(byUUID)}, 0, ""},
		{"open", m, map[string]any{"name": "s/open"}, 0, ""},
		{"busy", m, map[string]any{"name": "s/busy"}, codeInternalError, strerror(syscall.EBUSY)},
		{"has clones", m, map[string]any{"name": "s/snap"}, codeInternalError, strerror(syscall.EPERM)},
		{"gone", m, map[string]any{"name": "s/b"}, lvErrnoCode(syscall.ENODEV), ""},
	})
	if getBdev(t, c, "pt") != nil || getBdev(t, c, "s/open") != nil {
		t.Fatal("the opener stays")
	}
	err := c.BdevLvolDelete(ctx, "s/snap")
	if tgt.ErrnoOf(err) != syscall.EPERM || tgt.IsNotFound(err) {
		t.Fatalf("the client's class: %v", err)
	}
	lv := lvLvols(t, c, "s")
	if _, ok := lv["a"]; ok || len(lv) != 4 {
		t.Fatalf("%+v", lv)
	}
	if s := lvStore(t, c, "s"); s.FreeClusters != 61 {
		t.Fatalf("%+v", s)
	}
	// A failing base: the lvol goes from the listing with -EIO; its blob
	// stays on the base and is back at the next load.
	f.SetLvolBusy("s/busy", false)
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, tgt.MethodBdevErrorCreate, map[string]any{"base_name": "dk"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "EE_dk"}, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, tgt.MethodBdevErrorInjectError, map[string]any{"name": "EE_dk",
		"io_type": "write", "error_type": "failure", "num": 1}, nil); err != nil {
		t.Fatal(err)
	}
	lvRun(t, c, []lvCase{{"failing base", m, map[string]any{"name": "s/busy"}, codeInternalError,
		strerror(syscall.EIO)}})
	if _, ok := lvLvols(t, c, "s")["busy"]; ok {
		t.Fatal("listed after a forced removal")
	}
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s", Abandon: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "EE_dk"}, 0); err != nil {
		t.Fatal(err)
	}
	if _, ok := lvLvols(t, c, "s")["busy"]; !ok {
		t.Fatal("the blob is not back")
	}
}

func TestLvolSnapshotAndClone(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	origin := lvMk(t, c, "s", "o", 4, false)
	lvMk(t, c, "s", "busy", 4, true)
	f.SetLvolBusy("s/busy", true)
	before := lvUsed(t, c, "s")
	ms, mc := tgt.MethodBdevLvolSnapshot, tgt.MethodBdevLvolClone
	res := lvRun(t, c, []lvCase{
		{"no params", ms, nil, codeInternalError, "spdk_json_decode_object failed"},
		{"snapshot", ms, map[string]any{"lvol_name": "s/o", "snapshot_name": "snap"}, 0, ""},
		{"unknown", ms, map[string]any{"lvol_name": "s/x", "snapshot_name": "n"}, lvErrnoCode(syscall.ENODEV), ""},
		{"not an lvol", ms, map[string]any{"lvol_name": "dk", "snapshot_name": "n"}, lvErrnoCode(syscall.ENODEV), ""},
		{"by upper-case uuid", ms, map[string]any{"lvol_name": strings.ToUpper(origin),
			"snapshot_name": "n"}, lvErrnoCode(syscall.ENODEV), ""},
		{"of a snapshot", ms, map[string]any{"lvol_name": "s/snap", "snapshot_name": "n"}, codeInvalidParams,
			strerror(syscall.EINVAL)},
		{"name taken", ms, map[string]any{"lvol_name": "s/o", "snapshot_name": "busy"}, codeInvalidParams,
			strerror(syscall.EEXIST)},
		{"empty name", ms, map[string]any{"lvol_name": "s/o", "snapshot_name": ""}, codeInvalidParams,
			strerror(syscall.EINVAL)},
		{"busy", ms, map[string]any{"lvol_name": "s/busy", "snapshot_name": "n"}, codeInvalidParams,
			strerror(syscall.EBUSY)},
		{"clone", mc, map[string]any{"snapshot_name": "s/snap", "clone_name": "cl"}, 0, ""},
		{"clone of a writable lvol", mc, map[string]any{"snapshot_name": "s/o", "clone_name": "n"},
			codeInvalidParams, strerror(syscall.EINVAL)},
		{"clone name taken", mc, map[string]any{"snapshot_name": "s/snap", "clone_name": "cl"},
			codeInvalidParams, strerror(syscall.EEXIST)},
		{"clone of nothing", mc, map[string]any{"snapshot_name": "s/x", "clone_name": "n"},
			lvErrnoCode(syscall.ENODEV), ""},
		{"clone without params", mc, map[string]any{"snapshot_name": "s/snap"}, codeInternalError,
			"spdk_json_decode_object failed"},
	})
	var snap, clone string
	json.Unmarshal(res["snapshot"], &snap)
	json.Unmarshal(res["clone"], &clone)
	lv := lvLvols(t, c, "s")
	o, s, cl := lv["o"], lv["snap"], lv["cl"]
	// The origin keeps its name, UUID and bdev, and is a thin clone of the
	// snapshot, which took its clusters.
	if o.UUID != origin || !o.IsThinProvisioned || !o.IsClone || o.IsSnapshot || o.NumAllocatedClusters != 0 ||
		s.UUID != snap || !s.IsSnapshot || s.IsClone || !s.IsThinProvisioned || s.NumAllocatedClusters != 4 ||
		cl.UUID != clone || !cl.IsClone || !cl.IsThinProvisioned || cl.NumAllocatedClusters != 0 {
		t.Fatalf("%+v", lv)
	}
	if after := lvUsed(t, c, "s"); !reflect.DeepEqual(after, before) {
		t.Fatalf("used %v, before %v", after, before)
	}
	if b := getBdev(t, c, "s/o"); b.Name != origin {
		t.Fatalf("%+v", b)
	}
	sb := getBdev(t, c, "s/snap")
	if sb.SupportedIoTypes["write"] || sb.SupportedIoTypes["unmap"] || !sb.SupportedIoTypes["read"] {
		t.Fatalf("%+v", sb.SupportedIoTypes)
	}
	ds := lvDriver(t, c, "s/snap")
	if ds["snapshot"] != true || !reflect.DeepEqual(ds["clones"], []any{"o", "cl"}) {
		t.Fatalf("%v", ds)
	}
	if ds := lvDriver(t, c, "s/cl"); ds["clone"] != true || ds["base_snapshot"] != "snap" {
		t.Fatalf("%v", ds)
	}
	// The origin's clusters read from the snapshot: its allocated clusters
	// are the snapshot's.
	if a := lvAllocated(t, c, "s/o"); a.AllocatedClusters != 4 || a.ExternalSnapshot != nil {
		t.Fatalf("%+v", a)
	}
	// A snapshot of the clone: the clone's parent is the new snapshot.
	if _, err := c.BdevLvolSnapshot(ctx, "s/cl", "snap2"); err != nil {
		t.Fatal(err)
	}
	if ds := lvDriver(t, c, "s/snap"); !reflect.DeepEqual(ds["clones"], []any{"o", "snap2"}) {
		t.Fatalf("%v", ds)
	}
	if lv := lvLvols(t, c, "s")["snap2"]; !lv.IsClone || !lv.IsSnapshot {
		t.Fatalf("%+v", lv)
	}
	// An operation in progress on a snapshot holds off the reading of the
	// allocated clusters of every lvol below it, not of the others.
	if err := f.SetLvolBusy("s/snap", true); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"s/snap", "s/o", "s/snap2", "s/cl"} {
		_, err := c.BdevLvolGetAllocatedClusters(ctx, tgt.BdevLvolGetAllocatedClustersParams{Name: n})
		if tgt.ErrnoOf(err) != syscall.EBUSY {
			t.Fatalf("%s: %v", n, err)
		}
	}
	f.SetLvolBusy("s/busy", false)
	lvAllocated(t, c, "s/busy")
	f.SetLvolBusy("s/snap", false)
	lvAllocated(t, c, "s/cl")
}

// TestLvolDeleteSnapshotOfABusyClone deletes a snapshot whose one clone is
// busy: the blobstore refuses with EBUSY once the lvol closed, so the
// snapshot goes from the listing all the same, and its blob, still the
// clone's parent, is back at the next load.
func TestLvolDeleteSnapshotOfABusyClone(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	lvMk(t, c, "s", "o", 2, false)
	if _, err := c.BdevLvolSnapshot(ctx, "s/o", "snap"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetLvolBusy("s/o", true); err != nil {
		t.Fatal(err)
	}
	lvRun(t, c, []lvCase{{"busy clone", tgt.MethodBdevLvolDelete, map[string]any{"name": "s/snap"},
		codeInternalError, strerror(syscall.EBUSY)}})
	lv := lvLvols(t, c, "s")
	if _, ok := lv["snap"]; ok || !lv["o"].IsClone || getBdev(t, c, "s/snap") != nil {
		t.Fatalf("%+v", lv)
	}
	if s := lvStore(t, c, "s"); s.FreeClusters != 61 {
		t.Fatalf("clusters freed: %+v", s)
	}
	f.SetLvolBusy("s/o", false)
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "dk"}, 0); err != nil {
		t.Fatal(err)
	}
	if ds := lvDriver(t, c, "s/o"); ds["clone"] != true || ds["base_snapshot"] != "snap" {
		t.Fatalf("%v", ds)
	}
	// Not busy, the delete merges the snapshot into its clone.
	if err := c.BdevLvolDelete(ctx, "s/snap"); err != nil {
		t.Fatal(err)
	}
	if o := lvLvols(t, c, "s")["o"]; o.IsClone || o.NumAllocatedClusters != 2 {
		t.Fatalf("%+v", o)
	}
}

// TestLvolHiddenSnapshotGC plays the CN agent's snapshot volumes: an
// origin and a clone of one hidden snapshot, deleted in any order, and the
// GC of the hidden snapshot once it has at most one clone.
func TestLvolHiddenSnapshotGC(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	lvMk(t, c, "s", "c3-o", 8, true)
	if err := f.WriteClusters("s/c3-o", 0, 1, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolSnapshot(ctx, "s/c3-o", "cb-v"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolClone(ctx, "s/cb-v", "c3-v"); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevLvolDelete(ctx, "s/cb-v"); tgt.ErrnoOf(err) != syscall.EPERM {
		t.Fatalf("two clones: %v", err)
	}
	// The origin writes over cluster 1: a cluster of its own.
	if err := f.WriteClusters("s/c3-o", 1); err != nil {
		t.Fatal(err)
	}
	if u := lvUsed(t, c, "s"); !reflect.DeepEqual(u, [][2]uint64{{0, 5}}) {
		t.Fatalf("used %v", u)
	}
	if err := c.BdevLvolDelete(ctx, "s/c3-v"); err != nil {
		t.Fatal(err)
	}
	// One clone left: the delete merges the snapshot into it. The origin
	// takes clusters 0 and 2; the snapshot's cluster 1 is freed.
	if ds := lvDriver(t, c, "s/cb-v"); !reflect.DeepEqual(ds["clones"], []any{"c3-o"}) {
		t.Fatalf("%v", ds)
	}
	if err := c.BdevLvolDelete(ctx, "s/cb-v"); err != nil {
		t.Fatal(err)
	}
	o := lvLvols(t, c, "s")["c3-o"]
	if o.IsClone || o.NumAllocatedClusters != 3 {
		t.Fatalf("%+v", o)
	}
	if a := lvAllocated(t, c, "s/c3-o"); !reflect.DeepEqual(a.Ranges, []tgt.ClusterRange{{0, 3}}) {
		t.Fatalf("%+v", a)
	}
	if u := lvUsed(t, c, "s"); !reflect.DeepEqual(u, [][2]uint64{{0, 2}, {3, 2}}) {
		t.Fatalf("used %v", u)
	}
	// Both visible volumes deleted first: the hidden snapshot keeps its
	// mark until the next load, and is deleted with no clone, freeing its
	// clusters.
	if _, err := c.BdevLvolSnapshot(ctx, "s/c3-o", "cb-w"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolClone(ctx, "s/cb-w", "c3-w"); err != nil {
		t.Fatal(err)
	}
	// A load lists a snapshot by its clones.
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "dk"}, 0); err != nil {
		t.Fatal(err)
	}
	lv := lvLvols(t, c, "s")
	if !lv["cb-w"].IsSnapshot || lv["cb-w"].IsClone || lv["c3-o"].IsSnapshot || !lv["c3-o"].IsClone ||
		lv["c3-w"].IsSnapshot || !lv["c3-w"].IsClone {
		t.Fatalf("after a load: %+v", lv)
	}
	if ds := lvDriver(t, c, "s/cb-w"); !reflect.DeepEqual(ds["clones"], []any{"c3-o", "c3-w"}) {
		t.Fatalf("%v", ds)
	}
	for _, n := range []string{"s/c3-o", "s/c3-w"} {
		if err := c.BdevLvolDelete(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if w := lvLvols(t, c, "s")["cb-w"]; !w.IsSnapshot {
		t.Fatalf("%+v", w)
	}
	if ds := lvDriver(t, c, "s/cb-w"); ds["snapshot"] != true || ds["clones"] != nil {
		t.Fatalf("%v", ds)
	}
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "dk"}, 0); err != nil {
		t.Fatal(err)
	}
	if w := lvLvols(t, c, "s")["cb-w"]; w.IsSnapshot || w.NumAllocatedClusters != 3 {
		t.Fatalf("after a load: %+v", w)
	}
	if err := c.BdevLvolDelete(ctx, "s/cb-w"); err != nil {
		t.Fatal(err)
	}
	if u := lvUsed(t, c, "s"); !reflect.DeepEqual(u, [][2]uint64{{0, 1}}) {
		t.Fatalf("used %v", u)
	}
}

// TestLvolSetParentBdev: a thin lvol with no parent becomes an esnap clone of
// an external bdev, by its name or UUID, which it claims read-many-write-none,
// the clusters it holds kept; the refusals answer as the fork's do.
func TestLvolSetParentBdev(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	lvAio(t, f, c, "src", 8*lvMiB, 4096)
	lvAio(t, f, c, "odd", lvMiB+lvMiB/2, 4096)
	lvMk(t, c, "s", "c3-a", 8, true)
	lvMk(t, c, "s", "c3-b", 8, true)
	lvMk(t, c, "s", "thick", 2, false)
	if err := f.WriteClusters("s/c3-b", 2); err != nil {
		t.Fatal(err)
	}
	src := getBdev(t, c, "src")
	m := tgt.MethodBdevLvolSetParentBdev
	p := func(lvol, parent string) map[string]any {
		return map[string]any{"lvol_name": lvol, "parent_name": parent}
	}
	lvRun(t, c, []lvCase{
		{"set", m, p("s/c3-a", "src"), 0, ""},
		{"by uuid, clusters held", m, p("s/c3-b", src.UUID), 0, ""},
		{"again", m, p("s/c3-a", "src"), codeInvalidParams, strerror(syscall.EEXIST)},
		{"no lvol", m, p("s/nosuch", "src"), lvErrnoCode(syscall.ENODEV), ""},
		{"no parent", m, p("s/thick", "nosuch"), codeInvalidParams, strerror(syscall.ENODEV)},
		{"thick", m, p("s/thick", "src"), codeInvalidParams, strerror(syscall.EINVAL)},
		{"itself", m, p("s/thick", "s/thick"), codeInvalidParams, strerror(syscall.EINVAL)},
		{"not whole clusters", m, p("s/thick", "odd"), codeInvalidParams, strerror(syscall.EINVAL)},
		{"no params", m, map[string]any{"lvol_name": "s/c3-a"}, codeInternalError,
			"spdk_json_decode_object failed"},
	})
	lv := lvLvols(t, c, "s")
	for _, n := range []string{"c3-a", "c3-b"} {
		if e := lv[n]; !e.IsEsnapClone || !e.IsThinProvisioned || e.IsClone || e.IsDegraded {
			t.Fatalf("%s: %+v", n, e)
		}
	}
	if b := getBdev(t, c, "src"); !b.Claimed || b.ClaimType != claimReadManyWriteNone {
		t.Fatalf("%+v", b)
	}
	if ds := lvDriver(t, c, "s/c3-a"); ds["esnap_clone"] != true || ds["external_snapshot_name"] != src.UUID {
		t.Fatalf("%v", ds)
	}
	a := lvAllocated(t, c, "s/c3-b")
	if a.ExternalSnapshot == nil || *a.ExternalSnapshot != src.UUID || a.AllocatedClusters != 1 ||
		len(a.Ranges) != 1 || a.Ranges[0][0] != 2 || a.Ranges[0][1] != 1 {
		t.Fatalf("%+v", a)
	}
	// The detach undoes it.
	if err := c.BdevLvolDetachParentBdev(context.Background(),
		tgt.BdevLvolDetachParentBdevParams{Name: "s/c3-a"}); err != nil {
		t.Fatal(err)
	}
	if a := lvAllocated(t, c, "s/c3-a"); a.ExternalSnapshot != nil {
		t.Fatalf("%+v", a)
	}
}

func TestLvolCloneBdev(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	lvAio(t, f, c, "src", 8*lvMiB, 4096)
	lvAio(t, f, c, "odd", lvMiB+lvMiB/2, 4096)
	lvAio(t, f, c, "held", 4*lvMiB, 4096)
	if _, err := c.BdevPassthruCreate(ctx, tgt.BdevPassthruCreateParams{Name: "holder",
		BaseBdevName: "held"}); err != nil {
		t.Fatal(err)
	}
	lvMk(t, c, "s", "own", 4, true)
	src := getBdev(t, c, "src")
	m := tgt.MethodBdevLvolCloneBdev
	p := func(bdev, lvs, name string) map[string]any {
		return map[string]any{"bdev": bdev, "lvs_name": lvs, "clone_name": name}
	}
	res := lvRun(t, c, []lvCase{
		{"clone", m, p("src", "s", "esnap"), 0, ""},
		{"by uuid", m, p(src.UUID, "s", "esnap2"), 0, ""},
		{"no store", m, p("src", "x", "n"), codeInvalidParams, "lvs does not exist"},
		{"no bdev", m, p("nosuch", "s", "n"), codeInvalidParams, "bdev does not exist"},
		{"own lvol", m, p("s/own", "s", "n"), codeInvalidParams,
			"bdev is an lvol in same lvs as clone; use bdev_lvol_clone instead"},
		{"name taken", m, p("src", "s", "own"), codeInvalidParams, strerror(syscall.EEXIST)},
		{"not whole clusters", m, p("odd", "s", "n"), codeInvalidParams, strerror(syscall.EINVAL)},
		{"no params", m, map[string]any{"bdev": "src"}, codeInternalError, "spdk_json_decode_object failed"},
		// The bdev is claimed for writing: the clone is degraded, without
		// a bdev.
		{"degraded", m, p("held", "s", "deg"), 0, ""},
	})
	var esnap, deg string
	json.Unmarshal(res["clone"], &esnap)
	json.Unmarshal(res["degraded"], &deg)
	lv := lvLvols(t, c, "s")
	e, d := lv["esnap"], lv["deg"]
	if e.UUID != esnap || !e.IsEsnapClone || !e.IsThinProvisioned || e.IsClone || e.IsDegraded ||
		d.UUID != deg || !d.IsDegraded || !d.IsEsnapClone {
		t.Fatalf("%+v", lv)
	}
	if b := getBdev(t, c, "s/esnap"); b.NumBlocks != 8*lvMiB/4096 {
		t.Fatalf("%+v", b)
	}
	if getBdev(t, c, "s/deg") != nil {
		t.Fatal("a degraded clone has a bdev")
	}
	if b := getBdev(t, c, "src"); !b.Claimed || b.ClaimType != claimReadManyWriteNone {
		t.Fatalf("%+v", b)
	}
	if ds := lvDriver(t, c, "s/esnap"); ds["esnap_clone"] != true || ds["external_snapshot_name"] != src.UUID {
		t.Fatalf("%v", ds)
	}
	a := lvAllocated(t, c, "s/esnap")
	if a.ExternalSnapshot == nil || *a.ExternalSnapshot != src.UUID || a.NumClusters != 8 ||
		a.AllocatedClusters != 0 || a.IsDegraded {
		t.Fatalf("%+v", a)
	}
	// A degraded lvol is found by its UUID or its store and name.
	if a := lvAllocated(t, c, deg); !a.IsDegraded || a.Alias != "s/deg" {
		t.Fatalf("%+v", a)
	}
	// Without its external snapshot at the load, a clone is degraded.
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "src"); b.Claimed {
		t.Fatal("claim kept after the unload")
	}
	if err := c.BdevAioDelete(ctx, "src"); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevPassthruDelete(ctx, "holder"); err != nil {
		t.Fatal(err)
	}
	res2, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "dk"}, 0)
	if err != nil || res2.LvolsFound != 4 || res2.LvolsOpened != 4 {
		t.Fatalf("%+v %v", res2, err)
	}
	lv = lvLvols(t, c, "s")
	if !lv["esnap"].IsDegraded || lv["deg"].IsDegraded || getBdev(t, c, "s/esnap") != nil {
		t.Fatalf("%+v", lv)
	}
	if err := c.BdevLvolDelete(ctx, "s/esnap"); err != nil {
		t.Fatal(err)
	}
}

// TestLvolEsnapHoldPassesWithTheBlob moves an external snapshot's hold,
// marked as being removed, between blobs: a snapshot of an esnap clone takes
// it, and the delete of that snapshot gives it back to its one clone.
func TestLvolEsnapHoldPassesWithTheBlob(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvAio(t, f, c, "src", 4*lvMiB, 4096)
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	if _, err := c.BdevLvolCloneBdev(ctx, tgt.BdevLvolCloneBdevParams{Bdev: "src", LvsName: "s",
		CloneName: "x"}); err != nil {
		t.Fatal(err)
	}
	descs := func() int {
		f.w.mu.Lock()
		defer f.w.mu.Unlock()
		return len(f.lookupBdev("src").descs)
	}
	// The source's removal starts: the clone's descriptor stays, marked.
	f.w.mu.Lock()
	x := f.lvolByName("s/x")
	x.esnapDesc.onRemove(f)
	f.w.mu.Unlock()
	hydrate := func(what string) {
		t.Helper()
		_, err := c.BdevLvolHydrate(ctx, tgt.BdevLvolHydrateParams{Name: "s/x", NumClusters: 1}, 0)
		if tgt.ErrnoOf(err) != syscall.EIO {
			t.Fatalf("hydrate %s: %v", what, err)
		}
	}
	if _, err := c.BdevLvolSnapshot(ctx, "s/x", "sx"); err != nil {
		t.Fatal(err)
	}
	lv := lvLvols(t, c, "s")
	if !lv["sx"].IsEsnapClone || lv["x"].IsEsnapClone || !lv["x"].IsClone || descs() != 1 {
		t.Fatalf("%+v, %d descriptors", lv, descs())
	}
	// The copy reads the source through the snapshot's hold, marked.
	hydrate("through the snapshot")
	if err := c.BdevLvolDelete(ctx, "s/sx"); err != nil {
		t.Fatal(err)
	}
	lv = lvLvols(t, c, "s")
	if x := lv["x"]; !x.IsEsnapClone || x.IsClone || x.IsDegraded || len(lv) != 1 || descs() != 1 {
		t.Fatalf("%+v, %d descriptors", lv, descs())
	}
	hydrate("back from the snapshot")
	if err := c.BdevLvolDetachParentBdev(ctx, tgt.BdevLvolDetachParentBdevParams{Name: "s/x"}); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "src"); b.Claimed || descs() != 0 {
		t.Fatalf("%+v, %d descriptors", b, descs())
	}
}

// TestLvolDegradedChain loads a store whose esnap clone was snapshotted and
// cloned, without the external snapshot: the snapshot that holds it, its
// clones and theirs are all degraded, with no bdev.
func TestLvolDegradedChain(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvAio(t, f, c, "src", 4*lvMiB, 4096)
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	src := getBdev(t, c, "src").UUID
	if _, err := c.BdevLvolCloneBdev(ctx, tgt.BdevLvolCloneBdevParams{Bdev: "src", LvsName: "s",
		CloneName: "e"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolSnapshot(ctx, "s/e", "se"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolClone(ctx, "s/se", "c"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolSnapshot(ctx, "s/c", "sc"); err != nil {
		t.Fatal(err)
	}
	lvMk(t, c, "s", "plain", 1, false)
	// Through the snapshot, the clone reads the external snapshot: its
	// hydrate copies from it.
	if a := lvAllocated(t, c, "s/c"); a.ExternalSnapshot == nil || *a.ExternalSnapshot != src {
		t.Fatalf("%+v", a)
	}
	h, err := c.BdevLvolHydrate(ctx, tgt.BdevLvolHydrateParams{Name: "s/c", NumClusters: 1}, 0)
	if err != nil || h.UnallocatedClusters != 0 || lvLvols(t, c, "s")["c"].NumAllocatedClusters != 1 {
		t.Fatalf("%+v %v", h, err)
	}
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevAioDelete(ctx, "src"); err != nil {
		t.Fatal(err)
	}
	r, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "dk"}, 0)
	if err != nil || r.LvolsFound != 5 || r.LvolsOpened != 5 {
		t.Fatalf("%+v %v", r, err)
	}
	l, err := c.BdevLvolGetLvols(ctx, tgt.BdevLvolGetLvolsParams{LvsName: "s"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, lv := range l {
		names = append(names, lv.Name)
		if lv.IsDegraded != (lv.Name != "plain") || (getBdev(t, c, "s/"+lv.Name) == nil) != lv.IsDegraded {
			t.Errorf("%+v", lv)
		}
	}
	// Listed in the order they were made, though each snapshot opened
	// before its clones.
	if !reflect.DeepEqual(names, []string{"e", "se", "c", "sc", "plain"}) {
		t.Fatalf("%v", names)
	}
	if a := lvAllocated(t, c, "s/c"); !a.IsDegraded {
		t.Fatalf("%+v", a)
	}
	mh, md := tgt.MethodBdevLvolHydrate, tgt.MethodBdevLvolDetachParentBdev
	lvRun(t, c, []lvCase{
		{"hydrate a clone below", mh, map[string]any{"name": "s/c", "start_cluster": 1, "num_clusters": 1},
			lvErrnoCode(syscall.ENODEV), ""},
		{"detach the holder", md, map[string]any{"name": "s/se"}, lvErrnoCode(syscall.ENODEV), ""},
		{"detach a clone below", md, map[string]any{"name": "s/e"}, lvErrnoCode(syscall.ENODEV), ""},
	})
	if err := f.WriteClusters("s/c", 2); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("write to a degraded lvol: %v", err)
	}
}

func TestLvolHydrateAndDetach(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvAio(t, f, c, "src", 8*lvMiB, 4096)
	for _, b := range []string{"dk", "src"} {
		if err := c.Call(ctx, tgt.MethodBdevErrorCreate, map[string]any{"base_name": b}, nil); err != nil {
			t.Fatal(err)
		}
	}
	lvMkStore(t, c, "EE_dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	for _, n := range []string{"e", "e2", "e3"} {
		if _, err := c.BdevLvolCloneBdev(ctx, tgt.BdevLvolCloneBdevParams{Bdev: "EE_src", LvsName: "s",
			CloneName: n}); err != nil {
			t.Fatal(err)
		}
	}
	lvMk(t, c, "s", "thin", 4, true)
	lvMk(t, c, "s", "thick", 4, false)
	lvMk(t, c, "s", "base", 4, true)
	if err := f.WriteClusters("s/base", 0, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolSnapshot(ctx, "s/base", "snap"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolClone(ctx, "s/snap", "cl"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolSnapshot(ctx, "s/cl", "snap2"); err != nil {
		t.Fatal(err)
	}
	eeUUID := getBdev(t, c, "EE_src").UUID
	f.SetLvolBusy("s/e3", true)
	mh, md := tgt.MethodBdevLvolHydrate, tgt.MethodBdevLvolDetachParentBdev
	h := func(name string, start, n uint64) map[string]any {
		return map[string]any{"name": name, "start_cluster": start, "num_clusters": n}
	}
	res := lvRun(t, c, []lvCase{
		{"hydrate", mh, h("s/e", 0, 2), 0, ""},
		{"again", mh, h("s/e", 0, 2), 0, ""},
		{"clone of a snapshot", mh, h("s/base", 0, 4), 0, ""},
		{"no params", mh, map[string]any{"name": "s/e"}, lvErrnoCode(syscall.EINVAL), ""},
		{"unknown", mh, h("s/x", 0, 1), lvErrnoCode(syscall.ENODEV), ""},
		{"empty range", mh, h("s/e", 0, 0), lvErrnoCode(syscall.EINVAL), ""},
		{"past the end", mh, h("s/e", 7, 2), lvErrnoCode(syscall.EINVAL), ""},
		{"no parent", mh, h("s/thin", 0, 1), lvErrnoCode(syscall.EINVAL), ""},
		{"read-only", mh, h("s/snap2", 0, 1), lvErrnoCode(syscall.EPERM), ""},
		{"busy", mh, h("s/e3", 0, 1), lvErrnoCode(syscall.EBUSY), ""},
		{"detach guard", md, map[string]any{"name": "s/e", "parent": "00000000-0000-4000-8000-000000000000"},
			lvErrnoCode(syscall.EINVAL), ""},
		{"detach no params", md, nil, lvErrnoCode(syscall.EINVAL), ""},
		{"detach unknown", md, map[string]any{"name": "s/x"}, lvErrnoCode(syscall.ENODEV), ""},
		{"detach thick", md, map[string]any{"name": "s/thick"}, lvErrnoCode(syscall.EINVAL), ""},
		{"detach clone of a snapshot", md, map[string]any{"name": "s/cl"}, lvErrnoCode(syscall.EINVAL), ""},
		{"detach busy", md, map[string]any{"name": "s/e3"}, lvErrnoCode(syscall.EBUSY), ""},
		{"detach thin", md, map[string]any{"name": "s/thin", "parent": eeUUID}, 0, ""},
		{"detach", md, map[string]any{"name": "s/e", "parent": strings.ToUpper(eeUUID)}, 0, ""},
		{"detach again", md, map[string]any{"name": "s/e", "parent": eeUUID}, 0, ""},
		{"hydrate detached", mh, h("s/e", 0, 1), lvErrnoCode(syscall.EINVAL), ""},
	})
	var hy, again, cl tgt.Hydrate
	json.Unmarshal(res["hydrate"], &hy)
	json.Unmarshal(res["again"], &again)
	json.Unmarshal(res["clone of a snapshot"], &cl)
	if hy != (tgt.Hydrate{ClusterSize: lvMiB, StartCluster: 0, NumClusters: 2}) || again != hy {
		t.Fatalf("%+v %+v", hy, again)
	}
	// Only the clusters the snapshot holds are copied; the others read
	// zeros and stay unallocated.
	if cl != (tgt.Hydrate{ClusterSize: lvMiB, NumClusters: 4, UnallocatedClusters: 2}) {
		t.Fatalf("%+v", cl)
	}
	lv := lvLvols(t, c, "s")
	if e := lv["e"]; e.IsEsnapClone || !e.IsThinProvisioned || e.NumAllocatedClusters != 2 {
		t.Fatalf("%+v", e)
	}
	if lv["base"].NumAllocatedClusters != 2 {
		t.Fatalf("%+v", lv["base"])
	}
	if a := lvAllocated(t, c, "s/e"); a.ExternalSnapshot != nil {
		t.Fatalf("%+v", a)
	}
	// e2 and e3 still claim the source.
	if b := getBdev(t, c, "EE_src"); !b.Claimed {
		t.Fatal("claim dropped")
	}
	f.SetLvolBusy("s/e3", false)
	// A source that fails the read: the hydrate fails with -EIO, but only
	// when a cluster of its range needs a copy.
	inject := func(bdev, io string) {
		t.Helper()
		if err := c.Call(ctx, tgt.MethodBdevErrorInjectError, map[string]any{"name": bdev,
			"io_type": io, "error_type": "failure", "num": 1}, nil); err != nil {
			t.Fatal(err)
		}
	}
	lvRun(t, c, []lvCase{{"copy cluster 3", mh, h("s/e2", 3, 1), 0, ""}})
	inject("EE_src", "read")
	lvRun(t, c, []lvCase{
		{"nothing to read", mh, h("s/e2", 3, 1), 0, ""},
		{"silent source", mh, h("s/e2", 0, 1), lvErrnoCode(syscall.EIO), ""},
	})
	// A failing base: a hydrate with nothing to copy writes nothing; a
	// detach whose sync's write fails answers -EIO, and the close's write
	// lands the detach; a call again answers true.
	inject("EE_dk", "write")
	lvRun(t, c, []lvCase{
		{"nothing to write", mh, h("s/base", 0, 4), 0, ""},
		{"failing write", md, map[string]any{"name": "s/e2"}, lvErrnoCode(syscall.EIO), ""},
	})
	if lvLvols(t, c, "s")["e2"].IsEsnapClone {
		t.Fatal("not detached after the close's write")
	}
	if err := c.BdevLvolDetachParentBdev(ctx, tgt.BdevLvolDetachParentBdevParams{Name: "s/e2"}); err != nil {
		t.Fatal(err)
	}
	// The source's removal starts while e3, its last clone, holds it: the
	// hot-remove event reaches e3, which keeps its descriptor, and its
	// hydrate fails with -EIO.
	f.w.mu.Lock()
	e3 := f.lvolByName("s/e3")
	e3.esnapDesc.onRemove(f)
	f.w.mu.Unlock()
	lvRun(t, c, []lvCase{{"source being removed", mh, h("s/e3", 0, 1), lvErrnoCode(syscall.EIO), ""}})
	// The unload lets the source go; with the source gone, a load finds e3
	// degraded: neither hydrate nor detach takes it.
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "EE_src"); b.Claimed {
		t.Fatal("claim kept after the unload")
	}
	if err := c.Call(ctx, tgt.MethodBdevErrorDelete, map[string]any{"name": "EE_src"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "EE_dk"}, 0); err != nil {
		t.Fatal(err)
	}
	lvRun(t, c, []lvCase{
		{"hydrate degraded", mh, h("s/e3", 0, 1), lvErrnoCode(syscall.ENODEV), ""},
		{"detach degraded", md, map[string]any{"name": "s/e3"}, lvErrnoCode(syscall.ENODEV), ""},
	})
}

// A detach whose metadata writes fail: the fork detaches in memory first,
// then makes the sync's write and, when it fails, the close's. With both
// failed (FailStoreWrites 2) the call answers -EIO, the lvol lists no
// external snapshot and lets go of it, while the blob keeps it: an
// abandoned unload loses the detach, and the next load opens an esnap
// clone. A detach called again writes it (true), and so does a clean
// unload. A call again whose sync's write fails (FailStoreWrites 1) answers
// -EIO, and the close's write, which writes the dirty blob again, writes
// the detach: an abandoned unload keeps it. A snapshot of an lvol detached
// in memory alone takes it detached and writes the lvol's metadata: an
// abandoned unload keeps the lvol a clone of the snapshot, and neither is an
// esnap clone. A detach of a clean, detached lvol writes nothing.
func TestLvolDetachWhoseWritesFail(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvAio(t, f, c, "src", 8*lvMiB, 4096)
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	for _, n := range []string{"a", "b", "c", "d"} {
		if _, err := c.BdevLvolCloneBdev(ctx, tgt.BdevLvolCloneBdevParams{Bdev: "src", LvsName: "s",
			CloneName: n}); err != nil {
			t.Fatal(err)
		}
	}
	md := tgt.MethodBdevLvolDetachParentBdev
	dirty := func(name string) {
		t.Helper()
		if err := f.FailStoreWrites("s", 2); err != nil {
			t.Fatal(err)
		}
		lvRun(t, c, []lvCase{{"both writes fail", md, map[string]any{"name": name},
			lvErrnoCode(syscall.EIO), ""}})
		if lv := lvLvols(t, c, "s")[strings.TrimPrefix(name, "s/")]; lv.IsEsnapClone {
			t.Fatalf("%s lists an external snapshot: %+v", name, lv)
		}
		if a := lvAllocated(t, c, name); a.ExternalSnapshot != nil {
			t.Fatalf("%s: %+v", name, a)
		}
	}
	reload := func(clean bool) map[string]tgt.Lvol {
		t.Helper()
		if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s",
			Abandon: !clean}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "dk"}, 0); err != nil {
			t.Fatal(err)
		}
		return lvLvols(t, c, "s")
	}
	if err := f.FailStoreWrites("none", 1); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("a store not loaded: %v", err)
	}
	dirty("s/a")
	// a's hold on the source is gone, b's and c's stay.
	if b := getBdev(t, c, "src"); !b.Claimed {
		t.Fatal("b's claim dropped")
	}
	lvRun(t, c, []lvCase{{"a call again writes it", md, map[string]any{"name": "s/a"}, 0, ""}})
	dirty("s/c")
	if err := f.FailStoreWrites("s", 1); err != nil {
		t.Fatal(err)
	}
	lvRun(t, c, []lvCase{{"a call again whose close's write writes it", md,
		map[string]any{"name": "s/c"}, lvErrnoCode(syscall.EIO), ""}})
	dirty("s/b")
	dirty("s/d")
	if _, err := c.BdevLvolSnapshot(ctx, "s/d", "sd"); err != nil {
		t.Fatal(err)
	}
	if lv := reload(false); lv["a"].IsEsnapClone || lv["c"].IsEsnapClone ||
		!lv["b"].IsEsnapClone || lv["b"].IsDegraded || !lv["d"].IsClone ||
		lv["d"].IsEsnapClone || !lv["sd"].IsSnapshot || lv["sd"].IsEsnapClone {
		t.Fatalf("after an abandoned unload: %+v", lv)
	}
	dirty("s/b")
	if lv := reload(true); lv["b"].IsEsnapClone {
		t.Fatalf("after a clean unload: %+v", lv)
	}
	// Detached and clean: a call writes nothing, so a failing write is no
	// answer of it.
	if err := f.FailStoreWrites("s", 1); err != nil {
		t.Fatal(err)
	}
	lvRun(t, c, []lvCase{{"clean", md, map[string]any{"name": "s/b"}, 0, ""}})
	if err := f.WriteClusters("s/b", 3); tgt.ErrnoOf(err) != syscall.EIO {
		t.Fatalf("the armed write: %v", err)
	}
}

// ClusterReads: a cluster the lvol maps reads its own data, one its external
// snapshot covers or an ancestor snapshot maps reads the parent's, any other
// zeros; after the detach a cluster the lvol does not map reads zeros.
func TestLvolClusterReads(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvAio(t, f, c, "src", 8*lvMiB, 4096)
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	if _, err := c.BdevLvolCloneBdev(ctx, tgt.BdevLvolCloneBdevParams{Bdev: "src", LvsName: "s",
		CloneName: "e"}); err != nil {
		t.Fatal(err)
	}
	lvMk(t, c, "s", "base", 4, true)
	if err := f.WriteClusters("s/base", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolSnapshot(ctx, "s/base", "snap"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteClusters("s/e", 0); err != nil {
		t.Fatal(err)
	}
	reads := func(name string, want ...string) {
		t.Helper()
		for k, w := range want {
			got, err := f.ClusterReads(name, uint64(k))
			if err != nil || got != w {
				t.Errorf("%s cluster %d: %q %v, want %q", name, k, got, err, w)
			}
		}
	}
	reads("s/e", ClusterOwn, ClusterParent, ClusterParent)
	reads("s/base", ClusterZeros, ClusterParent, ClusterZeros)
	if err := c.BdevLvolDetachParentBdev(ctx, tgt.BdevLvolDetachParentBdevParams{Name: "s/e"}); err != nil {
		t.Fatal(err)
	}
	reads("s/e", ClusterOwn, ClusterZeros, ClusterZeros)
	if _, err := f.ClusterReads("s/e", 8); tgt.ErrnoOf(err) != syscall.EINVAL {
		t.Errorf("past the end: %v", err)
	}
	if _, err := f.ClusterReads("s/x", 0); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Errorf("no such lvol: %v", err)
	}
}

// TestLvolEsnapSourceRemovalWaitsForItsClone removes an external snapshot's
// bdev while a clone holds it: as in SPDK, the removal waits until the clone
// lets the bdev go, and the deleting call answers then.
func TestLvolEsnapSourceRemovalWaitsForItsClone(t *testing.T) {
	t.Skip("the fake's bdev registry completes every removal at once (see the lvol family's " +
		"doc comment); this test runs once a descriptor can hold a removal pending")
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvAio(t, f, c, "src", 8*lvMiB, 4096)
	if err := c.Call(ctx, tgt.MethodBdevErrorCreate, map[string]any{"base_name": "src"}, nil); err != nil {
		t.Fatal(err)
	}
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	if _, err := c.BdevLvolCloneBdev(ctx, tgt.BdevLvolCloneBdevParams{Bdev: "EE_src", LvsName: "s",
		CloneName: "e"}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- c.Call(ctx, tgt.MethodBdevErrorDelete, map[string]any{"name": "EE_src"}, nil)
	}()
	select {
	case err := <-done:
		t.Fatalf("the delete answered while the clone holds the bdev: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	// Being removed: not listed, not found, its hydrate fails.
	if getBdev(t, c, "EE_src") != nil {
		t.Fatal("listed while being removed")
	}
	_, err := c.BdevLvolHydrate(ctx, tgt.BdevLvolHydrateParams{Name: "s/e", NumClusters: 1}, 0)
	if tgt.ErrnoOf(err) != syscall.EIO {
		t.Fatalf("hydrate: %v", err)
	}
	// The detach lets it go: the delete answers.
	if err := c.BdevLvolDetachParentBdev(ctx, tgt.BdevLvolDetachParentBdevParams{Name: "s/e"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the delete did not answer after the detach")
	}
	if b := getBdev(t, c, "src"); b.Claimed {
		t.Fatal("the source's base is still claimed")
	}
}

func TestLvolUsedAndAllocatedClusters(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	u := lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	lvMk(t, c, "s", "lv1", 2, false)
	lvMk(t, c, "s", "lv2", 8, true)
	if err := f.WriteClusters("s/lv2", 5); err != nil {
		t.Fatal(err)
	}
	lvMk(t, c, "s", "lv3", 1, false)
	if err := c.BdevLvolDelete(ctx, "s/lv1"); err != nil {
		t.Fatal(err)
	}
	f.SetLvolBusy("s/lv3", true)
	mu, ma := tgt.MethodBdevLvolGetLvstoreUsedClusters, tgt.MethodBdevLvolGetAllocatedClusters
	res := lvRun(t, c, []lvCase{
		{"all", mu, map[string]any{"uuid": u}, 0, ""},
		{"page 1", mu, map[string]any{"lvs_name": "s", "max_ranges": 1}, 0, ""},
		{"page 2", mu, map[string]any{"lvs_name": "s", "max_ranges": 1, "start_cluster": 1}, 0, ""},
		{"from the end", mu, map[string]any{"lvs_name": "s", "start_cluster": 64}, 0, ""},
		{"cut range", mu, map[string]any{"lvs_name": "s", "start_cluster": 4}, 0, ""},
		{"no params", mu, nil, lvErrnoCode(syscall.EINVAL), ""},
		{"neither", mu, map[string]any{}, lvErrnoCode(syscall.EINVAL), ""},
		{"unknown", mu, map[string]any{"lvs_name": "x"}, lvErrnoCode(syscall.ENODEV), ""},
		{"past the end", mu, map[string]any{"lvs_name": "s", "start_cluster": 65}, lvErrnoCode(syscall.EINVAL), ""},
		{"no range", mu, map[string]any{"lvs_name": "s", "max_ranges": 0}, lvErrnoCode(syscall.EINVAL), ""},
		{"too many", mu, map[string]any{"lvs_name": "s", "max_ranges": 65537}, lvErrnoCode(syscall.EINVAL), ""},
		{"lvol", ma, map[string]any{"name": "s/lv2"}, 0, ""},
		{"lvol from 6", ma, map[string]any{"name": "s/lv2", "start_cluster": 6}, 0, ""},
		{"lvol no params", ma, nil, lvErrnoCode(syscall.EINVAL), ""},
		{"lvol unknown", ma, map[string]any{"name": "s/x"}, lvErrnoCode(syscall.ENODEV), ""},
		{"lvol busy", ma, map[string]any{"name": "s/lv3"}, lvErrnoCode(syscall.EBUSY), ""},
		{"lvol past the end", ma, map[string]any{"name": "s/lv2", "start_cluster": 9}, lvErrnoCode(syscall.EINVAL), ""},
		{"lvol no range", ma, map[string]any{"name": "s/lv2", "max_ranges": 0}, lvErrnoCode(syscall.EINVAL), ""},
	})
	var all, p1, p2, end, cut tgt.UsedClusters
	for k, v := range map[string]*tgt.UsedClusters{"all": &all, "page 1": &p1, "page 2": &p2,
		"from the end": &end, "cut range": &cut} {
		json.Unmarshal(res[k], v)
	}
	r := func(rs ...[2]uint64) []tgt.ClusterRange {
		out := []tgt.ClusterRange{}
		for _, x := range rs {
			out = append(out, tgt.ClusterRange(x))
		}
		return out
	}
	if all.UUID != u || all.Name != "s" || all.ClusterSize != lvMiB || all.NumClusters != 64 ||
		all.UsedClusters != 3 || !reflect.DeepEqual(all.Ranges, r([2]uint64{0, 1}, [2]uint64{3, 2})) ||
		all.More || all.NextCluster != 64 {
		t.Fatalf("all %+v", all)
	}
	if !reflect.DeepEqual(p1.Ranges, r([2]uint64{0, 1})) || !p1.More || p1.NextCluster != 1 ||
		!reflect.DeepEqual(p2.Ranges, r([2]uint64{3, 2})) || p2.More || p2.NextCluster != 64 {
		t.Fatalf("pages %+v %+v", p1, p2)
	}
	if len(end.Ranges) != 0 || end.More || end.NextCluster != 64 ||
		!reflect.DeepEqual(cut.Ranges, r([2]uint64{4, 1})) {
		t.Fatalf("%+v %+v", end, cut)
	}
	var lv2, from6 tgt.AllocatedClusters
	json.Unmarshal(res["lvol"], &lv2)
	json.Unmarshal(res["lvol from 6"], &from6)
	if lv2.Alias != "s/lv2" || lv2.NumClusters != 8 || lv2.AllocatedClusters != 1 ||
		!reflect.DeepEqual(lv2.Ranges, r([2]uint64{5, 1})) || lv2.ExternalSnapshot != nil ||
		len(from6.Ranges) != 0 || from6.NextCluster != 8 {
		t.Fatalf("%+v %+v", lv2, from6)
	}
	// The raw answer writes external_snapshot as null, ranges as pairs.
	raw, err := c.CallRaw(ctx, ma, map[string]any{"name": "s/lv2"})
	if err != nil || !strings.Contains(string(raw), `"external_snapshot":null`) ||
		!strings.Contains(string(raw), `"ranges":[[5,1]]`) {
		t.Fatalf("%s %v", raw, err)
	}
}

func TestLvolMetadataPages(t *testing.T) {
	f, c := lvFake(t, 500<<30)
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	if s := lvStore(t, c, "s"); s.UsedMdPages != 1 || s.TotalMdPages != 512000 {
		t.Fatalf("%+v", s)
	}
	// A thick lvol of 600 clusters: its root page and two extent pages.
	lvMk(t, c, "s", "thick", 600, false)
	if s := lvStore(t, c, "s"); s.UsedMdPages != 4 {
		t.Fatalf("%+v", s)
	}
	// A thin lvol takes an extent page at the first write in each run of
	// 512 clusters.
	lvMk(t, c, "s", "thin", 512*1000, true)
	if err := f.WriteClusters("s/thin", 0, 1, 513); err != nil {
		t.Fatal(err)
	}
	if s := lvStore(t, c, "s"); s.UsedMdPages != 7 {
		t.Fatalf("%+v", s)
	}
	// Every other extent page from the third on: 501 extent pages, and a
	// table of 1000 entries that takes a second root page.
	var cl []uint64
	for ep := uint64(2); ep < 1000; ep += 2 {
		cl = append(cl, ep*512)
	}
	if err := f.WriteClusters("s/thin", cl...); err != nil {
		t.Fatal(err)
	}
	if s := lvStore(t, c, "s"); s.UsedMdPages != 1+3+2+501 {
		t.Fatalf("%+v", s)
	}
}

func TestWriteClustersLever(t *testing.T) {
	f, c := lvFake(t, 8*lvMiB)
	ctx := context.Background()
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	lvMk(t, c, "s", "v", 16, true)
	if _, err := c.BdevLvolSnapshot(ctx, "s/v", "snap"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		lvol     string
		clusters []uint64
		want     syscall.Errno
	}{
		{"unknown", "s/x", []uint64{0}, syscall.ENODEV},
		{"read-only", "s/snap", []uint64{0}, syscall.EPERM},
		{"past the end", "s/v", []uint64{16}, syscall.EINVAL},
		{"fills the store", "s/v", []uint64{0, 1, 2, 3, 4, 5, 6}, 0},
		{"again", "s/v", []uint64{0}, 0},
		{"full", "s/v", []uint64{7, 8}, syscall.ENOSPC},
	} {
		err := f.WriteClusters(tc.lvol, tc.clusters...)
		if tgt.ErrnoOf(err) != tc.want || (tc.want == 0) != (err == nil) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if s := lvStore(t, c, "s"); s.FreeClusters != 0 {
		t.Fatalf("%+v", s)
	}
	if err := f.SetLvolBusy("s/x", true); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("busy unknown: %v", err)
	}
	// Three md pages: the super blob's, the lvol's root and one extent
	// page; a write that needs a second extent page fails while clusters
	// are free.
	lvAio(t, f, c, "dk2", 64*lvMiB, 4096)
	lvMkStore(t, c, "dk2", "few", tgt.BdevLvolCreateLvstoreParams{NumMdPagesPerClusterRatio: 5})
	lvMk(t, c, "few", "big", 1024, true)
	if err := f.WriteClusters("few/big", 0, 1); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteClusters("few/big", 512); tgt.ErrnoOf(err) != syscall.ENOSPC {
		t.Fatalf("no md page: %v", err)
	}
	if s := lvStore(t, c, "few"); s.UsedMdPages != 3 || s.FreeClusters != 61 {
		t.Fatalf("%+v", s)
	}
	f.Stop(true)
	if err := f.WriteClusters("s/v", 0); err != ErrDown {
		t.Fatalf("stopped: %v", err)
	}
}

// TestLvolNewExtentTableEntryNeedsARootPage writes a thin lvol until its
// extent table fills its root page, in a store with one metadata page left:
// the write that needs an extent page and a second root page fails with
// ENOSPC and maps nothing.
func TestLvolNewExtentTableEntryNeedsARootPage(t *testing.T) {
	f, c := lvFake(t, 500*lvMiB)
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{NumMdPagesPerClusterRatio: 50})
	// 600 extent-table slots. Writing the second of every two of the first
	// 494 slots leaves 247 extent pages and a table of 495 entries (247
	// pages and 248 runs of empty slots between them): its root page is
	// full.
	lvMk(t, c, "s", "t", 600*512, true)
	var cl []uint64
	for ep := uint64(1); ep < 494; ep += 2 {
		cl = append(cl, ep*512)
	}
	if err := f.WriteClusters("s/t", cl...); err != nil {
		t.Fatal(err)
	}
	before := lvStore(t, c, "s")
	if before.TotalMdPages != 250 || before.UsedMdPages != 1+1+247 {
		t.Fatalf("%+v", before)
	}
	if err := f.WriteClusters("s/t", 495*512); tgt.ErrnoOf(err) != syscall.ENOSPC {
		t.Fatalf("a second root page: %v", err)
	}
	if after := lvStore(t, c, "s"); after != before || lvLvols(t, c, "s")["t"].NumAllocatedClusters != 247 {
		t.Fatalf("%+v", after)
	}
	// A cluster of an extent page the lvol has takes no metadata page.
	if err := f.WriteClusters("s/t", 512+1); err != nil {
		t.Fatal(err)
	}
	if after := lvStore(t, c, "s"); after.UsedMdPages != before.UsedMdPages {
		t.Fatalf("%+v", after)
	}
}

// TestLvolDeletedLvolLeavesItsContent deletes lvols and makes thick ones
// over their clusters: one whose clear method is none leaves its content
// (a superblock, as a DN's side holds it) to the lvol made over its first
// cluster; one cleared, or a cluster a write took first, leaves nothing.
func TestLvolDeletedLvolLeavesItsContent(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{ClearMethod: tgt.ClearMethodNone})
	mk := func(name string, thin bool, clear string) {
		t.Helper()
		if _, err := c.BdevLvolCreate(ctx, tgt.BdevLvolCreateParams{LvolName: name, SizeInMib: 2,
			ThinProvision: thin, LvsName: "s", ClearMethod: clear}); err != nil {
			t.Fatal(err)
		}
	}
	medium := func(name string) *Medium {
		t.Helper()
		f.w.mu.Lock()
		defer f.w.mu.Unlock()
		m, err := f.mediumOf(name, ioWrite)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	del := func(name string) {
		t.Helper()
		if err := c.BdevLvolDelete(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	mk("a", false, tgt.ClearMethodNone)
	medium("s/a").Put("sb", "a's")
	first := lvUsed(t, c, "s")
	del("s/a")
	mk("b", false, tgt.ClearMethodNone)
	if got := medium("s/b").Get("sb"); got != "a's" || !reflect.DeepEqual(lvUsed(t, c, "s"), first) {
		t.Fatalf("%v %v", got, lvUsed(t, c, "s"))
	}
	// The content stays on the disk: a restart and a load find it again.
	medium("s/b").Put("sb", "b's")
	del("s/b")
	if err := f.Restart(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "dk", Filename: "/dk"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "dk"}, 0); err != nil {
		t.Fatal(err)
	}
	mk("c", false, "")
	if got := medium("s/c").Get("sb"); got != "b's" {
		t.Fatalf("after a restart: %v", got)
	}
	// Cleared (the lvol's default is unmap): nothing is left.
	del("s/c")
	mk("d", false, tgt.ClearMethodNone)
	if got := medium("s/d").Get("sb"); got != nil {
		t.Fatalf("after an unmap: %v", got)
	}
	// A thin lvol's write takes the cluster first: nothing is left either.
	medium("s/d").Put("sb", "d's")
	del("s/d")
	mk("t", true, "")
	if err := f.WriteClusters("s/t", 0); err != nil {
		t.Fatal(err)
	}
	del("s/t")
	mk("e", false, tgt.ClearMethodNone)
	if got := medium("s/e").Get("sb"); got != nil || !reflect.DeepEqual(lvUsed(t, c, "s"), first) {
		t.Fatalf("after a write: %v %v", got, lvUsed(t, c, "s"))
	}
}

// TestLvolStoreCreateCutShort plants what a store's create cut short before
// its last write leaves (no super blob uuid, no name) on a disk, across a
// restart: every load answers EILSEQ, lists no store and leaves the disk
// unclaimed and the image as it was; a create over it succeeds, and that
// store loads again after an unload. The lever on a bdev that is not there
// answers ENODEV.
func TestLvolStoreCreateCutShort(t *testing.T) {
	f, c := startFake(t, Options{Role: RoleDN})
	ctx := context.Background()
	disk := f.Media().AddFile("/dk", 64*lvMiB, 4096)
	aio := func() {
		t.Helper()
		if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "dk", Filename: "/dk"}); err != nil {
			t.Fatal(err)
		}
	}
	aio()
	if err := f.PlantCutShortStore("nosuch"); !tgt.IsErrno(err, syscall.ENODEV) {
		t.Fatalf("the lever on no bdev: %v", err)
	}
	if err := f.PlantCutShortStore("dk"); err != nil {
		t.Fatal(err)
	}
	if err := f.Restart(); err != nil {
		t.Fatal(err)
	}
	aio()
	m := tgt.MethodBdevLvolLoadLvstore
	lvRun(t, c, []lvCase{
		{"cut short", m, map[string]any{"bdev_name": "dk"}, lvErrnoCode(syscall.EILSEQ), ""},
		{"cut short again", m, map[string]any{"bdev_name": "dk"}, lvErrnoCode(syscall.EILSEQ), ""},
	})
	if all, err := c.BdevLvolGetLvstores(ctx, tgt.LvstoreRef{}); err != nil || len(all) != 0 {
		t.Fatalf("stores after a refused load: %+v %v", all, err)
	}
	if b := getBdev(t, c, "dk"); b == nil || b.Claimed {
		t.Fatalf("the disk after a refused load: %+v", b)
	}
	if st, ok := f.StoreOn(disk.Medium()); !ok || st.Name != "" || st.UUID != "" || st.Clean {
		t.Fatalf("the image after a refused load: %+v %v", st, ok)
	}
	u := lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{ClearMethod: tgt.ClearMethodNone})
	lvMk(t, c, "s", "thin", 4, true)
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	r, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "dk"}, 0)
	if err != nil || r.UUID != u || r.Name != "s" || r.LvolsFound != 1 {
		t.Fatalf("the store made over it: %+v %v", r, err)
	}
}

// TestLvolStorePersistsThroughItsStack makes a DN's store on an adapter
// over a disk and a store on an lvol of it, as a CN's store on its legs:
// both outlive a crash, and load again over the same stack.
func TestLvolStorePersistsThroughItsStack(t *testing.T) {
	f, c := startFake(t, Options{Role: RoleDN})
	ctx := context.Background()
	disk := f.Media().AddFile("/dk", 256*lvMiB, 512)
	stack := func() {
		t.Helper()
		if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "dk", Filename: "/dk"}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.DnvBlk4kCreate(ctx, tgt.DnvBlk4kCreateParams{Name: "da", Base: "dk"}); err != nil {
			t.Fatal(err)
		}
	}
	stack()
	du := lvMkStore(t, c, "da", "dn", tgt.BdevLvolCreateLvstoreParams{NumMdPagesPerClusterRatio: 10})
	side := lvMk(t, c, "dn", "side", 64, false)
	// A module's metadata written through the side lands on its blob.
	f.w.mu.Lock()
	sm, err := f.mediumOf("dn/side", ioWrite)
	f.w.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	sm.Put("probe", "kept")
	cu := lvMkStore(t, c, "dn/side", "cn", tgt.BdevLvolCreateLvstoreParams{MdSize: 4 * lvMiB})
	vol := lvMk(t, c, "cn", "c3-1", 16, true)
	if err := f.WriteClusters("cn/c3-1", 3, 4); err != nil {
		t.Fatal(err)
	}
	if st, ok := f.StoreOn(disk.Medium()); !ok || st.UUID != du || st.Clean {
		t.Fatalf("%+v %v", st, ok)
	}
	if err := f.Restart(); err != nil {
		t.Fatal(err)
	}
	if all, err := c.BdevLvolGetLvstores(ctx, tgt.LvstoreRef{}); err != nil || len(all) != 0 {
		t.Fatalf("%+v %v", all, err)
	}
	stack()
	r, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "da"}, 0)
	if err != nil || r.UUID != du || r.LvolsFound != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	if b := getBdev(t, c, "dn/side"); b == nil || b.Name != side {
		t.Fatalf("%+v", b)
	}
	f.w.mu.Lock()
	sm2, err := f.mediumOf("dn/side", ioRead)
	f.w.mu.Unlock()
	if err != nil || sm2.Get("probe") != "kept" {
		t.Fatalf("%v %v", sm2, err)
	}
	r, err = c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: side}, 0)
	if err != nil || r.UUID != cu || r.BaseBdev != side {
		t.Fatalf("%+v %v", r, err)
	}
	if a := lvAllocated(t, c, vol); !reflect.DeepEqual(a.Ranges, []tgt.ClusterRange{{3, 2}}) {
		t.Fatalf("%+v", a)
	}
	// A clean stop unloads the stores cleanly, from the top.
	f.Stop(true)
	if st, _ := f.StoreOn(disk.Medium()); !st.Clean {
		t.Fatal("not clean after a clean stop")
	}
	if st, _ := f.StoreOn(sm); !st.Clean || st.Name != "cn" {
		t.Fatalf("%+v", st)
	}
	if err := f.Boot(); err != nil {
		t.Fatal(err)
	}
	stack()
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "da"}, 0); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.StoreOn(disk.Medium()); st.Clean {
		t.Fatal("clean while loaded")
	}
}

// TestLvolBaseHotRemoveUnloadsTheStore removes a store's base: the store is
// unloaded as an unload does, and its clean state is written while the base
// being removed still takes the write.
func TestLvolBaseHotRemoveUnloadsTheStore(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	mkEE := func() {
		t.Helper()
		if err := c.Call(ctx, tgt.MethodBdevErrorCreate, map[string]any{"base_name": "dk"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	rmEE := func() {
		t.Helper()
		if err := c.Call(ctx, tgt.MethodBdevErrorDelete, map[string]any{"name": "EE_dk"}, nil); err != nil {
			t.Fatal(err)
		}
		if all, _ := c.BdevLvolGetLvstores(ctx, tgt.LvstoreRef{}); len(all) != 0 || getBdev(t, c, "s/v") != nil {
			t.Fatalf("%+v", all)
		}
		if b := getBdev(t, c, "dk"); b.Claimed {
			t.Fatal("the base's base is still claimed")
		}
	}
	disk := f.Media().File("/dk").Medium()
	mkEE()
	lvMkStore(t, c, "EE_dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	lvMk(t, c, "s", "v", 4, true)
	rmEE()
	if st, ok := f.StoreOn(disk); !ok || !st.Clean || !reflect.DeepEqual(st.Lvols, []string{"v"}) {
		t.Fatalf("%+v %v", st, ok)
	}
	// A base that fails the write: the store is unloaded dirty.
	mkEE()
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "EE_dk"}, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, tgt.MethodBdevErrorInjectError, map[string]any{"name": "EE_dk",
		"io_type": "write", "error_type": "failure", "num": 1}, nil); err != nil {
		t.Fatal(err)
	}
	rmEE()
	if st, ok := f.StoreOn(disk); !ok || st.Clean {
		t.Fatalf("%+v %v", st, ok)
	}
	// A store abandoned by an unload that a busy lvol held off is left
	// dirty, as its unload leaves it.
	mkEE()
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "EE_dk"}, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.SetLvolBusy("s/v", true); err != nil {
		t.Fatal(err)
	}
	err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s", Abandon: true})
	if tgt.ErrnoOf(err) != syscall.EBUSY {
		t.Fatalf("busy abandon: %v", err)
	}
	rmEE()
	if st, ok := f.StoreOn(disk); !ok || st.Clean {
		t.Fatalf("%+v %v", st, ok)
	}
}

func TestLvolSetOptionsWhileAStoreExists(t *testing.T) {
	_, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	on := tgt.BdevLvolSetOptionsParams{ZeroOnAllocate: tgt.Ptr(true)}
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	if err := c.BdevLvolSetOptions(ctx, on); tgt.ErrnoOf(err) != syscall.EBUSY {
		t.Fatalf("with a store: %v", err)
	}
	if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevLvolSetOptions(ctx, on); err != nil {
		t.Fatal(err)
	}
}

func TestLvolReadsAreNotMutations(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	lvMk(t, c, "s", "v", 4, true)
	f.ResetCalls()
	lvStore(t, c, "s")
	lvLvols(t, c, "s")
	lvUsed(t, c, "s")
	lvAllocated(t, c, "s/v")
	if _, err := c.BdevLvolHydrate(ctx, tgt.BdevLvolHydrateParams{Name: "s/v", NumClusters: 1}, 0); err == nil {
		t.Fatal("hydrate of a thin lvol without a parent")
	}
	if m := Methods(f.Mutations()); !reflect.DeepEqual(m, []string{tgt.MethodBdevLvolHydrate}) {
		t.Fatalf("%v", m)
	}
}

func TestLvBitsRanges(t *testing.T) {
	b := newLvBits(200)
	for _, i := range []uint64{0, 1, 63, 64, 65, 130, 199} {
		b.set(i, true)
	}
	r, next, more := lvRanges(b, 0, 10)
	want := [][2]uint64{{0, 2}, {63, 3}, {130, 1}, {199, 1}}
	if !reflect.DeepEqual(r, want) || next != 200 || more || b.count() != 7 {
		t.Fatalf("%v %d %v", r, next, more)
	}
	r, next, more = lvRanges(b, 64, 2)
	if !reflect.DeepEqual(r, [][2]uint64{{64, 2}, {130, 1}}) || next != 131 || !more {
		t.Fatalf("%v %d %v", r, next, more)
	}
	if c, ok := b.first(63, false); !ok || c != 66 {
		t.Fatalf("%d %v", c, ok)
	}
	b.resize(130)
	if b.count() != 5 || b.get(130) {
		t.Fatalf("%d", b.count())
	}
	b.resize(300)
	if b.get(199) || b.count() != 5 {
		t.Fatal("bits kept past a shrink")
	}
}

// lvHydrateAsync sends a hydrate of [start, start+n) of lvol name on a
// client of its own and answers the channel its answer comes on.
func lvHydrateAsync(t *testing.T, f *Fake, name string, start, n uint64) <-chan error {
	t.Helper()
	c := tgt.New(f.Socket(), tgt.Options{Timeout: 10 * time.Second})
	t.Cleanup(func() { c.Close() })
	out := make(chan error, 1)
	go func() {
		h, err := c.BdevLvolHydrate(context.Background(), tgt.BdevLvolHydrateParams{Name: name,
			StartCluster: start, NumClusters: n}, 0)
		if err == nil && h.UnallocatedClusters != 0 {
			err = fmt.Errorf("unallocated clusters %d", h.UnallocatedClusters)
		}
		out <- err
	}()
	return out
}

// lvBusyNow fails the test unless lvol name of store lvs is busy: the reading
// of its allocated clusters and its store's unload answer EBUSY, its delete
// EBUSY as -32603 text.
func lvBusyNow(t *testing.T, c *tgt.Client, lvs, name string) {
	t.Helper()
	lvRun(t, c, []lvCase{
		{"allocated clusters", tgt.MethodBdevLvolGetAllocatedClusters, map[string]any{"name": name},
			lvErrnoCode(syscall.EBUSY), ""},
		{"delete", tgt.MethodBdevLvolDelete, map[string]any{"name": name}, codeInternalError,
			strerror(syscall.EBUSY)},
		{"unload", tgt.MethodBdevLvolUnloadLvstore, map[string]any{"lvs_name": lvs},
			lvErrnoCode(syscall.EBUSY), ""},
	})
}

// A hydrate that a fault holds or delays runs in dnv_tgt from its receipt:
// its lvol is busy (lvBusyNow) until the call is applied, and free once it
// was. The busy mark of SetLvolBusy is its own: a held call that ends
// leaves it.
func TestLvolHydrateInFlightIsBusy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ft    Fault
		lever bool
	}{
		{"held", Fault{Hold: NewHold()}, false},
		{"delayed", Fault{Delay: time.Second}, false},
		{"held beside the lever", Fault{Hold: NewHold()}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := lvFake(t, 64*lvMiB)
			ctx := context.Background()
			lvAio(t, f, c, "src", 8*lvMiB, 4096)
			lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
			if _, err := c.BdevLvolCloneBdev(ctx, tgt.BdevLvolCloneBdevParams{Bdev: "src",
				LvsName: "s", CloneName: "e"}); err != nil {
				t.Fatal(err)
			}
			ft := tc.ft
			ft.Method, ft.Times = tgt.MethodBdevLvolHydrate, 1
			f.AddFault(ft)
			if ft.Hold != nil {
				t.Cleanup(ft.Hold.Release)
			}
			done := lvHydrateAsync(t, f, "s/e", 0, 2)
			if ft.Hold != nil {
				<-ft.Hold.Reached()
			} else {
				for len(lvCallsOf(f, tgt.MethodBdevLvolHydrate)) == 0 {
					time.Sleep(time.Millisecond)
				}
			}
			if tc.lever {
				if err := f.SetLvolBusy("s/e", true); err != nil {
					t.Fatal(err)
				}
			}
			lvBusyNow(t, c, "s", "s/e")
			if ft.Hold != nil {
				ft.Hold.Release()
			}
			if tc.lever {
				// The lever's mark refuses the held call once it applies.
				if err := <-done; tgt.ErrnoOf(err) != syscall.EBUSY {
					t.Fatalf("hydrate under the lever: %v", err)
				}
				lvBusyNow(t, c, "s", "s/e")
				if err := f.SetLvolBusy("s/e", false); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if a := lvAllocated(t, c, "s/e"); a.AllocatedClusters != 2 {
				t.Fatalf("%+v", a)
			}
		})
	}
}

// lvEventually waits, for at most bound, until cond holds.
func lvEventually(t *testing.T, what string, bound time.Duration, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(bound); !cond(); time.Sleep(time.Millisecond) {
		if !time.Now().Before(end) {
			t.Fatalf("%s: not within %v", what, bound)
		}
	}
}

// lvWaitBusy waits, for at most bound, until a call runs on lvol name: the
// lvol is busy, as a call that the fake received may not be yet.
func lvWaitBusy(t *testing.T, f *Fake, name string, bound time.Duration) {
	t.Helper()
	lvEventually(t, name+" busy", bound, func() bool {
		f.w.mu.Lock()
		defer f.w.mu.Unlock()
		l := f.lvolByName(name)
		return l != nil && l.busy()
	})
}

// lvSlowClone is a fake of 64 MiB with a store s on dk and an esnap clone
// s/e over src-slow (lvSlowCloneOn).
func lvSlowClone(t *testing.T, lat time.Duration) (*Fake, *tgt.Client) {
	t.Helper()
	f, c := lvFake(t, 64*lvMiB)
	lvSlowCloneOn(t, f, c, lat, "dk", tgt.BdevLvolCreateLvstoreParams{})
	return f, c
}

// lvSlowCloneOn makes src-slow, a delay bdev whose reads of the 8 MiB aio
// bdev src take lat, a store s on bdev base with p's settings, and an esnap
// clone s/e over src-slow.
func lvSlowCloneOn(t *testing.T, f *Fake, c *tgt.Client, lat time.Duration, base string,
	p tgt.BdevLvolCreateLvstoreParams) {
	t.Helper()
	ctx := context.Background()
	lvAio(t, f, c, "src", 8*lvMiB, 4096)
	if _, err := c.BdevDelayCreate(ctx, tgt.BdevDelayCreateParams{Name: "src-slow",
		BaseBdevName: "src", AvgReadLatency: uint64(lat / time.Microsecond),
		P99ReadLatency: uint64(lat / time.Microsecond)}); err != nil {
		t.Fatal(err)
	}
	lvMkStore(t, c, base, "s", p)
	if _, err := c.BdevLvolCloneBdev(ctx, tgt.BdevLvolCloneBdevParams{Bdev: "src-slow",
		LvsName: "s", CloneName: "e"}); err != nil {
		t.Fatal(err)
	}
}

// lvCopyState reads, in one hold of the fake's lock, whether lvol name is
// busy, and its store's free clusters and metadata pages in use.
func lvCopyState(t *testing.T, f *Fake, name string) (busy bool, free, mdUsed uint64) {
	t.Helper()
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	l := f.lvolByName(name)
	if l == nil {
		t.Fatalf("no lvol %s", name)
	}
	return l.busy(), l.s.img.freeClusters(), l.s.img.usedMdPages()
}

// lvSourceReads is the number of reads bdev completed.
func lvSourceReads(t *testing.T, c *tgt.Client, bdev string) uint64 {
	t.Helper()
	st, err := c.BdevGetIostat(context.Background(), bdev)
	if err != nil || len(st.Bdevs) != 1 {
		t.Fatalf("%+v %v", st, err)
	}
	return st.Bdevs[0].NumReadOps
}

// lvCallsOf are the calls of method the fake received.
func lvCallsOf(f *Fake, method string) []Call {
	var out []Call
	for _, cl := range f.Calls() {
		if cl.Method == method {
			out = append(out, cl)
		}
	}
	return out
}

// A hydrate whose external snapshot reads at once counts one read on the
// snapshot's bdev per cluster it copies from it: none for a range with
// nothing to copy, and none for a cluster an ancestor snapshot of the store
// maps, although the chain ends in the external snapshot.
func TestLvolHydrateCountsTheSourcesReads(t *testing.T) {
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	lvAio(t, f, c, "src", 8*lvMiB, 4096)
	lvMkStore(t, c, "dk", "s", tgt.BdevLvolCreateLvstoreParams{})
	for _, n := range []string{"e", "e2"} {
		if _, err := c.BdevLvolCloneBdev(ctx, tgt.BdevLvolCloneBdevParams{Bdev: "src",
			LvsName: "s", CloneName: n}); err != nil {
			t.Fatal(err)
		}
	}
	// e2 becomes a clone of snap, which maps cluster 0 and holds the
	// external snapshot.
	if err := f.WriteClusters("s/e2", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolSnapshot(ctx, "s/e2", "snap"); err != nil {
		t.Fatal(err)
	}
	hydrate := func(name string, n uint64) {
		t.Helper()
		if _, err := c.BdevLvolHydrate(ctx, tgt.BdevLvolHydrateParams{Name: name,
			NumClusters: n}, 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, st := range []struct {
		name  string
		lvol  string
		n     uint64
		reads uint64
	}{
		{"before any hydrate", "", 0, 0},
		{"two clusters copied", "s/e", 2, 2},
		{"nothing to copy", "s/e", 2, 2},
		{"one cluster from the ancestor snapshot", "s/e2", 3, 4},
	} {
		if st.lvol != "" {
			hydrate(st.lvol, st.n)
		}
		if n := lvSourceReads(t, c, "src"); n != st.reads {
			t.Fatalf("%s: %d reads of src, want %d", st.name, n, st.reads)
		}
	}
	if a := lvAllocated(t, c, "s/e2"); a.AllocatedClusters != 3 {
		t.Fatalf("%+v", a)
	}
}

// A hydrate whose external snapshot reads through a delay bdev lasts the
// delay's read latency per cluster it copies, its lvol busy meanwhile; each
// cluster copied counts one read on every bdev of the snapshot's stack, and
// a range with nothing to copy answers at once, reading nothing.
func TestLvolHydrateOverASlowSource(t *testing.T) {
	const lat = 100 * time.Millisecond
	f, c := lvSlowClone(t, lat)
	start := time.Now()
	done := lvHydrateAsync(t, f, "s/e", 0, 4)
	lvWaitBusy(t, f, "s/e", 2*lat)
	lvBusyNow(t, c, "s", "s/e")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < 4*lat {
		t.Fatalf("the hydrate of 4 clusters took %v, want at least %v", took, 4*lat)
	}
	if a := lvAllocated(t, c, "s/e"); a.AllocatedClusters != 4 {
		t.Fatalf("%+v", a)
	}
	for _, b := range []string{"src-slow", "src"} {
		if n := lvSourceReads(t, c, b); n != 4 {
			t.Errorf("%s: %d reads, want 4", b, n)
		}
	}
	start = time.Now()
	if err := <-lvHydrateAsync(t, f, "s/e", 0, 4); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= lat {
		t.Errorf("a hydrate with nothing to copy took %v", took)
	}
	if n := lvSourceReads(t, c, "src-slow"); n != 4 {
		t.Errorf("%d reads after a hydrate with nothing to copy, want 4", n)
	}
}

// A write that maps a cluster while a slow hydrate runs keeps its mapping,
// and the store's clusters in use stay the lvol's mapped ones, as the
// fork's walk and its conditional insert keep them. A cluster that the
// write maps before the walk reaches it gets no copy: no read and no
// latency. One that it maps while that cluster's copy runs still costs the
// copy's read, and the copy maps nothing.
func TestLvolHydrateOverASlowSourceBesideAWrite(t *testing.T) {
	const lat = 200 * time.Millisecond
	for _, tc := range []struct {
		name string
		// n is the range's length from cluster 0; clusters are the ones
		// written while the copy of cluster 1 runs.
		n        uint64
		clusters []uint64
		// reads are the source's reads the hydrate counts; least is the
		// least it lasts, most (when not 0) a bound well above the most.
		reads       uint64
		least, most time.Duration
	}{
		{"before the walk reaches the cluster", 4, []uint64{2}, 3, 3 * lat, 0},
		{"while the cluster's copy runs", 4, []uint64{1}, 4, 4 * lat, 0},
		// Clusters 0, 1 and 7 are copied, 2 to 6 passed at once: about
		// 3 latencies, where a wait per cluster would take 8.
		{"before the walk reaches five clusters", 8, []uint64{2, 3, 4, 5, 6}, 3, 3 * lat, 5 * lat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := lvSlowClone(t, lat)
			free := lvStore(t, c, "s").FreeClusters
			start := time.Now()
			done := lvHydrateAsync(t, f, "s/e", 0, tc.n)
			// The walk reaches cluster 1 as the copy of cluster 0 ends,
			// which counts the first read.
			lvEventually(t, "the copy of cluster 0", 4*lat, func() bool {
				return lvSourceReads(t, c, "src-slow") > 0
			})
			if err := f.WriteClusters("s/e", tc.clusters...); err != nil {
				t.Fatal(err)
			}
			if n := lvSourceReads(t, c, "src-slow"); n != 1 {
				t.Fatalf("%d reads once the write landed: it came after the copy of cluster 1", n)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			took := time.Since(start)
			if took < tc.least {
				t.Errorf("the hydrate took %v, want at least %v", took, tc.least)
			}
			if tc.most != 0 && took >= tc.most {
				t.Errorf("the hydrate took %v, want less than %v: a cluster written "+
					"before the walk reached it waited", took, tc.most)
			}
			a := lvAllocated(t, c, "s/e")
			if a.AllocatedClusters != tc.n {
				t.Fatalf("%+v", a)
			}
			if used := free - lvStore(t, c, "s").FreeClusters; used != a.AllocatedClusters {
				t.Errorf("the store uses %d clusters, the lvol maps %d", used, a.AllocatedClusters)
			}
			for _, b := range []string{"src-slow", "src"} {
				if n := lvSourceReads(t, c, b); n != tc.reads {
					t.Errorf("%s: %d reads, want %d", b, n, tc.reads)
				}
			}
		})
	}
}

// A slow hydrate of a clone whose chain ends in the external snapshot
// copies a cluster that an ancestor snapshot maps as soon as its walk
// reaches it, as the fork reads that cluster from the store's own base,
// past the delay bdev: only the copies from the external snapshot last its
// latency and count its reads.
func TestLvolHydrateOverASlowSourceThroughASnapshot(t *testing.T) {
	const lat = 200 * time.Millisecond
	f, c := lvSlowClone(t, lat)
	// s/e becomes a clone of snap, which maps clusters 1 to 6 and holds
	// the external snapshot.
	if err := f.WriteClusters("s/e", 1, 2, 3, 4, 5, 6); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolSnapshot(context.Background(), "s/e", "snap"); err != nil {
		t.Fatal(err)
	}
	for i := range uint64(8) {
		if got, err := f.ClusterReads("s/e", i); err != nil || got != ClusterParent {
			t.Fatalf("cluster %d reads %q (%v) before the hydrate", i, got, err)
		}
	}
	if n := lvSourceReads(t, c, "src-slow"); n != 0 {
		t.Fatalf("%d reads before the hydrate", n)
	}
	start := time.Now()
	done := lvHydrateAsync(t, f, "s/e", 0, 8)
	lvEventually(t, "the copy of cluster 0", 4*lat, func() bool {
		got, err := f.ClusterReads("s/e", 0)
		return err == nil && got == ClusterOwn
	})
	for i := uint64(1); i <= 6; i++ {
		if got, err := f.ClusterReads("s/e", i); err != nil || got != ClusterOwn {
			t.Fatalf("cluster %d reads %q (%v) once cluster 0 is copied: its copy waited", i, got, err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Clusters 0 and 7 are copied from the external snapshot: about 2
	// latencies, where a wait per cluster would take 8.
	took := time.Since(start)
	if took < 2*lat {
		t.Errorf("the hydrate took %v, want at least %v", took, 2*lat)
	}
	if took >= 5*lat {
		t.Errorf("the hydrate took %v, want less than %v: a copy from the snapshot waited", took, 5*lat)
	}
	if a := lvAllocated(t, c, "s/e"); a.AllocatedClusters != 8 {
		t.Fatalf("%+v", a)
	}
	for _, b := range []string{"src-slow", "src"} {
		if n := lvSourceReads(t, c, b); n != 2 {
			t.Errorf("%s: %d reads, want 2", b, n)
		}
	}
}

// A slow hydrate's copy takes its store cluster, and the metadata page of
// its extent page, before it reads, as the fork's does: both are in use
// while the copy runs. A copy that finds no free cluster fails the call
// with ENOSPC there, with no read, and the clusters copied before stay; a
// copy whose read fails gives its cluster and its page back.
func TestLvolHydrateOverASlowSourceTakesItsClusterFirst(t *testing.T) {
	const lat = 200 * time.Millisecond
	for _, tc := range []struct {
		name string
		// full leaves the store one free cluster; failRead fails the
		// external snapshot's first read.
		full, failRead bool
		errno          syscall.Errno
		// reads are the source's reads the hydrate counts, mapped the
		// clusters it maps, mdPages the metadata pages they take.
		reads, mapped, mdPages uint64
	}{
		{"into a store with one free cluster", true, false, syscall.ENOSPC, 1, 1, 1},
		{"with a read that fails", false, true, syscall.EIO, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := lvSlowClone(t, lat)
			if tc.full {
				if _, err := c.BdevLvolCreate(context.Background(), tgt.BdevLvolCreateParams{
					LvolName: "fill", SizeInMib: lvStore(t, c, "s").FreeClusters - 1,
					LvsName: "s"}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.failRead {
				if err := f.FailBdevReads("src-slow", 1); err != nil {
					t.Fatal(err)
				}
			}
			st := lvStore(t, c, "s")
			free, md := st.FreeClusters, st.UsedMdPages
			if tc.full && free != 1 {
				t.Fatalf("%d free clusters, want 1", free)
			}
			done := lvHydrateAsync(t, f, "s/e", 0, 4)
			lvWaitBusy(t, f, "s/e", 2*lat)
			// The call ends in the hold of the lock in which the copy of
			// cluster 0 ends, whether its read fails or the next copy finds
			// no free cluster: the lvol still busy, that copy still runs.
			busy, freeNow, mdNow := lvCopyState(t, f, "s/e")
			if !busy {
				t.Fatal("the copy of cluster 0 had ended when the store was read")
			}
			if inUse := free - freeNow; inUse != 1 {
				t.Errorf("%d clusters in use while the copy of cluster 0 runs, want 1", inUse)
			}
			if held := int64(mdNow) - int64(md); held != 1 {
				t.Errorf("%d metadata pages in use while the copy of cluster 0 runs, want 1", held)
			}
			if err := <-done; tgt.ErrnoOf(err) != tc.errno {
				t.Fatalf("hydrate: %v, want %v", err, tc.errno)
			}
			if a := lvAllocated(t, c, "s/e"); a.AllocatedClusters != tc.mapped {
				t.Fatalf("%+v", a)
			}
			st = lvStore(t, c, "s")
			if used := free - st.FreeClusters; used != tc.mapped {
				t.Errorf("the store uses %d clusters, the lvol maps %d", used, tc.mapped)
			}
			if used := int64(st.UsedMdPages) - int64(md); used != int64(tc.mdPages) {
				t.Errorf("the store uses %d metadata pages more, want %d", used, tc.mdPages)
			}
			for _, b := range []string{"src-slow", "src"} {
				if n := lvSourceReads(t, c, b); n != tc.reads {
					t.Errorf("%s: %d reads, want %d", b, n, tc.reads)
				}
			}
		})
	}
}

// A write that needs the store's last metadata page while a slow hydrate's
// copy runs fails with ENOSPC: the copy took that page with its store
// cluster, as the fork's bs_allocate_cluster claims it, and the hydrate
// maps every cluster of its range.
func TestLvolHydrateOverASlowSourceTakesItsMetadataPageFirst(t *testing.T) {
	const lat = 200 * time.Millisecond
	f, c := lvFake(t, 64*lvMiB)
	// 4 metadata pages: the super blob's, s/e's, t's and one left.
	lvSlowCloneOn(t, f, c, lat, "dk", tgt.BdevLvolCreateLvstoreParams{NumMdPagesPerClusterRatio: 7})
	lvMk(t, c, "s", "t", 4, true)
	st := lvStore(t, c, "s")
	if left := st.TotalMdPages - st.UsedMdPages; left != 1 {
		t.Fatalf("%d metadata pages left, want 1", left)
	}
	done := lvHydrateAsync(t, f, "s/e", 0, 4)
	lvWaitBusy(t, f, "s/e", 2*lat)
	werr := f.WriteClusters("s/t", 0)
	// A copy's read counts as the copy ends: no read yet, the write came
	// while the copy of cluster 0 ran.
	if n := lvSourceReads(t, c, "src-slow"); n != 0 {
		t.Fatalf("%d reads once the write landed: it came after the copy of cluster 0", n)
	}
	if tgt.ErrnoOf(werr) != syscall.ENOSPC {
		t.Errorf("the write: %v, want ENOSPC", werr)
	}
	if err := <-done; err != nil {
		t.Fatalf("hydrate: %v", err)
	}
	if a := lvAllocated(t, c, "s/e"); a.AllocatedClusters != 4 {
		t.Errorf("s/e: %+v", a)
	}
	if a := lvAllocated(t, c, "s/t"); a.AllocatedClusters != 0 {
		t.Errorf("s/t: %+v", a)
	}
	got := lvStore(t, c, "s")
	if used := st.FreeClusters - got.FreeClusters; used != 4 || got.UsedMdPages != got.TotalMdPages {
		t.Errorf("the store uses %d clusters more (want 4) and %d of %d metadata pages", used,
			got.UsedMdPages, got.TotalMdPages)
	}
	for _, b := range []string{"src-slow", "src"} {
		if n := lvSourceReads(t, c, b); n != 4 {
			t.Errorf("%s: %d reads, want 4", b, n)
		}
	}
}

// A slow hydrate whose store goes while a copy runs (its base removed)
// fails with EIO and leaves the store's content to its next load: the
// store loaded again counts the clusters and the metadata pages its blobs
// map, also once a write took the cluster that the copy held.
func TestLvolHydrateOverASlowSourceWhoseStoreGoes(t *testing.T) {
	// The copy would end long after the store is loaded again.
	const lat = time.Second
	f, c := lvFake(t, 64*lvMiB)
	ctx := context.Background()
	if err := c.Call(ctx, tgt.MethodBdevErrorCreate, map[string]any{"base_name": "dk"}, nil); err != nil {
		t.Fatal(err)
	}
	lvSlowCloneOn(t, f, c, lat, "EE_dk", tgt.BdevLvolCreateLvstoreParams{})
	st := lvStore(t, c, "s")
	done := lvHydrateAsync(t, f, "s/e", 0, 4)
	lvWaitBusy(t, f, "s/e", 2*lat)
	if err := c.BdevErrorDelete(ctx, "EE_dk"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "dk"}, 0); err != nil {
		t.Fatal(err)
	}
	// The lowest free cluster: the one the copy held.
	if err := f.WriteClusters("s/e", 0); err != nil {
		t.Fatal(err)
	}
	if err := <-done; tgt.ErrnoOf(err) != syscall.EIO {
		t.Fatalf("hydrate: %v, want EIO", err)
	}
	got := lvStore(t, c, "s")
	if used := int64(st.FreeClusters) - int64(got.FreeClusters); used != 1 {
		t.Errorf("the store uses %d clusters more, want 1", used)
	}
	if used := int64(got.UsedMdPages) - int64(st.UsedMdPages); used != 1 {
		t.Errorf("the store uses %d metadata pages more, want 1", used)
	}
	if a := lvAllocated(t, c, "s/e"); a.AllocatedClusters != 1 {
		t.Errorf("%+v", a)
	}
	if n := lvSourceReads(t, c, "src-slow"); n != 0 {
		t.Errorf("%d reads of src-slow, want 0", n)
	}
}

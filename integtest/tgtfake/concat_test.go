package tgtfake

import (
	"context"
	"syscall"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// ctFake is a test fake with bdevs m0, m1, m2 of 4 MiB in 4 KiB blocks and
// no write cache (ncBdev).
func ctFake(t *testing.T) (*Fake, *tgt.Client) {
	t.Helper()
	f, c := startFake(t, Options{})
	for _, n := range []string{"m0", "m1", "m2"} {
		ncBdev(t, f, c, n, 4<<20)
	}
	return f, c
}

func TestConcatCreateAppendDelete(t *testing.T) {
	f, c := ctFake(t)
	ctx := context.Background()
	st, err := c.DnvConcatCreate(ctx, tgt.DnvConcatCreateParams{Name: "c", Members: []string{"m0", "m1"},
		Alignment: 1 << 20, UUID: "11111111-2222-4333-8444-555555555555"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Name != "c" || st.UUID != "11111111-2222-4333-8444-555555555555" || st.State != "online" ||
		st.BlockSize != 4096 || st.Size != 8<<20 || st.Alignment != 1<<20 || st.Operation != nil ||
		len(st.Members) != 2 || st.Members[1].Offset != 4<<20 || st.Members[1].Size != 4<<20 ||
		st.Members[1].State != concatPresent || st.Members[1].LastError != nil {
		t.Fatalf("%+v", st)
	}
	for _, m := range []string{"m0", "m1"} {
		if b := getBdev(t, c, m); !b.Claimed || b.ClaimType != claimReadManyWriteOne {
			t.Fatalf("%s %+v", m, b)
		}
	}
	if b := getBdev(t, c, "c"); b.ProductName != "dnv_concat" || b.NumBlocks != 2048 || b.SupportedIoTypes["flush"] {
		t.Fatalf("%+v", b)
	}
	st, err = c.DnvConcatAppend(ctx, "c", "m2")
	if err != nil || st.Size != 12<<20 || len(st.Members) != 3 || st.Members[2].Offset != 8<<20 {
		t.Fatalf("%+v %v", st, err)
	}
	if b := getBdev(t, c, "c"); b.NumBlocks != 3072 {
		t.Fatalf("%+v", b)
	}
	// An abstract IO at offset 0 lands on member 0.
	f.w.mu.Lock()
	mc, err1 := f.mediumOf("c", ioWrite)
	m0, err2 := f.mediumOf("m0", ioWrite)
	f.w.mu.Unlock()
	if err1 != nil || err2 != nil || mc != m0 {
		t.Fatalf("%v %v %v %v", mc, m0, err1, err2)
	}
	all, err := c.DnvConcatGet(ctx, "")
	if err != nil || len(all) != 1 {
		t.Fatalf("%+v %v", all, err)
	}
	if err := c.DnvConcatDelete(ctx, "c"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"m0", "m1", "m2"} {
		if b := getBdev(t, c, m); b.Claimed {
			t.Fatalf("%s claimed after the delete", m)
		}
	}
	if st, err := c.GetConcat(ctx, "c"); st != nil || err != nil {
		t.Fatalf("%+v %v", st, err)
	}
	mtWant(t, "absent", c.DnvConcatDelete(ctx, "c"), -int(syscall.ENODEV), "no concat named c")
}

func TestConcatRefusals(t *testing.T) {
	f, c := ctFake(t)
	ctx := context.Background()
	ncBdev(t, f, c, "odd", 4<<20+4096)
	mtAio(t, f, c, "b512", 4<<20, 512)
	mtAio(t, f, c, "wc", 4<<20, 4096)
	if _, err := c.DnvConcatCreate(ctx, tgt.DnvConcatCreateParams{Name: "c", Members: []string{"m0"},
		Alignment: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	const decodeMsg = "expected name (string), members (array of bdev names), alignment (bytes) and an optional uuid"
	many := make([]string, concatMaxMembers+1)
	for i := range many {
		many[i] = "x"
	}
	for _, tc := range []struct {
		name   string
		params any
		code   int
		msg    string
	}{
		{"no params", nil, codeInvalidParams, decodeMsg},
		{"no alignment", map[string]any{"name": "d", "members": []string{"m1"}}, codeInvalidParams, decodeMsg},
		{"null member", map[string]any{"name": "d", "members": []any{nil}, "alignment": 4096}, codeInvalidParams,
			decodeMsg},
		{"uuid", map[string]any{"name": "d", "members": []string{"m1"}, "alignment": 4096, "uuid": "u"},
			codeInvalidParams, "uuid is not a UUID"},
		{"empty name", map[string]any{"name": "", "members": []string{"m1"}, "alignment": 4096},
			-int(syscall.EINVAL), "a concat needs a name"},
		{"no members", map[string]any{"name": "d", "members": []string{}, "alignment": 4096}, -int(syscall.EINVAL),
			"a concat needs at least one member"},
		{"too many", map[string]any{"name": "d", "members": many, "alignment": 4096}, -int(syscall.E2BIG),
			"a concat takes at most 256 members (got 257)"},
		{"alignment 0", map[string]any{"name": "d", "members": []string{"m1"}, "alignment": 0}, -int(syscall.EINVAL),
			"the alignment must not be 0"},
		{"exists", map[string]any{"name": "m1", "members": []string{"m2"}, "alignment": 4096}, -int(syscall.EEXIST),
			"a bdev named m1 exists"},
		{"absent", map[string]any{"name": "d", "members": []string{"m1", "x"}, "alignment": 4096},
			-int(syscall.ENODEV), "no bdev named x"},
		{"concat member", map[string]any{"name": "d", "members": []string{"c"}, "alignment": 4096},
			-int(syscall.EINVAL), "c is a dnv_concat; a concat cannot be a member"},
		{"twice", map[string]any{"name": "d", "members": []string{"m1", "m1"}, "alignment": 4096},
			-int(syscall.EINVAL), "m1 is already member 0 of concat d"},
		{"claimed", map[string]any{"name": "d", "members": []string{"m0"}, "alignment": 4096},
			-int(syscall.EPERM), "cannot open m0 for writing: Operation not permitted"},
		{"alignment", map[string]any{"name": "d", "members": []string{"m1"}, "alignment": 1000},
			-int(syscall.EINVAL), "alignment 1000 must be a non-zero multiple of the block size 4096"},
		{"size", map[string]any{"name": "d", "members": []string{"m1", "odd"}, "alignment": 1 << 20},
			-int(syscall.EINVAL), "the size of odd (1025 blocks) is not a non-zero multiple of the alignment (256 blocks)"},
		{"block size", map[string]any{"name": "d", "members": []string{"m1", "b512"}, "alignment": 1 << 20},
			-int(syscall.EINVAL), "b512 has 512-byte blocks, the concat 4096"},
		{"write cache", map[string]any{"name": "d", "members": []string{"m1", "wc"}, "alignment": 1 << 20},
			-int(syscall.EINVAL), "wc has a volatile write cache, and a concat offers no flush"},
	} {
		mtWant(t, tc.name, c.Call(ctx, tgt.MethodDnvConcatCreate, tc.params, nil), tc.code, tc.msg)
	}
	for _, m := range []string{"m1", "wc"} {
		if b := getBdev(t, c, m); b.Claimed {
			t.Fatalf("a refused create keeps its member %s", m)
		}
	}
	for _, tc := range []struct {
		name   string
		params any
		code   int
		msg    string
	}{
		{"decode", map[string]any{"name": "c"}, codeInvalidParams, "expected name and member (strings)"},
		{"absent", map[string]any{"name": "x", "member": "m1"}, -int(syscall.ENODEV), "no concat named x"},
		{"empty member", map[string]any{"name": "c", "member": ""}, -int(syscall.EINVAL), "the member has no bdev name"},
		{"twice", map[string]any{"name": "c", "member": "m0"}, -int(syscall.EINVAL), "m0 is already member 0 of concat c"},
		{"size", map[string]any{"name": "c", "member": "odd"}, -int(syscall.EINVAL), "the size of odd"},
		{"write cache", map[string]any{"name": "c", "member": "wc"}, -int(syscall.EINVAL),
			"wc has a volatile write cache, and a concat offers no flush"},
	} {
		mtWant(t, tc.name, c.Call(ctx, tgt.MethodDnvConcatAppend, tc.params, nil), tc.code, tc.msg)
	}
	// A claim on the concat (a store) refuses its delete.
	f.w.mu.Lock()
	d, err := f.openBdev("c", true, "test", nil)
	if err == nil {
		err = d.claim(claimReadManyWriteOne, "test")
	}
	f.w.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	mtWant(t, "claimed", c.DnvConcatDelete(ctx, "c"), -int(syscall.EBUSY),
		"concat c is claimed (an lvol store is on it); unload the store first")
	mtWant(t, "get", c.Call(ctx, tgt.MethodDnvConcatGet, map[string]any{"name": "x"}, nil), -int(syscall.ENODEV),
		"no concat named x")
	mtWant(t, "get decode", c.Call(ctx, tgt.MethodDnvConcatGet, map[string]any{"x": 1}, nil), codeInvalidParams,
		"expected an optional name (string)")
}

func TestConcatMemberRemoved(t *testing.T) {
	f, c := ctFake(t)
	ctx := context.Background()
	if _, err := c.DnvConcatCreate(ctx, tgt.DnvConcatCreateParams{Name: "c", Members: []string{"m0", "m1"},
		Alignment: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorDelete(ctx, "m0"); err != nil {
		t.Fatal(err)
	}
	st, err := c.GetConcat(ctx, "c")
	if err != nil || st.Members[0].State != concatClosed || st.Members[1].State != concatPresent || st.Size != 8<<20 {
		t.Fatalf("%+v %v", st, err)
	}
	f.w.mu.Lock()
	_, err = f.mediumOf("c", ioRead)
	f.w.mu.Unlock()
	if rpcCode(err) != -int(syscall.EIO) {
		t.Fatalf("%v", err)
	}
	// A mirror member that is deleted leaves the concat too.
	mtAio(t, f, c, "leg0", mtLegSize, 4096)
	if _, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "mr", Legs: []string{"leg0"},
		RegionSize: mtRegion, Term: 1, LeaseGroup: mtGroup}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvConcatAppend(ctx, "c", "mr"); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorDelete(ctx, "mr"); err != nil {
		t.Fatal(err)
	}
	if st, err = c.GetConcat(ctx, "c"); err != nil || st.Members[2].State != concatClosed {
		t.Fatalf("%+v %v", st, err)
	}
}

package tgtfake

import (
	"context"
	"fmt"
	"syscall"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

const stViewUUID = "22222222-3333-4444-8555-666666666666"

// stFake is a test fake with bdevs s0..s3 of 4 MiB and src of 8 MiB, in 4 KiB
// blocks and with no write cache (ncBdev).
func stFake(t *testing.T) (*Fake, *tgt.Client) {
	t.Helper()
	f, c := startFake(t, Options{})
	for i := 0; i < 4; i++ {
		ncBdev(t, f, c, fmt.Sprintf("s%d", i), 4<<20)
	}
	ncBdev(t, f, c, "src", 8<<20)
	return f, c
}

func TestStripeCreateAndDelete(t *testing.T) {
	f, c := stFake(t)
	ctx := context.Background()
	st, err := c.DnvStripeCreate(ctx, tgt.DnvStripeCreateParams{Name: "st", Members: []string{"s0", "s1"},
		UUID: "33333333-4444-4555-8666-777777777777"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Name != "st" || st.UUID != "33333333-4444-4555-8666-777777777777" || st.State != "online" ||
		st.Size != 8<<20 || st.Unit != stripeDefaultUnit || st.BlockSize != 4096 || st.Count != 0 ||
		st.Source != nil || len(st.Members) != 2 || st.Members[1].Index != 1 || st.Members[1].Size != 4<<20 ||
		st.Members[1].State != concatPresent || st.Operation != nil {
		t.Fatalf("%+v", st)
	}
	for _, m := range []string{"s0", "s1"} {
		if b := getBdev(t, c, m); !b.Claimed || b.ClaimType != claimReadManyWriteOne {
			t.Fatalf("%s %+v", m, b)
		}
	}
	b := getBdev(t, c, "st")
	if b.ProductName != "dnv_stripe" || b.NumBlocks != 2048 || b.SupportedIoTypes["reset"] ||
		!b.SupportedIoTypes["write"] {
		t.Fatalf("%+v", b)
	}
	f.w.mu.Lock()
	ms, err1 := f.mediumOf("st", ioWrite)
	m0, err2 := f.mediumOf("s0", ioWrite)
	f.w.mu.Unlock()
	if err1 != nil || err2 != nil || ms != m0 {
		t.Fatalf("%v %v", err1, err2)
	}
	// A claim on the stripe (a gate) refuses its delete.
	if _, err := c.DnvGateCreate(ctx, tgt.DnvGateCreateParams{Name: "g", NumBlocks: 2048, Base: "st"}); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "claimed", c.DnvStripeDelete(ctx, "st"), -int(syscall.EBUSY),
		"stripe st is claimed (a gate is on it); release the gate first")
	if err := c.DnvGateDelete(ctx, "g"); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvStripeDelete(ctx, "st"); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "s0"); b.Claimed {
		t.Fatal("member claimed after the delete")
	}
	mtWant(t, "absent", c.DnvStripeDelete(ctx, "st"), -int(syscall.ENODEV), "no stripe named st")
	if st, err := c.GetStripe(ctx, "st"); st != nil || err != nil {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestStripeRefusals(t *testing.T) {
	f, c := stFake(t)
	ctx := context.Background()
	ncBdev(t, f, c, "odd", 4<<20+4096)
	mtAio(t, f, c, "b512", 4<<20, 512)
	mtAio(t, f, c, "wc", 4<<20, 4096)
	const decodeMsg = "expected name (string), members (array of bdev names), an optional unit (bytes) and an " +
		"optional uuid"
	many := make([]string, stripeMaxMembers+1)
	for i := range many {
		many[i] = fmt.Sprintf("x%d", i)
	}
	for _, tc := range []struct {
		name   string
		params any
		code   int
		msg    string
	}{
		{"no params", nil, codeInvalidParams, decodeMsg},
		{"no members", map[string]any{"name": "st"}, codeInvalidParams, decodeMsg},
		{"uuid", map[string]any{"name": "st", "members": []string{"s0", "s1"}, "uuid": "u"}, codeInvalidParams,
			"uuid is not a UUID"},
		{"empty name", map[string]any{"name": "", "members": []string{"s0", "s1"}}, -int(syscall.EINVAL),
			"a stripe needs a name"},
		{"exists", map[string]any{"name": "s3", "members": []string{"s0", "s1"}}, -int(syscall.EEXIST),
			"a bdev named s3 exists"},
		{"one member", map[string]any{"name": "st", "members": []string{"s0"}}, -int(syscall.EINVAL),
			"a stripe needs 2 to 32 members (got 1); with one slice the gate's base is the lvol"},
		{"too many", map[string]any{"name": "st", "members": many, "unit": 4096}, -int(syscall.E2BIG),
			"a stripe takes at most 32 members (got 33)"},
		{"unit", map[string]any{"name": "st", "members": []string{"s0", "s1"}, "unit": 3000}, -int(syscall.EINVAL),
			"the unit 3000 is not a power of two from 4096 to 1048576 bytes"},
		{"row", map[string]any{"name": "st", "members": []string{"s0", "s1", "s2", "s3", "src"}},
			-int(syscall.EINVAL), "unit 1048576 x 5 members is above 4194304 bytes; narrow the unit"},
		{"empty member", map[string]any{"name": "st", "members": []string{"s0", ""}}, -int(syscall.EINVAL),
			"member 1 has no bdev name"},
		{"absent", map[string]any{"name": "st", "members": []string{"s0", "x"}}, -int(syscall.ENODEV),
			"no bdev named x"},
		{"same", map[string]any{"name": "st", "members": []string{"s0", "s0"}}, -int(syscall.EINVAL),
			"members 0 (s0) and 1 (s0) are the same bdev"},
		{"sizes", map[string]any{"name": "st", "members": []string{"s0", "src"}}, -int(syscall.EINVAL),
			"the size of src (2048 blocks) differs from member 0's (1024 blocks)"},
		{"unit multiple", map[string]any{"name": "st", "members": []string{"odd", "s0"}}, -int(syscall.EINVAL),
			"the size of odd (1025 blocks) is not a non-zero multiple of the unit (256 blocks)"},
		{"block size", map[string]any{"name": "st", "members": []string{"s0", "b512"}}, -int(syscall.EINVAL),
			"b512 has 512-byte blocks, member 0 4096"},
		{"write cache", map[string]any{"name": "st", "members": []string{"s0", "wc"}}, -int(syscall.EINVAL),
			"wc has a volatile write cache, and a stripe offers no flush"},
	} {
		mtWant(t, tc.name, c.Call(ctx, tgt.MethodDnvStripeCreate, tc.params, nil), tc.code, tc.msg)
	}
	for _, m := range []string{"s0", "s1", "odd", "wc"} {
		if b := getBdev(t, c, m); b.Claimed {
			t.Fatalf("%s claimed after refusals", m)
		}
	}
	mtWant(t, "get", c.Call(ctx, tgt.MethodDnvStripeGet, map[string]any{"name": "x"}, nil), -int(syscall.ENODEV),
		"no stripe named x")
	mtWant(t, "get decode", c.Call(ctx, tgt.MethodDnvStripeGet, map[string]any{"name": true}, nil),
		codeInvalidParams, "expected an optional name (string)")
	mtWant(t, "delete decode", c.Call(ctx, tgt.MethodDnvStripeDelete, map[string]any{}, nil), codeInvalidParams,
		"expected name (string)")
}

func TestStripeViews(t *testing.T) {
	f, c := stFake(t)
	ctx := context.Background()
	v, err := c.DnvStripeViewCreate(ctx, tgt.DnvStripeViewCreateParams{Name: "v1", Source: "src", Count: 2,
		Index: 1, UUID: stViewUUID})
	if err != nil {
		t.Fatal(err)
	}
	if v.Name != "v1" || v.UUID != stViewUUID || v.Count != 2 || v.Index != 1 || v.Size != 4<<20 ||
		v.Unit != stripeDefaultUnit || v.Source == nil || v.Source.Bdev != "src" || v.Source.Size != 8<<20 ||
		len(v.Members) != 0 {
		t.Fatalf("%+v", v)
	}
	// Views share their source, which no one writes.
	if _, err := c.DnvStripeViewCreate(ctx, tgt.DnvStripeViewCreateParams{Name: "v0", Source: "src", Count: 2,
		Index: 0, UUID: "44444444-5555-4666-8777-888888888888"}); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "src"); !b.Claimed || b.ClaimType != claimReadManyWriteNone {
		t.Fatalf("%+v", b)
	}
	b := getBdev(t, c, "v1")
	if b.ProductName != "dnv_stripe_view" || b.SupportedIoTypes["write"] || !b.SupportedIoTypes["read"] {
		t.Fatalf("%+v", b)
	}
	f.w.mu.Lock()
	_, werr := f.mediumOf("v1", ioWrite)
	_, rerr := f.mediumOf("v1", ioRead)
	f.w.mu.Unlock()
	if rpcCode(werr) != -int(syscall.EIO) || rerr != nil {
		t.Fatalf("%v %v", werr, rerr)
	}
	// No one may write the source the views hold.
	_, err = c.DnvGateCreate(ctx, tgt.DnvGateCreateParams{Name: "g", NumBlocks: 16, Base: "src"})
	mtWant(t, "writer", err, -int(syscall.EPERM), "cannot claim src: Operation not permitted")
	views, err := c.DnvStripeViewGet(ctx, "")
	if err != nil || len(views) != 2 {
		t.Fatalf("%+v %v", views, err)
	}
	if stripes, err := c.DnvStripeGet(ctx, ""); err != nil || len(stripes) != 0 {
		t.Fatalf("views listed as stripes: %+v %v", stripes, err)
	}
	mtWant(t, "delete as stripe", c.DnvStripeDelete(ctx, "v1"), -int(syscall.ENODEV), "no stripe named v1")
	for _, tc := range []struct {
		name   string
		params map[string]any
		code   int
		msg    string
	}{
		{"decode", map[string]any{"name": "v2", "source": "src", "count": 2}, codeInvalidParams,
			"expected name and source (strings), count and index (numbers), an optional unit (bytes) and a uuid"},
		{"no uuid", map[string]any{"name": "v2", "source": "src", "count": 2, "index": 0}, -int(syscall.EINVAL),
			"a view needs a UUID"},
		{"index", map[string]any{"name": "v2", "source": "src", "count": 2, "index": 2, "uuid": stViewUUID},
			-int(syscall.EINVAL), "index 2 is not below the count 2"},
		{"count", map[string]any{"name": "v2", "source": "src", "count": 1, "index": 0, "uuid": stViewUUID},
			-int(syscall.EINVAL), "a stripe needs 2 to 32 members (got 1)"},
		{"no source", map[string]any{"name": "v2", "source": "", "count": 2, "index": 0, "uuid": stViewUUID},
			-int(syscall.EINVAL), "a view needs a source bdev"},
		{"absent source", map[string]any{"name": "v2", "source": "x", "count": 2, "index": 0, "uuid": stViewUUID},
			-int(syscall.ENODEV), "no bdev named x"},
		{"row", map[string]any{"name": "v2", "source": "src", "count": 3, "index": 0, "uuid": stViewUUID},
			-int(syscall.EINVAL), "the size of src (2048 blocks) is not a non-zero multiple of a row (3 x 256 blocks)"},
		{"name", map[string]any{"name": "v1", "source": "src", "count": 2, "index": 0, "uuid": stViewUUID},
			-int(syscall.EEXIST), "a bdev named v1 exists"},
	} {
		mtWant(t, tc.name, c.Call(ctx, tgt.MethodDnvStripeViewCreate, tc.params, nil), tc.code, tc.msg)
	}
	// A view a clone uses (a claim) refuses its delete.
	f.w.mu.Lock()
	d, err := f.openBdev("v1", false, "test", nil)
	if err == nil {
		err = d.claim(claimReadManyWriteNone, "test")
	}
	f.w.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	mtWant(t, "claimed", c.DnvStripeViewDelete(ctx, "v1"), -int(syscall.EBUSY),
		"view v1 is claimed (a clone uses it); detach or unload the clone first")
	f.w.mu.Lock()
	d.close()
	f.w.mu.Unlock()
	for _, v := range []string{"v1", "v0"} {
		if err := c.DnvStripeViewDelete(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	if b := getBdev(t, c, "src"); b.Claimed {
		t.Fatal("source claimed after its views went")
	}
	mtWant(t, "absent", c.DnvStripeViewDelete(ctx, "v1"), -int(syscall.ENODEV), "no view named v1")
	// A view writes nothing: a source with a volatile write cache is taken.
	mtAio(t, f, c, "wsrc", 8<<20, 4096)
	if _, err := c.DnvStripeViewCreate(ctx, tgt.DnvStripeViewCreateParams{Name: "v2", Source: "wsrc", Count: 2,
		Index: 0, UUID: stViewUUID}); err != nil {
		t.Fatal(err)
	}
}

func TestStripeMemberRemoved(t *testing.T) {
	_, c := stFake(t)
	ctx := context.Background()
	if _, err := c.DnvStripeCreate(ctx, tgt.DnvStripeCreateParams{Name: "st", Members: []string{"s0", "s1"},
		Unit: 4096}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorDelete(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	st, err := c.GetStripe(ctx, "st")
	if err != nil || st.Members[1].State != concatClosed || st.Members[0].State != concatPresent || st.Unit != 4096 {
		t.Fatalf("%+v %v", st, err)
	}
}

// The test lever SetStripeDeleting changes the state the stripe lists and
// nothing else.
func TestStripeSetDeleting(t *testing.T) {
	f, c := stFake(t)
	ctx := context.Background()
	if _, err := c.DnvStripeCreate(ctx, tgt.DnvStripeCreateParams{Name: "st", Members: []string{"s0", "s1"},
		Unit: 4096}); err != nil {
		t.Fatal(err)
	}
	if err := f.SetStripeDeleting("st", true); err != nil {
		t.Fatal(err)
	}
	st, err := c.GetStripe(ctx, "st")
	if err != nil || st.State != "deleting" || st.Operation == nil || *st.Operation != "delete" ||
		len(st.Members) != 2 {
		t.Fatalf("%+v %v", st, err)
	}
	if err := f.SetStripeDeleting("st", false); err != nil {
		t.Fatal(err)
	}
	if st, err = c.GetStripe(ctx, "st"); err != nil || st.State != "online" || st.Operation != nil {
		t.Fatalf("%+v %v", st, err)
	}
	if err := f.SetStripeDeleting("none", true); err == nil {
		t.Fatal("a lever on no stripe")
	}
}

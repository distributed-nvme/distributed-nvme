package tgtfake

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"weak"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// The legs of the mirror tests: aio bdevs leg0, leg1, ... of 64 MiB in
// 4 KiB blocks, which hold 63 regions of 1 MiB after the 1 MiB head.
const (
	mtLegSize    = 64 << 20
	mtRegion     = 1 << 20
	mtRegions    = 63
	mtGroup      = "dnv-c-1"
	mtArrayUUID  = "6f1d2c3b-4a59-4e68-9f70-8a1b2c3d4e5f"
	mtArrayUUID2 = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
)

// mtFake is a test fake with n legs.
func mtFake(t *testing.T, n int) (*Fake, *tgt.Client) {
	t.Helper()
	f, c := startFake(t, Options{})
	for i := 0; i < n; i++ {
		mtAio(t, f, c, fmt.Sprintf("leg%d", i), mtLegSize, 4096)
	}
	return f, c
}

// mtAio adds an aio bdev name over a file of size bytes in blocks of bs.
func mtAio(t *testing.T, f *Fake, c *tgt.Client, name string, size uint64, bs uint32) {
	t.Helper()
	f.Media().AddFile("/"+name, size, bs)
	if _, err := c.BdevAioCreate(context.Background(), tgt.BdevAioCreateParams{Name: name,
		Filename: "/" + name}); err != nil {
		t.Fatal(err)
	}
}

// mtCreate creates mirror name over legs at term; mirror "m" has the array
// UUID mtArrayUUID, any other a random one.
func mtCreate(t *testing.T, c *tgt.Client, name string, term uint64, legs ...string) *tgt.MirrorStatus {
	t.Helper()
	uuid := ""
	if name == "m" {
		uuid = mtArrayUUID
	}
	st, err := c.DnvMirrorCreate(context.Background(), tgt.DnvMirrorCreateParams{Name: name, Legs: legs,
		RegionSize: mtRegion, Term: term, LeaseGroup: mtGroup, UUID: uuid})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// mtStatus is mirror name's status.
func mtStatus(t *testing.T, c *tgt.Client, name string) *tgt.MirrorStatus {
	t.Helper()
	st, err := c.GetMirror(context.Background(), name)
	if err != nil || st == nil {
		t.Fatalf("%s: %+v %v", name, st, err)
	}
	return st
}

// mtSuperblocks reads both slots of bdev through the client's typed call,
// whose decoder thus reads what the fake writes.
func mtSuperblocks(t *testing.T, c *tgt.Client, bdev string) [2]tgt.MirrorSbSlot {
	t.Helper()
	out, err := c.DnvMirrorReadSuperblock(context.Background(), bdev)
	if err != nil {
		t.Fatal(err)
	}
	if out.Bdev != bdev || len(out.Slots) != 2 || out.Slots[0].Slot != 0 || out.Slots[1].Slot != 1 {
		t.Fatalf("answer %+v", out)
	}
	return [2]tgt.MirrorSbSlot{out.Slots[0], out.Slots[1]}
}

// mtNewest is the valid slot with the larger key.
func mtNewest(sl [2]tgt.MirrorSbSlot) tgt.MirrorSbSlot {
	a, b := sl[0], sl[1]
	switch {
	case !a.Valid:
		return b
	case !b.Valid:
		return a
	case a.Term > b.Term || a.Term == b.Term && a.Generation > b.Generation:
		return a
	}
	return b
}

// mtKeys is the names of the members of the JSON object raw, in order.
func mtKeys(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not an object: %s", raw)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, tok.(string))
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

// mtWant checks err is the error answer code with a message holding msg.
func mtWant(t *testing.T, what string, err error, code int, msg string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: no error, want %d %q", what, code, msg)
	}
	e := asTgtError(t, err)
	if e.Code != code || !strings.Contains(e.Message, msg) {
		t.Fatalf("%s: %d %q, want %d %q", what, e.Code, e.Message, code, msg)
	}
}

func TestMirrorCreateAnswersItsStatus(t *testing.T) {
	_, c := mtFake(t, 2)
	ctx := context.Background()
	st, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "m", Legs: []string{"leg0", "leg1"},
		RegionSize: mtRegion, Term: 7, LeaseGroup: mtGroup, UUID: strings.ToUpper(mtArrayUUID),
		LeaseMs: 4000, DeadlineMs: 2000, RateMibS: 50})
	if err != nil {
		t.Fatal(err)
	}
	if st.Name != "m" || st.UUID != mtArrayUUID || st.State != tgt.MirrorRunning || st.Term != 7 ||
		st.Generation != 1 || st.DurableGeneration != 1 || st.RegionSize != mtRegion ||
		st.RegionCount != mtRegions || st.BlockSize != 4096 || st.Size != mtRegions*mtRegion ||
		st.DataOffset != 1<<20 || st.CleanStart || st.Forced || st.DeadlineMs != 2000 || st.RateMibS != 50 ||
		len(st.Instance) != 36 || st.Resync.Active || st.DataBitmap.Wanted {
		t.Fatalf("%+v", st)
	}
	if len(st.Legs) != 4 {
		t.Fatalf("legs %+v", st.Legs)
	}
	for i, l := range st.Legs {
		switch {
		case i < 2 && (l.State != tgt.LegHealthy || l.Bdev != fmt.Sprintf("leg%d", i) || len(l.UUID) != 36 ||
			l.MsSinceContact == nil || l.Fill != nil || l.Failure != nil):
			t.Fatalf("leg %d %+v", i, l)
		case i >= 2 && (l.State != tgt.LegEmpty || l.Bdev != "" || l.UUID != "" || l.MsSinceContact != nil):
			t.Fatalf("leg %d %+v", i, l)
		}
	}
	if !st.Lease.Held || !st.Lease.Serving || st.Lease.Group != mtGroup || st.Lease.Term != 7 ||
		st.Lease.LeaseMs != 4000 || len(st.Lease.Legs) != 2 || st.Counters.SbWrites != 0 {
		t.Fatalf("lease %+v counters %+v", st.Lease, st.Counters)
	}
	// The mirror is a bdev with the array's UUID; its legs are claimed.
	b := getBdev(t, c, "m")
	if b == nil || b.UUID != mtArrayUUID || b.ProductName != "dnv_mirror" || b.BlockSize != 4096 ||
		b.NumBlocks != mtRegions*mtRegion/4096 || b.SupportedIoTypes["flush"] || !b.SupportedIoTypes["unmap"] {
		t.Fatalf("bdev %+v", b)
	}
	var ds struct {
		M struct {
			HealthyMask uint8  `json:"healthy_mask"`
			State       string `json:"state"`
		} `json:"dnv_mirror"`
	}
	if err := json.Unmarshal(b.DriverSpecific, &ds); err != nil || ds.M.HealthyMask != 3 ||
		ds.M.State != tgt.MirrorRunning {
		t.Fatalf("driver_specific %s %v", b.DriverSpecific, err)
	}
	for _, leg := range []string{"leg0", "leg1"} {
		if l := getBdev(t, c, leg); !l.Claimed || l.ClaimType != claimReadManyWriteOne {
			t.Fatalf("%s %+v", leg, l)
		}
	}
	// Generation 1 is in slot B; slot A was zeroed.
	sl := mtSuperblocks(t, c, "leg1")
	if sl[0].Valid || sl[0].Reason != "no magic" || !sl[1].Valid || sl[1].Generation != 1 ||
		sl[1].ArrayUUID != mtArrayUUID || sl[1].LegUUID != st.Legs[1].UUID || sl[1].OwnSlot == nil ||
		*sl[1].OwnSlot != 1 || sl[1].OwnState != "healthy" || sl[1].Term != 7 || len(sl[1].Members) != 4 ||
		sl[1].Members[0].State != "healthy" || sl[1].Members[2].UUID != "" || sl[1].OrderlyStop {
		t.Fatalf("superblocks %+v", sl)
	}
}

func TestMirrorCreateRefusals(t *testing.T) {
	f, c := mtFake(t, 3)
	ctx := context.Background()
	mtAio(t, f, c, "small", 8<<20, 4096)
	mtAio(t, f, c, "b512", 8<<20, 512)
	mtCreate(t, c, "held", 1, "leg2")
	base := func(over map[string]any) map[string]any {
		p := map[string]any{"name": "m", "legs": []string{"leg0", "leg1"}, "region_size": mtRegion,
			"term": 1, "lease_group": mtGroup}
		for k, v := range over {
			if v == nil {
				delete(p, k)
			} else {
				p[k] = v
			}
		}
		return p
	}
	const decodeMsg = "dnv_mirror_create: invalid parameters (unknown, missing, duplicate or mistyped field)"
	for _, tc := range []struct {
		name   string
		params any
		code   int
		msg    string
	}{
		{"no params", nil, codeInvalidParams, decodeMsg},
		{"unknown field", base(map[string]any{"color": "red"}), codeInvalidParams, decodeMsg},
		{"no term", base(map[string]any{"term": nil}), codeInvalidParams, decodeMsg},
		{"five legs", base(map[string]any{"legs": []string{"a", "b", "c", "d", "e"}}), codeInvalidParams,
			decodeMsg},
		{"null leg", base(map[string]any{"legs": []any{"leg0", nil}}), codeInvalidParams, decodeMsg},
		{"four legs", base(map[string]any{"legs": []string{"a", "b", "c", "d"}}), codeInvalidParams,
			"'legs' must list 1 to 3 bdev names"},
		{"no legs", base(map[string]any{"legs": []string{}}), codeInvalidParams, "'legs' must list 1 to 3"},
		{"empty name", base(map[string]any{"name": ""}), codeInvalidParams, "'name' must be a non-empty string"},
		{"long group", base(map[string]any{"lease_group": strings.Repeat("g", 128)}), codeInvalidParams,
			"'lease_group' is longer than 127 characters"},
		{"leg twice", base(map[string]any{"legs": []string{"leg0", "leg0"}}), codeInvalidParams,
			"leg 'leg0' is given twice"},
		{"region size", base(map[string]any{"region_size": 1000}), codeInvalidParams,
			"'region_size' must be a non-zero multiple of 4096 bytes"},
		{"size", base(map[string]any{"size": mtRegion + 4096}), codeInvalidParams,
			"'size' must be a whole number of regions"},
		{"bad uuid", base(map[string]any{"uuid": "nope"}), codeInvalidParams, "'uuid' is not a UUID: nope"},
		{"null uuid", base(map[string]any{"uuid": nullUUID}), -int(syscall.EINVAL),
			"uuid must not be the null uuid"},
		{"leg is the mirror", base(map[string]any{"legs": []string{"m"}}), -int(syscall.EINVAL),
			"leg m is the mirror itself"},
		{"name taken", base(map[string]any{"name": "leg2"}), -int(syscall.EEXIST),
			"a bdev or mirror named leg2 already exists"},
		{"absent leg", base(map[string]any{"legs": []string{"leg0", "nosuch"}}), -int(syscall.ENODEV),
			"cannot open and claim leg nosuch: No such device"},
		{"512-byte leg", base(map[string]any{"legs": []string{"b512"}}), -int(syscall.EINVAL),
			"cannot open and claim leg b512: Invalid argument"},
		{"claimed leg", base(map[string]any{"legs": []string{"leg0", "leg2"}}), -int(syscall.EPERM),
			"cannot open and claim leg leg2: Operation not permitted"},
		{"too large", base(map[string]any{"legs": []string{"leg0", "small"}, "size": 32 * mtRegion}),
			-int(syscall.ENOSPC), "the legs cannot hold the layout (region_size 1048576, size 33554432, " +
				"smallest leg 2048 blocks): No space left on device"},
	} {
		err := c.Call(ctx, tgt.MethodDnvMirrorCreate, tc.params, nil)
		mtWant(t, tc.name, err, tc.code, tc.msg)
	}
	// A refused create leaves its legs unclaimed.
	for _, leg := range []string{"leg0", "leg1", "small"} {
		if b := getBdev(t, c, leg); b.Claimed {
			t.Fatalf("%s claimed after refusals", leg)
		}
	}
	// A leg with a superblock is refused without wipe, taken with it.
	if err := c.DnvMirrorDelete(ctx, "held"); err != nil {
		t.Fatal(err)
	}
	_, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "m", Legs: []string{"leg0", "leg2"},
		RegionSize: mtRegion, Term: 1, LeaseGroup: mtGroup})
	mtWant(t, "superblock", err, -int(syscall.EEXIST),
		"leg leg2 holds a dnv_mirror superblock; pass wipe to overwrite it")
	st, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "m", Legs: []string{"leg0", "leg2"},
		RegionSize: mtRegion, Term: 1, LeaseGroup: mtGroup, Wipe: true, Size: 10 * mtRegion})
	if err != nil || st.RegionCount != 10 || len(st.UUID) != 36 || st.UUID == mtArrayUUID {
		t.Fatalf("%+v %v", st, err)
	}
	// A lost lease refuses creates of its group and term.
	if err := c.DnvMirrorFreeze(ctx, tgt.DnvMirrorFreezeParams{LeaseGroup: "g2", Term: tgt.Ptr(uint64(4))}); err != nil {
		t.Fatal(err)
	}
	_, err = c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "n", Legs: []string{"leg1"},
		RegionSize: mtRegion, Term: 4, LeaseGroup: "g2"})
	mtWant(t, "lost lease", err, -int(syscall.EPERM), "the lease of group g2 term 4 is lost; a start needs a new term")
}

func TestMirrorStartRule(t *testing.T) {
	f, c := mtFake(t, 3)
	ctx := context.Background()
	cr := mtCreate(t, c, "m", 1, "leg0", "leg1")
	if err := c.DnvMirrorDelete(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	start := func(term uint64, force bool, legs ...string) (*tgt.MirrorStatus, error) {
		return c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: legs, Term: term,
			LeaseGroup: mtGroup, Force: force})
	}
	// The rule: every healthy slot of the newest superblock must be given.
	_, err := start(1, false, "leg0")
	mtWant(t, "missing", err, -int(syscall.EAGAIN), "start refused: healthy legs missing: "+cr.Legs[1].UUID)
	if !tgt.IsErrno(err, syscall.EAGAIN) {
		t.Fatalf("%v", err)
	}
	_, err = start(1, false, "leg0", "leg2")
	mtWant(t, "no superblock", err, -int(syscall.EIO), "start refused: leg unreadable (read error, no valid "+
		"superblock, or newer major version): leg leg2")
	_, err = start(0, false, "leg0", "leg1")
	mtWant(t, "old term", err, -int(syscall.ESTALE), "start refused: term is smaller than the newest term "+
		"on the legs (a forced start needs a fresh term, larger than every term on the legs): leg leg0")
	for _, leg := range []string{"leg0", "leg1", "leg2"} {
		if b := getBdev(t, c, leg); b.Claimed {
			t.Fatalf("%s claimed after a refused start", leg)
		}
	}
	// An unclean start (the create was deleted): it resyncs.
	st, err := start(2, false, "leg1", "leg0")
	if err != nil {
		t.Fatal(err)
	}
	if st.CleanStart || st.Forced || st.Generation != 2 || st.Term != 2 || !st.Resync.Active ||
		st.Resync.SourceSlot != 0 || st.Resync.Unverified != mtRegions || st.UUID != mtArrayUUID ||
		st.Legs[0].Bdev != "leg0" || st.Legs[1].Bdev != "leg1" || st.Instance == cr.Instance {
		t.Fatalf("%+v", st)
	}
	// The start superblock carries the new instance and records the
	// resync's source.
	if newest := mtNewest(mtSuperblocks(t, c, "leg0")); newest.Generation != 2 || newest.Term != 2 ||
		newest.Instance != st.Instance || newest.ResyncSource == nil || *newest.ResyncSource != 0 {
		t.Fatalf("%+v", newest)
	}
	// An orderly stop saves an unfinished resync, which the next clean
	// start resumes.
	if err := c.DnvMirrorStop(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	if sb := mtNewest(mtSuperblocks(t, c, "leg0")); sb.Saved.MapsPresent != 1<<mirrorMapUnverified {
		t.Fatalf("%+v", sb.Saved)
	}
	st, err = start(2, false, "leg0", "leg1")
	if err != nil || !st.CleanStart || !st.Resync.Active || st.Resync.Unverified != mtRegions ||
		st.Resync.SourceSlot != 0 {
		t.Fatalf("%+v %v", st, err)
	}
	// The clean start superblock (generation 4) records no source; the
	// resumed resync's source goes in the next one, which the superblock
	// writer counts.
	if sb := mtNewest(mtSuperblocks(t, c, "leg1")); st.Generation != 5 || st.DurableGeneration != 5 ||
		sb.Generation != 5 || sb.ResyncSource == nil || *sb.ResyncSource != 0 || sb.Instance != st.Instance ||
		st.Counters.SbWrites != 1 {
		t.Fatalf("%+v %+v", st, sb)
	}
	if err := c.DnvMirrorSetDataRegions(ctx, "m", 0, mtRegions, mtBitmap(3)); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.Resync.Active || st.Resync.Position != 0 || st.Resync.SourceSlot != -1 {
		t.Fatalf("%+v", st.Resync)
	}
	// After an orderly stop the start is clean.
	if err := c.DnvMirrorStop(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	st, err = start(2, false, "leg0", "leg1")
	if err != nil || !st.CleanStart || st.Resync.Active || st.Generation != 7 || st.Resync.Position != 0 {
		t.Fatalf("%+v %v", st, err)
	}
	if err := c.DnvMirrorDelete(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	// A forced start needs a term larger than every term on its legs.
	_, err = start(2, true, "leg0")
	mtWant(t, "forced same term", err, -int(syscall.ESTALE), "start refused: a forced start needs a fresh "+
		"term, larger than every term on its legs (and taken from etcd, larger than any term ever used): "+
		"term 2 given, leg leg0 holds term 2")
	st, err = start(3, true, "leg0")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Forced || st.CleanStart || !st.Resync.Active || !strings.Contains(st.Warning, cr.Legs[1].UUID) ||
		st.Legs[1].State != tgt.LegOut || st.Legs[1].Failure == nil ||
		st.Legs[1].Failure.Reason != mirrorFailForcedOut || !st.Legs[1].MissedRegions.Unknown {
		t.Fatalf("%+v", st)
	}
	sb := mtNewest(mtSuperblocks(t, c, "leg0"))
	if !sb.Forced || sb.ForcedStart.Term != 3 || sb.ForcedStart.LeftOutMask != 2 || sb.Members[1].State != "out" {
		t.Fatalf("%+v", sb)
	}
	// A leg of another array is foreign.
	if err := c.DnvMirrorDelete(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "o", Legs: []string{"leg2"},
		RegionSize: mtRegion, Term: 1, LeaseGroup: "other", UUID: mtArrayUUID2}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorDelete(ctx, "o"); err != nil {
		t.Fatal(err)
	}
	_, err = start(4, false, "leg0", "leg1", "leg2")
	mtWant(t, "foreign", err, -int(syscall.EINVAL), "start refused: leg belongs to another array: leg leg2")
	// Start params.
	err = c.Call(ctx, tgt.MethodDnvMirrorStart, map[string]any{"name": "m", "legs": []string{"a", "b", "c",
		"d", "e"}, "term": 1, "lease_group": "g"}, nil)
	mtWant(t, "five legs", err, codeInvalidParams, "dnv_mirror_start: invalid parameters")
	err = c.Call(ctx, tgt.MethodDnvMirrorStart, map[string]any{"name": "m", "legs": []string{},
		"term": 1, "lease_group": "g"}, nil)
	mtWant(t, "no legs", err, codeInvalidParams, "dnv_mirror_start: 'legs' must list 1 to 4 bdev names")
	if len(f.Mutations()) == 0 {
		t.Fatal("no mutation recorded")
	}
}

func TestMirrorStopMarksTheSuperblocksAndDeleteDoesNot(t *testing.T) {
	_, c := mtFake(t, 2)
	ctx := context.Background()
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	if err := c.DnvMirrorDelete(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	if sb := mtNewest(mtSuperblocks(t, c, "leg0")); sb.OrderlyStop || sb.Generation != 1 {
		t.Fatalf("after delete %+v", sb)
	}
	if b := getBdev(t, c, "leg0"); b.Claimed {
		t.Fatal("leg claimed after delete")
	}
	if _, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0", "leg1"},
		Term: 1, LeaseGroup: mtGroup}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorStop(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	for _, leg := range []string{"leg0", "leg1"} {
		sb := mtNewest(mtSuperblocks(t, c, leg))
		if !sb.OrderlyStop || !sb.SavedMaps || sb.Generation != 3 || sb.Saved.Generation != 3 || sb.Saved.Term != 1 {
			t.Fatalf("%s %+v", leg, sb)
		}
	}
	if st, err := c.GetMirror(ctx, "m"); st != nil || err != nil {
		t.Fatalf("stopped mirror listed: %+v %v", st, err)
	}
	if b := getBdev(t, c, "m"); b != nil {
		t.Fatal("stopped mirror's bdev stays")
	}
	err := c.DnvMirrorStop(ctx, "m")
	mtWant(t, "absent", err, -int(syscall.ENODEV), "mirror m not found")
	if !tgt.IsNotFound(err) {
		t.Fatal(err)
	}
	// A frozen mirror is deleted, never stopped.
	if _, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0", "leg1"},
		Term: 2, LeaseGroup: mtGroup}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorFreeze(ctx, tgt.DnvMirrorFreezeParams{Name: "m"}); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "frozen", c.DnvMirrorStop(ctx, "m"), -int(syscall.EPERM),
		"mirror m is frozen; only a running mirror can be stopped (a frozen one is deleted)")
	if err := c.DnvMirrorDelete(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "name", c.Call(ctx, tgt.MethodDnvMirrorDelete, map[string]any{"name": ""}, nil),
		codeInvalidParams, "dnv_mirror_delete: 'name' must be a non-empty string")
}

func TestMirrorFreezeAndTheLease(t *testing.T) {
	f, c := mtFake(t, 3)
	ctx := context.Background()
	mtCreate(t, c, "m1", 5, "leg0")
	if _, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "m2", Legs: []string{"leg1"},
		RegionSize: mtRegion, Term: 5, LeaseGroup: mtGroup}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorFreeze(ctx, tgt.DnvMirrorFreezeParams{Name: "m1"}); err != nil {
		t.Fatal(err)
	}
	m1, m2 := mtStatus(t, c, "m1"), mtStatus(t, c, "m2")
	if m1.State != tgt.MirrorFrozen || !m1.Lease.Held || !m1.Lease.Serving || m2.State != tgt.MirrorRunning {
		t.Fatalf("%+v %+v", m1, m2)
	}
	// Freezing m1 again changes nothing; stopping m2 leaves the group not
	// serving but held.
	if err := c.DnvMirrorFreeze(ctx, tgt.DnvMirrorFreezeParams{Name: "m1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorStop(ctx, "m2"); err != nil {
		t.Fatal(err)
	}
	if m1 = mtStatus(t, c, "m1"); !m1.Lease.Held || m1.Lease.Serving {
		t.Fatalf("%+v", m1.Lease)
	}
	// A freeze by group loses the lease for ever.
	if _, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m2", Legs: []string{"leg1"}, Term: 5,
		LeaseGroup: mtGroup}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorFreeze(ctx, tgt.DnvMirrorFreezeParams{LeaseGroup: mtGroup,
		Term: tgt.Ptr(uint64(5))}); err != nil {
		t.Fatal(err)
	}
	if m2 = mtStatus(t, c, "m2"); m2.State != tgt.MirrorFrozen || m2.Lease.Held || m2.Lease.Serving {
		t.Fatalf("%+v", m2)
	}
	if err := c.DnvMirrorDelete(ctx, "m2"); err != nil {
		t.Fatal(err)
	}
	_, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m2", Legs: []string{"leg1"}, Term: 5,
		LeaseGroup: mtGroup})
	mtWant(t, "lost", err, -int(syscall.EPERM), "the lease of group "+mtGroup+" term 5 is lost")
	if _, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m2", Legs: []string{"leg1"}, Term: 6,
		LeaseGroup: mtGroup}); err != nil {
		t.Fatalf("a new term starts: %v", err)
	}
	// The core's lever: one mirror's lease, every mirror of it.
	mtCreate(t, c, "m3", 6, "leg2")
	if err := f.LoseLease("m2"); err != nil {
		t.Fatal(err)
	}
	if m3 := mtStatus(t, c, "m3"); m3.State != tgt.MirrorFrozen || m3.Lease.Held {
		t.Fatalf("%+v", m3)
	}
	if err := f.LoseLease("nosuch"); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("%v", err)
	}
	for _, tc := range []struct {
		name   string
		params map[string]any
		msg    string
	}{
		{"both", map[string]any{"name": "m3", "lease_group": "g", "term": 1},
			"dnv_mirror_freeze: give either 'name', or 'lease_group' and 'term'"},
		{"no term", map[string]any{"lease_group": "g"},
			"dnv_mirror_freeze: give either 'name', or 'lease_group' and 'term'"},
		{"empty group", map[string]any{"lease_group": "", "term": 1},
			"dnv_mirror_freeze: 'lease_group' must be a non-empty string"},
		{"bad term", map[string]any{"lease_group": "g", "term": -1}, "dnv_mirror_freeze: invalid parameters"},
	} {
		mtWant(t, tc.name, c.Call(ctx, tgt.MethodDnvMirrorFreeze, tc.params, nil), codeInvalidParams, tc.msg)
	}
	mtWant(t, "absent", c.DnvMirrorFreeze(ctx, tgt.DnvMirrorFreezeParams{Name: "x"}), -int(syscall.ENODEV),
		"mirror x not found")
	if err := f.LoseMirrorLease("other", 1); err != nil {
		t.Fatal(err)
	}
}

func TestMirrorGetListsAndRefuses(t *testing.T) {
	_, c := mtFake(t, 2)
	ctx := context.Background()
	if all, err := c.DnvMirrorGet(ctx, ""); err != nil || len(all) != 0 {
		t.Fatalf("%+v %v", all, err)
	}
	mtCreate(t, c, "a", 1, "leg0")
	if _, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "b", Legs: []string{"leg1"},
		RegionSize: mtRegion, Term: 1, LeaseGroup: "g2"}); err != nil {
		t.Fatal(err)
	}
	all, err := c.DnvMirrorGet(ctx, "")
	if err != nil || len(all) != 2 || all[0].Name != "a" || all[1].Name != "b" {
		t.Fatalf("%+v %v", all, err)
	}
	_, err = c.DnvMirrorGet(ctx, "nosuch")
	mtWant(t, "absent", err, -int(syscall.ENODEV), "no mirror named nosuch")
	if st, err := c.GetMirror(ctx, "nosuch"); st != nil || err != nil {
		t.Fatalf("%+v %v", st, err)
	}
	mtWant(t, "decode", c.Call(ctx, tgt.MethodDnvMirrorGet, map[string]any{"name": 1}, nil),
		codeInvalidParams, "dnv_mirror_get: invalid parameters")
}

// mtBitmap is a data bitmap of mtRegions regions with regions set.
func mtBitmap(regions ...int) []byte {
	b := make([]byte, (mtRegions+7)/8)
	for _, r := range regions {
		b[r/8] |= 1 << (r % 8)
	}
	return b
}

func TestMirrorAddLegCopiesAfterTheDataBitmap(t *testing.T) {
	f, c := mtFake(t, 4)
	ctx := context.Background()
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	f.HoldMirrorProgress(true)
	defer f.HoldMirrorProgress(false)
	if err := c.DnvMirrorAddLeg(ctx, tgt.DnvMirrorAddLegParams{Name: "m", Bdev: "leg2"}); err != nil {
		t.Fatal(err)
	}
	st := mtStatus(t, c, "m")
	l := st.Legs[2]
	if l.State != tgt.LegFilling || l.Fill == nil || l.Fill.Mode != tgt.FillCopy || l.Bdev != "leg2" ||
		!st.DataBitmap.Wanted || st.DataBitmap.Token != 1 || l.UUID == "" {
		t.Fatalf("%+v %+v", l, st.DataBitmap)
	}
	// The new leg is no member until its add superblock.
	if sb := mtNewest(mtSuperblocks(t, c, "leg0")); sb.Members[2].State != "empty" {
		t.Fatalf("%+v", sb.Members)
	}
	// A stale token is refused; the request's token is taken.
	err := c.DnvMirrorSetDataRegions(ctx, "m", 7, mtRegions, mtBitmap(1))
	mtWant(t, "stale", err, -int(syscall.ESTALE), "token 7 is stale; the current request is 1")
	err = c.DnvMirrorSetDataRegions(ctx, "m", 1, mtRegions+1, mtBitmap(1))
	mtWant(t, "count", err, -int(syscall.EINVAL), "region_count 64 does not match the mirror's 63")
	if err := c.DnvMirrorSetDataRegions(ctx, "m", 1, mtRegions, mtBitmap(0, 5, 9)); err != nil {
		t.Fatal(err)
	}
	st = mtStatus(t, c, "m")
	if l = st.Legs[2]; l.State != tgt.LegFilling || l.Fill.Total != 3 || st.DataBitmap.Wanted ||
		!st.DataBitmap.Given || st.DataBitmap.Token != 0 {
		t.Fatalf("%+v %+v", l, st.DataBitmap)
	}
	if err := f.FinishMirrorWork("m"); err != nil {
		t.Fatal(err)
	}
	st = mtStatus(t, c, "m")
	if l = st.Legs[2]; l.State != tgt.LegHealthy || l.Fill != nil || st.Generation != 2 {
		t.Fatalf("%+v gen %d", l, st.Generation)
	}
	if sb := mtNewest(mtSuperblocks(t, c, "leg2")); sb.Members[2].State != "healthy" || sb.Generation != 2 ||
		*sb.OwnSlot != 2 {
		t.Fatalf("%+v", sb)
	}
	// A fourth leg is refused: 3 configured legs at most.
	err = c.DnvMirrorAddLeg(ctx, tgt.DnvMirrorAddLegParams{Name: "m", Bdev: "leg3"})
	mtWant(t, "full", err, -int(syscall.ENOSPC), "mirror m already has 3 legs (use replace)")
	err = c.DnvMirrorAddLeg(ctx, tgt.DnvMirrorAddLegParams{Name: "m", Bdev: "leg1"})
	mtWant(t, "twice", err, -int(syscall.EEXIST), "bdev leg1 is already a leg of mirror m")
	err = c.DnvMirrorAddLeg(ctx, tgt.DnvMirrorAddLegParams{Name: "x", Bdev: "leg3"})
	mtWant(t, "absent mirror", err, -int(syscall.ENODEV), "mirror x not found")
}

func TestMirrorAddLegRefusals(t *testing.T) {
	f, c := mtFake(t, 4)
	ctx := context.Background()
	mtAio(t, f, c, "small", 4<<20, 4096)
	mtCreate(t, c, "m", 1, "leg0")
	mtCreate(t, c, "o", 1, "leg1")
	if err := c.DnvMirrorDelete(ctx, "o"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		p    tgt.DnvMirrorAddLegParams
		code int
		msg  string
	}{
		{"absent bdev", tgt.DnvMirrorAddLegParams{Name: "m", Bdev: "nosuch"}, -int(syscall.ENODEV),
			"cannot open bdev nosuch: No such device"},
		{"too small", tgt.DnvMirrorAddLegParams{Name: "m", Bdev: "small"}, -int(syscall.ENOSPC),
			"bdev small is too small: 1024 blocks, 16384 needed"},
		{"superblock", tgt.DnvMirrorAddLegParams{Name: "m", Bdev: "leg1"}, -int(syscall.EEXIST),
			"bdev leg1 holds a dnv_mirror superblock; pass wipe to overwrite it"},
		{"empty bdev", tgt.DnvMirrorAddLegParams{Name: "m", Bdev: ""}, codeInvalidParams,
			"dnv_mirror_add_leg: 'bdev' must be a non-empty string"},
	} {
		mtWant(t, tc.name, c.DnvMirrorAddLeg(ctx, tc.p), tc.code, tc.msg)
	}
	// With wipe, both old slots are zeroed before the leg fills.
	if err := c.DnvMirrorAddLeg(ctx, tgt.DnvMirrorAddLegParams{Name: "m", Bdev: "leg1", Wipe: true}); err != nil {
		t.Fatal(err)
	}
	sl := mtSuperblocks(t, c, "leg1")
	if sl[0].Valid || sl[1].Valid {
		t.Fatalf("not wiped: %+v", sl)
	}
	// A frozen mirror takes no membership change.
	if err := c.DnvMirrorFreeze(ctx, tgt.DnvMirrorFreezeParams{Name: "m"}); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "frozen", c.DnvMirrorAddLeg(ctx, tgt.DnvMirrorAddLegParams{Name: "m", Bdev: "leg2"}),
		-int(syscall.EBUSY), "mirror m is not running")
}

func TestMirrorFailAndReaddLeg(t *testing.T) {
	f, c := mtFake(t, 3)
	ctx := context.Background()
	cr := mtCreate(t, c, "m", 1, "leg0", "leg1")
	if err := c.DnvMirrorFailLeg(ctx, "m", "leg1"); err != nil {
		t.Fatal(err)
	}
	st := mtStatus(t, c, "m")
	l := st.Legs[1]
	if l.State != tgt.LegOut || l.Failure == nil || l.Failure.Reason != mirrorFailRPC || l.MissedRegions.Unknown ||
		l.Bdev != "leg1" || st.Generation != 2 || len(st.Lease.Legs) != 1 {
		t.Fatalf("%+v gen %d", l, st.Generation)
	}
	if sb := mtNewest(mtSuperblocks(t, c, "leg0")); sb.Members[1].State != "out" {
		t.Fatalf("%+v", sb.Members)
	}
	// Failing an out leg changes nothing; the last healthy leg is never failed.
	if err := c.DnvMirrorFailLeg(ctx, "m", cr.Legs[1].UUID); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "last", c.DnvMirrorFailLeg(ctx, "m", "leg0"), -int(syscall.EBUSY),
		"slot 0 is the last healthy leg; it is never failed")
	mtWant(t, "absent leg", c.DnvMirrorFailLeg(ctx, "m", "leg9"), -int(syscall.ENOENT), "mirror m has no leg leg9")
	// A re-add of a leg that went out in this instance catches up its
	// missed map.
	if err := f.SetMirrorMissed("m", "leg1", 4); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.Legs[1].MissedRegions.Count != 4 {
		t.Fatalf("%+v", st.Legs[1])
	}
	f.HoldMirrorProgress(true)
	if err := c.DnvMirrorReaddLeg(ctx, "m", "leg1"); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.Legs[1].State != tgt.LegFilling || st.Legs[1].Fill.Mode != tgt.FillCatchup ||
		st.Legs[1].Fill.Total != 4 || st.DataBitmap.Wanted {
		t.Fatalf("%+v", st.Legs[1])
	}
	mtWant(t, "busy", c.DnvMirrorReaddLeg(ctx, "m", "leg1"), -int(syscall.EBUSY),
		"a membership change of slot 1 is in progress")
	mtWant(t, "remove filling", c.DnvMirrorRemoveLeg(ctx, "m", "leg1"), -int(syscall.EBUSY),
		"slot 1 is filling; fail it first")
	f.HoldMirrorProgress(false)
	if err := f.FinishMirrorWork("m"); err != nil {
		t.Fatal(err)
	}
	// The leg keeps its last failure until its slot is emptied.
	if st = mtStatus(t, c, "m"); st.Legs[1].State != tgt.LegHealthy || st.Legs[1].Failure == nil ||
		st.Legs[1].Failure.Reason != mirrorFailRPC {
		t.Fatalf("%+v", st.Legs[1])
	}
	mtWant(t, "healthy", c.DnvMirrorReaddLeg(ctx, "m", "leg1"), -int(syscall.EALREADY),
		"slot 1 (leg1) is healthy, not out")
	// A leg whose history is unknown (out at a start) is compared, after
	// the data bitmap.
	if err := c.DnvMirrorDelete(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0"}, Term: 2,
		LeaseGroup: mtGroup, Force: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorReaddLeg(ctx, "m", "leg1"); err != nil {
		t.Fatal(err)
	}
	st = mtStatus(t, c, "m")
	if st.Legs[1].State != tgt.LegFilling || st.Legs[1].Fill.Mode != tgt.FillCompare || !st.DataBitmap.Wanted {
		t.Fatalf("%+v %+v", st.Legs[1], st.DataBitmap)
	}
	if err := c.DnvMirrorSetDataRegions(ctx, "m", st.DataBitmap.Token, mtRegions, mtBitmap(2)); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.Legs[1].State != tgt.LegHealthy {
		t.Fatalf("%+v", st.Legs[1])
	}
	// Refusals of a probed bdev.
	mtWant(t, "no superblock", c.DnvMirrorReaddLeg(ctx, "m", "leg2"), -int(syscall.EINVAL),
		"bdev leg2 has no usable superblock (No such file or directory); add it as a new leg")
	mtCreate(t, c, "o", 1, "leg2")
	if err := c.DnvMirrorDelete(ctx, "o"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "o", Legs: []string{"leg2"},
		RegionSize: mtRegion, Term: 1, LeaseGroup: "g2", UUID: mtArrayUUID2, Wipe: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorDelete(ctx, "o"); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "foreign", c.DnvMirrorReaddLeg(ctx, "m", "leg2"), -int(syscall.EINVAL),
		"bdev leg2 belongs to another array")
}

func TestMirrorReaddRefusesAnotherLineage(t *testing.T) {
	f, c := mtFake(t, 2)
	ctx := context.Background()
	mtCreate(t, c, "m", 3, "leg0", "leg1")
	if err := c.DnvMirrorFailLeg(ctx, "m", "leg1"); err != nil {
		t.Fatal(err)
	}
	// Another lineage wrote leg1 meanwhile: a superblock of a newer term,
	// then one of this term with a larger generation.
	writeOwn := func(term, gen uint64) {
		f.w.mu.Lock()
		defer f.w.mu.Unlock()
		m := f.mirrors().byName["m"]
		sb := m.durable
		sb.legUUID, sb.term, sb.generation = m.legs[1].uuid, term, gen
		if !f.mirrorWriteSlot("leg1", int(gen%2), mirrorSBSlot{sb: &sb}) {
			t.Fatal("write")
		}
		m.closeLeg(1)
	}
	writeOwn(9, 100)
	mtWant(t, "newer term", c.DnvMirrorReaddLeg(ctx, "m", "leg1"), -int(syscall.ESTALE),
		"bdev leg1 was written by a newer term (9 > 3)")
	writeOwn(3, 100)
	mtWant(t, "same term", c.DnvMirrorReaddLeg(ctx, "m", "leg1"), -int(syscall.ESTALE),
		"bdev leg1 holds a superblock (term 3, generation 100) not older than the mirror's (term 3, generation 2); "+
			"another start wrote it")
	if b := getBdev(t, c, "leg1"); b.Claimed {
		t.Fatal("a refused re-add keeps the bdev")
	}
	// Its slots corrupted, the leg has no usable superblock.
	if err := f.CorruptSuperblock("leg1", 0); err != nil {
		t.Fatal(err)
	}
	if err := f.CorruptSuperblock("leg1", 1); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "corrupt", c.DnvMirrorReaddLeg(ctx, "m", "leg1"), -int(syscall.EINVAL), "has no usable superblock")
}

func TestMirrorRemoveLeg(t *testing.T) {
	_, c := mtFake(t, 3)
	ctx := context.Background()
	cr := mtCreate(t, c, "m", 1, "leg0", "leg1")
	if err := c.DnvMirrorRemoveLeg(ctx, "m", cr.Legs[1].UUID); err != nil {
		t.Fatal(err)
	}
	st := mtStatus(t, c, "m")
	if st.Legs[1].State != tgt.LegEmpty || st.Legs[1].UUID != "" || st.Generation != 2 {
		t.Fatalf("%+v", st.Legs[1])
	}
	if b := getBdev(t, c, "leg1"); b.Claimed {
		t.Fatal("removed leg stays claimed")
	}
	// The rest no longer lists it; its own copy says removed.
	if sb := mtNewest(mtSuperblocks(t, c, "leg0")); sb.Members[1].State != "empty" {
		t.Fatalf("%+v", sb.Members)
	}
	own := mtNewest(mtSuperblocks(t, c, "leg1"))
	if own.Generation != 2 || own.OwnState != "removed" {
		t.Fatalf("%+v", own)
	}
	// The own copy has the remove superblock's key: not older than the
	// mirror's until the mirror writes another.
	mtWant(t, "readd removed", c.DnvMirrorReaddLeg(ctx, "m", "leg1"), -int(syscall.ESTALE),
		"bdev leg1 holds a superblock (term 1, generation 2) not older than the mirror's")
	if err := c.DnvMirrorStop(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0"}, Term: 1,
		LeaseGroup: mtGroup}); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "readd removed", c.DnvMirrorReaddLeg(ctx, "m", "leg1"), -int(syscall.EPERM),
		"bdev leg1 was removed from this mirror (its superblock says so)")
	// A start given it refuses it as removed.
	if err := c.DnvMirrorDelete(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	_, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0", "leg1"}, Term: 1,
		LeaseGroup: mtGroup})
	mtWant(t, "start removed", err, -int(syscall.ENOENT), "start refused: leg was removed from the array: leg leg1")
	if _, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0"}, Term: 1,
		LeaseGroup: mtGroup}); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "last", c.DnvMirrorRemoveLeg(ctx, "m", "leg0"), -int(syscall.EBUSY),
		"slot 0 is the last healthy leg; it is never removed")
	mtWant(t, "absent", c.DnvMirrorRemoveLeg(ctx, "m", "leg1"), -int(syscall.ENOENT), "mirror m has no leg leg1")
	mtWant(t, "params", c.Call(ctx, tgt.MethodDnvMirrorRemoveLeg, map[string]any{"name": "m"}, nil),
		codeInvalidParams, "dnv_mirror_remove_leg: invalid parameters")
	mtWant(t, "extra", c.Call(ctx, tgt.MethodDnvMirrorRemoveLeg, map[string]any{"name": "m", "leg": "x",
		"bdev": "y"}, nil), codeInvalidParams, "dnv_mirror_remove_leg: invalid parameters")
}

func TestMirrorReplaceLeg(t *testing.T) {
	f, c := mtFake(t, 4)
	ctx := context.Background()
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	f.HoldMirrorProgress(true)
	defer f.HoldMirrorProgress(false)
	p := tgt.DnvMirrorReplaceLegParams{Name: "m", Old: "leg1", New: "leg2", DeadlineS: 600}
	if err := c.DnvMirrorReplaceLeg(ctx, p); err != nil {
		t.Fatal(err)
	}
	st := mtStatus(t, c, "m")
	if st.Legs[2].State != tgt.LegFilling || st.Legs[2].Fill.Mode != tgt.FillCopy || st.Legs[1].State != tgt.LegHealthy {
		t.Fatalf("%+v", st.Legs)
	}
	mtWant(t, "second", c.DnvMirrorReplaceLeg(ctx, tgt.DnvMirrorReplaceLegParams{Name: "m", Old: "leg0",
		New: "leg3", DeadlineS: 600}), -int(syscall.EBUSY), "a replace is already running")
	mtWant(t, "remove new", c.DnvMirrorRemoveLeg(ctx, "m", "leg2"), -int(syscall.EBUSY),
		"slot 2 is filling; fail it first")
	if err := c.DnvMirrorSetDataRegions(ctx, "m", st.DataBitmap.Token, mtRegions, mtBitmap(1, 2)); err != nil {
		t.Fatal(err)
	}
	if err := f.FinishMirrorWork("m"); err != nil {
		t.Fatal(err)
	}
	// The new leg is healthy, then the old one is removed.
	st = mtStatus(t, c, "m")
	if st.Legs[2].State != tgt.LegHealthy || st.Legs[1].State != tgt.LegEmpty || st.Generation != 3 {
		t.Fatalf("%+v gen %d", st.Legs, st.Generation)
	}
	if own := mtNewest(mtSuperblocks(t, c, "leg1")); own.OwnState != "removed" {
		t.Fatalf("%+v", own)
	}
	// A failed new leg is dropped and the old one stays.
	if err := c.DnvMirrorReplaceLeg(ctx, tgt.DnvMirrorReplaceLegParams{Name: "m", Old: "leg0", New: "leg3",
		DeadlineS: 600}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorFailLeg(ctx, "m", "leg3"); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.Legs[1].State != tgt.LegEmpty || st.Legs[0].State != tgt.LegHealthy {
		t.Fatalf("%+v", st.Legs)
	}
	if b := getBdev(t, c, "leg3"); b.Claimed {
		t.Fatal("dropped leg stays claimed")
	}
	for _, tc := range []struct {
		name string
		p    tgt.DnvMirrorReplaceLegParams
		code int
		msg  string
	}{
		{"no old", tgt.DnvMirrorReplaceLegParams{Name: "m", Old: "leg9", New: "leg3", DeadlineS: 1},
			-int(syscall.ENOENT), "mirror m has no leg leg9"},
		{"new is a leg", tgt.DnvMirrorReplaceLegParams{Name: "m", Old: "leg0", New: "leg2", DeadlineS: 1},
			-int(syscall.EEXIST), "bdev leg2 is already a leg of mirror m"},
	} {
		mtWant(t, tc.name, c.DnvMirrorReplaceLeg(ctx, tc.p), tc.code, tc.msg)
	}
	mtWant(t, "no deadline_s", c.Call(ctx, tgt.MethodDnvMirrorReplaceLeg, map[string]any{"name": "m",
		"old": "leg0", "new": "leg3"}, nil), codeInvalidParams, "dnv_mirror_replace_leg: invalid parameters")
}

// A replace's deadline (DESIGN 9.6): a new leg not healthy when it passes is
// dropped, the old leg staying; deadline_s 0 gives none, and the copy goes on
// however long it takes, until the new leg is healthy and the old one gone.
func TestMirrorReplaceDeadline(t *testing.T) {
	f, c := mtFake(t, 4)
	ctx := context.Background()
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	f.HoldMirrorProgress(true)
	defer f.HoldMirrorProgress(false)
	if err := c.DnvMirrorReplaceLeg(ctx, tgt.DnvMirrorReplaceLegParams{Name: "m", Old: "leg1", New: "leg2",
		DeadlineS: 600, Wipe: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.AgeMirrorReplace("m", 599*time.Second); err != nil {
		t.Fatal(err)
	}
	if st := mtStatus(t, c, "m"); st.Legs[2].State != tgt.LegFilling {
		t.Fatalf("before the deadline: %+v", st.Legs)
	}
	if err := f.AgeMirrorReplace("m", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if st := mtStatus(t, c, "m"); st.Legs[2].State != tgt.LegEmpty || st.Legs[1].State != tgt.LegHealthy {
		t.Fatalf("past the deadline: %+v", st.Legs)
	}
	mtWant(t, "no replace", f.AgeMirrorReplace("m", time.Second), -int(syscall.ENOENT),
		"mirror m runs no replace")

	if err := c.DnvMirrorReplaceLeg(ctx, tgt.DnvMirrorReplaceLegParams{Name: "m", Old: "leg1", New: "leg3",
		Wipe: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.AgeMirrorReplace("m", 1000*time.Hour); err != nil {
		t.Fatal(err)
	}
	st := mtStatus(t, c, "m")
	if st.Legs[2].State != tgt.LegFilling || st.Legs[2].Bdev != "leg3" || st.Legs[1].State != tgt.LegHealthy {
		t.Fatalf("no deadline: %+v", st.Legs)
	}
	if err := c.DnvMirrorSetDataRegions(ctx, "m", st.DataBitmap.Token, mtRegions, mtBitmap(1, 2)); err != nil {
		t.Fatal(err)
	}
	if err := f.FinishMirrorWork("m"); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.Legs[2].State != tgt.LegHealthy || st.Legs[1].State != tgt.LegEmpty {
		t.Fatalf("the copy's end: %+v", st.Legs)
	}
}

func TestMirrorSetDataRegionsInPieces(t *testing.T) {
	f, c := mtFake(t, 2)
	ctx := context.Background()
	mtCreate(t, c, "m", 1, "leg0")
	if err := c.DnvMirrorDelete(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	f.HoldMirrorProgress(true)
	defer f.HoldMirrorProgress(false)
	st, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0"}, Term: 2,
		LeaseGroup: mtGroup})
	if err != nil || !st.Resync.Active || st.Resync.Unverified != mtRegions {
		t.Fatalf("%+v %v", st, err)
	}
	bm := mtBitmap(0, 1, 62)
	enc := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	piece := func(off int, b []byte, more bool) error {
		return c.Call(ctx, tgt.MethodDnvMirrorSetDataRegions, map[string]any{"name": "m", "token": 0,
			"region_count": mtRegions, "bitmap": enc(b), "offset": off, "more": more}, nil)
	}
	if err := piece(0, bm[:3], true); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "gap", piece(5, bm[5:], false), codeInvalidParams, "dnv_mirror_set_data_regions: bitmap piece "+
		"at offset 5 does not continue an upload with this token and region_count; start again at offset 0")
	if err := piece(0, bm[:3], true); err != nil {
		t.Fatal(err)
	}
	if err := piece(3, bm[3:], false); err != nil {
		t.Fatal(err)
	}
	// Token 0 narrows the resync to the regions with data.
	if st = mtStatus(t, c, "m"); st.Resync.Unverified != 3 || !st.Resync.Active || st.Resync.Total != 3 {
		t.Fatalf("%+v", st.Resync)
	}
	if err := f.FinishMirrorWork("m"); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.Resync.Active || st.Resync.Unverified != 0 || st.Resync.SourceSlot != -1 {
		t.Fatalf("%+v", st.Resync)
	}
	call := func(over map[string]any) error {
		p := map[string]any{"name": "m", "token": 0, "region_count": mtRegions, "bitmap": enc(bm)}
		for k, v := range over {
			p[k] = v
		}
		return c.Call(ctx, tgt.MethodDnvMirrorSetDataRegions, p, nil)
	}
	for _, tc := range []struct {
		name string
		over map[string]any
		code int
		msg  string
	}{
		{"no regions", map[string]any{"region_count": 0}, codeInvalidParams,
			"dnv_mirror_set_data_regions: 'region_count' must be 1 to 536870912"},
		{"bad base64", map[string]any{"bitmap": "@@"}, codeInvalidParams,
			"dnv_mirror_set_data_regions: 'bitmap' is not valid, non-empty base64"},
		{"empty", map[string]any{"bitmap": ""}, codeInvalidParams, "'bitmap' is not valid, non-empty base64"},
		{"short", map[string]any{"bitmap": enc(bm[:2])}, codeInvalidParams,
			"dnv_mirror_set_data_regions: 'bitmap' has 2 bytes; 63 regions need 8"},
		{"absent", map[string]any{"name": "x"}, -int(syscall.ENODEV), "mirror x not found"},
		{"no wanted", map[string]any{"token": 3}, -int(syscall.ESTALE), "token 3 is stale; no data bitmap is wanted"},
	} {
		mtWant(t, tc.name, call(tc.over), tc.code, tc.msg)
	}
	// Without the hold, the resync of the next unclean start ends with its
	// token-0 bitmap.
	f.HoldMirrorProgress(false)
	if err := c.DnvMirrorDelete(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0"}, Term: 3,
		LeaseGroup: mtGroup}); err != nil {
		t.Fatal(err)
	}
	if err := call(nil); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.Resync.Active {
		t.Fatalf("%+v", st.Resync)
	}
}

func TestMirrorScrubAndOptions(t *testing.T) {
	f, c := mtFake(t, 2)
	ctx := context.Background()
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	if err := f.SetMirrorScrubMismatches("m", []uint64{4, 7}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorScrub(ctx, tgt.DnvMirrorScrubParams{Name: "m", Action: tgt.ScrubStart}); err != nil {
		t.Fatal(err)
	}
	st := mtStatus(t, c, "m")
	if st.Scrub.Active || st.Scrub.Done != mtRegions || st.Scrub.Total != mtRegions || st.Scrub.Mismatches != 2 ||
		len(st.Scrub.Regions) != 2 || st.Scrub.Regions[1] != 7 {
		t.Fatalf("%+v", st.Scrub)
	}
	f.HoldMirrorProgress(true)
	defer f.HoldMirrorProgress(false)
	if err := c.DnvMirrorScrub(ctx, tgt.DnvMirrorScrubParams{Name: "m", Action: tgt.ScrubStart}); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "running", c.DnvMirrorScrub(ctx, tgt.DnvMirrorScrubParams{Name: "m", Action: tgt.ScrubStart}),
		-int(syscall.EBUSY), "a scrub is already running")
	if err := c.DnvMirrorScrub(ctx, tgt.DnvMirrorScrubParams{Name: "m", Action: tgt.ScrubStop}); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.Scrub.Active {
		t.Fatalf("%+v", st.Scrub)
	}
	if err := c.DnvMirrorScrub(ctx, tgt.DnvMirrorScrubParams{Name: "m", Action: tgt.ScrubRepair,
		Regions: []uint64{4}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		p    map[string]any
		code int
		msg  string
	}{
		{"action", map[string]any{"name": "m", "action": "go"}, codeInvalidParams,
			`dnv_mirror_scrub: 'action' must be "start", "stop" or "repair"`},
		{"repair empty", map[string]any{"name": "m", "action": "repair"}, codeInvalidParams,
			"dnv_mirror_scrub: 'repair' needs a non-empty 'regions' list"},
		{"repair range", map[string]any{"name": "n", "action": "repair", "regions": []uint64{99}},
			-int(syscall.ENODEV), "mirror n not found"},
	} {
		mtWant(t, tc.name, c.Call(ctx, tgt.MethodDnvMirrorScrub, tc.p, nil), tc.code, tc.msg)
	}
	f.HoldMirrorProgress(false)
	if err := c.DnvMirrorScrub(ctx, tgt.DnvMirrorScrubParams{Name: "m", Action: tgt.ScrubStop}); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "out of range", c.DnvMirrorScrub(ctx, tgt.DnvMirrorScrubParams{Name: "m", Action: tgt.ScrubRepair,
		Regions: []uint64{99}}), -int(syscall.EINVAL), "region 99 is out of range (63 regions)")
	// Options.
	if err := c.DnvMirrorSetOptions(ctx, tgt.DnvMirrorSetOptionsParams{Name: "m", RateMibS: tgt.Ptr(uint64(0)),
		DeadlineMs: tgt.Ptr(uint32(1500))}); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.RateMibS != 0 || st.DeadlineMs != 1500 {
		t.Fatalf("%+v", st)
	}
	mtWant(t, "deadline 0", c.DnvMirrorSetOptions(ctx, tgt.DnvMirrorSetOptionsParams{Name: "m",
		DeadlineMs: tgt.Ptr(uint32(0))}), codeInvalidParams, "dnv_mirror_set_options: 'deadline_ms' must be at least 1")
	mtWant(t, "absent", c.DnvMirrorSetOptions(ctx, tgt.DnvMirrorSetOptionsParams{Name: "x"}),
		-int(syscall.ENODEV), "mirror x not found")
}

func TestMirrorReadSuperblockOfAnyBdev(t *testing.T) {
	f, c := mtFake(t, 1)
	ctx := context.Background()
	mtAio(t, f, c, "b512", 1<<20, 512)
	mtAio(t, f, c, "tiny", 4096, 4096)
	sl := mtSuperblocks(t, c, "b512")
	if sl[0].Valid || sl[1].Valid || sl[0].Reason != "no magic" || sl[1].Unsupported {
		t.Fatalf("%+v", sl)
	}
	// The members of a slot, in the order dnv_mirror_sbjson.c writes them.
	if k := mtKeys(t, sl[0].Raw); strings.Join(k, " ") != "slot valid reason unsupported unread" {
		t.Fatalf("keys %v", k)
	}
	mtCreate(t, c, "m", 1, "leg0")
	sl = mtSuperblocks(t, c, "leg0")
	if k := mtKeys(t, sl[1].Raw); strings.Join(k, " ") != "slot valid major minor array_uuid leg_uuid own_slot "+
		"own_state term instance generation flags orderly_stop saved_maps forced block_size region_blocks "+
		"data_offset_blocks data_blocks map_area_bytes resync_source members forced_start saved unread" {
		t.Fatalf("keys %v", k)
	}
	if !strings.Contains(string(sl[1].Raw), `"resync_source":null`) ||
		!strings.Contains(string(sl[1].Raw), `{"slot":1,"uuid":null,"state":"empty"}`) ||
		!strings.Contains(string(sl[1].Raw), `"saved":{"term":0,"instance":"`+nullUUID+`"`) {
		t.Fatalf("%s", sl[1].Raw)
	}
	// A leg the running mirror holds reads too; a corrupt slot says why.
	if err := f.CorruptSuperblock("leg0", 1); err != nil {
		t.Fatal(err)
	}
	sl = mtSuperblocks(t, c, "leg0")
	if sl[1].Valid || !strings.HasPrefix(sl[1].Reason, "bad CRC (stored 0x") {
		t.Fatalf("%+v", sl)
	}
	if err := f.CorruptSuperblock("leg0", 2); tgt.ErrnoOf(err) != syscall.EINVAL {
		t.Fatalf("%v", err)
	}
	read := func(bdev string) error {
		return c.Call(ctx, tgt.MethodDnvMirrorReadSuperblock, map[string]any{"bdev": bdev}, nil)
	}
	mtWant(t, "absent", read("nosuch"), -int(syscall.ENODEV), "no bdev named nosuch")
	mtWant(t, "tiny", read("tiny"), -int(syscall.EINVAL),
		"tiny (1 blocks of 4096 bytes) cannot hold the two 4096-byte superblock slots")
	// A slot is read as whole blocks: a block larger than a slot is refused.
	mtAio(t, f, c, "b8k", 1<<20, 8192)
	mtWant(t, "8 KiB blocks", read("b8k"), -int(syscall.EINVAL),
		"b8k (128 blocks of 8192 bytes) cannot hold the two 4096-byte superblock slots")
	mtWant(t, "empty", read(""), codeInvalidParams, "dnv_mirror_read_superblock: 'bdev' must be a non-empty string")
	f.Media().RemoveFile("/b512")
	mtWant(t, "read error", read("b512"), -int(syscall.EIO), "the reads of both superblock slots of b512 failed")
	if !tgt.IsRead(tgt.MethodDnvMirrorReadSuperblock) {
		t.Fatal("a read")
	}
}

func TestMirrorLeaseCheckExcludesALegThatFails(t *testing.T) {
	f, c := mtFake(t, 2)
	ctx := context.Background()
	if err := c.BdevErrorCreate(ctx, tgt.BdevErrorCreateParams{BaseName: "leg1"}); err != nil {
		t.Fatal(err)
	}
	ee := tgt.ErrorBdevPrefix + "leg1"
	mtCreate(t, c, "m", 1, "leg0", ee)
	if err := c.BdevErrorInjectError(ctx, tgt.BdevErrorInjectErrorParams{Name: ee, IoType: "read",
		ErrorType: "failure", Num: 1}); err != nil {
		t.Fatal(err)
	}
	st := mtStatus(t, c, "m")
	if st.Legs[1].State != tgt.LegOut || st.Legs[1].Failure.Reason != mirrorFailProbe || st.Generation != 2 {
		t.Fatalf("%+v", st.Legs[1])
	}
	// The last healthy leg failing its probe loses the lease.
	f.Media().RemoveFile("/leg0")
	if st = mtStatus(t, c, "m"); st.State != tgt.MirrorFrozen || st.Lease.Held {
		t.Fatalf("%+v", st)
	}
}

func TestMirrorLegHotRemove(t *testing.T) {
	_, c := mtFake(t, 2)
	ctx := context.Background()
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	if err := c.BdevAioDelete(ctx, "leg1"); err != nil {
		t.Fatal(err)
	}
	st := mtStatus(t, c, "m")
	if l := st.Legs[1]; l.State != tgt.LegOut || l.Bdev != "" || l.Failure.Reason != mirrorFailRemove ||
		l.MsSinceContact != nil {
		t.Fatalf("%+v", l)
	}
	// The leg comes back under its name: a re-add finds its slot by its
	// superblock.
	if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "leg1", Filename: "/leg1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorReaddLeg(ctx, "m", "leg1"); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorSetDataRegions(ctx, "m", mtStatus(t, c, "m").DataBitmap.Token, mtRegions,
		mtBitmap(1)); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.Legs[1].State != tgt.LegHealthy || st.Legs[1].Bdev != "leg1" {
		t.Fatalf("%+v", st.Legs[1])
	}
	if err := c.BdevAioDelete(ctx, "leg0"); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevAioDelete(ctx, "leg1"); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.State != tgt.MirrorFrozen || st.Lease.Held {
		t.Fatalf("last leg removed: %+v", st)
	}
}

func TestMirrorDataOutlivesTheInstance(t *testing.T) {
	f, c := mtFake(t, 2)
	ctx := context.Background()
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	f.w.mu.Lock()
	med, err := f.mediumOf("m", ioWrite)
	if err == nil {
		med.Put("probe", "written")
	}
	f.w.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Restart(); err != nil {
		t.Fatal(err)
	}
	for _, leg := range []string{"leg0", "leg1"} {
		if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: leg, Filename: "/" + leg}); err != nil {
			t.Fatal(err)
		}
	}
	// A crash wrote nothing: the start is unclean, and the data is there.
	st, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0", "leg1"}, Term: 2,
		LeaseGroup: mtGroup})
	if err != nil || st.CleanStart {
		t.Fatalf("%+v %v", st, err)
	}
	f.w.mu.Lock()
	med, err = f.mediumOf("m", ioRead)
	f.w.mu.Unlock()
	if err != nil || med.Get("probe") != "written" {
		t.Fatalf("%v %v", med, err)
	}
	// A frozen mirror takes no IO.
	if err := c.DnvMirrorFreeze(ctx, tgt.DnvMirrorFreezeParams{Name: "m"}); err != nil {
		t.Fatal(err)
	}
	f.w.mu.Lock()
	_, err = f.mediumOf("m", ioWrite)
	f.w.mu.Unlock()
	if rpcCode(err) != -int(syscall.EIO) {
		t.Fatalf("%v", err)
	}
}

func TestMirrorFailMirrorLegLever(t *testing.T) {
	f, c := mtFake(t, 2)
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	if err := f.FailMirrorLeg("m", "leg0"); err != nil {
		t.Fatal(err)
	}
	st := mtStatus(t, c, "m")
	if st.Legs[0].State != tgt.LegOut || st.Legs[0].Failure.Reason != mirrorFailWrite || st.NoOrderly {
		t.Fatalf("%+v", st)
	}
	// The last healthy leg is never failed: the write fails up.
	if err := f.FailMirrorLeg("m", "leg1"); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.Legs[1].State != tgt.LegHealthy || !st.NoOrderly {
		t.Fatalf("%+v", st)
	}
	// Without an orderly stop the superblocks keep no mark.
	if err := c.DnvMirrorStop(context.Background(), "m"); err != nil {
		t.Fatal(err)
	}
	if sb := mtNewest(mtSuperblocks(t, c, "leg1")); sb.OrderlyStop {
		t.Fatalf("%+v", sb)
	}
	if err := f.FailMirrorLeg("x", "leg0"); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("%v", err)
	}
	if err := f.SetMirrorMissed("x", "leg0", 1); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("%v", err)
	}
}

func TestMirrorCleanStartKeepsTheSavedMaps(t *testing.T) {
	f, c := mtFake(t, 2)
	ctx := context.Background()
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	if err := c.DnvMirrorFailLeg(ctx, "m", "leg1"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetMirrorMissed("m", "leg1", 6); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorStop(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	if sb := mtNewest(mtSuperblocks(t, c, "leg0")); sb.Saved.MapsPresent != 2 {
		t.Fatalf("%+v", sb)
	}
	st, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0", "leg1"}, Term: 1,
		LeaseGroup: mtGroup})
	if err != nil || !st.CleanStart || st.Legs[1].State != tgt.LegOut || st.Legs[1].MissedRegions.Count != 6 ||
		st.Legs[1].MissedRegions.Unknown {
		t.Fatalf("%+v %v", st, err)
	}
	f.HoldMirrorProgress(true)
	defer f.HoldMirrorProgress(false)
	if err := c.DnvMirrorReaddLeg(ctx, "m", "leg1"); err != nil {
		t.Fatal(err)
	}
	if st = mtStatus(t, c, "m"); st.Legs[1].Fill.Mode != tgt.FillCatchup || st.Legs[1].Fill.Total != 6 {
		t.Fatalf("%+v", st.Legs[1])
	}
}

// A create zeroes the start of the data area of every leg before it writes
// a superblock: a store an earlier array held there does not load from the
// new one, and a leg that fails the zeroing fails the create with no
// superblock slot of any leg written (a leg keeps the superblocks another
// array left there) and no mirror registered. A create refused before its
// writes writes nothing.
func TestMirrorCreateZeroesTheDataHead(t *testing.T) {
	t.Run("zeroed", func(t *testing.T) {
		// A CN-role fake: auto examine off, as a load needs.
		f, c := startFake(t, Options{Role: RoleCN})
		mtAio(t, f, c, "leg0", mtLegSize, 4096)
		ctx := context.Background()
		mtCreate(t, c, "m", 1, "leg0")
		if _, err := c.BdevLvolCreateLvstore(ctx, tgt.BdevLvolCreateLvstoreParams{BdevName: "m",
			LvsName: "s", ClusterSz: 1 << 20, ClearMethod: tgt.ClearMethodNone}); err != nil {
			t.Fatal(err)
		}
		if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
			t.Fatal(err)
		}
		if err := c.DnvMirrorStop(ctx, "m"); err != nil {
			t.Fatal(err)
		}
		// Refused before its writes: the leg still holds array m and its store.
		_, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "n", Legs: []string{"leg0"},
			RegionSize: mtRegion, Term: 2, LeaseGroup: mtGroup})
		mtWant(t, "no wipe", err, -int(syscall.EEXIST), "pass wipe")
		if _, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0"},
			Term: 1, LeaseGroup: mtGroup}); err != nil {
			t.Fatal(err)
		}
		res, err := c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "m"}, 0)
		if err != nil || res.Name != "s" {
			t.Fatalf("%+v %v", res, err)
		}
		if err := c.BdevLvolUnloadLvstore(ctx, tgt.BdevLvolUnloadLvstoreParams{LvsName: "s"}); err != nil {
			t.Fatal(err)
		}
		if err := c.DnvMirrorStop(ctx, "m"); err != nil {
			t.Fatal(err)
		}
		if _, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "n", Legs: []string{"leg0"},
			RegionSize: mtRegion, Term: 2, LeaseGroup: mtGroup, Wipe: true}); err != nil {
			t.Fatal(err)
		}
		_, err = c.BdevLvolLoadLvstore(ctx, tgt.BdevLvolLoadLvstoreParams{BdevName: "n"}, 0)
		if tgt.ErrnoOf(err) != syscall.EILSEQ {
			t.Fatalf("load over the new array: %v", err)
		}
	})
	t.Run("the zeroing fails", func(t *testing.T) {
		// Both legs hold array x's superblocks, which a create with wipe
		// overwrites: generation 1 in slot B and the stop's generation 2 in
		// slot A. After the failed zeroing each leg still holds both, so the
		// create wrote no superblock slot of either leg, the one that failed
		// the zeroing or the other.
		_, c := mtFake(t, 2)
		ctx := context.Background()
		x := mtCreate(t, c, "x", 1, "leg0", "leg1")
		if err := c.DnvMirrorStop(ctx, "x"); err != nil {
			t.Fatal(err)
		}
		mtErrorLegs(t, c, "leg1")
		legs := []string{"leg0", "EE_leg1"}
		holdsX := func(when string) {
			t.Helper()
			for _, leg := range legs {
				sl := mtSuperblocks(t, c, leg)
				for i, gen := range []uint64{2, 1} {
					if !sl[i].Valid || sl[i].ArrayUUID != x.UUID || sl[i].Generation != gen {
						t.Fatalf("%s, %s slot %d: valid %v array %s generation %d, want array %s "+
							"generation %d", when, leg, i, sl[i].Valid, sl[i].ArrayUUID, sl[i].Generation,
							x.UUID, gen)
					}
				}
			}
		}
		holdsX("before the create")
		if err := c.BdevErrorInjectError(ctx, tgt.BdevErrorInjectErrorParams{Name: "EE_leg1",
			IoType: "write", ErrorType: "failure", Num: 1}); err != nil {
			t.Fatal(err)
		}
		_, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "m", Legs: legs,
			RegionSize: mtRegion, Term: 2, LeaseGroup: mtGroup, Wipe: true})
		mtWant(t, "zeroing", err, -int(syscall.EIO),
			"zeroing the start of the data area failed on leg EE_leg1")
		holdsX("after the create")
		if st, err := c.GetMirror(ctx, "m"); err != nil || st != nil {
			t.Fatalf("%+v %v", st, err)
		}
		// The next create, its leg writing again, stands.
		if _, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "m", Legs: legs,
			RegionSize: mtRegion, Term: 2, LeaseGroup: mtGroup, Wipe: true}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a base with Write Zeroes of its own", func(t *testing.T) {
		// An aio bdev made with fallocate has Write Zeroes: the error bdev
		// over it passes the zeroing on unfailed, and the armed write
		// failure meets the create's next write, slot A's zeros, which go
		// to every leg all the same: leg2 loses the stop superblock another
		// array left in its slot A.
		f, c := mtFake(t, 1)
		ctx := context.Background()
		f.Media().AddFile("/leg1", mtLegSize, 4096)
		if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "leg1", Filename: "/leg1",
			Fallocate: true}); err != nil {
			t.Fatal(err)
		}
		mtAio(t, f, c, "leg2", mtLegSize, 4096)
		mtCreate(t, c, "x", 1, "leg2")
		if err := c.DnvMirrorStop(ctx, "x"); err != nil {
			t.Fatal(err)
		}
		if sl := mtSuperblocks(t, c, "leg2"); !sl[0].Valid {
			t.Fatalf("leg2 before the create: %+v", sl)
		}
		mtErrorLegs(t, c, "leg1")
		if err := c.BdevErrorInjectError(ctx, tgt.BdevErrorInjectErrorParams{Name: "EE_leg1",
			IoType: "write", ErrorType: "failure", Num: 1}); err != nil {
			t.Fatal(err)
		}
		legs := []string{"leg0", "EE_leg1", "leg2"}
		_, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "m", Legs: legs,
			RegionSize: mtRegion, Term: 2, LeaseGroup: mtGroup, Wipe: true})
		mtWant(t, "slot A", err, -int(syscall.EIO), "zeroing superblock slot A failed on leg EE_leg1")
		if sl := mtSuperblocks(t, c, "leg2"); sl[0].Valid {
			t.Fatalf("leg2's slot A after the create: %+v", sl)
		}
		if _, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "m", Legs: legs,
			RegionSize: mtRegion, Term: 2, LeaseGroup: mtGroup, Wipe: true}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestMirrorSavedMapHoldsOnlyBelowItsBound(t *testing.T) {
	for _, written := range []bool{false, true} {
		t.Run(fmt.Sprintf("written %v", written), func(t *testing.T) {
			f, c := mtFake(t, 2)
			ctx := context.Background()
			mtCreate(t, c, "m", 1, "leg0", "leg1")
			if err := c.DnvMirrorFailLeg(ctx, "m", "leg1"); err != nil {
				t.Fatal(err)
			}
			if err := f.SetMirrorMissed("m", "leg1", 6); err != nil {
				t.Fatal(err)
			}
			if err := c.DnvMirrorStop(ctx, "m"); err != nil {
				t.Fatal(err)
			}
			stop := mtNewest(mtSuperblocks(t, c, "leg0"))
			// A start without leg1 loads its saved map, bound to the
			// stop's key.
			st, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0"},
				Term: 1, LeaseGroup: mtGroup})
			if err != nil || !st.CleanStart || st.Legs[1].MissedRegions.Count != 6 || st.Legs[1].Bdev != "" {
				t.Fatalf("%+v %v", st, err)
			}
			if written {
				// Another lineage wrote leg1 at the stop's key.
				f.w.mu.Lock()
				med, err := f.mediumOf("leg1", ioWrite)
				if err == nil {
					a := mirrorAreaOf(med, false)
					sb, _ := a.pick()
					c := *sb
					c.generation = stop.Generation
					a.slots[c.generation%2] = mirrorSBSlot{sb: &c}
				}
				f.w.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
			}
			f.HoldMirrorProgress(true)
			defer f.HoldMirrorProgress(false)
			if err := c.DnvMirrorReaddLeg(ctx, "m", "leg1"); err != nil {
				t.Fatal(err)
			}
			want := tgt.FillCatchup
			if written {
				want = tgt.FillCompare
			}
			if st = mtStatus(t, c, "m"); st.Legs[1].Fill == nil || st.Legs[1].Fill.Mode != want {
				t.Fatalf("%+v", st.Legs[1])
			}
		})
	}
}

// A clean start gives no saved map to a given out leg with an unread slot:
// that slot may hold a superblock of another lineage, so the leg's history
// is unknown and its re-add, which probes nothing, compares. Read in full,
// the leg gets its map.
func TestMirrorCleanStartGivenLegWithAnUnreadSlotHasNoMap(t *testing.T) {
	for _, unread := range []bool{false, true} {
		t.Run(fmt.Sprintf("unread %v", unread), func(t *testing.T) {
			f, c := mtFake(t, 2)
			ctx := context.Background()
			mtErrorLegs(t, c, "leg0", "leg1")
			const e0, e1 = "EE_leg0", "EE_leg1"
			mtCreate(t, c, "m", 1, e0, e1)
			if err := c.DnvMirrorFailLeg(ctx, "m", e1); err != nil {
				t.Fatal(err)
			}
			if err := f.SetMirrorMissed("m", e1, 6); err != nil {
				t.Fatal(err)
			}
			if err := c.DnvMirrorStop(ctx, "m"); err != nil {
				t.Fatal(err)
			}
			if unread {
				mtArmRead(t, c, e1, 1)
			}
			st, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{e0, e1}, Term: 1,
				LeaseGroup: mtGroup})
			if err != nil || !st.CleanStart || st.Legs[1].State != tgt.LegOut || st.Legs[1].Bdev != e1 ||
				st.Legs[1].MissedRegions.Unknown != unread || !unread && st.Legs[1].MissedRegions.Count != 6 {
				t.Fatalf("%+v %v", st, err)
			}
			f.HoldMirrorProgress(true)
			defer f.HoldMirrorProgress(false)
			if err := c.DnvMirrorReaddLeg(ctx, "m", e1); err != nil {
				t.Fatal(err)
			}
			want := tgt.FillCatchup
			if unread {
				want = tgt.FillCompare
			}
			if st = mtStatus(t, c, "m"); st.Legs[1].Fill == nil || st.Legs[1].Fill.Mode != want {
				t.Fatalf("%+v", st.Legs[1])
			}
		})
	}
}

func TestMirrorHoldMirrorProgressKeepsNoFake(t *testing.T) {
	f := New(Options{})
	f.HoldMirrorProgress(true)
	if !f.mirrorProgressHeld() {
		t.Fatal("not held")
	}
	f.HoldMirrorProgress(false)
	if f.mirrorProgressHeld() {
		t.Fatal("still held")
	}
	f.HoldMirrorProgress(true)
	k := weak.Make(f)
	f = nil
	// The entry goes with its fake.
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		runtime.GC()
		mirrorProgress.Lock()
		_, ok := mirrorProgress.held[k]
		mirrorProgress.Unlock()
		if !ok {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the entry of a fake that is gone is left")
		}
	}
}

// The test lever SetMirrorListedState changes the state the mirror lists
// and nothing else.
func TestMirrorSetListedState(t *testing.T) {
	f, c := mtFake(t, 2)
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	if err := f.SetMirrorListedState("m", tgt.MirrorStopping); err != nil {
		t.Fatal(err)
	}
	if st := mtStatus(t, c, "m"); st.State != tgt.MirrorStopping || st.Term != 1 ||
		len(st.Legs) == 0 {
		t.Fatalf("%+v", st)
	}
	if err := f.SetMirrorListedState("m", ""); err != nil {
		t.Fatal(err)
	}
	if st := mtStatus(t, c, "m"); st.State != tgt.MirrorRunning {
		t.Fatalf("%+v", st)
	}
	if err := f.SetMirrorListedState("none", tgt.MirrorStopping); err == nil {
		t.Fatal("a lever on no mirror")
	}
}

// mtStart starts mirror "m" of mtGroup over legs with p's other params.
func mtStart(c *tgt.Client, p tgt.DnvMirrorStartParams, legs ...string) (*tgt.MirrorStatus, error) {
	p.Name, p.Legs, p.LeaseGroup = "m", legs, mtGroup
	return c.DnvMirrorStart(context.Background(), p)
}

// mtDelete deletes mirror name.
func mtDelete(t *testing.T, c *tgt.Client, name string) {
	t.Helper()
	if err := c.DnvMirrorDelete(context.Background(), name); err != nil {
		t.Fatal(err)
	}
}

// A start given the array UUID refuses the first given leg of another
// array, whatever the other legs carry; without it the array is the one most
// legs carry. A uuid that is not one is a param refusal; the null UUID is
// the start's refusal.
func TestMirrorStartExpectedUUID(t *testing.T) {
	_, c := mtFake(t, 4)
	ctx := context.Background()
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	mtDelete(t, c, "m")
	if _, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "o", Legs: []string{"leg2", "leg3"},
		RegionSize: mtRegion, Term: 1, LeaseGroup: "other", UUID: mtArrayUUID2}); err != nil {
		t.Fatal(err)
	}
	mtDelete(t, c, "o")
	x := tgt.DnvMirrorStartParams{Term: 2, UUID: mtArrayUUID}
	foreign := func(leg string) string { return "start refused: leg belongs to another array: leg " + leg }
	_, err := mtStart(c, x, "leg0", "leg1", "leg2")
	mtWant(t, "two of X, one of Y", err, -int(syscall.EINVAL), foreign("leg2"))
	_, err = mtStart(c, x, "leg0", "leg2", "leg3")
	mtWant(t, "one of X, two of Y", err, -int(syscall.EINVAL), foreign("leg2"))
	_, err = mtStart(c, tgt.DnvMirrorStartParams{Term: 2}, "leg0", "leg2", "leg3")
	mtWant(t, "one of X, two of Y, no uuid", err, -int(syscall.EINVAL), foreign("leg0"))
	_, err = mtStart(c, x, "leg3", "leg2")
	mtWant(t, "every leg of Y", err, -int(syscall.EINVAL), foreign("leg3"))
	err = c.Call(ctx, tgt.MethodDnvMirrorStart, map[string]any{"name": "m", "legs": []string{"leg0"},
		"term": 2, "lease_group": mtGroup, "uuid": "x-1"}, nil)
	mtWant(t, "not a uuid", err, codeInvalidParams, "dnv_mirror_start: 'uuid' is not a UUID: x-1")
	_, err = mtStart(c, tgt.DnvMirrorStartParams{Term: 2, UUID: nullUUID}, "leg0", "leg1")
	mtWant(t, "null uuid", err, -int(syscall.EINVAL), "nothing written: uuid must not be the null uuid")
	st, err := mtStart(c, tgt.DnvMirrorStartParams{Term: 2, UUID: strings.ToUpper(mtArrayUUID)}, "leg0", "leg1")
	if err != nil || st.UUID != mtArrayUUID || st.State != tgt.MirrorRunning {
		t.Fatalf("every leg of X: %+v %v", st, err)
	}
}

// min_term: an ordinary start whose newest superblock is older is refused
// with ERANGE, naming no leg, after the refusals that name a leg; a forced
// start ignores it.
func TestMirrorStartMinTerm(t *testing.T) {
	_, c := mtFake(t, 3)
	mtCreate(t, c, "m", 7, "leg0", "leg1")
	mtDelete(t, c, "m")
	_, err := mtStart(c, tgt.DnvMirrorStartParams{Term: 9, MinTerm: 9}, "leg0", "leg1")
	mtWant(t, "below", err, -int(syscall.ERANGE), "nothing written: start refused: the newest superblock "+
		"among the given legs is of term 7, below the group's forced-start term 9")
	_, err = mtStart(c, tgt.DnvMirrorStartParams{Term: 9, MinTerm: 9}, "leg0")
	mtWant(t, "below, a leg missing", err, -int(syscall.ERANGE), "below the group's forced-start term 9")
	for _, min := range []uint64{7, 0} {
		if _, err := mtStart(c, tgt.DnvMirrorStartParams{Term: 9, MinTerm: min}, "leg0", "leg1"); err != nil {
			t.Fatalf("min_term %d: %v", min, err)
		}
		mtDelete(t, c, "m")
	}
	st, err := mtStart(c, tgt.DnvMirrorStartParams{Term: 10, MinTerm: 20}, "leg0", "leg1")
	mtWant(t, "below", err, -int(syscall.ERANGE), "of term 9, below the group's forced-start term 20")
	st, err = mtStart(c, tgt.DnvMirrorStartParams{Term: 10, Force: true, MinTerm: 20}, "leg0")
	if err != nil || !st.Forced {
		t.Fatalf("forced: %+v %v", st, err)
	}
	// A removed leg is refused as removed first.
	mtDelete(t, c, "m")
	if _, err := mtStart(c, tgt.DnvMirrorStartParams{Term: 10}, "leg0", "leg1"); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorRemoveLeg(context.Background(), "m", "leg1"); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorStop(context.Background(), "m"); err != nil {
		t.Fatal(err)
	}
	_, err = mtStart(c, tgt.DnvMirrorStartParams{Term: 10, MinTerm: 20}, "leg0", "leg1")
	mtWant(t, "removed first", err, -int(syscall.ENOENT), "leg was removed from the array: leg leg1")
}

// mtErrorLegs puts an error bdev over each leg.
func mtErrorLegs(t *testing.T, c *tgt.Client, legs ...string) {
	t.Helper()
	for _, l := range legs {
		if err := c.BdevErrorCreate(context.Background(), tgt.BdevErrorCreateParams{BaseName: l}); err != nil {
			t.Fatal(err)
		}
	}
}

// mtArmRead arms n read errors on error bdev name.
func mtArmRead(t *testing.T, c *tgt.Client, name string, n uint32) {
	t.Helper()
	if err := c.BdevErrorInjectError(context.Background(), tgt.BdevErrorInjectErrorParams{Name: name,
		IoType: "read", ErrorType: "failure", Num: n}); err != nil {
		t.Fatal(err)
	}
}

// A slot whose read fails is unread: the read call answers it so and the
// other slot; a start refuses a leg it would keep healthy with one, unless
// it is a forced start that keeps that leg alone; a create, an add, a
// re-add and a replace refuse it; both slots failing is a leg unreadable.
func TestMirrorSlotUnread(t *testing.T) {
	_, c := mtFake(t, 3)
	ctx := context.Background()
	mtErrorLegs(t, c, "leg0", "leg1", "leg2")
	const e0, e1, e2 = "EE_leg0", "EE_leg1", "EE_leg2"
	mtCreate(t, c, "m", 1, e0, e1)
	if err := c.DnvMirrorStop(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	mtArmRead(t, c, e0, 1)
	sl := mtSuperblocks(t, c, e0)
	if !sl[0].Unread || sl[0].Valid || sl[0].Reason != "read error" || !sl[1].Valid || sl[1].Unread {
		t.Fatalf("%+v", sl)
	}
	const unread = "start refused: leg has a superblock slot that could not be read; only a forced start " +
		"from this leg alone may use it: leg EE_leg0"
	mtArmRead(t, c, e0, 1)
	_, err := mtStart(c, tgt.DnvMirrorStartParams{Term: 2}, e0, e1)
	mtWant(t, "ordinary", err, -int(syscall.EIO), "nothing written: "+unread)
	mtArmRead(t, c, e0, 1)
	_, err = mtStart(c, tgt.DnvMirrorStartParams{Term: 2, Force: true}, e0, e1)
	mtWant(t, "forced, both kept", err, -int(syscall.EIO), unread)
	mtArmRead(t, c, e0, 1)
	st, err := mtStart(c, tgt.DnvMirrorStartParams{Term: 2, Force: true}, e0)
	if err != nil || !st.Forced || st.Legs[0].State != tgt.LegHealthy || st.Legs[1].State != tgt.LegOut {
		t.Fatalf("forced from the leg alone: %+v %v", st, err)
	}
	// The leg operations refuse a leg with an unread slot.
	const slotNotRead = "a superblock slot could not be read"
	mtArmRead(t, c, e1, 1)
	mtWant(t, "re-add", c.DnvMirrorReaddLeg(ctx, "m", e1), -int(syscall.EIO), slotNotRead)
	mtArmRead(t, c, e2, 1)
	mtWant(t, "add", c.DnvMirrorAddLeg(ctx, tgt.DnvMirrorAddLegParams{Name: "m", Bdev: e2, Wipe: true}),
		-int(syscall.EIO), slotNotRead)
	mtArmRead(t, c, e2, 1)
	mtWant(t, "replace", c.DnvMirrorReplaceLeg(ctx, tgt.DnvMirrorReplaceLegParams{Name: "m", Old: st.Legs[1].UUID,
		New: e2, Wipe: true}), -int(syscall.EIO), slotNotRead)
	if st := mtStatus(t, c, "m"); st.Legs[1].State != tgt.LegOut || st.Legs[2].State != tgt.LegEmpty {
		t.Fatalf("%+v", st.Legs)
	}
	if err := c.DnvMirrorStop(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	// The newest superblock calls the leg out: an ordinary start runs, clean
	// as the healthy leg alone decides.
	mtArmRead(t, c, e1, 1)
	st, err = mtStart(c, tgt.DnvMirrorStartParams{Term: 2}, e0, e1)
	if err != nil || !st.CleanStart || st.Legs[1].State != tgt.LegOut {
		t.Fatalf("an out leg with an unread slot: %+v %v", st, err)
	}
	if err := c.DnvMirrorStop(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	// The one healthy leg with an unread slot, no force.
	mtArmRead(t, c, e0, 1)
	_, err = mtStart(c, tgt.DnvMirrorStartParams{Term: 2}, e0, e1)
	mtWant(t, "the one healthy leg", err, -int(syscall.EIO), unread)
	// Both slots unread: the leg is unreadable.
	mtArmRead(t, c, e0, 2)
	_, err = mtStart(c, tgt.DnvMirrorStartParams{Term: 2}, e0, e1)
	mtWant(t, "both", err, -int(syscall.EIO), "nothing written: start refused: leg unreadable (read error, "+
		"no valid superblock, or newer major version): leg EE_leg0")
	mtArmRead(t, c, e0, 2)
	mtWant(t, "read both", c.Call(ctx, tgt.MethodDnvMirrorReadSuperblock, map[string]any{"bdev": e0}, nil),
		-int(syscall.EIO), "the reads of both superblock slots of EE_leg0 failed")
	// A create over a leg with an unread slot, wipe or not.
	mtArmRead(t, c, e2, 1)
	_, err = c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "n", Legs: []string{e2}, RegionSize: mtRegion,
		Term: 1, LeaseGroup: "n", Wipe: true})
	mtWant(t, "create", err, -int(syscall.EIO), "cannot read the superblock area of leg EE_leg2: "+slotNotRead)
}

// A dry run answers what the start would decide, as a result: it registers
// nothing, claims no leg, writes nothing, and a leg another mirror holds
// reads too.
func TestMirrorStartDryRun(t *testing.T) {
	f, c := mtFake(t, 3)
	ctx := context.Background()
	cr := mtCreate(t, c, "m", 1, "leg0", "leg1")
	mtDelete(t, c, "m")
	dry := func(p tgt.DnvMirrorStartParams, legs ...string) *tgt.MirrorStartDryRun {
		t.Helper()
		p.Name, p.Legs, p.LeaseGroup = "m", legs, mtGroup
		r, err := c.DnvMirrorStartDryRun(ctx, p)
		if err != nil || !r.DryRun || r.Name != "m" || r.Term != p.Term || r.Force != p.Force ||
			len(r.Legs) != len(legs) {
			t.Fatalf("dry run: %+v %v", r, err)
		}
		mtWant(t, "nothing registered", c.Call(ctx, tgt.MethodDnvMirrorGet, map[string]any{"name": "m"}, nil),
			-int(syscall.ENODEV), "no mirror named m")
		for _, l := range legs {
			if b := getBdev(t, c, l); b != nil && b.Claimed {
				t.Fatalf("%s claimed by a dry run", l)
			}
		}
		return r
	}
	// It equals the real start: a healthy leg missing.
	before := [2]string{string(mtSuperblocks(t, c, "leg0")[0].Raw), string(mtSuperblocks(t, c, "leg0")[1].Raw)}
	r := dry(tgt.DnvMirrorStartParams{Term: 2, UUID: mtArrayUUID}, "leg0")
	after := mtSuperblocks(t, c, "leg0")
	if before != [2]string{string(after[0].Raw), string(after[1].Raw)} {
		t.Fatal("a dry run wrote a superblock")
	}
	_, err := mtStart(c, tgt.DnvMirrorStartParams{Term: 2, UUID: mtArrayUUID}, "leg0")
	if r.WouldStart || r.Refusal == nil || r.Refusal.Errno != -int(syscall.EAGAIN) ||
		r.Refusal.Verdict != "healthy legs missing" || r.Refusal.Bdev != "" ||
		"nothing written: "+r.Refusal.Message != asTgtError(t, err).Message ||
		len(r.LeftOut) != 1 || r.LeftOut[0] != cr.Legs[1].UUID || r.ArrayUUID != mtArrayUUID ||
		r.Newest == nil || r.Newest.Bdev != "leg0" || r.Legs[0].Read != "ok" || r.Legs[0].Slot != nil {
		t.Fatalf("missing: %+v %+v", r, r.Refusal)
	}
	if !tgt.IsErrno(r.RefusalError(), syscall.EAGAIN) {
		t.Fatalf("%v", r.RefusalError())
	}
	// A start that runs.
	r = dry(tgt.DnvMirrorStartParams{Term: 2}, "leg1", "leg0")
	if !r.WouldStart || r.Refusal != nil || r.Clean || len(r.LeftOut) != 0 || *r.Legs[0].Slot != 1 ||
		r.Legs[0].State != tgt.LegHealthy || *r.Legs[1].Slot != 0 || r.Legs[1].LegUUID != cr.Legs[0].UUID {
		t.Fatalf("runs: %+v", r)
	}
	st, err := mtStart(c, tgt.DnvMirrorStartParams{Term: 2}, "leg1", "leg0")
	if err != nil || st.Legs[0].State != tgt.LegHealthy || st.Legs[1].State != tgt.LegHealthy {
		t.Fatalf("%+v %v", st, err)
	}
	// While the mirror holds the legs, a dry run under another name reads
	// them; under its own name it is refused, the legs read all the same.
	r2, err := c.DnvMirrorStartDryRun(ctx, tgt.DnvMirrorStartParams{Name: "m2", Legs: []string{"leg0", "leg1"},
		Term: 3, LeaseGroup: mtGroup, Force: true})
	if err != nil || !r2.WouldStart || r2.Legs[0].Read != "ok" {
		t.Fatalf("held legs: %+v %v", r2, err)
	}
	r2, err = c.DnvMirrorStartDryRun(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0", "leg1"},
		Term: 3, LeaseGroup: mtGroup})
	if err != nil || r2.WouldStart || r2.Refusal.Errno != -int(syscall.EEXIST) || r2.Legs[1].Read != "ok" {
		t.Fatalf("name taken: %+v %v", r2, err)
	}
	// A removed leg.
	if err := c.DnvMirrorAddLeg(ctx, tgt.DnvMirrorAddLegParams{Name: "m", Bdev: "leg2"}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorSetDataRegions(ctx, "m", 1, mtRegions, mtBitmap(1)); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorRemoveLeg(ctx, "m", "leg2"); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorStop(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	r = dry(tgt.DnvMirrorStartParams{Term: 2}, "leg0", "leg1", "leg2")
	_, err = mtStart(c, tgt.DnvMirrorStartParams{Term: 2}, "leg0", "leg1", "leg2")
	if r.WouldStart || r.Refusal.Errno != -int(syscall.ENOENT) || r.Refusal.Bdev != "leg2" ||
		r.Refusal.Verdict != "leg was removed from the array" ||
		"nothing written: "+r.Refusal.Message != asTgtError(t, err).Message {
		t.Fatalf("removed: %+v %+v %v", r, r.Refusal, err)
	}
	// A leg that is not there, and one with no superblock.
	f.Media().AddFile("/fresh", mtLegSize, 4096)
	if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "fresh", Filename: "/fresh"}); err != nil {
		t.Fatal(err)
	}
	r = dry(tgt.DnvMirrorStartParams{Term: 2}, "leg0", "fresh")
	if r.WouldStart || r.Legs[1].Read != "none" || r.Refusal.Bdev != "fresh" ||
		r.Refusal.Errno != -int(syscall.EIO) {
		t.Fatalf("fresh: %+v %+v", r, r.Refusal)
	}
	r, err = c.DnvMirrorStartDryRun(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0", "nosuch"},
		Term: 2, LeaseGroup: mtGroup})
	if err != nil || r.WouldStart || r.Legs[1].Read != "open_failed" || r.Refusal.Bdev != "nosuch" ||
		r.Refusal.Message != "cannot open and claim leg nosuch: No such device" {
		t.Fatalf("absent: %+v %v", r, err)
	}
	// The params are refused as a start's.
	err = c.Call(ctx, tgt.MethodDnvMirrorStart, map[string]any{"name": "m", "legs": []string{"leg0"},
		"term": 2, "lease_group": mtGroup, "uuid": "nope", "dry_run": true}, nil)
	mtWant(t, "params", err, codeInvalidParams, "dnv_mirror_start: 'uuid' is not a UUID: nope")
}

// Every refusal of a start before its first superblock write begins with
// "nothing written: "; a start whose start superblock write fails does not.
func TestMirrorStartMarksNothingWritten(t *testing.T) {
	_, c := mtFake(t, 4)
	ctx := context.Background()
	mtErrorLegs(t, c, "leg3")
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	mtDelete(t, c, "m")
	unwritten := func(what string, err error) {
		t.Helper()
		if e := asTgtError(t, err); !strings.HasPrefix(e.Message, "nothing written: start refused: ") &&
			!strings.HasPrefix(e.Message, "nothing written: ") {
			t.Fatalf("%s: %q", what, e.Message)
		}
	}
	for _, tc := range []struct {
		what string
		p    tgt.DnvMirrorStartParams
		legs []string
	}{
		{"missing", tgt.DnvMirrorStartParams{Term: 1}, []string{"leg0"}},
		{"no superblock", tgt.DnvMirrorStartParams{Term: 1}, []string{"leg0", "leg2"}},
		{"old term", tgt.DnvMirrorStartParams{Term: 0}, []string{"leg0", "leg1"}},
		{"forced same term", tgt.DnvMirrorStartParams{Term: 1, Force: true}, []string{"leg0"}},
		{"floor", tgt.DnvMirrorStartParams{Term: 2, MinTerm: 2}, []string{"leg0", "leg1"}},
		{"another array", tgt.DnvMirrorStartParams{Term: 2, UUID: mtArrayUUID2}, []string{"leg0", "leg1"}},
		{"no such leg", tgt.DnvMirrorStartParams{Term: 2}, []string{"leg0", "nosuch"}},
		{"the mirror itself", tgt.DnvMirrorStartParams{Term: 2}, []string{"leg0", "m"}},
	} {
		_, err := mtStart(c, tc.p, tc.legs...)
		unwritten(tc.what, err)
	}
	if _, err := mtStart(c, tgt.DnvMirrorStartParams{Term: 2}, "leg0", "leg1"); err != nil {
		t.Fatal(err)
	}
	_, err := mtStart(c, tgt.DnvMirrorStartParams{Term: 2}, "leg2")
	unwritten("name taken", err)
	mtDelete(t, c, "m")
	if err := c.DnvMirrorFreeze(ctx, tgt.DnvMirrorFreezeParams{LeaseGroup: mtGroup, Term: tgt.Ptr(uint64(2))}); err != nil {
		t.Fatal(err)
	}
	_, err = mtStart(c, tgt.DnvMirrorStartParams{Term: 2}, "leg0", "leg1")
	unwritten("lease lost", err)
	// A write that fails: the start may have written.
	if _, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "w", Legs: []string{"EE_leg3"},
		RegionSize: mtRegion, Term: 1, LeaseGroup: "w"}); err != nil {
		t.Fatal(err)
	}
	mtDelete(t, c, "w")
	if err := c.BdevErrorInjectError(ctx, tgt.BdevErrorInjectErrorParams{Name: "EE_leg3", IoType: "write",
		ErrorType: "failure", Num: 1}); err != nil {
		t.Fatal(err)
	}
	_, err = c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "w", Legs: []string{"EE_leg3"}, Term: 2,
		LeaseGroup: "w"})
	mtWant(t, "write failed", err, -int(syscall.EIO), "start failed: the start superblock could not be written "+
		"to leg EE_leg3")
	if text, unwritten := tgt.StartRefusal(err); unwritten || !strings.HasPrefix(text, "start failed: ") {
		t.Fatalf("%q %v", text, unwritten)
	}
}

// StopMirrorFill plays a fill that stops for want of a readable source: the
// leg goes out with the failure fill_io (a replace's new leg is dropped),
// and the status's fill_stop names the leg, the source slot and the region,
// counting the stops of the instance; a mirror with none answers null.
func TestMirrorStopMirrorFill(t *testing.T) {
	f, c := mtFake(t, 3)
	ctx := context.Background()
	mtCreate(t, c, "m", 1, "leg0", "leg1")
	var raw []json.RawMessage
	if err := c.Call(ctx, tgt.MethodDnvMirrorGet, map[string]any{"name": "m"}, &raw); err != nil ||
		!strings.Contains(string(raw[0]), `"fill_stop":null`) {
		t.Fatalf("%s %v", raw, err)
	}
	if k := mtKeys(t, raw[0]); !strings.Contains(strings.Join(k, " "), "scrub fill_stop lease") {
		t.Fatalf("keys %v", k)
	}
	f.HoldMirrorProgress(true)
	defer f.HoldMirrorProgress(false)
	if err := f.FailMirrorLeg("m", "leg1"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		if err := c.DnvMirrorReaddLeg(ctx, "m", "leg1"); err != nil {
			t.Fatal(err)
		}
		if err := f.StopMirrorFill("m", "leg1", 0, 5); err != nil {
			t.Fatal(err)
		}
		st := mtStatus(t, c, "m")
		if l := st.Legs[1]; l.State != tgt.LegOut || l.Failure == nil ||
			l.Failure.Reason != mirrorFailFillIO || st.Legs[0].State != tgt.LegHealthy {
			t.Fatalf("stop %d: %+v", i, st.Legs)
		}
		if fs := st.FillStop; fs == nil || fs.Target != "leg1" || fs.SourceSlot != 0 ||
			fs.Region != 5 || fs.Count != uint64(i) || fs.Time == 0 {
			t.Fatalf("stop %d: %+v", i, fs)
		}
	}
	if err := c.DnvMirrorReplaceLeg(ctx, tgt.DnvMirrorReplaceLegParams{Name: "m", Old: "leg1",
		New: "leg2"}); err != nil {
		t.Fatal(err)
	}
	if err := f.StopMirrorFill("m", "leg2", 0, 9); err != nil {
		t.Fatal(err)
	}
	st := mtStatus(t, c, "m")
	if st.Legs[2].State != tgt.LegEmpty || st.FillStop.Target != "leg2" || st.FillStop.Count != 3 ||
		st.FillStop.Region != 9 {
		t.Fatalf("the replace's new leg: %+v %+v", st.Legs, st.FillStop)
	}
	mtWant(t, "not filling", f.StopMirrorFill("m", "leg0", 1, 1), -int(syscall.EINVAL),
		"mirror m has no filling leg leg0")
	// A new instance has none.
	if err := c.DnvMirrorStop(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	if st, err := mtStart(c, tgt.DnvMirrorStartParams{Term: 1}, "leg0", "leg1"); err != nil ||
		st.FillStop != nil {
		t.Fatalf("%+v %v", st, err)
	}
}

// A superblock write that fails on one leg is retried at a generation whose
// slot is not the durable superblock's: the other legs keep the durable one.
func TestMirrorRetriedWriteKeepsTheDurableSlot(t *testing.T) {
	f, c := mtFake(t, 3)
	ctx := context.Background()
	mtErrorLegs(t, c, "leg0")
	if _, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "m", Legs: []string{"EE_leg0", "leg1"},
		RegionSize: mtRegion, Term: 1, LeaseGroup: mtGroup}); err != nil {
		t.Fatal(err)
	}
	f.HoldMirrorProgress(true)
	defer f.HoldMirrorProgress(false)
	if err := c.DnvMirrorAddLeg(ctx, tgt.DnvMirrorAddLegParams{Name: "m", Bdev: "leg2"}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorSetDataRegions(ctx, "m", 1, mtRegions, mtBitmap(1)); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevErrorInjectError(ctx, tgt.BdevErrorInjectErrorParams{Name: "EE_leg0", IoType: "write",
		ErrorType: "failure", Num: 1}); err != nil {
		t.Fatal(err)
	}
	// The add superblock: generation 2 fails on EE_leg0, which is excluded;
	// the retry is generation 4, to slot A, not 3 to slot B where the
	// durable generation 1 is.
	if err := f.FinishMirrorWork("m"); err != nil {
		t.Fatal(err)
	}
	st := mtStatus(t, c, "m")
	if st.DurableGeneration != 4 || st.Legs[0].State != tgt.LegOut || st.Legs[2].State != tgt.LegHealthy {
		t.Fatalf("%+v %+v", st.DurableGeneration, st.Legs)
	}
	sl := mtSuperblocks(t, c, "leg1")
	if !sl[1].Valid || sl[1].Generation != 1 || !sl[0].Valid || sl[0].Generation != 4 {
		t.Fatalf("leg1's slots: %d %d", sl[0].Generation, sl[1].Generation)
	}
}

// A fill ends with its IO on the filling leg: a read for a compare, a write
// for a copy, none for a fill with no region. When that IO fails, the fill
// stops with the reason fill_io and the leg is out with its regions missed,
// no member; a replace's new leg is dropped and the old one kept; and
// FailMirrorLeg gives a filling leg the same reason.
func TestMirrorFillIOOnTheFillingLeg(t *testing.T) {
	f, c := mtFake(t, 3)
	ctx := context.Background()
	mtErrorLegs(t, c, "leg1", "leg2")
	arm := func(name, io string) {
		t.Helper()
		if err := c.BdevErrorInjectError(ctx, tgt.BdevErrorInjectErrorParams{Name: name, IoType: io,
			ErrorType: "failure", Num: 1000}); err != nil {
			t.Fatal(err)
		}
	}
	add := func(bdev string) uint64 {
		t.Helper()
		if err := c.DnvMirrorAddLeg(ctx, tgt.DnvMirrorAddLegParams{Name: "m", Bdev: bdev,
			Wipe: true}); err != nil {
			t.Fatal(err)
		}
		return mtStatus(t, c, "m").DataBitmap.Token
	}
	remove := func(bdev string) {
		t.Helper()
		arm(bdev, "clear")
		if err := c.DnvMirrorRemoveLeg(ctx, "m", bdev); err != nil {
			t.Fatal(err)
		}
	}
	// A compare reads the leg: with writes failing its fill ends, and the
	// add superblock is what fails on the leg; with reads failing the fill
	// stops.
	compare := func(term uint64) uint64 {
		t.Helper()
		if err := c.DnvMirrorDelete(ctx, "m"); err != nil {
			t.Fatal(err)
		}
		if _, err := c.DnvMirrorStart(ctx, tgt.DnvMirrorStartParams{Name: "m", Legs: []string{"leg0"},
			Term: term, LeaseGroup: mtGroup, Force: true}); err != nil {
			t.Fatal(err)
		}
		if err := c.DnvMirrorReaddLeg(ctx, "m", "EE_leg1"); err != nil {
			t.Fatal(err)
		}
		st := mtStatus(t, c, "m")
		if l := st.Legs[1]; l.State != tgt.LegFilling || l.Fill.Mode != tgt.FillCompare || !st.DataBitmap.Wanted {
			t.Fatalf("%+v %+v", l, st.DataBitmap)
		}
		return st.DataBitmap.Token
	}
	mtCreate(t, c, "m", 1, "leg0", "EE_leg1")
	tok := compare(2)
	arm("EE_leg1", "write")
	if err := c.DnvMirrorSetDataRegions(ctx, "m", tok, mtRegions, mtBitmap(0, 5)); err != nil {
		t.Fatal(err)
	}
	if l := mtStatus(t, c, "m").Legs[1]; l.State != tgt.LegOut || l.Failure == nil ||
		l.Failure.Reason != mirrorFailSBWrite {
		t.Fatalf("a compare with writes failing: %+v", l)
	}
	arm("EE_leg1", "clear")
	tok = compare(3)
	arm("EE_leg1", "read")
	if err := c.DnvMirrorSetDataRegions(ctx, "m", tok, mtRegions, mtBitmap(0, 5)); err != nil {
		t.Fatal(err)
	}
	if l := mtStatus(t, c, "m").Legs[1]; l.State != tgt.LegOut || l.Failure == nil ||
		l.Failure.Reason != mirrorFailFillIO || l.Fill != nil || l.MissedRegions.Unknown ||
		l.MissedRegions.Count != 2 {
		t.Fatalf("a compare with reads failing: %+v", l)
	}
	remove("EE_leg1")

	// A copy writes the leg: its fill stops, and the leg is no member.
	tok = add("EE_leg1")
	arm("EE_leg1", "write")
	if err := c.DnvMirrorSetDataRegions(ctx, "m", tok, mtRegions, mtBitmap(0, 5, 9)); err != nil {
		t.Fatal(err)
	}
	st := mtStatus(t, c, "m")
	if l := st.Legs[1]; l.State != tgt.LegOut || l.Failure == nil || l.Failure.Reason != mirrorFailFillIO ||
		l.Fill != nil || l.MissedRegions.Count != 3 || st.Legs[0].State != tgt.LegHealthy {
		t.Fatalf("a copy with writes failing: %+v", st.Legs)
	}
	if sb := mtNewest(mtSuperblocks(t, c, "leg0")); sb.Members[1].State != "empty" {
		t.Fatalf("%+v", sb.Members)
	}
	remove("EE_leg1")

	// No region to copy: no fill IO; the add superblock is what fails on
	// the leg.
	tok = add("EE_leg1")
	arm("EE_leg1", "write")
	if err := c.DnvMirrorSetDataRegions(ctx, "m", tok, mtRegions, mtBitmap()); err != nil {
		t.Fatal(err)
	}
	if l := mtStatus(t, c, "m").Legs[1]; l.State != tgt.LegOut || l.Failure == nil ||
		l.Failure.Reason != mirrorFailSBWrite {
		t.Fatalf("a copy of no region: %+v", l)
	}
	remove("EE_leg1")

	// The lever on a filling leg.
	add("EE_leg1")
	if err := f.FailMirrorLeg("m", "EE_leg1"); err != nil {
		t.Fatal(err)
	}
	if l := mtStatus(t, c, "m").Legs[1]; l.State != tgt.LegOut || l.Failure == nil ||
		l.Failure.Reason != mirrorFailFillIO || l.Fill != nil {
		t.Fatalf("FailMirrorLeg of a filling leg: %+v", l)
	}
	remove("EE_leg1")

	// A replace's new leg whose copy fails is dropped; the old leg stays.
	if err := c.DnvMirrorReplaceLeg(ctx, tgt.DnvMirrorReplaceLegParams{Name: "m", Old: "leg0",
		New: "EE_leg2", Wipe: true}); err != nil {
		t.Fatal(err)
	}
	tok = mtStatus(t, c, "m").DataBitmap.Token
	arm("EE_leg2", "write")
	if err := c.DnvMirrorSetDataRegions(ctx, "m", tok, mtRegions, mtBitmap(1)); err != nil {
		t.Fatal(err)
	}
	st = mtStatus(t, c, "m")
	if st.Legs[0].State != tgt.LegHealthy || st.Legs[0].Bdev != "leg0" || st.Legs[1].State != tgt.LegEmpty {
		t.Fatalf("a replace whose copy fails: %+v", st.Legs)
	}
}

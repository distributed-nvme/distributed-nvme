package cnagent

import (
	"slices"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// The sense of a clone bitmap end to end (architecture.md, Has-data bitmap
// math): the bitmap GetThinDeviceBm answers of a parked source volume, a
// bit set where the source holds no data, is the chunk the hydrator of a
// clone of that volume reads, so that the clone copies exactly the
// clusters the source wrote; a chunk that is missing, or short, leaves
// every cluster it does not cover to the copy.

// cbSourceBitmap is the GetThinDeviceBm bitmap of the whole slice of a
// parked volume of one slice of 64 clusters, of which the clusters listed
// are written.
func cbSourceBitmap(t *testing.T, written ...uint64) []byte {
	t.Helper()
	r := newRpcsRig(t, rpcsVolReq(1))
	aliases, base := r.volume("")
	if len(written) > 0 {
		if err := r.h.fake.WriteClusters(aliases[0], written...); err != nil {
			t.Fatal(err)
		}
	}
	r.parked(base)
	bm, err := r.bm(0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(bm) != 8 {
		t.Fatalf("a bitmap of %d bytes, want 8", len(bm))
	}
	return bm
}

// cbHydrated runs the hydrator of a clone of one slice of 64 clusters over
// the chunks of source slice 0 given by their bm_idx, until it reports the
// clone hydrated, and answers the clusters the clone's lvol maps then and
// the clusters the hydrator counts as has-data.
func cbHydrated(t *testing.T, chunks map[uint32][]byte) ([]tgt.ClusterRange,
	uint64) {
	t.Helper()
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	for bmIdx, b := range chunks {
		st.chunkSet(clonesClone).Put(agent.CloneChunkKey{BmIdx: bmIdx}, b)
	}
	p, base := clonesBuilt(t, h, req, st)
	p.bases[testTd] = base
	p.clones()
	defer p.stopClones()
	clonesEventually(t, "hydrated", func() bool {
		h := clonesHydrator(h, st)
		return h != nil && h.status().hydrated
	})
	ac := clonesAllocated(t, h, clonesAlias(h, testSlice))
	return ac.ranges, clonesInfo(st).GetTotal()
}

// cbRanges are the clusters listed as normalized ranges.
func cbRanges(clusters ...uint64) []tgt.ClusterRange {
	var out []tgt.ClusterRange
	for _, k := range clusters {
		out = cloneAppend(out, k)
	}
	return out
}

// The bitmap of a half-written volume, pushed whole as the clone's chunk,
// makes the clone copy exactly the clusters the source wrote; a volume
// nothing wrote gives a bitmap of set bits, which makes it copy none.
func TestCloneBitmapCopiesTheWrittenClusters(t *testing.T) {
	var written []uint64
	for k := uint64(0); k < 64; k++ {
		if k%4 < 2 {
			written = append(written, k)
		}
	}
	bm := cbSourceBitmap(t, written...)
	for i, b := range bm {
		if b != 0xcc {
			t.Fatalf("byte %d of the bitmap is %08b, want the bits of "+
				"the written clusters clear: 11001100", i, b)
		}
	}
	got, total := cbHydrated(t, map[uint32][]byte{0: bm})
	if want := cbRanges(written...); !slices.Equal(got, want) {
		t.Errorf("the clone maps %v, want the written %v", got, want)
	}
	if total != uint64(len(written)) {
		t.Errorf("total %d, want %d", total, len(written))
	}

	empty := cbSourceBitmap(t)
	for i, b := range empty {
		if b != 0xff {
			t.Fatalf("byte %d of an unwritten volume's bitmap is %08b", i, b)
		}
	}
	if got, total := cbHydrated(t, map[uint32][]byte{0: empty}); len(got) != 0 ||
		total != 0 {
		t.Errorf("an unwritten source: the clone maps %v (total %d)", got,
			total)
	}
}

// A missing chunk copies every cluster: no chunk at all, or none of the
// bm_idx that covers the clusters (a chunk of another bm_idx alone); so
// does a chunk of clear bits, every cluster holding data.
func TestCloneBitmapMissingChunkCopiesAll(t *testing.T) {
	all := []tgt.ClusterRange{{0, 64}}
	for name, chunks := range map[string]map[uint32][]byte{
		"no chunk":           nil,
		"another chunk only": {1: {0xff, 0xff}},
		"clear bits":         {0: make([]byte, 8)},
	} {
		t.Run(name, func(t *testing.T) {
			got, total := cbHydrated(t, chunks)
			if !slices.Equal(got, all) || total != 64 {
				t.Errorf("the clone maps %v (total %d), want %v", got, total,
					all)
			}
		})
	}
}

// A short chunk, the first two bytes of the bitmap of a volume that wrote
// only cluster 3, copies cluster 3 and every cluster past its end.
func TestCloneBitmapShortChunkCopiesItsTail(t *testing.T) {
	bm := cbSourceBitmap(t, 3)
	got, total := cbHydrated(t, map[uint32][]byte{0: bm[:2]})
	want := []tgt.ClusterRange{{3, 1}, {16, 48}}
	if !slices.Equal(got, want) || total != 49 {
		t.Errorf("the clone maps %v (total %d), want %v", got, total, want)
	}
}

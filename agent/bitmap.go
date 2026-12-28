package agent

import (
	"sort"
)

// Bitmap conventions (architecture.md, Bitmap push protocol):
//
//   - A clone bitmap has one bit per cluster of the source slice, set where
//     the source holds no data (pb.CloneBitmap): the hydrator skips the
//     clusters whose bit is set and copies every other one, a cluster that
//     no chunk covers among them.
//   - Bits are addressed LSB-first inside each byte: bit i lives in
//     bitmap[i/8] at mask 1<<(i%8). When the source slice's cluster count is
//     not a multiple of 8 the trailing pad bits of its last chunk's last byte
//     describe no cluster.
const bitsPerByte = 8

// BitmapBitCount is the number of bits a chunk carries, its pad bits
// included: the bound of the bits a reader may address in it, never the
// cluster count of what it describes.
func BitmapBitCount(bitmap []byte) uint64 {
	return uint64(len(bitmap)) * bitsPerByte
}

// BitmapBit reads one bit of a bitmap; out-of-range bits read as 0.
func BitmapBit(bitmap []byte, idx uint64) bool {
	byteIdx := idx / bitsPerByte
	if byteIdx >= uint64(len(bitmap)) {
		return false
	}
	return bitmap[byteIdx]&(1<<(idx%bitsPerByte)) != 0
}

// CloneChunkKey addresses one clone bitmap chunk: the source slice it
// describes and its index within that slice's bitmap (architecture.md,
// Bitmap push protocol).
type CloneChunkKey struct {
	SliceIdx uint32
	BmIdx    uint32
}

// CloneChunkSet holds the clone bitmap chunks an agent currently has on disk
// for one clone. Chunk (s, b) carries bytes [b*CloneBmChunkBytes, …) of source
// slice s's bitmap, so every chunk is **self-positioned** by its key alone:
// chunks may arrive in any order, a chunk may be missing entirely, and one
// may keep growing in place up to its fixed capacity. Concatenating clone
// chunks would place them at the wrong offsets; a reader reads each in
// place. The applied set an agent reports (BitmapInfo.chunk_id_list) is
// always derived from this set, so it survives restarts.
type CloneChunkSet struct {
	chunks map[CloneChunkKey][]byte
}

func NewCloneChunkSet() *CloneChunkSet {
	return &CloneChunkSet{chunks: make(map[CloneChunkKey][]byte)}
}

func (c *CloneChunkSet) Put(key CloneChunkKey, bitmap []byte) {
	c.chunks[key] = bitmap
}

func (c *CloneChunkSet) Get(key CloneChunkKey) ([]byte, bool) {
	bitmap, ok := c.chunks[key]
	return bitmap, ok
}

func (c *CloneChunkSet) Delete(key CloneChunkKey) {
	delete(c.chunks, key)
}

func (c *CloneChunkSet) Len() int {
	return len(c.chunks)
}

// Ids lists every chunk present, ascending by (SliceIdx, BmIdx) — the applied
// set an agent reports. The order is deterministic only: clone chunks are
// order-independent, so nothing downstream may depend on it for placement.
func (c *CloneChunkSet) Ids() []CloneChunkKey {
	out := make([]CloneChunkKey, 0, len(c.chunks))
	for key := range c.chunks {
		out = append(out, key)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SliceIdx != out[j].SliceIdx {
			return out[i].SliceIdx < out[j].SliceIdx
		}
		return out[i].BmIdx < out[j].BmIdx
	})
	return out
}

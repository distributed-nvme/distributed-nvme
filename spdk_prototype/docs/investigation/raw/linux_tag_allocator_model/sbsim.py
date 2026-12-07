# Carried 2026-12-06 with the investigation record (see the note atop docs/investigation/README.md): paths rewritten mechanically, nothing else changed.
# My own re-implementation (for checking my reading) of the non-round-robin
# allocation path of lib/sbitmap.c at v7.0: sbitmap_get() / sbitmap_queue_clear().
import random

BITS_PER_LONG = 64

def calc_shift(depth):
    shift = 6
    if depth >= 4:
        while (4 << shift) > depth:
            shift -= 1
    return shift

class SB:
    def __init__(self, depth, ncpu, seed):
        self.depth = depth
        self.shift = calc_shift(depth)
        bpw = 1 << self.shift
        self.map_nr = -(-depth // bpw)
        self.word = [0] * self.map_nr
        self.cleared = [0] * self.map_nr
        rnd = random.Random(seed)
        self.hint = [rnd.randrange(depth) for _ in range(ncpu)]

    def map_depth(self, index):
        if index == self.map_nr - 1:
            return self.depth - (index << self.shift)
        return 1 << self.shift

    def deferred_clear(self, index, depth, alloc_hint, wrap):
        if not self.cleared[index]:
            if depth == 0:
                return False
            word_mask = (1 << depth) - 1
            if (not wrap) and alloc_hint:
                word_mask &= ~((1 << alloc_hint) - 1)
            return (self.word[index] & word_mask) != word_mask
        mask = self.cleared[index]
        self.cleared[index] = 0
        self.word[index] &= ~mask
        return True

    def get_word(self, index, depth, hint, wrap):
        wrap = wrap and bool(hint)
        while True:
            nr = hint
            while nr < depth and (self.word[index] >> nr) & 1:
                nr += 1
            if nr >= depth:
                if hint and wrap:
                    hint = 0
                    continue
                return -1
            self.word[index] |= (1 << nr)   # test_and_set_bit_lock succeeded
            return nr

    def find_bit_in_word(self, index, depth, alloc_hint, wrap):
        while True:
            nr = self.get_word(index, depth, alloc_hint, wrap)
            if nr != -1:
                return nr
            if not self.deferred_clear(index, depth, alloc_hint, wrap):
                return -1

    def get(self, cpu):
        depth = self.depth
        hint = self.hint[cpu]
        if hint >= depth:
            hint = 0
            self.hint[cpu] = hint
        index = hint >> self.shift
        alloc_hint = 0            # non round robin
        nr = -1
        for _ in range(self.map_nr):
            d = self.map_depth(index)
            nr = self.find_bit_in_word(index, d, alloc_hint, True)
            if nr != -1:
                nr += index << self.shift
                break
            alloc_hint = 0
            index += 1
            if index >= self.map_nr:
                index = 0
        if nr == -1:
            self.hint[cpu] = 0
        elif nr == hint:
            h = nr + 1
            if h >= depth - 1:
                h = 0
            self.hint[cpu] = h
        return nr

    def put(self, nr, cpu):
        self.cleared[nr >> self.shift] |= 1 << (nr & ((1 << self.shift) - 1))
        if nr < self.depth:
            self.hint[cpu] = nr

def run(depth, seed, n=40):
    sb = SB(depth, 1, seed)
    seq = []
    for _ in range(n):
        t = sb.get(0)
        seq.append(t)
        sb.put(t, 0)
    return sb, seq

for depth in (126, 62, 127, 128, 254):
    sb, seq = run(depth, seed=1)
    print("depth", depth, "bits/word", 1 << sb.shift, "words", sb.map_nr, "last word bits", sb.map_depth(sb.map_nr - 1))
    print("  QD1 tag sequence:", seq)

# reuse distance over many seeds for depth 126
dist = set()
for seed in range(200):
    sb, seq = run(126, seed, n=200)
    last = {}
    for i, t in enumerate(seq):
        if t in last:
            dist.add(i - last[t])
        last[t] = i
print("depth 126: set of QD1 reuse distances over 200 seeds:", sorted(dist))

# "scheduler" style requeue: tag released, then a new driver tag taken
sb = SB(126, 1, 3)
t1 = sb.get(0); sb.put(t1, 0); t2 = sb.get(0)
print("release-and-reacquire at QD1: first tag", t1, "-> tag after requeue", t2)

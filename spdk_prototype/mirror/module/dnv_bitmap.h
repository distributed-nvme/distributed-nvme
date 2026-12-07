/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * A fixed-size bitmap of regions whose bits may be set from any thread
 * (atomic OR) and cleared only by the mirror's owner thread (DESIGN.md 14,
 * rule 5). Header-only.
 */
#ifndef DNV_BITMAP_H
#define DNV_BITMAP_H

#include "spdk/stdinc.h"

struct dnv_bitmap {
	uint64_t	nbits;
	uint64_t	nwords;
	uint64_t	words[];
};

static inline struct dnv_bitmap *
dnv_bitmap_alloc(uint64_t nbits)
{
	uint64_t nwords = (nbits + 63) / 64;
	struct dnv_bitmap *b = calloc(1, sizeof(*b) + nwords * sizeof(uint64_t));

	if (b != NULL) {
		b->nbits = nbits;
		b->nwords = nwords;
	}
	return b;
}

static inline void
dnv_bitmap_free(struct dnv_bitmap *b)
{
	free(b);
}

/* Any thread. Sequentially consistent so that it orders with the barrier
 * and leg-set protocol of DESIGN 14. */
static inline void
dnv_bitmap_set_atomic(struct dnv_bitmap *b, uint64_t bit)
{
	assert(bit < b->nbits);
	__atomic_fetch_or(&b->words[bit / 64], 1ULL << (bit % 64), __ATOMIC_SEQ_CST);
}

/* Any thread. */
static inline bool
dnv_bitmap_test(const struct dnv_bitmap *b, uint64_t bit)
{
	assert(bit < b->nbits);
	return (__atomic_load_n(&b->words[bit / 64], __ATOMIC_SEQ_CST) >> (bit % 64)) & 1;
}

/* Owner thread only, and only under the barrier of the bit's region. */
static inline void
dnv_bitmap_clear_atomic(struct dnv_bitmap *b, uint64_t bit)
{
	assert(bit < b->nbits);
	__atomic_fetch_and(&b->words[bit / 64], ~(1ULL << (bit % 64)), __ATOMIC_SEQ_CST);
}

/* Owner thread only: set every bit (tail bits beyond nbits stay zero). */
static inline void
dnv_bitmap_set_all(struct dnv_bitmap *b)
{
	uint64_t i;

	for (i = 0; i < b->nwords; i++) {
		uint64_t v = ~0ULL;

		if (i == b->nwords - 1 && (b->nbits % 64) != 0) {
			v = (1ULL << (b->nbits % 64)) - 1;
		}
		__atomic_store_n(&b->words[i], v, __ATOMIC_SEQ_CST);
	}
}

/* Owner thread only: dst |= src (atomic per word). Sizes must match. */
static inline void
dnv_bitmap_or(struct dnv_bitmap *dst, const struct dnv_bitmap *src)
{
	uint64_t i;

	assert(dst->nbits == src->nbits);
	for (i = 0; i < dst->nwords; i++) {
		uint64_t v = __atomic_load_n(&src->words[i], __ATOMIC_SEQ_CST);

		if (v) {
			__atomic_fetch_or(&dst->words[i], v, __ATOMIC_SEQ_CST);
		}
	}
}

/* Owner thread only: dst &= mask (atomic per word). Only valid for bitmaps
 * that no other thread sets (e.g. the start-time unverified map, DESIGN 8.2). */
static inline void
dnv_bitmap_and(struct dnv_bitmap *dst, const struct dnv_bitmap *mask)
{
	uint64_t i;

	assert(dst->nbits == mask->nbits);
	for (i = 0; i < dst->nwords; i++) {
		__atomic_fetch_and(&dst->words[i], __atomic_load_n(&mask->words[i], __ATOMIC_SEQ_CST),
				   __ATOMIC_SEQ_CST);
	}
}

static inline uint64_t
dnv_bitmap_count(const struct dnv_bitmap *b)
{
	uint64_t i, n = 0;

	for (i = 0; i < b->nwords; i++) {
		n += (uint64_t)__builtin_popcountll(__atomic_load_n(&b->words[i], __ATOMIC_RELAXED));
	}
	return n;
}

static inline bool
dnv_bitmap_empty(const struct dnv_bitmap *b)
{
	uint64_t i;

	for (i = 0; i < b->nwords; i++) {
		if (__atomic_load_n(&b->words[i], __ATOMIC_SEQ_CST) != 0) {
			return false;
		}
	}
	return true;
}

/* First set bit >= from, or b->nbits if none. */
static inline uint64_t
dnv_bitmap_find_next(const struct dnv_bitmap *b, uint64_t from)
{
	uint64_t w, v;

	if (from >= b->nbits) {
		return b->nbits;
	}
	w = from / 64;
	v = __atomic_load_n(&b->words[w], __ATOMIC_SEQ_CST) & (~0ULL << (from % 64));
	for (;;) {
		if (v) {
			uint64_t bit = w * 64 + (uint64_t)__builtin_ctzll(v);

			return bit < b->nbits ? bit : b->nbits;
		}
		if (++w >= b->nwords) {
			return b->nbits;
		}
		v = __atomic_load_n(&b->words[w], __ATOMIC_SEQ_CST);
	}
}

#endif /* DNV_BITMAP_H */

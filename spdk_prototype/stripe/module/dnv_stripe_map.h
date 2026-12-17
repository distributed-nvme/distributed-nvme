/* SPDX-License-Identifier: MIT
 * Copyright (c) 2026 dnv authors
 *
 * dnv_stripe: the block map, the range map and the view map
 * (stripe/design/DESIGN.md 2.2, 2.3, 2.5). Plain arithmetic with no SPDK
 * dependency, static inline, so that the IO path, the view and the unit
 * tests share one copy.
 *
 * Notation (DESIGN 2): n members, 2 to 32 and not always a power of two; a
 * unit of u = 2^shift blocks; a row of R = n * u blocks. Stripe block x lies
 * in unit s = x / u, on member i = s mod n, at member block
 * m = (s / n) * u + (x mod u). Every function takes n >= 1 and shift < 64,
 * and blocks inside a stripe whose size n * M fits in 64 bits.
 */
#ifndef DNV_STRIPE_MAP_H
#define DNV_STRIPE_MAP_H

#include <stdint.h>

static inline uint64_t
dnv_stripe_map_mask(uint32_t shift)
{
	return (UINT64_C(1) << shift) - 1;
}

/* DESIGN 2.2: the member of stripe block x, and in *m its block there.
 * One 64-bit division by n. */
static inline uint32_t
dnv_stripe_map_member(uint64_t x, uint32_t n, uint32_t shift, uint64_t *m)
{
	uint64_t s = x >> shift;
	uint64_t q = s / n;

	*m = (q << shift) | (x & dnv_stripe_map_mask(shift));
	return (uint32_t)(s - q * n);
}

/* DESIGN 2.2: the inverse, the stripe block that holds block m of member i:
 * ((m / u) * n + i) * u + (m mod u). */
static inline uint64_t
dnv_stripe_map_stripe(uint32_t i, uint64_t m, uint32_t n, uint32_t shift)
{
	return ((((m >> shift) * n) + i) << shift) | (m & dnv_stripe_map_mask(shift));
}

/* DESIGN 2.3: F_i(x), the number of member i's blocks that lie below stripe
 * block x: (x / R) * u + min(max((x mod R) - i * u, 0), u). */
static inline uint64_t
dnv_stripe_map_below(uint64_t x, uint32_t i, uint32_t n, uint32_t shift)
{
	uint64_t u = UINT64_C(1) << shift;
	uint64_t row = (uint64_t)n << shift;
	uint64_t r = x % row;
	uint64_t lo = (uint64_t)i << shift;
	uint64_t in = r > lo ? r - lo : 0;

	return (x / row) * u + (in < u ? in : u);
}

/* DESIGN 2.3: member i's share of the stripe range [a, b), a <= b: the member
 * range [*first, *first + return value), one contiguous range; 0 blocks
 * means member i has no share. */
static inline uint64_t
dnv_stripe_map_share(uint64_t a, uint64_t b, uint32_t i, uint32_t n, uint32_t shift,
		     uint64_t *first)
{
	uint64_t lo = dnv_stripe_map_below(a, i, n, shift);

	*first = lo;
	return dnv_stripe_map_below(b, i, n, shift) - lo;
}

/* DESIGN 2.5: the source block of block m of view i of a stripe (n, u) over
 * a flat source: the inverse map of member i. */
static inline uint64_t
dnv_stripe_map_view(uint64_t m, uint32_t i, uint32_t n, uint32_t shift)
{
	return dnv_stripe_map_stripe(i, m, n, shift);
}

/* The blocks from x to the end of its unit (1 to u). */
static inline uint64_t
dnv_stripe_map_unit_left(uint64_t x, uint32_t shift)
{
	return (UINT64_C(1) << shift) - (x & dnv_stripe_map_mask(shift));
}

#endif /* DNV_STRIPE_MAP_H */

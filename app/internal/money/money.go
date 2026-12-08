// Package money holds the integer arithmetic used for prices. Every amount is
// an int64 count of minor units (cents/paise). No floating point is used.
package money

import (
	"math/bits"
	"sort"
)

// RoundHalfUp returns round(num/den) with halves rounded up. num >= 0, den > 0.
func RoundHalfUp(num, den int64) int64 {
	return (num + den/2) / den
}

// PercentOf returns amount * bp / 10000 rounded half-up (bp = basis points).
func PercentOf(amount, bp int64) int64 {
	return RoundHalfUp(amount*bp, 10000)
}

// Spread splits total across weights proportionally using the largest
// remainder method. Ties in the remainder go to the later index. The result
// always sums exactly to total. If every weight is zero the whole amount goes
// to the last index (callers avoid that case: they never spread a positive
// amount over a zero base).
//
// Preconditions: total >= 0, weights >= 0, len(weights) > 0.
func Spread(total int64, weights []int64) []int64 {
	out := make([]int64, len(weights))
	if total == 0 || len(weights) == 0 {
		return out
	}
	var sum uint64
	for _, w := range weights {
		sum += uint64(w)
	}
	if sum == 0 {
		out[len(out)-1] = total
		return out
	}
	rems := make([]uint64, len(weights))
	var given int64
	for i, w := range weights {
		// total*w / sum computed in 128 bits: total*w can exceed 2^63.
		hi, lo := bits.Mul64(uint64(total), uint64(w))
		q, r := bits.Div64(hi, lo, sum) // hi < sum holds because total < 2^63 and w <= sum
		out[i] = int64(q)
		rems[i] = r
		given += int64(q)
	}
	left := total - given // 0 <= left < len(weights)
	if left == 0 {
		return out
	}
	idx := make([]int, len(weights))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		ia, ib := idx[a], idx[b]
		if rems[ia] != rems[ib] {
			return rems[ia] > rems[ib]
		}
		return ia > ib // tie: later line wins
	})
	for k := int64(0); k < left; k++ {
		out[idx[k]]++
	}
	return out
}

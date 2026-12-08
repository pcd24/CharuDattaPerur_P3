package money

import (
	"math/rand"
	"testing"
	"testing/quick"
)

func TestSpreadWorkedExample(t *testing.T) {
	got := Spread(1000, []int64{1000, 1000, 1000})
	if got[0] != 333 || got[1] != 333 || got[2] != 334 {
		t.Fatalf("got %v, want [333 333 334]", got)
	}
}

func TestSpreadZeroWeightGetsNothing(t *testing.T) {
	got := Spread(10, []int64{0, 5, 5})
	if got[0] != 0 || got[1] != 5 || got[2] != 5 {
		t.Fatalf("got %v", got)
	}
}

// Property: for any total and weights, the parts sum exactly to the total,
// each part is within 1 of its exact proportional share, and a part is never
// larger than its weight when total <= sum(weights).
func TestSpreadProperties(t *testing.T) {
	f := func(total uint32, raw []uint32) bool {
		if len(raw) == 0 {
			return true
		}
		w := make([]int64, len(raw))
		var sum int64
		for i, r := range raw {
			w[i] = int64(r % 1_000_000)
			sum += w[i]
		}
		if sum == 0 {
			return true
		}
		tot := int64(total) % (sum + 1) // a discount never exceeds the base
		parts := Spread(tot, w)
		var s int64
		for i, p := range parts {
			s += p
			exactFloor := tot * w[i] / sum
			if p < exactFloor || p > exactFloor+1 || p > w[i] || p < 0 {
				return false
			}
		}
		return s == tot
	}
	cfg := &quick.Config{MaxCount: 20000, Rand: rand.New(rand.NewSource(7))}
	if err := quick.Check(f, cfg); err != nil {
		t.Fatal(err)
	}
}

// Property: huge values do not overflow (128-bit intermediate).
func TestSpreadLargeValues(t *testing.T) {
	w := []int64{4e17, 3e17, 3e17}
	parts := Spread(9e17, w)
	if parts[0]+parts[1]+parts[2] != 9e17 || parts[0] != 3.6e17 {
		t.Fatalf("got %v", parts)
	}
}

func TestPercentRoundsHalfUp(t *testing.T) {
	if PercentOf(333, 1500) != 50 || PercentOf(350, 500) != 18 || PercentOf(10, 4999) != 5 {
		t.Fatal("round half up")
	}
}

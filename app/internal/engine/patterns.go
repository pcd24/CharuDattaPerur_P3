package engine

import (
	"promoengine/internal/money"
	"promoengine/internal/rules"
)

// A pattern is one way to apply one item rule once: it consumes cnt[k] units
// of line lines[k] and saves `saving` minor units, of which alloc[k] is booked
// against line lines[k]. Units of one line are identical, so a pattern names
// lines and counts, not individual units. This symmetry is what keeps the
// search small.
type pattern struct {
	rule   int32 // index into Compiled.Rules
	lines  []int32
	cnt    []int32
	alloc  []int64
	saving int64
	size   int32 // total units consumed
}

type genCtx struct {
	lines []Line
	limit int // max patterns per rule
}

// genPatterns returns every application pattern of rule r on the cart, and
// whether the list was cut at the limit.
func (g *genCtx) genPatterns(r *rules.CRule) (out []pattern, truncated bool) {
	switch r.Kind {
	case rules.KindPercentOff, rules.KindFixedOff:
		for i, l := range g.lines {
			if !r.Target.Match(l.SKU, l.Category) {
				continue
			}
			var s int64
			if r.Kind == rules.KindPercentOff {
				s = money.PercentOf(l.UnitPrice, r.BP)
			} else {
				s = min(r.Amount, l.UnitPrice)
			}
			if s > 0 {
				out = append(out, pattern{rule: int32(r.Index), lines: []int32{int32(i)}, cnt: []int32{1}, alloc: []int64{s}, saving: s, size: 1})
			}
		}
		return out, false
	case rules.KindBuyXGetY:
		k := r.Buy.Qty + r.Get.Qty
		return g.multisets(r, k, func(l *Line) bool {
			return r.Buy.Sel.Match(l.SKU, l.Category) || r.Get.Sel.Match(l.SKU, l.Category)
		}, g.bxgyValue)
	case rules.KindBundle:
		k := 0
		for _, c := range r.Components {
			k += c.Qty
		}
		return g.multisets(r, k, func(l *Line) bool {
			for _, c := range r.Components {
				if c.Sel.Match(l.SKU, l.Category) {
					return true
				}
			}
			return false
		}, g.bundleValue)
	}
	return nil, false
}

// multisets enumerates every multiset of k units drawn from the matching lines
// (respecting each line's quantity) and keeps those that value() accepts.
func (g *genCtx) multisets(r *rules.CRule, k int, match func(*Line) bool,
	value func(*rules.CRule, []int32) (int64, []int64, bool)) ([]pattern, bool) {
	var cand []int32
	for i := range g.lines {
		if match(&g.lines[i]) {
			cand = append(cand, int32(i))
		}
	}
	var out []pattern
	units := make([]int32, 0, k) // line index per unit, non-decreasing
	truncated := false
	visits, maxVisits := 0, g.limit*20
	var rec func(pos int)
	rec = func(pos int) {
		if truncated {
			return
		}
		if visits++; visits > maxVisits {
			truncated = true
			return
		}
		if len(units) == k {
			s, perUnit, ok := value(r, units)
			if !ok || s <= 0 {
				return
			}
			if len(out) >= g.limit {
				truncated = true
				return
			}
			out = append(out, buildPattern(int32(r.Index), units, perUnit, s))
			return
		}
		for c := pos; c < len(cand); c++ {
			li := cand[c]
			used := 0
			for _, u := range units {
				if u == li {
					used++
				}
			}
			if used >= g.lines[li].Qty {
				continue
			}
			units = append(units, li)
			rec(c) // same line may repeat: multiset
			units = units[:len(units)-1]
		}
	}
	rec(0)
	return out, truncated
}

func buildPattern(rule int32, units []int32, perUnit []int64, saving int64) pattern {
	p := pattern{rule: rule, saving: saving, size: int32(len(units))}
	for i, u := range units {
		n := len(p.lines)
		if n > 0 && p.lines[n-1] == u {
			p.cnt[n-1]++
			p.alloc[n-1] += perUnit[i]
			continue
		}
		p.lines = append(p.lines, u)
		p.cnt = append(p.cnt, 1)
		p.alloc = append(p.alloc, perUnit[i])
	}
	return p
}

// bxgyValue applies "cheapest free": among every valid split of the group into
// Buy.Qty buy-units and Get.Qty get-units, the customer receives the split with
// the smallest discount (the cheapest qualifying units are the free ones).
func (g *genCtx) bxgyValue(r *rules.CRule, units []int32) (int64, []int64, bool) {
	k, y := len(units), r.Get.Qty
	best, found := int64(0), false
	var bestGet []bool
	isGet := make([]bool, k)
	var rec func(start, chosen int)
	rec = func(start, chosen int) {
		if chosen == y {
			var s int64
			for i, u := range units {
				l := &g.lines[u]
				if isGet[i] {
					if !r.Get.Sel.Match(l.SKU, l.Category) {
						return
					}
					s += money.PercentOf(l.UnitPrice, r.BP)
				} else if !r.Buy.Sel.Match(l.SKU, l.Category) {
					return
				}
			}
			if !found || s < best {
				best, found = s, true
				bestGet = append(bestGet[:0], isGet...)
			}
			return
		}
		for i := start; i <= k-(y-chosen); i++ {
			isGet[i] = true
			rec(i+1, chosen+1)
			isGet[i] = false
		}
	}
	rec(0, 0)
	if !found {
		return 0, nil, false
	}
	per := make([]int64, k)
	for i, u := range units {
		if bestGet[i] {
			per[i] = money.PercentOf(g.lines[u].UnitPrice, r.BP)
		}
	}
	return best, per, true
}

// bundleValue checks that the units can fill every component and returns the
// saving (sum of prices minus bundle price), spread across units by price.
func (g *genCtx) bundleValue(r *rules.CRule, units []int32) (int64, []int64, bool) {
	capLeft := make([]int, len(r.Components))
	for i, c := range r.Components {
		capLeft[i] = c.Qty
	}
	var assign func(i int) bool
	assign = func(i int) bool {
		if i == len(units) {
			return true
		}
		l := &g.lines[units[i]]
		for c := range r.Components {
			if capLeft[c] > 0 && r.Components[c].Sel.Match(l.SKU, l.Category) {
				capLeft[c]--
				if assign(i + 1) {
					return true
				}
				capLeft[c]++
			}
		}
		return false
	}
	if !assign(0) {
		return 0, nil, false
	}
	prices := make([]int64, len(units))
	var sum int64
	for i, u := range units {
		prices[i] = g.lines[u].UnitPrice
		sum += prices[i]
	}
	s := sum - r.BundlePrice
	if s <= 0 {
		return 0, nil, false
	}
	return s, money.Spread(s, prices), true
}

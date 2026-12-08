package engine

// An independent brute-force pricer used as an oracle. It shares no code with
// the search: it expands the cart into single units and tries every way to
// partition them into rule applications, then every subset of order rules.
// It is exponential, so it only runs on small random carts.

import (
	"fmt"
	"math/rand"
	"os"
	"testing"
	"time"

	"promoengine/internal/rules"
)

type bUnit struct {
	price    int64
	sku, cat string
}

func roundPct(a, bp int64) int64 { return (a*bp + 5000) / 10000 }

// bruteValue values one application of item rule r on exactly these units.
func bruteValue(r *rules.CRule, us []bUnit) (int64, bool) {
	switch r.Kind {
	case rules.KindPercentOff, rules.KindFixedOff:
		if len(us) != 1 || !r.Target.Match(us[0].sku, us[0].cat) {
			return 0, false
		}
		if r.Kind == rules.KindPercentOff {
			return roundPct(us[0].price, r.BP), true
		}
		return min(r.Amount, us[0].price), true
	case rules.KindBuyXGetY:
		if len(us) != r.Buy.Qty+r.Get.Qty {
			return 0, false
		}
		best, ok := int64(0), false
		n := len(us)
		for mask := 0; mask < 1<<n; mask++ { // mask bit = unit is a "get" unit
			cnt, s, valid := 0, int64(0), true
			for i := 0; i < n; i++ {
				if mask&(1<<i) != 0 {
					cnt++
					valid = valid && r.Get.Sel.Match(us[i].sku, us[i].cat)
					s += roundPct(us[i].price, r.BP)
				} else {
					valid = valid && r.Buy.Sel.Match(us[i].sku, us[i].cat)
				}
			}
			if valid && cnt == r.Get.Qty && (!ok || s < best) {
				best, ok = s, true
			}
		}
		return best, ok
	case rules.KindBundle:
		need := 0
		for _, c := range r.Components {
			need += c.Qty
		}
		if len(us) != need {
			return 0, false
		}
		// try every assignment of units to components
		left := make([]int, len(r.Components))
		for i, c := range r.Components {
			left[i] = c.Qty
		}
		var fit func(i int) bool
		fit = func(i int) bool {
			if i == len(us) {
				return true
			}
			for c := range r.Components {
				if left[c] > 0 && r.Components[c].Sel.Match(us[i].sku, us[i].cat) {
					left[c]--
					ok := fit(i + 1)
					left[c]++
					if ok {
						return true
					}
				}
			}
			return false
		}
		if !fit(0) {
			return 0, false
		}
		var sum int64
		for _, u := range us {
			sum += u.price
		}
		return sum - r.BundlePrice, true
	}
	return 0, false
}

type itemSol struct {
	save   int64
	groups uint64
}

func bruteTotal(c *rules.Compiled, lines []Line) int64 {
	var us []bUnit
	var subtotal int64
	for _, l := range lines {
		for q := 0; q < l.Qty; q++ {
			us = append(us, bUnit{l.UnitPrice, l.SKU, l.Category})
		}
		subtotal += l.UnitPrice * int64(l.Qty)
	}
	sols := map[itemSol]bool{}
	assigned := make([]bool, len(us))
	apps := map[int]int{}
	groupRule := map[int]int{}
	var rec func(save int64)
	rec = func(save int64) {
		i := 0
		for i < len(us) && assigned[i] {
			i++
		}
		if i == len(us) {
			var g uint64
			for gr := range groupRule {
				g |= 1 << gr
			}
			sols[itemSol{save, g}] = true
			return
		}
		assigned[i] = true
		rec(save) // unit i at full price
		for ri, r := range c.Rules {
			if r.Kind.IsOrder() {
				continue
			}
			if r.MaxApps > 0 && apps[ri] >= r.MaxApps {
				continue
			}
			if r.Group >= 0 {
				if w, ok := groupRule[r.Group]; ok && w != ri {
					continue
				}
			}
			size := 1
			if r.Kind == rules.KindBuyXGetY {
				size = r.Buy.Qty + r.Get.Qty
			} else if r.Kind == rules.KindBundle {
				size = 0
				for _, cp := range r.Components {
					size += cp.Qty
				}
			}
			// choose size-1 more unassigned units after i
			var pick []int
			var choose func(from int)
			choose = func(from int) {
				if len(pick) == size-1 {
					group := []bUnit{us[i]}
					for _, p := range pick {
						group = append(group, us[p])
					}
					s, ok := bruteValue(r, group)
					if !ok || s <= 0 {
						return
					}
					for _, p := range pick {
						assigned[p] = true
					}
					apps[ri]++
					setG := false
					if r.Group >= 0 {
						if _, ok := groupRule[r.Group]; !ok {
							groupRule[r.Group] = ri
							setG = true
						}
					}
					rec(save + s)
					if setG {
						delete(groupRule, r.Group)
					}
					apps[ri]--
					for _, p := range pick {
						assigned[p] = false
					}
					return
				}
				for j := from; j < len(us); j++ {
					if !assigned[j] {
						pick = append(pick, j)
						choose(j + 1)
						pick = pick[:len(pick)-1]
					}
				}
			}
			choose(i + 1)
		}
		assigned[i] = false
	}
	rec(0)

	var orderRules []*rules.CRule
	for _, r := range c.Rules {
		if r.Kind.IsOrder() {
			orderRules = append(orderRules, r)
		}
	}
	best := subtotal
	for sol := range sols {
		for mask := 0; mask < 1<<len(orderRules); mask++ {
			var sub []*rules.CRule
			ok := true
			groups := sol.groups
			for k, r := range orderRules {
				if mask&(1<<k) == 0 {
					continue
				}
				if r.Group >= 0 {
					if groups&(1<<r.Group) != 0 {
						ok = false
					}
					groups |= 1 << r.Group
				}
				if subtotal-sol.save < r.MinSubtotal || subtotal < r.MinSubtotal {
					ok = false
				}
				sub = append(sub, r)
			}
			for _, r := range sub {
				if !r.Stackable && (len(sub) > 1 || sol.save > 0) {
					ok = false
				}
			}
			if !ok {
				continue
			}
			// same application order as the engine: priority desc, rank asc
			for a := 0; a < len(sub); a++ {
				for b := a + 1; b < len(sub); b++ {
					if sub[b].Priority > sub[a].Priority || (sub[b].Priority == sub[a].Priority && sub[b].Index < sub[a].Index) {
						sub[a], sub[b] = sub[b], sub[a]
					}
				}
			}
			run := subtotal - sol.save
			for _, r := range sub {
				if r.Kind == rules.KindOrderPercent {
					run -= roundPct(run, r.BP)
				} else {
					run -= min(r.Amount, run)
				}
			}
			best = min(best, run)
		}
	}
	return best
}

func randomCase(rng *rand.Rand) (*rules.RuleSet, []Line) {
	skus := []string{"a", "b", "c", "d", "e"}
	catOf := map[string]string{"a": "c1", "b": "c1", "c": "c2", "d": "c2", "e": "c3"}
	sel := func() *rules.Selector {
		switch rng.Intn(4) {
		case 0:
			return &rules.Selector{Categories: []string{[]string{"c1", "c2", "c3"}[rng.Intn(3)]}}
		case 1:
			return &rules.Selector{SKUs: []string{skus[rng.Intn(5)], skus[rng.Intn(5)]}}
		case 2:
			return &rules.Selector{All: true}
		default:
			return &rules.Selector{SKUs: []string{skus[rng.Intn(5)]}}
		}
	}
	groups := []string{"", "", "g1", "g2"}
	rs := &rules.RuleSet{}
	nr := 1 + rng.Intn(5)
	for i := 0; i < nr; i++ {
		r := rules.Rule{ID: fmt.Sprintf("r%d", i), Priority: rng.Intn(3), ExclusivityGroup: groups[rng.Intn(4)]}
		if rng.Intn(4) == 0 {
			r.MaxApplications = 1 + rng.Intn(2)
		}
		switch rng.Intn(6) {
		case 0:
			r.Type, r.Target, r.Percent = rules.TypePercentOff, sel(), "12.5"
			if rng.Intn(2) == 0 {
				r.Percent = "40"
			}
		case 1:
			r.Type, r.Target, r.Amount = rules.TypeFixedOff, sel(), int64(50+rng.Intn(500))
		case 2:
			r.Type = rules.TypeBuyXGetY
			r.Buy = &rules.Component{Selector: *sel(), Qty: 1 + rng.Intn(2)}
			r.Get = &rules.Component{Selector: *sel(), Qty: 1}
			if rng.Intn(3) == 0 {
				r.GetPercent = "50"
			}
		case 3:
			r.Type = rules.TypeBundle
			p := int64(300 + rng.Intn(1500))
			r.Price = &p
			r.Components = []rules.Component{{Selector: *sel(), Qty: 1}, {Selector: *sel(), Qty: 1 + rng.Intn(2)}}
		case 4:
			r.MaxApplications = 0
			r.Type, r.Percent, r.MinSubtotal = rules.TypeOrderPercentOff, "10", int64(rng.Intn(4000))
			if rng.Intn(3) == 0 {
				f := false
				r.Stackable = &f
			}
		case 5:
			r.MaxApplications = 0
			r.Type, r.Amount, r.MinSubtotal = rules.TypeOrderFixedOff, int64(100+rng.Intn(600)), int64(rng.Intn(4000))
		}
		rs.Rules = append(rs.Rules, r)
	}
	var lines []Line
	units := 0
	for i := 0; i < 1+rng.Intn(4) && units < 7; i++ {
		s := skus[rng.Intn(5)]
		q := 1 + rng.Intn(min(3, 7-units))
		units += q
		lines = append(lines, Line{ID: fmt.Sprintf("l%d", i), SKU: s, Category: catOf[s], UnitPrice: int64(rng.Intn(25))*100 + int64(rng.Intn(3))*33, Qty: q})
	}
	return rs, lines
}

// TestEngineMatchesBruteForce: on thousands of random small carts and rule
// sets (every rule type, exclusivity groups, max_applications, thresholds,
// non-stackable order rules) the engine's total equals the oracle's minimum.
func TestEngineMatchesBruteForce(t *testing.T) {
	seed := int64(20261208)
	if s := os.Getenv("ORACLE_SEED"); s != "" {
		fmt.Sscan(s, &seed)
	}
	rng := rand.New(rand.NewSource(seed))
	n := 4000
	if s := os.Getenv("ORACLE_N"); s != "" {
		fmt.Sscan(s, &n)
	}
	if testing.Short() {
		n = 500
	}
	for it := 0; it < n; it++ {
		rs, lines := randomCase(rng)
		c, err := rules.Compile(1, rs)
		if err != nil {
			t.Fatalf("case %d: compile: %v", it, err)
		}
		res, err := Price(c, lines, Context{At: time.Unix(0, 0)}, Options{})
		if err != nil {
			t.Fatalf("case %d: price: %v", it, err)
		}
		want := bruteTotal(c, lines)
		if res.Total != want {
			t.Fatalf("case %d: engine total %d, brute force %d\nrules=%s\nlines=%+v\ntrace=%+v", it, res.Total, want, rs.Canonical(), lines, res.Trace)
		}
		if !res.Trace.Search.Optimal {
			t.Fatalf("case %d: small case should be solved to optimality", it)
		}
		checkInvariants(t, res)
	}
}

// checkInvariants: money adds up exactly at every level.
func checkInvariants(t *testing.T, res *Result) {
	t.Helper()
	var disc, total, applied int64
	for _, l := range res.Lines {
		var alloc int64
		for _, a := range l.Allocations {
			alloc += a.Amount
		}
		if alloc != l.Discount || l.ItemDiscount+l.OrderDiscount != l.Discount || l.Gross-l.Discount != l.Net || l.Net < 0 {
			t.Fatalf("line %s does not add up: %+v", l.LineID, l)
		}
		disc += l.Discount
		total += l.Net
	}
	for _, a := range res.Trace.Applied {
		applied += a.Saving
	}
	if disc != res.TotalDiscount || total != res.Total || res.Subtotal-res.TotalDiscount != res.Total || applied != disc {
		t.Fatalf("totals do not add up: disc=%d applied=%d total=%d res=%+v", disc, applied, total, res)
	}
}

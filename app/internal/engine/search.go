package engine

import (
	"encoding/binary"
	"math"
	"sort"

	"promoengine/internal/rules"
)

// key is the additive objective of an item-level solution, compared
// lexicographically: larger saving, then larger sum of rule priorities, then
// smaller sum of rule ranks (rank = position of the rule ID in sorted order,
// i.e. "lower rule ID wins"). Because every component is a sum over
// applications, prefix + completion comparisons stay consistent, which is what
// makes the transposition-table pruning below exact.
type key struct{ save, prio, rank int64 }

func (a key) better(b key) bool {
	if a.save != b.save {
		return a.save > b.save
	}
	if a.prio != b.prio {
		return a.prio > b.prio
	}
	return a.rank < b.rank
}

func (a key) add(b key, n int64) key {
	return key{a.save + b.save*n, a.prio + b.prio*n, a.rank + b.rank*n}
}

const noCap = int64(math.MaxInt64)

// app is n applications of pattern pat.
type app struct{ pat, n int32 }

// itemSolution is the best item-level assignment found by one search.
type itemSolution struct {
	key     key
	apps    []app
	optimal bool // false when the node budget ran out
	greedy  int64
}

// problem holds the patterns for one pricing call. A search only reads it.
type problem struct {
	rules     []*rules.CRule
	lines     []Line
	pats      []pattern
	ruleKey   []key // per compiled rule: (0, priority, rank) per application
	budget    int   // node budget left, shared by every search in one call
	capBudget int   // part of the budget that threshold-capped searches may use
	freeApps  []app // the unconstrained optimum, used to seed capped searches
	ttLimit   int
	nodes     int
	exhaust   bool
}

func (pr *problem) patKey(p *pattern) key {
	k := pr.ruleKey[p.rule]
	k.save = p.saving
	return k
}

// solve maximises item-level savings subject to: each unit used by at most one
// application, at most one rule per exclusivity group, max_applications per
// rule, and total saving <= cap. Rules in `banned` are not used.
func (pr *problem) solve(cap int64, banned map[int32]bool) itemSolution {
	var pats []int32
	for i := range pr.pats {
		if !banned[pr.pats[i].rule] {
			pats = append(pats, int32(i))
		}
	}
	var sol itemSolution
	if cap == noCap {
		sol = pr.solveByGroups(pats)
	} else {
		sol = pr.solveCapped(pats, cap)
	}
	sol.optimal = !pr.exhaust
	sort.Slice(sol.apps, func(i, j int) bool {
		a, b := &pr.pats[sol.apps[i].pat], &pr.pats[sol.apps[j].pat]
		if a.rule != b.rule {
			return a.rule < b.rule
		}
		return sol.apps[i].pat < sol.apps[j].pat
	})
	return sol
}

// solveCapped is used when an order threshold caps item savings: the cap
// couples every line, so it is one search with groups enforced inside.
func (pr *problem) solveCapped(pats []int32, cap int64) itemSolution {
	var sol itemSolution
	if len(pats) == 0 {
		return sol
	}
	s := pr.newSearch(pats, cap, true)
	s.greedy()
	sol.greedy = s.best.save
	if k, apps, ok := pr.trimmedSeed(pats, cap); ok && k.better(s.best) {
		s.best, s.bestApps = k, apps
	}
	// Capped searches draw on their own slice of the budget, so a hard
	// threshold case cannot starve the rest of the call.
	global := pr.budget
	pr.budget = min(global, pr.capBudget)
	start := pr.budget
	if pr.budget > 0 {
		s.dfs(0, key{}, -1, 0)
	} else {
		pr.exhaust = true
	}
	used := start - pr.budget
	pr.capBudget -= used
	pr.budget = global - used
	sol.key, sol.apps = s.best, s.bestApps
	return sol
}

// trimmedSeed builds a starting solution for a capped search from the
// unconstrained optimum: drop applications of rules that are not allowed
// here, then drop the cheapest applications until the saving fits under the
// cap (or one application, if a single one closes the gap with less
// overshoot). Under a cap the search can hardly prune (the bound is the cap
// itself), so a seed close to the cap is what makes it effective.
func (pr *problem) trimmedSeed(pats []int32, cap int64) (key, []app, bool) {
	allowed := map[int32]bool{}
	for _, pi := range pats {
		allowed[pi] = true
	}
	var units []int32 // one entry per single application
	var total int64
	for _, a := range pr.freeApps {
		if !allowed[a.pat] {
			continue
		}
		for i := int32(0); i < a.n; i++ {
			units = append(units, a.pat)
			total += pr.pats[a.pat].saving
		}
	}
	if len(units) == 0 {
		return key{}, nil, false
	}
	drop := map[int]bool{}
	if total > cap {
		gap := total - cap
		idx := make([]int, len(units))
		for i := range idx {
			idx[i] = i
		}
		sort.SliceStable(idx, func(a, b int) bool { return pr.pats[units[idx[a]]].saving < pr.pats[units[idx[b]]].saving })
		var removed int64
		var cum []int
		for _, i := range idx { // cheapest first until the gap is closed
			if removed >= gap {
				break
			}
			removed += pr.pats[units[i]].saving
			cum = append(cum, i)
		}
		single := -1 // the smallest single application that closes the gap alone
		for _, i := range idx {
			if pr.pats[units[i]].saving >= gap {
				single = i
				break
			}
		}
		if single >= 0 && pr.pats[units[single]].saving < removed {
			drop[single] = true
		} else {
			for _, i := range cum {
				drop[i] = true
			}
		}
	}
	var k key
	count := map[int32]int32{}
	var order []int32
	for i, pi := range units {
		if drop[i] {
			continue
		}
		if count[pi] == 0 {
			order = append(order, pi)
		}
		count[pi]++
		k = k.add(pr.patKey(&pr.pats[pi]), 1)
	}
	if k.save > cap {
		return key{}, nil, false
	}
	apps := make([]app, 0, len(order))
	for _, pi := range order {
		apps = append(apps, app{pi, count[pi]})
	}
	return k, apps, true
}

// solveByGroups is a two-level branch-and-bound.
//
// Outer level: decisions are "which rule (or none) does exclusivity group g
// use". A node's bound is the relaxation that ignores every undecided group.
// Without group constraints the cart falls apart into small independent
// components (lines linked only by multi-line patterns or capped rules),
// each solved exactly by the inner search and memoised by its pattern set.
// If the relaxed optimum already uses at most one rule per group it is
// feasible, hence optimal for that subtree; otherwise we branch on the first
// violated group. Ties are kept (only strictly lower savings are pruned), so
// the tie-break key decides deterministically.
func (pr *problem) solveByGroups(pats []int32) itemSolution {
	var sol itemSolution
	if len(pats) == 0 {
		return sol
	}
	// Feasible incumbent and the greedy baseline: greedy with groups enforced.
	g := pr.newSearch(pats, noCap, true)
	g.greedy()
	sol.greedy = g.best.save
	best, bestApps := g.best, append([]app(nil), g.bestApps...)

	groupRules := map[int][]int32{}
	for _, pi := range pats {
		r := pr.rules[pr.pats[pi].rule]
		if r.Group < 0 {
			continue
		}
		rs := groupRules[r.Group]
		if len(rs) == 0 || rs[len(rs)-1] != pr.pats[pi].rule {
			found := false
			for _, x := range rs {
				found = found || x == pr.pats[pi].rule
			}
			if !found {
				groupRules[r.Group] = append(rs, pr.pats[pi].rule)
			}
		}
	}
	for gi := range groupRules {
		rs := groupRules[gi]
		sort.Slice(rs, func(a, b int) bool { return rs[a] < rs[b] })
	}
	assign := map[int]int32{} // decided groups: rule index, or -1 for none
	memo := map[string]compResult{}

	eval := func() (key, []app, int) {
		var allowed []int32
		for _, pi := range pats {
			r := pr.rules[pr.pats[pi].rule]
			if r.Group >= 0 {
				if a, ok := assign[r.Group]; ok && a != pr.pats[pi].rule {
					continue
				}
			}
			allowed = append(allowed, pi)
		}
		var k key
		var apps []app
		for _, cp := range pr.components(allowed, false) {
			cr := pr.solveComponent(cp, memo)
			k = k.add(cr.key, 1)
			apps = append(apps, cr.apps...)
		}
		// first undecided group whose relaxed solution uses two or more rules
		used := map[int]int32{}
		violated := -1
		for _, a := range apps {
			ri := pr.pats[a.pat].rule
			gr := pr.rules[ri].Group
			if gr < 0 {
				continue
			}
			if prev, ok := used[gr]; ok && prev != ri && (violated < 0 || gr < violated) {
				violated = gr
			}
			used[gr] = ri
		}
		return k, apps, violated
	}

	var dfs func()
	dfs = func() {
		if pr.budget <= 0 {
			pr.exhaust = true
			return
		}
		pr.budget--
		pr.nodes++
		k, apps, violated := eval()
		if k.save < best.save {
			return // bound: even ignoring undecided groups this subtree is worse
		}
		if violated < 0 {
			if k.better(best) {
				best, bestApps = k, apps
			}
			return
		}
		// Repair: keep, in every group, only the rule that saves the most in
		// the relaxed solution. The result is feasible, so it can raise the
		// incumbent at once (it never affects exactness, only pruning).
		contrib := map[int32]int64{}
		for _, a := range apps {
			contrib[pr.pats[a.pat].rule] += pr.pats[a.pat].saving * int64(a.n)
		}
		keepRule := map[int]int32{}
		for ri, v := range contrib {
			g := pr.rules[ri].Group
			if g < 0 {
				continue
			}
			if cur, ok := keepRule[g]; !ok || v > contrib[cur] || v == contrib[cur] && ri < cur {
				keepRule[g] = ri
			}
		}
		var rk key
		var rApps []app
		for _, a := range apps {
			ri := pr.pats[a.pat].rule
			if g := pr.rules[ri].Group; g >= 0 && keepRule[g] != ri {
				continue
			}
			rk = rk.add(pr.patKey(&pr.pats[a.pat]), int64(a.n))
			rApps = append(rApps, a)
		}
		if rk.better(best) {
			best, bestApps = rk, rApps
		}
		// Branch on the violated group, most valuable rule first.
		cand := append([]int32(nil), groupRules[violated]...)
		sort.SliceStable(cand, func(i, j int) bool { return contrib[cand[i]] > contrib[cand[j]] })
		for _, ri := range cand {
			assign[violated] = ri
			dfs()
		}
		assign[violated] = -1
		dfs()
		delete(assign, violated)
	}
	dfs()
	sol.key, sol.apps = best, bestApps
	return sol
}

type ttEntry struct {
	pre   key
	start int
}

type compResult struct {
	key  key
	apps []app
}

// solveComponent solves one independent component exactly (groups relaxed),
// memoised by its pattern set.
func (pr *problem) solveComponent(cp []int32, memo map[string]compResult) compResult {
	b := make([]byte, 0, len(cp)*3)
	for _, pi := range cp {
		b = binary.AppendUvarint(b, uint64(pi))
	}
	mk := string(b)
	if r, ok := memo[mk]; ok {
		return r
	}
	s := pr.newSearch(cp, noCap, false)
	s.greedy()
	if pr.budget > 0 {
		s.dfs(0, key{}, -1, 0)
	} else {
		pr.exhaust = true
	}
	r := compResult{s.best, append([]app(nil), s.bestApps...)}
	memo[mk] = r
	return r
}

// components groups patterns into independent sub-problems (union-find on
// lines). Lines are joined when one pattern covers several of them, when a
// rule with max_applications touches them, and (if groups is set) when two
// different rules of one exclusivity group touch them.
func (pr *problem) components(pats []int32, groups bool) [][]int32 {
	parent := make([]int32, len(pr.lines))
	for i := range parent {
		parent[i] = int32(i)
	}
	var find func(int32) int32
	find = func(x int32) int32 {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int32) {
		ra, rb := find(a), find(b)
		if ra != rb {
			if ra < rb {
				parent[rb] = ra
			} else {
				parent[ra] = rb
			}
		}
	}
	firstLineOfRule := map[int32]int32{}
	groupRule := map[int]int32{} // group -> first rule seen
	groupLine := map[int]int32{}
	contested := map[int]bool{}
	for _, pi := range pats {
		p := &pr.pats[pi]
		for _, l := range p.lines[1:] {
			union(p.lines[0], l)
		}
		r := pr.rules[p.rule]
		if r.MaxApps > 0 {
			if f, ok := firstLineOfRule[p.rule]; ok {
				union(f, p.lines[0])
			} else {
				firstLineOfRule[p.rule] = p.lines[0]
			}
		}
		if groups && r.Group >= 0 {
			if gr, ok := groupRule[r.Group]; !ok {
				groupRule[r.Group] = p.rule
				groupLine[r.Group] = p.lines[0]
			} else if gr != p.rule {
				contested[r.Group] = true
			}
		}
	}
	for _, pi := range pats {
		p := &pr.pats[pi]
		if g := pr.rules[p.rule].Group; g >= 0 && contested[g] {
			union(groupLine[g], p.lines[0])
		}
	}
	byRoot := map[int32]int{}
	var comps [][]int32
	for _, pi := range pats { // pats is in ascending order, so this is deterministic
		root := find(pr.pats[pi].lines[0])
		ci, ok := byRoot[root]
		if !ok {
			ci = len(comps)
			byRoot[root] = ci
			comps = append(comps, nil)
		}
		comps[ci] = append(comps[ci], pi)
	}
	return comps
}

// search is a branch-and-bound over one component.
type search struct {
	pr       *problem
	cap      int64
	enforce  bool            // enforce exclusivity groups (false = relaxed)
	relaxed  bool            // no groups and no cap: dominance reductions apply
	opts     [][]int32       // relaxed: per line, the non-dominated branching options
	def      []int32         // relaxed: per line, best uncapped single-unit pattern or -1
	gain     map[int32]int64 // relaxed: saving minus the defaults of the units used
	dOpts    []dualOpt       // relaxed: options with positive gain, for the dual bound
	dOptsOf  [][]int32
	dDef     []float64
	dY       []float64
	dActive  []bool
	dOrder   []int32
	order    []int32   // lines to branch on: highest unit price first
	byLine   [][]int32 // per line: patterns covering it, best saving first
	bulkOK   []bool    // per line: only single-unit patterns cover it
	share    []float64 // per line: upper bound of saving per remaining unit
	rem      []int32   // remaining units per line
	ub       float64   // sum of rem*share over component lines
	groups   []int32   // exclusivity groups in this component
	choice   map[int]int32
	capped   []int32 // rules with max_applications in this component
	apps     map[int32]int32
	cur      []app
	best     key
	bestApps []app
	tt       map[string]ttEntry
	keyBuf   []byte
}

func (pr *problem) newSearch(pats []int32, cap int64, enforce bool) *search {
	s := &search{pr: pr, cap: cap, enforce: enforce, choice: map[int]int32{}, apps: map[int32]int32{}, tt: map[string]ttEntry{}}
	n := len(pr.lines)
	s.byLine = make([][]int32, n)
	s.bulkOK = make([]bool, n)
	s.share = make([]float64, n)
	s.rem = make([]int32, n)
	inComp := make([]bool, n)
	seenGroup, seenRule := map[int]bool{}, map[int32]bool{}
	for i := range s.bulkOK {
		s.bulkOK[i] = true
	}
	for _, pi := range pats {
		p := &pr.pats[pi]
		for k, l := range p.lines {
			inComp[l] = true
			s.byLine[l] = append(s.byLine[l], pi)
			if p.size > 1 {
				s.bulkOK[l] = false
			}
			if sh := float64(p.alloc[k]) / float64(p.cnt[k]); sh > s.share[l] {
				s.share[l] = sh
			}
		}
		r := pr.rules[p.rule]
		if enforce && r.Group >= 0 && !seenGroup[r.Group] {
			seenGroup[r.Group] = true
			s.groups = append(s.groups, int32(r.Group))
		}
		if r.MaxApps > 0 && !seenRule[p.rule] {
			seenRule[p.rule] = true
			s.capped = append(s.capped, p.rule)
		}
	}
	sort.Slice(s.groups, func(i, j int) bool { return s.groups[i] < s.groups[j] })
	sort.Slice(s.capped, func(i, j int) bool { return s.capped[i] < s.capped[j] })
	for l := 0; l < n; l++ {
		if !inComp[l] {
			continue
		}
		s.order = append(s.order, int32(l))
		s.rem[l] = int32(pr.lines[l].Qty)
		s.ub += float64(s.rem[l]) * s.share[l]
		bl := s.byLine[l]
		sort.SliceStable(bl, func(i, j int) bool {
			a, b := &pr.pats[bl[i]], &pr.pats[bl[j]]
			if a.saving != b.saving {
				return a.saving > b.saving
			}
			if a.rule != b.rule {
				return a.rule < b.rule
			}
			return bl[i] < bl[j]
		})
	}
	sort.SliceStable(s.order, func(i, j int) bool {
		return pr.lines[s.order[i]].UnitPrice > pr.lines[s.order[j]].UnitPrice
	})
	if cap == noCap && !enforce {
		s.prepareRelaxed()
	} else {
		s.opts = s.byLine
		s.def = make([]int32, n)
		for i := range s.def {
			s.def[i] = -1
		}
		s.prepareDual(make([]int64, n)) // no defaults: gain = saving
	}
	return s
}

// prepareRelaxed applies two exact dominance rules that hold when there is
// no cap and no exclusivity constraint:
//
//  1. A unit left at full price, or given a single-unit rule worse than the
//     line's best uncapped single-unit rule ("default"), can always switch to
//     the default: it is free, and the default has no application limit. So
//     per line only the default, capped single-unit rules better than it,
//     and multi-unit patterns remain.
//  2. A multi-unit pattern that saves strictly less than the defaults of the
//     units it consumes is never needed.
//
// The upper-bound shares are recomputed over the remaining patterns only.
func (s *search) prepareRelaxed() {
	pr := s.pr
	n := len(pr.lines)
	s.relaxed = true
	s.def = make([]int32, n)
	s.opts = make([][]int32, n)
	defSave := make([]int64, n)
	for _, l := range s.order {
		s.def[l] = -1
		for _, pi := range s.byLine[l] {
			p := &pr.pats[pi]
			if p.size == 1 && pr.rules[p.rule].MaxApps == 0 &&
				(s.def[l] < 0 || pr.patKey(p).better(pr.patKey(&pr.pats[s.def[l]]))) {
				s.def[l] = pi
			}
		}
		if s.def[l] >= 0 {
			defSave[l] = pr.pats[s.def[l]].saving
		}
	}
	keep := func(pi int32, l int32) bool {
		p := &pr.pats[pi]
		if p.size == 1 {
			return pi != s.def[l] && pr.rules[p.rule].MaxApps > 0 &&
				(s.def[l] < 0 || pr.patKey(p).better(pr.patKey(&pr.pats[s.def[l]])))
		}
		// Keep only if strictly better (by the full objective key) than
		// giving each of its units the line default.
		var base key
		for k, ln := range p.lines {
			if d := s.def[ln]; d >= 0 {
				base = base.add(pr.patKey(&pr.pats[d]), int64(p.cnt[k]))
			}
		}
		return pr.patKey(p).better(base)
	}
	s.ub = 0
	for _, l := range s.order {
		s.share[l] = float64(defSave[l])
	}
	for _, l := range s.order {
		for _, pi := range s.byLine[l] {
			if keep(pi, l) {
				s.opts[l] = append(s.opts[l], pi)
			}
		}
	}
	s.gain = map[int32]int64{}
	for _, l := range s.order {
		for _, pi := range s.opts[l] {
			p := &pr.pats[pi]
			g := p.saving
			for k, ln := range p.lines {
				g -= int64(p.cnt[k]) * defSave[ln]
			}
			s.gain[pi] = g
		}
		ol := s.opts[l]
		sort.SliceStable(ol, func(i, j int) bool { return s.gain[ol[i]] > s.gain[ol[j]] }) // best gain first
	}
	// The cheap incremental bound (sum of rem*share) stays as a first filter;
	// shares use an equal split of each option's gain over the defaults.
	for _, l := range s.order {
		s.share[l] = float64(defSave[l])
	}
	for _, l := range s.order {
		for _, pi := range s.opts[l] {
			p := &pr.pats[pi]
			g := p.saving
			for k, ln := range p.lines {
				g -= int64(p.cnt[k]) * defSave[ln]
			}
			for _, ln := range p.lines {
				s.share[ln] = max(s.share[ln], float64(defSave[ln])+float64(max(g, 0))/float64(p.size)+1e-6)
			}
		}
	}
	for _, l := range s.order {
		s.ub += float64(s.rem[l]) * s.share[l]
	}
	s.prepareDual(defSave)
}

// dualOpt is one kept option seen by the dual bound.
type dualOpt struct {
	rule  int32
	lines []int32
	cnt   []int32
	gain  float64 // saving minus the defaults of its units (> 0)
}

// prepareDual lists the options with positive gain over the line defaults.
func (s *search) prepareDual(defSave []int64) {
	pr := s.pr
	s.dOptsOf = make([][]int32, len(pr.lines))
	seen := map[int32]bool{}
	for _, l := range s.order {
		for _, pi := range s.opts[l] {
			if seen[pi] {
				continue
			}
			seen[pi] = true
			p := &pr.pats[pi]
			g := float64(p.saving)
			for k, ln := range p.lines {
				g -= float64(int64(p.cnt[k]) * defSave[ln])
			}
			if g <= 0 {
				continue
			}
			for _, ln := range p.lines {
				s.dOptsOf[ln] = append(s.dOptsOf[ln], int32(len(s.dOpts)))
			}
			s.dOpts = append(s.dOpts, dualOpt{p.rule, p.lines, p.cnt, g})
		}
	}
	s.dDef = make([]float64, len(pr.lines))
	for l := range defSave {
		s.dDef[l] = float64(defSave[l])
	}
	s.dY = make([]float64, len(pr.lines))
	s.dActive = make([]bool, len(s.dOpts))
	s.dOrder = append([]int32(nil), s.order...)
	sort.SliceStable(s.dOrder, func(i, j int) bool { return s.rem[s.dOrder[i]] > s.rem[s.dOrder[j]] })
}

// dualBound bounds what the remaining units can still save. Only options that
// can still be applied (enough units left on every line, application limit
// not reached) take part, since remaining quantities only shrink below this
// node. Per-line credits y >= 0 are kept dual-feasible for those options
// (sum over an option's units of y >= its gain), so by LP duality
// sum(rem * (default + y)) is an upper bound. y starts from an equal split
// of each gain and is lowered line by line (coordinate descent, lines with
// the most units first); every step keeps every constraint satisfied.
func (s *search) dualBound() float64 {
	y := s.dY
	for _, l := range s.order {
		y[l] = 0
	}
	for oi := range s.dOpts {
		o := &s.dOpts[oi]
		ok := true
		for k, ln := range o.lines {
			if s.rem[ln] < o.cnt[k] {
				ok = false
				break
			}
		}
		if r := s.pr.rules[o.rule]; ok && r.MaxApps > 0 && s.apps[o.rule] >= int32(r.MaxApps) {
			ok = false
		} else if ok && s.enforce && r.Group >= 0 {
			if c, chosen := s.choice[r.Group]; chosen && c != o.rule {
				ok = false
			}
		}
		s.dActive[oi] = ok
		if ok {
			var size int32
			for _, c := range o.cnt {
				size += c
			}
			for _, ln := range o.lines {
				y[ln] = max(y[ln], o.gain/float64(size))
			}
		}
	}
	for pass := 0; pass < 2; pass++ {
		for _, l := range s.dOrder {
			if s.rem[l] == 0 {
				continue
			}
			need := 0.0
			for _, oi := range s.dOptsOf[l] {
				if !s.dActive[oi] {
					continue
				}
				o := &s.dOpts[oi]
				rest, mine := o.gain, 0.0
				for k, ln := range o.lines {
					if ln == l {
						mine = float64(o.cnt[k])
					} else {
						rest -= float64(o.cnt[k]) * y[ln]
					}
				}
				need = max(need, rest/mine)
			}
			y[l] = need
		}
	}
	ub := 0.0
	for _, l := range s.order {
		if s.rem[l] > 0 {
			ub += float64(s.rem[l]) * (s.dDef[l] + y[l] + 1e-6) // margin keeps float rounding on the safe side
		}
	}
	return ub
}

// dfs branches on the first line with remaining units (in s.order). At line
// l it either applies one more option, in non-decreasing option order so
// each multiset of patterns is generated once, or finishes the line: every
// remaining unit of l takes the default (relaxed mode) or full price.
// Application order never matters (units of a line are identical and every
// constraint is on final counts), so this enumeration is complete.
func (s *search) dfs(from int, pre key, optLine int32, start int) {
	pr := s.pr
	if pr.budget <= 0 {
		pr.exhaust = true
		return
	}
	pr.budget--
	pr.nodes++
	for from < len(s.order) && s.rem[s.order[from]] == 0 {
		from++
	}
	if from == len(s.order) {
		if pre.better(s.best) {
			s.best = pre
			s.bestApps = append(s.bestApps[:0], s.cur...)
		}
		return
	}
	ub := s.ub
	if s.cap != noCap {
		ub = min(ub, float64(s.cap-pre.save))
	}
	if float64(pre.save)+ub < float64(s.best.save)-1e-6 {
		return
	}
	if db := s.dualBound(); s.cap == noCap && float64(pre.save)+db < float64(s.best.save)-1e-6 ||
		s.cap != noCap && float64(pre.save)+min(db, float64(s.cap-pre.save)) < float64(s.best.save)-1e-6 {
		return
	}
	l := s.order[from]
	if l != optLine {
		start = 0
	}
	// Transposition table. An entry (p, st) means this remaining sub-problem
	// was explored with prefix p over options >= st. A new visit whose prefix
	// is not better and whose option range is no wider cannot do better.
	k := s.stateKey(pre)
	v, ok := s.tt[k]
	if ok && !pre.better(v.pre) && start >= v.start {
		return
	}
	if !ok && len(s.tt) < pr.ttLimit || ok && !v.pre.better(pre) && start <= v.start {
		s.tt[k] = ttEntry{pre, start}
	}
	for i := start; i < len(s.opts[l]); i++ {
		pi := s.opts[l][i]
		p := &pr.pats[pi]
		if s.times(p, pre) == 0 {
			continue
		}
		undo := s.apply(pi, 1)
		s.dfs(from, pre.add(pr.patKey(p), 1), l, i)
		undo()
		if pr.budget <= 0 {
			return
		}
	}
	if d := s.def[l]; d >= 0 {
		n := s.rem[l]
		undo := s.apply(d, n)
		s.dfs(from, pre.add(pr.patKey(&pr.pats[d]), int64(n)), l, 0)
		undo()
		return
	}
	drop := s.rem[l]
	s.rem[l] = 0
	s.ub -= float64(drop) * s.share[l]
	s.dfs(from, pre, l, 0)
	s.rem[l] = drop
	s.ub += float64(drop) * s.share[l]
}

// times returns how many times pattern p can be applied now (0 = infeasible).
func (s *search) times(p *pattern, pre key) int32 {
	r := s.pr.rules[p.rule]
	if s.enforce && r.Group >= 0 {
		if c, ok := s.choice[r.Group]; ok && c != p.rule {
			return 0
		}
	}
	n := int32(math.MaxInt32)
	for k, l := range p.lines {
		n = min(n, s.rem[l]/p.cnt[k])
	}
	if r.MaxApps > 0 {
		n = min(n, int32(r.MaxApps)-s.apps[p.rule])
	}
	if s.cap != noCap {
		n = min(n, int32(min((s.cap-pre.save)/p.saving, math.MaxInt32)))
	}
	return max(n, 0)
}

// apply applies pattern pi n times and returns an undo function.
func (s *search) apply(pi int32, n int32) (undo func()) {
	p := &s.pr.pats[pi]
	r := s.pr.rules[p.rule]
	for k, l := range p.lines {
		s.rem[l] -= p.cnt[k] * n
		s.ub -= float64(p.cnt[k]*n) * s.share[l]
	}
	setGroup := false
	if s.enforce && r.Group >= 0 {
		if _, ok := s.choice[r.Group]; !ok {
			s.choice[r.Group] = p.rule
			setGroup = true
		}
	}
	s.apps[p.rule] += n
	s.cur = append(s.cur, app{pi, n})
	return func() {
		s.cur = s.cur[:len(s.cur)-1]
		s.apps[p.rule] -= n
		if setGroup {
			delete(s.choice, r.Group)
		}
		for k, l := range p.lines {
			s.rem[l] += p.cnt[k] * n
			s.ub += float64(p.cnt[k]*n) * s.share[l]
		}
	}
}

// greedy seeds the incumbent: patterns in order of saving, each applied as
// many times as it still fits. This is also the "greedy baseline" reported in
// the trace.
func (s *search) greedy() {
	var all []int32
	seen := map[int32]bool{}
	src := s.byLine
	if s.relaxed {
		src = s.opts // non-dominated options; defaults are appended below
	}
	for _, l := range s.order {
		for _, pi := range src[l] {
			if !seen[pi] {
				seen[pi] = true
				all = append(all, pi)
			}
		}
	}
	// Plain greedy orders by saving. In relaxed mode the incumbent orders by
	// gain over the line defaults instead, then fills every unit left over
	// with its line default: a much better starting point for the search.
	score := func(pi int32) int64 {
		if s.relaxed {
			return s.gain[pi]
		}
		return s.pr.pats[pi].saving
	}
	sort.Slice(all, func(i, j int) bool {
		a, b := &s.pr.pats[all[i]], &s.pr.pats[all[j]]
		if sa, sb := score(all[i]), score(all[j]); sa != sb {
			return sa > sb
		}
		if a.rule != b.rule {
			return a.rule < b.rule
		}
		return all[i] < all[j]
	})
	if s.relaxed {
		for _, l := range s.order {
			if d := s.def[l]; d >= 0 && !seen[d] {
				seen[d] = true
				all = append(all, d)
			}
		}
	}
	var k key
	var undos []func()
	for _, pi := range all {
		p := &s.pr.pats[pi]
		if n := s.times(p, k); n > 0 {
			undos = append(undos, s.apply(pi, n))
			k = k.add(s.pr.patKey(p), int64(n))
		}
	}
	s.best = k
	s.bestApps = append([]app(nil), s.cur...)
	for i := len(undos) - 1; i >= 0; i-- {
		undos[i]()
	}
}

// stateKey identifies the remaining sub-problem. Under a cap, what remains
// also depends on how much of the cap is left, so the prefix saving is part
// of the state (a bigger prefix is NOT dominant when a cap applies).
func (s *search) stateKey(pre key) string {
	b := s.keyBuf[:0]
	if s.cap != noCap {
		b = binary.AppendVarint(b, pre.save)
	}
	for _, l := range s.order {
		b = binary.AppendUvarint(b, uint64(s.rem[l]))
	}
	for _, g := range s.groups {
		c, ok := s.choice[int(g)]
		if !ok {
			c = -1
		}
		b = binary.AppendVarint(b, int64(c))
	}
	for _, r := range s.capped {
		b = binary.AppendUvarint(b, uint64(s.apps[r]))
	}
	s.keyBuf = b
	return string(b)
}

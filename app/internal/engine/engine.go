// Package engine prices a cart against a compiled rule set. It is a pure
// function of (rule set version, cart, customer context, time): it never
// touches the database, so the same inputs always give the same total and
// trace. That property is what makes quote replay possible.
package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"promoengine/internal/money"
	"promoengine/internal/rules"
)

// Line is one cart line. All units of a line are identical.
type Line struct {
	ID        string `json:"line_id"`
	SKU       string `json:"sku"`
	Category  string `json:"category"`
	UnitPrice int64  `json:"unit_price"`
	Qty       int    `json:"qty"`
}

// Context is everything about the customer and moment of pricing. It is
// stored with every quote so a replay sees exactly what the original saw.
type Context struct {
	At          time.Time         `json:"at"`
	BranchID    string            `json:"branch_id,omitempty"`
	CustomerID  string            `json:"customer_id,omitempty"`
	VisitNumber int               `json:"visit_number,omitempty"` // this order's visit number in the calendar month
	UsedLimited []string          `json:"used_limited,omitempty"` // limited rules already claimed in their window
	Excluded    map[string]string `json:"excluded,omitempty"`     // rule ID -> reason (forced out at redemption)
}

// Options bound the work done for one cart.
type Options struct {
	NodeBudget         int `json:"node_budget"` // search nodes across all searches of one call
	MaxPatternsPerRule int `json:"max_patterns_per_rule"`
	MaxOrderSubsets    int `json:"max_order_subsets"` // order-rule combinations evaluated (deterministic bound)
	CappedBudget       int `json:"capped_budget"`     // nodes for threshold-capped item searches (part of NodeBudget)
	TTLimit            int `json:"tt_limit"`
}

// DefaultOptions keeps a 30-line cart with hundreds of candidate rules well
// inside the 50 ms budget (see docs/DESIGN.md for measurements).
var DefaultOptions = Options{NodeBudget: 25_000, MaxPatternsPerRule: 2_000, MaxOrderSubsets: 4_096, CappedBudget: 8_000, TTLimit: 100_000}

// Limits on cart size.
const (
	MaxLines    = 200
	MaxQty      = 10_000
	MaxUnits    = 20_000
	MaxPrice    = int64(1_000_000_000_000) // 10^12 minor units per unit
	MaxSubtotal = int64(100_000_000_000_000)
)

// Allocation is the part of a discount booked against one line.
type Allocation struct {
	Rule   string `json:"rule"`
	Amount int64  `json:"amount"`
}

// LineResult is a priced line. Discount = ItemDiscount + OrderDiscount and
// Net = Gross - Discount. A return of this line refunds Net.
type LineResult struct {
	LineID        string       `json:"line_id"`
	SKU           string       `json:"sku"`
	Qty           int          `json:"qty"`
	UnitPrice     int64        `json:"unit_price"`
	Gross         int64        `json:"gross"`
	ItemDiscount  int64        `json:"item_discount"`
	OrderDiscount int64        `json:"order_discount"`
	Discount      int64        `json:"discount"`
	Net           int64        `json:"net"`
	Allocations   []Allocation `json:"allocations,omitempty"`
}

// Applied is one rule that changed the price.
type Applied struct {
	Rule         string   `json:"rule"`
	Scope        string   `json:"scope"` // "item" or "order"
	Applications int      `json:"applications"`
	Units        []string `json:"units,omitempty"`
	Saving       int64    `json:"saving"`
}

// Rejected is a candidate rule that did not apply, with the reason.
type Rejected struct {
	Rule   string `json:"rule"`
	Reason string `json:"reason"`
}

// SearchInfo describes the optimisation for auditors and the harness.
type SearchInfo struct {
	Optimal          bool  `json:"optimal"`
	Nodes            int   `json:"nodes"`
	CandidateRules   int   `json:"candidate_rules"`
	Patterns         int   `json:"patterns"`
	GreedyItemSaving int64 `json:"greedy_item_saving"`
}

// Trace explains a price.
type Trace struct {
	Version  int64      `json:"version"`
	Applied  []Applied  `json:"applied"`
	Rejected []Rejected `json:"rejected"`
	Search   SearchInfo `json:"search"`
}

// Result is a priced cart.
type Result struct {
	Version       int64        `json:"rule_set_version"`
	Subtotal      int64        `json:"subtotal"`
	TotalDiscount int64        `json:"total_discount"`
	Total         int64        `json:"total"`
	Lines         []LineResult `json:"lines"`
	Trace         Trace        `json:"trace"`
	TraceHash     string       `json:"trace_hash"`
}

// CartError is a client error in the cart.
type CartError struct{ Msg string }

func (e *CartError) Error() string { return e.Msg }

// ValidateCart checks the cart shape and sizes.
func ValidateCart(lines []Line) error {
	if len(lines) == 0 || len(lines) > MaxLines {
		return &CartError{fmt.Sprintf("cart must have 1..%d lines", MaxLines)}
	}
	ids := map[string]bool{}
	units := 0
	var sub int64
	for _, l := range lines {
		if l.ID == "" || strings.Contains(l.ID, "#") || ids[l.ID] {
			return &CartError{fmt.Sprintf("line_id %q must be unique, non-empty and contain no '#'", l.ID)}
		}
		ids[l.ID] = true
		if l.SKU == "" {
			return &CartError{fmt.Sprintf("line %q: sku required", l.ID)}
		}
		if l.Qty < 1 || l.Qty > MaxQty {
			return &CartError{fmt.Sprintf("line %q: qty must be 1..%d", l.ID, MaxQty)}
		}
		if l.UnitPrice < 0 || l.UnitPrice > MaxPrice {
			return &CartError{fmt.Sprintf("line %q: unit_price must be 0..%d", l.ID, MaxPrice)}
		}
		units += l.Qty
		sub += l.UnitPrice * int64(l.Qty)
		if sub > MaxSubtotal {
			return &CartError{"cart subtotal too large"}
		}
	}
	if units > MaxUnits {
		return &CartError{fmt.Sprintf("cart has more than %d units", MaxUnits)}
	}
	return nil
}

// eligibility checks the non-cart conditions of a rule.
func eligibility(r *rules.CRule, ctx *Context, used map[string]bool) string {
	if reason, ok := ctx.Excluded[r.ID]; ok {
		return reason
	}
	if (!r.From.IsZero() && ctx.At.Before(r.From)) || (!r.To.IsZero() && !ctx.At.Before(r.To)) {
		return "outside_validity_window"
	}
	if r.Branches != nil {
		if _, ok := r.Branches[ctx.BranchID]; !ok {
			return "branch_not_eligible"
		}
	}
	if r.NeedsCustomer() && ctx.CustomerID == "" {
		return "requires_customer"
	}
	if r.NthVisit > 0 && ctx.VisitNumber != r.NthVisit {
		return fmt.Sprintf("not_nth_visit(visit=%d,required=%d)", ctx.VisitNumber, r.NthVisit)
	}
	if r.LimitDays > 0 && used[r.ID] {
		return fmt.Sprintf("customer_limit_used(once_per_%d_days)", r.LimitDays)
	}
	return ""
}

type orderChoice struct {
	rules  []int32 // order rules applied, in application order
	discs  []int64
	item   itemSolution
	total  int64
	key    key // (−total, prio, rank) folded into key for comparison
	netItm int64
}

// Price computes the lowest valid total for the cart under rule set c.
func Price(c *rules.Compiled, lines []Line, ctx Context, opt Options) (*Result, error) {
	if err := ValidateCart(lines); err != nil {
		return nil, err
	}
	if opt.NodeBudget == 0 {
		opt = DefaultOptions
	}
	used := map[string]bool{}
	for _, id := range ctx.UsedLimited {
		used[id] = true
	}
	var subtotal int64
	skus, cats := make([]string, 0, len(lines)), make([]string, 0, len(lines))
	for _, l := range lines {
		subtotal += l.UnitPrice * int64(l.Qty)
		skus = append(skus, l.SKU)
		cats = append(cats, l.Category)
	}

	pr := &problem{rules: c.Rules, lines: lines, budget: opt.NodeBudget, capBudget: opt.CappedBudget, ttLimit: opt.TTLimit}
	pr.ruleKey = make([]key, len(c.Rules))
	for i, r := range c.Rules {
		pr.ruleKey[i] = key{0, r.Priority, int64(r.Index)}
	}
	rejected := map[int32]string{}
	truncated := false

	// 1. Item rules: only those indexed under the cart's SKUs/categories.
	itemCands := c.ItemCandidates(skus, cats)
	gen := genCtx{lines: lines, limit: opt.MaxPatternsPerRule}
	var eligibleItems []int32
	for _, ri := range itemCands {
		r := c.Rules[ri]
		if why := eligibility(r, &ctx, used); why != "" {
			rejected[ri] = why
			continue
		}
		ps, cut := gen.genPatterns(r)
		truncated = truncated || cut
		if len(ps) == 0 {
			rejected[ri] = "insufficient_qualifying_units"
			continue
		}
		eligibleItems = append(eligibleItems, ri)
		pr.pats = append(pr.pats, ps...)
	}

	// 2. Order rules: filter by conditions and the gross threshold.
	var orderCands []int32
	for _, ri := range c.OrderRules() {
		r := c.Rules[ri]
		if why := eligibility(r, &ctx, used); why != "" {
			rejected[ri] = why
			continue
		}
		if subtotal < r.MinSubtotal {
			rejected[ri] = "below_threshold"
			continue
		}
		orderCands = append(orderCands, ri)
	}
	sort.SliceStable(orderCands, func(i, j int) bool {
		a, b := c.Rules[orderCands[i]], c.Rules[orderCands[j]]
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		return a.Index < b.Index
	})

	// 3. Best item-level solution without constraints.
	free := pr.solve(noCap, nil)
	pr.freeApps = free.apps
	greedy := free.greedy

	// 4. Every exclusivity-consistent subset of order rules. For a subset the
	// order discount only grows as the item-discounted subtotal grows, so the
	// best choice is the largest item saving that keeps every threshold met:
	// a cap on item savings. Each distinct (cap, banned groups) is solved once.
	memo := map[string]itemSolution{}
	usesBanned := func(bannedGroups []int) bool {
		for _, a := range free.apps {
			g := c.Rules[pr.pats[a.pat].rule].Group
			for _, bg := range bannedGroups {
				if g >= 0 && g == bg {
					return true
				}
			}
		}
		return false
	}
	itemFor := func(cap int64, bannedGroups []int) itemSolution {
		banned := map[int32]bool{}
		usedBanned := false
		for _, ri := range eligibleItems {
			g := c.Rules[ri].Group
			for _, bg := range bannedGroups {
				if g == bg {
					banned[ri] = true
				}
			}
		}
		for _, a := range free.apps {
			if banned[pr.pats[a.pat].rule] {
				usedBanned = true
			}
		}
		if cap >= free.key.save && !usedBanned {
			return free // the unconstrained optimum is still feasible
		}
		mk := fmt.Sprint(cap, bannedGroups)
		if s, ok := memo[mk]; ok {
			return s
		}
		s := pr.solve(cap, banned)
		memo[mk] = s
		return s
	}

	// applyOrder applies a subset of order rules (in order) to a net amount.
	applyOrder := func(subset []int32, net int64) (discs []int64, total int64, k key) {
		running := net
		for _, ri := range subset {
			r := c.Rules[ri]
			var d int64
			if r.Kind == rules.KindOrderPercent {
				d = money.PercentOf(running, r.BP)
			} else {
				d = min(r.Amount, running)
			}
			discs = append(discs, d)
			running -= d
			k = k.add(key{d, r.Priority, int64(r.Index)}, 1)
		}
		return discs, running, k
	}
	var best *orderChoice
	type deferredSubset struct {
		subset       []int32
		cap          int64
		bannedGroups []int
	}
	var deferred []deferredSubset
	evaluate := func(subset []int32, cap int64, bannedGroups []int) {
		item := itemFor(cap, bannedGroups)
		ch := &orderChoice{rules: subset, item: item, netItm: subtotal - item.key.save}
		discs, total, k := applyOrder(subset, ch.netItm)
		ch.discs, ch.total, ch.key = discs, total, item.key.add(k, 1)
		if best == nil || ch.total < best.total || (ch.total == best.total && keyTieBetter(ch.key, best.key)) {
			best = ch
		}
	}
	// consider evaluates a subset at once when the unconstrained item optimum
	// still fits it; otherwise the subset needs a capped search and is
	// deferred until every cheap subset has set the incumbent.
	consider := func(subset []int32) {
		cap := noCap
		var bannedGroups []int
		for _, ri := range subset {
			r := c.Rules[ri]
			cap = min(cap, subtotal-r.MinSubtotal)
			if !r.Stackable {
				cap = 0
			}
			if r.Group >= 0 {
				bannedGroups = append(bannedGroups, r.Group)
			}
		}
		if cap >= free.key.save && !usesBanned(bannedGroups) {
			evaluate(subset, cap, bannedGroups)
			return
		}
		deferred = append(deferred, deferredSubset{subset, cap, bannedGroups})
	}
	// The empty set and every single order rule are always evaluated, so the
	// subset bound below can only ever cut multi-rule stacks.
	consider(nil)
	for _, ri := range orderCands {
		consider([]int32{ri})
	}
	// Then every valid stack, higher-priority rules first, until the bound.
	var subset []int32
	usedGroup := map[int]bool{}
	evaluated := 0
	var walk func(i int)
	walk = func(i int) {
		if evaluated >= opt.MaxOrderSubsets {
			truncated = true
			return
		}
		if i == len(orderCands) {
			if len(subset) > 1 {
				evaluated++
				consider(append([]int32(nil), subset...))
			}
			return
		}
		r := c.Rules[orderCands[i]]
		canAdd := r.Stackable && !(r.Group >= 0 && usedGroup[r.Group])
		if canAdd {
			if r.Group >= 0 {
				usedGroup[r.Group] = true
			}
			subset = append(subset, orderCands[i])
			walk(i + 1) // with orderCands[i]
			subset = subset[:len(subset)-1]
			if r.Group >= 0 {
				delete(usedGroup, r.Group)
			}
		}
		walk(i + 1) // without orderCands[i]
	}
	walk(0)
	// Capped subsets. Item saving can be at most min(cap, unconstrained
	// optimum), and the total only falls as item saving rises, so
	// applyOrder(subtotal - that) is a lower bound on the subset's total. A
	// subset whose bound is already worse than the incumbent cannot win and
	// is skipped without searching (exact pruning).
	lbs := make([]int64, len(deferred))
	for i, d := range deferred {
		_, lbs[i], _ = applyOrder(d.subset, subtotal-min(d.cap, free.key.save))
	}
	idx := make([]int, len(deferred))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return lbs[idx[a]] < lbs[idx[b]] }) // most promising first
	for _, i := range idx {
		if lbs[i] > best.total {
			break // sorted: every later subset is worse too
		}
		d := deferred[i]
		evaluate(d.subset, d.cap, d.bannedGroups)
	}

	res := build(c, lines, pr, best, subtotal)
	res.Trace.Rejected = rejectReasons(c, pr, best, itemCands, orderCands, eligibleItems, rejected, subtotal)
	res.Trace.Search = SearchInfo{
		Optimal:          best.item.optimal && !pr.exhaust && !truncated,
		Nodes:            pr.nodes,
		CandidateRules:   len(itemCands) + len(c.OrderRules()),
		Patterns:         len(pr.pats),
		GreedyItemSaving: greedy,
	}
	res.TraceHash = HashTrace(&res.Trace)
	return res, nil
}

// keyTieBetter breaks ties between choices with an equal total.
func keyTieBetter(a, b key) bool {
	if a.prio != b.prio {
		return a.prio > b.prio
	}
	return a.rank < b.rank
}

func build(c *rules.Compiled, lines []Line, pr *problem, ch *orderChoice, subtotal int64) *Result {
	res := &Result{Version: c.Version, Subtotal: subtotal, Trace: Trace{Version: c.Version, Applied: []Applied{}}}
	lr := make([]LineResult, len(lines))
	for i, l := range lines {
		lr[i] = LineResult{LineID: l.ID, SKU: l.SKU, Qty: l.Qty, UnitPrice: l.UnitPrice, Gross: l.UnitPrice * int64(l.Qty)}
	}
	// Item applications, in rule-rank order, naming concrete units.
	next := make([]int, len(lines))
	byRule := map[int32]*Applied{}
	var order []int32
	lineAlloc := make([]map[int32]int64, len(lines))
	for _, a := range ch.item.apps {
		p := &pr.pats[a.pat]
		ap, ok := byRule[p.rule]
		if !ok {
			ap = &Applied{Rule: c.Rules[p.rule].ID, Scope: "item"}
			byRule[p.rule] = ap
			order = append(order, p.rule)
		}
		for rep := int32(0); rep < a.n; rep++ {
			ap.Applications++
			ap.Saving += p.saving
			for k, l := range p.lines {
				for u := int32(0); u < p.cnt[k]; u++ {
					next[l]++
					ap.Units = append(ap.Units, fmt.Sprintf("%s#%d", lines[l].ID, next[l]))
				}
				if lineAlloc[l] == nil {
					lineAlloc[l] = map[int32]int64{}
				}
				lineAlloc[l][p.rule] += p.alloc[k]
				lr[l].ItemDiscount += p.alloc[k]
			}
		}
	}
	for _, ri := range order {
		res.Trace.Applied = append(res.Trace.Applied, *byRule[ri])
	}
	for i := range lr {
		var rs []int32
		for ri := range lineAlloc[i] {
			rs = append(rs, ri)
		}
		sort.Slice(rs, func(a, b int) bool { return rs[a] < rs[b] })
		for _, ri := range rs {
			lr[i].Allocations = append(lr[i].Allocations, Allocation{c.Rules[ri].ID, lineAlloc[i][ri]})
		}
		lr[i].Net = lr[i].Gross - lr[i].ItemDiscount
	}
	// Order discounts, spread over current line nets (largest remainder).
	for k, ri := range ch.rules {
		d := ch.discs[k]
		if d == 0 {
			continue
		}
		w := make([]int64, len(lr))
		for i := range lr {
			w[i] = lr[i].Net
		}
		parts := money.Spread(d, w)
		for i, p := range parts {
			if p == 0 {
				continue
			}
			lr[i].OrderDiscount += p
			lr[i].Net -= p
			lr[i].Allocations = append(lr[i].Allocations, Allocation{c.Rules[ri].ID, p})
		}
		res.Trace.Applied = append(res.Trace.Applied, Applied{Rule: c.Rules[ri].ID, Scope: "order", Applications: 1, Saving: d})
	}
	for i := range lr {
		lr[i].Discount = lr[i].ItemDiscount + lr[i].OrderDiscount
		res.TotalDiscount += lr[i].Discount
		res.Total += lr[i].Net
	}
	res.Lines = lr
	return res
}

func rejectReasons(c *rules.Compiled, pr *problem, ch *orderChoice, itemCands, orderCands, eligibleItems []int32,
	rejected map[int32]string, subtotal int64) []Rejected {
	appliedRule := map[int32]bool{}
	groupWinner := map[int]string{}
	for _, a := range ch.item.apps {
		ri := pr.pats[a.pat].rule
		appliedRule[ri] = true
		if g := c.Rules[ri].Group; g >= 0 {
			groupWinner[g] = c.Rules[ri].ID
		}
	}
	for _, ri := range ch.rules {
		appliedRule[ri] = true
		if g := c.Rules[ri].Group; g >= 0 {
			groupWinner[g] = c.Rules[ri].ID
		}
	}
	unused := func(ri int32) string {
		r := c.Rules[ri]
		if w, ok := groupWinner[r.Group]; ok && r.Group >= 0 {
			return "exclusive_with:" + w
		}
		if r.Kind.IsOrder() {
			if ch.netItm < r.MinSubtotal {
				return "worse_total(threshold_not_met_after_item_discounts)"
			}
			if !r.Stackable && ch.netItm < subtotal {
				return "worse_total(not_combinable_with_item_discounts)"
			}
		}
		return "worse_total"
	}
	for _, ri := range eligibleItems {
		if !appliedRule[ri] {
			rejected[ri] = unused(ri)
		}
	}
	for _, ri := range orderCands {
		if !appliedRule[ri] {
			rejected[ri] = unused(ri)
		}
	}
	ids := make([]int32, 0, len(rejected))
	for ri := range rejected {
		ids = append(ids, ri)
	}
	sort.Slice(ids, func(a, b int) bool { return ids[a] < ids[b] })
	out := make([]Rejected, 0, len(ids))
	for _, ri := range ids {
		out = append(out, Rejected{c.Rules[ri].ID, rejected[ri]})
	}
	return out
}

// HashTrace returns the SHA-256 of the canonical JSON of a trace.
func HashTrace(t *Trace) string {
	b, _ := json.Marshal(t)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

package engine

import (
	"strings"
	"testing"
	"time"

	"promoengine/internal/rules"
)

var t0 = time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

func compile(t *testing.T, js string) *rules.Compiled {
	t.Helper()
	rs, err := rules.Parse([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	c, err := rules.Compile(12, rs)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func price(t *testing.T, c *rules.Compiled, lines []Line, ctx Context) *Result {
	t.Helper()
	if ctx.At.IsZero() {
		ctx.At = t0
	}
	r, err := Price(c, lines, ctx, Options{})
	if err != nil {
		t.Fatal(err)
	}
	checkInvariants(t, r)
	return r
}

func reasonOf(r *Result, id string) string {
	for _, x := range r.Trace.Rejected {
		if x.Rule == id {
			return x.Reason
		}
	}
	return ""
}

func L(id, sku, cat string, p int64, q int) Line {
	return Line{ID: id, SKU: sku, Category: cat, UnitPrice: p, Qty: q}
}

// Worked example "Greedy is wrong".
func TestGreedyIsWrong(t *testing.T) {
	c := compile(t, `{"rules":[
	 {"id":"X","type":"buy_x_get_y","buy":{"skus":["shirt"],"qty":2},"get":{"skus":["cap"],"qty":1}},
	 {"id":"Y","type":"percent_off","target":{"skus":["shirt"]},"percent":40}]}`)
	r := price(t, c, []Line{L("shirt", "shirt", "apparel", 2000, 2), L("cap", "cap", "acc", 1000, 1)}, Context{})
	if r.Total != 3400 {
		t.Fatalf("total %d, want 3400", r.Total)
	}
	if r.Trace.Search.GreedyItemSaving != 1000 {
		t.Fatalf("greedy baseline %d, want 1000 (total 4000)", r.Trace.Search.GreedyItemSaving)
	}
	a := r.Trace.Applied[0]
	if a.Rule != "Y" || a.Saving != 1600 || strings.Join(a.Units, ",") != "shirt#1,shirt#2" {
		t.Fatalf("applied %+v", a)
	}
	if reasonOf(r, "X") != "worse_total" {
		t.Fatalf("X reason %q", reasonOf(r, "X"))
	}
}

// Worked example "Exclusivity group".
func TestExclusivityGroup(t *testing.T) {
	c := compile(t, `{"rules":[
	 {"id":"P","type":"percent_off","target":{"all":true},"percent":10,"exclusivity_group":"storewide"},
	 {"id":"Q","type":"percent_off","target":{"all":true},"percent":15,"exclusivity_group":"storewide"}]}`)
	r := price(t, c, []Line{L("a", "a", "x", 1000, 1), L("b", "b", "y", 3000, 2)}, Context{})
	if r.Total != 7000-1050 || r.Trace.Applied[0].Rule != "Q" || len(r.Trace.Applied) != 1 {
		t.Fatalf("total %d applied %+v", r.Total, r.Trace.Applied)
	}
	if reasonOf(r, "P") != "exclusive_with:Q" {
		t.Fatalf("P reason %q", reasonOf(r, "P"))
	}
}

// Exclusivity must hold across lines, not only per unit: P on one line and
// Q on another would be cheaper but is not allowed.
func TestExclusivityAcrossLines(t *testing.T) {
	c := compile(t, `{"rules":[
	 {"id":"P","type":"percent_off","target":{"skus":["a"]},"percent":50,"exclusivity_group":"g"},
	 {"id":"Q","type":"percent_off","target":{"skus":["b"]},"percent":50,"exclusivity_group":"g"}]}`)
	r := price(t, c, []Line{L("a", "a", "x", 1000, 1), L("b", "b", "y", 3000, 1)}, Context{})
	if r.Total != 4000-1500 {
		t.Fatalf("total %d, want 2500", r.Total)
	}
}

// Worked example "Tie-break": identical totals choose the same combination
// every time: higher priority first, then lower rule ID.
func TestTieBreakDeterministic(t *testing.T) {
	c := compile(t, `{"rules":[
	 {"id":"B","type":"fixed_off","target":{"skus":["a"]},"amount":100,"priority":1},
	 {"id":"A","type":"fixed_off","target":{"skus":["a"]},"amount":100,"priority":1},
	 {"id":"C","type":"fixed_off","target":{"skus":["a"]},"amount":100,"priority":5},
	 {"id":"D","type":"fixed_off","target":{"skus":["a"]},"amount":100,"priority":5}]}`)
	lines := []Line{L("a", "a", "x", 1000, 3)}
	first := price(t, c, lines, Context{})
	if first.Trace.Applied[0].Rule != "C" {
		t.Fatalf("want C (priority 5, lower id than D), got %+v", first.Trace.Applied)
	}
	for i := 0; i < 1000; i++ {
		r := price(t, c, lines, Context{})
		if r.TraceHash != first.TraceHash || r.Total != first.Total {
			t.Fatalf("run %d differs", i)
		}
	}
}

// Worked example "Exact spread" and "Partial return".
func TestOrderDiscountExactSpread(t *testing.T) {
	c := compile(t, `{"rules":[{"id":"O","type":"order_fixed_off","amount":1000,"min_subtotal":0}]}`)
	r := price(t, c, []Line{L("l1", "a", "x", 1000, 1), L("l2", "b", "x", 1000, 1), L("l3", "c", "x", 1000, 1)}, Context{})
	got := []int64{r.Lines[0].Discount, r.Lines[1].Discount, r.Lines[2].Discount}
	if got[0] != 333 || got[1] != 333 || got[2] != 334 {
		t.Fatalf("spread %v, want [333 333 334]", got)
	}
	// Returning the line that carried 334 refunds its net: 1000 - 334 = 666.
	if r.Lines[2].Net != 666 {
		t.Fatalf("refund %d, want 666", r.Lines[2].Net)
	}
}

// An order threshold can make a smaller item discount the better choice.
func TestThresholdBeatsItemDiscount(t *testing.T) {
	c := compile(t, `{"rules":[
	 {"id":"I","type":"percent_off","target":{"skus":["a"]},"percent":5},
	 {"id":"O","type":"order_percent_off","percent":10,"min_subtotal":5000}]}`)
	r := price(t, c, []Line{L("a", "a", "x", 2000, 1), L("b", "b", "x", 3000, 1)}, Context{})
	if r.Total != 4500 {
		t.Fatalf("total %d, want 4500", r.Total)
	}
	if !strings.HasPrefix(reasonOf(r, "I"), "worse_total") {
		t.Fatalf("I reason %q", reasonOf(r, "I"))
	}
}

func TestNonStackableOrderRule(t *testing.T) {
	c := compile(t, `{"rules":[
	 {"id":"I","type":"percent_off","target":{"skus":["a"]},"percent":25},
	 {"id":"O","type":"order_percent_off","percent":15,"min_subtotal":3000,"stackable":false}]}`)
	// I alone: 4000-500 = 3500. O alone: 4000-600 = 3400. Both: not allowed.
	r := price(t, c, []Line{L("a", "a", "x", 2000, 1), L("b", "b", "x", 2000, 1)}, Context{})
	if r.Total != 3400 {
		t.Fatalf("total %d, want 3400", r.Total)
	}
}

func TestBuyXGetYCheapestFree(t *testing.T) {
	c := compile(t, `{"rules":[{"id":"B2G1","type":"buy_x_get_y","buy":{"categories":["apparel"],"qty":2},"get":{"categories":["apparel"],"qty":1}}]}`)
	r := price(t, c, []Line{L("j", "jeans", "apparel", 4000, 1), L("s", "shirt", "apparel", 2000, 1), L("k", "socks", "apparel", 500, 1)}, Context{})
	if r.Total != 6000 || r.Lines[2].Discount != 500 {
		t.Fatalf("total %d lines %+v: the cheapest unit must be the free one", r.Total, r.Lines)
	}
}

func TestBundleOnlyWhenCheaper(t *testing.T) {
	c := compile(t, `{"rules":[{"id":"MEAL","type":"bundle","price":1500,"components":[{"skus":["burger"],"qty":1},{"skus":["fries"],"qty":1}]}]}`)
	r := price(t, c, []Line{L("b", "burger", "food", 800, 1), L("f", "fries", "food", 300, 1)}, Context{})
	if r.Total != 1100 || reasonOf(r, "MEAL") != "insufficient_qualifying_units" {
		t.Fatalf("bundle dearer than items must not apply: %d %+v", r.Total, r.Trace)
	}
	c = compile(t, `{"rules":[{"id":"MEAL","type":"bundle","price":1000,"components":[{"skus":["burger"],"qty":1},{"skus":["fries"],"qty":1}]}]}`)
	r = price(t, c, []Line{L("b", "burger", "food", 800, 1), L("f", "fries", "food", 300, 1)}, Context{})
	// saving 100 spread by price 800:300 -> 72.7 / 27.3 -> 73 / 27
	if r.Total != 1000 || r.Lines[0].Discount != 73 || r.Lines[1].Discount != 27 {
		t.Fatalf("bundle spread: %+v", r.Lines)
	}
}

func TestConditions(t *testing.T) {
	c := compile(t, `{"rules":[
	 {"id":"NTH","type":"order_percent_off","percent":20,"nth_visit_in_month":5},
	 {"id":"ONCE","type":"fixed_off","target":{"skus":["coffee"]},"amount":350,"customer_limit_days":30,"max_applications":1},
	 {"id":"OLD","type":"percent_off","target":{"all":true},"percent":50,"active_to":"2026-01-01T00:00:00Z"},
	 {"id":"B4","type":"percent_off","target":{"all":true},"percent":5,"branches":["4"]}]}`)
	lines := []Line{L("c", "coffee", "drinks", 350, 2)}
	r := price(t, c, lines, Context{})
	if r.Total != 700 || reasonOf(r, "NTH") != "requires_customer" || reasonOf(r, "ONCE") != "requires_customer" ||
		reasonOf(r, "OLD") != "outside_validity_window" || reasonOf(r, "B4") != "branch_not_eligible" {
		t.Fatalf("anonymous: %d %+v", r.Total, r.Trace.Rejected)
	}
	r = price(t, c, lines, Context{CustomerID: "c1", VisitNumber: 5, BranchID: "4"})
	// ONCE: 350 off one coffee (max 1). B4 on the other coffee: 18 (17.5 rounds up).
	// Then 20% of the order: (700-350-18)=332 -> 66 (66.4). Total 266.
	if r.Total != 266 {
		t.Fatalf("visit 5: total %d trace %+v", r.Total, r.Trace)
	}
	r = price(t, c, lines, Context{CustomerID: "c1", VisitNumber: 4, BranchID: "9", UsedLimited: []string{"ONCE"}})
	if r.Total != 700 || !strings.HasPrefix(reasonOf(r, "ONCE"), "customer_limit_used") || !strings.HasPrefix(reasonOf(r, "NTH"), "not_nth_visit") {
		t.Fatalf("limit used: %d %+v", r.Total, r.Trace.Rejected)
	}
	r = price(t, c, lines, Context{CustomerID: "c1", VisitNumber: 5, Excluded: map[string]string{"ONCE": "customer_limit_used(claimed_by_concurrent_order)"}})
	if reasonOf(r, "ONCE") != "customer_limit_used(claimed_by_concurrent_order)" {
		t.Fatalf("excluded reason: %+v", r.Trace.Rejected)
	}
}

func TestCartValidation(t *testing.T) {
	c := compile(t, `{"rules":[]}`)
	bad := [][]Line{
		nil,
		{L("a", "a", "x", 100, 0)},
		{L("a", "a", "x", -1, 1)},
		{L("a", "a", "x", 1, 1), L("a", "b", "x", 1, 1)},
		{L("a#1", "a", "x", 1, 1)},
	}
	for i, b := range bad {
		if _, err := Price(c, b, Context{At: t0}, Options{}); err == nil {
			t.Fatalf("case %d should be rejected", i)
		}
	}
}

func TestRuleValidation(t *testing.T) {
	bad := []string{
		`{"rules":[{"id":"a","type":"percent_off","target":{"all":true},"percent":101}]}`,
		`{"rules":[{"id":"a","type":"percent_off","target":{"all":true},"percent":"12.345"}]}`,
		`{"rules":[{"id":"a","type":"percent_off","percent":10}]}`,
		`{"rules":[{"id":"a","type":"bundle","components":[{"skus":["x"],"qty":1}],"price":5}]}`,
		`{"rules":[{"id":"a","type":"buy_x_get_y","buy":{"all":true,"qty":4},"get":{"all":true,"qty":3}}]}`,
		`{"rules":[{"id":"a","type":"fixed_off","target":{"all":true},"amount":5},{"id":"a","type":"fixed_off","target":{"all":true},"amount":5}]}`,
		`{"rules":[{"id":"a","type":"order_fixed_off","amount":5,"target":{"all":true}}]}`,
		`{"rules":[{"id":"a","type":"fixed_off","target":{"all":true},"amount":5,"typo_field":1}]}`,
		`{"rules":[{"id":"a","type":"magic"}]}`,
	}
	for i, js := range bad {
		rs, err := rules.Parse([]byte(js))
		if err == nil {
			_, err = rules.Compile(1, rs)
		}
		if err == nil {
			t.Fatalf("case %d should be rejected: %s", i, js)
		}
	}
}

// Search stays bounded: a cart that would explode an exhaustive search ends
// within the node budget and reports optimal=false instead of hanging.
func TestSearchBudgetIsDeterministic(t *testing.T) {
	js := `{"rules":[`
	for i := 0; i < 12; i++ {
		if i > 0 {
			js += ","
		}
		js += `{"id":"b` + string(rune('a'+i)) + `","type":"bundle","price":` + []string{"500", "600", "700"}[i%3] +
			`,"components":[{"all":true,"qty":2},{"all":true,"qty":1}],"exclusivity_group":"g` + string(rune('a'+i%4)) + `"}`
	}
	js += `]}`
	c := compile(t, js)
	var lines []Line
	for i := 0; i < 30; i++ {
		lines = append(lines, L("l"+string(rune('A'+i)), "s"+string(rune('A'+i)), "x", int64(300+37*i), 1+i%3))
	}
	opt := Options{NodeBudget: 20_000, MaxPatternsPerRule: 500, MaxOrderSubsets: 4096, TTLimit: 50_000}
	a, err := Price(c, lines, Context{At: t0}, opt)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Price(c, lines, Context{At: t0}, opt)
	checkInvariants(t, a)
	if a.TraceHash != b.TraceHash || a.Trace.Search.Nodes > 20_000 {
		t.Fatalf("budgeted search must be deterministic and bounded: nodes=%d", a.Trace.Search.Nodes)
	}
	if a.TotalDiscount < a.Trace.Search.GreedyItemSaving {
		t.Fatalf("result must never be worse than greedy")
	}
}

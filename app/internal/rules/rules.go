// Package rules defines the JSON rule language, validates it, and compiles a
// rule set into an immutable, indexed form that the pricing engine reads
// without touching the database.
package rules

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Rule types.
const (
	TypePercentOff      = "percent_off"       // percentage off each matching unit
	TypeFixedOff        = "fixed_off"         // fixed amount off each matching unit
	TypeBuyXGetY        = "buy_x_get_y"       // buy X, get Y (cheapest of the group) free or % off
	TypeBundle          = "bundle"            // a set of units for a fixed bundle price
	TypeOrderPercentOff = "order_percent_off" // % off the order above a spend threshold
	TypeOrderFixedOff   = "order_fixed_off"   // fixed amount off the order above a spend threshold
)

// Limits that keep pattern generation and search bounded.
const (
	MaxGroupUnits = 6    // max units in one buy_x_get_y or bundle application
	MaxRules      = 5000 // max rules in one rule set
)

// Selector matches cart lines by SKU or category. All matches every line.
type Selector struct {
	All        bool     `json:"all,omitempty"`
	SKUs       []string `json:"skus,omitempty"`
	Categories []string `json:"categories,omitempty"`
}

// Component is a selector with a unit count (used by buy_x_get_y and bundle).
type Component struct {
	Selector
	Qty int `json:"qty"`
}

// Rule is one promotion as marketing writes it.
type Rule struct {
	ID                string      `json:"id"`
	Type              string      `json:"type"`
	Description       string      `json:"description,omitempty"`
	Priority          int         `json:"priority,omitempty"`
	ExclusivityGroup  string      `json:"exclusivity_group,omitempty"`
	Target            *Selector   `json:"target,omitempty"`      // percent_off, fixed_off
	Percent           json.Number `json:"percent,omitempty"`     // percent_off, order_percent_off (max 2 decimals)
	Amount            int64       `json:"amount,omitempty"`      // fixed_off, order_fixed_off (minor units)
	Buy               *Component  `json:"buy,omitempty"`         // buy_x_get_y
	Get               *Component  `json:"get,omitempty"`         // buy_x_get_y
	GetPercent        json.Number `json:"get_percent,omitempty"` // buy_x_get_y, default 100
	Components        []Component `json:"components,omitempty"`  // bundle
	Price             *int64      `json:"price,omitempty"`       // bundle price (minor units)
	MinSubtotal       int64       `json:"min_subtotal,omitempty"`
	Stackable         *bool       `json:"stackable,omitempty"` // order rules: may combine with item discounts (default true)
	MaxApplications   int         `json:"max_applications,omitempty"`
	NthVisitInMonth   int         `json:"nth_visit_in_month,omitempty"`
	CustomerLimitDays int         `json:"customer_limit_days,omitempty"` // once per customer per N days
	ActiveFrom        *time.Time  `json:"active_from,omitempty"`
	ActiveTo          *time.Time  `json:"active_to,omitempty"`
	Branches          []string    `json:"branches,omitempty"`
}

// RuleSet is the document marketing publishes.
type RuleSet struct {
	Description string `json:"description,omitempty"`
	Rules       []Rule `json:"rules"`
}

// Parse decodes a rule set strictly: unknown fields are errors, so a typo in a
// field name cannot silently disable a promotion.
func Parse(data []byte) (*RuleSet, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	var rs RuleSet
	if err := dec.Decode(&rs); err != nil {
		return nil, fmt.Errorf("invalid rule set json: %w", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("invalid rule set json: trailing data")
	}
	return &rs, nil
}

// Canonical returns the canonical JSON encoding (used for the checksum).
func (rs *RuleSet) Canonical() []byte {
	b, _ := json.Marshal(rs)
	return b
}

// Checksum returns the SHA-256 of the canonical encoding.
func (rs *RuleSet) Checksum() string {
	h := sha256.Sum256(rs.Canonical())
	return hex.EncodeToString(h[:])
}

// ParseBP converts a decimal percent such as "40" or "12.5" into basis points.
func ParseBP(n json.Number) (int64, error) {
	s := strings.TrimSpace(n.String())
	if s == "" {
		return 0, fmt.Errorf("missing percent")
	}
	if strings.ContainsAny(s, "eE+-") {
		return 0, fmt.Errorf("percent %q must be a plain positive decimal", s)
	}
	intPart, frac, _ := strings.Cut(s, ".")
	if len(frac) > 2 {
		return 0, fmt.Errorf("percent %q has more than 2 decimals", s)
	}
	for len(frac) < 2 {
		frac += "0"
	}
	if intPart == "" || len(intPart) > 3 {
		return 0, fmt.Errorf("percent %q out of range", s)
	}
	var bp int64
	for _, c := range intPart + frac {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("percent %q is not a number", s)
		}
		bp = bp*10 + int64(c-'0')
	}
	if bp <= 0 || bp > 10000 {
		return 0, fmt.Errorf("percent %q must be in (0, 100]", s)
	}
	return bp, nil
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_.:\-]{1,64}$`)

func (s *Selector) empty() bool {
	return s == nil || (!s.All && len(s.SKUs) == 0 && len(s.Categories) == 0)
}

// Validate returns every problem found, so marketing can fix them in one pass.
func Validate(rs *RuleSet) []string {
	var errs []string
	add := func(id, f string, a ...any) { errs = append(errs, fmt.Sprintf("rule %q: ", id)+fmt.Sprintf(f, a...)) }
	if len(rs.Rules) > MaxRules {
		errs = append(errs, fmt.Sprintf("too many rules: %d > %d", len(rs.Rules), MaxRules))
	}
	seen := map[string]bool{}
	for _, r := range rs.Rules {
		if !idPattern.MatchString(r.ID) {
			add(r.ID, "id must match %s", idPattern)
		}
		if seen[r.ID] {
			add(r.ID, "duplicate id")
		}
		seen[r.ID] = true
		if r.MaxApplications < 0 || r.NthVisitInMonth < 0 || r.CustomerLimitDays < 0 || r.CustomerLimitDays > 366 {
			add(r.ID, "max_applications, nth_visit_in_month must be >= 0 and customer_limit_days in [0,366]")
		}
		if r.ActiveFrom != nil && r.ActiveTo != nil && !r.ActiveFrom.Before(*r.ActiveTo) {
			add(r.ID, "active_from must be before active_to")
		}
		if r.MinSubtotal < 0 || r.Amount < 0 {
			add(r.ID, "amounts must be >= 0")
		}
		itemOnly := r.Target != nil || r.Buy != nil || r.Get != nil || len(r.Components) > 0 || r.Price != nil || r.GetPercent != ""
		switch r.Type {
		case TypePercentOff, TypeFixedOff:
			if r.Target.empty() {
				add(r.ID, "target selector required")
			}
			if r.Type == TypePercentOff {
				if _, err := ParseBP(r.Percent); err != nil {
					add(r.ID, "%v", err)
				}
			} else if r.Amount <= 0 {
				add(r.ID, "amount must be > 0")
			}
			if r.MinSubtotal != 0 || r.Stackable != nil {
				add(r.ID, "min_subtotal/stackable apply to order rules only")
			}
		case TypeBuyXGetY:
			if r.Buy == nil || r.Get == nil || r.Buy.Selector.empty() || r.Get.Selector.empty() {
				add(r.ID, "buy and get selectors required")
			} else if r.Buy.Qty < 1 || r.Get.Qty < 1 || r.Buy.Qty+r.Get.Qty > MaxGroupUnits {
				add(r.ID, "buy.qty, get.qty >= 1 and buy.qty+get.qty <= %d", MaxGroupUnits)
			}
			if r.GetPercent != "" {
				if _, err := ParseBP(r.GetPercent); err != nil {
					add(r.ID, "get_percent: %v", err)
				}
			}
			if r.MinSubtotal != 0 || r.Stackable != nil || r.Percent != "" || r.Amount != 0 {
				add(r.ID, "unexpected fields for buy_x_get_y")
			}
		case TypeBundle:
			total := 0
			for _, c := range r.Components {
				if c.Selector.empty() || c.Qty < 1 {
					add(r.ID, "each component needs a selector and qty >= 1")
				}
				total += c.Qty
			}
			if len(r.Components) == 0 || total < 2 || total > MaxGroupUnits {
				add(r.ID, "bundle needs 2..%d units across its components", MaxGroupUnits)
			}
			if r.Price == nil || *r.Price < 0 {
				add(r.ID, "bundle price required and >= 0")
			}
			if r.MinSubtotal != 0 || r.Stackable != nil || r.Percent != "" || r.Amount != 0 {
				add(r.ID, "unexpected fields for bundle")
			}
		case TypeOrderPercentOff, TypeOrderFixedOff:
			if itemOnly {
				add(r.ID, "order rules take no item selectors")
			}
			if r.Type == TypeOrderPercentOff {
				if _, err := ParseBP(r.Percent); err != nil {
					add(r.ID, "%v", err)
				}
			} else if r.Amount <= 0 {
				add(r.ID, "amount must be > 0")
			}
			if r.MaxApplications != 0 {
				add(r.ID, "max_applications does not apply to order rules")
			}
		default:
			add(r.ID, "unknown type %q", r.Type)
		}
	}
	return errs
}

// Kind is the compiled rule type.
type Kind uint8

const (
	KindPercentOff Kind = iota
	KindFixedOff
	KindBuyXGetY
	KindBundle
	KindOrderPercent
	KindOrderFixed
)

// IsOrder reports whether the rule acts on the order subtotal.
func (k Kind) IsOrder() bool { return k == KindOrderPercent || k == KindOrderFixed }

// CSelector is a compiled selector (hash sets).
type CSelector struct {
	All  bool
	SKUs map[string]struct{}
	Cats map[string]struct{}
}

// Match reports whether a line with this sku/category is selected.
func (s *CSelector) Match(sku, cat string) bool {
	if s.All {
		return true
	}
	if _, ok := s.SKUs[sku]; ok {
		return true
	}
	_, ok := s.Cats[cat]
	return ok
}

// CComponent is a compiled component.
type CComponent struct {
	Sel CSelector
	Qty int
}

// CRule is a compiled rule. Index is its rank: rules are sorted by ID, so a
// lower index means a lower rule ID (used for deterministic tie-breaks).
type CRule struct {
	Index       int
	ID          string
	Kind        Kind
	Priority    int64
	Group       int // index into Compiled.Groups, or -1
	Target      CSelector
	BP          int64 // percent rules and buy_x_get_y get_percent
	Amount      int64
	Buy, Get    CComponent
	Components  []CComponent
	BundlePrice int64
	MinSubtotal int64
	Stackable   bool
	MaxApps     int
	NthVisit    int
	LimitDays   int
	From, To    time.Time // zero = unbounded
	Branches    map[string]struct{}
}

// NeedsCustomer reports whether the rule depends on who the customer is.
func (r *CRule) NeedsCustomer() bool { return r.NthVisit > 0 || r.LimitDays > 0 }

// Compiled is an immutable, indexed rule set version. It is safe to share
// between goroutines.
type Compiled struct {
	Version          int64
	Checksum         string
	Rules            []*CRule
	Groups           []string
	HasCustomerRules bool
	bySKU            map[string][]int32
	byCat            map[string][]int32
	allItem          []int32
	orderRules       []int32
}

// Compile validates and indexes a rule set.
func Compile(version int64, rs *RuleSet) (*Compiled, error) {
	if errs := Validate(rs); len(errs) > 0 {
		return nil, &ValidationError{Problems: errs}
	}
	c := &Compiled{Version: version, Checksum: rs.Checksum(), bySKU: map[string][]int32{}, byCat: map[string][]int32{}}
	src := make([]Rule, len(rs.Rules))
	copy(src, rs.Rules)
	sort.Slice(src, func(i, j int) bool { return src[i].ID < src[j].ID })
	groupIdx := map[string]int{}
	for i, r := range src {
		cr := &CRule{Index: i, ID: r.ID, Priority: int64(r.Priority), Group: -1, Amount: r.Amount,
			MinSubtotal: r.MinSubtotal, MaxApps: r.MaxApplications, NthVisit: r.NthVisitInMonth, LimitDays: r.CustomerLimitDays, Stackable: true}
		if r.ExclusivityGroup != "" {
			g, ok := groupIdx[r.ExclusivityGroup]
			if !ok {
				g = len(c.Groups)
				groupIdx[r.ExclusivityGroup] = g
				c.Groups = append(c.Groups, r.ExclusivityGroup)
			}
			cr.Group = g
		}
		if r.ActiveFrom != nil {
			cr.From = *r.ActiveFrom
		}
		if r.ActiveTo != nil {
			cr.To = *r.ActiveTo
		}
		if len(r.Branches) > 0 {
			cr.Branches = map[string]struct{}{}
			for _, b := range r.Branches {
				cr.Branches[b] = struct{}{}
			}
		}
		if r.Stackable != nil {
			cr.Stackable = *r.Stackable
		}
		var sels []*Selector
		switch r.Type {
		case TypePercentOff:
			cr.Kind = KindPercentOff
			cr.BP, _ = ParseBP(r.Percent)
			cr.Target = compileSel(r.Target)
			sels = []*Selector{r.Target}
		case TypeFixedOff:
			cr.Kind = KindFixedOff
			cr.Target = compileSel(r.Target)
			sels = []*Selector{r.Target}
		case TypeBuyXGetY:
			cr.Kind = KindBuyXGetY
			cr.BP = 10000
			if r.GetPercent != "" {
				cr.BP, _ = ParseBP(r.GetPercent)
			}
			cr.Buy = CComponent{Sel: compileSel(&r.Buy.Selector), Qty: r.Buy.Qty}
			cr.Get = CComponent{Sel: compileSel(&r.Get.Selector), Qty: r.Get.Qty}
			sels = []*Selector{&r.Buy.Selector, &r.Get.Selector}
		case TypeBundle:
			cr.Kind = KindBundle
			cr.BundlePrice = *r.Price
			for k := range r.Components {
				cr.Components = append(cr.Components, CComponent{Sel: compileSel(&r.Components[k].Selector), Qty: r.Components[k].Qty})
				sels = append(sels, &r.Components[k].Selector)
			}
		case TypeOrderPercentOff:
			cr.Kind = KindOrderPercent
			cr.BP, _ = ParseBP(r.Percent)
		case TypeOrderFixedOff:
			cr.Kind = KindOrderFixed
		}
		if cr.NeedsCustomer() {
			c.HasCustomerRules = true
		}
		c.Rules = append(c.Rules, cr)
		if cr.Kind.IsOrder() {
			c.orderRules = append(c.orderRules, int32(i))
			continue
		}
		c.index(int32(i), sels)
	}
	return c, nil
}

func (c *Compiled) index(i int32, sels []*Selector) {
	skus, cats, all := map[string]bool{}, map[string]bool{}, false
	for _, s := range sels {
		all = all || s.All
		for _, v := range s.SKUs {
			skus[v] = true
		}
		for _, v := range s.Categories {
			cats[v] = true
		}
	}
	if all {
		c.allItem = append(c.allItem, i)
		return
	}
	for v := range skus { // append order is irrelevant: candidates are sorted later
		c.bySKU[v] = append(c.bySKU[v], i)
	}
	for v := range cats {
		c.byCat[v] = append(c.byCat[v], i)
	}
}

func compileSel(s *Selector) CSelector {
	cs := CSelector{All: s.All, SKUs: map[string]struct{}{}, Cats: map[string]struct{}{}}
	for _, v := range s.SKUs {
		cs.SKUs[v] = struct{}{}
	}
	for _, v := range s.Categories {
		cs.Cats[v] = struct{}{}
	}
	return cs
}

// ItemCandidates returns, sorted by rank, the item rules whose selectors touch
// any of the given (sku, category) pairs. Only these rules are evaluated.
func (c *Compiled) ItemCandidates(skus, cats []string) []int32 {
	mark := make(map[int32]struct{})
	for _, i := range c.allItem {
		mark[i] = struct{}{}
	}
	for _, s := range skus {
		for _, i := range c.bySKU[s] {
			mark[i] = struct{}{}
		}
	}
	for _, s := range cats {
		for _, i := range c.byCat[s] {
			mark[i] = struct{}{}
		}
	}
	out := make([]int32, 0, len(mark))
	for i := range mark {
		out = append(out, i)
	}
	sort.Slice(out, func(a, b int) bool { return out[a] < out[b] })
	return out
}

// OrderRules returns the order-level rules sorted by rank.
func (c *Compiled) OrderRules() []int32 { return c.orderRules }

// ValidationError lists every problem in a rule set.
type ValidationError struct{ Problems []string }

func (e *ValidationError) Error() string {
	return "invalid rule set: " + strings.Join(e.Problems, "; ")
}

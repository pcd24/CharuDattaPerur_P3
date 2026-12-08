// Package service holds the use cases: publish rule sets, quote, redeem,
// confirm/cancel, return, replay and simulate. HTTP lives in package api.
package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"promoengine/internal/engine"
	"promoengine/internal/rules"
	"promoengine/internal/store"
)

// Error is a client-visible error with an HTTP status and a stable code.
type Error struct {
	Status int    `json:"-"`
	Code   string `json:"error"`
	Detail any    `json:"detail,omitempty"`
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %v", e.Code, e.Detail) }

func errf(status int, code string, detail any) *Error { return &Error{status, code, detail} }

// Config holds tunables.
type Config struct {
	Replica     string
	OrderHold   time.Duration // how long a PENDING order holds its limited-offer claims
	QuoteTTL    time.Duration // how long a quote can be redeemed
	Engine      engine.Options
	PublishWait time.Duration // how long publish waits for replicas to load the version
}

// Service implements the use cases.
type Service struct {
	st  *store.Store
	reg *Registry
	cfg Config
	log *slog.Logger
}

func New(st *store.Store, reg *Registry, cfg Config, log *slog.Logger) *Service {
	return &Service{st: st, reg: reg, cfg: cfg, log: log}
}

// NewID returns a random UUID v4.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---------- rule sets ----------

// CreateRuleSet validates and stores a new (draft) version.
func (s *Service) CreateRuleSet(ctx context.Context, body []byte) (store.RuleSetRow, error) {
	rs, err := rules.Parse(body)
	if err != nil {
		return store.RuleSetRow{}, errf(400, "invalid_json", err.Error())
	}
	if probs := rules.Validate(rs); len(probs) > 0 {
		return store.RuleSetRow{}, errf(422, "invalid_rule_set", probs)
	}
	return s.st.CreateRuleSet(ctx, string(rs.Canonical()), rs.Checksum(), rs.Description)
}

// PublishResult reports which replicas have loaded the new version.
type PublishResult struct {
	Version        int64              `json:"version"`
	Epoch          int64              `json:"epoch"`
	AllReplicasAck bool               `json:"all_replicas_loaded"`
	Replicas       []store.ReplicaRow `json:"replicas"`
}

// Publish makes version v active everywhere. The switch itself is one row
// update in one transaction. Replicas learn about it through NOTIFY (or the
// one-second poll) and swap their compiled version atomically. Publish then
// waits until every live replica reports the new epoch, so after a
// successful publish no replica still prices with the old version.
func (s *Service) Publish(ctx context.Context, v int64) (*PublishResult, error) {
	if _, err := s.reg.Get(ctx, v); err != nil { // must compile before going live
		if errors.Is(err, store.ErrNotFound) {
			return nil, errf(404, "rule_set_not_found", v)
		}
		return nil, err
	}
	epoch, err := s.st.Publish(ctx, v)
	if err != nil {
		return nil, err
	}
	_ = s.reg.Refresh(ctx)
	res := &PublishResult{Version: v, Epoch: epoch}
	deadline := time.Now().Add(s.cfg.PublishWait)
	for {
		reps, err := s.st.LiveReplicas(ctx, 5*time.Second)
		if err != nil {
			return nil, err
		}
		res.Replicas, res.AllReplicasAck = reps, true
		for _, r := range reps {
			if r.LoadedEpoch < epoch {
				res.AllReplicasAck = false
			}
		}
		if res.AllReplicasAck || time.Now().After(deadline) {
			return res, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ---------- quotes ----------

// QuoteRequest is the body of POST /quotes.
type QuoteRequest struct {
	Lines          []engine.Line `json:"lines"`
	CustomerID     string        `json:"customer_id,omitempty"`
	BranchID       string        `json:"branch_id,omitempty"`
	RuleSetVersion int64         `json:"rule_set_version,omitempty"` // pin a version (e.g. a draft for testing)
}

// QuoteResponse is a stored, replayable quote.
type QuoteResponse struct {
	QuoteID    string    `json:"quote_id"`
	PricedAt   time.Time `json:"priced_at"`
	CustomerID string    `json:"customer_id,omitempty"`
	BranchID   string    `json:"branch_id,omitempty"`
	*engine.Result
}

func monthBounds(t time.Time) (time.Time, time.Time) {
	t = t.UTC()
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0)
}

func (s *Service) compiledFor(ctx context.Context, pinned int64) (*rules.Compiled, error) {
	if pinned != 0 {
		c, err := s.reg.Get(ctx, pinned)
		if errors.Is(err, store.ErrNotFound) {
			return nil, errf(404, "rule_set_not_found", pinned)
		}
		return c, err
	}
	c, _ := s.reg.Active()
	if c == nil {
		return nil, errf(503, "no_active_rule_set", "publish a rule set first")
	}
	return c, nil
}

// Quote prices a cart. Rule evaluation never touches the database. The only
// reads are the customer's visit count and live claims, and only when the
// rule set has customer-dependent rules and a customer is given.
func (s *Service) Quote(ctx context.Context, req QuoteRequest) (*QuoteResponse, error) {
	c, err := s.compiledFor(ctx, req.RuleSetVersion) // one pointer load: one version per quote
	if err != nil {
		return nil, err
	}
	if err := engine.ValidateCart(req.Lines); err != nil {
		return nil, errf(422, "invalid_cart", err.Error())
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	ectx := engine.Context{At: at, BranchID: req.BranchID, CustomerID: req.CustomerID}
	if req.CustomerID != "" && c.HasCustomerRules {
		ms, me := monthBounds(at)
		visits, used, err := store.CustomerContext(ctx, s.st.Pool, req.CustomerID, ms, me)
		if err != nil {
			return nil, err
		}
		ectx.VisitNumber, ectx.UsedLimited = visits+1, used
	}
	res, err := engine.Price(c, req.Lines, ectx, s.cfg.Engine)
	if err != nil {
		return nil, errf(422, "invalid_cart", err.Error())
	}
	q := &QuoteResponse{QuoteID: NewID(), PricedAt: at, CustomerID: req.CustomerID, BranchID: req.BranchID, Result: res}
	linesJSON, _ := json.Marshal(req.Lines)
	ctxJSON, _ := json.Marshal(storedContext{Context: ectx, Limits: s.cfg.Engine})
	resJSON, _ := json.Marshal(res)
	err = s.st.InsertQuote(ctx, &store.QuoteRow{ID: q.QuoteID, Version: c.Version, CustomerID: req.CustomerID, BranchID: req.BranchID,
		PricedAt: at, Lines: linesJSON, Context: ctxJSON, Result: resJSON, Total: res.Total, TraceHash: res.TraceHash, Replica: s.cfg.Replica})
	if err != nil {
		return nil, err
	}
	return q, nil
}

// storedContext is everything besides the cart and the rule set that the
// price depended on. The search limits are part of it: a budget-bounded
// search is deterministic for given limits, so replay must use the limits the
// quote was priced with, not whatever the replica is configured with today.
type storedContext struct {
	engine.Context
	Limits engine.Options `json:"search_limits"`
}

func (s *Service) loadQuote(ctx context.Context, id string) (*store.QuoteRow, []engine.Line, storedContext, error) {
	var lines []engine.Line
	var ectx storedContext
	q, err := s.st.GetQuote(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, ectx, errf(404, "quote_not_found", id)
	}
	if err != nil {
		return nil, nil, ectx, err
	}
	if err := json.Unmarshal(q.Lines, &lines); err != nil {
		return nil, nil, ectx, err
	}
	if err := json.Unmarshal(q.Context, &ectx); err != nil {
		return nil, nil, ectx, err
	}
	return q, lines, ectx, nil
}

// GetQuote returns the stored quote as it was issued.
func (s *Service) GetQuote(ctx context.Context, id string) (json.RawMessage, error) {
	q, _, _, err := s.loadQuote(ctx, id)
	if err != nil {
		return nil, err
	}
	return q.Result, nil
}

// ReplayResponse compares a stored quote with a fresh repricing.
type ReplayResponse struct {
	QuoteID           string         `json:"quote_id"`
	RuleSetVersion    int64          `json:"rule_set_version"`
	Match             bool           `json:"match"`
	OriginalTotal     int64          `json:"original_total"`
	ReplayedTotal     int64          `json:"replayed_total"`
	OriginalTraceHash string         `json:"original_trace_hash"`
	ReplayedTraceHash string         `json:"replayed_trace_hash"`
	Replayed          *engine.Result `json:"replayed"`
}

// Replay reprices a quote under the version, cart, customer context and
// timestamp it was priced with.
func (s *Service) Replay(ctx context.Context, id string) (*ReplayResponse, error) {
	q, lines, ectx, err := s.loadQuote(ctx, id)
	if err != nil {
		return nil, err
	}
	c, err := s.reg.Get(ctx, q.Version)
	if err != nil {
		return nil, err
	}
	res, err := engine.Price(c, lines, ectx.Context, ectx.Limits)
	if err != nil {
		return nil, err
	}
	return &ReplayResponse{QuoteID: id, RuleSetVersion: q.Version, Match: res.Total == q.Total && res.TraceHash == q.TraceHash,
		OriginalTotal: q.Total, ReplayedTotal: res.Total, OriginalTraceHash: q.TraceHash, ReplayedTraceHash: res.TraceHash, Replayed: res}, nil
}

// ---------- orders ----------

// OrderResponse is returned by POST /orders (and replayed verbatim for a
// repeated Idempotency-Key).
type OrderResponse struct {
	OrderID    string         `json:"order_id"`
	Status     string         `json:"status"`
	QuoteID    string         `json:"quote_id"`
	ExpiresAt  time.Time      `json:"hold_expires_at"`
	QuoteTotal int64          `json:"quote_total"`
	Repriced   bool           `json:"repriced"`
	Claims     []string       `json:"claimed_offers"`
	Result     *engine.Result `json:"pricing"`
}

// Redeem turns a quote into a PENDING order. For a known customer every
// redemption runs under that customer's row lock, so concurrent redemptions
// from any replica see each other's claims: exactly one can take a
// once-per-N-days offer, and the others are repriced without it (the trace
// says why). The order holds its claims for OrderHold; if it is not
// confirmed in time the claims stop counting on their own.
func (s *Service) Redeem(ctx context.Context, idemKey, quoteID string) (int, json.RawMessage, error) {
	if idemKey == "" || len(idemKey) > 200 {
		return 0, nil, errf(400, "idempotency_key_required", "send an Idempotency-Key header (max 200 chars)")
	}
	h := sha256.Sum256([]byte(quoteID))
	reqHash := hex.EncodeToString(h[:])
	q, lines, _, err := s.loadQuote(ctx, quoteID)
	if err != nil {
		var se *Error
		if errors.As(err, &se) && se.Code == "quote_not_found" {
			// The key may already be bound to a different quote: report that first.
			if o, e := store.OrderByKey(ctx, s.st.Pool, idemKey); e == nil && o.RequestHash != reqHash {
				return 0, nil, errf(422, "idempotency_key_reused", "key was used with a different request")
			}
		}
		return 0, nil, err
	}
	c, err := s.reg.Get(ctx, q.Version)
	if err != nil {
		return 0, nil, err
	}
	var status int
	var body json.RawMessage
	err = pgx.BeginFunc(ctx, s.st.Pool, func(tx pgx.Tx) error {
		if q.CustomerID != "" {
			if err := store.LockCustomer(ctx, tx, q.CustomerID); err != nil {
				return err
			}
		}
		if prev, err := store.OrderByKey(ctx, tx, idemKey); err == nil {
			if prev.RequestHash != reqHash {
				return errf(422, "idempotency_key_reused", "key was used with a different request")
			}
			status, body = prev.ResponseStatus, prev.Response
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, "SELECT now()").Scan(&now); err != nil {
			return err
		}
		now = now.UTC()
		if now.After(q.PricedAt.Add(s.cfg.QuoteTTL)) {
			return errf(410, "quote_expired", "quote is older than the redemption window; request a new quote")
		}
		ectx := engine.Context{At: now, BranchID: q.BranchID, CustomerID: q.CustomerID}
		if q.CustomerID != "" && c.HasCustomerRules {
			ms, me := monthBounds(now)
			visits, used, err := store.CustomerContext(ctx, tx, q.CustomerID, ms, me)
			if err != nil {
				return err
			}
			ectx.VisitNumber, ectx.UsedLimited = visits+1, used
		}
		res, err := engine.Price(c, lines, ectx, s.cfg.Engine)
		if err != nil {
			return err
		}
		var claims []store.Claim
		claimIDs := []string{}
		for _, a := range res.Trace.Applied {
			for _, r := range c.Rules {
				if r.ID == a.Rule && r.LimitDays > 0 {
					claims = append(claims, store.Claim{RuleID: r.ID, WindowDays: r.LimitDays})
					claimIDs = append(claimIDs, r.ID)
				}
			}
		}
		sort.Strings(claimIDs)
		o := &store.OrderRow{ID: NewID(), IdempotencyKey: idemKey, RequestHash: reqHash, QuoteID: quoteID, CustomerID: q.CustomerID,
			BranchID: q.BranchID, Version: q.Version, Status: "PENDING", CreatedAt: now, ExpiresAt: now.Add(s.cfg.OrderHold),
			Total: res.Total, QuoteTotal: q.Total, ResponseStatus: 201}
		resp := OrderResponse{OrderID: o.ID, Status: o.Status, QuoteID: quoteID, ExpiresAt: o.ExpiresAt, QuoteTotal: q.Total,
			Repriced: res.Total != q.Total || res.TraceHash != q.TraceHash, Claims: claimIDs, Result: res}
		o.Lines, _ = json.Marshal(lines)
		o.Context, _ = json.Marshal(storedContext{Context: ectx, Limits: s.cfg.Engine})
		o.Result, _ = json.Marshal(res)
		o.Response, _ = json.Marshal(resp)
		if err := store.InsertOrder(ctx, tx, o, claims); err != nil {
			return err
		}
		status, body = 201, o.Response
		return nil
	})
	if err != nil && store.IsUniqueViolation(err) {
		// Same key raced in (anonymous orders take no customer lock): the
		// unique index made us wait for the first call; return its result.
		prev, e := store.OrderByKey(ctx, s.st.Pool, idemKey)
		if e != nil {
			return 0, nil, e
		}
		if prev.RequestHash != reqHash {
			return 0, nil, errf(422, "idempotency_key_reused", "key was used with a different request")
		}
		return prev.ResponseStatus, prev.Response, nil
	}
	return status, body, err
}

// Transition confirms or cancels a PENDING order. Repeating the same
// transition is a no-op that reports the current status.
func (s *Service) Transition(ctx context.Context, id, to string) (map[string]any, error) {
	st, changed, err := s.st.SetOrderStatus(ctx, id, to)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errf(404, "order_not_found", id)
	}
	if err != nil {
		return nil, err
	}
	if !changed && st != to {
		return nil, errf(409, "invalid_transition", map[string]string{"status": st, "requested": to})
	}
	return map[string]any{"order_id": id, "status": st}, nil
}

// ReturnResponse lists refunds for returned lines.
type ReturnResponse struct {
	OrderID     string           `json:"order_id"`
	Refunds     []map[string]any `json:"refunds"`
	TotalRefund int64            `json:"total_refund"`
}

// Return refunds whole lines of a confirmed order. The refund of a line is its
// net amount: gross minus its share of item and order discounts, so the sum of
// all refunds can never exceed what was paid.
func (s *Service) Return(ctx context.Context, id string, lineIDs []string) (*ReturnResponse, error) {
	if len(lineIDs) == 0 {
		return nil, errf(422, "no_lines", "line_ids required")
	}
	out := &ReturnResponse{OrderID: id}
	err := pgx.BeginFunc(ctx, s.st.Pool, func(tx pgx.Tx) error {
		o, err := store.GetOrder(ctx, tx, id, true)
		if errors.Is(err, store.ErrNotFound) {
			return errf(404, "order_not_found", id)
		}
		if err != nil {
			return err
		}
		if o.Status != "CONFIRMED" {
			return errf(409, "order_not_confirmed", o.Status)
		}
		var res engine.Result
		if err := json.Unmarshal(o.Result, &res); err != nil {
			return err
		}
		net := map[string]int64{}
		for _, l := range res.Lines {
			net[l.LineID] = l.Net
		}
		seen := map[string]bool{}
		for _, lid := range lineIDs {
			n, ok := net[lid]
			if !ok || seen[lid] {
				return errf(422, "unknown_or_duplicate_line", lid)
			}
			seen[lid] = true
			if err := store.InsertReturn(ctx, tx, id, lid, n); err != nil {
				if store.IsUniqueViolation(err) {
					return errf(409, "line_already_returned", lid)
				}
				return err
			}
			out.Refunds = append(out.Refunds, map[string]any{"line_id": lid, "refund": n})
			out.TotalRefund += n
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ExpireHolds runs the cosmetic status sweep.
func (s *Service) ExpireHolds(ctx context.Context) {
	if n, err := s.st.ExpireHolds(ctx); err != nil {
		s.log.Warn("expire holds", "err", err)
	} else if n > 0 {
		s.log.Info("expired abandoned orders", "count", n)
	}
}

// ---------- simulation ----------

// SimRequest asks what confirmed orders in [From, To) would have cost under
// a draft version.
type SimRequest struct {
	RuleSetVersion int64     `json:"rule_set_version"`
	From           time.Time `json:"from"`
	To             time.Time `json:"to"`
	Limit          int       `json:"limit,omitempty"`
}

// SimRuleStat is per-rule usage under the draft.
type SimRuleStat struct {
	Rule   string `json:"rule"`
	Orders int    `json:"orders"`
	Saving int64  `json:"saving"`
}

// SimResponse summarises a simulation.
type SimResponse struct {
	RuleSetVersion int64         `json:"rule_set_version"`
	Orders         int           `json:"orders"`
	ActualTotal    int64         `json:"actual_total"`
	SimulatedTotal int64         `json:"simulated_total"`
	Delta          int64         `json:"delta"`
	NotOptimal     int           `json:"orders_search_bounded"`
	Rules          []SimRuleStat `json:"rules"`
}

// Simulate reprices historical orders under another version, with each
// order's own stored customer context and timestamp. It writes nothing.
func (s *Service) Simulate(ctx context.Context, req SimRequest) (*SimResponse, error) {
	if req.Limit <= 0 || req.Limit > 100_000 {
		req.Limit = 100_000
	}
	if !req.From.Before(req.To) {
		return nil, errf(422, "invalid_window", "from must be before to")
	}
	c, err := s.compiledFor(ctx, req.RuleSetVersion)
	if err != nil {
		return nil, err
	}
	orders, err := s.st.OrdersBetween(ctx, req.From, req.To, req.Limit)
	if err != nil {
		return nil, err
	}
	out := &SimResponse{RuleSetVersion: c.Version, Rules: []SimRuleStat{}}
	stats := map[string]*SimRuleStat{}
	for _, o := range orders {
		var lines []engine.Line
		var ectx engine.Context
		if err := json.Unmarshal(o.Lines, &lines); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(o.Context, &ectx); err != nil {
			return nil, err
		}
		res, err := engine.Price(c, lines, ectx, s.cfg.Engine)
		if err != nil {
			return nil, err
		}
		out.Orders++
		out.ActualTotal += o.Total
		out.SimulatedTotal += res.Total
		if !res.Trace.Search.Optimal {
			out.NotOptimal++
		}
		for _, a := range res.Trace.Applied {
			st, ok := stats[a.Rule]
			if !ok {
				st = &SimRuleStat{Rule: a.Rule}
				stats[a.Rule] = st
			}
			st.Orders++
			st.Saving += a.Saving
		}
	}
	out.Delta = out.SimulatedTotal - out.ActualTotal
	for _, st := range stats {
		out.Rules = append(out.Rules, *st)
	}
	sort.Slice(out.Rules, func(i, j int) bool { return out.Rules[i].Rule < out.Rules[j].Rule })
	return out, nil
}

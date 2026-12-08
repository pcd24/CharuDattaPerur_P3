// Package api maps HTTP requests onto the service. It holds no business logic.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"promoengine/internal/service"
	"promoengine/internal/store"
)

// API is the HTTP layer.
type API struct {
	svc     *service.Service
	reg     *service.Registry
	st      *store.Store
	log     *slog.Logger
	replica string
	m       *metrics
}

func New(svc *service.Service, reg *service.Registry, st *store.Store, replica string, log *slog.Logger) *API {
	return &API{svc: svc, reg: reg, st: st, log: log, replica: replica, m: newMetrics()}
}

// Handler returns the routes.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		a.json(w, 200, map[string]string{"status": "ok", "replica": a.replica})
	})
	mux.HandleFunc("GET /readyz", a.ready)
	mux.HandleFunc("GET /metrics", a.metrics)
	mux.HandleFunc("POST /rulesets", a.timed("create_ruleset", a.createRuleSet))
	mux.HandleFunc("GET /rulesets/active", a.timed("get_active", a.getActive))
	mux.HandleFunc("GET /rulesets/{version}", a.timed("get_ruleset", a.getRuleSet))
	mux.HandleFunc("POST /rulesets/{version}/publish", a.timed("publish", a.publish))
	mux.HandleFunc("POST /quotes", a.timed("quote", a.quote))
	mux.HandleFunc("GET /quotes/{id}", a.timed("get_quote", a.getQuote))
	mux.HandleFunc("GET /quotes/{id}/replay", a.timed("replay", a.replay))
	mux.HandleFunc("POST /orders", a.timed("redeem", a.redeem))
	mux.HandleFunc("POST /orders/{id}/confirm", a.timed("confirm", a.transition("CONFIRMED")))
	mux.HandleFunc("POST /orders/{id}/cancel", a.timed("cancel", a.transition("CANCELLED")))
	mux.HandleFunc("POST /orders/{id}/returns", a.timed("return", a.returns))
	mux.HandleFunc("POST /simulations", a.timed("simulate", a.simulate))
	return mux
}

func (a *API) json(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Replica", a.replica)
	w.WriteHeader(status)
	if raw, ok := v.(json.RawMessage); ok {
		w.Write(raw) //nolint:errcheck
		return
	}
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func (a *API) fail(w http.ResponseWriter, r *http.Request, err error) {
	var se *service.Error
	if errors.As(err, &se) {
		a.json(w, se.Status, se)
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	a.log.Error("request failed", "path", r.URL.Path, "err", err)
	a.json(w, 500, map[string]string{"error": "internal"})
}

func decode(r *http.Request, limit int64, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &service.Error{Status: 400, Code: "invalid_json", Detail: err.Error()}
	}
	return nil
}

func (a *API) ready(w http.ResponseWriter, r *http.Request) {
	c, epoch := a.reg.Active()
	if c == nil {
		a.json(w, 503, map[string]any{"status": "no_active_rule_set", "replica": a.replica})
		return
	}
	a.json(w, 200, map[string]any{"status": "ready", "replica": a.replica, "version": c.Version, "epoch": epoch})
}

func (a *API) createRuleSet(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	row, err := a.svc.CreateRuleSet(r.Context(), body)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.json(w, 201, map[string]any{"version": row.Version, "checksum": row.Checksum, "status": "draft"})
}

func pathVersion(r *http.Request) (int64, error) {
	v, err := strconv.ParseInt(r.PathValue("version"), 10, 64)
	if err != nil || v <= 0 {
		return 0, &service.Error{Status: 400, Code: "invalid_version", Detail: r.PathValue("version")}
	}
	return v, nil
}

func (a *API) getRuleSet(w http.ResponseWriter, r *http.Request) {
	v, err := pathVersion(r)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	row, err := a.st.GetRuleSet(r.Context(), v)
	if errors.Is(err, store.ErrNotFound) {
		a.fail(w, r, &service.Error{Status: 404, Code: "rule_set_not_found", Detail: v})
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.json(w, 200, map[string]any{"meta": row, "rule_set": json.RawMessage(row.Body)})
}

func (a *API) getActive(w http.ResponseWriter, r *http.Request) {
	v, epoch, err := a.st.Active(r.Context())
	if err != nil {
		a.fail(w, r, err)
		return
	}
	local, localEpoch := a.reg.Active()
	lv := int64(0)
	if local != nil {
		lv = local.Version
	}
	a.json(w, 200, map[string]any{"version": v, "epoch": epoch, "replica": a.replica, "replica_version": lv, "replica_epoch": localEpoch})
}

func (a *API) publish(w http.ResponseWriter, r *http.Request) {
	v, err := pathVersion(r)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	res, err := a.svc.Publish(r.Context(), v)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.json(w, 200, res)
}

func (a *API) quote(w http.ResponseWriter, r *http.Request) {
	var req service.QuoteRequest
	if err := decode(r, 1<<20, &req); err != nil {
		a.fail(w, r, err)
		return
	}
	start := time.Now()
	q, err := a.svc.Quote(r.Context(), req)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("X-Quote-Micros", strconv.FormatInt(time.Since(start).Microseconds(), 10))
	a.json(w, 201, q)
}

func (a *API) getQuote(w http.ResponseWriter, r *http.Request) {
	res, err := a.svc.GetQuote(r.Context(), r.PathValue("id"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.json(w, 200, res)
}

func (a *API) replay(w http.ResponseWriter, r *http.Request) {
	res, err := a.svc.Replay(r.Context(), r.PathValue("id"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.json(w, 200, res)
}

func (a *API) redeem(w http.ResponseWriter, r *http.Request) {
	var req struct {
		QuoteID string `json:"quote_id"`
	}
	if err := decode(r, 1<<16, &req); err != nil {
		a.fail(w, r, err)
		return
	}
	status, body, err := a.svc.Redeem(r.Context(), r.Header.Get("Idempotency-Key"), req.QuoteID)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.json(w, status, body)
}

func (a *API) transition(to string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		res, err := a.svc.Transition(r.Context(), r.PathValue("id"), to)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		a.json(w, 200, res)
	}
}

func (a *API) returns(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LineIDs []string `json:"line_ids"`
	}
	if err := decode(r, 1<<16, &req); err != nil {
		a.fail(w, r, err)
		return
	}
	res, err := a.svc.Return(r.Context(), r.PathValue("id"), req.LineIDs)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.json(w, 201, res)
}

func (a *API) simulate(w http.ResponseWriter, r *http.Request) {
	var req service.SimRequest
	if err := decode(r, 1<<16, &req); err != nil {
		a.fail(w, r, err)
		return
	}
	res, err := a.svc.Simulate(r.Context(), req)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.json(w, 200, res)
}

// ---------- metrics (Prometheus text format, no dependency) ----------

var buckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5}

type hist struct {
	counts []uint64
	sum    float64
	n      uint64
}

type metrics struct {
	mu    sync.Mutex
	h     map[string]*hist
	codes map[string]uint64
}

func newMetrics() *metrics { return &metrics{h: map[string]*hist{}, codes: map[string]uint64{}} }

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }

func (a *API) timed(route string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: 200}
		h(sw, r)
		d := time.Since(start).Seconds()
		a.m.mu.Lock()
		hh, ok := a.m.h[route]
		if !ok {
			hh = &hist{counts: make([]uint64, len(buckets))}
			a.m.h[route] = hh
		}
		for i, b := range buckets {
			if d <= b {
				hh.counts[i]++
			}
		}
		hh.sum += d
		hh.n++
		a.m.codes[fmt.Sprintf(`route="%s",code="%d"`, route, sw.code)]++
		a.m.mu.Unlock()
	}
}

func (a *API) metrics(w http.ResponseWriter, r *http.Request) {
	a.m.mu.Lock()
	defer a.m.mu.Unlock()
	var b strings.Builder
	b.WriteString("# TYPE http_request_duration_seconds histogram\n")
	routes := make([]string, 0, len(a.m.h))
	for k := range a.m.h {
		routes = append(routes, k)
	}
	sort.Strings(routes)
	for _, rt := range routes {
		hh := a.m.h[rt]
		for i, bk := range buckets {
			fmt.Fprintf(&b, "http_request_duration_seconds_bucket{route=%q,le=\"%g\"} %d\n", rt, bk, hh.counts[i])
		}
		fmt.Fprintf(&b, "http_request_duration_seconds_bucket{route=%q,le=\"+Inf\"} %d\n", rt, hh.n)
		fmt.Fprintf(&b, "http_request_duration_seconds_sum{route=%q} %f\n", rt, hh.sum)
		fmt.Fprintf(&b, "http_request_duration_seconds_count{route=%q} %d\n", rt, hh.n)
	}
	b.WriteString("# TYPE http_requests_total counter\n")
	keys := make([]string, 0, len(a.m.codes))
	for k := range a.m.codes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "http_requests_total{%s} %d\n", k, a.m.codes[k])
	}
	c, epoch := a.reg.Active()
	if c != nil {
		fmt.Fprintf(&b, "# TYPE rule_set_active_version gauge\nrule_set_active_version %d\nrule_set_active_epoch %d\n", c.Version, epoch)
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	w.Write([]byte(b.String())) //nolint:errcheck
}

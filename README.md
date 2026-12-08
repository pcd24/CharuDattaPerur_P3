# Promotions / Pricing Engine (Aptos assessment, Problem 3)

A pricing service that applies JSON-defined promotions to a cart. It returns the lowest total possible under
the rules, not the greedy one. The result is deterministic, comes with a trace explaining it, and is spread
exactly across lines. Rule sets are versioned and published atomically across replicas, every quote can be
replayed, and once-per-customer offers stay correct under concurrent redemptions on several replicas.

* Design: [`docs/DESIGN.md`](docs/DESIGN.md) (components, data model, engine, consistency, failure modes, omissions)
* Service: `app/` (Go 1.24, Postgres 16; the Go dependency `pgx` is vendored so the image builds offline)
* Harness: `harness/` (separate from the app: golden pack, invariant checker, data generator, load generator)

## Run

```bash
docker compose up --build
```

This starts Postgres, two pricing replicas (`api1` on :8081, `api2` on :8082) and nginx on **:8080** in front of
both. The image build also runs the Go unit tests. Then, in a second terminal, run the whole harness:

```bash
docker compose --profile harness run --rm harness
```

It runs against the running stack and exits non-zero if any check fails. To run it from the host instead, you need
python3 (stdlib only) and Go:

```bash
cd harness && ./run_all.sh
```

`LOAD_SECONDS` (default 60) sets the length of the load test. Unit tests without Docker:

```bash
cd app && go test ./...
```

### Try it

```bash
curl -s -XPOST localhost:8080/rulesets --data-binary @docs/examples/ruleset.json   # -> {"version": N, "status": "draft"}
curl -s -XPOST localhost:8080/rulesets/N/publish                                   # waits until every replica has it
curl -s -XPOST localhost:8080/quotes --data-binary @docs/examples/cart.json        # total 3200, with trace
curl -s localhost:8080/quotes/QUOTE_ID/replay                                      # "match": true
curl -s -XPOST localhost:8080/orders -H 'Idempotency-Key: k1' -d '{"quote_id":"QUOTE_ID"}'
```

Replace `N` and `QUOTE_ID` with the values the previous calls return. In the example, greedy would take the
buy-2-get-cap offer (saving 1000). The engine instead takes 40% off both shirts (1600) plus the customer's welcome
offer on the cap (200), and the trace says why each rejected rule lost.

## API

| method | path | |
|---|---|---|
| POST | `/rulesets` | create a draft version (strictly validated JSON) |
| GET | `/rulesets/active`, `/rulesets/{v}` | read |
| POST | `/rulesets/{v}/publish` | make `v` live everywhere (also used for rollback) |
| POST | `/quotes` | price a cart (`lines`, optional `customer_id`, `branch_id`, `rule_set_version`) |
| GET | `/quotes/{id}`, `/quotes/{id}/replay` | stored quote; recompute against the version it used |
| POST | `/orders` | redeem a quote (`Idempotency-Key` required); claims limited offers, holds them while PENDING |
| POST | `/orders/{id}/confirm`, `/orders/{id}/cancel` | order lifecycle |
| POST | `/orders/{id}/returns` | `{"line_ids": [...]}`: refunds each line's exact net |
| POST | `/simulations` | `{"rule_set_version", "from", "to"}`: re-price past orders with a draft and compare |
| GET | `/healthz`, `/readyz`, `/metrics` | liveness, has-a-rule-set, Prometheus text |

Rule types: `percent_off`, `fixed_off` (item, by SKU / category / all), `buy_x_get_y` (cheapest free, or
`get_percent`), `bundle` (fixed price), `order_percent_off` and `order_fixed_off` (with `min_subtotal`). Common
fields: `priority`, `exclusivity_group`, `stackable`, `max_applications`, `nth_visit_in_month`,
`customer_limit_days`, `active_from` and `active_to`, `branches`. Amounts are integer minor units; percentages are
strings or numbers with at most two decimals. See `harness/golden/build_golden.py` for 40 worked examples.

Replica configuration (environment): `DATABASE_URL`, `REPLICA_ID`, `ORDER_HOLD_SECONDS` (900),
`QUOTE_TTL_SECONDS` (900), `NODE_BUDGET` (25000).

## What the harness proves (last run, 4-core machine, all on one box)

| requirement | result |
|---|---|
| 40 golden carts, ≥ 8 where greedy is wrong | 40/40 match totals computed by hand and checked by an independent Python brute-force oracle; 9 are greedy-wrong |
| same cart 1,000× → identical | 1 distinct trace hash, on both replicas |
| publish mid-load, no mixing; replay 200 old quotes | 12,000 quotes, 0 mixed, 0 stale after publish returned; 200/200 replays identical |
| exact sums | line discounts add up to the total on every quote; 333/333/334 and the 666 refund are tested |
| 200 concurrent redemptions, 2 replicas | exactly 1 gets the once-per-30-days offer; idempotent retries; abandoned hold frees it |
| p95 < 50 ms, 30 lines, 500 rules, 200 rps | client p95 ≈ 28 ms, p99 ≈ 58 ms, 0 errors (60 s, both replicas, publish mid-run) |
| Level 3 | `/simulations`; property tests for the exact spread (`app/internal/money`) |

The engine is also checked against a brute-force oracle in Go (`app/internal/engine/oracle_test.go`, more than
1M random carts run during development; set `ORACLE_SEED` and `ORACLE_N` for more).

## Known limits

* **Search is budget-bounded.** On the synthetic 500-rule load, about 5% of 30-line carts exhaust the node budget.
  They still return a deterministic, replayable price, flagged `"optimal": false` in the trace, which is on average
  within about 0.1% of the true optimum. Small carts and every golden cart are solved to proven optimality.
* Order-rule subsets beyond `MaxOrderSubsets` (4,096) are not explored. That only matters with dozens of
  qualifying order-level rules that do not exclude each other.
* Months for Nth-visit are calendar months in UTC. The 30-day window is a rolling 30 × 24 h.
* Returns are whole lines; no partial quantity of a line.
* Single Postgres instance; no authentication on publish; no tax or currency handling.
* A redemption re-prices inside the customer's row lock. That is correct, but a slow cart briefly delays only that
  same customer's other redemptions.
* Run on one 4-core machine where replicas, DB, nginx and the load generator all compete for CPU; latency on
  separate hosts should be lower.

## With another week

1. Bounded carts: a lower-bound gap in the trace, so `optimal: false` also says "at most X away"; better dominance
   between multi-unit patterns; precompute per-rule-set structure (conflict graph, group bounds) at publish time
   instead of per request.
2. Partial-quantity returns, with per-unit allocations of every discount kept in the order.
3. Customer timezone for "month"; auth and an approval flow for publishing (two-person rule), with a diff of the
   simulation against the live version.
4. DB-backed Go integration tests in CI (today the concurrency invariants are checked by the harness against the
   live stack); chaos tests that kill a replica or Postgres mid-load.
5. Observability: per-rule hit and saving metrics, search-budget histograms, and alerts when the bounded-cart
   fraction rises after a publish.

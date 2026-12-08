# P3 Promotions / Pricing Engine: design

## 1. Components

```
             clients / harness
                    │ HTTP :8080
              ┌─────▼─────┐
              │   nginx   │  round-robin, retries on connect error / 502 / 503
              └──┬─────┬──┘
     ┌───────────▼┐   ┌▼───────────┐
     │ replica api1│   │ replica api2│   Go, stateless except an in-memory
     │  api ─ service ─ engine       │   cache of compiled, immutable rule sets
     │  registry (atomic.Pointer)    │   and one atomic pointer to the active one
     └──────┬──────┘   └──────┬──────┘
            │ pgx pool, LISTEN rule_set_published + 1 s poll, heartbeats
          ┌─▼────────────────────▼─┐
          │      PostgreSQL 16      │  source of truth: versions, active pointer,
          └─────────────────────────┘  quotes, orders, claims, returns
```

`app/` packages, inside out: `money` (integer minor units, rounding, exact spread), `rules` (JSON schema, strict
parse, validation, compile + index), `engine` (pure function `Price(ruleset, cart, context, limits) → result + trace`,
no I/O, no clock), `store` (SQL), `service` (versions, quotes, redemption, returns, simulation), `api` (HTTP).
The harness (`harness/`) is a separate client: golden pack, invariant checker, data generator, load generator.

## 2. Data model

| table | purpose |
|---|---|
| `rule_sets(version, body TEXT, checksum, …)` | immutable versions; body kept as text so checksum and replay never drift |
| `active_rule_set(version, epoch)` | single row: the live version. `epoch` +1 on every publish, including rollbacks |
| `publish_log`, `replicas(loaded_epoch, heartbeat_at)` | audit; which epoch each replica has loaded |
| `quotes(lines, context, result, total, trace_hash, rule_set_version)` | everything needed to re-price identically |
| `customers(id)` | one row per customer, used only as a lock |
| `orders(idempotency_key UNIQUE, status, expires_at, response, …)` | PENDING → CONFIRMED / CANCELLED / EXPIRED |
| `customer_claims(order_id, rule_id, window_days, created_at)` | uses of once-per-N-days offers |
| `order_returns(order_id, line_id, refund)` | whole-line returns |

Money is `int64` minor units everywhere. Percentages are parsed as basis points (max 2 decimals), applied with
round-half-up. The stored quote `context` holds the pricing instant, branch, customer, visit number, the limited
offers already used, and the search limits, so `GET /quotes/{id}/replay` is a pure re-computation.

## 3. The engine

**Model.** Each unit of the cart can be used by at most one item promotion. Each item rule is expanded into
*patterns*: one application = a multiset of units (e.g. B2G1 = three units, bundle = one unit per component) with an
exact saving and an exact per-line allocation of that saving. BXGY takes the split with the smallest saving
(cheapest unit is free); bundles take the components' cheapest valid assignment. Order-level rules (spend thresholds,
Nth visit) apply after item discounts, in priority order, on the remaining subtotal.

**Objective.** Lowest total. Ties: higher sum of priorities, then lexicographically smaller rule ids
(each rule gets a rank from sorted ids; the key is additive, so it can be compared during search). The result is
therefore a pure function of (rules, cart, context, limits): 1,000 identical requests give one trace hash.

**Why not greedy.** Applying "the biggest discount first" fails whenever one promotion consumes units that two
others would use better (golden carts 01, 10–13, 26), when a threshold is crossed only without an item discount
(05, 27), or with non-stackable order rules (06). Nine of the forty golden carts are of this kind.

**Search.**
1. Order rules: enumerate subsets that respect exclusivity groups and stackability (bounded by `MaxOrderSubsets`;
   empty set and singletons always). A threshold turns into a *cap* on how much item saving is allowed while it stays
   reached; a non-stackable order rule means cap 0. Capped subsets are visited by an exact lower bound and skipped
   when they cannot beat the best total found.
2. Item rules: branch-and-bound. The outer level branches on which rule wins each exclusivity group, bounded by the
   relaxation without groups. That relaxation splits into independent connected components (rules that share no
   lines), each solved exactly and memoised. The relaxed optimum is repaired into a feasible incumbent.
3. Inner level per component: depth-first over lines with a canonical option order, a dominance reduction (a pattern
   is kept only if it beats the best single rule on its lines), a transposition table, and an LP-dual upper bound
   at each node.

**Determinism under a budget.** The search counts nodes, not time. If the node budget (25,000; 8,000 for capped
searches) runs out, the result is the best found so far, it is the same on every run and replica, and the trace says
`"optimal": false`. The search limits are stored with each quote, so replay stays exact after a config change.

**Exact money.** Every discount is spread by largest remainder over weights (each line's share). Ties go to the later
line, so 1000 over three equal lines gives 333 / 333 / 334, and the lines always add up to the total. A returned
line refunds its own net (gross − item allocation − its share of order discounts), so the 666 example holds and
refunds can never exceed the amount paid. The spread has a property test (random totals and weights: sum exact, each share within one unit of its proportional value); refunds are checked in unit tests and by the harness against the live stack.

**Measured** (500 rules, 3,000 generated 30-line carts, one core, engine only, rule set B, the harder one):
p50 3.0 ms, p95 18.7 ms, p99 43 ms. 7.8% of carts hit the budget; in those, the total is on average 0.09% above the
optimum found with a 50× larger budget (162 of 233 identical). Full stack under the load test, with 2 replicas,
nginx, Postgres and the load generator sharing 4 cores, at 200 rps for 60 s: client p95 28 ms, 0 errors.
Correctness: an independent brute-force oracle (Go tests, plus a separate Python one used for the golden pack)
agreed on more than 1M random small carts.

## 4. Consistency model

* **Publish is atomic.** One update of the `active_rule_set` row in a transaction, then `NOTIFY`. Each replica keeps
  compiled versions immutable and swaps a single `atomic.Pointer`. A quote reads that pointer exactly once, so it
  cannot mix versions. Replicas pick up the change from the notification, or within 1 s by polling. `POST
  /rulesets/{v}/publish` returns only when every live replica's heartbeat reports the new epoch (or after 5 s, with
  `all_replicas_loaded: false`). A quote started after publish returned therefore uses the new version. The load
  test checks this (0 stale quotes) as well as 0 mixed quotes.
* **Quotes** are immutable and replayable against the version they used, whatever is live now.
* **Customer limits.** Redeeming a quote runs in one transaction under `SELECT … FOR UPDATE` on that customer's row.
  The transaction re-prices with fresh customer context (claims, visit count) and the database clock, writes the
  order and its claims, then commits. Concurrent redemptions for one customer on any replica are serialized, so
  exactly one of 200 gets a once-per-30-days offer; the others are re-priced without it, and their trace says
  `customer_limit_used`. Different customers never wait on each other.
* **Abandoned orders.** A claim counts only while its order is CONFIRMED, or PENDING with `expires_at` in the future
  (checked with the DB clock). An abandoned order frees its claim by itself. The sweeper that marks orders EXPIRED
  is cosmetic, not needed for correctness.
* **Idempotency.** `Idempotency-Key` is a unique index, and the first response is stored and returned on retries.
  The same key with a different quote returns 422.

## 5. Failure modes

| failure | behaviour |
|---|---|
| replica dies | nginx sends traffic to the other replica; in-flight requests to the dead one fail, and POSTs retried by the client are safe thanks to the idempotency key |
| replica misses NOTIFY | 1 s poll; publish reports which replicas have not loaded the new epoch |
| DB down | quotes and orders return 5xx: a quote that cannot be stored could not be replayed, so it is not served. Replicas keep the loaded rule set and recover when the DB returns |
| bad rule set | rejected at create (strict JSON, unknown fields, validation) and compiled again before publish |
| pathological cart | node budget bounds CPU per request; response flagged `optimal: false`; cart size limits return 422 |
| quote too old at redemption | 410, ask for a new quote; quotes are re-priced at redemption anyway |
| clock skew between replicas | redemption, claims and holds use the DB clock; the quote instant is recorded and replayed |

## 6. Left out (deliberately)

Authentication and roles for publishing; multi-currency and tax; returns of part of a line; customer-specific
timezones (months are UTC); per-unit rather than per-line refund reasoning; a rules UI; HA Postgres (single
instance; the customer limit relies on its row locks). Search beyond the budget is not attempted at request time; the
simulation endpoint is where expensive what-if analysis belongs.

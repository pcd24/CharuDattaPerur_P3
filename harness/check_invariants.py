"""Invariant checker for the stateful parts: customer limits under concurrency
across both replicas, idempotency, abandonment, returns, version replay,
Nth-visit and simulation. Each run uses fresh customer IDs, so it can be run
repeatedly against the same database.
"""
import sys
import threading
import uuid
from datetime import datetime, timedelta, timezone

from common import LB, REPLICAS, Report, call, create_ruleset, money_adds_up, publish

RUN = uuid.uuid4().hex[:8]

LIMIT_RULES = {"rules": [
    {"id": "ONCE", "type": "fixed_off", "target": {"skus": ["coffee"]}, "amount": 300,
     "customer_limit_days": 30, "max_applications": 1},
    {"id": "TENPC", "type": "percent_off", "target": {"skus": ["cake"]}, "percent": 10},
]}
CART = [{"line_id": "c", "sku": "coffee", "category": "drinks", "unit_price": 350, "qty": 1},
        {"line_id": "k", "sku": "cake", "category": "dessert", "unit_price": 600, "qty": 1}]


def quote(base, customer, version, lines=CART):
    s, q = call("POST", base + "/quotes", {"lines": lines, "customer_id": customer, "rule_set_version": version})
    assert s == 201, (s, q)
    return q


def order(base, quote_id, key):
    return call("POST", base + "/orders", {"quote_id": quote_id}, {"Idempotency-Key": key})


def parallel(n, fn):
    out = [None] * n
    barrier = threading.Barrier(n)

    def run(i):
        barrier.wait()  # release all requests at the same moment
        out[i] = fn(i)

    ts = [threading.Thread(target=run, args=(i,)) for i in range(n)]
    for t in ts:
        t.start()
    for t in ts:
        t.join()
    return out


def concurrent_limit():
    rep = Report("once-per-30-days: 200 concurrent redemptions, one customer, two replicas")
    v = create_ruleset(LB, LIMIT_RULES)
    cust = f"cust-{RUN}-limit"
    quotes = [quote(REPLICAS[i % 2], cust, v) for i in range(200)]
    rep.check(all(q["trace"]["applied"][0]["rule"] in ("ONCE", "TENPC") for q in quotes), "quotes offer ONCE (quoting is read-only)")
    rep.check(all(any(a["rule"] == "ONCE" for a in q["trace"]["applied"]) for q in quotes), "every quote may show the offer before redemption")
    res = parallel(200, lambda i: order(REPLICAS[i % 2], quotes[i]["quote_id"], f"{RUN}-lim-{i}"))
    rep.check(all(s == 201 for s, _ in res), f"all orders accepted: {[s for s, _ in res if s != 201][:5]}")
    winners = [b for s, b in res if s == 201 and "ONCE" in b["claimed_offers"]]
    rep.check(len(winners) == 1, f"exactly one redemption gets the offer, got {len(winners)}")
    losers = [b for s, b in res if s == 201 and "ONCE" not in b["claimed_offers"]]
    rep.check(all(b["repriced"] and b["pricing"]["total"] == 950 - 60 for b in losers), "others repriced without the offer (890)")
    rep.check(all(any(r["rule"] == "ONCE" and r["reason"].startswith("customer_limit_used") for r in b["pricing"]["trace"]["rejected"])
                  for b in losers), "losers' traces say why: customer_limit_used")
    rep.check(winners and winners[0]["pricing"]["total"] == 950 - 300 - 60, "winner pays 590")
    for _, b in res:
        for p in money_adds_up(b["pricing"]):
            rep.check(False, p)
    return rep.done()


def idempotency():
    rep = Report("idempotency: concurrent retries with one key, both replicas")
    v = create_ruleset(LB, LIMIT_RULES)
    ok = True
    for who, cust in (("known customer", f"cust-{RUN}-idem"), ("anonymous", None)):
        q = quote(REPLICAS[0], cust, v) if cust else call("POST", REPLICAS[0] + "/quotes", {"lines": CART, "rule_set_version": v})[1]
        key = f"{RUN}-idem-{who}"
        res = parallel(20, lambda i: order(REPLICAS[i % 2], q["quote_id"], key))
        ids = {b.get("order_id") for _, b in res}
        rep.check(len(ids) == 1 and all(s == 201 for s, _ in res), f"{who}: one order, same status for all retries: {ids} {[s for s, _ in res]}")
        s, b = order(LB, q["quote_id"], key)
        rep.check(s == 201 and b["order_id"] in ids, f"{who}: later replay returns the original")
    s, b = order(LB, quote(LB, f"cust-{RUN}-idem2", v)["quote_id"], f"{RUN}-idem-known customer")
    rep.check(s == 422 and b["error"] == "idempotency_key_reused", f"same key, different quote -> 422 ({s} {b})")
    s, b = call("POST", LB + "/orders", {"quote_id": q["quote_id"]})
    rep.check(s == 400, "missing Idempotency-Key -> 400")
    return rep.done() and ok


def abandonment():
    rep = Report("abandoned order releases its claim")
    v = create_ruleset(LB, LIMIT_RULES)
    cust = f"cust-{RUN}-abandon"
    s, o1 = order(LB, quote(LB, cust, v)["quote_id"], f"{RUN}-ab-1")
    rep.check("ONCE" in o1["claimed_offers"], "first order claims the offer")
    q2 = quote(LB, cust, v)
    rep.check(not any(a["rule"] == "ONCE" for a in q2["trace"]["applied"]), "while held, a new quote no longer shows the offer")
    s, c = call("POST", f"{LB}/orders/{o1['order_id']}/cancel")
    rep.check(s == 200 and c["status"] == "CANCELLED", f"cancel ok {c}")
    s, o2 = order(LB, quote(LB, cust, v)["quote_id"], f"{RUN}-ab-2")
    rep.check("ONCE" in o2["claimed_offers"], "after cancel the offer is available again")
    s, c = call("POST", f"{LB}/orders/{o2['order_id']}/confirm")
    rep.check(s == 200 and c["status"] == "CONFIRMED", "confirm ok")
    s, c = call("POST", f"{LB}/orders/{o2['order_id']}/confirm")
    rep.check(s == 200 and c["status"] == "CONFIRMED", "confirm is idempotent")
    s, c = call("POST", f"{LB}/orders/{o2['order_id']}/cancel")
    rep.check(s == 409, "a confirmed order cannot be cancelled (use returns)")
    s, o3 = order(LB, quote(LB, cust, v)["quote_id"], f"{RUN}-ab-3")
    rep.check("ONCE" not in o3["claimed_offers"], "confirmed claim blocks further use for 30 days")
    return rep.done()


def returns():
    rep = Report("partial return refunds the exact line net")
    v = create_ruleset(LB, {"rules": [{"id": "O", "type": "order_fixed_off", "amount": 1000}]})
    lines = [{"line_id": f"l{i}", "sku": f"s{i}", "category": "x", "unit_price": 1000, "qty": 1} for i in (1, 2, 3)]
    s, q = call("POST", LB + "/quotes", {"lines": lines, "rule_set_version": v})
    rep.check([l["discount"] for l in q["lines"]] == [333, 333, 334], f"spread 333/333/334: {[l['discount'] for l in q['lines']]}")
    s, o = order(LB, q["quote_id"], f"{RUN}-ret")
    s, _ = call("POST", f"{LB}/orders/{o['order_id']}/returns", {"line_ids": ["l3"]})
    rep.check(s == 409, "cannot return before confirmation")
    call("POST", f"{LB}/orders/{o['order_id']}/confirm")
    s, r = call("POST", f"{LB}/orders/{o['order_id']}/returns", {"line_ids": ["l3"]})
    rep.check(s == 201 and r["total_refund"] == 666, f"refund 1000-334 = 666, got {r}")
    s, r = call("POST", f"{LB}/orders/{o['order_id']}/returns", {"line_ids": ["l3"]})
    rep.check(s == 409, "a line can be returned once")
    s, r = call("POST", f"{LB}/orders/{o['order_id']}/returns", {"line_ids": ["l1", "l2"]})
    rep.check(s == 201 and [x["refund"] for x in r["refunds"]] == [667, 667], f"remaining lines refund 667 each: {r}")
    rep.check(666 + r["total_refund"] == q["total"], "all refunds together equal exactly what was paid")
    return rep.done()


def version_replay():
    rep = Report("version replay after a newer publish")
    v12 = create_ruleset(LB, {"description": "v12", "rules": [{"id": "V12-SHIRT", "type": "percent_off", "target": {"skus": ["shirt"]}, "percent": 40}]})
    v13 = create_ruleset(LB, {"description": "v13", "rules": [{"id": "V13-SHIRT", "type": "percent_off", "target": {"skus": ["shirt"]}, "percent": 10}]})
    publish(LB, v12)
    lines = [{"line_id": "shirt", "sku": "shirt", "category": "apparel", "unit_price": 2000, "qty": 2}]
    _, q1 = call("POST", REPLICAS[0] + "/quotes", {"lines": lines})
    rep.check(q1["rule_set_version"] == v12 and q1["total"] == 2400, f"quote under v12: {q1['rule_set_version']} {q1['total']}")
    pub = publish(LB, v13)
    rep.check(pub["all_replicas_loaded"], f"publish waits for every replica: {pub}")
    for base in REPLICAS:  # after publish returns, every replica prices with v13
        _, q = call("POST", base + "/quotes", {"lines": lines})
        rep.check(q["rule_set_version"] == v13 and q["total"] == 3600, f"{base} uses v13 right after publish")
    for base in REPLICAS:
        _, r = call("GET", f"{base}/quotes/{q1['quote_id']}/replay")
        rep.check(r["match"] and r["rule_set_version"] == v12 and r["replayed_total"] == 2400, f"replay on {base} uses v12: {r.get('match')}")
    return rep.done()


def nth_visit():
    rep = Report("Nth visit in month")
    v = create_ruleset(LB, {"rules": [{"id": "THIRD", "type": "order_percent_off", "percent": 20, "nth_visit_in_month": 3}]})
    cust = f"cust-{RUN}-nth"
    totals = []
    for i in range(4):
        q = quote(LB, cust, v)
        totals.append(q["total"])
        s, o = order(LB, q["quote_id"], f"{RUN}-nth-{i}")
        call("POST", f"{LB}/orders/{o['order_id']}/confirm")
    rep.check(totals == [950, 950, 760, 950], f"only the 3rd visit gets 20% off: {totals}")
    return rep.done()


def simulation():
    rep = Report("simulation of a draft over recent orders")
    draft = create_ruleset(LB, {"rules": [{"id": "SIM50", "type": "percent_off", "target": {"all": True}, "percent": 50}]})
    now = datetime.now(timezone.utc)
    s, r = call("POST", LB + "/simulations", {"rule_set_version": draft, "from": (now - timedelta(hours=1)).isoformat(),
                                               "to": (now + timedelta(minutes=1)).isoformat()})
    rep.check(s == 200 and r["orders"] > 0 and r["simulated_total"] < r["actual_total"], f"simulation result: {r}")
    return rep.done()


def main():
    results = [f() for f in (concurrent_limit, idempotency, abandonment, returns, version_replay, nth_visit, simulation)]
    sys.exit(0 if all(results) else 1)


if __name__ == "__main__":
    main()

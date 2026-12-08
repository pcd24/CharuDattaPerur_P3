"""Seeded data generator for the load test.

Writes into harness/out/:
  rules_A.json, rules_B.json  two 500-rule versions; every rule ID starts with
                              the version tag ("A-" / "B-"), so the load test
                              can prove no quote mixed rules from two versions
  carts.json                  30-line carts (half with a customer, 50 branches)

    python3 harness/gen_data.py [--carts 3000] [--seed 7]
"""
import argparse
import json
import os
import random

from common import OUT

N_CATS, N_SKUS = 40, 2000


def catalog(rng):
    return [{"sku": f"sku{i:04d}", "category": f"cat{i % N_CATS:02d}", "price": rng.randint(99, 9999)} for i in range(N_SKUS)]


def rules(tag, rng, cat):
    def sel():
        if rng.random() < 0.5:
            return {"categories": [f"cat{rng.randrange(N_CATS):02d}"]}
        return {"skus": [rng.choice(cat)["sku"] for _ in range(rng.randint(1, 5))]}

    def common(r):
        if rng.random() < 0.08:
            r["exclusivity_group"] = f"{tag}-item-g{rng.randrange(6)}"
        r["priority"] = rng.randrange(6)
        if rng.random() < 0.05:
            r["active_to"] = "2021-01-01T00:00:00Z"  # expired promotion
        if rng.random() < 0.05:
            r["branches"] = [str(rng.randint(1, 50)) for _ in range(5)]
        return r

    out, n = [], 0

    def add(r):
        nonlocal n
        n += 1
        r["id"] = f"{tag}-{n:04d}"
        out.append(r)

    pcts = ["5", "10", "12.5", "15", "20", "25", "30", "40", "50"]
    for _ in range(250):
        r = common({"type": "percent_off", "target": sel(), "percent": rng.choice(pcts)})
        if rng.random() < 0.1:
            r["max_applications"] = rng.randint(1, 3)
        add(r)
    for _ in range(75):
        add(common({"type": "fixed_off", "target": sel(), "amount": rng.randint(50, 1500)}))
    for _ in range(60):
        c = f"cat{rng.randrange(N_CATS):02d}"
        g = c if rng.random() < 0.6 else f"cat{rng.randrange(N_CATS):02d}"
        r = {"type": "buy_x_get_y", "buy": {"categories": [c], "qty": rng.randint(1, 2)}, "get": {"categories": [g], "qty": 1}}
        if rng.random() < 0.3:
            r["get_percent"] = "50"
        add(common(r))
    for _ in range(40):
        comps = [{"categories": [f"cat{rng.randrange(N_CATS):02d}"], "qty": 1} for _ in range(rng.randint(2, 3))]
        add(common({"type": "bundle", "components": comps, "price": rng.randint(2000, 9000)}))
    for i in range(40):  # order-level promotions in 3 exclusivity tiers
        r = {"type": "order_percent_off", "percent": rng.choice(["5", "7.5", "10", "15"])} if rng.random() < 0.5 else \
            {"type": "order_fixed_off", "amount": rng.randint(200, 5000)}
        r["min_subtotal"] = rng.randint(2000, 150000)
        r["exclusivity_group"] = f"{tag}-order-tier{i % 3}"
        r["priority"] = rng.randrange(6)
        if rng.random() < 0.2:
            r["stackable"] = False
        add(r)
    for _ in range(25):  # customer-dependent offers
        if rng.random() < 0.6:
            add({"type": "fixed_off", "target": {"skus": [rng.choice(cat)["sku"] for _ in range(20)]}, "amount": rng.randint(100, 800),
                 "customer_limit_days": 30, "max_applications": 1})
        else:
            add({"type": "order_percent_off", "percent": "10", "nth_visit_in_month": rng.randint(2, 6),
                 "exclusivity_group": f"{tag}-order-tier{rng.randrange(3)}"})
    for _ in range(10):  # storewide
        add(common({"type": "percent_off", "target": {"all": True}, "percent": rng.choice(["2", "3", "5"]),
                    "exclusivity_group": f"{tag}-storewide"}))
    assert len(out) == 500, len(out)
    return {"description": f"generated load rule set {tag}", "rules": out}


def carts(rng, cat, n):
    out = []
    for _ in range(n):
        items = rng.sample(cat, 30)
        cart = {"lines": [{"line_id": f"l{i}", "sku": it["sku"], "category": it["category"], "unit_price": it["price"],
                           "qty": rng.randint(1, 3)} for i, it in enumerate(items)],
                "branch_id": str(rng.randint(1, 50))}
        if rng.random() < 0.5:
            cart["customer_id"] = f"load-cust-{rng.randrange(5000)}"
        out.append(cart)
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--carts", type=int, default=3000)
    ap.add_argument("--seed", type=int, default=7)
    a = ap.parse_args()
    rng = random.Random(a.seed)
    cat = catalog(rng)
    for tag in ("A", "B"):
        json.dump(rules(tag, rng, cat), open(os.path.join(OUT, f"rules_{tag}.json"), "w"))
    json.dump(carts(rng, cat, a.carts), open(os.path.join(OUT, "carts.json"), "w"))
    print(f"wrote 2 x 500 rules and {a.carts} carts of 30 lines to {OUT}")


if __name__ == "__main__":
    main()

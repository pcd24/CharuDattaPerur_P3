"""Independent brute-force pricer (the harness oracle).

It shares no code with the Go engine. It expands a cart into single units,
tries every way to partition them into rule applications, then every subset of
order rules, and returns the lowest total. It is exponential and only meant
for small golden carts (<= ~10 units).

It also computes the greedy baseline: repeatedly take the single application
with the largest saving, then the best order rules on top.
"""
from __future__ import annotations

import itertools
from datetime import datetime, timezone
from decimal import Decimal


def bp(v) -> int:
    d = Decimal(str(v))
    return int(d * 100)


def pct(amount: int, basis_points: int) -> int:
    return (amount * basis_points + 5000) // 10000  # round half up


def match(sel: dict, u: dict) -> bool:
    return bool(sel.get("all")) or u["sku"] in sel.get("skus", []) or u["category"] in sel.get("categories", [])


def parse_time(s):
    return datetime.fromisoformat(s.replace("Z", "+00:00")) if s else None


ORDER_TYPES = ("order_percent_off", "order_fixed_off")


def eligible(r: dict, ctx: dict) -> bool:
    at = ctx.get("at") or datetime.now(timezone.utc)
    f, t = parse_time(r.get("active_from")), parse_time(r.get("active_to"))
    if (f and at < f) or (t and at >= t):
        return False
    if r.get("branches") and ctx.get("branch_id") not in r["branches"]:
        return False
    needs_customer = r.get("nth_visit_in_month", 0) > 0 or r.get("customer_limit_days", 0) > 0
    if needs_customer and not ctx.get("customer_id"):
        return False
    if r.get("nth_visit_in_month", 0) > 0 and ctx.get("visit_number") != r["nth_visit_in_month"]:
        return False
    if r.get("customer_limit_days", 0) > 0 and r["id"] in ctx.get("used_limited", []):
        return False
    return True


def group_size(r: dict) -> int:
    if r["type"] in ("percent_off", "fixed_off"):
        return 1
    if r["type"] == "buy_x_get_y":
        return r["buy"]["qty"] + r["get"]["qty"]
    return sum(c["qty"] for c in r["components"])


def value(r: dict, us: list[dict]):
    """Saving of one application of item rule r on exactly these units, or None."""
    t = r["type"]
    if t in ("percent_off", "fixed_off"):
        u = us[0]
        if not match(r["target"], u):
            return None
        return pct(u["price"], bp(r["percent"])) if t == "percent_off" else min(r["amount"], u["price"])
    if t == "buy_x_get_y":
        gbp = bp(r.get("get_percent", 100))
        best = None
        for gets in itertools.combinations(range(len(us)), r["get"]["qty"]):
            ok = all(match(r["get"], us[i]) for i in gets) and all(
                match(r["buy"], us[i]) for i in range(len(us)) if i not in gets)
            if ok:
                s = sum(pct(us[i]["price"], gbp) for i in gets)
                best = s if best is None else min(best, s)  # cheapest free
        return best
    if t == "bundle":
        slots = [c for c in r["components"] for _ in range(c["qty"])]
        for perm in itertools.permutations(range(len(us))):
            if all(match(slots[k], us[perm[k]]) for k in range(len(us))):
                return sum(u["price"] for u in us) - r["price"]
        return None
    raise ValueError(t)


def item_solutions(rules: list[dict], units: list[dict]):
    """Yield (saving, frozenset(groups used), [(rule_id, saving)]) for every valid assignment."""
    item_rules = [r for r in rules if r["type"] not in ORDER_TYPES]
    assigned = [False] * len(units)
    apps: dict[str, int] = {}
    group_rule: dict[str, str] = {}
    out = []

    def rec(save: int, used: list):
        i = next((k for k in range(len(units)) if not assigned[k]), None)
        if i is None:
            out.append((save, frozenset(group_rule), tuple(used)))
            return
        assigned[i] = True
        rec(save, used)  # unit i at full price
        for r in item_rules:
            if r.get("max_applications", 0) and apps.get(r["id"], 0) >= r["max_applications"]:
                continue
            g = r.get("exclusivity_group")
            if g and group_rule.get(g, r["id"]) != r["id"]:
                continue
            rest = [k for k in range(i + 1, len(units)) if not assigned[k]]
            for others in itertools.combinations(rest, group_size(r) - 1):
                s = value(r, [units[i]] + [units[k] for k in others])
                if s is None or s <= 0:
                    continue
                for k in others:
                    assigned[k] = True
                apps[r["id"]] = apps.get(r["id"], 0) + 1
                set_g = g and g not in group_rule
                if set_g:
                    group_rule[g] = r["id"]
                rec(save + s, used + [(r["id"], s)])
                if set_g:
                    del group_rule[g]
                apps[r["id"]] -= 1
                for k in others:
                    assigned[k] = False
        assigned[i] = False

    rec(0, [])
    return out


def best_order(rules: list[dict], subtotal: int, item_save: int, groups_used: frozenset):
    """Lowest total over every valid subset of order rules, given an item solution."""
    order = [r for r in rules if r["type"] in ORDER_TYPES]
    best = subtotal - item_save
    for n in range(1, len(order) + 1):
        for sub in itertools.combinations(order, n):
            gs = [r.get("exclusivity_group") for r in sub if r.get("exclusivity_group")]
            if len(gs) != len(set(gs)) or any(g in groups_used for g in gs):
                continue
            if any(subtotal - item_save < r.get("min_subtotal", 0) for r in sub):
                continue
            if any(r.get("stackable", True) is False for r in sub) and (len(sub) > 1 or item_save > 0):
                continue
            ids = sorted(r["id"] for r in rules)
            seq = sorted(sub, key=lambda r: (-r.get("priority", 0), ids.index(r["id"])))
            run = subtotal - item_save
            for r in seq:
                run -= pct(run, bp(r["percent"])) if r["type"] == "order_percent_off" else min(r["amount"], run)
            best = min(best, run)
    return best


def expand(lines):
    units = []
    for l in lines:
        for _ in range(l["qty"]):
            units.append({"sku": l["sku"], "category": l["category"], "price": l["unit_price"]})
    return units


def price(rule_set: dict, cart: dict) -> dict:
    ctx = {k: cart.get(k) for k in ("branch_id", "customer_id")}
    rules = [r for r in rule_set["rules"] if eligible(r, ctx)]
    units = expand(cart["lines"])
    subtotal = sum(u["price"] for u in units)
    best = subtotal
    for save, groups, _ in item_solutions(rules, units):
        best = min(best, best_order(rules, subtotal, save, groups))
    return {"subtotal": subtotal, "total": best, "greedy_total": greedy(rules, units, subtotal)}


def greedy(rules: list[dict], units: list[dict], subtotal: int) -> int:
    """Take the biggest single application until none fits; then order rules."""
    ids = sorted(r["id"] for r in rules)
    item_rules = [r for r in rules if r["type"] not in ORDER_TYPES]
    free = list(range(len(units)))
    apps: dict[str, int] = {}
    group_rule: dict[str, str] = {}
    save = 0
    while True:
        best = None
        for r in item_rules:
            if r.get("max_applications", 0) and apps.get(r["id"], 0) >= r["max_applications"]:
                continue
            g = r.get("exclusivity_group")
            if g and group_rule.get(g, r["id"]) != r["id"]:
                continue
            for combo in itertools.combinations(free, group_size(r)):
                s = value(r, [units[k] for k in combo])
                if s and s > 0 and (best is None or s > best[0] or (s == best[0] and ids.index(r["id"]) < ids.index(best[1]["id"]))):
                    best = (s, r, combo)
        if best is None:
            break
        s, r, combo = best
        save += s
        free = [k for k in free if k not in combo]
        apps[r["id"]] = apps.get(r["id"], 0) + 1
        if r.get("exclusivity_group"):
            group_rule[r["exclusivity_group"]] = r["id"]
    return best_order(rules, subtotal, save, frozenset(group_rule))

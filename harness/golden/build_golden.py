"""Builds harness/golden/golden.json: 40 carts with hand-computed expected totals.

Every expected total below was worked out by hand (see the `why` text). The
script refuses to write the file unless the independent brute-force oracle
agrees with every hand-computed value, and it checks that at least eight
scenarios are ones where greedy gives the wrong answer.

    python3 harness/golden/build_golden.py
"""
import json
import os
import sys

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
import oracle  # noqa: E402


def L(lid, sku, cat, price, qty=1):
    return {"line_id": lid, "sku": sku, "category": cat, "unit_price": price, "qty": qty}


def pct(rid, sel, p, **kw):
    return {"id": rid, "type": "percent_off", "target": sel, "percent": p, **kw}


def fixed(rid, sel, a, **kw):
    return {"id": rid, "type": "fixed_off", "target": sel, "amount": a, **kw}


def bxgy(rid, buy, bq, get, gq, **kw):
    return {"id": rid, "type": "buy_x_get_y", "buy": {**buy, "qty": bq}, "get": {**get, "qty": gq}, **kw}


def bundle(rid, price, comps, **kw):
    return {"id": rid, "type": "bundle", "price": price, "components": [{**s, "qty": q} for s, q in comps], **kw}


def opct(rid, p, minimum=0, **kw):
    return {"id": rid, "type": "order_percent_off", "percent": p, "min_subtotal": minimum, **kw}


def ofix(rid, a, minimum=0, **kw):
    return {"id": rid, "type": "order_fixed_off", "amount": a, "min_subtotal": minimum, **kw}


SKU = lambda *s: {"skus": list(s)}  # noqa: E731
CAT = lambda *c: {"categories": list(c)}  # noqa: E731
ALL = {"all": True}

shirt2 = L("shirt", "shirt", "apparel", 2000, 2)
cap = L("cap", "cap", "accessories", 1000)
burger, fries, drink, cake = (L("burger", "burger", "mains", 800), L("fries", "fries", "sides", 300),
                              L("drink", "drink", "drinks", 250), L("cake", "cake", "dessert", 600))

S = []  # (name, rules, cart, expected_total, greedy_wrong, why)


def add(name, rules, lines, expected, greedy_wrong=False, why="", **cart):
    S.append({"name": name, "rules": {"rules": rules}, "cart": {"lines": lines, **cart},
              "expected_total": expected, "greedy_wrong": greedy_wrong, "why": why})


add("01_worked_greedy_is_wrong",
    [bxgy("X", SKU("shirt"), 2, SKU("cap"), 1), pct("Y", SKU("shirt"), 40)],
    [shirt2, cap], 3400, True, "Y on both shirts saves 1600; greedy takes X (1000) first and ends at 4000")
add("02_worked_exclusivity_group",
    [pct("P", ALL, 10, exclusivity_group="storewide"), pct("Q", ALL, 15, exclusivity_group="storewide")],
    [L("a", "a", "x", 1000), L("b", "b", "y", 3000, 2)], 5950, False, "Q: 150+450+450=1050 off 7000")
add("03_worked_tie_break",
    [fixed("B", SKU("a"), 100, priority=1), fixed("A", SKU("a"), 100, priority=1),
     fixed("C", SKU("a"), 100, priority=5), fixed("D", SKU("a"), 100, priority=5)],
    [L("a", "a", "x", 1000, 3)], 2700, False, "all equal savings; trace must pick C every time")
add("04_worked_exact_spread",
    [ofix("O", 1000)], [L("l1", "a", "x", 1000), L("l2", "b", "x", 1000), L("l3", "c", "x", 1000)],
    2000, False, "lines get 333/333/334")
add("05_threshold_beats_item_discount",
    [pct("I", SKU("a"), 5), opct("O", 10, 5000)], [L("a", "a", "x", 2000), L("b", "b", "x", 3000)],
    4500, True, "item 5% drops the subtotal to 4900 and loses the 10% order discount")
add("06_non_stackable_order_rule",
    [pct("I", SKU("a"), 25), opct("O", 15, 3000, stackable=False)], [L("a", "a", "x", 2000), L("b", "b", "x", 2000)],
    3400, True, "O alone 600 beats I alone 500; they cannot combine")
add("07_b2g1_cheapest_free",
    [bxgy("B2G1", CAT("apparel"), 2, CAT("apparel"), 1)],
    [L("j", "jeans", "apparel", 4000), L("s", "shirt", "apparel", 2000), L("k", "socks", "apparel", 500)],
    6000, False, "socks are the cheapest unit, so socks are free")
add("08_bundle_dearer_than_items",
    [bundle("MEAL", 1500, [(SKU("burger"), 1), (SKU("fries"), 1)])], [burger, fries], 1100, False,
    "bundle price above item prices never applies")
add("09_bundle_cheaper",
    [bundle("MEAL", 1000, [(SKU("burger"), 1), (SKU("fries"), 1)])], [burger, fries], 1000)
add("10_two_singles_beat_combo",
    [pct("A", SKU("burger"), 30), bundle("B", 800, [(SKU("burger"), 1), (SKU("fries"), 1)]), pct("C", SKU("fries"), 50)],
    [burger, fries], 710, True, "A 240 + C 150 = 390 beats the 300 combo greedy takes")
add("11_two_bundles_beat_big_meal",
    [bundle("MEAL", 1000, [(SKU("burger"), 1), (SKU("fries"), 1), (SKU("drink"), 1)]),
     bundle("COMBO", 900, [(SKU("burger"), 1), (SKU("fries"), 1)]),
     bundle("SWEET", 650, [(SKU("drink"), 1), (SKU("cake"), 1)])],
    [burger, fries, drink, cake], 1550, True, "COMBO 200 + SWEET 200 beat MEAL 350")
add("12_percent_beats_b2g1",
    [bxgy("B2G1", CAT("drinks"), 2, CAT("drinks"), 1), pct("D40", CAT("drinks"), 40)],
    [L("d", "drink", "drinks", 250, 3)], 450, True, "3 x 100 beats one free drink (250)")
add("13_exclusive_group_wide_rule_wins",
    [pct("P", SKU("jeans"), 50, exclusivity_group="g"), pct("Q", CAT("apparel"), 20, exclusivity_group="g")],
    [L("j", "jeans", "apparel", 4000), L("s", "shirt", "apparel", 2000, 4)], 9600, True,
    "Q saves 800+1600; greedy locks the group with P (2000)")
add("14_max_applications",
    [pct("M", ALL, 50, max_applications=1)], [L("a", "a", "x", 1000), L("b", "b", "x", 3000)], 2500, False,
    "one application, on the dearer unit")
add("15_fixed_off_capped_at_price",
    [fixed("F", SKU("socks"), 500)], [L("k", "socks", "apparel", 300, 2), L("s", "shirt", "apparel", 2000)], 2000)
add("16_percent_rounds_half_up",
    [pct("P", ALL, 15)], [L("a", "a", "x", 333, 3)], 849, False, "49.95 rounds to 50 per unit")
add("17_two_order_rules_stack_by_priority",
    [opct("O1", 10, 1000, priority=2), ofix("O2", 200, 1000, priority=1)], [L("a", "a", "x", 5000)], 4300, False,
    "O1 first (priority 2): 5000-500=4500, then -200")
add("18_order_rules_same_group",
    [opct("O1", 10, 1000, exclusivity_group="g"), ofix("O2", 600, 1000, exclusivity_group="g")],
    [L("a", "a", "x", 5000)], 4400)
add("19_order_threshold_not_met", [opct("O", 10, 10000)], [L("a", "a", "x", 5000)], 5000)
add("20_expired_rule",
    [pct("OLD", ALL, 50, active_to="2020-01-01T00:00:00Z")], [L("a", "a", "x", 1000)], 1000)
add("21_branch_filter",
    [pct("B4", ALL, 10, branches=["4"])], [L("a", "a", "x", 2000)], 2000, branch_id="9")
add("22_customer_offer_needs_customer",
    [fixed("ONCE", SKU("coffee"), 300, customer_limit_days=30, max_applications=1)],
    [L("c", "coffee", "drinks", 350, 2)], 700)
add("23_bogo_half_price_cheapest",
    [bxgy("B1G1", SKU("shirt", "tee"), 1, SKU("shirt", "tee"), 1, get_percent=50)],
    [L("s", "shirt", "apparel", 2000), L("t", "tee", "apparel", 1000)], 2500, False, "cheaper unit at 50%")
add("24_b2g1_two_groups",
    [bxgy("B2G1", CAT("apparel"), 2, CAT("apparel"), 1)],
    [L("j", "jeans", "apparel", 4000, 2), L("s", "shirt", "apparel", 2000, 2), L("k", "socks", "apparel", 500, 2)],
    10500, False, "{J,J,S} frees 2000, {S,k,k} frees 500")
add("25_bundle_with_qty_component",
    [bundle("PIZZA2", 2500, [(SKU("pizza"), 2), (SKU("drink"), 1)])],
    [L("p", "pizza", "mains", 1200, 2), L("d", "drink", "drinks", 250, 2)], 2750)
add("26_two_percents_beat_pair_bundle",
    [bundle("PAIR", 1500, [(SKU("a"), 1), (SKU("b"), 1)]), pct("PA", SKU("a"), 30), pct("PB", SKU("b"), 30)],
    [L("a", "a", "x", 1000), L("b", "b", "x", 1000)], 1400, True)
add("27_order_fixed_beats_item_percent",
    [pct("I", SKU("shirt"), 20), ofix("O", 1000, 4000)], [shirt2], 3000, True,
    "item 20% (800) drops below 4000 and loses 1000 off")
add("28_bundle_pairs",
    [bundle("ANY2", 1000, [(CAT("dessert"), 2)]), pct("C30", SKU("cake"), 30)],
    [L("c", "cake", "dessert", 1200, 2), L("p", "pie", "dessert", 700, 2)], 2000)
add("29_zero_price_line", [pct("P", ALL, 10)], [L("a", "a", "x", 0), L("b", "b", "x", 1000)], 900)
add("30_quantity_nine", [pct("P", SKU("socks"), 10)], [L("k", "socks", "apparel", 500, 9)], 4050)
add("31_no_matching_rules", [pct("P", SKU("zzz"), 10)], [L("a", "a", "x", 1234)], 1234)
add("32_fixed_beats_percent_per_unit",
    [pct("P", SKU("a"), 10), fixed("F", SKU("a"), 300)], [L("a", "a", "x", 2000, 2)], 3400)
add("33_b2g1_any_three_of_four",
    [bxgy("B2G1", ALL, 2, ALL, 1)],
    [L("a", "a", "x", 1000), L("b", "b", "x", 900), L("c", "c", "x", 800), L("d", "d", "x", 100)], 2000)
add("34_order_percent_rounding", [opct("O", 15)], [L("a", "a", "x", 999)], 849)
add("35_item_then_order_spread",
    [pct("I", SKU("a"), 10), ofix("O", 500)], [L("a", "a", "x", 1000), L("b", "b", "x", 2000)], 2400)
add("36_item_beats_non_stackable_order",
    [pct("I", SKU("a"), 50), opct("O", 10, stackable=False)], [L("a", "a", "x", 2000), L("b", "b", "x", 1000)], 2000)
add("37_item_and_order_share_group",
    [pct("I", SKU("a"), 20, exclusivity_group="g"), opct("O", 10, exclusivity_group="g")],
    [L("a", "a", "x", 3000), L("b", "b", "x", 2000)], 4400)
add("38_get_item_dearer_than_buy",
    [bxgy("DRINKS_BURGER", CAT("drinks"), 2, SKU("burger"), 1)], [L("d", "drink", "drinks", 250, 2), burger], 500,
    False, "drinks cannot be the free unit, so the burger is")
add("39_fixed_max_two",
    [fixed("F", ALL, 300, max_applications=2)],
    [L("a", "a", "x", 1000), L("b", "b", "x", 200), L("c", "c", "x", 5000)], 5600)
add("40_two_decimal_percents",
    [pct("P1", SKU("a"), "12.5"), pct("P2", SKU("b"), "33.33")], [L("a", "a", "x", 1000), L("b", "b", "x", 300)], 1075)


def main():
    assert len(S) == 40, len(S)
    bad = 0
    for s in S:
        o = oracle.price(s["rules"], s["cart"])
        gw = o["greedy_total"] > o["total"]
        if o["total"] != s["expected_total"] or gw != s["greedy_wrong"]:
            bad += 1
            print(f"MISMATCH {s['name']}: hand={s['expected_total']} oracle={o['total']} "
                  f"greedy={o['greedy_total']} flagged_greedy_wrong={s['greedy_wrong']}")
        s["greedy_total"] = o["greedy_total"]
    n_gw = sum(s["greedy_wrong"] for s in S)
    print(f"{len(S)} scenarios, {n_gw} where greedy is wrong, {bad} mismatches")
    if bad or n_gw < 8:
        sys.exit(1)
    out = os.path.join(os.path.dirname(__file__), "golden.json")
    with open(out, "w") as f:
        json.dump(S, f, indent=1)
    print("wrote", out)


if __name__ == "__main__":
    main()

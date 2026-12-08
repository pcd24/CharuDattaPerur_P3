"""Golden pack: 40 carts with oracle-verified expected totals.

For each scenario: store its rule set as a draft version, price the cart
pinned to that version (alternating replicas), and check the total, the
integer exactness of every line, and that replay matches. Then price the
tie-break cart 1,000 times across both replicas and require identical traces.
"""
import json
import os
import sys

from common import REPLICAS, Report, call, create_ruleset, money_adds_up

GOLDEN = os.path.join(os.path.dirname(os.path.abspath(__file__)), "golden", "golden.json")


def main():
    scenarios = json.load(open(GOLDEN))
    rep = Report("golden pack (40 carts)")
    beat_greedy = 0
    for i, s in enumerate(scenarios):
        base = REPLICAS[i % len(REPLICAS)]
        v = create_ruleset(base, s["rules"])
        st, q = call("POST", base + "/quotes", {**s["cart"], "rule_set_version": v})
        if st != 201:
            rep.check(False, f"{s['name']}: quote failed {st} {q}")
            continue
        rep.check(q["total"] == s["expected_total"], f"{s['name']}: total {q['total']} != expected {s['expected_total']}")
        rep.check(q["trace"]["version"] == v and q["rule_set_version"] == v, f"{s['name']}: version not recorded")
        rep.check(q["trace"]["search"]["optimal"] is True, f"{s['name']}: search not proven optimal")
        for p in money_adds_up(q):
            rep.check(False, f"{s['name']}: {p}")
        other = REPLICAS[(i + 1) % len(REPLICAS)]
        st, r = call("GET", f"{other}/quotes/{q['quote_id']}/replay")
        rep.check(st == 200 and r["match"], f"{s['name']}: replay mismatch {r}")
        if s["greedy_wrong"]:
            beat_greedy += q["total"] < s["greedy_total"]
        print(f"  {s['name']:<42} total={q['total']:>6} expected={s['expected_total']:>6} "
              f"greedy={s['greedy_total']:>6}{'  <- greedy wrong' if s['greedy_wrong'] else ''}")
    rep.check(beat_greedy == sum(s["greedy_wrong"] for s in scenarios), "engine must beat greedy on every greedy-wrong cart")
    ok = rep.done()

    det = Report("determinism (tie-break cart x1000, both replicas)")
    tie = next(s for s in scenarios if s["name"] == "03_worked_tie_break")
    v = create_ruleset(REPLICAS[0], tie["rules"])
    seen = set()
    for k in range(1000):
        st, q = call("POST", REPLICAS[k % len(REPLICAS)] + "/quotes", {**tie["cart"], "rule_set_version": v})
        seen.add((q["total"], q["trace_hash"], json.dumps(q["trace"], sort_keys=True)))
    det.check(len(seen) == 1, f"{len(seen)} distinct (total, trace) results over 1000 runs")
    trace = json.loads(next(iter(seen))[2])
    det.check(trace["applied"][0]["rule"] == "C", f"tie-break must pick C (higher priority, lower id): {trace['applied']}")
    ok = det.done() and ok
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()

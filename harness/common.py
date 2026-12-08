"""Small HTTP helpers shared by the harness scripts (standard library only)."""
import json
import os
import time
import urllib.error
import urllib.request

LB = os.environ.get("LB_URL", "http://localhost:8080")
REPLICAS = os.environ.get("REPLICA_URLS", "http://localhost:8081,http://localhost:8082").split(",")
OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "out")
os.makedirs(OUT, exist_ok=True)


def call(method, url, body=None, headers=None, timeout=60):
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method, headers={"Content-Type": "application/json", **(headers or {})})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, json.loads(r.read() or b"null")
    except urllib.error.HTTPError as e:
        raw = e.read()
        try:
            return e.code, json.loads(raw)
        except ValueError:
            return e.code, {"raw": raw.decode(errors="replace")}


def wait_ready(urls, timeout=120):
    deadline = time.time() + timeout
    for u in urls:
        while True:
            try:
                s, _ = call("GET", u + "/healthz", timeout=2)
                if s == 200:
                    break
            except OSError:
                pass
            if time.time() > deadline:
                raise SystemExit(f"{u} not healthy after {timeout}s")
            time.sleep(1)


def create_ruleset(base, rule_set):
    s, b = call("POST", base + "/rulesets", rule_set)
    if s != 201:
        raise SystemExit(f"create rule set failed: {s} {b}")
    return b["version"]


def publish(base, version):
    s, b = call("POST", f"{base}/rulesets/{version}/publish")
    if s != 200:
        raise SystemExit(f"publish failed: {s} {b}")
    return b


def money_adds_up(q):
    """Integer exactness of one priced cart; returns a list of problems."""
    probs = []
    tot_disc = tot_net = 0
    for l in q["lines"]:
        alloc = sum(a["amount"] for a in l.get("allocations") or [])
        if alloc != l["discount"] or l["item_discount"] + l["order_discount"] != l["discount"]:
            probs.append(f"line {l['line_id']} allocations do not add up")
        if l["gross"] - l["discount"] != l["net"] or l["net"] < 0:
            probs.append(f"line {l['line_id']} net wrong")
        tot_disc += l["discount"]
        tot_net += l["net"]
    applied = sum(a["saving"] for a in q["trace"]["applied"])
    if tot_disc != q["total_discount"] or applied != q["total_discount"]:
        probs.append(f"discount mismatch lines={tot_disc} applied={applied} total={q['total_discount']}")
    if tot_net != q["total"] or q["subtotal"] - q["total_discount"] != q["total"]:
        probs.append("total mismatch")
    return probs


class Report:
    def __init__(self, name):
        self.name, self.ok, self.fail = name, 0, []

    def check(self, cond, msg):
        if cond:
            self.ok += 1
        else:
            self.fail.append(msg)
            print("  FAIL:", msg)

    def done(self):
        status = "PASS" if not self.fail else "FAIL"
        print(f"[{status}] {self.name}: {self.ok} checks passed, {len(self.fail)} failed")
        return not self.fail

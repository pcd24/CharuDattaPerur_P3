// Command loadgen is the harness load script.
//
// It publishes rule set A (500 rules), drives an open-loop load of 30-line
// carts at a fixed rate across both replicas, publishes rule set B half-way
// through, and checks:
//   - p95 latency of POST /quotes is under the budget (default 50 ms);
//   - no quote mixes rules from two versions (rule IDs carry the version tag);
//   - every quote that started after publish returned was priced with B;
//   - every quote's money adds up exactly in integer minor units;
//   - 200 quotes priced under A replay to the same total and trace after B
//     went live.
//
// Usage: go run . -targets http://localhost:8081,http://localhost:8082
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type line struct {
	LineID       string `json:"line_id"`
	Gross        int64  `json:"gross"`
	ItemDiscount int64  `json:"item_discount"`
	OrderDisc    int64  `json:"order_discount"`
	Discount     int64  `json:"discount"`
	Net          int64  `json:"net"`
	Allocations  []struct {
		Rule   string `json:"rule"`
		Amount int64  `json:"amount"`
	} `json:"allocations"`
}

type quote struct {
	QuoteID       string `json:"quote_id"`
	Version       int64  `json:"rule_set_version"`
	Subtotal      int64  `json:"subtotal"`
	TotalDiscount int64  `json:"total_discount"`
	Total         int64  `json:"total"`
	Lines         []line `json:"lines"`
	Trace         struct {
		Version int64 `json:"version"`
		Applied []struct {
			Rule   string `json:"rule"`
			Saving int64  `json:"saving"`
		} `json:"applied"`
		Rejected []struct {
			Rule string `json:"rule"`
		} `json:"rejected"`
		Search struct {
			Optimal bool `json:"optimal"`
		} `json:"search"`
	} `json:"trace"`
}

type sample struct {
	start, end time.Time
	status     int
	q          *quote
	serverUs   int64
	err        string
}

var client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 512, MaxIdleConns: 1024}}

func do(method, url string, body []byte, out any) (int, error) {
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, err
		}
	} else if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%s", b)
	}
	return resp.StatusCode, nil
}

func must(err error, what string) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL %s: %v\n", what, err)
		os.Exit(2)
	}
}

func pct(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	return d[min(len(d)-1, int(float64(len(d))*p))]
}

func moneyOK(q *quote) bool {
	var disc, net, applied int64
	for _, l := range q.Lines {
		var a int64
		for _, x := range l.Allocations {
			a += x.Amount
		}
		if a != l.Discount || l.ItemDiscount+l.OrderDisc != l.Discount || l.Gross-l.Discount != l.Net || l.Net < 0 {
			return false
		}
		disc += l.Discount
		net += l.Net
	}
	for _, a := range q.Trace.Applied {
		applied += a.Saving
	}
	return disc == q.TotalDiscount && applied == disc && net == q.Total && q.Subtotal-disc == q.Total
}

func main() {
	targets := flag.String("targets", envOr("REPLICA_URLS", "http://localhost:8081,http://localhost:8082"), "comma-separated replica URLs")
	rps := flag.Int("rps", 200, "requests per second")
	dur := flag.Duration("duration", 60*time.Second, "load duration")
	dir := flag.String("data", "out", "directory with rules_A.json, rules_B.json, carts.json")
	publishAt := flag.Float64("publish-at", 0.5, "fraction of the run at which rule set B is published")
	replays := flag.Int("replays", 200, "old quotes to replay")
	budget := flag.Duration("p95-budget", 50*time.Millisecond, "p95 latency budget")
	flag.Parse()
	urls := strings.Split(*targets, ",")

	read := func(name string) []byte {
		b, err := os.ReadFile(*dir + "/" + name)
		must(err, "read "+name)
		return b
	}
	var created struct {
		Version int64 `json:"version"`
	}
	_, err := do("POST", urls[0]+"/rulesets", read("rules_A.json"), &created)
	must(err, "create A")
	vA := created.Version
	_, err = do("POST", urls[0]+"/rulesets", read("rules_B.json"), &created)
	must(err, "create B")
	vB := created.Version
	var pub struct {
		All bool `json:"all_replicas_loaded"`
	}
	_, err = do("POST", fmt.Sprintf("%s/rulesets/%d/publish", urls[0], vA), nil, &pub)
	must(err, "publish A")
	fmt.Printf("rule set A = v%d (active, all replicas loaded: %v), rule set B = v%d (draft)\n", vA, pub.All, vB)

	var carts []json.RawMessage
	must(json.Unmarshal(read("carts.json"), &carts), "parse carts")
	tag := map[int64]string{vA: "A-", vB: "B-"}

	// Warm-up: a few requests per replica so connections and caches exist.
	for i := 0; i < 20; i++ {
		do("POST", urls[i%len(urls)]+"/quotes", carts[i%len(carts)], nil) //nolint:errcheck
	}

	total := int(float64(*rps) * dur.Seconds())
	samples := make([]sample, total)
	var publishDone atomic.Int64 // unix nanos when publish B returned
	var wg sync.WaitGroup
	interval := time.Second / time.Duration(*rps)
	begin := time.Now()
	publishIdx := int(float64(total) * *publishAt)
	fmt.Printf("load: %d requests at %d rps over %s across %d replicas; publish B at request %d\n", total, *rps, *dur, len(urls), publishIdx)
	for i := 0; i < total; i++ {
		if d := time.Until(begin.Add(time.Duration(i) * interval)); d > 0 {
			time.Sleep(d)
		}
		if i == publishIdx {
			go func() {
				var pr struct {
					All bool `json:"all_replicas_loaded"`
				}
				st := time.Now()
				_, err := do("POST", fmt.Sprintf("%s/rulesets/%d/publish", urls[0], vB), nil, &pr)
				must(err, "publish B")
				publishDone.Store(time.Now().UnixNano())
				fmt.Printf("published B mid-load in %s (all replicas loaded: %v)\n", time.Since(st).Round(time.Millisecond), pr.All)
			}()
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := &samples[i]
			url := urls[i%len(urls)] + "/quotes"
			req, _ := http.NewRequest("POST", url, bytes.NewReader(carts[i%len(carts)]))
			req.Header.Set("Content-Type", "application/json")
			s.start = time.Now()
			resp, err := client.Do(req)
			if err != nil {
				s.end, s.err = time.Now(), err.Error()
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			s.end, s.status = time.Now(), resp.StatusCode
			fmt.Sscan(resp.Header.Get("X-Quote-Micros"), &s.serverUs)
			if resp.StatusCode == 201 {
				var q quote
				if err := json.Unmarshal(b, &q); err == nil {
					s.q = &q
				}
			} else {
				s.err = string(b)
			}
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(begin)

	var lat, srv []time.Duration
	errs, mixed, stale, badMoney, notOptimal := 0, 0, 0, 0, 0
	perVersion := map[int64]int{}
	var oldQuotes []string
	pubAt := time.Unix(0, publishDone.Load())
	for _, s := range samples {
		if s.q == nil {
			errs++
			if errs <= 3 {
				fmt.Println("  error:", s.status, s.err)
			}
			continue
		}
		lat = append(lat, s.end.Sub(s.start))
		srv = append(srv, time.Duration(s.serverUs)*time.Microsecond)
		q := s.q
		perVersion[q.Version]++
		want, ok := tag[q.Version]
		if !ok || q.Trace.Version != q.Version {
			mixed++
		}
		for _, a := range q.Trace.Applied {
			if !strings.HasPrefix(a.Rule, want) {
				mixed++
			}
		}
		for _, r := range q.Trace.Rejected {
			if !strings.HasPrefix(r.Rule, want) {
				mixed++
			}
		}
		if publishDone.Load() > 0 && s.start.After(pubAt) && q.Version != vB {
			stale++
		}
		if !moneyOK(q) {
			badMoney++
		}
		if !q.Trace.Search.Optimal {
			notOptimal++
		}
		if q.Version == vA {
			oldQuotes = append(oldQuotes, q.QuoteID)
		}
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	sort.Slice(srv, func(i, j int) bool { return srv[i] < srv[j] })

	// Replay 200 quotes priced under A, now that B is live.
	step := max(1, len(oldQuotes)/max(1, *replays))
	var picked []string
	for i := 0; i < len(oldQuotes) && len(picked) < *replays; i += step {
		picked = append(picked, oldQuotes[i])
	}
	var replayOK, replayBad atomic.Int64
	var rw sync.WaitGroup
	sem := make(chan struct{}, 20)
	for i, id := range picked {
		rw.Add(1)
		sem <- struct{}{}
		go func(i int, id string) {
			defer rw.Done()
			defer func() { <-sem }()
			var r struct {
				Match   bool  `json:"match"`
				Version int64 `json:"rule_set_version"`
			}
			_, err := do("GET", fmt.Sprintf("%s/quotes/%s/replay", urls[i%len(urls)], id), nil, &r)
			if err == nil && r.Match && r.Version == vA {
				replayOK.Add(1)
			} else {
				replayBad.Add(1)
			}
		}(i, id)
	}
	rw.Wait()

	p95 := pct(lat, 0.95)
	fmt.Printf("\nrequests: %d in %s (%.1f rps achieved), errors: %d\n", total, elapsed.Round(time.Millisecond), float64(total)/elapsed.Seconds(), errs)
	fmt.Printf("client latency  p50=%s p95=%s p99=%s max=%s\n", pct(lat, .5).Round(10*time.Microsecond), p95.Round(10*time.Microsecond), pct(lat, .99).Round(10*time.Microsecond), pct(lat, 1).Round(10*time.Microsecond))
	fmt.Printf("server pricing  p50=%s p95=%s p99=%s (X-Quote-Micros: rule eval + quote insert)\n", pct(srv, .5), pct(srv, .95), pct(srv, .99))
	fmt.Printf("quotes per version: %v; search bounded (not proven optimal): %d\n", perVersion, notOptimal)
	fmt.Printf("version mixing: %d, stale-after-publish: %d, money errors: %d\n", mixed, stale, badMoney)
	fmt.Printf("replay of old v%d quotes after v%d went live: %d match, %d mismatch\n", vA, vB, replayOK.Load(), replayBad.Load())

	failed := false
	check := func(ok bool, msg string) {
		status := "PASS"
		if !ok {
			status, failed = "FAIL", true
		}
		fmt.Printf("[%s] %s\n", status, msg)
	}
	check(errs == 0, "no request errors")
	check(p95 < *budget, fmt.Sprintf("p95 %s < %s", p95.Round(10*time.Microsecond), *budget))
	check(mixed == 0, "no quote mixes rules from two versions")
	check(stale == 0, "every quote started after publish returned used the new version")
	check(badMoney == 0, "line discounts add up exactly to the total discount on every quote")
	check(int(replayOK.Load()) == len(picked) && len(picked) >= min(*replays, len(oldQuotes)), fmt.Sprintf("%d old quotes replay identically", len(picked)))
	if failed {
		os.Exit(1)
	}
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

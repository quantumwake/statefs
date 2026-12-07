// Command cluster-loadgen writes through a DEPLOYED statefs cluster the way
// a real client would, so you can watch the console's group stats move:
//
//  1. resolve each namespace via the directory (placement pins it to a
//     group — the CLIENT never chooses the group),
//  2. write batches to the pinned group's primary,
//  3. follow 307 redirects / re-resolve when leadership moves.
//
// Built for the kind deployment: *.statefs.localhost hostnames are dialed
// through the local ingress (127.0.0.1:80) automatically, so it runs from
// your machine with no /etc/hosts edits.
//
//	go run ./cluster-loadgen                     # 20 namespaces, 50 rows/s, forever
//	go run ./cluster-loadgen -namespaces 200 -rate 500 -run 2m
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	directoryURL = flag.String("directory", "http://directory.statefs.localhost", "directory URL")
	ingress      = flag.String("ingress", "127.0.0.1:80", "address that serves *.<domain> hostnames")
	domain       = flag.String("domain", "statefs.localhost", "ingress hostname suffix")
	namespaces   = flag.Int("namespaces", 20, "how many namespaces to write into")
	rate         = flag.Int("rate", 50, "rows per second (total, spread over namespaces)")
	runFor       = flag.Duration("run", 0, "how long to run (0 = until ctrl-c)")
	nsPrefix     = flag.String("ns-prefix", "load", "namespace name prefix (<prefix>-NNN)")
	syncPct      = flag.Int("sync-pct", 0, "percent of appends requesting sync (replica-confirmed) durability, 0-100 (RFC-0005 §11)")
)

// client dials every *.<domain> host through the local ingress — the
// hostnames stay meaningful (ingress routes by Host header) while the
// TCP connection goes to 127.0.0.1.
func client() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if host, _, err := net.SplitHostPort(addr); err == nil && strings.HasSuffix(host, *domain) {
					return dialer.DialContext(ctx, network, *ingress)
				}

				return dialer.DialContext(ctx, network, addr)
			},
		},
	}
}

// Realistic event rows: mixed scalar types, a JSON list and a nested
// JSON object per row — so exports, loads, clones and the console see
// data shaped like an application's, not a bare sequence counter.
var (
	eventNames = []string{"login", "view", "click", "purchase", "refund", "logout", "error"}
	regions    = []string{"us-east", "us-west", "eu-central", "ap-south"}
	devices    = []string{"ios", "android", "web", "cli"}
	tagPool    = []string{"beta", "vip", "trial", "internal", "ab-test", "mobile", "retry"}
	messages   = []string{
		"checkout completed",
		"page render slow",
		"cart abandoned after coupon rejection",
		"session resumed from push notification",
		"payment provider timeout, retried",
		"search returned no results",
	}
)

// makeEvent builds one synthetic application event.
func makeEvent() map[string]any {
	event := eventNames[rand.Intn(len(eventNames))]

	// The spine every row has.
	rec := map[string]any{
		"seq":     time.Now().UnixNano(), // unique, ordered
		"event":   event,
		"region":  regions[rand.Intn(len(regions))],
		"success": rand.Intn(10) > 0, // ~90% true
	}

	// ~95% of rows carry a user; the rest are anonymous.
	if rand.Intn(20) > 0 {
		rec["user_id"] = fmt.Sprintf("user-%04d", rand.Intn(5000))
	}

	// Money fields only on money events.
	if event == "purchase" || event == "refund" {
		rec["amount"] = math.Round(rand.Float64()*50000) / 100 // 0.00 .. 500.00
		rec["quantity"] = int64(1 + rand.Intn(12))
	}

	// Errors carry a code; everything else sometimes carries latency.
	if event == "error" {
		rec["error_code"] = int64(500 + rand.Intn(12))
	} else if rand.Intn(10) < 7 {
		rec["latency"] = math.Round(rand.Float64()*8000) / 10 // ms, 1dp
	}

	// A message on ~40% of rows.
	if rand.Intn(10) < 4 {
		rec["message"] = messages[rand.Intn(len(messages))]
	}

	// Tags on ~half the rows (JSON list column).
	if rand.Intn(2) == 0 {
		tags := make([]string, 1+rand.Intn(3))
		for i := range tags {
			tags[i] = tagPool[rand.Intn(len(tagPool))]
		}

		rec["tags"] = tags
	}

	// Device metadata on ~80% (nested JSON object column).
	if rand.Intn(10) < 8 {
		rec["meta"] = map[string]any{
			"device":  devices[rand.Intn(len(devices))],
			"os_ver":  fmt.Sprintf("%d.%d", 10+rand.Intn(8), rand.Intn(10)),
			"session": rand.Int63n(1 << 40),
		}
	}

	return rec
}

// target is one namespace's routing answer: which group owns it and where
// its leader currently answers.
type target struct {
	group     string
	leaderURL string
}

func main() {
	flag.Parse()
	if strings.HasPrefix(*nsPrefix, "-") || *nsPrefix == "" {
		fmt.Fprintf(os.Stderr, "invalid -ns-prefix %q (a flag-like prefix once created --help-* namespaces)\n", *nsPrefix)
		os.Exit(2)
	}

	hc := client()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if *runFor > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *runFor)
		defer cancel()
	}

	// 1. Resolve every namespace once — placement pins each to a group.
	targets := make([]target, *namespaces)
	nsName := func(i int) string { return fmt.Sprintf("%s-%03d", *nsPrefix, i) }
	for i := range targets {
		t, err := resolve(ctx, hc, nsName(i))
		if err != nil {
			fmt.Fprintf(os.Stderr, "resolve %s: %v\n", nsName(i), err)
			os.Exit(1)
		}

		targets[i] = t
	}

	byGroup := map[string]int{}
	for _, t := range targets {
		byGroup[t.group]++
	}

	fmt.Printf("resolved %d namespaces across %d group(s): %v\n", len(targets), len(byGroup), byGroup)
	fmt.Println("writing… watch the console update. ctrl-c to stop.")

	if *syncPct < 0 || *syncPct > 100 {
		fmt.Fprintf(os.Stderr, "invalid -sync-pct %d (0-100)\n", *syncPct)
		os.Exit(2)
	}
	if *syncPct > 0 {
		fmt.Printf("sync durability on %d%% of appends (202 = leader-durable, quorum unconfirmed)\n", *syncPct)
	}

	// 2. Write loop: batches spread round-robin over the namespaces.
	var mu sync.Mutex
	acked := map[string]int64{} // group -> rows acked
	var syncAcked, syncUnconfirmed int64

	perTick := max(1, *rate/10)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	report := time.NewTicker(1 * time.Second)
	defer report.Stop()

	next := 0
	for {
		select {
		case <-ctx.Done():
			fmt.Println("\ndone.")
			return

		case <-report.C:
			mu.Lock()
			groups := make([]string, 0, len(acked))
			for g := range acked {
				groups = append(groups, g)
			}

			sort.Strings(groups)
			line := make([]string, 0, len(groups))
			for _, g := range groups {
				line = append(line, fmt.Sprintf("%s=%d", g, acked[g]))
			}

			syncNote := ""
			if *syncPct > 0 {
				syncNote = fmt.Sprintf("  sync=%d unconfirmed=%d", syncAcked, syncUnconfirmed)
			}

			mu.Unlock()
			fmt.Printf("\racked rows  %s%s   ", strings.Join(line, "  "), syncNote)

		case <-tick.C:
			t := &targets[next%len(targets)]
			ns := nsName(next % len(targets))
			next++

			rows := make([]map[string]any, perTick)
			for j := range rows {
				rows[j] = makeEvent()
			}

			// Deterministic sync spread: -sync-pct percent of the ticks.
			wantSync := *syncPct > 0 && next%100 < *syncPct

			n, moved, unconfirmed := write(ctx, hc, t, ns, rows, wantSync)
			if moved {
				// Leadership moved: re-resolve and retry once next tick.
				if nt, err := resolve(ctx, hc, ns); err == nil {
					*t = nt
				}
			}

			if n > 0 || unconfirmed {
				mu.Lock()
				acked[t.group] += int64(n)
				if wantSync && n > 0 {
					syncAcked += int64(n)
				}
				if unconfirmed {
					syncUnconfirmed += int64(len(rows))
				}
				mu.Unlock()
			}
		}
	}
}

// resolve asks the directory for a namespace's group + current leader.
func resolve(ctx context.Context, hc *http.Client, ns string) (target, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		*directoryURL+"/api/v1/cluster/resolve/"+ns, nil)
	resp, err := hc.Do(req)
	if err != nil {
		return target{}, err
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return target{}, fmt.Errorf("resolve %s: HTTP %d", ns, resp.StatusCode)
	}

	var out struct {
		NodeID  string `json:"node_id"`
		Primary struct {
			BaseURL string `json:"base_url"`
		} `json:"primary"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return target{}, err
	}

	if out.Primary.BaseURL == "" {
		return target{}, fmt.Errorf("resolve %s: group %s has no live leader yet", ns, out.NodeID)
	}

	return target{group: out.NodeID, leaderURL: out.Primary.BaseURL}, nil
}

// write posts one batch to the target's leader. Returns rows acked, whether
// leadership moved (307/503 — caller re-resolves), and whether a sync append
// came back 202 (leader-durable, replica quorum unconfirmed in time —
// RFC-0005 §11's honest partial ack; the rows exist and are replicating).
func write(ctx context.Context, hc *http.Client, t *target, ns string, rows []map[string]any, sync bool) (int, bool, bool) {
	body, _ := json.Marshal(rows)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		t.leaderURL+"/api/v1/state/"+ns, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if sync {
		req.Header.Set("X-Durability", "sync")
	}

	resp, err := hc.Do(req)
	if err != nil {
		return 0, true, false // unreachable leader: treat as moved, re-resolve
	}

	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return len(rows), false, false
	case http.StatusAccepted:
		return 0, false, true
	case http.StatusTemporaryRedirect, http.StatusServiceUnavailable:
		return 0, true, false
	default:
		return 0, false, false
	}
}

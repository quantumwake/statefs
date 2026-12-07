package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// readTarget is a group with a leader and three replicas at different
// positions, one of them suspect.
func readTarget() Target {
	return Target{
		Namespace: "ns", NodeID: "g", BaseURL: "http://group", Primary: "http://leader",
		Replicas: []Replica{
			{BaseURL: "http://r-ahead", Position: 90},
			{BaseURL: "http://r-suspect", Position: 95, Suspect: true},
			{BaseURL: "http://r-behind", Position: 40},
		},
	}
}

// picks counts which URL ReadURLFor answers over many draws.
func picks(t Target, mode ReadMode, atLeast int64, draws int) map[string]int {
	out := map[string]int{}
	for range draws {
		out[t.ReadURLFor(mode, atLeast)]++
	}

	return out
}

// Primary-only (and anything unrecognised, and the zero value) reads the
// leader, exactly as ReadURL always has.
func TestReadURLFor_PrimaryOnlyIsTheLeader(t *testing.T) {
	for _, mode := range []ReadMode{ReadPrimaryOnly, "", "nonsense"} {
		if got := picks(readTarget(), mode, 0, 200); len(got) != 1 || got["http://leader"] != 200 {
			t.Fatalf("mode %q reads only the leader: %v", mode, got)
		}
	}
}

// Replica-first spreads over every eligible replica at random, never the
// leader while a replica qualifies, never a suspect one.
func TestReadURLFor_ReplicaFirstSpreadsOverEligibleReplicas(t *testing.T) {
	got := picks(readTarget(), ReadReplicaFirst, 0, 2000)
	if got["http://leader"] != 0 || got["http://r-suspect"] != 0 {
		t.Fatalf("neither the leader nor a suspect replica while a live one qualifies: %v", got)
	}

	// Both live replicas are chosen, roughly evenly: random, not "first".
	for _, url := range []string{"http://r-ahead", "http://r-behind"} {
		if got[url] < 800 {
			t.Fatalf("%s chosen %d of 2000 times; want about half: %v", url, got[url], got)
		}
	}
}

// A position bound narrows the choice: a replica short of it is not
// eligible.
func TestReadURLFor_AtLeastExcludesReplicasBehind(t *testing.T) {
	got := picks(readTarget(), ReadReplicaFirst, 50, 500)
	if len(got) != 1 || got["http://r-ahead"] != 500 {
		t.Fatalf("only the replica at or past 50: %v", got)
	}
}

// With no replica at the bound, replica-first falls back to the leader.
func TestReadURLFor_ReplicaFirstFallsBackToTheLeader(t *testing.T) {
	got := picks(readTarget(), ReadReplicaFirst, 1000, 200)
	if len(got) != 1 || got["http://leader"] != 200 {
		t.Fatalf("no replica at 1000, so the leader: %v", got)
	}

	noReplicas := readTarget()
	noReplicas.Replicas = nil
	if got := noReplicas.ReadURLFor(ReadReplicaFirst, 0); got != "http://leader" {
		t.Fatalf("no replicas at all, so the leader: %q", got)
	}
}

// Any counts the leader as one more eligible member.
func TestReadURLFor_AnyIncludesTheLeader(t *testing.T) {
	got := picks(readTarget(), ReadAny, 0, 3000)
	for _, url := range []string{"http://leader", "http://r-ahead", "http://r-behind"} {
		if got[url] < 700 {
			t.Fatalf("%s chosen %d of 3000 times; want about a third: %v", url, got[url], got)
		}
	}

	if got["http://r-suspect"] != 0 {
		t.Fatalf("a suspect replica is never chosen: %v", got)
	}
}

// It never answers "": leaderless and replica-less falls back to the group
// URL, as ReadURL does.
func TestReadURLFor_NeverEmpty(t *testing.T) {
	bare := Target{BaseURL: "http://group"}
	for _, mode := range []ReadMode{ReadPrimaryOnly, ReadReplicaFirst, ReadAny} {
		if got := bare.ReadURLFor(mode, 0); got != "http://group" {
			t.Fatalf("mode %q with nothing else known answers the group URL: %q", mode, got)
		}
	}
}

// Route decodes the directory's replica list; a SUSPECT status becomes
// Suspect, and an older directory with no field decodes to none.
func TestRoute_DecodesReplicas(t *testing.T) {
	answers := map[string]string{
		"/api/v1/cluster/route/with": `{"namespace":"with","node_id":"g","base_url":"http://group",
			"primary":{"base_url":"http://leader","control_url":"http://leader.internal"},
			"replicas":[{"instance_id":"r1","base_url":"http://r1","control_url":"http://r1.internal","role":"REPLICA","status":"ACTIVE","position":90},
			            {"instance_id":"r2","base_url":"http://r2","role":"REPLICA","status":"SUSPECT","position":70}]}`,
		"/api/v1/cluster/route/old": `{"namespace":"old","node_id":"g","base_url":"http://group","primary":{"base_url":"http://leader"}}`,
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(answers[r.URL.Path]))
	}))
	defer ts.Close()

	c := &Client{Directory: ts.URL, HTTP: ts.Client()}
	got, err := c.Route(context.Background(), "with")
	if err != nil {
		t.Fatalf("route: %v", err)
	}

	want := []Replica{
		{BaseURL: "http://r1", ControlURL: "http://r1.internal", Position: 90},
		{BaseURL: "http://r2", Position: 70, Suspect: true},
	}
	if len(got.Replicas) != len(want) || got.Replicas[0] != want[0] || got.Replicas[1] != want[1] {
		t.Fatalf("replicas decoded: got %+v, want %+v", got.Replicas, want)
	}

	old, err := c.Route(context.Background(), "old")
	if err != nil || len(old.Replicas) != 0 || old.Primary != "http://leader" {
		t.Fatalf("an older directory's answer still routes, with no replicas: %+v, %v", old, err)
	}
}

// In-cluster reads choose among control URLs, falling back to a replica's
// base URL when it has none, and to the leader's control URL.
func TestInClusterReadURLFor_UsesControlURLs(t *testing.T) {
	target := Target{
		Primary: "http://leader", PrimaryControl: "http://leader.internal",
		Replicas: []Replica{
			{BaseURL: "http://r1", ControlURL: "http://r1.internal", Position: 10},
			{BaseURL: "http://r2", Position: 10},
		},
	}

	got := picks(target, ReadAny, 0, 0)
	for range 3000 {
		got[target.InClusterReadURLFor(ReadAny, 0)]++
	}

	for _, url := range []string{"http://leader.internal", "http://r1.internal", "http://r2"} {
		if got[url] < 700 {
			t.Fatalf("%s chosen %d of 3000 in-cluster reads; want about a third: %v", url, got[url], got)
		}
	}

	if got["http://r1"] != 0 || got["http://leader"] != 0 {
		t.Fatalf("an in-cluster read never uses an external URL a control URL exists for: %v", got)
	}

	if url := target.InClusterReadURLFor(ReadPrimaryOnly, 0); url != "http://leader.internal" {
		t.Fatalf("primary-only in-cluster is the leader's control URL: %q", url)
	}
}

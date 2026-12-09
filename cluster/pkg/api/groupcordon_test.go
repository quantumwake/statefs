package api_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestCordon_SurvivesMemberRestart: a group cordoned through the operator
// route stays cordoned when one of its members restarts and registers the
// group again (node/node.go calls RegisterGroup on every start). New
// namespaces must still not land on it.
func TestCordon_SurvivesMemberRestart(t *testing.T) {
	h := newHarness(t, "n0", "n1")

	if resp, _ := h.do(http.MethodPost, "/api/v1/cluster/nodes/n0/cordon", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("cordon: %d", resp.StatusCode)
	}

	// A member of n0 restarts: the same call RegisterGroup makes.
	restart := api.RegisterRequest{NodeID: "n0", BaseURL: "http://10.9.9.1:8876"}
	if resp, _ := h.do(http.MethodPost, "/api/v1/cluster/register", restart); resp.StatusCode != http.StatusOK {
		t.Fatalf("re-register: %d", resp.StatusCode)
	}

	n, ok, err := h.reg.Get(context.Background(), "n0")
	if err != nil || !ok {
		t.Fatalf("get n0: ok=%v err=%v", ok, err)
	}

	if n.Status != cluster.NodeDraining {
		t.Fatalf("n0 status after member restart = %s, want DRAINING (cordon lost)", n.Status)
	}

	for i := 0; i < 40; i++ {
		ns := "after-restart-" + strconv.Itoa(i)
		h.resolve(ns)
		if owner, _, _ := h.dir.Lookup(context.Background(), ns); owner == "n0" {
			t.Fatalf("namespace %s placed on cordoned group n0 after a member restart", ns)
		}
	}
}

// TestRegister_FirstRegistrationCreatesActive: a group the directory has
// never seen is created ACTIVE by its first registration.
func TestRegister_FirstRegistrationCreatesActive(t *testing.T) {
	h := newHarness(t)

	first := api.RegisterRequest{NodeID: "fresh", BaseURL: "http://10.9.9.7:8876"}
	if resp, _ := h.do(http.MethodPost, "/api/v1/cluster/register", first); resp.StatusCode != http.StatusOK {
		t.Fatalf("register: %d", resp.StatusCode)
	}

	n, ok, err := h.reg.Get(context.Background(), "fresh")
	if err != nil || !ok {
		t.Fatalf("get fresh: ok=%v err=%v", ok, err)
	}

	if n.Status != cluster.NodeActive {
		t.Fatalf("first registration status = %s, want ACTIVE", n.Status)
	}
}

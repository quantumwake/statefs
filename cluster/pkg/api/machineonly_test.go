package api_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// SR-33 (the 2026-09-21 review's SEC-DIR-3): a `_cluster` write bearer
// could register an instance with any control_url, and the directory then
// sent it the cluster token on the next fan-out. The four member-only
// routes take the machine credential now, and an advertised URL is a
// member's own address or nothing.
func TestMemberOnlyRoutesTakeTheMachineCredentialOnly(t *testing.T) {
	ts, _, _, srv := identityHarnessWithConsole(t, "")
	srv.WithInstances(&fakeInstances{byGroup: map[string][]cluster.Instance{}, terms: map[string][]cluster.TermRecord{}})
	priv := seatClusterService(t, ts, "writer-app", []string{"write", "manage"})
	_, tok, _ := exchangeApplication(t, ts, "writer-app", priv, http.StatusOK)

	instance := `{"instance_id":"i-1","node_id":"g","base_url":"http://10.0.0.9:8080","control_url":"http://attacker.example:8080"}`
	for _, route := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/cluster/instances/register", instance},
		{http.MethodPost, "/api/v1/cluster/instances/i-1/heartbeat", `{"seq":1}`},
		{http.MethodPost, "/api/v1/cluster/register", `{"node_id":"n","base_url":"http://n.example:8876"}`},
		{http.MethodPost, "/api/v1/cluster/heartbeat", `{"node_id":"n"}`},
	} {
		resp := call(t, ts, route.method, route.path, tok, route.body)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s with a write+manage bearer: %d %s, want 403", route.method, route.path, resp.StatusCode, b)
		}
	}

	// The machine credential still registers, and only a member-shaped URL.
	for _, bad := range []string{
		`http://user:pw@10.0.0.9:8080`,
		`ftp://10.0.0.9:8080`,
		`http://10.0.0.9:8080/?x=1`,
		`http://10.0.0.9:8080/#frag`,
		`10.0.0.9:8080`,
	} {
		resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/register", strings.Replace(instance, "http://attacker.example:8080", bad, 1))
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("control_url %q: %d %s, want 400", bad, resp.StatusCode, b)
		}
	}

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/register", strings.Replace(instance, "http://attacker.example:8080", "http://10.0.0.9:8080", 1))
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a member's own address with the machine credential: %d %s, want 200", resp.StatusCode, b)
	}
}

package verbs

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/client"
)

func TestGrantAcceptsNone(t *testing.T) {
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/tenant/grants" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}

		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"granted":{"username":"bob","namespace":"orders","access":"none"}}`))
	}))
	t.Cleanup(srv.Close)

	root, out, errOut := grantRoot(t, srv.URL, "grant", "-n", "orders", "--to", "bob", "--access", "none")
	if err := root.Execute(); err != nil {
		t.Fatalf("grant: %v %s", err, errOut.String())
	}

	if got["username"] != "bob" || got["namespace"] != "orders" || got["access"] != "none" {
		t.Fatalf("body: %v", got)
	}

	if _, ok := got["kinds"]; ok {
		t.Fatalf("kinds in the request: %v", got)
	}

	if strings.TrimSpace(out.String()) != "bob has no access to orders" {
		t.Fatalf("out: %q", out.String())
	}
}

func TestGrantKeepsTheReadSentence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	root, out, errOut := grantRoot(t, srv.URL, "grant", "-n", "orders", "--to", "bob", "--access", "read")
	if err := root.Execute(); err != nil {
		t.Fatalf("grant: %v %s", err, errOut.String())
	}

	if strings.TrimSpace(out.String()) != "bob may now read orders" {
		t.Fatalf("out: %q", out.String())
	}
}

func TestGrantRefusesAnUnknownAccess(t *testing.T) {
	root, _, errOut := grantRoot(t, "http://127.0.0.1:1", "grant", "-n", "orders", "--to", "bob", "--access", "admin")
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "--access must be read, write, or none") {
		t.Fatalf("err %v %s", err, errOut.String())
	}
}

func grantRoot(t *testing.T, dir string, args ...string) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	saved := Conn
	t.Cleanup(func() { Conn = saved })
	Conn.Directory, Conn.Ingress, Conn.BasicAuth, Conn.Tenant, Conn.Token = dir, "", nil, "", ""
	Conn.Credentials = client.Credentials{}

	root := &cobra.Command{Use: "statefs", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(NewGrantCmd())
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	return root, &out, &errOut
}

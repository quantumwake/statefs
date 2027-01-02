package query

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/quantumwake/statefs/pkg/buildinfo"
)

func TestVersionRoute(t *testing.T) {
	old, oldStamp := buildinfo.Version, buildinfo.StatefsVersion
	buildinfo.Version = "v0.7.11"
	buildinfo.StatefsVersion = "v0.7.11"
	t.Cleanup(func() {
		buildinfo.Version = old
		buildinfo.StatefsVersion = oldStamp
	})

	s := New(nil, nil)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + "/api/v1/version")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	var body buildinfo.Module
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}

	if body.Version != "v0.7.11" || body.Statefs != "v0.7.11" {
		t.Fatalf("body %+v, want both fields v0.7.11", body)
	}
}

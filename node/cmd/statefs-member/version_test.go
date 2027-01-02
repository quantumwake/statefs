package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/quantumwake/statefs/pkg/buildinfo"
)

func TestVersionHandler(t *testing.T) {
	old, oldStamp := buildinfo.Version, buildinfo.StatefsVersion
	buildinfo.Version = "v0.7.11"
	buildinfo.StatefsVersion = "v0.7.11"
	t.Cleanup(func() {
		buildinfo.Version = old
		buildinfo.StatefsVersion = oldStamp
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
	rec := httptest.NewRecorder()
	versionHandler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}

	var body buildinfo.Module
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	if body.Version != "v0.7.11" || body.Statefs != "v0.7.11" {
		t.Fatalf("body %+v, want both fields v0.7.11", body)
	}
}

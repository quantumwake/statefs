package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStoreRefusalHidesRawTextOnInternalErrors pins SEC-DIR-6 (SR-17
// reopened): a store error conflictStatus cannot map is a 500 whose body
// is "internal error", never the driver's or the constraint's text; a
// mapped refusal keeps its own sentence.
func TestStoreRefusalHidesRawTextOnInternalErrors(t *testing.T) {
	s := &Server{log: slog.Default()}

	rec := httptest.NewRecorder()
	s.writeStoreRefusal(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tenant/members", nil),
		errors.New(`pq: duplicate key value violates unique constraint "statefs_membership_pkey"`))
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusInternalServerError || strings.Contains(out["error"], "statefs_membership") || out["error"] != "internal error" {
		t.Fatalf("unmapped store error answered %d %q; want 500 \"internal error\" with no store text", rec.Code, out["error"])
	}

	rec = httptest.NewRecorder()
	s.writeStoreRefusal(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tenant/members", nil), errIdentityKindMismatch)
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusConflict || out["error"] != errIdentityKindMismatch.Error() {
		t.Fatalf("mapped refusal answered %d %q; want 409 with its own sentence", rec.Code, out["error"])
	}
}

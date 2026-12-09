// applicationorigins_test.go — RFC-0019 §15.5 (D-A9, amended 2026-09-13):
// an application manages its OWN CORS origin allowlist through its own
// cluster seat, no scope spent; the operator reads or sets any
// application's list by naming it; every change bumps the settings
// epoch so members converge within one heartbeat.
package api_test

import (
	"net/http"
	"testing"
)

// TestApplicationManagesItsOwnOrigins is §15.5's own oracle: GET answers
// an empty list before anything is set; PUT replaces it wholesale and
// bumps the settings epoch; GET reads the new list back; an application
// naming another's username (?username=) is refused; the operator may
// read or set ANY application's list by naming it.
func TestApplicationManagesItsOwnOrigins(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "raa9-app", nil)
	_, tok, _ := exchangeApplication(t, ts, "raa9-app", priv, http.StatusOK)

	before := call(t, ts, http.MethodGet, "/api/v1/cluster/applications/origins", tok, "")
	if before.StatusCode != http.StatusOK {
		t.Fatalf("get before set: %d %s", before.StatusCode, bodyOf(t, before))
	}

	var beforeOut struct {
		Origins []string `json:"origins"`
	}
	decode(t, before, &beforeOut)
	if len(beforeOut.Origins) != 0 {
		t.Fatalf("origins before set = %v, want empty", beforeOut.Origins)
	}

	epochBefore := ids.settingsEpoch

	put := call(t, ts, http.MethodPut, "/api/v1/cluster/applications/origins", tok,
		`{"origins":["https://app.example.com","http://localhost:3000"]}`)
	if put.StatusCode != http.StatusOK {
		t.Fatalf("put: %d %s", put.StatusCode, bodyOf(t, put))
	}

	if ids.settingsEpoch != epochBefore+1 {
		t.Fatalf("settings epoch after put = %d, want %d", ids.settingsEpoch, epochBefore+1)
	}

	after := call(t, ts, http.MethodGet, "/api/v1/cluster/applications/origins", tok, "")
	var afterOut struct {
		Origins []string `json:"origins"`
	}
	decode(t, after, &afterOut)
	if len(afterOut.Origins) != 2 || afterOut.Origins[0] != "https://app.example.com" || afterOut.Origins[1] != "http://localhost:3000" {
		t.Fatalf("origins after put = %v, want the two set", afterOut.Origins)
	}

	// A second application may never name the first's username.
	priv2, _ := seatApplication(t, ts, "raa9-app-2", nil)
	_, tok2, _ := exchangeApplication(t, ts, "raa9-app-2", priv2, http.StatusOK)
	if resp := call(t, ts, http.MethodGet, "/api/v1/cluster/applications/origins?username=raa9-app", tok2, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("app-2 read app's origins: %d, want 403", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPut, "/api/v1/cluster/applications/origins?username=raa9-app", tok2,
		`{"origins":["https://evil.example"]}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("app-2 set app's origins: %d, want 403", resp.StatusCode)
	}

	// The operator must name ?username=, and may name any application.
	if resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/applications/origins", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("operator without ?username=: %d, want 400", resp.StatusCode)
	}

	opResp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/applications/origins?username=raa9-app", "")
	if opResp.StatusCode != http.StatusOK {
		t.Fatalf("operator read: %d %s", opResp.StatusCode, bodyOf(t, opResp))
	}

	var opOut struct {
		Origins []string `json:"origins"`
	}
	decode(t, opResp, &opOut)
	if len(opOut.Origins) != 2 {
		t.Fatalf("operator read = %v, want the application's own two origins", opOut.Origins)
	}

	if resp := opCall(t, ts, http.MethodPut, "/api/v1/cluster/applications/origins?username=raa9-app",
		`{"origins":["https://operator-set.example"]}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator set: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// A non-application username (or one that does not exist) is 404.
	if resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/applications/origins?username=does-not-exist", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("operator read of an unknown username: %d, want 404", resp.StatusCode)
	}
}

// TestApplicationOriginsValidation is §15.5's own bound: at most 8
// entries, https unless the host is localhost/127.0.0.1, no wildcards,
// and no path/query/fragment/credentials on any entry.
func TestApplicationOriginsValidation(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "raa9-valid", nil)
	_, tok, _ := exchangeApplication(t, ts, "raa9-valid", priv, http.StatusOK)

	put := func(body string) int {
		t.Helper()
		return call(t, ts, http.MethodPut, "/api/v1/cluster/applications/origins", tok, body).StatusCode
	}

	if code := put(`{"origins":["https://ok.example","http://localhost:8080","http://127.0.0.1:9000"]}`); code != http.StatusOK {
		t.Errorf("valid origins refused: %d", code)
	}

	refused := []string{
		`{"origins":["http://not-localhost.example"]}`, // http off localhost
		`{"origins":["https://*.example"]}`,            // wildcard
		`{"origins":["*"]}`,                            // bare wildcard
		`{"origins":["https://ok.example/path"]}`,      // path
		`{"origins":["https://ok.example?x=1"]}`,       // query
		`{"origins":["https://user:pw@ok.example"]}`,   // credentials
		`{"origins":["not-a-url"]}`,                    // unparseable
		`{"origins":["ftp://ok.example"]}`,             // bad scheme
	}
	for _, body := range refused {
		if code := put(body); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}

	tooMany := `{"origins":["https://a1.example","https://a2.example","https://a3.example","https://a4.example","https://a5.example","https://a6.example","https://a7.example","https://a8.example","https://a9.example"]}`
	if code := put(tooMany); code != http.StatusBadRequest {
		t.Errorf("9 origins: %d, want 400", code)
	}

	for _, body := range []string{
		`{"origins":["https://ok.example/"]}`,  // trailing slash is a path
		`{"origins":["https://ok.example,x"]}`, // a comma would split the stored list
	} {
		if code := put(body); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}
}

// TestApplicationOriginsAreNormalised: a browser's own Origin header is
// always lower-cased and every match downstream is an exact string
// compare, so a differently-cased entry is stored lower-cased rather than
// stored verbatim and silently never matching anything. Duplicates
// collapse after normalising, and the answer echoes what was STORED, so
// the caller sees exactly what its members will enforce.
func TestApplicationOriginsAreNormalised(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "raa9-norm", nil)
	_, tok, _ := exchangeApplication(t, ts, "raa9-norm", priv, http.StatusOK)

	resp := call(t, ts, http.MethodPut, "/api/v1/cluster/applications/origins", tok,
		`{"origins":["HTTPS://App.Example","https://app.example","https://Other.Example:8443"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put mixed-case origins: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Origins []string `json:"origins"`
	}
	decode(t, resp, &out)
	want := []string{"https://app.example", "https://other.example:8443"}
	if len(out.Origins) != len(want) {
		t.Fatalf("PUT answered %v, want %v", out.Origins, want)
	}

	for i, o := range want {
		if out.Origins[i] != o {
			t.Fatalf("PUT answered %v, want %v", out.Origins, want)
		}
	}

	read := call(t, ts, http.MethodGet, "/api/v1/cluster/applications/origins", tok, "")
	decode(t, read, &out)
	for i, o := range want {
		if i >= len(out.Origins) || out.Origins[i] != o {
			t.Fatalf("GET answered %v, want %v", out.Origins, want)
		}
	}
}

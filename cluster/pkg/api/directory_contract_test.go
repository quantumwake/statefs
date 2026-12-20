package api_test

// The answers of the directory that the home console's mock must repeat
// (user-ui/mock/server.test.mjs, "the mock answers as the directory does").
// This test runs the real handlers over a direct grant of none and compares
// their answers with user-ui/mock/contract/direct-none.json. The mock test
// compares the mock with the same file. When the directory changes an
// answer, this test fails until the file is made again:
//
//	UPDATE_CONTRACT=1 go test ./pkg/api -run TestDirectoryContractDirectNone
import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

const contractFile = "../../../user-ui/mock/contract/direct-none.json"

// contractShape keeps what a screen reads: it drops the ids and the times,
// which differ in each run.
func contractShape(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range x {
			switch k {
			case "membership_id", "created_at", "id", "pinned_at", "incarnation":
				out[k] = "(set)"
			default:
				out[k] = contractShape(val)
			}
		}

		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = contractShape(val)
		}

		return out
	}

	return v
}

// TestDirectoryContractDirectNone: team "reviewers" gives write on orders to
// erin and to adm (an administrator). An administrator sets a direct none
// on both. The access views list the administrator and do not list erin.
// The grants list carries the none row of both.
func TestDirectoryContractDirectNone(t *testing.T) {
	ts, ids, _, _ := identityHarnessLogging(t, "", nil)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	for _, user := range []string{"carol", "erin"} {
		wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"`+user+`","password":"pw-`+user+`"}`), http.StatusOK)
	}

	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"adm","password":"pw-adm"}`), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPatch, "/api/v1/tenant/members/adm", alice, `{"is_admin":true}`), http.StatusOK)

	carol, _ := exchange(t, ts, `{"username":"carol","password":"pw-carol"}`, http.StatusOK)
	for _, ns := range []string{"orders", "solo"} {
		wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", carol, `{"namespace":"`+ns+`"}`), http.StatusOK)
	}

	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"reviewers"}`), http.StatusOK)
	for _, user := range []string{"erin", "adm"} {
		wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/"+user, alice, ""), http.StatusOK)
	}

	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice, `{"namespace":"orders","access":"write"}`), http.StatusOK)

	post := func(tok, body string) (int, any) {
		resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants", tok, body)
		var out any
		_ = json.Unmarshal([]byte(bodyOf(t, resp)), &out)
		return resp.StatusCode, contractShape(out)
	}
	get := func(path string) any {
		resp := call(t, ts, http.MethodGet, path, alice, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}

		var out any
		if err := json.Unmarshal([]byte(bodyOf(t, resp)), &out); err != nil {
			t.Fatal(err)
		}

		return contractShape(out)
	}

	for _, user := range []string{"erin", "adm"} {
		if status, _ := post(alice, `{"username":"`+user+`","namespace":"orders","access":"none"}`); status != http.StatusOK {
			t.Fatalf("none for %s: %d", user, status)
		}
	}

	carolSeat, _ := ids.seatByUsername("carol")
	ownOnly := teamGrantToken(t, carolSeat, false, []string{auth.CapOwn})
	badStatus, badBody := post(ownOnly, `{"username":"erin","namespace":"solo","access":"admin"}`)
	emptyStatus, emptyBody := post(ownOnly, `{"username":"erin","namespace":"solo","access":"none","kinds":[]}`)

	got := map[string]any{
		"access_namespace_none_seat":  get("/api/v1/tenant/access/namespace?namespace=orders&username=erin"),
		"access_seat_none_seat":       get("/api/v1/tenant/access/seat?username=erin"),
		"access_namespace_admin_none": get("/api/v1/tenant/access/namespace?namespace=orders&username=adm"),
		"grants_none_seat":            get("/api/v1/tenant/grants?namespace=orders&username=erin"),
		"post_bad_access":             map[string]any{"status": badStatus, "body": badBody},
		"post_none_empty_kinds_owner": map[string]any{"status": emptyStatus, "body": emptyBody},
	}

	if os.Getenv("UPDATE_CONTRACT") != "" {
		out, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(contractFile, append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}

		return
	}

	raw, err := os.ReadFile(contractFile)
	if err != nil {
		t.Fatal(err)
	}

	var want any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}

	// Compare as JSON values (the same round trip on both sides).
	enc, _ := json.Marshal(got)
	var round any
	_ = json.Unmarshal(enc, &round)
	if !reflect.DeepEqual(round, want) {
		t.Fatalf("the directory answers differently from %s. Check the mock, then make the file again (UPDATE_CONTRACT=1).\nnow: %s", contractFile, enc)
	}
}

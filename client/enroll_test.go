package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/identityfile"
)

type fixedIDToken string

func (f fixedIDToken) IDToken(context.Context) (string, error) { return string(f), nil }

// request is what a server got: everything a credential could be in.
type request struct {
	line   string
	header http.Header
	body   string
}

func recorder(t *testing.T, status int, answer string, header ...string) (*httptest.Server, *[]request) {
	t.Helper()
	got := &[]request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*got = append(*got, request{r.Method + " " + r.URL.String(), r.Header.Clone(), string(b)})
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}

		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

// callers is a client with each kind of credential it can hold. Every
// secret has the word SECRET in it.
func callers(t *testing.T) map[string]func(*Client) {
	t.Helper()
	f, err := identityfile.Generate("person")
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "identity")
	if err := identityfile.Write(path, f); err != nil {
		t.Fatal(err)
	}

	return map[string]func(*Client){
		"nothing":          func(*Client) {},
		"api key":          func(c *Client) { c.Credentials = Credentials{APIKey: "sk_SECRET", Tenant: "acme"} },
		"key file":         func(c *Client) { c.Credentials = Credentials{KeyFile: path} },
		"loaded identity":  func(c *Client) { c.Credentials = Credentials{Identity: &f} },
		"id token":         func(c *Client) { c.Credentials = Credentials{IDToken: "SECRET"} },
		"id token command": func(c *Client) { c.Credentials = Credentials{IDTokenCommand: "echo SECRET"} },
		"provider sign-in": func(c *Client) { c.Credentials = Credentials{IDTokenSource: fixedIDToken("SECRET")} },
		"password":         func(c *Client) { c.Credentials = Credentials{Username: "ana", Password: "SECRET"} },
		"bearer":           func(c *Client) { c.Bearer = "SECRET" },
		"cluster token":    func(c *Client) { c.Token = "SECRET" },
		"everything at once": func(c *Client) {
			c.Token, c.Bearer, c.Credentials = "SECRET", "SECRET", Credentials{APIKey: "sk_SECRET"}
		},
	}
}

// An enrollment is one request that carries the enrollment and nothing of
// the caller, for each kind of credential that a client can hold.
func TestAnEnrollmentCarriesOnlyTheEnrollment(t *testing.T) {
	for name, with := range callers(t) {
		t.Run(name, func(t *testing.T) {
			srv, got := recorder(t, http.StatusOK, `{"authenticator":{"username":"helper"}}`)
			c := New(srv.URL, "", nil)
			with(c)
			rec, err := c.Enroll(context.Background(), "en_abc", "PUBLIC", "ed25519", "host-1", []string{"read"})
			if err != nil || rec["username"] != "helper" {
				t.Fatalf("enroll = %v, %v", rec, err)
			}

			if len(*got) != 1 || (*got)[0].line != "POST /auth/enroll" {
				t.Fatalf("requests = %v, want one POST /auth/enroll", *got)
			}

			r := (*got)[0]
			for h := range r.header {
				switch h {
				case "Content-Type", "Content-Length", "User-Agent", "Accept-Encoding":
				default:
					t.Errorf("header %s was sent: %q", h, r.header.Get(h))
				}
			}

			if want := `{"alg":"ed25519","caps":["read"],"label":"host-1","public_key":"PUBLIC","token":"en_abc"}`; r.body != want {
				t.Errorf("body = %s, want %s", r.body, want)
			}
		})
	}
}

func TestRedirectTargetKeepsThePlace(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://ada:s3cret@leader.example:8443/auth/enroll?token=en_secret#frag", "https://leader.example:8443/auth/enroll"},
		{"https://ada:s3cret@[2001:db8::1]:8443/auth/enroll?token=en_secret#frag", "https://[2001:db8::1]:8443/auth/enroll"},
		{"/auth/enroll?token=en_secret#frag", "/auth/enroll"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := redirectTarget(tc.in); got != tc.want {
			t.Errorf("%q → %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRedirectErrorNamesOnlyThePlace(t *testing.T) {
	const secret = "https://ada:s3cret@leader.example:8443/auth/enroll?token=en_secret#frag"
	srv, _ := recorder(t, http.StatusFound, "", "Location", secret)
	_, err := New(srv.URL, "", nil).Redeem(context.Background(), Redemption{Token: "en_abc", PublicKey: "PUBLIC"})
	if err == nil {
		t.Fatal("a redirect was followed")
	}

	got := err.Error()
	if !strings.Contains(got, "https://leader.example:8443/auth/enroll") {
		t.Fatalf("err = %v", err)
	}

	for _, hidden := range []string{"ada", "s3cret", "en_secret", "frag", "token="} {
		if strings.Contains(got, hidden) {
			t.Fatalf("the error holds %q: %v", hidden, err)
		}
	}
}

// A redirect is answered to the caller and never followed: not to another
// host, not by a client whose own http.Client follows them.
func TestAnEnrollmentFollowsNoRedirect(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		other, reached := recorder(t, http.StatusOK, `{}`)
		srv, got := recorder(t, status, "", "Location", other.URL+"/auth/enroll")
		follows := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
		for name, hc := range map[string]*http.Client{"default": nil, "a client that follows": follows} {
			*got = nil
			c := New(srv.URL, "", hc)
			_, err := c.Redeem(context.Background(), Redemption{Token: "en_abc", PublicKey: "PUBLIC"})
			if err == nil || !strings.Contains(err.Error(), other.URL) {
				t.Errorf("%d, %s: err = %v, want one that names %s", status, name, err, other.URL)
			}

			if len(*got) != 1 || len(*reached) != 0 {
				t.Errorf("%d, %s: %d requests here and %d there, want 1 and 0", status, name, len(*got), len(*reached))
			}
		}

		if follows.CheckRedirect(nil, nil) != nil {
			t.Error("the caller's http.Client was changed")
		}
	}
}

// The token exchange has the same rule, for each kind of credential and
// for both ways into it: a request that needs a token, and Whoami.
func TestATokenExchangeFollowsNoRedirect(t *testing.T) {
	follows := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	calls := map[string]func(*Client) error{
		"whoami": func(c *Client) error { _, err := c.Whoami(context.Background()); return err },
		"route":  func(c *Client) error { _, err := c.Route(context.Background(), "ns"); return err },
	}
	for name, with := range callers(t) {
		probe := New("http://unused.invalid", "", nil)
		with(probe)
		if !probe.Credentials.Configured() || probe.Bearer != "" {
			continue // nothing to exchange
		}

		for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			for call, do := range calls {
				for _, hc := range []*http.Client{nil, follows} {
					other, reached := recorder(t, http.StatusOK, `{"token":"x","expires_in":900}`)
					srv, got := recorder(t, status, "", "Location", other.URL+"/auth/token")
					c := New(srv.URL, "", hc)
					with(c)
					err := do(c)
					if err == nil || !strings.Contains(err.Error(), other.URL) {
						t.Errorf("%s, %d, %s: err = %v, want one that names %s", name, status, call, err, other.URL)
					}

					if len(*got) != 1 || len(*reached) != 0 {
						t.Errorf("%s, %d, %s: %d requests here and %d there, want 1 and 0", name, status, call, len(*got), len(*reached))
					}
				}
			}
		}
	}
}

// The words of a refusal reach the caller, and a missing passphrase keeps
// its own error, so a program can ask and try again.
func TestAnEnrollmentRefused(t *testing.T) {
	srv, _ := recorder(t, http.StatusUnauthorized, `{"error":"invalid, expired, or used enrollment token"}`)
	_, err := New(srv.URL, "", nil).Redeem(context.Background(), Redemption{Token: "en_abc", PublicKey: "PUBLIC"})
	if err == nil || !strings.Contains(err.Error(), "used enrollment token") || errors.Is(err, ErrPassphraseRequired) {
		t.Errorf("err = %v", err)
	}

	srv, _ = recorder(t, http.StatusUnauthorized, `{"code":"passphrase_required"}`)
	if _, err := New(srv.URL, "", nil).Redeem(context.Background(), Redemption{Token: "en_abc", PublicKey: "PUBLIC"}); !errors.Is(err, ErrPassphraseRequired) {
		t.Errorf("err = %v, want ErrPassphraseRequired", err)
	}

	if _, err := New("", "", nil).Redeem(context.Background(), Redemption{Token: "en_abc", PublicKey: "PUBLIC"}); err == nil || !strings.Contains(err.Error(), "no directory URL") {
		t.Errorf("no directory: %v", err)
	}
}

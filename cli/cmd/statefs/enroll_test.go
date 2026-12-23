package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/cli/internal/verbs"
	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/contexts"
	"github.com/quantumwake/statefs/pkg/identityfile"
)

// enrollDirectoryServer answers POST /auth/enroll as a directory does and
// records every request, so a test can prove that enroll sends the
// enrollment and nothing else: no sign-in, no credential.
type enrollDirectoryServer struct {
	*httptest.Server
	mu       sync.Mutex
	seen     []string // method path [+auth]
	tokens   []string
	phrase   string // the passphrase the link needs, "" = none
	used     bool
	answer   string // in place of the usual one
	enrolled map[string]any
}

func newEnrollServer(t *testing.T) *enrollDirectoryServer {
	t.Helper()
	d := &enrollDirectoryServer{}
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		line := r.Method + " " + r.URL.Path
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Cluster-Token") != "" {
			line += " +auth"
		}

		d.seen = append(d.seen, line)
		if r.URL.Path != "/auth/enroll" {
			http.Error(w, `{"error":"invalid credentials"}`, http.StatusUnauthorized)
			return
		}

		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		d.tokens = append(d.tokens, body["token"].(string))
		phrase, _ := body["passphrase"].(string)
		switch {
		case d.used:
			http.Error(w, `{"error":"token invalid, expired, or already used"}`, http.StatusUnauthorized)
		case d.phrase != "" && phrase == "":
			http.Error(w, `{"code":"passphrase_required","error":"passphrase required"}`, http.StatusUnauthorized)
		case phrase != d.phrase:
			http.Error(w, `{"code":"passphrase_invalid","error":"passphrase invalid"}`, http.StatusUnauthorized)
		case d.answer != "":
			d.used, d.enrolled = true, body
			_, _ = w.Write([]byte(d.answer))
		default:
			d.used, d.enrolled = true, body
			_, _ = w.Write([]byte(`{"authenticator":{"username":"helper","kind":"public_key","label":"host-1","caps":["read"]},"identity":{"username":"helper-1f2e","kind":"agent"},"membership":{"tenant":"acme"}}`))
		}
	}))
	t.Cleanup(d.Close)
	return d
}

func (d *enrollDirectoryServer) link() string { return d.URL + "/enroll#en_abc" }

// onlyEnrolled fails unless every request was a bare POST /auth/enroll.
func (d *enrollDirectoryServer) onlyEnrolled(t *testing.T, want int) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.seen) != want {
		t.Errorf("requests = %v, want %d", d.seen, want)
	}

	for _, line := range d.seen {
		if line != "POST /auth/enroll" {
			t.Errorf("enroll sent %q; only the enrollment, with no credential, may leave", line)
		}
	}
}

// newMachine gives the test a home folder with nothing in it and a clean
// connection, as a new process has.
func newMachine(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(contexts.EnvHome, filepath.Join(home, ".statefs"))
	for _, k := range []string{contexts.EnvContext, "DIRECTORY_URL", "STATEFS_DOMAIN", "STATEFS_ENROLL_TOKEN", "STATEFS_ENROLL_PASSPHRASE", "STATEFS_KEY_FILE"} {
		t.Setenv(k, "")
	}

	return home
}

// statefs runs one command line as its own process would: nothing of an
// earlier command stays in the connection.
func statefs(t *testing.T, args ...string) (string, error) {
	t.Helper()
	saved := verbs.Conn
	verbs.Conn.Directory, verbs.Conn.Context, verbs.Conn.Ingress, verbs.Conn.Domain = "", "", "", ""
	verbs.Conn.Token, verbs.Conn.Tenant, verbs.Conn.BasicAuth, verbs.Conn.Credentials = "", "", nil, client.Credentials{}
	defer func() { verbs.Conn = saved }()
	var out bytes.Buffer
	root := newRoot()
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&out)
	err := root.Execute()
	return out.String(), err
}

func keygen(t *testing.T) identityfile.File {
	t.Helper()
	if _, err := statefs(t, "keygen", "--username", "helper"); err != nil {
		t.Fatalf("keygen: %v", err)
	}

	f, err := identityfile.Read(identityfile.DefaultPath())
	if err != nil {
		t.Fatal(err)
	}

	return f
}

// signedIn records a current context with a credential of its own, as a
// person who uses this machine has.
func signedIn(t *testing.T, x contexts.Context) []byte {
	t.Helper()
	cfg, err := contexts.Load()
	if err != nil {
		t.Fatal(err)
	}

	x.Kind = contexts.KindTenant
	cfg.Set("person", x)
	if err := cfg.Use("person"); err != nil {
		t.Fatal(err)
	}

	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	return configFile(t)
}

func configFile(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(contexts.Home(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// The two lines of the guide, on a machine that has never seen statefs:
// the link alone names the directory, and the key is not used to sign in
// before the directory knows it.
func TestEnrollOnANewMachine(t *testing.T) {
	newMachine(t)
	d := newEnrollServer(t)
	f := keygen(t)
	out, err := statefs(t, "enroll", d.link(), "--label", "host-1")
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}

	d.onlyEnrolled(t, 1)
	if d.enrolled["token"] != "en_abc" || d.enrolled["public_key"] != f.PublicKey || d.enrolled["label"] != "host-1" {
		t.Errorf("enrolled %v", d.enrolled)
	}

	if !strings.Contains(out, "enrolled: helper") || !strings.Contains(out, d.URL) {
		t.Errorf("output %q", out)
	}

	after, err := identityfile.Read(identityfile.DefaultPath())
	if err != nil || after.Directory != d.URL || after.PrivateKey != f.PrivateKey {
		t.Errorf("identity after = %+v (%v), want directory %s and the same key", after, err, d.URL)
	}
}

// After enroll, the next command on that machine finds the directory by
// itself. What the shell says comes first; a key that never enrolled
// names none.
func TestTheNextCommandUsesTheDirectoryOfTheKey(t *testing.T) {
	newMachine(t)
	d, other := newEnrollServer(t), newEnrollServer(t)
	keygen(t)
	if _, err := statefs(t, "whoami"); err == nil || !strings.Contains(err.Error(), "no directory named") {
		t.Errorf("a key that never enrolled: %v", err)
	}

	if _, err := statefs(t, "enroll", d.link()); err != nil {
		t.Fatal(err)
	}

	asked := func(s *enrollDirectoryServer) bool {
		return len(s.seen) > 0 && s.seen[len(s.seen)-1] != "POST /auth/enroll"
	}
	_, _ = statefs(t, "whoami") // refused by this server; where it asked is what counts
	if !asked(d) {
		t.Errorf("whoami did not ask the directory of the key: %v", d.seen)
	}

	t.Setenv("DIRECTORY_URL", other.URL)
	_, _ = statefs(t, "whoami")
	if !asked(other) {
		t.Error("DIRECTORY_URL comes before the directory of the key")
	}

	n := len(d.seen)
	t.Setenv("DIRECTORY_URL", "")
	t.Setenv("STATEFS_DOMAIN", "nowhere.invalid")
	_, _ = statefs(t, "whoami")
	if len(d.seen) != n {
		t.Error("STATEFS_DOMAIN comes before the directory of the key")
	}
}

// A key file outside the default place needs no context either.
func TestEnrollWithAnIdentityFileElsewhere(t *testing.T) {
	home := newMachine(t)
	d := newEnrollServer(t)
	path := filepath.Join(home, "etl.key")
	if _, err := statefs(t, "keygen", "--username", "helper", "--out", path); err != nil {
		t.Fatal(err)
	}

	if _, err := statefs(t, "enroll", "--enroll-token", d.link(), "--identity", path); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	d.onlyEnrolled(t, 1)
}

// A person who uses this machine keeps their context, and enroll does not
// sign in as them.
func TestEnrollLeavesASignedInPersonAlone(t *testing.T) {
	newMachine(t)
	d := newEnrollServer(t)
	keygen(t)
	before := signedIn(t, contexts.Context{Directory: "https://directory.elsewhere.example", APIKey: "sk_person"})
	if _, err := statefs(t, "enroll", d.link()); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	d.onlyEnrolled(t, 1)
	if after := configFile(t); !bytes.Equal(before, after) {
		t.Errorf("the contexts changed:\n%s\n%s", before, after)
	}
}

// The person's context may also name the same directory.
func TestEnrollWithAContextOfThatDirectory(t *testing.T) {
	newMachine(t)
	d := newEnrollServer(t)
	keygen(t)
	signedIn(t, contexts.Context{Directory: d.URL, APIKey: "sk_person"})
	if _, err := statefs(t, "enroll", d.link()); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	d.onlyEnrolled(t, 1)
}

// Whoever uses this machine, and however they sign in, the directory of a
// link gets one request: the enrollment. This holds for enroll and for
// login, with a link of a member (en_) and with an invitation (in_).
func TestALinkCarriesOnlyTheEnrollment(t *testing.T) {
	for name, x := range map[string]contexts.Context{
		"api key":          {APIKey: "sk_person"},
		"key file":         {Identity: "person.key"},
		"id token command": {IDTokenCommand: "echo id-token"},
		"provider sign-in": {Auth: &contexts.Auth{Kind: contexts.AuthOIDC, Issuer: "https://id.example.com", ClientID: "statefs"}, IDTokenCommand: "echo id-token"},
	} {
		for line, args := range map[string][]string{
			"enroll":           {"enroll", "en_abc"},
			"login":            {"login", "en_abc", "--username", "helper"},
			"login invitation": {"login", "in_abc"},
		} {
			t.Run(name+", "+line, func(t *testing.T) {
				newMachine(t)
				d := newEnrollServer(t)
				keygen(t)
				if _, err := statefs(t, "keygen", "--username", "person", "--out", filepath.Join(contexts.Home(), "person.key")); err != nil {
					t.Fatal(err)
				}

				x.Directory = d.URL
				signedIn(t, x)
				args := append([]string{args[0], d.URL + "/enroll#" + args[1]}, args[2:]...)
				if out, err := statefs(t, args...); err != nil {
					t.Fatalf("%v: %v\n%s", args[0], err, out)
				}

				d.onlyEnrolled(t, 1)
			})
		}
	}
}

// --directory may repeat the address of the link. Another one is refused
// before the token leaves, so no directory learns it and no key is made.
func TestEnrollDirectoryFlagAgainstTheLink(t *testing.T) {
	for _, same := range []func(string) string{
		func(u string) string { return u },
		func(u string) string { return u + "/" },
		func(u string) string { return strings.Replace(u, "http://", "HTTP://", 1) },
	} {
		newMachine(t)
		d := newEnrollServer(t)
		keygen(t)
		if _, err := statefs(t, "enroll", d.link(), "--directory", same(d.URL)); err != nil {
			t.Errorf("--directory %s: %v", same(d.URL), err)
		}
	}

	newMachine(t)
	d, other := newEnrollServer(t), newEnrollServer(t)
	keygen(t)
	for _, line := range [][]string{{"enroll", d.link()}, {"login", d.link(), "--username", "helper"}, {"login", d.URL + "/enroll#in_abc"}} {
		for _, wrong := range []string{other.URL, strings.Replace(d.URL, "http://", "https://", 1)} {
			_, err := statefs(t, append(line, "--directory", wrong)...)
			if err == nil || !strings.Contains(err.Error(), wrong) || !strings.Contains(err.Error(), d.URL) {
				t.Errorf("%v --directory %s: %v, want a refusal that names both", line, wrong, err)
			}
		}

		if _, err := statefs(t, append(line, "--directory", "directory.example")...); err == nil || !strings.Contains(err.Error(), "with its scheme") {
			t.Errorf("%v with no scheme: %v", line, err)
		}
	}

	if _, err := os.Stat(contexts.Path()); err == nil {
		t.Error("a refused login wrote a context")
	}

	d.onlyEnrolled(t, 0)
	other.onlyEnrolled(t, 0)
	if f, _ := identityfile.Read(identityfile.DefaultPath()); f.Directory != "" {
		t.Errorf("a refused enrollment recorded the directory %s", f.Directory)
	}
}

// A bare token names no directory: the flag does, then the context, then
// the default. The context gives its address and not its credential.
func TestEnrollBareToken(t *testing.T) {
	t.Run("flag before context", func(t *testing.T) {
		newMachine(t)
		d, other := newEnrollServer(t), newEnrollServer(t)
		keygen(t)
		signedIn(t, contexts.Context{Directory: other.URL, APIKey: "sk_person"})
		if _, err := statefs(t, "enroll", "en_abc", "--directory", d.URL); err != nil {
			t.Fatal(err)
		}

		d.onlyEnrolled(t, 1)
		other.onlyEnrolled(t, 0)
	})

	t.Run("context before default", func(t *testing.T) {
		newMachine(t)
		d, other := newEnrollServer(t), newEnrollServer(t)
		keygen(t)
		signedIn(t, contexts.Context{Directory: d.URL, APIKey: "sk_person"})
		t.Setenv("DIRECTORY_URL", other.URL)
		if _, err := statefs(t, "enroll", "en_abc"); err != nil {
			t.Fatal(err)
		}

		d.onlyEnrolled(t, 1)
		other.onlyEnrolled(t, 0)
	})

	t.Run("default", func(t *testing.T) {
		newMachine(t)
		d := newEnrollServer(t)
		keygen(t)
		t.Setenv("DIRECTORY_URL", d.URL)
		if _, err := statefs(t, "enroll", "en_abc"); err != nil {
			t.Fatal(err)
		}

		d.onlyEnrolled(t, 1)
	})

	t.Run("none", func(t *testing.T) {
		newMachine(t)
		keygen(t)
		if _, err := statefs(t, "enroll", "en_abc"); err == nil || !strings.Contains(err.Error(), "no directory named") {
			t.Errorf("err = %v", err)
		}
	})
}

// A context asked for by name must exist, by flag or by environment.
func TestEnrollNamedContextMustExist(t *testing.T) {
	newMachine(t)
	d := newEnrollServer(t)
	keygen(t)
	if _, err := statefs(t, "enroll", d.link(), "--context", "nobody"); err == nil || !strings.Contains(err.Error(), "nobody") {
		t.Errorf("--context: %v", err)
	}

	t.Setenv(contexts.EnvContext, "nobody")
	if _, err := statefs(t, "enroll", d.link()); err == nil || !strings.Contains(err.Error(), "nobody") {
		t.Errorf("%s: %v", contexts.EnvContext, err)
	}

	d.onlyEnrolled(t, 0)
}

// A local rig's hostnames resolve only through its ingress, which the
// context or the flags name.
func TestEnrollThroughAnIngress(t *testing.T) {
	d := newEnrollServer(t)
	at, _ := url.Parse(d.URL)
	link := "http://directory.rig.invalid/enroll#en_abc"

	newMachine(t)
	keygen(t)
	signedIn(t, contexts.Context{Directory: "http://directory.rig.invalid", Ingress: at.Host, Domain: "rig.invalid", APIKey: "sk_person"})
	if _, err := statefs(t, "enroll", link); err != nil {
		t.Errorf("ingress of the context: %v", err)
	}

	d.used = false
	newMachine(t)
	keygen(t)
	if _, err := statefs(t, "enroll", link, "--ingress", at.Host, "--domain", "rig.invalid"); err != nil {
		t.Errorf("ingress of the flags: %v", err)
	}

	d.onlyEnrolled(t, 2)
}

// A link with a passphrase, and a link that was used.
func TestEnrollPassphraseAndUsedLink(t *testing.T) {
	newMachine(t)
	d := newEnrollServer(t)
	d.phrase = "six small words"
	keygen(t)
	t.Setenv("STATEFS_ENROLL_PASSPHRASE", "six small words")
	if _, err := statefs(t, "enroll", d.link()); err != nil {
		t.Fatalf("with its passphrase: %v", err)
	}

	if _, err := statefs(t, "enroll", d.link()); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Errorf("a used link: %v", err)
	}

	d.onlyEnrolled(t, 2)
}

// What is wrong with the command line is said before anything is sent.
func TestEnrollRefusesABadLine(t *testing.T) {
	newMachine(t)
	d := newEnrollServer(t)
	if _, err := statefs(t, "enroll"); err == nil || !strings.Contains(err.Error(), "enrollment URL or token is required") {
		t.Errorf("no token: %v", err)
	}

	if _, err := statefs(t, "enroll", d.URL+"/enroll"); err == nil || !strings.Contains(err.Error(), "carries no token") {
		t.Errorf("no token in the link: %v", err)
	}

	if _, err := statefs(t, "enroll", d.link()); err == nil || !strings.Contains(err.Error(), "statefs keygen") {
		t.Errorf("no key: %v", err)
	}

	d.onlyEnrolled(t, 0)
}

// A key file that names a directory stays with it. An enrollment for
// another one is refused before anything is sent, and the next command and
// `login` prove the key where they did.
func TestAKeyStaysWithItsDirectory(t *testing.T) {
	newMachine(t)
	own, other := newEnrollServer(t), newEnrollServer(t)
	keygen(t)
	if _, err := statefs(t, "enroll", own.link()); err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(contexts.LegacyIdentityPath())
	if err != nil {
		t.Fatal(err)
	}

	for _, line := range [][]string{{"enroll", other.link()}, {"enroll", "en_abc", "--directory", other.URL}, {"enroll", other.link(), "--directory", other.URL}} {
		_, err := statefs(t, line...)
		if err == nil || !strings.Contains(err.Error(), own.URL) || !strings.Contains(err.Error(), other.URL) || !strings.Contains(err.Error(), "statefs login '<enrollment-url>' --username <name>") {
			t.Errorf("%v: %v, want a refusal that names both and says what to do", line, err)
		}
	}

	_, _ = statefs(t, "whoami")
	_, err = statefs(t, "login", "--identity", contexts.LegacyIdentityPath(), "--directory", other.URL)
	if err == nil || !strings.Contains(err.Error(), own.URL) || !strings.Contains(err.Error(), other.URL) {
		t.Errorf("login with the key of another directory: %v", err)
	}

	_, _ = statefs(t, "login")
	other.onlyEnrolled(t, 0)
	if want := []string{"POST /auth/enroll", "POST /auth/token", "POST /auth/token"}; !slices.Equal(own.seen, want) {
		t.Errorf("the directory of the key got %v, want %v", own.seen, want)
	}

	if after, _ := os.ReadFile(contexts.LegacyIdentityPath()); !bytes.Equal(before, after) {
		t.Error("a refused enrollment changed the key file")
	}

	own.used = false
	if _, err := statefs(t, "enroll", own.link()); err != nil {
		t.Errorf("a new link of the same directory: %v", err)
	}
}

// A key with no recorded directory stays with the default one, also after
// an enrollment with another directory.
func TestAKeyOfTheDefaultDirectoryStaysThere(t *testing.T) {
	for _, from := range []string{"build", "shell"} {
		t.Run(from, func(t *testing.T) {
			newMachine(t)
			def, other := newEnrollServer(t), newEnrollServer(t)
			at, _ := url.Parse(def.URL)
			flags := []string{}
			if from == "shell" {
				t.Setenv("DIRECTORY_URL", def.URL)
			} else {
				saved := verbs.DefaultDomain
				verbs.DefaultDomain = "rig.localhost"
				t.Cleanup(func() { verbs.DefaultDomain = saved })
				flags = []string{"--ingress", at.Host, "--domain", "rig.localhost"}
			}

			keygen(t)
			out, err := statefs(t, "enroll", other.link())
			if err != nil || !strings.Contains(out, "DIRECTORY_URL="+other.URL) {
				t.Fatalf("enroll: %v\n%s", err, out)
			}

			for _, line := range []string{"whoami", "find", "login"} {
				_, _ = statefs(t, append([]string{line}, flags...)...)
			}

			other.onlyEnrolled(t, 1)
			if len(def.seen) < 3 || slices.Contains(def.seen, "POST /auth/enroll") {
				t.Errorf("the default directory got %v, want the sign-in of each command", def.seen)
			}
		})
	}
}

// An enrollment that the directory refuses leaves the key file as it was.
func TestARefusedEnrollmentLeavesTheKeyFile(t *testing.T) {
	newMachine(t)
	d := newEnrollServer(t)
	d.used = true
	keygen(t)
	before, _ := os.ReadFile(contexts.LegacyIdentityPath())
	if _, err := statefs(t, "enroll", d.link()); err == nil {
		t.Fatal("a used link was accepted")
	}

	if after, _ := os.ReadFile(contexts.LegacyIdentityPath()); !bytes.Equal(before, after) {
		t.Errorf("the key file changed:\n%s\n%s", before, after)
	}
}

// The words of a directory do not control the terminal, in an answer or in
// a refusal, and do not make a second line.
func TestTheWordsOfADirectoryArePrinted(t *testing.T) {
	const evil = `x\u001b[2J\u001b]0;t\u0007\nenrolled: y\u202e`
	hidden := func(s string) bool { return strings.ContainsAny(s, "\x1b\x07\u202e") }
	for _, line := range [][]string{{"enroll", "en_abc"}, {"login", "en_abc", "--username", "helper"}, {"login", "in_abc"}} {
		newMachine(t)
		d := newEnrollServer(t)
		d.answer = `{"authenticator":{"username":"` + evil + `","kind":"` + evil + `","label":"` + evil + `","caps":["` + evil + `"]},"identity":{"username":"helper-1f2e","kind":"` + evil + `"},"membership":{"tenant":"` + evil + `"}}`
		keygen(t)
		args := append([]string{line[0], d.URL + "/enroll#" + line[1]}, line[2:]...)
		out, err := statefs(t, args...)
		if err != nil || hidden(out) || strings.Contains(out, "\nenrolled: y") || !strings.Contains(out, `\x1b[2J`) {
			t.Errorf("%v: %v\n%q", line, err, out)
		}
	}

	newMachine(t)
	d := newEnrollServer(t)
	d.answer = `{"identity":{"username":"` + evil + `"}}`
	if _, err := statefs(t, "login", d.URL+"/enroll#in_abc"); err == nil || hidden(err.Error()) {
		t.Errorf("a name that is none: %v", err)
	}

	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no\x1b[2J\nenrolled: y", http.StatusForbidden)
	}))
	defer refuses.Close()
	keygen(t)
	for _, line := range [][]string{{"enroll", refuses.URL + "/enroll#en_abc"}, {"whoami", "--directory", refuses.URL}, {"find", "--directory", refuses.URL}} {
		if _, err := statefs(t, line...); err == nil || hidden(err.Error()) || strings.Contains(err.Error(), "\n") || !strings.Contains(err.Error(), `no\x1b[2J`) {
			t.Errorf("%v: %q", line, err)
		}
	}
}

// http:// is refused before the token leaves, and the flag allows it.
func TestAnEnrollmentOverHTTPNeedsTheFlag(t *testing.T) {
	for _, line := range [][]string{
		{"enroll", "http://192.0.2.1:1/enroll#en_abc"},
		{"enroll", "en_abc", "--directory", "http://192.0.2.1:1"},
		{"login", "http://192.0.2.1:1/enroll#en_abc", "--username", "helper"},
		{"login", "http://192.0.2.1:1/enroll#in_abc"},
	} {
		newMachine(t)
		keygen(t)
		if _, err := statefs(t, line...); err == nil || !strings.Contains(err.Error(), "--allow-http") {
			t.Errorf("%v: %v", line, err)
		}
	}

	// A name that is not of this machine, with nothing between: the dial
	// itself is what fails.
	newMachine(t)
	keygen(t)
	for _, line := range [][]string{{"enroll"}, {"login", "--username", "helper"}} {
		_, err := statefs(t, append(line, "http://directory.nowhere.invalid/enroll#en_abc", "--allow-http")...)
		if err == nil || strings.Contains(err.Error(), "clear text") {
			t.Errorf("%v --allow-http: %v, want the error of the connection", line, err)
		}
	}
}

// With STATEFS_HOME, keygen, enroll and the next command use one key file.
func TestEnrollWithAnotherHome(t *testing.T) {
	home := newMachine(t)
	t.Setenv(contexts.EnvHome, filepath.Join(home, "elsewhere"))
	d := newEnrollServer(t)
	for _, line := range [][]string{{"keygen", "--username", "helper"}, {"enroll", d.link()}} {
		if out, err := statefs(t, line...); err != nil {
			t.Fatalf("%v: %v\n%s", line, err, out)
		}
	}

	_, _ = statefs(t, "whoami")
	if want := []string{"POST /auth/enroll", "POST /auth/token"}; !slices.Equal(d.seen, want) {
		t.Errorf("requests = %v, want %v", d.seen, want)
	}

	if _, err := os.Stat(filepath.Join(home, ".statefs")); err == nil {
		t.Error("something was written to ~/.statefs")
	}
}

// A default directory is not a --directory: login proves a key where its
// file says, and refuses only what a person typed.
func TestLoginWithAKeyFileAndADefault(t *testing.T) {
	newMachine(t)
	own, def := newEnrollServer(t), newEnrollServer(t)
	keygen(t)
	if _, err := statefs(t, "enroll", own.link()); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DIRECTORY_URL", def.URL)
	_, _ = statefs(t, "login", "--identity", contexts.LegacyIdentityPath())
	def.onlyEnrolled(t, 0)
	if want := []string{"POST /auth/enroll", "POST /auth/token"}; !slices.Equal(own.seen, want) {
		t.Errorf("the directory of the key got %v, want %v", own.seen, want)
	}
}

package verbs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/contexts"
	"github.com/quantumwake/statefs/pkg/identityfile"
)

// The default of the build comes before the directory that a key file
// records; with no default, the key file says it.
func TestDirectoryForWithABuildDefault(t *testing.T) {
	saved := DefaultDomain
	DefaultDomain = "build.example"
	t.Cleanup(func() { DefaultDomain = saved })
	t.Setenv("DIRECTORY_URL", "")
	t.Setenv("STATEFS_DOMAIN", "")
	f, err := identityfile.Generate("helper")
	if err != nil {
		t.Fatal(err)
	}

	x := contexts.Context{Identity: filepath.Join(t.TempDir(), "identity")}
	for _, enrolled := range []string{"", "https://directory.own.example"} {
		f.Directory = enrolled
		if err := identityfile.Write(x.Identity, f); err != nil {
			t.Fatal(err)
		}

		DefaultDomain = "build.example"
		if got := DirectoryFor(x); got != "https://directory.build.example" {
			t.Errorf("a key that enrolled with %q uses %s, want the default", enrolled, got)
		}

		DefaultDomain = ""
		if got := DirectoryFor(x); got != enrolled {
			t.Errorf("no default: a key that enrolled with %q uses %q", enrolled, got)
		}
	}
}

// A key with no recorded directory stays with the default of this machine:
// an enrollment with another directory is not recorded.
func TestRecordDirectory(t *testing.T) {
	saved := DefaultDomain
	t.Cleanup(func() { DefaultDomain = saved })
	t.Setenv("DIRECTORY_URL", "")
	t.Setenv("STATEFS_DOMAIN", "")
	const link = "https://directory.own.example"
	for domain, want := range map[string]string{"": link, "own.example": link, "build.example": ""} {
		DefaultDomain = domain
		f, err := identityfile.Generate("helper")
		if err != nil {
			t.Fatal(err)
		}

		path := filepath.Join(t.TempDir(), "identity")
		if err := identityfile.Write(path, f); err != nil {
			t.Fatal(err)
		}

		note, err := recordDirectory(path, f, link)
		if err != nil {
			t.Fatal(err)
		}

		got, err := identityfile.Read(path)
		if err != nil || got.Directory != want || got.PrivateKey != f.PrivateKey {
			t.Errorf("default domain %q: recorded %q (%v), want %q and the same key", domain, got.Directory, err, want)
		}

		if want == "" && !strings.Contains(note, "DIRECTORY_URL="+link) {
			t.Errorf("the note does not say how to use the key: %q", note)
		}
	}
}

// An enrollment URL gives its host in ASCII, and the fragment comes before
// ?token=.
func TestParseEnrollURL(t *testing.T) {
	for raw, want := range map[string][2]string{
		"https://directory.example.com/enroll#en_a":            {"https://directory.example.com", "en_a"},
		"https://directory.example.com/enroll?token=en_b":      {"https://directory.example.com", "en_b"},
		"https://directory.example.com/enroll?token=en_b#en_a": {"https://directory.example.com", "en_a"},
		"https://b\u00fccher.example:8443/enroll#en_a":         {"https://xn--bcher-kva.example:8443", "en_a"},
		"https://directory.ex\u0430mple.com/enroll#en_a":       {"https://directory.xn--exmple-4nf.com", "en_a"}, // a Cyrillic letter
		"http://[::1]:8080/enroll#en_a":                        {"http://[::1]:8080", "en_a"},
		"https://in_house.example/enroll#en_a":                 {"https://in_house.example", "en_a"},
	} {
		directory, token, err := parseEnrollURL(raw)
		if err != nil || directory != want[0] || token != want[1] {
			t.Errorf("%q = %q %q (%v), want %v", raw, directory, token, err, want)
		}
	}

	for _, raw := range []string{"https://a\u202eb.example/enroll#en_a", "ftp://directory.example.com/enroll#en_a", "https:///enroll#en_a", "https://directory.example.com/enroll"} {
		_, _, err := parseEnrollURL(raw)
		if err == nil {
			t.Errorf("%q is accepted", raw)
			continue
		}

		if strings.ContainsRune(err.Error(), '\u202e') {
			t.Errorf("the refusal of %q shows the mark as it is", raw)
		}
	}
}

// The token and the passphrase do not leave this machine in clear text,
// unless a person allows it.
func TestRefuseClearText(t *testing.T) {
	saved := Conn
	t.Cleanup(func() { Conn = saved })
	for _, c := range []struct {
		directory, ingress, domain string
		here                       bool
	}{
		{"https://directory.example.com", "", "", true},
		{"http://127.0.0.1:8080", "", "", true},
		{"http://[::1]:8080", "", "", true},
		{"http://directory.statefs.localhost", "", "", true},
		{"http://directory.example.com", "", "", false},
		{"http://10.0.0.5:8080", "", "", false},
		{"http://localhost.example.com", "", "", false},
		{"http://directory.rig.example", "127.0.0.1:80", "rig.example", true},
		{"http://directory.other.example", "127.0.0.1:80", "rig.example", false},
		{"http://directory.statefs.localhost", "10.0.0.5:80", "statefs.localhost", false},
		{"https://directory.rig.example", "10.0.0.5:80", "rig.example", true},
	} {
		Conn.Ingress, Conn.Domain = c.ingress, c.domain
		err := refuseClearText(c.directory, false)
		if (err == nil) != c.here {
			t.Errorf("%+v: %v", c, err)
		}

		if err != nil && !strings.Contains(err.Error(), "--allow-http") {
			t.Errorf("the refusal does not name the flag: %v", err)
		}

		if err := refuseClearText(c.directory, true); err != nil {
			t.Errorf("%s with the flag: %v", c.directory, err)
		}
	}

	if refuseClearText("directory.example.com", true) == nil {
		t.Error("a directory with no scheme is accepted")
	}
}

// --directory repeats the address of an enrollment URL when scheme, host
// and port are the same, however they are written.
func TestSameAddress(t *testing.T) {
	const link = "https://directory.example.com"
	for named, want := range map[string]bool{
		"https://directory.example.com":        true,
		"https://directory.example.com/":       true,
		" https://directory.example.com ":      true,
		"https://directory.example.com:443":    true,
		"HTTPS://Directory.Example.COM":        true,
		"http://directory.example.com":         false, // the token would travel in the clear
		"https://directory.example.com:8443":   false,
		"https://directory.example.org":        false,
		"https://directory.example.com.evil.x": false,
		"directory.example.com":                false, // no scheme: not an address
		"":                                     false,
		"https://%zz":                          false,
		"https://directory.ex\u0430mple.com":   false, // looks the same
	} {
		if got := sameAddress(named, link); got != want {
			t.Errorf("sameAddress(%q) = %v, want %v", named, got, want)
		}
	}

	if !sameAddress("https://b\u00fccher.example", "https://xn--bcher-kva.example:443") {
		t.Error("the Unicode and the ASCII form of one host are one address")
	}

	if !sameAddress("http://directory.example.com:80", "http://directory.example.com") {
		t.Error("port 80 is the port of http")
	}

	if sameAddress("", "") || sameAddress("directory.example.com", "directory.example.com") {
		t.Error("two values that are no address are not the same address")
	}
}

// The passphrase prompt names the directory that asks for it.
func TestThePassphrasePromptNamesTheDirectory(t *testing.T) {
	d := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"code":"passphrase_required","error":"passphrase required"}`, http.StatusUnauthorized)
	}))
	defer d.Close()
	saved, savedAsk := Conn, askSecret
	t.Cleanup(func() { Conn, askSecret = saved, savedAsk })
	t.Setenv(enrollPassphraseEnv, "")
	Conn.Directory, Conn.Ingress, Conn.Domain = d.URL, "", ""
	var asked []string
	askSecret = func(prompt string) (string, error) { asked = append(asked, prompt); return "", nil }
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	_, _ = redeemWithPassphrase(cmd, client.Redemption{Token: "en_abc", PublicKey: "a2V5", Alg: "ed25519"}, passphraseFlags{})
	if len(asked) != 1 || asked[0] != "passphrase for the enrollment at "+d.URL+": " {
		t.Errorf("prompts = %q", asked)
	}
}

// A directory is not recorded when this machine names another one for the
// key: by a context that uses the key file, or by STATEFS_DIRECTORY. A new
// key from keygen, which nothing names, gets it.
func TestRecordDirectoryWhenTheMachineNamesTheKey(t *testing.T) {
	saved := DefaultDomain
	t.Cleanup(func() { DefaultDomain = saved })
	DefaultDomain = ""
	const link, other = "https://directory.own.example", "https://directory.other.example"
	for name, c := range map[string]struct {
		context, env string
		elsewhere    bool // the context uses another key file
		link         bool // the context names the key file through a link
		relative     bool // --identity is a relative path
		want         string
	}{
		"a new key":                         {want: link},
		"a context of the same directory":   {context: link + "/", want: link},
		"a context of another directory":    {context: other},
		"a context of another key file":     {context: other, elsewhere: true, want: link},
		"STATEFS_DIRECTORY of the same one": {env: link, want: link},
		"STATEFS_DIRECTORY of another one":  {env: other},
		"a context with no directory":       {context: "", want: link},
		"a context through a link":          {context: other, link: true},
		"a relative --identity":             {context: other, relative: true},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv(contexts.EnvHome, home)
			t.Setenv("DIRECTORY_URL", "")
			t.Setenv("STATEFS_DOMAIN", "")
			t.Setenv("STATEFS_DIRECTORY", c.env)
			path := filepath.Join(home, "identity")
			f, err := identityfile.Generate("helper")
			if err != nil {
				t.Fatal(err)
			}

			if err := identityfile.Write(path, f); err != nil {
				t.Fatal(err)
			}

			if name != "a new key" && c.env == "" {
				cfg, _ := contexts.Load()
				used := "identity" // relative to the home folder, as login writes it
				if c.elsewhere {
					used = filepath.Join(home, "another.key")
				}

				if c.link {
					used = filepath.Join(home, "via-link")
					if err := os.Symlink(path, used); err != nil {
						t.Fatal(err)
					}
				}

				cfg.Set("person", contexts.Context{Kind: contexts.KindTenant, Directory: c.context, Identity: used})
				if err := cfg.Save(); err != nil {
					t.Fatal(err)
				}
			}

			given := path
			if c.relative {
				t.Chdir(home)
				given = "identity"
			}

			note, err := recordDirectory(given, f, link)
			if err != nil {
				t.Fatal(err)
			}

			got, _ := identityfile.Read(path)
			if got.Directory != c.want {
				t.Errorf("recorded %q, want %q (%s)", got.Directory, c.want, note)
			}

			if c.want == "" && c.env == "" && !strings.Contains(note, "the context person uses this key with "+other) {
				t.Errorf("the note does not name the context: %q", note)
			}

			if c.want == "" && !strings.Contains(note, other) {
				t.Errorf("the note does not name the other directory: %q", note)
			}
		})
	}

}

// When the contexts cannot be read, the machine cannot tell which directory
// uses the key, and nothing is recorded.
func TestRecordNothingWhenTheContextsCannotBeRead(t *testing.T) {
	saved := DefaultDomain
	t.Cleanup(func() { DefaultDomain = saved })
	DefaultDomain = ""
	home := t.TempDir()
	t.Setenv(contexts.EnvHome, home)
	t.Setenv("DIRECTORY_URL", "")
	t.Setenv("STATEFS_DOMAIN", "")
	t.Setenv("STATEFS_DIRECTORY", "")
	if err := os.WriteFile(contexts.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(home, "identity")
	f, err := identityfile.Generate("helper")
	if err != nil {
		t.Fatal(err)
	}

	if err := identityfile.Write(path, f); err != nil {
		t.Fatal(err)
	}

	note, err := recordDirectory(path, f, "https://directory.own.example")
	if err != nil {
		t.Fatal(err)
	}

	got, _ := identityfile.Read(path)
	if got.Directory != "" || !strings.Contains(note, "the contexts cannot be read") {
		t.Errorf("recorded %q: %q", got.Directory, note)
	}
}

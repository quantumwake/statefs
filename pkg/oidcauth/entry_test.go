package oidcauth

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// statefsRun runs command the way the statefs Go client runs
// IDTokenCommand (client/credentials.go idToken): /bin/sh -c, stdin
// closed, 30 s timeout, WaitDelay 2 s, stdout capped at 64 KiB, stderr at
// 1 KiB, then the token trimmed and refused if empty or holding
// whitespace. It answers the token, the raw stdout, stderr and the exit
// code, so a test can hold RunIDToken to every part of that contract.
func statefsRun(t *testing.T, command string, env []string) (token, stdout, stderr string, exit int, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.WaitDelay = 2 * time.Second
	runErr := cmd.Run()
	exit = cmd.ProcessState.ExitCode()

	switch {
	case errors.Is(runErr, exec.ErrWaitDelay):
		return "", out.String(), errOut.String(), exit, errors.New("left a background process holding its output")
	case ctx.Err() != nil:
		return "", out.String(), errOut.String(), exit, errors.New("did not finish within 30s")
	case runErr != nil:
		return "", out.String(), errOut.String(), exit, runErr
	case out.Len() > 64<<10:
		return "", out.String(), errOut.String(), exit, errors.New("printed more than a token")
	}

	if errOut.Len() > 1<<10 {
		t.Errorf("stderr is %d bytes; the statefs client keeps only the first KiB", errOut.Len())
	}

	tok := strings.TrimSpace(out.String())
	if tok == "" || strings.ContainsAny(tok, " \t\r\n") {
		return "", out.String(), errOut.String(), exit, errors.New("not exactly one token")
	}

	return tok, out.String(), errOut.String(), exit, nil
}

func TestRunIDTokenMeetsTheStatefsClientContract(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the statefs client runs the command through /bin/sh")
	}

	// The command exactly as a tool configures it, with the test binary
	// standing in for the tool (TestMain dispatches on the env).
	command := IDTokenCommand("statefs", os.Args[0], "auth", "id-token", "--context", "test")

	t.Run("signed in", func(t *testing.T) {
		f := newFakeIdP(t)
		c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
		signIn(t, c)
		stored, _ := c.store.load()

		tok, stdout, stderr, exit, err := statefsRun(t, command, childEnv("entry", f, filepath.Dir(c.store.dir)))
		if err != nil {
			t.Fatalf("%v (exit %d): %s", err, exit, stderr)
		}

		if exit != ExitOK || tok != stored.IDToken || stdout != stored.IDToken+"\n" || stderr != "" {
			t.Fatalf("exit %d, stdout is one token and a newline: %v, stderr %q", exit, stdout == stored.IDToken+"\n", stderr)
		}
	})

	t.Run("stale, refreshed", func(t *testing.T) {
		f := newFakeIdP(t)
		c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
		signInStale(t, f, c)

		tok, _, stderr, exit, err := statefsRun(t, command, childEnv("entry", f, filepath.Dir(c.store.dir)))
		if err != nil || exit != ExitOK || f.refreshes.Load() != 1 {
			t.Fatalf("%v (exit %d, refreshes %d): %s", err, exit, f.refreshes.Load(), stderr)
		}

		stored, _ := c.store.load()
		if tok != stored.IDToken {
			t.Fatal("the printed token is not the refreshed one")
		}
	})

	t.Run("never signed in", func(t *testing.T) {
		f := newFakeIdP(t)
		_, stdout, stderr, exit, err := statefsRun(t, command, childEnv("entry", f, t.TempDir()))
		if err == nil || exit != ExitSignInRequired || stdout != "" {
			t.Fatalf("err %v, exit %d, stdout %q", err, exit, stdout)
		}

		if !strings.Contains(stderr, "statefs login --context test") || strings.Count(stderr, "\n") != 1 {
			t.Fatalf("stderr should be one line naming the login command: %q", stderr)
		}

		if f.requests.Load() != 0 {
			t.Fatal("no sign-in, yet the provider was called")
		}
	})

	t.Run("refresh refused", func(t *testing.T) {
		f := newFakeIdP(t)
		c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
		signInStale(t, f, c)
		f.mu.Lock()
		for rt := range f.live {
			f.revoked[f.live[rt]] = true
		}
		f.mu.Unlock()

		_, stdout, stderr, exit, err := statefsRun(t, command, childEnv("entry", f, filepath.Dir(c.store.dir)))
		if err == nil || exit != ExitSignInRequired || stdout != "" {
			t.Fatalf("err %v, exit %d, stdout %q", err, exit, stdout)
		}

		assertNoTokens(t, f, "stderr", stderr)
		if _, err := c.store.load(); !errors.Is(err, errNoTokens) {
			t.Fatal("invalid_grant left the store in place")
		}
	})

	t.Run("provider unreachable", func(t *testing.T) {
		f := newFakeIdP(t)
		c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
		signInStale(t, f, c)
		env := childEnv("entry", f, filepath.Dir(c.store.dir))
		f.srv.Close()

		_, stdout, stderr, exit, err := statefsRun(t, command, env)
		if err == nil || exit != ExitFailure || stdout != "" {
			t.Fatalf("err %v, exit %d, stdout %q", err, exit, stdout)
		}

		assertNoTokens(t, f, "stderr", stderr)
		if _, err := c.store.load(); err != nil {
			t.Fatalf("a network failure must keep the sign-in: %v", err)
		}
	})
}

func TestIDTokenCommandQuotesForTheShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("/bin/sh")
	}

	dir := filepath.Join(t.TempDir(), "my tools")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// A stand-in that prints the arguments it was given, one per line.
	argv := "#!/bin/sh\nprintf '%s\\n' \"$0\" \"$@\"\n"
	self := filepath.Join(dir, "it's parley")
	if err := os.WriteFile(self, []byte(argv), 0o700); err != nil {
		t.Fatal(err)
	}

	run := func(path string) string {
		cmd := exec.Command("/bin/sh", "-c", IDTokenCommand("parley", self, "auth", "id-token", "--profile", "my profile"))
		cmd.Env = []string{"PATH=" + path}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}

		return string(out)
	}

	want := strings.Join([]string{self, "auth", "id-token", "--profile", "my profile"}, "\n") + "\n"
	if got := run("/usr/bin:/bin"); got != want {
		t.Fatalf("argv = %q, want %q", got, want)
	}

	// The recorded binary is gone (an upgrade, a go run): parley from PATH.
	onPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(onPath, "parley"), []byte(argv), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(self); err != nil {
		t.Fatal(err)
	}

	want = strings.Join([]string{filepath.Join(onPath, "parley"), "auth", "id-token", "--profile", "my profile"}, "\n") + "\n"
	if got := run(onPath + ":/usr/bin:/bin"); got != want {
		t.Fatalf("fallback argv = %q, want %q", got, want)
	}
}

func TestRunIDTokenInProcess(t *testing.T) {
	f := newFakeIdP(t)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	var stdout, stderr bytes.Buffer
	if code := RunIDToken(context.Background(), c, &stdout, &stderr, "parley login"); code != ExitSignInRequired || stdout.Len() != 0 {
		t.Fatalf("code %d, stdout %q", code, stdout.String())
	}

	signIn(t, c)
	stdout.Reset()
	stderr.Reset()
	if code := RunIDToken(context.Background(), c, &stdout, &stderr, "parley login"); code != ExitOK || strings.Count(stdout.String(), "\n") != 1 || stderr.Len() != 0 {
		t.Fatalf("code %d, stderr %q", code, stderr.String())
	}
}

package verbs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/contexts"
)

// TokenFromSurface reads registerToken from the chart's Secret through
// kubectl — here a fake that logs its argv, so no cluster is touched.
func TestTokenFromSurfaceReadsTheSecret(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "argv")
	fake := filepath.Join(dir, "kubectl")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\nprintf '{\"data\":{\"registerToken\":\"%s\"}}' \"$(printf tok | base64)\"\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	kubectl, Surface, Conn.Token = fake, &contexts.Surface{Kind: "kube", KubeContext: "kind-fake", Namespace: "statefs"}, ""
	t.Cleanup(func() { kubectl, Surface, Conn.Token = "kubectl", nil, "" })

	if err := TokenFromSurface(); err != nil || Conn.Token != "tok" {
		t.Fatalf("token %q, err %v", Conn.Token, err)
	}

	argv, _ := os.ReadFile(log)
	if got := strings.TrimSpace(string(argv)); got != "--context kind-fake -n statefs get secret statefs-secrets -o json" {
		t.Fatalf("kubectl argv %q", got)
	}
}

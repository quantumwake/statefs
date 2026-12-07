package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// module is the root module's path; every statefs package starts with it.
const module = "github.com/quantumwake/statefs"

// apacheLicensed is every statefs package that carries Apache-2.0
// (LICENSING.md): the Go client, what it imports, and the client-layer
// packages any application may import on their own (pkg/oidcauth,
// pkg/procsession; docs/design/identity-home.md section 2). The rest of
// the repository is AGPL-3.0-only. An import outside this set would make
// one of them AGPL in fact while its LICENSE file says Apache-2.0, so
// this test stops that change instead of a reviewer having to notice it.
var apacheLicensed = map[string]bool{
	module + "/client":           true,
	module + "/pkg/assertion":    true,
	module + "/pkg/identityfile": true,
	module + "/pkg/oidcauth":     true,
	module + "/pkg/procsession":  true,
	module + "/pkg/ticket":       true,
	module + "/pkg/types":        true,
}

// outsideSet answers the statefs packages in deps that are not in set.
// Third-party modules are not judged here; go.mod review covers them.
func outsideSet(deps []string, set map[string]bool) []string {
	var out []string
	for _, pkg := range deps {
		if !strings.HasPrefix(pkg, module+"/") || set[pkg] {
			continue
		}

		out = append(out, pkg)
	}

	return out
}

// listDeps is `go list -deps pkg`, or a skip when go is unavailable.
func listDeps(t *testing.T, pkg string) []string {
	t.Helper()
	out, err := exec.Command("go", "list", "-deps", pkg).Output()
	if err != nil {
		t.Skipf("go list unavailable: %v", err)
	}

	return strings.Fields(string(out))
}

// Every Apache-2.0 package imports only Apache-2.0 statefs packages.
func TestApacheLicensedPackagesImportOnlyApacheLicensedPackages(t *testing.T) {
	for pkg := range apacheLicensed {
		for _, bad := range outsideSet(listDeps(t, pkg), apacheLicensed) {
			t.Errorf("%s now depends on %s, which is AGPL-3.0-only: keep it Apache-2.0 (move the code into an Apache-2.0 package, or update LICENSING.md and this list on purpose)", pkg, bad)
		}
	}
}

// The check is not vacuous: an AGPL package's closure fails it.
func TestLicenseCheckFailsOutsideTheSet(t *testing.T) {
	bad := outsideSet(listDeps(t, module+"/pkg/engine"), apacheLicensed)
	if len(bad) == 0 {
		t.Fatal("pkg/engine (AGPL-3.0) passed the Apache-2.0 import check: the check finds nothing")
	}

	if got := outsideSet([]string{module + "/client", module + "/pkg/contexts", "golang.org/x/sys/unix"}, apacheLicensed); len(got) != 1 || got[0] != module+"/pkg/contexts" {
		t.Fatalf("outsideSet = %v, want only pkg/contexts", got)
	}
}

// Each Apache-2.0 directory carries its own Apache LICENSE file, and
// LICENSING.md names it.
func TestApacheLicensedDirectoriesCarryLicenseAndAreListed(t *testing.T) {
	root := ".."
	licensing, err := os.ReadFile(filepath.Join(root, "LICENSING.md"))
	if err != nil {
		t.Fatal(err)
	}

	for pkg := range apacheLicensed {
		dir := strings.TrimPrefix(pkg, module+"/")
		raw, err := os.ReadFile(filepath.Join(root, dir, "LICENSE"))
		if err != nil {
			t.Errorf("%s: no LICENSE file: %v", dir, err)
			continue
		}

		if !strings.Contains(string(raw), "Apache License") || !strings.Contains(string(raw), "Version 2.0") {
			t.Errorf("%s/LICENSE is not the Apache License 2.0", dir)
		}

		if !strings.Contains(string(licensing), "("+dir+")") {
			t.Errorf("LICENSING.md does not name %s in its Apache-2.0 row", dir)
		}
	}
}

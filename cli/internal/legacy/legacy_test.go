package legacy

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestInvoked(t *testing.T) {
	for in, want := range map[string]string{"/usr/local/bin/sfsctl": "sfsctl", "statefsadm.exe": "statefsadm", "SFSADM.EXE": "sfsadm", "statefs-admin": "statefs-admin"} {
		if got := Invoked(in); got != want {
			t.Errorf("Invoked(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNotice(t *testing.T) {
	if Notice("statefs", nil) != "" || Notice("statefs-admin", nil) != "" {
		t.Fatal("a current name printed a notice")
	}

	if got := Notice("sfsctl", nil); got != "sfsctl is now `statefs`; this name is removed in the next release" {
		t.Fatalf("sfsctl: %q", got)
	}

	find := Moved("namespaces find", &cobra.Command{Use: "find"})
	got := Notice("sfsadm", find)
	if got != "sfsadm is now `statefs-admin` (`sfsadm find` is `statefs-admin namespaces find`); this name is removed in the next release" {
		t.Fatalf("sfsadm find: %q", got)
	}

	if !find.Hidden || strings.Count(got, "\n") != 0 {
		t.Fatal("a moved verb must be hidden and the notice one line")
	}
}

func TestRemovedTakesAnyFlags(t *testing.T) {
	root := &cobra.Command{Use: "statefs-admin"}
	root.AddCommand(Removed("s3", ChartValues))
	root.SetArgs([]string{"s3", "probe", "--bucket", "b", "--path-style"})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "chart values") {
		t.Fatalf("got %v", err)
	}
}

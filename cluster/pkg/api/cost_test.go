package api

import (
	"os"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"golang.org/x/crypto/bcrypt"
)

func TestMain(m *testing.M) {
	auth.UseMinCostForTests()
	os.Exit(m.Run())
}

// TestUnknownUserHashUsesTheSameCost checks the refused-sign-in hash.
// It uses HashPassword, so its cost matches a real hash, including in a test.
func TestUnknownUserHashUsesTheSameCost(t *testing.T) {
	real, err := auth.HashPassword("a-real-password")
	if err != nil {
		t.Fatal(err)
	}
	realCost, err := bcrypt.Cost([]byte(real))
	if err != nil {
		t.Fatal(err)
	}

	dummyCost, err := bcrypt.Cost([]byte(unknownUserHash()))
	if err != nil {
		t.Fatal(err)
	}
	if dummyCost != realCost {
		t.Fatalf("dummy cost %d, real cost %d", dummyCost, realCost)
	}
	if realCost != bcrypt.MinCost {
		t.Fatalf("test hash cost %d, want the minimum %d", realCost, bcrypt.MinCost)
	}
}

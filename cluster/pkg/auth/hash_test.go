package auth

import (
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// TestHashPasswordUsesTheDefaultCost hashes once with no test setting.
// The cost stays at the default. This test does not call UseMinCostForTests.
func TestHashPasswordUsesTheDefaultCost(t *testing.T) {
	if got := int(passwordCost.Load()); got != bcrypt.DefaultCost {
		t.Fatalf("cost %d, want the default %d", got, bcrypt.DefaultCost)
	}

	hash, err := HashPassword("statefs-default-cost")
	if err != nil {
		t.Fatal(err)
	}

	cost, err := bcrypt.Cost([]byte(hash))
	if err != nil {
		t.Fatal(err)
	}
	if cost != bcrypt.DefaultCost {
		t.Fatalf("hash cost %d, want the default %d", cost, bcrypt.DefaultCost)
	}
}

// Shared credential helpers for the store-backed providers.
package auth

import (
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// passwordCost is the bcrypt cost of every hash this process makes.
// It starts at the default cost. A test may set the minimum cost
// before the first hash. Production has no environment variable,
// no flag, and no configuration field that changes this cost.
var passwordCost atomic.Int32

func init() {
	passwordCost.Store(int32(bcrypt.DefaultCost))
}

// HashPassword is the management API's hashing half.
func HashPassword(password string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), int(passwordCost.Load()))
	return string(b), err
}

// UseMinCostForTests sets the bcrypt cost to the minimum.
// A test calls it once, before the first hash.
// A production process panics. The call is not a configuration field.
func UseMinCostForTests() {
	if !testing.Testing() {
		panic("UseMinCostForTests is only for a test")
	}
	passwordCost.Store(int32(bcrypt.MinCost))
}

// cutCredential splits "user:pass" (shared with the env-static provider).
func cutCredential(credential string) (user, pass string, ok bool) {
	for i := 0; i < len(credential); i++ {
		if credential[i] == ':' {
			return credential[:i], credential[i+1:], true
		}
	}

	return "", "", false
}

// CheckPassword is the exchange's verification half.
func CheckPassword(hash, password string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

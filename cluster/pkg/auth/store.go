// Shared credential helpers for the store-backed providers.
package auth

import "golang.org/x/crypto/bcrypt"

// HashPassword is the management API's hashing half.
func HashPassword(password string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(b), err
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

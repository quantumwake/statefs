package localdevidp

import (
	"crypto/hmac"
	"crypto/sha256"
)

func hmacSHA256(key []byte, signing string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(signing))
	return mac.Sum(nil)
}

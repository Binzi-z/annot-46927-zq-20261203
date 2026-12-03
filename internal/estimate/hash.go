package estimate

import (
	"crypto/sha256"
	"encoding/hex"
)

func hashBytes(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

func hashString(s string) string {
	return hex.EncodeToString(hashBytes([]byte(s)))
}

package redact

import (
	"crypto/sha256"
	"encoding/hex"
)

// UserID returns a short stable hash representation of a user ID suitable for logs.
func UserID(userID string) string {
	if userID == "" {
		return "<empty>"
	}
	sum := sha256.Sum256([]byte(userID))
	return "u:" + hex.EncodeToString(sum[:4])
}

package authheader

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strings"
)

// TokenHash is the SHA-256 of the bearer token that one service of our own
// sends to one internal endpoint; the token itself never goes into backend
// config. The zero value is disabled and accepts nothing.
type TokenHash struct {
	sum []byte
}

// ParseTokenHash validates the config value named key. An empty value (after
// trimming) is disabled; otherwise it must be exactly 64 hex characters in
// either case. Errors name the key but never repeat its value.
func ParseTokenHash(key, value string) (TokenHash, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return TokenHash{}, nil
	}
	if len(value) != 2*sha256.Size {
		return TokenHash{}, fmt.Errorf("%s must be %d hex characters, got %d", key, 2*sha256.Size, len(value))
	}
	sum, err := hex.DecodeString(value)
	if err != nil {
		return TokenHash{}, fmt.Errorf("%s must be hex", key)
	}
	return TokenHash{sum: sum}, nil
}

// Enabled reports whether a hash is configured.
func (h TokenHash) Enabled() bool {
	return len(h.sum) == sha256.Size
}

// Authorize checks "Authorization: Bearer <token>" against the hash in
// constant time. Exactly one Authorization header is accepted. It returns ""
// on success, otherwise the reason to log: "missing", "multiple", "malformed"
// or "mismatch". No reason carries a credential.
func (h TokenHash) Authorize(headers [][]byte) string {
	switch len(headers) {
	case 0:
		return "missing"
	case 1:
	default:
		return "multiple"
	}
	header := string(headers[0])
	if strings.TrimSpace(header) == "" {
		return "missing"
	}
	token, ok := ExtractBearerToken(header)
	if !ok {
		return "malformed"
	}
	sum := sha256.Sum256([]byte(token))
	if !h.Enabled() || subtle.ConstantTimeCompare(sum[:], h.sum) != 1 {
		return "mismatch"
	}
	return ""
}

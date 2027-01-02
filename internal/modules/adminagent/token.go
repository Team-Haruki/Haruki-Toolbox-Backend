package adminagent

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
)

const (
	// tokenPrefix tells a token apart in a leak scan and in utils/redact.
	tokenPrefix = "hta_"
	tokenBytes  = 32

	tokenLifetimeDays = 7
	tokenLifetime     = tokenLifetimeDays * 24 * time.Hour
	maxActiveTokens   = 2
	maxTokenNameRunes = 64
	// endedTokensShownFor is how long a token stays in the list of its owner
	// after it has expired or was revoked.
	endedTokensShownFor = 30 * 24 * time.Hour
)

// Scope is one permission of a token.
type Scope string

// A scope is added here together with the first tool that asks for it, so that no
// token holds a permission whose meaning its owner has not seen.
const (
	ScopeTicketsRead   Scope = "tickets:read"
	ScopeTicketsReply  Scope = "tickets:reply"
	ScopeUsersDiagnose Scope = "users:diagnose"
	// ScopeRequestsCreate lets the agent propose changes. Nothing lets it decide.
	ScopeRequestsCreate Scope = "requests:create"
)

// scopes are what an administrator can choose from, in this order.
var scopes = []Scope{ScopeTicketsRead, ScopeTicketsReply, ScopeUsersDiagnose, ScopeRequestsCreate}

// chosenScopes returns the scopes named in raw, each once and in the usual
// order. ok is false when there is none or one that nobody knows.
func chosenScopes(raw []string) (chosen []Scope, ok bool) {
	for _, name := range raw {
		if !slices.Contains(scopes, Scope(name)) {
			return nil, false
		}
	}
	for _, scope := range scopes {
		if slices.Contains(raw, string(scope)) {
			chosen = append(chosen, scope)
		}
	}
	return chosen, len(chosen) > 0
}

// newToken returns a token and what is stored of it.
func newToken() (token, hash string) {
	random := make([]byte, tokenBytes)
	_, _ = rand.Read(random) // never fails: crypto/rand ends the process instead
	token = tokenPrefix + base64.RawURLEncoding.EncodeToString(random)
	return token, hashToken(token)
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// hasTokenForm reports whether newToken could have made this.
func hasTokenForm(token string) bool {
	encoded, ok := strings.CutPrefix(token, tokenPrefix)
	if !ok || len(encoded) != base64.RawURLEncoding.EncodedLen(tokenBytes) {
		return false
	}
	random, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	return err == nil && len(random) == tokenBytes
}

type tokenStatus string

const (
	tokenActive  tokenStatus = "active"
	tokenExpired tokenStatus = "expired"
	tokenRevoked tokenStatus = "revoked"
)

func statusOf(row *postgresql.AdminAgentToken, now time.Time) tokenStatus {
	switch {
	case row.RevokedAt != nil:
		return tokenRevoked
	case !now.Before(row.ExpiresAt):
		return tokenExpired
	default:
		return tokenActive
	}
}

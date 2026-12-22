package identity

import "strings"

// NormalizeEmail trims surrounding spaces and lower-cases the address.
func NormalizeEmail(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// unconfirmedEmailDomain is under .invalid, which no mail server can have
// (RFC 2606). The SMTP client sends nothing there.
const unconfirmedEmailDomain = "@unconfirmed.invalid"

// UnconfirmedEmail stands in users.email, which is unique and never empty, for
// an account whose stored address now belongs to somebody else while its own
// new one is not verified yet.
func UnconfirmedEmail(userID string) string {
	return NormalizeEmail(userID) + unconfirmedEmailDomain
}

// ConfirmedEmail is the address in users.email, or "" when it only holds an
// UnconfirmedEmail. Use it wherever the address is shown to others as the one of
// the account.
func ConfirmedEmail(stored string) string {
	if strings.HasSuffix(NormalizeEmail(stored), unconfirmedEmailDomain) {
		return ""
	}
	return stored
}

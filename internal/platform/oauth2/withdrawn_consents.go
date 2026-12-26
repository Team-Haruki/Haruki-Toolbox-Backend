package oauth2

import (
	"context"
	"strings"
	"time"

	"encoding/json/jsontext"
	json "encoding/json/v2"
)

// Members of session.access_token that name the consent behind a token.
const (
	ConsentGrantedAtClaim = "granted_at" // milliseconds since 1970
	ConsentRequestIDClaim = "consent_request_id"
)

// ConsentWithdrawals remembers for a while which consents were withdrawn. Hydra
// itself only knows those whose code it has given out: the answer to a consent
// travels through the browser first, and once a withdrawal has deleted the
// record of its use, Hydra takes the same answer again.
type ConsentWithdrawals interface {
	MarkConsentsWithdrawn(ctx context.Context, subject, clientID, consentRequestID string, at time.Time) error
	ConsentsWithdrawnAt(ctx context.Context, subject, clientID, consentRequestID string) (time.Time, error)
}

// MarkConsentsWithdrawn records a withdrawal of now. The parts that are not
// empty say of which consents: of a subject, of a client, or a single one.
func (c *HydraConfig) MarkConsentsWithdrawn(ctx context.Context, subject, clientID, consentRequestID string) error {
	if c == nil || c.withdrawals == nil {
		return nil
	}
	return c.withdrawals.MarkConsentsWithdrawn(ctx, subject, clientID, consentRequestID, time.Now())
}

// WithdrawnConsent reports whether the consent behind an access token that Hydra
// has just issued had been withdrawn before, and its request ID if it is known.
func (c *HydraConfig) WithdrawnConsent(ctx context.Context, accessToken string) (consentRequestID string, withdrawn bool, err error) {
	if c == nil || c.withdrawals == nil {
		return "", false, nil
	}
	token, err := introspectHydraToken(ctx, c, accessToken)
	if err != nil {
		return "", false, err
	}
	if !token.Active {
		return "", false, nil // withdrawn since, by Hydra as well
	}
	consentRequestID, grantedAt := consentOfToken(token.Ext)
	at, err := c.withdrawals.ConsentsWithdrawnAt(ctx, strings.TrimSpace(token.Subject), strings.TrimSpace(token.ClientID), consentRequestID)
	if err != nil {
		return "", false, err
	}
	return consentRequestID, !at.IsZero() && !grantedAt.After(at), nil
}

// consentOfToken reads the consent from the session of a token. A consent
// without a time counts as older than every withdrawal.
func consentOfToken(ext jsontext.Value) (consentRequestID string, grantedAt time.Time) {
	var session struct {
		GrantedAt        jsontext.Value `json:"granted_at"`
		ConsentRequestID jsontext.Value `json:"consent_request_id"`
	}
	if len(ext) == 0 || json.Unmarshal(ext, &session) != nil {
		return "", time.Time{}
	}
	if len(session.ConsentRequestID) > 0 && json.Unmarshal(session.ConsentRequestID, &consentRequestID) != nil {
		consentRequestID = ""
	}
	var milliseconds int64
	if len(session.GrantedAt) == 0 || json.Unmarshal(session.GrantedAt, &milliseconds) != nil || milliseconds <= 0 {
		return consentRequestID, time.Time{}
	}
	return consentRequestID, time.UnixMilli(milliseconds)
}

package api

import (
	"context"
	"net/http"
	"strings"
	"time"
)

type kratosRequestMetadataKey struct{}

type kratosRequestMetadata struct {
	UserAgent string
	ClientIP  string
}

func WithHTTPRequestMetadata(ctx context.Context, userAgent string, clientIP string) context.Context {
	return context.WithValue(ctx, kratosRequestMetadataKey{}, kratosRequestMetadata{
		UserAgent: strings.TrimSpace(userAgent),
		ClientIP:  strings.TrimSpace(clientIP),
	})
}

type kratosRequestMetadataTransport struct {
	base http.RoundTripper
}

func (t *kratosRequestMetadataTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	clone := req.Clone(req.Context())
	if metadata, ok := clone.Context().Value(kratosRequestMetadataKey{}).(kratosRequestMetadata); ok {
		if metadata.UserAgent != "" && strings.TrimSpace(clone.Header.Get("User-Agent")) == "" {
			clone.Header.Set("User-Agent", metadata.UserAgent)
		}
		if metadata.ClientIP != "" {
			if strings.TrimSpace(clone.Header.Get("X-Forwarded-For")) == "" {
				clone.Header.Set("X-Forwarded-For", metadata.ClientIP)
			}
			if strings.TrimSpace(clone.Header.Get("X-Real-IP")) == "" {
				clone.Header.Set("X-Real-IP", metadata.ClientIP)
			}
		}
	}
	return base.RoundTrip(clone)
}

type resolvedKratosSession struct {
	SessionID      string
	AssuranceLevel string
	UserID         string
	IdentityID     string
	Email          string
	DisplayName    *string
	EmailVerified  *bool
}

type kratosSessionWhoamiResponse struct {
	ID             string               `json:"id"`
	AssuranceLevel string               `json:"authenticator_assurance_level"`
	Active         bool                 `json:"active"`
	Identity       kratosIdentityRecord `json:"identity"`
}

type kratosAdminSessionRecord struct {
	Identity struct {
		ID string `json:"id"`
	} `json:"identity"`
	ID              string     `json:"id"`
	Active          bool       `json:"active"`
	AssuranceLevel  string     `json:"authenticator_assurance_level"`
	IssuedAt        *time.Time `json:"issued_at"`
	ExpiresAt       *time.Time `json:"expires_at"`
	AuthenticatedAt *time.Time `json:"authenticated_at"`
}

// KratosSession is what Kratos itself says about an active session.
type KratosSession struct {
	ID         string
	IdentityID string
	// AssuranceLevel is aal1 or aal2. It does not tell when a second factor was
	// used.
	AssuranceLevel string
	IssuedAt       time.Time // when it began
	// AuthenticatedAt is when its user last signed in, a refresh or a second
	// factor included.
	AuthenticatedAt time.Time
	ExpiresAt       time.Time
}

type kratosIdentityRecord struct {
	ID                  string                   `json:"id"`
	Traits              map[string]any           `json:"traits"`
	VerifiableAddresses []kratosVerifiableRecord `json:"verifiable_addresses"`
	// Credentials lists the identity's login methods by type (password,
	// oidc, passkey, ...). The admin API omits their secret configuration.
	Credentials map[string]kratosCredentialRecord `json:"credentials"`
}

type kratosCredentialRecord struct {
	Type        string     `json:"type"`
	Identifiers []string   `json:"identifiers"`
	UpdatedAt   *time.Time `json:"updated_at"`
}

type kratosVerifiableRecord struct {
	Value    string `json:"value"`
	Verified bool   `json:"verified"`
	Status   string `json:"status"`
}

type kratosFlowResponse struct {
	ID string `json:"id"`
}

type kratosAuthSubmitResponse struct {
	SessionToken string `json:"session_token"`
	Session      struct {
		ID string `json:"id"`
	} `json:"session"`
}

type kratosRecoveryFlowSubmitResponse struct {
	State        string                   `json:"state"`
	ContinueWith []kratosContinueWithItem `json:"continue_with"`
}

type kratosContinueWithItem struct {
	Action          string `json:"action"`
	OrySessionToken string `json:"ory_session_token"`
}

type kratosErrorPayload struct {
	Error *struct {
		Reason string `json:"reason"`
		Text   string `json:"text"`
	} `json:"error"`
	UI *struct {
		Messages []struct {
			Text string `json:"text"`
		} `json:"messages"`
	} `json:"ui"`
}

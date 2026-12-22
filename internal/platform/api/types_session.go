package api

import (
	"context"
	"net/http"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"

	"github.com/redis/go-redis/v9"
)

type KratosSessionInfo struct {
	ID        string
	Active    bool
	ExpiresAt *time.Time
}

type SessionHandler struct {
	RedisClient *redis.Client

	SessionProvider string

	AuthProxyEnabled             bool
	AuthProxyTrustedHeader       string
	AuthProxyTrustedValue        string
	AuthProxySubjectHeader       string
	AuthProxyNameHeader          string
	AuthProxyEmailHeader         string
	AuthProxyEmailVerifiedHeader string
	AuthProxyUserIDHeader        string
	AuthProxySessionHeader       string

	// AuthProxyPreviousTrustedValue is accepted besides AuthProxyTrustedValue
	// while the secret is being changed; empty otherwise.
	AuthProxyPreviousTrustedValue string

	KratosPublicURL         string
	KratosAdminURL          string
	KratosSessionHeader     string
	KratosSessionCookie     string
	KratosAutoLinkByEmail   bool
	KratosAutoProvisionUser bool
	KratosRequestTimeout    time.Duration
	KratosHTTPClient        *http.Client

	// trustedBrowserOrigins is empty until ConfigureTrustedBrowserOrigins: no
	// page may then change state with the browser session.
	trustedBrowserOrigins []string

	// SessionsRevoked, when set, finishes RevokeKratosSessionsByIdentityID for
	// an identity that has no session left. Its error is that of the revocation.
	SessionsRevoked func(ctx context.Context, identityID string) error

	DBClient               *postgresql.Client
	KratosIdentityResolver func(ctx context.Context, identityID string, email string) (string, error)
}

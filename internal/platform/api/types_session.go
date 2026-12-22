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

	// SessionsRevoked, when set, is told the identity whose sessions
	// RevokeKratosSessionsByIdentityID has ended.
	SessionsRevoked func(ctx context.Context, identityID string)

	DBClient               *postgresql.Client
	KratosIdentityResolver func(ctx context.Context, identityID string, email string) (string, error)
}

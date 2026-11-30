package upload

import (
	"context"
	"time"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"

	"github.com/redis/go-redis/v9"
)

// The game put its API behind an AWS WAF CAPTCHA. A valid token is a shared,
// per-server resource: once a human has solved the challenge from this
// backend's inherit egress, the issued x-aws-waf-token is reused for every
// inherit call to that server until it expires. It is kept in Redis so all
// replicas share it, and injected into each session at creation, so a job
// only meets the 405 captcha challenge when no valid token is cached.
const (
	inheritWAFTokenKeyPrefix = "inherit:waf-token:"
	// inheritWAFTokenTTL caps how long a cached token is reused. AWS WAF's
	// default CAPTCHA immunity is 300s; 4 minutes stays safely inside it, so
	// an expiring token is re-solved rather than sent stale.
	inheritWAFTokenTTL = 4 * time.Minute
)

func inheritWAFTokenKey(server harukiUtils.SupportedInheritUploadServer) string {
	return inheritWAFTokenKeyPrefix + string(server)
}

// wafToken returns the cached AWS WAF token for server, or "" when none is
// cached or Redis cannot answer.
func (s *inheritService) wafToken(ctx context.Context, server harukiUtils.SupportedInheritUploadServer) string {
	if s.redis == nil {
		return ""
	}
	token, err := s.redis.Get(ctx, inheritWAFTokenKey(server)).Result()
	if err != nil {
		return ""
	}
	return token
}

// wafTokenTTL returns the cached token for server and its remaining TTL; the
// TTL lets the job tell a token that is still worth using from one about to
// expire before the gated call completes.
func (s *inheritService) wafTokenTTL(ctx context.Context, server harukiUtils.SupportedInheritUploadServer) (string, time.Duration) {
	if s.redis == nil {
		return "", 0
	}
	tok, err := s.redis.Get(ctx, inheritWAFTokenKey(server)).Result()
	if err != nil {
		return "", 0
	}
	ttl, err := s.redis.TTL(ctx, inheritWAFTokenKey(server)).Result()
	if err != nil {
		ttl = 0
	}
	return tok, ttl
}

// storeWAFToken caches a freshly solved AWS WAF token for server, shared by
// every inherit session until it expires.
func (s *inheritService) storeWAFToken(ctx context.Context, server harukiUtils.SupportedInheritUploadServer, token string) error {
	if s.redis == nil {
		return redis.Nil
	}
	return s.redis.Set(ctx, inheritWAFTokenKey(server), token, inheritWAFTokenTTL).Err()
}

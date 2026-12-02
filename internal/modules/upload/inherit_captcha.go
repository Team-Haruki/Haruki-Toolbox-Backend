package upload

import (
	"context"
	"time"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"

	"github.com/redis/go-redis/v9"
)

// The game put its inherit endpoints behind an AWS WAF CAPTCHA. A valid token
// is a shared, per-server resource: once the automatic solver or a human using
// the inherit-captcha service has solved on this backend's inherit egress, the
// issued x-aws-waf-token is reused for every inherit call to that server until
// it expires. It is kept in Redis so all replicas share it, and injected into
// a session right before each gated call.
const (
	inheritWAFTokenKeyPrefix = "inherit:waf-token:"
	// inheritWAFTokenTTL is how long a solved token is reused when the captcha
	// service does not say. The game's tokens proved good for about a minute;
	// 45 seconds stays inside that, so an expiring token is solved again
	// rather than sent stale.
	inheritWAFTokenTTL = 45 * time.Second
	// inheritWAFTokenMaxTTL caps what the captcha service may ask for (AWS
	// WAF's default CAPTCHA immunity).
	inheritWAFTokenMaxTTL = 5 * time.Minute
	// inheritWAFTokenMaxLen bounds a token accepted from the captcha service.
	inheritWAFTokenMaxLen = 4096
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
// every inherit session until it expires. A ttl outside (0, max] falls back to
// the default.
func (s *inheritService) storeWAFToken(ctx context.Context, server harukiUtils.SupportedInheritUploadServer, token string, ttl time.Duration) error {
	if s.redis == nil {
		return redis.Nil
	}
	if ttl <= 0 || ttl > inheritWAFTokenMaxTTL {
		ttl = inheritWAFTokenTTL
	}
	return s.redis.Set(ctx, inheritWAFTokenKey(server), token, ttl).Err()
}

// dropWAFToken forgets the cached token for server when it still is token:
// the WAF just refused it, so the next job should ask for a fresh solve
// instead of sending it again until it expires. A token solved since is kept.
func (s *inheritService) dropWAFToken(server harukiUtils.SupportedInheritUploadServer, token string) {
	if s.redis == nil || token == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if cached, err := s.redis.Get(ctx, inheritWAFTokenKey(server)).Result(); err == nil && cached == token {
		_ = s.redis.Del(ctx, inheritWAFTokenKey(server)).Err()
	}
}

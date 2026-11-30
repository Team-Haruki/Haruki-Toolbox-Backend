package upload

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	harukiSekai "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
)

func TestGameFailureCodeClassifiesCaptcha(t *testing.T) {
	// A WAF 405 captcha challenge, as the session reports it.
	captcha := fmt.Errorf("%w: %w", harukiSekai.ErrCaptchaRequired,
		harukiSekai.NewAPIError("/inherit/user/x", "POST", http.StatusMethodNotAllowed, "captcha required", nil))
	if got := gameFailureCode(captcha); got != codeCaptchaRequired {
		t.Fatalf("captcha 405 classified as %q, want %q", got, codeCaptchaRequired)
	}

	// A plain 405 without the WAF action header is a real inherit restriction.
	restricted := harukiSekai.NewAPIError("/inherit/user/x", "POST", http.StatusMethodNotAllowed, "non-200 response", nil)
	if got := gameFailureCode(restricted); got != codeInheritRestricted {
		t.Fatalf("plain 405 classified as %q, want %q", got, codeInheritRestricted)
	}
}

func TestGameFailureCodeCaptchaMessageExists(t *testing.T) {
	if jobMessages[codeCaptchaRequired] == "" {
		t.Fatal("codeCaptchaRequired has no user-facing message")
	}
}

func TestWAFTokenStoreRoundTrip(t *testing.T) {
	env := newInheritTestEnv(t)
	ctx := context.Background()
	// The env seeds tokens so job tests skip the captcha pause; clear them here.
	env.redis.Del(inheritWAFTokenKey("jp"))
	env.redis.Del(inheritWAFTokenKey("en"))
	if got := env.svc.wafToken(ctx, "jp"); got != "" {
		t.Fatalf("empty store = %q, want empty", got)
	}
	if err := env.svc.storeWAFToken(ctx, "jp", "token-xyz"); err != nil {
		t.Fatalf("storeWAFToken: %v", err)
	}
	if got := env.svc.wafToken(ctx, "jp"); got != "token-xyz" {
		t.Fatalf("stored token = %q, want token-xyz", got)
	}
	// Per-server isolation.
	if got := env.svc.wafToken(ctx, "en"); got != "" {
		t.Fatalf("en token leaked = %q, want empty", got)
	}
}

func TestJobWaitsForCaptchaThenResumes(t *testing.T) {
	env := newInheritTestEnv(t)
	// No cached WAF token: the job must pause before the gated preview call.
	env.redis.Del(inheritWAFTokenKey("en"))
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_captcha")
	// The captcha service caches a freshly solved token; the job resumes.
	if err := env.svc.storeWAFToken(context.Background(), "en", "solved-token"); err != nil {
		t.Fatal(err)
	}
	env.waitStatus(id, "awaiting_confirm")
	if tok := env.game.waf(); tok != "solved-token" {
		t.Fatalf("game WAF token = %q, want solved-token", tok)
	}
}

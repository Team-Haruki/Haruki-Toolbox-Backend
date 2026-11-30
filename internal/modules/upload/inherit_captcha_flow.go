package upload

import (
	"context"
	"time"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
)

const (
	// inheritCaptchaWait is how long a job waits in awaiting_captcha for the
	// owner to solve the challenge (via the captcha service) before giving up.
	inheritCaptchaWait = 5 * time.Minute
	// inheritTokenFreshMin is the least remaining TTL a cached WAF token must
	// have to be used for the next gated call, so it does not expire mid-call.
	inheritTokenFreshMin = 8 * time.Second
)

// ensureFreshToken makes sure a usable WAF token is cached for server and
// injects it into game, right before a gated inherit call. When none is fresh
// it pauses the job in awaiting_captcha and waits for the captcha service to
// cache one (the owner solves it in the frontend). It runs before the phase
// deadline, so a multi-minute solve does not expire the game-call context. It
// returns false when the wait is cancelled, the process shuts down, or the
// deadline passes.
func (s *inheritService) ensureFreshToken(rt *jobRuntime, server harukiUtils.SupportedInheritUploadServer, game inheritGame, shutdown <-chan struct{}) bool {
	fresh := func() (string, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		tok, ttl := s.wafTokenTTL(ctx, server)
		return tok, tok != "" && ttl >= inheritTokenFreshMin
	}
	if tok, ok := fresh(); ok {
		game.SetWAFToken(tok)
		return true
	}
	s.update(rt, nil, func(j *inheritJob) { j.Status = jobStatusAwaitingCaptcha })
	deadline := s.now().Add(inheritCaptchaWait)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		if tok, ok := fresh(); ok {
			s.update(rt, nil, func(j *inheritJob) { j.Status = jobStatusRunning })
			game.SetWAFToken(tok)
			return true
		}
		if s.isCancelled(rt) || shutdownRequested(shutdown) || s.now().After(deadline) {
			return false
		}
		select {
		case <-ticker.C:
		case <-shutdown:
			return false
		}
	}
}

// ensureCaptchaOrFail runs ensureFreshToken and, when it could not get a token,
// maps the reason to a terminal outcome for step.
func (s *inheritService) ensureCaptchaOrFail(rt *jobRuntime, server harukiUtils.SupportedInheritUploadServer, game inheritGame, shutdown <-chan struct{}, step string) (jobOutcome, bool) {
	if s.ensureFreshToken(rt, server, game, shutdown) {
		return jobOutcome{}, false
	}
	switch {
	case shutdownRequested(shutdown):
		s.setStep(rt, step, stepSkipped, codeJobInterrupted)
		return s.end(rt, step, jobStatusFailed, codeJobInterrupted), true
	case s.isCancelled(rt):
		s.setStep(rt, step, stepSkipped, codeCancelled)
		return s.end(rt, step, jobStatusCancelled, codeCancelled), true
	default:
		return s.failStep(rt, step, codeCaptchaRequired), true
	}
}

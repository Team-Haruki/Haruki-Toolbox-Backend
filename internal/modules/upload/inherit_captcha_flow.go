package upload

import (
	"context"
	"strings"
	"time"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
)

const (
	// inheritCaptchaWait is how long a job waits in awaiting_captcha for the
	// owner to solve the challenge (through the captcha service) before it
	// gives up.
	inheritCaptchaWait = 5 * time.Minute
	// inheritCaptchaPoll is how often a waiting job looks for a solved token.
	inheritCaptchaPoll = time.Second
	// inheritTokenFreshMin is the least remaining TTL a cached WAF token must
	// have to be used for the next gated call, so it does not expire mid-call.
	inheritTokenFreshMin = 8 * time.Second
	// inheritCaptchaAdmitAttempts bounds how often a job goes back to waiting
	// because its token went stale while it queued for a concurrency slot.
	inheritCaptchaAdmitAttempts = 3
	inheritCaptchaLeaseRenew    = 30 * time.Second
)

// captchaServiceURL is the WebSocket URL of the inherit-captcha service that
// solves server's challenge, or "" when none is configured. One service
// drives one server's challenge from that server's inherit egress; only JP
// has one.
func (s *inheritService) captchaServiceURL(server harukiUtils.SupportedInheritUploadServer) string {
	base := strings.TrimRight(strings.TrimSpace(s.deps.InheritCaptchaServiceURL), "/")
	if base == "" || server != harukiUtils.SupportedInheritUploadServerJP {
		return ""
	}
	return base + "/ws"
}

// captchaWaitNeeded reports whether a job can obtain a WAF token before its
// gated calls, automatically or through the human captcha service.
func (s *inheritService) captchaWaitNeeded(server harukiUtils.SupportedInheritUploadServer) bool {
	return s.captchaGated(server) && (s.captchaServiceURL(server) != "" || s.wafSolverConfigured(server))
}

// freshWAFToken returns the cached token for server when it has enough life
// left for the next gated call.
func (s *inheritService) freshWAFToken(server harukiUtils.SupportedInheritUploadServer) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tok, ttl := s.wafTokenTTL(ctx, server)
	return tok, tok != "" && ttl >= inheritTokenFreshMin
}

// injectFreshToken hands game the cached token when it is fresh.
func (s *inheritService) injectFreshToken(rt *jobRuntime, server harukiUtils.SupportedInheritUploadServer, game inheritGame) bool {
	tok, ok := s.freshWAFToken(server)
	if !ok {
		return false
	}
	game.SetWAFToken(tok)
	rt.mu.Lock()
	rt.wafToken = tok
	rt.mu.Unlock()
	return true
}

// ensureFreshToken injects a fresh WAF token before a gated inherit call.
// When none is cached, it tries the automatic solver and then waits for the
// owner through the captcha WebSocket. The caller holds no concurrency slot
// or phase deadline during either wait.
//
// The switch back to running and a cancellation exclude each other under the
// job lock: a job cancelled while it waited never goes on to the gated call.
func captchaStepFor(step string) string {
	if step == stepExecute {
		return stepExecuteCaptcha
	}
	return stepPreviewCaptcha
}

func (s *inheritService) skipCaptchaStepIfPending(rt *jobRuntime, step string) {
	rt.mu.Lock()
	st := rt.job.step(captchaStepFor(step))
	pending := st != nil && st.Status == stepPending
	rt.mu.Unlock()
	if pending {
		s.setStep(rt, captchaStepFor(step), stepSkipped, "")
	}
}

func (s *inheritService) ensureFreshToken(rt *jobRuntime, server harukiUtils.SupportedInheritUploadServer, game inheritGame, shutdown <-chan struct{}, step string) (bool, error) {
	if !s.captchaWaitNeeded(server) || s.injectFreshToken(rt, server, game) {
		s.skipCaptchaStepIfPending(rt, step)
		return true, nil
	}
	renewLease := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return s.requireActiveLease(ctx, rt.job)
	}
	if err := renewLease(); err != nil {
		return false, err
	}
	captchaStep := captchaStepFor(step)
	s.setStep(rt, captchaStep, stepRunning, "")
	resume := func() bool {
		resumed := false
		s.update(rt, nil, func(j *inheritJob) {
			if rt.cancelled {
				return
			}
			j.Status = jobStatusRunning
			resumed = true
		})
		if resumed {
			s.setStep(rt, captchaStep, stepOK, "")
		}
		return resumed
	}
	if s.wafSolverConfigured(server) {
		s.update(rt, nil, func(j *inheritJob) { j.Status = jobStatusSolvingCaptcha })
		if s.autoSolveWAF(rt, server, game, shutdown, captchaStep) {
			return resume(), nil
		}
		if s.isCancelled(rt) || shutdownRequested(shutdown) {
			return false, nil
		}
		if err := renewLease(); err != nil {
			return false, err
		}
	}
	s.update(rt, nil, func(j *inheritJob) { j.Status = jobStatusAwaitingCaptcha })
	deadline := s.now().Add(inheritCaptchaWait)
	ticker := time.NewTicker(inheritCaptchaPoll)
	defer ticker.Stop()
	lastRenew := s.now()
	for {
		if s.injectFreshToken(rt, server, game) {
			return resume(), nil
		}
		if s.isCancelled(rt) || shutdownRequested(shutdown) || s.now().After(deadline) {
			return false, nil
		}
		if s.now().Sub(lastRenew) >= inheritCaptchaLeaseRenew {
			if err := renewLease(); err != nil {
				return false, err
			}
			lastRenew = s.now()
		}
		select {
		case <-ticker.C:
		case <-rt.cancelCh:
			// cancel() set rt.cancelled before signalling; the next pass ends the wait.
		case <-shutdown:
			return false, nil
		}
	}
}

// ensureCaptchaOrFail runs ensureFreshToken and, when it could not get a token,
// maps the reason to a terminal outcome for step.
func (s *inheritService) ensureCaptchaOrFail(rt *jobRuntime, server harukiUtils.SupportedInheritUploadServer, game inheritGame, shutdown <-chan struct{}, step string) (jobOutcome, bool) {
	ok, err := s.ensureFreshToken(rt, server, game, shutdown, step)
	if err != nil {
		s.setStep(rt, captchaStepFor(step), stepFailed, codeJobInterrupted)
		s.setStep(rt, step, stepSkipped, codeJobInterrupted)
		return s.end(rt, step, jobStatusFailed, codeJobInterrupted), true
	}
	if ok {
		return jobOutcome{}, false
	}
	switch {
	case shutdownRequested(shutdown):
		s.setStep(rt, captchaStepFor(step), stepFailed, codeJobInterrupted)
		s.setStep(rt, step, stepSkipped, codeJobInterrupted)
		return s.end(rt, step, jobStatusFailed, codeJobInterrupted), true
	case s.isCancelled(rt):
		s.setStep(rt, captchaStepFor(step), stepFailed, codeCancelled)
		s.setStep(rt, step, stepSkipped, codeCancelled)
		return s.end(rt, step, jobStatusCancelled, codeCancelled), true
	default:
		s.setStep(rt, captchaStepFor(step), stepFailed, codeCaptchaRequired)
		return s.failStep(rt, step, codeCaptchaRequired), true
	}
}

// admitGated readies the gated call of step: it waits for a fresh WAF token
// (see ensureFreshToken) and then takes a breaker admission and a concurrency
// slot, which the caller owns from then on. A token that went stale while the
// job queued for the slot sends it back to waiting, slot returned. For a
// server without a captcha this is only the admission.
func (s *inheritService) admitGated(rt *jobRuntime, server harukiUtils.SupportedInheritUploadServer, game inheritGame, shutdown <-chan struct{}, step string) (uint64, jobOutcome, bool) {
	for attempt := 1; ; attempt++ {
		if out, done := s.ensureCaptchaOrFail(rt, server, game, shutdown, step); done {
			return 0, out, true
		}
		allowed, _, breakerToken := s.breaker.Allow(server)
		if !allowed {
			return 0, s.failStep(rt, step, codeGameDegraded), true
		}
		if !s.acquireSlot(server, shutdown) {
			s.breaker.ReleaseProbe(server, breakerToken)
			if shutdownRequested(shutdown) {
				return 0, s.failStep(rt, step, codeJobInterrupted), true
			}
			return 0, s.failStep(rt, step, codeServerBusy), true
		}
		if !s.captchaWaitNeeded(server) || s.injectFreshToken(rt, server, game) {
			return breakerToken, jobOutcome{}, false
		}
		s.limiter.release(server)
		s.breaker.ReleaseProbe(server, breakerToken)
		if attempt >= inheritCaptchaAdmitAttempts {
			return 0, s.failStep(rt, step, codeCaptchaRequired), true
		}
	}
}

// captchaRefused is called when a gated call answered the WAF's 405: the token
// the job sent is no good any more, so it is dropped from the shared cache.
func (s *inheritService) captchaRefused(rt *jobRuntime, server harukiUtils.SupportedInheritUploadServer) {
	rt.mu.Lock()
	tok := rt.wafToken
	rt.mu.Unlock()
	s.dropWAFToken(server, tok)
}

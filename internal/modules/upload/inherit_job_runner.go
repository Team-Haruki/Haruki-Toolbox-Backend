package upload

import (
	"context"
	"errors"
	"time"

	json "encoding/json/v2"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/inheritvault"
	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	harukiSekai "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
)

// jobOutcome is what the single completion log line reports.
type jobOutcome struct {
	finalStep string
	status    inheritJobStatus
	code      string
}

// run drives one job from bootstrap to done. It is started by the create
// handler with a concurrency slot and a breaker admission already held for
// the first phase.
func (s *inheritService) run(rt *jobRuntime, breakerToken uint64) {
	started := time.Now()
	server := harukiUtils.SupportedInheritUploadServer(rt.job.Server)
	stopHeartbeat := s.startHeartbeat(rt.job.ID)
	defer stopHeartbeat()
	kept := false
	defer func() {
		if rt.leaveCritical != nil && !kept {
			rt.leaveCritical()
		}
	}()
	outcome := s.runRecovered(rt, server, breakerToken)

	rt.mu.Lock()
	rt.code = harukiSekai.InheritCode{}
	rt.closeSubscribersLocked()
	jobID := rt.job.ID
	keepRecovery := rt.recoveryReserved && rt.terminalSaveFailed && len(rt.job.LiveCode) > 0 && rt.job.VaultEntryID == ""
	recoveryTTL := time.Until(rt.job.CreatedAt.Add(inheritJobTTL))
	rt.mu.Unlock()
	end := func() {
		s.registry.remove(jobID)
		if rt.recoveryReserved {
			<-s.registry.recoverySlots
		}
	}
	if keepRecovery && recoveryTTL > 0 {
		// The critical section stays open: this process has the only copy.
		kept = true
		go harukiBackground.Guard("unstored inherit job "+jobID, func() {
			defer rt.leaveCritical()
			defer end()
			s.keepUnstored(rt, recoveryTTL)
		})
	} else {
		end()
	}
	// The one log line per job: no user, game or inherit identifiers.
	s.logger.Infof("inherit job finished job=%s server=%s upload_type=%s final_step=%s outcome=%s code=%s duration_ms=%d",
		rt.job.ID, rt.job.Server, rt.job.UploadType, outcome.finalStep, outcome.status, outcome.code, time.Since(started).Milliseconds())
}

// keepUnstored holds the result of a transfer neither store took. The new code
// is the only way back into the account, and its owner can read it from this
// process alone, so it keeps trying to store it: until the job record has it,
// or for the lifetime of the job. A process that is stopping waits for it like
// for a running transfer, but once the vault has the account nothing is lost.
func (s *inheritService) keepUnstored(rt *jobRuntime, lifetime time.Duration) {
	jobID, server := rt.job.ID, rt.job.Server
	s.logger.Errorf("inherit job holds a new transfer code no store has taken, retrying job=%s server=%s", jobID, server)
	expired := time.NewTimer(lifetime)
	defer expired.Stop()
	retry := time.NewTicker(s.rescuePause)
	defer retry.Stop()
	shutdown := harukiBackground.ShutdownSignal(s.runner)
	stopping, inVault := false, false
	for {
		select {
		case <-expired.C:
			if !inVault {
				s.logger.Errorf("inherit job drops a new transfer code no store has taken job=%s server=%s", jobID, server)
			}
			return
		case <-shutdown:
			shutdown, stopping = nil, true
			if inVault {
				return
			}
			s.logger.Errorf("the process is stopping with a new transfer code no store has taken, retrying until the drain ends job=%s server=%s", jobID, server)
		case <-retry.C:
			if !inVault && rt.storeInVault != nil && rt.storeInVault() {
				inVault = true
				rt.leaveCritical()
			}
			rt.mu.Lock()
			snap := rt.job.clone()
			rt.mu.Unlock()
			if s.saveJobSnapshot(snap) == nil {
				s.logger.Infof("inherit job stored the new transfer code job=%s server=%s in_vault=%t", jobID, server, inVault)
				return
			}
			if inVault && stopping {
				return
			}
		}
	}
}

// runRecovered is runPhases with a panic turned into a failed job. Otherwise
// the job would stay in the registry as running, and its owner could neither
// learn what happened to the code nor start another job.
func (s *inheritService) runRecovered(rt *jobRuntime, server harukiUtils.SupportedInheritUploadServer, breakerToken uint64) (outcome jobOutcome) {
	defer func() {
		if recovered := recover(); recovered != nil {
			rt.mu.Lock()
			step := rt.job.CurrentStep
			rt.mu.Unlock()
			harukiBackground.LogPanic("inherit job "+rt.job.ID+" at step "+step, recovered)
			outcome = s.end(rt, step, jobStatusFailed, codeInternal)
		}
	}()
	return s.runPhases(rt, server, breakerToken)
}

func (s *inheritService) end(rt *jobRuntime, step string, status inheritJobStatus, code string) jobOutcome {
	code = s.finish(rt, status, code)
	return jobOutcome{finalStep: step, status: status, code: code}
}

func (s *inheritService) failStep(rt *jobRuntime, step, code string) jobOutcome {
	s.setStep(rt, step, stepFailed, code)
	return s.end(rt, step, jobStatusFailed, code)
}

func (s *inheritService) runPhases(rt *jobRuntime, server harukiUtils.SupportedInheritUploadServer, breakerToken uint64) jobOutcome {
	shutdown := harukiBackground.ShutdownSignal(s.runner)

	// Phase 1: bootstrap and preview. Nothing here consumes the code.
	game, preview, outcome, done := s.runPreviewPhase(rt, server, breakerToken, shutdown)
	if done {
		return outcome
	}

	// Pause until the owner confirms (or cancels, or the wait times out).
	conf, outcome, done := s.awaitConfirmation(rt, shutdown)
	if done {
		return outcome
	}

	// Phase 2: from the executing call on, the code may be used up.
	return s.runTransferPhase(rt, server, game, preview.UserID, conf)
}

// phaseContext is the deadline of one run of game calls. Cancelling the job
// or stopping the process ends it early.
func (s *inheritService) phaseContext(rt *jobRuntime, shutdown <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), s.phaseTimeout)
	if shutdown != nil {
		go func() {
			select {
			case <-shutdown:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	rt.mu.Lock()
	rt.stopPhase = cancel
	rt.mu.Unlock()
	return ctx, cancel
}

func (s *inheritService) runPreviewPhase(rt *jobRuntime, server harukiUtils.SupportedInheritUploadServer, breakerToken uint64, shutdown <-chan struct{}) (inheritGame, *harukiSekai.InheritPreview, jobOutcome, bool) {
	var gameErr error
	// The create handler admitted the job: it holds a concurrency slot and a
	// breaker admission until this phase ends, except while it waits for a
	// captcha solve.
	admitted := true
	defer func() {
		if admitted {
			s.limiter.release(server)
			s.breaker.RecordResult(server, breakerToken, inheritFailureIsUpstreamDegradation(gameErr))
		}
	}()

	game, err := s.newGame(server, s.progressFor(rt))
	if err != nil {
		return nil, nil, s.failStep(rt, stepBootstrap, codeInternal), true
	}

	ctx, cancel := s.phaseContext(rt, shutdown)
	defer func() { cancel() }()
	rt.mu.Lock()
	code := rt.code
	rt.mu.Unlock()

	cancelledOutcome := func(step string) (inheritGame, *harukiSekai.InheritPreview, jobOutcome, bool) {
		s.setStep(rt, step, stepSkipped, codeCancelled)
		if shutdownRequested(shutdown) {
			return nil, nil, s.end(rt, step, jobStatusFailed, codeJobInterrupted), true
		}
		return nil, nil, s.end(rt, step, jobStatusCancelled, codeCancelled), true
	}

	s.setStep(rt, stepBootstrap, stepRunning, "")
	if err := game.Bootstrap(ctx); err != nil {
		if s.isCancelled(rt) || shutdownRequested(shutdown) {
			return cancelledOutcome(stepBootstrap)
		}
		gameErr = err
		return nil, nil, s.failStep(rt, stepBootstrap, gameFailureCode(err)), true
	}
	s.setStep(rt, stepBootstrap, stepOK, "")

	// The checking call is gated by the WAF CAPTCHA: it needs a fresh token.
	// When none is cached the job obtains a token automatically or through
	// the owner, and gives its slot and admission back meanwhile; the
	// bootstrap that just succeeded is what the breaker hears about.
	if s.captchaWaitNeeded(server) && !s.injectFreshToken(rt, server, game) {
		cancel()
		s.limiter.release(server)
		s.breaker.RecordResult(server, breakerToken, false)
		admitted = false
		token, out, done := s.admitGated(rt, server, game, shutdown, stepPreview)
		if done {
			return nil, nil, out, true
		}
		breakerToken, admitted = token, true
		ctx, cancel = s.phaseContext(rt, shutdown)
	}

	s.skipCaptchaStepIfPending(rt, stepPreview)
	s.setStep(rt, stepPreview, stepRunning, "")
	preview, err := game.Preview(ctx, code)
	if err != nil {
		if s.isCancelled(rt) || shutdownRequested(shutdown) {
			return cancelledOutcome(stepPreview)
		}
		gameErr = err
		if harukiSekai.IsCaptchaRequired(err) {
			s.captchaRefused(rt, server)
		}
		failure := gameFailureCode(err)
		if failure == codeInheritInvalid {
			s.updateLocal(rt, nil, func(j *inheritJob) { j.CodeState = codeStateRejected })
		}
		return nil, nil, s.failStep(rt, stepPreview, failure), true
	}
	view := &jobPreview{Nickname: preview.Name, Rank: preview.Rank, GameUserIDMasked: inheritvault.MaskGameUserID(preview.UserID)}
	if r := preview.Restriction; r != nil {
		view.Restriction = &jobRestriction{
			IsRestrictDeviceTransfer: r.IsRestrictDeviceTransfer, RestrictEndAt: r.RestrictEndAt, RestTransferCount: r.RestTransferCount,
			IsWorldBloomChapter: r.IsWorldBloomChapter, RestrictRank: r.RestrictRank, GameCharacterID: r.GameCharacterID,
		}
	}
	s.update(rt, nil, func(j *inheritJob) { j.Preview = view })
	if r := preview.Restriction; r != nil && r.IsRestrictDeviceTransfer && r.RestTransferCount <= 0 {
		return nil, nil, s.failStep(rt, stepPreview, codeTransferRestricted), true
	}
	s.setStep(rt, stepPreview, stepOK, "")
	return game, preview, jobOutcome{}, false
}

func shutdownRequested(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (s *inheritService) isCancelled(rt *jobRuntime) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.cancelled
}

func (s *inheritService) awaitConfirmation(rt *jobRuntime, shutdown <-chan struct{}) (confirmation, jobOutcome, bool) {
	deadline := s.now().Add(s.confirmTimeout)
	s.setStep(rt, stepAwaitingConfirm, stepRunning, "")
	s.update(rt, nil, func(j *inheritJob) {
		j.Status = jobStatusAwaitingConfirm
		j.ConfirmDeadline = &deadline
	})
	timer := time.NewTimer(s.confirmTimeout)
	defer timer.Stop()
	stopWaiting := func(code string, status inheritJobStatus) (confirmation, jobOutcome, bool) {
		rt.mu.Lock()
		if rt.confirmed {
			// The confirmation won the race; take it.
			rt.mu.Unlock()
			return s.takeConfirmation(rt)
		}
		rt.cancelled = true
		rt.mu.Unlock()
		s.setStep(rt, stepAwaitingConfirm, stepSkipped, code)
		return confirmation{}, s.end(rt, stepAwaitingConfirm, status, code), true
	}
	select {
	case conf := <-rt.confirmCh:
		return s.confirmed(rt, conf)
	case <-rt.cancelCh:
		return stopWaiting(codeCancelled, jobStatusCancelled)
	case <-timer.C:
		return stopWaiting(codeConfirmTimeout, jobStatusCancelled)
	case <-shutdown:
		return stopWaiting(codeJobInterrupted, jobStatusFailed)
	}
}

func (s *inheritService) takeConfirmation(rt *jobRuntime) (confirmation, jobOutcome, bool) {
	return s.confirmed(rt, <-rt.confirmCh)
}

func (s *inheritService) confirmed(rt *jobRuntime, conf confirmation) (confirmation, jobOutcome, bool) {
	s.setStep(rt, stepAwaitingConfirm, stepOK, "")
	s.update(rt, nil, func(j *inheritJob) {
		j.Status = jobStatusRunning
		j.ConfirmDeadline = nil
	})
	return conf, jobOutcome{}, false
}

// acquireSlot waits up to slotWait for a concurrency slot on server, or until
// the process begins to stop.
func (s *inheritService) acquireSlot(server harukiUtils.SupportedInheritUploadServer, shutdown <-chan struct{}) bool {
	deadline := time.Now().Add(s.slotWait)
	for {
		if s.limiter.acquire(server) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-time.After(250 * time.Millisecond):
		case <-shutdown:
			return false
		}
	}
}

func (s *inheritService) runTransferPhase(rt *jobRuntime, server harukiUtils.SupportedInheritUploadServer, game inheritGame, gameUserID int64, conf confirmation) jobOutcome {
	// The executing call is gated like the checking one, and the token a
	// preview solve produced has usually expired across the confirm wait: a
	// fresh token first (the job may wait for the owner again), then the
	// admission and the slot.
	breakerToken, out, done := s.admitGated(rt, server, game, harukiBackground.ShutdownSignal(s.runner), stepExecute)
	if done {
		return out
	}
	slotHeld := true
	var gameErr error
	breakerRecorded := false
	releaseGame := func() {
		if !breakerRecorded {
			breakerRecorded = true
			s.breaker.RecordResult(server, breakerToken, inheritFailureIsUpstreamDegradation(gameErr))
		}
		if slotHeld {
			slotHeld = false
			s.limiter.release(server)
		}
	}
	defer releaseGame()

	ctx, cancel := context.WithTimeout(context.Background(), s.phaseTimeout)
	defer cancel()
	job := rt.job
	reserved, releaseOwner, err := s.vault.ReserveLiveOwner(ctx, job.OwnerUserID)
	if err != nil {
		return s.failStep(rt, stepExecute, codeJobInterrupted)
	}
	defer releaseOwner()
	ctx = reserved

	rt.mu.Lock()
	code := rt.code
	rt.mu.Unlock()

	// execute
	s.setStep(rt, stepExecute, stepRunning, "")
	// The key may have been reset between the confirmation and the owner lock;
	// a credential sealed to the old one could not be stored.
	if key, err := s.vault.KeyInfo(ctx, job.OwnerUserID); err != nil {
		return s.failStep(rt, stepExecute, codeStoreUnavailable)
	} else if key.KeyVersion != conf.keyVersion {
		conf.publicKey, conf.keyVersion, err = s.vault.VerifiedPublicKey(ctx, job.OwnerUserID)
		if err != nil {
			// Without the owner's secret there is no telling whose key it is, and
			// the code has not been used yet.
			s.logger.Warnf("Inherit job %s: the vault key changed after the confirmation: %v", job.ID, err)
			return s.failStep(rt, stepExecute, codeStoreUnavailable)
		}
	}
	if err := s.requireActiveLease(ctx, job); err != nil {
		return s.failStep(rt, stepExecute, codeJobInterrupted)
	}
	select {
	case s.registry.recoverySlots <- struct{}{}:
		rt.recoveryReserved = true
	default:
		return s.failStep(rt, stepExecute, codeServerBusy)
	}
	// The point of no return. A process that is stopping does not cross it;
	// one that has crossed it is not stopped before the job has ended, because
	// until the credential or a new code is stored, the only way back into the
	// account is in this process's memory. The section spans the rest of the
	// job: during some events a transfer cannot be repeated, so the data is
	// worth the few seconds it takes. It outlasts the job only while no store
	// has taken the result (keepUnstored).
	leaveCritical, admitted := harukiBackground.EnterCritical(s.runner)
	if !admitted {
		return s.failStep(rt, stepExecute, codeJobInterrupted)
	}
	rt.leaveCritical = leaveCritical // run leaves it
	if err := s.markExecuting(rt); err != nil {
		return s.failStep(rt, stepExecute, codeStoreUnavailable)
	}
	credential, err := game.Execute(ctx, code)
	rt.mu.Lock()
	rt.code = harukiSekai.InheritCode{}
	rt.mu.Unlock()
	if err != nil {
		gameErr = err
		if harukiSekai.IsCaptchaRequired(err) {
			s.captchaRefused(rt, server)
		}
		failure, state := executeFailure(err)
		s.updateLocal(rt, nil, func(j *inheritJob) { j.CodeState = state })
		return s.failStep(rt, stepExecute, failure)
	}

	// vault_store_credential: committed before anything else that can take
	// time, a job record write to a slow Redis included. The record still says
	// "unknown" meanwhile, and settleInterrupted finds the entry by its job ID.
	s.setStepLocal(rt, stepExecute, stepOK, "", func(j *inheritJob) { j.CodeState = codeStateUsed })
	s.setStepLocal(rt, stepVaultStoreCredential, stepRunning, "", nil)
	entryID, location := "", inheritvault.Location("")
	storeCredential := func() bool {
		id := inheritvault.NewEntryID()
		loc, err := s.vault.PutCredential(context.WithoutCancel(ctx), inheritvault.CredentialInput{
			EntryID: id, UserID: job.OwnerUserID, Server: job.Server, GameUserID: gameUserID, JobID: job.ID,
			KeyVersion: conf.keyVersion, PublicKey: conf.publicKey, Credential: []byte(credential),
		})
		if err != nil {
			return false
		}
		entryID, location = id, loc
		if loc == inheritvault.LocationFallback {
			s.addWarning(rt, codeVaultFallback)
		}
		s.update(rt, nil, func(j *inheritJob) { j.VaultEntryID = id })
		s.setStep(rt, stepVaultStoreCredential, stepOK, "")
		return true
	}
	auditStore := func(stored bool) {
		s.writeAudit(requestMeta{UserID: job.OwnerUserID}, "inherit.vault.store", auditResult(stored), entryID, map[string]any{
			"job_id": job.ID, "server": job.Server, "game_user_id_masked": inheritvault.MaskGameUserID(gameUserID), "location": string(location),
		})
	}
	credentialStored := storeCredential()
	if !credentialStored {
		// Both PostgreSQL and Redis refused it. Stopping here would lose the
		// account for certain (the original device is already logged out),
		// so the job goes on to issue a new code the owner can copy.
		s.setStep(rt, stepVaultStoreCredential, stepFailed, codeVaultStoreFailed)
		s.addWarning(rt, codeVaultStoreFailed)
	}
	auditStore(credentialStored)
	// rescueCredential is the last resort when no new code can be issued
	// either: this process holds the only way back into the account, so it
	// keeps trying to store it.
	rescueCredential := func() bool {
		releaseGame()
		s.logger.Errorf("inherit job holds the credential of an executed transfer no store has taken, retrying job=%s server=%s", job.ID, job.Server)
		deadline := time.Now().Add(s.rescueWindow)
		for time.Now().Before(deadline) {
			time.Sleep(s.rescuePause)
			if storeCredential() {
				s.removeWarning(rt, codeVaultStoreFailed)
				auditStore(true)
				return true
			}
		}
		s.logger.Errorf("inherit job could not store the credential of an executed transfer anywhere job=%s server=%s", job.ID, job.Server)
		return false
	}

	// login
	s.setStep(rt, stepLogin, stepRunning, "")
	if err := game.Login(ctx, gameUserID, credential); err != nil {
		gameErr = err
		// login_failed keeps its meaning (credential saved, re-issue later);
		// the warning says why.
		s.warnIfVersionOutdated(rt, err)
		if !credentialStored && !rescueCredential() {
			return s.failStep(rt, stepLogin, codeCredentialLost)
		}
		return s.failStep(rt, stepLogin, codeLoginFailed)
	}
	s.setStep(rt, stepLogin, stepOK, "")

	// issue_new_code, before any data is fetched.
	newPassword := randomInheritPassword()
	if job.NewPasswordMode == newPasswordModeReuse {
		newPassword = code.Password
	}
	s.setStep(rt, stepIssueNewCode, stepRunning, "")
	newInheritID, err := s.issueWithRetry(ctx, func(ctx context.Context, password string) (string, error) {
		if err := s.requireActiveLease(ctx, job); err != nil {
			if credentialStored || errors.Is(err, errInheritLeaseLost) || ctx.Err() != nil {
				return "", err
			}
			// The transfer already consumed the old code. While we hold the
			// owner's database lock, another worker cannot mutate the account.
			// Recover a code if Redis cannot answer the lease check.
		}
		return game.IssueInheritCode(ctx, password)
	}, newPassword)
	if err != nil {
		gameErr = err
		if !credentialStored {
			if !rescueCredential() {
				return s.failStep(rt, stepIssueNewCode, codeCredentialLost)
			}
			credentialStored = true
		}
		s.setStep(rt, stepIssueNewCode, stepFailed, codeIssueCodeFailed)
		s.addWarning(rt, codeIssueCodeFailed)
		s.warnIfVersionOutdated(rt, err)
		s.setStep(rt, stepVaultStoreCode, stepSkipped, "")
	} else {
		expires := s.now().Add(inheritvault.CodeLifetime)
		plain, _ := json.Marshal(liveCode{InheritID: newInheritID, Password: newPassword})
		sealed := s.vault.Master().SealLive(plain, job.ID, job.OwnerUserID)
		clear(plain)
		s.update(rt, nil, func(j *inheritJob) {
			j.LiveCode = sealed
			j.CodeExpiresAt = &expires
		})
		s.setStep(rt, stepIssueNewCode, stepOK, "")

		storeCode := func() {
			loc, err := s.vault.PutCode(context.WithoutCancel(ctx), inheritvault.CodeInput{
				EntryID: entryID, UserID: job.OwnerUserID, Server: job.Server, KeyVersion: conf.keyVersion, PublicKey: conf.publicKey,
				InheritID: newInheritID, Password: newPassword,
			})
			if err != nil {
				s.setStep(rt, stepVaultStoreCode, stepFailed, codeVaultStoreFailed)
				s.addWarning(rt, codeVaultStoreFailed)
				return
			}
			if loc == inheritvault.LocationFallback && location != inheritvault.LocationFallback {
				s.addWarning(rt, codeVaultFallback)
			}
			s.setStep(rt, stepVaultStoreCode, stepOK, "")
		}
		if credentialStored {
			s.setStep(rt, stepVaultStoreCode, stepRunning, "")
			storeCode()
		} else {
			s.setStep(rt, stepVaultStoreCode, stepSkipped, codeVaultStoreFailed)
			rt.storeInVault = func() bool {
				if !storeCredential() {
					return false
				}
				s.removeWarning(rt, codeVaultStoreFailed)
				auditStore(true)
				storeCode()
				return true
			}
		}
	}

	releaseOwner()

	// fetch_suite / fetch_mysekai
	s.setStep(rt, stepFetchSuite, stepRunning, "")
	suite, err := game.FetchSuite(ctx)
	if err != nil {
		gameErr = err
		s.recordRetrievalFailure(job, gameUserID, err)
		failure := codeFetchFailed
		switch {
		case harukiSekai.IsMaintenanceError(err):
			failure = codeGameMaintenance
		case harukiSekai.IsGameVersionOutdated(err):
			failure = codeGameVersionOutdated
		}
		return s.failStep(rt, stepFetchSuite, failure)
	}
	s.setStep(rt, stepFetchSuite, stepOK, "")
	var mysekai []byte
	if job.UploadType == string(harukiUtils.UploadDataTypeMysekai) {
		s.setStep(rt, stepFetchMysekai, stepRunning, "")
		mysekai, err = game.FetchMysekai(ctx)
		if err == nil && len(mysekai) == 0 {
			err = harukiSekai.NewDataRetrievalError("mysekai", "api_response", "empty response", nil)
		}
		if err != nil {
			gameErr = err
			s.recordRetrievalFailure(job, gameUserID, err)
			failure := codeMysekaiUnavailable
			switch {
			case harukiSekai.IsMaintenanceError(err):
				failure = codeGameMaintenance
			case harukiSekai.IsGameVersionOutdated(err):
				failure = codeGameVersionOutdated
			}
			return s.failStep(rt, stepFetchMysekai, failure)
		}
		s.setStep(rt, stepFetchMysekai, stepOK, "")
	} else {
		s.setStep(rt, stepFetchMysekai, stepSkipped, "")
	}
	releaseGame()

	// upload
	s.setStep(rt, stepUpload, stepRunning, "")
	uploadCtx, cancelUpload := context.WithTimeout(context.Background(), asyncUploadTimeout)
	defer cancelUpload()
	if err := s.upload(uploadCtx, job, gameUserID, suite, mysekai); err != nil {
		failure := codeUploadFailed
		switch {
		case errors.Is(err, errUploadOwnershipMismatch):
			failure = codeUploadForbidden
		case errors.Is(err, platform.ErrMysekaiPhotoMissing):
			failure = codeMysekaiPhotoMissing
		}
		return s.failStep(rt, stepUpload, failure)
	}
	s.setStep(rt, stepUpload, stepOK, "")
	return s.end(rt, stepDone, jobStatusSucceeded, "")
}

// warnIfVersionOutdated adds the game_version_outdated warning when err is a
// 426 the session could not recover from.
func (s *inheritService) warnIfVersionOutdated(rt *jobRuntime, err error) {
	if harukiSekai.IsGameVersionOutdated(err) {
		s.addWarning(rt, codeGameVersionOutdated)
	}
}

func auditResult(ok bool) string {
	if ok {
		return "success"
	}
	return "failure"
}

// issueWithRetry asks for a new code a few times with a growing pause.
func (s *inheritService) issueWithRetry(ctx context.Context, issue func(context.Context, string) (string, error), password string) (string, error) {
	var lastErr error
	for attempt := range inheritIssueAttempts {
		if attempt > 0 {
			timer := time.NewTimer(s.issueBackoff(attempt))
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return "", errors.Join(lastErr, ctx.Err())
			}
		}
		id, err := issue(ctx, password)
		if err == nil {
			return id, nil
		}
		if errors.Is(err, errInheritLeaseLost) {
			return "", err
		}
		lastErr = err
	}
	return "", lastErr
}

// uploadData stores the fetched data like any inherit upload: no Toolbox
// ownership is required, since presenting the transfer code proved it, but
// the attempt is attributed to the job owner.
func (s *inheritService) uploadData(ctx context.Context, job *inheritJob, gameUserID int64, suite, mysekai []byte) error {
	server := harukiUtils.SupportedDataUploadServer(job.Server)
	// The job ends once the data is stored: it waits for the audit entries, not
	// for the pushes, so that a slow receiver does not hold up a shutdown that
	// waits for the job.
	deps := inlineAudit(s.deps)
	if mysekai != nil {
		attempt := newAttempt(harukiUtils.UploadMethodInherit, len(mysekai))
		attempt.ActorUserID = job.OwnerUserID
		if _, err := HandleUpload(ctx, mysekai, server, harukiUtils.UploadDataTypeMysekai, &gameUserID, nil, s.api, deps, harukiUtils.UploadMethodInherit, attempt); err != nil {
			return err
		}
	}
	attempt := newAttempt(harukiUtils.UploadMethodInherit, len(suite))
	attempt.ActorUserID = job.OwnerUserID
	_, err := HandleUpload(ctx, suite, server, harukiUtils.UploadDataTypeSuite, &gameUserID, nil, s.api, deps, harukiUtils.UploadMethodInherit, attempt)
	return err
}

func (s *inheritService) recordRetrievalFailure(job *inheritJob, gameUserID int64, err error) {
	if s.api == nil || s.api.DBManager == nil {
		return
	}
	recordInheritRetrievalFailure(s.api, s.deps, harukiUtils.SupportedDataUploadServer(job.Server), harukiUtils.UploadDataType(job.UploadType), gameUserID, err)
}

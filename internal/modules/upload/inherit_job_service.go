package upload

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	json "encoding/json/v2"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/inheritvault"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	harukiSekai "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"github.com/redis/go-redis/v9"
)

// inheritGame is the part of harukiSekai.InheritSession a job drives; tests
// replace it with a fake game.
type inheritGame interface {
	Bootstrap(ctx context.Context) error
	Preview(ctx context.Context, code harukiSekai.InheritCode) (*harukiSekai.InheritPreview, error)
	Execute(ctx context.Context, code harukiSekai.InheritCode) (string, error)
	Login(ctx context.Context, userID int64, credential string) error
	IssueInheritCode(ctx context.Context, password string) (string, error)
	FetchSuite(ctx context.Context) ([]byte, error)
	FetchMysekai(ctx context.Context) ([]byte, error)
	RedactError(err error) error
	SetWAFToken(token string)
	ProbeWAFToken(ctx context.Context) (bool, error)
}

// inheritService runs inherit jobs and serves the vault.
type inheritService struct {
	api      *harukiAPIHelper.HarukiToolboxRouterHelpers
	deps     Dependencies
	vault    *inheritvault.Store
	jobs     jobStore
	redis    *redis.Client
	registry *jobRegistry
	logger   *harukiLogger.Logger
	runner   harukiBackground.Runner
	limiter  *inheritConcurrencyLimiter
	breaker  *inheritCircuitBreaker
	wsSlots  inheritWSSlots

	now            func() time.Time
	confirmTimeout time.Duration
	phaseTimeout   time.Duration
	slotWait       time.Duration
	issueBackoff   func(attempt int) time.Duration
	heartbeatEvery time.Duration
	heartbeatTTL   time.Duration
	rescueWindow   time.Duration
	rescuePause    time.Duration

	newGame         func(server harukiUtils.SupportedInheritUploadServer, progress harukiSekai.Progress) (inheritGame, error)
	upload          func(ctx context.Context, job *inheritJob, gameUserID int64, suite, mysekai []byte) error
	verifyPassword  func(ctx context.Context, identityID, password string) error
	hasPassword     func(ctx context.Context, identityID string) (bool, error)
	hasVerifiedQQ   func(ctx context.Context, userID string) (bool, error)
	userEmail       func(ctx context.Context, userID string) (email, identityID string, err error)
	sendMail        func(to string, msg harukiSMTP.Message)
	wsSessionActive func(ctx context.Context, userID, identityID, sessionID string) bool
	// captchaGated reports whether a server's inherit calls need a WAF token.
	captchaGated func(server harukiUtils.SupportedInheritUploadServer) bool
	// captchaPingEvery is also how often an open captcha socket checks that the
	// session it was opened with is still good.
	captchaPingEvery time.Duration
	// captchaSockets holds the users with an open captcha WebSocket.
	captchaSockets captchaSocketSet
}

func newInheritService(api *harukiAPIHelper.HarukiToolboxRouterHelpers, deps Dependencies) *inheritService {
	s := &inheritService{
		api:              api,
		deps:             deps,
		vault:            deps.InheritVault,
		registry:         newJobRegistry(),
		logger:           harukiLogger.NewLoggerFromGlobal("InheritJob"),
		runner:           deps.BackgroundTasks,
		limiter:          inheritLimiter,
		breaker:          inheritBreaker,
		now:              func() time.Time { return time.Now().UTC() },
		confirmTimeout:   inheritConfirmTimeout,
		captchaPingEvery: wsPingInterval,
		phaseTimeout:     inheritPhaseTimeout,
		slotWait:         inheritSlotWait,
		issueBackoff:     func(attempt int) time.Duration { return time.Duration(attempt) * time.Second },
		heartbeatEvery:   inheritHeartbeatEvery,
		heartbeatTTL:     inheritHeartbeatTTL,
		rescueWindow:     inheritRescueWindow,
		rescuePause:      inheritRescuePause,
	}
	if api != nil && api.DBManager != nil && api.DBManager.Redis != nil {
		s.redis = api.DBManager.Redis.Redis
	}
	s.jobs = jobStore{redis: s.redis}
	s.newGame = func(server harukiUtils.SupportedInheritUploadServer, progress harukiSekai.Progress) (inheritGame, error) {
		cfg, err := harukiSekai.NewInheritSessionConfig(deps.SekaiClient, deps.Proxy, server, deps.ServerCryptor, deps.InheritPacing, progress)
		if err != nil {
			return nil, err
		}
		sess, err := harukiSekai.NewInheritSession(cfg)
		if err != nil {
			return nil, err
		}
		tokenCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if token := s.wafToken(tokenCtx, server); token != "" {
			sess.SetWAFToken(token)
		}
		cancel()
		return sess, nil
	}
	s.upload = s.uploadData
	s.verifyPassword = s.verifyKratosPassword
	s.hasPassword = s.kratosHasPassword
	s.hasVerifiedQQ = s.queryVerifiedQQ
	s.userEmail = s.queryUserEmail
	s.sendMail = s.sendSMTP
	s.wsSessionActive = s.checkWSBrowserSession
	s.captchaGated = harukiSekai.InheritCaptchaGated
	return s
}

func (s *inheritService) available() bool {
	return s != nil && s.vault.Available() && s.redis != nil
}

// requestMeta is what a handler captures from the request before any work
// that may outlive it (a WebSocket session, a background job). Strings are
// cloned because Fiber reuses request buffers.
type requestMeta struct {
	UserID        string
	Role          string
	IP            string
	UserAgent     string
	Path          string
	Method        string
	RequestID     string
	EmailVerified bool
}

func (m requestMeta) context(ctx context.Context) context.Context {
	return harukiAPIHelper.WithHTTPRequestMetadata(ctx, m.UserAgent, m.IP)
}

// jobView is the job as the owner sees it.
type jobView struct {
	ID              string           `json:"id"`
	Server          string           `json:"server"`
	UploadType      string           `json:"upload_type"`
	NewPasswordMode string           `json:"new_password_mode"`
	Status          inheritJobStatus `json:"status"`
	CurrentStep     string           `json:"current_step"`
	Steps           []jobStep        `json:"steps"`
	CodeState       inheritCodeState `json:"code_state,omitempty"`
	Preview         *jobPreview      `json:"preview,omitempty"`
	Unlock          *jobUnlock       `json:"unlock,omitempty"`
	Error           *jobProblem      `json:"error,omitempty"`
	Warnings        []jobProblem     `json:"warnings,omitempty"`
	ConfirmDeadline *time.Time       `json:"confirm_deadline,omitempty"`
	VaultEntryID    string           `json:"vault_entry_id,omitempty"`
	NewCode         *newCodeView     `json:"new_code,omitempty"`
	CreatedAt       time.Time        `json:"created_at"`
	UpdatedAt       time.Time        `json:"updated_at"`
	FinishedAt      *time.Time       `json:"finished_at,omitempty"`
}

type newCodeView struct {
	InheritID string     `json:"inherit_id"`
	Password  string     `json:"password"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type liveCode struct {
	InheritID string `json:"inherit_id"`
	Password  string `json:"password"`
}

// view renders the job for its owner, opening the live code (sealed under
// the master key, bound to this job and owner) while the record exists.
func (s *inheritService) view(job *inheritJob) *jobView {
	v := &jobView{
		ID: job.ID, Server: job.Server, UploadType: job.UploadType, NewPasswordMode: job.NewPasswordMode,
		Status: job.Status, CurrentStep: job.CurrentStep, Steps: job.Steps, CodeState: job.CodeState, Preview: job.Preview, Unlock: job.Unlock,
		Error: job.Error, Warnings: job.Warnings, ConfirmDeadline: job.ConfirmDeadline, VaultEntryID: job.VaultEntryID,
		CreatedAt: job.CreatedAt, UpdatedAt: job.UpdatedAt, FinishedAt: job.FinishedAt,
	}
	if len(job.LiveCode) > 0 && s.vault.Master() != nil {
		if plain, err := s.vault.Master().OpenLive(job.LiveCode, job.ID, job.OwnerUserID); err == nil {
			var code liveCode
			if json.Unmarshal(plain, &code) == nil {
				v.NewCode = &newCodeView{InheritID: code.InheritID, Password: code.Password, ExpiresAt: job.CodeExpiresAt}
			}
			clear(plain)
		}
	}
	return v
}

// wsMessage is every server-to-client WebSocket frame: "snapshot" (on
// connect), "event" (a step or sub-step changed; job is the new snapshot),
// "ack" / "error" (answers to confirm and cancel) and "ping".
type wsMessage struct {
	Type    string     `json:"type"`
	Job     *jobView   `json:"job,omitempty"`
	Event   *jobEvent  `json:"event,omitempty"`
	Action  string     `json:"action,omitempty"`
	Code    string     `json:"code,omitempty"`
	Message string     `json:"message,omitempty"`
	At      *time.Time `json:"at,omitempty"`
}

// jobEvent is one step (or sub-step) transition.
type jobEvent struct {
	Step    string     `json:"step"`
	Substep string     `json:"substep,omitempty"`
	Status  string     `json:"status"`
	Note    string     `json:"note,omitempty"`
	Code    string     `json:"error_code,omitempty"`
	At      *time.Time `json:"at"`
}

// update changes the job under its lock, then stores it and pushes the event
// and the new snapshot to every WebSocket subscriber.
func (s *inheritService) update(rt *jobRuntime, event *jobEvent, change func(*inheritJob)) {
	_ = s.saveJobSnapshot(s.updateLocal(rt, event, change))
}

// updateLocal is update without the store write; it returns the snapshot. The
// owner's live view changes at once, and nothing waits for Redis.
func (s *inheritService) updateLocal(rt *jobRuntime, event *jobEvent, change func(*inheritJob)) *inheritJob {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	change(rt.job)
	rt.job.UpdatedAt = s.now()
	snap := rt.job.clone()
	s.publishJobLocked(rt, event, snap)
	return snap
}

func (s *inheritService) publishJobLocked(rt *jobRuntime, event *jobEvent, snap *inheritJob) {
	if msg, err := json.Marshal(wsMessage{Type: "event", Event: event, Job: s.view(snap)}); err == nil {
		rt.publishLocked(msg)
	}
}

func (s *inheritService) saveJobSnapshot(snap *inheritJob) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.jobs.save(ctx, snap)
}

func (s *inheritService) setStep(rt *jobRuntime, name string, status stepStatus, code string) {
	_ = s.saveJobSnapshot(s.setStepLocal(rt, name, status, code, nil))
}

// setStepLocal is setStep without the store write; also changes the record
// further with extra, when given.
func (s *inheritService) setStepLocal(rt *jobRuntime, name string, status stepStatus, code string, extra func(*inheritJob)) *inheritJob {
	now := s.now()
	return s.updateLocal(rt, &jobEvent{Step: name, Status: string(status), Code: code, At: &now}, func(j *inheritJob) {
		if extra != nil {
			extra(j)
		}
		st := j.step(name)
		if st == nil {
			return
		}
		st.Status = status
		switch status {
		case stepRunning:
			st.StartedAt = &now
			j.CurrentStep = name
		case stepOK, stepFailed, stepSkipped:
			if st.StartedAt == nil && status != stepSkipped {
				st.StartedAt = &now
			}
			st.FinishedAt = &now
			st.ErrorCode = code
		}
	})
}

// markExecuting records, before the executing call is sent, that the code may
// be used up from now on. Unlike every other write it must succeed: without it
// a killed process would leave a record that claims the code is untouched.
func (s *inheritService) markExecuting(rt *jobRuntime) error {
	set := func(state inheritCodeState) *inheritJob {
		return s.updateLocal(rt, nil, func(j *inheritJob) { j.CodeState = state })
	}
	if err := s.saveJobSnapshot(set(codeStateUnknown)); err != nil {
		set(codeStateUnused)
		return err
	}
	return nil
}

// progressFor turns session sub-step reports into job events on the step
// that is running.
func (s *inheritService) progressFor(rt *jobRuntime) harukiSekai.Progress {
	return func(e harukiSekai.ProgressEvent) {
		now := s.now()
		rt.mu.Lock()
		step := rt.job.CurrentStep
		rt.mu.Unlock()
		s.logVersionRefresh(rt, step, e)
		snap := s.updateLocal(rt, &jobEvent{Step: step, Substep: e.Step, Status: string(e.Status), Note: e.Note, At: &now}, func(j *inheritJob) {
			st := j.step(step)
			if st == nil {
				return
			}
			for i := range st.Substeps {
				if st.Substeps[i].Name == e.Step {
					st.Substeps[i].Status, st.Substeps[i].Note, st.Substeps[i].At = string(e.Status), e.Note, &now
					return
				}
			}
			st.Substeps = append(st.Substeps, jobSubstep{Name: e.Step, Status: string(e.Status), Note: e.Note, At: &now})
		})
		// The session reports the answer to the executing call before it hands
		// over the credential. Waiting for Redis there would keep the only copy
		// in memory; the next write of the record carries the event.
		if e.Step != harukiSekai.SubStepInheritExecute {
			_ = s.saveJobSnapshot(snap)
		}
	}
}

// logVersionRefresh logs the outcome of a version refresh after a 426, so the
// operator can tell a lagging version source from a bad code. The note holds
// only the source and the versions, never an identifier.
func (s *inheritService) logVersionRefresh(rt *jobRuntime, step string, e harukiSekai.ProgressEvent) {
	if e.Step != harukiSekai.SubStepVersionRefresh {
		return
	}
	switch e.Status {
	case harukiSekai.ProgressDone:
		s.logger.Warnf("inherit job game version outdated, refreshed job=%s server=%s step=%s result=%s",
			rt.job.ID, rt.job.Server, step, e.Note)
	case harukiSekai.ProgressFailed:
		s.logger.Warnf("inherit job game version outdated, no newer version found job=%s server=%s step=%s result=%s",
			rt.job.ID, rt.job.Server, step, e.Note)
	}
}

func (s *inheritService) addWarning(rt *jobRuntime, code string) {
	s.update(rt, nil, func(j *inheritJob) {
		j.Warnings = append(j.Warnings, *jobProblemFor(code))
	})
}

func (s *inheritService) removeWarning(rt *jobRuntime, code string) {
	s.update(rt, nil, func(j *inheritJob) {
		j.Warnings = slices.DeleteFunc(j.Warnings, func(w jobProblem) bool { return w.Code == code })
	})
}

// finish saves the terminal job before releasing its lease, so peers can
// distinguish completion from interruption. Local readers and subscribers
// see the result after the release, when they can start another job. It
// returns the code the job ended with, which stopProblem may have changed.
func (s *inheritService) finish(rt *jobRuntime, status inheritJobStatus, code string) string {
	now := s.now()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	j := rt.job
	j.Status = status
	j.UpdatedAt = now
	j.FinishedAt = &now
	j.ConfirmDeadline = nil
	if code != "" {
		j.Error = stopProblem(j, code)
		code = j.Error.Code
	}
	for i := range j.Steps {
		switch {
		case j.Steps[i].Name == stepDone && status == jobStatusSucceeded:
			j.Steps[i].Status, j.Steps[i].StartedAt, j.Steps[i].FinishedAt = stepOK, &now, &now
			j.CurrentStep = stepDone
		case j.Steps[i].Status == stepPending:
			j.Steps[i].Status = stepSkipped
		case j.Steps[i].Status == stepRunning:
			j.Steps[i].Status, j.Steps[i].FinishedAt = stepFailed, &now
		}
	}
	snap := j.clone()
	rt.terminalSaveFailed = s.saveJobSnapshot(snap) != nil
	s.releaseActive(j.OwnerUserID, j.ID)
	s.publishJobLocked(rt, &jobEvent{Step: stepDone, Status: string(status), Code: code, At: &now}, snap)
	return code
}

// loadJob returns the job if it exists and belongs to userID; a job owned by
// someone else is reported as missing. A job left unfinished by a stopped
// process is shown as interrupted.
func (s *inheritService) loadJob(ctx context.Context, userID, jobID string) (*inheritJob, *jobRuntime, *apiProblem) {
	if rt := s.registry.get(jobID); rt != nil {
		rt.mu.Lock()
		job := rt.job.clone()
		rt.mu.Unlock()
		if job.OwnerUserID != userID {
			return nil, nil, errJobNotFound
		}
		if job.Status.terminal() {
			return job, nil, nil
		}
		return job, rt, nil
	}
	job, err := s.jobs.load(ctx, jobID)
	if err != nil {
		return nil, nil, errStoreUnavailable
	}
	if job == nil || job.OwnerUserID != userID {
		return nil, nil, errJobNotFound
	}
	if !job.Status.terminal() {
		holder, err := s.redis.Get(ctx, inheritActiveKeyPrefix+userID).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return nil, nil, errStoreUnavailable
		}
		if holder == jobID {
			gone, err := s.abandoned(ctx, job)
			if err != nil {
				return nil, nil, errStoreUnavailable
			}
			if !gone {
				return job, nil, nil
			}
		}
		job, err = s.jobs.load(ctx, jobID)
		if err != nil {
			return nil, nil, errStoreUnavailable
		}
		if job == nil || job.OwnerUserID != userID {
			return nil, nil, errJobNotFound
		}
		if job.Status.terminal() {
			return job, nil, nil
		}
		s.settleInterrupted(ctx, job)
	}
	return job, nil, nil
}

// settleInterrupted turns the record of a job whose process is gone into what
// its owner has to know: whether the code was used, and where the account is.
func (s *inheritService) settleInterrupted(ctx context.Context, job *inheritJob) {
	execute := job.step(stepExecute)
	if job.CodeState == "" && execute != nil && execute.Status != stepPending && execute.Status != stepSkipped {
		job.CodeState = codeStateUnknown
	}
	// The process may have stored the credential without living long enough to
	// record it; the vault knows.
	if job.VaultEntryID == "" && (job.CodeState == codeStateUnknown || job.CodeState == codeStateUsed) {
		if entries, err := s.vault.List(ctx, job.OwnerUserID); err == nil {
			for _, entry := range entries {
				if entry.JobID == job.ID {
					job.VaultEntryID, job.CodeState = entry.ID, codeStateUsed
				}
			}
		}
	}
	now := s.now()
	problem := stopProblem(job, codeJobInterrupted)
	job.Status, job.FinishedAt, job.Error, job.ConfirmDeadline = jobStatusFailed, &now, problem, nil
	if job.VaultEntryID != "" {
		for _, name := range []string{stepExecute, stepVaultStoreCredential} {
			if st := job.step(name); st != nil {
				st.Status = stepOK
			}
		}
		if len(job.LiveCode) == 0 && !slices.ContainsFunc(job.Warnings, func(w jobProblem) bool { return w.Code == codeIssueCodeFailed }) {
			job.Warnings = append(job.Warnings, *jobProblemFor(codeIssueCodeFailed))
		}
	}
	for i := range job.Steps {
		switch job.Steps[i].Status {
		case stepPending:
			job.Steps[i].Status = stepSkipped
		case stepRunning:
			job.Steps[i].Status, job.Steps[i].ErrorCode = stepFailed, problem.Code
		}
	}
}

func inheritHeartbeatKey(jobID string) string { return inheritHeartbeatKeyPrefix + jobID }

// startHeartbeat keeps the job's heartbeat key alive until the returned
// function is called.
func (s *inheritService) startHeartbeat(jobID string) func() {
	beat := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.redis.Set(ctx, inheritHeartbeatKey(jobID), "1", s.heartbeatTTL).Err()
	}
	beat()
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(s.heartbeatEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				beat()
			case <-stop:
				return
			}
		}
	}()
	return sync.OnceFunc(func() { close(stop) })
}

// abandoned reports whether an unfinished job was cut off with its process:
// its heartbeat has expired and nothing has touched the record for as long.
// Records without a heartbeat only end with their lease.
func (s *inheritService) abandoned(ctx context.Context, job *inheritJob) (bool, error) {
	if !job.Heartbeat || s.now().Sub(job.UpdatedAt) < s.heartbeatTTL {
		return false, nil
	}
	alive, err := s.redis.Exists(ctx, inheritHeartbeatKey(job.ID)).Result()
	return err == nil && alive == 0, err
}

// writeAudit records a system log row for a vault or job action. It never
// carries a secret: only IDs, the server and the masked game user ID.
func (s *inheritService) writeAudit(meta requestMeta, action, result, targetID string, metadata map[string]any) {
	if s.api == nil {
		return
	}
	targetType := "inherit_vault_entry"
	if strings.HasPrefix(action, "inherit.job.") {
		targetType = "inherit_job"
	}
	if strings.HasPrefix(action, "inherit.vault.key.") {
		targetType = "user"
	}
	var target *string
	if targetID != "" {
		t := targetID
		target = &t
	}
	user, role := meta.UserID, meta.Role
	if role == "" {
		role = "user"
	}
	actorType := harukiAPIHelper.SystemLogActorTypeUser
	if user == "" {
		actorType = harukiAPIHelper.SystemLogActorTypeSystem
	}
	entry := harukiAPIHelper.SystemLogEntry{
		ActorUserID: &user, ActorRole: &role, ActorType: actorType, Action: action, TargetType: &targetType, TargetID: target,
		Result: result, Metadata: metadata,
	}
	if meta.IP != "" {
		entry.IP, entry.UserAgent, entry.Method, entry.Path, entry.RequestID = &meta.IP, &meta.UserAgent, &meta.Method, &meta.Path, &meta.RequestID
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = harukiAPIHelper.WriteSystemLog(ctx, s.api, entry)
}

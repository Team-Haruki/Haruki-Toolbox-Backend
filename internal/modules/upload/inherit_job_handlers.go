package upload

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	usercore "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiSekai "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"

	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
)

const (
	newPasswordModeReuse  = "reuse"
	newPasswordModeRandom = "random"

	inheritPasswordMinLen = 8
	inheritPasswordMaxLen = 16
	inheritInputMaxLen    = 64

	wsTicketTTL    = 30 * time.Second
	wsTicketPrefix = "inherit:ws-ticket:"
)

var inheritIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{16}$`)

type createJobRequest struct {
	Server          string `json:"server"`
	UploadType      string `json:"upload_type"`
	InheritID       string `json:"inherit_id"`
	InheritPassword string `json:"inherit_password"`
	NewPasswordMode string `json:"new_password_mode"`
}

type createJobResponse struct {
	JobID string   `json:"job_id"`
	Job   *jobView `json:"job"`
}

// validateCreateJob checks everything that can be checked without the game
// server, so a malformed request never reaches it.
func validateCreateJob(req *createJobRequest) *apiProblem {
	if _, err := harukiUtils.ParseSupportedInheritUploadServer(req.Server); err != nil {
		return errInvalidServer
	}
	switch harukiUtils.UploadDataType(req.UploadType) {
	case harukiUtils.UploadDataTypeSuite, harukiUtils.UploadDataTypeMysekai:
	default:
		return errInvalidUploadType
	}
	req.InheritID = strings.TrimSpace(req.InheritID)
	if !inheritIDPattern.MatchString(req.InheritID) {
		return errInheritIDInvalid
	}
	if req.InheritPassword == "" || len(req.InheritPassword) > inheritInputMaxLen {
		return errInheritPwInvalid
	}
	switch req.NewPasswordMode {
	case newPasswordModeReuse:
		if !validInheritPassword(req.InheritPassword) {
			return errReusePasswordInvalid
		}
	case newPasswordModeRandom:
	default:
		return errNewPwModeInvalid
	}
	return nil
}

// validInheritPassword is what the game accepts for a new code: 8 to 16
// printable ASCII characters.
func validInheritPassword(pw string) bool {
	if len(pw) < inheritPasswordMinLen || len(pw) > inheritPasswordMaxLen {
		return false
	}
	for i := 0; i < len(pw); i++ {
		if pw[i] < 0x21 || pw[i] > 0x7e {
			return false
		}
	}
	return true
}

func captureMeta(c fiber.Ctx) (requestMeta, *apiProblem) {
	userID, err := usercore.CurrentUserID(c)
	if err != nil {
		return requestMeta{}, errUnauthenticated
	}
	role, _ := c.Locals("userRole").(string)
	return requestMeta{
		UserID:        strings.Clone(userID),
		Role:          strings.Clone(role),
		IP:            strings.Clone(c.IP()),
		UserAgent:     strings.Clone(c.Get("User-Agent")),
		Path:          strings.Clone(c.Path()),
		RequestID:     harukiAPIHelper.RequestID(c),
		Method:        strings.Clone(c.Method()),
		EmailVerified: usercore.IsCurrentUserEmailVerified(c),
	}, nil
}

func (s *inheritService) handleCreateJob(c fiber.Ctx) error {
	meta, p := captureMeta(c)
	if p != nil {
		return respondProblem(c, p)
	}
	if !s.available() {
		return respondProblem(c, errVaultUnavailable)
	}
	var req createJobRequest
	if err := c.Bind().Body(&req); err != nil {
		return respondProblem(c, errInvalidRequest)
	}
	if p := validateCreateJob(&req); p != nil {
		return respondProblem(c, p)
	}
	ctx := c.Context()
	if req.UploadType == string(harukiUtils.UploadDataTypeMysekai) {
		ok, err := s.hasVerifiedQQ(ctx, meta.UserID)
		if err != nil {
			return respondProblem(c, errStoreUnavailable)
		}
		if !ok {
			return respondProblem(c, errMysekaiRequiresQQ)
		}
	}
	hint, p := s.unlockHint(ctx, meta)
	if p != nil {
		return respondProblem(c, p)
	}
	rate, err := s.api.DBManager.Redis.IncrementWithTTL(ctx, inheritRateKeyPrefix+meta.UserID+":"+strconv.FormatInt(s.now().Unix()/3600, 10), 2*time.Hour)
	if err != nil {
		return respondProblem(c, errStoreUnavailable)
	}
	if rate > inheritJobsPerUserHour {
		return respondProblem(c, errJobRateLimited)
	}

	server := harukiUtils.SupportedInheritUploadServer(req.Server)
	allowed, retryAfter, breakerToken := s.breaker.Allow(server)
	if !allowed {
		c.Set("Retry-After", strconv.Itoa(retryAfterSeconds(retryAfter)))
		return respondProblem(c, errGameDegraded)
	}
	if !s.limiter.acquire(server) {
		s.breaker.ReleaseProbe(server, breakerToken)
		c.Set("Retry-After", strconv.Itoa(retryAfterSeconds(inheritBreakerRetryAfterFloor)))
		return respondProblem(c, errServerBusy)
	}
	admitted := false
	defer func() {
		if !admitted {
			s.limiter.release(server)
			s.breaker.ReleaseProbe(server, breakerToken)
		}
	}()

	job := newInheritJob(meta.UserID, req.Server, req.UploadType, req.NewPasswordMode, s.now())
	job.Unlock = hint
	rt := &jobRuntime{
		job:       job,
		code:      harukiSekai.InheritCode{InheritID: strings.Clone(req.InheritID), Password: strings.Clone(req.InheritPassword)},
		confirmCh: make(chan confirmation, 1),
		cancelCh:  make(chan struct{}, 1),
	}
	// Register before taking the lock: from the moment the lock names this
	// job, a concurrent create must find it running, not stale for lack of a
	// record.
	s.registry.add(rt)
	if running, p := s.claimActive(ctx, meta.UserID, job.ID); p != nil {
		s.registry.remove(job.ID)
		if p == errJobAlreadyRunning && running != "" {
			return respondJobAlreadyRunning(c, running)
		}
		return respondProblem(c, p)
	}
	// Authentication may have happened just before an administrator deleted or
	// banned the account. Recheck after taking the shared lifecycle lock.
	exists, err := s.api.DBManager.DB.User.Query().Where(userSchema.IDEQ(meta.UserID), userSchema.BannedEQ(false)).Exist(ctx)
	if err != nil || !exists {
		s.registry.remove(job.ID)
		s.releaseActive(meta.UserID, job.ID)
		return respondProblem(c, errStoreUnavailable)
	}
	if err := s.jobs.save(ctx, job); err != nil {
		s.registry.remove(job.ID)
		s.releaseActive(meta.UserID, job.ID)
		return respondProblem(c, errStoreUnavailable)
	}
	if !startBackgroundTask(s.runner, s.logger, "inherit-job", func() { s.run(rt, breakerToken) }) {
		s.registry.remove(job.ID)
		s.releaseActive(meta.UserID, job.ID)
		return respondProblem(c, errVaultUnavailable)
	}
	admitted = true
	s.writeAudit(meta, "inherit.job.create", "success", job.ID, map[string]any{
		"server": req.Server, "upload_type": req.UploadType, "new_password_mode": req.NewPasswordMode,
	})
	rt.mu.Lock()
	snap := rt.job.clone()
	rt.mu.Unlock()
	return harukiAPIHelper.Responses.UpdatedDataResponse(c, fiber.StatusAccepted, "job created", &createJobResponse{JobID: job.ID, Job: s.view(snap)})
}

// claimActive takes the owner's one-active-job lease. Any replica may recover
// an expired lease or replace one that points to a terminal job.
func (s *inheritService) claimActive(ctx context.Context, userID, jobID string) (string, *apiProblem) {
	key := inheritActiveKeyPrefix + userID
	for range activeClaimAttempts {
		acquired, err := s.redis.SetNX(ctx, key, jobID, inheritActiveLockTTL).Result()
		if err != nil {
			return "", errStoreUnavailable
		}
		if acquired {
			return "", nil
		}
		holder, err := s.redis.Get(ctx, key).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return "", errStoreUnavailable
		}
		if running, owner := s.activeHolder(ctx, holder); running {
			return ownedJobID(holder, owner, userID), errJobAlreadyRunning
		}
		// Replace the stale holder only if it is still the holder, so two
		// requests that both found it stale cannot both start a job.
		swapped, err := s.redis.Eval(ctx, activeLockSwapScript, []string{key}, holder, jobID, inheritActiveLockTTL.Milliseconds()).Int()
		if err != nil {
			return "", errStoreUnavailable
		}
		if swapped == 1 {
			return "", nil
		}
	}
	// The lock kept changing hands under us; another request is creating a
	// job for this owner right now.
	return "", errJobAlreadyRunning
}

const activeClaimAttempts = 3

// activeLockSwapScript sets KEYS[1] to ARGV[2] (TTL ARGV[3] ms) when it is
// unset or still holds ARGV[1].
const activeLockSwapScript = `
local current = redis.call('GET', KEYS[1])
if current == false or current == ARGV[1] then
  redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
  return 1
end
return 0
`

// activeLockReleaseScript deletes KEYS[1] only while it holds ARGV[1].
const activeLockReleaseScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`

// activeHolder reports whether the job holding the lock is still running,
// and its owner. A job in this process counts as running until it is
// finished or has been cancelled before executing: a cancelled job can never
// execute, so the owner may start the next one while it winds down. A job
// known only from the store counts as running while the lease is present, the
// shared job is unfinished and its process still sends heartbeats.
func (s *inheritService) activeHolder(ctx context.Context, holder string) (running bool, owner string) {
	if strings.HasPrefix(holder, harukiRedis.AccountDeletionLockPrefix) {
		return true, ""
	}
	if holder == "" {
		return false, ""
	}
	if rt := s.registry.get(holder); rt != nil {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		finishing := rt.job.Status.terminal() || (rt.cancelled && !rt.confirmed)
		return !finishing, rt.job.OwnerUserID
	}
	// Another replica may have claimed the key and still be saving its job.
	previous, err := s.jobs.load(ctx, holder)
	if err != nil || previous == nil {
		return true, ""
	}
	if previous.Status.terminal() {
		return false, previous.OwnerUserID
	}
	gone, err := s.abandoned(ctx, previous)
	return err != nil || !gone, previous.OwnerUserID
}

const renewActiveLeaseScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
    return redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
return 0
`

var errInheritLeaseLost = errors.New("inherit job lease lost")

func (s *inheritService) requireActiveLease(ctx context.Context, job *inheritJob) error {
	result, err := s.redis.Eval(ctx, renewActiveLeaseScript, []string{inheritActiveKeyPrefix + job.OwnerUserID}, job.ID, inheritActiveLockTTL.Milliseconds()).Int()
	if err != nil {
		return err
	}
	if result != 1 {
		return errInheritLeaseLost
	}
	return nil
}

// ownedJobID returns jobID when owner is userID, else "".
func ownedJobID(jobID, owner, userID string) string {
	if owner != userID {
		return ""
	}
	return jobID
}

// releaseActive drops the owner's lock if jobID still holds it. The check
// and the delete are one script, so a lock another job has just taken over
// is never removed.
func (s *inheritService) releaseActive(userID, jobID string) {
	if s.redis == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.redis.Eval(ctx, activeLockReleaseScript, []string{inheritActiveKeyPrefix + userID}, jobID).Err()
}

func (s *inheritService) queryVerifiedQQ(ctx context.Context, userID string) (bool, error) {
	return s.api.DBManager.DB.SocialPlatformInfo.Query().
		Where(
			socialplatforminfo.UserSocialPlatformInfoEQ(userID),
			socialplatforminfo.PlatformEQ(string(harukiAPIHelper.SocialPlatformQQ)),
			socialplatforminfo.Verified(true),
		).Exist(ctx)
}

func (s *inheritService) handleGetJob(c fiber.Ctx) error {
	meta, p := captureMeta(c)
	if p != nil {
		return respondProblem(c, p)
	}
	job, _, p := s.loadJob(c.Context(), meta.UserID, c.Params("job_id"))
	if p != nil {
		return respondProblem(c, p)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "ok", s.view(job))
}

// confirm is the confirm step: the step-up unlock (which also creates the
// owner's key on first use), then the public key goes to the waiting job.
func (s *inheritService) confirm(ctx context.Context, meta requestMeta, jobID string, in unlockInput) (*jobView, *apiProblem) {
	job, rt, p := s.loadJob(ctx, meta.UserID, jobID)
	if p != nil {
		return nil, p
	}
	if rt == nil && job.Status == jobStatusAwaitingConfirm {
		return nil, errJobOtherReplica
	}
	if rt == nil || !s.awaiting(rt) {
		return nil, errJobNotAwaiting
	}
	unlocked, res, p := s.unlockVault(ctx, meta, in, true)
	if p != nil {
		return nil, p
	}
	conf := confirmation{publicKey: append([]byte(nil), unlocked.PublicKey...), keyVersion: unlocked.KeyVersion}
	unlocked.Close()

	rt.mu.Lock()
	if rt.cancelled || rt.confirmed || rt.job.Status != jobStatusAwaitingConfirm {
		rt.mu.Unlock()
		return nil, errJobNotAwaiting
	}
	rt.confirmed = true
	rt.confirmCh <- conf
	if res.created {
		rt.job.Unlock = &jobUnlock{Kind: rt.job.Unlock.Kind, Initialized: true}
	}
	snap := rt.job.clone()
	rt.mu.Unlock()
	s.writeAudit(meta, "inherit.job.confirm", "success", jobID, map[string]any{"key_created": res.created, "key_rewrapped": res.rewrapped})
	return s.view(snap), nil
}

func (s *inheritService) awaiting(rt *jobRuntime) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.job.Status == jobStatusAwaitingConfirm && !rt.confirmed && !rt.cancelled
}

// cancel stops a job that has not been confirmed yet; nothing has been
// executed then, so the code stays valid.
func (s *inheritService) cancel(ctx context.Context, meta requestMeta, jobID string) (*jobView, *apiProblem) {
	job, rt, p := s.loadJob(ctx, meta.UserID, jobID)
	if p != nil {
		return nil, p
	}
	if rt == nil || job.Status.terminal() {
		return nil, errCannotCancel
	}
	rt.mu.Lock()
	// After the confirmation the job can only be stopped while it waits for
	// a captcha solve: the executing call has not been sent yet, and the
	// wait checks the cancellation under this lock before it goes on.
	if rt.confirmed && rt.job.Status != jobStatusAwaitingCaptcha && rt.job.Status != jobStatusSolvingCaptcha {
		rt.mu.Unlock()
		return nil, errCannotCancel
	}
	rt.cancelled = true
	stop := rt.stopPhase
	select {
	case rt.cancelCh <- struct{}{}:
	default:
	}
	snap := rt.job.clone()
	rt.mu.Unlock()
	if stop != nil {
		stop()
	}
	s.writeAudit(meta, "inherit.job.cancel", "success", jobID, nil)
	return s.view(snap), nil
}

func (s *inheritService) handleConfirm(c fiber.Ctx) error {
	meta, p := captureMeta(c)
	if p != nil {
		return respondProblem(c, p)
	}
	var in unlockInput
	if err := c.Bind().Body(&in); err != nil {
		return respondProblem(c, errInvalidRequest)
	}
	view, p := s.confirm(c.Context(), meta, c.Params("job_id"), in)
	if p != nil {
		return respondProblem(c, p)
	}
	return harukiAPIHelper.Responses.UpdatedDataResponse(c, fiber.StatusAccepted, "confirmed", view)
}

func (s *inheritService) handleCancel(c fiber.Ctx) error {
	meta, p := captureMeta(c)
	if p != nil {
		return respondProblem(c, p)
	}
	view, p := s.cancel(c.Context(), meta, c.Params("job_id"))
	if p != nil {
		return respondProblem(c, p)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "cancel requested", view)
}

type wsTicketResponse struct {
	Ticket    string `json:"ticket"`
	ExpiresIn int    `json:"expires_in"`
}

func wsTicketKey(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
	return wsTicketPrefix + hex.EncodeToString(sum[:])
}

// handleWSTicket issues a one-time ticket for the job's WebSocket. Browsers
// cannot set headers on a WebSocket, and cookies alone would let any site
// open one in the owner's name; the ticket can only be read by a same-origin
// authenticated request.
func (s *inheritService) handleWSTicket(c fiber.Ctx) error {
	meta, p := captureMeta(c)
	if p != nil {
		return respondProblem(c, p)
	}
	jobID := c.Params("job_id")
	if _, _, p := s.loadJob(c.Context(), meta.UserID, jobID); p != nil {
		return respondProblem(c, p)
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	ticket := base64.RawURLEncoding.EncodeToString(raw)
	if err := s.redis.Set(c.Context(), wsTicketKey(ticket), meta.UserID+"|"+jobID, wsTicketTTL).Err(); err != nil {
		return respondProblem(c, errStoreUnavailable)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "ok", &wsTicketResponse{Ticket: ticket, ExpiresIn: int(wsTicketTTL / time.Second)})
}

// redeemWSTicket consumes a ticket; it must have been issued to userID for
// jobID.
func (s *inheritService) redeemWSTicket(ctx context.Context, ticket, userID, jobID string) bool {
	if ticket == "" || len(ticket) > 128 {
		return false
	}
	value, err := s.redis.GetDel(ctx, wsTicketKey(ticket)).Result()
	if errors.Is(err, redis.Nil) || err != nil {
		return false
	}
	return value == userID+"|"+jobID
}

package upload

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"
	"unicode/utf8"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/inheritvault"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	"github.com/google/uuid"
)

const (
	unlockWorkLimit     = 12
	unlockWorkWindow    = time.Minute
	unlockWorkPrefix    = "inherit:vault:unlock-work:"
	unlockLeasePrefix   = "inherit:vault:unlock-lease:"
	unlockAttemptLimit  = 10
	unlockAttemptWindow = 15 * time.Minute
	unlockAttemptPrefix = "inherit:vault:unlock:"
	vaultPINMinLen      = 8
	vaultPINMaxLen      = 128
)

// unlockInput is the step-up secret every vault operation carries, in one of
// two formats:
//
//   - PIN: vault_pin without password. It opens a PIN based key.
//     previous_password next to it moves a password based key to that PIN; it
//     is the password the key was last protected with, and opening the key is
//     the only check of it.
//   - Password: password, accepted by Kratos. previous_password next to it
//     carries the key over after the Toolbox password changed. A vault_pin is
//     ignored unless the key is PIN based or a new key must be.
//
// create_key next to vault_pin says that the owner just chose the PIN for a
// new key. An identity with a password sends that as well (newKeySecret); one
// without can leave create_key out.
type unlockInput struct {
	Password         string `json:"password"`
	PreviousPassword string `json:"previous_password"`
	VaultPIN         string `json:"vault_pin"`
	CreateKey        bool   `json:"create_key"`
}

// unlockResult says what unlocking had to do besides opening the key.
type unlockResult struct {
	created   bool
	rewrapped bool
	// untried means the server could not try the secret; the attempt is
	// given back.
	untried bool
}

const refundBusyUnlockScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] and redis.call('GET', KEYS[2]) == ARGV[2] then
    return redis.call('DECR', KEYS[2])
end
return 0
`

// unlockVault is the step-up check of the inherit vault. It verifies the
// owner's secret and returns their private key in memory (Close it). When
// allowCreate is set and the owner has no key yet, the same input creates
// one. Failed and successful attempts alike count against a per-user limit;
// a success resets the incorrect-secret budget. The work budget never resets
// on success.
func (s *inheritService) unlockVault(ctx context.Context, meta requestMeta, in unlockInput, allowCreate bool) (*inheritvault.Unlocked, unlockResult, *apiProblem) {
	var res unlockResult
	if !s.available() {
		return nil, res, errVaultUnavailable
	}
	lockKey := unlockLeasePrefix + meta.UserID
	token := uuid.NewString()
	redis := s.api.DBManager.Redis
	acquired, err := redis.Redis.SetNX(ctx, lockKey, token, 2*time.Minute).Result()
	if err != nil {
		return nil, res, errStoreUnavailable
	}
	if !acquired {
		return nil, res, errUnlockRateLimited
	}
	defer func() {
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_, _ = redis.DeleteCacheIfValueMatches(release, lockKey, token)
	}()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	work, err := redis.IncrementWithTTL(ctx, unlockWorkPrefix+meta.UserID, unlockWorkWindow)
	if err != nil {
		return nil, res, errStoreUnavailable
	}
	if work > unlockWorkLimit {
		return nil, res, errUnlockRateLimited
	}
	attemptKey := unlockAttemptPrefix + meta.UserID
	count, err := s.api.DBManager.Redis.IncrementWithTTL(ctx, attemptKey, unlockAttemptWindow)
	if err != nil {
		return nil, res, errStoreUnavailable
	}
	if count > unlockAttemptLimit {
		return nil, res, errUnlockRateLimited
	}
	unlocked, res, p := s.unlockOrCreate(ctx, meta, in, allowCreate)
	if p == nil {
		_ = s.redis.Del(ctx, attemptKey).Err()
	} else if res.untried {
		refund, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = s.redis.Eval(refund, refundBusyUnlockScript, []string{lockKey, attemptKey}, token, count).Err()
	}
	return unlocked, res, p
}

func (s *inheritService) unlockOrCreate(ctx context.Context, meta requestMeta, in unlockInput, allowCreate bool) (*inheritvault.Unlocked, unlockResult, *apiProblem) {
	var res unlockResult
	info, err := s.vault.KeyInfo(ctx, meta.UserID)
	if errors.Is(err, inheritvault.ErrNoKey) {
		if !allowCreate {
			return nil, res, errVaultNotInitialized
		}
		kind, secret, p := s.newKeySecret(ctx, meta, in)
		if p != nil {
			return nil, res, p
		}
		u, err := s.vault.CreateKey(ctx, meta.UserID, kind, []byte(secret))
		s.logKeyChange(meta, "inherit.vault.key.create", map[string]any{"secret_kind": kind}, err)
		if errors.Is(err, inheritvault.ErrKDFBusy) {
			res.untried = true
			return nil, res, errStoreUnavailable
		}
		if err != nil {
			return nil, res, internalProblem(err)
		}
		s.mailOwner(meta, mailtemplate.InheritVaultKeyCreated(s.keyChange(meta, kind)))
		res.created = true
		return u, res, nil
	}
	if err != nil {
		return nil, res, errStoreUnavailable
	}
	move, kind := in.movesToPIN(info.SecretKind), info.SecretKind
	if move {
		kind = inheritvault.SecretKindPIN
	}
	secret, p := s.checkSecret(ctx, meta, kind, in)
	if p != nil {
		return nil, res, p
	}
	var u *inheritvault.Unlocked
	if move {
		u, err = s.moveKeyToPIN(ctx, meta, in.PreviousPassword, secret)
	} else {
		u, err = s.vault.Unlock(ctx, meta.UserID, []byte(secret))
	}
	switch {
	case err == nil:
		res.rewrapped = move
		return u, res, nil
	case move && errors.Is(err, inheritvault.ErrNoKey):
		// Another request changed or reset the key meanwhile; a repeat sees
		// the new state.
		return nil, res, errStoreUnavailable
	case errors.Is(err, inheritvault.ErrKDFBusy):
		res.untried = true
		return nil, res, errStoreUnavailable
	case errors.Is(err, inheritvault.ErrMasterKey), errors.Is(err, inheritvault.ErrPublicKey):
		// Neither a wrong secret nor a changed one: only the operator can
		// help, so nothing here may suggest a vault reset.
		s.logger.Errorf("Inherit vault key of user %s cannot be opened: %v", meta.UserID, err)
		res.untried = true
		return nil, res, errVaultUnavailable
	case !errors.Is(err, inheritvault.ErrDecrypt):
		return nil, res, internalProblem(err)
	case move:
		return nil, res, errPreviousPwInvalid
	case info.SecretKind == inheritvault.SecretKindPIN:
		return nil, res, errPINInvalid
	case in.PreviousPassword == "":
		// Kratos accepted the password but it does not open the key: the
		// password changed since the key was made.
		return nil, res, errVaultPasswordChanged
	}
	u, err = s.vault.Rewrap(ctx, meta.UserID, []byte(in.PreviousPassword), []byte(secret))
	s.logKeyChange(meta, "inherit.vault.key.rewrap", nil, err)
	if errors.Is(err, inheritvault.ErrKDFBusy) {
		res.untried = true
		return nil, res, errStoreUnavailable
	}
	if errors.Is(err, inheritvault.ErrDecrypt) {
		return nil, res, errPreviousPwInvalid
	}
	if errors.Is(err, inheritvault.ErrPublicKey) {
		// As for an unlock above.
		s.logger.Errorf("Inherit vault key of user %s cannot be opened: %v", meta.UserID, err)
		res.untried = true
		return nil, res, errVaultUnavailable
	}
	if errors.Is(err, inheritvault.ErrNoKey) {
		// As for a move above.
		return nil, res, errStoreUnavailable
	}
	if err != nil {
		return nil, res, internalProblem(err)
	}
	res.rewrapped = true
	return u, res, nil
}

// logKeyChange writes the system log entry for a call that creates the vault
// key or changes what protects it; err is the result of the call.
func (s *inheritService) logKeyChange(meta requestMeta, action string, details map[string]any, err error) {
	switch {
	case err == nil:
		s.writeAudit(meta, action, "success", meta.UserID, details)
	case errors.Is(err, inheritvault.ErrDecrypt), errors.Is(err, inheritvault.ErrNoKey),
		errors.Is(err, inheritvault.ErrKDFBusy), errors.Is(err, inheritvault.ErrMasterKey), errors.Is(err, inheritvault.ErrPublicKey):
		// Refused, nothing was stored.
	default:
		// The database may have stored the change and only its answer got
		// lost, so this can be the only trace of it.
		failure := map[string]any{"reason": codeInternal}
		maps.Copy(failure, details)
		s.writeAudit(meta, action, "failure", meta.UserID, failure)
	}
}

// secretKindFor picks the secret a new key is wrapped with when the request
// does not ask for a PIN: the password of an identity that has one.
func (s *inheritService) secretKindFor(ctx context.Context, meta requestMeta) (string, *apiProblem) {
	_, identityID, err := s.userEmail(ctx, meta.UserID)
	if err != nil {
		return "", errIdentityUnavailable
	}
	hasPassword, err := s.hasPassword(meta.context(ctx), identityID)
	if err != nil {
		return "", errIdentityUnavailable
	}
	if hasPassword {
		return inheritvault.SecretKindPassword, nil
	}
	return inheritvault.SecretKindPIN, nil
}

// checkSecret validates the input for kind. A password must be accepted by
// Kratos (that is the step-up); a PIN is checked by opening the key.
func (s *inheritService) checkSecret(ctx context.Context, meta requestMeta, kind string, in unlockInput) (string, *apiProblem) {
	if kind == inheritvault.SecretKindPIN {
		if in.VaultPIN == "" {
			return "", errPINRequired
		}
		if n := utf8.RuneCountInString(in.VaultPIN); n < vaultPINMinLen || n > vaultPINMaxLen {
			return "", errPINFormat
		}
		return in.VaultPIN, nil
	}
	if in.Password == "" {
		return "", errPasswordRequired
	}
	_, identityID, err := s.userEmail(ctx, meta.UserID)
	if err != nil {
		return "", errIdentityUnavailable
	}
	if err := s.verifyPassword(meta.context(ctx), identityID, in.Password); err != nil {
		if errors.Is(err, errPasswordRejected) {
			return "", errPasswordInvalid
		}
		return "", errIdentityUnavailable
	}
	return in.Password, nil
}

// unlockHint tells a new job which secret its confirm step will need.
func (s *inheritService) unlockHint(ctx context.Context, meta requestMeta) (*jobUnlock, *apiProblem) {
	info, err := s.vault.KeyInfo(ctx, meta.UserID)
	if err == nil {
		return &jobUnlock{Kind: info.SecretKind, Initialized: true}, nil
	}
	if !errors.Is(err, inheritvault.ErrNoKey) {
		return nil, errStoreUnavailable
	}
	kind, p := s.secretKindFor(ctx, meta)
	if p != nil {
		return nil, p
	}
	return &jobUnlock{Kind: kind, Initialized: false}, nil
}

// errPasswordRejected means Kratos refused the password (as opposed to
// Kratos being unreachable).
var errPasswordRejected = errors.New("password rejected")

func (s *inheritService) verifyKratosPassword(ctx context.Context, identityID, password string) error {
	if s.api == nil || s.api.SessionHandler == nil || !s.api.SessionHandler.UsesKratosProvider() {
		return errors.New("kratos is not configured")
	}
	err := s.api.SessionHandler.VerifyKratosPasswordByIdentityID(ctx, identityID, password)
	if harukiAPIHelper.IsKratosInvalidCredentialsError(err) || harukiAPIHelper.IsKratosInvalidInputError(err) {
		return errPasswordRejected
	}
	return err
}

func (s *inheritService) kratosHasPassword(ctx context.Context, identityID string) (bool, error) {
	if s.api == nil || s.api.SessionHandler == nil || !s.api.SessionHandler.UsesKratosProvider() {
		return false, errors.New("kratos is not configured")
	}
	return s.api.SessionHandler.KratosIdentityHasPassword(ctx, identityID)
}

func (s *inheritService) queryUserEmail(ctx context.Context, userID string) (string, string, error) {
	u, err := s.api.DBManager.DB.User.Query().Where(userSchema.IDEQ(userID)).Only(ctx)
	if err != nil {
		return "", "", err
	}
	identityID := ""
	if u.KratosIdentityID != nil {
		identityID = strings.TrimSpace(*u.KratosIdentityID)
	}
	if identityID == "" {
		return u.Email, "", errors.New("identity not linked")
	}
	return u.Email, identityID, nil
}

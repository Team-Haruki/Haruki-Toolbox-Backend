package adminagent

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"entgo.io/ent/dialect/sql"
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/adminagenttoken"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/google/uuid"
)

var (
	errInvalidToken  = errors.New("name must be 1-64 characters on one line, and scopes must name at least one known scope")
	errTokenLimit    = errors.New("too many active tokens")
	errTokenNotFound = errors.New("token not found")
	errNotAllowed    = errors.New("the administrator may not have tokens")
)

// lastUsedPrecision bounds the writes that reading causes.
const lastUsedPrecision = time.Minute

// tokenService keeps the tokens and checks them. It knows nothing of HTTP.
type tokenService struct {
	db     *postgresql.Client
	config Config
	now    func() time.Time
}

// ownerProblem says why somebody may not have tokens (any more), or "". The
// user has to be loaded with role and banned.
func (s *tokenService) ownerProblem(owner *postgresql.User) string {
	switch {
	case owner == nil:
		return refusedOwnerGone
	case !s.config.allows(owner.ID):
		return refusedOwnerNotAllowed
	case owner.Banned:
		return refusedOwnerBanned
	case adminCoreModule.NormalizeRole(string(owner.Role)) != adminCoreModule.RoleSuperAdmin:
		return refusedOwnerRole
	}
	return ""
}

func ownerFields(query *postgresql.UserQuery) {
	query.Select(userSchema.FieldID, userSchema.FieldRole, userSchema.FieldBanned)
}

// list returns the active tokens of the user, then those that ended lately, the
// newest first.
func (s *tokenService) list(ctx context.Context, userID string) ([]*postgresql.AdminAgentToken, error) {
	now := s.now().UTC()
	since := now.Add(-endedTokensShownFor)
	rows, err := s.db.AdminAgentToken.Query().
		Where(
			adminagenttoken.UserIDEQ(userID),
			adminagenttoken.Or(
				adminagenttoken.RevokedAtGTE(since),
				adminagenttoken.And(adminagenttoken.RevokedAtIsNil(), adminagenttoken.ExpiresAtGTE(since)),
			),
		).
		Order(adminagenttoken.ByCreatedAt(sql.OrderDesc()), adminagenttoken.ByID()).
		All(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(rows, func(a, b *postgresql.AdminAgentToken) int {
		ended := func(row *postgresql.AdminAgentToken) int {
			if statusOf(row, now) == tokenActive {
				return 0
			}
			return 1
		}
		return ended(a) - ended(b)
	})
	return rows, nil
}

// create makes a token for the user. The second result is the token itself,
// which exists nowhere else.
func (s *tokenService) create(ctx context.Context, userID, name string, rawScopes []string) (*postgresql.AdminAgentToken, string, error) {
	name = strings.TrimSpace(name)
	chosen, known := chosenScopes(rawScopes)
	if length := utf8.RuneCountInString(name); !known || length == 0 || length > maxTokenNameRunes ||
		!utf8.ValidString(name) || strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsGraphic(r) }) {
		return nil, "", errInvalidToken
	}

	// Two requests at once would both count one active token. This is also the
	// reservation under which the role of a user changes.
	release, err := s.db.LockUserMutations(ctx, userID)
	if err != nil {
		return nil, "", fmt.Errorf("reserve the administrator: %w", err)
	}
	defer release()
	query := s.db.User.Query().Where(userSchema.IDEQ(userID))
	ownerFields(query)
	owner, err := query.Only(ctx)
	if postgresql.IsNotFound(err) {
		return nil, "", errNotAllowed
	}
	if err != nil {
		return nil, "", fmt.Errorf("read the administrator: %w", err)
	}
	if s.ownerProblem(owner) != "" {
		return nil, "", errNotAllowed
	}
	now := s.now().UTC()
	active, err := s.db.AdminAgentToken.Query().
		Where(adminagenttoken.UserIDEQ(userID), adminagenttoken.RevokedAtIsNil(), adminagenttoken.ExpiresAtGT(now)).
		Count(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("count active tokens: %w", err)
	}
	if active >= maxActiveTokens {
		return nil, "", errTokenLimit
	}

	names := make([]string, len(chosen))
	for i, scope := range chosen {
		names[i] = string(scope)
	}
	token, hash := newToken()
	row, err := s.db.AdminAgentToken.Create().
		SetID(uuid.NewString()).
		SetUserID(userID).
		SetName(name).
		SetTokenSha256(hash).
		SetScopes(names).
		SetCreatedAt(now).
		SetExpiresAt(now.Add(tokenLifetime)).
		Save(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("store the token: %w", err)
	}
	return row, token, nil
}

// revoke ends a token of the user. Doing it again changes nothing.
func (s *tokenService) revoke(ctx context.Context, userID, tokenID string) (row *postgresql.AdminAgentToken, changed bool, err error) {
	count, err := s.db.AdminAgentToken.Update().
		Where(adminagenttoken.IDEQ(tokenID), adminagenttoken.UserIDEQ(userID), adminagenttoken.RevokedAtIsNil()).
		SetRevokedAt(s.now().UTC()).
		Save(ctx)
	if err != nil {
		return nil, false, err
	}
	row, err = s.db.AdminAgentToken.Query().Where(adminagenttoken.IDEQ(tokenID), adminagenttoken.UserIDEQ(userID)).Only(ctx)
	if postgresql.IsNotFound(err) {
		return nil, false, errTokenNotFound
	}
	return row, count > 0, err
}

// Why a token is refused. The client is never told which one it was.
const (
	refusedNoToken         = "missing_token"
	refusedSeveralTokens   = "several_tokens"
	refusedMalformed       = "malformed_token"
	refusedUnknown         = "unknown_token"
	refusedExpired         = "expired_token"
	refusedRevoked         = "revoked_token"
	refusedOwnerGone       = "owner_gone"
	refusedOwnerNotAllowed = "owner_not_allowed"
	refusedOwnerBanned     = "owner_banned"
	refusedOwnerRole       = "owner_role"
)

// authenticate finds the token and checks it and its owner anew. refused is ""
// for a token that may be used now. The row comes with a refusal too when the
// token is known.
func (s *tokenService) authenticate(ctx context.Context, token string) (row *postgresql.AdminAgentToken, refused string, err error) {
	if !hasTokenForm(token) {
		return nil, refusedMalformed, nil
	}
	hash := hashToken(token)
	row, err = s.db.AdminAgentToken.Query().
		Where(adminagenttoken.TokenSha256EQ(hash)).
		WithUser(ownerFields).
		Only(ctx)
	if postgresql.IsNotFound(err) {
		return nil, refusedUnknown, nil
	}
	if err != nil {
		return nil, "", err
	}
	if subtle.ConstantTimeCompare([]byte(row.TokenSha256), []byte(hash)) != 1 {
		return nil, refusedUnknown, nil
	}
	now := s.now().UTC()
	if refused := s.refusal(row, now); refused != "" {
		return row, refused, nil
	}
	s.markUsed(ctx, row, now)
	return row, "", nil
}

// refusal says why a token may not be used, or "". It has to be loaded with its
// owner.
func (s *tokenService) refusal(row *postgresql.AdminAgentToken, now time.Time) string {
	switch statusOf(row, now) {
	case tokenRevoked:
		return refusedRevoked
	case tokenExpired:
		return refusedExpired
	}
	return s.ownerProblem(row.Edges.User)
}

// recheck looks again at a token that authenticate has let in, for work that had
// to wait.
func (s *tokenService) recheck(ctx context.Context, tokenID string) (refused string, err error) {
	row, err := s.db.AdminAgentToken.Query().Where(adminagenttoken.IDEQ(tokenID)).WithUser(ownerFields).Only(ctx)
	if postgresql.IsNotFound(err) {
		return refusedUnknown, nil
	}
	if err != nil {
		return "", err
	}
	return s.refusal(row, s.now().UTC()), nil
}

// markUsed notes the use for the owner to see. Nothing depends on it, so a
// failure is only logged.
func (s *tokenService) markUsed(ctx context.Context, row *postgresql.AdminAgentToken, now time.Time) {
	before := now.Add(-lastUsedPrecision)
	if row.LastUsedAt != nil && row.LastUsedAt.After(before) {
		return
	}
	err := s.db.AdminAgentToken.Update().
		Where(adminagenttoken.IDEQ(row.ID), adminagenttoken.Or(adminagenttoken.LastUsedAtIsNil(), adminagenttoken.LastUsedAtLTE(before))).
		SetLastUsedAt(now).
		Exec(ctx)
	if err != nil {
		harukiLogger.Warnf("Could not note the use of agent token %s: %v", row.ID, err)
	}
}

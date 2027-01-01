package adminusers

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformTime "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/timeutil"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

func resolveUploadLogTimeRange(fromRaw, toRaw string, now time.Time) (time.Time, time.Time, error) {
	return platformTime.ResolveUploadLogTimeRange(fromRaw, toRaw, now)
}

func sanitizeBanReason(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}

	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(trimmed) > maxBanReasonLength {
		return nil, fiber.NewError(fiber.StatusBadRequest, "ban reason exceeds max length")
	}

	reason := trimmed
	return &reason, nil
}

var adminNow = time.Now

func adminNowUTC() time.Time {
	return adminNow().UTC()
}

func applyManagedTargetUserUpdateGuards(query *postgresql.UserUpdate, actorUserID, actorRole, targetUserID string) *postgresql.UserUpdate {
	guarded := query.Where(
		userSchema.IDEQ(strings.TrimSpace(targetUserID)),
		userSchema.IDNEQ(strings.TrimSpace(actorUserID)),
	)
	if !adminCoreModule.CanManageAdmins(actorRole) {
		guarded = guarded.Where(userSchema.RoleEQ(userSchema.RoleUser))
	}
	return guarded
}

func visibleAdminTargetUsers(query *postgresql.UserQuery, actorRole string) *postgresql.UserQuery {
	if adminCoreModule.NormalizeRole(actorRole) == adminCoreModule.RoleSuperAdmin {
		return query
	}
	return query.Where(userSchema.RoleNEQ(userSchema.RoleSuperAdmin))
}

func scopeAdminUserQueryForActor(query *postgresql.UserQuery, actorUserID, actorRole string) *postgresql.UserQuery {
	return visibleAdminTargetUsers(query, actorRole).Where(userSchema.IDNEQ(strings.TrimSpace(actorUserID)))
}

// lockVisibleAdminTarget checks visibility before it waits for a reservation,
// which could otherwise reveal activity of a hidden target. Callers still
// authorize after locking.
func lockVisibleAdminTarget(ctx context.Context, db *postgresql.Client, role, id string) (func(), error) {
	if adminCoreModule.NormalizeRole(role) != adminCoreModule.RoleSuperAdmin {
		visible, err := visibleAdminTargetUsers(db.User.Query(), role).Where(userSchema.IDEQ(id)).Exist(ctx)
		if err != nil {
			return nil, err
		}
		if !visible {
			return nil, fiber.NewError(fiber.StatusNotFound, "user not found")
		}
	}
	return db.LockUserMutations(ctx, id)
}

// targetLockWait is how long an admin action waits for its targets, all of them
// together. A free lock takes no time; targetLockLeast is what is left for one
// after others have used up the time.
var (
	targetLockWait  = 5 * time.Second
	targetLockLeast = 100 * time.Millisecond
)

// targetLocks reserves the targets of one admin action one after the other, so
// that a busy user stands in the way of nobody else.
type targetLocks struct {
	db    *postgresql.Client
	until time.Time
}

func newTargetLocks(db *postgresql.Client) *targetLocks {
	return &targetLocks{db: db, until: time.Now().Add(targetLockWait)}
}

func (l *targetLocks) lock(ctx context.Context, id string) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, max(time.Until(l.until), targetLockLeast))
	defer cancel()
	return l.db.LockUserMutations(ctx, id)
}

func resolveManagedTargetUserUpdateMiss(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, actorUserID, actorRole, targetUserID string) error {
	target, err := visibleAdminTargetUsers(apiHelper.DBManager.DB.User.Query(), actorRole).
		Where(userSchema.IDEQ(strings.TrimSpace(targetUserID))).
		Select(userSchema.FieldID, userSchema.FieldRole).
		Only(c.Context())
	if err != nil {
		if postgresql.IsNotFound(err) {
			return fiber.NewError(fiber.StatusNotFound, "user not found")
		}
		return harukiAPIHelper.InternalError(c, err, "failed to query target user")
	}
	if err := adminCoreModule.EnsureAdminCanManageTargetUser(actorUserID, actorRole, target.ID, string(target.Role)); err != nil {
		return err
	}
	return fiber.NewError(fiber.StatusConflict, "target user changed during update")
}

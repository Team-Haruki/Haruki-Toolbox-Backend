package usercore

import (
	"context"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/predicate"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// EnsureNotBanned returns the answer for a user who may not act, a *fiber.Error:
// 403 with the reason of their ban, 401 when they no longer exist and 503 when
// the database does not say.
func EnsureNotBanned(ctx context.Context, db *postgresql.Client, userID string) error {
	found, err := refuseBanned(ctx, db, userSchema.IDEQ(userID))
	if err == nil && !found {
		return fiber.NewError(fiber.StatusUnauthorized, "invalid user session")
	}
	return err
}

// refuseBanned returns an error for a banned user, and also if nobody can tell.
func refuseBanned(ctx context.Context, db *postgresql.Client, who predicate.User) (found bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, harukiAPIHelper.StoreCheckTimeout)
	defer cancel()
	user, err := db.User.Query().
		Where(who).
		Select(userSchema.FieldBanned, userSchema.FieldBanReason).
		Only(ctx)
	if postgresql.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		harukiLogger.Errorf("Failed to check whether a user is banned: %v", err)
		return false, fiber.NewError(fiber.StatusServiceUnavailable, "failed to validate user status")
	}
	if !user.Banned {
		return true, nil
	}
	message := "Your account has been banned"
	if user.BanReason != nil && *user.BanReason != "" {
		message += ": " + *user.BanReason
	}
	return true, fiber.NewError(fiber.StatusForbidden, message)
}

// LockUser is LockUserMutations for a change that users make themselves. It
// looks at the ban again under the lock, because CheckUserNotBanned did so when
// the request came in and the request may have waited since. A ban waits for
// this lock, so no change of the user is stored after it. A route that takes
// another lock calls EnsureNotBanned once it has it.
func LockUser(ctx context.Context, db *postgresql.Client, userID string) (release func(), err error) {
	release, err = db.LockUserMutations(ctx, userID)
	return unlessBanned(ctx, db, userID, release, err)
}

// LockUserAndIdentity is LockUser for a change that also has to find out whether
// somebody else has the same social account.
func LockUserAndIdentity(ctx context.Context, db *postgresql.Client, userID, platform, platformUserID string) (release func(), err error) {
	release, err = db.LockIdentityAndUserMutations(ctx, platform, platformUserID, userID)
	return unlessBanned(ctx, db, userID, release, err)
}

func unlessBanned(ctx context.Context, db *postgresql.Client, userID string, release func(), err error) (func(), error) {
	if err != nil {
		return nil, err
	}
	if err := EnsureNotBanned(ctx, db, userID); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// LockFailureReason is what the audit log says about a change that LockUser or
// EnsureNotBanned refused: that the user is banned, or fallback.
func LockFailureReason(err error, fallback string) string {
	if refusal, ok := err.(*fiber.Error); ok && refusal.Code == fiber.StatusForbidden {
		return "user_banned"
	}
	return fallback
}

// RespondFiberOrInternal answers with a *fiber.Error as it is, and with a 500
// and message for any other error.
func RespondFiberOrInternal(c fiber.Ctx, err error, message string) error {
	if refusal, ok := err.(*fiber.Error); ok {
		return harukiAPIHelper.RespondError(c, refusal)
	}
	return harukiAPIHelper.ErrorInternal(c, err, message)
}

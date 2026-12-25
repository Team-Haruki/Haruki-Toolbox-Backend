package adminusers

import (
	"context"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

func executeBatchBan(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, actorUserID, actorRole, targetUserID string, reason *string) (int, error) {
	update := applyManagedTargetUserUpdateGuards(
		apiHelper.DBManager.DB.User.Update().SetBanned(true),
		actorUserID,
		actorRole,
		targetUserID,
	)
	if reason != nil {
		update.SetBanReason(*reason)
	} else {
		update.ClearBanReason()
	}
	return update.Save(ctx)
}

// awaitBannedUsers waits for what the users of a batch had begun before their
// ban, and notes in results who is still busy.
func awaitBannedUsers(ctx context.Context, locks *targetLocks, results []batchUserOperationItemResult) {
	for i := range results {
		item := &results[i]
		if !item.Success || !awaitRunningOperations(ctx, locks, item.UserID) {
			continue
		}
		item.Message = banMessage(item.Code == adminBatchResultCodeCleanupFailed, true)
		if item.Code == "" {
			item.Code = adminBatchResultCodeBusy
		}
	}
}

func executeBatchUnban(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, actorUserID, actorRole, targetUserID string) (int, error) {
	return applyManagedTargetUserUpdateGuards(
		apiHelper.DBManager.DB.User.Update().
			SetBanned(false).
			ClearBanReason(),
		actorUserID,
		actorRole,
		targetUserID,
	).Save(ctx)
}

func executeBatchForceLogout(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, kratosIdentityID *string) error {
	if clearManagedUserSessions(ctx, apiHelper, kratosIdentityID) {
		return fiber.NewError(fiber.StatusInternalServerError, "failed to revoke kratos sessions")
	}
	return nil
}

type batchUserInfo struct {
	ID               string
	Role             string
	KratosIdentityID *string
}

func batchFetchUsers(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, userIDs []string, actorRole string) (map[string]*batchUserInfo, error) {
	users, err := visibleAdminTargetUsers(apiHelper.DBManager.DB.User.Query(), actorRole).
		Where(user.IDIn(userIDs...)).
		Select(user.FieldID, user.FieldRole, user.FieldKratosIdentityID).
		All(ctx)
	if err != nil {
		return nil, err
	}
	result := make(map[string]*batchUserInfo, len(users))
	for _, u := range users {
		result[u.ID] = &batchUserInfo{
			ID:               u.ID,
			Role:             string(u.Role),
			KratosIdentityID: u.KratosIdentityID,
		}
	}
	return result, nil
}

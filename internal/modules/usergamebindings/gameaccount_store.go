package usergamebindings

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"
)

func clearGameAccountPublicCaches(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, serverStr, gameUserIDStr string) {
	if apiHelper == nil || apiHelper.DBManager == nil || apiHelper.DBManager.Redis == nil {
		return
	}
	gameUserID, err := strconv.ParseInt(strings.TrimSpace(gameUserIDStr), 10, 64)
	if err != nil {
		harukiLogger.Warnf("Failed to parse game user id for cache clear: server=%s gameUserID=%s err=%v", serverStr, gameUserIDStr, err)
		return
	}
	ctx, cancel := harukiAPIHelper.CleanupContext(ctx)
	defer cancel()
	if err := apiHelper.DBManager.Redis.ClearPublicGameDataCaches(ctx, serverStr, gameUserID); err != nil {
		harukiLogger.Warnf("Failed to clear public game data caches: server=%s gameUserID=%s err=%v", serverStr, gameUserIDStr, err)
	}
}

func getUserBindings(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, userID string) ([]harukiAPIHelper.GameAccountBinding, error) {
	bindings, err := apiHelper.DBManager.DB.GameAccountBinding.
		Query().
		Where(gameaccountbinding.HasUserWith(userSchema.IDEQ(userID))).
		All(ctx)
	if err != nil {
		return nil, err
	}
	var resp []harukiAPIHelper.GameAccountBinding
	for _, b := range bindings {
		resp = append(resp, harukiAPIHelper.GameAccountBinding{
			Server:    utils.SupportedDataUploadServer(b.Server),
			UserID:    b.GameUserID,
			Verified:  b.Verified,
			IsDefault: b.IsDefault,
			Suite:     b.Suite,
			Mysekai:   b.Mysekai,
		})
	}
	return resp, nil
}

// userHasOtherDefaultBinding reports whether the user owns a default-marked
// binding other than excludeBindingID (pass 0 to consider all bindings).
func userHasOtherDefaultBinding(ctx context.Context, client *postgresql.Client, userID string, excludeBindingID int) (bool, error) {
	query := client.GameAccountBinding.Query().
		Where(
			gameaccountbinding.HasUserWith(userSchema.IDEQ(strings.TrimSpace(userID))),
			gameaccountbinding.IsDefaultEQ(true),
		)
	if excludeBindingID != 0 {
		query = query.Where(gameaccountbinding.IDNEQ(excludeBindingID))
	}
	return query.Exist(ctx)
}

func queryExistingBinding(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, serverStr, gameUserIDStr string) (*postgresql.GameAccountBinding, error) {
	existing, err := apiHelper.DBManager.DB.GameAccountBinding.
		Query().
		Where(
			gameaccountbinding.ServerEQ(serverStr),
			gameaccountbinding.GameUserID(gameUserIDStr),
		).
		WithUser().
		Only(ctx)
	if err != nil {
		if postgresql.IsNotFound(err) {
			return nil, nil
		}
		harukiLogger.Errorf("Failed to query existing binding: %v", err)
		return nil, err
	}
	return existing, nil
}

func queryOwnedBinding(ctx context.Context, db *postgresql.Client, userID, server, gameUserID string) (*postgresql.GameAccountBinding, error) {
	return db.GameAccountBinding.Query().Where(
		gameaccountbinding.ServerEQ(server),
		gameaccountbinding.GameUserIDEQ(gameUserID),
		gameaccountbinding.HasUserWith(userSchema.IDEQ(userID)),
	).Only(ctx)
}

type gameAccountBindingSaveResult struct {
	Transferred         bool
	PreviousOwnerUserID string
	PreviousOwnerEmail  string
}

var errGameAccountBindingOwnerBanned = errors.New("game account binding owner is banned")

var sendGameAccountBindingTransferMail = func(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, email string, msg harukiSMTP.Message) error {
	return apiHelper.SMTPClient.SendMessage([]string{email}, msg, "")
}

func saveGameAccountBinding(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, existing *postgresql.GameAccountBinding, serverStr, gameUserIDStr, userID string, req harukiAPIHelper.CreateGameAccountBindingPayload) (*gameAccountBindingSaveResult, error) {
	result := &gameAccountBindingSaveResult{}
	if existing != nil {
		previousOwnerID := bindingOwnerID(existing)
		if previousOwnerID != "" && previousOwnerID != strings.TrimSpace(userID) {
			if bindingOwnerBanned(existing) {
				return nil, errGameAccountBindingOwnerBanned
			}
			result.Transferred = true
			result.PreviousOwnerUserID = previousOwnerID
			if existing.Edges.User != nil {
				result.PreviousOwnerEmail = strings.TrimSpace(existing.Edges.User.Email)
			}
		}

		hasOtherDefault, err := userHasOtherDefaultBinding(ctx, apiHelper.DBManager.DB, userID, existing.ID)
		if err != nil {
			return nil, err
		}

		err = apiHelper.DBManager.DB.ChangeGameAccountBinding(ctx, serverStr, gameUserIDStr, result.Transferred || !existing.Verified || previousOwnerID == "", func(db *postgresql.Client) error {
			// A re-bound account becomes the new owner's default only when they have none.
			update := db.GameAccountBinding.UpdateOneID(existing.ID).
				SetVerified(true).SetSuite(req.Suite.Value).SetMysekai(req.MySekai.Value).
				SetIsDefault(!hasOtherDefault).SetUserID(userID)
			if result.Transferred {
				update.ClearSponsorFrameID()
			}
			return update.Exec(ctx)
		})
		if err != nil {
			return nil, err
		}
		return result, nil
	}

	hasDefault, err := userHasOtherDefaultBinding(ctx, apiHelper.DBManager.DB, userID, 0)
	if err != nil {
		return nil, err
	}

	err = apiHelper.DBManager.DB.ChangeGameAccountBinding(ctx, serverStr, gameUserIDStr, true, func(db *postgresql.Client) error {
		return db.GameAccountBinding.
			Create().
			SetServer(serverStr).
			SetGameUserID(gameUserIDStr).
			SetVerified(true).
			SetSuite(req.Suite.Value).
			SetMysekai(req.MySekai.Value).
			SetIsDefault(!hasDefault).
			SetUserID(userID).
			Exec(ctx)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func notifyPreviousGameAccountBindingOwner(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, transfer *gameAccountBindingSaveResult, serverStr, gameUserIDStr string, transferTime time.Time) {
	if transfer == nil || !transfer.Transferred {
		return
	}
	email := strings.TrimSpace(transfer.PreviousOwnerEmail)
	if email == "" {
		harukiLogger.Warnf("Skip game account binding transfer notification because previous owner email is empty: userID=%s server=%s gameUserID=%s", transfer.PreviousOwnerUserID, serverStr, gameUserIDStr)
		return
	}
	if apiHelper == nil || apiHelper.SMTPClient == nil {
		harukiLogger.Warnf("Skip game account binding transfer notification because SMTP client is unavailable: userID=%s server=%s gameUserID=%s", transfer.PreviousOwnerUserID, serverStr, gameUserIDStr)
		return
	}
	msg, err := mailtemplate.Render(mailtemplate.GameAccountTransferred(serverStr, gameUserIDStr, transferTime))
	if err != nil {
		harukiLogger.Warnf("Failed to render game account binding transfer notification: %v", err)
		return
	}
	if err := sendGameAccountBindingTransferMail(apiHelper, email, msg); err != nil {
		harukiLogger.Warnf("Failed to send game account binding transfer notification to previous owner %s: %v", transfer.PreviousOwnerUserID, err)
	}
}

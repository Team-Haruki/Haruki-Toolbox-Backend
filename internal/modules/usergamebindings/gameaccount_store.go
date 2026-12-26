package usergamebindings

import (
	"context"
	"strings"
	"time"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/gamebindings"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"
)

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

// reserveOwnChange is gamebindings.Reserve for a change that userID makes
// themselves. It looks at their ban once the lock is held: they may have been
// banned while the request waited for the game server or for the lock. A ban
// waits for the users among affected. A change without them is one short write
// after this look.
func reserveOwnChange(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, userID, server, gameUserID string, affected ...string) (*gamebindings.Reservation, error) {
	reservation, err := gamebindings.Reserve(ctx, apiHelper.DBManager, server, gameUserID, affected...)
	if err != nil {
		return nil, err
	}
	if err := userCoreModule.EnsureNotBanned(ctx, apiHelper.DBManager.DB, userID); err != nil {
		reservation.Release()
		return nil, err
	}
	return reservation, nil
}

type gameAccountBindingSaveResult struct {
	Transferred         bool
	PreviousOwnerUserID string
	PreviousOwnerEmail  string
}

var sendGameAccountBindingTransferMail = func(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, email string, msg harukiSMTP.Message) error {
	return apiHelper.SMTPClient.SendMessage([]string{email}, msg, "")
}

func saveGameAccountBinding(ctx context.Context, reservation *gamebindings.Reservation, existing *postgresql.GameAccountBinding, userID string, req harukiAPIHelper.CreateGameAccountBindingPayload) (*gameAccountBindingSaveResult, error) {
	if _, err := reservation.Bind(ctx, existing, userID, req.Suite.Value, req.MySekai.Value); err != nil {
		return nil, err
	}
	result := &gameAccountBindingSaveResult{}
	if classifyExistingBinding(existing, userID) == existingBindingStateOwnedByOther {
		result.Transferred = true
		result.PreviousOwnerUserID = bindingOwnerID(existing)
		result.PreviousOwnerEmail = strings.TrimSpace(existing.Edges.User.Email)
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

package admincore

import (
	"context"
	"strings"

	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

// MailAffectedUser tells a user about an admin's change to their account. It
// is best effort: it neither delays nor fails the request. userID only appears
// in the log line of a failure.
func MailAffectedUser(apiHelper *api.HarukiToolboxRouterHelpers, userID, address string, email mailtemplate.Email) {
	address = strings.TrimSpace(address)
	if apiHelper == nil || apiHelper.SMTPClient == nil || address == "" {
		return
	}
	message, err := mailtemplate.Render(email)
	if err != nil {
		harukiLogger.Warnf("Failed to render the notice to user %s: %v", userID, err)
		return
	}
	// Fiber reuses the request buffers these may point into.
	userID, address = strings.Clone(userID), strings.Clone(address)
	mailnotify.Dispatch(func(context.Context) {
		if err := apiHelper.SMTPClient.SendMessage([]string{address}, message, ""); err != nil {
			harukiLogger.Warnf("Failed to send the notice to user %s: %v", userID, err)
		}
	})
}

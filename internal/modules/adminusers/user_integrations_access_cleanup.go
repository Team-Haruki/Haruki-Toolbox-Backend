package adminusers

import (
	"context"
	"strings"

	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// clearManagedUserSessions revokes the browser sessions of a user. Only Kratos
// keeps sessions, so an account without a Kratos identity has none. It runs after a
// change to the user has been stored, so it does not end with the request.
func clearManagedUserSessions(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, kratosIdentityID *string) (sessionClearFailed bool) {
	return revokeManagedUserSessions(ctx, apiHelper, kratosIdentityID, (*harukiAPIHelper.SessionHandler).RevokeKratosSessionsAfterChange)
}

// clearBannedUserSessions is clearManagedUserSessions for a ban. It leaves the
// OAuth2 grants and, with linked logout, the logins of other applications alone:
// a ban closes Toolbox, not the applications the user has signed in to with this
// account. Toolbox itself refuses the tokens of a banned user.
func clearBannedUserSessions(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, kratosIdentityID *string) (sessionClearFailed bool) {
	return revokeManagedUserSessions(ctx, apiHelper, kratosIdentityID, (*harukiAPIHelper.SessionHandler).RevokeKratosSessionsAfterBan)
}

func revokeManagedUserSessions(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, kratosIdentityID *string, revoke func(*harukiAPIHelper.SessionHandler, context.Context, string) error) (sessionClearFailed bool) {
	if apiHelper == nil || apiHelper.SessionHandler == nil || !apiHelper.SessionHandler.UsesKratosProvider() ||
		kratosIdentityID == nil || strings.TrimSpace(*kratosIdentityID) == "" {
		return false
	}
	return revoke(apiHelper.SessionHandler, ctx, strings.TrimSpace(*kratosIdentityID)) != nil
}

// kratosSettleTime is a seam for tests.
var kratosSettleTime = harukiAPIHelper.KratosSettleTime

// changeUnconfirmed makes sure that what an admin has changed in Kratos lasts,
// and reports whether that could not be established. The answer then says so.
func changeUnconfirmed(c fiber.Ctx, change harukiAPIHelper.KratosChange, targetUserID string, endSessions bool) bool {
	ctx := harukiAPIHelper.WithHTTPRequestMetadata(c.Context(), c.Get("User-Agent"), c.IP())
	if err := change.Keep(ctx, kratosSettleTime, endSessions); err != nil {
		harukiLogger.Warnf("A change by an admin may not last: user=%s err=%v", targetUserID, err)
		return true
	}
	return false
}

func revokeManagedUserOAuthTokens(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig, targetUserID string, kratosIdentityID *string) (oauthRevokeFailed bool) {
	if oauth2Module.HydraOAuthManagementEnabled(hydraConfig) {
		subjects := oauth2Module.HydraSubjectsForUser(targetUserID, kratosIdentityID)
		// An empty client ID revokes every client of each subject (subject&all=true).
		if _, _, err := oauth2Module.RevokeHydraConsentSessionsForSubjects(ctx, hydraConfig, "", subjects); err != nil {
			oauthRevokeFailed = true
		}
		return oauthRevokeFailed
	}
	return true
}

// awaitRunningOperations waits for what the user had begun before their ban,
// such as a transfer, and reports whether something is still running when the
// time is over. The ban is stored by then, so it does not end with the request.
func awaitRunningOperations(ctx context.Context, locks *targetLocks, targetUserID string) (busy bool) {
	release, err := locks.lock(context.WithoutCancel(ctx), targetUserID)
	if err != nil {
		return true
	}
	release()
	return false
}

// banMessage tells the admin what a ban has left open. The ban itself holds.
func banMessage(sessionClearFailed, busy bool) string {
	switch {
	case sessionClearFailed && busy:
		return "user banned, but failed to clear user sessions, and an operation of the user is still running"
	case sessionClearFailed:
		return "user banned, but failed to clear user sessions"
	case busy:
		return "user banned, but an operation of the user is still running"
	default:
		return "user banned"
	}
}

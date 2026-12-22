package adminusers

import (
	"context"
	"strings"

	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
)

// clearManagedUserSessions revokes the browser sessions of a user. Only Kratos
// keeps sessions, so an account without a Kratos identity has none. It runs after a
// change to the user has been stored, so it does not end with the request.
func clearManagedUserSessions(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, kratosIdentityID *string) (sessionClearFailed bool) {
	return revokeManagedUserSessions(ctx, apiHelper, kratosIdentityID, (*harukiAPIHelper.SessionHandler).RevokeKratosSessionsAfterChange)
}

func revokeManagedUserSessions(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, kratosIdentityID *string, revoke func(*harukiAPIHelper.SessionHandler, context.Context, string) error) (sessionClearFailed bool) {
	if apiHelper == nil || apiHelper.SessionHandler == nil || !apiHelper.SessionHandler.UsesKratosProvider() ||
		kratosIdentityID == nil || strings.TrimSpace(*kratosIdentityID) == "" {
		return false
	}
	return revoke(apiHelper.SessionHandler, ctx, strings.TrimSpace(*kratosIdentityID)) != nil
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

// cleanupManagedUserAccessAfterBan ends the sessions of a banned user and
// returns the message for the admin. It leaves the OAuth2 grants and, with linked
// logout, the logins of other applications alone: a ban closes Toolbox, not the
// applications the user has signed in to with this account. Toolbox itself refuses
// the tokens of a banned user.
func cleanupManagedUserAccessAfterBan(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, kratosIdentityID *string) (message string, sessionClearFailed bool) {
	if revokeManagedUserSessions(ctx, apiHelper, kratosIdentityID, (*harukiAPIHelper.SessionHandler).RevokeKratosSessionsAfterBan) {
		return "user banned, but failed to clear user sessions", true
	}
	return "user banned", false
}

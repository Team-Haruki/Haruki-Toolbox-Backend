package adminusers

import (
	"context"
	"strconv"
	"strings"

	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

func clearManagedBindingPublicCaches(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, server, gameUserID string) {
	if apiHelper == nil || apiHelper.DBManager == nil || apiHelper.DBManager.Redis == nil {
		return
	}
	parsedUserID, err := strconv.ParseInt(strings.TrimSpace(gameUserID), 10, 64)
	if err != nil {
		harukiLogger.Warnf("Failed to parse managed binding game user id for cache clear: server=%s gameUserID=%s err=%v", server, gameUserID, err)
		return
	}
	if err := apiHelper.DBManager.Redis.ClearPublicGameDataCaches(ctx, server, parsedUserID); err != nil {
		harukiLogger.Warnf("Failed to clear managed binding public caches: server=%s gameUserID=%s err=%v", server, gameUserID, err)
	}
}

func clearManagedUserSessions(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, targetUserID string, kratosIdentityID *string) (sessionClearFailed bool) {
	if apiHelper != nil && apiHelper.SessionHandler != nil && apiHelper.SessionHandler.UsesKratosProvider() &&
		kratosIdentityID != nil && strings.TrimSpace(*kratosIdentityID) != "" {
		if err := apiHelper.SessionHandler.RevokeKratosSessionsByIdentityID(ctx, strings.TrimSpace(*kratosIdentityID)); err != nil {
			sessionClearFailed = true
		}
	}

	if err := harukiAPIHelper.ClearUserSessionsWithContext(ctx, apiHelper.RedisClient(), targetUserID); err != nil {
		sessionClearFailed = true
	}
	return sessionClearFailed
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
// returns the message for the admin. It leaves the OAuth2 grants alone: a ban
// closes Toolbox, not the applications the user has signed in to with this
// account. Toolbox itself refuses the tokens of a banned user.
func cleanupManagedUserAccessAfterBan(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, targetUserID string, kratosIdentityID *string) (message string, sessionClearFailed bool) {
	if clearManagedUserSessions(ctx, apiHelper, targetUserID, kratosIdentityID) {
		return "user banned, but failed to clear user sessions", true
	}
	return "user banned", false
}

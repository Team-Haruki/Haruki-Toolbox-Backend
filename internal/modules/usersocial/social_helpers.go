package usersocial

import (
	"strings"
	"unicode"
	"unicode/utf8"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformAuthHeader "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/authheader"
)

func validSocialVerificationUserID(id string) bool {
	return len(id) > 0 && len(id) <= 128 && utf8.ValidString(id) &&
		strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

func statusTokenOwnedByUser(ownerUserID, currentUserID string) bool {
	ownerUserID = strings.TrimSpace(ownerUserID)
	currentUserID = strings.TrimSpace(currentUserID)
	return ownerUserID != "" && currentUserID != "" && ownerUserID == currentUserID
}

// isSupportedSocialPlatform leaves out Discord and Telegram, whose users can
// only be connected, see internal/platform/connections.
func isSupportedSocialPlatform(platform harukiAPIHelper.SocialPlatform) bool {
	return platform == harukiAPIHelper.SocialPlatformQQ || platform == harukiAPIHelper.SocialPlatformQQBot
}

func extractBearerToken(authHeader string) (string, bool) {
	return platformAuthHeader.ExtractBearerToken(authHeader)
}

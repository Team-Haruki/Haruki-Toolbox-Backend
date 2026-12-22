package oauth2

import (
	"context"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
)

type RouteOptions struct {
	HydraConfig   *harukiOAuth2.HydraConfig
	AvatarBaseURL string
	// DeviceFlow gates the device authorization grant; its zero value keeps
	// the device routes registered but answering as disabled.
	DeviceFlow DeviceFlowConfig
	Login      LoginPolicy
}

func RegisterOAuth2Routes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, options RouteOptions) {
	registerHydraOAuth2Routes(apiHelper, options.HydraConfig, options.DeviceFlow, options.Login)

	registerOAuth2UserInfoRoutes(apiHelper, options.HydraConfig, options.AvatarBaseURL)

	registerOAuth2GameDataRoutes(apiHelper, options.HydraConfig)
}

// HydraClientActiveChecker reports whether the client behind a token is still
// enabled. Exported so other modules can gate delegated access on it without
// reimplementing the Hydra lookup.
func HydraClientActiveChecker(hydraConfig *harukiOAuth2.HydraConfig) harukiOAuth2.ClientActiveChecker {
	return checkHydraOAuth2ClientActive(hydraConfig)
}

func checkHydraOAuth2ClientActive(hydraConfig *harukiOAuth2.HydraConfig) harukiOAuth2.ClientActiveChecker {
	return func(ctx context.Context, clientID string) (bool, error) {
		client, err := GetHydraOAuthClient(ctx, hydraConfig, clientID)
		if err != nil {
			if IsHydraNotFoundError(err) {
				return false, nil
			}
			return false, err
		}
		return HydraOAuthClientActive(client), nil
	}
}

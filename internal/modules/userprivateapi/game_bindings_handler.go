package userprivateapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	harukiApiHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"

	"github.com/gofiber/fiber/v3"
)

// gameBindingsReadTimeout bounds this token-gated read so it fails fast under
// contention instead of hanging on the shared connection pools.
const gameBindingsReadTimeout = 3 * time.Second

type bindingEntry struct {
	Server     string `json:"server"`
	GameUserID string `json:"gameUserId"`
	IsDefault  bool   `json:"isDefault"`
	Source     string `json:"source"`
}

func handleGetGameBindings(apiHelper *harukiApiHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.Context(), gameBindingsReadTimeout)
		defer cancel()
		platform := c.Query("platform")
		platformUserID := c.Query("platform_user_id")
		if platform == "" || platformUserID == "" {
			return harukiApiHelper.ErrorBadRequest(c, "both platform and platform_user_id are required")
		}
		accounts, err := connections.List(ctx, apiHelper.DBManager.DB, connectionPolicy(c),
			connections.Identity{Platform: platform, PlatformUserID: platformUserID})
		if errors.Is(err, connections.ErrOwnerBanned) {
			return harukiApiHelper.ErrorForbidden(c, messageOwnerBanned)
		}
		if err != nil {
			return harukiApiHelper.ErrorInternal(c, fmt.Errorf("platform=%s: %w", platform, err), "failed to query social platforms")
		}
		result := make([]bindingEntry, 0, len(accounts))
		for _, a := range accounts {
			result = append(result, bindingEntry{Server: a.Server, GameUserID: a.GameUserID, IsDefault: a.IsDefault, Source: a.Source})
		}
		return c.JSON(result)
	}
}

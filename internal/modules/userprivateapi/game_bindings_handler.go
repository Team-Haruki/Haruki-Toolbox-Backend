package userprivateapi

import (
	"context"
	"sync"
	"time"

	harukiApiHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/authorizesocialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
	"golang.org/x/sync/errgroup"
)

// gameBindingsReadTimeout bounds this token-gated read so it fails fast under
// contention instead of hanging on the shared connection pools.
const gameBindingsReadTimeout = 3 * time.Second

func handleGetGameBindings(apiHelper *harukiApiHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.Context(), gameBindingsReadTimeout)
		defer cancel()
		platform := c.Query("platform")
		platformUserID := c.Query("platform_user_id")
		if platform == "" || platformUserID == "" {
			return harukiApiHelper.ErrorBadRequest(c, "both platform and platform_user_id are required")
		}
		var (
			mu          sync.Mutex
			authEntries []*postgresql.AuthorizeSocialPlatformInfo
			directUser  *postgresql.User
		)
		g, gCtx := errgroup.WithContext(ctx)
		g.Go(func() (err error) {
			defer harukiBackground.RecoverErr("social platform lookup", &err)
			grantQuery := apiHelper.DBManager.DB.AuthorizeSocialPlatformInfo.Query().
				Where(
					authorizesocialplatforminfo.PlatformEQ(platform),
					authorizesocialplatforminfo.PlatformUserIDEQ(platformUserID),
					authorizesocialplatforminfo.AllowFastVerificationEQ(true),
				).
				WithUser(func(query *postgresql.UserQuery) {
					query.WithGameAccountBindings(func(bQuery *postgresql.GameAccountBindingQuery) {
						bQuery.Where(gameaccountbinding.VerifiedEQ(true))
					})
				})
			postgresql.ActiveSocialGrants(grantQuery)
			entries, err := grantQuery.All(gCtx)
			if err != nil {
				return err
			}
			mu.Lock()
			authEntries = entries
			mu.Unlock()
			return nil
		})
		g.Go(func() (err error) {
			defer harukiBackground.RecoverErr("social platform lookup", &err)
			directInfo, err := apiHelper.DBManager.DB.SocialPlatformInfo.Query().
				Where(
					socialplatforminfo.PlatformEQ(platform),
					socialplatforminfo.PlatformUserIDEQ(platformUserID),
					socialplatforminfo.VerifiedEQ(true),
				).
				WithUser(func(query *postgresql.UserQuery) {
					query.WithGameAccountBindings(func(bQuery *postgresql.GameAccountBindingQuery) {
						bQuery.Where(gameaccountbinding.VerifiedEQ(true))
					})
				}).
				Only(gCtx)
			if err == nil && directInfo != nil {
				mu.Lock()
				directUser = directInfo.Edges.User
				mu.Unlock()
			} else if !postgresql.IsNotFound(err) {
				return err
			}
			return nil
		})

		if err := g.Wait(); err != nil {
			harukiLogger.Errorf("Failed to query social platforms concurrently (platform=%s,platform_user_id=%s): %v", platform, platformUserID, err)
			return harukiApiHelper.ErrorInternal(c, "failed to query social platforms")
		}

		if len(authEntries) == 0 && directUser == nil {
			return c.JSON([]any{})
		}
		type bindingEntry struct {
			Server     string `json:"server"`
			GameUserID string `json:"gameUserId"`
			IsDefault  bool   `json:"isDefault"`
		}
		type bindingKey struct {
			Server     string
			GameUserID string
		}
		seen := make(map[bindingKey]struct{})
		var result []bindingEntry
		addBindings := func(u *postgresql.User) {
			for _, b := range u.Edges.GameAccountBindings {
				key := bindingKey{Server: b.Server, GameUserID: b.GameUserID}
				if _, exists := seen[key]; exists {
					continue
				}
				seen[key] = struct{}{}
				result = append(result, bindingEntry{
					Server:     b.Server,
					GameUserID: b.GameUserID,
					IsDefault:  b.IsDefault,
				})
			}
		}

		if directUser != nil {
			if directUser.Banned {
				return harukiApiHelper.ErrorForbidden(c, "forbidden: account owner is banned")
			}
			addBindings(directUser)
		}
		// Anyone can grant access to any QQ number, so a banned grantor only
		// takes their own accounts out of the answer, not the whole lookup.
		for _, entry := range authEntries {
			if grantor := entry.Edges.User; grantor != nil && !grantor.Banned {
				addBindings(grantor)
			}
		}

		if result == nil {
			result = []bindingEntry{}
		}
		return c.JSON(result)
	}
}

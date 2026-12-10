package userplaylists

import (
	"strconv"
	"time"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/gofiber/fiber/v3"
)

// Generous on purpose: ticking songs in and out of playlists is one write per
// click, and it must not run into the limit.
const (
	writeRateLimitWindow = time.Minute
	writeRateLimitMax    = 120
)

// RegisterUserPlaylistRoutes registers the signed-in user's private playlists.
// Nothing here is readable without a session, and no route reaches another
// user's playlists.
func RegisterUserPlaylistRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) {
	r := apiHelper.Router.Group("/api/user/:toolbox_user_id/playlists", userCoreModule.RouteHandlers(userCoreModule.RequireAuthenticatedSelf(apiHelper, "toolbox_user_id"))...)
	registerPlaylistRoutes(r, apiHelper)
}

func registerPlaylistRoutes(r fiber.Router, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) {
	h := &handlers{api: apiHelper}
	write := requireWriteBudget(apiHelper)

	r.Get("", h.owned(handleList))
	r.Post("", write, h.owned(handleCreate))
	r.Get("/:pid", h.onPlaylist(handleDetail))
	r.Patch("/:pid", write, h.onPlaylist(handleRename))
	r.Delete("/:pid", write, h.onPlaylist(handleDelete))
	r.Post("/:pid/items", write, h.onPlaylist(handleAddItems))
	r.Put("/:pid/items/order", write, h.onPlaylist(handleReorder))
	r.Patch("/:pid/items/:music_id", write, h.onItem(handleSetVocal))
	r.Delete("/:pid/items/:music_id", write, h.onItem(handleRemoveItem))
}

// requireWriteBudget counts every write request of a user in one atomic
// counter, whatever the request goes on to do.
func requireWriteBudget(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, err := userCoreModule.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		cache := apiHelper.DBManager.Redis
		if cache == nil || cache.Redis == nil {
			return respond(c, fiber.StatusServiceUnavailable, messageUnavailable)
		}
		count, err := cache.IncrementWithTTL(c.Context(), cache.KeyBuilder().BuildPlaylistWriteRateKey(userID), writeRateLimitWindow)
		if err != nil {
			return respond(c, fiber.StatusServiceUnavailable, messageUnavailable)
		}
		if count > writeRateLimitMax {
			c.Set(fiber.HeaderRetryAfter, strconv.Itoa(int(writeRateLimitWindow/time.Second)))
			return respond(c, fiber.StatusTooManyRequests, messageRateLimited)
		}
		return c.Next()
	}
}

package admingamebindings

import (
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/gofiber/fiber/v3"
)

func RegisterAdminGlobalGameAccountBindingRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, adminGroup fiber.Router, requireReauth fiber.Handler) {
	gameBindings := adminGroup.Group("/game-account-bindings", adminCoreModule.RequireAdmin(apiHelper))
	gameBindings.Get("", handleAdminListGlobalGameAccountBindings(apiHelper))
	bulk := harukiAPIHelper.RequestDeadline(harukiAPIHelper.AdminBulkTimeout)
	gameBindings.Post("/batch-delete", bulk, requireReauth, handleAdminBatchDeleteGlobalGameAccountBindings(apiHelper))
	gameBindings.Post("/batch-reassign", bulk, requireReauth, handleAdminBatchReassignGlobalGameAccountBindings(apiHelper))
	gameBindings.Put("/:server/:game_user_id/reassign", requireReauth, handleAdminReassignGlobalGameAccountBinding(apiHelper))
	gameBindings.Delete("/:server/:game_user_id", requireReauth, handleAdminDeleteGlobalGameAccountBinding(apiHelper))
}

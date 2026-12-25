package subscription

import (
	"errors"
	"strings"

	userPrivateAPI "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userprivateapi"
	apiHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	dataHandler "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

type eventLookupRequest struct {
	SubscriptionID      string `json:"subscription_id"`
	SubscriptionVersion string `json:"subscription_version"`
}

func RegisterSubscriptionRoutes(apiHelper *apiHelper.HarukiToolboxRouterHelpers) {
	if apiHelper == nil {
		return
	}
	// The private API guard is attached per route, not to the /internal group:
	// a group handler is a prefix middleware that would also run in front of
	// other modules' /internal routes (POST /internal/oauth2/introspect has its
	// own internal token).
	requirePrivateAPI := userPrivateAPI.ValidateUserPermission(apiHelper)
	internal := apiHelper.Router.Group("/internal")
	internal.Put("/mysekai-birthday-monitors/:subscription_id", requirePrivateAPI, handleUpsertBirthdayMonitor(apiHelper))
	internal.Delete("/mysekai-birthday-monitors/:subscription_id", requirePrivateAPI, handleDeleteBirthdayMonitor(apiHelper))
	internal.Get("/mysekai-birthday-events/:event_id", requirePrivateAPI, handleGetBirthdayEvent(apiHelper))
	internal.Post("/mysekai-birthday-events/:event_id/ack", requirePrivateAPI, handleAckBirthdayEvent(apiHelper))
}

func handleUpsertBirthdayMonitor(apiHelper *apiHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		var req dataHandler.BirthdayMonitorMirror
		if err := c.Bind().Body(&req); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, "invalid request payload")
		}
		req.SubscriptionID = strings.TrimSpace(c.Params("subscription_id"))
		err := dataHandler.RegisterBirthdayMonitor(c.Context(), apiHelper.DBManager, req)
		if errors.Is(err, dataHandler.ErrBirthdayMonitorUnavailable) {
			harukiLogger.Errorf("Failed to register a birthday monitor: %v", err)
			return fiber.NewError(fiber.StatusServiceUnavailable, "birthday monitors are unavailable")
		}
		if err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		return c.Status(fiber.StatusOK).JSON(fiber.Map{"status": "ok"})
	}
}

func handleDeleteBirthdayMonitor(apiHelper *apiHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		version := strings.TrimSpace(c.Query("subscription_version"))
		if err := dataHandler.DeleteBirthdayMonitorMirror(c.Context(), apiHelper.DBManager.Redis, c.Params("subscription_id"), version); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		return c.Status(fiber.StatusOK).JSON(fiber.Map{"status": "ok"})
	}
}

func handleGetBirthdayEvent(apiHelper *apiHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		event, err := dataHandler.FetchBirthdayMonitorEvent(
			c.Context(),
			apiHelper.DBManager.Redis,
			c.Params("event_id"),
			c.Query("subscription_id"),
			c.Query("subscription_version"),
		)
		if err != nil {
			return fiber.NewError(fiber.StatusNotFound, err.Error())
		}
		return c.Status(fiber.StatusOK).JSON(event)
	}
}

func handleAckBirthdayEvent(apiHelper *apiHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		req := eventLookupRequest{
			SubscriptionID:      c.Query("subscription_id"),
			SubscriptionVersion: c.Query("subscription_version"),
		}
		if strings.TrimSpace(req.SubscriptionID) == "" || strings.TrimSpace(req.SubscriptionVersion) == "" {
			_ = c.Bind().Body(&req)
		}
		if err := dataHandler.AckBirthdayMonitorEvent(c.Context(), apiHelper.DBManager.Redis, c.Params("event_id"), req.SubscriptionID, req.SubscriptionVersion); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		return c.Status(fiber.StatusOK).JSON(fiber.Map{"status": "ok"})
	}
}

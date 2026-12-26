package harukibotneo

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/neopg"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/neopg/botapp"

	"github.com/gofiber/fiber/v3"
)

// Cloud accepts requests of an official QQ bot only from an app that is
// registered for the calling bot, in the table bot_app. An AppID is no secret:
// whoever registered that of another person could speak for the users of their
// bot. So the AppSecret has to be shown once, and it is not kept.

const (
	appPlatform = "qqbot"

	appRateLimitWindow = time.Hour
	appActorLimit      = 5

	maxAppSecretBytes = 128
)

// appIDPattern is how Cloud reads the AppID in the ID of a user.
var appIDPattern = regexp.MustCompile(`^[0-9]{1,20}$`)

var (
	errAppOfOther  = errors.New("the app is registered for the bot of somebody else")
	errAppDisabled = errors.New("the app has been disabled by an administrator")
)

type appChecker interface {
	CheckApp(ctx context.Context, appID, secret string) (name string, err error)
}

type appHandlers struct {
	api      *harukiAPIHelper.HarukiToolboxRouterHelpers
	platform appChecker
	egressIP string
}

type registerAppPayload struct {
	BotID     string `json:"bot_id"`
	AppID     string `json:"app_id"`
	AppSecret string `json:"app_secret"`
}

type appData struct {
	AppID string `json:"app_id"`
	// DisplayName is empty when the platform did not tell it.
	DisplayName string    `json:"display_name"`
	Enabled     bool      `json:"enabled"`
	CreatedAt   time.Time `json:"created_at"`
}

type botData struct {
	BotID    string    `json:"bot_id"`
	QQNumber int64     `json:"qq_number"`
	Apps     []appData `json:"apps"`
}

type botListData struct {
	Bots []botData `json:"bots"`
	// EgressIP is what an owner has to allow who restricts the addresses that
	// may use the app. Empty when it is not configured.
	EgressIP string `json:"egress_ip"`
}

type appRefusal struct {
	Code string `json:"code"`
	// PlatformCode is that of the QQ platform for app_check_refused.
	PlatformCode int `json:"platform_code,omitzero"`
}

func refuse(c fiber.Ctx, status int, code, message string) error {
	return harukiAPIHelper.Responses.UpdatedDataResponse(c, status, message, &appRefusal{Code: code})
}

// actor returns the user if bots can be managed at all.
func (h *appHandlers) actor(c fiber.Ctx) (string, error) {
	if !h.api.BotRegistrationEnabled {
		return "", fiber.NewError(fiber.StatusForbidden, "registration is currently disabled")
	}
	if h.api.DBManager.BotDB == nil {
		return "", errBotDatabaseNotConfigured
	}
	return usercore.CurrentUserID(c)
}

func (h *appHandlers) list(c fiber.Ctx) error {
	actorID, err := h.actor(c)
	if err != nil {
		return usercore.RespondFiberOrInternal(c, err, "registration service unavailable")
	}
	ctx := c.Context()
	owned, err := ownBots(ctx, h.api.DBManager, actorID, time.Now())
	if err != nil {
		return harukiAPIHelper.ErrorInternal(c, err, "failed to read your bots")
	}
	resp := botListData{Bots: []botData{}, EgressIP: h.egressIP}
	if len(owned) > 0 {
		ids := slices.Sorted(maps.Keys(owned))
		rows, err := h.api.DBManager.BotDB.BotApp.Query().
			Where(botapp.PlatformEQ(appPlatform), botapp.BotIDIn(ids...)).Order(botapp.ByID()).All(ctx)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to read your bots")
		}
		for _, id := range ids {
			bot := botData{BotID: strconv.Itoa(id), QQNumber: owned[id], Apps: []appData{}}
			for _, row := range rows {
				if row.BotID == id {
					bot.Apps = append(bot.Apps, buildApp(row))
				}
			}
			resp.Bots = append(resp.Bots, bot)
		}
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "ok", &resp)
}

func buildApp(row *neopg.BotApp) appData {
	return appData{AppID: row.AppID, DisplayName: row.DisplayName, Enabled: row.Enabled, CreatedAt: row.CreatedAt}
}

// proveOwner takes the code from the mailbox of a number, without touching the
// credential of its bot.
func (h *appHandlers) proveOwner(c fiber.Ctx) error {
	actorID, err := h.actor(c)
	if err != nil {
		return usercore.RespondFiberOrInternal(c, err, "registration service unavailable")
	}
	var payload registerPayload
	if err := c.Bind().JSON(&payload); err != nil {
		return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
	}
	if err := takeCode(c, h.api, actorID, payload); err != nil {
		return respondCodeError(c, h.api, err)
	}
	return harukiAPIHelper.Responses.SuccessResponse[string](c, "QQ verified", nil)
}

func (h *appHandlers) register(c fiber.Ctx) error {
	actorID, err := h.actor(c)
	if err != nil {
		return usercore.RespondFiberOrInternal(c, err, "registration service unavailable")
	}
	var payload registerAppPayload
	if err := c.Bind().JSON(&payload); err != nil {
		return refuse(c, fiber.StatusBadRequest, "invalid_request", "invalid request body")
	}
	payload.AppID, payload.AppSecret = strings.TrimSpace(payload.AppID), strings.TrimSpace(payload.AppSecret)
	botID, err := strconv.Atoi(payload.BotID)
	if err != nil || !appIDPattern.MatchString(payload.AppID) || payload.AppSecret == "" || len(payload.AppSecret) > maxAppSecretBytes {
		return refuse(c, fiber.StatusBadRequest, "invalid_request", "bot_id, app_id and app_secret are required")
	}
	result, reason := harukiAPIHelper.SystemLogResultFailure, "unknown"
	defer func() {
		usercore.WriteUserAuditLog(c, h.api, "user.bot.app.register", result, actorID, map[string]any{
			"botId": payload.BotID, "appId": payload.AppID, "reason": reason,
		})
	}()

	ctx, redis := c.Context(), h.api.DBManager.Redis
	owned, err := ownBots(ctx, h.api.DBManager, actorID, time.Now())
	if err != nil {
		reason = "read_bots_failed"
		return harukiAPIHelper.ErrorInternal(c, err, "failed to read your bots")
	}
	if _, mine := owned[botID]; !mine {
		reason = "bot_not_owned"
		return refuse(c, fiber.StatusForbidden, reason, "verify the QQ number of this bot first")
	}
	// It must not become a way to try the secrets of others.
	limitKey := redis.KeyBuilder().BuildBotAppRateLimitUserKey(actorID)
	count, err := redis.IncrementWithTTL(ctx, limitKey, appRateLimitWindow)
	if err != nil {
		reason = "limit_unavailable"
		return harukiAPIHelper.ErrorInternal(c, err, "registration service unavailable")
	}
	if count > appActorLimit {
		reason = "rate_limited"
		return respondRateLimited(c, limitKey, "too many apps", h.api, appRateLimitWindow)
	}

	name, err := h.platform.CheckApp(ctx, payload.AppID, payload.AppSecret)
	var refused platformRefusal
	switch {
	case errors.Is(err, errAppCredentials):
		reason = "app_credentials_invalid"
		return refuse(c, fiber.StatusBadRequest, reason, err.Error())
	case errors.As(err, &refused):
		reason = "app_check_refused"
		return harukiAPIHelper.Responses.UpdatedDataResponse(c, fiber.StatusBadRequest, "the QQ platform refuses to check this app",
			&appRefusal{Code: reason, PlatformCode: refused.code})
	case err != nil:
		reason = "app_check_unavailable"
		return refuse(c, fiber.StatusServiceUnavailable, reason, errPlatformUnavailable.Error())
	}

	row, created, err := storeApp(ctx, h.api.DBManager.BotDB, owned, botID, payload.AppID, name)
	switch {
	case errors.Is(err, errAppOfOther):
		reason = "app_registered_by_other"
		return refuse(c, fiber.StatusConflict, reason, err.Error())
	case errors.Is(err, errAppDisabled):
		reason = "app_disabled"
		return refuse(c, fiber.StatusForbidden, reason, err.Error())
	case err != nil:
		reason = "store_failed"
		return harukiAPIHelper.ErrorInternal(c, err, "failed to register the app")
	}
	result, reason = harukiAPIHelper.SystemLogResultSuccess, "ok"
	resp, status := buildApp(row), fiber.StatusOK
	if created {
		status = fiber.StatusCreated
	}
	return harukiAPIHelper.Responses.UpdatedDataResponse(c, status, "app registered", &resp)
}

// storeApp registers an app for botID. The owner of both bots can move one from
// the other; the users who have connected it stay with the same person. Another
// owner needs an administrator, who then ends those connections.
func storeApp(ctx context.Context, db *neopg.Client, owned map[int]int64, botID int, appID, name string) (row *neopg.BotApp, created bool, err error) {
	for range 2 {
		row, err = db.BotApp.Query().Where(botapp.PlatformEQ(appPlatform), botapp.AppIDEQ(appID)).Only(ctx)
		if !neopg.IsNotFound(err) {
			break
		}
		row, err = db.BotApp.Create().SetBotID(botID).SetPlatform(appPlatform).SetAppID(appID).SetDisplayName(name).Save(ctx)
		if !neopg.IsConstraintError(err) {
			return row, err == nil, err
		}
		// Registered a moment ago by another request: look again.
	}
	if err != nil {
		return nil, false, err
	}
	if _, mine := owned[row.BotID]; !mine {
		return nil, false, errAppOfOther
	}
	if !row.Enabled {
		return nil, false, errAppDisabled
	}
	update := db.BotApp.UpdateOne(row).Where(botapp.BotIDEQ(row.BotID), botapp.EnabledEQ(true)).SetBotID(botID)
	if name != "" {
		update.SetDisplayName(name)
	}
	row, err = update.Save(ctx)
	if neopg.IsNotFound(err) {
		return nil, false, errAppOfOther // changed by an administrator since
	}
	return row, false, err
}

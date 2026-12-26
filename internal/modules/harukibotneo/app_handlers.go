package harukibotneo

import (
	"context"
	"errors"
	"fmt"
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

// appIDPattern is how Cloud reads the AppID in the ID of a user. Without zeros in
// front there is one spelling for an app.
var appIDPattern = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)

var (
	errBotNotOwned = errors.New("verify the QQ number of this bot first")
	errAppOfOther  = errors.New("the app is registered for the bot of somebody else")
	errAppDisabled = errors.New("the app has been disabled by an administrator")
)

type appChecker interface {
	CheckApp(ctx context.Context, appID, secret string) (name string, err error)
}

type appHandlers struct {
	api      *harukiAPIHelper.HarukiToolboxRouterHelpers
	platform appChecker
	settings Apps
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

// actor returns the user if apps can be registered at all.
func (h *appHandlers) actor(c fiber.Ctx) (string, error) {
	if !h.settings.Enabled {
		return "", fiber.NewError(fiber.StatusForbidden, "registering apps is currently disabled")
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
	resp := botListData{Bots: []botData{}, EgressIP: h.settings.EgressIP}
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
	if err := rememberProof(c.Context(), h.api.DBManager.Redis, actorID, strconv.FormatInt(payload.QQNumber, 10), time.Now()); err != nil {
		return harukiAPIHelper.ErrorInternal(c, err, "failed to remember that the QQ is verified")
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
	if err != nil || strconv.Itoa(botID) != payload.BotID || !appIDPattern.MatchString(payload.AppID) || payload.AppSecret == "" || len(payload.AppSecret) > maxAppSecretBytes {
		return refuse(c, fiber.StatusBadRequest, "invalid_request", "bot_id, app_id and app_secret are required")
	}
	result, reason := harukiAPIHelper.SystemLogResultFailure, "unknown"
	defer func() {
		usercore.WriteUserAuditLog(c, h.api, "user.bot.app.register", result, actorID, map[string]any{
			"botId": payload.BotID, "appId": payload.AppID, "reason": reason,
		})
	}()

	row, created, err := h.checkAndStore(c.Context(), actorID, botID, payload)
	if err != nil {
		if _, full := errors.AsType[codeRefusal](err); full {
			reason = "rate_limited"
			return respondCodeError(c, h.api, err)
		}
		code, status := appErrorCode(err)
		if code == "" {
			reason = usercore.LockFailureReason(err, "internal_error")
			return usercore.RespondFiberOrInternal(c, err, "failed to register the app")
		}
		reason = code
		refused, _ := errors.AsType[platformRefusal](err)
		return harukiAPIHelper.Responses.UpdatedDataResponse(c, status, err.Error(), &appRefusal{Code: code, PlatformCode: refused.code})
	}
	result, reason = harukiAPIHelper.SystemLogResultSuccess, "ok"
	resp, status := buildApp(row), fiber.StatusOK
	if created {
		status = fiber.StatusCreated
	}
	return harukiAPIHelper.Responses.UpdatedDataResponse(c, status, "app registered", &resp)
}

// appErrorCode says what err means to the client. code is empty for a failure
// that the client can do nothing about.
func appErrorCode(err error) (code string, status int) {
	if _, ok := errors.AsType[platformRefusal](err); ok {
		return "app_check_refused", fiber.StatusBadRequest
	}
	switch {
	case errors.Is(err, errBotNotOwned):
		return "bot_not_owned", fiber.StatusForbidden
	case errors.Is(err, errAppCredentials):
		return "app_credentials_invalid", fiber.StatusBadRequest
	case errors.Is(err, errPlatformUnavailable):
		return "app_check_unavailable", fiber.StatusServiceUnavailable
	case errors.Is(err, errAppOfOther):
		return "app_registered_by_other", fiber.StatusConflict
	case errors.Is(err, errAppDisabled):
		return "app_disabled", fiber.StatusForbidden
	default:
		return "", 0
	}
}

func (h *appHandlers) checkAndStore(ctx context.Context, actorID string, botID int, payload registerAppPayload) (*neopg.BotApp, bool, error) {
	if _, err := h.ownBotsWith(ctx, actorID, botID); err != nil {
		return nil, false, err
	}
	// It must not become a way to try the secrets of others.
	redis := h.api.DBManager.Redis
	limitKey := redis.KeyBuilder().BuildBotAppRateLimitUserKey(actorID)
	count, err := redis.IncrementWithTTL(ctx, limitKey, appRateLimitWindow)
	if err != nil {
		return nil, false, fmt.Errorf("count the checks of apps: %w", err)
	}
	if count > appActorLimit {
		return nil, false, codeRefusal{message: "too many apps", fullKey: limitKey, window: appRateLimitWindow}
	}
	name, err := h.platform.CheckApp(ctx, payload.AppID, payload.AppSecret)
	if err != nil {
		return nil, false, err
	}
	// The platform may have taken long to answer: what allowed the request is
	// looked at again and has to hold still now.
	release, err := usercore.LockUser(ctx, h.api.DBManager.DB, actorID)
	if err != nil {
		return nil, false, err
	}
	defer release()
	owned, err := h.ownBotsWith(ctx, actorID, botID)
	if err != nil {
		return nil, false, err
	}
	return storeApp(ctx, h.api.DBManager.BotDB, owned, botID, payload.AppID, name)
}

// ownBotsWith returns the bots of the user, or errBotNotOwned if botID is not
// one of them.
func (h *appHandlers) ownBotsWith(ctx context.Context, actorID string, botID int) (map[int]int64, error) {
	owned, err := ownBots(ctx, h.api.DBManager, actorID, time.Now())
	if err != nil {
		return nil, fmt.Errorf("read the bots of the user: %w", err)
	}
	if _, mine := owned[botID]; !mine {
		return nil, errBotNotOwned
	}
	return owned, nil
}

// storeApp registers an app for botID. The owner of both bots can move one from
// the other; the users who have connected it stay with the same person. Another
// owner needs an administrator, who then ends those connections.
func storeApp(ctx context.Context, db *neopg.Client, owned map[int]int64, botID int, appID, name string) (row *neopg.BotApp, created bool, err error) {
	for range 3 {
		row, err = db.BotApp.Query().Where(botapp.PlatformEQ(appPlatform), botapp.AppIDEQ(appID)).Only(ctx)
		if neopg.IsNotFound(err) {
			row, err = db.BotApp.Create().SetBotID(botID).SetPlatform(appPlatform).SetAppID(appID).SetDisplayName(name).Save(ctx)
			if neopg.IsConstraintError(err) {
				continue // another request has registered it since
			}
			return row, err == nil, err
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
		if !neopg.IsNotFound(err) {
			return row, false, err
		}
		// Another request has changed it since.
	}
	return nil, false, fmt.Errorf("the app keeps changing: %w", err)
}

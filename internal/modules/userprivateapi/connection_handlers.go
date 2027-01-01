package userprivateapi

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	harukiApiHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

const (
	claimWindow           = 10 * time.Minute
	maxClaimsPerIdentity  = 5
	maxClaimsPerBot       = 60
	codeInvalidRequest    = "invalid_request"
	codePlatform          = "platform_not_supported"
	headerGrant           = "X-Haruki-Grant"
	headerGrantUntil      = "X-Haruki-Grant-Until"
	headerAbroadRender    = "X-Haruki-Abroad-Render"
	messageNotAuthorized  = "forbidden: invalid platform or platform_user_id for this user"
	messageOwnerBanned    = "forbidden: account owner is banned"
	connectionStoreFailed = "connections are not available"
)

type codeData struct {
	Code string `json:"code"`
}

func respondCode(c fiber.Ctx, status int, code, message string) error {
	if code == "" {
		return harukiApiHelper.RespondError(c, fiber.NewError(status, message))
	}
	return harukiApiHelper.Responses.UpdatedDataResponse(c, status, message, &codeData{Code: code})
}

func respondStoreFailure(c fiber.Ctx, err error) error {
	harukiLogger.Errorf("Connections: %s failed: %v", c.Path(), err)
	return harukiApiHelper.ErrorServiceUnavailable(c, connectionStoreFailed)
}

// connectionPolicy uses the settings that ValidateUserPermission has read for
// the same request.
func connectionPolicy(c fiber.Ctx) connections.Policy {
	snapshot, _ := c.Locals(snapshotLocal{}).(runtimeconfig.Snapshot)
	return connections.PolicyAt(snapshot.ConnectionSettings(), time.Now())
}

type snapshotLocal struct{}

// identityPayload is what the bot says about the person in front of it. The
// caller has checked that the bot user belongs to the bot.
type identityPayload struct {
	Platform       string `json:"platform"`
	PlatformUserID string `json:"platform_user_id"`
	BotID          string `json:"bot_id"`
	DisplayName    string `json:"display_name"`
	IdentityGroup  string `json:"identity_group"`
}

// subject refuses, with a code, what cannot be stored. A QQ number is refused
// because nobody has checked that it is the sender's.
func (p identityPayload) subject(source string) (connections.Subject, string) {
	for value, limit := range map[*string]int{&p.PlatformUserID: 128, &p.BotID: 64, &p.IdentityGroup: 128, &p.DisplayName: 128} {
		if len(*value) > limit || !utf8.ValidString(*value) || strings.ContainsRune(*value, 0) {
			return connections.Subject{}, codeInvalidRequest
		}
	}
	if p.PlatformUserID == "" || p.BotID == "" || p.IdentityGroup == "" {
		return connections.Subject{}, codeInvalidRequest
	}
	identity := connections.Identity{Platform: p.Platform, PlatformUserID: p.PlatformUserID}
	if refusal := refuseBotUser(identity); refusal != "" {
		return connections.Subject{}, refusal
	}
	return connections.Subject{
		Identity: identity,
		BotID:    p.BotID, DisplayName: p.DisplayName, IdentityGroup: p.IdentityGroup, Source: source,
	}, ""
}

// refuseBotUser returns the code for an identity that is no user of a bot of
// ours, or "".
func refuseBotUser(identity connections.Identity) string {
	switch identity.Platform {
	case connections.PlatformQQBot:
		return ""
	case connections.PlatformDiscord, connections.PlatformTelegram:
		if !connections.ValidAppUserID(identity.PlatformUserID) {
			return codeInvalidRequest
		}
		return ""
	default:
		return codePlatform
	}
}

func handleClaimLinkCode(apiHelper *harukiApiHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	type request struct {
		identityPayload
		Code    string `json:"code"`
		InGroup bool   `json:"in_group"`
	}
	type response struct {
		ConfirmNumber string `json:"confirm_number"`
		ExpiresIn     int    `json:"expires_in"`
	}
	return func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.Context(), privateReadTimeout)
		defer cancel()
		var req request
		if err := c.Bind().Body(&req); err != nil {
			return respondCode(c, fiber.StatusBadRequest, codeInvalidRequest, "invalid request body")
		}
		subject, refusal := req.subject(connections.SourceLinkCode)
		if refusal != "" {
			return respondCode(c, fiber.StatusBadRequest, refusal, "invalid identity")
		}
		requests, err := connections.NewRequests(apiHelper.DBManager.Redis)
		if err != nil {
			return respondStoreFailure(c, err)
		}
		answer := func(number string, left time.Duration) error {
			return harukiApiHelper.Responses.SuccessResponse(c, "code claimed", &response{ConfirmNumber: number, ExpiresIn: int(math.Ceil(left.Seconds()))})
		}
		code, wellFormed := connections.NormalizeCode(req.Code)
		if wellFormed {
			number, left, err := requests.Claimed(ctx, code, subject.Identity)
			if err != nil {
				return respondStoreFailure(c, err)
			}
			if number != "" {
				return answer(number, left)
			}
		}
		// A wrong code counts as well, whatever it looks like. What is beyond the
		// limit of the identity does not count for the bot, or one user could stop
		// the bot for all others.
		keys := apiHelper.DBManager.Redis.KeyBuilder()
		for _, limit := range []struct {
			key   string
			limit int64
		}{
			{keys.BuildConnectionRateLimitKey("claim-identity", subject.Platform+"\x00"+subject.PlatformUserID), maxClaimsPerIdentity},
			{keys.BuildConnectionRateLimitKey("claim-bot", subject.BotID), maxClaimsPerBot},
		} {
			count, err := apiHelper.DBManager.Redis.IncrementWithTTL(ctx, limit.key, claimWindow)
			if err != nil {
				return respondStoreFailure(c, err)
			}
			if count > limit.limit {
				wait := claimWindow
				if ttl, err := apiHelper.DBManager.Redis.Redis.PTTL(ctx, limit.key).Result(); err == nil && ttl > 0 {
					wait = ttl
				}
				c.Set(fiber.HeaderRetryAfter, strconv.Itoa(int(math.Ceil(wait.Seconds()))))
				return respondCode(c, fiber.StatusTooManyRequests, "rate_limited", "too many codes")
			}
		}
		if !wellFormed {
			return respondCode(c, fiber.StatusNotFound, "link_code_invalid", connections.ErrCodeInvalid.Error())
		}
		if err := connections.RoomFor(ctx, apiHelper.DBManager.DB, subject.Identity); err != nil {
			if errors.Is(err, connections.ErrTooMany) {
				return respondCode(c, fiber.StatusConflict, "too_many_connections", err.Error())
			}
			return respondStoreFailure(c, err)
		}
		number, left, err := requests.Claim(ctx, code, subject, req.InGroup)
		switch {
		case errors.Is(err, connections.ErrCodeInvalid):
			return respondCode(c, fiber.StatusNotFound, "link_code_invalid", err.Error())
		case errors.Is(err, connections.ErrCodeUsed):
			return respondCode(c, fiber.StatusConflict, "link_code_used", err.Error())
		case err != nil:
			return respondStoreFailure(c, err)
		}
		return answer(number, left)
	}
}

func handleConfirmLegacyGrants(apiHelper *harukiApiHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	type response struct {
		Confirmed int `json:"confirmed"`
		Total     int `json:"total"`
	}
	return func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.Context(), privateReadTimeout)
		defer cancel()
		var req identityPayload
		if err := c.Bind().Body(&req); err != nil {
			return respondCode(c, fiber.StatusBadRequest, codeInvalidRequest, "invalid request body")
		}
		subject, refusal := req.subject(connections.SourceMigrated)
		if refusal == "" && subject.Platform != connections.PlatformQQBot {
			refusal = codePlatform // only official bots had grants before
		}
		if refusal != "" {
			return respondCode(c, fiber.StatusBadRequest, refusal, "invalid identity")
		}
		confirmed, total, err := connections.ConfirmGrants(ctx, apiHelper.DBManager.DB, connectionPolicy(c), subject, time.Now())
		if err != nil {
			return respondStoreFailure(c, err)
		}
		return harukiApiHelper.Responses.SuccessResponse(c, "success", &response{Confirmed: confirmed, Total: total})
	}
}

func handleListIdentityConnections(apiHelper *harukiApiHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	type item struct {
		ID           string `json:"id"`
		OwnerName    string `json:"owner_name"`
		AccountCount int    `json:"account_count"`
		Source       string `json:"source"`
		NeedsConfirm bool   `json:"needs_confirm"`
	}
	type response struct {
		Items []item `json:"items"`
	}
	return func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.Context(), gameBindingsReadTimeout)
		defer cancel()
		identity := connections.Identity{Platform: c.Query("platform"), PlatformUserID: c.Query("platform_user_id")}
		if identity.PlatformUserID == "" {
			return respondCode(c, fiber.StatusBadRequest, codeInvalidRequest, "both platform and platform_user_id are required")
		}
		if refusal := refuseBotUser(identity); refusal != "" {
			return respondCode(c, fiber.StatusBadRequest, refusal, "invalid identity")
		}
		partners, err := connections.ForIdentity(ctx, apiHelper.DBManager.DB, connectionPolicy(c), identity)
		if err != nil {
			return respondStoreFailure(c, err)
		}
		resp := response{Items: make([]item, 0, len(partners))}
		for _, p := range partners {
			resp.Items = append(resp.Items, item{ID: p.ID, OwnerName: maskName(p.Name), AccountCount: p.AccountCount, Source: p.Source, NeedsConfirm: p.NeedsConfirm})
		}
		return harukiApiHelper.Responses.SuccessResponse(c, "success", &resp)
	}
}

// maskName leaves enough of a name for somebody who knows it.
func maskName(name string) string {
	first, _ := utf8.DecodeRuneInString(strings.TrimSpace(name))
	if first == utf8.RuneError {
		return "***"
	}
	return string(first) + "***"
}

func handleDisconnectIdentity(apiHelper *harukiApiHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	type request struct {
		Platform       string `json:"platform"`
		PlatformUserID string `json:"platform_user_id"`
		ID             string `json:"id"`
	}
	type response struct {
		Disconnected int `json:"disconnected"`
	}
	return func(c fiber.Ctx) error {
		// It waits for other changes of the same user.
		ctx, cancel := context.WithTimeout(c.Context(), 2*privateReadTimeout)
		defer cancel()
		var req request
		if err := c.Bind().Body(&req); err != nil || req.PlatformUserID == "" || req.ID == "" {
			return respondCode(c, fiber.StatusBadRequest, codeInvalidRequest, "platform, platform_user_id and id are required")
		}
		identity := connections.Identity{Platform: req.Platform, PlatformUserID: req.PlatformUserID}
		if refusal := refuseBotUser(identity); refusal != "" {
			return respondCode(c, fiber.StatusBadRequest, refusal, "invalid identity")
		}
		db := apiHelper.DBManager.DB
		owner, err := connections.OwnerOf(ctx, db, identity, req.ID)
		if err != nil {
			return respondStoreFailure(c, err)
		}
		var resp response
		if owner == "" && connections.IsGrantID(req.ID) {
			// The user may have changed the grant since, which made it a
			// connection under another ID.
			left, err := connections.ForIdentity(ctx, db, connectionPolicy(c), identity)
			if err != nil {
				return respondStoreFailure(c, err)
			}
			if len(left) > 0 {
				return respondCode(c, fiber.StatusNotFound, "connection_not_found", connections.ErrNotFound.Error())
			}
		} else if owner != "" {
			ended, err := disconnect(ctx, db, owner, identity)
			if err != nil {
				return respondStoreFailure(c, err)
			}
			if ended {
				resp.Disconnected = 1
				harukiLogger.Infof("Connections: a bot user has ended a connection: user=%s id=%s", owner, strconv.Quote(req.ID))
			}
		}
		return harukiApiHelper.Responses.SuccessResponse(c, "success", &resp)
	}
}

func disconnect(ctx context.Context, db *postgresql.Client, owner string, identity connections.Identity) (bool, error) {
	release, err := db.LockUserMutations(ctx, owner)
	if err != nil {
		return false, err
	}
	defer release()
	return connections.Revoke(ctx, db, owner, identity, connections.RevokedByIdentity, time.Now())
}

package usersocial

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/useremail"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// audit collects what the system log says about one change.
type audit struct {
	action, reason string
	metadata       map[string]any
}

func (h *connectionHandlers) startAudit(c fiber.Ctx, action string) (*audit, func()) {
	a := &audit{action: "user.connection." + action, reason: "unknown", metadata: map[string]any{}}
	return a, func() {
		result := api.SystemLogResultFailure
		if a.reason == "ok" {
			result = api.SystemLogResultSuccess
		}
		a.metadata["reason"] = a.reason
		usercore.WriteUserAuditLog(c, h.api, a.action, result, c.Params("toolbox_user_id"), a.metadata)
	}
}

func (a *audit) fail(c fiber.Ctx, err error) error {
	status, code := explain(err)
	a.reason = cmp.Or(code, map[int]string{
		fiber.StatusForbidden: "user_banned", fiber.StatusServiceUnavailable: "store_failed",
	}[status], fmt.Sprint("status_", status))
	return respondFailure(c, err)
}

// describe notes what was chosen, without the ID of a bot user.
func (a *audit) describe(i connections.Item) {
	a.metadata["app"] = connections.AppBot
	a.metadata["platform"] = i.Identity.Platform
	a.metadata["displayName"] = i.DisplayName
	a.metadata["source"] = i.Source
	a.metadata["accountScope"] = i.AccountScope
	a.metadata["accounts"] = len(i.Accounts)
	a.metadata["dataTypes"] = strings.Join(i.DataTypes, ",")
	a.metadata["allowListAccounts"] = i.AllowListAccounts
	a.metadata["abroadRender"] = i.AbroadRender
}

type connectionListResponse struct {
	Enabled           bool                     `json:"enabled"`
	Items             []connectionItemResponse `json:"items"`
	Limit             int                      `json:"limit"`
	LegacyGrantsEndAt *time.Time               `json:"legacyGrantsEndAt"`
	QQFeaturesEnabled bool                     `json:"qqFeaturesEnabled"`
	// Bots has the apps besides QQ at which there is a bot of ours. It is empty
	// for those who do not use connections: during the trial the names of the bots
	// are not public.
	Bots map[string]botLinkResponse `json:"bots"`
}

type botLinkResponse struct {
	URL string `json:"url"`
}

func (l BotLinks) response() map[string]botLinkResponse {
	bots := map[string]botLinkResponse{}
	for platform, link := range map[string]string{connections.PlatformDiscord: l.discord, connections.PlatformTelegram: l.telegram} {
		if link != "" {
			bots[platform] = botLinkResponse{URL: link}
		}
	}
	return bots
}

func (h *connectionHandlers) list(c fiber.Ctx) error {
	userID, policy := c.Params("toolbox_user_id"), currentPolicy(c)
	features, err := connections.QQFeatures(c.Context(), h.api.DBManager.DB, policy, userID)
	if err != nil {
		return unavailable(c, err)
	}
	resp := connectionListResponse{Enabled: policy.EnabledFor(userID), Items: []connectionItemResponse{}, Limit: connections.MaxPerUser, QQFeaturesEnabled: features, Bots: map[string]botLinkResponse{}}
	if resp.Enabled {
		resp.Bots = h.bots.response()
		resp.LegacyGrantsEndAt = policy.LegacyEnd()
		items, err := connections.ForUser(c.Context(), h.api.DBManager.DB, policy, userID)
		if err != nil {
			return unavailable(c, err)
		}
		for _, item := range items {
			resp.Items = append(resp.Items, buildItem(item))
		}
	}
	return api.Responses.SuccessResponse(c, "success", &resp)
}

// find returns the user's item that matches, or ErrNotFound.
func (h *connectionHandlers) find(ctx context.Context, policy connections.Policy, userID string, matches func(connections.Item) bool) (connections.Item, error) {
	items, err := connections.ForUser(ctx, h.api.DBManager.DB, policy, userID)
	if err != nil {
		return connections.Item{}, err
	}
	if i := slices.IndexFunc(items, matches); i >= 0 {
		return items[i], nil
	}
	return connections.Item{}, connections.ErrNotFound
}

func withID(id string) func(connections.Item) bool {
	return func(i connections.Item) bool { return i.ID == id }
}

func withIdentity(identity connections.Identity) func(connections.Item) bool {
	return func(i connections.Item) bool { return i.Identity == identity }
}

// store runs change under the lock on the user and the identity, and tells the
// owner about it by mail if necessary. Nothing after change can fail: what is
// stored must be answered, logged and mailed as such.
func (h *connectionHandlers) store(c fiber.Ctx, userID string, identity connections.Identity, change func(ctx context.Context) (connections.Result, error)) (connections.Item, error) {
	ctx := c.Context()
	release, err := usercore.LockUserAndIdentity(ctx, h.api.DBManager.DB, userID, identity.Platform, identity.PlatformUserID)
	if err != nil {
		return connections.Item{}, err
	}
	defer release()
	result, err := change(ctx)
	if err != nil {
		return connections.Item{}, err
	}
	if result.Widened {
		h.tellOwner(c, userID, result.Item)
	}
	return result.Item, nil
}

func (h *connectionHandlers) respondItem(c fiber.Ctx, a *audit, message string, item connections.Item) error {
	a.describe(item)
	a.reason = "ok"
	resp := buildItem(item)
	return api.Responses.SuccessResponse(c, message, &resp)
}

func (h *connectionHandlers) change(c fiber.Ctx) error {
	a, write := h.startAudit(c, "update")
	defer write()
	var req connectionChoicePayload
	if err := c.Bind().Body(&req); err != nil {
		return a.fail(c, errInvalidRequest)
	}
	userID, policy, db := c.Params("toolbox_user_id"), currentPolicy(c), h.api.DBManager.DB
	before, err := h.find(c.Context(), policy, userID, withID(c.Params("id")))
	if err != nil {
		return a.fail(c, err)
	}
	item, err := h.store(c, userID, before.Identity, func(ctx context.Context) (connections.Result, error) {
		// It may have changed while waiting for the lock.
		current, err := h.find(ctx, policy, userID, withID(before.ID))
		if err != nil {
			return connections.Result{}, err
		}
		if current.Identity != before.Identity {
			return connections.Result{}, connections.ErrNotFound // the lock is for the one before
		}
		if current.Status != connections.StatusActive {
			return connections.Result{}, errInvalidRequest // only the bot user can bring it over
		}
		choice, err := req.apply(current.Choice())
		if err != nil {
			return connections.Result{}, err
		}
		if connections.NeedsConsent(current.Identity.Platform) && !choice.AbroadRender {
			return connections.Result{}, errInvalidRequest // to take it back means to end the connection
		}
		return connections.Change(ctx, db, policy, userID, current.Identity, choice)
	})
	if err != nil {
		return a.fail(c, err)
	}
	return h.respondItem(c, a, "connection updated", item)
}

type connectionRevokeResponse struct {
	// QQFeaturesEnabled is null when it could not be read after the connection
	// had ended.
	QQFeaturesEnabled *bool `json:"qqFeaturesEnabled"`
}

func (h *connectionHandlers) revoke(c fiber.Ctx) error {
	a, write := h.startAudit(c, "revoke")
	defer write()
	ctx, userID, policy, db := c.Context(), c.Params("toolbox_user_id"), currentPolicy(c), h.api.DBManager.DB
	release, err := usercore.LockUser(ctx, db, userID)
	if err != nil {
		return a.fail(c, err)
	}
	defer release()
	item, err := h.find(ctx, policy, userID, withID(c.Params("id")))
	if err != nil {
		return a.fail(c, err)
	}
	a.describe(item)
	if _, err := connections.Revoke(ctx, db, userID, item.Identity, connections.RevokedByUser, time.Now()); err != nil {
		return a.fail(c, err)
	}
	a.reason = "ok"
	var resp connectionRevokeResponse
	if features, err := connections.QQFeatures(ctx, db, policy, userID); err == nil {
		resp.QQFeaturesEnabled = &features
	} else {
		logger.Warnf("Connections: failed to read the features after a connection has ended: %v", err)
	}
	return api.Responses.SuccessResponse(c, "connection ended", &resp)
}

func (h *connectionHandlers) connectQQ(c fiber.Ctx) error {
	a, write := h.startAudit(c, "connect")
	defer write()
	var req struct {
		QQ string `json:"qq"`
		connectionChoicePayload
	}
	if err := c.Bind().Body(&req); err != nil {
		return a.fail(c, errInvalidRequest)
	}
	identity, ok := qqIdentity(req.QQ)
	if !ok {
		return a.fail(c, errInvalidQQ)
	}
	userID := c.Params("toolbox_user_id")
	item, err := h.store(c, userID, identity, func(ctx context.Context) (connections.Result, error) {
		// The scope and the kinds of data are always for the user to say.
		var base connections.Choice
		policy := currentPolicy(c)
		previous, err := h.find(ctx, policy, userID, withIdentity(identity))
		if err == nil {
			base.AllowListAccounts, base.Note, base.AbroadRender = previous.AllowListAccounts, previous.Note, previous.AbroadRender
		} else if err != connections.ErrNotFound {
			return connections.Result{}, err
		}
		choice, err := req.apply(base)
		if err != nil {
			return connections.Result{}, err
		}
		return connections.Connect(ctx, h.api.DBManager.DB, policy, userID,
			connections.Subject{Identity: identity, Source: connections.SourceQQInput}, choice)
	})
	if err != nil {
		return a.fail(c, err)
	}
	return h.respondItem(c, a, "QQ connected", item)
}

func qqIdentity(raw string) (connections.Identity, bool) {
	number := strings.TrimSpace(raw)
	return connections.Identity{Platform: connections.PlatformQQ, PlatformUserID: number}, connections.ValidQQ(number)
}

func (h *connectionHandlers) sendQQCode(c fiber.Ctx) error {
	var req api.SendQQMailPayload
	if err := c.Bind().Body(&req); err != nil {
		return respondFailure(c, errInvalidRequest)
	}
	identity, ok := qqIdentity(req.QQ)
	if !ok {
		return respondFailure(c, errInvalidQQ)
	}
	if err := useremail.SendEmailHandler(c, c.Params("toolbox_user_id"), identity.PlatformUserID+"@qq.com", req.ChallengeToken, h.api, h.verifier); err != nil {
		return respondFailure(c, err)
	}
	return api.Responses.SuccessResponse[string](c, "verification code sent", nil)
}

// connectVerifiedQQ connects a number whose mailbox the user can read. What they
// have chosen for it before stays, but the number may now list the accounts.
func (h *connectionHandlers) connectVerifiedQQ(c fiber.Ctx, policy connections.Policy, userID string, identity connections.Identity) (connections.Item, error) {
	return h.store(c, userID, identity, func(ctx context.Context) (connections.Result, error) {
		choice := connections.Everything(true, "")
		current, err := h.find(ctx, policy, userID, withIdentity(identity))
		if err == nil {
			choice = current.Choice()
			choice.AllowListAccounts = true
		} else if err != connections.ErrNotFound {
			return connections.Result{}, err
		}
		return connections.Connect(ctx, h.api.DBManager.DB, policy, userID,
			connections.Subject{Identity: identity, Source: connections.SourceQQMail}, choice)
	})
}

func (h *connectionHandlers) verifyQQ(c fiber.Ctx) error {
	a, write := h.startAudit(c, "verify_qq")
	defer write()
	var req api.VerifyQQMailPayload
	if err := c.Bind().Body(&req); err != nil {
		return a.fail(c, errInvalidRequest)
	}
	a.metadata["method"] = "mail_code"
	if req.UseAccountEmail {
		a.metadata["method"] = "account_email"
		number, err := qqOfAccountEmail(c, h.api, time.Now())
		if err != nil {
			return a.fail(c, err)
		}
		req.QQ = number
	}
	identity, ok := qqIdentity(req.QQ)
	if !ok {
		return a.fail(c, errInvalidQQ)
	}
	userID := c.Params("toolbox_user_id")
	var item connections.Item
	connect := func() (err error) {
		item, err = h.connectVerifiedQQ(c, currentPolicy(c), userID, identity)
		return err
	}
	var err error
	if req.UseAccountEmail {
		err = connect()
	} else {
		err = useremail.VerifyEmailHandler(c, userID, identity.PlatformUserID+"@qq.com", req.OneTimePassword, h.api, connect)
		if answer, ok := errors.AsType[*fiber.Error](err); ok && answer.Code == fiber.StatusBadRequest {
			err = mailCodeError{answer}
		}
	}
	if err != nil {
		return a.fail(c, err)
	}
	return h.respondItem(c, a, "QQ verified", item)
}

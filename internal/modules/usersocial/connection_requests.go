package usersocial

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

const (
	requestWindow   = 10 * time.Minute
	maxRequests     = 20 // codes one user can ask for in requestWindow
	mailWindow      = time.Hour
	maxMailsPerHour = 5
)

var (
	errRequestGone       = errors.New("there is no request, or it has expired")
	errRequestNotClaimed = errors.New("the code has not been sent to a bot yet")
	errWrongNumber       = errors.New("the number is not the one that the bot has answered with")
)

type linkRequestResponse struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expiresAt"`
	// TelegramURL has the code in it and is as secret.
	TelegramURL string `json:"telegramUrl,omitzero"`
}

func (h *connectionHandlers) createRequest(c fiber.Ctx) error {
	userID := c.Params("toolbox_user_id")
	requests, err := connections.NewRequests(h.api.DBManager.Redis)
	if err != nil {
		return unavailable(c, err)
	}
	redis := h.api.DBManager.Redis
	key := redis.KeyBuilder().BuildConnectionRateLimitKey("request", userID)
	count, err := redis.IncrementWithTTL(c.Context(), key, requestWindow)
	if err != nil {
		return unavailable(c, err)
	}
	if count > maxRequests {
		return tooMany(c, max(redis.Redis.PTTL(c.Context(), key).Val(), time.Second))
	}
	if err := connections.RoomForUser(c.Context(), h.api.DBManager.DB, userID); err != nil {
		return respondFailure(c, err)
	}
	code, expiresAt, err := requests.Issue(c.Context(), userID, time.Now())
	if err != nil {
		return unavailable(c, err)
	}
	return api.Responses.SuccessResponse(c, "code issued", &linkRequestResponse{Code: code, ExpiresAt: expiresAt, TelegramURL: h.bots.telegramStart(code)})
}

// previousConnectionChoice is what the user has chosen for the same identity before.
type previousConnectionChoice struct {
	ID           string                     `json:"id"`
	AccountScope string                     `json:"accountScope"`
	Accounts     []connectionAccountPayload `json:"accounts"`
	DataTypes    []string                   `json:"dataTypes"`
	// These three stay when the confirmation leaves them out.
	AllowListAccounts bool   `json:"allowListAccounts"`
	Note              string `json:"note"`
	AbroadRender      bool   `json:"abroadRender"`
}

type currentLinkRequestResponse struct {
	Status       string     `json:"status"`
	CancelReason string     `json:"cancelReason,omitzero"`
	ExpiresAt    *time.Time `json:"expiresAt,omitzero"`
	// These three come with every claimed request, also empty and false.
	Platform    *string                   `json:"platform,omitzero"`
	DisplayName *string                   `json:"displayName,omitzero"`
	InGroup     *bool                     `json:"inGroup,omitzero"`
	Previous    *previousConnectionChoice `json:"previous,omitzero"`
}

func (h *connectionHandlers) currentRequest(c fiber.Ctx) error {
	userID := c.Params("toolbox_user_id")
	requests, err := connections.NewRequests(h.api.DBManager.Redis)
	if err != nil {
		return unavailable(c, err)
	}
	request, err := requests.Current(c.Context(), userID, time.Now())
	if err != nil {
		return unavailable(c, err)
	}
	resp := currentLinkRequestResponse{Status: request.State, CancelReason: request.CancelReason}
	if !request.ExpiresAt.IsZero() {
		resp.ExpiresAt = &request.ExpiresAt
	}
	if request.State == connections.RequestClaimed {
		resp.Platform, resp.DisplayName, resp.InGroup = &request.Subject.Platform, &request.Subject.DisplayName, &request.InGroup
		previous, err := h.find(c.Context(), currentPolicy(c), userID, withIdentity(request.Subject.Identity))
		switch {
		case err == nil:
			resp.Previous = &previousConnectionChoice{ID: previous.ID, AccountScope: previous.AccountScope, Accounts: buildAccounts(previous.Accounts),
				DataTypes: previous.DataTypes, AllowListAccounts: listsByCode(previous), Note: previous.Note, AbroadRender: previous.AbroadRender}
		case err != connections.ErrNotFound:
			return unavailable(c, err)
		}
	}
	return api.Responses.SuccessResponse(c, "success", &resp)
}

// listsByCode is whether an identity that is connected again with a code may
// list the accounts if the user does not say. Codes allow it; what the user has
// chosen for a connection stays. An older grant says nothing about codes.
func listsByCode(previous connections.Item) bool {
	return previous.AllowListAccounts || previous.Source == connections.SourceLegacy
}

func (h *connectionHandlers) cancelRequest(c fiber.Ctx) error {
	requests, err := connections.NewRequests(h.api.DBManager.Redis)
	if err == nil {
		err = requests.End(c.Context(), c.Params("toolbox_user_id"), connections.Request{})
	}
	if err != nil {
		return unavailable(c, err)
	}
	return api.Responses.SuccessResponse[string](c, "request cancelled", nil)
}

func (h *connectionHandlers) confirmRequest(c fiber.Ctx) error {
	a, write := h.startAudit(c, "connect")
	defer write()
	var req struct {
		ConfirmNumber string `json:"confirmNumber"`
		AbroadConsent bool   `json:"abroadConsent"`
		connectionChoicePayload
	}
	if err := c.Bind().Body(&req); err != nil {
		return a.fail(c, errInvalidRequest)
	}
	base := connections.Choice{AllowListAccounts: true}
	choice, err := req.apply(base)
	if err == nil {
		err = connections.CheckChoice(choice)
	}
	if err != nil {
		return a.fail(c, err)
	}
	userID, db := c.Params("toolbox_user_id"), h.api.DBManager.DB
	requests, err := connections.NewRequests(h.api.DBManager.Redis)
	if err != nil {
		return a.fail(c, err)
	}
	claimed, err := requests.Current(c.Context(), userID, time.Now())
	if err != nil {
		return a.fail(c, err)
	}
	switch claimed.State {
	case connections.RequestNone, connections.RequestCancelled:
		return a.fail(c, errRequestGone)
	case connections.RequestIssued:
		return a.fail(c, errRequestNotClaimed)
	}
	if req.AbroadConsent {
		claimed.Subject.AbroadConsentAt = time.Now()
		a.metadata["abroadConsent"] = true
	}
	// Before the number, so that a page that does not ask uses up no try.
	if err := connections.CheckConsent(claimed.Subject); err != nil {
		return a.fail(c, err)
	}
	identity := claimed.Subject.Identity
	left := 0
	item, err := h.store(c, userID, identity, func(ctx context.Context) (connections.Result, error) {
		// The lock on the user makes tries wait for each other, so that no more
		// of them are compared than are counted.
		current, err := requests.Current(ctx, userID, time.Now())
		if err != nil {
			return connections.Result{}, err
		}
		if current.State != connections.RequestClaimed || current.Subject.Identity != identity {
			return connections.Result{}, errRequestGone
		}
		if !current.NumberMatches(req.ConfirmNumber) {
			left, err = requests.WrongNumber(ctx, userID)
			if err == nil {
				err = errWrongNumber
			}
			return connections.Result{}, err
		}
		policy := currentPolicy(c)
		previous, err := h.find(ctx, policy, userID, withIdentity(identity))
		if err == nil {
			base.AllowListAccounts, base.Note, base.AbroadRender = listsByCode(previous), previous.Note, previous.AbroadRender
		} else if err != connections.ErrNotFound {
			return connections.Result{}, err
		}
		choice, err := req.apply(base)
		if err != nil {
			return connections.Result{}, err
		}
		current.Subject.AbroadConsentAt = claimed.Subject.AbroadConsentAt
		result, err := connections.Connect(ctx, db, policy, userID, current.Subject, choice)
		if err != nil {
			return connections.Result{}, err
		}
		if err := requests.End(ctx, userID, current); err != nil {
			logger.Warnf("Connections: a request that is done could not be removed: %v", err)
		}
		return result, nil
	})
	if err == errWrongNumber {
		var status int
		status, a.reason = explain(err)
		return api.Responses.UpdatedDataResponse(c, status, err.Error(), &connectionRefusal{Code: a.reason, AttemptsLeft: &left})
	}
	if err != nil {
		return a.fail(c, err)
	}
	return h.respondItem(c, a, "connected", item)
}

// tellOwner mails about a connection that is new or may do more: one that
// somebody else made with a session of the owner outlives a new password. It
// neither delays nor fails the request.
func (h *connectionHandlers) tellOwner(c fiber.Ctx, userID string, item connections.Item) {
	address := usercore.CurrentUserVerifiedEmail(c)
	if h.api.SMTPClient == nil || address == "" {
		return
	}
	// Without Redis nothing is counted, and a mail too many is better than none.
	var count int64
	if redis := h.api.DBManager.Redis; redis != nil {
		count, _ = redis.IncrementWithTTL(c.Context(), redis.KeyBuilder().BuildConnectionRateLimitKey("mail", userID), mailWindow)
	}
	if count > maxMailsPerHour {
		return
	}
	message, err := mailtemplate.Render(mailtemplate.ConnectionAdded(mailtemplate.ConnectionDetails{
		QQ: qqOf(item), App: appNames[item.Identity.Platform], BotName: item.DisplayName, AllAccounts: item.AccountScope == connections.ScopeAll, Accounts: len(item.Accounts), DataTypes: item.DataTypes,
	}, time.Now(), count == maxMailsPerHour))
	if err != nil {
		logger.Warnf("Connections: failed to render the mail to user %s: %v", userID, err)
		return
	}
	// Fiber reuses the request buffers these may point into.
	address, userID = strings.Clone(address), strings.Clone(userID)
	mailnotify.Dispatch(func(context.Context) {
		if err := h.api.SMTPClient.SendMessage([]string{address}, message, ""); err != nil {
			logger.Warnf("Connections: failed to send the mail to user %s: %v", userID, err)
		}
	})
}

// appNames has the apps besides QQ.
var appNames = map[string]string{connections.PlatformDiscord: "Discord", connections.PlatformTelegram: "Telegram"}

func qqOf(item connections.Item) string {
	if item.Identity.Platform == connections.PlatformQQ {
		return item.Identity.PlatformUserID
	}
	return ""
}

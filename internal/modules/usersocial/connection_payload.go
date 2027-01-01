package usersocial

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

type connectionAccountPayload struct {
	Server     string `json:"server"`
	GameUserID string `json:"gameUserId"`
}

// connectionChoicePayload is what the identity may do. Fields that are left out keep
// their value, or take the one that opens nothing.
type connectionChoicePayload struct {
	AccountScope      *string                     `json:"accountScope"`
	Accounts          *[]connectionAccountPayload `json:"accounts"`
	DataTypes         *[]string                   `json:"dataTypes"`
	AllowListAccounts *bool                       `json:"allowListAccounts"`
	Note              *string                     `json:"note"`
	AbroadRender      *bool                       `json:"abroadRender"`
}

// mailCodeError is a refused code from a mail, wrong or expired.
type mailCodeError struct{ refusal *fiber.Error }

func (e mailCodeError) Error() string { return e.refusal.Message }

var (
	errInvalidRequest = errors.New("invalid request")
	errInvalidQQ      = errors.New("invalid QQ number")
)

// apply returns choice with the submitted fields. What it does not refuse,
// connections.Connect still checks.
func (p connectionChoicePayload) apply(choice connections.Choice) (connections.Choice, error) {
	if p.AccountScope != nil {
		choice.AccountScope = *p.AccountScope
		if choice.AccountScope == connections.ScopeAll {
			choice.Accounts = nil
		}
	}
	if p.Accounts != nil {
		choice.Accounts = nil
		for _, account := range *p.Accounts {
			server, err := utils.ParseSupportedDataUploadServer(account.Server)
			if err != nil {
				return choice, errInvalidRequest
			}
			choice.Accounts = append(choice.Accounts, postgresql.GameAccountKey{Server: string(server), GameUserID: account.GameUserID})
		}
	}
	if (p.AccountScope != nil || p.Accounts != nil) && choice.AccountScope == connections.ScopeSelected && len(choice.Accounts) == 0 {
		return choice, errInvalidRequest
	}
	if p.DataTypes != nil {
		choice.DataTypes = *p.DataTypes
	}
	if p.AllowListAccounts != nil {
		choice.AllowListAccounts = *p.AllowListAccounts
	}
	if p.Note != nil {
		choice.Note = strings.TrimSpace(*p.Note)
		if !utf8.ValidString(choice.Note) || strings.ContainsRune(choice.Note, 0) {
			return choice, errInvalidRequest
		}
	}
	if p.AbroadRender != nil {
		choice.AbroadRender = *p.AbroadRender
	}
	return choice, nil
}

type connectionItemResponse struct {
	ID                string                     `json:"id"`
	Platform          string                     `json:"platform"`
	PlatformUserID    string                     `json:"platformUserId"`
	DisplayName       string                     `json:"displayName"`
	Note              string                     `json:"note"`
	Source            string                     `json:"source"`
	Status            string                     `json:"status"`
	AccountScope      string                     `json:"accountScope"`
	Accounts          []connectionAccountPayload `json:"accounts"`
	DataTypes         []string                   `json:"dataTypes"`
	AllowListAccounts bool                       `json:"allowListAccounts"`
	AbroadRender      bool                       `json:"abroadRender"`
	ConfirmedAt       *time.Time                 `json:"confirmedAt"`
	LastUsedAt        *time.Time                 `json:"lastUsedAt"`
}

func buildItem(i connections.Item) connectionItemResponse {
	return connectionItemResponse{
		ID: i.ID, Platform: i.Identity.Platform, PlatformUserID: i.Identity.PlatformUserID,
		DisplayName: i.DisplayName, Note: i.Note, Source: i.Source, Status: i.Status,
		AccountScope: i.AccountScope, Accounts: buildAccounts(i.Accounts), DataTypes: i.DataTypes,
		AllowListAccounts: i.AllowListAccounts, AbroadRender: i.AbroadRender, ConfirmedAt: i.ConfirmedAt, LastUsedAt: i.LastUsedAt,
	}
}

func buildAccounts(accounts []postgresql.GameAccountKey) []connectionAccountPayload {
	result := make([]connectionAccountPayload, 0, len(accounts))
	for _, a := range accounts {
		result = append(result, connectionAccountPayload{Server: a.Server, GameUserID: a.GameUserID})
	}
	return result
}

type connectionRefusal struct {
	Code         string `json:"code"`
	AttemptsLeft *int   `json:"attemptsLeft,omitzero"`
}

func refuse(c fiber.Ctx, status int, code, message string) error {
	return api.Responses.UpdatedDataResponse(c, status, message, &connectionRefusal{Code: code})
}

func unavailable(c fiber.Ctx, err error) error {
	logger.Errorf("Connections: %s %s failed: %v", c.Method(), c.Route().Path, err)
	return api.ErrorServiceUnavailable(c, "connections are not available")
}

func tooMany(c fiber.Ctx, wait time.Duration) error {
	c.Set(fiber.HeaderRetryAfter, strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
	return refuse(c, fiber.StatusTooManyRequests, "rate_limited", "too many requests")
}

// explain says what an error of a change means for the user. The code is empty
// for an answer that comes with its own text, and when a store has failed.
func explain(err error) (status int, code string) {
	switch {
	case errors.Is(err, errInvalidRequest), errors.Is(err, connections.ErrInvalidChoice):
		return fiber.StatusBadRequest, "invalid_request"
	case errors.Is(err, errInvalidQQ), errors.Is(err, errQQNotFromAccount):
		return fiber.StatusBadRequest, "invalid_qq"
	case errors.As(err, new(mailCodeError)):
		return fiber.StatusBadRequest, "mail_code_invalid"
	case errors.Is(err, connections.ErrConsentRequired):
		return fiber.StatusBadRequest, "abroad_consent_required"
	case errors.Is(err, errWrongNumber):
		return fiber.StatusBadRequest, "confirm_number_wrong"
	case errors.Is(err, errRequestNotClaimed):
		return fiber.StatusConflict, "link_request_not_claimed"
	case errors.Is(err, errRequestGone):
		return fiber.StatusNotFound, "link_request_not_found"
	case errors.Is(err, connections.ErrAccountNotOwned):
		return fiber.StatusBadRequest, "account_not_owned"
	case errors.Is(err, connections.ErrNotFound):
		return fiber.StatusNotFound, "connection_not_found"
	case errors.Is(err, connections.ErrTooMany):
		return fiber.StatusConflict, "too_many_connections"
	case errors.Is(err, connections.ErrVerifiedByOther):
		return fiber.StatusConflict, "qq_verified_by_other"
	}
	if answer, ok := errors.AsType[*fiber.Error](err); ok {
		if answer.Code == fiber.StatusTooManyRequests {
			return answer.Code, "rate_limited"
		}
		return answer.Code, ""
	}
	return fiber.StatusServiceUnavailable, ""
}

func respondFailure(c fiber.Ctx, err error) error {
	status, code := explain(err)
	if code != "" {
		return refuse(c, status, code, err.Error())
	}
	if answer, ok := errors.AsType[*fiber.Error](err); ok {
		return api.RespondError(c, answer)
	}
	return unavailable(c, err)
}

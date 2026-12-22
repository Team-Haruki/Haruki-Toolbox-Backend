package usergamebindings

import (
	"context"
	json "encoding/json/v2"
	"strconv"
	"strings"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformAuthHeader "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/authheader"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// BindingCheckPath lets Event Tracker ask whether the user behind a proxied
// browser request has bound a game account, before it shows the private details
// of that account. Tracker has a credential for this question only, so whoever
// holds it learns one yes or no and cannot act as a user.
//
// It is served on the backend port only. Oathkeeper has no rule for /internal/
// (architecture test TestInternalAPINotRoutedByOathkeeper), so it is reachable
// only on the private network / compose network.
const BindingCheckPath = "/internal/event-tracker/binding-check"

// bindingCheckRequest is the JSON body. The identity travels in the body
// because the access log records the URL.
type bindingCheckRequest struct {
	// IdentityID is the Kratos identity ID, the value of X-Kratos-Identity-Id.
	IdentityID string `json:"identity_id"`
	Server     string `json:"server"`
	GameUserID string `json:"game_user_id"`
}

// bindingCheckResponse says nothing about the reason of a no: an unknown
// identity, a banned user and an account of somebody else look the same.
type bindingCheckResponse struct {
	Bound bool `json:"bound"`
}

// BindingCheckRouteOptions configures RegisterBindingCheckRoute.
type BindingCheckRouteOptions struct {
	// Token is the hash of Event Tracker's token
	// (event_tracker.binding_check_token_sha256).
	Token platformAuthHeader.TokenHash
	// Logger defaults to the global logger named BindingCheck.
	Logger *harukiLogger.Logger
}

// RegisterBindingCheckRoute registers POST BindingCheckPath when its token hash
// is configured; otherwise nothing is registered.
func RegisterBindingCheckRoute(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, options BindingCheckRouteOptions) {
	if apiHelper == nil || apiHelper.Router == nil || !options.Token.Enabled() {
		return
	}
	logger := options.Logger
	if logger == nil {
		logger = harukiLogger.NewLoggerFromGlobal("BindingCheck")
	}
	apiHelper.Router.Post(BindingCheckPath, handleBindingCheck(apiHelper, options.Token, logger))
}

func handleBindingCheck(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, token platformAuthHeader.TokenHash, logger *harukiLogger.Logger) fiber.Handler {
	return func(c fiber.Ctx) error {
		// A ban or an unbinding applies to the next question.
		c.Set(fiber.HeaderCacheControl, "no-store")

		if reason := token.Authorize(c.Request().Header.PeekAll(fiber.HeaderAuthorization)); reason != "" {
			logger.Warnf("binding_check event=unauthorized reason=%s ip=%s", reason, strconv.Quote(c.IP()))
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
		}

		request, ok := parseBindingCheckRequest(c.Body())
		if !ok {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid_request"})
		}
		bound, err := hasBoundGameAccount(c.Context(), apiHelper.DBManager.DB, request)
		if err != nil {
			logger.Errorf("binding_check event=query_failed error=%s", strconv.Quote(err.Error()))
			return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "temporarily_unavailable"})
		}
		return c.JSON(bindingCheckResponse{Bound: bound})
	}
}

func parseBindingCheckRequest(body []byte) (bindingCheckRequest, bool) {
	var request bindingCheckRequest
	if err := json.Unmarshal(body, &request); err != nil {
		return bindingCheckRequest{}, false
	}
	request.IdentityID = strings.TrimSpace(request.IdentityID)
	request.GameUserID = strings.TrimSpace(request.GameUserID)
	if _, err := harukiUtils.ParseSupportedDataUploadServer(request.Server); err != nil {
		return bindingCheckRequest{}, false
	}
	return request, request.IdentityID != "" && request.GameUserID != ""
}

// hasBoundGameAccount reports whether the user with this Kratos identity is not
// banned and has a verified binding of the account. Like everywhere else, a
// binding whose ownership was never proven opens nothing.
func hasBoundGameAccount(ctx context.Context, db *postgresql.Client, request bindingCheckRequest) (bool, error) {
	// Tracker passes on what the browser put into its path. An ID that no
	// account can have is answered like any other account that is not bound.
	if !isNumericGameUserID(request.GameUserID) {
		return false, nil
	}
	return db.GameAccountBinding.Query().
		Where(
			gameaccountbinding.ServerEQ(request.Server),
			gameaccountbinding.GameUserIDEQ(request.GameUserID),
			gameaccountbinding.VerifiedEQ(true),
			gameaccountbinding.HasUserWith(
				userSchema.KratosIdentityIDEQ(request.IdentityID),
				userSchema.BannedEQ(false),
			),
		).
		Exist(ctx)
}

package upload

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v3"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/uploadtrace"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

// OAuth2 upload identifies the actor from the bearer token, then checks an owned
// account or a write grant. Raw game payloads remain untrusted and are decoded
// with the shared bounds and account-consistency checks.
func handleOAuth2Upload(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, dependencies Dependencies) fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx := c.Context()

		authUserID, err := userCoreModule.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		if delay := openUploadLimiter.retryAfter(ctx, apiHelper, userUploadRateBucket(authUserID), time.Now().UTC()); delay > 0 {
			return rejectOpenUpload(c, delay)
		}

		serverStr := c.Params("server")
		dataTypeStr := c.Params("data_type")
		gameUserIDStr := c.Params("user_id")

		server, err := harukiUtils.ParseSupportedDataUploadServer(serverStr)
		if err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid server")
		}
		dataType, err := harukiUtils.ParseUploadDataType(dataTypeStr)
		if err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid data_type")
		}
		gameUserID, err := strconv.ParseInt(gameUserIDStr, 10, 64)
		if err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid game user_id, it must be integer")
		}

		checkCtx, cancel := context.WithTimeout(ctx, harukiAPIHelper.StoreCheckTimeout)
		access, err := apiHelper.DBManager.DB.CanWriteGameAccountData(
			checkCtx, authUserID, string(server), gameUserIDStr, string(dataType), time.Now().UTC())
		cancel()
		if err != nil {
			harukiLogger.Errorf("Failed to verify oauth2 upload access: %v", err)
			return uploadProcessingErrorResponse(c, fiber.NewError(fiber.StatusServiceUnavailable, "failed to query game account binding"))
		}
		if access == nil || !access.Allowed {
			// Same message for "no such binding" and "not yours": telling them
			// apart turns this endpoint into an oracle for which game accounts
			// are bound to the service.
			return harukiAPIHelper.ErrorForbidden(c, "upload not allowed")
		}

		body := c.Request().Body()
		if len(body) == 0 {
			return harukiAPIHelper.ErrorBadRequest(c, "empty upload body")
		}

		dependencies := oauthUploadDependencies(c, apiHelper, dependencies)
		// From here the delegated path is the SAME path as every other upload:
		// ban checks, binding ownership, decryption, payload identity, the
		// per-account policy and the audit log all come from HandleUpload. The
		// upload method is recorded so an audit trail can tell a delegated
		// write from one the owner made.
		_, err = runUpload(
			ctx, body, server, dataType, &gameUserID, &authUserID,
			apiHelper, dependencies, harukiUtils.UploadMethodOAuth2, oauthUploadAttempt(c),
		)
		if reason, skipped := uploadSkipReason(err); skipped {
			return uploadSkippedResponse(c, reason)
		}
		if err != nil {
			if mapped := mapUploadProcessingError(err); mapped != nil {
				return uploadProcessingErrorResponse(c, mapped)
			}
			return harukiAPIHelper.ErrorBadRequest(c, "failed to process upload")
		}

		return harukiAPIHelper.Responses.SuccessResponse[string](c,
			fmt.Sprintf("%s server user %d successfully uploaded %s data.", serverStr, gameUserID, dataType), nil)
	}
}

func registerOAuth2UploadRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, dependencies Dependencies) {
	if dependencies.HydraConfig == nil {
		return
	}
	if dependencies.OAuth2ClientActiveChecker == nil {
		// Refuse to expose a delegated WRITE without the disabled-client check.
		// Registering it anyway would mean a revoked integration keeps its
		// ability to overwrite player data for as long as its token lives.
		harukiLogger.Errorf("delegated OAuth2 upload route NOT registered: no client-active checker was supplied")
		return
	}
	o := apiHelper.Router.Group("/api/oauth2/game-data")
	o.Get("/upload-targets", harukiOAuth2.VerifyOAuth2Token(dependencies.HydraConfig, apiHelper.DBManager.DB, harukiOAuth2.ScopeGameDataWrite, dependencies.OAuth2ClientActiveChecker), harukiOAuth2.VerifyOAuth2Token(dependencies.HydraConfig, apiHelper.DBManager.DB, harukiOAuth2.ScopeBindingsRead, dependencies.OAuth2ClientActiveChecker), handleOAuthUploadTargets(apiHelper))
	o.Post("/:server/:data_type/:user_id",
		harukiAPIHelper.NoRequestDeadline,
		harukiOAuth2.VerifyOAuth2Token(
			dependencies.HydraConfig,
			apiHelper.DBManager.DB,
			harukiOAuth2.ScopeGameDataWrite,
			dependencies.OAuth2ClientActiveChecker,
		),
		noteArrival(dependencies.Traces, uploadtrace.OAuth2Arrived),
		handleOAuth2Upload(apiHelper, dependencies),
	)
}

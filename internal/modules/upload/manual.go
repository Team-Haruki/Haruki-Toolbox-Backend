package upload

import (
	"fmt"
	"strconv"
	"time"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/uploadtrace"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"

	"github.com/gofiber/fiber/v3"
)

func handleManualUpload(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, dependencies Dependencies) fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx := c.Context()
		userID, err := userCoreModule.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		if delay := openUploadLimiter.retryAfter(ctx, apiHelper, userUploadRateBucket(userID), time.Now().UTC()); delay > 0 {
			return rejectOpenUpload(c, delay)
		}
		serverStr := c.Params("server")
		gameUserIDStr := c.Params("user_id")
		dataTypeStr := c.Params("data_type")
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
			return harukiAPIHelper.ErrorBadRequest(c, "invalid user_id")
		}
		_, err = runUpload(
			ctx,
			c.Request().Body(),
			server,
			dataType,
			&gameUserID,
			&userID,
			apiHelper,
			dependencies,
			harukiUtils.UploadMethodManual, browserUploadAttempt(c),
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
		return harukiAPIHelper.Responses.SuccessResponse[string](c, fmt.Sprintf("%s server user %d successfully uploaded %s data.", serverStr, gameUserID, dataType), nil)
	}
}

func registerManualUploadRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, dependencies Dependencies) {
	api := apiHelper.Router.Group("/api/manual/:server/:user_id/:data_type", userCoreModule.RouteHandlers(userCoreModule.RequireAuthenticatedUser(apiHelper))...)

	api.Post("/upload", harukiAPIHelper.NoRequestDeadline, noteArrival(dependencies.Traces, uploadtrace.ManualArrived), handleManualUpload(apiHelper, dependencies))
}

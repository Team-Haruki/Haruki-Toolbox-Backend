package upload

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiDataHandler "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"

	"github.com/gofiber/fiber/v3"
)

// applyProxyResponseHeaders relays the game server's headers, session token and
// cookies included: the game client continues its session with them. Its cache
// headers are dropped, because the answer is one account's data under a URL
// anybody can build from the game user ID. An X-Request-ID of the game server
// replaces ours in the answer; the logs keep ours.
func applyProxyResponseHeaders(c fiber.Ctx, headers map[string][]string) {
	for key, values := range headers {
		if len(values) == 0 || isCacheHeader(key) {
			continue
		}
		c.Set(key, values[0])
		if len(values) > 1 {
			for _, value := range values[1:] {
				c.Append(key, value)
			}
		}
	}
	c.Set(fiber.HeaderCacheControl, "private, no-store")
}

func isCacheHeader(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case fiber.HeaderCacheControl, fiber.HeaderExpires, fiber.HeaderPragma, fiber.HeaderAge, fiber.HeaderLastModified, "Etag":
		return true
	}
	return false
}

// Seams for the upload handler tests: the game server call and the upload
// pipeline (whose success needs the game data store).
var (
	proxyCallAPI = sekai.HarukiSekaiProxyCallAPI
	runUpload    = HandleUpload
)

func HandleProxyUpload(
	proxy string,
	dataType harukiUtils.UploadDataType,
	helper *harukiAPIHelper.HarukiToolboxRouterHelpers,
	dependencies Dependencies,
	mysekaiBirthdayPartyID *int64,
) fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx := c.Context()
		serverStr := c.Params("server")
		userIDStr := c.Params("user_id")
		if userIDStr == "" {
			return fiber.NewError(fiber.StatusBadRequest, "invalid user_id")
		}
		userID, err := strconv.ParseInt(userIDStr, 10, 64)
		if err != nil {
			return fiber.NewError(fiber.StatusBadRequest, "invalid user_id format")
		}
		server, err := harukiUtils.ParseSupportedDataUploadServer(serverStr)
		if err != nil {
			return fiber.NewError(fiber.StatusBadRequest, "invalid server")
		}
		if dataType == harukiUtils.UploadDataTypeMysekaiBirthdayParty &&
			(mysekaiBirthdayPartyID == nil || *mysekaiBirthdayPartyID == 0) {
			return fiber.NewError(fiber.StatusBadRequest, "invalid birthday party_id")
		}
		headers := make(map[string]string)
		for k, v := range c.Request().Header.All() {
			headers[string(append([]byte(nil), k...))] = string(append([]byte(nil), v...))
		}
		var body []byte
		if c.Method() == fiber.MethodPost || c.Method() == fiber.MethodPut || c.Method() == fiber.MethodPatch {
			body = c.Request().Body()
		}
		params := c.Queries()
		resp, err := proxyCallAPI(
			ctx,
			headers,
			c.Method(),
			server,
			dataType,
			body,
			params,
			proxy,
			userID,
			mysekaiBirthdayPartyID,
			dependencies.ServerCryptor.MaxDocumentBytes(),
		)
		if err != nil {
			setProxyUploadResult(c, proxyUploadFailed, "game_server_unavailable")
			return harukiAPIHelper.InternalError(c, fmt.Errorf("%s/%s: %w", serverStr, dataType, err), "proxy upstream request failed")
		}
		// The game server's status is passed on, whatever it is.
		harukiAPIHelper.SetErrorCause(c, fmt.Errorf("the game server answered %d", resp.StatusCode))
		// An error of the game server has no data to upload, and only the game can
		// tell the player what it means: log in again, update, maintenance. Data
		// comes with a 200, for a transfer job as well (InheritSession.send).
		if resp.StatusCode != fiber.StatusOK {
			applyProxyResponseHeaders(c, resp.NewHeaders)
			setUploadSkipped(c, skipReasonGameServerError)
			return c.Status(resp.StatusCode).Send(resp.RawBody)
		}
		if dataType == harukiUtils.UploadDataTypeMysekaiBirthdayParty {
			unpackedData, err := dependencies.ServerCryptor.Unpack(resp.RawBody, server)
			if err != nil {
				setProxyUploadResult(c, proxyUploadFailed, "invalid_upload_payload")
				return harukiAPIHelper.InternalError(c, fmt.Errorf("%s/%s/%s: %w", serverStr, userIDStr, dataType, err), "failed to parse proxy response")
			}
			dataMap, ok := unpackedData.(map[string]any)
			if !ok {
				setProxyUploadResult(c, proxyUploadFailed, "invalid_upload_payload")
				return harukiAPIHelper.InternalError(c, fmt.Errorf("%s/%s/%s: unpacked to %T", serverStr, userIDStr, dataType, unpackedData), "invalid response data format")
			}
			// The same decision HandleUpload makes, taken before it: a delivery
			// with nothing to store hands the game its own response even when
			// the account could not upload, instead of an upload error.
			if !harukiDataHandler.BirthdayPartyRefreshed(dataMap) {
				applyProxyResponseHeaders(c, resp.NewHeaders)
				setUploadSkipped(c, harukiDataHandler.SkipReasonBirthdayPartyNotRefreshed)
				return c.Status(resp.StatusCode).Send(resp.RawBody)
			}
		}
		attempt := newRequestAttempt(c, harukiUtils.UploadMethodIOSProxy, len(resp.RawBody))
		_, err = runUpload(ctx, resp.RawBody, server, dataType, &userID, nil, helper, dependencies, harukiUtils.UploadMethodIOSProxy, attempt)
		if reason, skipped := uploadSkipReason(err); skipped {
			applyProxyResponseHeaders(c, resp.NewHeaders)
			setUploadSkipped(c, reason)
			return c.Status(resp.StatusCode).Send(resp.RawBody)
		}
		if err != nil {
			_, code := uploadFailure(attempt)
			setProxyUploadResult(c, proxyUploadFailed, code)
			if reason := uploadFailureReason(err); reason != "" {
				c.Set(proxyUploadReasonHeader, reason)
			}
			mapped := mapUploadProcessingError(err)
			// The game server has already done what the game asked for, and a
			// second attempt would ask for it again. A failure that is not about
			// the document does not cost the game its answer: the Toolbox is busy
			// or cannot save. One that is about it does, except for a missing
			// photo: the game asks for this document when the player enters
			// MySekai, and without the answer they could not get in to take the
			// photo. HandleUpload has logged the failure.
			if code == "internal_error" || mapped != nil && mapped.Code == fiber.StatusServiceUnavailable ||
				errors.Is(err, errUploadDataDeleted) || errors.Is(err, harukiDataHandler.ErrMysekaiPhotoMissing) {
				applyProxyResponseHeaders(c, resp.NewHeaders)
				return c.Status(resp.StatusCode).Send(resp.RawBody)
			}
			if mapped != nil {
				return uploadProcessingErrorResponse(c, mapped)
			}
			return harukiAPIHelper.InternalError(c, fmt.Errorf("%s/%s/%s: %w", serverStr, userIDStr, dataType, err), "failed to process uploaded data")
		}
		applyProxyResponseHeaders(c, resp.NewHeaders)
		setProxyUploadResult(c, proxyUploadOK, "")
		return c.Status(resp.StatusCode).Send(resp.RawBody)
	}
}

// Proxy-mode responses say how the upload went, for a module script that
// notifies the user: X-Haruki-Upload-Result is ok, failed or skipped (the
// response carried nothing to upload; X-Haruki-Upload-Reason says why:
// birthday_party_not_refreshed, or game_server_error when the response is an
// error of the game server), and on failure X-Haruki-Upload-Error holds the public
// error code (invalid_upload_payload, upload_not_allowed,
// temporarily_unavailable, internal_error, game_server_unavailable, and
// rate_limited from the entry guard). X-Haruki-Upload-Reason comes with the
// error code when there is more to say (uploadFailureReason):
// cn_mysekai_not_allowed with upload_not_allowed, mysekai_photo_missing with
// invalid_upload_payload. With mysekai_photo_missing, temporarily_unavailable and
// internal_error the response is still the game server's own.
const (
	proxyUploadResultHeader = "X-Haruki-Upload-Result"
	proxyUploadErrorHeader  = "X-Haruki-Upload-Error"

	proxyUploadOK      = "ok"
	proxyUploadFailed  = "failed"
	proxyUploadSkipped = "skipped"
)

func setProxyUploadResult(c fiber.Ctx, result, code string) {
	c.Set(proxyUploadResultHeader, result)
	if code != "" {
		c.Set(proxyUploadErrorHeader, code)
	}
}

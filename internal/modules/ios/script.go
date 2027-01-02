package ios

import (
	"fmt"
	"strconv"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	iosGen "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api/ios"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/uploadtrace"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/iosscriptcode"

	"github.com/gofiber/fiber/v3"
)

func handleScriptGeneration(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, endpoints EndpointConfig, traces *uploadtrace.Recorder) fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx := c.Context()
		uploadCode := c.Params("upload_code")
		if uploadCode == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "missing upload_code")
		}
		record, err := apiHelper.DBManager.DB.IOSScriptCode.Query().
			Where(iosscriptcode.UploadCodeEQ(uploadCode)).
			Only(ctx)
		if err != nil {
			if postgresql.IsNotFound(err) {
				return harukiAPIHelper.ErrorUnauthorized(c, "invalid upload code")
			}
			return harukiAPIHelper.ErrorInternal(c, err, "failed to validate upload code")
		}
		chunkSizeMB := 1
		if chunkStr := c.Query("chunk"); chunkStr != "" {
			parsed, err := strconv.ParseInt(chunkStr, 10, 64)
			if err != nil || parsed < 1 || parsed > 10 {
				return harukiAPIHelper.ErrorBadRequest(c, "chunk must be between 1 and 10 MB")
			}
			chunkSizeMB = int(parsed)
		}
		endpointStr := c.Query("endpoint", "direct")
		endpointType, ok := iosGen.ParseEndpointType(endpointStr)
		if !ok {
			return harukiAPIHelper.ErrorBadRequest(c, fmt.Sprintf("unsupported endpoint: %s. Supported: direct, cdn", endpointStr))
		}
		notify, ok := iosGen.ParseNotify(c.Query("notify"))
		if !ok {
			return harukiAPIHelper.ErrorBadRequest(c, "notify must be true or false")
		}
		endpoint := endpoints.endpoint(endpointType)
		script := iosGen.GenerateScript(uploadCode, chunkSizeMB, endpoint, notify)
		traces.Reached(record.UserID, uploadtrace.ScriptFetched)
		c.Set("Content-Type", "application/javascript; charset=utf-8")
		return c.SendString(script)
	}
}

// handleProxyNotifyScript serves the proxy-mode notification script. It holds
// nothing per user, so it needs no upload code.
func handleProxyNotifyScript() fiber.Handler {
	return func(c fiber.Ctx) error {
		notify, ok := iosGen.ParseNotify(c.Query("notify"))
		if !ok {
			return harukiAPIHelper.ErrorBadRequest(c, "notify must be true or false")
		}
		c.Set("Content-Type", "application/javascript; charset=utf-8")
		return c.SendString(iosGen.GenerateProxyNotifyScript(notify))
	}
}

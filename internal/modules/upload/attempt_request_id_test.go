package upload

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"

	"github.com/gofiber/fiber/v3"
)

// The answer to an upload, its row in the upload log and the access log all name
// the same request.
func TestUploadAttemptHasTheIDOfItsRequest(t *testing.T) {
	previous := config.Cfg.SekaiClient
	t.Cleanup(func() { config.Cfg.SekaiClient = previous })
	config.Cfg.SekaiClient = config.SekaiClientConfig{JPServerAPIHost: "jp.example.test", ENServerAPIHost: "en.example.test", TWServerAPIHost: "tw.example.test", KRServerAPIHost: "kr.example.test", CNServerAPIHost: "cn.example.test"}
	previousCall := proxyCallAPI
	t.Cleanup(func() { proxyCallAPI = previousCall })
	proxyCallAPI = func(context.Context, map[string]string, string, harukiUtils.SupportedDataUploadServer, harukiUtils.UploadDataType, []byte, map[string]string, string, int64, *int64, int) (*harukiUtils.SekaiDataRetrieverResponse, error) {
		return &harukiUtils.SekaiDataRetrieverResponse{RawBody: []byte("game"), StatusCode: http.StatusOK}, nil
	}
	p := newBirthdayPartyPipeline(t, nil)
	if _, err := p.db.IOSScriptCode.Create().SetUserID("owner").SetUploadCode("owner-code").Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	gameUserID := strconv.FormatInt(birthdayPartyTestGameUserID, 10)

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "owner"); return c.Next() })
	app.Post("/manual/:server/:user_id/:data_type/upload", handleManualUpload(p.helper, p.deps))
	app.Post("/oauth2/:server/:data_type/:user_id", handleOAuth2Upload(p.helper, p.deps))
	app.Post("/proxy/:server/:user_id", HandleProxyUpload("", harukiUtils.UploadDataTypeSuite, p.helper, p.deps, nil))
	app.Post("/script/:upload_code", handleIOSScriptUploadWithValidation(p.helper, p.deps, p.deps.DataHandlerLogger))

	do := func(t *testing.T, path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("not a game document"))
		req.Header.Set("X-Request-ID", "client")
		req.Header.Set("X-Chunk-Index", "0")
		req.Header.Set("X-Total-Chunks", "1")
		req.Header.Set("X-Upload-Id", "request-id")
		req.Header.Set("X-Original-Url", "https://jp.example.test/api/suite/user/"+gameUserID)
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.Header.Get("X-Request-ID")
	}

	t.Run("stored", func(t *testing.T) {
		id := do(t, "/manual/jp/"+gameUserID+"/suite/upload")
		row, err := p.db.UploadLog.Query().Only(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if id == "" || row.RequestID == nil || *row.RequestID != id {
			t.Errorf("upload log has request ID %v, the answer %q", row.RequestID, id)
		}
	})
	for name, path := range map[string]string{
		"OAuth2":     "/oauth2/jp/suite/" + gameUserID,
		"iOS proxy":  "/proxy/jp/" + gameUserID,
		"iOS script": "/script/owner-code",
	} {
		t.Run(name, func(t *testing.T) {
			var attempt *platform.Attempt
			stubRunUpload(t, func(_ context.Context, _ []byte, _ harukiUtils.SupportedDataUploadServer, _ harukiUtils.UploadDataType, gameUserID *int64, _ *string, _ *api.HarukiToolboxRouterHelpers, _ Dependencies, _ harukiUtils.UploadMethod, attempts ...*platform.Attempt) (*harukiUtils.HandleDataResult, error) {
				attempt = attempts[0]
				return &harukiUtils.HandleDataResult{UserID: gameUserID}, nil
			})
			id := do(t, path)
			if attempt == nil || id == "" || attempt.RequestID != id {
				t.Errorf("attempt %+v, answered request ID %q", attempt, id)
			}
		})
	}
}

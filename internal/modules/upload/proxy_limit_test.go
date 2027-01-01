package upload

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"

	"github.com/gofiber/fiber/v3"
)

// The configured upload limit also holds for what the iOS proxy gets from a game
// server.
func TestProxyAnswersHaveTheUploadLimit(t *testing.T) {
	previousCall := proxyCallAPI
	t.Cleanup(func() { proxyCallAPI = previousCall })
	limit := 0
	proxyCallAPI = func(_ context.Context, _ map[string]string, _ string, _ harukiUtils.SupportedDataUploadServer, _ harukiUtils.UploadDataType, _ []byte, _ map[string]string, _ string, _ int64, _ *int64, maxResponse int) (*harukiUtils.SekaiDataRetrieverResponse, error) {
		limit = maxResponse
		return nil, errors.New("no answer")
	}
	for configured, want := range map[int]int{0: 64 << 20, 7 << 20: 7 << 20} {
		app := fiber.New()
		deps := Dependencies{ServerCryptor: sekai.NewServerCryptor(sekai.ServerCryptorConfig{MaxDocumentBytes: configured})}
		app.Get("/ios/proxy/:server/:user_id", HandleProxyUpload("", harukiUtils.UploadDataTypeSuite, &api.HarukiToolboxRouterHelpers{}, deps, nil))
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/ios/proxy/jp/123", nil))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if limit != want {
			t.Errorf("limit = %d with %d configured, want %d", limit, configured, want)
		}
	}
}

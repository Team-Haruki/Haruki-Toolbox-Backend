package upload

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// gameProxyTest is the iOS proxy with the real upload pipeline behind it and a
// game server that answers with answer.
type gameProxyTest struct {
	*birthdayPartyPipeline
	app           *fiber.App
	log           bytes.Buffer
	answer        harukiUtils.SekaiDataRetrieverResponse
	tried, stored int
}

func newGameProxyTest(t *testing.T) *gameProxyTest {
	t.Helper()
	g := &gameProxyTest{birthdayPartyPipeline: newBirthdayPartyPipeline(t, nil), app: fiber.New()}
	previousCall, previousLogger := proxyCallAPI, harukiLogger.DefaultLogger
	t.Cleanup(func() { proxyCallAPI = previousCall; harukiLogger.SetDefaultLogger(previousLogger) })
	proxyCallAPI = func(context.Context, map[string]string, string, harukiUtils.SupportedDataUploadServer, harukiUtils.UploadDataType, []byte, map[string]string, string, int64, *int64, int) (*harukiUtils.SekaiDataRetrieverResponse, error) {
		answer := g.answer
		answer.NewHeaders = map[string][]string{"X-Session-Token": {"next-token"}, "Retry-After": {"120"}}
		return &answer, nil
	}
	harukiLogger.SetDefaultLogger(harukiLogger.NewLogger("GameProxyTest", "INFO", &g.log))
	g.deps.DataHandlerLogger = harukiLogger.NewLogger("GameProxyUpload", "INFO", &g.log)
	stubRunUpload(t, func(ctx context.Context, data []byte, server harukiUtils.SupportedDataUploadServer, dataType harukiUtils.UploadDataType, gameUserID *int64, userID *string, h *api.HarukiToolboxRouterHelpers, d Dependencies, m harukiUtils.UploadMethod, a ...*platform.Attempt) (*harukiUtils.HandleDataResult, error) {
		g.tried++
		return HandleUpload(ctx, data, server, dataType, gameUserID, userID, h, d, m, a...)
	})
	stubPersist(t, func(int64) { g.stored++ })
	g.app.Use(api.LogInternalErrors)
	g.app.Get("/ios/proxy/:server/suite/user/:user_id", handleIOSProxySuite(g.helper, g.deps, g.deps.DataHandlerLogger))
	g.app.Post("/ios/proxy/:server/user/:user_id/mysekai", handleIOSProxyMysekai(g.helper, g.deps, g.deps.DataHandlerLogger))
	g.app.Put("/ios/proxy/:server/user/:user_id/mysekai/birthday-party/:party_id/delivery", handleIOSProxyMysekaiBirthdayPartyDelivery(g.helper, g.deps, g.deps.DataHandlerLogger))
	return g
}

// send lets the game server answer with status and body, and checks that the
// game gets exactly that.
func (g *gameProxyTest) send(t *testing.T, method, path string, status int, body []byte) http.Header {
	t.Helper()
	g.log.Reset()
	g.tried, g.stored = 0, 0
	g.answer.StatusCode, g.answer.RawBody = status, body
	resp, err := g.app.Test(httptest.NewRequest(method, strings.Replace(path, ":id", strconv.FormatInt(birthdayPartyTestGameUserID, 10), 1), nil))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != status || !bytes.Equal(raw, body) || resp.Header.Get("X-Session-Token") != "next-token" || resp.Header.Get("Retry-After") != "120" {
		t.Errorf("the game gets %d %q with headers %v, the game server answered %d with %d bytes", resp.StatusCode, raw, resp.Header, status, len(body))
	}
	return resp.Header
}

const (
	proxySuitePath    = "/ios/proxy/jp/suite/user/:id"
	proxyMysekaiPath  = "/ios/proxy/jp/user/:id/mysekai"
	proxyDeliveryPath = "/ios/proxy/jp/user/:id/mysekai/birthday-party/4/delivery"
)

// ★ Only the game can tell the player what an error of its server means (log in
// again, update, maintenance). It gets the error as it is, and no upload of it
// is tried, recorded or reported as failed.
func TestProxyPassesAnErrorOfTheGameServerOn(t *testing.T) {
	g := newGameProxyTest(t)
	gameError := func(status int, code string) []byte {
		return g.pack(t, map[string]any{"httpStatus": status, "errorCode": code, "errorMessage": ""})
	}
	for _, route := range []struct{ name, method, path string }{
		{"suite", http.MethodGet, proxySuitePath},
		{"mysekai", http.MethodPost, proxyMysekaiPath},
		{"birthday party delivery", http.MethodPut, proxyDeliveryPath},
	} {
		for _, tc := range []struct {
			name   string
			status int
			body   []byte
		}{
			{"session over", http.StatusForbidden, gameError(403, "session_error")},
			{"version outdated", http.StatusUpgradeRequired, gameError(426, "")},
			{"maintenance page", http.StatusServiceUnavailable, []byte("<html><body>503 Service Unavailable</body></html>")},
			{"no body", http.StatusBadGateway, nil},
			{"error of its own", http.StatusInternalServerError, gameError(500, "")},
		} {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				before := g.uploadLogs(t)
				headers := g.send(t, route.method, route.path, tc.status, tc.body)
				for name, want := range map[string]string{"X-Haruki-Upload-Result": "skipped", "X-Haruki-Upload-Reason": "game_server_error", "X-Haruki-Upload-Error": ""} {
					if got := headers.Get(name); got != want {
						t.Errorf("%s = %q, want %q", name, got, want)
					}
				}
				if rows := g.uploadLogs(t) - before; g.tried != 0 || rows != 0 {
					t.Errorf("%d uploads were tried, %d recorded", g.tried, rows)
				}
				// Every 500 has its line, also one that is not ours.
				wantLines := 0
				if tc.status == http.StatusInternalServerError {
					wantLines = 1
				}
				if log := g.log.String(); strings.Count(log, "[ERROR]") != wantLines || strings.Count(log, "the game server answered 500\n") != wantLines {
					t.Errorf("want %d error lines: %s", wantLines, log)
				}
			})
		}
	}
}

func TestProxyUploadsASuccessfulAnswer(t *testing.T) {
	g := newGameProxyTest(t)
	photo := map[string]any{"imagePath": strings.Repeat("0", 64) + "/" + strings.Repeat("0", 64)}
	for _, tc := range []struct {
		name, method, path string
		document           map[string]any
	}{
		{"suite", http.MethodGet, proxySuitePath, map[string]any{"userGamedata": map[string]any{"userId": birthdayPartyTestGameUserID}}},
		{"mysekai", http.MethodPost, proxyMysekaiPath, mysekaiDocument(photo)},
		{"birthday party delivery", http.MethodPut, proxyDeliveryPath, birthdayPartyDelivery(true, true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := g.uploadLogs(t)
			headers := g.send(t, tc.method, tc.path, http.StatusOK, g.pack(t, tc.document))
			if headers.Get("X-Haruki-Upload-Result") != "ok" || headers.Get("X-Haruki-Upload-Reason") != "" || headers.Get("X-Haruki-Upload-Error") != "" {
				t.Errorf("headers %v", headers)
			}
			if rows := g.uploadLogs(t) - before; g.stored != 1 || rows != 1 {
				t.Errorf("stored %d times, recorded %d, want one of each: %s", g.stored, rows, g.log.String())
			}
		})
	}
}

// ★ That the Toolbox cannot save the data is nothing the game can do anything
// about, and its server has already done what it asked for. So it gets its answer.
func TestProxyPassesTheAnswerOnWhenSavingFails(t *testing.T) {
	g := newGameProxyTest(t)
	previous := persistUpload
	t.Cleanup(func() { persistUpload = previous })
	persistUpload = func(*platform.DataHandler, context.Context, map[string]any, harukiUtils.SupportedDataUploadServer, harukiUtils.UploadDataType, *int64) error {
		return errors.New("fixture: the database does not answer")
	}
	photo := map[string]any{"imagePath": strings.Repeat("0", 64) + "/" + strings.Repeat("0", 64)}
	for _, tc := range []struct {
		name, method, path string
		document           map[string]any
	}{
		{"suite", http.MethodGet, proxySuitePath, map[string]any{"userGamedata": map[string]any{"userId": birthdayPartyTestGameUserID}}},
		{"mysekai", http.MethodPost, proxyMysekaiPath, mysekaiDocument(photo)},
		{"birthday party delivery", http.MethodPut, proxyDeliveryPath, birthdayPartyDelivery(true, true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := g.uploadLogs(t)
			headers := g.send(t, tc.method, tc.path, http.StatusOK, g.pack(t, tc.document))
			for name, want := range map[string]string{"X-Haruki-Upload-Result": "failed", "X-Haruki-Upload-Error": "internal_error", "X-Haruki-Upload-Reason": ""} {
				if got := headers.Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
			if rows := g.uploadLogs(t) - before; rows != 1 || strings.Count(g.log.String(), "stage=persist") != 1 || strings.Contains(g.log.String(), "[ERROR]") {
				t.Errorf("%d recorded, want one and one line about it: %s", rows, g.log.String())
			}
		})
	}
}

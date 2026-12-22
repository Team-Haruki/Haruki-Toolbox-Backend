package upload

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	config "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/uploadlog"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// occupyUploadPlaces makes every place among the running uploads taken.
func occupyUploadPlaces(t *testing.T) {
	t.Helper()
	for range cap(uploadSemaphore) {
		uploadSemaphore <- struct{}{}
	}
	t.Cleanup(func() {
		for range cap(uploadSemaphore) {
			<-uploadSemaphore
		}
	})
}

func setUploadPlaceWait(t *testing.T, wait time.Duration) {
	t.Helper()
	previous := uploadPlaceWait
	uploadPlaceWait = wait
	t.Cleanup(func() { uploadPlaceWait = previous })
}

type uploadRoute struct {
	name    string
	method  string
	path    string
	headers map[string]string
}

// newUploadRoutes mounts the handler of every upload route behind a signed-in
// owner of the account.
func newUploadRoutes(t *testing.T) (*birthdayPartyPipeline, *fiber.App, []uploadRoute) {
	t.Helper()
	p := newBirthdayPartyPipeline(t, nil)
	p.deps.InternalUpload = testInternalUploadConfig(t)
	p.db.IOSScriptCode.Create().SetUserID("owner").SetUploadCode("owner-code").SaveX(t.Context())
	previousConfig, previousCall := config.Cfg.SekaiClient, proxyCallAPI
	t.Cleanup(func() { config.Cfg.SekaiClient, proxyCallAPI = previousConfig, previousCall })
	config.Cfg.SekaiClient = config.SekaiClientConfig{JPServerAPIHost: "jp.example.test", ENServerAPIHost: "en.example.test", TWServerAPIHost: "tw.example.test", KRServerAPIHost: "kr.example.test", CNServerAPIHost: "cn.example.test"}
	document := p.pack(t, map[string]any{"userProfile": map[string]any{"userId": birthdayPartyTestGameUserID}})
	proxyCallAPI = func(context.Context, map[string]string, string, harukiUtils.SupportedDataUploadServer, harukiUtils.UploadDataType, []byte, map[string]string, string, int64, *int64) (*harukiUtils.SekaiDataRetrieverResponse, error) {
		return &harukiUtils.SekaiDataRetrieverResponse{RawBody: document, StatusCode: http.StatusOK}, nil
	}

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "owner"); return c.Next() })
	app.Post("/manual/:server/:user_id/:data_type", handleManualUpload(p.helper, p.deps))
	app.Post("/oauth2/:server/:data_type/:user_id", handleOAuth2Upload(p.helper, p.deps))
	app.Post("/harukiproxy/:server/:user_id/:data_type", handleHarukiProxyUpload(p.helper, p.deps))
	app.Get("/ios/proxy/:server/:user_id", HandleProxyUpload("", harukiUtils.UploadDataTypeSuite, p.helper, p.deps, nil))
	app.Post("/ios/script/:upload_code", handleIOSScriptUploadWithValidation(p.helper, p.deps, p.deps.DataHandlerLogger))
	app.Post(InternalUploadPath, handleInternalUpload(p.helper, p.deps, time.Now, harukiLogger.NewLogger("InternalUploadTest", "DEBUG", io.Discard)))

	id := strconv.FormatInt(birthdayPartyTestGameUserID, 10)
	return p, app, []uploadRoute{
		{name: "manual", method: http.MethodPost, path: "/manual/jp/" + id + "/suite"},
		{name: "oauth2", method: http.MethodPost, path: "/oauth2/jp/suite/" + id},
		{name: "harukiproxy", method: http.MethodPost, path: "/harukiproxy/jp/" + id + "/suite"},
		{name: "ios proxy", method: http.MethodGet, path: "/ios/proxy/jp/" + id},
		{name: "ios script", method: http.MethodPost, path: "/ios/script/owner-code", headers: map[string]string{
			"X-Chunk-Index": "0", "X-Total-Chunks": "1", "X-Upload-Id": "busy", "X-Original-Url": "https://jp.example.test/api/suite/user/" + id,
		}},
		{name: "internal", method: http.MethodPost, path: strings.NewReplacer(":server", "jp", ":user_id", id, ":data_type", "suite").Replace(InternalUploadPath),
			headers: map[string]string{"Authorization": "Bearer " + testInternalUploadToken, "Content-Type": "application/octet-stream"}},
	}
}

func (route uploadRoute) expectUnavailable(t *testing.T, app *fiber.App, payload []byte) (answer string) {
	t.Helper()
	req := httptest.NewRequest(route.method, route.path, bytes.NewReader(payload))
	for key, value := range route.headers {
		req.Header.Set(key, value)
	}
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(fiber.HeaderRetryAfter) != uploadBusyRetryAfter {
		t.Fatalf("status %d, Retry-After %q: %s", resp.StatusCode, resp.Header.Get(fiber.HeaderRetryAfter), raw)
	}
	return string(raw)
}

// ★ An upload that gets no place in time is refused in a way that tells every
// client to send it again.
func TestUploadsThatFindNoPlaceAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		wait    time.Duration
		waiters int32
	}{
		"after a limited wait":        {wait: 20 * time.Millisecond},
		"at once when too many do so": {wait: time.Hour, waiters: maxUploadWaiters},
	} {
		t.Run(name, func(t *testing.T) {
			p, app, routes := newUploadRoutes(t)
			occupyUploadPlaces(t)
			setUploadPlaceWait(t, tc.wait)
			uploadWaiters.Add(tc.waiters)
			defer uploadWaiters.Add(-tc.waiters)
			payload := p.pack(t, map[string]any{"userProfile": map[string]any{"userId": birthdayPartyTestGameUserID}})
			for _, route := range routes {
				t.Run(route.name, func(t *testing.T) {
					// Programs get the error code, people the reason.
					answer := route.expectUnavailable(t, app, payload)
					if !strings.Contains(answer, "temporarily_unavailable") && !strings.Contains(answer, errUploadsBusy.Error()) {
						t.Errorf("a busy server answers %s", answer)
					}
				})
			}
			if got := uploadWaiters.Load(); got != tc.waiters {
				t.Errorf("%d uploads still count as waiting", got-tc.waiters)
			}
			if got := p.db.UploadLog.Query().Where(uploadlog.FailureStageEQ(uploadStageAdmission)).CountX(t.Context()); got != len(routes) {
				t.Errorf("%d of %d refused uploads are in the log", got, len(routes))
			}
		})
	}
}

// ★ A user store that fails is no fault of the upload either.
func TestUploadsAnswer503WhenTheUserStoreFails(t *testing.T) {
	p, app, routes := newUploadRoutes(t)
	payload := p.pack(t, map[string]any{"userProfile": map[string]any{"userId": birthdayPartyTestGameUserID}})
	_ = p.db.Close()
	for _, route := range routes {
		if route.name == "ios script" {
			continue // Refused before the upload: its code cannot be looked up.
		}
		t.Run(route.name, func(t *testing.T) { route.expectUnavailable(t, app, payload) })
	}
}

// The document of a transfer exists nowhere else, so its upload does not give up
// its turn.
func TestTransferUploadsKeepWaitingForAPlace(t *testing.T) {
	p := newBirthdayPartyPipeline(t, nil)
	setUploadPlaceWait(t, time.Millisecond)
	uploadWaiters.Add(maxUploadWaiters)
	defer uploadWaiters.Add(-maxUploadWaiters)
	for range cap(uploadSemaphore) {
		uploadSemaphore <- struct{}{}
	}
	attempt := newAttempt(harukiUtils.UploadMethodInherit, 0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		gameUserID, owner := birthdayPartyTestGameUserID, "owner"
		_, _ = HandleUpload(t.Context(), []byte("invalid"), "jp", "suite", &gameUserID, &owner, p.helper, p.deps, harukiUtils.UploadMethodInherit, attempt)
	}()
	select {
	case <-done:
		t.Errorf("gave up at %s", attempt.FailureStage)
	case <-time.After(100 * time.Millisecond):
	}
	for range cap(uploadSemaphore) {
		<-uploadSemaphore
	}
	<-done
	if attempt.FailureStage != uploadStageDecodePayload {
		t.Errorf("ended at %s", attempt.FailureStage)
	}
}

// ★ A stalled dependency ends the upload, whatever context the caller has.
func TestAnUploadHasATimeLimitOfItsOwn(t *testing.T) {
	p := newBirthdayPartyPipeline(t, nil)
	var left time.Duration
	p.deps.ValidateUploadIdentity = func(ctx context.Context) error {
		deadline, _ := ctx.Deadline()
		left = time.Until(deadline)
		return context.DeadlineExceeded
	}
	gameUserID, owner := birthdayPartyTestGameUserID, "owner"
	attempt := newAttempt(harukiUtils.UploadMethodManual, 0)
	_, err := HandleUpload(context.Background(), []byte("payload"), "jp", "suite", &gameUserID, &owner, p.helper, p.deps, harukiUtils.UploadMethodManual, attempt)
	if err == nil || left <= 0 || left > asyncUploadTimeout {
		t.Fatalf("%v left, %v", left, err)
	}
}

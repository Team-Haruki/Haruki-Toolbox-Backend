package upload

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/uploadlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// occupyUploadPlaces makes every place among the running uploads taken, until free
// is called or the test ends.
func occupyUploadPlaces(t *testing.T) (free func()) {
	t.Helper()
	releases := make([]func(), maxRunningUploads)
	for i := range releases {
		release, _, ok := uploadPlaces.Acquire(t.Context(), 0, fairslots.Share{Name: fmt.Sprintf("holder %d", i), Running: 1})
		if !ok {
			t.Fatal("an upload place is taken already")
		}
		releases[i] = release
	}
	free = func() {
		for _, release := range releases {
			release()
		}
	}
	t.Cleanup(free)
	return free
}

// fillUploadLine puts as many uploads of others in line for a place as may wait.
func fillUploadLine(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	for i := range maxUploadWaiters {
		wg.Go(func() {
			if release, _, ok := uploadPlaces.Acquire(ctx, time.Hour, fairslots.Share{Name: fmt.Sprintf("waiter %d", i), Running: 1}); ok {
				release()
			}
		})
	}
	waitFor(t, func() bool { return uploadPlaces.Waiting() == maxUploadWaiters })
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
	// relays is the game's own answer, on a route that passes it on.
	relays []byte
}

// newUploadRoutes mounts the handler of every upload route behind a signed-in
// owner of the account. The iOS script route is mounted but not listed: it answers
// in its own way, see newScriptUpload.
func newUploadRoutes(t *testing.T) (*birthdayPartyPipeline, *fiber.App, []uploadRoute) {
	t.Helper()
	p := newBirthdayPartyPipeline(t, nil)
	p.deps.InternalUpload = testInternalUploadConfig(t)
	p.db.IOSScriptCode.Create().SetUserID("owner").SetUploadCode("owner-code").SaveX(t.Context())
	previousConfig, previousCall := config.Cfg.SekaiClient, proxyCallAPI
	t.Cleanup(func() { config.Cfg.SekaiClient, proxyCallAPI = previousConfig, previousCall })
	config.Cfg.SekaiClient = config.SekaiClientConfig{JPServerAPIHost: "jp.example.test", ENServerAPIHost: "en.example.test", TWServerAPIHost: "tw.example.test", KRServerAPIHost: "kr.example.test", CNServerAPIHost: "cn.example.test"}
	document := p.pack(t, map[string]any{"userProfile": map[string]any{"userId": birthdayPartyTestGameUserID}})
	proxyCallAPI = func(context.Context, map[string]string, string, harukiUtils.SupportedDataUploadServer, harukiUtils.UploadDataType, []byte, map[string]string, string, int64, *int64, int) (*harukiUtils.SekaiDataRetrieverResponse, error) {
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
		{name: "ios proxy", method: http.MethodGet, path: "/ios/proxy/jp/" + id, relays: document},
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
	if route.relays != nil {
		// The game server has done its part, so the game gets its answer.
		if resp.StatusCode != http.StatusOK || !bytes.Equal(raw, route.relays) || resp.Header.Get(fiber.HeaderRetryAfter) != "" {
			t.Fatalf("status %d, Retry-After %q, %d of %d bytes", resp.StatusCode, resp.Header.Get(fiber.HeaderRetryAfter), len(raw), len(route.relays))
		}
		if result := resp.Header.Get(proxyUploadResultHeader); result != proxyUploadFailed {
			t.Errorf("the upload is reported as %q", result)
		}
		return resp.Header.Get(proxyUploadErrorHeader)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(fiber.HeaderRetryAfter) != uploadBusyRetryAfter {
		t.Fatalf("status %d, Retry-After %q: %s", resp.StatusCode, resp.Header.Get(fiber.HeaderRetryAfter), raw)
	}
	return string(raw)
}

// ★ An upload that gets no place in time is refused in a way that tells every
// client to send it again, except where that would repeat a request to the game.
func TestUploadsThatFindNoPlaceAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		wait     time.Duration
		fullLine bool
	}{
		"after a limited wait":        {wait: 20 * time.Millisecond},
		"at once when too many do so": {wait: time.Hour, fullLine: true},
	} {
		t.Run(name, func(t *testing.T) {
			p, app, routes := newUploadRoutes(t)
			occupyUploadPlaces(t)
			setUploadPlaceWait(t, tc.wait)
			if tc.fullLine {
				fillUploadLine(t)
			}
			others := uploadPlaces.Waiting()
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
			if got := uploadPlaces.Waiting(); got != others {
				t.Errorf("%d uploads still count as waiting", got-others)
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
		t.Run(route.name, func(t *testing.T) { route.expectUnavailable(t, app, payload) })
	}
}

// newScriptUpload returns a function that sends one of the two chunks of a script
// upload.
func newScriptUpload(t *testing.T) (send func(chunk int) *http.Response) {
	t.Helper()
	p, app, _ := newUploadRoutes(t)
	payload := p.pack(t, map[string]any{"userProfile": map[string]any{"userId": birthdayPartyTestGameUserID}})
	half := len(payload) / 2
	return func(chunk int) *http.Response {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/ios/script/owner-code", bytes.NewReader([][]byte{payload[:half], payload[half:]}[chunk]))
		req.Header.Set("X-Chunk-Index", strconv.Itoa(chunk))
		req.Header.Set("X-Total-Chunks", "2")
		req.Header.Set("X-Upload-Id", "test-upload")
		req.Header.Set("X-Original-Url", "https://jp.example.test/api/suite/user/"+strconv.FormatInt(birthdayPartyTestGameUserID, 10))
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 20 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}
}

// ★ The stored chunks are gone when a script upload asks for a place, so it does not
// give up its turn: nobody could send them again.
func TestScriptUploadsKeepWaitingForAPlace(t *testing.T) {
	send := newScriptUpload(t)
	var stored atomic.Int32
	previous := persistUpload
	persistUpload = func(*platform.DataHandler, context.Context, map[string]any, harukiUtils.SupportedDataUploadServer, harukiUtils.UploadDataType, *int64) error {
		stored.Add(1)
		return nil
	}
	t.Cleanup(func() { persistUpload = previous })
	free := occupyUploadPlaces(t)
	setUploadPlaceWait(t, time.Millisecond)
	fillUploadLine(t)

	if resp := send(0); resp.StatusCode != http.StatusOK {
		t.Fatalf("the first chunk is answered with %d", resp.StatusCode)
	}
	time.AfterFunc(100*time.Millisecond, free)
	if resp := send(1); resp.StatusCode != http.StatusOK || stored.Load() != 1 {
		t.Fatalf("the last chunk is answered with %d, %d uploads are stored", resp.StatusCode, stored.Load())
	}
}

// A failed script upload cannot be repeated by sending its last chunk again, which
// is what a Retry-After would ask for.
func TestFailedScriptUploadsDoNotAskForARetry(t *testing.T) {
	send := newScriptUpload(t)
	stubRunUpload(t, failingUpload(uploadStageAccountPolicy, errors.New("the user store does not answer")))
	send(0)
	if resp := send(1); resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(fiber.HeaderRetryAfter) != "" {
		t.Fatalf("status %d, Retry-After %q", resp.StatusCode, resp.Header.Get(fiber.HeaderRetryAfter))
	}
}

// The document of a transfer exists nowhere else, so its upload does not give up
// its turn.
func TestTransferUploadsKeepWaitingForAPlace(t *testing.T) {
	p := newBirthdayPartyPipeline(t, nil)
	setUploadPlaceWait(t, time.Millisecond)
	free := occupyUploadPlaces(t)
	fillUploadLine(t)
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
	free()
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

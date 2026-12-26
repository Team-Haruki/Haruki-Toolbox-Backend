package upload

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"

	"github.com/gofiber/fiber/v3"
)

// shareTest runs the upload pipeline for several users with several accounts.
type shareTest struct {
	*birthdayPartyPipeline
	documents map[int64][]byte
}

func newShareTest(t *testing.T, accounts map[string][]int64) *shareTest {
	t.Helper()
	s := &shareTest{birthdayPartyPipeline: newBirthdayPartyPipeline(t, nil), documents: map[int64][]byte{}}
	s.db.SQLDB().SetMaxOpenConns(1) // SQLite refuses to read a table that is written to
	for user, games := range accounts {
		s.db.User.Create().SetID(user).SetName(user).SetEmail(user + "@example.com").ExecX(t.Context())
		for _, game := range games {
			s.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID(strconv.FormatInt(game, 10)).SetVerified(true).SetUserID(user).ExecX(t.Context())
			s.documents[game] = s.pack(t, map[string]any{"userProfile": map[string]any{"userId": game}, "updatedResources": map[string]any{"userMysekaiPhotos": []any{map[string]any{"imagePath": strings.Repeat("0", 64) + "/" + strings.Repeat("0", 64)}}}})
		}
	}
	return s
}

func (s *shareTest) upload(ctx context.Context, user string, game int64, dataType harukiUtils.UploadDataType) (*platform.Attempt, error) {
	attempt := newAttempt(harukiUtils.UploadMethodManual, 0)
	_, err := HandleUpload(ctx, s.documents[game], "jp", dataType, &game, &user, s.helper, s.deps, harukiUtils.UploadMethodManual, attempt)
	return attempt, err
}

func stubPersist(t *testing.T, fn func(game int64)) {
	t.Helper()
	previous := persistUpload
	persistUpload = func(_ *platform.DataHandler, _ context.Context, _ map[string]any, _ harukiUtils.SupportedDataUploadServer, _ harukiUtils.UploadDataType, game *int64) error {
		fn(*game)
		return nil
	}
	t.Cleanup(func() { persistUpload = previous })
}

// ★ However many uploads one user sends, those of another do not wait for them.
func TestOneUserLeavesUploadPlacesToTheOthers(t *testing.T) {
	s := newShareTest(t, map[string][]int64{"busy": {1, 2}, "other": {3}})
	release := make(chan struct{})
	stubPersist(t, func(game int64) {
		if game != 3 {
			<-release
		}
	})
	const sent, kept = 40, uploadsPerCaller + uploadWaitersPerCaller
	var refused atomic.Int32
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(release)
	for i := range sent {
		wg.Go(func() {
			attempt, err := s.upload(t.Context(), "busy", int64(1+i%2), "suite")
			if errors.Is(err, errUploadsBusy) {
				if attempt.HTTPStatus != http.StatusServiceUnavailable || !attempt.Retryable {
					t.Errorf("refused with %+v", attempt)
				}
				refused.Add(1)
			}
		})
	}
	waitFor(t, func() bool { return refused.Load() == sent-kept })
	if got := Places(); got.Running != uploadsPerCaller || got.Waiting != uploadWaitersPerCaller {
		t.Errorf("one user has %+v", got)
	}
	start := time.Now()
	if _, err := s.upload(t.Context(), "other", 3, "suite"); err != nil {
		t.Fatalf("the other user after %v: %v", time.Since(start), err)
	}
}

// ★ Both documents of several accounts at once are all stored.
func TestSeveralAccountsUploadAtOnce(t *testing.T) {
	games := []int64{1, 2, 3, 4, 5}
	s := newShareTest(t, map[string][]int64{"collector": games})
	var stored atomic.Int32
	stubPersist(t, func(int64) { time.Sleep(20 * time.Millisecond); stored.Add(1) })
	var wg sync.WaitGroup
	for _, game := range games {
		for _, dataType := range []harukiUtils.UploadDataType{"suite", "mysekai"} {
			wg.Go(func() {
				if _, err := s.upload(t.Context(), "collector", game, dataType); err != nil {
					t.Errorf("%d %s: %v", game, dataType, err)
				}
			})
		}
	}
	wg.Wait()
	if got := stored.Load(); got != 10 {
		t.Errorf("%d of 10 stored", got)
	}
}

// The uploads of one user for one account are stored one after the other. Those
// that wait for that take no place.
func TestUploadsWaitForTheirAccountWithoutAPlace(t *testing.T) {
	s := newShareTest(t, map[string][]int64{"user": {1, 2}})
	release, entered := make(chan struct{}), make(chan struct{}, 3)
	stubPersist(t, func(int64) { entered <- struct{}{}; <-release })
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if _, err := s.upload(t.Context(), "user", 1, "suite"); err != nil {
				t.Error(err)
			}
		})
	}
	<-entered
	waitFor(t, func() bool { return Places().Waiting == 2 })
	if got := Places(); got.Running != 1 {
		t.Errorf("places %+v", got)
	}
	close(release)
	wg.Wait()
}

// ★ One user gets one of the two assemblies of script uploads. A second upload of
// the same user waits for the first, somebody else's does not.
func TestScriptAssembliesAreSharedBetweenUsers(t *testing.T) {
	p, app, _ := newUploadRoutes(t)
	p.db.User.Create().SetID("other").SetName("other").SetEmail("other@example.com").ExecX(t.Context())
	p.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("5").SetVerified(true).SetUserID("other").ExecX(t.Context())
	p.db.IOSScriptCode.Create().SetUserID("other").SetUploadCode("other-code").ExecX(t.Context())
	stubRunUpload(t, succeedingUpload)
	send := func(code, game, id string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/ios/script/"+code, strings.NewReader("payload"))
		req.Header.Set("X-Chunk-Index", "0")
		req.Header.Set("X-Total-Chunks", "1")
		req.Header.Set("X-Upload-Id", id)
		req.Header.Set("X-Original-Url", "https://jp.example.test/api/suite/user/"+game)
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 20 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	own := strconv.FormatInt(birthdayPartyTestGameUserID, 10)
	finish, _, ok := iosUploadAssembly.Acquire(t.Context(), 0, fairslots.Share{Name: "owner", Running: 1})
	if !ok {
		t.Fatal("an assembly is taken already")
	}
	defer finish()
	if status := send("other-code", "5", "a"); status != http.StatusOK {
		t.Fatalf("somebody else's upload is answered with %d", status)
	}
	time.AfterFunc(200*time.Millisecond, finish)
	if status := send("owner-code", own, "b"); status != http.StatusOK {
		t.Fatalf("a second upload is answered with %d", status)
	}

	previous := iosUploadAssemblyWait
	t.Cleanup(func() { iosUploadAssemblyWait = previous })
	iosUploadAssemblyWait = 20 * time.Millisecond
	finish, _, _ = iosUploadAssembly.Acquire(t.Context(), 0, fairslots.Share{Name: "owner", Running: 1})
	defer finish()
	if status := send("owner-code", own, "c"); status != http.StatusTooManyRequests {
		t.Fatalf("a second upload that waited too long is answered with %d", status)
	}
}

// ★ The routes that take whole documents of a signed-in user count them together.
func TestSignedInUploadsHaveARateLimit(t *testing.T) {
	p, app, routes := newUploadRoutes(t)
	stubRunUpload(t, succeedingUpload)
	send := func(route uploadRoute) *http.Response {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest(route.method, route.path, strings.NewReader("payload")), fiber.TestConfig{Timeout: 20 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}
	signedIn := routes[:3]
	for _, route := range signedIn {
		if resp := send(route); resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", route.name, resp.StatusCode)
		}
	}
	for _, at := range []time.Time{time.Now().UTC(), time.Now().UTC().Add(time.Minute)} {
		for range openUploadRateLimitPerMinute {
			if _, _, err := openUploadLimiter.consumeRedis(t.Context(), p.helper, userUploadRateBucket("owner"), at); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, route := range signedIn {
		if resp := send(route); resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get(fiber.HeaderRetryAfter) == "" {
			t.Errorf("%s over the limit: %d, Retry-After %q", route.name, resp.StatusCode, resp.Header.Get(fiber.HeaderRetryAfter))
		}
	}
}

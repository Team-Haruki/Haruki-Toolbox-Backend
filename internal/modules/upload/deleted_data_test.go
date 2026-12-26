package upload

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"

	"github.com/gofiber/fiber/v3"
)

// An upload without a user may be running while the account that owns the game
// account is deleted together with its data. It must not bring the data back.
func TestUploadDoesNotBringDeletedDataBack(t *testing.T) {
	p := newBirthdayPartyPipeline(t, nil)
	ctx := t.Context()
	game := birthdayPartyTestGameUserID
	p.db.GameAccountBinding.Create().SetServer("en").SetGameUserID("7485938475928374").SetVerified(true).SetUserID("owner").ExecX(ctx)

	var stored []string
	previous := persistUpload
	persistUpload = func(_ *platform.DataHandler, _ context.Context, _ map[string]any, server harukiUtils.SupportedDataUploadServer, _ harukiUtils.UploadDataType, _ *int64) error {
		// A deletion that starts now has to come after this write.
		soon, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		if release, err := p.db.LockGameAccountMutation(soon, string(server), "7485938475928374"); err == nil {
			release()
			t.Errorf("%s: a deletion can run during the write", server)
		}
		stored = append(stored, string(server))
		return nil
	}
	t.Cleanup(func() { persistUpload = previous })
	upload := func(server harukiUtils.SupportedDataUploadServer, method harukiUtils.UploadMethod) (*platform.Attempt, error) {
		body, err := p.deps.ServerCryptor.Pack(map[string]any{"userGamedata": map[string]any{"userId": game}}, server)
		if err != nil {
			t.Error(err)
		}
		attempt := newAttempt(method, len(body))
		_, err = HandleUpload(ctx, body, server, harukiUtils.UploadDataTypeSuite, &game, nil, p.helper, p.deps, method, attempt)
		return attempt, err
	}

	// The deletion holds the game account while the upload arrives.
	release, err := p.db.LockGameAccountAndUserMutations(ctx, "jp", "7485938475928374", "owner")
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		attempt *platform.Attempt
		err     error
	}
	running := make(chan outcome, 1)
	go func() {
		attempt, err := upload("jp", harukiUtils.UploadMethodInherit)
		running <- outcome{attempt, err}
	}()
	select {
	case got := <-running:
		t.Fatalf("the upload did not wait for the deletion: %+v, %v", got.attempt, got.err)
	case <-time.After(300 * time.Millisecond):
	}
	p.db.GameAccountBinding.Delete().Where(gameaccountbinding.ServerEQ("jp")).ExecX(ctx)
	if err := p.helper.DBManager.Redis.MarkGameDataDeleted(ctx, "jp", game); err != nil {
		t.Fatal(err)
	}
	release()
	got := <-running
	if !errors.Is(got.err, errUploadDataDeleted) || got.attempt.HTTPStatus != 403 || got.attempt.Retryable {
		t.Fatalf("the running upload ended with %+v, %v", got.attempt, got.err)
	}
	// Neither does one that reaches the pipeline only after the deletion.
	for _, method := range []harukiUtils.UploadMethod{harukiUtils.UploadMethodIOSProxy, harukiUtils.UploadMethodInternal, harukiUtils.UploadMethodInherit} {
		if _, err := upload("jp", method); !errors.Is(err, errUploadDataDeleted) {
			t.Fatalf("%s: %v", method, err)
		}
	}
	if len(stored) != 0 {
		t.Fatalf("stored for %v after the deletion", stored)
	}

	// The same ID on other servers is another account, bound or not.
	for _, server := range []harukiUtils.SupportedDataUploadServer{"en", "tw"} {
		if _, err := upload(server, harukiUtils.UploadMethodIOSProxy); err != nil {
			t.Fatalf("%s: %v", server, err)
		}
	}
	// Whoever binds the game account next uploads for themselves.
	p.db.User.Create().SetID("next").SetName("next").SetEmail("next@example.com").ExecX(ctx)
	p.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("7485938475928374").SetVerified(true).SetUserID("next").ExecX(ctx)
	if _, err := upload("jp", harukiUtils.UploadMethodIOSProxy); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stored, []string{"en", "tw", "jp"}) {
		t.Fatalf("stored = %v", stored)
	}
}

// Without the answer of Redis nobody knows whether the data was deleted. That
// matters only for an account without an owner.
func TestUploadOfAnUnboundAccountNeedsRedis(t *testing.T) {
	p := newBirthdayPartyPipeline(t, nil)
	_ = p.helper.DBManager.Redis.Redis.Close()
	previous := persistUpload
	persistUpload = func(*platform.DataHandler, context.Context, map[string]any, harukiUtils.SupportedDataUploadServer, harukiUtils.UploadDataType, *int64) error {
		return nil
	}
	t.Cleanup(func() { persistUpload = previous })
	game := birthdayPartyTestGameUserID
	for server, want := range map[harukiUtils.SupportedDataUploadServer]error{"jp": nil, "tw": errUploadUnavailable} {
		body, err := p.deps.ServerCryptor.Pack(map[string]any{"userGamedata": map[string]any{"userId": game}}, server)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := HandleUpload(t.Context(), body, server, harukiUtils.UploadDataTypeSuite, &game, nil, p.helper, p.deps, harukiUtils.UploadMethodInternal); !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", server, err, want)
		}
	}
}

// The game has done what it was asked for, so it gets its answer.
func TestProxyPassesTheAnswerOnWhenTheDataWasDeleted(t *testing.T) {
	previous := proxyCallAPI
	t.Cleanup(func() { proxyCallAPI = previous })
	proxyCallAPI = func(context.Context, map[string]string, string, harukiUtils.SupportedDataUploadServer, harukiUtils.UploadDataType, []byte, map[string]string, string, int64, *int64, int) (*harukiUtils.SekaiDataRetrieverResponse, error) {
		return &harukiUtils.SekaiDataRetrieverResponse{RawBody: []byte("game body"), StatusCode: 200}, nil
	}
	stubRunUpload(t, failingUpload(uploadStageAccountPolicy, errUploadDataDeleted))
	app := fiber.New()
	app.Get("/:server/:user_id", HandleProxyUpload("", harukiUtils.UploadDataTypeSuite, nil, testUploadDependencies(), nil))
	resp, err := app.Test(httptest.NewRequest("GET", "/jp/123", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(raw) != "game body" || resp.Header.Get(proxyUploadResultHeader) != proxyUploadFailed || resp.Header.Get(proxyUploadErrorHeader) != "upload_not_allowed" {
		t.Fatalf("status %d, body %q, headers %v", resp.StatusCode, raw, resp.Header)
	}
}

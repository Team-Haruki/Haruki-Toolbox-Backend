package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"

	"github.com/gofiber/fiber/v3"
)

func TestRequestDeadlineAndItsExceptions(t *testing.T) {
	app := fiber.New()
	app.Use(RequestDeadline(20 * time.Millisecond))
	var ctx context.Context
	stall := func(c fiber.Ctx) error {
		ctx = c.Context()
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
		return c.SendString(fmt.Sprint(ctx.Err()))
	}
	app.Get("/default", stall)
	app.Get("/longer", RequestDeadline(time.Hour), stall)
	app.Get("/unlimited", NoRequestDeadline, stall)

	for path, want := range map[string]error{"/default": context.DeadlineExceeded, "/longer": nil, "/unlimited": nil} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		if err != nil {
			t.Fatal(err)
		}
		during, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(during) != fmt.Sprint(want) {
			t.Errorf("%s: the context ended with %s, want %v", path, during, want)
		}
		_, limited := ctx.Deadline()
		if limited != (path != "/unlimited") {
			t.Errorf("%s: has a deadline: %v", path, limited)
		}
		// Work that goes on after the answer must not use it.
		if limited && ctx.Err() == nil {
			t.Errorf("%s: the context outlives the request", path)
		}
	}
}

func TestCleanupGoesOnAfterTheRequestDeadline(t *testing.T) {
	db := enttest.Open(t, "sqlite3", fmt.Sprintf("file:%s?mode=memory&cache=shared&_fk=1", t.Name()))
	defer db.Close()
	helper := &HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := WriteSystemLog(ctx, helper, SystemLogEntry{Action: "test.deadline", ActorType: SystemLogActorTypeAnonymous, Result: SystemLogResultFailure}); err != nil {
		t.Fatalf("a request that ran out of time leaves no audit entry: %v", err)
	}
	if got := db.SystemLog.Query().CountX(t.Context()); got != 1 {
		t.Fatalf("%d audit entries", got)
	}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		cleanup, end := CleanupContext(ctx)
		defer end()
		started := time.Now()
		<-cleanup.Done()
		if elapsed := time.Since(started); elapsed != cleanupTimeout || !errors.Is(cleanup.Err(), context.DeadlineExceeded) {
			t.Fatalf("ended after %v with %v", elapsed, cleanup.Err())
		}
	})
}

func TestSessionCheckAnswers503WhenKratosStalls(t *testing.T) {
	t.Parallel()
	kratos := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(kratos.Close)
	handler := NewSessionHandler(nil, "")
	handler.ConfigureIdentityProvider("kratos", kratos.URL, "", "X-Session-Token", "ory_kratos_session", false, false, time.Minute, nil)
	app := fiber.New()
	app.Get("/", handler.VerifySessionToken, func(c fiber.Ctx) error { return c.SendStatus(http.StatusNoContent) })
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Session-Token", "test-session")
	started := time.Now()
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if elapsed := time.Since(started); resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "identity provider unavailable") || elapsed > IdentityCheckTimeout+3*time.Second {
		t.Fatalf("status %d after %v: %s", resp.StatusCode, elapsed, body)
	}
}

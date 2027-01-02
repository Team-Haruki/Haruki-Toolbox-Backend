package adminusers

import (
	"fmt"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

func TestNormalizeAdminManageSocialPlatform(t *testing.T) {
	platform, err := normalizeAdminManageSocialPlatform(" qq ")
	if err != nil {
		t.Fatalf("normalizeAdminManageSocialPlatform returned error: %v", err)
	}
	if platform != "qq" {
		t.Fatalf("platform = %q, want qq", platform)
	}

	if _, err := normalizeAdminManageSocialPlatform("wecom"); err == nil {
		t.Fatalf("expected unsupported social platform to fail")
	}
}

func TestParseAdminManagedSocialPlatformPayload(t *testing.T) {
	app := fiber.New()
	app.Put("/", func(c fiber.Ctx) error {
		payload, err := parseAdminManagedSocialPlatformPayload(c)
		if err != nil {
			if fiberErr, ok := err.(*fiber.Error); ok {
				return c.Status(fiberErr.Code).SendString(fiberErr.Message)
			}
			return c.SendStatus(fiber.StatusBadRequest)
		}

		verified := "false"
		if payload.Verified != nil && *payload.Verified {
			verified = "true"
		}
		return c.SendString(payload.Platform + "," + payload.UserID + "," + verified)
	})

	t.Run("valid payload", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"platform":"discord","userId":"abc","verified":false}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("io.ReadAll returned error: %v", err)
		}
		if string(body) != "discord,abc,false" {
			t.Fatalf("response body = %q, want %q", string(body), "discord,abc,false")
		}
	})

	t.Run("snake case payload", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"platform_name":"qqbot","user_id":"1001"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("io.ReadAll returned error: %v", err)
		}
		if string(body) != "qqbot,1001,true" {
			t.Fatalf("response body = %q, want %q", string(body), "qqbot,1001,true")
		}
	})

	t.Run("missing user id", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"platform":"qq"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})
}

func TestParseAdminManagedAuthorizedSocialPayload(t *testing.T) {
	app := fiber.New()
	app.Put("/", func(c fiber.Ctx) error {
		payload, err := parseAdminManagedAuthorizedSocialPayload(c)
		if err != nil {
			if fiberErr, ok := err.(*fiber.Error); ok {
				return c.Status(fiberErr.Code).SendString(fiberErr.Message)
			}
			return c.SendStatus(fiber.StatusBadRequest)
		}
		return c.SendString(payload.Platform + "," + payload.UserID + "," + payload.Comment)
	})

	t.Run("valid payload", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"platform":"telegram","userId":"1002","comment":"  hello "}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("io.ReadAll returned error: %v", err)
		}
		if string(body) != "telegram,1002,hello" {
			t.Fatalf("response body = %q, want %q", string(body), "telegram,1002,hello")
		}
	})

	t.Run("unsupported platform", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"platform":"line","userId":"1002"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})
}

func TestGenerateAdminIOSUploadCode(t *testing.T) {
	code, err := generateAdminIOSUploadCode()
	if err != nil {
		t.Fatalf("generateAdminIOSUploadCode returned error: %v", err)
	}
	if len(code) != 32 {
		t.Fatalf("len(code) = %d, want 32", len(code))
	}
}

func TestParseAdminManagedEmailPayload(t *testing.T) {
	app := fiber.New()
	app.Put("/", func(c fiber.Ctx) error {
		payload, err := parseAdminManagedEmailPayload(c)
		if err != nil {
			if fiberErr, ok := err.(*fiber.Error); ok {
				return c.Status(fiberErr.Code).SendString(fiberErr.Message)
			}
			return c.SendStatus(fiber.StatusBadRequest)
		}

		return c.SendString(payload.Email)
	})

	t.Run("valid payload", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"email":"test@example.com"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("io.ReadAll returned error: %v", err)
		}
		if string(body) != "test@example.com" {
			t.Fatalf("response body = %q, want %q", string(body), "test@example.com")
		}
	})

	t.Run("missing email", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})

	t.Run("invalid email format", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"email":"not-an-email"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})
}

func TestParseAdminUpdateAllowCNMysekaiPayload(t *testing.T) {
	app := fiber.New()
	app.Put("/", func(c fiber.Ctx) error {
		payload, err := parseAdminUpdateAllowCNMysekaiPayload(c)
		if err != nil {
			if fiberErr, ok := err.(*fiber.Error); ok {
				return c.Status(fiberErr.Code).SendString(fiberErr.Message)
			}
			return c.SendStatus(fiber.StatusBadRequest)
		}

		if payload.AllowCNMysekai != nil && *payload.AllowCNMysekai {
			return c.SendString("true")
		}
		return c.SendString("false")
	})

	t.Run("camel case payload", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"allowCNMysekai":true}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("io.ReadAll returned error: %v", err)
		}
		if string(body) != "true" {
			t.Fatalf("response body = %q, want %q", string(body), "true")
		}
	})

	t.Run("snake case payload", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"allow_cn_mysekai":false}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("io.ReadAll returned error: %v", err)
		}
		if string(body) != "false" {
			t.Fatalf("response body = %q, want %q", string(body), "false")
		}
	})

	t.Run("missing field", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})
}

func TestResolveAdminUserEmailUpdateFinalizeOutcome(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name               string
		localMirrorFailed  bool
		sessionClearFailed bool
		unconfirmed        bool
		wantStatus         int
		wantResult         string
	}

	tests := []testCase{
		{
			name:               "local mirror and session clear failed",
			localMirrorFailed:  true,
			sessionClearFailed: true,
			wantStatus:         fiber.StatusInternalServerError,
			wantResult:         "failure",
		},
		{
			name:               "local mirror failed",
			localMirrorFailed:  true,
			sessionClearFailed: false,
			wantStatus:         fiber.StatusInternalServerError,
			wantResult:         "failure",
		},
		{
			name:        "not known to last",
			unconfirmed: true,
			wantStatus:  fiber.StatusOK,
			wantResult:  "failure",
		},
		{
			name:               "not known to last and session clear failed",
			unconfirmed:        true,
			sessionClearFailed: true,
			wantStatus:         fiber.StatusOK,
			wantResult:         "failure",
		},
		{
			name:               "session clear failed",
			localMirrorFailed:  false,
			sessionClearFailed: true,
			wantStatus:         fiber.StatusOK,
			wantResult:         "success",
		},
		{
			name:               "all success",
			localMirrorFailed:  false,
			sessionClearFailed: false,
			wantStatus:         fiber.StatusOK,
			wantResult:         "success",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotStatus, _, gotResult := resolveAdminUserEmailUpdateFinalizeOutcome(tc.localMirrorFailed, tc.sessionClearFailed, tc.unconfirmed)
			if gotStatus != tc.wantStatus {
				t.Fatalf("status = %d, want %d", gotStatus, tc.wantStatus)
			}
			if gotResult != tc.wantResult {
				t.Fatalf("result = %q, want %q", gotResult, tc.wantResult)
			}
		})
	}
}

func TestAdminSocialGrantLimitsKeepLegacyEntriesOutOfResponse(t *testing.T) {
	helper := newAdminUserTicketNotificationTestHelper(t)
	seedAdminUserTicketNotificationTestUser(t, helper, "admin", "Admin", "admin@example.test", roleAdmin, false, false)
	seedAdminUserTicketNotificationTestUser(t, helper, "member", "Member", "member@example.test", roleUser, false, false)
	grants := helper.DBManager.DB.AuthorizeSocialPlatformInfo
	for _, item := range []struct {
		slot int
		note string
	}{
		{1, "visible fixture"},
		{2, strings.Repeat("字", 400)},
		{postgresql.MaxSocialGrantSlots + 1, "legacy outside slot range"},
	} {
		grants.Create().SetUserID("member").SetPlatform("qq").SetPlatformUserID(fmt.Sprint(item.slot)).
			SetPlatformID(item.slot).SetComment(item.note).ExecX(t.Context())
	}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "admin")
		c.Locals("userRole", roleAdmin)
		return c.Next()
	})
	app.Get("/:target_user_id", handleListUserAuthorizedSocialPlatforms(helper))
	app.Put("/:target_user_id/:platform_id", handleUpsertUserAuthorizedSocialPlatform(helper))
	check := func(method, path, body, encoding string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", encoding)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s returned %d, body %s, err %v", method, path, resp.StatusCode, raw, err)
		}
		return string(raw)
	}
	got := check(http.MethodGet, "/member", "", "", http.StatusOK)
	if !strings.Contains(got, "visible fixture") || strings.Contains(got, "legacy outside") || strings.Contains(got, "字") {
		t.Fatal("admin listing included legacy grants outside the limits")
	}
	body := `{"platform":"qq","userId":"updated"}`
	check(http.MethodPut, fmt.Sprintf("/member/%d", postgresql.MaxSocialGrantSlots+1), body, "", http.StatusBadRequest)
	check(http.MethodPut, "/member/1", body, "gzip", http.StatusBadRequest)
	check(http.MethodPut, "/member/1", strings.Repeat(" ", (8<<10)+1), "", http.StatusBadRequest)
	check(http.MethodPut, "/member/1", `{"platform":"qq","userId":"a","comment":"`+strings.Repeat("字", 400)+`"}`, "", http.StatusBadRequest)
	if !strings.Contains(check(http.MethodGet, "/member", "", "", http.StatusOK), "visible fixture") {
		t.Fatal("rejected requests modified the existing grant")
	}
}

// The time of a move belongs to the QQ number, not to the user.
func TestAdminChangeOfTheNumberForgetsItsMove(t *testing.T) {
	helper := newAdminUserTicketNotificationTestHelper(t)
	seedAdminUserTicketNotificationTestUser(t, helper, "admin", "Admin", "admin@example.test", roleAdmin, false, false)
	seedAdminUserTicketNotificationTestUser(t, helper, "member", "Member", "member@example.test", roleUser, false, false)
	link := helper.DBManager.DB.SocialPlatformInfo.Create().SetUserID("member").SetPlatform("qq").SetPlatformUserID("123456").
		SetVerified(true).SetMovedAt(time.Now()).SaveX(t.Context())
	app := fiber.New()
	app.Put("/:target_user_id", func(c fiber.Ctx) error {
		c.Locals("userID", "admin")
		c.Locals("userRole", roleAdmin)
		return c.Next()
	}, handleUpsertUserSocialPlatform(helper))
	for _, tc := range []struct {
		number string
		kept   bool
	}{{"123456", true}, {"654321", false}} {
		req := httptest.NewRequest(http.MethodPut, "/member", strings.NewReader(`{"platform":"qq","userId":"`+tc.number+`","verified":true}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		row := helper.DBManager.DB.SocialPlatformInfo.GetX(t.Context(), link.ID)
		if resp.StatusCode != http.StatusOK || row.PlatformUserID != tc.number || (row.MovedAt != nil) != tc.kept {
			t.Errorf("%s: %d, stored %v", tc.number, resp.StatusCode, row)
		}
	}
}

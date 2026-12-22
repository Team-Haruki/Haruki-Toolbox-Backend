package admin

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"

	"github.com/gofiber/fiber/v3"
)

func TestNormalizeRole(t *testing.T) {
	t.Run("empty defaults to user", func(t *testing.T) {
		if got := adminCoreModule.NormalizeRole(""); got != roleUser {
			t.Fatalf("NormalizeRole(\"\") = %q, want %q", got, roleUser)
		}
	})

	t.Run("trim and lowercase", func(t *testing.T) {
		if got := adminCoreModule.NormalizeRole("  SUPER_Admin "); got != roleSuperAdmin {
			t.Fatalf("NormalizeRole returned %q, want %q", got, roleSuperAdmin)
		}
	})
}

func TestIsValidRole(t *testing.T) {
	if !adminCoreModule.IsValidRole(roleUser) || !adminCoreModule.IsValidRole(roleAdmin) || !adminCoreModule.IsValidRole(roleSuperAdmin) {
		t.Fatalf("expected built-in roles to be valid")
	}
	if adminCoreModule.IsValidRole("owner") {
		t.Fatalf("expected unknown role to be invalid")
	}
}

func TestRequireAnyRole(t *testing.T) {
	makeApp := func(lookup userRoleLookup, allowedRoles ...string) *fiber.App {
		app := fiber.New()
		app.Get("/",
			func(c fiber.Ctx) error {
				if userID := c.Get("X-User-ID"); userID != "" {
					c.Locals("userID", userID)
				}
				return c.Next()
			},
			requireAnyRole(nil, lookup, allowedRoles...),
			func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) },
		)
		return app
	}

	t.Run("missing user session", func(t *testing.T) {
		app := makeApp(func(c fiber.Ctx, userID string) (string, bool, error) {
			return roleAdmin, false, nil
		}, roleAdmin)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusUnauthorized {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusUnauthorized)
		}
	})

	// Only a user that does not exist has an invalid session.
	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"unknown user":  {&postgresql.NotFoundError{}, fiber.StatusUnauthorized},
		"failed lookup": {errors.New("query failed"), fiber.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			app := makeApp(func(c fiber.Ctx, userID string) (string, bool, error) {
				return "", false, tc.err
			}, roleAdmin)

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("X-User-ID", "1001")
			resp, err := app.Test(req)
			if err != nil {
				t.Fatalf("app.Test returned error: %v", err)
			}
			if resp.StatusCode != tc.want {
				t.Fatalf("status code = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}

	t.Run("banned user denied", func(t *testing.T) {
		app := makeApp(func(c fiber.Ctx, userID string) (string, bool, error) {
			return roleSuperAdmin, true, nil
		}, roleSuperAdmin)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-User-ID", "1001")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusForbidden {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusForbidden)
		}
	})

	t.Run("insufficient role", func(t *testing.T) {
		app := makeApp(func(c fiber.Ctx, userID string) (string, bool, error) {
			return roleUser, false, nil
		}, roleAdmin)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-User-ID", "1001")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusForbidden {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusForbidden)
		}
	})

	t.Run("admin role allowed", func(t *testing.T) {
		app := makeApp(func(c fiber.Ctx, userID string) (string, bool, error) {
			return roleAdmin, false, nil
		}, roleAdmin)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-User-ID", "1001")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusNoContent {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusNoContent)
		}
	})

	t.Run("super admin satisfies admin gate", func(t *testing.T) {
		app := makeApp(func(c fiber.Ctx, userID string) (string, bool, error) {
			return roleSuperAdmin, false, nil
		}, roleAdmin, roleSuperAdmin)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-User-ID", "1001")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusNoContent {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusNoContent)
		}
	})

	t.Run("admin denied by super admin gate", func(t *testing.T) {
		app := makeApp(func(c fiber.Ctx, userID string) (string, bool, error) {
			return roleAdmin, false, nil
		}, roleSuperAdmin)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-User-ID", "1001")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusForbidden {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusForbidden)
		}
	})
}

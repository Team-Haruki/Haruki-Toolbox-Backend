package usercore

import (
	"errors"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"

	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

func TestEnsureNotBanned(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	db.User.Create().SetID("user").SetName("user").SetEmail("user@example.test").ExecX(t.Context())
	db.User.Create().SetID("banned").SetName("banned").SetEmail("banned@example.test").SetBanned(true).SetBanReason("test").ExecX(t.Context())
	want := func(userID string, status int, message string) {
		t.Helper()
		err := EnsureNotBanned(t.Context(), db, userID)
		var answer *fiber.Error
		if errors.As(err, &answer); (status == 0) != (err == nil) || status != 0 && (answer == nil || answer.Code != status || answer.Message != message) {
			t.Errorf("%s: %v, want %d %s", userID, err, status, message)
		}
	}
	want("user", 0, "")
	want("banned", fiber.StatusForbidden, "Your account has been banned: test")
	want("deleted", fiber.StatusUnauthorized, "invalid user session")
	_ = db.Close()
	want("user", fiber.StatusServiceUnavailable, "failed to validate user status")
}

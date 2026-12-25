//go:build kratos_live

package userpasswordreset

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// Kratos keeps a password entry for every identity with an address. Only one
// that somebody can sign in with counts as a password.
func TestHasPasswordLive(t *testing.T) {
	live := newRecoveryLive(t)
	sessions := live.backend.service.api.SessionHandler
	type object = map[string]any
	create := func(credentials object) string {
		t.Helper()
		var identity struct {
			ID string `json:"id"`
		}
		if status := live.call(http.MethodPost, live.admin+"/admin/identities", object{
			"schema_id": "default", "traits": object{"email": "live-" + uuid.NewString() + "@example.com"}, "credentials": credentials,
		}, &identity); status != http.StatusCreated {
			t.Fatalf("create identity = %d", status)
		}
		return identity.ID
	}
	check := func(what, id string, want bool) {
		t.Helper()
		if has, err := sessions.KratosIdentityHasPassword(t.Context(), id); err != nil || has != want {
			t.Errorf("%s: has a password = %v, %v; want %v", what, has, err, want)
		}
		var entries int
		if err := live.db.QueryRow(`SELECT count(*) FROM identity_credentials c JOIN identity_credential_types t ON t.id = c.identity_credential_type_id
			WHERE c.identity_id = $1 AND t.name = 'password'`, id).Scan(&entries); err != nil || entries != 1 {
			t.Errorf("%s: %d password entries, %v; this test expects one in every case", what, entries, err)
		}
	}
	password := object{"config": object{"password": "correct-horse-battery-staple-1"}}
	provider := func() object {
		return object{"config": object{"providers": []object{{"provider": "google", "subject": uuid.NewString()}}}}
	}

	check("provider only", create(object{"oidc": provider()}), false)
	check("no sign-in method", create(object{}), false)
	check("password only", create(object{"password": password}), true)

	both := create(object{"password": password, "oidc": provider()})
	check("password and provider", both, true)
	if status := live.call(http.MethodPatch, live.admin+"/admin/identities/"+both, []object{{"op": "remove", "path": "/credentials/password"}}, nil); status != http.StatusOK {
		t.Fatalf("remove the password = %d", status)
	}
	check("password removed", both, false)

	if has, err := sessions.KratosIdentityHasPassword(t.Context(), uuid.NewString()); err == nil || has {
		t.Errorf("unknown identity: %v, %v; want an error", has, err)
	}
}

//go:build kratos_live

package userpasswordreset

import (
	json "encoding/json/v2"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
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

// After the back end has set a password, it is the only one, and the other ways
// to sign in are as they were.
func TestSetPasswordLive(t *testing.T) {
	live := newRecoveryLive(t)
	sessions := live.backend.service.api.SessionHandler
	const first = "another-long-passphrase-2"
	longest := strings.Repeat("12 bytes, or", 6) // all that bcrypt takes
	entry := func(account liveAccount) (content string) {
		t.Helper()
		if err := live.db.QueryRow(`SELECT c.config FROM identity_credentials c JOIN identity_credential_types t ON t.id = c.identity_credential_type_id
			WHERE c.identity_id = $1 AND t.name = 'password'`, account.id).Scan(&content); err != nil {
			t.Fatal(err)
		}
		return content
	}
	exec := func(statement string, account liveAccount) {
		t.Helper()
		if result, err := live.db.Exec(statement+` WHERE identity_id = $1 AND identity_credential_type_id = (SELECT id FROM identity_credential_types WHERE name = 'password')`, account.id); err != nil {
			t.Fatal(err)
		} else if changed, _ := result.RowsAffected(); changed != 1 {
			t.Fatalf("%d rows changed", changed)
		}
	}
	set := func(account liveAccount, password string, before ...string) {
		t.Helper()
		if _, err := sessions.UpdateKratosPasswordByIdentityID(t.Context(), account.id, password); err != nil {
			t.Fatal(err)
		}
		if !live.browser().withPassword(account, password) {
			t.Error("the new password does not sign in")
		}
		for _, old := range before {
			if live.browser().withPassword(account, old) {
				t.Errorf("%q still signs in", old)
			}
		}
		var content map[string]any
		if err := json.Unmarshal([]byte(entry(account)), &content); err != nil || len(content) != 1 || content["hashed_password"] == nil {
			t.Errorf("the entry holds more than a hash: %d fields, %v", len(content), err)
		}
		_, _, answer := live.browser().request(http.MethodGet, live.admin+"/admin/identities/"+account.id+"?include_credential=password", nil, "application/json")
		if !strings.Contains(answer, `"hashed_password"`) || strings.Contains(answer, password) {
			t.Error("the admin API answers without the hash, or with the password itself")
		}
		if has, err := sessions.KratosIdentityHasPassword(t.Context(), account.id); err != nil || !has {
			t.Errorf("has a password = %v, %v", has, err)
		}
	}

	t.Run("password with everything else", func(t *testing.T) {
		account := live.account(true)
		methods := live.add(account, "passkey", "lookup_secret", "totp")
		live.link(account)
		before := live.credentials(account, "password")
		for _, kind := range []string{"passkey", "lookup_secret", "totp", "oidc", "aal2"} {
			if !strings.Contains(before, kind) {
				t.Fatalf("%s is missing before the change", kind)
			}
		}
		cost := func() int {
			_, hash, _ := strings.Cut(entry(account), `"hashed_password": "`)
			cost, err := bcrypt.Cost([]byte(strings.TrimSuffix(hash, `"}`)))
			if err != nil {
				t.Fatal(err)
			}
			return cost
		}
		byKratos := cost()
		set(account, first, livePassword)
		if own := cost(); own != byKratos {
			t.Errorf("the back end hashes with a cost of %d, Kratos with %d", own, byKratos)
		}
		if live.credentials(account, "password") != before {
			t.Error("another way to sign in has changed")
		}
		if !live.browser().withPasskey(methods.passkey) {
			t.Error("the passkey does not sign in any more")
		}
	})
	t.Run("nothing of an earlier entry stays", func(t *testing.T) {
		account := live.account(true)
		exec(`UPDATE identity_credentials SET config = config || '{"password": "left-over", "use_password_migration_hook": true}'`, account)
		set(account, first, livePassword, "left-over")
	})
	t.Run("empty entry", func(t *testing.T) {
		account := live.account(true)
		exec(`UPDATE identity_credentials SET config = '{}'`, account)
		set(account, first, livePassword)
	})
	t.Run("no entry", func(t *testing.T) {
		account := live.account(true)
		exec(`DELETE FROM identity_credentials`, account)
		set(account, first, livePassword)
	})
	t.Run("length", func(t *testing.T) {
		account := live.account(true)
		before := entry(account)
		if _, err := sessions.UpdateKratosPasswordByIdentityID(t.Context(), account.id, longest+"y"); !harukiAPIHelper.IsKratosInvalidInputError(err) {
			t.Errorf("73 bytes: %v", err)
		}
		if entry(account) != before || !live.browser().withPassword(account, livePassword) {
			t.Error("a refused password changed the entry")
		}
		set(account, longest, livePassword, longest[:71])
	})
}

type patchCounter struct{ patches atomic.Int32 }

func (c *patchCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPatch {
		c.patches.Add(1)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// Somebody who knows the password keeps changing it while an administrator sets
// another one, or another address. What the administrator has set lasts, or the
// administrator learns that it may not: Kratos can keep the former address.
func TestAdminChangesLastLive(t *testing.T) {
	live := newRecoveryLive(t)
	sessions := live.backend.service.api.SessionHandler
	const chosen, address = "set-by-an-administrator-1", "live-admin-choice@example.com"
	for name, set := range map[string]func(account liveAccount) (harukiAPIHelper.KratosChange, error){
		"password": func(account liveAccount) (harukiAPIHelper.KratosChange, error) {
			return sessions.UpdateKratosPasswordByIdentityID(t.Context(), account.id, chosen)
		},
		"address": func(account liveAccount) (harukiAPIHelper.KratosChange, error) {
			return sessions.UpdateKratosEmailByIdentityID(t.Context(), account.id, address)
		},
	} {
		live.run(name, func(l *recoveryLive) {
			account := l.account(true)
			counter := &patchCounter{}
			sessions.KratosHTTPClient = &http.Client{Transport: counter, Timeout: 10 * time.Second}
			defer func() { sessions.KratosHTTPClient = nil }()
			stop, stopped := make(chan struct{}), make(chan int)
			for range 6 {
				go func() { stopped <- l.keepChanging(account, stop) }()
			}
			time.Sleep(3 * time.Second)
			change, err := set(account)
			if err == nil {
				err = sessions.RevokeKratosSessionsAfterChange(l.Context(), account.id)
			}
			if err == nil {
				err = change.Keep(l.Context(), harukiAPIHelper.KratosSettleTime, true)
			}
			time.Sleep(time.Second)
			close(stop)
			changes := 0
			for range 6 {
				changes += <-stopped
			}
			l.Logf("%d changes, written %d times: %v", changes, counter.patches.Load(), err)
			if changes == 0 {
				l.Fatal("nobody changed anything")
			}
			if name == "address" && harukiAPIHelper.IsKratosIdentityConflictError(err) {
				return
			}
			if err != nil {
				l.Fatal(err)
			}
			if active := l.sessions(account); active != 0 {
				l.Errorf("%d sessions are left", active)
			}
			if name == "address" {
				found, err := sessions.FindKratosIdentityIDByEmail(l.Context(), address)
				if _, formerErr := sessions.FindKratosIdentityIDByEmail(l.Context(), account.email); err != nil || found != account.id || !harukiAPIHelper.IsKratosIdentityUnmappedError(formerErr) {
					l.Fatalf("the new address belongs to %q, %v; the former one: %v", found, err, formerErr)
				}
				return
			}
			for _, password := range []string{livePassword, "the-other-ones-passphrase-8", "the-other-ones-passphrase-9"} {
				if l.browser().withPassword(account, password) {
					l.Errorf("%q still signs in", password)
				}
			}
			if !l.browser().withPassword(account, chosen) {
				l.Error("the administrator's password does not sign in")
			}
		})
	}
}

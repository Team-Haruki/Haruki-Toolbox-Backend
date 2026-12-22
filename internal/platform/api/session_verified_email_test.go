package api

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
)

// fakeKratos knows one address per identity; the session token is the
// identity's ID.
type fakeKratos map[string]*struct {
	email    string
	verified bool
}

func (k fakeKratos) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, admin := strings.CutPrefix(r.URL.Path, "/admin/identities/")
	if !admin {
		id = r.Header.Get("X-Session-Token")
	}
	entry := k[id]
	if entry == nil {
		http.NotFound(w, r)
		return
	}
	identity := map[string]any{
		"id":                   id,
		"traits":               map[string]any{"email": entry.email, "name": "name of " + id},
		"verifiable_addresses": []any{map[string]any{"value": entry.email, "verified": entry.verified}},
	}
	if admin {
		_ = json.MarshalWrite(w, identity)
		return
	}
	_ = json.MarshalWrite(w, map[string]any{"id": "session", "active": true, "identity": identity})
}

func (k fakeKratos) set(id, email string, verified bool) {
	k[id] = &struct {
		email    string
		verified bool
	}{email, verified}
}

func newVerifiedEmailTest(t *testing.T) (*SessionHandler, *postgresql.Client, fakeKratos) {
	t.Helper()
	db, kratos := newSessionHandlerTestDB(t), fakeKratos{}
	server := httptest.NewServer(kratos)
	t.Cleanup(server.Close)
	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", server.URL, server.URL, "X-Session-Token", "ory_kratos_session", true, true, 10*time.Second, db)
	return handler, db, kratos
}

func TestOnlyVerifiedAddressesReachTheUsersTable(t *testing.T) {
	h, db, kratos := newVerifiedEmailTest(t)
	resolve := func(identity, wantAddress string) string {
		t.Helper()
		session, err := h.resolveKratosSession(t.Context(), identity, "")
		if err != nil {
			t.Fatalf("%s: %v", identity, err)
		}
		if user := db.User.GetX(t.Context(), session.UserID); user.Email != wantAddress || user.Name != "name of "+identity {
			t.Fatalf("%s: row = %q %q, want the address %q", identity, user.Email, user.Name, wantAddress)
		}
		if session.Email != kratos[identity].email || *session.EmailVerified != kratos[identity].verified {
			t.Fatalf("%s: the session reports %q %v", identity, session.Email, *session.EmailVerified)
		}
		return session.UserID
	}

	// A new account, a change, and its confirmation.
	kratos.set("first", "a@example.test", true)
	first := resolve("first", "a@example.test")
	kratos.set("first", "b@example.test", false)
	resolve("first", "a@example.test")
	kratos.set("first", "b@example.test", true)
	resolve("first", "b@example.test")

	// While the next change waits, somebody else registers the free address.
	kratos.set("first", "c@example.test", false)
	resolve("first", "b@example.test")
	kratos.set("second", "b@example.test", true)
	if second := resolve("second", "b@example.test"); second == first {
		t.Fatal("the new identity got the account of the previous owner")
	}
	// The first account chose an address that may be anybody's: its row holds
	// none until it confirms that.
	unconfirmed := platformIdentity.UnconfirmedEmail(first)
	resolve("first", unconfirmed)
	kratos.set("first", "d@example.test", false)
	resolve("first", unconfirmed)
	kratos.set("first", "c@example.test", true)
	resolve("first", "c@example.test")

	// An account that exists already takes over an address in the same way.
	kratos.set("first", "d@example.test", false)
	kratos.set("second", "c@example.test", true)
	resolve("second", "c@example.test")
	resolve("first", unconfirmed)
	kratos.set("first", "d@example.test", true)
	resolve("first", "d@example.test")

	// An unverified address of somebody else neither blocks nor moves anything.
	kratos.set("second", "d@example.test", false)
	resolve("second", "c@example.test")
	resolve("first", "d@example.test")
}

// The account that gives an address up gets its own one if that is verified.
func TestAReleasedRowGetsTheVerifiedAddress(t *testing.T) {
	h, db, kratos := newVerifiedEmailTest(t)
	for id, email := range map[string]string{"first": "a@example.test", "second": "b@example.test", "third": "c@example.test"} {
		db.User.Create().SetID("u-" + id).SetName(id).SetEmail(email).SetKratosIdentityID(id).SaveX(t.Context())
	}
	release := func(address, holder, want string) {
		t.Helper()
		released, err := h.ReleaseReassignedEmail(t.Context(), address)
		if got := db.User.GetX(t.Context(), "u-"+holder).Email; !released || err != nil || got != want {
			t.Errorf("%s: released = %v, %v; %s has %q, want %q", address, released, err, holder, got, want)
		}
	}
	kratos.set("first", "new@example.test", true)
	release("a@example.test", "first", "new@example.test")
	// The address of the second account is still in the row of the third.
	kratos.set("second", "c@example.test", true)
	release("b@example.test", "second", platformIdentity.UnconfirmedEmail("u-second"))
	kratos.set("third", "victim@example.test", false)
	release("c@example.test", "third", platformIdentity.UnconfirmedEmail("u-third"))
}

func TestAnAddressInUseIsNotReleased(t *testing.T) {
	h, db, kratos := newVerifiedEmailTest(t)
	db.User.Create().SetID("u1").SetName("u1").SetEmail("a@example.test").SetKratosIdentityID("first").SaveX(t.Context())
	kratos.set("first", "A@example.test", false)
	if released, err := h.ReleaseReassignedEmail(t.Context(), "a@example.test"); released || err != nil {
		t.Fatalf("released = %v, %v", released, err)
	}
	kratos.set("second", "a@example.test", true)
	if _, err := h.resolveKratosSession(t.Context(), "second", ""); !errors.Is(err, errKratosIdentityUnmapped) {
		t.Fatalf("second identity: %v", err)
	}
	// Without an answer from Kratos nothing moves either.
	delete(kratos, "first")
	if released, err := h.ReleaseReassignedEmail(t.Context(), "a@example.test"); released || err == nil {
		t.Fatalf("released = %v, %v", released, err)
	}
	if db.User.GetX(t.Context(), "u1").Email != "a@example.test" {
		t.Fatal("the address moved")
	}
	if released, err := h.ReleaseReassignedEmail(t.Context(), "free@example.test"); released || err != nil {
		t.Fatalf("free address: %v, %v", released, err)
	}
}

package adminusers

import (
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"

	"github.com/gofiber/fiber/v3"
)

// The tests do not wait as long as an administrator does.
func init() { kratosSettleTime = 30 * time.Millisecond }

// fakeIdentity answers for one identity as Kratos does: it stores the patches
// of the address and of the password and tells what it has.
type fakeIdentity struct {
	mu          sync.Mutex
	id          string
	email, hash string
	kinds       []string // sign-in methods besides the password
	signedIn    bool
	sessions    int // times that they were ended
	reads       int
	// asked is called with the lock and before the answer. A status that is not
	// 0 is the whole answer.
	asked func(r *http.Request) (status int)
}

func (f *fakeIdentity) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodGet {
		f.reads++
	}
	if f.asked != nil {
		if status := f.asked(r); status != 0 {
			w.WriteHeader(status)
			return
		}
	}
	switch {
	case r.URL.Path == "/admin/identities/"+f.id+"/sessions" && r.Method == http.MethodDelete:
		f.sessions++
		f.signedIn = false
		w.WriteHeader(http.StatusNoContent)
		return
	case r.URL.Path != "/admin/identities/"+f.id:
		w.WriteHeader(http.StatusNotFound)
		return
	case r.Method == http.MethodPatch:
		var operations []struct {
			Path  string `json:"path"`
			Value any    `json:"value"`
		}
		if json.UnmarshalRead(r.Body, &operations) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, operation := range operations {
			switch value := operation.Value.(type) {
			case string:
				f.email = value
			case map[string]any:
				f.hash, _ = value["hashed_password"].(string)
			}
		}
	}
	// Kratos has the entry for security keys without a key too.
	credentials := map[string]any{"password": map[string]any{"config": map[string]string{"hashed_password": f.hash}}, "webauthn": map[string]any{"config": map[string]any{}}}
	for _, kind := range f.kinds {
		credentials[kind] = map[string]any{}
		if kind == "webauthn" {
			credentials[kind] = map[string]any{"config": map[string]any{"credentials": []any{map[string]any{"id": "AAAA"}}}}
		}
	}
	_ = json.MarshalWrite(w, map[string]any{
		"id":          f.id,
		"traits":      map[string]string{"email": f.email},
		"credentials": credentials,
	})
}

func (f *fakeIdentity) serve(t *testing.T, helper *harukiAPIHelper.HarukiToolboxRouterHelpers) {
	t.Helper()
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	helper.SessionHandler = harukiAPIHelper.NewSessionHandler(nil, "")
	helper.SessionHandler.KratosPublicURL = server.URL
	helper.SessionHandler.KratosAdminURL = server.URL
	helper.DBManager.DB.User.UpdateOneID("target").SetKratosIdentityID(f.id).ExecX(t.Context())
}

// A request in the settings that was running when the administrator made the
// change ends after it, and writes the old state of the identity back.
func TestAdminChangesOutlastARunningOne(t *testing.T) {
	const oldHash, oldEmail = "the hash of the old password", "target@example.test"
	undo := func(f *fakeIdentity) { f.email, f.hash = oldEmail, oldHash }
	for name, tc := range map[string]struct {
		method, path, body, action string
		endsSessions               bool
	}{
		"password":                  {http.MethodPost, "/target/reset-password", `{}`, adminAuditActionUserResetPass, true},
		"password, sessions remain": {http.MethodPost, "/target/reset-password", `{"forceLogout":false}`, adminAuditActionUserResetPass, false},
		"address":                   {http.MethodPut, "/target/email", `{"email":"new@example.test"}`, adminAuditActionUserEmailUpdate, true},
	} {
		send := func(t *testing.T, f *fakeIdentity) (body string, entry systemlog.Result, reason any) {
			t.Helper()
			helper := newAdminUserTicketNotificationTestHelper(t)
			app := newAdminUserRoutesTestApp(t, helper, func(c fiber.Ctx) error { return c.Next() })
			f.serve(t, helper)
			req := httptest.NewRequest(tc.method, "/users-test/users"+tc.path, strings.NewReader(tc.body))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			answer, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %s", resp.StatusCode, answer)
			}
			row := onlySystemLog(t, helper, tc.action)
			return string(answer), row.Result, row.Metadata["reason"]
		}
		holds := func(f *fakeIdentity) bool {
			if tc.method == http.MethodPut {
				return f.email == "new@example.test"
			}
			return f.hash != oldHash && f.hash != ""
		}
		wantSessions := func(t *testing.T, f *fakeIdentity) {
			t.Helper()
			if ended := f.sessions > 0; ended != tc.endsSessions {
				t.Fatalf("sessions ended: %t, want %t", ended, tc.endsSessions)
			}
		}

		t.Run(name+"/nothing else happens", func(t *testing.T) {
			f := &fakeIdentity{id: "identity-target", email: oldEmail, hash: oldHash}
			body, logged, _ := send(t, f)
			if strings.Contains(body, "changeUnconfirmed") || logged != systemlog.ResultSuccess || !holds(f) || f.reads < 2 {
				t.Fatalf("%s, logged as %s after %d looks", body, logged, f.reads)
			}
			wantSessions(t, f)
		})
		t.Run(name+"/a sign-in was running", func(t *testing.T) {
			f := &fakeIdentity{id: "identity-target", email: oldEmail, hash: oldHash}
			f.asked = func(r *http.Request) int {
				if r.Method == http.MethodGet && f.reads == 2 {
					f.signedIn = true
				}
				return 0
			}
			if body, _, _ := send(t, f); f.reads < 2 || f.signedIn == tc.endsSessions {
				t.Fatalf("%s after %d looks, signed in: %t", body, f.reads, f.signedIn)
			}
		})
		t.Run(name+"/undone twice", func(t *testing.T) {
			f := &fakeIdentity{id: "identity-target", email: oldEmail, hash: oldHash}
			f.asked = func(r *http.Request) int {
				if r.Method == http.MethodGet && f.reads <= 2 {
					undo(f)
				}
				return 0
			}
			body, logged, _ := send(t, f)
			if strings.Contains(body, "changeUnconfirmed") || logged != systemlog.ResultSuccess || !holds(f) {
				t.Fatalf("%s, logged as %s, holds %v", body, logged, holds(f))
			}
			if f.reads < 3 {
				t.Fatal("nobody looked after the last undoing")
			}
			wantSessions(t, f)
		})
		t.Run(name+"/no answer afterwards", func(t *testing.T) {
			f := &fakeIdentity{id: "identity-target", email: oldEmail, hash: oldHash}
			f.asked = func(r *http.Request) int {
				if r.Method == http.MethodGet {
					return http.StatusServiceUnavailable
				}
				return 0
			}
			body, logged, reason := send(t, f)
			if !strings.Contains(body, `"changeUnconfirmed":true`) || !strings.Contains(body, "could not be confirmed") {
				t.Errorf("the answer hides that the change may be undone: %s", body)
			}
			// The admin has to be able to pass it on: it may be the one that counts.
			if tc.path == "/target/reset-password" && !strings.Contains(body, "temporaryPassword") {
				t.Errorf("the temporary password is missing: %s", body)
			}
			if logged != systemlog.ResultFailure || reason != adminFailureReasonChangeUnconfirmed {
				t.Errorf("logged as %s, %v", logged, reason)
			}
			if strings.Contains(body, oldHash) || f.hash != "" && strings.Contains(body, f.hash) {
				t.Errorf("the answer contains the hash: %s", body)
			}
		})
	}
}

func TestAddressChangeNamesTheRemainingSignInMethods(t *testing.T) {
	helper := newAdminUserTicketNotificationTestHelper(t)
	app := newAdminUserRoutesTestApp(t, helper, func(c fiber.Ctx) error { return c.Next() })
	f := &fakeIdentity{id: "identity-target", email: "target@example.test", hash: "h", kinds: []string{"oidc", "passkey"}}
	f.serve(t, helper)
	if status, body := sendAdminJSON(t, app, http.MethodPut, "/users-test/users/target/email", `{"email":"new@example.test"}`); status != http.StatusOK ||
		!strings.Contains(body, `"remainingSignInMethods":["oidc","passkey","password"]`) {
		t.Fatalf("status %d: %s", status, body)
	}
}

func sendAdminJSON(t *testing.T, app *fiber.App, method, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(answer)
}

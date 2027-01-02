package adminoauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
	"github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"
)

// The Hydra fake answers client=X&all=true (and client alone) with 400, as Hydra
// v26.2.0 does (TestFakeHydraConsentRevokeMatchesHydra), so these tests fail if a
// handler still revokes a whole client in one call.

func TestDisableClientRevokesPerSubject(t *testing.T) {
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	seedBotGrantHolders(t, helper, hydra)
	hydra.failRevoke("u-3")
	app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

	status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPut, "/oauth-clients/bot-1/active", `{"active":false}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 although one subject failed, body = %#v", status, envelope)
	}
	if envelope.Message != "oauth client disabled, but some grants could not be revoked" {
		t.Fatalf("message = %q", envelope.Message)
	}
	var resp adminOAuthClientActiveResponse
	decodeUpdatedData(t, envelope, &resp)
	if resp.Active || resp.RevokedSubjects != 6 || !reflect.DeepEqual(resp.FailedSubjects, []string{"u-3"}) || resp.RevocationComplete {
		t.Fatalf("response = %#v, want inactive, 6 revocations accepted, [u-3] failed, incomplete", resp)
	}

	requests := hydra.takeRequests()
	// Include both subjects of users absent from the client consent listing.
	if got, want := consentRevocations(t, requests), []string{"kratos-1 bot-1", "kratos-2 bot-1", "kratos-4 bot-1", "u-1 bot-1", "u-2 bot-1", "u-3 bot-1", "u-4 bot-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("consent revocations = %v, want %v", got, want)
	}
	assertAccessStopsBeforeSweep(t, requests, "GET /admin/clients/bot-1", "PATCH /admin/clients/bot-1")
	assertConsentClients(t, hydra, map[string][]string{"kratos-1": {}, "u-2": {}, "u-3": {"bot-1"}, "kratos-4": {"other-1"}})
	if active := hydra.client("bot-1")["metadata"].(map[string]any)["haruki"].(map[string]any)["active"]; active != false {
		t.Fatalf("haruki.active = %#v, want false", active)
	}
	assertLatestAuditMetadata(t, helper, adminAuditActionOAuthClientActiveUpdate, map[string]any{
		"active": false, "revokedSubjects": float64(6), "failedSubjects": float64(1), "revocationComplete": false,
		"refreshGrantsPurged": true, "reason": adminFailureReasonRevocationIncomplete,
	})

	// Enabling revokes nothing.
	status, envelope = doAdminOAuthClientRequest(t, app, http.MethodPut, "/oauth-clients/bot-1/active", `{"active":true}`)
	if status != http.StatusOK || envelope.Message != "oauth client status updated" {
		t.Fatalf("enable status = %d, body = %#v", status, envelope)
	}
	if got := requestLines(hydra.takeRequests()); !reflect.DeepEqual(got, []string{"GET /admin/clients/bot-1", "PATCH /admin/clients/bot-1"}) {
		t.Fatalf("enable requests = %v", got)
	}
	for _, member := range []string{`"revokedSubjects":0`, `"failedSubjects":[]`, `"revocationComplete":true`} {
		if !bytes.Contains(envelope.UpdatedData, []byte(member)) {
			t.Fatalf("enable updatedData %s lacks %s", envelope.UpdatedData, member)
		}
	}
}

func TestDisableClientNeverFailsAfterMetadataPatch(t *testing.T) {
	for _, tc := range []struct {
		name            string
		breakHydra      func(*fakeHydraClients)
		wantRevocations []string
		wantAudit       map[string]any
		wantComplete    bool
	}{
		{
			name:            "access tokens cannot be deleted",
			breakHydra:      func(f *fakeHydraClients) { f.failTokenDelete = true },
			wantRevocations: []string{"kratos-1 bot-1", "u-1 bot-1"},
			wantAudit:       map[string]any{"revocationComplete": false, "revokeTokensFailed": true},
		},
		{
			name: "grant store role may not read the grants",
			breakHydra: func(f *fakeHydraClients) {
				f.grantSubjects = func(string) ([]string, error) { return nil, &pq.Error{Code: "42501"} }
			},
			wantRevocations: []string{"kratos-1 bot-1", "u-1 bot-1"},
			wantAudit:       map[string]any{"revocationComplete": true},
			wantComplete:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hydra := newFakeHydraClients(t, confidentialBotClient)
			helper := newAdminOAuthTestHelper(t)
			seedAdminOAuthTestUser(t, helper, "u-1", "kratos-1", userSchema.RoleUser)
			hydra.addConsent("kratos-1", "bot-1", "consent-1")
			hydra.mu.Lock()
			tc.breakHydra(hydra)
			hydra.mu.Unlock()
			app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

			status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPut, "/oauth-clients/bot-1/active", `{"active":false}`)
			if status != http.StatusOK {
				t.Fatalf("status = %d, want 200 once the client is disabled, body = %#v", status, envelope)
			}
			var resp adminOAuthClientActiveResponse
			decodeUpdatedData(t, envelope, &resp)
			if resp.Active || resp.RevocationComplete != tc.wantComplete || resp.FailedSubjects == nil {
				t.Fatalf("response = %#v, want inactive, complete=%t, with a non-nil failedSubjects", resp, tc.wantComplete)
			}
			requests := hydra.takeRequests()
			if got := consentRevocations(t, requests); !slices.Equal(got, tc.wantRevocations) {
				t.Fatalf("consent revocations = %v, want %v", got, tc.wantRevocations)
			}
			if !slices.ContainsFunc(requests, func(r fakeHydraRequest) bool { return r.Path == "/admin/oauth2/tokens" }) {
				t.Fatalf("requests = %v, want the access-token delete attempted", requestLines(requests))
			}
			assertConsentClients(t, hydra, map[string][]string{"kratos-1": {}})
			assertLatestAuditMetadata(t, helper, adminAuditActionOAuthClientActiveUpdate, tc.wantAudit)
		})
	}
}

// Only super admins reach the disable route (RequireSuperAdmin), so this cannot
// happen in production today. The test mounts the handler without the route guard
// to pin the handler's own filter, which keeps the role-hierarchy rule for admin
// reads (EnsureAdminCanManageTargetUser) should the guard ever be relaxed.
func TestDisableClientHidesSuperAdminSubjectsFromPlainAdmin(t *testing.T) {
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	seedAdminOAuthTestUser(t, helper, "root-1", "kratos-root", userSchema.RoleSuperAdmin)
	seedAdminOAuthTestUser(t, helper, "admin-1", "kratos-admin", userSchema.RoleAdmin)
	seedAdminOAuthTestUser(t, helper, "u-1", "kratos-1", userSchema.RoleUser)
	for _, subject := range []string{"kratos-root", "kratos-admin", "kratos-1"} {
		hydra.addConsent(subject, "bot-1", "consent-"+subject)
	}
	hydra.failRevoke("kratos-root", "kratos-admin", "kratos-1")
	app := newHydraClientHandlerTestAppAs(helper, hydra.config, "admin-1", adminCoreModule.RoleAdmin)

	status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPut, "/oauth-clients/bot-1/active", `{"active":false}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %#v", status, envelope)
	}
	var resp adminOAuthClientActiveResponse
	decodeUpdatedData(t, envelope, &resp)
	// The actor's own and a plain user's subjects are shown; the super admin's is not,
	// but still makes the revocation incomplete.
	if !reflect.DeepEqual(resp.FailedSubjects, []string{"kratos-1", "kratos-admin"}) || resp.RevokedSubjects != 3 || resp.RevocationComplete {
		t.Fatalf("response = %#v", resp)
	}
	assertLatestAuditMetadata(t, helper, adminAuditActionOAuthClientActiveUpdate, map[string]any{"failedSubjects": float64(3), "revocationComplete": false, "reason": adminFailureReasonRevocationIncomplete})
}

func TestAdminRevokeAllPerSubject(t *testing.T) {
	allSubjects := []string{"kratos-1 bot-1", "kratos-2 bot-1", "kratos-4 bot-1", "u-1 bot-1", "u-2 bot-1", "u-3 bot-1", "u-4 bot-1"}

	t.Run("every subject revoked", func(t *testing.T) {
		hydra := newFakeHydraClients(t, confidentialBotClient)
		helper := newAdminOAuthTestHelper(t)
		seedBotGrantHolders(t, helper, hydra)
		app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

		status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
		if status != http.StatusOK || envelope.Message != "oauth client authorizations revoked" {
			t.Fatalf("status = %d, body = %#v", status, envelope)
		}
		var resp adminOAuthClientRevokeResponse
		decodeUpdatedData(t, envelope, &resp)
		if resp.RevokedSubjects != 7 || len(resp.FailedSubjects) != 0 || !resp.RevocationComplete || resp.RevokedAuthorizations != 3 || !resp.RevokeTokens {
			t.Fatalf("response = %#v", resp)
		}
		if !bytes.Contains(envelope.UpdatedData, []byte(`"failedSubjects":[]`)) {
			t.Fatalf("updatedData %s must encode failedSubjects as []", envelope.UpdatedData)
		}
		requests := hydra.takeRequests()
		if got := consentRevocations(t, requests); !reflect.DeepEqual(got, allSubjects) {
			t.Fatalf("consent revocations = %v, want %v", got, allSubjects)
		}
		assertAccessStopsBeforeSweep(t, requests, "GET /admin/clients/bot-1")
		assertConsentClients(t, hydra, map[string][]string{"kratos-1": {}, "u-2": {}, "u-3": {}, "kratos-4": {"other-1"}})
		assertLatestAuditMetadata(t, helper, adminAuditActionOAuthClientRevoke, map[string]any{
			"revokedSubjects": float64(7), "failedSubjects": float64(0), "revocationComplete": true, "revokedAuthorizations": float64(3),
		})
	})

	t.Run("one subject fails", func(t *testing.T) {
		hydra := newFakeHydraClients(t, confidentialBotClient)
		helper := newAdminOAuthTestHelper(t)
		seedBotGrantHolders(t, helper, hydra)
		hydra.failRevoke("u-2")
		app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

		status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
		if status != http.StatusOK || envelope.Message != "oauth client authorizations revoked partially" {
			t.Fatalf("status = %d, body = %#v", status, envelope)
		}
		var resp adminOAuthClientRevokeResponse
		decodeUpdatedData(t, envelope, &resp)
		// u-2's legacy session stays, so only the other two authorizations count.
		if resp.RevokedSubjects != 6 || !reflect.DeepEqual(resp.FailedSubjects, []string{"u-2"}) || resp.RevocationComplete || resp.RevokedAuthorizations != 2 {
			t.Fatalf("response = %#v", resp)
		}
		assertLatestAuditMetadata(t, helper, adminAuditActionOAuthClientRevoke, map[string]any{"revocationComplete": false, "refreshGrantsPurged": true})
		if got := consentRevocations(t, hydra.takeRequests()); !reflect.DeepEqual(got, allSubjects) {
			t.Fatalf("consent revocations = %v, want every subject tried", got)
		}
		assertConsentClients(t, hydra, map[string][]string{"u-2": {"bot-1"}})
	})

	t.Run("every subject fails", func(t *testing.T) {
		hydra := newFakeHydraClients(t, confidentialBotClient)
		helper := newAdminOAuthTestHelper(t)
		seedBotGrantHolders(t, helper, hydra)
		hydra.failRevoke("kratos-1", "u-1", "kratos-2", "u-2", "u-3", "kratos-4", "u-4")
		app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

		status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
		if status != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 when nothing was revoked, body = %#v", status, envelope)
		}
		requests := hydra.takeRequests()
		if got := consentRevocations(t, requests); !reflect.DeepEqual(got, allSubjects) {
			t.Fatalf("consent revocations = %v", got)
		}
		assertAccessStopsBeforeSweep(t, requests, "GET /admin/clients/bot-1")
		assertLatestAuditRow(t, helper, adminAuditActionOAuthClientRevoke, systemlog.ResultFailure, map[string]any{
			"reason": adminFailureReasonRevokeAuthorizationsFailed, "revokedSubjects": float64(0), "failedSubjects": float64(7),
			"refreshGrantsPurged": true,
		})
	})

	// Hydra answers 204 for the holder's empty fallback subject, so one subject is
	// "revoked" although the only grant is still there. That is still a failure.
	t.Run("only the holder's Kratos subject fails", func(t *testing.T) {
		hydra := newFakeHydraClients(t, confidentialBotClient)
		helper := newAdminOAuthTestHelper(t)
		seedAdminOAuthTestUser(t, helper, "u-1", "kratos-1", userSchema.RoleUser)
		hydra.addConsent("kratos-1", "bot-1", "consent-1")
		hydra.failRevoke("kratos-1")
		app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

		status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
		if status != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 when no grant was revoked, body = %#v", status, envelope)
		}
		requests := hydra.takeRequests()
		if got, want := consentRevocations(t, requests), []string{"kratos-1 bot-1", "u-1 bot-1"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("consent revocations = %v, want %v", got, want)
		}
		assertAccessStopsBeforeSweep(t, requests, "GET /admin/clients/bot-1")
		assertConsentClients(t, hydra, map[string][]string{"kratos-1": {"bot-1"}})
		assertLatestAuditRow(t, helper, adminAuditActionOAuthClientRevoke, systemlog.ResultFailure, map[string]any{
			"reason": adminFailureReasonRevokeAuthorizationsFailed, "revokedSubjects": float64(1), "failedSubjects": float64(1),
		})
	})

	t.Run("no grant holders", func(t *testing.T) {
		hydra := newFakeHydraClients(t, confidentialBotClient)
		helper := newAdminOAuthTestHelper(t)
		seedAdminOAuthTestUser(t, helper, "u-4", "kratos-4", userSchema.RoleUser)
		hydra.addConsent("kratos-4", "other-1", "consent-4")
		hydra.refreshGrants["bot-1"] = []string{"detached-fixture-subject"}
		hydra.refreshGrants["other-1"] = []string{"unrelated-fixture-subject"}
		app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

		status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
		if status != http.StatusOK || envelope.Message != "oauth client authorizations revoked" {
			t.Fatalf("status = %d, want 200 when there is nothing to revoke, body = %#v", status, envelope)
		}
		var resp adminOAuthClientRevokeResponse
		decodeUpdatedData(t, envelope, &resp)
		hydra.mu.Lock()
		remaining, unrelated := len(hydra.refreshGrants["bot-1"]), len(hydra.refreshGrants["other-1"])
		hydra.mu.Unlock()
		if remaining != 0 || unrelated != 1 {
			t.Fatalf("remaining refresh grants: target=%d unrelated=%d", remaining, unrelated)
		}
		if resp.RevokedSubjects != 2 || resp.RevokedAuthorizations != 0 || len(resp.FailedSubjects) != 0 || !resp.RevocationComplete {
			t.Fatalf("response = %#v", resp)
		}
		requests := hydra.takeRequests()
		if got, want := consentRevocations(t, requests), []string{"kratos-4 bot-1", "u-4 bot-1"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("consent revocations = %v, want %v", got, want)
		}
		assertAccessStopsBeforeSweep(t, requests, "GET /admin/clients/bot-1")
	})

	t.Run("one target user keeps subject+client", func(t *testing.T) {
		hydra := newFakeHydraClients(t, confidentialBotClient)
		helper := newAdminOAuthTestHelper(t)
		seedBotGrantHolders(t, helper, hydra)
		app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

		status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", `{"targetUserId":"u-2","revokeTokens":false}`)
		if status != http.StatusOK {
			t.Fatalf("status = %d, body = %#v", status, envelope)
		}
		var resp adminOAuthClientRevokeResponse
		decodeUpdatedData(t, envelope, &resp)
		if resp.RevokedSubjects != 2 || resp.RevokedAuthorizations != 1 || !resp.RevocationComplete {
			t.Fatalf("response = %#v", resp)
		}
		if got, want := consentRevocations(t, hydra.takeRequests()), []string{"kratos-2 bot-1", "u-2 bot-1"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("consent revocations = %v, want %v", got, want)
		}
		assertConsentClients(t, hydra, map[string][]string{"u-2": {}, "kratos-1": {"bot-1"}})
	})
}

// The grant store names the subjects that hold grants, with or without a local user.
// Nobody else is asked about, however many users there are.
func TestClientRevocationAsksOnlyGrantHolders(t *testing.T) {
	holders := []string{"deleted-user bot-1", "kratos-1 bot-1", "u-2 bot-1", "u-3 bot-1"}
	for _, tc := range []struct {
		name, method, path, body string
		first                    []string
		wantLists                []string
	}{
		{
			name: "disable", method: http.MethodPut, path: "/oauth-clients/bot-1/active", body: `{"active":false}`,
			first: []string{"GET /admin/clients/bot-1", "PATCH /admin/clients/bot-1"},
		},
		{
			name: "revoke all", method: http.MethodPost, path: "/oauth-clients/bot-1/revoke",
			first:     []string{"GET /admin/clients/bot-1"},
			wantLists: []string{"kratos-1", "kratos-2", "u-1", "u-2", "u-3"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hydra := newFakeHydraClients(t, confidentialBotClient)
			helper := newAdminOAuthTestHelper(t)
			seedBotGrantHolders(t, helper, hydra)
			hydra.addConsent("deleted-user", "bot-1", "consent-5")
			hydra.serveGrantSubjects()
			app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

			status, envelope := doAdminOAuthClientRequest(t, app, tc.method, tc.path, tc.body)
			if status != http.StatusOK {
				t.Fatalf("status = %d, body = %#v", status, envelope)
			}
			var resp adminOAuthClientRevokeResponse
			decodeUpdatedData(t, envelope, &resp)
			if resp.RevokedSubjects != 4 || len(resp.FailedSubjects) != 0 || !resp.RevocationComplete {
				t.Fatalf("response = %#v, want the 4 holders revoked", resp)
			}
			// Authorizations are counted for local users, as in the authorization list.
			if tc.wantLists != nil && resp.RevokedAuthorizations != 3 {
				t.Fatalf("revokedAuthorizations = %d, want 3", resp.RevokedAuthorizations)
			}
			requests := hydra.takeRequests()
			if got := consentRevocations(t, requests); !slices.Equal(got, holders) {
				t.Fatalf("consent revocations = %v, want %v", got, holders)
			}
			var lists []string
			for _, request := range requests {
				if request.Method == http.MethodGet && request.Path == "/admin/oauth2/auth/sessions/consent" {
					lists = append(lists, request.Query.Get("subject"))
				}
			}
			slices.Sort(lists)
			if !slices.Equal(lists, tc.wantLists) {
				t.Fatalf("consent lists read = %v, want %v", lists, tc.wantLists)
			}
			assertAccessStopsBeforeSweep(t, requests, tc.first...)
			assertConsentClients(t, hydra, map[string][]string{"deleted-user": {}, "kratos-1": {}, "u-2": {}, "u-3": {}, "kratos-4": {"other-1"}})
		})
	}
}

func setHydraClientRevocationTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	previous := hydraClientRevocationTimeout
	hydraClientRevocationTimeout = timeout
	t.Cleanup(func() { hydraClientRevocationTimeout = previous })
}

func isFakeConsentRevocation(r *http.Request) bool {
	return r.Method == http.MethodDelete && r.URL.Path == "/admin/oauth2/auth/sessions/consent"
}

// A Hydra that stops answering once the client is disabled must not keep the request
// and the client's exclusive lock: the admin gets the outcome when time runs out.
func TestDisableClientAnswersWhenHydraHangs(t *testing.T) {
	for _, tc := range []struct {
		name       string
		hangs      func(r *http.Request) bool
		wantFailed int
		wantAudit  map[string]any
	}{
		{
			name:       "at the consent sessions",
			hangs:      isFakeConsentRevocation,
			wantFailed: 40,
			wantAudit:  map[string]any{"revocationComplete": false, "revokedSubjects": float64(0), "failedSubjects": float64(40)},
		},
		{
			// No time is left to look up the subjects, so none can be named.
			name:      "at everything after the client update",
			hangs:     func(r *http.Request) bool { return !strings.HasPrefix(r.URL.Path, "/admin/clients/") },
			wantAudit: map[string]any{"revocationComplete": false, "revokeTokensFailed": true, "queryAuthorizationsFailed": true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHydraClientRevocationTimeout(t, time.Second)
			hydra := newFakeHydraClients(t, confidentialBotClient)
			helper := newAdminOAuthTestHelper(t)
			for i := range 40 {
				id := fmt.Sprintf("u-%02d", i)
				seedAdminOAuthTestUser(t, helper, id, "", userSchema.RoleUser)
				hydra.addConsent(id, "bot-1", "consent-"+id)
			}
			hydra.serveGrantSubjects()
			hydra.refreshGrants["bot-1"] = []string{"u-00"}
			hydra.holdRequests(func(r *http.Request) {
				if tc.hangs(r) {
					<-r.Context().Done()
				}
			})
			adminURL, err := hydra.config.AdminEndpoint("")
			if err != nil {
				t.Fatal(err)
			}
			var held atomic.Bool
			cfg := platformOAuth2.NewHydraConfig(platformOAuth2.HydraConfigOptions{
				AdminURL:           adminURL,
				PurgeRefreshGrants: hydra.config.PurgeRefreshGrants,
				GrantSubjects:      hydra.config.ListGrantSubjects,
				LockClientGrants: func(context.Context, string, bool) (func(), error) {
					held.Store(true)
					return func() { held.Store(false) }, nil
				},
			})
			app := newHydraClientHandlerTestAppAs(helper, cfg, "super-admin-1", adminCoreModule.RoleSuperAdmin)

			start := time.Now()
			status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPut, "/oauth-clients/bot-1/active", `{"active":false}`)
			// One unanswered request alone takes the 10 s request timeout.
			if elapsed := time.Since(start); elapsed > 8*time.Second {
				t.Fatalf("answered after %s with a 1 s limit", elapsed)
			}
			if status != http.StatusOK || envelope.Message != "oauth client disabled, but some grants could not be revoked" {
				t.Fatalf("status = %d, body = %#v", status, envelope)
			}
			var resp adminOAuthClientActiveResponse
			decodeUpdatedData(t, envelope, &resp)
			if resp.Active || resp.RevocationComplete || resp.RevokedSubjects != 0 || len(resp.FailedSubjects) != tc.wantFailed {
				t.Fatalf("response = %#v, want inactive, incomplete, %d subjects unconfirmed", resp, tc.wantFailed)
			}
			if held.Load() {
				t.Fatal("the client lock is still held")
			}
			requests := hydra.takeRequests()
			assertAccessStopsBeforeSweep(t, requests, "GET /admin/clients/bot-1", "PATCH /admin/clients/bot-1")
			hydra.mu.Lock()
			refreshGrants := len(hydra.refreshGrants["bot-1"])
			hydra.mu.Unlock()
			if refreshGrants != 0 {
				t.Fatal("the refresh grants outlived the disable")
			}
			assertLatestAuditMetadata(t, helper, adminAuditActionOAuthClientActiveUpdate, tc.wantAudit)
		})
	}
}

// With a slow Hydra the time ends in the middle of the sweep. The answer must add up,
// and revoke-all must be able to finish the rest.
func TestDisableClientReportsWhatASlowHydraFinished(t *testing.T) {
	setHydraClientRevocationTimeout(t, 1500*time.Millisecond)
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	const holders = 400 // 5 s of work at 8 revocations per 100 ms
	for i := range holders {
		subject := fmt.Sprintf("subject-%03d", i)
		hydra.addConsent(subject, "bot-1", "consent-"+subject)
	}
	hydra.serveGrantSubjects()
	hydra.holdRequests(func(r *http.Request) {
		if isFakeConsentRevocation(r) {
			time.Sleep(100 * time.Millisecond)
		}
	})
	app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

	status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPut, "/oauth-clients/bot-1/active", `{"active":false}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %#v", status, envelope)
	}
	var disabled adminOAuthClientActiveResponse
	decodeUpdatedData(t, envelope, &disabled)
	if disabled.Active || disabled.RevocationComplete || disabled.RevokedSubjects == 0 || disabled.RevokedSubjects+len(disabled.FailedSubjects) != holders {
		t.Fatalf("active=%t complete=%t revoked=%d failed=%d, want a part of %d revoked and the rest listed",
			disabled.Active, disabled.RevocationComplete, disabled.RevokedSubjects, len(disabled.FailedSubjects), holders)
	}
	for i := range holders {
		subject := fmt.Sprintf("subject-%03d", i)
		if !slices.Contains(disabled.FailedSubjects, subject) && len(hydra.consentClients(subject)) != 0 {
			t.Fatalf("%s is reported revoked but still holds its grant", subject)
		}
	}

	setHydraClientRevocationTimeout(t, time.Minute)
	hydra.holdRequests(nil)
	status, envelope = doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
	var revoked adminOAuthClientRevokeResponse
	decodeUpdatedData(t, envelope, &revoked)
	if status != http.StatusOK || !revoked.RevocationComplete || revoked.RevokedSubjects > len(disabled.FailedSubjects) {
		t.Fatalf("revoke all after a partial disable: status %d, %+v", status, revoked)
	}
	for i := range holders {
		if subject := fmt.Sprintf("subject-%03d", i); len(hydra.consentClients(subject)) != 0 {
			t.Fatalf("%s still holds its grant", subject)
		}
	}
}

func TestRevokeAllAnswersWhenHydraHangs(t *testing.T) {
	setHydraClientRevocationTimeout(t, time.Second)
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	seedBotGrantHolders(t, helper, hydra)
	hydra.serveGrantSubjects()
	hydra.refreshGrants["bot-1"] = []string{"u-2"}
	hydra.holdRequests(func(r *http.Request) {
		if isFakeConsentRevocation(r) {
			<-r.Context().Done()
		}
	})
	app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

	start := time.Now()
	status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
	// The fake's request timeout is 5 s.
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("answered after %s with a 1 s limit", elapsed)
	}
	if status != http.StatusInternalServerError || envelope.Message != "failed to revoke oauth authorizations" {
		t.Fatalf("status = %d, body = %#v, want a failure when no grant is confirmed revoked", status, envelope)
	}
	assertAccessStopsBeforeSweep(t, hydra.takeRequests(), "GET /admin/clients/bot-1")
	hydra.mu.Lock()
	refreshGrants := len(hydra.refreshGrants["bot-1"])
	hydra.mu.Unlock()
	if refreshGrants != 0 {
		t.Fatal("the refresh grants outlived the revocation")
	}
	assertLatestAuditRow(t, helper, adminAuditActionOAuthClientRevoke, systemlog.ResultFailure, map[string]any{
		"reason": adminFailureReasonRevokeAuthorizationsFailed, "revokedSubjects": float64(0), "failedSubjects": float64(3),
	})
}

// Counting the grants is a courtesy. It must neither prevent the revocations nor use
// up their time.
func TestRevokeAllDoesNotDependOnTheCount(t *testing.T) {
	for _, tc := range []struct {
		name       string
		breakHydra func(*fakeHydraClients)
	}{
		{"refused", func(f *fakeHydraClients) { f.failConsentList = true }},
		{"unanswered", func(f *fakeHydraClients) {
			f.hold = func(r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/admin/oauth2/auth/sessions/consent" {
					<-r.Context().Done()
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHydraClientRevocationTimeout(t, 3*time.Second)
			hydra := newFakeHydraClients(t, confidentialBotClient)
			helper := newAdminOAuthTestHelper(t)
			seedBotGrantHolders(t, helper, hydra)
			hydra.serveGrantSubjects()
			hydra.mu.Lock()
			tc.breakHydra(hydra)
			hydra.mu.Unlock()
			app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

			status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
			if status != http.StatusOK {
				t.Fatalf("status = %d, body = %#v", status, envelope)
			}
			var resp adminOAuthClientRevokeResponse
			decodeUpdatedData(t, envelope, &resp)
			if resp.RevokedSubjects != 3 || !resp.RevocationComplete || resp.RevokedAuthorizations != 0 {
				t.Fatalf("response = %#v, want 3 subjects revoked and no count", resp)
			}
			assertConsentClients(t, hydra, map[string][]string{"kratos-1": {}, "u-2": {}, "u-3": {}, "kratos-4": {"other-1"}})
			assertLatestAuditMetadata(t, helper, adminAuditActionOAuthClientRevoke, map[string]any{"queryAuthorizationsFailed": true, "revocationComplete": true})
		})
	}
}

// A grant store that never answers, not even when its context ends, must not hold the
// request or the client's lock, nor what Hydra itself can still do.
func TestClientRevocationAnswersWhenTheGrantStoreHangs(t *testing.T) {
	setHydraClientRevocationTimeout(t, 1500*time.Millisecond)
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	seedBotGrantHolders(t, helper, hydra)
	adminURL, err := hydra.config.AdminEndpoint("")
	if err != nil {
		t.Fatal(err)
	}
	var held atomic.Bool
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	cfg := platformOAuth2.NewHydraConfig(platformOAuth2.HydraConfigOptions{
		AdminURL: adminURL,
		PurgeRefreshGrants: func(context.Context, string) error {
			<-stop
			return errors.New("fixture store stopped")
		},
		GrantSubjects: func(context.Context, string) ([]string, error) {
			<-stop
			return nil, errors.New("fixture store stopped")
		},
		LockClientGrants: func(context.Context, string, bool) (func(), error) {
			held.Store(true)
			return func() { held.Store(false) }, nil
		},
	})
	app := newHydraClientHandlerTestAppAs(helper, cfg, "super-admin-1", adminCoreModule.RoleSuperAdmin)

	status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPut, "/oauth-clients/bot-1/active", `{"active":false}`)
	if status != http.StatusOK || held.Load() {
		t.Fatalf("disable: status %d, lock held %t, body = %#v", status, held.Load(), envelope)
	}
	var disabled adminOAuthClientActiveResponse
	decodeUpdatedData(t, envelope, &disabled)
	// The refresh grants are the store's part, so the disable stays incomplete.
	if disabled.Active || disabled.RevocationComplete || disabled.RevokedSubjects != 7 || len(disabled.FailedSubjects) != 0 {
		t.Fatalf("response = %#v, want every local subject revoked, but incomplete", disabled)
	}
	assertAccessStopsBeforeSweep(t, hydra.takeRequests(), "GET /admin/clients/bot-1", "PATCH /admin/clients/bot-1")
	assertConsentClients(t, hydra, map[string][]string{"kratos-1": {}, "u-2": {}, "u-3": {}, "kratos-4": {"other-1"}})
	assertLatestAuditMetadata(t, helper, adminAuditActionOAuthClientActiveUpdate, map[string]any{"revocationComplete": false, "revokeTokensFailed": true})

	status, envelope = doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
	if status != http.StatusInternalServerError || envelope.Message != "failed to revoke refresh grants" || held.Load() {
		t.Fatalf("revoke all: status %d, lock held %t, body = %#v", status, held.Load(), envelope)
	}
}

// startUserScanAt fixes the user at which the next scan of all local users starts.
func startUserScanAt(t *testing.T, start int) {
	t.Helper()
	previous := hydraUserScanStart
	hydraUserScanStart = func(int) int { return start }
	t.Cleanup(func() { hydraUserScanStart = previous })
}

// answerOnlyRevocationsOf leaves the revocation of every other subject unanswered, so
// that a run gets no further than the subjects it takes first.
func answerOnlyRevocationsOf(hydra *fakeHydraClients, subjects []string) {
	hydra.holdRequests(func(r *http.Request) {
		if isFakeConsentRevocation(r) && !slices.Contains(subjects, r.URL.Query().Get("subject")) {
			<-r.Context().Done()
		}
	})
}

// Without the grant store a scan may be too long for one run. Each run starts at
// another user, so that several runs reach everyone.
func TestUserScanReachesEveryoneInSeveralRuns(t *testing.T) {
	setHydraClientRevocationTimeout(t, time.Second)
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	var users []string
	for i := range 60 {
		id := fmt.Sprintf("u-%02d", i)
		users = append(users, id)
		seedAdminOAuthTestUser(t, helper, id, "", userSchema.RoleUser)
		hydra.addConsent(id, "bot-1", "consent-"+id)
	}
	app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

	for _, start := range []int{45, 5, 25} { // the first run goes on from u-59 to u-00
		startUserScanAt(t, start)
		answerOnlyRevocationsOf(hydra, slices.Concat(users, users)[start:start+20])
		status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPut, "/oauth-clients/bot-1/active", `{"active":false}`)
		var resp adminOAuthClientActiveResponse
		decodeUpdatedData(t, envelope, &resp)
		if status != http.StatusOK || resp.RevocationComplete || resp.RevokedSubjects != 20 || len(resp.FailedSubjects) != 40 {
			t.Fatalf("run from user %d: status %d, revoked %d, failed %d, complete %t", start, status, resp.RevokedSubjects, len(resp.FailedSubjects), resp.RevocationComplete)
		}
	}
	for _, id := range users {
		if len(hydra.consentClients(id)) != 0 {
			t.Errorf("%s still holds its grant after three runs", id)
		}
	}
}

func TestUserScanRevokesKnownHoldersFirst(t *testing.T) {
	setHydraClientRevocationTimeout(t, 3*time.Second)
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	for i := range 40 {
		seedAdminOAuthTestUser(t, helper, fmt.Sprintf("u-%02d", i), "", userSchema.RoleUser)
	}
	holders := []string{"u-37", "u-38", "u-39"}
	for _, subject := range holders {
		hydra.addConsent(subject, "bot-1", "consent-"+subject)
	}
	startUserScanAt(t, 0)
	answerOnlyRevocationsOf(hydra, holders)
	app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

	status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %#v", status, envelope)
	}
	var resp adminOAuthClientRevokeResponse
	decodeUpdatedData(t, envelope, &resp)
	if resp.RevokedAuthorizations != 3 || resp.RevokedSubjects != 3 || len(resp.FailedSubjects) != 37 || resp.RevocationComplete {
		t.Fatalf("revoked %d authorizations and %d subjects, failed %d, complete %t", resp.RevokedAuthorizations, resp.RevokedSubjects, len(resp.FailedSubjects), resp.RevocationComplete)
	}
}

// Listing the grants of every local user takes as many requests as revoking them. On a
// large installation it would use up time without which the scan cannot finish.
func TestLargeUserScanLeavesOutTheCount(t *testing.T) {
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	users := make([]*postgresql.UserCreate, maxAuthorizationScanSubjects+1)
	for i := range users {
		id := fmt.Sprintf("u-%04d", i)
		users[i] = helper.DBManager.DB.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.com")
	}
	helper.DBManager.DB.User.CreateBulk(users...).ExecX(t.Context())
	hydra.addConsent("u-0007", "bot-1", "consent-7")
	app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

	status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %#v", status, envelope)
	}
	var resp adminOAuthClientRevokeResponse
	decodeUpdatedData(t, envelope, &resp)
	if resp.RevokedSubjects != len(users) || !resp.RevocationComplete || resp.RevokedAuthorizations != 0 {
		t.Fatalf("revoked %d subjects and %d authorizations, complete %t", resp.RevokedSubjects, resp.RevokedAuthorizations, resp.RevocationComplete)
	}
	for _, request := range hydra.takeRequests() {
		if request.Method == http.MethodGet && request.Path == "/admin/oauth2/auth/sessions/consent" {
			t.Fatalf("the consent list of %s was read", request.Query.Get("subject"))
		}
	}
	assertConsentClients(t, hydra, map[string][]string{"u-0007": {}})
	assertLatestAuditMetadata(t, helper, adminAuditActionOAuthClientRevoke, map[string]any{"queryAuthorizationsFailed": true, "revocationComplete": true})
}

// Every subject the grant store names held a grant, so revoking some of them is a
// partial success, also when none of them is in Hydra's list of a local user.
func TestRevokeAllReportsAPartOfTheHolders(t *testing.T) {
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	seedAdminOAuthTestUser(t, helper, "u-1", "", userSchema.RoleUser)
	for _, subject := range []string{"u-1", "deleted-1", "deleted-2"} {
		hydra.addConsent(subject, "bot-1", "consent-"+subject)
	}
	hydra.serveGrantSubjects()
	hydra.failRevoke("u-1")
	app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

	status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
	if status != http.StatusOK || envelope.Message != "oauth client authorizations revoked partially" {
		t.Fatalf("status = %d, body = %#v", status, envelope)
	}
	var resp adminOAuthClientRevokeResponse
	decodeUpdatedData(t, envelope, &resp)
	if resp.RevokedSubjects != 2 || !slices.Equal(resp.FailedSubjects, []string{"u-1"}) || resp.RevocationComplete || resp.RevokedAuthorizations != 0 {
		t.Fatalf("response = %#v", resp)
	}
}

// The answer names the sweep, so the audit row has to say that the access tokens of a
// client that may still be active are left as well.
func TestRevokeAllAuditsTokensLeftWhenTheSweepFailsToo(t *testing.T) {
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	seedAdminOAuthTestUser(t, helper, "u-1", "", userSchema.RoleUser)
	hydra.addConsent("u-1", "bot-1", "consent-1")
	hydra.serveGrantSubjects()
	hydra.failRevoke("u-1")
	hydra.mu.Lock()
	hydra.failTokenDelete = true
	hydra.mu.Unlock()
	app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

	status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
	if status != http.StatusInternalServerError || envelope.Message != "failed to revoke oauth authorizations" {
		t.Fatalf("status = %d, body = %#v", status, envelope)
	}
	assertLatestAuditRow(t, helper, adminAuditActionOAuthClientRevoke, systemlog.ResultFailure, map[string]any{
		"reason": adminFailureReasonRevokeAuthorizationsFailed, "revokeTokensFailed": true, "failedSubjects": float64(1),
	})
}

func TestFailedSubjectsWithoutLocalUserAreForSuperAdmins(t *testing.T) {
	revocation := hydraClientGrantRevocation{
		failed: []string{"u-1", "deleted-user"},
		users:  []*postgresql.User{{ID: "u-1", Role: userSchema.RoleUser}},
	}
	for role, want := range map[string][]string{
		adminCoreModule.RoleSuperAdmin: {"deleted-user", "u-1"},
		adminCoreModule.RoleAdmin:      {"u-1"},
	} {
		if got := revocation.failedSubjectsVisibleTo("actor", role); !slices.Equal(got, want) {
			t.Errorf("%s sees %v, want %v", role, got, want)
		}
	}
	if revocation.complete() {
		t.Error("a hidden failed subject was reported as complete")
	}
}

func TestDeleteClientDoesNotCallInvalidRevoke(t *testing.T) {
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	seedBotGrantHolders(t, helper, hydra)
	app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)

	// Default options: deleteAuthorizations and deleteTokens are both true.
	status, envelope := doAdminOAuthClientRequest(t, app, http.MethodDelete, "/oauth-clients/bot-1", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %#v", status, envelope)
	}
	var resp adminOAuthClientDeleteResponse
	decodeUpdatedData(t, envelope, &resp)
	if !resp.DeleteAuthorizations || resp.DeletedAuthorizations != 3 {
		t.Fatalf("response = %#v, want the 3 authorizations counted", resp)
	}
	requests := hydra.takeRequests()
	for _, request := range requests {
		if request.Path == "/admin/oauth2/auth/sessions/consent" && request.Method == http.MethodDelete {
			t.Fatalf("delete sent a consent revocation %v; deleting the client cascades instead", request.Query)
		}
	}
	if last := requests[len(requests)-1]; last.Method != http.MethodDelete || last.Path != "/admin/clients/bot-1" {
		t.Fatalf("requests = %v, want the client deleted last", requestLines(requests))
	}
	hydra.mu.Lock()
	_, exists := hydra.clients["bot-1"]
	hydra.mu.Unlock()
	if exists {
		t.Fatalf("client bot-1 still exists")
	}
	assertConsentClients(t, hydra, map[string][]string{"kratos-1": {}, "u-2": {}, "u-3": {}, "kratos-4": {"other-1"}})
}

func TestRevokeHydraClientGrantsPerSubjectRefusesEmptyClient(t *testing.T) {
	hydra := newFakeHydraClients(t)
	if _, err := revokeHydraClientGrantsPerSubject(t.Context(), nil, hydra.config, " ", false); err == nil {
		t.Fatalf("an empty client id must be refused: it would revoke every client of each subject")
	}
	if got := hydra.takeRequests(); len(got) != 0 {
		t.Fatalf("requests = %v, want none", requestLines(got))
	}
}

// newAdminOAuthTestHelper returns a helper backed by an in-memory database, which
// the grant listing and the audit log need.
func newAdminOAuthTestHelper(t *testing.T) *harukiAPIHelper.HarukiToolboxRouterHelpers {
	t.Helper()
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	client := enttest.Open(t, "sqlite3", "file:"+name+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = client.Close() })
	return &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: client}}
}

func seedAdminOAuthTestUser(t *testing.T, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, id, kratosIdentityID string, role userSchema.Role) {
	t.Helper()
	builder := helper.DBManager.DB.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.com").SetRole(role)
	if kratosIdentityID != "" {
		builder.SetKratosIdentityID(kratosIdentityID)
	}
	if _, err := builder.Save(t.Context()); err != nil {
		t.Fatalf("seed user %s: %v", id, err)
	}
}

// A revocation for all users deletes every refresh token of the client, whichever
// option asked for it. One for a single user leaves them alone.
func TestRevocationSaysThatRefreshTokensAreGone(t *testing.T) {
	for _, tc := range []struct {
		body, message string
		purged        bool
	}{
		{`{"revokeAuthorizations":true,"revokeTokens":false}`, "oauth client authorizations revoked", true},
		{`{"revokeAuthorizations":false,"revokeTokens":true}`, "oauth client tokens revoked", true},
		{`{"targetUserId":"u-1","revokeAuthorizations":true,"revokeTokens":false}`, "oauth client authorizations revoked", false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			hydra := newFakeHydraClients(t, confidentialBotClient)
			hydra.serveGrantSubjects()
			hydra.refreshGrants["bot-1"] = []string{"fixture"}
			helper := newAdminOAuthTestHelper(t)
			seedBotGrantHolders(t, helper, hydra)
			app := newHydraClientHandlerTestAppAs(helper, hydra.config, "super-admin-1", adminCoreModule.RoleSuperAdmin)
			status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", tc.body)
			var resp adminOAuthClientRevokeResponse
			decodeUpdatedData(t, envelope, &resp)
			if status != http.StatusOK || envelope.Message != tc.message || resp.RefreshGrantsPurged != tc.purged {
				t.Fatalf("status %d, %q, purged = %v, want %q and %v", status, envelope.Message, resp.RefreshGrantsPurged, tc.message, tc.purged)
			}
			if _, left := hydra.refreshGrants["bot-1"]; left == tc.purged {
				t.Fatalf("refresh tokens left = %v", left)
			}
			assertLatestAuditMetadata(t, helper, adminAuditActionOAuthClientRevoke, map[string]any{"refreshGrantsPurged": tc.purged})
		})
	}
}

// seedBotGrantHolders seeds three holders of a bot-1 grant and one bystander:
//   - u-1 (kratos-1): session under its Kratos identity
//   - u-2 (kratos-2): legacy session under its local user ID
//   - u-3 (no Kratos identity): session under its local user ID
//   - u-4 (kratos-4): a session for other-1 only
func seedBotGrantHolders(t *testing.T, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydra *fakeHydraClients) {
	t.Helper()
	seedAdminOAuthTestUser(t, helper, "u-1", "kratos-1", userSchema.RoleUser)
	seedAdminOAuthTestUser(t, helper, "u-2", "kratos-2", userSchema.RoleUser)
	seedAdminOAuthTestUser(t, helper, "u-3", "", userSchema.RoleUser)
	seedAdminOAuthTestUser(t, helper, "u-4", "kratos-4", userSchema.RoleUser)
	hydra.addConsent("kratos-1", "bot-1", "consent-1")
	hydra.addConsent("u-2", "bot-1", "consent-2")
	hydra.addConsent("u-3", "bot-1", "consent-3")
	hydra.addConsent("kratos-4", "other-1", "consent-4")
}

// consentRevocations returns "subject client" for every consent revocation, sorted,
// and fails the test on any revocation that is not subject+client.
func consentRevocations(t *testing.T, requests []fakeHydraRequest) []string {
	t.Helper()
	var revocations []string
	for _, request := range requests {
		if request.Method != http.MethodDelete || request.Path != "/admin/oauth2/auth/sessions/consent" {
			continue
		}
		query := request.Query
		if query.Get("subject") == "" || query.Get("client") == "" || query.Has("all") || query.Has("consent_request_id") {
			t.Fatalf("consent revocation %q is not subject+client", query.Encode())
		}
		revocations = append(revocations, query.Get("subject")+" "+query.Get("client"))
	}
	slices.Sort(revocations)
	return revocations
}

// assertAccessStopsBeforeSweep checks that the requests start with first and then the
// access-token delete, before any request about a single subject.
func assertAccessStopsBeforeSweep(t *testing.T, requests []fakeHydraRequest, first ...string) {
	t.Helper()
	want := append(first, "DELETE /admin/oauth2/tokens")
	if got := requestLines(requests); len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("requests = %v, want them to start with %v", got, want)
	}
	if clientID := requests[len(want)-1].Query.Get("client_id"); clientID != "bot-1" {
		t.Fatalf("access tokens deleted for client %q", clientID)
	}
}

func assertConsentClients(t *testing.T, hydra *fakeHydraClients, want map[string][]string) {
	t.Helper()
	for subject, clients := range want {
		if got := hydra.consentClients(subject); !slices.Equal(got, clients) {
			t.Fatalf("consent sessions of %s = %v, want %v", subject, got, clients)
		}
	}
}

func assertLatestAuditMetadata(t *testing.T, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, action string, want map[string]any) {
	t.Helper()
	result := systemlog.ResultSuccess
	if want["revocationComplete"] == false {
		result = systemlog.ResultFailure
	}
	assertLatestAuditRow(t, helper, action, result, want)
}

func assertLatestAuditRow(t *testing.T, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, action string, result systemlog.Result, want map[string]any) {
	t.Helper()
	row, err := helper.DBManager.DB.SystemLog.Query().
		Where(systemlog.ActionEQ(action)).
		Order(postgresql.Desc(systemlog.FieldID)).
		First(t.Context())
	if err != nil {
		t.Fatalf("query audit log %s: %v", action, err)
	}
	if row.Result != result {
		t.Fatalf("audit result = %s, want %s (metadata %#v)", row.Result, result, row.Metadata)
	}
	for key, value := range want {
		if !reflect.DeepEqual(row.Metadata[key], value) {
			t.Fatalf("audit metadata %s = %#v, want %#v (metadata %#v)", key, row.Metadata[key], value, row.Metadata)
		}
	}
}

func TestHydraClientWebhookListsRedactCallbackURLForOrdinaryAdmins(t *testing.T) {
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	const callback = "https://example.test/events?key=fixture"
	helper.DBManager.DB.OAuth2ClientWebhookEndpoint.Create().SetID("hook").SetClientID("bot-1").SetCallbackURL(callback).ExecX(t.Context())
	for _, role := range []string{adminCoreModule.RoleAdmin, adminCoreModule.RoleSuperAdmin} {
		app := newHydraClientHandlerTestAppAs(helper, hydra.config, "actor", role)
		app.Get("/oauth-clients/:client_id/webhooks", handleListHydraOAuthClientWebhooks(helper, hydra.config))
		status, body := doAdminOAuthClientRequest(t, app, http.MethodGet, "/oauth-clients/bot-1/webhooks", "")
		if status != http.StatusOK {
			t.Fatalf("webhook list returned %d", status)
		}
		var result adminOAuthClientWebhookListResponse
		decodeUpdatedData(t, body, &result)
		if result.Total != 1 || len(result.Items) != 1 || result.Items[0].ID != "hook" {
			t.Fatalf("unexpected webhook list for %s", role)
		}
		want := ""
		if role == adminCoreModule.RoleSuperAdmin {
			want = callback
		}
		if result.Items[0].CallbackURL != want {
			t.Errorf("unexpected callback visibility for %s", role)
		}
	}
}

func TestAdminOAuthClientUpdateRequiresReauthentication(t *testing.T) {
	hydra := newFakeHydraClients(t, confidentialBotClient)
	helper := newAdminOAuthTestHelper(t)
	seedAdminOAuthTestUser(t, helper, "actor", "identity-actor", userSchema.RoleSuperAdmin)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "actor")
		return c.Next()
	})
	RegisterAdminOAuthClientRoutes(helper, app, hydra.config, func(c fiber.Ctx) error {
		return harukiAPIHelper.ErrorForbidden(c, "recent reauthentication required")
	})
	status, body := doAdminOAuthClientRequest(t, app, http.MethodPut, "/oauth-clients/bot-1", "{}")
	if status != http.StatusForbidden || body.Message != "recent reauthentication required" {
		t.Fatalf("update status %d, message %q", status, body.Message)
	}
	if requests := hydra.takeRequests(); len(requests) != 0 {
		t.Fatalf("update without reauthentication contacted Hydra")
	}
}

func TestRevokeAllRefusesIncompleteGrantSafetyChecks(t *testing.T) {
	for _, stage := range []string{"lock", "purge"} {
		t.Run(stage, func(t *testing.T) {
			hydra := newFakeHydraClients(t, confidentialBotClient)
			helper := newAdminOAuthTestHelper(t)
			adminURL, err := hydra.config.AdminEndpoint("")
			if err != nil {
				t.Fatal(err)
			}
			cfg := platformOAuth2.NewHydraConfig(platformOAuth2.HydraConfigOptions{
				AdminURL: adminURL,
				LockClientGrants: func(context.Context, string, bool) (func(), error) {
					if stage == "lock" {
						return nil, errors.New("fixture lock failure")
					}
					return func() {}, nil
				},
				PurgeRefreshGrants: func(context.Context, string) error {
					return errors.New("fixture purge failure")
				},
			})
			app := newHydraClientHandlerTestAppAs(helper, cfg, "super-admin-1", adminCoreModule.RoleSuperAdmin)
			status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/revoke", "")
			if status != http.StatusInternalServerError || !strings.Contains(envelope.Message, map[string]string{"lock": "reserve oauth revocation", "purge": "revoke refresh grants"}[stage]) {
				t.Fatalf("revocation returned %d: %s", status, envelope.Message)
			}
			if got := requestLines(hydra.takeRequests()); !slices.Equal(got, []string{"GET /admin/clients/bot-1"}) {
				t.Fatalf("revocation requests after safety check failure: %v", got)
			}
		})
	}
}

// Without the grant store these actions cannot take back what a client has. The
// admin must read that it is a missing setting, not a failure to try again.
func TestMissingGrantStoreIsNamed(t *testing.T) {
	disabled := strings.Replace(confidentialBotClient, `"active": true`, `"active": false`, 1)
	for _, tc := range []struct{ method, path, body, client string }{
		{http.MethodPost, "/oauth-clients/bot-1/revoke", "", confidentialBotClient},
		{http.MethodPut, "/oauth-clients/bot-1/active", `{"active":true}`, disabled},
		{http.MethodPost, "/oauth-clients/bot-1/restore", "", disabled},
	} {
		hydra := newFakeHydraClients(t, tc.client)
		adminURL, err := hydra.config.AdminEndpoint("")
		if err != nil {
			t.Fatal(err)
		}
		cfg := platformOAuth2.NewHydraConfig(platformOAuth2.HydraConfigOptions{
			AdminURL:         adminURL,
			LockClientGrants: func(context.Context, string, bool) (func(), error) { return func() {}, nil },
		})
		app := newHydraClientHandlerTestAppAs(newAdminOAuthTestHelper(t), cfg, "super-admin-1", adminCoreModule.RoleSuperAdmin)
		status, envelope := doAdminOAuthClientRequest(t, app, tc.method, tc.path, tc.body)
		if status != http.StatusServiceUnavailable || envelope.Message != "oauth grant store is not configured" {
			t.Errorf("%s: %d %s", tc.path, status, envelope.Message)
		}
	}
}

func TestRestoreReservesClientBeforeReadingHydra(t *testing.T) {
	hydra := newFakeHydraClients(t, confidentialBotClient)
	adminURL, err := hydra.config.AdminEndpoint("")
	if err != nil {
		t.Fatal(err)
	}
	cfg := platformOAuth2.NewHydraConfig(platformOAuth2.HydraConfigOptions{
		AdminURL: adminURL,
		LockClientGrants: func(_ context.Context, client string, exclusive bool) (func(), error) {
			if client != "bot-1" || !exclusive {
				t.Errorf("unexpected restore reservation for %q, exclusive=%v", client, exclusive)
			}
			return nil, errors.New("fixture lock failure")
		},
	})
	app := newHydraClientHandlerTestAppAs(newAdminOAuthTestHelper(t), cfg, "super-admin-1", adminCoreModule.RoleSuperAdmin)
	status, envelope := doAdminOAuthClientRequest(t, app, http.MethodPost, "/oauth-clients/bot-1/restore", "")
	if status != http.StatusInternalServerError || envelope.Message != "failed to reserve oauth client" || len(hydra.takeRequests()) != 0 {
		t.Fatalf("restore without an exclusive lock returned %d: %s", status, envelope.Message)
	}
}

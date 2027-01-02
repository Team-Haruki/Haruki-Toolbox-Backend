package oauth2

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/idp"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"

	json "encoding/json/v2"
	"github.com/gofiber/fiber/v3"
)

const testClientWithSecret = "client_secret_basic"

func TestAFirstPartyClientIsListedAndHasASecret(t *testing.T) {
	for name, test := range map[string]struct {
		listed string
		hydra  *fakeHydraAdmin
		want   bool
		lookup bool
	}{
		"listed, with a secret":     {fakeHydraClientID, &fakeHydraAdmin{clientAuthMethod: testClientWithSecret}, true, true},
		"not listed, with a secret": {"client-b", &fakeHydraAdmin{clientAuthMethod: testClientWithSecret}, false, false},
		"listed, public":            {fakeHydraClientID, &fakeHydraAdmin{clientAuthMethod: "none"}, false, true},
		"listed, method unknown":    {fakeHydraClientID, &fakeHydraAdmin{}, false, true},
		"listed, but disabled":      {fakeHydraClientID, &fakeHydraAdmin{clientAuthMethod: testClientWithSecret, clientMetadata: inactiveClientMetadata()}, false, true},
	} {
		got, err := firstPartyClients{hydra: test.hydra.start(t), ids: []string{test.listed}}.has(t.Context(), fakeHydraClientID)
		if got != test.want || err != nil || test.hydra.called(hydraClientLookupCall) != test.lookup {
			t.Errorf("%s: %t, %v, looked up: %t", name, got, err, test.hydra.called(hydraClientLookupCall))
		}
	}
	hydra := &fakeHydraAdmin{clientStatus: http.StatusInternalServerError}
	if got, err := (firstPartyClients{hydra: hydra.start(t), ids: []string{fakeHydraClientID}}).has(t.Context(), fakeHydraClientID); got || err == nil {
		t.Errorf("without an answer of Hydra: %t, %v", got, err)
	}
}

// A third-party client with a secret is one that is not on the list.
var consentClients = map[string]struct {
	firstParty []string
	authMethod string
	ours       bool
}{
	"our own":          {[]string{"client-b", fakeHydraClientID}, testClientWithSecret, true},
	"our own, public":  {[]string{fakeHydraClientID}, "none", false},
	"a third party's":  {[]string{"client-b"}, testClientWithSecret, false},
	"nobody is listed": {nil, testClientWithSecret, false},
}

func TestTheConsentPageOnlySkipsOwnClients(t *testing.T) {
	for name, test := range consentClients {
		for query, asks := range map[string]bool{"": false, "&prompt=login": false, "&prompt=login+consent": true} {
			hydra := &fakeHydraAdmin{
				requestURL: fakeHydraBrowserURL + query, consentSubject: "kratos-1", clientAuthMethod: test.authMethod,
				consentContext: map[string]any{signInClaim: map[string]any{"session": "session-1"}},
			}
			app := newConsentAcceptTestApp(t, &harukiAPIHelper.HarukiToolboxRouterHelpers{}, hydra, test.firstParty...)
			resp := doGenericOAuth2Request(t, app, http.MethodGet, "/api/oauth2/consent?consent_challenge=cc", "")
			raw, _ := io.ReadAll(resp.Body)
			var answer struct {
				Data map[string]any `json:"updatedData"`
			}
			if err := json.Unmarshal(raw, &answer); err != nil || resp.StatusCode != fiber.StatusOK {
				t.Fatalf("%s: %d %v %s", name, resp.StatusCode, err, raw)
			}
			if want := test.ours && !asks; answer.Data["skip"] != want {
				t.Errorf("%s, %q: skip = %v, want %t", name, query, answer.Data["skip"], want)
			}
			if strings.Contains(string(raw), "session-1") || strings.Contains(string(raw), "context") {
				t.Errorf("%s: the page learns how the user signed in: %s", name, raw)
			}
		}
	}
}

func TestOnlyOwnClientsGetTheSignInClaimAndARememberedConsent(t *testing.T) {
	db := enttest.Open(t, "sqlite3", fmt.Sprintf("file:%s?mode=memory&cache=shared&_fk=1", t.Name()))
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.User.Create().SetID("u-1").SetName("User One").SetEmail("u1@example.com").Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	apiHelper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}
	facts := map[string]any{"aal": "aal2", "session": "session-1", "aal2_at": 1790000000.0, "reauth_at": 1790003600.0, "cred_changed_at": 1780000000.0}

	for _, route := range consentAcceptRoutes {
		for name, test := range consentClients {
			t.Run(route.name+"/"+name, func(t *testing.T) {
				hydra := &fakeHydraAdmin{
					requestURL: fakeHydraBrowserURL, consentSubject: "kratos-1", clientAuthMethod: test.authMethod,
					consentContext: map[string]any{signInClaim: facts},
				}
				app := newConsentAcceptTestApp(t, apiHelper, hydra, test.firstParty...)
				body := strings.Replace(route.body, "{", `{"rememberFor":60,`, 1)
				if resp := doGenericOAuth2Request(t, app, http.MethodPost, route.target, body); resp.StatusCode != fiber.StatusOK {
					t.Fatalf("status = %d", resp.StatusCode)
				}
				accept := hydra.body(hydraConsentAcceptCall)
				session := accept["session"].(map[string]any)
				claim, found := session["id_token"].(map[string]any)[signInClaim]
				if found != test.ours || found && fmt.Sprint(claim) != fmt.Sprint(facts) {
					t.Errorf("claim = %v", claim)
				}
				if _, found := session["access_token"].(map[string]any)[signInClaim]; found {
					t.Error("the claim is in the access token too")
				}
				if remember, rememberFor := accept["remember"], accept["remember_for"]; remember != test.ours || test.ours && rememberFor != 0.0 || !test.ours && rememberFor != 60.0 {
					t.Errorf("remember = %v for %v", remember, rememberFor)
				}
			})
		}
	}
}

// Without the context, for example because the login was accepted before the
// client was on the list, there is no claim rather than an empty one.
func TestNoSignInClaimWithoutItsFacts(t *testing.T) {
	hydra := &fakeHydraAdmin{consentSubject: "kratos-1"}
	request, err := getHydraConsentRequest(t.Context(), hydra.start(t), "cc")
	if err != nil || request.signIn != nil || request.Subject != "kratos-1" {
		t.Fatalf("request = %+v, %v", request, err)
	}
	session := buildHydraConsentAcceptBody(hydraConsentAcceptBodyInput{UserID: "u-1", SignIn: request.signIn})["session"].(map[string]any)
	if _, found := session["id_token"].(map[string]any)[signInClaim]; found {
		t.Error("there is a claim")
	}
}

func TestOnlyTheLoginOfAnOwnClientIsAcceptedWithSignInFacts(t *testing.T) {
	for name, test := range consentClients {
		t.Run(name, func(t *testing.T) {
			env := newLoginTransactionEnv(t, fakeHydraBrowserURL+"&prompt=login", LoginPolicy{Transactions: &LoginTransactions{FirstPartyClients: test.firstParty}})
			env.hydra.clientAuthMethod = test.authMethod
			env.load()
			env.signIn("session-1", "alice", loginPageOf(testLoginChallenge))
			env.wantAccepted("signed in", "alice", "aal1")
			context, _ := env.hydra.body(hydraLoginAcceptCall)["context"].(map[string]any)
			facts, found := context[signInClaim].(map[string]any)
			if found != test.ours {
				t.Fatalf("context = %v", context)
			}
			if !found {
				return
			}
			signIn := float64(env.sessions["session-1"].signIn.Unix())
			if facts["session"] != "session-1" || facts["aal"] != "aal1" || facts["aal2_at"] != 0.0 || facts["reauth_at"] != signIn || facts["cred_changed_at"].(float64) < signIn {
				t.Fatalf("facts = %v, signed in at %v", facts, signIn)
			}
		})
	}
	// Nothing is claimed that could not be looked up.
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{Transactions: &LoginTransactions{FirstPartyClients: []string{fakeHydraClientID}}})
	env.hydra.clientAuthMethod = testClientWithSecret
	env.signIn("session-1", "alice", "")
	env.kratosDown = "/admin/identities/"
	env.wantRefused("without Kratos", env.accept(), fiber.StatusServiceUnavailable, "login_state_unavailable")
	env.kratosDown = ""
	env.hydra.clientStatus = http.StatusInternalServerError
	env.wantRefused("without the client", env.accept(), fiber.StatusServiceUnavailable, "")
	env.hydra.clientStatus = 0
	env.wantAccepted("the next attempt", "alice", "aal1")
}

func TestSignInFacts(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Now().UTC().Truncate(time.Second)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	first := func(transaction, method string, at time.Time) idp.Login {
		return idp.Login{TransactionID: transaction, IdentityID: "alice", SessionID: "session-1", Method: method, AssuranceLevel: idp.FirstFactor, AuthenticatedAt: at}
	}
	second := func(method string, at time.Time) idp.Login {
		login := first("this", method, at)
		login.AssuranceLevel = idp.SecondFactor
		return login
	}
	began := first("", "password", ago(day))
	began.SessionID = "" // Kratos has no ID for it yet.

	for name, test := range map[string]struct {
		logins       []idp.Login
		secondFactor bool
		want         signInFacts
	}{
		"signed in before":            {[]idp.Login{began}, false, signInFacts{"aal1", "", 0, 0, ago(30 * day).Unix()}},
		"signed in for another":       {[]idp.Login{began, first("other", "password", ago(time.Hour))}, false, signInFacts{"aal1", "", 0, 0, ago(30 * day).Unix()}},
		"signed in for this request":  {[]idp.Login{began, first("this", "password", ago(time.Minute))}, false, signInFacts{"aal1", "", 0, ago(time.Minute).Unix(), ago(30 * day).Unix()}},
		"with a social account":       {[]idp.Login{began, first("this", "oidc", ago(time.Minute))}, false, signInFacts{"aal1", "", 0, 0, ago(20 * day).Unix()}},
		"both factors":                {[]idp.Login{first("this", "password", ago(time.Hour)), second("totp", ago(time.Minute))}, true, signInFacts{"aal2", "", ago(time.Minute).Unix(), ago(time.Hour).Unix(), ago(10 * day).Unix()}},
		"a second factor before that": {[]idp.Login{first("this", "password", ago(time.Hour)), second("totp", ago(day)), second("webauthn", ago(2*day))}, false, signInFacts{"aal1", "", ago(day).Unix(), ago(time.Hour).Unix(), ago(10 * day).Unix()}},
		// The new passkey stays visible after another sign-in for the request.
		"a new passkey, then another": {[]idp.Login{first("this", "passkey", ago(time.Hour)), first("this", "oidc", ago(time.Minute))}, false, signInFacts{"aal1", "", 0, ago(time.Hour).Unix(), ago(2 * time.Hour).Unix()}},
		// What is not known counts as new.
		"a removed credential":    {[]idp.Login{first("this", "password", ago(time.Hour)), second("lookup_secret", ago(time.Minute))}, true, signInFacts{"aal2", "", ago(time.Minute).Unix(), ago(time.Hour).Unix(), now.Unix()}},
		"no sign-in was reported": {nil, false, signInFacts{"aal1", "", 0, 0, now.Unix()}},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
			env.pages.now = func() time.Time { return now }
			env.credentials = map[string]time.Time{"password": ago(30 * day), "oidc": ago(20 * day), "totp": ago(10 * day), "webauthn": ago(time.Minute), "passkey": ago(2 * time.Hour)}
			for _, login := range test.logins {
				if err := env.store.RecordLogin(t.Context(), login); err != nil {
					t.Fatal(err)
				}
			}
			test.want.SessionID = "session-1"
			got, err := env.pages.signInFacts(t.Context(), "this", harukiAPIHelper.KratosSession{ID: "session-1", IdentityID: "alice", IssuedAt: ago(day)}, test.secondFactor)
			if err != nil || *got != test.want {
				t.Errorf("facts = %+v, %v, want %+v", got, err, test.want)
			}
		})
	}
}

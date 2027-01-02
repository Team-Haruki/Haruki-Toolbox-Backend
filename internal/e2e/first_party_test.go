//go:build identity_e2e

package e2e

import (
	"net/http"
	"testing"
	"time"
)

// signInClaim is what an ID token tells our own applications about the sign-in.
type signInClaim struct {
	AssuranceLevel       string `json:"aal"`
	SessionID            string `json:"session"`
	SecondFactorAt       int64  `json:"aal2_at"`
	ReauthenticatedAt    int64  `json:"reauth_at"`
	CredentialsChangedAt int64  `json:"cred_changed_at"`
}

// newFirstPartyApplication registers the client that the configuration lists, with a secret.
func newFirstPartyApplication(t *testing.T) *application {
	t.Helper()
	return registerListedApplication(t, 0, "client_secret_post")
}

func registerListedApplication(t *testing.T, listed int, authMethod string) *application {
	t.Helper()
	needLoginTransactions(t)
	id := stack.firstPartyClients[listed]
	req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, stack.hydraAdmin+"/admin/clients/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := direct.Do(req) // the one of the test before
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return registerApplication(t, id, authMethod)
}

// kratosSession returns the ID of the browser's session, "" when there is none.
func (b *browser) kratosSession() string {
	b.t.Helper()
	var session struct {
		ID string `json:"id"`
	}
	if status := b.fetch(http.MethodGet, stack.auth+"/sessions/whoami", nil, nil, &session); status != http.StatusOK {
		return ""
	}
	return session.ID
}

// TestFirstPartyApplication: nobody is asked for consent, and the ID token tells when and how
// the user signed in.
func TestFirstPartyApplication(t *testing.T) {
	app := newFirstPartyApplication(t)
	registered := time.Now().Unix()
	b, user := newUser(t, "First-party user")
	b.signOut() // a registration is no sign-in
	if status, _ := b.signIn(user, ""); status != http.StatusOK {
		t.Fatalf("sign-in: %d", status)
	}
	b.setUpTOTP(user)
	setUp := time.Now().Unix()
	time.Sleep(2 * time.Second) // so that the times below are told apart

	// login runs an authorization request up to its token.
	login := func(what string, steps func(challenge string), parameters ...string) *signInClaim {
		t.Helper()
		authorization := app.newAuthorization()
		challenge, _ := b.openLogin(authorization, parameters...)
		if steps != nil {
			steps(challenge)
		}
		status, answer := b.acceptLogin(challenge)
		if status != http.StatusOK || answer.Code != "" {
			t.Fatalf("%s: %d %+v", what, status, answer)
		}
		consentChallenge := b.openPage(answer.RedirectTo, "/oauth2/consent", "consent_challenge")
		if !b.consentRequest(consentChallenge).Skip {
			t.Errorf("%s: the user is asked for consent", what)
		}
		if status := b.call(http.MethodPost, "/api/oauth2/consent/accept", map[string]any{"consentChallenge": consentChallenge}, &answer); status != http.StatusOK {
			t.Fatalf("%s: consent: %d", what, status)
		}
		token := authorization.redeem(b.open(answer.RedirectTo))
		claim := app.idTokenClaims(token, authorization.nonce).SignIn
		if claim == nil || claim.SessionID == "" || claim.SessionID != b.kratosSession() {
			t.Fatalf("%s: claim = %+v, want the session %q", what, claim, b.kratosSession())
		}
		refreshed, err := app.refresh(token)
		if err != nil {
			t.Fatal(err)
		}
		if again := app.idTokenClaims(refreshed, authorization.nonce).SignIn; again == nil || *again != *claim {
			t.Errorf("%s: after a refresh %+v, want %+v", what, again, claim)
		}
		return claim
	}

	claim := login("signed in before", nil)
	if claim.AssuranceLevel != "aal1" || claim.SecondFactorAt != 0 || claim.ReauthenticatedAt != 0 || claim.CredentialsChangedAt < registered-1 || claim.CredentialsChangedAt > setUp {
		t.Errorf("signed in before: %+v, registered between %d and %d", claim, registered, setUp)
	}
	password := claim.CredentialsChangedAt

	asked := time.Now().Unix()
	claim = login("the password for the request", func(challenge string) {
		b.enterPassword(b.wantStep("prompt=login", challenge, "reauthenticate"), user)
	}, "prompt", "login")
	if claim.AssuranceLevel != "aal1" || claim.SecondFactorAt != 0 || claim.ReauthenticatedAt < asked || claim.CredentialsChangedAt != password {
		t.Errorf("the password for the request: %+v, asked at %d, password of %d", claim, asked, password)
	}

	claim = login("both factors for the request", func(challenge string) {
		b.enterPassword(b.wantStep("prompt=login", challenge, "reauthenticate"), user)
		form := b.wantStep("acr_values=aal2", challenge, "second_factor")
		if status, _ := b.submit(form, map[string]any{"method": "totp", "totp_code": totpCode(t, user.totpSecret)}); status != http.StatusOK {
			t.Fatalf("second factor: %d", status)
		}
	}, "prompt", "login", "acr_values", "aal2")
	if claim.AssuranceLevel != "aal2" || claim.SecondFactorAt < asked || claim.ReauthenticatedAt < asked || claim.CredentialsChangedAt < password || claim.CredentialsChangedAt > setUp {
		t.Errorf("both factors for the request: %+v, asked at %d, set up by %d", claim, asked, setUp)
	}

	// An application may still want its user to be asked.
	challenge, _ := b.openLogin(app.newAuthorization(), "prompt", "consent")
	_, answer := b.acceptLogin(challenge)
	if b.consentRequest(b.openPage(answer.RedirectTo, "/oauth2/consent", "consent_challenge")).Skip {
		t.Error("prompt=consent: the user is not asked")
	}

	if stack.rememberLogin { // or Hydra has nothing to answer prompt=none from
		// The consent is remembered too: otherwise this would end with consent_required.
		if claim := login("prompt=none", nil, "prompt", "none"); claim.ReauthenticatedAt != 0 {
			t.Errorf("prompt=none: %+v", claim)
		}
	}
}

// TestThirdPartyApplication: neither a secret nor a place on the list is enough alone.
func TestThirdPartyApplication(t *testing.T) {
	needLoginTransactions(t)
	b, _ := newUser(t, "Third-party user")
	for name, app := range map[string]*application{
		"not listed":               newApplication(t),
		"not listed, with secret":  registerApplication(t, "", "client_secret_post"),
		"listed, without a secret": registerListedApplication(t, 1, "none"),
	} {
		for _, what := range []string{"the first time", "the second time"} {
			authorization := app.newAuthorization()
			challenge, _ := b.openLogin(authorization)
			_, answer := b.acceptLogin(challenge)
			consentChallenge := b.openPage(answer.RedirectTo, "/oauth2/consent", "consent_challenge")
			if b.consentRequest(consentChallenge).Skip {
				t.Errorf("%s: the user is not asked %s", name, what)
			}
			if status := b.call(http.MethodPost, "/api/oauth2/consent/accept", map[string]any{"consentChallenge": consentChallenge}, &answer); status != http.StatusOK {
				t.Fatalf("%s: consent: %d", name, status)
			}
			token := authorization.redeem(b.open(answer.RedirectTo))
			if claim := app.idTokenClaims(token, authorization.nonce).SignIn; claim != nil {
				t.Errorf("%s: the application learns how the user signed in %s: %+v", name, what, claim)
			}
		}
	}
}

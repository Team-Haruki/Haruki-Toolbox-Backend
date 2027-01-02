package oauth2

import (
	"context"
	"slices"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/idp"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// First-party clients are our own applications. Nobody has to allow them to see
// an account that is ours as well, and they are told how its user signed in.
// The device flow knows no such clients: there the user always decides.

// firstPartyClients are the clients that the configuration marks as our own. The
// zero value is none.
type firstPartyClients struct {
	hydra *harukiOAuth2.HydraConfig
	ids   []string
}

func newFirstPartyClients(hydraConfig *harukiOAuth2.HydraConfig, policy LoginPolicy) firstPartyClients {
	if policy.Transactions == nil {
		return firstPartyClients{}
	}
	return firstPartyClients{hydra: hydraConfig, ids: policy.Transactions.FirstPartyClients}
}

// has tells whether a client is one of them. The ID alone does not prove it:
// without a secret, any application can say that it is that client.
func (f firstPartyClients) has(ctx context.Context, clientID string) (bool, error) {
	if !slices.Contains(f.ids, clientID) {
		return false, nil
	}
	client, err := GetHydraOAuthClient(ctx, f.hydra, clientID)
	if err != nil {
		harukiLogger.Errorf("OAuth2 first-party client check failed: client=%s err=%v", clientID, err)
		return false, fiber.NewError(fiber.StatusServiceUnavailable, "oauth2 client validation unavailable")
	}
	if HydraClientTypeFromAuthMethod(client.TokenEndpointAuthMethod) != oauthClientTypeConfidential {
		harukiLogger.Warnf("OAuth2 client %s is in oauth2.first_party_clients but has no secret, so it is treated as any other", clientID)
		return false, nil
	}
	return HydraOAuthClientActive(client), nil
}

// signInClaim is the ID token claim, and the key in the context of a login,
// that holds a signInFacts.
const signInClaim = "seiunx_auth"

// signInFacts is what a first-party client learns about the sign-in: enough to
// decide whether it was strong, recent and made with a credential that has been
// there for a while. Times are Unix seconds.
type signInFacts struct {
	// AssuranceLevel is aal2 only while the second factor counts, as in acr.
	AssuranceLevel string `json:"aal"`
	// SessionID is the account session, which several logins can come from.
	SessionID string `json:"session"`
	// SecondFactorAt is when a second factor was last used to sign in; 0: never.
	SecondFactorAt int64 `json:"aal2_at"`
	// ReauthenticatedAt is when the user presented a password, a passkey or a
	// security key for this very request; 0: did not.
	ReauthenticatedAt int64 `json:"reauth_at"`
	// CredentialsChangedAt is when one of the credentials that were used, the
	// second factor included, was last added or changed. It is the time of this
	// login when that is not known, so that it never looks older than it is.
	CredentialsChangedAt int64 `json:"cred_changed_at"`
}

// signInFacts collects them for a login that is about to be accepted.
func (l *loginTransactions) signInFacts(ctx context.Context, transactionID string, session harukiAPIHelper.KratosSession, secondFactor bool) (*signInFacts, error) {
	logins, err := l.store.Logins(ctx, loginSession(session))
	if err != nil {
		return nil, err
	}
	changes, err := l.sessions.KratosCredentialChanges(ctx, session.IdentityID)
	if err != nil {
		return nil, err
	}
	facts := &signInFacts{AssuranceLevel: assuranceLevel(secondFactor), SessionID: session.ID}

	// Every sign-in for this request counts, not only the last one: a credential
	// that was just added must not hide behind another one.
	var used []string
	latest, forRequest := "", false
	for _, login := range logins { // the latest first
		at := login.AuthenticatedAt.Unix()
		switch {
		case login.AssuranceLevel == idp.SecondFactor:
			if facts.SecondFactorAt == 0 {
				facts.SecondFactorAt, used = at, append(used, login.Method)
			}
		case login.TransactionID == transactionID:
			forRequest, used = true, append(used, login.Method)
			if facts.ReauthenticatedAt == 0 && slices.Contains([]string{"password", "passkey", "webauthn"}, login.Method) {
				facts.ReauthenticatedAt = at
			}
		case latest == "":
			latest = login.Method
		}
	}
	if !forRequest {
		used = append(used, latest)
	}
	for _, method := range used {
		changed, known := changes[method]
		if !known {
			changed = l.now()
		}
		facts.CredentialsChangedAt = max(facts.CredentialsChangedAt, changed.Unix())
	}
	return facts, nil
}

// loginSession is the form in which the store knows a Kratos session.
func loginSession(session harukiAPIHelper.KratosSession) idp.Session {
	return idp.Session{
		Account:  idp.Account{IdentityID: session.IdentityID, SessionID: session.ID},
		IssuedAt: session.IssuedAt,
	}
}

func assuranceLevel(secondFactor bool) string {
	if secondFactor {
		return idp.SecondFactor
	}
	return idp.FirstFactor
}

package oauth2

import (
	"testing"

	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
)

func TestBuildHydraOIDCIDTokenClaimsHonorsGrantedScopes(t *testing.T) {
	testCases := []struct {
		name              string
		scopes            []string
		emailVerified     bool
		wantName          bool
		wantEmail         bool
		wantEmailVerified bool
	}{
		{name: "openid only", scopes: []string{harukiOAuth2.ScopeOpenID}},
		{name: "profile", scopes: []string{harukiOAuth2.ScopeOpenID, harukiOAuth2.ScopeProfile}, wantName: true},
		{name: "unverified email", scopes: []string{harukiOAuth2.ScopeOpenID, harukiOAuth2.ScopeEmail}, wantEmail: true},
		{name: "verified email", scopes: []string{harukiOAuth2.ScopeOpenID, harukiOAuth2.ScopeEmail}, emailVerified: true, wantEmail: true, wantEmailVerified: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			claims := buildHydraOIDCIDTokenClaims(" user-1 ", "Haruki", "user@example.com", testCase.emailVerified, testCase.scopes)
			if claims["uid"] != "user-1" {
				t.Fatalf("uid = %#v, want %q", claims["uid"], "user-1")
			}
			_, hasName := claims["name"]
			if hasName != testCase.wantName {
				t.Fatalf("name presence = %v, want %v", hasName, testCase.wantName)
			}
			_, hasEmail := claims["email"]
			if hasEmail != testCase.wantEmail {
				t.Fatalf("email presence = %v, want %v", hasEmail, testCase.wantEmail)
			}
			verified, hasEmailVerified := claims["email_verified"].(bool)
			if hasEmailVerified != testCase.wantEmail {
				t.Fatalf("email_verified presence = %v, want %v", hasEmailVerified, testCase.wantEmail)
			}
			if hasEmailVerified && verified != testCase.wantEmailVerified {
				t.Fatalf("email_verified = %v, want %v", verified, testCase.wantEmailVerified)
			}
		})
	}
}

func TestBuildHydraOIDCIDTokenClaimsOmitsBlankEmail(t *testing.T) {
	for _, email := range []string{" ", platformIdentity.UnconfirmedEmail("user-1")} {
		claims := buildHydraOIDCIDTokenClaims("user-1", "Haruki", email, true, []string{
			harukiOAuth2.ScopeOpenID,
			harukiOAuth2.ScopeEmail,
		})
		if _, exists := claims["email"]; exists {
			t.Fatalf("email %q must not be exposed", email)
		}
		if _, exists := claims["email_verified"]; exists {
			t.Fatalf("email_verified must not be exposed without email")
		}
	}
}

func TestPairwiseConsentOmitsStableIDFromIDToken(t *testing.T) {
	body := buildHydraConsentAcceptBody(hydraConsentAcceptBodyInput{
		UserID: "id-fixture", SubjectType: "pairwise", GrantScope: []string{"openid"},
	})
	session := body["session"].(map[string]any)
	if _, exists := session["id_token"].(map[string]any)["uid"]; exists {
		t.Fatal("pairwise consent exposed a global ID")
	}
	if session["access_token"].(map[string]any)["uid"] != "id-fixture" {
		t.Fatal("Toolbox access-token attribution changed")
	}
}

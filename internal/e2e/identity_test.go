//go:build identity_e2e

package e2e

import (
	"net/http"
	"strings"
	"testing"
)

func TestPasswordSignIn(t *testing.T) {
	b := newBrowser(t)
	user := b.register("Password user")
	if status, _ := b.whoAmI(nil); status != http.StatusUnauthorized {
		t.Fatalf("before the address is verified: %d", status)
	}
	b.verifyAddress(user)

	b.signOut()
	if status, _ := b.whoAmI(nil); status != http.StatusUnauthorized {
		t.Fatalf("after the sign-out: %d", status)
	}
	wrong := *user
	wrong.password += "x"
	if status, _ := b.signIn(&wrong, ""); status != http.StatusBadRequest {
		t.Errorf("sign-in with a wrong password: %d", status)
	}
	if status, _ := b.whoAmI(nil); status != http.StatusUnauthorized {
		t.Fatalf("after a wrong password: %d", status)
	}
	if status, _ := b.signIn(user, ""); status != http.StatusOK {
		t.Fatalf("sign-in: %d", status)
	}
	if status, userID := b.whoAmI(nil); status != http.StatusOK || userID != user.userID {
		t.Errorf("after the sign-in: %d, user %q, want %q", status, userID, user.userID)
	}
}

// TestForgedIdentity sends the headers Oathkeeper vouches for a session with.
func TestForgedIdentity(t *testing.T) {
	_, victim := newUser(t, "Victim")
	forged := http.Header{}
	for name, value := range map[string]string{
		"X-Auth-Proxy-Secret":      "a-guess-of-the-shared-secret",
		"X-Auth-Proxy-Session-Id":  "00000000-0000-0000-0000-000000000000",
		"X-Auth-Proxy-Session-Aal": "aal2",
		"X-Kratos-Identity-Id":     victim.identityID,
		"X-User-Id":                victim.userID,
		"X-User-Email":             victim.email,
		"X-User-Email-Verified":    "true",
	} {
		forged.Set(name, value)
	}

	nobody := newBrowser(t)
	for name, header := range map[string]http.Header{"no headers": nil, "forged headers": forged} {
		if status, userID := nobody.whoAmI(header); status != http.StatusUnauthorized || userID != "" {
			t.Errorf("without a session, %s: %d, user %q", name, status, userID)
		}
	}
	// The same past Oathkeeper, on the port only the private network reaches.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, stack.backend+"/api/user/me", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = forged
	resp, err := direct.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("forged headers sent to the backend itself: %d", resp.StatusCode)
	}

	b, user := newUser(t, "Attacker")
	if status, userID := b.whoAmI(forged); status != http.StatusOK || userID != user.userID {
		t.Errorf("forged headers next to a session: %d, user %q, want %q", status, userID, user.userID)
	}
}

// TestAddressVerification reaches the routes for an address before its user has an account.
// The backend has no mail server and no human check here, so the code itself still comes
// from Kratos.
func TestAddressVerification(t *testing.T) {
	ask := func(b *browser, action string, header http.Header) (status int, message string, verified bool) {
		var answer struct {
			Message     string `json:"message"`
			UpdatedData struct {
				EmailInfo struct {
					Verified bool `json:"verified"`
				} `json:"emailInfo"`
			} `json:"updatedData"`
		}
		status = b.fetch(http.MethodPost, stack.api+"/api/user/me/email-verification/"+action, header,
			map[string]any{"code": "00000000", "challengeToken": ""}, &answer)
		return status, answer.Message, answer.UpdatedData.EmailInfo.Verified
	}
	b, nobody := newBrowser(t), newBrowser(t)
	user := b.register("Unverified user")
	forged := http.Header{"X-Kratos-Identity-Id": {user.identityID}, "X-Auth-Proxy-Secret": {"a-guess-of-the-shared-secret"}}
	for _, action := range []string{"send", "verify"} {
		if status, _, _ := ask(nobody, action, forged); status != http.StatusUnauthorized {
			t.Errorf("%s without a session: %d", action, status)
		}
	}
	if status, message, _ := ask(b, "verify", nil); status != http.StatusBadRequest || message != "verification code expired or not found" {
		t.Errorf("a code without a mail: %d %s", status, message)
	}
	if status, message, _ := ask(b, "send", nil); status != http.StatusServiceUnavailable || message != "captcha service unavailable" {
		t.Errorf("a mail without the human check: %d %s", status, message)
	}
	b.verifyAddress(user)
	if status, message, verified := ask(b, "verify", nil); status != http.StatusOK || !verified {
		t.Errorf("a verified address: %d %s", status, message)
	}
}

func TestSecondFactor(t *testing.T) {
	b, user := newUser(t, "TOTP user")
	settings := b.form("settings/browser")
	for _, node := range settings.UI.Nodes {
		if node.Attributes.ID == "totp_secret_key" {
			user.totpSecret = node.Attributes.Text.Text
		}
	}
	if status, _ := b.submit(settings, map[string]any{"method": "totp", "totp_code": totpCode(t, user.totpSecret)}); status != http.StatusOK {
		t.Fatalf("setting up the second factor: %d", status)
	}

	elsewhere := newBrowser(t)
	status, answer := elsewhere.signIn(user, "")
	if status != http.StatusUnprocessableEntity || !strings.HasSuffix(answer.RedirectTo, "/self-service/login/browser?aal=aal2") {
		t.Fatalf("the password does not lead to the second factor: %d %q", status, answer.RedirectTo)
	}
	if status, _ := elsewhere.whoAmI(nil); status != http.StatusUnauthorized {
		t.Fatalf("with the password alone: %d", status)
	}
	if status := elsewhere.enterTOTP(user); status != http.StatusOK {
		t.Fatalf("second factor: %d", status)
	}
	if status, userID := elsewhere.whoAmI(nil); status != http.StatusOK || userID != user.userID {
		t.Errorf("with both factors: %d, user %q, want %q", status, userID, user.userID)
	}
}

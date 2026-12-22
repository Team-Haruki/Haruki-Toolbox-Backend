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
	resp, err := http.DefaultClient.Do(req)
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

//go:build kratos_live

package userpasswordreset

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

const noKratosVerification = "SELFSERVICE_FLOWS_VERIFICATION_ENABLED=false"

// liveProvider is an OpenID Connect provider that signs everybody in as person.
type liveProvider struct {
	*httptest.Server
	key    *rsa.PrivateKey
	nonce  string
	person map[string]any
}

func newLiveProvider(t *testing.T) *liveProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	provider := &liveProvider{key: key}
	provider.Server = httptest.NewServer(provider)
	t.Cleanup(provider.Close)
	return provider
}

func (p *liveProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	encode := base64.RawURLEncoding.EncodeToString
	var answer any
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		answer = map[string]any{"issuer": p.URL, "authorization_endpoint": p.URL + "/auth", "token_endpoint": p.URL + "/token", "jwks_uri": p.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}}
	case "/keys":
		exponent := binary.BigEndian.AppendUint32(nil, uint32(p.key.E))[1:]
		answer = map[string]any{"keys": []any{map[string]string{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "live", "n": encode(p.key.N.Bytes()), "e": encode(exponent)}}}
	case "/token":
		claims := map[string]any{"iss": p.URL, "aud": "live-client", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "nonce": p.nonce}
		for name, value := range p.person {
			claims[name] = value
		}
		body, _ := json.Marshal(claims)
		token := encode([]byte(`{"alg":"RS256","kid":"live"}`)) + "." + encode(body)
		digest := sha256.Sum256([]byte(token))
		signature, _ := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, digest[:])
		answer = map[string]any{"access_token": "live", "token_type": "Bearer", "expires_in": 3600, "id_token": token + "." + encode(signature)}
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, answer)
}

// at makes Kratos use this provider with the index in its list.
func (p *liveProvider) at(index, id, mapper string) []string {
	provider := "SELFSERVICE_METHODS_OIDC_CONFIG_PROVIDERS_" + index + "_"
	return []string{provider + "ID=" + id, provider + "PROVIDER=generic", provider + "ISSUER_URL=" + p.URL, provider + "CLIENT_ID=live-client",
		provider + "CLIENT_SECRET=live-secret", provider + "MAPPER_URL=base64://" + base64.StdEncoding.EncodeToString([]byte(mapper))}
}

// registration is a page that registers an account in one of the ways there are.
type registration struct {
	name     string
	register func(b *liveBrowser, email string) (location string)
	// verified is what the provider says, and the mapper passes on to Kratos.
	verified bool
}

// markingMapper passes on that the provider has verified the address. The
// mappers of the project do not: every new address is verified by mail.
const markingMapper = `local claims = std.extVar('claims');
{identity: {traits: {email: claims.email}, verified_addresses: [{via: 'email', value: claims.email}]}}`

func (p *liveProvider) registrations() []registration {
	social := func(name string, verified bool) registration {
		return registration{name, func(b *liveBrowser, email string) string { return b.social(p, name, email) }, verified}
	}
	return []registration{
		{"password", func(b *liveBrowser, email string) string {
			return b.send(b.page("registration/browser"), url.Values{"method": {"password"}, "password": {livePassword}, "traits.email": {email}})
		}, false},
		{"passkey", func(b *liveBrowser, email string) string {
			page := b.open(b.send(b.page("registration/browser"), url.Values{"method": {"profile"}, "traits.email": {email}}))
			_, answer := b.newLiveKey(page.node("passkey_create_data"))
			return b.send(page, url.Values{"method": {"passkey"}, "passkey_register": {answer}, "traits.email": {email}})
		}, false},
		social("google", false),
		social("like-apple", false),
		social("marking", true),
	}
}

// variables add the provider to those in docker-compose.yml, once for each mapper.
func (p *liveProvider) variables(t *testing.T) (variables []string) {
	t.Helper()
	mapper := func(name string) string {
		source, err := os.ReadFile("../../../external/kratos/oidc." + name + ".jsonnet")
		if err != nil {
			t.Fatal(err)
		}
		return string(source)
	}
	return slices.Concat(p.at("0", "google", mapper("google")), p.at("2", "like-apple", mapper("apple")), p.at("3", "marking", markingMapper))
}

func newLiveAddress() string { return "live-" + uuid.NewString() + "@example.com" }

// social registers with a provider that has verified the address.
func (b *liveBrowser) social(provider *liveProvider, name, email string) (location string) {
	b.Helper()
	provider.person = map[string]any{"sub": uuid.NewString(), "email": email, "email_verified": true, "name": "live"}
	next, err := url.Parse(b.send(b.page("registration/browser"), url.Values{"method": {"oidc"}, "provider": {name}}))
	if err != nil || !strings.HasPrefix(next.String(), provider.URL+"/auth?") {
		b.Fatalf("sent to %s (%v), want the provider", next, err)
	}
	provider.nonce = next.Query().Get("nonce")
	status, location, body := b.request(http.MethodGet, b.public+"/self-service/methods/oidc/callback/"+name+"?code=live&state="+url.QueryEscape(next.Query().Get("state")), nil, "text/html")
	if status != http.StatusSeeOther {
		b.Fatalf("callback = %d %s", status, body)
	}
	return location
}

// signedInAs is the account of the browser.
func (b *liveBrowser) signedInAs(email string) liveAccount {
	b.Helper()
	status, _, body := b.request(http.MethodGet, b.public+"/sessions/whoami", nil, "application/json")
	var session struct {
		Identity struct {
			ID string `json:"id"`
		} `json:"identity"`
	}
	if err := json.Unmarshal([]byte(body), &session); err != nil || status != http.StatusOK {
		b.Fatalf("whoami = %d %s", status, body)
	}
	return liveAccount{id: session.Identity.ID, email: email}
}

func (l *recoveryLive) wantAddress(what string, account liveAccount, verified bool, status string, mails int) {
	l.Helper()
	var sent int
	if err := l.db.QueryRow("SELECT count(*) FROM courier_messages WHERE recipient = $1", account.email).Scan(&sent); err != nil {
		l.Fatal(err)
	}
	if gotVerified, gotStatus := l.verified(account); gotVerified != verified || gotStatus != status || sent != mails {
		l.Errorf("%s: verified %v, %s, %d mails of Kratos; want %v, %s, %d", what, gotVerified, gotStatus, sent, verified, status, mails)
	}
}

// What the backend relies on when Kratos no longer verifies addresses itself:
// Kratos keeps them, with their state, and sends nothing about them.
func TestKratosWithoutItsVerificationLive(t *testing.T) {
	live, provider := newRecoveryLive(t), newLiveProvider(t)
	providers := provider.variables(t)
	register := func(name, page, status string, mails int) {
		live.run(name, func(l *recoveryLive) {
			for _, way := range provider.registrations() {
				browser, email := l.browser(), newLiveAddress()
				location := way.register(browser, email)
				account := browser.signedInAs(email)
				if way.verified {
					l.wantAddress(way.name, account, true, "completed", 0)
					continue
				}
				if !strings.HasPrefix(location, page) {
					l.Errorf("%s: sent to %s, want %s", way.name, location, page)
				}
				l.wantAddress(way.name, account, false, status, mails)
			}
		})
	}
	live.restart(providers...)
	register("registration with it", "https://toolbox.example.com/user/verification?flow=", "sent", 1)

	// openPage is one of Kratos on which somebody is to enter a code.
	openPage := func(account liveAccount) (*liveBrowser, liveFlow) {
		browser := live.signedInBrowser(account)
		return browser, browser.open(browser.send(browser.page("verification/browser"), url.Values{"email": {account.email}}))
	}
	verified, waiting, late := live.account(true), live.account(false), live.account(false)
	browser, flow := openPage(waiting)
	lateBrowser, lateFlow := openPage(late)

	live.restart(append(providers, noKratosVerification)...)
	live.run("accounts from before", func(l *recoveryLive) {
		browser.recoveryLive, lateBrowser.recoveryLive = l, l
		l.wantAddress("verified", verified, true, "completed", 0)
		l.wantAddress("waiting for a code", late, false, "sent", 1)
		for _, path := range []string{"browser", "api", "flows?id=" + lateFlow.ID} {
			if status, _, body := lateBrowser.request(http.MethodGet, l.public+"/self-service/verification/"+path, nil, "application/json"); status != http.StatusBadRequest || !strings.Contains(body, "disabled") {
				l.Errorf("%s = %d %s, want none", path, status, body)
			}
		}

		// The pages that are open already go on, so the switch is only complete
		// without their flows. The docs tell the operator to delete them.
		browser.send(flow, url.Values{"code": {l.kratosCode(waiting)}})
		l.wantAddress("a code on an open page", waiting, true, "completed", 1)
		lateBrowser.send(lateFlow, url.Values{"email": {late.email}})
		l.wantAddress("another mail from an open page", late, false, "sent", 2)
		if _, err := l.db.Exec("DELETE FROM selfservice_verification_flows"); err != nil {
			l.Fatal(err)
		}
		for name, value := range map[string]string{"code": l.kratosCode(late), "email": late.email} {
			if location := lateBrowser.send(lateFlow, url.Values{name: {value}}); !strings.HasPrefix(location, "https://toolbox.example.com/user/error?") {
				l.Errorf("%s on an open page: sent to %s", name, location)
			}
		}
		l.wantAddress("without the flows", late, false, "sent", 2)
	})
	register("registration without it", "https://toolbox.example.com/", "pending", 0)
	live.run("another address", func(l *recoveryLive) {
		browser, former := l.signedInBrowser(verified), verified
		verified.email = newLiveAddress()
		browser.change(url.Values{"method": {"profile"}, "traits.email": {verified.email}})
		l.wantAddress("another address", verified, false, "pending", 0)
		browser.change(url.Values{"method": {"profile"}, "traits.email": {verified.email}, "traits.name": {"another name"}})
		l.wantAddress("another name", verified, false, "pending", 0)
		verified = former
		browser.change(url.Values{"method": {"profile"}, "traits.email": {verified.email}})
		l.wantAddress("the former address", verified, false, "pending", 0)

		var flows int
		if err := l.db.QueryRow("SELECT count(*) FROM selfservice_verification_flows").Scan(&flows); err != nil || flows != 0 {
			l.Errorf("%d new flows (%v), want none", flows, err)
		}
	})

	live.restart(providers...)
	live.run("with it again", func(l *recoveryLive) {
		browser, flow := openPage(late)
		browser.send(flow, url.Values{"code": {l.kratosCode(late)}})
		l.wantAddress("a code of Kratos", late, true, "completed", 3)
		// It makes up for the mail that it did not send, with the next change.
		l.signedInBrowser(verified).change(url.Values{"method": {"profile"}, "traits.email": {verified.email}, "traits.name": {"a name"}})
		l.wantAddress("a name", verified, false, "sent", 1)
	})
}

// addressApp has the routes of the page that verifies an address, and one that
// only accounts of the Toolbox may use.
func (l *recoveryLive) addressApp() *fiber.App {
	app, sessions := fiber.New(), l.backend.service.api.SessionHandler
	app.Post("/send", sessions.VerifySessionIdentity, handleSendAddressCode(l.backend.service, harukiCloudflare.NewClient(harukiCloudflare.Config{Bypass: true})))
	app.Post("/verify", sessions.VerifySessionIdentity, handleVerifyAddress(l.backend.service))
	app.Get("/me", sessions.VerifySessionToken, func(c fiber.Ctx) error { return c.SendString(c.Locals("userID").(string)) })
	return app
}

// ask sends a request to the backend with the cookies of the browser.
func (b *liveBrowser) ask(app *fiber.App, method, path, body string, want int) (answer string) {
	b.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", b.origin)
	for name, value := range b.cookies {
		req.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
	if err != nil {
		b.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		b.Fatalf("%s %s = %d %s, want %d", path, body, resp.StatusCode, raw, want)
	}
	return string(raw)
}

func (b *liveBrowser) wantCode(app *fiber.App, address string) (body string) {
	b.Helper()
	b.ask(app, http.MethodPost, "/send", `{"challengeToken":"x"}`, http.StatusOK)
	return fmt.Sprintf(`{"code":%q}`, b.backend.addressCode(address))
}

// The backend verifies addresses with and without the verification of Kratos.
func TestAddressVerificationLive(t *testing.T) {
	live, provider := newRecoveryLive(t), newLiveProvider(t)
	providers := provider.variables(t)
	for _, mode := range []struct {
		name      string
		variables []string
		mails     int // of Kratos, for a new address
		status    string
	}{
		{"with that of Kratos", nil, 1, "sent"},
		{"without", []string{noKratosVerification}, 0, "pending"},
	} {
		live.restart(slices.Concat(providers, mode.variables)...)
		app := live.addressApp()
		for _, way := range provider.registrations() {
			if way.verified {
				continue
			}
			live.run(mode.name+", "+way.name, func(l *recoveryLive) {
				browser, email := l.browser(), newLiveAddress()
				way.register(browser, email)
				account := browser.signedInAs(email)
				browser.ask(app, http.MethodGet, "/me", "", http.StatusUnauthorized)
				l.browser().ask(app, http.MethodPost, "/send", `{"challengeToken":"x"}`, http.StatusUnauthorized)
				code := browser.wantCode(app, email)
				browser.ask(app, http.MethodPost, "/verify", `{"code":"00000000"}`, http.StatusBadRequest)
				l.wantAddress("mailed", account, false, mode.status, mode.mails)
				browser.ask(app, http.MethodPost, "/verify", code, http.StatusOK)
				l.wantAddress("verified", account, true, "completed", mode.mails)
				user := l.backend.db.User.GetX(l.Context(), browser.ask(app, http.MethodGet, "/me", "", http.StatusOK))
				if user.Email != email || *user.KratosIdentityID != account.id {
					l.Errorf("the account has %s of %s", user.Email, *user.KratosIdentityID)
				}
				if answer := browser.ask(app, http.MethodPost, "/send", `{"challengeToken":"x"}`, http.StatusOK); !strings.Contains(answer, "already verified") {
					l.Errorf("once more = %s", answer)
				}
			})
		}
		live.run(mode.name+", another address", func(l *recoveryLive) {
			account := l.account(true)
			browser, former := l.signedInBrowser(account), account.email
			change := func(email, name string) {
				l.Helper()
				browser.change(url.Values{"method": {"profile"}, "traits.email": {email}, "traits.name": {name}})
				account.email = email
			}
			first, second := newLiveAddress(), newLiveAddress()
			change(first, "one")
			code := browser.wantCode(app, first)
			change(second, "two")
			own := browser.wantCode(app, second)
			browser.ask(app, http.MethodPost, "/verify", code, http.StatusBadRequest)
			l.wantAddress("the code for the address before", account, false, mode.status, mode.mails)
			if user := l.backend.db.User.GetX(l.Context(), browser.ask(app, http.MethodGet, "/me", "", http.StatusOK)); user.Email != former {
				l.Errorf("the Toolbox has %s before the new address is verified", user.Email)
			}
			browser.ask(app, http.MethodPost, "/verify", own, http.StatusOK)
			change(second, "three") // keeps the mark, and nobody mails
			l.wantAddress("verified", account, true, "completed", mode.mails)
			if user := l.backend.db.User.GetX(l.Context(), browser.ask(app, http.MethodGet, "/me", "", http.StatusOK)); user.Email != second {
				l.Errorf("the Toolbox has %s, want the new address", user.Email)
			}
		})
	}

	live.restart(providers...)
	live.run("a page of Kratos that is still open", func(l *recoveryLive) {
		browser, email := l.browser(), newLiveAddress()
		flow := browser.open(provider.registrations()[0].register(browser, email))
		account, app := browser.signedInAs(email), l.addressApp()
		browser.ask(app, http.MethodPost, "/verify", browser.wantCode(app, email), http.StatusOK)
		browser.send(flow, url.Values{"code": {l.kratosCode(account)}})
		l.wantAddress("both codes", account, true, "completed", 1)

		browser, email = l.browser(), newLiveAddress()
		flow = browser.open(provider.registrations()[0].register(browser, email))
		account = browser.signedInAs(email)
		browser.send(flow, url.Values{"code": {l.kratosCode(account)}})
		if answer := browser.ask(app, http.MethodPost, "/send", `{"challengeToken":"x"}`, http.StatusOK); !strings.Contains(answer, "already verified") {
			l.Errorf("after the code of Kratos = %s", answer)
		}
	})
}

//go:build identity_e2e

package e2e

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// browser is one browser profile: its cookies and what the frontend's pages do in it.
type browser struct {
	t      *testing.T
	client *http.Client
}

func newBrowser(t *testing.T) *browser {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &browser{t: t, client: &http.Client{
		Jar:       jar,
		Transport: stack,
		Timeout:   30 * time.Second,
		CheckRedirect: func(next *http.Request, _ []*http.Request) error {
			if _, served := stack.hosts[next.URL.Host]; !served {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}}
}

// open navigates to an address and follows its redirects up to the first page outside the
// stack, a page of the frontend or of an application, and returns the address of that page.
func (b *browser) open(address string) *url.URL {
	b.t.Helper()
	resp, err := b.client.Get(address)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	page, err := resp.Location()
	if err != nil {
		body, _ := io.ReadAll(resp.Body)
		b.t.Fatalf("%s ended at %s with %d: %s", address, resp.Request.URL, resp.StatusCode, body)
	}
	return page
}

// fetch sends a request as a script on a page of the frontend does and decodes the answer.
func (b *browser) fetch(method, address string, header http.Header, body, answer any) (status int) {
	b.t.Helper()
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			b.t.Fatal(err)
		}
		payload = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(b.t.Context(), method, address, payload)
	if err != nil {
		b.t.Fatal(err)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	req.Header.Set("Accept", "application/json")
	if method != http.MethodGet {
		req.Header.Set("Origin", stack.frontend)
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	content, err := io.ReadAll(resp.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	if len(content) > 0 {
		if err := json.Unmarshal(content, answer); err != nil {
			b.t.Fatalf("%s %s: %d %s", method, address, resp.StatusCode, content)
		}
	}
	return resp.StatusCode
}

// call sends a request to the backend's API and decodes updatedData, also of a refusal.
func (b *browser) call(method, path string, body, data any) (status int) {
	b.t.Helper()
	var answer struct {
		UpdatedData jsontext.Value `json:"updatedData"`
	}
	status = b.fetch(method, stack.api+path, nil, body, &answer)
	if data != nil && answer.UpdatedData.Kind() == '{' {
		if err := json.Unmarshal(answer.UpdatedData, data); err != nil {
			b.t.Fatalf("%s %s: %d %s: %v", method, path, status, answer.UpdatedData, err)
		}
	}
	return status
}

// account is a user as the tests know it.
type account struct {
	email, password, name string
	identityID            string // Kratos
	userID                string // backend
	totpSecret            string
	verification          string // ID of the flow Kratos opened for the address
}

// newUser returns a browser in which a new user is signed in.
func newUser(t *testing.T, name string) (*browser, *account) {
	t.Helper()
	b := newBrowser(t)
	user := b.register(name)
	b.verifyAddress(user)
	return b, user
}

// register creates an identity with a password in Kratos, which signs it in and mails a code.
func (b *browser) register(name string) *account {
	b.t.Helper()
	user := &account{email: strings.ToLower(rand.Text()) + "@users.e2e.test", password: rand.Text(), name: name}
	status, answer := b.submit(b.form("registration/browser"), map[string]any{
		"method": "password", "password": user.password, "traits": map[string]any{"email": user.email, "name": name},
	})
	for _, next := range answer.ContinueWith {
		if next.Action == "show_verification_ui" {
			user.verification = next.Flow.ID
		}
	}
	if user.identityID = answer.Identity.ID; status != http.StatusOK || user.identityID == "" || user.verification == "" {
		b.t.Fatalf("registration: %d %+v", status, answer)
	}
	return user
}

// verifyAddress enters the code from the mail, which gives the identity its account.
func (b *browser) verifyAddress(user *account) {
	b.t.Helper()
	status, answer := b.submit(b.form("verification/flows?id="+user.verification), map[string]any{
		"method": "code", "code": mailedCode(b.t, user.email),
	})
	if status != http.StatusOK || answer.State != "passed_challenge" {
		b.t.Fatalf("verification: %d, state %q", status, answer.State)
	}
	if status, user.userID = b.whoAmI(nil); status != http.StatusOK || user.userID == "" {
		b.t.Fatalf("the new user has no account: %d", status)
	}
}

// signIn enters the password. query is "" or, for a user who is signed in, "?refresh=true".
func (b *browser) signIn(user *account, query string) (status int, answer kratosAnswer) {
	b.t.Helper()
	return b.submit(b.form("login/browser"+query), map[string]any{
		"method": "password", "identifier": user.email, "password": user.password,
	})
}

// enterTOTP completes the second factor of a sign-in.
func (b *browser) enterTOTP(user *account) (status int) {
	b.t.Helper()
	status, _ = b.submit(b.form("login/browser?aal=aal2"), map[string]any{
		"method": "totp", "totp_code": totpCode(b.t, user.totpSecret),
	})
	return status
}

func (b *browser) signOut() {
	b.t.Helper()
	var logout struct {
		URL string `json:"logout_url"`
	}
	if status := b.fetch(http.MethodGet, stack.auth+"/self-service/logout/browser", nil, nil, &logout); status != http.StatusOK {
		b.t.Fatalf("sign-out: %d", status)
	}
	if page := b.open(logout.URL); page.String() != stack.frontend+"/user/login" {
		b.t.Fatalf("the sign-out ended at %s", page)
	}
}

// whoAmI asks a protected endpoint behind Oathkeeper for the user of this browser.
func (b *browser) whoAmI(header http.Header) (status int, userID string) {
	b.t.Helper()
	var answer struct {
		UpdatedData struct {
			UserID string `json:"userId"`
		} `json:"updatedData"`
	}
	status = b.fetch(http.MethodGet, stack.api+"/api/user/me", header, nil, &answer)
	return status, answer.UpdatedData.UserID
}

// setUpTOTP adds an authenticator app to the account in the settings.
func (b *browser) setUpTOTP(user *account) {
	b.t.Helper()
	settings := b.form("settings/browser")
	for _, node := range settings.UI.Nodes {
		if node.Attributes.ID == "totp_secret_key" {
			user.totpSecret = node.Attributes.Text.Text
		}
	}
	if status, _ := b.submit(settings, map[string]any{"method": "totp", "totp_code": totpCode(b.t, user.totpSecret)}); status != http.StatusOK {
		b.t.Fatalf("setting up the second factor: %d", status)
	}
}

func (b *browser) removeTOTP() {
	b.t.Helper()
	if status, _ := b.submit(b.form("settings/browser"), map[string]any{"method": "totp", "totp_unlink": true}); status != http.StatusOK {
		b.t.Fatalf("removing the second factor: %d", status)
	}
}

// kratosForm is a self-service flow with the fields Kratos asks for.
type kratosForm struct {
	// ReturnTo is where the frontend goes on when the flow is complete.
	ReturnTo string `json:"return_to"`
	UI       struct {
		Action string `json:"action"`
		Nodes  []struct {
			Attributes struct {
				ID    string `json:"id"`
				Name  string `json:"name"`
				Value any    `json:"value"`
				Text  struct {
					Text string `json:"text"`
				} `json:"text"`
			} `json:"attributes"`
		} `json:"nodes"`
	} `json:"ui"`
}

type kratosAnswer struct {
	State string `json:"state"`
	// RedirectTo comes with 422: the flow goes on somewhere else.
	RedirectTo string `json:"redirect_browser_to"`
	Identity   struct {
		ID string `json:"id"`
	} `json:"identity"`
	ContinueWith []struct {
		Action string `json:"action"`
		Flow   struct {
			ID string `json:"id"`
		} `json:"flow"`
	} `json:"continue_with"`
}

// form starts or reads a self-service flow, for example "login/browser".
func (b *browser) form(path string) (form kratosForm) {
	b.t.Helper()
	if status := b.fetch(http.MethodGet, stack.auth+"/self-service/"+path, nil, nil, &form); status != http.StatusOK {
		b.t.Fatalf("%s: %d", path, status)
	}
	return form
}

func (b *browser) submit(form kratosForm, values map[string]any) (status int, answer kratosAnswer) {
	b.t.Helper()
	for _, node := range form.UI.Nodes {
		if node.Attributes.Name == "csrf_token" {
			values["csrf_token"] = node.Attributes.Value
		}
	}
	status = b.fetch(http.MethodPost, form.UI.Action, nil, values, &answer)
	return status, answer
}

var codePattern = regexp.MustCompile(`\b[0-9]{6}\b`)

// mailedCode waits for the mail to an address and returns the code in it.
func mailedCode(t *testing.T, address string) string {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		resp, err := direct.Get(stack.mailbox + "/view/latest.txt?query=" + url.QueryEscape("to:"+address))
		if err != nil {
			t.Fatal(err)
		}
		text, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if code := codePattern.Find(text); resp.StatusCode == http.StatusOK && code != nil {
			return string(code)
		}
	}
	t.Fatalf("no mail with a code arrived for %s", address)
	return ""
}

// totpCode is the RFC 6238 code an authenticator app shows now.
func totpCode(t *testing.T, secret string) string {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha1.New, key)
	_ = binary.Write(mac, binary.BigEndian, time.Now().Unix()/30)
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0xf
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[offset:])&0x7fffffff)%1_000_000)
}

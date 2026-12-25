//go:build kratos_live

package userpasswordreset

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const livePassword = "correct-horse-battery-staple-1"

// liveKey is a passkey made of software.
type liveKey struct {
	private  *ecdsa.PrivateKey
	id       []byte
	user, rp string
	uses     uint32
}

type liveKeyOptions struct {
	PublicKey struct {
		Challenge string `json:"challenge"`
		RP        struct {
			ID string `json:"id"`
		} `json:"rp"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	} `json:"publicKey"`
}

func (l *recoveryLive) keyOptions(raw string) (options liveKeyOptions) {
	l.Helper()
	var wrapped struct {
		Options liveKeyOptions `json:"credentialOptions"`
	}
	if err := json.Unmarshal([]byte(raw), &options); err != nil {
		l.Fatalf("options of a key: %v in %q", err, raw)
	}
	if options.PublicKey.Challenge == "" {
		if err := json.Unmarshal([]byte(raw), &wrapped); err != nil || wrapped.Options.PublicKey.Challenge == "" {
			l.Fatalf("options of a key: %v in %q", err, raw)
		}
		return wrapped.Options
	}
	return options
}

func (k *liveKey) data(flags byte) []byte {
	site := sha256.Sum256([]byte(k.rp))
	k.uses++
	return binary.BigEndian.AppendUint32(append(site[:], flags), k.uses)
}

// client is what a browser adds to an answer. The key signs exactly this text.
func (k *liveKey) client(kind, challenge string) []byte {
	return fmt.Appendf(nil, `{"type":%q,"challenge":%q,"origin":"https://toolbox.example.com","crossOrigin":false}`, kind, challenge)
}

func (k *liveKey) answer(client []byte, response map[string]string) string {
	id := base64.RawURLEncoding.EncodeToString(k.id)
	response["clientDataJSON"] = base64.RawURLEncoding.EncodeToString(client)
	answer, _ := json.Marshal(map[string]any{"id": id, "rawId": id, "type": "public-key", "response": response})
	return string(answer)
}

// newLiveKey makes a key for the options and the answer that registers it.
func (l *recoveryLive) newLiveKey(raw string) (*liveKey, string) {
	l.Helper()
	options := l.keyOptions(raw)
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		l.Fatal(err)
	}
	key := &liveKey{private: private, id: make([]byte, 16), user: options.PublicKey.User.ID, rp: options.PublicKey.RP.ID}
	_, _ = rand.Read(key.id)
	point, _ := private.PublicKey.Bytes()
	data := append(key.data(0x45), make([]byte, 16)...) // present, verified, has a key; no model
	data = append(append(data, 0, byte(len(key.id))), key.id...)
	data = append(append(data, 0xa5, 1, 2, 3, 0x26, 0x20, 1, 0x21, 0x58, 32), point[1:33]...)
	data = append(append(data, 0x22, 0x58, 32), point[33:]...)
	object := append([]byte("\xa3\x63fmt\x64none\x67attStmt\xa0\x68authData\x58"), byte(len(data)))
	return key, key.answer(key.client("webauthn.create", options.PublicKey.Challenge), map[string]string{
		"attestationObject": base64.RawURLEncoding.EncodeToString(append(object, data...)),
	})
}

func (l *recoveryLive) sign(key *liveKey, raw string) string {
	l.Helper()
	data, client := key.data(0x05), key.client("webauthn.get", l.keyOptions(raw).PublicKey.Challenge)
	hash := sha256.Sum256(client)
	digest := sha256.Sum256(append(data, hash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, key.private, digest[:])
	if err != nil {
		l.Fatal(err)
	}
	return key.answer(client, map[string]string{
		"authenticatorData": base64.RawURLEncoding.EncodeToString(data), "userHandle": key.user, "signature": base64.RawURLEncoding.EncodeToString(signature),
	})
}

func (l *recoveryLive) totp(secret string) string {
	l.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.TrimRight(secret, "="))
	if err != nil {
		l.Fatal(err)
	}
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(binary.BigEndian.AppendUint64(nil, uint64(time.Now().Unix()/30)))
	sum := mac.Sum(nil)
	return fmt.Sprintf("%06d", binary.BigEndian.Uint32(sum[sum[19]&15:])&0x7fffffff%1000000)
}

// node returns the value of a field, or what a page would run for a button.
func (f liveFlow) node(name string) string {
	for _, node := range f.UI.Nodes {
		if node.Attributes.Name != name && node.Attributes.ID != name {
			continue
		}
		if value := node.Attributes.OnClick; strings.Contains(value, "{") {
			return value[strings.Index(value, "{") : strings.LastIndex(value, "}")+1]
		}
		if node.Attributes.Text.Text != "" {
			return node.Attributes.Text.Text
		}
		return fmt.Sprint(node.Attributes.Value)
	}
	return ""
}

func (b *liveBrowser) page(path string) liveFlow {
	b.Helper()
	status, location, body := b.request(http.MethodGet, b.public+"/self-service/"+path, nil, "text/html")
	if status != http.StatusSeeOther {
		b.Fatalf("%s = %d %s", path, status, body)
	}
	return b.open(location)
}

// signIn reports whether the browser gets a session with these values.
func (b *liveBrowser) signIn(page liveFlow, values url.Values) bool {
	b.Helper()
	before := b.cookies["ory_kratos_session"]
	b.send(page, values)
	return b.cookies["ory_kratos_session"] != before
}

// liveMethods are the ways to sign in that somebody has added to an account.
type liveMethods struct {
	totpSecret, backupCode string
	passkey                *liveKey
}

func (b *liveBrowser) withPassword(account liveAccount, password string) bool {
	b.Helper()
	return b.signIn(b.page("login/browser"), url.Values{"method": {"password"}, "identifier": {account.email}, "password": {password}})
}

func (b *liveBrowser) withPasskey(key *liveKey) bool {
	b.Helper()
	page := b.page("login/browser")
	return b.signIn(page, url.Values{"method": {"passkey"}, "passkey_login": {b.sign(key, page.node("passkey_challenge"))}})
}

// add enrols the methods in the settings of the account.
func (l *recoveryLive) add(account liveAccount, kinds ...string) (methods liveMethods) {
	l.Helper()
	browser := l.browser()
	if !browser.withPassword(account, livePassword) {
		l.Fatal("the password does not sign in")
	}
	for _, kind := range kinds {
		page := browser.page("settings/browser")
		values := url.Values{"method": {kind}}
		switch kind {
		case "passkey":
			var answer string
			methods.passkey, answer = l.newLiveKey(page.node("passkey_create_data"))
			values.Set("passkey_settings_register", answer)
		case "lookup_secret":
			page = browser.open(browser.send(page, url.Values{"method": {kind}, "lookup_secret_regenerate": {"true"}}))
			methods.backupCode = strings.TrimSpace(strings.Split(page.node("lookup_secret_codes"), ",")[0])
			values.Set("lookup_secret_confirm", "true")
		case "totp":
			methods.totpSecret = page.node("totp_secret_key")
			values.Set("totp_code", l.totp(methods.totpSecret))
		}
		next := browser.open(browser.send(page, values))
		if next.State != "success" {
			l.Fatalf("adding %s: %s %+v", kind, next.State, next.UI.Messages)
		}
	}
	return methods
}

// securityKey puts a key next to the account. The schema has no identifier for
// one, so the settings page cannot add it.
func (l *recoveryLive) securityKey(account liveAccount) {
	l.Helper()
	if _, err := l.db.Exec(`INSERT INTO identity_credentials (id, identity_id, nid, identity_credential_type_id, config, version, created_at, updated_at)
		SELECT gen_random_uuid(), i.id, i.nid, t.id, '{"credentials":[{"id":"AAAA","public_key":"AAAA","attestation_type":"none","authenticator":{"aaguid":"AAAAAAAAAAAAAAAAAAAAAA==","sign_count":1,"clone_warning":false},"display_name":"key","added_at":"2026-01-01T00:00:00Z","is_passwordless":false}],"user_handle":"AAAA"}', 1, now(), now()
		FROM identities i, identity_credential_types t WHERE i.id = $1 AND t.name = 'webauthn'`, account.id); err != nil {
		l.Fatal(err)
	}
}

// link adds a provider to the account, which no page of this test can do.
func (l *recoveryLive) link(account liveAccount) {
	l.Helper()
	if status := l.call(http.MethodPut, l.admin+"/admin/identities/"+account.id, map[string]any{
		"schema_id": "default", "state": "active", "traits": map[string]any{"email": account.email},
		"credentials": map[string]any{"oidc": map[string]any{"config": map[string]any{"providers": []any{map[string]string{"provider": "google", "subject": account.id}}}}},
	}, nil); status != http.StatusOK {
		l.Fatalf("link a provider = %d", status)
	}
}

// credentials is everything that Kratos keeps to sign the account in, but for
// one kind.
func (l *recoveryLive) credentials(account liveAccount, except ...string) (content string) {
	l.Helper()
	if err := l.db.QueryRow(`SELECT string_agg(t.name || c.config::text || coalesce((SELECT string_agg(i.identifier, ',' ORDER BY i.identifier) FROM identity_credential_identifiers i WHERE i.identity_credential_id = c.id), ''), ' ' ORDER BY t.name)
			|| (SELECT available_aal FROM identities WHERE id = $1)
		FROM identity_credentials c JOIN identity_credential_types t ON t.id = c.identity_credential_type_id
		WHERE c.identity_id = $1 AND t.name <> $2`, account.id, strings.Join(except, "")).Scan(&content); err != nil {
		l.Fatal(err)
	}
	return content
}

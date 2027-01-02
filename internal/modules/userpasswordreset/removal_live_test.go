//go:build kratos_live

package userpasswordreset

import (
	"bytes"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

const ownPassword = "another-long-passphrase-2"

// kinds are the sign-in methods of the account.
func (l *recoveryLive) kinds(account liveAccount) []string {
	l.Helper()
	kinds, err := l.backend.service.api.SessionHandler.KratosSignInMethods(l.Context(), account.id)
	if err != nil {
		l.Fatal(err)
	}
	return kinds
}

// toolboxAccount is one from before Kratos, whose address nobody has verified.
func (l *recoveryLive) toolboxAccount(account liveAccount) {
	l.Helper()
	l.backend.db.User.Create().SetID(account.id[:18]).SetName("live").SetEmail(account.email).SetKratosIdentityID(account.id).ExecX(l.Context())
}

// recoverWith goes through a recovery in this browser.
func (b *liveBrowser) recoverWith(account liveAccount) (location string) {
	b.Helper()
	b.backend.redis.FastForward(recoveryLimitWindow)
	if status, _, answer := b.backend.begin(account.email); status != http.StatusOK {
		b.Fatalf("begin = %d %s", status, answer)
	}
	link, code := b.mailedPage(account)
	return b.send(b.open(link), url.Values{"code": {code}})
}

// whoami is what Kratos says about the session of the browser.
func (b *liveBrowser) whoami() (status int, level string) {
	b.Helper()
	status, _, body := b.request(http.MethodGet, b.public+"/sessions/whoami", nil, "application/json")
	var session struct {
		Level string `json:"authenticator_assurance_level"`
	}
	_ = json.Unmarshal([]byte(body), &session)
	return status, session.Level
}

func TestRemovalLive(t *testing.T) {
	live := newRecoveryLive(t)
	defer live.serve(hookToken)()

	everything := []string{"passkey", "lookup_secret", "totp"}
	for name, test := range map[string]struct {
		add     []string
		rest    bool // a security key and a provider
		prepare func(l *recoveryLive, account liveAccount) liveAccount
	}{
		"only a password": {},
		"second factor":   {add: []string{"totp"}},
		"passkey, and a mark that Kratos set by itself": {add: []string{"passkey"}, prepare: func(l *recoveryLive, account liveAccount) liveAccount {
			sessions := l.backend.service.api.SessionHandler
			marked, err := sessions.KratosRecoveryAccountByID(l.Context(), account.id)
			if err == nil {
				err = sessions.SetKratosVerification(l.Context(), marked, true)
			}
			if err != nil {
				l.Fatal(err)
			}
			return account
		}},
		"passkey and second factor, old Toolbox account": {add: []string{"passkey", "totp"}, prepare: func(l *recoveryLive, account liveAccount) liveAccount {
			l.toolboxAccount(account)
			return account
		}},
		"everything, Toolbox account with a new address": {add: everything, rest: true, prepare: func(l *recoveryLive, account liveAccount) liveAccount {
			l.toolboxAccount(account)
			return l.moveTo(account, "moved-"+account.email)
		}},
	} {
		live.run(name, func(l *recoveryLive) {
			account := l.account(false)
			methods := l.add(account, test.add...)
			want := append([]string{"password"}, test.add...)
			if test.rest {
				l.link(account)
				l.securityKey(account)
				want = append(want, "oidc", "webauthn")
			}
			if test.prepare != nil {
				account = test.prepare(l, account)
			}
			if slices.Sort(want); !slices.Equal(l.kinds(account), want) {
				l.Fatalf("before the recovery: %q, want %q", l.kinds(account), want)
			}
			// The names of the providers, which the support agent reads.
			providers := map[bool][]string{true: {"google"}}[test.rest]
			if signIn, err := l.backend.service.api.SessionHandler.KratosSignIn(l.Context(), account.id); err != nil ||
				!slices.Equal(signIn.Methods, want) || !slices.Equal(signIn.Providers, providers) || signIn.EmailVerified == nil {
				l.Fatalf("how the account signs in = %+v, %v; want %q and %q", signIn, err, want, providers)
			}
			users := fmt.Sprint(l.backend.db.User.Query().AllX(l.Context()))

			browser := l.browser()
			settings := browser.recoverWith(account)
			browser.wantAccepted(account, settings)
			if kinds := l.kinds(account); len(kinds) != 0 {
				l.Fatalf("after the recovery: %q", kinds)
			}
			if status, level := browser.whoami(); status != http.StatusOK || level != "aal1" {
				l.Fatalf("the session is asked for more: %d %s", status, level)
			}
			if verified, status := l.verified(account); !verified || status != "completed" {
				l.Fatalf("the address is verified=%v status=%s", verified, status)
			}
			l.backend.removalNotice(account.email)
			if now := fmt.Sprint(l.backend.db.User.Query().AllX(l.Context())); now != users {
				l.Errorf("the account data changed:\n%s\n%s", users, now)
			}

			// The page that the recovery leads to can set a password, and a new page too.
			if next := browser.open(browser.send(browser.open(settings), url.Values{"method": {"password"}, "password": {ownPassword}})); next.State != "success" {
				l.Fatalf("new password: %s %+v", next.State, next.UI.Messages)
			}
			if fresh := browser.page("settings/browser"); fresh.node("totp_secret_key") == "" || fresh.node("passkey_remove") != "" || fresh.node("unlink") != "" || fresh.node("lookup_secret_disable") != "" {
				l.Errorf("a new settings page still shows an old method")
			}
			if kinds := l.kinds(account); !slices.Equal(kinds, []string{"password"}) {
				l.Errorf("after the new password: %q", kinds)
			}
			if l.browser().withPassword(account, livePassword) || !l.browser().withPassword(account, ownPassword) {
				l.Error("the wrong password signs in")
			}
			if methods.passkey != nil && l.browser().withPasskey(methods.passkey) {
				l.Error("the old passkey signs in")
			}
		})
	}

	live.run("a verified account keeps everything", func(l *recoveryLive) {
		account := l.account(true)
		methods := l.add(account, everything...)
		l.link(account)
		l.securityKey(account)
		before, kinds := l.credentials(account), l.kinds(account)
		if !slices.Equal(kinds, everyKind) {
			l.Fatalf("before the recovery: %q", kinds)
		}
		browser := l.browser()
		browser.recoverWith(account)
		if !browser.hasSession() || l.signedIn(account) {
			l.Fatal("the recovery did not go through")
		}
		if l.credentials(account) != before {
			l.Fatalf("after the recovery: %q, or their content changed", l.kinds(account))
		}
		if status, _ := browser.whoami(); status != http.StatusForbidden {
			l.Errorf("whoami = %d, want a question for the second factor", status)
		}
		if !l.browser().withPassword(account, livePassword) || !l.browser().withPasskey(methods.passkey) {
			l.Error("a method does not sign in any more")
		}
	})

	live.run("the owner keeps what they add afterwards", func(l *recoveryLive) {
		account := l.account(false)
		l.toolboxAccount(account)
		browser := l.browser()
		page := browser.open(browser.recoverWith(account))
		l.backend.removalNotice(account.email)
		if next := browser.open(browser.send(page, url.Values{"method": {"password"}, "password": {livePassword}})); next.State != "success" {
			l.Fatalf("new password: %s %+v", next.State, next.UI.Messages)
		}
		l.add(account, "passkey", "totp")
		before := l.credentials(account)
		again := l.browser()
		again.recoverWith(account)
		if !again.hasSession() || l.credentials(account) != before {
			l.Fatalf("after the second recovery: %q", l.kinds(account))
		}
	})

	live.run("Kratos does not remove them", func(l *recoveryLive) {
		account := l.account(false)
		l.toolboxAccount(account)
		methods := l.add(account, "passkey") // with a second factor, the other device would not count as signed in
		before := l.credentials(account)

		target, _ := url.Parse(l.admin)
		proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
		admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if r.Method == http.MethodPatch && bytes.Contains(body, []byte("/credentials/")) {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			proxy.ServeHTTP(w, r)
		}))
		defer admin.Close()
		l.backend.service.api.SessionHandler.KratosAdminURL = admin.URL
		browser, sessions := l.browser(), l.sessions(account)
		next := browser.open(browser.recoverWith(account))
		l.backend.service.api.SessionHandler.KratosAdminURL = l.admin

		if len(next.UI.Messages) != 1 || next.UI.Messages[0].ID != failedRecoveryMessageID || next.UI.Messages[0].Text != failedRecoveryMessage {
			l.Errorf("the page shows %+v", next.UI.Messages)
		}
		if verified, _ := l.verified(account); browser.hasSession() || verified || l.sessions(account) != sessions || !l.signedIn(account) || l.credentials(account) != before {
			l.Fatal("the refused recovery changed something")
		}

		browser.wantAccepted(account, browser.recoverWith(account))
		if kinds := l.kinds(account); len(kinds) != 0 || l.browser().withPasskey(methods.passkey) {
			l.Fatalf("after the next try: %q", kinds)
		}
		l.backend.removalNotice(account.email)
	})

	live.run("two recoveries at once", func(l *recoveryLive) {
		account := l.account(false)
		l.toolboxAccount(account)
		l.add(account, "passkey", "totp")
		browsers := []*liveBrowser{l.browser(), l.browser()}
		var pages []liveFlow
		var codes []string
		for _, browser := range browsers {
			l.backend.begin(account.email)
			link, code := l.mailedPage(account)
			pages, codes = append(pages, browser.open(link)), append(codes, code)
		}
		done := make(chan bool, len(browsers))
		for i, browser := range browsers {
			go func() {
				defer func() { done <- true }()
				browser.send(pages[i], url.Values{"code": {codes[i]}})
			}()
		}
		for range browsers {
			<-done
		}
		verified, _ := l.verified(account)
		if kinds := l.kinds(account); len(kinds) != 0 || !verified || l.signedIn(account) || !(browsers[0].hasSession() || browsers[1].hasSession()) {
			l.Fatalf("after both: %q, verified=%v", kinds, verified)
		}
		for len(l.backend.mails) > 0 {
			l.backend.removalNotice(account.email)
		}
	})

	live.run("somebody keeps changing the password", func(l *recoveryLive) {
		account := l.account(false)
		l.toolboxAccount(account)
		stop, stopped := make(chan struct{}), make(chan int)
		for range 6 {
			go func() { stopped <- l.keepChanging(account, stop) }()
		}
		time.Sleep(3 * time.Second)
		browser := l.browser()
		location := browser.recoverWith(account)
		time.Sleep(time.Second)
		kinds, sessions := l.kinds(account), l.sessions(account)
		close(stop)
		changes := 0
		for range 6 {
			changes += <-stopped
		}
		if status, _ := browser.whoami(); status != http.StatusOK || len(kinds) != 0 || sessions != 1 {
			l.Fatalf("after %d changes: sent to %s, whoami %d, %q, %d sessions", changes, location, status, kinds, sessions)
		}
		if changes == 0 {
			l.Fatal("nobody changed anything")
		}
		l.Logf("%d changes", changes)
		l.backend.removalNotice(account.email)
	})
}

// keepChanging signs in and sets another password, over and over, until stop.
func (l *recoveryLive) keepChanging(account liveAccount, stop <-chan struct{}) (changes int) {
	call := func(method, address, token string, body map[string]string) (int, map[string]any) {
		encoded, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, address, bytes.NewReader(encoded))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Session-Token", token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, nil
		}
		defer resp.Body.Close()
		var answer map[string]any
		_ = json.UnmarshalRead(resp.Body, &answer)
		return resp.StatusCode, answer
	}
	for i := 0; ; i++ {
		select {
		case <-stop:
			return changes
		default:
		}
		for _, password := range []string{livePassword, "the-other-ones-passphrase-9", "the-other-ones-passphrase-8"} {
			_, flow := call(http.MethodGet, l.public+"/self-service/login/api", "", nil)
			_, login := call(http.MethodPost, fmt.Sprint(l.public, "/self-service/login?flow=", flow["id"]), "", map[string]string{"method": "password", "identifier": account.email, "password": password})
			token, _ := login["session_token"].(string)
			if token == "" {
				continue
			}
			_, flow = call(http.MethodGet, l.public+"/self-service/settings/api", token, nil)
			if status, _ := call(http.MethodPost, fmt.Sprint(l.public, "/self-service/settings?flow=", flow["id"]), token, map[string]string{"method": "password", "password": "the-other-ones-passphrase-" + fmt.Sprint(8+i%2)}); status == http.StatusOK {
				changes++
			}
		}
	}
}

// Without the breach service Kratos tries for 15 seconds, so a change that began
// before the recovery ends long after it.
func TestChangeThatEndsAfterTheRecoveryLive(t *testing.T) {
	live := newRecoveryLive(t, "127.0.0.1:1")
	defer live.serve(hookToken)()
	live.backend.service.lateChange, live.backend.service.latePoll = recoveryLateChange, recoveryLatePoll
	account := live.account(false)
	live.toolboxAccount(account)
	methods := live.add(account, "passkey")

	other := live.browser()
	other.withPassword(account, livePassword)
	page, changed := other.page("settings/browser"), make(chan struct{})
	go func() {
		defer close(changed)
		other.send(page, url.Values{"method": {"password"}, "password": {"the-other-ones-passphrase-9"}})
	}()
	time.Sleep(time.Second)
	browser := live.browser()
	browser.wantAccepted(account, browser.recoverWith(account))
	live.backend.removalNotice(account.email)
	<-changed
	// The next look comes within two seconds, and then waits as the first one did.
	undone := func() bool { return strings.Contains(live.backend.log.String(), "A late change after a recovery") }
	for deadline := time.Now().Add(10 * time.Second); !undone() || len(live.kinds(account)) != 0 || live.sessions(account) != 0; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("a late change noticed: %v, still there: %q, %d sessions", undone(), live.kinds(account), live.sessions(account))
		}
	}
	if !strings.Contains(live.backend.log.String(), "removed again=[passkey password]") {
		t.Fatalf("the change brought something else back, so this test shows nothing: %s", live.backend.log.String())
	}
	if live.browser().withPasskey(methods.passkey) || live.browser().withPassword(account, "the-other-ones-passphrase-9") {
		t.Fatal("an old method signs in")
	}
	browser = live.browser()
	browser.wantAccepted(account, browser.recoverWith(account))
}

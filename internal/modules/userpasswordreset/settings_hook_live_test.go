//go:build kratos_live

package userpasswordreset

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// settleHooks is long enough for a hook that nothing waits for.
const settleHooks = 2 * time.Second

// change sends one form of the settings page, which must be stored.
func (b *liveBrowser) change(values url.Values) {
	b.Helper()
	if next := b.open(b.send(b.page("settings/browser"), values)); next.State != "success" {
		b.Fatalf("%s: %s %+v", values.Get("method"), next.State, next.UI.Messages)
	}
}

// signedInBrowser is another device of the account.
func (l *recoveryLive) signedInBrowser(account liveAccount) *liveBrowser {
	l.Helper()
	browser := l.browser()
	if !browser.withPassword(account, livePassword) {
		l.Fatal("the password does not sign in")
	}
	return browser
}

// Kratos tells the backend about every change with the hooks in kratos.yml and
// docker-compose.yml, and never waits for it. A security key is missing here: the
// settings page cannot add one (see securityKey).
func TestSettingsNoticesLive(t *testing.T) {
	live := newRecoveryLive(t)
	stop := live.serveSettings(hookToken)

	live.run("ways to sign in", func(l *recoveryLive) {
		account := l.account(true)
		kinds := []string{"passkey", "lookup_secret", "totp"}
		l.add(account, kinds...)
		// Kratos does not wait for the hooks, so two that follow closely may change places.
		var texts strings.Builder
		for range kinds {
			texts.WriteString(l.backend.changeNotice(account.email))
		}
		for _, kind := range kinds {
			if n := strings.Count(texts.String(), "登录方式："+signInMethodNames[kind]); n != 1 {
				l.Errorf("%d mails about %s, want one", n, kind)
			}
		}
		time.Sleep(settleHooks) // what else was sent for them, such as the codes that were shown
	})

	live.run("a password", func(l *recoveryLive) {
		account := l.account(true)
		browser := l.signedInBrowser(account)
		browser.change(url.Values{"method": {"password"}, "password": {ownPassword}})
		l.backend.changeNotice(account.email, signInMethodNames["password"])
		if status, _ := browser.whoami(); status != http.StatusOK || l.sessions(account) != 1 {
			l.Fatalf("whoami = %d, %d sessions, want only this one", status, l.sessions(account))
		}
	})

	live.run("a provider", func(l *recoveryLive) {
		account := l.account(true)
		l.link(account)
		l.signedInBrowser(account).change(url.Values{"method": {"oidc"}, "unlink": {"google"}})
		l.backend.changeNotice(account.email, signInMethodNames["oidc"])
	})

	live.run("an address, and then a name", func(l *recoveryLive) {
		account, bystander := l.account(true), l.account(true)
		browser, former := l.signedInBrowser(account), account.email
		l.signedInBrowser(account)
		account.email = "live-" + uuid.NewString() + "@example.com"
		browser.change(url.Values{"method": {"profile"}, "traits.email": {account.email}})
		l.backend.changeNotice(former, "改用另一个邮箱")
		if status, _ := browser.whoami(); status != http.StatusOK || l.sessions(account) != 1 || l.signedIn(account) {
			l.Fatalf("whoami = %d, %d sessions, want only the one that made the change", status, l.sessions(account))
		}
		if !l.signedIn(bystander) {
			l.Error("somebody else was signed out")
		}

		// The new address is not verified, so the Toolbox still has the former one.
		l.signedInBrowser(account)
		browser.change(url.Values{"method": {"profile"}, "traits.email": {account.email}, "traits.name": {"another name"}})
		time.Sleep(settleHooks)
		if l.backend.noMail(); l.sessions(account) != 2 {
			l.Error("a new name ended a session")
		}
	})

	live.run("what the backend changes", func(l *recoveryLive) {
		account := l.account(true)
		sessions := l.backend.service.api.SessionHandler
		if _, err := sessions.UpdateKratosPasswordByIdentityID(l.Context(), account.id, ownPassword); err != nil {
			l.Fatal(err)
		}
		if _, err := sessions.UpdateKratosEmailByIdentityID(l.Context(), account.id, "live-"+uuid.NewString()+"@example.com"); err != nil {
			l.Fatal(err)
		}
		time.Sleep(settleHooks)
	})

	stop()
	inTime := func(what string) {
		live.run(what, func(l *recoveryLive) {
			account := l.account(true)
			browser, began := l.signedInBrowser(account), time.Now()
			browser.change(url.Values{"method": {"password"}, "password": {ownPassword}})
			if took := time.Since(began); took > 5*time.Second {
				l.Errorf("the change took %v", took)
			}
			if !l.browser().withPassword(account, ownPassword) {
				l.Error("the change is not stored")
			}
		})
	}
	inTime("no backend")
	silent, err := net.Listen("tcp", live.settingsHook) // takes connections and never answers
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	inTime("a backend that does not answer")
}

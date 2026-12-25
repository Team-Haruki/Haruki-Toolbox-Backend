package userpasswordreset

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

const oldAddress = "owner@example.com"

// changed is what Kratos tells after a change with this method. A new address
// is given to the identity first; without one the address is an old one.
func (t *recoveryTest) changed(method, identityID, session, newEmail string) int {
	t.Helper()
	now := time.Now()
	payload := settingsHookPayload{IdentityID: identityID, SessionID: session, ChangedAt: now, AddressSince: []time.Time{now.Add(-time.Hour)}}
	t.kratos.Lock()
	identity := t.kratos.identities[identityID]
	if newEmail != "" {
		identity.email, identity.verified, identity.status = newEmail, false, "sent"
		payload.AddressSince[0] = now.Add(time.Millisecond)
	}
	payload.Email = identity.email
	t.kratos.Unlock()
	question, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	status, _, _ := t.post(strings.Replace(SettingsHookPath, ":method", method, 1), "Bearer "+hookToken, string(question))
	return status
}

// signIn gives the identity that many sessions and returns their IDs.
func (t *recoveryTest) signIn(identityID string, count int) []string {
	t.kratos.Lock()
	defer t.kratos.Unlock()
	for range count {
		t.kratos.identities[identityID].active = append(t.kratos.identities[identityID].active, uuid.NewString())
	}
	return slices.Clone(t.kratos.identities[identityID].active)
}

// changeNotice waits for the next mail, which must go to address and have these texts.
func (t *recoveryTest) changeNotice(address string, texts ...string) string {
	t.Helper()
	select {
	case mail := <-t.mails:
		for _, text := range texts {
			if !strings.Contains(mail.message.Text, text) {
				t.Errorf("the mail does not say %q", text)
			}
		}
		if mail.address != address || t.Failed() {
			t.Fatalf("mail to %s, want one to %s:\n%s", mail.address, address, mail.message.Text)
		}
		return mail.message.Text
	case <-time.After(5 * time.Second):
		t.Fatalf("no mail to %s; log:\n%s", address, t.log)
		return ""
	}
}

func TestNewAddressIsToldToTheFormerOne(t *testing.T) {
	test := newRecoveryTest(t)
	sessions, others := test.signIn(owner, 6), test.signIn(newcomer, 2)
	if status := test.changed("profile", owner, sessions[3], "New@Example.com"); status != fiber.StatusNoContent {
		t.Fatalf("hook = %d, want 204", status)
	}
	text := test.changeNotice(oldAddress, "改用另一个邮箱", "联系管理员", "北京时间")
	for _, secret := range []string{"new@example.com", owner, sessions[3], "1000000001"} {
		if strings.Contains(strings.ToLower(text), secret) {
			t.Errorf("the mail has %q:\n%s", secret, text)
		}
	}
	if strings.Count(text, "://") != 1 {
		t.Errorf("the mail has a link besides the one at the end of every mail:\n%s", text)
	}
	if active := test.identity(owner).active; !slices.Equal(active, sessions[3:4]) {
		t.Errorf("sessions = %v, want only the one that made the change", active)
	}
	if active := test.identity(newcomer).active; !slices.Equal(active, others) {
		t.Error("sessions of somebody else ended")
	}

	// Until the new address is verified, a second one is told to the same mailbox.
	test.changed("profile", owner, sessions[3], "third@example.com")
	test.changeNotice(oldAddress, "改用另一个邮箱")
	// Taking it back ends the other sessions too, and there is nobody to tell.
	test.signIn(owner, 1)
	test.changed("profile", owner, sessions[3], oldAddress)
	if active := test.identity(owner).active; !slices.Equal(active, sessions[3:4]) {
		t.Errorf("sessions = %v after the address was taken back", active)
	}
	test.noMail()
}

func TestChangedSignInMethodsAreToldToTheAccount(t *testing.T) {
	for method, name := range signInMethodNames {
		t.Run(method, func(t *testing.T) {
			test := newRecoveryTest(t)
			sessions := test.signIn(owner, 2)
			if status := test.changed(method, owner, sessions[0], ""); status != fiber.StatusNoContent {
				t.Fatalf("hook = %d, want 204", status)
			}
			if text := test.changeNotice(oldAddress, name, "更改密码", "北京时间"); strings.Count(text, "://") != 1 || strings.Contains(text, noFurtherMails) {
				t.Errorf("mail:\n%s", text)
			}
			if active := test.identity(owner).active; !slices.Equal(active, sessions) {
				t.Error("the backend ended sessions, which is up to Kratos here")
			}
		})
	}
	// Whoever has just set an address of their own does not get these mails with it.
	t.Run("with an address that is not verified", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.changed("profile", owner, uuid.NewString(), "new@example.com")
		test.changeNotice(oldAddress, "改用另一个邮箱")
		test.changed("password", owner, uuid.NewString(), "")
		test.changeNotice(oldAddress, "密码")
	})
}

func TestChangesThatNobodyIsToldAbout(t *testing.T) {
	test := newRecoveryTest(t)
	sessions := test.signIn(owner, 3)
	test.changed("profile", owner, sessions[0], "") // the name
	test.noMail()
	// The Toolbox has the former address until the new one is verified. A name
	// that changes meanwhile is no new address.
	test.changed("profile", owner, sessions[0], "new@example.com")
	test.changeNotice(oldAddress, "改用另一个邮箱")
	sessions = test.signIn(owner, 2)
	test.changed("profile", owner, sessions[0], "")
	test.noMail()
	if active := test.identity(owner).active; !slices.Equal(active, sessions) {
		t.Error("a changed name ended sessions")
	}

	// Without a verified address there is no Toolbox account, and the mailbox may
	// be somebody else's. The sessions end all the same.
	sessions = test.signIn(newcomer, 2)
	test.changed("passkey", newcomer, sessions[0], "")
	test.changed("profile", newcomer, sessions[0], "other@example.com")
	test.db.User.Update().SetEmail(platformIdentity.UnconfirmedEmail("1000000001")).ExecX(t.Context())
	test.changed("passkey", owner, uuid.NewString(), "")
	test.noMail()
	if active := test.identity(newcomer).active; !slices.Equal(active, sessions[:1]) {
		t.Errorf("sessions = %v, want only the one that made the change", active)
	}
}

const noFurtherMails = "不再逐一发送邮件"

func TestMailsAboutChangesAreLimited(t *testing.T) {
	test := newRecoveryTest(t)
	test.db.User.Create().SetID("1000000002").SetName("newcomer").SetEmail("newcomer@example.com").SetKratosIdentityID(newcomer).ExecX(t.Context())
	methods := slices.Sorted(maps.Keys(signInMethodNames))
	for i := range signInMailLimit {
		test.changed(methods[i%len(methods)], owner, uuid.NewString(), "")
		if text := test.changeNotice(oldAddress); strings.Contains(text, noFurtherMails) != (i == signInMailLimit-1) {
			t.Fatalf("mail %d:\n%s", i+1, text)
		}
	}
	test.changed("password", owner, uuid.NewString(), "")
	test.noMail()

	test.changed("password", newcomer, uuid.NewString(), "")
	test.changeNotice("newcomer@example.com", "密码")
	// The mail about a new address cannot be used up by other changes.
	for i := range addressMailLimit {
		test.changed("profile", owner, uuid.NewString(), fmt.Sprintf("new-%d@example.com", i))
		if text := test.changeNotice(oldAddress, "改用另一个邮箱"); strings.Contains(text, noFurtherMails) != (i == addressMailLimit-1) {
			t.Fatalf("mail %d:\n%s", i+1, text)
		}
	}
	sessions := test.signIn(owner, 2)
	test.changed("profile", owner, sessions[0], "another@example.com")
	test.noMail()
	if active := test.identity(owner).active; !slices.Equal(active, sessions[:1]) {
		t.Error("without a mail the other sessions stay")
	}

	test.redis.FastForward(changeMailWindow)
	test.changed("password", owner, uuid.NewString(), "")
	test.changeNotice(oldAddress, "密码")
	for _, key := range test.redis.Keys() {
		if strings.Contains(key, owner) || strings.Contains(key, "@") {
			t.Errorf("Redis has the person in clear: %s", key)
		}
	}
}

// Kratos has stored the change. Whatever fails here, the rest is done.
func TestTroubleWithOnePartOfTheNoticeLeavesTheOther(t *testing.T) {
	for name, trouble := range map[string]func(test *recoveryTest){
		"no Kratos": func(test *recoveryTest) { test.kratos.down = true },
		"no Redis":  func(test *recoveryTest) { test.redis.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			test := newRecoveryTest(t)
			trouble(test)
			if status := test.changed("profile", owner, uuid.NewString(), "new@example.com"); status != fiber.StatusNoContent {
				t.Errorf("hook = %d, want 204", status)
			}
			test.changeNotice(oldAddress, "改用另一个邮箱")
		})
	}
	t.Run("no database", func(t *testing.T) {
		test := newRecoveryTest(t)
		sessions := test.signIn(owner, 3)
		_ = test.db.Close()
		if status := test.changed("profile", owner, sessions[1], "new@example.com"); status != fiber.StatusNoContent {
			t.Errorf("hook = %d, want 204", status)
		}
		if active := test.identity(owner).active; !slices.Equal(active, sessions[1:2]) {
			t.Error("the other sessions stay")
		}
	})
	t.Run("one failed try to end the sessions", func(t *testing.T) {
		test := newRecoveryTest(t)
		sessions, tries := test.signIn(owner, 3), 0
		test.kratos.refuse = func(method, _ string) bool {
			if method == http.MethodDelete {
				tries++
			}
			return method == http.MethodDelete && tries == 1
		}
		test.changed("profile", owner, sessions[1], "new@example.com")
		if active := test.identity(owner).active; !slices.Equal(active, sessions[1:2]) {
			t.Error("the other sessions stay")
		}
	})
	t.Run("mail server that hangs and then fails", func(t *testing.T) {
		test := newRecoveryTest(t)
		hanging := make(chan struct{})
		test.service.sendMail = func(string, harukiSMTP.Message) error {
			<-hanging
			return errors.New("no mail today")
		}
		if status := test.changed("password", owner, uuid.NewString(), ""); status != fiber.StatusNoContent {
			t.Errorf("hook = %d, want 204", status)
		}
		close(hanging)
	})
}

func TestSettingsHookRejectsRequests(t *testing.T) {
	test := newRecoveryTest(t)
	const path = "/internal/kratos/settings/password"
	body := func(identity, session string) string {
		return fmt.Sprintf(`{"identity_id":%q,"session_id":%q,"email":"owner@example.com","changed_at":"2026-01-02T03:04:05.123456Z","address_since":[]}`, identity, session)
	}
	valid := body(owner, uuid.NewString())
	for _, authorization := range []string{"", "Bearer", "Bearer wrong", "Basic " + hookToken, hookToken} {
		if status, _, _ := test.post(path, authorization, valid); status != fiber.StatusUnauthorized {
			t.Errorf("authorization %q = %d, want 401", authorization, status)
		}
	}
	for _, invalid := range []string{"", "{", "{}", body("x", uuid.NewString()), body(owner, ""), strings.Replace(valid, "owner@example.com", " ", 1), valid + strings.Repeat(" ", maxRecoveryHookBodyBytes)} {
		if status, _, _ := test.post(path, "Bearer "+hookToken, invalid); status != fiber.StatusBadRequest {
			t.Errorf("body %.60q = %d, want 400", invalid, status)
		}
	}
	if status, _, _ := test.post("/internal/kratos/settings/other", "Bearer "+hookToken, valid); status != fiber.StatusNotFound {
		t.Errorf("unknown method = %d, want 404", status)
	}
	test.noMail()
	if status, _, _ := test.post(path, "Bearer "+hookToken, valid); status != fiber.StatusNoContent {
		t.Errorf("valid request = %d, want 204", status)
	}
	test.changeNotice(oldAddress)
}

func TestSettingsTemplateSendsEveryFieldOfThePayload(t *testing.T) {
	checkHookTemplate(t, "settings.jsonnet", reflect.TypeFor[settingsHookPayload](), map[string]string{
		"identity_id":   "ctx.identity.id",
		"session_id":    "ctx.session.id",
		"email":         "ctx.identity.traits.email",
		"changed_at":    "ctx.identity.updated_at",
		"address_since": "[address.created_at for address in std.get(ctx.identity, 'verifiable_addresses', [])]",
	})
}

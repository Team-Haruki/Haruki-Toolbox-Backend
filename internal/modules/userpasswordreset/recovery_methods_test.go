package userpasswordreset

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"

	"github.com/gofiber/fiber/v3"
)

var everyKind = []string{"lookup_secret", "oidc", "passkey", "password", "totp", "webauthn"}

const removalAction = "user.reset_password.remove_sign_in_methods"

// removalNotice waits for the mail that tells about a removal.
func (t *recoveryTest) removalNotice(address string) {
	t.Helper()
	select {
	case mail := <-t.mails:
		if mail.address != address || !strings.Contains(mail.message.Text, "移除了账号原有的全部登录方式") {
			t.Fatalf("mail to %s:\n%s", mail.address, mail.message.Text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no mail about the removal")
	}
}

// recover goes through a recovery up to the answer of the backend.
func (t *recoveryTest) recover(identity string) (status int, answer string) {
	t.Helper()
	t.kratos.Lock()
	email := t.kratos.identities[identity].email
	t.kratos.Unlock()
	t.redis.FastForward(recoveryLimitWindow)
	t.begin(email)
	flow, _ := t.mail(email)
	return t.ask(flow, identity)
}

func (t *recoveryTest) identity(id string) testIdentity {
	t.kratos.Lock()
	defer t.kratos.Unlock()
	return *t.kratos.identities[id]
}

func (t *recoveryTest) set(id string, identity testIdentity) {
	t.kratos.Lock()
	defer t.kratos.Unlock()
	*t.kratos.identities[id] = identity
}

func (t *recoveryTest) wantFailure(status int, answer string) {
	t.Helper()
	if status != fiber.StatusForbidden || !strings.Contains(answer, fmt.Sprint(failedRecoveryMessageID)) || !strings.Contains(answer, failedRecoveryMessage) {
		t.Fatalf("hook = %d %s, want a refusal that asks to try again", status, answer)
	}
}

func TestRecoveryOfAnUnverifiedAddressRemovesTheSignInMethods(t *testing.T) {
	for name, account := range map[string]struct {
		id     string
		before testIdentity
	}{
		"no Toolbox account":                    {newcomer, testIdentity{email: "newcomer@example.com", status: "sent"}},
		"no Toolbox account, but a mark":        {newcomer, testIdentity{email: "newcomer@example.com", verified: true, status: "completed"}},
		"Toolbox account, never verified":       {owner, testIdentity{email: "owner@example.com", status: "pending"}},
		"Toolbox account, address changed":      {owner, testIdentity{email: "next@example.com", status: "sent"}},
		"Toolbox account, signed in nowhere":    {owner, testIdentity{email: "owner@example.com", status: "sent", sessions: -1}},
		"Toolbox account, only a password":      {owner, testIdentity{email: "owner@example.com", methods: []string{"password"}}},
		"Toolbox account, no method":            {owner, testIdentity{email: "owner@example.com", methods: []string{}}},
		"no Toolbox account, no method, marked": {newcomer, testIdentity{email: "newcomer@example.com", methods: []string{}, verified: true}},
	} {
		t.Run(name, func(t *testing.T) {
			test := newRecoveryTest(t)
			before := account.before
			if before.methods == nil {
				before.methods = everyKind
			}
			before.sessions += 1
			test.set(account.id, before)
			users := fmt.Sprint(test.db.User.Query().AllX(t.Context()))

			if status, answer := test.recover(account.id); status != fiber.StatusNoContent {
				t.Fatalf("hook = %d %s", status, answer)
			}
			after := test.identity(account.id)
			if len(after.methods) != 0 || after.sessions != 0 || !after.verified || after.status != "completed" || after.email != before.email {
				t.Fatalf("after the recovery: %+v", after)
			}
			if now := fmt.Sprint(test.db.User.Query().AllX(t.Context())); now != users {
				t.Errorf("the account data changed:\n%s\n%s", users, now)
			}
			// While something can still go wrong, the address has no new mark.
			for i, paths := range test.kratos.patches {
				if last := i == len(test.kratos.patches)-1; strings.Contains(paths, "/verified") != last || strings.Contains(paths, "/credentials/") == last {
					t.Errorf("patches in the wrong order: %q", test.kratos.patches)
				}
			}

			rows := test.db.SystemLog.Query().Where(systemlog.ActionEQ(removalAction)).AllX(t.Context())
			if len(before.methods) == 0 {
				if len(rows) != 0 {
					t.Errorf("nothing was removed, but the system log says %+v", rows)
				}
				test.noMail()
				return
			}
			test.removalNotice(before.email)
			if len(rows) != 1 || rows[0].Result != systemlog.ResultSuccess {
				t.Fatalf("system log = %+v", rows)
			}
			if encoded, _ := json.Marshal(rows[0].Metadata["removed"]); string(encoded) != strings.ReplaceAll(fmt.Sprintf("%q", before.methods), " ", ",") {
				t.Errorf("the system log names %s, want %q", encoded, before.methods)
			}
			if target := rows[0].TargetID; (target != nil) != (account.id == owner) || (target != nil && *target != "1000000001") {
				t.Errorf("target of the entry = %v", target)
			}
			if text := fmt.Sprint(rows[0], rows[0].Metadata); strings.Contains(text, "@") || strings.Contains(text, account.id) {
				t.Errorf("the entry has more than kinds: %s", text)
			}

			// What the owner adds now is theirs, and stays in the next recovery.
			if account.id == owner {
				after.methods, after.sessions = []string{"passkey", "totp"}, 1
				test.set(owner, after)
				if status, _ := test.recover(owner); status != fiber.StatusNoContent || !slices.Equal(test.identity(owner).methods, after.methods) {
					t.Fatalf("second recovery = %d, %+v", status, test.identity(owner))
				}
				test.noMail()
			}
		})
	}
}

func TestRecoveryOfAVerifiedAccountKeepsTheSignInMethods(t *testing.T) {
	test := newRecoveryTest(t)
	before := testIdentity{email: "owner@example.com", verified: true, status: "completed", methods: everyKind, sessions: 2}
	test.set(owner, before)
	if status, answer := test.recover(owner); status != fiber.StatusNoContent {
		t.Fatalf("hook = %d %s", status, answer)
	}
	if after := test.identity(owner); fmt.Sprint(after) != fmt.Sprint(before) || len(test.kratos.patches) != 0 {
		t.Fatalf("after the recovery: %+v, patches %q", after, test.kratos.patches)
	}
	if n := test.db.SystemLog.Query().Where(systemlog.ActionEQ(removalAction)).CountX(t.Context()); n != 0 {
		t.Fatalf("%d entries about a removal", n)
	}
	test.noMail()
}

// Whoever has the mailbox can try again, and nothing of the failed try helps
// the one who was there before.
func TestRecoveryIsRefusedWhenTheMethodsCannotBeRemoved(t *testing.T) {
	before := testIdentity{email: "owner@example.com", status: "sent", methods: everyKind, sessions: 1}
	for name, test := range map[string]struct {
		refuse func(method, request string) bool
		after  testIdentity
		audit  int
	}{
		"no removal": {
			func(method, request string) bool { return strings.Contains(request, "/credentials/") }, before, 0,
		},
		"no end of the sessions": {
			func(method, request string) bool { return method == http.MethodDelete },
			testIdentity{email: "owner@example.com", status: "sent", methods: []string{}, sessions: 1}, 1,
		},
		"no mark": {
			func(method, request string) bool { return strings.Contains(request, "/verified") },
			testIdentity{email: "owner@example.com", status: "sent", methods: []string{}}, 1,
		},
		"no answer about the methods": {
			func(method, request string) bool { return method == http.MethodGet }, before, 0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			run := newRecoveryTest(t)
			run.set(owner, before)
			run.begin("owner@example.com")
			flow, _ := run.mail("owner@example.com")
			run.kratos.Lock()
			run.kratos.refuse = test.refuse
			run.kratos.Unlock()
			run.wantFailure(run.ask(flow, owner))
			if after := run.identity(owner); fmt.Sprint(after) != fmt.Sprint(test.after) {
				t.Fatalf("after the refusal: %+v, want %+v", after, test.after)
			}
			rows := run.db.SystemLog.Query().Where(systemlog.ActionEQ(removalAction)).AllX(t.Context())
			if len(rows) != test.audit || (len(rows) == 1 && rows[0].Result != systemlog.ResultFailure) {
				t.Fatalf("system log = %+v", rows)
			}
			run.noMail()

			run.kratos.Lock()
			run.kratos.refuse = nil
			run.kratos.Unlock()
			if status, answer := run.recover(owner); status != fiber.StatusNoContent {
				t.Fatalf("the next try = %d %s", status, answer)
			}
			if after := run.identity(owner); len(after.methods) != 0 || after.sessions != 0 || !after.verified {
				t.Fatalf("after the next try: %+v", after)
			}
		})
	}
}

// Without the database nobody can tell whose account it is, whatever Kratos says.
func TestRecoveryNeedsTheToolboxDatabase(t *testing.T) {
	for _, verified := range []bool{true, false} {
		test := newRecoveryTest(t)
		before := testIdentity{email: "owner@example.com", verified: verified, status: "completed", methods: everyKind, sessions: 1}
		test.set(owner, before)
		_ = test.db.Close()
		test.wantFailure(test.recover(owner))
		if after := test.identity(owner); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Fatalf("after the refusal: %+v", after)
		}
		test.noMail()
	}
}

// A change in the settings that is already running writes back what the identity
// had when it began.
func TestRunningChangeDoesNotBringTheMethodsBack(t *testing.T) {
	before := testIdentity{email: "owner@example.com", status: "sent", methods: everyKind, sessions: 1}
	t.Run("during the recovery", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.set(owner, before)
		test.kratos.late = &before
		if status, answer := test.recover(owner); status != fiber.StatusNoContent {
			t.Fatalf("hook = %d %s", status, answer)
		}
		if after := test.identity(owner); len(after.methods) != 0 || after.sessions != 0 || !after.verified || test.kratos.late != nil {
			t.Fatalf("after the recovery: %+v", after)
		}
		test.removalNotice("owner@example.com")
	})
	t.Run("a sign-in", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.set(owner, before)
		ends := 0
		test.kratos.refuse = func(method, _ string) bool {
			if method == http.MethodDelete {
				ends++
			}
			if ends == 1 && method == http.MethodGet { // the sessions were ended once
				test.kratos.identities[owner].sessions = 1
			}
			return false
		}
		if status, answer := test.recover(owner); status != fiber.StatusNoContent {
			t.Fatalf("hook = %d %s", status, answer)
		}
		if after := test.identity(owner); ends < 2 || after.sessions != 0 {
			t.Fatalf("sessions ended %d times, after the recovery: %+v", ends, after)
		}
		test.removalNotice("owner@example.com")
	})
	t.Run("again and again", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.set(owner, before)
		test.kratos.refuse = func(string, string) bool {
			test.kratos.late = &before
			return false
		}
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		if _, removed, err := test.service.confirm(ctx, owner, "owner@example.com"); err == nil || len(removed) == 0 || test.identity(owner).verified {
			t.Fatalf("removed %q, err %v, now %+v", removed, err, test.identity(owner))
		}
	})

	// After the recovery somebody looks every 20 ms.
	recovered := func(t *testing.T, lateChange time.Duration) *recoveryTest {
		t.Helper()
		test := newRecoveryTest(t)
		test.service.lateChange, test.service.latePoll = lateChange, 20*time.Millisecond
		test.set(owner, before)
		if status, answer := test.recover(owner); status != fiber.StatusNoContent {
			t.Fatalf("hook = %d %s", status, answer)
		}
		test.removalNotice("owner@example.com")
		return test
	}
	wantUndone := func(t *recoveryTest) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			after := t.identity(owner)
			if len(after.methods) == 0 && after.sessions == 0 && !after.verified {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("still there: %+v", after)
			}
		}
	}
	t.Run("after the recovery", func(t *testing.T) {
		// Nobody waits for the last look to notice it, or stops after the first.
		test := recovered(t, time.Minute)
		for range 2 {
			test.set(owner, before)
			wantUndone(test)
		}
	})
	t.Run("after what the owner did", func(t *testing.T) {
		for name, own := range map[string]testIdentity{
			"another way to sign in": {email: "owner@example.com", verified: true, status: "completed", methods: []string{"password"}, sessions: 1},
			"another address":        {email: "next@example.com", status: "sent", methods: []string{"password"}, sessions: 1},
		} {
			t.Run(name, func(t *testing.T) {
				test := recovered(t, time.Minute)
				test.set(owner, own)
				time.Sleep(200 * time.Millisecond)
				if after := test.identity(owner); fmt.Sprint(after) != fmt.Sprint(own) {
					t.Fatalf("now %+v", after)
				}
				// It does not end the looks.
				test.set(owner, before)
				wantUndone(test)
			})
		}
	})
	t.Run("after a look that failed", func(t *testing.T) {
		for name, refused := range map[string]string{"no answer": http.MethodGet, "no removal": http.MethodPatch, "no end of the sessions": http.MethodDelete} {
			t.Run(name, func(t *testing.T) {
				test := recovered(t, time.Minute)
				failures := 0
				test.kratos.Lock()
				test.kratos.refuse = func(method, _ string) bool {
					if method == refused {
						failures++
					}
					return method == refused && failures <= 3
				}
				*test.kratos.identities[owner] = before
				test.kratos.Unlock()
				wantUndone(test)
				test.kratos.Lock()
				defer test.kratos.Unlock()
				if failures < 3 {
					t.Errorf("only %d failures", failures)
				}
			})
		}
	})
	t.Run("without the Toolbox database", func(t *testing.T) {
		test := recovered(t, time.Minute)
		_ = test.db.Close()
		test.set(owner, before)
		wantUndone(test)
	})
	t.Run("until the last look", func(t *testing.T) {
		test := recovered(t, 100*time.Millisecond)
		time.Sleep(time.Second)
		test.set(owner, before)
		time.Sleep(200 * time.Millisecond)
		if after := test.identity(owner); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Fatalf("somebody still looks: %+v", after)
		}
	})
}

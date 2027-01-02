package adminagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/uploadtrace"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"
)

func (f *fixture) step(user string, step uploadtrace.Step, ago time.Duration) {
	f.Helper()
	f.db.UploadTrace.Create().SetUserID(user).SetStep(step).SetLastAt(f.now.Add(-ago)).ExecX(f.Context())
}

// ago writes a time of an answer as its distance from now.
func (f *fixture) ago(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return f.now.Sub(*t).String()
}

func (f *fixture) waysOf(answer uploadTraceAnswer) (ways []string) {
	for _, way := range answer.Ways {
		text := way.Way
		for _, name := range []string{"module", "script"} {
			if at, ok := way.Fetched[name]; ok {
				text += " " + name + " " + f.ago(at)
			}
		}
		if !way.EveryRequestKnown {
			text += " not every request known"
		}
		text += ", arrived " + f.ago(way.LastArrivedAt) + ", accepted " + f.ago(way.LastAcceptedAt)
		if failure := way.LastFailure; failure != nil {
			code := "-"
			if failure.Code != nil {
				code = *failure.Code
			}
			text += fmt.Sprintf(", failed %s %s/%s %s: %s", f.ago(&failure.At), failure.Server, failure.DataType, code, failure.FromUser.Error)
		}
		ways = append(ways, text)
	}
	return ways
}

func TestUploadTrace(t *testing.T) {
	f := newPostgresFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeUsersDiagnose)
	f.diagnosable()
	f.user("bob", userSchema.RoleUser)
	f.user("carol", userSchema.RoleUser)
	const account, hour = "7486432114235432", time.Hour
	f.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID(account).SetUserID("bob").ExecX(t.Context())

	f.step("bob", uploadtrace.ModuleProxyFetched, 3*hour)
	f.step("bob", uploadtrace.ModuleScriptFetched, 2*day)
	f.step("bob", uploadtrace.ScriptFetched, day)
	f.step("bob", uploadtrace.IOSScriptArrived, 20*time.Minute)
	f.step("bob", uploadtrace.ManualArrived, 3*day)
	f.step("other", uploadtrace.ManualArrived, hour)
	f.action("bob", "inherit.job.create", systemlog.ResultSuccess, "ok", 4*hour)
	f.action("bob", "inherit.job.create", systemlog.ResultSuccess, "ok", 5*hour)

	f.upload(upload{server: "jp", account: account, owner: "bob", kind: "suite", success: true, ago: day})
	f.upload(upload{server: "jp", account: account, owner: "bob", kind: "mysekai", success: true, ago: 2 * day})
	// Since the last time that was noted.
	f.upload(upload{server: "jp", account: account, owner: "bob", actor: "bob", method: "ios_script", kind: "suite", success: true, ago: 15 * time.Minute})
	f.upload(upload{server: "jp", claimed: account, kind: "suite", code: "invalid_upload_payload", ago: 30 * hour,
		message: `fetch https://internal.example/secret: userId 7486432114235432 of "INJECTED" does not match`})
	f.upload(upload{server: "jp", claimed: account, kind: "suite", message: "an earlier one", ago: 31 * hour})
	f.upload(upload{server: "kr", actor: "bob", method: "oauth2", kind: "suite", message: "busy", ago: 5 * hour})
	// Of somebody else: the holder before, and two with the permission of bob.
	f.upload(upload{server: "jp", account: account, owner: "alice", kind: "suite", success: true, ago: hour})
	f.upload(upload{server: "jp", account: account, owner: "bob", actor: "alice", method: "manual", kind: "suite", success: true, ago: hour})
	f.upload(upload{server: "jp", account: account, owner: "bob", actor: "alice", method: "manual", kind: "suite", message: "busy", ago: hour})
	f.upload(upload{server: "jp", account: account, owner: "bob", actor: "bob", method: "haruki_proxy", kind: "suite", message: "too old", ago: 31 * day})

	var got uploadTraceAnswer
	text := f.read(token, "upload_trace", `{"userId":"bob"}`, &got)
	if ways, want := f.waysOf(got), []string{
		"ios_proxy module 3h0m0s not every request known, arrived 24h0m0s, accepted 24h0m0s, failed 30h0m0s jp/suite invalid_upload_payload: fetch <url> userId <id> of <text> does not match",
		"ios_script module 48h0m0s script 24h0m0s, arrived 15m0s, accepted 15m0s",
		"haruki_proxy, arrived -, accepted -",
		"manual, arrived 72h0m0s, accepted -",
		"oauth2, arrived 5h0m0s, accepted -, failed 5h0m0s kr/suite -: busy",
		"inherit, arrived 4h0m0s, accepted -",
	}; !slices.Equal(ways, want) {
		t.Errorf("ways = %q\nwant   %q", ways, want)
	}
	if got.UserID != "bob" || got.GameAccounts != 1 || got.Note == "" {
		t.Errorf("answer = %s", text)
	}
	wantNothingSecret(t, text)

	var nothing uploadTraceAnswer
	f.read(token, "upload_trace", `{"userId":"carol"}`, &nothing)
	if ways, want := f.waysOf(nothing), []string{
		"ios_proxy module - not every request known, arrived -, accepted -", "ios_script module - script -, arrived -, accepted -",
		"haruki_proxy, arrived -, accepted -", "manual, arrived -, accepted -", "oauth2, arrived -, accepted -", "inherit, arrived -, accepted -",
	}; !slices.Equal(ways, want) || nothing.GameAccounts != 0 {
		t.Errorf("without any upload: %q", ways)
	}
	f.wantNoTraceOf(token, "upload_trace")
}

// wantNoTraceOf asks for those who cannot be seen, and for nobody at all.
func (f *fixture) wantNoTraceOf(token, tool string) {
	f.Helper()
	nobody, _ := f.call(token, tool, `{"userId":"nobody"}`)
	superAdmin, _ := f.call(token, tool, `{"userId":"other"}`)
	if nobody != superAdmin {
		f.Errorf("a super administrator: %s\nnobody: %s", superAdmin, nobody)
	}
	f.wantError(token, tool, `{"userId":"other"}`, toolErrorNotFound)
	for _, arguments := range []string{`{}`, `{"userId":""}`, `{"userId":"%"}`, `{"userId":"a b"}`, `{"userId":"` + strings.Repeat("1", 65) + `"}`} {
		f.wantError(token, tool, arguments, toolErrorInvalidRequest)
	}
}

// fakeMailboxes answers for the identity provider about mails, by identity.
type fakeMailboxes struct {
	fakeSignIns
	address string
	mails   map[string][]harukiAPIHelper.KratosMail
	err     error
	asked   *[]string
}

func (f fakeMailboxes) KratosMails(_ context.Context, identityID string, limit int) (string, []harukiAPIHelper.KratosMail, error) {
	*f.asked = append(*f.asked, identityID)
	return f.address, f.mails[identityID][:min(limit, len(f.mails[identityID]))], f.err
}

// mail records what became of a mail as the senders do.
func (f *fixture) mail(user, action string, failed error, ago time.Duration) {
	f.Helper()
	mailnotify.Record(f.Context(), f.db, user, action, failed)
	last := f.db.SystemLog.Query().Where(systemlog.ActionEQ(action), systemlog.TargetIDEQ(user)).Order(systemlog.ByID()).AllX(f.Context())
	f.db.SystemLog.UpdateOneID(last[len(last)-1].ID).SetEventTime(f.now.Add(-ago)).ExecX(f.Context())
}

// addressCode is the entry about a code for the address of an account, which
// names the identity while there is no account.
func (f *fixture) addressCode(user, identity string, result systemlog.Result, reason string, ago time.Duration) {
	f.Helper()
	metadata := map[string]any{"reason": reason}
	create := f.db.SystemLog.Create().SetAction("user.email_verification.send").SetTargetType("user").SetResult(result).
		SetIP("203.0.113.77").SetUserAgent("SecretBrowser/1").SetEventTime(f.now.Add(-ago))
	if user != "" {
		create.SetActorUserID(user).SetTargetID(user)
	} else {
		metadata["identityId"] = identity
	}
	create.SetMetadata(metadata).ExecX(f.Context())
}

func (f *fixture) mailsOf(answer mailTraceAnswer) (mails []string) {
	for _, mail := range answer.Mails {
		mails = append(mails, fmt.Sprintf("%s by %s %s: %s", mail.Kind, mail.By, f.ago(&mail.At), mail.Result))
	}
	return mails
}

func TestMailTrace(t *testing.T) {
	f := newPostgresFixture(t)
	const hour = time.Hour
	var asked []string
	kratos := func(template, status string, ago time.Duration) harukiAPIHelper.KratosMail {
		return harukiAPIHelper.KratosMail{Template: template, Status: status, CreatedAt: f.now.Add(-ago)}
	}
	identities := fakeMailboxes{address: "somebody@qq.com", asked: &asked, mails: map[string][]harukiAPIHelper.KratosMail{"identity-alice": {
		kratos("verification_code_valid", "queued", 30*time.Minute), kratos("recovery_code_valid", "abandoned", 90*time.Minute),
		kratos("login_code_valid", "processing", 21*hour), kratos("registration_code_valid", "sent", 22*hour),
		kratos("recovery_code_valid", "INJECTED", 23*hour), kratos("INJECTED", "sent", 24*hour), kratos("verification_code_valid", "sent", 31*day),
	}}}
	f.serveAgent(&identities)
	_, token := f.token("root", ScopeUsersDiagnose)
	f.diagnosable()
	refused := fmt.Errorf("%w: 550 5.1.1 %s@qq.com", harukiSMTP.ErrRecipientRefused, wholeQQ)
	f.mail("alice", mailnotify.RecordAccountRecovery, nil, hour)
	f.mail("alice", mailnotify.RecordTicketReply, refused, 2*hour)
	f.mail("alice", mailnotify.RecordQQCode, errors.New("no reply from mail.internal.example"), 3*hour)
	f.mail("alice", mailnotify.RecordBotCode, nil, 4*hour)
	f.addressCode("alice", "", systemlog.ResultSuccess, "ok", 5*hour)
	f.addressCode("alice", "", systemlog.ResultFailure, "rate_limited", 6*hour)
	f.addressCode("alice", "", systemlog.ResultFailure, "mailbox_refused", 7*hour)
	f.addressCode("alice", "", systemlog.ResultFailure, "INJECTED", 8*hour)
	f.addressCode("", "identity-alice", systemlog.ResultSuccess, "ok", 9*hour)
	f.addressCode("", "identity-other", systemlog.ResultSuccess, "ok", hour)
	f.mail("alice", mailnotify.RecordAccountRecovery, nil, 31*day)
	f.mail("other", mailnotify.RecordAccountRecovery, nil, hour)
	f.action("alice", "user.reset_password.send", systemlog.ResultSuccess, "ok", hour) // tells of no mail

	var got mailTraceAnswer
	text := f.read(token, "mail_trace", `{"userId":"alice"}`, &got)
	if mails, want := f.mailsOf(got), []string{
		"address_code by kratos 30m0s: waiting",
		"account_recovery by toolbox 1h0m0s: accepted",
		"account_recovery by kratos 1h30m0s: failed",
		"ticket_reply by toolbox 2h0m0s: refused",
		"qq_code by toolbox 3h0m0s: failed",
		"bot_code by toolbox 4h0m0s: accepted",
		"address_code by toolbox 5h0m0s: accepted",
		"address_code by toolbox 6h0m0s: rate_limited",
		"address_code by toolbox 7h0m0s: refused",
		"address_code by toolbox 8h0m0s: failed",
		"address_code by toolbox 9h0m0s: accepted",
		"sign_in_code by kratos 21h0m0s: waiting",
		"registration_code by kratos 22h0m0s: accepted",
		"account_recovery by kratos 23h0m0s: failed",
		"other by kratos 24h0m0s: accepted",
	}; !slices.Equal(mails, want) {
		t.Errorf("mails = %q\nwant    %q", mails, want)
	}
	if got.UserID != "alice" || got.Kratos != signInKnown || got.More || got.FromUser.Email != "so…@qq.com" || !got.Since.Equal(f.now.Add(-30*day)) {
		t.Errorf("answer = %s", text)
	}
	if !strings.Contains(got.Note, "does not mean that the mail reached the inbox") {
		t.Errorf("the note leaves the inbox open: %s", got.Note)
	}
	wantNothingSecret(t, text)

	// Nobody asks the identity provider about somebody who cannot be seen.
	asked = nil
	f.wantNoTraceOf(token, "mail_trace")
	if len(asked) != 0 {
		t.Errorf("asked about %q", asked)
	}
	f.user("dave", userSchema.RoleUser)
	f.db.User.UpdateOneID("dave").ClearKratosIdentityID().ExecX(t.Context())
	var none mailTraceAnswer
	if text := f.read(token, "mail_trace", `{"userId":"dave"}`, &none); none.Kratos != signInNoIdentity || len(none.Mails) != 0 || !strings.Contains(text, `"mails":[]`) || len(asked) != 0 {
		t.Errorf("without an identity: %s, asked about %q", text, asked)
	}

	for i := range maxTracedMails {
		f.mail("alice", mailnotify.RecordTicketReply, nil, time.Duration(i)*time.Minute)
	}
	var many mailTraceAnswer
	if f.read(token, "mail_trace", `{"userId":"alice"}`, &many); len(many.Mails) != maxTracedMails || !many.More || many.Mails[0].Kind != "ticket_reply" {
		t.Errorf("%d mails, more = %v", len(many.Mails), many.More)
	}
}

// Without the identity provider the rest is still worth having, and the answer
// says that something is missing.
func TestMailTraceWithoutKratos(t *testing.T) {
	f := newPostgresFixture(t)
	var log bytes.Buffer
	previous := harukiLogger.DefaultLogger
	harukiLogger.SetDefaultLogger(harukiLogger.NewLogger("Test", "INFO", &log))
	t.Cleanup(func() { harukiLogger.SetDefaultLogger(previous) })
	f.serveAgent(fakeMailboxes{err: errors.New("no answer about somebody@example.test"), asked: new([]string)})
	_, token := f.token("root", ScopeUsersDiagnose)
	f.mail("alice", mailnotify.RecordAccountRecovery, nil, time.Hour)
	var got mailTraceAnswer
	if text := f.read(token, "mail_trace", `{"userId":"alice"}`, &got); got.Kratos != signInUnavailable || len(got.Mails) != 1 || got.FromUser.Email != "al…@example.test" {
		t.Errorf("answer = %s", text)
	}
	if text := log.String(); !strings.Contains(text, "could not be read") || strings.Contains(text, "somebody") {
		t.Errorf("log = %s", text)
	}
}

func TestTextOfUsersIsMarkedInTraces(t *testing.T) {
	f := newPostgresFixture(t)
	const mark = "INJECTED"
	f.serveAgent(fakeMailboxes{address: "alice@" + mark + ".test", asked: new([]string)})
	_, token := f.token("root", ScopeUsersDiagnose)
	f.db.User.UpdateOneID("alice").SetName(mark).ExecX(t.Context())
	f.upload(upload{server: "jp", actor: "alice", kind: "suite", message: "unexpected " + mark, ago: time.Hour})
	var ignored json.RawMessage
	wantOnlyFromUser(t, f.read(token, "upload_trace", `{"userId":"alice"}`, &ignored), mark)
	wantOnlyFromUser(t, f.read(token, "mail_trace", `{"userId":"alice"}`, &ignored), mark)
}

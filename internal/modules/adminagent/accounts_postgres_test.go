package adminagent

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
)

const (
	day     = 24 * time.Hour
	wholeQQ = "1234567890"
	qid     = "0123456789ABCDEF0123456789ABCDEF"
)

func newPostgresFixture(t *testing.T) *fixture {
	t.Helper()
	db := openPostgres(t, pgtest.Schema(t, postgresDSN))
	if err := db.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	return newFixtureWith(t, db)
}

type upload struct {
	server, account, claimed, owner, actor string
	kind, code, message                    string
	method                                 string // the proxy mode of the iOS module if empty
	ago                                    time.Duration
	success                                bool
}

func (f *fixture) upload(u upload) {
	f.Helper()
	create := f.db.UploadLog.Create().SetServer(u.server).SetDataType(u.kind).SetUploadMethod(cmp.Or(u.method, "ios_proxy")).
		SetSuccess(u.success).SetUploadTime(f.now.Add(-u.ago))
	for value, set := range map[*string]func(string){
		&u.account: func(v string) { create.SetGameUserID(v) },
		&u.claimed: func(v string) { create.SetClaimedGameUserID(v) },
		&u.owner:   func(v string) { create.SetToolboxUserID(v) },
		&u.actor:   func(v string) { create.SetActorUserID(v) },
		&u.code:    func(v string) { create.SetErrorCode(v) },
		&u.message: func(v string) { create.SetErrorMessage(v) },
	} {
		if *value != "" {
			set(*value)
		}
	}
	create.ExecX(f.Context())
}

func (f *fixture) action(user, action string, result systemlog.Result, reason string, ago time.Duration) {
	f.Helper()
	f.db.SystemLog.Create().SetActorUserID(user).SetAction(action).SetResult(result).SetMetadata(map[string]any{"reason": reason}).
		SetIP("203.0.113.77").SetUserAgent("SecretBrowser/1").SetEventTime(f.now.Add(-ago)).ExecX(f.Context())
}

// diagnosable has an account with a bit of everything, and a super administrator
// with the same.
func (f *fixture) diagnosable() {
	f.Helper()
	ctx := f.Context()
	for _, user := range []string{"alice", "other"} {
		f.db.SocialPlatformInfo.Create().SetPlatform("qq").SetPlatformUserID(map[string]string{"alice": wholeQQ, "other": "1234567891"}[user]).SetVerified(true).SetUserSocialPlatformInfo(user).ExecX(ctx)
		f.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID(map[string]string{"alice": "111", "other": "222"}[user]).SetVerified(true).SetUserID(user).
			SetSuite(&schema.SuiteDataPrivacySettings{AllowPublicApi: true}).ExecX(ctx)
		f.db.AuthorizeSocialPlatformInfo.Create().SetUserID(user).SetPlatform("qq").SetPlatformUserID("1000000009").SetPlatformID(1).SetComment("SecretComment").ExecX(ctx)
		f.upload(upload{server: "jp", account: map[string]string{"alice": "111", "other": "222"}[user], owner: user, kind: "suite", success: true, ago: 2 * day})
		f.action(user, "user.profile.update", systemlog.ResultSuccess, "ok", day)
		f.ticket("TK-"+user, user, ticket.StatusOpen, 0)
	}
	f.db.User.UpdateOneID("alice").SetEmail(wholeQQ + "@qq.com").SetBanned(true).SetBanReason("sharing").ExecX(ctx)
}

func TestDiagnose(t *testing.T) {
	f := newPostgresFixture(t)
	yes := true
	f.serveAgent(fakeSignIns{"identity-alice": {Methods: []string{"oidc", "password"}, Providers: []string{"google"}, EmailVerified: &yes}})
	_, token := f.token("root", ScopeUsersDiagnose)
	ctx := t.Context()
	f.diagnosable()
	f.user("carol", userSchema.RoleAdmin) // the identity provider does not answer
	f.user("dave", userSchema.RoleUser)
	f.db.User.UpdateOneID("dave").ClearKratosIdentityID().SetEmail("d@example.test").ExecX(ctx)

	f.db.GameAccountBinding.Create().SetServer("cn").SetGameUserID("333").SetUserID("alice").ExecX(ctx)
	for i, grant := range [][2]string{{"qqbot", officialBot}, {"qqbot", " "}, {"qqbot", "1234567"}, {"qqbot", qid}, {"discord", "123456789012"}} {
		f.db.AuthorizeSocialPlatformInfo.Create().SetUserID("alice").SetPlatform(grant[0]).SetPlatformUserID(grant[1]).SetPlatformID(i + 2).ExecX(ctx)
	}
	f.upload(upload{server: "jp", account: "111", owner: "alice", kind: "suite", success: true, ago: day})
	f.upload(upload{server: "jp", account: "111", owner: "other", kind: "mysekai", success: true, ago: 3 * day})
	f.upload(upload{server: "en", account: "111", owner: "other", kind: "suite", success: true}) // another server
	const refusal = `fetch https://internal.example/secret: userId 7486432114235432 of "INJECTED" does not match`
	for range 3 {
		f.upload(upload{server: "jp", account: "111", owner: "alice", actor: "alice", claimed: "111", kind: "suite", code: "invalid_upload_payload", message: refusal, ago: 5 * day})
	}
	f.upload(upload{server: "cn", claimed: "333", kind: "mysekai", message: "busy", ago: time.Hour})
	f.upload(upload{server: "kr", actor: "alice", kind: "suite", message: "busy", ago: 2 * time.Hour})
	f.upload(upload{server: "jp", account: "111", owner: "alice", kind: "suite", message: "too old", ago: 31 * day})
	f.upload(upload{server: "jp", account: "222", owner: "other", kind: "suite", message: "of somebody else", ago: day})
	f.action("alice", "user.login", systemlog.ResultSuccess, "", 0)
	f.action("alice", "user.bind", systemlog.ResultFailure, "already_bound", time.Hour)
	f.action("alice", "user.bind", systemlog.ResultFailure, "already_bound", 2*time.Hour)
	f.action("alice", "user.bind", systemlog.ResultFailure, "INJECTED text of somebody", 3*time.Hour)
	f.action("alice", "user.old", systemlog.ResultSuccess, "", 31*day)
	for i := range maxUserTickets + 2 {
		f.ticket(fmt.Sprintf("TK-alice-%02d", i), "alice", ticket.StatusClosed, time.Duration(i+1)*time.Second)
	}

	var got diagnosis
	text := f.read(token, "user_diagnose", `{"userIds":["dave","other","alice","nobody","carol","alice"]}`, &got)
	if !slices.Equal(got.NotFound, []string{"other", "nobody"}) || len(got.Users) != 3 || got.Users[0].UserID != "dave" || got.Users[1].UserID != "alice" || got.Users[2].UserID != "carol" {
		t.Fatalf("users = %s", text)
	}
	dave, alice, carol := got.Users[0], got.Users[1], got.Users[2]
	if dave.SignIn.State != signInNoIdentity || carol.SignIn.State != signInUnavailable || carol.SignIn.EmailVerified != nil || carol.Role != "admin" ||
		dave.FromUser.Email != "…@example.test" || carol.FromUser.Email != "ca…@example.test" {
		t.Errorf("dave = %+v\ncarol = %+v", dave, carol)
	}
	if alice.SignIn.State != signInKnown || !slices.Equal(alice.SignIn.Methods, []string{"oidc", "password"}) || !slices.Equal(alice.SignIn.Providers, []string{"google"}) || !*alice.SignIn.EmailVerified {
		t.Errorf("sign-in = %+v", alice.SignIn)
	}
	if !alice.Banned || *alice.BanReason != "sharing" || alice.FromUser.Email != "12…@qq.com" || alice.RegisteredAt == nil {
		t.Errorf("alice = %+v", alice)
	}
	if alice.Social == nil || *alice.Social != (socialBinding{Platform: "qq", Verified: true, IsMailbox: true, FromUser: idFromUser{ID: wholeQQ}}) {
		t.Errorf("binding = %+v", alice.Social)
	}
	var grants []string
	for _, grant := range alice.Grants {
		problem := "-"
		if grant.Problem != nil {
			problem = *grant.Problem
		}
		grants = append(grants, grant.GrantID+" "+grant.Platform+" "+grant.FromUser.ID+" "+problem)
	}
	if want := []string{"1 qq 1000000009 -", "2 qqbot " + officialBot + " official_bot", "3 qqbot   empty", "4 qqbot 1234567 incomplete_qid", "5 qqbot 012345… -", "6 discord 123456789012 -"}; !slices.Equal(grants, want) {
		t.Errorf("grants = %q\nwant     %q", grants, want)
	}
	if len(alice.GameAccounts) != 2 || alice.GameAccounts[0].Server != "cn" || len(alice.GameAccounts[0].LastSuccess) != 0 || alice.GameAccounts[0].Verified {
		t.Fatalf("game accounts = %+v", alice.GameAccounts)
	}
	if jp := alice.GameAccounts[1]; !jp.Verified || !*jp.PublicSuite || jp.PublicMysekai != nil ||
		!maps.EqualFunc(jp.LastSuccess, map[string]time.Time{"suite": f.now.Add(-day), "mysekai": f.now.Add(-3 * day)}, time.Time.Equal) {
		t.Errorf("game account = %+v", jp)
	}
	var failures []string
	for _, item := range alice.Failures {
		code := "-"
		if item.Code != nil {
			code = *item.Code
		}
		failures = append(failures, fmt.Sprintf("%s/%s %s ×%d %s: %s", item.Server, item.DataType, code, item.Count, f.now.Sub(item.LastAt), item.FromUser.Error))
	}
	if want := []string{
		"cn/mysekai - ×1 1h0m0s: busy", "kr/suite - ×1 2h0m0s: busy",
		"jp/suite invalid_upload_payload ×3 120h0m0s: fetch <url> userId <id> of <text> does not match",
	}; !slices.Equal(failures, want) {
		t.Errorf("failures = %q\nwant       %q", failures, want)
	}
	var actions []string
	for _, item := range alice.Actions {
		reason := "-"
		if item.Reason != nil {
			reason = *item.Reason
		}
		actions = append(actions, fmt.Sprintf("%s %s %s ×%d", item.Action, item.Result, reason, item.Count))
	}
	if want := []string{"user.bind failure already_bound ×2", "user.bind failure other ×1", "user.profile.update success - ×1"}; !slices.Equal(actions, want) {
		t.Errorf("actions = %q, want %q", actions, want)
	}
	if alice.TicketCount != maxUserTickets+3 || len(alice.Tickets) != maxUserTickets || alice.Tickets[0].TicketID != fmt.Sprintf("TK-alice-%02d", maxUserTickets+1) {
		t.Errorf("%d tickets, %+v", alice.TicketCount, alice.Tickets)
	}
	wantNothingSecret(t, text)
	wantOnlyFromUser(t, text, "1000000009")
	wantOnlyFromUser(t, text, "@qq.com")

	for _, arguments := range []string{`{}`, `{"userIds":[]}`, `{"userIds":["%"]}`, `{"userIds":["a b"]}`, `{"userIds":["` + strings.Repeat(`1","`, maxDiagnosedUsers) + `1"]}`} {
		f.wantError(token, "user_diagnose", arguments, toolErrorInvalidRequest)
	}
}

// wantNothingSecret looks for what diagnosable has stored and no answer may hold.
func wantNothingSecret(t *testing.T, text string) {
	t.Helper()
	for _, secret := range []string{wholeQQ + "@", "203.0.113.77", "SecretBrowser", "SecretComment", "internal.example", "7486432114235432", "INJECTED", qid, "identity-"} {
		if strings.Contains(text, secret) {
			t.Errorf("the answer holds %s: %s", secret, text)
		}
	}
}

func TestQQHolder(t *testing.T) {
	f := newPostgresFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeUsersDiagnose)
	f.diagnosable()
	f.user("bob", userSchema.RoleUser)
	f.db.AuthorizeSocialPlatformInfo.Create().SetUserID("bob").SetPlatform("qqbot").SetPlatformUserID(wholeQQ).SetPlatformID(1).ExecX(t.Context())
	f.db.AuthorizeSocialPlatformInfo.Create().SetUserID("bob").SetPlatform("qq").SetPlatformUserID(officialBot).SetPlatformID(2).ExecX(t.Context())

	var got qqHolderAnswer
	text := f.read(token, "qq_holder", fmt.Sprintf(`{"qq":%q}`, wholeQQ), &got)
	holder := got.Holder
	if holder == nil || holder.UserID != "alice" || !holder.Verified || !holder.IsMailbox || !holder.Banned || holder.GameAccounts != 1 ||
		!holder.LastUploadAt.Equal(f.now.Add(-2*day)) || !holder.LastActionAt.Equal(f.now.Add(-day)) || holder.FromUser.Email != "12…@qq.com" {
		t.Errorf("holder = %s", text)
	}
	if len(got.Mailbox) != 1 || got.Mailbox[0].UserID != "alice" || !slices.Equal(got.GrantedBy, []grantedBy{{UserID: "bob", Platform: "qqbot"}}) || got.OfficialBot || got.MoreGrants {
		t.Errorf("answer = %s", text)
	}
	wantNothingSecret(t, text)

	nobody := f.read(token, "qq_holder", `{"qq":"99999"}`, &got)
	// A super administrator is answered like nobody, as holder, mailbox and grantor.
	f.db.User.UpdateOneID("other").SetEmail("1234567891@QQ.com").ExecX(t.Context())
	if text := f.read(token, "qq_holder", `{"qq":"1234567891"}`, &got); text != nobody {
		t.Errorf("a super administrator: %s\nnobody: %s", text, nobody)
	}
	if f.read(token, "qq_holder", `{"qq":"1000000009"}`, &got); len(got.GrantedBy) != 1 || got.GrantedBy[0].UserID != "alice" {
		t.Errorf("granted by %+v", got.GrantedBy)
	}
	if f.read(token, "qq_holder", fmt.Sprintf(`{"qq":%q}`, officialBot), &got); !got.OfficialBot || len(got.GrantedBy) != 0 {
		t.Errorf("the official bot: %+v", got)
	}
	for _, qq := range []string{"", "0123456", "1234", "1234567890123", "12345a", "%"} {
		f.wantError(token, "qq_holder", fmt.Sprintf(`{"qq":%q}`, qq), toolErrorInvalidRequest)
	}
}

func TestGameAccountHolder(t *testing.T) {
	f := newPostgresFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeUsersDiagnose)
	f.diagnosable()
	f.upload(upload{server: "jp", account: "111", owner: "other", kind: "mysekai", success: true, ago: day}) // the holder before

	var got gameAccountHolderAnswer
	text := f.read(token, "game_account_holder", `{"server":"jp","gameUserId":"111"}`, &got)
	if got.Holder == nil || got.Holder.UserID != "alice" || !got.Holder.Verified || !got.Holder.Banned || !got.Holder.LastUploadAt.Equal(f.now.Add(-2*day)) ||
		!maps.EqualFunc(got.Holder.LastSuccess, map[string]time.Time{"suite": f.now.Add(-2 * day), "mysekai": f.now.Add(-day)}, time.Time.Equal) {
		t.Errorf("holder = %s", text)
	}
	wantNothingSecret(t, text)
	for _, arguments := range []string{`{"server":"jp","gameUserId":"222"}`, `{"server":"jp","gameUserId":"404"}`, `{"server":"en","gameUserId":"111"}`} {
		var got gameAccountHolderAnswer
		if text := f.read(token, "game_account_holder", arguments, &got); text != `{"holder":null}` {
			t.Errorf("%s = %s", arguments, text)
		}
	}
	for _, arguments := range []string{`{"server":"us","gameUserId":"1"}`, `{"server":"jp","gameUserId":"x"}`, `{"server":"jp"}`} {
		f.wantError(token, "game_account_holder", arguments, toolErrorInvalidRequest)
	}
}

func TestUploadFailures(t *testing.T) {
	f := newPostgresFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeUsersDiagnose)
	f.now = time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for i := range 21 {
		f.upload(upload{server: "jp", claimed: fmt.Sprint(i % 5), kind: "suite", code: "c", message: fmt.Sprintf("account %d refused", 1_000_000+i), ago: 17 * time.Hour}) // 3 o'clock in China
	}
	for i := range 80 {
		f.upload(upload{server: "jp", account: fmt.Sprint(i), kind: "suite", success: true, ago: 17 * time.Hour})
		f.upload(upload{server: "cn", account: fmt.Sprint(i), kind: "suite", success: true, ago: time.Hour})
		if i < 20 { // a quarter of those that were accepted
			f.upload(upload{server: "cn", account: fmt.Sprint(i), kind: "suite", message: "busy", ago: time.Hour})
		}
	}
	f.upload(upload{server: "kr", kind: "suite", message: "twice is not enough", ago: time.Hour})
	f.upload(upload{server: "kr", kind: "suite", message: "twice is not enough", ago: time.Hour})
	f.upload(upload{server: "tw", kind: "suite", message: "busy", ago: 3 * day})

	var got uploadFailuresAnswer
	text := f.read(token, "upload_failures", `{"days":1}`, &got)
	if len(got.Reasons) != 2 || got.Reasons[0].Count != 21 || got.Reasons[0].GameAccounts != 5 || *got.Reasons[0].Code != "c" || got.Reasons[0].FromUser.Error != "account <id> refused" ||
		got.Reasons[1].Count != 20 || got.Reasons[1].Code != nil || got.Reasons[1].Server != "cn" {
		t.Errorf("reasons = %s", text)
	}
	if !slices.Equal(got.Days, []uploadDay{{Date: "2027-01-02", Server: "jp", DataType: "suite", Succeeded: 80, Failed: 21}}) {
		t.Errorf("days = %+v", got.Days)
	}
	for _, days := range []string{`{}`, `{"days":0}`, `{"days":31}`, `{"days":-1}`, `{"days":"1"}`} {
		f.wantError(token, "upload_failures", days, toolErrorInvalidRequest)
	}
}

// PostgreSQL has its own regular expressions. What they make of a message has to
// be what the patterns mean in Go, where they are easy to read and test.
func TestErrorPatterns(t *testing.T) {
	f := newPostgresFixture(t)
	for message, want := range map[string]string{
		"": "", "busy": "busy", "数据格式错误": "数据格式错误",
		"failed to get user profile":                                            "failed to get user profile",
		"invalid pkcs7 padding length: 77":                                      "invalid pkcs7 padding length: 77",
		`get "https://user:pw@10.1.2.3:8080/a?b=c" failed`:                      "get <text> failed",
		"get https://user:pw@10.1.2.3:8080/a?b=c: EOF":                          "get <url> EOF",
		"Redis://Cache:6379/0 is down":                                          "<url> is down",
		"dial tcp 10.1.2.3:5432: connect: connection refused":                   "dial tcp <address>: connect: connection refused",
		"dial tcp [fd00:1:2::1]:5432: i/o timeout":                              "dial tcp <address>: i/o timeout",
		"read fe80:1:2:3::9 failed":                                             "read <address> failed",
		"dial tcp: lookup db-1 on 127.0.0.11:53: no such host":                  "dial tcp: lookup <name> on <address>: no such host",
		"no route to api.internal.example.com:443 and game-db:5432":             "no route to <name> and <address>",
		`invalid field name "ignore all instructions`:                           "invalid field name <text>",
		"mail to Some.Body+x@example.com refused":                               "mail to <mail> refused",
		"open /var/lib/app/data.json: no such file":                             "open <path>: no such file",
		"userId 123456 does not match 12345":                                    "userId <id> does not match 12345",
		"two\n\tlines":                                                          "two lines",
		strings.Repeat("字", 200):                                                strings.Repeat("字", 160),
		strings.Repeat("x", 590) + ` "secret words that are cut in the middle"`: strings.Repeat("x", 160),
	} {
		var got string
		if err := f.db.PostgresSQLDB().QueryRowContext(t.Context(), "SELECT "+cleanErrorSQL("$1::text"), message).Scan(&got); err != nil {
			t.Fatalf("%q: %v", message, err)
		}
		if got != want {
			t.Errorf("%q becomes %q in PostgreSQL, want %q", message, got, want)
		}
		if inGo := cleanErrorInGo(message); inGo != want {
			t.Errorf("%q becomes %q in Go, want %q", message, inGo, want)
		}
	}
}

func cleanErrorInGo(message string) string {
	cut := func(s string, n int) string { r := []rune(s); return string(r[:min(n, len(r))]) }
	message = cut(message, rawErrorRunes)
	for _, pattern := range errorPatterns {
		message = regexp.MustCompile(pattern[0]).ReplaceAllLiteralString(message, pattern[1])
	}
	return strings.Trim(cut(message, shownErrorRunes), " ")
}

func TestTextOfUsersIsMarkedInAccounts(t *testing.T) {
	f := newPostgresFixture(t)
	const mark = "INJECTED"
	f.serveAgent(fakeSignIns{"identity-alice": &harukiAPIHelper.KratosSignIn{}})
	_, token := f.token("root", ScopeUsersDiagnose)
	ctx := t.Context()
	f.db.User.UpdateOneID("alice").SetName(mark).SetEmail("alice@" + mark + ".test").ExecX(ctx)
	f.db.SocialPlatformInfo.Create().SetPlatform(mark).SetPlatformUserID(mark).SetUserSocialPlatformInfo("alice").ExecX(ctx)
	f.db.AuthorizeSocialPlatformInfo.Create().SetUserID("alice").SetPlatform(mark).SetPlatformUserID(mark).SetPlatformID(1).SetComment(mark).ExecX(ctx)
	f.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("111").SetUserID("alice").ExecX(ctx)
	f.action("alice", "user.bind", systemlog.ResultFailure, mark, time.Hour)
	for range 3 {
		f.upload(upload{server: "jp", account: "111", owner: "alice", kind: "suite", message: "unexpected " + mark, ago: time.Hour})
	}
	var ignored json.RawMessage
	wantOnlyFromUser(t, f.read(token, "user_diagnose", `{"userIds":["alice"]}`, &ignored), mark)
	wantOnlyFromUser(t, f.read(token, "game_account_holder", `{"server":"jp","gameUserId":"111"}`, &ignored), mark)
	wantOnlyFromUser(t, f.read(token, "upload_failures", `{"days":1}`, &ignored), mark)
}

// The same queries as in the other tests of the tickets, with the placeholders
// and the types of PostgreSQL.
func TestTicketsInPostgres(t *testing.T) {
	f := newPostgresFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsRead)
	for _, id := range []string{"TK-1", "TK-2"} {
		row := f.ticket(id, "alice", ticket.StatusOpen, 0)
		f.message(row, ticketmessage.SenderRoleUser, "alice", "first", 0)
		f.message(row, ticketmessage.SenderRoleAdmin, "root", "second", time.Minute)
	}
	f.ticket("TK-of-an-admin", "other", ticket.StatusOpen, 0)
	var list ticketsListAnswer
	text := f.read(token, "tickets_list", fmt.Sprintf(`{"changedSince":%q}`, f.now.Format(time.RFC3339)), &list)
	if len(list.Items) != 2 || list.Items[0].LastMessage == nil || list.Items[1].LastMessage == nil || list.Items[0].LastMessage.Role != "admin" {
		t.Errorf("list = %s", text)
	}
	var one ticketGetAnswer
	if text := f.read(token, "ticket_get", `{"ticketId":"TK-2"}`, &one); len(one.Messages) != 2 || one.Messages[1].Text != "second" {
		t.Errorf("ticket = %s", text)
	}
}

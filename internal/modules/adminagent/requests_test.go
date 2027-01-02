package adminagent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/adminagentrequest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
)

// household adds the user a<n>, who has a bit of everything that a request can
// be about, and b<n>, who has nothing. Their numbers all end in n.
func (f *fixture) household(n int) (a, b string) {
	f.Helper()
	a, b = fmt.Sprintf("a%d", n), fmt.Sprintf("b%d", n)
	ctx := f.Context()
	f.user(a, userSchema.RoleUser)
	f.user(b, userSchema.RoleUser)
	f.db.SocialPlatformInfo.Create().SetPlatform("qq").SetPlatformUserID(numbered("20000", n)).SetVerified(true).SetUserSocialPlatformInfo(a).ExecX(ctx)
	f.db.AuthorizeSocialPlatformInfo.Create().SetUserID(a).SetPlatform("qqbot").SetPlatformUserID(numbered("30000", n)).SetPlatformID(1).ExecX(ctx)
	f.db.AuthorizeSocialPlatformInfo.Create().SetUserID(a).SetPlatform("discord").SetPlatformUserID(numbered("40000", n)).SetPlatformID(2).ExecX(ctx)
	f.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID(numbered("50000", n)).SetVerified(true).SetIsDefault(true).SetUserID(a).ExecX(ctx)
	return a, b
}

func numbered(prefix string, n int) string { return fmt.Sprintf("%s%03d", prefix, n) }

// proposalOf is the input of action_request for the household n.
func proposalOf(kind string, n int) string {
	target := map[string]string{
		"clear_qq_binding":      `{"userId":"a%[1]d","qq":"20000%03[1]d"}`,
		"delete_bot_grant":      `{"userId":"a%[1]d","grantId":"1"}`,
		"reassign_game_account": `{"server":"jp","gameUserId":"50000%03[1]d","fromUserId":"a%[1]d","toUserId":"b%[1]d"}`,
		"unbind_game_account":   `{"server":"jp","gameUserId":"50000%03[1]d","userId":"a%[1]d"}`,
		"set_cn_mysekai_upload": `{"userId":"a%[1]d","allow":true}`,
	}[kind]
	return fmt.Sprintf(`{"type":%q,"target":%s,"reason":"asked for it","evidence":"showed the account"}`, kind, fmt.Sprintf(target, n))
}

// propose stores a request and returns its ID.
func (f *fixture) propose(token, arguments string) string {
	f.Helper()
	var item proposedItem
	f.read(token, "action_request", arguments, &item)
	return item.RequestID
}

func (f *fixture) request(id string) *postgresql.AdminAgentRequest {
	f.Helper()
	row, err := f.requests.own(f.Context(), "root", id)
	if err != nil {
		f.Fatalf("request %s: %v", id, err)
	}
	return row
}

func (f *fixture) decide(userID, id, how, body string) (int, map[string]any) {
	f.Helper()
	resp, data := f.admin(userID, http.MethodPost, "/requests/"+id+"/"+how, body)
	return resp.StatusCode, data
}

func TestProposalsThatAreRefused(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", scopes...)
	f.household(1)
	f.household(2)
	f.db.User.UpdateOneID("b2").SetBanned(true).ExecX(t.Context())
	f.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("999").SetUserID("other").ExecX(t.Context())
	f.db.AuthorizeSocialPlatformInfo.Create().SetUserID("a2").SetPlatform("qqbot").SetPlatformUserID(strings.Repeat("9", 129)).SetPlatformID(3).ExecX(t.Context())
	f.ticket("TK-1", "alice", ticket.StatusOpen, 0)
	f.ticket("TK-secret", "other", ticket.StatusOpen, 0)

	with := func(kind, old, new string) string {
		body := proposalOf(kind, 1)
		if !strings.Contains(body, old) {
			t.Fatalf("%s has no %s", body, old)
		}
		return strings.Replace(body, old, new, 1)
	}
	elevenTickets := `,"ticketIds":["` + strings.Join(strings.Split("abcdefghijk", ""), `","`) + `"]}`
	for code, refused := range map[string][]string{
		toolErrorInvalidRequest: {
			`{}`, `{"type":"ban_user","target":{"userId":"a1"},"reason":"x"}`, `{"type":"clear_qq_binding","target":{},"reason":"x"}`,
			// Each type takes its own fields, all of them, and no others.
			with("clear_qq_binding", `,"qq":"20000001"`, ``),
			with("clear_qq_binding", `"qq":`, `"allow":true,"qq":`),
			with("delete_bot_grant", `"grantId":"1"`, `"grantId":"1","qq":"20000001"`),
			with("delete_bot_grant", `"userId":"a1",`, ``),
			with("reassign_game_account", `,"toUserId":"b1"`, ``),
			with("reassign_game_account", `"toUserId"`, `"userId":"a1","toUserId"`),
			with("unbind_game_account", `"server":"jp",`, ``),
			with("unbind_game_account", `"userId"`, `"fromUserId"`),
			with("set_cn_mysekai_upload", `,"allow":true`, ``),
			// A name or a platform is for the backend to find.
			with("set_cn_mysekai_upload", `"allow"`, `"userName":"somebody","allow"`),
			with("delete_bot_grant", `"grantId"`, `"platform":"qq","grantId"`),
			with("set_cn_mysekai_upload", `"reason"`, `"state":"done","reason"`),
			// Identifiers have a form.
			with("clear_qq_binding", `"20000001"`, `"020000001"`), with("clear_qq_binding", `"a1"`, `"a1 "`), with("clear_qq_binding", `"a1"`, `"a%"`),
			with("delete_bot_grant", `"1"`, `"0"`), with("delete_bot_grant", `"1"`, `"01"`), with("delete_bot_grant", `"1"`, `"+1"`), with("delete_bot_grant", `"1"`, `"99999999999999999999"`),
			with("reassign_game_account", `"toUserId":"b1"`, `"toUserId":"a1"`), with("unbind_game_account", `"jp"`, `"xx"`), with("unbind_game_account", `"50000001"`, `"5x"`),
			// Texts.
			with("set_cn_mysekai_upload", `"asked for it"`, `""`), with("set_cn_mysekai_upload", `"asked for it"`, `" \n "`),
			with("set_cn_mysekai_upload", `"asked for it"`, `"`+strings.Repeat("字", 501)+`"`), with("set_cn_mysekai_upload", `"asked for it"`, `"a\tb"`),
			with("set_cn_mysekai_upload", `"asked for it"`, `"a\u0000b"`), with("set_cn_mysekai_upload", `"asked for it"`, `"a\u202eb"`),
			with("set_cn_mysekai_upload", `"showed the account"`, `"`+strings.Repeat("字", 2001)+`"`), with("set_cn_mysekai_upload", `"showed the account"`, `"a\u2066b"`),
			with("reassign_game_account", `"showed the account"`, `" "`), with("unbind_game_account", `,"evidence":"showed the account"`, ``),
			with("set_cn_mysekai_upload", `"}`, `"`+elevenTickets), with("set_cn_mysekai_upload", `"}`, `","ticketIds":["TK-1","%"]}`),
			strings.Replace(proposalOf("delete_bot_grant", 2), `"1"`, `"3"`, 1), // too long to be shown
		},
		toolErrorNotFound: {
			with("set_cn_mysekai_upload", `"}`, `","ticketIds":["TK-1","TK-2"]}`),
			with("set_cn_mysekai_upload", `"}`, `","ticketIds":["TK-secret"]}`),
		},
		string(adminagentrequest.ResultReasonUserUnavailable): {
			with("clear_qq_binding", `"a1"`, `"nobody"`), with("clear_qq_binding", `"a1"`, `"other"`), with("clear_qq_binding", `"a1"`, `"root"`),
			proposalOf("reassign_game_account", 2), with("reassign_game_account", `"b1"`, `"other"`),
			with("unbind_game_account", `"50000001","userId":"a1"`, `"999","userId":"other"`),
		},
		string(adminagentrequest.ResultReasonTargetGone): {
			with("clear_qq_binding", `"a1"`, `"b1"`), with("delete_bot_grant", `"1"`, `"3"`), with("unbind_game_account", `"50000001"`, `"1"`),
		},
		string(adminagentrequest.ResultReasonValueChanged): {
			with("clear_qq_binding", `"20000001"`, `"20000002"`), with("unbind_game_account", `"a1"`, `"b1"`), with("set_cn_mysekai_upload", `true`, `false`),
			with("unbind_game_account", `"50000001"`, `"999"`), // whose it is, is not said
		},
	} {
		for _, arguments := range refused {
			f.wantError(token, "action_request", arguments, code)
		}
	}
	if n := f.db.AdminAgentRequest.Query().CountX(t.Context()); n != 0 {
		t.Errorf("%d requests were stored", n)
	}
	for _, key := range f.redis.Keys() {
		if strings.Contains(key, "agent:request") {
			t.Errorf("a refused proposal counts: %s", key)
		}
	}

	// The longest texts, more than one line, and a ticket named twice.
	id := f.propose(token, with("set_cn_mysekai_upload", `"asked for it","evidence":"showed the account"}`,
		`" `+strings.Repeat("字", 498)+`\nb ","evidence":"`+strings.Repeat("字", 2000)+`","ticketIds":["TK-1","TK-1"]}`))
	if row := f.request(id); row.Reason != strings.Repeat("字", 498)+"\nb" || !slices.Equal(row.TicketIds, []string{"TK-1"}) {
		t.Errorf("stored %+v", row)
	}
}

func TestAProposalChangesNothing(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	row, token := f.token("root", ScopeRequestsCreate)
	f.household(1)
	var item proposedItem
	text := f.read(token, "action_request", proposalOf("set_cn_mysekai_upload", 1), &item)
	want := fmt.Sprintf(`{"requestId":%q,"type":"set_cn_mysekai_upload","target":{"userId":"a1","allow":true},"ticketIds":[],"state":"pending","resultReason":null,"note":null,"createdAt":%q,"expiresAt":%q,"decidedAt":null}`,
		item.RequestID, f.now.Format(time.RFC3339), f.now.Add(72*time.Hour).Format(time.RFC3339))
	if text != want {
		t.Errorf("answer = %s\nwant     %s", text, want)
	}
	if f.db.User.GetX(t.Context(), "a1").AllowCnMysekai {
		t.Error("the change is made already")
	}
	audits := f.audits(auditRequestCreate)
	if len(audits) != 1 || *audits[0].ActorUserID != "root" || *audits[0].TargetType != auditTargetRequest || *audits[0].TargetID != item.RequestID || audits[0].Result != systemlog.ResultSuccess {
		t.Fatalf("audits = %+v", audits)
	}
	metadata, _ := json.Marshal(audits[0].Metadata)
	if want := fmt.Sprintf(`{"agentRequestID":%s,"target":{"allow":true,"userId":"a1"},"type":"set_cn_mysekai_upload","viaAgent":{"tokenId":%q,"tokenName":"laptop"}}`, item.RequestID, row.ID); string(metadata) != want {
		t.Errorf("metadata = %s\nwant       %s", metadata, want)
	}
}

func TestOneRequestForATarget(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeRequestsCreate)
	_, second := f.token("second", ScopeRequestsCreate)
	f.household(1)

	id := f.propose(token, proposalOf("reassign_game_account", 1))
	// The same account in another way, and for another administrator.
	f.wantError(token, "action_request", proposalOf("unbind_game_account", 1), toolErrorAlreadyPending)
	f.wantError(second, "action_request", proposalOf("reassign_game_account", 1), toolErrorAlreadyPending)
	// Another grant of the same user is another target.
	f.propose(token, proposalOf("delete_bot_grant", 1))
	f.propose(token, strings.Replace(proposalOf("delete_bot_grant", 1), `"1"`, `"2"`, 1))

	if status, _ := f.decide("root", id, "reject", ``); status != http.StatusOK {
		t.Fatalf("reject: %d", status)
	}
	id = f.propose(second, proposalOf("unbind_game_account", 1))

	// One that has expired does not stand in the way either.
	f.now = f.now.Add(requestLifetime - time.Second)
	f.wantError(token, "action_request", proposalOf("unbind_game_account", 1), toolErrorAlreadyPending)
	f.now = f.now.Add(time.Second)
	f.propose(token, proposalOf("unbind_game_account", 1))
	if row := f.db.AdminAgentRequest.Query().Where(adminagentrequest.StateEQ(adminagentrequest.StateExpired)).OnlyX(t.Context()); strconv.Itoa(row.ID) != id {
		t.Errorf("expired is %d, want %s", row.ID, id)
	}
}

func TestTwentyRequestsADay(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeRequestsCreate)
	_, token2 := f.token("root", ScopeRequestsCreate)
	_, second := f.token("second", ScopeRequestsCreate)
	for n := range requestLimit + 1 {
		f.household(n)
	}
	for n := range requestLimit {
		f.propose([]string{token, token2}[n%2], proposalOf("set_cn_mysekai_upload", n))
	}
	if problem := f.wantError(token2, "action_request", proposalOf("set_cn_mysekai_upload", requestLimit), toolErrorRateLimited); problem.RetryAfterSeconds != 24*3600 {
		t.Errorf("retry after %d", problem.RetryAfterSeconds)
	}
	f.propose(second, proposalOf("set_cn_mysekai_upload", requestLimit))
	if n := f.db.AdminAgentRequest.Query().CountX(t.Context()); n != requestLimit+1 {
		t.Errorf("%d requests", n)
	}
}

// The reads of the agent are counted by the same store, so the service is asked
// itself here.
func TestNoRequestWithoutTheCounter(t *testing.T) {
	f := newFixture(t)
	row, _ := f.token("root", ScopeRequestsCreate)
	f.household(1)
	var in actionRequestInput
	if err := json.Unmarshal([]byte(proposalOf("clear_qq_binding", 1)), &in); err != nil {
		t.Fatal(err)
	}
	f.redis.Close()
	_, err := f.requests.create(t.Context(), row, "super_admin", in, nil)
	if problem, ok := err.(*toolError); !ok || problem.Code != toolErrorUnavailable {
		t.Errorf("err = %v", err)
	}
	if n := f.db.AdminAgentRequest.Query().CountX(t.Context()); n != 0 {
		t.Errorf("%d requests were stored", n)
	}
}

func TestRequestsOfOthersDoNotExist(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeRequestsCreate)
	_, second := f.token("second", ScopeRequestsCreate)
	f.household(1)
	id := f.propose(token, proposalOf("set_cn_mysekai_upload", 1))
	for _, how := range []string{"approve", "reject"} {
		for _, asked := range []string{id, "0", "-1", "x", "99999999999999999999"} {
			if status, data := f.decide("second", asked, how, ``); status != http.StatusNotFound || data["code"] != codeRequestNotFound {
				t.Errorf("%s %s: %d %v", how, asked, status, data)
			}
		}
		if status, data := f.decide("other", id, how, ``); status != http.StatusForbidden || data["code"] != codeAgentNotAllowed {
			t.Errorf("%s by somebody outside the list: %d %v", how, status, data)
		}
	}
	if row := f.request(id); row.State != adminagentrequest.StatePending || f.db.User.GetX(t.Context(), "a1").AllowCnMysekai {
		t.Errorf("request = %+v", row)
	}
	if _, data := f.admin("second", http.MethodGet, "/requests", ""); data["total"] != 0.0 {
		t.Errorf("list of second = %v", data)
	}
	var list actionRequestsListAnswer
	if f.read(second, "action_requests_list", `{}`, &list); list.Total != 0 || list.Items == nil {
		t.Errorf("list for the agent of second = %+v", list)
	}
	if refused := f.audits(auditRequestApprove); len(refused) != 5 || refused[0].Result != systemlog.ResultFailure || refused[0].Metadata["reason"] != codeRequestNotFound {
		t.Errorf("audits = %+v", refused)
	}
}

func TestReject(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeRequestsCreate)
	f.household(1)
	id := f.propose(token, proposalOf("set_cn_mysekai_upload", 1))
	for _, body := range []string{`{"note":"` + strings.Repeat("字", 501) + `"}`, `{"note":"a\u202eb"}`, `{"note":"a\u0000"}`, `{"note":1}`, `{`} {
		if status, data := f.decide("root", id, "reject", body); status != http.StatusBadRequest || data["code"] != codeInvalidRequest {
			t.Errorf("%s: %d %v", body, status, data)
		}
	}
	f.now = f.now.Add(time.Hour)
	status, data := f.decide("root", id, "reject", `{"note":" not\nhim "}`)
	if status != http.StatusOK || data["state"] != "rejected" || data["note"] != "not\nhim" || data["decidedAt"] != f.now.Format(time.RFC3339) || data["stillMatches"] != nil || data["resultReason"] != nil {
		t.Errorf("%d %v", status, data)
	}
	var list actionRequestsListAnswer
	f.read(token, "action_requests_list", `{"state":"closed"}`, &list)
	if len(list.Items) != 1 || list.Items[0].RequestID != id || *list.Items[0].Note != "not\nhim" || !list.Items[0].DecidedAt.Equal(f.now) {
		t.Errorf("the agent sees %+v", list)
	}
	for _, how := range []string{"reject", "approve"} {
		if status, data := f.decide("root", id, how, `{"note":"other"}`); status != http.StatusConflict || data["code"] != codeRequestNotPending {
			t.Errorf("%s again: %d %v", how, status, data)
		}
	}
	if row := f.request(id); *row.Note != "not\nhim" || row.State != adminagentrequest.StateRejected || f.db.User.GetX(t.Context(), "a1").AllowCnMysekai {
		t.Errorf("request = %+v", row)
	}
	audits := f.audits(auditRequestReject)
	if len(audits) != 2 || audits[0].Result != systemlog.ResultSuccess || audits[0].Metadata["viaAgent"] == nil || audits[1].Metadata["reason"] != codeRequestNotPending || strings.Contains(fmt.Sprint(audits[0].Metadata), "him") {
		t.Errorf("audits = %+v", audits)
	}
	// Without a note, and without a body.
	id = f.propose(token, proposalOf("set_cn_mysekai_upload", 1))
	if status, data := f.decide("root", id, "reject", ``); status != http.StatusOK || data["note"] != nil {
		t.Errorf("without a note: %d %v", status, data)
	}
}

func TestExpiredRequests(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeRequestsCreate)
	f.household(1)
	id := f.propose(token, proposalOf("set_cn_mysekai_upload", 1))
	count := func(state string) any {
		_, data := f.admin("root", http.MethodGet, "/requests?state="+state, "")
		return data["total"]
	}
	f.now = f.now.Add(requestLifetime - time.Second)
	if count("pending") != 1.0 || count("closed") != 0.0 {
		t.Error("the request is over too early")
	}
	f.now = f.now.Add(time.Second)
	if count("pending") != 0.0 || count("closed") != 1.0 {
		t.Error("the request is not over")
	}
	for _, how := range []string{"approve", "reject"} {
		if status, data := f.decide("root", id, how, ``); status != http.StatusConflict || data["code"] != codeRequestNotPending {
			t.Errorf("%s: %d %v", how, status, data)
		}
	}
	if f.db.User.GetX(t.Context(), "a1").AllowCnMysekai {
		t.Error("an expired request was carried out")
	}
	_, data := f.admin("root", http.MethodGet, "/requests?state=closed", "")
	if item := data["items"].([]any)[0].(map[string]any); item["state"] != "expired" || item["decidedAt"] != nil || item["stillMatches"] != nil || fmt.Sprint(item["facts"]) != "map[userBanned:<nil>]" {
		t.Errorf("item = %v", item)
	}
	var list actionRequestsListAnswer
	if f.read(token, "action_requests_list", `{"state":"closed"}`, &list); list.Items[0].State != adminagentrequest.StateExpired {
		t.Errorf("the agent sees %+v", list)
	}
	f.wantError(token, "action_requests_list", `{"state":"expired"}`, toolErrorInvalidRequest)
	for _, query := range []string{"state=done", "page=0", "page_size=201", "page_size=x"} {
		if resp, data := f.admin("root", http.MethodGet, "/requests?"+query, ""); resp.StatusCode != http.StatusBadRequest || data["code"] != codeInvalidRequest {
			t.Errorf("%s: %d %v", query, resp.StatusCode, data)
		}
	}
}

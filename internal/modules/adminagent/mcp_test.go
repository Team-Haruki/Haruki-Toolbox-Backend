package adminagent

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ticketsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickets"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"

	"github.com/gofiber/fiber/v3"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeSignIns answers for the identity provider. An identity that is not in it
// cannot be read.
type fakeSignIns map[string]*harukiAPIHelper.KratosSignIn

func (f fakeSignIns) KratosSignIn(_ context.Context, identityID string) (*harukiAPIHelper.KratosSignIn, error) {
	if signIn := f[identityID]; signIn != nil {
		return signIn, nil
	}
	return nil, fmt.Errorf("no answer about %s", identityID)
}

func (f fakeSignIns) KratosMails(_ context.Context, identityID string, _ int) (string, []harukiAPIHelper.KratosMail, error) {
	return "", nil, fmt.Errorf("no answer about %s", identityID)
}

// serveAgent registers the entrance of the agent.
func (f *fixture) serveAgent(identities IdentityReader) *agentServer {
	f.Helper()
	tickets := ticketsModule.NewService(f.db, nil)
	agent := newAgentServer(f.helper, f.tokens.config, tickets, ticketsModule.NewAdminReplies(tickets, f.helper.SMTPClient, ticketsModule.NotificationConfig{}), f.requests, identities, func() time.Time { return f.now })
	registerMCP(f.helper, f.tokens, agent)
	return agent
}

func mcpRequest(token string, body io.Reader) *http.Request {
	req := httptest.NewRequest(http.MethodPost, MCPPath, body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "agent-test")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func (f *fixture) send(req *http.Request) (int, string) {
	f.Helper()
	resp := f.do(req)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		f.Fatal(err)
	}
	if resp.StatusCode == http.StatusOK && (resp.Header.Get("Content-Type") != "application/json" || resp.Header.Get("Cache-Control") != "no-store") {
		f.Errorf("headers = %v", resp.Header)
	}
	return resp.StatusCode, string(body)
}

func toolCallBody(tool, arguments string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, arguments)
}

// call uses a tool and returns the JSON document it answers with.
func (f *fixture) call(token, tool, arguments string) (answer string, failed bool) {
	f.Helper()
	status, body := f.send(mcpRequest(token, strings.NewReader(toolCallBody(tool, arguments))))
	var message struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &message); err != nil || status != http.StatusOK || len(message.Result.Content) != 1 {
		f.Fatalf("%s %s answers %d %s", tool, arguments, status, body)
	}
	return message.Result.Content[0].Text, message.Result.IsError
}

// read is call for an answer that has to be one.
func (f *fixture) read(token, tool, arguments string, answer any) string {
	f.Helper()
	text, failed := f.call(token, tool, arguments)
	if failed {
		f.Fatalf("%s %s fails: %s", tool, arguments, text)
	}
	if err := json.Unmarshal([]byte(text), answer); err != nil {
		f.Fatalf("%s answers %s: %v", tool, text, err)
	}
	return text
}

// wantError is call for an answer that has to be this error.
func (f *fixture) wantError(token, tool, arguments, code string) toolError {
	f.Helper()
	text, failed := f.call(token, tool, arguments)
	var problem toolError
	if err := json.Unmarshal([]byte(text), &problem); err != nil || !failed || problem.Code != code {
		f.Fatalf("%s %s = %s (error %v), want %s", tool, arguments, text, failed, code)
	}
	return problem
}

var toolArguments = map[string]string{
	"status":               `{}`,
	"tickets_list":         `{}`,
	"ticket_get":           `{"ticketId":"TK-1"}`,
	"ticket_replies_check": `{"replies":[{"ticketId":"TK-1","expectedLastMessageId":"1","text":"x"}]}`,
	"ticket_replies_send":  `{"checkId":"x","replies":[{"ticketId":"TK-1","expectedLastMessageId":"1","text":"x"}]}`,
	"user_diagnose":        `{"userIds":["1"]}`,
	"qq_holder":            `{"qq":"10001"}`,
	"game_account_holder":  `{"server":"jp","gameUserId":"1"}`,
	"upload_failures":      `{"days":1}`,
	"upload_trace":         `{"userId":"1"}`,
	"mail_trace":           `{"userId":"1"}`,
	"action_request":       `{"type":"set_cn_mysekai_upload","target":{"userId":"1","allow":true},"reason":"asked for it"}`,
	"action_requests_list": `{}`,
}

// A client of the official library, over a real connection.
func TestOfficialClient(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsRead, ScopeUsersDiagnose)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() { _ = f.app.Shutdown() })

	connect := func(token string) (*mcp.ClientSession, error) {
		return mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{
			Endpoint:             "http://" + listener.Addr().String() + MCPPath,
			HTTPClient:           &http.Client{Transport: bearer(token), Timeout: 10 * time.Second},
			DisableStandaloneSSE: true,
			MaxRetries:           -1,
		}, nil)
	}
	if session, err := connect("hta_wrong"); err == nil {
		_ = session.Close()
		t.Fatal("connected with a wrong token")
	}
	session, err := connect(token)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	// Tools are all that it offers.
	offers, _ := json.Marshal(session.InitializeResult().Capabilities)
	if got := session.InitializeResult(); got.Instructions != serverInstructions || string(offers) != `{"tools":{"listChanged":true}}` {
		t.Fatalf("initialize = %+v, %s", got, offers)
	}
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		if tool.Annotations == nil || tool.Description == "" {
			t.Fatalf("%s has no annotations or no description", tool.Name)
		}
		hints, asks := tool.Annotations, tool.Meta["anthropic/requiresUserInteraction"] == true
		destroys := hints.DestructiveHint == nil || *hints.DestructiveHint
		right := hints.ReadOnlyHint && len(tool.Meta) == 0
		switch tool.Name {
		case "ticket_replies_send": // what makes clients ask the person every time
			right = !hints.ReadOnlyHint && destroys && asks
		case "action_request": // it writes, and nothing is lost by it
			right = !hints.ReadOnlyHint && !destroys && len(tool.Meta) == 0
		}
		if !right {
			t.Errorf("%s has the hints %+v, %v", tool.Name, hints, tool.Meta)
		}
	}
	want := make([]string, 0, len(toolArguments))
	for name := range toolArguments {
		want = append(want, name)
	}
	if slices.Sort(want); !slices.Equal(names, want) {
		t.Fatalf("tools = %q, want %q", names, want)
	}
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "status", Arguments: map[string]any{}})
	if err != nil || result.IsError {
		t.Fatalf("status = %+v, %v", result, err)
	}
}

type bearer string

func (b bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(req)
}

func TestStatusTool(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsRead)
	f.now = f.now.Add(time.Hour)
	var answer statusAnswer
	f.read(token, "status", `{}`, &answer)
	text := f.read(token, "status", `{}`, &answer)
	if answer.TokenName != "laptop" || !slices.Equal(answer.Scopes, []string{"tickets:read"}) ||
		answer.RemainingSeconds != int64((tokenLifetime-time.Hour).Seconds()) || answer.Reads != (quotaAnswer{Limit: 120, WindowSeconds: 60, Remaining: 118}) {
		t.Fatalf("status = %s", text)
	}
	if strings.Contains(text, token) {
		t.Fatal("status shows the token")
	}
}

// The entrance looks at the token only, and checks it on every request.
func TestAgentEntranceNeedsAToken(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	row, token := f.token("root", ScopeTicketsRead, ScopeUsersDiagnose)
	other, _ := newToken()
	refused := func(what, token string) {
		t.Helper()
		req := mcpRequest(token, strings.NewReader(toolCallBody("status", `{}`)))
		// What stands for a session elsewhere.
		req.Header.Set("Cookie", "ory_kratos_session=x")
		req.Header.Set("X-Kratos-Identity-Id", "identity-root")
		req.Header.Set("X-User-Id", "root")
		if status, body := f.send(req); status != http.StatusUnauthorized || body != `{"error":"unauthorized"}` {
			t.Errorf("%s: %d %s", what, status, body)
		}
	}
	refused("no token", "")
	refused("malformed token", "hta_x")
	refused("unknown token", other)
	allowed := func() {
		t.Helper()
		if _, failed := f.call(token, "status", `{}`); failed {
			t.Error("a good token is refused")
		}
	}
	allowed()
	for what, change := range map[string]func(*postgresql.UserUpdateOne, bool){
		"banned owner": func(u *postgresql.UserUpdateOne, bad bool) { u.SetBanned(bad) },
		"demoted owner": func(u *postgresql.UserUpdateOne, bad bool) {
			u.SetRole(map[bool]userSchema.Role{true: userSchema.RoleAdmin, false: userSchema.RoleSuperAdmin}[bad])
		},
	} {
		for _, bad := range []bool{true, false} {
			update := f.db.User.UpdateOneID("root")
			change(update, bad)
			update.ExecX(t.Context())
			if bad {
				refused(what, token)
			} else {
				allowed()
			}
		}
	}
	before := f.now
	f.now = f.now.Add(tokenLifetime)
	refused("expired token", token)
	f.now = before
	allowed()
	if _, _, err := f.tokens.revoke(t.Context(), "root", row.ID); err != nil {
		t.Fatal(err)
	}
	refused("revoked token", token)
}

func TestRequestsTheEntranceRefuses(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsRead)
	good := toolCallBody("status", `{}`)
	var packed bytes.Buffer
	writer := gzip.NewWriter(&packed)
	_, _ = writer.Write([]byte(good))
	_ = writer.Close()
	for name, tc := range map[string]struct {
		body   string
		change func(*http.Request)
		status int
	}{
		"page of a website":   {good, func(r *http.Request) { r.Header.Set("Origin", "https://toolbox.example.test") }, http.StatusForbidden},
		"no page at all":      {good, func(r *http.Request) { r.Header.Set("Origin", "null") }, http.StatusForbidden},
		"read by GET":         {good, func(r *http.Request) { r.Method = http.MethodGet }, http.StatusMethodNotAllowed},
		"DELETE":              {good, func(r *http.Request) { r.Method = http.MethodDelete }, http.StatusMethodNotAllowed},
		"too large":           {`"` + strings.Repeat("x", MCPRequestBodyLimit) + `"`, nil, http.StatusRequestEntityTooLarge},
		"no JSON":             {good[:20], nil, http.StatusBadRequest},
		"nested without end":  {strings.Repeat("[", 100_000) + strings.Repeat("]", 100_000), nil, http.StatusBadRequest},
		"packed":              {packed.String(), func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") }, http.StatusBadRequest},
		"a form":              {good, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, http.StatusUnsupportedMediaType},
		"no streams accepted": {good, func(r *http.Request) { r.Header.Set("Accept", "application/json") }, http.StatusBadRequest},
	} {
		req := mcpRequest(token, strings.NewReader(tc.body))
		if tc.change != nil {
			tc.change(req)
		}
		if status, body := f.send(req); status != tc.status {
			t.Errorf("%s: %d %s, want %d", name, status, body, tc.status)
		}
	}
	if n := len(f.audits(auditToolCall)); n != 0 {
		t.Fatalf("%d calls reached a tool", n)
	}
}

func TestToolsNeedTheirScope(t *testing.T) {
	f := newFixture(t)
	agent := f.serveAgent(fakeSignIns{})
	_, tickets := f.token("root", ScopeTicketsRead)
	_, diagnose := f.token("root", ScopeUsersDiagnose)
	_, reply := f.token("second", ScopeTicketsReply)
	_, propose := f.token("second", ScopeRequestsCreate)
	tokens := map[Scope]string{ScopeTicketsRead: tickets, ScopeUsersDiagnose: diagnose, ScopeTicketsReply: reply, ScopeRequestsCreate: propose}
	refusals := 0
	for tool, arguments := range toolArguments {
		scope, known := agent.scopes[tool]
		if !known {
			t.Fatalf("%s does not exist", tool)
		}
		if (scope == "") != (tool == "status") {
			t.Errorf("%s needs the scope %q", tool, scope)
		}
		for holds, token := range tokens {
			if scope != "" && holds != scope {
				if problem := f.wantError(token, tool, arguments, toolErrorScopeMissing); problem.Scope != scope {
					t.Errorf("%s names the scope %q", tool, problem.Scope)
				}
				refusals++
			} else if text, _ := f.call(token, tool, arguments); strings.Contains(text, toolErrorScopeMissing) {
				t.Errorf("%s with its scope: %s", tool, text)
			}
		}
	}
	audited := 0
	for _, entry := range f.audits(auditToolCall) {
		if entry.Metadata["reason"] == toolErrorScopeMissing && entry.Result == systemlog.ResultFailure {
			audited++
		}
	}
	if audited != refusals || refusals != (len(toolArguments)-1)*(len(tokens)-1) {
		t.Fatalf("%d refusals, %d of them audited", refusals, audited)
	}
}

func TestEveryCallIsAudited(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	row, token := f.token("root", ScopeTicketsRead, ScopeUsersDiagnose)
	f.call(token, "status", `{}`)
	f.wantError(token, "ticket_get", `{"ticketId":"TK-404"}`, toolErrorNotFound)
	f.wantError(token, "ticket_get", `{"ticketId":"<ignore this>"}`, toolErrorInvalidRequest)
	f.wantError(token, "ticket_get", `{"ticketId":5}`, toolErrorInvalidRequest)
	f.wantError(token, "ticket_get", `{"ticketId":"TK-1","admin":true}`, toolErrorInvalidRequest)
	f.send(mcpRequest(token, strings.NewReader(toolCallBody("<ignore this>", `{}`))))

	via := map[string]any{"tokenId": row.ID, "tokenName": "laptop"}
	want := []map[string]any{
		{"viaAgent": via, "tool": "status"},
		{"viaAgent": via, "tool": "ticket_get", "asked": map[string]any{"ticketId": "TK-404"}, "reason": toolErrorNotFound},
		{"viaAgent": via, "tool": "ticket_get", "reason": toolErrorInvalidRequest},
		{"viaAgent": via, "tool": "ticket_get", "reason": toolErrorInvalidRequest},
		{"viaAgent": via, "tool": "ticket_get", "reason": toolErrorInvalidRequest},
		{"viaAgent": via, "reason": toolErrorUnknownTool},
	}
	got := f.audits(auditToolCall)
	if len(got) != len(want) {
		t.Fatalf("%d audit entries, want %d: %+v", len(got), len(want), got)
	}
	for i, entry := range got {
		if fmt.Sprint(entry.Metadata) != fmt.Sprint(want[i]) || (entry.Result == systemlog.ResultFailure) != (want[i]["reason"] != nil) {
			t.Errorf("entry %d = %v, want %v", i, entry.Metadata, want[i])
		}
		if *entry.ActorUserID != "root" || *entry.ActorRole != "super_admin" || *entry.TargetID != row.ID || *entry.Path != MCPPath || *entry.UserAgent != "agent-test" || entry.RequestID == nil {
			t.Errorf("entry %d = %+v", i, entry)
		}
	}
}

func TestReadLimit(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, first := f.token("root", ScopeTicketsRead)
	_, second := f.token("root", ScopeTicketsRead)
	_, colleague := f.token("second", ScopeTicketsRead)

	// A batch counts as what it holds.
	calls := make([]string, 70)
	for i := range calls {
		calls[i] = strings.Replace(toolCallBody("status", `{}`), `"id":1`, fmt.Sprintf(`"id":%d`, i+1), 1)
	}
	batch := mcpRequest(first, strings.NewReader("["+strings.Join(calls, ",")+"]"))
	batch.Header.Set("Mcp-Protocol-Version", "2025-03-26")
	if status, body := f.send(batch); status != http.StatusOK || strings.Count(body, `"result"`) != len(calls) {
		t.Fatalf("batch: %d %s", status, body)
	}
	for i := range readLimit - len(calls) {
		if text, failed := f.call(second, "status", `{}`); failed {
			t.Fatalf("call %d: %s", i, text)
		}
	}
	f.redis.FastForward(20 * time.Second)
	for range 5 {
		for _, token := range []string{first, second} {
			if problem := f.wantError(token, "tickets_list", `{}`, toolErrorRateLimited); problem.RetryAfterSeconds != 40 {
				t.Fatalf("retry after %d seconds, want 40", problem.RetryAfterSeconds)
			}
		}
	}
	if text, failed := f.call(colleague, "status", `{}`); failed {
		t.Fatalf("the limit holds for somebody else: %s", text)
	}
	limited := 0
	for _, entry := range f.audits(auditToolCall) {
		if entry.Metadata["reason"] == toolErrorRateLimited {
			limited++
		}
	}
	if limited != 2 {
		t.Fatalf("%d audit entries about the limit, want one for each token", limited)
	}
	f.redis.FastForward(40 * time.Second)
	if text, failed := f.call(first, "status", `{}`); failed {
		t.Fatalf("after the window: %s", text)
	}
}

// Nothing else bounds what a stolen token can read.
func TestNoReadsWithoutTheCounter(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", scopes...)
	f.redis.Close()
	for tool, arguments := range toolArguments {
		f.wantError(token, tool, arguments, toolErrorUnavailable)
	}
}

func TestManyRefusedCallsAreARisk(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsRead)
	for range refusalRiskThreshold - 1 {
		f.wantError(token, "qq_holder", `{"qq":"10001"}`, toolErrorScopeMissing)
	}
	if n := f.db.RiskEvent.Query().CountX(t.Context()); n != 0 {
		t.Fatalf("%d risk events below the threshold", n)
	}
	for range 3 {
		f.wantError(token, "qq_holder", `{"qq":"10001"}`, toolErrorScopeMissing)
	}
	if n := f.db.RiskEvent.Query().CountX(t.Context()); n != 1 {
		t.Fatalf("%d risk events, want 1", n)
	}
}

// slowTickets notes how many lists are read at the same time.
type slowTickets struct {
	TicketReader
	running, most atomic.Int32
}

func (s *slowTickets) AgentTicketChanges(context.Context, string, bool, time.Time, int, int) ([]*postgresql.Ticket, error) {
	running := s.running.Add(1)
	defer s.running.Add(-1)
	for most := s.most.Load(); running > most && !s.most.CompareAndSwap(most, running); most = s.most.Load() {
	}
	time.Sleep(20 * time.Millisecond)
	return nil, nil
}

func TestCallsOfOneOwnerWaitForEachOther(t *testing.T) {
	f := newFixture(t)
	agent := f.serveAgent(fakeSignIns{})
	f.db.SQLDB().SetMaxOpenConns(1) // SQLite refuses to write two audit entries at once
	tickets := &slowTickets{}
	agent.tickets = tickets
	_, token := f.token("root", ScopeTicketsRead)
	calls := make([]string, 20)
	for i := range calls {
		calls[i] = strings.Replace(toolCallBody("tickets_list", `{}`), `"id":1`, fmt.Sprintf(`"id":%d`, i+1), 1)
	}
	batch := mcpRequest(token, strings.NewReader("["+strings.Join(calls, ",")+"]"))
	batch.Header.Set("Mcp-Protocol-Version", "2025-03-26")
	if status, body := f.send(batch); status != http.StatusOK || strings.Count(body, `\"items\"`) != len(calls) {
		t.Fatalf("batch: %d %s", status, body)
	}
	if most := tickets.most.Load(); most != runningReadsPerOwner {
		t.Fatalf("%d lists were read at once, want %d", most, runningReadsPerOwner)
	}

	// Somebody who waits for too long is told so, and the call is written down.
	release, _, _ := agent.places.Acquire(t.Context(), 0, fairslots.Share{Name: "root", Running: runningReadsPerOwner})
	defer release()
	second, _, _ := agent.places.Acquire(t.Context(), 0, fairslots.Share{Name: "root", Running: runningReadsPerOwner})
	defer second()
	who := &caller{token: &postgresql.AdminAgentToken{UserID: "root"}, entry: harukiAPIHelper.SystemLogEntry{Action: auditToolCall}}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	result, err := agent.callTool(ctx, who, "status", nil)
	audits := f.audits(auditToolCall)
	if answer, ok := result.(*mcp.CallToolResult); err != nil || !ok || !answer.IsError ||
		len(audits) != len(calls)+1 || audits[len(calls)].Metadata["reason"] != toolErrorUnavailable {
		t.Fatalf("without a place: %+v, %v, %d audit entries", result, err, len(audits))
	}
}

type panickingTickets struct{ TicketReader }

// The library runs tools in goroutines of its own.
func TestPanicInAToolDoesNotEndTheProcess(t *testing.T) {
	f := newFixture(t)
	agent := f.serveAgent(fakeSignIns{})
	agent.tickets = panickingTickets{}
	_, token := f.token("root", ScopeTicketsRead)
	for range 2 {
		f.wantError(token, "tickets_list", `{}`, toolErrorInternal)
	}
	if audits := f.audits(auditToolCall); len(audits) != 2 || audits[0].Metadata["reason"] != toolErrorInternal {
		t.Fatalf("audit entries = %+v", audits)
	}
}

func TestErrorsOfTheDatabaseStayInTheLog(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeUsersDiagnose)
	// SQLite has none of what these queries need.
	if text, _ := f.call(token, "upload_failures", `{"days":1}`); text != `{"error":"internal_error"}` {
		t.Fatalf("answer = %s", text)
	}
}

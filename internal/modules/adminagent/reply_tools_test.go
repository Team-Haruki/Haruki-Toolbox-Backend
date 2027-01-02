package adminagent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
)

func document(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func (f *fixture) check(token string, replies ...replyInput) (answer repliesCheckAnswer) {
	f.Helper()
	f.read(token, "ticket_replies_check", document(f.T, repliesCheckInput{Replies: replies}), &answer)
	return answer
}

func (f *fixture) sendBatch(token, checkID string, replies ...replyInput) (answer repliesSendAnswer) {
	f.Helper()
	f.read(token, "ticket_replies_send", document(f.T, repliesSendInput{CheckID: checkID, Replies: replies}), &answer)
	return answer
}

func (f *fixture) sendRefused(token, code, checkID string, replies ...replyInput) toolError {
	f.Helper()
	return f.wantError(token, "ticket_replies_send", document(f.T, repliesSendInput{CheckID: checkID, Replies: replies}), code)
}

// question opens a ticket of alice and returns the reply to it.
func (f *fixture) question(id string) replyInput {
	f.Helper()
	message := f.message(f.ticket(id, "alice", ticket.StatusPendingAdmin, -time.Hour), ticketmessage.SenderRoleUser, "alice", "question", 0)
	return replyInput{TicketID: id, ExpectedLastMessageID: strconv.Itoa(message.ID), Text: "SECRET answer to " + id}
}

func (f *fixture) questions(amount int) (replies []replyInput) {
	f.Helper()
	for i := range amount {
		replies = append(replies, f.question(fmt.Sprintf("TK-%d", i)))
	}
	return replies
}

// agentMessages are what the agent has written to a ticket.
func (f *fixture) agentMessages(id string) []*postgresql.TicketMessage {
	f.Helper()
	return f.db.TicketMessage.Query().Where(ticketmessage.ViaAgent(true), ticketmessage.HasTicketWith(ticket.TicketID(id))).AllX(f.Context())
}

func (f *fixture) status(id string) ticket.Status {
	f.Helper()
	return f.db.Ticket.Query().Where(ticket.TicketID(id)).OnlyX(f.Context()).Status
}

func results(replies []sentReply) (results []string) {
	for _, reply := range replies {
		results = append(results, reply.Result)
	}
	return results
}

func TestRepliesAreCheckedThenSent(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	row, token := f.token("root", ScopeTicketsReply)
	waiting, solved, stale := f.question("TK-waiting"), f.question("TK-solved"), f.question("TK-stale")
	solved.Status = "resolved"
	stale.ExpectedLastMessageID = waiting.ExpectedLastMessageID
	ofAdmin := replyInput{TicketID: "TK-of-an-admin", ExpectedLastMessageID: "1", Text: "x"}
	f.ticket(ofAdmin.TicketID, "other", ticket.StatusOpen, 0)
	missing := replyInput{TicketID: "TK-404", ExpectedLastMessageID: "1", Text: "x"}
	batch := []replyInput{waiting, stale, ofAdmin, missing, solved}

	check := f.check(token, batch...)
	if want := []checkedReply{
		{"TK-waiting", "ready", "pending_admin", "pending_user"},
		{"TK-stale", "changed", "pending_admin", ""},
		{"TK-of-an-admin", "not_found", "", ""},
		{"TK-404", "not_found", "", ""},
		{"TK-solved", "ready", "pending_admin", "resolved"},
	}; !slices.Equal(check.Replies, want) || check.CheckID == "" || check.ValidForSeconds != 1800 {
		t.Fatalf("check = %+v", check)
	}
	if n := f.db.TicketMessage.Query().CountX(t.Context()); n != 3 || f.status("TK-solved") != ticket.StatusPendingAdmin {
		t.Fatalf("the check wrote something: %d messages", n)
	}

	sent := f.sendBatch(token, check.CheckID, batch...)
	if got := results(sent.Replies); sent.Repeated || !slices.Equal(got, []string{"sent", "changed", "not_found", "not_found", "sent"}) {
		t.Fatalf("sent = %+v", sent)
	}
	message := f.agentMessages("TK-waiting")
	if len(message) != 1 || message[0].Message != waiting.Text || *message[0].SenderUserID != "root" || sent.Replies[0].MessageID != strconv.Itoa(message[0].ID) {
		t.Errorf("message = %+v, %+v", message, sent.Replies[0])
	}
	if f.status("TK-waiting") != ticket.StatusPendingUser || sent.Replies[0].Status != "pending_user" || f.status("TK-solved") != ticket.StatusResolved || sent.Replies[4].Status != "resolved" {
		t.Errorf("status = %q and %q, %+v", f.status("TK-waiting"), f.status("TK-solved"), sent)
	}
	if len(f.agentMessages("TK-stale"))+len(f.agentMessages("TK-of-an-admin")) != 0 || f.status("TK-stale") != ticket.StatusPendingAdmin {
		t.Error("a reply that was not sent left something")
	}

	via := map[string]any{"tokenId": row.ID, "tokenName": "laptop"}
	entries := f.db.SystemLog.Query().Where(systemlog.ActionIn(adminCoreModule.AuditTicketReply, adminCoreModule.AuditTicketStatus)).Order(systemlog.ByID()).AllX(t.Context())
	want := []struct {
		action, target string
		metadata       map[string]any
	}{
		{"admin.ticket.message.append", "TK-waiting", map[string]any{"viaAgent": via, "internal": false}},
		{"admin.ticket.message.append", "TK-stale", map[string]any{"viaAgent": via, "internal": false, "reason": "changed"}},
		{"admin.ticket.message.append", "TK-of-an-admin", map[string]any{"viaAgent": via, "internal": false, "reason": "not_found"}},
		{"admin.ticket.message.append", "TK-404", map[string]any{"viaAgent": via, "internal": false, "reason": "not_found"}},
		{"admin.ticket.message.append", "TK-solved", map[string]any{"viaAgent": via, "internal": false}},
		{"admin.ticket.status.update", "TK-solved", map[string]any{"viaAgent": via, "status": "resolved"}},
	}
	if len(entries) != len(want) {
		t.Fatalf("%d audit entries, want %d", len(entries), len(want))
	}
	for i, entry := range entries {
		failed := want[i].metadata["reason"] != nil
		if entry.Action != want[i].action || *entry.TargetID != want[i].target || *entry.TargetType != "ticket" || *entry.ActorUserID != "root" ||
			(entry.Result == systemlog.ResultFailure) != failed || fmt.Sprint(entry.Metadata) != fmt.Sprint(want[i].metadata) {
			t.Errorf("entry %d = %+v, want %+v", i, entry, want[i])
		}
	}
	calls := f.audits(auditToolCall)
	if len(calls) != 2 || fmt.Sprint(calls[1].Metadata["asked"]) != "map[ticketIds:[TK-waiting TK-stale TK-of-an-admin TK-404 TK-solved]]" {
		t.Errorf("calls = %+v", calls)
	}
	for _, entry := range f.db.SystemLog.Query().AllX(t.Context()) {
		if strings.Contains(document(t, entry), "SECRET") {
			t.Errorf("the audit log holds the text: %+v", entry)
		}
	}
	for _, key := range f.redis.Keys() {
		if value, _ := f.redis.Get(key); strings.Contains(value, "SECRET") {
			t.Errorf("%s holds the text", key)
		}
	}
}

func TestSendingNeedsExactlyWhatWasChecked(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsReply)
	_, second := f.token("root", ScopeTicketsReply)
	_, colleague := f.token("second", ScopeTicketsReply)
	first, other := f.question("TK-1"), f.question("TK-2")
	id := f.check(token, first, other).CheckID
	with := func(change func(*replyInput)) replyInput {
		changed := first
		change(&changed)
		return changed
	}
	for what, batch := range map[string][]replyInput{
		"one more character": {with(func(r *replyInput) { r.Text += "." }), other},
		"one more space":     {with(func(r *replyInput) { r.Text += " " }), other},
		"another status":     {with(func(r *replyInput) { r.Status = "closed" }), other},
		"another message":    {with(func(r *replyInput) { r.ExpectedLastMessageID = other.ExpectedLastMessageID }), other},
		"another ticket":     {with(func(r *replyInput) { r.TicketID = "TK-3" }), other},
		"another order":      {other, first},
		"one left out":       {first},
		"none":               {},
		"texts swapped":      {with(func(r *replyInput) { r.Text = other.Text }), {other.TicketID, other.ExpectedLastMessageID, first.Text, ""}},
	} {
		t.Run(what, func(*testing.T) { f.sendRefused(token, toolErrorNotChecked, id, batch...) })
	}
	f.sendRefused(token, toolErrorNotChecked, "", first, other)
	f.sendRefused(token, toolErrorNotChecked, id+"0", first, other)
	f.sendRefused(second, toolErrorNotChecked, id, first, other)
	f.sendRefused(colleague, toolErrorNotChecked, id, first, other)
	f.redis.FastForward(batchCheckedFor - time.Second)
	again := f.check(token, first, other).CheckID
	f.redis.FastForward(time.Second)
	f.sendRefused(token, toolErrorNotChecked, id, first, other)
	if n := len(f.agentMessages("TK-1")) + len(f.agentMessages("TK-2")); n != 0 {
		t.Fatalf("%d replies were sent", n)
	}
	if f.redis.Exists(f.helper.DBManager.Redis.KeyBuilder().BuildAdminAgentReplyKey("day", "root")) {
		t.Error("refused batches use up the allowance")
	}
	// The check that is still good is, in spite of all this.
	if got := results(f.sendBatch(token, again, first, other).Replies); !slices.Equal(got, []string{"sent", "sent"}) {
		t.Fatalf("results = %q", got)
	}
}

func TestRepliesThatCannotBeChecked(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsReply)
	good := f.question("TK-1")
	with := func(change func(*replyInput)) []replyInput {
		changed := good
		change(&changed)
		return []replyInput{changed}
	}
	for what, batch := range map[string][]replyInput{
		"none":                {},
		"too many":            slices.Repeat([]replyInput{good}, maxReplies+1),
		"one ticket twice":    {good, good},
		"no ticket":           with(func(r *replyInput) { r.TicketID = "" }),
		"no last message":     with(func(r *replyInput) { r.ExpectedLastMessageID = "" }),
		"message 0":           with(func(r *replyInput) { r.ExpectedLastMessageID = "0" }),
		"another status":      with(func(r *replyInput) { r.Status = "pending_user" }),
		"no text":             with(func(r *replyInput) { r.Text = " \n" }),
		"a text too long":     with(func(r *replyInput) { r.Text = strings.Repeat("字", 4001) }),
		"a zero byte":         with(func(r *replyInput) { r.Text = "a\x00b" }),
		"a terminal sequence": with(func(r *replyInput) { r.Text = "a\x1b[2Kb" }),
		"text read backwards": with(func(r *replyInput) { r.Text = "a\u202eb" }),
	} {
		problem := f.wantError(token, "ticket_replies_check", document(t, repliesCheckInput{Replies: batch}), toolErrorInvalidRequest)
		if problem.Message == "" || strings.Contains(problem.Message, "SECRET") {
			t.Errorf("%s: %q", what, problem.Message)
		}
	}
	f.wantError(token, "ticket_replies_check", `{"replies":[{"ticketId":"TK-1","expectedLastMessageId":"1","text":"x","internal":true}]}`, toolErrorInvalidRequest)
	good.Text = strings.Repeat("字", 3996) + "\n\t🎉!"
	if got := f.check(token, good).Replies; got[0].Result != replyReady {
		t.Errorf("a long text with lines: %+v", got)
	}
}

func TestACheckedBatchIsSentOnce(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsReply)
	batch := f.questions(2)
	id := f.check(token, batch...).CheckID
	first := f.sendBatch(token, id, batch...)
	// This makes the tickets what they were at the check: nothing but the checkId
	// stops a second sending now.
	if n := f.db.TicketMessage.Delete().Where(ticketmessage.ViaAgent(true)).ExecX(t.Context()); n != len(batch) {
		t.Fatalf("%d replies were sent", n)
	}
	f.db.Ticket.Update().SetStatus(ticket.StatusPendingAdmin).ExecX(t.Context())
	f.redis.FastForward(batchSentFor - time.Second)
	again := f.sendBatch(token, id, batch...)
	if !again.Repeated || !slices.Equal(again.Replies, first.Replies) || !slices.Equal(results(first.Replies), []string{"sent", "sent"}) {
		t.Fatalf("first %+v, then %+v", first, again)
	}
	if n := f.db.TicketMessage.Query().Where(ticketmessage.ViaAgent(true)).CountX(t.Context()); n != 0 {
		t.Fatalf("%d replies were sent again", n)
	}
	f.sendRefused(token, toolErrorNotChecked, id, batch[0])
	f.redis.FastForward(time.Second)
	f.sendRefused(token, toolErrorNotChecked, id, batch...)
}

// brokenReplies stands for a process that ends after some replies.
type brokenReplies struct {
	TicketReplier
	left  int
	calls int
}

func (b *brokenReplies) SendAgentReply(ctx context.Context, ticketID string, reply adminCoreModule.TicketReply) (*postgresql.TicketMessage, ticket.Status, error) {
	b.calls++
	if b.left--; b.left < 0 {
		panic("the process ends")
	}
	return b.TicketReplier.SendAgentReply(ctx, ticketID, reply)
}

func TestAnInterruptedBatchIsNotSentAgain(t *testing.T) {
	f := newFixture(t)
	agent := f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsReply)
	batch := f.questions(3)
	id := f.check(token, batch...).CheckID
	broken := &brokenReplies{TicketReplier: agent.replies, left: 1}
	agent.replies = broken
	f.sendRefused(token, toolErrorInternal, id, batch...)
	for range 2 {
		if again := f.sendBatch(token, id, batch...); !again.Repeated || !slices.Equal(results(again.Replies), []string{"unknown", "unknown", "unknown"}) {
			t.Fatalf("again = %+v", again)
		}
	}
	if broken.calls != 2 {
		t.Fatalf("%d replies were begun, want the 2 of the first time", broken.calls)
	}
	// A new check tells them apart.
	checked := f.check(token, batch...).Replies
	if checked[0].Result != replyChanged || checked[1].Result != replyReady || checked[2].Result != replyReady {
		t.Errorf("checked again: %+v", checked)
	}
}

type failingReplies struct {
	TicketReplier
	errors map[string]error
}

func (r failingReplies) SendAgentReply(ctx context.Context, ticketID string, reply adminCoreModule.TicketReply) (*postgresql.TicketMessage, ticket.Status, error) {
	if err := r.errors[ticketID]; err != nil {
		return nil, "", err
	}
	return r.TicketReplier.SendAgentReply(ctx, ticketID, reply)
}

func TestOneFailureLeavesTheOtherReplies(t *testing.T) {
	f := newFixture(t)
	agent := f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsReply)
	batch := f.questions(4)
	agent.replies = failingReplies{agent.replies, map[string]error{
		batch[0].TicketID: fmt.Errorf("no place in the mail queue"),
		batch[2].TicketID: fmt.Errorf("commit: %w", adminCoreModule.ErrTicketReplyUnknown),
	}}
	sent := f.sendBatch(token, f.check(token, batch...).CheckID, batch...)
	if !slices.Equal(results(sent.Replies), []string{"failed", "sent", "unknown", "sent"}) {
		t.Fatalf("sent = %+v", sent)
	}
	// What may have been sent counts.
	if used, _ := f.redis.Get(f.helper.DBManager.Redis.KeyBuilder().BuildAdminAgentReplyKey("hour", "root")); used != "3" {
		t.Errorf("%s replies counted, want 3", used)
	}
}

func TestReplyLimits(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, first := f.token("root", ScopeTicketsReply)
	_, second := f.token("root", ScopeTicketsReply)
	_, colleague := f.token("second", ScopeTicketsReply)
	batches := make([][]replyInput, 0, 9)
	for i := range 9 {
		var batch []replyInput
		for j := range maxReplies {
			batch = append(batch, f.question(fmt.Sprintf("TK-%d-%d", i, j)))
		}
		batches = append(batches, batch)
	}
	send := func(token string, batch []replyInput) {
		t.Helper()
		if got := results(f.sendBatch(token, f.check(token, batch...).CheckID, batch...).Replies); slices.ContainsFunc(got, func(result string) bool { return result != replySent }) {
			t.Fatalf("results = %q", got)
		}
	}
	limited := func(token string, batch []replyInput, retryAfter time.Duration) {
		t.Helper()
		id := f.check(token, batch...).CheckID
		for range 2 {
			if problem := f.sendRefused(token, toolErrorRateLimited, id, batch...); problem.RetryAfterSeconds != int(retryAfter.Seconds()) {
				t.Fatalf("try again after %d seconds, want %v", problem.RetryAfterSeconds, retryAfter)
			}
		}
	}
	for i := range 2 {
		send(first, batches[i])
	}
	send(second, batches[2][:19])
	f.redis.FastForward(20 * time.Minute)
	limited(second, batches[3], 40*time.Minute) // 59 of 60, over both tokens
	send(first, batches[2][19:])                // the one that was left
	limited(first, batches[3][:1], 40*time.Minute)
	send(colleague, batches[3][:1])
	f.redis.FastForward(40 * time.Minute)
	for i := 4; i < 7; i++ {
		send(first, batches[i])
	}
	f.redis.FastForward(time.Hour)
	send(first, batches[7])
	limited(first, batches[8], 22*time.Hour) // 140 of 150 within this day
	send(second, batches[8][:10])
}

func TestRepliesNeedTheCounter(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsReply)
	batch := f.questions(1)
	id := f.check(token, batch...).CheckID
	key := f.helper.DBManager.Redis.KeyBuilder().BuildAdminAgentReplyKey("hour", "root")
	if err := f.redis.Set(key, "not a number"); err != nil {
		t.Fatal(err)
	}
	f.sendRefused(token, toolErrorUnavailable, id, batch...)
	if n := len(f.agentMessages(batch[0].TicketID)); n != 0 {
		t.Fatalf("%d replies without the counter", n)
	}
	f.redis.Del(key)
	if got := results(f.sendBatch(token, id, batch...).Replies); !slices.Equal(got, []string{"sent"}) {
		t.Fatalf("with it: %q", got)
	}
}

// The owner is checked when the request comes in, and again when it is its turn.
func TestRepliesEndWithTheRightsOfTheOwner(t *testing.T) {
	for what, change := range map[string]func(f *fixture, tokenID string){
		"ban": func(f *fixture, _ string) { f.db.User.UpdateOneID("root").SetBanned(true).ExecX(f.Context()) },
		"demotion": func(f *fixture, _ string) {
			f.db.User.UpdateOneID("root").SetRole(userSchema.RoleAdmin).ExecX(f.Context())
		},
		"deletion": func(f *fixture, _ string) { f.db.User.DeleteOneID("root").ExecX(f.Context()) },
		"revocation": func(f *fixture, id string) {
			f.db.AdminAgentToken.UpdateOneID(id).SetRevokedAt(f.now).ExecX(f.Context())
		},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFixture(t)
			f.serveAgent(fakeSignIns{})
			row, token := f.token("root", ScopeTicketsReply)
			batch := f.questions(2)
			id := f.check(token, batch...).CheckID
			release, err := f.db.LockUserMutations(t.Context(), "root")
			if err != nil {
				t.Fatal(err)
			}
			// It changes while the batch waits for its turn.
			time.AfterFunc(300*time.Millisecond, func() {
				change(f, row.ID)
				release()
			})
			if sent := f.sendBatch(token, id, batch...); !slices.Equal(results(sent.Replies), []string{"failed", "failed"}) {
				t.Errorf("sent = %+v", sent)
			}
			if status, body := f.send(mcpRequest(token, strings.NewReader(toolCallBody("status", `{}`)))); status != 401 {
				t.Errorf("afterwards: %d %s", status, body)
			}
			if n := f.db.TicketMessage.Query().Where(ticketmessage.ViaAgent(true)).CountX(t.Context()); n != 0 {
				t.Errorf("%d replies were sent", n)
			}
			for _, entry := range f.audits(adminCoreModule.AuditTicketReply) {
				if entry.Result != systemlog.ResultFailure || !slices.Contains([]any{refusedOwnerBanned, refusedOwnerRole, refusedUnknown, refusedRevoked}, entry.Metadata["reason"]) {
					t.Errorf("audit entry = %+v", entry)
				}
			}
		})
	}
}

// Somebody who holds up the owner for long gets no batch lost or sent twice.
func TestABatchThatDoesNotGetItsTurnCanBeSentLater(t *testing.T) {
	f := newFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsReply)
	batch := f.questions(1)
	id := f.check(token, batch...).CheckID
	release, err := f.db.LockUserMutations(t.Context(), "root")
	if err != nil {
		t.Fatal(err)
	}
	f.sendRefused(token, toolErrorUnavailable, id, batch...)
	release()
	if got := results(f.sendBatch(token, id, batch...).Replies); !slices.Equal(got, []string{"sent"}) {
		t.Fatalf("results = %q", got)
	}
}

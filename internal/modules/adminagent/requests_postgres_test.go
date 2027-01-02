package adminagent

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/gamebindings"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/adminagentrequest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/authorizesocialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/lib/pq"
)

var requestTypes = []string{"clear_qq_binding", "delete_bot_grant", "reassign_game_account", "unbind_game_account", "set_cn_mysekai_upload"}

// stored describes everything of the household n that a request can change.
func (f *fixture) stored(n int) string {
	f.Helper()
	ctx, users := f.Context(), []string{fmt.Sprintf("a%d", n), fmt.Sprintf("b%d", n)}
	var text strings.Builder
	for _, user := range f.db.User.Query().Where(userSchema.IDIn(users...)).Order(userSchema.ByID()).AllX(ctx) {
		fmt.Fprintf(&text, "%s cn=%v;", user.ID, user.AllowCnMysekai)
	}
	for _, link := range f.db.SocialPlatformInfo.Query().Where(socialplatforminfo.UserSocialPlatformInfoIn(users...)).AllX(ctx) {
		fmt.Fprintf(&text, " %s %s:%s;", link.UserSocialPlatformInfo, link.Platform, link.PlatformUserID)
	}
	for _, grant := range f.db.AuthorizeSocialPlatformInfo.Query().Where(authorizesocialplatforminfo.UserIDIn(users...)).Order(authorizesocialplatforminfo.ByPlatformID()).AllX(ctx) {
		fmt.Fprintf(&text, " %s grant %d;", grant.UserID, grant.PlatformID)
	}
	for _, binding := range f.db.GameAccountBinding.Query().Where(gameaccountbinding.GameUserIDEQ(numbered("50000", n))).WithUser().AllX(ctx) {
		fmt.Fprintf(&text, " %s has it, default=%v", binding.Edges.User.ID, binding.IsDefault)
	}
	return text.String()
}

func untouched(n int) string {
	return fmt.Sprintf("a%[1]d cn=false;b%[1]d cn=false; a%[1]d qq:20000%03[1]d; a%[1]d grant 1; a%[1]d grant 2; a%[1]d has it, default=true", n)
}

func (f *fixture) listed(state string) []map[string]any {
	f.Helper()
	resp, data := f.admin("root", http.MethodGet, "/requests?state="+state, "")
	if resp.StatusCode != http.StatusOK {
		f.Fatalf("list: %d %v", resp.StatusCode, data)
	}
	var items []map[string]any
	for _, item := range data["items"].([]any) {
		items = append(items, item.(map[string]any))
	}
	return items
}

// Every type is carried out once it is approved and not before, with the audit
// entry, the notice and the emptied caches of the admin page.
func TestApprovedRequestsAreCarriedOut(t *testing.T) {
	f := newPostgresFixture(t)
	f.serveAgent(fakeSignIns{})
	row, token := f.token("root", ScopeRequestsCreate)
	viaAgent := fmt.Sprintf(`"viaAgent":{"tokenId":%q,"tokenName":"laptop"}}`, row.ID)
	for n, test := range []struct{ kind, after, action, target, metadata, item string }{
		{"clear_qq_binding", "a0 cn=false;b0 cn=false; a0 has it, default=true",
			"admin.user.social_platform.clear", "user a0", `"deleted":true,"deletedGrants":2`,
			`{"qq":"20000000","userId":"a0","userName":"name of a0"}`},
		{"delete_bot_grant", strings.Replace(untouched(1), " a1 grant 1;", "", 1),
			"admin.user.authorized_social_platform.delete", "user a1", `"platformID":1`,
			`{"grantId":"1","platform":"qqbot","platformUserId":"30000001","userId":"a1","userName":"name of a1"}`},
		{"reassign_game_account", strings.Replace(untouched(2), "a2 has it", "b2 has it", 1),
			"admin.game_account_binding.global.reassign", "game_account jp:50000002", `"changed":true,"sourceUserID":"a2","targetUserID":"b2"`,
			`{"fromUserId":"a2","fromUserName":"name of a2","gameUserId":"50000002","server":"jp","toUserId":"b2","toUserName":"name of b2"}`},
		{"unbind_game_account", strings.Replace(untouched(3), " a3 has it, default=true", "", 1),
			"admin.game_account_binding.global.delete", "game_account jp:50000003", `"sourceUserID":"a3"`,
			`{"gameUserId":"50000003","server":"jp","userId":"a3","userName":"name of a3"}`},
		{"set_cn_mysekai_upload", strings.Replace(untouched(4), "a4 cn=false", "a4 cn=true", 1),
			"admin.user.allow_cn_mysekai.update", "user a4", `"allowCNMysekai":true`,
			`{"allow":true,"userId":"a4","userName":"name of a4"}`},
	} {
		t.Run(test.kind, func(t *testing.T) {
			f.household(n)
			f.mailed = nil
			if err := f.helper.DBManager.Redis.SetGameDataBodyCache(t.Context(), "jp", "suite", int64(50000000+n), "public-body", "body", time.Hour); err != nil {
				t.Fatal(err)
			}
			id := f.propose(token, proposalOf(test.kind, n))
			if got := f.stored(n); got != untouched(n) {
				t.Fatalf("the proposal leaves %s", got)
			}
			items := f.listed("pending")
			if target, _ := json.Marshal(items[0]["target"]); len(items) != 1 || items[0]["id"] != id || items[0]["stillMatches"] != true || string(target) != test.item {
				t.Errorf("listed %v", items)
			}
			status, item := f.decide("root", id, "approve", ``)
			if status != http.StatusOK || item["id"] != id || item["state"] != "done" || item["stillMatches"] != nil || item["resultReason"] != nil || item["decidedAt"] != f.now.Format(time.RFC3339) {
				t.Fatalf("approve: %d %v", status, item)
			}
			if got := f.stored(n); got != test.after {
				t.Errorf("stored %s\nwant   %s", got, test.after)
			}
			if row := f.request(id); row.State != adminagentrequest.StateDone || row.PendingTarget != nil || !row.DecidedAt.Equal(f.now) {
				t.Errorf("request = %+v", row)
			}
			changes := f.audits(test.action)
			if len(changes) != 1 {
				t.Fatalf("%d entries about the change", len(changes))
			}
			metadata, _ := json.Marshal(changes[0].Metadata)
			for _, part := range []string{test.metadata, viaAgent, `"agentRequestID":` + id} {
				if !strings.Contains(string(metadata), part) {
					t.Errorf("metadata = %s, want %s", metadata, part)
				}
			}
			if entry := changes[0]; *entry.ActorUserID != "root" || *entry.TargetType+" "+*entry.TargetID != test.target || entry.Result != systemlog.ResultSuccess {
				t.Errorf("entry = %+v", entry)
			}
			approvals := f.audits(auditRequestApprove)
			if last := approvals[len(approvals)-1]; len(approvals) != n+1 || *last.ActorUserID != "root" || *last.TargetID != id || last.Result != systemlog.ResultSuccess || last.Metadata["viaAgent"] == nil {
				t.Errorf("approval = %+v", last)
			}
			if moved := test.kind == "reassign_game_account"; moved != slices.Equal(f.mailed, []string{"a2 a2@example.test"}) || !moved && len(f.mailed) != 0 {
				t.Errorf("mailed %q", f.mailed)
			}
			if f.redis.Exists("public-body") == strings.Contains(test.kind, "game_account") {
				t.Error("the public answers about the game account are still cached, or those of another change are not")
			}
			if closed := f.listed("closed"); closed[0]["id"] != id || closed[0]["state"] != "done" || len(f.listed("pending")) != 0 {
				t.Errorf("closed = %v", closed[0])
			}
		})
	}
}

// The state at the approval counts, not the one in which it was proposed.
func TestApprovalComparesAgain(t *testing.T) {
	f := newPostgresFixture(t)
	f.serveAgent(fakeSignIns{})
	ctx := t.Context()
	f.user("carol", userSchema.RoleUser)
	const gone, changed, unavailable = "target_gone", "value_changed", "user_unavailable"
	binding := func(n int) *postgresql.GameAccountBinding {
		return f.db.GameAccountBinding.Query().Where(gameaccountbinding.GameUserIDEQ(numbered("50000", n))).OnlyX(ctx)
	}
	link := func(n int) *postgresql.SocialPlatformInfo {
		return f.db.SocialPlatformInfo.Query().Where(socialplatforminfo.UserSocialPlatformInfoEQ(fmt.Sprintf("a%d", n))).OnlyX(ctx)
	}
	grant := func(n int) *postgresql.AuthorizeSocialPlatformInfo {
		return f.db.AuthorizeSocialPlatformInfo.Query().Where(authorizesocialplatforminfo.UserIDEQ(fmt.Sprintf("a%d", n)), authorizesocialplatforminfo.PlatformIDEQ(1)).OnlyX(ctx)
	}
	user := func(format string, n int) *postgresql.UserUpdateOne {
		return f.db.User.UpdateOneID(fmt.Sprintf(format, n))
	}
	tests := []struct {
		name, kind string
		meanwhile  func(n int)
		reason     string
	}{
		{"the QQ is no longer bound", "clear_qq_binding", func(n int) { f.db.SocialPlatformInfo.DeleteOne(link(n)).ExecX(ctx) }, gone},
		{"another QQ is bound", "clear_qq_binding", func(n int) { link(n).Update().SetPlatformUserID("123456").ExecX(ctx) }, changed},
		{"another platform is bound", "clear_qq_binding", func(n int) { link(n).Update().SetPlatform("discord").ExecX(ctx) }, changed},
		{"the grant was deleted", "delete_bot_grant", func(n int) { f.db.AuthorizeSocialPlatformInfo.DeleteOne(grant(n)).ExecX(ctx) }, gone},
		{"the grant is for another ID", "delete_bot_grant", func(n int) { grant(n).Update().SetPlatformUserID("123456").ExecX(ctx) }, changed},
		{"the grant is for another platform", "delete_bot_grant", func(n int) { grant(n).Update().SetPlatform("qq").ExecX(ctx) }, changed},
		{"the account to move was unbound", "reassign_game_account", func(n int) { f.db.GameAccountBinding.DeleteOne(binding(n)).ExecX(ctx) }, gone},
		{"the account to move has another owner", "reassign_game_account", func(n int) { binding(n).Update().SetUserID("carol").SetIsDefault(false).ExecX(ctx) }, changed},
		{"the account was moved already", "reassign_game_account", func(n int) { binding(n).Update().SetUserID(fmt.Sprintf("b%d", n)).ExecX(ctx) }, changed},
		{"the account to unbind was unbound", "unbind_game_account", func(n int) { f.db.GameAccountBinding.DeleteOne(binding(n)).ExecX(ctx) }, gone},
		{"the account to unbind has another owner", "unbind_game_account", func(n int) { binding(n).Update().SetUserID("carol").SetIsDefault(false).ExecX(ctx) }, changed},
		{"the switch is on already", "set_cn_mysekai_upload", func(n int) { user("a%d", n).SetAllowCnMysekai(true).ExecX(ctx) }, changed},
		{"the new owner is banned", "reassign_game_account", func(n int) { user("b%d", n).SetBanned(true).ExecX(ctx) }, unavailable},
		{"the new owner is a super administrator", "reassign_game_account", func(n int) { user("b%d", n).SetRole(userSchema.RoleSuperAdmin).ExecX(ctx) }, unavailable},
		{"the new owner was deleted", "reassign_game_account", func(n int) { f.db.User.DeleteOneID(fmt.Sprintf("b%d", n)).ExecX(ctx) }, unavailable},
	}
	for _, kind := range requestTypes {
		tests = append(tests, struct {
			name, kind string
			meanwhile  func(n int)
			reason     string
		}{"the user is banned, " + kind, kind, func(n int) { user("a%d", n).SetBanned(true).ExecX(ctx) }, unavailable}, struct {
			name, kind string
			meanwhile  func(n int)
			reason     string
		}{"the user is a super administrator, " + kind, kind, func(n int) { user("a%d", n).SetRole(userSchema.RoleSuperAdmin).ExecX(ctx) }, unavailable})
	}
	_, token := f.token("root", ScopeRequestsCreate)
	for n, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f.redis.FlushAll() // there are more of them than a day allows
			f.household(n)
			id := f.propose(token, proposalOf(test.kind, n))
			test.meanwhile(n)
			before := f.stored(n)
			if items := f.listed("pending"); len(items) != 1 || items[0]["stillMatches"] != false || items[0]["resultReason"] != nil {
				t.Errorf("listed %v", items)
			}
			if status, data := f.decide("root", id, "approve", ``); status != http.StatusConflict || data["code"] != codeRequestChanged {
				t.Errorf("approve: %d %v", status, data)
			}
			if after := f.stored(n); after != before {
				t.Errorf("stored %s\nbefore %s", after, before)
			}
			if item := f.listed("closed")[0]; item["id"] != id || item["state"] != "changed" || item["resultReason"] != test.reason || item["decidedAt"] == nil {
				t.Errorf("item = %v", item)
			}
			approvals := f.audits(auditRequestApprove)
			if last := approvals[len(approvals)-1]; last.Result != systemlog.ResultFailure || last.Metadata["reason"] != codeRequestChanged || last.Metadata["resultReason"] != test.reason || last.Metadata["viaAgent"] == nil {
				t.Errorf("audit = %+v", last)
			}
			// It stays so, also when everything is as it was.
			if status, data := f.decide("root", id, "approve", ``); status != http.StatusConflict || data["code"] != codeRequestNotPending {
				t.Errorf("again: %d %v", status, data)
			}
		})
	}
	if len(f.mailed) != 0 {
		t.Errorf("mailed %q", f.mailed)
	}
}

// Everything is as the request says again, and it is still not carried out a
// second time.
func TestARequestIsCarriedOutOnce(t *testing.T) {
	f := newPostgresFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeRequestsCreate)
	ctx := t.Context()
	again := map[string]func(n int){
		"clear_qq_binding": func(n int) {
			f.db.SocialPlatformInfo.Create().SetPlatform("qq").SetPlatformUserID(numbered("20000", n)).SetVerified(true).SetUserSocialPlatformInfo(fmt.Sprintf("a%d", n)).ExecX(ctx)
		},
		"delete_bot_grant": func(n int) {
			f.db.AuthorizeSocialPlatformInfo.Create().SetUserID(fmt.Sprintf("a%d", n)).SetPlatform("qqbot").SetPlatformUserID(numbered("30000", n)).SetPlatformID(1).ExecX(ctx)
		},
		"reassign_game_account": func(n int) {
			f.db.GameAccountBinding.Update().Where(gameaccountbinding.GameUserIDEQ(numbered("50000", n))).SetUserID(fmt.Sprintf("a%d", n)).ExecX(ctx)
		},
		"unbind_game_account": func(n int) {
			f.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID(numbered("50000", n)).SetVerified(true).SetIsDefault(true).SetUserID(fmt.Sprintf("a%d", n)).ExecX(ctx)
		},
		"set_cn_mysekai_upload": func(n int) { f.db.User.UpdateOneID(fmt.Sprintf("a%d", n)).SetAllowCnMysekai(false).ExecX(ctx) },
	}
	for n, kind := range requestTypes {
		t.Run(kind, func(t *testing.T) {
			f.household(n)
			id := f.propose(token, proposalOf(kind, n))
			if status, data := f.decide("root", id, "approve", ``); status != http.StatusOK {
				t.Fatalf("approve: %d %v", status, data)
			}
			again[kind](n)
			before := f.stored(n)
			if status, data := f.decide("root", id, "approve", ``); status != http.StatusConflict || data["code"] != codeRequestNotPending {
				t.Errorf("again: %d %v", status, data)
			}
			if after := f.stored(n); after != before {
				t.Errorf("stored %s\nbefore %s", after, before)
			}
			if row := f.request(id); row.State != adminagentrequest.StateDone {
				t.Errorf("state = %s", row.State)
			}
		})
	}
}

// Two instances of the backend share the database and nothing else.
func twoInstances(t *testing.T) (*fixture, []*requestService) {
	t.Helper()
	dsn := pgtest.Schema(t, postgresDSN)
	db := openPostgres(t, dsn)
	if err := db.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	f := newFixtureWith(t, db)
	other := *f.requests
	other.manager = &database.HarukiToolboxDBManager{DB: openPostgres(t, dsn), Redis: f.helper.DBManager.Redis}
	return f, []*requestService{f.requests, &other}
}

func atOnce(instances []*requestService, perInstance int, run func(*requestService)) {
	start := make(chan struct{})
	var group sync.WaitGroup
	for _, instance := range instances {
		for range perInstance {
			group.Go(func() { <-start; run(instance) })
		}
	}
	close(start)
	group.Wait()
}

func TestRacingProposalsMakeOneRequest(t *testing.T) {
	f, instances := twoInstances(t)
	row, _ := f.token("root", ScopeRequestsCreate)
	f.household(1)
	var made, pending atomic.Int32
	atOnce(instances, 5, func(requests *requestService) {
		var in actionRequestInput
		if err := json.Unmarshal([]byte(proposalOf("reassign_game_account", 1)), &in); err != nil {
			t.Error(err)
		}
		_, err := requests.create(t.Context(), row, "super_admin", in, nil)
		var problem *toolError
		switch {
		case err == nil:
			made.Add(1)
		case errors.As(err, &problem) && problem.Code == toolErrorAlreadyPending:
			pending.Add(1)
		default:
			t.Errorf("err = %v", err)
		}
	})
	if stored := f.db.AdminAgentRequest.Query().CountX(t.Context()); made.Load() != 1 || pending.Load() != 9 || stored != 1 {
		t.Errorf("%d made, %d refused, %d stored", made.Load(), pending.Load(), stored)
	}
}

func TestRacingDecisions(t *testing.T) {
	f, instances := twoInstances(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeRequestsCreate)
	for n, kind := range requestTypes {
		t.Run(kind, func(t *testing.T) {
			f.household(n)
			id := f.propose(token, proposalOf(kind, n))
			var turn, approved, rejected atomic.Int32
			atOnce(instances, 4, func(requests *requestService) {
				var err error
				won := &approved
				if turn.Add(1)%4 == 0 {
					won = &rejected
					_, err = requests.reject(t.Context(), "root", id, "")
				} else {
					_, _, err = requests.approve(t.Context(), "root", "super_admin", id)
				}
				if err == nil {
					won.Add(1)
				} else if !errors.Is(err, errRequestNotPending) {
					t.Errorf("err = %v", err)
				}
			})
			state := f.request(id).State
			if done := f.stored(n) != untouched(n); approved.Load()+rejected.Load() != 1 || done != (approved.Load() == 1) || done != (state == adminagentrequest.StateDone) {
				t.Errorf("%d approved, %d rejected, state %s, stored %s", approved.Load(), rejected.Load(), state, f.stored(n))
			}
		})
	}
}

// Nothing is half done: neither a change without the end of the request nor the
// other way round.
func TestFailedApprovals(t *testing.T) {
	f := newPostgresFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeRequestsCreate)
	db := f.db.SQLDB()
	refuse := func(t *testing.T, name, on string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), "CREATE OR REPLACE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'secret detail'; END $$; CREATE "+strings.Replace(on, "TRIGGER", "TRIGGER "+name, 1)+" EXECUTE FUNCTION refuse()"); err != nil {
			t.Fatal(err)
		}
	}
	allow := func(t *testing.T, name, table string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), "DROP TRIGGER "+name+" ON "+table); err != nil {
			t.Fatal(err)
		}
	}
	for n, test := range []struct{ kind, table, trigger string }{
		{"clear_qq_binding", "authorize_social_platform_infos", "TRIGGER BEFORE DELETE ON authorize_social_platform_infos FOR EACH ROW"},
		{"delete_bot_grant", "authorize_social_platform_infos", "TRIGGER BEFORE DELETE ON authorize_social_platform_infos FOR EACH ROW"},
		{"reassign_game_account", "game_account_bindings", "TRIGGER BEFORE UPDATE ON game_account_bindings FOR EACH ROW"},
		{"unbind_game_account", "game_account_bindings", "TRIGGER BEFORE DELETE ON game_account_bindings FOR EACH ROW"},
		{"set_cn_mysekai_upload", "users", "TRIGGER BEFORE UPDATE ON users FOR EACH ROW"},
		// The commit itself fails.
		{"reassign_game_account", "game_account_bindings", "CONSTRAINT TRIGGER AFTER UPDATE ON game_account_bindings DEFERRABLE INITIALLY DEFERRED FOR EACH ROW"},
		{"set_cn_mysekai_upload", "users", "CONSTRAINT TRIGGER AFTER UPDATE ON users DEFERRABLE INITIALLY DEFERRED FOR EACH ROW"},
	} {
		t.Run(fmt.Sprint(n, " ", test.kind), func(t *testing.T) {
			f.household(n)
			id := f.propose(token, proposalOf(test.kind, n))
			refuse(t, "broken", test.trigger)
			status, data := f.decide("root", id, "approve", ``)
			allow(t, "broken", test.table)
			if status != http.StatusInternalServerError || fmt.Sprint(data) != "map[code:request_failed]" {
				t.Errorf("approve: %d %v", status, data)
			}
			if got := f.stored(n); got != untouched(n) {
				t.Errorf("stored %s", got)
			}
			if row := f.request(id); row.State != adminagentrequest.StateFailed || *row.ResultReason != adminagentrequest.ResultReasonInternalError || row.PendingTarget != nil {
				t.Errorf("request = %+v", row)
			}
			approvals := f.audits(auditRequestApprove)
			if last := approvals[len(approvals)-1]; last.Result != systemlog.ResultFailure || last.Metadata["reason"] != codeRequestFailed {
				t.Errorf("audit = %+v", last)
			}
			// The same can be asked for again.
			f.propose(token, proposalOf(test.kind, n))
		})
	}

	// The end of the request cannot be stored: nothing is changed, and the answer
	// does not claim to know.
	for n, kind := range requestTypes {
		t.Run("no end, "+kind, func(t *testing.T) {
			n += 100
			f.household(n)
			id := f.propose(token, proposalOf(kind, n))
			refuse(t, "broken", "TRIGGER BEFORE UPDATE ON admin_agent_requests FOR EACH ROW")
			status, data := f.decide("root", id, "approve", ``)
			allow(t, "broken", "admin_agent_requests")
			if status != http.StatusInternalServerError || data["code"] != nil {
				t.Errorf("approve: %d %v", status, data)
			}
			if got := f.stored(n); got != untouched(n) || f.request(id).State != adminagentrequest.StatePending {
				t.Errorf("stored %s, request %s", got, f.request(id).State)
			}
			if status, data := f.decide("root", id, "approve", ``); status != http.StatusOK {
				t.Errorf("approve later: %d %v", status, data)
			}
		})
	}
	if len(f.mailed) != 1 { // the last move
		t.Errorf("mailed %q", f.mailed)
	}
}

// Somebody else is changing the account. The request still waits.
func TestApprovalOfABusyAccount(t *testing.T) {
	f, instances := twoInstances(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeRequestsCreate)
	for n, kind := range requestTypes {
		t.Run(kind, func(t *testing.T) {
			a, b := f.household(n)
			id := f.propose(token, proposalOf(kind, n))
			for _, user := range []string{a, b} {
				if user == b && kind != "reassign_game_account" {
					continue
				}
				release, err := instances[1].manager.DB.LockUserMutations(t.Context(), user)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
				_, _, err = f.requests.approve(ctx, "root", "super_admin", id)
				cancel()
				release()
				if !errors.Is(err, errAccountBusy) {
					t.Errorf("%s is busy: %v", user, err)
				}
			}
			if strings.Contains(kind, "game_account") {
				reservation, err := gamebindings.Reserve(t.Context(), instances[1].manager, "jp", numbered("50000", n))
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
				_, _, err = f.requests.approve(ctx, "root", "super_admin", id)
				cancel()
				reservation.Release()
				if !errors.Is(err, errAccountBusy) {
					t.Errorf("the game account is busy: %v", err)
				}
			}
			if f.stored(n) != untouched(n) || f.request(id).State != adminagentrequest.StatePending {
				t.Errorf("stored %s, request %s", f.stored(n), f.request(id).State)
			}
		})
	}
}

// countingConnector counts the statements. Its connections can only prepare, so
// that each of them passes there.
type countingConnector struct {
	driver.Connector
	statements *atomic.Int32
}

type countingConn struct {
	driver.Conn
	statements *atomic.Int32
}

func (c countingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	return countingConn{conn, c.statements}, err
}

func (c countingConn) Prepare(query string) (driver.Stmt, error) {
	c.statements.Add(1)
	return c.Conn.Prepare(query)
}

func TestFactsOfManyRequests(t *testing.T) {
	dsn := pgtest.Schema(t, postgresDSN)
	connector, err := pq.NewConnector(dsn)
	if err != nil {
		t.Fatal(err)
	}
	var statements atomic.Int32
	counted := sql.OpenDB(countingConnector{connector, &statements})
	t.Cleanup(func() { _ = counted.Close() })
	db := openPostgres(t, dsn)
	if err := db.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	f := newFixtureWith(t, db)
	f.serveAgent(fakeSignIns{})
	row, _ := f.token("root", ScopeRequestsCreate)
	ctx := t.Context()
	store := func(kind string, n int) {
		var in actionRequestInput
		if err := json.Unmarshal([]byte(proposalOf(kind, n)), &in); err != nil {
			t.Fatal(err)
		}
		f.now = f.now.Add(time.Second)
		if _, err := f.requests.create(ctx, row, "super_admin", in, nil); err != nil {
			t.Fatal(err)
		}
	}

	f.household(0)
	store("clear_qq_binding", 0)
	store("delete_bot_grant", 0)
	store("unbind_game_account", 0)
	store("set_cn_mysekai_upload", 0)
	f.household(1)
	store("reassign_game_account", 1)
	// a0 has a second game account, with a later upload.
	f.db.GameAccountBinding.Create().SetServer("en").SetGameUserID("7").SetUserID("a0").ExecX(ctx)
	start := f.now
	f.upload(upload{server: "jp", account: "50000000", owner: "a0", kind: "suite", success: true, ago: 3 * day})
	f.upload(upload{server: "jp", account: "50000000", owner: "a0", kind: "suite", success: true, ago: 4 * day})
	f.upload(upload{server: "jp", account: "50000000", owner: "a0", kind: "suite", ago: day})                // refused
	f.upload(upload{server: "en", account: "50000000", owner: "a0", kind: "suite", success: true, ago: day}) // another server
	f.upload(upload{server: "jp", account: "50000000", owner: "b0", kind: "suite", success: true, ago: day}) // of an owner before
	f.upload(upload{server: "en", account: "7", owner: "a0", kind: "mysekai", success: true, ago: 2 * day})
	f.db.User.UpdateOneID("b1").SetBanned(true).ExecX(ctx)

	at := func(ago time.Duration) string { return start.Add(-ago).Format(time.RFC3339) }
	var got []string
	for _, item := range f.listed("pending") {
		facts, _ := json.Marshal(item["facts"])
		got = append(got, string(facts))
		keys := make([]string, 0, len(item))
		for key := range item {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		if want := "createdAt decidedAt evidence expiresAt facts id note reason resultReason state stillMatches target ticketIds tokenName type"; strings.Join(keys, " ") != want {
			t.Errorf("fields = %q", keys)
		}
	}
	if want := []string{
		`{"newOwnerBanned":true,"ownerBanned":false,"ownerLastUploadAt":null,"verified":true}`,
		`{"userBanned":false}`,
		fmt.Sprintf(`{"ownerBanned":false,"ownerLastUploadAt":%q,"verified":true}`, at(3*day)),
		`{"userBanned":false}`,
		fmt.Sprintf(`{"userBanned":false,"userLastUploadAt":%q}`, at(2*day)),
	}; !slices.Equal(got, want) {
		t.Errorf("facts = %s\nwant    %s", strings.Join(got, "\n        "), strings.Join(want, "\n        "))
	}

	// The same number of statements for any number of requests.
	counting := &database.HarukiToolboxDBManager{DB: postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", counted)))}
	f.requests.manager = counting
	f.listed("pending")
	few := statements.Swap(0)
	f.requests.manager = f.helper.DBManager
	for n := 2; n < 20; n++ {
		f.redis.FlushAll() // there are more of them than a day allows
		f.household(n)
		for _, kind := range []string{"clear_qq_binding", "delete_bot_grant", []string{"unbind_game_account", "reassign_game_account"}[n%2], "set_cn_mysekai_upload"} {
			store(kind, n)
		}
	}
	f.requests.manager = counting
	resp, data := f.admin("root", http.MethodGet, "/requests?page_size=200", "")
	f.requests.manager = f.helper.DBManager
	if items, _ := data["items"].([]any); resp.StatusCode != http.StatusOK || len(items) != 5+18*4 || data["total"] != float64(len(items)) || data["hasMore"] != false {
		t.Errorf("list: %d, %v of %v", resp.StatusCode, len(items), data["total"])
	}
	if many := statements.Load(); few == 0 || many != few || many > 10 {
		t.Errorf("%d statements for 5 requests, %d for 77", few, many)
	}

	resp, data = f.admin("root", http.MethodGet, "/requests?page=2&page_size=70", "")
	if items := data["items"].([]any); resp.StatusCode != http.StatusOK || len(items) != 7 || data["totalPages"] != 2.0 || data["hasMore"] != false || data["page"] != 2.0 || data["pageSize"] != 70.0 {
		t.Errorf("second page: %d %v", resp.StatusCode, data)
	}
	var list actionRequestsListAnswer
	_, token := f.token("root", ScopeRequestsCreate)
	if f.read(token, "action_requests_list", `{}`, &list); len(list.Items) != requestPageSize || list.Total != 77 || list.Items[0].Target.UserID != "a19" {
		t.Errorf("the agent sees %d of %d", len(list.Items), list.Total)
	}
}

// What users have written does not reach the agent by way of a request, where
// nothing marks it. The administrator sees it as of the proposal.
func TestTextOfUsersIsNotInRequests(t *testing.T) {
	f := newPostgresFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeRequestsCreate)
	f.household(1)
	ctx := t.Context()
	f.db.User.UpdateOneID("a1").SetName("INJECTED").ExecX(ctx)
	f.db.AuthorizeSocialPlatformInfo.Update().Where(authorizesocialplatforminfo.UserIDEQ("a1")).SetPlatform("INJECTED").SetPlatformUserID("INJECTED").ExecX(ctx)
	for _, kind := range []string{"delete_bot_grant", "unbind_game_account"} {
		text, failed := f.call(token, "action_request", proposalOf(kind, 1))
		if failed || strings.Contains(text, "INJECTED") {
			t.Errorf("%s: %s", kind, text)
		}
	}
	if text, _ := f.call(token, "action_requests_list", `{}`); strings.Contains(text, "INJECTED") || !strings.Contains(text, `"grantId":"1"`) {
		t.Errorf("list: %s", text)
	}
	f.db.User.UpdateOneID("a1").SetName("later").ExecX(ctx)
	target := f.listed("pending")[1]["target"].(map[string]any)
	if target["userName"] != "INJECTED" || target["platform"] != "INJECTED" || target["platformUserId"] != "INJECTED" {
		t.Errorf("target = %v", target)
	}
}

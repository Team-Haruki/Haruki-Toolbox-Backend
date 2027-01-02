package adminagent

import (
	"context"
	stdsql "database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/adminagentrequest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/authorizesocialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/lib/pq"
)

type grantKey struct {
	userID string
	slot   int
}

// slotOf is the number by which the admin pages know a grant of a user.
func slotOf(grantID string) int {
	slot, _ := strconv.Atoi(grantID) // validTarget has seen it
	return slot
}

// presentState is what the database says now about the targets of some requests.
type presentState struct {
	users    map[string]*postgresql.User
	links    map[string]*postgresql.SocialPlatformInfo
	grants   map[grantKey]*postgresql.AuthorizeSocialPlatformInfo
	bindings map[gameAccountKey]*postgresql.GameAccountBinding
	// uploads is the last accepted upload of each game account by the one who
	// has it now, userUploads the latest of all accounts that a user has now.
	uploads     map[gameAccountKey]time.Time
	userUploads map[string]time.Time
}

// presentState reads everything that the targets name, without the uploads. The
// number of queries does not depend on the number of targets.
func (s *requestService) presentState(ctx context.Context, targets ...schema.AdminAgentTarget) (*presentState, error) {
	var userIDs, linked, granted, servers, gameUserIDs []string
	var slots []int
	for _, target := range targets {
		userIDs = append(userIDs, accountsOf(target)...)
		if target.QQ != "" {
			linked = append(linked, target.UserID)
		}
		if target.GrantID != "" {
			granted, slots = append(granted, target.UserID), append(slots, slotOf(target.GrantID))
		}
		if target.GameUserID != "" {
			servers, gameUserIDs = append(servers, target.Server), append(gameUserIDs, target.GameUserID)
		}
	}
	state := &presentState{
		users:    make(map[string]*postgresql.User),
		links:    make(map[string]*postgresql.SocialPlatformInfo),
		grants:   make(map[grantKey]*postgresql.AuthorizeSocialPlatformInfo),
		bindings: make(map[gameAccountKey]*postgresql.GameAccountBinding),
	}
	db := s.manager.DB
	if len(userIDs) > 0 {
		rows, err := db.User.Query().Where(userSchema.IDIn(userIDs...)).
			Select(userSchema.FieldID, userSchema.FieldName, userSchema.FieldRole, userSchema.FieldBanned, userSchema.FieldAllowCnMysekai).
			All(ctx)
		if err != nil {
			return nil, fmt.Errorf("read the users of requests: %w", err)
		}
		for _, row := range rows {
			state.users[row.ID] = row
		}
	}
	if len(linked) > 0 {
		rows, err := db.SocialPlatformInfo.Query().Where(socialplatforminfo.UserSocialPlatformInfoIn(linked...)).All(ctx)
		if err != nil {
			return nil, fmt.Errorf("read the QQ bindings of requests: %w", err)
		}
		for _, row := range rows {
			state.links[row.UserSocialPlatformInfo] = row
		}
	}
	if len(granted) > 0 {
		rows, err := db.AuthorizeSocialPlatformInfo.Query().
			Where(authorizesocialplatforminfo.UserIDIn(granted...), authorizesocialplatforminfo.PlatformIDIn(slots...)).
			All(ctx)
		if err != nil {
			return nil, fmt.Errorf("read the grants of requests: %w", err)
		}
		for _, row := range rows {
			state.grants[grantKey{row.UserID, row.PlatformID}] = row
		}
	}
	if len(gameUserIDs) > 0 {
		rows, err := db.GameAccountBinding.Query().
			Where(gameaccountbinding.ServerIn(servers...), gameaccountbinding.GameUserIDIn(gameUserIDs...)).
			WithUser(func(q *postgresql.UserQuery) {
				q.Select(userSchema.FieldID, userSchema.FieldEmail, userSchema.FieldBanned)
			}).
			All(ctx)
		if err != nil {
			return nil, fmt.Errorf("read the game accounts of requests: %w", err)
		}
		for _, row := range rows {
			state.bindings[gameAccountKey{row.Server, row.GameUserID}] = row
		}
	}
	return state, nil
}

const lastUploadsSQL = `
WITH asked AS (
  SELECT b.server, b.game_user_id, b.user_game_account_bindings AS owner
    FROM unnest($1::text[], $2::text[]) AS named(server, game_user_id)
    JOIN game_account_bindings b ON b.server = named.server AND b.game_user_id = named.game_user_id
  UNION
  SELECT b.server, b.game_user_id, b.user_game_account_bindings
    FROM game_account_bindings b
   WHERE b.user_game_account_bindings = ANY($3::text[])
)
SELECT asked.server, asked.game_user_id, asked.owner, last.upload_time
  FROM asked
 CROSS JOIN LATERAL (
   SELECT l.upload_time FROM upload_logs l
    WHERE l.server = asked.server AND l.game_user_id = asked.game_user_id AND l.success AND l.toolbox_user_id = asked.owner
    ORDER BY l.upload_time DESC LIMIT 1
 ) last`

// readUploads adds the uploads that facts shows, as far as logs are kept.
func (s *requestService) readUploads(ctx context.Context, state *presentState, targets []schema.AdminAgentTarget) error {
	var servers, gameUserIDs, userIDs []string
	for _, target := range targets {
		if target.GameUserID != "" {
			servers, gameUserIDs = append(servers, target.Server), append(gameUserIDs, target.GameUserID)
		}
		if target.QQ != "" {
			userIDs = append(userIDs, target.UserID)
		}
	}
	if len(gameUserIDs)+len(userIDs) == 0 {
		return nil
	}
	state.uploads, state.userUploads = make(map[gameAccountKey]time.Time), make(map[string]time.Time)
	return eachRow(ctx, s.manager.DB, func(rows *stdsql.Rows) error {
		var key gameAccountKey
		var owner string
		var last time.Time
		if err := rows.Scan(&key.server, &key.gameUserID, &owner, &last); err != nil {
			return err
		}
		state.uploads[key] = last
		if last.After(state.userUploads[owner]) {
			state.userUploads[owner] = last
		}
		return nil
	}, lastUploadsSQL, pq.Array(servers), pq.Array(gameUserIDs), pq.Array(userIDs))
}

// complete adds to the target of a proposal what is looked up by its identifiers,
// and says, like difference, why there is nothing to propose.
func (p *presentState) complete(actorID, actorRole string, kind adminagentrequest.Type, target *schema.AdminAgentRequestTarget) adminagentrequest.ResultReason {
	name := func(id string) *string {
		if user := p.users[id]; user != nil {
			return &user.Name
		}
		return nil
	}
	target.UserName, target.FromUserName, target.ToUserName = name(target.UserID), name(target.FromUserID), name(target.ToUserID)
	if grant := p.grants[grantKey{target.UserID, slotOf(target.GrantID)}]; grant != nil {
		target.Platform, target.PlatformUserID = &grant.Platform, &grant.PlatformUserID
	}
	return p.difference(actorID, actorRole, kind, *target)
}

// difference says what is no longer as the request says, or "" when the request
// can be carried out.
func (p *presentState) difference(actorID, actorRole string, kind adminagentrequest.Type, target schema.AdminAgentRequestTarget) adminagentrequest.ResultReason {
	const gone, changed = adminagentrequest.ResultReasonTargetGone, adminagentrequest.ResultReasonValueChanged
	for _, id := range accountsOf(target.AdminAgentTarget) {
		user := p.users[id]
		if user == nil || user.Banned || adminCoreModule.EnsureAdminCanManageTargetUser(actorID, actorRole, user.ID, string(user.Role)) != nil ||
			user.Role == userSchema.RoleSuperAdmin { // does not exist for the agent
			return adminagentrequest.ResultReasonUserUnavailable
		}
	}
	same := true
	switch kind {
	case adminagentrequest.TypeClearQqBinding:
		link := p.links[target.UserID]
		if link == nil {
			return gone
		}
		same = link.Platform == string(harukiAPIHelper.SocialPlatformQQ) && link.PlatformUserID == target.QQ
	case adminagentrequest.TypeDeleteBotGrant:
		grant := p.grants[grantKey{target.UserID, slotOf(target.GrantID)}]
		if grant == nil {
			return gone
		}
		same = grant.Platform == *target.Platform && grant.PlatformUserID == *target.PlatformUserID
	case adminagentrequest.TypeReassignGameAccount, adminagentrequest.TypeUnbindGameAccount:
		binding := p.bindings[gameAccountKey{target.Server, target.GameUserID}]
		if binding == nil {
			return gone
		}
		// Only one of the two is set.
		same = binding.Edges.User != nil && binding.Edges.User.ID == target.FromUserID+target.UserID
	case adminagentrequest.TypeSetCnMysekaiUpload:
		same = p.users[target.UserID].AllowCnMysekai != *target.Allow
	}
	if !same {
		return changed
	}
	return ""
}

// The facts that the backend has found itself. Every field is always there.
type (
	userFacts struct {
		UserBanned *bool `json:"userBanned"`
	}
	qqFacts struct {
		UserLastUploadAt *time.Time `json:"userLastUploadAt"`
		userFacts
	}
	gameAccountFacts struct {
		Verified          *bool      `json:"verified"`
		OwnerLastUploadAt *time.Time `json:"ownerLastUploadAt"`
		OwnerBanned       *bool      `json:"ownerBanned"`
	}
	reassignmentFacts struct {
		gameAccountFacts
		NewOwnerBanned *bool `json:"newOwnerBanned"`
	}
)

// facts are empty for a state in which nothing is known.
func (p *presentState) facts(kind adminagentrequest.Type, target schema.AdminAgentTarget) any {
	banned := func(userID string) *bool {
		if user := p.users[userID]; user != nil {
			return &user.Banned
		}
		return nil
	}
	uploaded := func(at time.Time) *time.Time {
		if at.IsZero() {
			return nil
		}
		return secondsOrNil(&at)
	}
	switch kind {
	case adminagentrequest.TypeClearQqBinding:
		return qqFacts{uploaded(p.userUploads[target.UserID]), userFacts{banned(target.UserID)}}
	case adminagentrequest.TypeReassignGameAccount, adminagentrequest.TypeUnbindGameAccount:
		key := gameAccountKey{target.Server, target.GameUserID}
		facts := gameAccountFacts{OwnerLastUploadAt: uploaded(p.uploads[key])}
		if binding := p.bindings[key]; binding != nil {
			facts.Verified = &binding.Verified
			if owner := binding.Edges.User; owner != nil {
				facts.OwnerBanned = &owner.Banned
			}
		}
		if kind == adminagentrequest.TypeUnbindGameAccount {
			return facts
		}
		return reassignmentFacts{facts, banned(target.ToUserID)}
	default:
		return userFacts{banned(target.UserID)}
	}
}

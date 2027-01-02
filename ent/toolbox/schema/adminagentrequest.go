package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// AdminAgentTarget is what a support agent names in a request: identifiers and
// values. Every type of request uses some of the fields.
type AdminAgentTarget struct {
	UserID     string `json:"userId,omitempty" jsonschema:"whole Toolbox user ID; for all types but reassign_game_account"`
	QQ         string `json:"qq,omitempty" jsonschema:"clear_qq_binding: the QQ number that is bound now"`
	GrantID    string `json:"grantId,omitempty" jsonschema:"delete_bot_grant: grantId as shown by user_diagnose"`
	Allow      *bool  `json:"allow,omitempty" jsonschema:"set_cn_mysekai_upload: whether uploads are to be allowed"`
	Server     string `json:"server,omitempty" jsonschema:"game account types: jp, en, tw, kr or cn"`
	GameUserID string `json:"gameUserId,omitempty" jsonschema:"game account types: the whole ID of the game account"`
	FromUserID string `json:"fromUserId,omitempty" jsonschema:"reassign_game_account: the user who has the account now"`
	ToUserID   string `json:"toUserId,omitempty" jsonschema:"reassign_game_account: the user who is to get it"`
}

// AdminAgentRequestTarget adds what the backend has looked up for the
// administrator who decides. Any of it may be empty, which is not the same as
// not belonging to the type.
type AdminAgentRequestTarget struct {
	AdminAgentTarget
	UserName       *string `json:"userName,omitempty"`
	FromUserName   *string `json:"fromUserName,omitempty"`
	ToUserName     *string `json:"toUserName,omitempty"`
	Platform       *string `json:"platform,omitempty"`
	PlatformUserID *string `json:"platformUserId,omitempty"`
}

// AdminAgentRequest is a change to an account that a support agent proposes.
// The administrator it acts for decides on it in the admin pages. What was
// proposed never changes. See internal/modules/adminagent.
type AdminAgentRequest struct {
	ent.Schema
}

func (AdminAgentRequest) Fields() []ent.Field {
	return []ent.Field{
		// user_id is the administrator who owns the token and decides.
		field.String("user_id").NotEmpty().Immutable(),
		field.String("token_id").MaxLen(36).NotEmpty().Immutable(),
		field.String("token_name").MaxRuneLen(64).NotEmpty().Immutable(),
		field.Enum("type").Values("clear_qq_binding", "delete_bot_grant", "reassign_game_account", "unbind_game_account", "set_cn_mysekai_upload").Immutable(),
		field.JSON("target", AdminAgentRequestTarget{}).Immutable(),
		field.String("reason").MaxRuneLen(500).NotEmpty().Immutable(),
		field.String("evidence").MaxRuneLen(2000).Optional().Nillable().Immutable(),
		field.JSON("ticket_ids", []string{}).Immutable(),
		// A request whose time is over may still be called pending here:
		// expires_at decides.
		field.Enum("state").Values("pending", "done", "rejected", "expired", "changed", "failed").Default("pending"),
		field.Enum("result_reason").Values("target_gone", "value_changed", "user_unavailable", "internal_error").Optional().Nillable(),
		field.String("note").MaxRuneLen(500).Optional().Nillable(),
		// pending_target names what the request is about for as long as its
		// state is pending, so that there is one such request at most.
		field.String("pending_target").Optional().Nillable().Unique(),
		field.Time("created_at").Immutable(),
		field.Time("expires_at").Immutable(),
		field.Time("decided_at").Optional().Nillable(),
	}
}

func (AdminAgentRequest) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("user", User.Type).
			Ref("admin_agent_requests").
			Unique().
			Required().
			Immutable().
			Field("user_id"),
	}
}

func (AdminAgentRequest) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("user_id", "created_at"),
		index.Fields("created_at"),
	}
}

func (AdminAgentRequest) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "admin_agent_requests"},
	}
}

package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// AdminAgentToken lets a support agent act for one administrator for a few
// days. The token itself is shown once and not stored. See
// internal/modules/adminagent.
type AdminAgentToken struct {
	ent.Schema
}

func (AdminAgentToken) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").MaxLen(36).NotEmpty().Unique().Immutable(),
		field.String("user_id").NotEmpty().Immutable(),
		field.String("name").MaxRuneLen(64).NotEmpty().Immutable(),
		// token_sha256 is the lower-case hex SHA-256 of the whole token.
		field.String("token_sha256").MaxLen(64).NotEmpty().Unique().Immutable().Sensitive(),
		field.JSON("scopes", []string{}).Immutable(),
		field.Time("created_at").Immutable(),
		field.Time("expires_at").Immutable(),
		// last_used_at is written at most once a minute.
		field.Time("last_used_at").Optional().Nillable(),
		field.Time("revoked_at").Optional().Nillable(),
	}
}

func (AdminAgentToken) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("user", User.Type).
			Ref("admin_agent_tokens").
			Unique().
			Required().
			Immutable().
			Field("user_id"),
	}
}

func (AdminAgentToken) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("user_id", "created_at"),
	}
}

func (AdminAgentToken) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "admin_agent_tokens"},
	}
}

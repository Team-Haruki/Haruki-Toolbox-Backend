package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

type SocialPlatformInfo struct {
	ent.Schema
}

func (SocialPlatformInfo) Fields() []ent.Field {
	return []ent.Field{
		field.String("platform"),
		field.String("platform_user_id"),
		field.Bool("verified").Default(false),
		field.String("user_social_platform_info"),
		// When the number last moved from one account to another with a mailed
		// code. Has to stay nullable: an earlier version inserts rows without it.
		field.Time("moved_at").Optional().Nillable(),
	}
}

func (SocialPlatformInfo) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("user", User.Type).
			Ref("social_platform_info").
			Field("user_social_platform_info").
			Unique().
			Required(),
	}
}

func (SocialPlatformInfo) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("platform", "platform_user_id").Unique(),
	}
}

package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

type GroupList struct {
	ent.Schema
}

func (GroupList) Fields() []ent.Field {
	return []ent.Field{
		field.Int("id").
			Unique().
			Immutable(),
		field.String("name").
			MaxRuneLen(64),
		field.String("avatar").
			MaxRuneLen(500).
			Optional().
			Nillable(),
		field.String("bg").
			MaxRuneLen(500).
			Optional().
			Nillable(),
		field.String("group_info").
			MaxRuneLen(100),
		field.String("detail").
			MaxRuneLen(300),
		field.String("url").
			MaxRuneLen(500).
			Optional().
			Nillable().
			Comment("Website of the friend; http or https only."),
		field.Int("sort_order").
			Default(0).
			Comment("Manual ordering weight; ascending, lower values appear first."),
	}
}

func (GroupList) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("group", Group.Type).
			Ref("group_list").
			Unique().
			Required(),
	}
}

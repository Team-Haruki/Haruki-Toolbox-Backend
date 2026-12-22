package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
)

type FriendLink struct {
	ent.Schema
}

func (FriendLink) Fields() []ent.Field {
	return []ent.Field{
		field.Int("id").
			Unique().
			Immutable(),
		field.String("name").
			MaxRuneLen(100),
		field.String("description").
			MaxRuneLen(300),
		field.String("avatar").
			MaxRuneLen(500),
		field.String("url").
			MaxRuneLen(500),
		field.JSON("tags", []string{}).
			Optional(),
		field.Int("sort_order").
			Default(0).
			Comment("Manual ordering weight; ascending, lower values appear first."),
	}
}

func (FriendLink) Edges() []ent.Edge {
	return nil
}

package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// ConnectionAccount is one game account that a connection with the scope
// "selected" may read. A binding that changes hands keeps its row, so
// internal/platform/gamebindings deletes these rows itself.
type ConnectionAccount struct {
	ent.Schema
}

func (ConnectionAccount) Fields() []ent.Field {
	return []ent.Field{
		field.Int("connection_id").Immutable(),
		field.Int("game_account_binding_id").Immutable(),
	}
}

func (ConnectionAccount) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("connection", Connection.Type).Ref("accounts").Field("connection_id").Required().Unique().Immutable(),
		edge.From("game_account_binding", GameAccountBinding.Type).Ref("connection_accounts").
			Field("game_account_binding_id").Required().Unique().Immutable(),
	}
}

func (ConnectionAccount) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("connection_id", "game_account_binding_id").Unique(),
		index.Fields("game_account_binding_id"),
	}
}

func (ConnectionAccount) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "connection_accounts"}}
}

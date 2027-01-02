package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// TicketTriage is the first look that internal/modules/tickettriage took at a
// new ticket. It is a suggestion: no row changes anything about its ticket.
type TicketTriage struct {
	ent.Schema
}

func (TicketTriage) Fields() []ent.Field {
	return []ent.Field{
		field.Int("ticket_id").Immutable(),
		// A row is pending until it is done, or has failed for the reason in
		// error_code. A ticket whose row failed is for a person.
		field.Enum("state").Values("pending", "done", "failed").Default("pending"),
		// mode is what was done with the suggestion: nothing (observe), or what
		// it says (auto).
		field.Enum("mode").Values("observe", "auto").Immutable(),

		// The package tickettriage defines the topics, details and languages.
		field.String("topic").MaxLen(64).Default(""),
		field.Enum("suggested_action").Values("human", "answer", "ask", "close").Optional().Nillable(),
		field.Strings("missing_details").Optional(),
		field.String("summary").MaxRuneLen(200).Default(""),
		field.String("language").MaxLen(16).Default(""),
		// duplicate_of is the public ID of an unfinished ticket of the same
		// person that says nearly the same.
		field.String("duplicate_of").MaxLen(64).Optional().Nillable(),

		field.String("model").MaxLen(128).Default(""),
		field.String("prompt_version").MaxLen(32).Default(""),
		field.String("error_code").MaxLen(64).Default(""),
		// attempts counts the workers that took the row. Only the last one may
		// write its result.
		field.Int("attempts").NonNegative().Default(0),
		field.Int64("duration_ms").NonNegative().Default(0),
		field.Int("prompt_tokens").NonNegative().Default(0),
		field.Int("completion_tokens").NonNegative().Default(0),
		field.Time("created_at").Default(time.Now).Immutable(),
		// claimed_at is set while a worker has the row.
		field.Time("claimed_at").Optional().Nillable(),
		field.Time("decided_at").Optional().Nillable(),

		// What an administrator thinks of the suggestion.
		field.Enum("verdict").Values("right", "wrong").Optional().Nillable(),
		field.String("verdict_by_user_id").MaxLen(64).Optional().Nillable(),
		field.Time("verdict_at").Optional().Nillable(),
	}
}

func (TicketTriage) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("ticket", Ticket.Type).
			Ref("triage").
			Field("ticket_id").
			Required().
			Immutable().
			Unique(),
	}
}

func (TicketTriage) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("state", "created_at"),
	}
}

func (TicketTriage) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "ticket_triages"},
	}
}

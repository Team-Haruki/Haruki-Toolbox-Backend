package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// LogoutRequest is one logout started by an application, on its way through the
// logout page. It keeps which Kratos session the browser had: when the logout is
// accepted, the page may have ended that session already.
type LogoutRequest struct {
	ent.Schema
}

func (LogoutRequest) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "logout_requests"}}
}

func (LogoutRequest) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").MaxLen(64).NotEmpty().Immutable().
			Comment("SHA-256 of the logout challenge; the challenge itself is not stored"),
		field.String("identity_id").MaxLen(64).Default("").
			Comment("who was last seen signed in in this browser; empty: not known"),
		field.String("session_id").MaxLen(64).Default("").
			Comment("the Kratos session of identity_id"),
		field.Bool("unnamed").Default(false).
			Comment("Kratos did not say which session it was; identity_id and session_id are the likely one, if any"),
		field.Time("updated_at").Default(time.Now),
	}
}

func (LogoutRequest) Indexes() []ent.Index {
	return []ent.Index{index.Fields("updated_at")}
}

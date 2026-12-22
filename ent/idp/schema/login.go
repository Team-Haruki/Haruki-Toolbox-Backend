package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// LoginTransaction is one authorization request on its way through the login
// page, from the first time the page is opened until the request is answered.
type LoginTransaction struct {
	ent.Schema
}

func (LoginTransaction) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "login_transactions"}}
}

func (LoginTransaction) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").MaxLen(64).NotEmpty().Immutable().
			Comment("SHA-256 of the login challenge; the challenge itself is not stored"),
		field.String("browser_hash").MaxLen(64).NotEmpty().
			Comment("SHA-256 of the cookie of the browser that opened the page"),
		field.Time("started_at").Immutable(),
		field.String("original_identity_id").MaxLen(64).Default("").Immutable().
			Comment("who was signed in in this browser at the start; empty: nobody"),
		field.String("original_session_id").MaxLen(64).Default("").Immutable().
			Comment("the Kratos session of original_identity_id"),
		field.Time("answered_at").Optional().Nillable().
			Comment("set once Hydra got its answer; a login challenge is answered once"),
		field.Time("failed_at").Optional().Nillable().
			Comment("set when the request cannot be accepted any more; Hydra may still get a reject"),
	}
}

func (LoginTransaction) Indexes() []ent.Index {
	return []ent.Index{index.Fields("started_at")}
}

// LoginRecord is one sign-in that Kratos reported: somebody presented a
// credential in a login flow. Changes in the account settings, such as adding a
// second factor, never lead to one.
type LoginRecord struct {
	ent.Schema
}

func (LoginRecord) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "login_records"}}
}

func (LoginRecord) Fields() []ent.Field {
	return []ent.Field{
		field.String("transaction_id").MaxLen(64).Default("").Immutable().
			Comment("the login transaction the user signed in for; empty: none"),
		field.String("identity_id").MaxLen(64).NotEmpty().Immutable(),
		field.String("session_id").MaxLen(64).Default("").Immutable().
			Comment("the Kratos session; empty when this sign-in creates it, Kratos has no ID for it yet"),
		field.String("method").MaxLen(32).Default("").Immutable().
			Comment("password, passkey, oidc, totp, ..."),
		field.String("aal").MaxLen(8).NotEmpty().Immutable().
			Comment("aal1: first factor, aal2: second factor"),
		field.Time("authenticated_at").Immutable(),
		field.Time("created_at").Default(time.Now).Immutable(),
	}
}

func (LoginRecord) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("transaction_id"),
		index.Fields("session_id"),
		index.Fields("created_at"),
	}
}

// HydraSession tells which Kratos session a login session of Hydra came from.
type HydraSession struct {
	ent.Schema
}

func (HydraSession) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "hydra_sessions"}}
}

func (HydraSession) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").MaxLen(64).NotEmpty().Immutable().
			Comment("Hydra's session ID, the sid claim"),
		field.String("identity_id").MaxLen(64).NotEmpty(),
		field.String("session_id").MaxLen(64).NotEmpty().
			Comment("the Kratos session"),
		field.Time("updated_at").Default(time.Now),
	}
}

func (HydraSession) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("identity_id"),
		index.Fields("session_id"),
		index.Fields("updated_at"),
	}
}

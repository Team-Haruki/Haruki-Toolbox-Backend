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

// Connection lets one identity at an app (a QQ number, the user of an official
// bot) read chosen game accounts of the user. The rules live in
// internal/platform/connections.
type Connection struct {
	ent.Schema
}

func (Connection) Fields() []ent.Field {
	return []ent.Field{
		field.String("user_id").Immutable(),
		field.String("app").MaxLen(64).NotEmpty().Immutable().
			Comment("Name of the app, not the ID of an OAuth2 client: several clients can act for one app"),
		field.String("platform").MaxLen(16).NotEmpty().Immutable(),
		field.String("platform_user_id").MaxLen(128).NotEmpty().Immutable(),
		// The next three come from the app and are only shown and compared.
		field.String("bot_id").MaxLen(64).Default(""),
		field.String("display_name").MaxLen(128).Default(""),
		field.String("identity_group").MaxLen(128).Default("").
			Comment("Everything that ends when the operator behind the identity changes"),
		field.String("note").MaxLen(1024).Default(""),
		// Plain strings, so that a value of a later version can be read; every
		// value that the code does not know gives access to nothing.
		field.String("account_scope").MaxLen(16).Comment("all | selected"),
		field.Strings("data_types").Comment("suite | mysekai"),
		field.Bool("allow_list_accounts").Default(false),
		field.String("source").MaxLen(16).Comment("link_code | qq_input | qq_mail | migrated"),
		field.Bool("verified").Default(false).
			Comment("The user can read the mailbox of the QQ number: source is qq_mail"),
		field.Time("created_at").Default(time.Now).Immutable().
			Comment("When the identity was connected first; connecting it again changes confirmed_at only"),
		field.Time("confirmed_at").Default(time.Now),
		field.Time("abroad_consent_at").Optional().Nillable().
			Comment("When the user agreed that data leaves China. Discord and Telegram need it: the data passes platforms and servers outside China. With QQ it is optional and can be taken back: pictures may be made in Japan"),
		field.Time("last_used_at").Optional().Nillable(),
		field.Time("revoked_at").Optional().Nillable(),
		field.String("revoked_reason").MaxLen(32).Default(""),
	}
}

func (Connection) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("user", User.Type).Ref("connections").Field("user_id").Required().Unique().Immutable(),
		edge.To("accounts", ConnectionAccount.Type).
			Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}

// Indexes have their conditions as PostgreSQL gives them back. Otherwise every
// start with migrations would make the index again, and until that is done one
// that is unique guards nothing.
func (Connection) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("user_id", "app", "platform", "platform_user_id").Unique().
			StorageKey("connection_owner_identity").
			Annotations(entsql.IndexWhere("revoked_at IS NULL")),
		index.Fields("app", "platform", "platform_user_id").
			StorageKey("connection_identity").
			Annotations(entsql.IndexWhere("revoked_at IS NULL")),
		// One QQ number proves one user only.
		index.Fields("app", "platform", "platform_user_id").Unique().
			StorageKey("connection_verified_qq").
			Annotations(entsql.IndexWhere("(revoked_at IS NULL) AND verified")),
		index.Fields("identity_group").
			StorageKey("connection_group").
			Annotations(entsql.IndexWhere("revoked_at IS NULL")),
		index.Fields("revoked_at").
			StorageKey("connection_revoked").
			Annotations(entsql.IndexWhere("revoked_at IS NOT NULL")),
	}
}

func (Connection) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "connections"}}
}

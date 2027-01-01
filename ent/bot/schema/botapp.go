package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// BotApp registers a platform application (for an official QQ bot: its
// AppID) under the bot that runs it. A bot may have several apps; an app
// belongs to one bot. Cloud only reads the table. The columns have database
// defaults so an operator can add a row with plain SQL.
type BotApp struct {
	ent.Schema
}

func (BotApp) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "bot_app"},
	}
}

func (BotApp) Fields() []ent.Field {
	return []ent.Field{
		field.Int("bot_id").
			Comment("Bot that runs the app (user.bot_id)"),
		field.String("platform").
			MaxLen(32).
			NotEmpty().
			Comment("Request platform of the app, e.g. qqbot"),
		field.String("app_id").
			MaxLen(32).
			NotEmpty().
			Comment("App ID on that platform"),
		field.String("display_name").
			MaxLen(128).
			Default("").
			Annotations(entsql.Default("")).
			Comment("Bot name shown to users"),
		field.Bool("enabled").
			Default(true).
			Annotations(entsql.DefaultExpr("true")).
			Comment("Whether requests from the app are accepted"),
		field.String("note").
			MaxLen(256).
			Default("").
			Annotations(entsql.Default("")).
			Comment("Operator note"),
		field.Time("created_at").
			Default(time.Now).
			Immutable().
			Annotations(entsql.DefaultExpr("CURRENT_TIMESTAMP")),
	}
}

func (BotApp) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("platform", "app_id").Unique(),
		index.Fields("bot_id"),
	}
}

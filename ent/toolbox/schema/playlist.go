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

// Playlist is a signed-in user's private list of game songs. Every read and
// write is scoped to user_id; there is no shared or public view.
type Playlist struct {
	ent.Schema
}

func (Playlist) Fields() []ent.Field {
	return []ent.Field{
		// A random UUID for a normal playlist. The id of a favorites playlist
		// is derived from its owner's id, so the primary key is what allows a
		// user only one. A partial unique index on kind would say the same,
		// but Ent's auto-migration drops and recreates it on every start:
		// PostgreSQL stores the predicate with casts Ent does not expect.
		field.String("id").NotEmpty().MaxLen(36).Unique().Immutable(),
		field.String("user_id").NotEmpty().Immutable(),
		field.String("name").NotEmpty().MaxRuneLen(40),
		// favorites is the one built-in list each user has; its name is not
		// shown (clients label it themselves).
		field.Enum("kind").Values("normal", "favorites").Default("normal").Immutable(),
		// Incremented by every change to the name or the items. Reordering is
		// the only write that must present the current value.
		field.Int("revision").Default(1).Positive(),
		field.Time("created_at").Default(time.Now).Immutable(),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

func (Playlist) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("user", User.Type).
			Ref("playlists").
			Field("user_id").
			Required().
			Unique().
			Immutable(),
		// Items are created and deleted as rows of their own. playlist_id is
		// required, so an update could neither detach an item nor attach an
		// existing one: the update builders do not offer it.
		edge.To("items", PlaylistItem.Type).
			Immutable().
			Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}

func (Playlist) Indexes() []ent.Index {
	return []ent.Index{
		// Owner lookups and the list order (created_at ascending).
		index.Fields("user_id", "created_at"),
	}
}

func (Playlist) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "playlists"},
	}
}

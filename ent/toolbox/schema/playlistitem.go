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

// PlaylistItem is one song in a Playlist. music_id and vocal_id are game
// master data ids, which this backend does not hold: they are stored as given
// after a range check.
type PlaylistItem struct {
	ent.Schema
}

func (PlaylistItem) Fields() []ent.Field {
	return []ent.Field{
		field.String("playlist_id").NotEmpty().Immutable(),
		field.Int("music_id").Positive().Immutable(),
		// Null follows the listener's own vocal preference.
		field.Int("vocal_id").Positive().Optional().Nillable(),
		// The game server the song was added from (jp | en | tw | kr | cn):
		// servers share ids for a song, but each has songs the others lack.
		field.String("region").NotEmpty().MaxLen(8).Immutable(),
		// Ascending order within the playlist; values need not be contiguous.
		field.Int("position").NonNegative(),
		field.Time("added_at").Default(time.Now).Immutable(),
	}
}

func (PlaylistItem) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("playlist", Playlist.Type).
			Ref("items").
			Field("playlist_id").
			Required().
			Unique().
			Immutable(),
	}
}

func (PlaylistItem) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("playlist_id", "music_id").Unique(),
		index.Fields("playlist_id", "position"),
	}
}

func (PlaylistItem) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "playlist_items"},
	}
}

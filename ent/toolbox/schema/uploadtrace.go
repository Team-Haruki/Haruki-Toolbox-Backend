package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// UploadTrace is when a user last got as far as one step on the way to an
// upload, for the steps that upload_logs knows nothing of. A user has one row
// for a step at most, and nothing about the request is kept but its time. See
// internal/platform/uploadtrace.
type UploadTrace struct {
	ent.Schema
}

func (UploadTrace) Fields() []ent.Field {
	return []ent.Field{
		field.String("user_id").NotEmpty().Immutable(),
		// fetched: the module or the script was downloaded with the upload code of
		// the user. arrived: a request with data came in, whatever became of it.
		field.Enum("step").Values(
			"module_proxy_fetched", "module_script_fetched", "script_fetched",
			"ios_script_arrived", "haruki_proxy_arrived", "oauth2_arrived", "manual_arrived",
		).Immutable(),
		// last_at is up to uploadtrace.Interval older than the last time.
		field.Time("last_at"),
	}
}

func (UploadTrace) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("user", User.Type).
			Ref("upload_traces").
			Unique().
			Required().
			Immutable().
			Field("user_id"),
	}
}

func (UploadTrace) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("user_id", "step").Unique(),
	}
}

func (UploadTrace) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "upload_traces"},
	}
}

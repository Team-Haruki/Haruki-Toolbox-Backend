package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// GrantConfirmation records that the identity a grant names has confirmed it. It
// counts only while the grant still names that identity: an earlier version of
// the backend can change the grant and leaves the confirmation as it is.
type GrantConfirmation struct {
	Platform       string    `json:"platform"`
	PlatformUserID string    `json:"platform_user_id"`
	BotID          string    `json:"bot_id"`
	DisplayName    string    `json:"display_name"`
	IdentityGroup  string    `json:"identity_group"`
	ConfirmedAt    time.Time `json:"confirmed_at"`
}

type AuthorizeSocialPlatformInfo struct {
	ent.Schema
}

func (AuthorizeSocialPlatformInfo) Fields() []ent.Field {
	return []ent.Field{
		field.String("user_id"),
		field.String("platform"),
		field.String("platform_user_id"),
		field.Int("platform_id"),
		field.String("comment").Optional(),
		field.Bool("allow_fast_verification").Default(false),
		// Has to stay nullable: an earlier version inserts rows without it.
		field.JSON("confirmation", &GrantConfirmation{}).Optional(),
	}
}

func (AuthorizeSocialPlatformInfo) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("user", User.Type).
			Ref("authorized_social_platforms").
			Field("user_id").
			Required().
			Unique(),
	}
}

func (AuthorizeSocialPlatformInfo) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("user_id", "platform_id").Unique(),
	}
}

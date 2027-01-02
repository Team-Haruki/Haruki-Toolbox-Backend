package bootstrap

import (
	"context"
	"fmt"

	db "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
)

const checkSocialLinkMovedAtColumnSQL = `
SELECT EXISTS (
	SELECT 1 FROM information_schema.columns
	WHERE table_schema = 'public' AND table_name = 'social_platform_infos' AND column_name = 'moved_at'
)
`

// validateSocialLinkSchema stops the start when the nullable column is missing,
// because everything that reads a social link would fail without it: the
// settings of every user and the data requests of the bots.
func validateSocialLinkSchema(ctx context.Context, client *db.Client) error {
	exists, err := querySchemaExists(ctx, client, checkSocialLinkMovedAtColumnSQL)
	if err != nil {
		return fmt.Errorf("inspect social_platform_infos: %w", err)
	}
	if !exists {
		return fmt.Errorf("social_platform_infos.moved_at is missing; apply the social link schema migration (see the operations docs; the column is a nullable timestamptz) or enable backend.auto_migrate")
	}
	return nil
}

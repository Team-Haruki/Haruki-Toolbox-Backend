package bootstrap

import (
	"context"
	"fmt"

	db "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
)

const checkFriendGroupLinkColumnSQL = `
SELECT EXISTS (
	SELECT 1 FROM information_schema.columns
	WHERE table_schema = 'public' AND table_name = 'group_lists' AND column_name = 'url'
)
`

// validateFriendGroupLinkSchema stops the start when the nullable link column
// is missing, because every friend group query would fail without it.
func validateFriendGroupLinkSchema(ctx context.Context, client *db.Client) error {
	exists, err := querySchemaExists(ctx, client, checkFriendGroupLinkColumnSQL)
	if err != nil {
		return fmt.Errorf("inspect group_lists: %w", err)
	}
	if !exists {
		return fmt.Errorf("group_lists.url is missing; apply the friend group link schema migration (see the operations docs) or enable backend.auto_migrate")
	}
	return nil
}

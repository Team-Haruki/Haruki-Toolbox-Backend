package inheritvault

import (
	"context"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/inheritvaultkey"
)

// RewrapToPIN opens a password based key with oldPassword and protects it
// with a vault PIN from then on. The wrapped key and its secret kind change
// in one statement, so the key is either still fully password based or fully
// PIN based.
//
// ErrDecrypt means that oldPassword does not open the key. ErrNoKey means
// that there is no password based key, or none any more because another call
// changed it meanwhile; nothing is overwritten then.
func (s *Store) RewrapToPIN(ctx context.Context, userID string, oldPassword, pin []byte) (*Unlocked, error) {
	return s.rewrapPasswordKey(ctx, userID, oldPassword, pin, inheritvaultkey.SecretKindPin)
}

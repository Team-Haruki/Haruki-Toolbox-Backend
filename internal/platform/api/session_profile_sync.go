package api

import (
	"context"
	"strings"

	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

// verifiedAddress returns email if the identity provider says it is verified.
// Only such an address goes to users.email: the column is unique, and mail and
// OAuth2 claims take the address from there. Until a new address is confirmed
// the account keeps the previous one.
func verifiedAddress(email string, verified *bool) string {
	if verified == nil || !*verified {
		return ""
	}
	return email
}

// syncResolvedUserProfile copies what the identity provider says about the
// user. An empty email leaves the stored address alone.
func (s *SessionHandler) syncResolvedUserProfile(ctx context.Context, userID string, identityID string, email string, displayName *string, currentUser *postgresql.User) {
	if s == nil || s.DBClient == nil {
		return
	}

	userID = strings.TrimSpace(userID)
	if userID == "" {
		return
	}
	identityID = strings.TrimSpace(identityID)
	email = platformIdentity.NormalizeEmail(email)

	// Only reuse the snapshot for the same resolved user. This is not an
	// identity or permission cache; fallback paths still read current data.
	if currentUser == nil || currentUser.ID != userID {
		var err error
		currentUser, err = s.DBClient.User.Query().
			Where(userSchema.IDEQ(userID)).
			Select(userSchema.FieldID, userSchema.FieldName, userSchema.FieldEmail, userSchema.FieldKratosIdentityID).
			Only(ctx)
		if err != nil {
			if !postgresql.IsNotFound(err) {
				harukiLogger.Warnf("Failed to query resolved user profile for sync: user=%s err=%v", userID, err)
			}
			return
		}
	}

	update := s.DBClient.User.Update().Where(userSchema.IDEQ(userID), userSchema.EmailEQ(currentUser.Email))
	needsUpdate := false

	if identityID != "" {
		switch {
		case currentUser.KratosIdentityID != nil && *currentUser.KratosIdentityID == identityID:
			update.Where(userSchema.KratosIdentityIDEQ(identityID))
		case currentUser.KratosIdentityID == nil && s.KratosIdentityResolver != nil:
			// An explicitly configured resolver supplies the verified mapping.
			// Do not let synchronization replace a competing persisted link.
			update.Where(userSchema.KratosIdentityIDIsNil()).SetKratosIdentityID(identityID)
			needsUpdate = true
		default:
			return
		}
	}

	if email != "" && !strings.EqualFold(strings.TrimSpace(currentUser.Email), email) {
		update.SetEmail(email)
		needsUpdate = true
	}

	if displayName != nil {
		trimmedName := strings.TrimSpace(*displayName)
		if trimmedName != "" && strings.TrimSpace(currentUser.Name) != trimmedName {
			update.SetName(trimmedName)
			needsUpdate = true
		}
	}

	if !needsUpdate {
		return
	}

	_, err := update.Save(ctx)
	if postgresql.IsConstraintError(err) && email != "" {
		if released, _ := s.ReleaseReassignedEmail(ctx, email); released {
			_, err = update.Save(ctx)
		}
	}
	if err != nil {
		harukiLogger.Warnf("Failed to sync resolved user profile: user=%s identity=%s err=%v", userID, identityID, err)
	}
}

// ReleaseReassignedEmail frees email in the users table when the account that
// has it there has another address by now. A change that is not confirmed yet
// leaves the previous address in the row, while the identity provider already
// lets somebody else use it. The caller has established that email belongs to
// somebody else. The account gets its current address if that is verified, and
// UnconfirmedEmail until it is.
func (s *SessionHandler) ReleaseReassignedEmail(ctx context.Context, email string) (bool, error) {
	if s == nil || s.DBClient == nil {
		return false, nil
	}
	email = platformIdentity.NormalizeEmail(email)
	holder, err := s.DBClient.User.Query().
		Where(userSchema.EmailEqualFold(email), userSchema.KratosIdentityIDNotNil(), userSchema.KratosIdentityIDNEQ("")).
		Select(userSchema.FieldID, userSchema.FieldEmail, userSchema.FieldKratosIdentityID).
		Only(ctx)
	if err != nil {
		if postgresql.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	identity, err := s.fetchKratosIdentityByID(ctx, *holder.KratosIdentityID)
	if err != nil {
		return false, err
	}
	current := platformIdentity.NormalizeEmail(extractKratosIdentityEmail(*identity))
	if identity.ID != *holder.KratosIdentityID || current == "" || current == email {
		return false, nil
	}
	replace := func(address string) (bool, error) {
		n, err := s.DBClient.User.Update().
			Where(userSchema.IDEQ(holder.ID), userSchema.EmailEQ(holder.Email), userSchema.KratosIdentityIDEQ(*holder.KratosIdentityID)).
			SetEmail(address).
			Save(ctx)
		return n == 1, err
	}
	if verified := extractKratosIdentityEmailVerification(*identity); verified != nil && *verified {
		// Yet another account may still have this one in its row. The next
		// request of the holder settles that.
		if released, err := replace(current); !postgresql.IsConstraintError(err) {
			return released, err
		}
	}
	return replace(platformIdentity.UnconfirmedEmail(holder.ID))
}

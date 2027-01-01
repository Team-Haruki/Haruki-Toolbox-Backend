package api

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
	"time"

	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

func extractKratosIdentityName(identity kratosIdentityRecord) string {
	return extractNameFromTraitValue(identity.Traits)
}

func extractNameFromTraitValue(value any) string {
	switch typed := value.(type) {
	case map[string]any:
		if direct, ok := typed["name"].(string); ok {
			if name := strings.TrimSpace(direct); name != "" {
				return name
			}
		}
		for _, child := range typed {
			if name := extractNameFromTraitValue(child); name != "" {
				return name
			}
		}
	case []any:
		for _, child := range typed {
			if name := extractNameFromTraitValue(child); name != "" {
				return name
			}
		}
	}
	return ""
}

func extractKratosIdentityEmail(identity kratosIdentityRecord) string {
	if direct := extractEmailFromTraitValue(identity.Traits); direct != "" {
		return direct
	}
	for _, address := range identity.VerifiableAddresses {
		if value := strings.TrimSpace(address.Value); value != "" {
			return value
		}
	}
	return ""
}

// EmailVerification asks the identity provider for the address of an identity and
// when its owner confirmed it. The time is zero when the address is not verified,
// or when nobody knows since when it is.
func (s *SessionHandler) EmailVerification(ctx context.Context, identityID string) (email string, confirmedAt time.Time, err error) {
	identity, err := s.fetchKratosIdentityByID(ctx, identityID)
	if err != nil {
		return "", time.Time{}, err
	}
	email = platformIdentity.NormalizeEmail(extractEmailFromTraitValue(identity.Traits))
	for _, address := range identity.VerifiableAddresses {
		if email != "" && platformIdentity.NormalizeEmail(address.Value) == email && address.Verified && address.VerifiedAt != nil {
			return email, *address.VerifiedAt, nil
		}
	}
	return email, time.Time{}, nil
}

func extractKratosIdentityEmailVerification(identity kratosIdentityRecord) *bool {
	traitsEmail := platformIdentity.NormalizeEmail(extractEmailFromTraitValue(identity.Traits))
	for _, address := range identity.VerifiableAddresses {
		addressEmail := platformIdentity.NormalizeEmail(address.Value)
		if addressEmail == "" {
			continue
		}
		if traitsEmail != "" && addressEmail != traitsEmail {
			continue
		}

		verified := address.Verified
		if !verified && strings.EqualFold(strings.TrimSpace(address.Status), "completed") {
			verified = true
		}
		return &verified
	}
	return nil
}

func extractEmailFromTraitValue(value any) string {
	switch typed := value.(type) {
	case map[string]any:
		if direct, ok := typed["email"].(string); ok {
			if email := strings.TrimSpace(direct); email != "" {
				return email
			}
		}
		for _, child := range typed {
			if email := extractEmailFromTraitValue(child); email != "" {
				return email
			}
		}
	case []any:
		for _, child := range typed {
			if email := extractEmailFromTraitValue(child); email != "" {
				return email
			}
		}
	case string:
		if email := strings.TrimSpace(typed); strings.Contains(email, "@") {
			return email
		}
	}
	return ""
}

// The profile is request-local and contains only the fields used for profile
// synchronization, never role or authorization state. Existing identity matches
// can reuse it; linking, provisioning and custom resolvers retain a fresh read.
func (s *SessionHandler) resolveKratosIdentityWithProfile(ctx context.Context, identityID string, email string, emailVerified bool) (string, *postgresql.User, error) {
	if s.KratosIdentityResolver != nil {
		userID, err := s.KratosIdentityResolver(ctx, identityID, email)
		return userID, nil, err
	}
	if s.DBClient == nil {
		return "", nil, fmt.Errorf("%w: database client is nil", errUserStoreUnavailable)
	}

	identityID = strings.TrimSpace(identityID)
	if identityID == "" {
		return "", nil, fmt.Errorf("%w: identity id is empty", errSessionUnauthorized)
	}

	matchedByIdentity, err := s.DBClient.User.Query().
		Where(userSchema.KratosIdentityIDEQ(identityID)).
		Select(userSchema.FieldID, userSchema.FieldName, userSchema.FieldEmail, userSchema.FieldKratosIdentityID).
		Only(ctx)
	if err == nil {
		return matchedByIdentity.ID, matchedByIdentity, nil
	}
	if err != nil && !postgresql.IsNotFound(err) {
		return "", nil, fmt.Errorf("%w: query kratos identity map: %v", errUserStoreUnavailable, err)
	}

	if email == "" {
		return "", nil, fmt.Errorf("%w: identity email is empty", errKratosIdentityUnmapped)
	}

	// Linking or provisioning by email is authorization-relevant: a Kratos identity
	// bearing an arbitrary unverified email must not bind to (or create) a toolbox
	// account, or an attacker who registers an unverified-email identity could take
	// over a victim's existing account that shares the address. Identity-ID matches
	// above are already-linked accounts and are unaffected.
	if !emailVerified {
		return "", nil, fmt.Errorf("%w: kratos email is not verified", errKratosIdentityUnmapped)
	}

	targetUser, err := s.DBClient.User.Query().
		Where(userSchema.EmailEqualFold(email)).
		Select(userSchema.FieldID, userSchema.FieldKratosIdentityID).
		Only(ctx)
	if err != nil {
		if postgresql.IsNotFound(err) {
			if !s.KratosAutoProvisionUser {
				return "", nil, fmt.Errorf("%w: email is not linked", errKratosIdentityUnmapped)
			}
			provisionedUserID, provisionErr := s.createKratosProvisionedUser(ctx, identityID, email)
			if provisionErr == nil {
				return provisionedUserID, nil, nil
			}
			matchedByIdentity, retryErr := s.DBClient.User.Query().
				Where(userSchema.KratosIdentityIDEQ(identityID)).
				Select(userSchema.FieldID).
				Only(ctx)
			if retryErr == nil {
				return matchedByIdentity.ID, nil, nil
			}
			if retryErr != nil && !postgresql.IsNotFound(retryErr) {
				return "", nil, fmt.Errorf("%w: re-query kratos identity map: %v", errUserStoreUnavailable, retryErr)
			}
			return "", nil, provisionErr
		}
		return "", nil, fmt.Errorf("%w: query user by email: %v", errUserStoreUnavailable, err)
	}

	if targetUser.KratosIdentityID != nil {
		boundIdentityID := strings.TrimSpace(*targetUser.KratosIdentityID)
		if boundIdentityID == identityID {
			return targetUser.ID, nil, nil
		}
		if boundIdentityID != "" {
			// Both identities cannot have the address: look at who gave it up.
			released, err := s.ReleaseReassignedEmail(ctx, email)
			if err != nil {
				harukiLogger.Warnf("Failed to check who has the address of identity %s: %v", identityID, err)
			}
			if released {
				return s.resolveKratosIdentityWithProfile(ctx, identityID, email, emailVerified)
			}
			return "", nil, fmt.Errorf("%w: email already linked to another identity", errKratosIdentityUnmapped)
		}
	}
	if !s.KratosAutoLinkByEmail {
		return "", nil, errAccountNotLinked
	}

	release, err := s.DBClient.LockUserMutations(ctx, targetUser.ID)
	if err != nil {
		return "", nil, fmt.Errorf("%w: reserve identity link: %v", errUserStoreUnavailable, err)
	}
	defer release()
	unlinked := userSchema.KratosIdentityIDIsNil()
	if targetUser.KratosIdentityID != nil {
		unlinked = userSchema.KratosIdentityIDEQ(*targetUser.KratosIdentityID)
	}
	count, err := s.DBClient.User.Update().
		Where(userSchema.IDEQ(targetUser.ID), userSchema.EmailEqualFold(email), unlinked).
		SetKratosIdentityID(identityID).
		Save(ctx)
	if err != nil {
		if postgresql.IsConstraintError(err) {
			return "", nil, fmt.Errorf("%w: identity already linked", errKratosIdentityUnmapped)
		}
		return "", nil, fmt.Errorf("%w: bind identity to user: %v", errUserStoreUnavailable, err)
	}
	if count != 1 {
		// A second request for this exact identity may have won. Otherwise
		// the stale email lookup cannot authorize this account.
		bound, err := s.DBClient.User.Query().Where(userSchema.IDEQ(targetUser.ID), userSchema.KratosIdentityIDEQ(identityID)).Exist(ctx)
		if err != nil {
			return "", nil, fmt.Errorf("%w: recheck identity link: %v", errUserStoreUnavailable, err)
		}
		if !bound {
			return "", nil, fmt.Errorf("%w: account identity link changed", errKratosIdentityUnmapped)
		}
	}
	return targetUser.ID, nil, nil
}

func (s *SessionHandler) createKratosProvisionedUser(ctx context.Context, identityID string, email string) (string, error) {
	if s.DBClient == nil {
		return "", fmt.Errorf("%w: database client is nil", errUserStoreUnavailable)
	}
	identityID = strings.TrimSpace(identityID)
	email = platformIdentity.NormalizeEmail(email)
	if identityID == "" || email == "" {
		return "", fmt.Errorf("%w: missing identity data", errKratosIdentityUnmapped)
	}
	// A proxy request authenticated before permanent deletion can arrive late.
	// Revalidate unknown identities before provisioning so it cannot recreate
	// the deleted Toolbox account from stale trusted headers.
	identity, err := s.fetchKratosIdentityByID(ctx, identityID)
	if err != nil {
		return "", err
	}
	if identity.ID != identityID || platformIdentity.NormalizeEmail(extractKratosIdentityEmail(*identity)) != email {
		return "", fmt.Errorf("%w: identity no longer matches email", errKratosIdentityUnmapped)
	}

	for range kratosProvisionUserIDAttempts {
		uid, err := generateProvisionedUserID(time.Now().UTC())
		if err != nil {
			return "", fmt.Errorf("%w: generate user id: %v", errUserStoreUnavailable, err)
		}
		uploadCode, err := generateProvisionedUploadCode()
		if err != nil {
			return "", fmt.Errorf("%w: generate upload code: %v", errUserStoreUnavailable, err)
		}

		tx, err := s.DBClient.Tx(ctx)
		if err != nil {
			return "", fmt.Errorf("%w: start transaction: %v", errUserStoreUnavailable, err)
		}

		_, err = tx.User.Create().
			SetID(uid).
			SetName(deriveProvisionedUserName(email)).
			SetEmail(email).
			SetNillableAvatarPath(nil).
			SetKratosIdentityID(identityID).
			SetCreatedAt(time.Now().UTC()).
			Save(ctx)
		if err != nil {
			_ = tx.Rollback()
			if postgresql.IsConstraintError(err) {
				continue
			}
			return "", fmt.Errorf("%w: create user: %v", errUserStoreUnavailable, err)
		}

		if _, err := tx.IOSScriptCode.Create().
			SetUserID(uid).
			SetUploadCode(uploadCode).
			Save(ctx); err != nil {
			_ = tx.Rollback()
			if postgresql.IsConstraintError(err) {
				continue
			}
			return "", fmt.Errorf("%w: create iOS upload code: %v", errUserStoreUnavailable, err)
		}

		if err := tx.Commit(); err != nil {
			_ = tx.Rollback()
			return "", fmt.Errorf("%w: commit transaction: %v", errUserStoreUnavailable, err)
		}
		return uid, nil
	}

	return "", fmt.Errorf("%w: exhausted retries while creating user", errUserStoreUnavailable)
}

func deriveProvisionedUserName(email string) string {
	email = strings.TrimSpace(email)
	if email == "" {
		return "kratos-user"
	}
	parts := strings.SplitN(email, "@", 2)
	candidate := strings.TrimSpace(parts[0])
	if candidate == "" {
		return email
	}
	return candidate
}

func generateProvisionedUploadCode() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", raw), nil
}

func generateProvisionedUserID(now time.Time) (string, error) {
	tsSuffix := now.UnixMicro() % kratosProvisionUserIDTimeModulo
	randomPart, err := rand.Int(rand.Reader, big.NewInt(kratosProvisionUserIDRandomRange))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%04d%06d", tsSuffix, randomPart.Int64()), nil
}

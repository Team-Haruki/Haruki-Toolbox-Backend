package adminusers

import (
	"context"
	"errors"
	"strings"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
)

var errNoSecondFactor = errors.New("the target user has no second factor")

const noSecondFactorMessage = "target user has no second factor"

// ensureSecondFactorForRole refuses a higher role for an account without a second
// factor. The admin pages ask for one, but an account that has none lets whoever
// is signed in set up the first, so it has to be there before the role.
func ensureSecondFactorForRole(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, currentRole, newRole string, identityID *string) error {
	if roleRank(newRole) <= roleRank(currentRole) {
		return nil
	}
	if apiHelper == nil || apiHelper.SessionHandler == nil || !apiHelper.SessionHandler.UsesKratosProvider() {
		return nil // nobody else knows about second factors
	}
	if identityID == nil || strings.TrimSpace(*identityID) == "" {
		return errNoSecondFactor
	}
	has, err := apiHelper.SessionHandler.KratosIdentityHasSecondFactor(ctx, *identityID)
	switch {
	case harukiAPIHelper.IsKratosIdentityUnmappedError(err):
		return errNoSecondFactor
	case err != nil:
		return err
	case !has:
		return errNoSecondFactor
	}
	return nil
}

func roleRank(role string) int {
	switch adminCoreModule.NormalizeRole(role) {
	case adminCoreModule.RoleSuperAdmin:
		return 2
	case adminCoreModule.RoleAdmin:
		return 1
	default:
		return 0
	}
}

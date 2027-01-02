package admincore

import (
	"context"
	"strconv"
	"strings"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/gofiber/fiber/v3"
)

func NormalizeRole(role string) string {
	return normalizeRole(role)
}

func IsValidRole(role string) bool {
	return isValidRole(role)
}

func CurrentAdminActor(c fiber.Ctx) (string, string, error) {
	userID, ok := c.Locals("userID").(string)
	if !ok || strings.TrimSpace(userID) == "" {
		return "", "", fiber.NewError(fiber.StatusUnauthorized, "missing user session")
	}

	role, ok := c.Locals("userRole").(string)
	normalizedRole := NormalizeRole(role)
	if !ok || !IsValidRole(normalizedRole) {
		return "", "", fiber.NewError(fiber.StatusUnauthorized, "missing user role")
	}

	return userID, normalizedRole, nil
}

// EnsureAdminCanManageTargetUser is for everything that changes the account of
// the target or what belongs to it: only a super admin manages admins. Nobody
// manages their own account here.
func EnsureAdminCanManageTargetUser(actorUserID, actorRole, targetUserID, targetRole string) error {
	if err := EnsureAdminCanViewTargetUser(actorUserID, actorRole, targetUserID, targetRole); err != nil {
		return err
	}
	if !CanManageAdmins(actorRole) && NormalizeRole(targetRole) != RoleUser {
		return fiber.NewError(fiber.StatusForbidden, "only super admin can manage admin users")
	}
	return nil
}

// EnsureAdminCanViewTargetUser is for reads, and for work that concerns the
// target but changes nothing of their account, like answering their ticket.
// Admins see each other, but not super admins.
func EnsureAdminCanViewTargetUser(actorUserID, actorRole, targetUserID, targetRole string) error {
	if actorUserID == targetUserID {
		return fiber.NewError(fiber.StatusBadRequest, "cannot manage current user")
	}

	if !CanManageAdmins(actorRole) && NormalizeRole(targetRole) == RoleSuperAdmin {
		return fiber.NewError(fiber.StatusForbidden, "only super admin can manage super admin users")
	}
	return nil
}

// CanManageAdmins tells whether the role may change accounts of admins. Updates
// without it also have to exclude those accounts in the database.
func CanManageAdmins(actorRole string) bool {
	return NormalizeRole(actorRole) == RoleSuperAdmin
}

func ParseOptionalBoolField(raw, fieldName string) (*bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	v, err := strconv.ParseBool(trimmed)
	if err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, "invalid "+fieldName+" filter")
	}
	return &v, nil
}

func WriteAdminAuditLog(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, action string, targetType string, targetID string, result string, metadata map[string]any) {
	writeAdminAuditLog(c, apiHelper, action, targetType, targetID, result, metadata)
}

// AdmitDeniedAudit reports whether a refusal of subject for reason is to be
// written to the audit log: the first of every minute is.
func AdmitDeniedAudit(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, subject, reason string) bool {
	return admitAccessDeniedAudit(ctx, apiHelper, subject, reason)
}

func AdminFailureMetadata(reason string, extra map[string]any) map[string]any {
	return adminFailureMetadata(reason, extra)
}

func RespondFiberOrBadRequest(c fiber.Ctx, err error, fallbackMessage string) error {
	if fiberErr, ok := err.(*fiber.Error); ok {
		return harukiAPIHelper.RespondError(c, fiberErr)
	}
	return harukiAPIHelper.ErrorBadRequest(c, fallbackMessage)
}

func RespondFiberOrUnauthorized(c fiber.Ctx, err error, fallbackMessage string) error {
	if fiberErr, ok := err.(*fiber.Error); ok {
		return harukiAPIHelper.RespondError(c, fiberErr)
	}
	return harukiAPIHelper.ErrorUnauthorized(c, fallbackMessage)
}

func RespondFiberOrInternal(c fiber.Ctx, err error, fallbackMessage string) error {
	if fiberErr, ok := err.(*fiber.Error); ok {
		return harukiAPIHelper.RespondError(c, fiberErr)
	}
	return harukiAPIHelper.ErrorInternal(c, err, fallbackMessage)
}

func RespondFiberOrForbidden(c fiber.Ctx, err error, fallbackMessage string) error {
	if fiberErr, ok := err.(*fiber.Error); ok {
		return harukiAPIHelper.RespondError(c, fiberErr)
	}
	return harukiAPIHelper.ErrorForbidden(c, fallbackMessage)
}

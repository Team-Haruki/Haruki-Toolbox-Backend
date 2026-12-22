package adminusers

import "github.com/gofiber/fiber/v3"

// batchAuditMetadata names the accounts a batch changed and those it did not:
// the log keeps no request body, so counters alone could not be traced back.
func batchAuditMetadata(resp *batchUserOperationResponse) map[string]any {
	changed, failed := make([]string, 0, resp.Success), make([]string, 0, resp.Failed)
	for _, item := range resp.Results {
		if item.Success {
			changed = append(changed, item.UserID)
		} else {
			failed = append(failed, item.UserID)
		}
	}
	return map[string]any{
		"total":         resp.Total,
		"success":       resp.Success,
		"failed":        resp.Failed,
		"userIds":       changed,
		"failedUserIds": failed,
	}
}

func batchUserOperationFailureMessage(action string) string {
	switch action {
	case adminBatchActionBan:
		return "failed to ban user"
	case adminBatchActionUnban:
		return "failed to unban user"
	case adminBatchActionForceLogout:
		return "failed to force logout user"
	default:
		return "operation failed"
	}
}

func mapBatchManagedUpdateMiss(err error) (string, string) {
	fiberErr, ok := err.(*fiber.Error)
	if !ok {
		return adminBatchResultCodeOperationFailed, "operation failed"
	}

	switch fiberErr.Code {
	case fiber.StatusNotFound:
		return adminBatchResultCodeUserNotFound, "user not found"
	case fiber.StatusForbidden, fiber.StatusBadRequest:
		return adminFailureReasonPermissionDenied, "insufficient permissions"
	default:
		return adminBatchResultCodeOperationFailed, "operation failed"
	}
}

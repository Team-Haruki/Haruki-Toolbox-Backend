package adminusers

import (
	"strings"

	"github.com/gofiber/fiber/v3"
)

// maxAuditedUserIDLength is far above any ID we create. IDs that name no user
// are logged as well, and a request can hold anything there.
const maxAuditedUserIDLength = 64

// batchAuditMetadata names the accounts a batch changed and those it did not:
// the log keeps no request body, so counters alone could not be traced back. A
// batch has at most maxBatchUserOperationCount of them.
func batchAuditMetadata(resp *batchUserOperationResponse) map[string]any {
	changed, failed := make([]string, 0, resp.Success), make([]string, 0, resp.Failed)
	var incomplete, busy []string
	for _, item := range resp.Results {
		id := item.UserID
		if len(id) > maxAuditedUserIDLength {
			id = strings.ToValidUTF8(id[:maxAuditedUserIDLength], "") + "..."
		}
		if item.Code == adminBatchResultCodeBusy {
			busy = append(busy, id)
		}
		if !item.Success {
			failed = append(failed, id)
			continue
		}
		changed = append(changed, id)
		if item.Code == adminBatchResultCodeCleanupFailed {
			incomplete = append(incomplete, id)
		}
	}
	metadata := map[string]any{
		"total":         resp.Total,
		"success":       resp.Success,
		"failed":        resp.Failed,
		"userIds":       changed,
		"failedUserIds": failed,
	}
	if len(incomplete) > 0 {
		metadata["cleanupFailedUserIds"] = incomplete
	}
	if len(busy) > 0 {
		metadata["busyUserIds"] = busy
	}
	return metadata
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

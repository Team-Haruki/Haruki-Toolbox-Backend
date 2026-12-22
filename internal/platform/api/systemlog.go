package api

import (
	"context"
	"maps"
	"strings"
	"time"

	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"
	"github.com/gofiber/fiber/v3"
)

func BuildSystemLogEntryFromFiber(c fiber.Ctx, action string, result string, targetType *string, targetID *string, metadata map[string]any) SystemLogEntry {
	userID, _ := c.Locals("userID").(string)
	userRole, _ := c.Locals("userRole").(string)

	actorType := SystemLogActorTypeAnonymous
	if strings.TrimSpace(userID) != "" {
		actorType = roleToActorType(userRole)
	}

	if clientID := ClientRequestID(c); clientID != "" {
		// In a copy: the map belongs to the caller.
		metadata = maps.Clone(metadata)
		if metadata == nil {
			metadata = make(map[string]any, 1)
		}
		metadata["clientRequestId"] = clientID
	}

	return SystemLogEntry{
		ActorUserID: ptrString(trimAndLimit(userID, 64)),
		ActorRole:   ptrString(trimAndLimit(strings.ToLower(userRole), 32)),
		ActorType:   actorType,
		Action:      trimAndLimit(action, 128),
		TargetType:  targetType,
		TargetID:    targetID,
		Result:      result,
		IP:          ptrString(trimAndLimit(c.IP(), 128)),
		UserAgent:   ptrString(trimAndLimit(c.Get("User-Agent"), 1024)),
		Method:      ptrString(trimAndLimit(c.Method(), 16)),
		Path:        ptrString(trimAndLimit(c.Path(), 512)),
		RequestID:   ptrString(RequestID(c)),
		Metadata:    metadata,
	}
}

// WriteSystemLog also writes when the deadline of the request has passed.
func WriteSystemLog(ctx context.Context, apiHelper *HarukiToolboxRouterHelpers, entry SystemLogEntry) error {
	if apiHelper == nil || apiHelper.DBManager == nil || apiHelper.DBManager.DB == nil {
		return nil
	}

	action := trimAndLimit(entry.Action, 128)
	if action == "" {
		return nil
	}

	builder := apiHelper.DBManager.DB.SystemLog.Create().
		SetAction(action).
		SetActorType(normalizeSystemLogActorType(entry.ActorType)).
		SetResult(normalizeSystemLogResult(entry.Result))

	if entry.EventTime != nil {
		builder.SetEventTime(entry.EventTime.UTC())
	} else {
		builder.SetEventTime(time.Now().UTC())
	}
	if entry.ActorUserID != nil {
		builder.SetActorUserID(trimAndLimit(*entry.ActorUserID, 64))
	}
	if entry.ActorRole != nil {
		builder.SetActorRole(trimAndLimit(strings.ToLower(*entry.ActorRole), 32))
	}
	if entry.TargetType != nil {
		builder.SetTargetType(trimAndLimit(*entry.TargetType, 64))
	}
	if entry.TargetID != nil {
		builder.SetTargetID(trimAndLimit(*entry.TargetID, 128))
	}
	if entry.IP != nil {
		builder.SetIP(trimAndLimit(*entry.IP, 128))
	}
	if entry.UserAgent != nil {
		builder.SetUserAgent(trimAndLimit(*entry.UserAgent, 1024))
	}
	if entry.Method != nil {
		builder.SetMethod(strings.ToUpper(trimAndLimit(*entry.Method, 16)))
	}
	if entry.Path != nil {
		// Route paths can carry credentials (iOS upload codes, the Afdian
		// callback secret); redact before trimming so a cut cannot split one
		// past the pattern that recognises it.
		builder.SetPath(trimAndLimit(redact.Text(*entry.Path), 512))
	}
	if entry.RequestID != nil {
		builder.SetRequestID(trimAndLimit(*entry.RequestID, 128))
	}
	if entry.Metadata != nil {
		builder.SetMetadata(entry.Metadata)
	}

	ctx, cancel := CleanupContext(ctx)
	defer cancel()
	_, err := builder.Save(ctx)
	if err != nil {
		// Most callers ignore the error.
		harukiLogger.Errorf("Failed to write system log %s: %s", action, redact.Cause(err))
	}
	return err
}
